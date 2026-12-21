package core

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type uploadIPKey struct{}
type uploadNICKey struct{}

var nextUpload atomic.Uint64

const uploadHost = "photos.googleapis.com"

func uploadRoutes() []string {
	var routes []string
	for _, ip := range strings.Split(os.Getenv("PHOTO_UPLOAD_IPS"), ",") {
		if net.ParseIP(ip).To4() != nil {
			routes = append(routes, ip)
		}
	}
	return routes
}

// A dedicated transport prevents idle connections from another route being reused.
func routeClient(base *http.Client, ip string) (*http.Client, func()) {
	return routeClientOnNIC(base, ip, NICBinding{})
}

func routeClientOnNIC(base *http.Client, ip string, nic NICBinding) (*http.Client, func()) {
	if ip == "" && !nic.valid() {
		return base, func() {}
	}
	tr := base.Transport.(*http.Transport).Clone()
	dial := tr.DialTLSContext
	tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if ip != "" {
			ctx = context.WithValue(ctx, uploadIPKey{}, ip)
		}
		if nic.valid() {
			ctx = context.WithValue(ctx, uploadNICKey{}, nic)
		}
		return dial(ctx, network, addr)
	}
	c := *base
	c.Transport = tr
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c, tr.CloseIdleConnections
}

func resumeURL(h http.Header) string {
	u, e := url.Parse(h.Get("X-Goog-Upload-URL"))
	if e != nil || u.Scheme != "https" || u.Host != uploadHost || u.User != nil || u.Query().Get("upload_protocol") != "resumable" || u.Query().Get("upload_id") == "" {
		return ""
	}
	return u.String()
}

func queryOffset(ctx context.Context, c *http.Client, endpoint, bearer string, size int64) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("X-Goog-Upload-Command", "query")
	res, err := c.Do(req)
	if err != nil {
		return 0, fmt.Errorf("upload offset query failed")
	}
	defer res.Body.Close()
	n, err := strconv.ParseInt(res.Header.Get("X-Goog-Upload-Size-Received"), 10, 64)
	if res.StatusCode != 200 || res.Header.Get("X-Goog-Upload-Status") != "active" || err != nil || n < 0 || n >= size {
		return 0, fmt.Errorf("server did not confirm a resumable offset")
	}
	return n, nil
}

type activityReader struct {
	io.Reader
	timer    *time.Timer
	duration time.Duration
}

func (r *activityReader) Read(b []byte) (int, error) {
	n, e := r.Reader.Read(b)
	if n > 0 {
		d := r.duration
		if d == 0 {
			d = 2 * time.Minute
		}
		r.timer.Reset(d)
	}
	return n, e
}
