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
	"time"
)

var poolIPs = []string{
	"142.250.197.123", "34.144.170.27", "34.3.1.27", "142.250.73.123",
	"142.251.46.91", "142.250.198.59", "34.3.0.27", "142.251.45.155",
	"142.250.198.187", "142.250.199.251", "142.250.197.59", "142.250.198.219",
	"104.154.124.27", "142.250.197.251", "34.144.171.27", "34.153.2.27",
	"142.250.199.91", "142.251.33.219", "142.250.71.187",
	"142.250.198.155", "142.250.197.155", "142.250.199.219", "142.250.73.91",
	"142.251.34.219", "142.250.69.187", "34.153.3.27", "172.217.192.195",
	"142.250.197.91", "104.154.125.27", "66.102.1.117",
	"47.102.115.14", "66.102.1.81", "66.102.1.84",
}

type profile struct {
	Threads      int
	Auto, Switch bool
	Limit        float64
	RPCLimit     int
	NICs         []string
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
type nicStat struct {
	binding     NICBinding
	active      int
	bytesTotal  int64
	winBytes    int64
	winStart    time.Time
	speedKB     float64
	peakTotalKB float64
	lastActive  time.Time
	pairActive  map[string]int
	pairUntil   map[string]int64
	pairFail    map[string]int
}

type scheduler struct {
	sync.Mutex
	cfg          profile
	lanes        []*lane
	dir          string
	next         time.Time
	testing      bool
	note         string
	discoverFn   func() []NICBinding
	discovered   []NICBinding
	lastDiscover time.Time
	nicStats     map[string]*nicStat
	sysStat      nicStat
	nicCursor    uint64
}

var smart *scheduler

func newScheduler(dir string) *scheduler {
	p := &scheduler{
		dir:        dir,
		cfg:        profile{Threads: 16, Auto: true, Switch: true, Limit: 0, RPCLimit: defaultRPCLimit, Disabled: map[string]bool{"47.102.115.14": true, "66.102.1.81": true, "66.102.1.84": true}},
		discoverFn: discoverIPv4NICs,
		nicStats:   map[string]*nicStat{},
		sysStat:    nicStat{winStart: time.Now()},
	}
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

func (p *scheduler) ensureNICStatLocked(b NICBinding) *nicStat {
	if p.nicStats == nil {
		p.nicStats = map[string]*nicStat{}
	}
	ns, ok := p.nicStats[b.Name]
	if !ok {
		ns = &nicStat{
			binding:    b,
			winStart:   time.Now(),
			pairActive: map[string]int{},
			pairUntil:  map[string]int64{},
			pairFail:   map[string]int{},
		}
		p.nicStats[b.Name] = ns
	} else {
		ns.binding = b
	}
	return ns
}

func (p *scheduler) refreshNICsLocked(force bool) {
	if p.discoverFn == nil {
		p.discoverFn = discoverIPv4NICs
	}
	if !force && !p.lastDiscover.IsZero() && time.Since(p.lastDiscover) < 3*time.Second {
		return
	}
	p.discovered = p.discoverFn()
	p.lastDiscover = time.Now()
	for _, b := range p.discovered {
		p.ensureNICStatLocked(b)
	}
}

func (p *scheduler) selectedOnlineNICsLocked() []*nicStat {
	if len(p.cfg.NICs) == 0 {
		return nil
	}
	p.refreshNICsLocked(false)
	online := make(map[string]NICBinding, len(p.discovered))
	for _, b := range p.discovered {
		online[b.Name] = b
	}
	var out []*nicStat
	seen := map[string]bool{}
	for _, name := range p.cfg.NICs {
		if seen[name] {
			continue
		}
		seen[name] = true
		if b, ok := online[name]; ok {
			out = append(out, p.ensureNICStatLocked(b))
		}
	}
	return out
}

func (p *scheduler) nicSnapshotLocked() []NICInfo {
	p.refreshNICsLocked(false)
	enabled := map[string]bool{}
	for _, name := range p.cfg.NICs {
		enabled[name] = true
	}
	now := time.Now()
	onlineMap := map[string]NICBinding{}
	out := make([]NICInfo, 0, len(p.discovered)+len(p.cfg.NICs))
	for _, b := range p.discovered {
		onlineMap[b.Name] = b
		ns := p.ensureNICStatLocked(b)
		speed := ns.speedKB
		if ns.active == 0 && now.Sub(ns.lastActive) > 3*time.Second {
			speed = 0
		}
		out = append(out, NICInfo{
			Name:    b.Name,
			IP:      b.IP.String(),
			Index:   b.Index,
			Active:  ns.active,
			SpeedKB: speed,
			Bytes:   ns.bytesTotal,
			Enabled: enabled[b.Name],
			Online:  true,
		})
	}
	// Also list any saved-but-currently-offline NIC so the user can see or uncheck it.
	for _, name := range p.cfg.NICs {
		if _, ok := onlineMap[name]; ok {
			continue
		}
		var totalBytes int64
		if ns, ok := p.nicStats[name]; ok {
			totalBytes = ns.bytesTotal
		}
		out = append(out, NICInfo{
			Name:    name,
			Bytes:   totalBytes,
			Enabled: true,
			Online:  false,
		})
	}
	return out
}

func (p *scheduler) recordNICBytes(nic NICBinding, n int) {
	if n <= 0 {
		return
	}
	p.Lock()
	var ns *nicStat
	if nic.valid() {
		ns = p.ensureNICStatLocked(nic)
	} else {
		ns = &p.sysStat
	}
	now := time.Now()
	ns.bytesTotal += int64(n)
	ns.winBytes += int64(n)
	ns.lastActive = now
	if ns.winStart.IsZero() {
		ns.winStart = now
	}
	if d := now.Sub(ns.winStart); d >= 1500*time.Millisecond {
		speed := float64(ns.winBytes) / 1000.0 / d.Seconds()
		ns.speedKB = speed
		if speed > ns.peakTotalKB {
			ns.peakTotalKB = speed
		}
		ns.winBytes = 0
		ns.winStart = now
	}
	p.Unlock()
}

// shouldSwitchSlowChunk decides after completing a full 16 MiB chunk whether the
// current lane is abnormally slow relative to observed total bandwidth and active
// concurrency on the same NIC/route. Disabled when a global rate limit is set.
func (p *scheduler) shouldSwitchSlowChunk(l *lane, nic NICBinding, chunkKB float64) bool {
	p.Lock()
	defer p.Unlock()
	if !p.cfg.Switch || p.cfg.Limit > 0 || chunkKB <= 0 {
		return false
	}
	var active int
	var totalKB, peakKB float64
	if nic.valid() {
		ns := p.ensureNICStatLocked(nic)
		active = max(1, ns.active)
		totalKB = ns.speedKB
		peakKB = ns.peakTotalKB
	} else {
		for _, x := range p.lanes {
			active += x.Active
		}
		active = max(1, active)
		totalKB = p.sysStat.speedKB
		peakKB = p.sysStat.peakTotalKB
	}
	if totalKB < chunkKB {
		totalKB = chunkKB
	}
	if peakKB < totalKB {
		peakKB = totalKB
	}

	if active >= 3 {
		// Multi-file concurrency: judge against per-connection share of live total throughput.
		avgKB := totalKB / float64(active)
		if avgKB > 0 && chunkKB < avgKB*0.4 {
			l.Slow++
			return true
		}
		return false
	}

	// Low concurrency (1-2 tail files): switch only if this NIC/route previously proved
	// higher total capacity, is currently underutilized, and this chunk is far below share.
	if peakKB <= 0 {
		return false
	}
	expectedFloor := min(peakKB/float64(active)*0.25, 1000.0)
	if totalKB < peakKB*0.6 && chunkKB < expectedFloor {
		l.Slow++
		return true
	}
	return false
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
	nics := p.nicSnapshotLocked()
	b, _ := json.Marshal(map[string]any{"settings": p.cfg, "lanes": p.lanes, "testing": p.testing, "note": p.note, "window": currentWindow.Load(), "rpc": rpc, "nics": nics})
	return string(b)
}
func (g *ConfigManager) NetworkState() string { return smart.state() }
func (g *ConfigManager) RefreshNICs() string {
	smart.Lock()
	smart.refreshNICsLocked(true)
	smart.Unlock()
	return smart.state()
}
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
	l, _, err := p.takeOnNIC(ctx, avoid, "")
	return l, err
}

func (p *scheduler) takeOnNIC(ctx context.Context, avoidIP, avoidNIC string) (*lane, NICBinding, error) {
	for {
		p.Lock()
		a := p.ranked()
		if len(a) == 0 {
			p.Unlock()
			return nil, NICBinding{}, errors.New("当前没有可用线路，请复测或启用备用 IP")
		}
		nics := p.selectedOnlineNICsLocked()
		if len(nics) == 0 {
			var best *lane
			for _, l := range a[:min(len(a), p.cfg.Threads/2)] {
				if l.Active >= 2 || l.IP == avoidIP && len(a) > 1 {
					continue
				}
				if best == nil || l.Active < best.Active || l.Active == best.Active && p.cfg.Auto && l.KB > best.KB {
					best = l
				}
			}
			if best != nil {
				best.Active++
				p.Unlock()
				return best, NICBinding{}, nil
			}
		} else {
			nowUnix := time.Now().Unix()
			// Order NICs so we prefer an alternate NIC on retry and balance active count across NICs.
			ordered := make([]*nicStat, len(nics))
			copy(ordered, nics)
			cursor := p.nicCursor
			sort.SliceStable(ordered, func(i, j int) bool {
				ni, nj := ordered[i], ordered[j]
				if avoidNIC != "" && len(ordered) > 1 {
					ai := ni.binding.Name == avoidNIC
					aj := nj.binding.Name == avoidNIC
					if ai != aj {
						return !ai
					}
				}
				if ni.active != nj.active {
					return ni.active < nj.active
				}
				return ((uint64(i) + cursor) % uint64(len(ordered))) < ((uint64(j) + cursor) % uint64(len(ordered)))
			})

			topN := min(len(a), max(1, p.cfg.Threads/2))
			for _, ns := range ordered {
				var best *lane
				bestActive := 0
				for _, l := range a[:topN] {
					if ns.pairUntil[l.IP] > nowUnix {
						continue
					}
					pa := ns.pairActive[l.IP]
					if pa >= 2 || (l.IP == avoidIP && ns.binding.Name == avoidNIC && len(a) > 1) {
						continue
					}
					if best == nil || pa < bestActive || (pa == bestActive && p.cfg.Auto && l.KB > best.KB) {
						best = l
						bestActive = pa
					}
				}
				if best != nil {
					best.Active++
					ns.active++
					ns.pairActive[best.IP]++
					p.nicCursor++
					b := ns.binding
					p.Unlock()
					return best, b, nil
				}
			}
		}
		p.Unlock()
		select {
		case <-ctx.Done():
			return nil, NICBinding{}, ctx.Err()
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
	p.releaseOnNIC(l, NICBinding{}, bad)
}

func (p *scheduler) releaseOnNIC(l *lane, nic NICBinding, bad bool) {
	p.Lock()
	defer p.Unlock()
	if l.Active > 0 {
		l.Active--
	}
	if nic.valid() {
		ns := p.ensureNICStatLocked(nic)
		if ns.active > 0 {
			ns.active--
		}
		if ns.pairActive[l.IP] > 0 {
			ns.pairActive[l.IP]--
		}
		if bad && p.cfg.Switch {
			ns.pairFail[l.IP]++
			ns.pairUntil[l.IP] = time.Now().Add(time.Minute * time.Duration(2<<min(ns.pairFail[l.IP]-1, 4))).Unix()
			p.note = fmt.Sprintf("[%s] %s · 连接中断，已切线隔离", nic.Name, l.IP)
		} else if !bad {
			ns.pairFail[l.IP] = 0
		}
		return
	}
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
	nic   NICBinding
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
	if n > 0 {
		r.p.recordNICBytes(r.nic, n)
	}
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
