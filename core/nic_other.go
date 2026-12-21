//go:build !windows

package core

import "net"

// NICBinding identifies a local IPv4 network interface for outbound socket binding.
type NICBinding struct {
	Name  string
	Index int
	IP    net.IP
}

func (b NICBinding) valid() bool {
	return b.Index > 0 && b.IP != nil && b.IP.To4() != nil
}

// NICInfo describes a discovered physical/tethered IPv4 interface and its live transfer stats.
type NICInfo struct {
	Name    string  `json:"name"`
	IP      string  `json:"ip"`
	Index   int     `json:"index"`
	Active  int     `json:"active"`
	SpeedKB float64 `json:"speedKB"`
	Bytes   int64   `json:"bytes"`
	Enabled bool    `json:"enabled"`
	Online  bool    `json:"online"`
}

func discoverIPv4NICs() []NICBinding { return nil }

func bindDialerToNIC(d *net.Dialer, nic NICBinding) {
	if nic.valid() {
		d.LocalAddr = &net.TCPAddr{IP: nic.IP.To4()}
	}
}
