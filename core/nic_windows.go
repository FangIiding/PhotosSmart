//go:build windows

package core

import (
	"math/bits"
	"net"
	"strings"
	"syscall"
	"unsafe"
)

const (
	winIPProtoIP   = 0
	winIPUnicastIf = 31
)

var (
	ws2_32DLL     = syscall.NewLazyDLL("ws2_32.dll")
	procSetsockop = ws2_32DLL.NewProc("setsockopt")
)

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

func isVirtualOrVPNInterface(name string, ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		// Clash / Mihomo / Sing-box TUN fake-ip range 198.18.0.0/15
		if v4[0] == 198 && (v4[1] == 18 || v4[1] == 19) {
			return true
		}
	}
	lower := strings.ToLower(name)
	for _, kw := range []string{
		"vethernet", "hyper-v", "vmware", "virtualbox", "vbox",
		"tailscale", "zerotier", "wireguard", "wintun",
		"meta", "mihomo", "clash", "sing-box", "singbox",
		"loopback", "wsl", "docker", "radmin", "hamachi",
		"tap-windows", "openvpn", "npcap", "teredo", "isatap",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// discoverIPv4NICs enumerates online non-virtual IPv4 interfaces suitable for direct upload.
func discoverIPv4NICs() []NICBinding {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []NICBinding
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() || v4.IsUnspecified() {
				continue
			}
			if isVirtualOrVPNInterface(ifc.Name, v4) {
				continue
			}
			out = append(out, NICBinding{
				Name:  ifc.Name,
				Index: ifc.Index,
				IP:    append(net.IP(nil), v4...),
			})
			break
		}
	}
	return out
}

// bindDialerToNIC pins a Windows IPv4 TCP socket to the specified interface via
// LocalAddr + IP_UNICAST_IF (interface index in network byte order).
func bindDialerToNIC(d *net.Dialer, nic NICBinding) {
	if !nic.valid() {
		return
	}
	d.LocalAddr = &net.TCPAddr{IP: nic.IP.To4()}
	ifIndex := nic.Index
	d.Control = func(network, address string, c syscall.RawConn) error {
		var sockErr error
		if err := c.Control(func(fd uintptr) {
			idxNet := bits.ReverseBytes32(uint32(ifIndex))
			_, _, e1 := syscall.Syscall6(
				procSetsockop.Addr(),
				5,
				fd,
				uintptr(winIPProtoIP),
				uintptr(winIPUnicastIf),
				uintptr(unsafe.Pointer(&idxNet)),
				unsafe.Sizeof(idxNet),
				0,
			)
			if e1 != 0 {
				sockErr = e1
			}
		}); err != nil {
			return err
		}
		return sockErr
	}
}
