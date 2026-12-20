package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

var poolIPs = []string{
	"142.250.197.123", "34.144.170.27", "34.3.1.27", "142.250.73.123",
	"142.251.46.91", "142.250.198.59", "34.3.0.27", "142.251.45.155",
	"142.250.198.187", "142.250.199.251", "142.250.197.59", "142.250.198.219",
	"104.154.124.27", "142.250.197.251", "34.144.171.27", "34.153.2.27",
	"47.102.115.14", "142.250.199.91", "142.251.33.219", "142.250.71.187",
	"142.250.198.155", "142.250.197.155", "142.250.199.219", "142.250.73.91",
	"142.251.34.219", "142.250.69.187", "34.153.3.27", "172.217.192.195",
	"142.250.197.91", "104.154.125.27", "66.102.1.117", "66.102.1.81", "66.102.1.84",
}

type profile struct {
	Threads      int
	Auto, Switch bool
	Limit        float64
	RPCLimit     int
	Disabled     map[string]bool
}
type lane struct {
	IP                     string
	Active, Failures, Slow int
	KB, Test               float64
	Until                  int64
	Selected               bool
	Reason                 string
	measured               time.Time
}
type scheduler struct {
	sync.Mutex
	cfg     profile
	lanes   []*lane
	dir     string
	next    time.Time
	testing bool
	note    string
}

var smart *scheduler
var rpcIPCounter atomic.Uint64

// pickRPCIP returns a healthy, non-disabled Google IP from the top preferred lanes
// for photosdata-pa.googleapis.com, spreading metadata RPCs away from slow relay IPs.
func (p *scheduler) pickRPCIP() string {
	p.Lock()
	a := p.ranked()
	var candidates []string
	for _, l := range a {
		if l.IP == "47.102.115.14" {
			continue
		}
		candidates = append(candidates, l.IP)
		if len(candidates) >= 4 {
			break
		}
	}
	if len(candidates) == 0 && len(a) > 0 {
		candidates = append(candidates, a[0].IP)
	}
	p.Unlock()
	if len(candidates) == 0 {
		return ""
	}
	idx := rpcIPCounter.Add(1) - 1
	return candidates[idx%uint64(len(candidates))]
}

func newScheduler(dir string) *scheduler {
	p := &scheduler{dir: dir, cfg: profile{Threads: 16, Auto: true, Switch: true, Limit: 0, RPCLimit: defaultRPCLimit, Disabled: map[string]bool{"66.102.1.81": true, "66.102.1.84": true}}}
	for _, ip := range poolIPs {
		p.lanes = append(p.lanes, &lane{IP: ip})
	}
	if dir != "" {
		b, _ := os.ReadFile(filepath.Join(dir, "performance.json"))
		var c profile
		if json.Unmarshal(b, &c) == nil && validProfile(c) {
			if c.RPCLimit == 0 {
				c.RPCLimit = defaultRPCLimit
			}
			p.cfg = c
		}
	}
	setGlobalRPCLimit(p.cfg.RPCLimit)
	return p
}
func StartPerformance() error {
	if portableDir == "" {
		return errors.New("便携目录未初始化")
	}
	d := filepath.Join(portableDir, "Config")
	smart = newScheduler(d)
	go smart.recoverLoop()
	return nil
}
func validProfile(c profile) bool {
	if c.Threads != 4 && c.Threads != 8 && c.Threads != 16 && c.Threads != 32 {
		return false
	}
	if c.Disabled == nil || math.IsNaN(c.Limit) || c.Limit < 0 || c.Limit > 1000 || c.Limit > 0 && c.Limit < 0.1 {
		return false
	}
	if c.RPCLimit != 0 && (c.RPCLimit < minRPCLimit || c.RPCLimit > maxRPCLimit) {
		return false
	}
	for _, ip := range poolIPs {
		if !c.Disabled[ip] {
			return true
		}
	}
	return false
}
func (p *scheduler) ranked() []*lane {
	var a []*lane
	for _, l := range p.lanes {
		if !p.cfg.Disabled[l.IP] && l.Until == 0 {
			a = append(a, l)
		}
	}
	if p.cfg.Auto {
		sort.SliceStable(a, func(i, j int) bool {
			x, y := a[i], a[j]
			if (x.Slow >= 2) != (y.Slow >= 2) {
				return x.Slow < 2
			}
			return x.Test > y.Test
		})
	}
	return a
}
func (p *scheduler) state() string {
	p.Lock()
	defer p.Unlock()
	a := p.ranked()
	for _, l := range p.lanes {
		l.Selected = false
	}
	for _, l := range a[:min(len(a), p.cfg.Threads/2)] {
		l.Selected = true
	}
	rpc := rpcStatsFor(currentConfig().Account.Selected)
	b, _ := json.Marshal(map[string]any{"settings": p.cfg, "lanes": p.lanes, "testing": p.testing, "note": p.note, "window": currentWindow.Load(), "rpc": rpc})
	return string(b)
}
func (g *ConfigManager) NetworkState() string { return smart.state() }
func (g *ConfigManager) SaveNetwork(s string) error {
	var c profile
	if json.Unmarshal([]byte(s), &c) != nil || !validProfile(c) {
		return errors.New("至少启用一个地址，限速为 0 或 0.1–1000 MB/s，RPC 配额为 60–480 次/分")
	}
	if c.RPCLimit == 0 {
		c.RPCLimit = defaultRPCLimit
	}
	p := smart
	p.Lock()
	defer p.Unlock()
	b, _ := json.Marshal(c)
	file := filepath.Join(p.dir, "performance.json")
	if e := os.WriteFile(file+".tmp", b, 0600); e != nil {
		return e
	}
	if e := os.Rename(file+".tmp", file); e != nil {
		return e
	}
	p.cfg = c
	setGlobalRPCLimit(c.RPCLimit)
	return nil
}
func (p *scheduler) take(ctx context.Context, avoid string) (*lane, error) {
	for {
		p.Lock()
		a := p.ranked()
		if len(a) == 0 {
			p.Unlock()
			return nil, errors.New("当前没有可用线路，请复测或启用备用 IP")
		}
		var best *lane
		for _, l := range a[:min(len(a), p.cfg.Threads/2)] {
			if l.Active >= 2 || l.IP == avoid && len(a) > 1 {
				continue
			}
			if best == nil || l.Active < best.Active || l.Active == best.Active && p.cfg.Auto && l.KB > best.KB {
				best = l
			}
		}
		if best != nil {
			best.Active++
			p.Unlock()
			return best, nil
		}
		p.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}
func (p *scheduler) quarantine(l *lane, reason string) {
	l.Failures++
	l.Until = time.Now().Add(time.Minute * time.Duration(2<<min(l.Failures-1, 4))).Unix()
	l.Reason = reason
	l.Test = 0
	l.KB = 0
	p.note = l.IP + " · " + reason + "，已隔离"
}
func (p *scheduler) release(l *lane, bad bool) {
	p.Lock()
	defer p.Unlock()
	l.Active--
	if bad && l.Until == 0 && p.cfg.Switch {
		p.quarantine(l, "连接中断")
	}
}
func (p *scheduler) sample(l *lane, kb float64) {
	p.Lock()
	defer p.Unlock()
	if l.Until != 0 {
		return
	}
	l.KB = kb
	l.measured = time.Now()
	var v []float64
	for _, x := range p.lanes {
		if x.Active > 0 && time.Since(x.measured) < 25*time.Second {
			v = append(v, x.KB)
		}
	}
	if len(v) < 3 || !p.cfg.Auto {
		return
	}
	sort.Float64s(v)
	if kb < v[len(v)/2]*0.5 {
		l.Slow++
	} else {
		l.Slow = 0
	}
}
func (p *scheduler) recoverLoop() {
	for range time.Tick(15 * time.Second) {
		p.Lock()
		var ips []*lane
		if !p.testing {
			for _, l := range p.lanes {
				if !p.cfg.Disabled[l.IP] && ((l.Until > 0 && l.Until <= time.Now().Unix()) || (l.Slow >= 2 && time.Since(l.measured) > 5*time.Minute)) {
					ips = append(ips, l)
				}
			}
			if len(ips) > 0 {
				p.testing = true
			}
		}
		p.Unlock()
		if len(ips) > 0 {
			p.probe(ips, false)
		}
	}
}
func (g *ConfigManager) TestRoutes() error {
	p := smart
	p.Lock()
	defer p.Unlock()
	if p.testing {
		return errors.New("正在测速")
	}
	p.testing = true
	var ips []*lane
	for _, l := range p.lanes {
		if !p.cfg.Disabled[l.IP] {
			ips = append(ips, l)
		}
	}
	go p.probe(ips, true)
	return nil
}
func (p *scheduler) probe(ips []*lane, manual bool) {
	defer func() { p.Lock(); p.testing = false; p.Unlock() }()
	c, e := NewHTTPClientWithProxy("")
	if e != nil {
		p.Lock()
		p.note = "网卡或 rules.json 不可用"
		p.Unlock()
		return
	}
	payload := make([]byte, 256<<10)
	rand.Read(payload)
	good := 0
	for _, l := range ips {
		cl, closeIdle := routeClient(c, l.IP)
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "POST", "https://photos.googleapis.com/data/upload/uploadmedia/interactive", bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer invalid")
		req.Header.Set("Content-Type", "application/x-protobuf")
		req.Header.Set("X-Upload-Content-Length", "1")
		t := time.Now()
		res, e := cl.Do(req)
		elapsed := time.Since(t).Seconds()
		ok := false
		if res != nil {
			ok = res.StatusCode == 401 && res.Header.Get("Server") == "UploadServer"
			res.Body.Close()
		}
		cancel()
		closeIdle()
		p.Lock()
		if ok {
			l.Test = float64(len(payload)) / 1000 / elapsed
			l.Until = 0
			l.Slow = 0
			l.Reason = ""
			l.Failures = 0
			good++
		} else if e != nil || res == nil || res.StatusCode != 429 {
			p.quarantine(l, "复测未通过")
		}
		p.Unlock()
		if res != nil && res.StatusCode == 429 {
			break
		}
	}
	if manual {
		p.Lock()
		p.note = fmt.Sprintf("测速完成 · %d/%d 条通过", good, len(ips))
		p.Unlock()
	}
}

type pacedReader struct {
	io.Reader
	ctx   context.Context
	p     *scheduler
	lane  *lane
	last  time.Time
	count int
}

func (r *pacedReader) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	r.p.Lock()
	rate := r.p.cfg.Limit * 1e6
	var wait time.Duration
	if rate > 0 {
		buf = buf[:min(len(buf), max(1024, int(rate/100)), 32768)]
		now := time.Now()
		if r.p.next.Before(now) {
			r.p.next = now
		}
		wait = r.p.next.Sub(now)
		r.p.next = r.p.next.Add(time.Duration(float64(time.Second) * float64(len(buf)) / rate))
	}
	r.p.Unlock()
	if wait > 0 {
		select {
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		case <-time.After(wait):
		}
	}
	n, e := r.Reader.Read(buf)
	r.count += n
	if d := time.Since(r.last); d >= 10*time.Second {
		if rate == 0 {
			r.p.sample(r.lane, float64(r.count)/1000/d.Seconds())
		}
		r.count = 0
		r.last = time.Now()
	}
	return n, e
}
