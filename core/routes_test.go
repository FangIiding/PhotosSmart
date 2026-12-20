package core

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func TestInterruptedRoutes(t *testing.T) {
	for _, resume := range []bool{false, true} {

		t.Setenv("PHOTO_UPLOAD_IPS", "192.0.2.1,192.0.2.2")
		var mu sync.Mutex
		var ips, bodies []string
		ctx, cancel := context.WithCancel(context.Background())
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.Header.Get("X-Goog-Upload-Command") == "query" {
				w.Header().Set("X-Goog-Upload-Size-Received", "3")
				w.Header().Set("X-Goog-Upload-Status", "active")
				return
			}
			data, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(data))
			if len(bodies) == 2 {
				if resume && r.Header.Get("X-Goog-Upload-Offset") != "3" {
					t.Error("wrong offset")
				}
				cancel()
			}
			w.WriteHeader(503)
		}))
		tr := &http.Transport{}
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			ips = append(ips, ctx.Value(uploadIPKey{}).(string))
			mu.Unlock()
			return net.Dial("tcp", plain.Listener.Addr().String())
		}
		api := Api{client: &http.Client{Transport: tr}, authResponseCache: map[string]string{"Expiry": "4102444800", "Auth": "fake"}}
		file := filepath.Join(t.TempDir(), "sample")
		if e := os.WriteFile(file, []byte("abcdef"), 0600); e != nil {
			t.Fatal(e)
		}
		token := "sample"
		expected := []string{"abcdef", "abcdef"}
		if resume {
			token = "https://photos.googleapis.com/session?upload_protocol=resumable&upload_id=sample"
			expected[1] = "def"
		}
		_, err := api.UploadFile(ctx, file, token)
		plain.Close()
		cancel()
		if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(bodies, expected) || len(ips) < 2 || ips[0] == ips[1] {
			t.Fatalf("resume=%v: %v %v %v", resume, err, ips, bodies)
		}
	}
}
