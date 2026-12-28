package session_test

// rtc_test.go verifies the WebRTC wiring (issue #49 milestone 1): the
// manager constructs the RTC surface only when config.WebRTC is set
// (default off), and the keystone /rtc/* routes surface it.

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/server"
	"github.com/DigitalCyberSoft/upcast/internal/session"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// newRTCEnv boots a manager with WebRTC enabled and returns the HTTP handler.
func newRTCEnv(t *testing.T, webrtc bool) (*session.Manager, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		st.Close()
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	cfg := config.Config{
		Version:      "test",
		Port:         port,
		CompatPort:   freePort(t),
		DataDir:      dir,
		FFmpegPath:   "ffmpeg",
		FFprobePath:  "ffprobe",
		CastReceiver: "CC1AD845",
		WebRTC:       webrtc,
	}
	mgr, err := session.NewManager(cfg, st, noopReg{})
	if err != nil {
		st.Close()
		t.Fatalf("session.NewManager: %v", err)
	}
	t.Cleanup(func() {
		mgr.Close()
		st.Close()
	})
	app := server.NewApp(mgr.ResolveMedia, nil)
	return mgr, app.MainHandler(mgr.Keystone().RegisterRoutes)
}

func TestManagerRTCDefaultOff(t *testing.T) {
	mgr, _ := newRTCEnv(t, false)
	if mgr.RTC() != nil {
		t.Fatal("RTC surface constructed with WebRTC off")
	}
}

func TestManagerRTCWiredWhenEnabled(t *testing.T) {
	mgr, mux := newRTCEnv(t, true)
	if mgr.RTC() == nil {
		t.Fatal("RTC surface not constructed with WebRTC on")
	}
	if mgr.Keystone().RTC == nil {
		t.Fatal("keystone RTC not wired")
	}

	// /rtc/config answers from the live surface (default STUN exposure). The
	// access gate (issue #32) classifies /rtc/* as control tier: a loopback
	// caller is allowed, so stamp a loopback RemoteAddr the way a real local
	// connection would.
	req, _ := http.NewRequest("GET", "/rtc/config", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("/rtc/config status = %d, want 200", rr.Code)
	}
	var body struct {
		Enabled  bool     `json:"enabled"`
		Exposure string   `json:"exposure"`
		Relays   []string `json:"relays"`
		Npub     string   `json:"npub"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Enabled || body.Exposure != "stun" || body.Npub == "" {
		t.Fatalf("/rtc/config = %+v", body)
	}
}

func TestManagerRTCOffRoutes404(t *testing.T) {
	_, mux := newRTCEnv(t, false)
	req, _ := http.NewRequest("GET", "/rtc/config", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("/rtc/config with WebRTC off = %d, want 404", rr.Code)
	}
}
