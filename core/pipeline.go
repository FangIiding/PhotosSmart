package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var errQueued = errors.New("pending commit")
var errConflict = errors.New("提交冲突 HTTP 409")

func initialWindowSize(ceiling int) int {
	if ceiling <= 1 {
		return max(1, ceiling)
	}
	return min(ceiling, max(8, ceiling/2))
}

type flightWindow struct {
	sync.Mutex
	limit, ceiling, credits int
	degraded                bool
	after                   time.Time
}

func (w *flightWindow) size() int { w.Lock(); defer w.Unlock(); return w.limit }
func (w *flightWindow) feedback(ok bool, now time.Time) {
	w.Lock()
	defer w.Unlock()
	if !ok {
		w.limit = max(1, w.limit-1)
		w.credits = 0
		w.degraded = true
		w.after = now.Add(2 * time.Second)
		return
	}
	if now.Before(w.after) || w.limit >= w.ceiling {
		return
	}
	w.credits++
	if !w.degraded {
		step := 2
		if w.limit >= w.ceiling*3/4 {
			step = 1
		}
		w.limit = min(w.ceiling, w.limit+step)
		w.credits = 0
		w.after = now.Add(250 * time.Millisecond)
		return
	}
	need := max(2, w.limit/4)
	if w.credits >= need {
		w.limit = min(w.ceiling, w.limit+1)
		w.credits = 0
		w.after = now.Add(500 * time.Millisecond)
	}
}
func (w *flightWindow) feedbackRateLimit(now time.Time) {
	w.Lock()
	defer w.Unlock()
	drop := max(1, w.limit/4)
	w.limit = max(1, w.limit-drop)
	w.credits = 0
	w.degraded = true
	w.after = now.Add(4 * time.Second)
}
func taskID(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(parts, "\x00"))))
}

var currentWindow atomic.Int32

// The dispatcher owns both counters. A handoff releases a transfer slot
// only after its commit payload has been durably recorded.
type stageCounts struct{ transfers, waiting, committing int }

func (s stageCounts) canStart(window, capacity int) bool {
	return s.transfers < window && s.waiting < 8*min(window, capacity)
}
func (s stageCounts) canCommit(window, capacity int) bool {
	return s.waiting > 0 && s.committing < min(window, capacity)
}

type commitTicket struct {
	worker int
	grant  chan struct{}
}
type pipeline struct {
	handoff      chan commitTicket
	batches      chan batchEntry
	retryMu      sync.Mutex
	nextRetry    time.Time
	db           *sql.DB
	window       flightWindow
	locks        sync.Map
	uploadedKeys sync.Map
	transfers    chan *Api
	commits      chan *Api
	report       UploadReporter
}
type fileJob struct {
	*pipeline
	hash, payload   []byte
	precomputedHash []byte
	prechecked      bool
	restored        bool
	handedOff       bool
	id              string
	held            chan struct{}
	failed          bool
	transferStarted bool
}

func (j *fileJob) lock(ctx context.Context, h []byte, o UploadOptions) error {
	j.hash = h
	j.id = taskID(o.Api.Account, fmt.Sprintf("%x/%t/%t", h, o.Api.Saver, o.Api.UseQuota))
	for {
		ch := make(chan struct{})
		existing, busy := j.locks.LoadOrStore(j.id, ch)
		if !busy {
			j.held = ch
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-existing.(chan struct{}):
		}
	}
}
func (j *fileJob) unlock() {
	if j.held != nil {
		j.locks.Delete(j.id)
		close(j.held)
		j.held = nil
	}
}
func (j *fileJob) lookupUploaded(h []byte) (string, bool) {
	if j == nil || j.pipeline == nil || len(h) == 0 {
		return "", false
	}
	v, ok := j.uploadedKeys.Load(hex.EncodeToString(h))
	if !ok {
		return "", false
	}
	k, _ := v.(string)
	return k, k != ""
}
func (j *fileJob) restore() error {
	var data []byte
	e := j.db.QueryRow("SELECT payload FROM pending WHERE id=?", j.id).Scan(&data)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	j.payload, e = protectSession(data, false)
	if e != nil {
		return e
	}
	j.restored = true
	return errQueued
}
func (j *fileJob) fail() {
	if !j.failed {
		j.failed = true
		j.window.feedback(false, time.Now())
		currentWindow.Store(int32(j.window.size()))
		if smart != nil {
			smart.message("单通道波动，窗口 -1，稳定后自动恢复")
		}
	}
}

// Reserve separate retry times after simultaneous failures.
func (p *pipeline) retryAt(earliest time.Time) time.Time {
	p.retryMu.Lock()
	defer p.retryMu.Unlock()
	if p.nextRetry.After(earliest) {
		earliest = p.nextRetry
	}
	p.nextRetry = earliest.Add(time.Second / time.Duration(min(4, p.window.size())))
	return earliest
}
func (p *pipeline) pauseRetry(ctx context.Context, n int) error {
	at := p.retryAt(time.Now().Add(time.Second << n))
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func temporaryFailure(e error) bool {
	if errors.Is(e, errRateLimited) || errors.Is(e, errServerTransient) {
		return true
	}
	var ne net.Error
	var te transferError
	if errors.As(e, &ne) {
		return true
	}
	if errors.As(e, &te) {
		return te.status >= 500 || te.status == 429
	}
	for _, v := range []string{"status 429", "HTTP 429", "status 5", "HTTP 5", "上传连接中断", "线路无进度超时", "读取上传结果失败"} {
		if strings.Contains(e.Error(), v) {
			return true
		}
	}
	return false
}
func (j *fileJob) commit(ctx context.Context, worker int, path string) (string, error) {
	data, e := protectSession(j.payload, true)
	if e != nil {
		return "", e
	}
	if _, e = j.db.Exec("INSERT OR REPLACE INTO pending VALUES(?,?)", j.id, data); e != nil {
		return "", e
	}
	if j.handoff != nil && !j.handedOff {
		j.handedOff = true
		ticket := commitTicket{worker: worker, grant: make(chan struct{})}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case j.handoff <- ticket:
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticket.grant:
		}
	}
	if j.batches != nil {
		entry := batchEntry{job: j, worker: worker, path: path, reply: make(chan batchReply, 1)}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case j.batches <- entry:
		}
		select {
		case answer := <-entry.reply:
			return answer.key, answer.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	var a *Api
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case a = <-j.commits:
	}
	defer func() { j.commits <- a }()
	for n := 0; ; n++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		j.report.ThreadStatus(ThreadStatus{WorkerID: worker, Status: "finalizing", FilePath: path, FileName: filepath.Base(path), Message: "提交入库"})
		key, retry, err := a.doCommitRequestContext(ctx, j.payload)
		if err == nil {
			return key, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		j.fail()
		conflict := errors.Is(err, errConflict)
		rateLimited := errors.Is(err, errRateLimited)
		if !retry && !conflict && !rateLimited && !strings.Contains(err.Error(), "accepted response") {
			return "", err
		}
		j.report.ThreadStatus(ThreadStatus{WorkerID: worker, Status: "finalizing", FilePath: path, FileName: filepath.Base(path), Message: "核对云端入库状态", Attempt: n + 1})
		if rateLimited {
			if e = a.waitRPCCooldown(ctx); e != nil {
				return "", e
			}
		} else {
			if e = j.pauseRetry(ctx, n); e != nil {
				return "", e
			}
			if e = a.waitRPCCooldown(ctx); e != nil {
				return "", e
			}
		}
		found, check := a.findRemoteMediaByHash(ctx, j.hash, rpcVerify)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if check != nil {
			return "", fmt.Errorf("提交结果待确认，查重失败: %w", check)
		}
		if found != "" {
			return found, nil
		}
		if n >= 2 || (!retry && !conflict && !rateLimited) {
			return "", err
		}
	}
}

func (p *pipeline) execute(ctx context.Context, a *Api, item UploadWorkItem, o UploadOptions, id int) (r FileUploadResult) {
	return p.executePrepared(ctx, a, preparedItem{item: item}, o, id)
}

func (p *pipeline) executePrepared(ctx context.Context, a *Api, prep preparedItem, o UploadOptions, id int) (r FileUploadResult) {
	item := prep.item
	path := uploadWorkPrimaryPath(item)
	r = FileUploadResult{Path: path, Paths: uploadWorkPaths(item), IsLivePhoto: item.Kind == UploadWorkLivePhoto}
	j := &fileJob{pipeline: p, precomputedHash: prep.sha1, prechecked: prep.prechecked}
	defer func() {
		if a != nil {
			a.job = nil
			p.transfers <- a
		}
		j.unlock()
		if ctx.Err() == nil {
			if r.IsError {
				j.fail()
			} else if !j.failed && !r.Skipped {
				p.window.feedback(true, time.Now())
				currentWindow.Store(int32(p.window.size()))
			}
		}
	}()
	if !r.IsLivePhoto {
		a.job = j
	}
	deleteLocal := o.DeleteFromHost
	if !r.IsLivePhoto {
		o.DeleteFromHost = false
	}
	var e error
	staleRetried := false
	for n := 0; ; n++ {
		if a == nil {
			select {
			case <-ctx.Done():
				e = ctx.Err()
			case a = <-p.transfers:
				if !r.IsLivePhoto {
					a.job = j
				}
			}
			if e != nil {
				break
			}
		}
		r.MediaKey, r.Skipped, e = uploadWorkItem(ctx, a, item, o, id, p.report)
		if errors.Is(e, errQueued) {
			a.job = nil
			p.transfers <- a
			a = nil
			p.report.ThreadStatus(ThreadStatus{WorkerID: id, Status: "queued", FileName: filepath.Base(path), FilePath: path, Message: "等待提交"})
			r.MediaKey, e = j.commit(ctx, id, path)
			if e != nil && r.MediaKey == "" && ctx.Err() == nil && !staleRetried && !r.IsLivePhoto && (errors.Is(e, errUploadTokenExpired) || (j.restored && !temporaryFailure(e) && !errors.Is(e, errRateLimited))) {
				staleRetried = true
				if j.id != "" {
					_, _ = p.db.Exec("DELETE FROM pending WHERE id=?", j.id)
				}
				j.payload = nil
				j.restored = false
				j.transferStarted = false
				j.unlock()
				p.report.ThreadStatus(ThreadStatus{WorkerID: id, Status: "uploading", FileName: filepath.Base(path), FilePath: path, Attempt: n + 2, Message: "上传凭据已过期，正在重新上传"})
				continue
			}
			break
		}
		if e == nil || r.MediaKey != "" || r.IsLivePhoto || n >= 2 || j.transferStarted || !temporaryFailure(e) || ctx.Err() != nil {
			break
		}
		j.fail()
		j.unlock()
		p.report.ThreadStatus(ThreadStatus{WorkerID: id, Status: "uploading", FileName: filepath.Base(path), FilePath: path, Attempt: n + 2, Message: "降速重试"})
		if e = j.pauseRetry(ctx, n); e != nil {
			break
		}
	}
	if r.Skipped {
		r.SkipCode = "remote-duplicate"
		r.SkipReason = "云端已存在"
	}
	if e == nil && r.MediaKey != "" && len(j.hash) > 0 {
		p.uploadedKeys.Store(hex.EncodeToString(j.hash), r.MediaKey)
	}
	if e == nil && r.MediaKey != "" && j.id != "" {
		_, e = p.db.Exec("DELETE FROM pending WHERE id=?", j.id)
		if e == nil && deleteLocal && !o.AlbumAutoMode && o.AlbumName == "" {
			removeConfirmed(path, p.report)
		}
		if e != nil {
			p.report.Warning(PreflightWarning{Code: "journal", Message: "已入库，但未能清理待提交记录"})
		}
	}
	if e != nil && r.MediaKey == "" {
		r.IsError = true
		r.Error = e
		r.ErrorMessage = e.Error()
	}
	return
}

func (m *UploadManager) runPipeline(items []UploadWorkItem, o UploadOptions, n int) {
	defer m.finish()
	report := m.reporter
	abort := func() {
		report.AlbumError(AlbumError{Error: "任务数据库或账号初始化失败，未启动上传"})
	}
	db, e := openJournal(filepath.Join(resumeDir(), "tasks.db"))
	if e != nil {
		abort()
		return
	}
	defer db.Close()
	p := &pipeline{db: db, report: report, window: flightWindow{limit: initialWindowSize(n), ceiling: n}, transfers: make(chan *Api, n), commits: make(chan *Api, n), handoff: make(chan commitTicket)}
	currentWindow.Store(int32(p.window.size()))
	defer currentWindow.Store(0)
	for range n {
		a, e := NewApi(o.Api)
		if e != nil {
			abort()
			return
		}
		p.transfers <- a
	}
	for range 1 {
		a, e := NewApi(o.Api)
		if e != nil {
			abort()
			return
		}
		p.commits <- a
	}
	albumAPIs := make([]albumWriter, 0, maxConcurrentAlbumFlushes)
	for range maxConcurrentAlbumFlushes {
		a, e := NewApi(o.Api)
		if e != nil {
			abort()
			return
		}
		albumAPIs = append(albumAPIs, a)
	}
	precheckAPIs := make([]*Api, 0, 5)
	for range 5 {
		a, e := NewApi(o.Api)
		if e != nil {
			abort()
			return
		}
		precheckAPIs = append(precheckAPIs, a)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := m.getCancelChan()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	var files, failedFiles []string
	var resultMu sync.Mutex
	for _, item := range items {
		files = append(files, uploadWorkPaths(item)...)
	}
	if e = saveSnapshot(db, o, files); e != nil {
		abort()
		return
	}
	if (o.AlbumAutoMode || o.AlbumName != "") && o.DeleteFromHost {
		o.DeleteFromHost = false
		report.Warning(PreflightWarning{Code: "scan_notice", Message: "相册任务保留本地原件以便恢复。", Paths: []string{}})
	}
	p.batches = make(chan batchEntry, n*9)
	batchCtx, stopBatch := context.WithCancel(ctx)
	drainedBatches := make(chan struct{})
	go func() { defer close(drainedBatches); p.batchLoop(batchCtx, <-p.commits) }()
	albums := newAlbumQueue()
	drained := make(chan bool, 1)
	go func() { drained <- syncAlbumsPool(ctx, db, albumAPIs, o, albums, report) }()

	recordResult := func(id int, r FileUploadResult, emitThread bool) {
		resultMu.Lock()
		if r.IsError {
			if len(r.Paths) > 0 {
				failedFiles = append(failedFiles, r.Paths...)
			} else {
				failedFiles = append(failedFiles, r.Path)
			}
		}
		resultMu.Unlock()
		if emitThread && r.IsError && ctx.Err() == nil {
			report.ThreadStatus(ThreadStatus{WorkerID: id, Status: "error", Message: r.ErrorMessage})
		}
		report.FileResult(r)
		if emitThread {
			report.ThreadStatus(ThreadStatus{WorkerID: id, Status: "idle"})
		}
		if r.MediaKey != "" && !r.IsError {
			albums.Push(r)
		}
	}

	ready, precheckDone := p.startPrecheckPool(ctx, precheckAPIs, items, o, func(r FileUploadResult) {
		recordResult(hashBatchWorkerID, r, false)
	})
	p.dispatchStream(ctx, ready, n, func(id int, prep preparedItem) FileUploadResult {
		api := <-p.transfers
		return p.executePrepared(ctx, api, prep, o, id)
	}, func(id int, r FileUploadResult) {
		recordResult(id, r, true)
	})
	<-precheckDone
	stopBatch()
	<-drainedBatches
	albums.Close()
	albumFailed := <-drained
	if !albumFailed && ctx.Err() == nil {
		if e := saveSnapshot(db, o, failedFiles); e != nil {
			report.AlbumError(AlbumError{Error: "无法更新失败任务记录"})
		}
	}
}

func removeConfirmed(path string, report UploadReporter) {
	if err := os.Remove(path); err != nil {
		report.Warning(PreflightWarning{Code: "local-cleanup-failed", Paths: []string{path}, Message: "入库已确认，但本地原件未删除"})
	}
}

func (p *pipeline) dispatch(ctx context.Context, items []UploadWorkItem, n int, work func(int, UploadWorkItem) FileUploadResult, finish func(int, FileUploadResult)) {
	type slot struct {
		id int

		result FileUploadResult
	}
	capacity := cap(p.commits)
	slots := n + capacity + 8*n
	idle := make([]slot, 0, slots)
	for i := 0; i < slots; i++ {
		idle = append(idle, slot{id: i})
	}
	done := make(chan slot, slots)
	var stages stageCounts
	var waiting []commitTicket
	queued := make(map[int]bool)
	committing := make(map[int]bool)
	active := 0
	for len(items) > 0 || active > 0 {
		for ctx.Err() == nil && (stages.canCommit(p.window.size(), capacity) || (p.batches != nil && stages.waiting > 0)) {
			ticket := waiting[0]
			waiting = waiting[1:]
			delete(queued, ticket.worker)
			committing[ticket.worker] = true
			stages.waiting--
			stages.committing++
			close(ticket.grant)
		}
		for ctx.Err() == nil && len(items) > 0 && len(idle) > 0 && stages.canStart(p.window.size(), capacity) && (p.batches == nil || stages.committing < 9*p.window.size()) {
			stages.transfers++
			s := idle[len(idle)-1]
			idle = idle[:len(idle)-1]
			item := items[0]
			items = items[1:]
			active++
			go func() {
				s.result = work(s.id, item)
				done <- s
			}()
		}
		if active == 0 {
			break
		}
		var s slot
		select {
		case ticket := <-p.handoff:
			stages.transfers--
			stages.waiting++
			queued[ticket.worker] = true
			waiting = append(waiting, ticket)
			continue
		case s = <-done:
			if committing[s.id] {
				delete(committing, s.id)
				stages.committing--
			} else if queued[s.id] {
				delete(queued, s.id)
				stages.waiting--
			} else {
				stages.transfers--
			}
		}
		active--
		finish(s.id, s.result)
		s.result = FileUploadResult{}
		idle = append(idle, s)
	}
}

func (p *pipeline) dispatchStream(ctx context.Context, in <-chan preparedItem, n int, work func(int, preparedItem) FileUploadResult, finish func(int, FileUploadResult)) {
	type slot struct {
		id     int
		result FileUploadResult
	}
	capacity := cap(p.commits)
	slots := n + capacity + 8*n
	idle := make([]slot, 0, slots)
	for i := 0; i < slots; i++ {
		idle = append(idle, slot{id: i})
	}
	done := make(chan slot, slots)
	var stages stageCounts
	var waiting []commitTicket
	queued := make(map[int]bool)
	committing := make(map[int]bool)
	active := 0
	inOpen := true
	var buffered *preparedItem

	canStartMore := func() bool {
		return ctx.Err() == nil && len(idle) > 0 && stages.canStart(p.window.size(), capacity) && (p.batches == nil || stages.committing < 9*p.window.size())
	}

	for inOpen || buffered != nil || active > 0 {
		for ctx.Err() == nil && (stages.canCommit(p.window.size(), capacity) || (p.batches != nil && stages.waiting > 0)) {
			ticket := waiting[0]
			waiting = waiting[1:]
			delete(queued, ticket.worker)
			committing[ticket.worker] = true
			stages.waiting--
			stages.committing++
			close(ticket.grant)
		}
		for canStartMore() {
			if buffered == nil {
				if !inOpen {
					break
				}
				select {
				case next, ok := <-in:
					if !ok {
						inOpen = false
						continue
					}
					buffered = &next
				default:
					goto waitEvent
				}
			}
			prep := *buffered
			buffered = nil
			stages.transfers++
			s := idle[len(idle)-1]
			idle = idle[:len(idle)-1]
			active++
			go func() {
				s.result = work(s.id, prep)
				done <- s
			}()
		}
	waitEvent:
		if active == 0 && (!inOpen && buffered == nil || ctx.Err() != nil) {
			break
		}
		var inputCh <-chan preparedItem
		if buffered == nil && inOpen && canStartMore() {
			inputCh = in
		}
		var cancelCh <-chan struct{}
		if active == 0 {
			cancelCh = ctx.Done()
		}
		var s slot
		select {
		case next, ok := <-inputCh:
			if !ok {
				inOpen = false
			} else {
				buffered = &next
			}
			continue
		case ticket := <-p.handoff:
			stages.transfers--
			stages.waiting++
			queued[ticket.worker] = true
			waiting = append(waiting, ticket)
			continue
		case s = <-done:
			if committing[s.id] {
				delete(committing, s.id)
				stages.committing--
			} else if queued[s.id] {
				delete(queued, s.id)
				stages.waiting--
			} else {
				stages.transfers--
			}
		case <-cancelCh:
			return
		}
		active--
		finish(s.id, s.result)
		s.result = FileUploadResult{}
		idle = append(idle, s)
	}
}
