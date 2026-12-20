package core

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestDirectMode(t *testing.T) {
	m, e := parseMappings([]byte(`[[["photos.googleapis.com"],"photos.googleapis.com","192.0.2.1"]]`))
	if e != nil || m["photos.googleapis.com"].ip != "192.0.2.1" {
		t.Fatal(e)
	}
	if _, e := parseMappings([]byte(`[[["x"],"x","bad"]]`)); e == nil {
		t.Fatal("bad ip")
	}
	path := filepath.Join(t.TempDir(), "rules.json")
	if err := os.WriteFile(path, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PHOTO_RULES", path)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	for _, newClient := range []func(string) (*http.Client, error){NewHTTPClientWithProxy, newGoogleAuthHTTPClient} {
		client, e := newClient("http://127.0.0.1:1")
		if e != nil {
			t.Fatal(e)
		}
		tr := client.Transport.(*http.Transport)
		if tr.Proxy != nil || tr.DialTLSContext == nil || tr.TLSClientConfig.InsecureSkipVerify {
			t.Fatal("unsafe transport")
		}
		if _, e := tr.DialContext(context.Background(), "tcp", "localhost:80"); e == nil {
			t.Fatal("plaintext")
		}
	}
}
