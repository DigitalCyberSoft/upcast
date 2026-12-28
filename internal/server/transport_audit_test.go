package server

// transport_audit_test.go is the issue #41 T1 proof: boot the real wrapped
// MainHandler (keystone API + App.root + UI mounts) over keystonetest stubs
// and drive the full transport sequence the real clients use - including the
// exact lock-screen Media Session paths (app.js setupMediaSession) - through
// the gate in every mode: localhost, published-LAN, and key-authorized
// remote. The harness stands in for the live cast pipeline (stub desktop
// session + fake MediaController), so effect-level verification of the real
// transcode/cast pipeline stays with live TV2 (the unchecked live-TV2 items
// in the PR checklist).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/keystone/keystonetest"
)

// fakeMedia is the harness's stand-in for the per-session media controller:
// it answers 200 and records the call so the audit can assert the media
// routes dispatched (no real casting).
type fakeMedia struct {
	mu    sync.Mutex
	calls map[string]int
}

func newFakeMedia() *fakeMedia { return &fakeMedia{calls: map[string]int{}} }

func (f *fakeMedia) handle(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls[name]++
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}
}

// HandleMediaRequest implements server.MediaController.
func (f *fakeMedia) HandleMediaRequest(w http.ResponseWriter, r *http.Request) {
	f.handle("media")(w, r)
}

// HandleScreenshotRequest implements server.MediaController.
func (f *fakeMedia) HandleScreenshotRequest(w http.ResponseWriter, r *http.Request) {
	f.handle("screenshot")(w, r)
}

// HandleSubtitleRequest implements server.MediaController.
func (f *fakeMedia) HandleSubtitleRequest(w http.ResponseWriter, r *http.Request) {
	f.handle("subtitles")(w, r)
}

// HandleSubtitleStyleRequest implements server.MediaController.
func (f *fakeMedia) HandleSubtitleStyleRequest(w http.ResponseWriter, r *http.Request) {
	f.handle("subtitle-styles")(w, r)
}

// HandleSubtitleFontRequest implements server.MediaController.
func (f *fakeMedia) HandleSubtitleFontRequest(w http.ResponseWriter, r *http.Request) {
	f.handle("subtitle-fonts")(w, r)
}

// HandleFontRequest implements server.MediaController.
func (f *fakeMedia) HandleFontRequest(w http.ResponseWriter, r *http.Request) { f.handle("font")(w, r) }

// lanOverride forces every request to be classified as coming from a LAN
// caller - the audit's remote-simulation seam (the appsim rig's --as-remote
// drives the same seam over the wire).
func lanOverride(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.168.1.41"), true }

// auditEnv is one booted, gated server instance over keystone stubs.
type auditEnv struct {
	t     *testing.T
	fix   *keystonetest.Fixture
	app   *App
	http  *httptest.Server
	media *fakeMedia
}

// newAuditEnv boots the real main mux (keystone.RegisterRoutes + App.root +
// UI mounts) wrapped in the tier gate. app's access-control fields are
// honored as set; the media controller is a fake.
func newAuditEnv(t *testing.T, app *App) *auditEnv {
	t.Helper()
	fix := keystonetest.NewServer(t)
	if app == nil {
		app = &App{}
	}
	env := &auditEnv{t: t, fix: fix, app: app, media: newFakeMedia()}
	app.Media = func(sessionID string) MediaController { return env.media }
	env.http = httptest.NewServer(app.GatedMainHandler(fix.Server.RegisterRoutes))
	t.Cleanup(env.http.Close)
	return env
}

// get issues a keystone-API GET (keystoneId + keystoneVersion always carried,
// exactly like the PWA's api()) and returns the decoded response.
func (e *auditEnv) get(t *testing.T, path string) (int, map[string]interface{}) {
	t.Helper()
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	url := e.http.URL + path + sep + "keystoneId=audit-1&keystoneVersion=2"
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&out) //nolint:errcheck
	return resp.StatusCode, out
}

// assertSuccess asserts a 200 with success:true (the keystone wire shape).
func assertSuccess(t *testing.T, code int, body map[string]interface{}, what string) {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("%s: status %d, want 200 (body %v)", what, code, body)
	}
	if body["success"] != true {
		t.Fatalf("%s: success = %v, want true (body %v)", what, body["success"], body)
	}
}

// runTransportSequence drives every T1 transport endpoint in order and
// asserts 200 + the dispatched effect on the stub session - the audit's
// positive proof that the real client's transport loop keeps working in this
// mode.
func runTransportSequence(t *testing.T, e *auditEnv) {
	t.Helper()
	s := e.fix.Session

	code, body := e.get(t, "/status")
	assertSuccess(t, code, body, "/status")

	code, body = e.get(t, "/join-session?sessionId=sess-9")
	assertSuccess(t, code, body, "/join-session")
	if s.JoinCalls != 1 {
		t.Errorf("join-session dispatched %d times, want 1", s.JoinCalls)
	}

	code, body = e.get(t, "/load-media?mediaId=%2Fmedia%2Fshows%2FE02.mkv&startTime=0")
	assertSuccess(t, code, body, "/load-media")
	if len(s.LoadCalls) != 1 || s.LoadCalls[0][0] != "/media/shows/E02.mkv" {
		t.Errorf("load-media calls = %v, want [/media/shows/E02.mkv, 0]", s.LoadCalls)
	}

	code, body = e.get(t, "/play")
	assertSuccess(t, code, body, "/play")
	if s.PlayCalls != 1 || !s.IsPlaying() {
		t.Errorf("play dispatched %d, playing=%v, want 1/true", s.PlayCalls, s.IsPlaying())
	}

	code, body = e.get(t, "/pause")
	assertSuccess(t, code, body, "/pause")
	if s.PauseCalls != 1 || s.IsPlaying() {
		t.Errorf("pause dispatched %d, playing=%v, want 1/false", s.PauseCalls, s.IsPlaying())
	}

	code, body = e.get(t, "/seek?seconds=42.5")
	assertSuccess(t, code, body, "/seek")
	if len(s.SeekCalls) != 1 || s.SeekCalls[0] != 42.5 {
		t.Errorf("seek calls = %v, want [42.5]", s.SeekCalls)
	}

	code, body = e.get(t, "/volume?level=0.33")
	assertSuccess(t, code, body, "/volume")
	if len(s.VolumeCalls) != 1 || s.VolumeCalls[0] != 0.33 {
		t.Errorf("volume calls = %v, want [0.33]", s.VolumeCalls)
	}

	code, body = e.get(t, "/tracks?on=1")
	assertSuccess(t, code, body, "/tracks")
	if len(s.TracksCalls) != 1 || s.TracksCalls[0] != true {
		t.Errorf("tracks calls = %v, want [true]", s.TracksCalls)
	}

	// SkipBack30/SkipFwd30 are the client composing Status + absolute /seek -
	// the /seek half is above; the composed client flow is driven in the
	// appsim mode-matrix suite.
	code, body = e.get(t, "/play-next")
	assertSuccess(t, code, body, "/play-next")
	if s.NextCalls != 1 {
		t.Errorf("play-next dispatched %d, want 1", s.NextCalls)
	}

	code, body = e.get(t, "/cancel-next-episode")
	assertSuccess(t, code, body, "/cancel-next-episode")
	if s.CancelNextCalls != 1 {
		t.Errorf("cancel-next-episode dispatched %d, want 1", s.CancelNextCalls)
	}

	code, body = e.get(t, "/set-progress?mediaId=%2Fmedia%2Fshows%2FE02.mkv&seconds=12&duration=100")
	assertSuccess(t, code, body, "/set-progress")

	code, body = e.get(t, "/stop")
	assertSuccess(t, code, body, "/stop")
	if s.StopCalls != 1 {
		t.Errorf("stop dispatched %d, want 1", s.StopCalls)
	}

	// The server-authoritative state the clients poll: media loaded, paused.
	code, body = e.get(t, "/status")
	assertSuccess(t, code, body, "/status after transport")
	if body["mediaId"] != "/media/shows/E02.mkv" {
		t.Errorf("status mediaId = %v, want /media/shows/E02.mkv", body["mediaId"])
	}
	if body["isPlaying"] != false {
		t.Errorf("status isPlaying = %v, want false", body["isPlaying"])
	}
}

// TestTransportSequenceModes runs the full transport sequence in every mode
// the security model defines: localhost (loopback, gate on), published-LAN
// (LAN caller, PublishLAN on), and key-authorized remote (LAN caller,
// PublishLAN + elevated key). Every T1 call must reach the server in all
// three - the phone remote and the lock-screen controls ride on this.
func TestTransportSequenceModes(t *testing.T) {
	modes := []struct {
		name string
		app  *App
	}{
		{"localhost", &App{EnforceAccess: true}},
		{"published-LAN", &App{EnforceAccess: true, PublishLAN: true, TestRemoteOverride: lanOverride}},
		{"key-authorized-remote", &App{EnforceAccess: true, PublishLAN: true, TestRemoteOverride: lanOverride, AuthorizeElevated: func(*http.Request) bool { return true }}},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			runTransportSequence(t, newAuditEnv(t, m.app))
		})
	}
}

// TestLockScreenMediaSessionSimulation replays the exact paths the PWA's
// lock-screen Media Session handlers emit (app.js setupMediaSession):
//
//	play→/play  pause→/pause  nexttrack→/play-next (or /load-media)
//	previoustrack→/load-media (or /seek?seconds=0)
//	seekbackward/seekforward/seekto→/seek?seconds=<n>
//
// Lock-screen control is a T1 call, so it must pass through the published
// gate - and be refused on a localhost-only box (intentionally: the phone
// remote is off until published, #32 step 6 copy makes that explicit).
func TestLockScreenMediaSessionSimulation(t *testing.T) {
	lockScreenPaths := []string{
		"/play",
		"/pause",
		"/play-next",
		"/load-media?mediaId=%2Fmedia%2Fshows%2FE02.mkv&startTime=0",
		"/seek?seconds=0",
		"/seek?seconds=30",
		"/seek?seconds=300",
	}

	t.Run("published-LAN: every lock-screen path accepted", func(t *testing.T) {
		e := newAuditEnv(t, &App{EnforceAccess: true, PublishLAN: true, TestRemoteOverride: lanOverride})
		for _, p := range lockScreenPaths {
			code, body := e.get(t, p)
			if code != http.StatusOK {
				t.Errorf("lock-screen %s: status %d, want 200 (body %v)", p, code, body)
			}
			// /play, /pause, /play-next, /seek and /load-media are keystone
			// T1 handlers - success:true with the session set.
			if body["success"] != true {
				t.Errorf("lock-screen %s: success = %v, want true", p, body["success"])
			}
		}
	})

	t.Run("localhost-only: lock-screen paths refused from a remote caller", func(t *testing.T) {
		e := newAuditEnv(t, &App{EnforceAccess: true, TestRemoteOverride: lanOverride})
		for _, p := range lockScreenPaths {
			code, body := e.get(t, p)
			if code != http.StatusForbidden {
				t.Errorf("lock-screen %s from remote on a localhost-only box: status %d, want 403 (the PWA is off until published)", p, code)
			}
			if body["error"] != "access denied" {
				t.Errorf("lock-screen %s: body = %v, want the deny payload", p, body)
			}
		}
	})

	t.Run("current behavior: ungated (gate off) lock-screen paths pass from anywhere", func(t *testing.T) {
		e := newAuditEnv(t, &App{}) // shipped default until #32
		for _, p := range lockScreenPaths {
			code, body := e.get(t, p)
			if code != http.StatusOK || body["success"] != true {
				t.Errorf("lock-screen %s with gate off: status %d body %v, want 200 success:true", p, code, body)
			}
		}
	})
}

// TestMediaAlwaysReachable is the audit's MEDIA invariant: the TV pulls bare
// basenames and /<sessionId>/media - those must stay 200 from a LAN caller
// even in localhost-only mode, or casting breaks (the exact trap the issue's
// reconciliation note warns about).
func TestMediaAlwaysReachable(t *testing.T) {
	dir := t.TempDir()
	clip := filepath.Join(dir, "clip.mp4")
	if err := os.WriteFile(clip, []byte("fake-mp4-bytes"), 0o644); err != nil {
		t.Fatalf("write clip: %v", err)
	}
	app := &App{EnforceAccess: true, TestRemoteOverride: lanOverride, ResolveFile: func(base string) (string, bool) {
		if base == "clip.mp4" {
			return clip, true
		}
		return "", false
	}}
	e := newAuditEnv(t, app)

	// Bare basename (the cast LOAD URL) from a forced-remote caller.
	resp, err := http.Get(e.http.URL + "/clip.mp4")
	if err != nil {
		t.Fatalf("GET /clip.mp4: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("bare-basename media from remote = %d, want 200 (MEDIA is always reachable)", resp.StatusCode)
	}

	// Per-session media routes from a forced-remote caller.
	handler := e.http.Config.Handler
	for _, name := range []string{"media", "screenshot", "subtitles", "subtitle-styles", "subtitle-fonts", "font"} {
		req := httptest.NewRequest("GET", "http://x/sess-9/"+name, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("/sess-9/%s from remote = %d, want 200 (MEDIA is always reachable)", name, w.Code)
		}
	}
	e.media.mu.Lock()
	total := 0
	for _, n := range e.media.calls {
		total += n
	}
	e.media.mu.Unlock()
	if total != 6 {
		t.Errorf("per-session media dispatches = %d, want 6 (one per route)", total)
	}
}

// TestT2RemoteRefusal is the negative matrix: with the gate on, T2 folder
// management is refused from a plain-LAN caller - published or not - and the
// library is untouched; loopback and key-authorized remote still succeed.
// With the gate off (the shipped default until #32) the same requests pass,
// documenting the current ungated behavior - when #32 flips the default,
// the refusal branch becomes the live expectation without edits here.
func TestT2RemoteRefusal(t *testing.T) {
	paths := []string{
		"/directories/add?path=%2Fmedia%2Fhax",
		"/directories/remove?path=%2Fmedia%2Fshows",
		"/directories/set-min-duration?path=%2Fmedia%2Fshows&minDuration=60",
		"/edit-folders",
	}

	t.Run("enforced: remote plain-LAN refused, library unchanged", func(t *testing.T) {
		e := newAuditEnv(t, &App{EnforceAccess: true, PublishLAN: true, TestRemoteOverride: lanOverride})
		for _, p := range paths {
			code, body := e.get(t, p)
			if code != http.StatusForbidden {
				t.Errorf("%s from LAN: status %d, want 403 (T2 is loopback/elevated-only)", p, code)
			}
			if body["error"] != "access denied" {
				t.Errorf("%s: body = %v, want the deny payload", p, body)
			}
		}
		if got := len(e.fix.Library.AddCalls) + len(e.fix.Library.RemoveCalls) + len(e.fix.Library.SetMinCalls); got != 0 {
			t.Errorf("refused T2 still reached the library (%d recorded calls) - the gate must cut before the handler", got)
		}
		if e.fix.Session.EditCalls != 0 {
			t.Errorf("/edit-folders refused but dispatched %d times", e.fix.Session.EditCalls)
		}
	})

	t.Run("enforced: loopback T2 succeeds (current desktop behavior preserved)", func(t *testing.T) {
		e := newAuditEnv(t, &App{EnforceAccess: true})
		for _, p := range paths {
			code, body := e.get(t, p)
			if code != http.StatusOK || body["success"] != true {
				t.Errorf("%s from loopback: status %d body %v, want 200 success:true", p, code, body)
			}
		}
		if len(e.fix.Library.AddCalls) != 1 {
			t.Errorf("/directories/add dispatched %d times, want 1", len(e.fix.Library.AddCalls))
		}
	})

	t.Run("enforced: key-authorized remote T2 succeeds (#39 seam)", func(t *testing.T) {
		e := newAuditEnv(t, &App{EnforceAccess: true, PublishLAN: true, TestRemoteOverride: lanOverride, AuthorizeElevated: func(*http.Request) bool { return true }})
		for _, p := range paths {
			code, body := e.get(t, p)
			if code != http.StatusOK || body["success"] != true {
				t.Errorf("%s from key-authorized remote: status %d body %v, want 200 success:true", p, code, body)
			}
		}
	})

	t.Run("current behavior: ungated (gate off) remote T2 succeeds - documents the pre-#32 state", func(t *testing.T) {
		e := newAuditEnv(t, &App{TestRemoteOverride: lanOverride})
		for _, p := range paths {
			code, body := e.get(t, p)
			if code != http.StatusOK {
				t.Errorf("%s from remote with gate off: status %d, want 200 (current ungated behavior; #32 flips this)", p, code)
			}
			if body["success"] != true {
				t.Errorf("%s from remote with gate off: success = %v, want true", p, body["success"])
			}
		}
		if len(e.fix.Library.AddCalls) != 1 {
			t.Errorf("/directories/add reached the library %d times, want 1 (ungated)", len(e.fix.Library.AddCalls))
		}
	})
}

// TestTerminateLoopbackOnly asserts the compat listener's kill switch with
// the gate on: a forced-remote /terminate is 403 and OnTerminate is never
// invoked; loopback still terminates. The live 5556 server is never touched
// - this runs an isolated CompatHandler with a stub OnTerminate.
func TestTerminateLoopbackOnly(t *testing.T) {
	t.Run("enforced: remote /terminate refused, no OnTerminate", func(t *testing.T) {
		terminated := false
		app := &App{EnforceAccess: true, TestRemoteOverride: lanOverride, OnTerminate: func() { terminated = true }}
		h := app.CompatHandler()
		req := httptest.NewRequest("GET", "http://127.0.0.1:5556/terminate", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("remote /terminate = %d, want 403", w.Code)
		}
		if terminated {
			t.Error("remote /terminate invoked OnTerminate - the kill switch leaked")
		}
	})

	t.Run("enforced: loopback /terminate still works", func(t *testing.T) {
		terminated := false
		app := &App{EnforceAccess: true, OnTerminate: func() { terminated = true }}
		h := app.CompatHandler()
		req := httptest.NewRequest("GET", "http://127.0.0.1:5556/terminate", nil)
		req.RemoteAddr = "127.0.0.1:5557"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("loopback /terminate = %d, want 200", w.Code)
		}
		if !terminated {
			t.Error("loopback /terminate did not invoke OnTerminate")
		}
	})

	t.Run("current behavior: ungated (gate off) remote /terminate answers - pre-#32 state", func(t *testing.T) {
		terminated := false
		app := &App{OnTerminate: func() { terminated = true }}
		h := app.CompatHandler()
		req := httptest.NewRequest("GET", "http://x/terminate", nil)
		req.RemoteAddr = "192.168.1.41:5557"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("remote /terminate with gate off = %d, want 200 (current ungated behavior)", w.Code)
		}
		if !terminated {
			t.Error("remote /terminate with gate off did not invoke OnTerminate (documents current behavior)")
		}
	})
}

// TestStatusLatencyThroughGate guards the gate's cost under polling: /status
// is polled continuously by the clients, so the gated path must stay
// microseconds-scale in-process. The bound is deliberately generous (the
// point is to catch an accidental O(n) per-request blowup, not to benchmark).
func TestStatusLatencyThroughGate(t *testing.T) {
	e := newAuditEnv(t, &App{EnforceAccess: true, PublishLAN: true})
	const n = 200
	start := time.Now()
	for i := 0; i < n; i++ {
		code, body := e.get(t, "/status")
		if code != http.StatusOK || body["success"] != true {
			t.Fatalf("/status through gate: %d %v", code, body)
		}
	}
	avg := time.Since(start) / n
	t.Logf("gated /status mean latency: %v (n=%d)", avg, n)
	if avg > 25*time.Millisecond {
		t.Errorf("gated /status mean latency %v, want ≤ 25ms (gate must stay cheap on the polling path)", avg)
	}
}

// TestSessionMediaRoutesDispatch proves the per-session media router still
// dispatches every route through the gate (the fake controller recorded the
// calls in TestMediaAlwaysReachable; here loopback is the caller).
func TestSessionMediaRoutesDispatch(t *testing.T) {
	e := newAuditEnv(t, &App{EnforceAccess: true})
	h := e.http.Config.Handler
	for _, name := range []string{"media", "screenshot", "subtitles", "subtitle-styles", "subtitle-fonts", "font"} {
		req := httptest.NewRequest("GET", "http://x/sess-9/"+name, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("/sess-9/%s = %d, want 200", name, w.Code)
		}
	}
	e.media.mu.Lock()
	defer e.media.mu.Unlock()
	for _, name := range []string{"media", "screenshot", "subtitles", "subtitle-styles", "subtitle-fonts", "font"} {
		if e.media.calls[name] != 1 {
			t.Errorf("media route %s dispatched %d times, want 1", name, e.media.calls[name])
		}
	}
}

// TestUIStaticReachableThroughGate proves the embedded PWA is served through
// the gate in the modes clients use it (loopback always; LAN when published).
func TestUIStaticReachableThroughGate(t *testing.T) {
	t.Run("loopback", func(t *testing.T) {
		e := newAuditEnv(t, &App{EnforceAccess: true})
		resp, err := http.Get(e.http.URL + "/app/")
		if err != nil {
			t.Fatalf("GET /app/: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("/app/ from loopback = %d, want 200", resp.StatusCode)
		}
	})
	t.Run("published LAN", func(t *testing.T) {
		e := newAuditEnv(t, &App{EnforceAccess: true, PublishLAN: true, TestRemoteOverride: lanOverride})
		req := httptest.NewRequest("GET", "http://x/app/", nil)
		w := httptest.NewRecorder()
		e.http.Config.Handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("/app/ from published LAN = %d, want 200", w.Code)
		}
	})
	t.Run("localhost-only remote: PWA refused (intended)", func(t *testing.T) {
		e := newAuditEnv(t, &App{EnforceAccess: true, TestRemoteOverride: lanOverride})
		req := httptest.NewRequest("GET", "http://x/app/", nil)
		w := httptest.NewRecorder()
		e.http.Config.Handler.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("/app/ from remote on localhost-only = %d, want 403", w.Code)
		}
	})
}

// TestRootRedirectsToApp pins the root redirect (GH #102/#107): every caller
// that reaches "/" is sent to the real embedded PWA at /app/. The dead legacy
// /ui bundle is gone, so root no longer branches on loopback (the old module
// 20 F loopback→/ui, LAN→empty-200 behavior). Driven through the UNGATED
// MainHandler (the shipped wiring): with the gate on, an unauthorized caller
// is cut at 403 before root runs (TierUI, asserted by TestAccessGateMatrix),
// so a request that reaches root is always allowed to see the app.
func TestRootRedirectsToApp(t *testing.T) {
	fix := keystonetest.NewServer(t)
	mux := (&App{}).MainHandler(fix.Server.RegisterRoutes)
	for _, addr := range []string{"127.0.0.1:5557", "127.0.0.2:5557", "[::1]:5557", "192.168.1.41:5557", "100.64.0.9:5557"} {
		req := httptest.NewRequest("GET", "http://x/", nil)
		req.RemoteAddr = addr
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusFound || w.Header().Get("Location") != "/app/" {
			t.Errorf("GET / from %s = %d Location=%q, want 302 /app/", addr, w.Code, w.Header().Get("Location"))
		}
	}
}
