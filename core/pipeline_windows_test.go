//go:build windows

package core

import (
	"app/generated"
	"bytes"
	"context"
	"errors"
	"google.golang.org/protobuf/proto"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWindowFeedback(t *testing.T) {
	w := flightWindow{limit: 2, ceiling: 8}
	now := time.Now()
	for i := 0; i < 100; i++ {
		w.feedback(true, now.Add(time.Duration(i)*time.Second))
	}
	if w.size() != 8 {
		t.Fatal(w.size())
	}
	now = now.Add(101 * time.Second)
	w.feedback(false, now)
	for range 50 {
		w.feedback(true, now.Add(time.Second))
	}
	if w.size() != 4 {
		t.Fatal("did not hold after failure")
	}
	for range 5 {
		w.feedback(false, now)
	}
	if w.size() != 1 {
		t.Fatal(w.size())
	}
	w.feedback(true, now.Add(6*time.Second))
	if w.size() != 2 {
		t.Fatal("did not recover")
	}
}

type albumMock struct {
	created, added int
	lost           bool
}

func (a *albumMock) CreateAlbum(_ string, keys []string) (string, error) {
	a.created++
	if a.lost {
		return "", errors.New("lost reply")
	}
	return "album-id", nil
}
func (a *albumMock) AddMediaToAlbum(id string, keys []string) error {
	if id != "album-id" {
		return errors.New("wrong album")
	}
	a.added += len(keys)
	return nil
}
func TestRecoverAlbumJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	a := &albumMock{}
	run := func(account string, keys ...string) bool {
		db, e := openJournal(path)
		if e != nil {
			t.Fatal(e)
		}
		defer db.Close()
		input := make(chan FileUploadResult, len(keys))
		for _, k := range keys {
			input <- FileUploadResult{MediaKey: k, Path: "one/photo.jpg"}
		}
		close(input)
		return syncAlbums(context.Background(), db, a, UploadOptions{AlbumAutoMode: true, Api: ApiOptions{Account: account}}, input, NopReporter{})
	}
	if run("a", "1", "2", "2") || run("a", "1", "2", "3") || a.created != 1 || a.added != 2 {
		t.Fatal(a)
	}
	a.lost = true
	if !run("b", "1") || !run("b", "1") || a.created != 2 {
		t.Fatal("unsafe replay", a)
	}
}

type simulatedCommit func(*http.Request) (*http.Response, error)

func (f simulatedCommit) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func Test409Recovery(t *testing.T) {
	db, e := openJournal(filepath.Join(t.TempDir(), "test.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	o := UploadOptions{Api: ApiOptions{Account: "a"}, DeleteFromHost: true, ForceUpload: true}
	if e = saveSnapshot(db, o, []string{"sample.jpg"}); e != nil {
		t.Fatal(e)
	}
	snap, e := readSnapshot(db, "a")
	if e != nil || snap.Options.DeleteFromHost || snap.Options.ForceUpload || len(snap.Files) != 1 {
		t.Fatal("snapshot", e)
	}
	if _, e = readSnapshot(db, "b"); e == nil {
		t.Fatal("account mixup")
	}
	commits, checks := 0, 0
	tr := simulatedCommit(func(r *http.Request) (*http.Response, error) {
		status := 409
		var body []byte
		if strings.HasSuffix(r.URL.Path, "5084965799730810217") {
			checks++
			status = 200
			body, _ = proto.Marshal(&generated.RemoteMatches{Field1: &generated.RemoteMatchesField1Type{Field2: &generated.RemoteMatchesField1TypeField2Type{Field2: &generated.RemoteMatchesField1TypeField2TypeField2Type{MediaKey: "found"}}}})
		} else {
			commits++
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	p := &pipeline{db: db, window: flightWindow{limit: 8, ceiling: 8}, report: NopReporter{}, commits: make(chan *Api, 1)}
	p.commits <- &Api{client: &http.Client{Transport: tr}, authResponseCache: map[string]string{"Expiry": "4102444800", "Auth": "test"}}
	j := &fileJob{pipeline: p, hash: []byte("test"), id: "test", payload: []byte("synthetic")}
	key, e := j.commit(context.Background(), 0, "sample.jpg")
	if e != nil || key != "found" || commits != 1 || checks != 1 || p.window.size() != 4 {
		t.Fatal(key, e, commits, checks)
	}
	j.payload = nil
	if !errors.Is(j.restore(), errQueued) || string(j.payload) != "synthetic" {
		t.Fatal("restore")
	}
	group := make([]batchEntry, 2)
	for i := range group {
		job := &fileJob{pipeline: p, hash: []byte{byte(i)}}
		api := &Api{job: job}
		_, err := api.CommitUpload(&generated.CommitToken{Field1: 1}, "sample.jpg", job.hash, 946699200)
		if err != errQueued {
			t.Fatal(err)
		}
		group[i] = batchEntry{job: job, reply: make(chan batchReply, 1)}
	}
	p.sendGroup(context.Background(), <-p.commits, group, 0)
	for _, entry := range group {
		if result := <-entry.reply; result.err != nil || result.key != "found" {
			t.Fatal(result)
		}
	}
	if commits != 2 || checks != 3 || p.window.size() != 2 {
		t.Fatal("batch failed to reconcile once", commits, checks, p.window.size())
	}
}
func TestStaggeredRetry(t *testing.T) {
	p := &pipeline{window: flightWindow{limit: 1, ceiling: 8}}
	now := time.Now()
	for i := range 4 {
		if got := p.retryAt(now); got.Sub(now) != time.Duration(i)*time.Second {
			t.Fatal(got)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !errors.Is(p.pauseRetry(ctx, 1), context.Canceled) {
		t.Fatal("retry ignored cancel")
	}
}

func TestSlowCommitDispatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p := &pipeline{window: flightWindow{limit: 16, ceiling: 16}, commits: make(chan *Api, 16), handoff: make(chan commitTicket)}
	started := make(chan int, 80)
	committing := make(chan int, 80)
	release := make(chan struct{})
	finished := make(chan int, 1)
	go func() {
		count := 0
		p.dispatch(ctx, make([]UploadWorkItem, 80), 16, func(id int, _ UploadWorkItem) FileUploadResult {
			started <- id
			ticket := commitTicket{id, make(chan struct{})}
			select {
			case p.handoff <- ticket:
			case <-ctx.Done():
				return FileUploadResult{}
			}
			select {
			case <-ticket.grant:
			case <-ctx.Done():
				return FileUploadResult{}
			}
			committing <- id
			select {
			case <-release:
			case <-ctx.Done():
			}
			return FileUploadResult{}
		}, func(int, FileUploadResult) { count++ })
		finished <- count
	}()
	for range 16 {
		select {
		case <-committing:
		case <-ctx.Done():
			t.Fatal("commits stalled")
		}
	}
	for range 80 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("slow commits blocked transfers")
		}
	}
	select {
	case <-committing:
		t.Fatal("commit cap exceeded")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case count := <-finished:
		if count != 80 {
			t.Fatal(count)
		}
	case <-ctx.Done():
		t.Fatal("queue did not drain")
	}
}
