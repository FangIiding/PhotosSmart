package core

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestModesAndQuarantine(t *testing.T) {
	for _, n := range []int{4, 8, 16, 32} {
		p := newScheduler("")
		p.cfg.Threads = n
		for range n {
			_, e := p.take(context.Background(), "")
			if e != nil {
				t.Fatal(e)
			}
		}
		for i, l := range p.lanes {
			if (i < n/2 && l.Active != 2) || (i >= n/2 && l.Active != 0) {
				t.Fatalf("bad distribution %d %d", n, i)
			}
		}
		p.release(p.lanes[0], true)
		x, e := p.take(context.Background(), p.lanes[0].IP)
		if e != nil || x.IP != p.lanes[n/2].IP || p.lanes[0].Until <= time.Now().Unix() {
			t.Fatal("no replacement")
		}
	}
}
func TestSharedPacer(t *testing.T) {
	p := newScheduler("")
	p.cfg.Limit = 0.2
	var wg sync.WaitGroup
	start := time.Now()
	for range 4 {
		wg.Go(func() {
			r := &pacedReader{Reader: bytes.NewReader(make([]byte, 20000)), ctx: context.Background(), p: p, last: time.Now()}
			n, e := io.Copy(io.Discard, r)
			if e != nil || n != 20000 {
				t.Error("read error")
			}
		})
	}
	wg.Wait()
	if time.Since(start) < 380*time.Millisecond {
		t.Error("shared limit exceeded")
	}
}
func TestRanges(t *testing.T) {
	for _, v := range []string{"bytes=1-2", "bytes=0-1000", "bytes=0--1", "other"} {
		if _, e := confirmed(http.Header{"Range": {v}}, 10); e == nil {
			t.Error(v)
		}
	}
}
func TestSlowAndPreferences(t *testing.T) {
	dir := t.TempDir()
	p := newScheduler(dir)
	for i := range 4 {
		p.lanes[i].Active = 1
		p.sample(p.lanes[i], 100)
	}
	for range 2 {
		p.sample(p.lanes[0], 10)
	}
	if p.ranked()[0] == p.lanes[0] {
		t.Fatal("not downgraded")
	}
	smart = p
	defer func() { smart = nil }()
	c := p.cfg
	c.Threads = 8
	c.Limit = 2.5
	b, _ := json.Marshal(c)
	if e := (&ConfigManager{}).SaveNetwork(string(b)); e != nil {
		t.Fatal(e)
	}
	if q := newScheduler(dir); q.cfg.Threads != 8 || q.cfg.Limit != 2.5 {
		t.Fatal("persistence")
	}
}
