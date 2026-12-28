package main

// serverchild_test.go — the macOS bundled-server layout and readiness probe
// (issue #7): the .app's GUI must locate the sibling Helpers/upcast-server
// and Resources/public exactly, and only when running from a real bundle —
// a dev binary must never spawn anything. Pure-Go tests: no exec on Linux CI.

import (
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestResolveBundleLayout(t *testing.T) {
	tests := []struct {
		name     string
		exe      string
		wantHelp string
		wantPub  string
		wantOK   bool
	}{
		{
			name:     "standard install",
			exe:      "/Applications/Upcast.app/Contents/MacOS/upcast-desktop",
			wantHelp: "/Applications/Upcast.app/Contents/Helpers/upcast-server",
			wantPub:  "/Applications/Upcast.app/Contents/Resources/public",
			wantOK:   true,
		},
		{
			name:     "non-standard location with space",
			exe:      "/Users/x/Apps/My Upcast.app/Contents/MacOS/upcast-desktop",
			wantHelp: "/Users/x/Apps/My Upcast.app/Contents/Helpers/upcast-server",
			wantPub:  "/Users/x/Apps/My Upcast.app/Contents/Resources/public",
			wantOK:   true,
		},
		{
			name:   "dev binary at repo root",
			exe:    "/tmp/upcast/desktop/upcast-desktop",
			wantOK: false,
		},
		{
			name:   "binary installed on PATH",
			exe:    "/usr/local/bin/upcast-desktop",
			wantOK: false,
		},
		{
			name:   "contents layout without MacOS dir",
			exe:    "/Applications/Upcast.app/Contents/Resources/upcast-desktop",
			wantOK: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			helper, pub, ok := resolveBundleLayout(filepath.FromSlash(tt.exe))
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if helper != filepath.FromSlash(tt.wantHelp) {
				t.Errorf("helper = %q, want %q", helper, tt.wantHelp)
			}
			if pub != filepath.FromSlash(tt.wantPub) {
				t.Errorf("publicDir = %q, want %q", pub, tt.wantPub)
			}
		})
	}
}

func TestServerReachable(t *testing.T) {
	t.Run("answering server", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		if !serverReachable(srv.URL, time.Second) {
			t.Error("serverReachable = false for a live /vs-installed server")
		}
	})
	t.Run("dead port", func(t *testing.T) {
		// A listener that immediately closes: connection refused → unreachable.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		url := "http://" + ln.Addr().String()
		ln.Close()
		if serverReachable(url, 500*time.Millisecond) {
			t.Error("serverReachable = true for a closed port")
		}
	})
}
