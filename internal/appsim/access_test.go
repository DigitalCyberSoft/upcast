package appsim

// access_test.go drives the appsim client (the LAN-role client, exactly as
// the embedded PWA calls the API) against the real server mux wrapped in
// the issue #32 access gate, with the server seeing every caller as a
// non-loopback peer (a fake remote-address listener keeps the test on
// loopback while the gate believes the requests come from the LAN).
//
// Verifies the three rules end-to-end: default (not published) blocks
// read/control/manage; published allows read/control but manage still
// denies a plain LAN peer; media is always reachable.

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/server"
)

// fakeRemoteListener reports every accepted connection's remote address as
// the given LAN peer, so the server's gate sees a genuine non-loopback
// caller while the test stays hermetically on loopback. The http.Server
// trusts conn.RemoteAddr(), so spoofing here is the deterministic way to
// simulate a phone on the same network.
type fakeRemoteListener struct {
	net.Listener
	remote string
}

func (l *fakeRemoteListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return fakeRemoteConn{Conn: c, remote: l.remote}, nil
}

type fakeRemoteConn struct {
	net.Conn
	remote string
}

func (c fakeRemoteConn) RemoteAddr() net.Addr { return fakeAddr(c.remote) }

type fakeAddr string

func (a fakeAddr) Network() string { return "tcp" }
func (a fakeAddr) String() string  { return string(a) }

// gateServer builds the full MainHandler (access-gated) with canned keystone
// answers - the gate is what's under test, not the keystone handlers - and
// presents every caller as 192.168.1.50 (a LAN peer).
func gateServer(t *testing.T, publish bool) *httptest.Server {
	t.Helper()
	app := server.NewApp(nil, nil)
	app.PublishLAN = publish
	handler := app.MainHandler(func(mux *http.ServeMux) {
		for _, p := range []string{"/status", "/play", "/directories/add"} {
			p := p
			mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Write([]byte(`{"success":true}`)) //nolint:errcheck
			})
		}
	})
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener = &fakeRemoteListener{Listener: srv.Listener, remote: "192.168.1.50:40000"}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func TestAccessGateLANClient(t *testing.T) {
	ctx := context.Background()

	t.Run("default localhost-only", func(t *testing.T) {
		c := NewClient(gateServer(t, false).URL)
		if _, err := c.Status(ctx); err == nil {
			t.Fatal("read (/status) must be denied from a LAN peer by default")
		}
		if _, err := c.Play(ctx); err == nil {
			t.Fatal("control (/play) must be denied from a LAN peer by default")
		}
		if _, err := c.AddDirectory(ctx, "/media/shows", 0); err == nil {
			t.Fatal("manage (/directories/add) must be denied from a LAN peer by default")
		}
	})

	t.Run("published", func(t *testing.T) {
		c := NewClient(gateServer(t, true).URL)
		if _, err := c.Status(ctx); err != nil {
			t.Fatalf("published: read (/status) must pass, got %v", err)
		}
		if _, err := c.Play(ctx); err != nil {
			t.Fatalf("published: control (/play) must pass, got %v", err)
		}
		if _, err := c.AddDirectory(ctx, "/media/shows", 0); err == nil {
			t.Fatal("published: manage (/directories/add) must still be denied for a plain LAN peer (elevated key #39 only)")
		}
	})

	t.Run("media always reachable", func(t *testing.T) {
		srv := gateServer(t, false)
		for _, p := range []string{"/ip-check", "/clip.mp4"} {
			resp, err := http.Get(srv.URL + p)
			if err != nil {
				t.Fatalf("GET %s: %v", p, err)
			}
			resp.Body.Close()
			// /ip-check answers 200; an unknown basename falls through to a
			// 404 - the point is the gate must NOT 403 either way.
			if resp.StatusCode == http.StatusForbidden {
				t.Fatalf("media GET %s from a LAN peer must pass the gate, got 403", p)
			}
		}
	})
}
