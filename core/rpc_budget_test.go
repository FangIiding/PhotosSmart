package core

import (
	"app/generated"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

type fakeWaiter struct {
	until time.Time
	ch    chan struct{}
}

type fakeRPCClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*fakeWaiter
}

func newFakeRPCClock(start time.Time) *fakeRPCClock {
	return &fakeRPCClock{now: start}
}

func (c *fakeRPCClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeRPCClock) Wait(ctx context.Context, until time.Time) error {
	c.mu.Lock()
	if !until.After(c.now) {
		c.mu.Unlock()
		return ctx.Err()
	}
	w := &fakeWaiter{until: until, ch: make(chan struct{})}
	c.waiters = append(c.waiters, w)
	c.mu.Unlock()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.ch:
		return nil
	}
}

func (c *fakeRPCClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	remaining := c.waiters[:0]
	for _, w := range c.waiters {
		if !w.until.After(now) {
			close(w.ch)
		} else {
			remaining = append(remaining, w)
		}
	}
	c.waiters = remaining
	c.mu.Unlock()
}

func (c *fakeRPCClock) WaiterCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

type mockRoundTripper func(*http.Request) (*http.Response, error)

func (f mockRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newTestRPCAPI(b *rpcBudget, rt http.RoundTripper) *Api {
	return &Api{
		account:           "synthetic@example.com",
		rpc:               b,
		client:            &http.Client{Transport: rt},
		authResponseCache: map[string]string{"Auth": "synthetic-token", "Expiry": "9999999999"},
	}
}

func okHashResponse(mediaKey string) *http.Response {
	var body []byte
	if mediaKey != "" {
		body, _ = proto.Marshal(&generated.RemoteMatches{
			Field1: &generated.RemoteMatchesField1Type{
				Field2: &generated.RemoteMatchesField1TypeField2Type{
					Field2: &generated.RemoteMatchesField1TypeField2TypeField2Type{MediaKey: mediaKey},
				},
			},
		})
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func TestRPCBudgetRollingWindowAnd32Workers(t *testing.T) {
	clk := newFakeRPCClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	budget := newRPCBudget(40, clk) // 30 for rpcCheck, 10 reserved for commit/album

	var mu sync.Mutex
	var dispatched []time.Time
	var commitCount atomic.Int32
	var checkCount atomic.Int32

	api := newTestRPCAPI(budget, mockRoundTripper(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		dispatched = append(dispatched, clk.Now())
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "5084965799730810217") {
			checkCount.Add(1)
			return okHashResponse(""), nil
		}
		commitCount.Add(1)
		reply, _ := proto.Marshal(&generated.CreateMediaItemsResponse{
			Item: []*generated.CreateMediaItemResponseItem{{ResultItem: &generated.CreateMediaItemResult{MediaKey: "k-1"}}},
		})
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(reply))}, nil
	}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	// 32 concurrent hash-check workers each making 3 checks (96 total checks)
	for w := 0; w < 32; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				if _, err := api.FindRemoteMediaByHashContext(ctx, []byte(fmt.Sprintf("h-%d-%d", id, i))); err != nil {
					t.Errorf("check failed: %v", err)
					return
				}
			}
		}(w)
	}
	// Concurrent commit requests sharing the same account budget
	for c := 0; c < 15; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := api.commitBody(ctx, []byte("synthetic")); err != nil {
				t.Errorf("commit failed: %v", err)
			}
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			goto finished
		default:
			if clk.WaiterCount() > 0 {
				clk.Advance(250 * time.Millisecond)
			} else {
				time.Sleep(100 * time.Microsecond)
			}
		}
	}
	cancel()
	<-done
	t.Fatalf("timed out waiting for 32 workers: checks=%d commits=%d", checkCount.Load(), commitCount.Load())

finished:
	if checkCount.Load() != 96 || commitCount.Load() != 15 {
		t.Fatalf("unexpected counts: checks=%d commits=%d", checkCount.Load(), commitCount.Load())
	}

	// Assert: in EVERY rolling 60-second window, total RPCs <= 40
	mu.Lock()
	defer mu.Unlock()
	for i := range dispatched {
		windowEnd := dispatched[i].Add(60 * time.Second)
		inWindow := 0
		for j := i; j < len(dispatched) && dispatched[j].Before(windowEnd); j++ {
			inWindow++
		}
		if inWindow > 40 {
			t.Fatalf("rolling 60s window exceeded limit: %d > 40 starting at %v", inWindow, dispatched[i])
		}
	}
}

func TestRPCBudgetReserveProtectsCommitAndAlbum(t *testing.T) {
	clk := newFakeRPCClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	budget := newRPCBudget(20, clk) // 18 for check, 2 reserved (10%) for commit/album

	for i := 0; i < 18; i++ {
		if i > 0 {
			clk.Advance(3334 * time.Millisecond) // 60s / 18 = 3.3333s; 17*3.334s = 56.678s < 60s
		}
		if _, err := budget.acquire(context.Background(), rpcCheck); err != nil {
			t.Fatalf("check %d failed: %v", i, err)
		}
	}
	// Now 18 stamps are in the rolling window (t=0..56.678s), nextCheck=60.01s.
	// A 19th rpcCheck must block, whereas rpcCommit and rpcAlbum MUST still get the 2 reserved slots!
	checkCtx, checkCancel := context.WithCancel(context.Background())
	checkDone := make(chan error, 1)
	go func() {
		_, err := budget.acquire(checkCtx, rpcCheck)
		checkDone <- err
	}()
	for i := 0; i < 50 && clk.WaiterCount() == 0; i++ {
		time.Sleep(time.Millisecond)
	}
	if clk.WaiterCount() == 0 {
		t.Fatal("expected 19th rpcCheck to wait for reserve/window")
	}

	// Commit and Album should succeed immediately using reserved slots!
	if _, err := budget.acquire(context.Background(), rpcCommit); err != nil {
		t.Fatalf("commit should use reserved quota: %v", err)
	}
	clk.Advance(3001 * time.Millisecond) // t=59.679s (< 60s, oldest stamp at t=0 still in window; gap 60/20=3s)
	if _, err := budget.acquire(context.Background(), rpcAlbum); err != nil {
		t.Fatalf("album should use reserved quota: %v", err)
	}

	checkCancel()
	if err := <-checkDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled check, got %v", err)
	}
}

func TestRPCBudget429RetryAfterSanitizationAndRecovery(t *testing.T) {
	clk := newFakeRPCClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	budget := newRPCBudget(100, clk)
	budget.recoverEvery = 3

	var attempts atomic.Int32
	var callTimes []time.Time
	var mu sync.Mutex

	api := newTestRPCAPI(budget, mockRoundTripper(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		callTimes = append(callTimes, clk.Now())
		mu.Unlock()
		n := attempts.Add(1)
		if n == 1 {
			h := make(http.Header)
			h.Set("Retry-After", "25")
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     h,
				Body:       io.NopCloser(bytes.NewReader([]byte("\x00\x01RATE_LIMIT_EXCEEDED user=secret@example.com project_number:123456789012"))),
			}, nil
		}
		return okHashResponse("media-ok"), nil
	}))

	resultCh := make(chan struct {
		key string
		err error
	}, 1)
	go func() {
		k, err := api.FindRemoteMediaByHashContext(context.Background(), []byte("hash-1"))
		resultCh <- struct {
			key string
			err error
		}{k, err}
	}()

	// Wait until the retry goroutine enters the 25s Retry-After cooldown
	for i := 0; i < 100 && clk.WaiterCount() == 0; i++ {
		time.Sleep(time.Millisecond)
	}
	clk.Advance(24 * time.Second)
	runtime.Gosched()
	if attempts.Load() != 1 {
		t.Fatalf("retried before Retry-After elapsed: attempts=%d", attempts.Load())
	}
	st := budget.stats()
	if st.Effective >= 100 || st.RateLimits != 1 || st.CooldownUntil == 0 {
		t.Fatalf("expected reduced effective cap and active cooldown: %+v", st)
	}

	// Advance past 25s -> retry fires and succeeds
	clk.Advance(2 * time.Second)
	res := <-resultCh
	if res.err != nil || res.key != "media-ok" {
		t.Fatalf("expected retry success, got key=%q err=%v", res.key, res.err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts.Load())
	}

	// Sustained successes gradually recover effective limit back to 100
	for i := 0; i < 12; i++ {
		clk.Advance(2 * time.Second)
		if _, err := api.FindRemoteMediaByHashContext(context.Background(), []byte("hash-ok")); err != nil {
			t.Fatalf("recovery check failed: %v", err)
		}
	}
	if got := budget.stats().Effective; got != 100 {
		t.Fatalf("expected effective limit to recover to 100, got %d", got)
	}

	// Verify persistent 429 error is sanitized (no raw binary, email, or project number)
	always429 := newTestRPCAPI(newRPCBudget(100, clk), mockRoundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader([]byte("\x00\x02secret@example.com 6439526531001121323"))),
		}, nil
	}))
	always429.rpc.baseCooldown = time.Millisecond
	always429.rpc.maxCooldown = time.Millisecond
	errCh := make(chan error, 1)
	go func() {
		_, err := always429.FindRemoteMediaByHashContext(context.Background(), []byte("h"))
		errCh <- err
	}()
	for i := 0; i < 200; i++ {
		select {
		case err := <-errCh:
			if !errors.Is(err, errRateLimited) {
				t.Fatalf("expected errRateLimited, got %v", err)
			}
			msg := err.Error()
			if strings.Contains(msg, "secret@example.com") || strings.Contains(msg, "6439526531001121323") || strings.Contains(msg, "\x00") {
				t.Fatalf("error leaked raw response data: %q", msg)
			}
			return
		default:
			clk.Advance(5 * time.Second)
			time.Sleep(time.Millisecond)
		}
	}
	t.Fatal("timed out waiting for sanitized 429 error")
}

func TestRPCBudgetSendGroup429WaitsBeforeLookupAndNeverMarksUnconfirmed(t *testing.T) {
	clk := newFakeRPCClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	budget := newRPCBudget(30, clk)
	budget.baseCooldown = 20 * time.Second

	var commitTime time.Time
	var firstLookupTime time.Time
	var lookupCount atomic.Int32
	var mu sync.Mutex

	api := newTestRPCAPI(budget, mockRoundTripper(func(r *http.Request) (*http.Response, error) {
		now := clk.Now()
		if strings.HasSuffix(r.URL.Path, "5084965799730810217") {
			mu.Lock()
			if firstLookupTime.IsZero() {
				firstLookupTime = now
			}
			mu.Unlock()
			lookupCount.Add(1)
			// Return 429 on lookup too -> items remain unconfirmed!
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"2"}},
				Body:       io.NopCloser(strings.NewReader("quota exceeded")),
			}, nil
		}
		mu.Lock()
		commitTime = now
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": {"20"}},
			Body:       io.NopCloser(strings.NewReader("quota exceeded")),
		}, nil
	}))

	p := &pipeline{
		window: flightWindow{limit: 8, ceiling: 16},
		report: NopReporter{},
	}

	group := make([]batchEntry, 4)
	for i := range group {
		job := &fileJob{hash: []byte(fmt.Sprintf("item-%d", i))}
		tmp := &Api{job: job, useQuota: true}
		_, _ = tmp.CommitUpload(&generated.CommitToken{Field1: 1, Field2: []byte("tok")}, fmt.Sprintf("f-%d.jpg", i), job.hash, 946699200)
		group[i] = batchEntry{job: job, worker: i, path: fmt.Sprintf("f-%d.jpg", i), reply: make(chan batchReply, 1)}
	}

	done := make(chan struct{})
	go func() {
		p.sendGroup(context.Background(), api, group, 0)
		close(done)
	}()

	// Drive fake clock forward cleanly as waiters park
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			goto checked
		default:
			if clk.WaiterCount() > 0 {
				clk.Advance(time.Second)
			} else {
				time.Sleep(100 * time.Microsecond)
			}
		}
	}
	t.Fatal("sendGroup did not finish")

checked:
	mu.Lock()
	gap := firstLookupTime.Sub(commitTime)
	mu.Unlock()
	if gap < 20*time.Second {
		t.Fatalf("sendGroup started lookup before Retry-After cooldown elapsed: gap=%v", gap)
	}
	if lookupCount.Load() == 0 {
		t.Fatal("expected reconciliation lookups after cooldown")
	}
	for i, entry := range group {
		reply := <-entry.reply
		if reply.key != "" || reply.err == nil {
			t.Fatalf("item %d unconfirmed but marked success: key=%q err=%v", i, reply.key, reply.err)
		}
	}
}

func TestRPCBudgetCancelWakesAllWaitersImmediately(t *testing.T) {
	clk := newFakeRPCClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	budget := newRPCBudget(100, clk)
	// Enter a 60s shared cooldown
	budget.onRateLimit(clk.Now(), 60*time.Second)

	api := newTestRPCAPI(budget, mockRoundTripper(func(r *http.Request) (*http.Response, error) {
		t.Error("HTTP request should not be dispatched during cooldown after cancel")
		return okHashResponse(""), nil
	}))

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	errs := make(chan error, 33)

	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, err := api.FindRemoteMediaByHashContext(ctx, []byte(fmt.Sprintf("c-%d", id)))
			errs <- err
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := api.CreateAlbumContext(ctx, "test-album", []string{"k1"})
		errs <- err
	}()

	// Wait until all 33 goroutines are parked in the cooldown waiter list
	for i := 0; i < 200 && budget.stats().Waiting < 33; i++ {
		time.Sleep(time.Millisecond)
	}
	if got := budget.stats().Waiting; got != 33 {
		t.Fatalf("expected 33 waiting goroutines, got %d", got)
	}

	// Cancel context without advancing fake clock -> all 33 must wake immediately!
	cancel()
	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("waiters did not wake promptly on context cancellation")
	}
	close(errs)
	for err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	}
	if got := budget.stats().Waiting; got != 0 {
		t.Fatalf("expected 0 waiting after cancel, got %d", got)
	}
}

func TestRPCBudgetMultiAccountIsolation(t *testing.T) {
	acctA := "isolation-a-" + fmt.Sprint(time.Now().UnixNano()) + "@example.com"
	acctB := "isolation-b-" + fmt.Sprint(time.Now().UnixNano()) + "@example.com"
	bA := rpcBudgetFor(acctA)
	bB := rpcBudgetFor(acctB)
	if bA == bB {
		t.Fatal("different accounts must not share the same rpcBudget")
	}

	// Put account A into 60s cooldown
	bA.onRateLimit(time.Now(), 60*time.Second)
	if bA.stats().CooldownUntil == 0 {
		t.Fatal("account A should be in cooldown")
	}
	if bB.stats().CooldownUntil != 0 {
		t.Fatal("account B should not be affected by account A cooldown")
	}

	// Account B must acquire immediately
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := bB.acquire(ctx, rpcCheck); err != nil {
		t.Fatalf("account B blocked by account A: %v", err)
	}
}

func TestHTTPClientPreservesTransportForRouteClient(t *testing.T) {
	client, err := NewHTTPClientWithProxy("")
	if err != nil {
		t.Fatalf("NewHTTPClientWithProxy failed: %v", err)
	}
	if _, ok := client.Transport.(*http.Transport); !ok {
		t.Fatalf("expected *http.Transport for routes.go compatibility, got %T", client.Transport)
	}
	routed, cleanup := routeClient(client, "142.250.197.123")
	defer cleanup()
	if routed == nil || routed.Transport == nil {
		t.Fatal("routeClient returned nil client/transport")
	}
}

func TestLargeScale100kDispatchAndSnapshotRecovery(t *testing.T) {
	const total = 100_000
	items := make([]UploadWorkItem, total)
	paths := make([]string, total)
	for i := 0; i < total; i++ {
		p := fmt.Sprintf("synthetic/batch-%03d/img-%06d.jpg", i/1000, i)
		paths[i] = p
		items[i] = UploadWorkItem{Kind: UploadWorkSingle, Single: &SingleMedia{Path: p}}
	}

	// 1. Dispatch 100k items through pipeline.dispatch and verify bounded concurrency & zero loss
	p := &pipeline{
		window:  flightWindow{limit: 32, ceiling: 32},
		commits: make(chan *Api, 1),
		handoff: make(chan commitTicket),
	}
	var processed atomic.Int64
	var inFlight atomic.Int64
	var maxInFlight atomic.Int64

	p.dispatch(context.Background(), items, 32, func(id int, item UploadWorkItem) FileUploadResult {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		inFlight.Add(-1)
		return FileUploadResult{Path: item.Single.Path, MediaKey: "k"}
	}, func(id int, r FileUploadResult) {
		if !r.IsError && r.MediaKey == "k" {
			processed.Add(1)
		}
	})

	if processed.Load() != total {
		t.Fatalf("processed %d != %d", processed.Load(), total)
	}
	if maxInFlight.Load() > 32 {
		t.Fatalf("concurrency exceeded window: max=%d", maxInFlight.Load())
	}

	// 2. Crash recovery snapshot persistence for 100k paths
	if runtime.GOOS == "windows" {
		db, err := openJournal(filepath.Join(t.TempDir(), "scale.db"))
		if err != nil {
			t.Fatalf("openJournal failed: %v", err)
		}
		defer db.Close()

		opts := UploadOptions{
			Api:            ApiOptions{Account: "scale@example.com"},
			DeleteFromHost: true,
			ForceUpload:    true,
			AlbumAutoMode:  true,
		}
		if err := saveSnapshot(db, opts, paths); err != nil {
			t.Fatalf("saveSnapshot(100k) failed: %v", err)
		}
		snap, err := readSnapshot(db, "scale@example.com")
		if err != nil {
			t.Fatalf("readSnapshot(100k) failed: %v", err)
		}
		if len(snap.Files) != total {
			t.Fatalf("recovered %d files, want %d", len(snap.Files), total)
		}
		if snap.Options.DeleteFromHost || snap.Options.ForceUpload {
			t.Fatal("recovery snapshot must disable DeleteFromHost and ForceUpload")
		}
	}
}

type captureAlbumReporter struct {
	NopReporter
	mu        sync.Mutex
	progress  []AlbumStatus
	complete  []AlbumStatus
	warnings  []PreflightWarning
	albumErrs []AlbumError
}

func (r *captureAlbumReporter) AlbumProgress(s AlbumStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.progress = append(r.progress, s)
}
func (r *captureAlbumReporter) AlbumComplete(s AlbumStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.complete = append(r.complete, s)
}
func (r *captureAlbumReporter) Warning(w PreflightWarning) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warnings = append(r.warnings, w)
}
func (r *captureAlbumReporter) AlbumError(e AlbumError) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.albumErrs = append(r.albumErrs, e)
}

type flakyAddAlbumMock struct {
	created      int
	addCalls     int
	failFirstAdd bool
	addedKeys    []string
}

func (m *flakyAddAlbumMock) CreateAlbum(_ string, keys []string) (string, error) {
	m.created++
	m.addedKeys = append(m.addedKeys, keys...)
	return "AF1QipConfirmedAlbum", nil
}
func (m *flakyAddAlbumMock) AddMediaToAlbum(id string, keys []string) error {
	m.addCalls++
	if id != "AF1QipConfirmedAlbum" {
		return fmt.Errorf("unexpected album id %s", id)
	}
	if m.failFirstAdd && m.addCalls == 1 {
		return classifyHTTPStatus(http.StatusTooManyRequests, 0)
	}
	m.addedKeys = append(m.addedKeys, keys...)
	return nil
}

func TestAlbumJournalAutoUnlocksConfirmedAlbumAfterAddFailure(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("uses Windows DPAPI session protection")
	}
	dbPath := filepath.Join(t.TempDir(), "album-unlock.db")
	db, err := openJournal(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock := &flakyAddAlbumMock{failFirstAdd: true}
	reporter := &captureAlbumReporter{}
	opts := UploadOptions{AlbumAutoMode: true, Api: ApiOptions{Account: "unlock@example.com"}}
	samplePath := filepath.Join(t.TempDir(), "albumA", "p1.jpg")

	// Run 1: create album with k1, then simulate legacy v0.12.0 leaving k2 with confirmed=0 on the confirmed album.
	in1 := make(chan FileUploadResult, 1)
	in1 <- FileUploadResult{MediaKey: "k1", Path: samplePath}
	close(in1)
	if failed := syncAlbums(context.Background(), db, mock, opts, in1, reporter); failed {
		t.Fatal("initial album creation failed")
	}
	if mock.created != 1 {
		t.Fatalf("expected 1 created album, got %d", mock.created)
	}

	// Manually inject a legacy confirmed=0 row for k2 against the already-created album
	absDir, _ := filepath.Abs(filepath.Dir(samplePath))
	group := taskID("unlock@example.com", "auto:"+strings.ToLower(absDir))
	albumRowID := taskID(group, "0")
	if _, err := db.Exec("INSERT INTO members VALUES(?,?,?,0)", group, taskID(group, "k2"), albumRowID); err != nil {
		t.Fatal(err)
	}

	// Run 2 (resume): k1 is already confirmed (skipped), k2 (previously confirmed=0) and k3 are added to the SAME album!
	// First AddMediaToAlbum returns 429 and retries cleanly.
	reporter2 := &captureAlbumReporter{}
	in2 := make(chan FileUploadResult, 3)
	in2 <- FileUploadResult{MediaKey: "k1", Path: samplePath}
	in2 <- FileUploadResult{MediaKey: "k2", Path: samplePath}
	in2 <- FileUploadResult{MediaKey: "k3", Path: samplePath}
	close(in2)
	if failed := syncAlbums(context.Background(), db, mock, opts, in2, reporter2); failed {
		t.Fatalf("resumed album sync should auto-unlock and retry cleanly, errs=%+v", reporter2.albumErrs)
	}
	if mock.created != 1 {
		t.Fatalf("must NOT create duplicate album, created=%d", mock.created)
	}
	if mock.addCalls != 2 {
		t.Fatalf("expected 1 failed 429 attempt + 1 retry success, addCalls=%d", mock.addCalls)
	}
	if len(reporter2.progress) == 0 || len(reporter2.complete) == 0 {
		t.Fatalf("expected live AlbumProgress and AlbumComplete updates: progress=%d complete=%d", len(reporter2.progress), len(reporter2.complete))
	}
	lastComplete := reporter2.complete[len(reporter2.complete)-1]
	if lastComplete.ItemsAdded != 3 {
		t.Fatalf("expected 3 confirmed items in album, got %+v", lastComplete)
	}
}

func TestAlbumJournalStillBlocksUnconfirmedCreateWithWarning(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("uses Windows DPAPI session protection")
	}
	dbPath := filepath.Join(t.TempDir(), "album-create-block.db")
	db, err := openJournal(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	samplePath := filepath.Join(t.TempDir(), "albumB", "p1.jpg")
	absDir, _ := filepath.Abs(filepath.Dir(samplePath))
	group := taskID("createblock@example.com", "auto:"+strings.ToLower(absDir))
	albumRowID := taskID(group, "0")
	// Simulate CreateAlbum crash before remote ID returned: albums.remote IS NULL, members.confirmed = 0
	if _, err := db.Exec("INSERT INTO albums(id, remote) VALUES(?, NULL)", albumRowID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO members VALUES(?,?,?,0)", group, taskID(group, "k1"), albumRowID); err != nil {
		t.Fatal(err)
	}

	mock := &flakyAddAlbumMock{}
	reporter := &captureAlbumReporter{}
	opts := UploadOptions{AlbumAutoMode: true, Api: ApiOptions{Account: "createblock@example.com"}}
	in := make(chan FileUploadResult, 1)
	in <- FileUploadResult{MediaKey: "k1", Path: samplePath}
	close(in)
	if failed := syncAlbums(context.Background(), db, mock, opts, in, reporter); !failed {
		t.Fatal("expected unconfirmed CreateAlbum to remain safely blocked")
	}
	if mock.created != 0 {
		t.Fatalf("must NOT replay unconfirmed CreateAlbum, created=%d", mock.created)
	}
	if len(reporter.warnings) == 0 || reporter.warnings[0].Code != "album-paused" {
		t.Fatalf("expected persistent album-paused warning, got %+v", reporter.warnings)
	}
}
