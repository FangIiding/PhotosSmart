//go:build cli

package main

import (
	"app/core"
	"context"
	"fmt"
	"net/http"
	"os"
	"sync"

	"app/internal/cli"
)

// gotohp-cli is built without Wails, so it is CLI only.
func main() {
	if len(os.Args) == 2 && os.Args[1] == "check-direct" {
		if os.Getenv("PHOTO_RULES") == "" {
			fmt.Println("Missing PHOTO_RULES")
			os.Exit(1)
		}
		c, e := core.NewHTTPClientWithProxy("")
		if e != nil {
			fmt.Println(e)
			os.Exit(1)
		}
		tr := c.Transport.(*http.Transport)
		failed := false
		var wg sync.WaitGroup
		var mu sync.Mutex
		for _, host := range []string{"photos.googleapis.com", "photosdata-pa.googleapis.com", "android.googleapis.com", "android.clients.google.com"} {
			wg.Go(func() {
				conn, err := tr.DialTLSContext(context.Background(), "tcp", host+":443")
				if err != nil {
					fmt.Println(host, err)
					mu.Lock()
					failed = true
					mu.Unlock()
					return
				}
				fmt.Println(host, conn.LocalAddr(), conn.RemoteAddr(), "TLS OK")
				conn.Close()
			})
		}
		wg.Wait()
		if failed {
			os.Exit(1)
		}
		return
	}
	os.Exit(cli.Run(os.Args[1:], cli.Info{
		ExecutableName: "gotohp-cli",
		HasGUI:         false,
		Version:        getAppVersion(),
	}))
}
