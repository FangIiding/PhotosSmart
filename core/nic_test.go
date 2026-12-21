package core

import (
	"context"
	"encoding/json"
	"net"
	"runtime"
	"testing"
)

func TestDualNICLoadBalancingAndPerNICQuarantine(t *testing.T) {
	wired := NICBinding{Name: "NIC-Wired", Index: 18, IP: net.ParseIP("10.10.0.10").To4()}
	hotspot := NICBinding{Name: "NIC-Hotspot", Index: 19, IP: net.ParseIP("10.20.0.5").To4()}

	p := newScheduler("")
	online := []NICBinding{wired, hotspot}
	p.discoverFn = func() []NICBinding { return online }
	p.cfg.Threads = 16
	p.cfg.NICs = []string{wired.Name, hotspot.Name}

	type held struct {
		l   *lane
		nic NICBinding
	}
	var taken []held
	counts := map[string]int{}
	for i := 0; i < 16; i++ {
		l, nic, err := p.takeOnNIC(context.Background(), "", "")
		if err != nil {
			t.Fatalf("takeOnNIC %d failed: %v", i, err)
		}
		if !nic.valid() {
			t.Fatalf("expected bound NIC, got %+v", nic)
		}
		counts[nic.Name]++
		taken = append(taken, held{l: l, nic: nic})
	}
	if counts[wired.Name] != 8 || counts[hotspot.Name] != 8 {
		t.Fatalf("expected balanced 8/8 across dual NICs, got %+v", counts)
	}

	// Release all cleanly
	for _, h := range taken {
		p.releaseOnNIC(h.l, h.nic, false)
	}

	// Fail one IP on hotspot -> must quarantine ONLY on hotspot, NOT on wired, and failover to wired
	l1, nic1, err := p.takeOnNIC(context.Background(), "", wired.Name) // avoid wired -> picks hotspot
	if err != nil || nic1.Name != hotspot.Name {
		t.Fatalf("expected hotspot, got nic=%+v err=%v", nic1, err)
	}
	p.releaseOnNIC(l1, nic1, true)

	// Retry avoiding hotspot -> must switch to wired and still be able to use l1.IP on wired
	l2, nic2, err := p.takeOnNIC(context.Background(), l1.IP, hotspot.Name)
	if err != nil || nic2.Name != wired.Name {
		t.Fatalf("expected failover to wired, got nic=%+v err=%v", nic2, err)
	}
	p.releaseOnNIC(l2, nic2, false)
	if l1.Until != 0 {
		t.Fatalf("hotspot failure must not globally quarantine lane %s", l1.IP)
	}

	// Simulate unplugging hotspot -> seamlessly falls back to wired
	online = []NICBinding{wired}
	p.Lock()
	p.refreshNICsLocked(true)
	p.Unlock()
	l3, nic3, err := p.takeOnNIC(context.Background(), "", "")
	if err != nil || nic3.Name != wired.Name {
		t.Fatalf("expected fallback to wired after hotspot offline, got nic=%+v err=%v", nic3, err)
	}
	p.releaseOnNIC(l3, nic3, false)
}

func TestDualNICPersistenceAndBytesAccounting(t *testing.T) {
	dir := t.TempDir()
	wired := NICBinding{Name: "NIC-Wired", Index: 18, IP: net.ParseIP("10.10.0.10").To4()}
	hotspot := NICBinding{Name: "NIC-Hotspot", Index: 19, IP: net.ParseIP("10.20.0.5").To4()}

	p := newScheduler(dir)
	p.discoverFn = func() []NICBinding { return []NICBinding{wired, hotspot} }
	prevSmart := smart
	smart = p
	defer func() { smart = prevSmart }()

	cfg := p.cfg
	cfg.NICs = []string{wired.Name, hotspot.Name}
	raw, _ := json.Marshal(cfg)
	if err := (&ConfigManager{}).SaveNetwork(string(raw)); err != nil {
		t.Fatalf("SaveNetwork failed: %v", err)
	}

	reloaded := newScheduler(dir)
	if len(reloaded.cfg.NICs) != 2 || reloaded.cfg.NICs[0] != wired.Name || reloaded.cfg.NICs[1] != hotspot.Name {
		t.Fatalf("NICs did not persist: %+v", reloaded.cfg.NICs)
	}

	p.recordNICBytes(wired, 1024*512)
	p.recordNICBytes(hotspot, 1024*1024)
	p.Lock()
	snaps := p.nicSnapshotLocked()
	p.Unlock()
	byName := map[string]NICInfo{}
	for _, s := range snaps {
		byName[s.Name] = s
	}
	if byName[wired.Name].Bytes != 1024*512 || byName[hotspot.Name].Bytes != 1024*1024 {
		t.Fatalf("unexpected NIC byte accounting: %+v", byName)
	}
	if !byName[wired.Name].Enabled || !byName[hotspot.Name].Enabled {
		t.Fatalf("expected both NICs enabled in snapshot: %+v", byName)
	}
}

func TestVirtualNICFiltering(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only virtual adapter filter")
	}
	allowed := []struct {
		name string
		ip   string
	}{
		{"Ethernet-Test", "10.10.0.10"},
		{"WLAN", "10.20.0.5"},
		{"Apple Mobile Device Ethernet", "10.20.0.2"},
		{"以太网", "10.0.0.5"},
	}
	for _, tc := range allowed {
		if isVirtualOrVPNInterface(tc.name, net.ParseIP(tc.ip)) {
			t.Fatalf("physical/tethered NIC incorrectly filtered: %s (%s)", tc.name, tc.ip)
		}
	}
	blocked := []struct {
		name string
		ip   string
	}{
		{"Meta", "198.18.0.1"},
		{"Clash-TUN", "198.18.0.2"},
		{"vEthernet (WSL)", "172.25.16.1"},
		{"Tailscale", "100.64.0.1"},
		{"VMware Network Adapter VMnet8", "10.80.0.1"},
	}
	for _, tc := range blocked {
		if !isVirtualOrVPNInterface(tc.name, net.ParseIP(tc.ip)) {
			t.Fatalf("virtual/VPN NIC should be filtered: %s (%s)", tc.name, tc.ip)
		}
	}
}

func TestBandwidthAwareSlowChunkSwitch(t *testing.T) {
	p := newScheduler("")
	if !p.cfg.Disabled["47.102.115.14"] {
		t.Fatal("expected 47.102.115.14 to be default-disabled in bulk upload body pool")
	}

	// Case 1: 32-way concurrency saturating 60 Mbps (7500 KB/s total -> 234 KB/s avg/conn)
	// Normal 230 KB/s connection MUST NOT switch; broken 50 KB/s connection MUST switch.
	for i := 0; i < 16; i++ {
		p.lanes[i].Active = 2
	}
	p.sysStat.speedKB = 7500
	p.sysStat.peakTotalKB = 7500
	if p.shouldSwitchSlowChunk(p.lanes[0], NICBinding{}, 230) {
		t.Fatal("must NOT switch a normal 230 KB/s lane during saturated 32-way concurrency")
	}
	if !p.shouldSwitchSlowChunk(p.lanes[0], NICBinding{}, 50) {
		t.Fatal("expected broken 50 KB/s lane (< 0.4 * 234 KB/s) to switch during 32-way concurrency")
	}

	// Case 2: Tail single big file (1 active) when NIC previously hit 6500 KB/s peak
	for i := range p.lanes {
		p.lanes[i].Active = 0
	}
	p.lanes[0].Active = 1
	p.sysStat.speedKB = 200
	p.sysStat.peakTotalKB = 6500
	if !p.shouldSwitchSlowChunk(p.lanes[0], NICBinding{}, 200) {
		t.Fatal("expected tail file stuck at 200 KB/s (vs 6500 KB/s peak) to switch")
	}
	p.sysStat.speedKB = 2200
	if p.shouldSwitchSlowChunk(p.lanes[0], NICBinding{}, 2200) {
		t.Fatal("must NOT switch a fast 2200 KB/s single-file lane")
	}

	// Case 3: Slow 10 Mbps ISP (peak 1200 KB/s, single file running at 800 KB/s -> >= 60% of peak)
	p.sysStat.speedKB = 800
	p.sysStat.peakTotalKB = 1200
	if p.shouldSwitchSlowChunk(p.lanes[0], NICBinding{}, 800) {
		t.Fatal("must NOT switch when single file already uses >= 60% of slow ISP peak")
	}

	// Case 4: User enabled global bandwidth limit -> slow-switch disabled
	p.sysStat.speedKB = 200
	p.sysStat.peakTotalKB = 6500
	p.cfg.Limit = 1.0
	if p.shouldSwitchSlowChunk(p.lanes[0], NICBinding{}, 200) {
		t.Fatal("must NOT trigger slow-chunk switch when global Limit > 0")
	}
}
