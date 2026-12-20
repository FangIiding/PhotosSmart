package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	albumFlushBatchSize       = AlbumBatchSize // 500 items per AddMediaToAlbum RPC
	maxConcurrentAlbumFlushes = 3
)

// albumQueue is an unbounded non-blocking FIFO queue so slow album RPCs never
// backpressure or freeze the upload dispatcher or batch pre-checker.
type albumQueue struct {
	mu     sync.Mutex
	items  []FileUploadResult
	closed bool
	wake   chan struct{}
}

func newAlbumQueue() *albumQueue {
	return &albumQueue{wake: make(chan struct{}, 1)}
}

func (q *albumQueue) Push(r FileUploadResult) {
	q.mu.Lock()
	if !q.closed {
		q.items = append(q.items, r)
	}
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *albumQueue) Close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *albumQueue) Drain() ([]FileUploadResult, bool) {
	q.mu.Lock()
	out := q.items
	q.items = nil
	closed := q.closed
	q.mu.Unlock()
	return out, closed
}

func openJournal(path string) (*sql.DB, error) {
	db, e := sql.Open("sqlite", path)
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	_, e = db.Exec(`
 PRAGMA journal_mode=WAL;
 PRAGMA synchronous=FULL;
 CREATE TABLE IF NOT EXISTS snapshot(account TEXT PRIMARY KEY,data BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS pending(id TEXT PRIMARY KEY,payload BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS albums(id TEXT PRIMARY KEY,remote BLOB);
 CREATE TABLE IF NOT EXISTS members(groupid TEXT, media TEXT, album TEXT, confirmed INTEGER, PRIMARY KEY(groupid,media));
 CREATE INDEX IF NOT EXISTS album_state ON members(album,confirmed);`)
	if e != nil {
		db.Close()
		return nil, e
	}
	return db, nil
}

type albumWriter interface {
	CreateAlbum(string, []string) (string, error)
	AddMediaToAlbum(string, []string) error
}

type albumContextWriter interface {
	CreateAlbumContext(context.Context, string, []string) (string, error)
	AddMediaToAlbumContext(context.Context, string, []string) error
}
type albumBatch struct {
	group, name string
	keys        []string
	known       map[string]bool
	count       int
	blocked     bool
	flushing    bool
}

var errUnconfirmed = errors.New("相册写入结果待确认，已停止重复请求")

func (b *albumBatch) reportProgress(report UploadReporter, name string, part int) {
	inPart := max(0, b.count-part*AlbumLimit)
	report.AlbumProgress(AlbumStatus{
		AlbumName:  name,
		ItemsAdded: inPart,
		TotalItems: inPart + len(b.keys),
		IsComplete: false,
	})
}

func flushAlbumSlice(ctx context.Context, db *sql.DB, api albumWriter, group, baseName string, baseCount int, keys []string, pendingAfter int, report UploadReporter) (int, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	part := baseCount / AlbumLimit
	name := baseName
	explicit := IsAlbumKey(name)
	if explicit && part > 0 {
		return 0, errors.New("指定相册达到本地分册上限")
	}
	if part > 0 {
		name = fmt.Sprintf("%s (%d)", name, part+1)
	}
	id := taskID(group, fmt.Sprint(part))
	var enc []byte
	err := db.QueryRow("SELECT remote FROM albums WHERE id=?", id).Scan(&enc)
	create := errors.Is(err, sql.ErrNoRows) && !explicit
	remote := ""
	if explicit {
		remote = name
	} else if !create {
		if err != nil {
			return 0, err
		}
		if len(enc) == 0 {
			return 0, errUnconfirmed
		}
		data, e := protectSession(enc, false)
		if e != nil {
			return 0, e
		}
		remote = string(data)
	}

	inPart := max(0, baseCount-part*AlbumLimit)
	report.AlbumProgress(AlbumStatus{
		AlbumName:  name,
		ItemsAdded: inPart,
		TotalItems: inPart + len(keys) + pendingAfter,
		IsComplete: false,
	})

	tx, e := db.Begin()
	if e != nil {
		return 0, e
	}
	if create {
		_, e = tx.Exec("INSERT INTO albums(id) VALUES(?)", id)
	}
	for _, key := range keys {
		if e != nil {
			break
		}
		_, e = tx.Exec("INSERT OR IGNORE INTO members VALUES(?,?,?,0)", group, taskID(group, key), id)
	}
	if e != nil {
		tx.Rollback()
		return 0, e
	}
	if e = tx.Commit(); e != nil {
		return 0, e
	}
	if create {
		if ctxAPI, ok := api.(albumContextWriter); ok {
			remote, e = ctxAPI.CreateAlbumContext(ctx, name, keys)
		} else {
			remote, e = api.CreateAlbum(name, keys)
		}
		if e == nil && remote != "" {
			enc, e = protectSession([]byte(remote), true)
		}
	} else {
		e = addMediaToConfirmedAlbum(ctx, api, remote, keys)
	}
	if errors.Is(e, errRPCNotDispatched) || (!create && e != nil) {
		txRollback, rerr := db.Begin()
		if rerr == nil {
			_, _ = txRollback.Exec("DELETE FROM members WHERE album=? AND confirmed=0", id)
			if create {
				_, _ = txRollback.Exec("DELETE FROM albums WHERE id=? AND remote IS NULL", id)
			}
			_ = txRollback.Commit()
		}
		return 0, e
	}
	if e != nil || remote == "" {
		return 0, errUnconfirmed
	}
	tx, e = db.Begin()
	if e != nil {
		return 0, e
	}
	if create {
		_, e = tx.Exec("UPDATE albums SET remote=? WHERE id=?", enc, id)
	}
	if e == nil {
		_, e = tx.Exec("UPDATE members SET confirmed=1 WHERE album=? AND confirmed=0", id)
	}
	if e != nil {
		tx.Rollback()
		return 0, e
	}
	if e = tx.Commit(); e != nil {
		return 0, e
	}
	newInPart := inPart + len(keys)
	report.AlbumComplete(AlbumStatus{
		AlbumName:  name,
		ItemsAdded: newInPart,
		TotalItems: newInPart + pendingAfter,
		IsComplete: pendingAfter == 0,
	})
	return len(keys), nil
}

func (b *albumBatch) flush(ctx context.Context, db *sql.DB, api albumWriter, report UploadReporter) error {
	if len(b.keys) == 0 || b.blocked {
		return nil
	}
	for len(b.keys) > 0 {
		n := min(len(b.keys), albumFlushBatchSize, AlbumLimit-b.count%AlbumLimit)
		keys := b.keys[:n]
		added, err := flushAlbumSlice(ctx, db, api, b.group, b.name, b.count, keys, len(b.keys)-n, report)
		if err != nil {
			return err
		}
		b.count += added
		b.keys = b.keys[n:]
		for _, k := range keys {
			delete(b.known, k)
		}
	}
	return nil
}

func addMediaToConfirmedAlbum(ctx context.Context, api albumWriter, remote string, keys []string) error {
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx != nil && ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errRPCNotDispatched, ctx.Err())
		}
		if attempt > 0 {
			if errors.Is(lastErr, errRateLimited) {
				if realAPI, ok := api.(*Api); ok {
					if err := realAPI.waitRPCCooldown(ctx); err != nil {
						return fmt.Errorf("%w: %w", errRPCNotDispatched, err)
					}
				}
			} else {
				delay := time.Duration(1<<uint(attempt-1)) * time.Second
				t := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					t.Stop()
					return fmt.Errorf("%w: %w", errRPCNotDispatched, ctx.Err())
				case <-t.C:
				}
			}
		}
		var err error
		if ctxAPI, ok := api.(albumContextWriter); ok {
			err = ctxAPI.AddMediaToAlbumContext(ctx, remote, keys)
		} else {
			err = api.AddMediaToAlbum(remote, keys)
		}
		if err == nil {
			return nil
		}
		lastErr = err
		if errors.Is(err, errRPCNotDispatched) || !isRetryableAlbumError(err) {
			return err
		}
	}
	return lastErr
}

func syncAlbums(ctx context.Context, db *sql.DB, api albumWriter, o UploadOptions, in <-chan FileUploadResult, r UploadReporter) (failed bool) {
	q := newAlbumQueue()
	go func() {
		defer q.Close()
		for res := range in {
			q.Push(res)
		}
	}()
	return syncAlbumsPool(ctx, db, []albumWriter{api}, o, q, r)
}

func syncAlbumsPool(ctx context.Context, db *sql.DB, apis []albumWriter, o UploadOptions, q *albumQueue, r UploadReporter) (failed bool) {
	if len(apis) == 0 {
		return false
	}
	maxWorkers := min(maxConcurrentAlbumFlushes, len(apis))
	apiPool := make(chan albumWriter, len(apis))
	for _, a := range apis {
		apiPool <- a
	}

	type flushDoneMsg struct {
		batch *albumBatch
		keys  []string
		added int
		err   error
	}
	flushDone := make(chan flushDoneMsg, maxWorkers+4)
	inFlight := 0

	groups := map[string]*albumBatch{}
	dirty := map[*albumBatch]bool{}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()

	fail := func(b *albumBatch, e error) {
		failed = true
		b.blocked = true
		delete(dirty, b)
		msg := "相册任务记录异常，已暂停该相册"
		if errors.Is(e, errUnconfirmed) {
			msg = e.Error()
		} else if e != nil {
			msg = e.Error()
		}
		r.AlbumError(AlbumError{AlbumName: b.name, Error: msg})
		r.Warning(PreflightWarning{
			Code:    "album-paused",
			Message: fmt.Sprintf("相册「%s」已暂停：%s", b.name, msg),
			Paths:   []string{},
		})
	}

	tryLaunchFlush := func(b *albumBatch) bool {
		if ctx.Err() != nil || b.blocked || b.flushing || len(b.keys) == 0 || inFlight >= maxWorkers {
			return false
		}
		api := <-apiPool
		delete(dirty, b)
		b.flushing = true
		inFlight++
		n := min(len(b.keys), albumFlushBatchSize, AlbumLimit-b.count%AlbumLimit)
		keys := append([]string(nil), b.keys[:n]...)
		baseCount := b.count
		pendingAfter := len(b.keys) - n
		go func() {
			defer func() { apiPool <- api }()
			added, err := flushAlbumSlice(ctx, db, api, b.group, b.name, baseCount, keys, pendingAfter, r)
			flushDone <- flushDoneMsg{batch: b, keys: keys, added: added, err: err}
		}()
		return true
	}

	launchDirty := func(forceAll bool) {
		for b := range dirty {
			if inFlight >= maxWorkers {
				break
			}
			if !forceAll && b.count > 0 && len(b.keys) < albumFlushBatchSize {
				continue
			}
			tryLaunchFlush(b)
		}
	}

	ingest := func(result FileUploadResult) {
		if ctx.Err() != nil {
			return
		}
		name := strings.TrimSpace(o.AlbumName)
		identity := "manual:" + name
		if o.AlbumAutoMode {
			dir, e := filepath.Abs(filepath.Dir(result.Path))
			if e != nil {
				failed = true
				r.AlbumError(AlbumError{Error: "无法确定所属目录"})
				return
			}
			name = filepath.Base(dir)
			identity = "auto:" + strings.ToLower(dir)
		}
		if name == "" {
			return
		}
		group := taskID(o.Api.Account, identity)
		b := groups[group]
		if b == nil {
			b = &albumBatch{group: group, name: name, known: map[string]bool{}}
			groups[group] = b
			explicit := IsAlbumKey(name)
			var uncertainCreate int
			if !explicit {
				e := db.QueryRow(`
					SELECT count(*) FROM members m
					LEFT JOIN albums a ON a.id = m.album
					WHERE m.groupid=? AND m.confirmed=0 AND (a.remote IS NULL OR length(a.remote)=0)`, group).Scan(&uncertainCreate)
				if e != nil {
					fail(b, e)
					return
				}
				if uncertainCreate > 0 {
					fail(b, errUnconfirmed)
					return
				}
			}
			if _, e := db.Exec("DELETE FROM members WHERE groupid=? AND confirmed=0", group); e != nil {
				fail(b, e)
				return
			}
			if e := db.QueryRow("SELECT count(*) FROM members WHERE groupid=? AND confirmed=1", group).Scan(&b.count); e != nil {
				fail(b, e)
				return
			}
			if b.count > 0 {
				part := max(0, (b.count-1)/AlbumLimit)
				displayName := b.name
				if part > 0 {
					displayName = fmt.Sprintf("%s (%d)", b.name, part+1)
				}
				inPart := b.count - part*AlbumLimit
				r.AlbumComplete(AlbumStatus{
					AlbumName:  displayName,
					ItemsAdded: inPart,
					TotalItems: inPart,
					IsComplete: true,
				})
			}
		}
		key := result.MediaKey
		if b.blocked || b.known[key] {
			return
		}
		var present int
		e := db.QueryRow("SELECT EXISTS(SELECT 1 FROM members WHERE groupid=? AND media=? AND confirmed=1)", group, taskID(group, key)).Scan(&present)
		if e != nil {
			fail(b, e)
			return
		}
		if present != 0 {
			return
		}
		b.keys = append(b.keys, key)
		b.known[key] = true
		dirty[b] = true
		if b.count == 0 || len(b.keys) >= albumFlushBatchSize {
			tryLaunchFlush(b)
		} else if len(b.keys) == 1 || len(b.keys)%25 == 0 {
			part := b.count / AlbumLimit
			displayName := b.name
			if part > 0 {
				displayName = fmt.Sprintf("%s (%d)", b.name, part+1)
			}
			b.reportProgress(r, displayName, part)
		}
	}

	queueClosed := false
	for {
		if items, closed := q.Drain(); len(items) > 0 || closed {
			for _, item := range items {
				ingest(item)
			}
			if closed {
				queueClosed = true
			}
		}

		if queueClosed {
			launchDirty(true)
			if inFlight == 0 && (len(dirty) == 0 || ctx.Err() != nil) {
				return
			}
		} else {
			launchDirty(false)
		}

		select {
		case <-q.wake:
		case <-tick.C:
			launchDirty(true)
		case msg := <-flushDone:
			inFlight--
			b := msg.batch
			b.flushing = false
			if msg.err != nil {
				if !errors.Is(msg.err, errRPCNotDispatched) && ctx.Err() == nil {
					fail(b, msg.err)
				}
			} else {
				b.count += msg.added
				if len(b.keys) >= len(msg.keys) {
					b.keys = b.keys[len(msg.keys):]
				} else {
					b.keys = nil
				}
				for _, k := range msg.keys {
					delete(b.known, k)
				}
				if len(b.keys) > 0 {
					dirty[b] = true
				}
			}
		}
	}
}
