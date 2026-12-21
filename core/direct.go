package core

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

type mapping struct{ sni, ip string }

func parseMappings(data []byte) (map[string]mapping, error) {
	var rows [][3]json.RawMessage
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, err
	}
	result := map[string]mapping{}
	for _, r := range rows {
		var hosts []string
		var sni, ip string
		if json.Unmarshal(r[0], &hosts) != nil || json.Unmarshal(r[1], &sni) != nil || json.Unmarshal(r[2], &ip) != nil || net.ParseIP(ip).To4() == nil || sni == "" {
			return nil, fmt.Errorf("expected [[domains],SNI,IPv4]")
		}
		for _, h := range hosts {
			result[h] = mapping{sni, ip}
		}
	}
	return result, nil
}

// Direct mode skips HTTP proxies. Windows chooses the outgoing interface.
func configureDirect(t *http.Transport) error {
	if portableDir == "" && os.Getenv("PHOTO_RULES") == "" && os.Getenv("PHOTO_UPLOAD_IPS") == "" {
		return nil
	}
	var err error
	var rules map[string]mapping
	if portableDir != "" {
		rules, err = parseMappings(portableRules)
		if err != nil {
			return err
		}
	} else if path := os.Getenv("PHOTO_RULES"); path != "" {
		data, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		rules, err = parseMappings(data)
		if err != nil {
			return err
		}
	}
	d := net.Dialer{Timeout: 15 * time.Second}
	t.Proxy = nil
	t.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, fmt.Errorf("HTTPS required") }
	t.DialTLSContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		host, port, e := net.SplitHostPort(addr)
		if e != nil {
			return nil, e
		}
		target, sni := host, host
		if rule, ok := rules[host]; ok {
			target, sni = rule.ip, rule.sni
		}
		if ip, ok := ctx.Value(uploadIPKey{}).(string); ok && host == uploadHost {
			target, sni = ip, host
		}
		localDialer := d
		if nic, ok := ctx.Value(uploadNICKey{}).(NICBinding); ok && nic.valid() && host == uploadHost {
			bindDialerToNIC(&localDialer, nic)
		}
		cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: sni, VerifyConnection: func(cs tls.ConnectionState) error {
			return cs.PeerCertificates[0].VerifyHostname(host)
		}}
		dial := tls.Dialer{NetDialer: &localDialer, Config: cfg}
		ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		return dial.DialContext(ctx, "tcp4", net.JoinHostPort(target, port))
	}
	t.TLSClientConfig.InsecureSkipVerify = false
	return nil
}
