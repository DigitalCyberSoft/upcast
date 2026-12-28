package server

// tiers_test.go is the issue #41 audit's unit layer: classify over the whole
// inventory (incl. the media/UI prefixes and the fail-closed default), the
// loopback-correctness table (linux/mac/win parity), the gate matrix over
// {loopback, forced-LAN} × {publish on/off} × {elevated nil/true} × tier,
// the TestRemoteOverride seam, and the gate's poll cost (classify is on
// /status's polling path, so it must stay allocation-cheap).

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// TestClassifyTable pins the whole inventory: every exact route and every
// prefix/media rule, plus the fail-closed default for unknown paths.
func TestClassifyTable(t *testing.T) {
	for path, want := range routeTiers {
		if got := classify(path); got != want {
			t.Errorf("classify(%q) = %v, want %v", path, got, want)
		}
	}
	// Prefix and media-by-path rules.
	for _, tc := range []struct {
		path string
		want Tier
	}{
		{"/app/sw.js", TierUI},
		{"/app/index.html", TierUI},
		{"/sess-9/media", TierMedia},
		{"/sess-9/subtitle-styles", TierMedia},
		{"/test.mp4", TierMedia},
	} {
		if got := classify(tc.path); got != tc.want {
			t.Errorf("classify(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
	// Any single-segment path is a bare-basename media candidate (a TV's
	// LOAD URL) - MEDIA, not the fail-closed default, so casting can never
	// be gated as control.
	for _, path := range []string{"/unknown", "/new-route", "/whatever.bin"} {
		if got := classify(path); got != TierMedia {
			t.Errorf("classify(%q) = %v, want MEDIA (bare-basename candidate)", path, got)
		}
	}
	// Fail-closed: multi-segment paths outside the media/UI prefixes are
	// T2-manage (loopback/elevated only), so a future route is safe until
	// explicitly tiered.
	for _, path := range []string{"/foo/bar", "/sess-9/other", "/directories/add/extra", "/unknown/child", ""} {
		if got := classify(path); got != TierManage {
			t.Errorf("classify(%q) = %v, want T2-manage (fail-closed)", path, got)
		}
	}
}

// TestIsLoopback pins the loopback-correctness table: the literal compare
// this replaces (127.0.0.1 / ::1) plus the rest of 127.0.0.0/8 and the
// IPv4-mapped form, so a mac/win build cannot diverge. X-Forwarded-For is
// deliberately never consulted (there is no header path at all).
func TestIsLoopback(t *testing.T) {
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:5557", true},
		{"127.0.0.2:5557", true},          // rest of 127.0.0.0/8
		{"[::1]:5557", true},              // IPv6 loopback
		{"[::ffff:127.0.0.1]:5557", true}, // IPv4-mapped
		{"127.0.0.1", true},               // bare addr (no port)
		{"192.168.1.41:5557", false},
		{"10.0.2.2:5557", false},   // emulator host alias - LAN
		{"100.64.0.1:5557", false}, // Tailscale CGNAT - remote
		{"", false},
		{"not-an-addr", false},
	} {
		if got := isLoopback(tc.addr); got != tc.want {
			t.Errorf("isLoopback(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

// gateMux builds a tiny mux with a 200 handler for one representative path
// per tier, wrapped in the App's gate.
func gateMux(a *App) http.Handler {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	for _, p := range []string{
		"/clip.mp4",        // TierMedia (bare basename)
		"/app/",            // TierUI
		"/status",          // TierRead
		"/play",            // TierControl
		"/pair",            // TierLifecycle
		"/directories/add", // TierManage
		"/terminate",       // TierTerminate (compat listener, same gate)
	} {
		mux.HandleFunc(p, ok)
	}
	return a.accessGate(mux)
}

// TestAccessGateMatrix is the full {caller} × {publish} × {elevated} ×
// {tier} decision matrix with the gate on (EnforceAccess - the #32
// expectation). The audit's key invariants: MEDIA is always allowed; T2 is
// never allowed from plain LAN (publish or not) without a key; /terminate
// is loopback-only and never elevated.
func TestAccessGateMatrix(t *testing.T) {
	loop := "127.0.0.1:5557"
	lan := "192.168.1.41:5557"
	cases := []struct {
		name     string
		remote   string
		publish  bool
		elevated func(*http.Request) bool
		expect   map[string]int // path → status code
	}{
		{
			name:   "loopback, unpublished",
			remote: loop,
			expect: map[string]int{
				"/clip.mp4": 200, "/app/": 200, "/status": 200, "/play": 200,
				"/pair": 200, "/directories/add": 200, "/terminate": 200,
			},
		},
		{
			// IPv6 loopback is loopback: localhost reached as [::1] (what
			// "localhost" resolves to on a dual-stack box) gets the full
			// loopback tier, including the loopback-only /ui and /terminate.
			name:   "IPv6 loopback (::1), unpublished",
			remote: "[::1]:5557",
			expect: map[string]int{
				"/clip.mp4": 200, "/app/": 200, "/status": 200, "/play": 200,
				"/pair": 200, "/directories/add": 200, "/terminate": 200,
			},
		},
		{
			// The IPv4-mapped form an IPv4 client presents on an IPv6 socket
			// (::ffff:127.0.0.1) is also loopback - netip.IsLoopback folds it.
			name:   "IPv4-mapped loopback (::ffff:127.0.0.1), unpublished",
			remote: "[::ffff:127.0.0.1]:5557",
			expect: map[string]int{
				"/clip.mp4": 200, "/app/": 200, "/status": 200, "/play": 200,
				"/pair": 200, "/directories/add": 200, "/terminate": 200,
			},
		},
		{
			// A real (non-loopback) IPv6 caller is a LAN caller: unpublished,
			// only media passes - same posture as an RFC1918 IPv4 LAN caller.
			name:   "IPv6 LAN (2001:db8::1), unpublished",
			remote: "[2001:db8::1]:5557",
			expect: map[string]int{
				"/clip.mp4": 200, "/app/": 403, "/status": 403, "/play": 403,
				"/pair": 403, "/directories/add": 403, "/terminate": 403,
			},
		},
		{
			// Published lifts the open tiers for the IPv6 LAN caller, but
			// manage/terminate stay loopback-only - parity with IPv4 LAN.
			name:    "IPv6 LAN (2001:db8::1), published",
			remote:  "[2001:db8::1]:5557",
			publish: true,
			expect: map[string]int{
				"/clip.mp4": 200, "/app/": 200, "/status": 200, "/play": 200,
				"/pair": 200, "/directories/add": 403, "/terminate": 403,
			},
		},
		{
			name:   "LAN, unpublished",
			remote: lan,
			expect: map[string]int{
				"/clip.mp4": 200, "/app/": 403, "/status": 403, "/play": 403,
				"/pair": 403, "/directories/add": 403, "/terminate": 403,
			},
		},
		{
			name:    "LAN, published",
			remote:  lan,
			publish: true,
			expect: map[string]int{
				"/clip.mp4": 200, "/app/": 200, "/status": 200, "/play": 200,
				"/pair": 200, "/directories/add": 403, "/terminate": 403,
			},
		},
		{
			name:     "LAN, unpublished, elevated key",
			remote:   lan,
			elevated: func(*http.Request) bool { return true },
			expect: map[string]int{
				"/clip.mp4": 200, "/app/": 403, "/status": 403, "/play": 403,
				"/pair": 403, "/directories/add": 200, "/terminate": 403,
			},
		},
		{
			name:     "LAN, published, elevated key",
			remote:   lan,
			publish:  true,
			elevated: func(*http.Request) bool { return true },
			expect: map[string]int{
				"/clip.mp4": 200, "/app/": 200, "/status": 200, "/play": 200,
				"/pair": 200, "/directories/add": 200, "/terminate": 403,
			},
		},
		{
			name:     "loopback, elevated hook refuses",
			remote:   loop,
			elevated: func(*http.Request) bool { return false },
			expect: map[string]int{
				"/clip.mp4": 200, "/app/": 200, "/status": 200, "/play": 200,
				"/pair": 200, "/directories/add": 200, "/terminate": 200,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := &App{EnforceAccess: true, PublishLAN: tc.publish, AuthorizeElevated: tc.elevated}
			h := gateMux(app)
			for path, want := range tc.expect {
				req := httptest.NewRequest("GET", "http://x"+path, nil)
				req.RemoteAddr = tc.remote
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != want {
					t.Errorf("%s: %d, want %d", path, w.Code, want)
				}
				if want == 403 && !strings.Contains(w.Body.String(), `"access denied"`) {
					t.Errorf("%s: 403 body = %q, want the deny payload (no route leakage)", path, w.Body.String())
				}
			}
		})
	}
}

// TestAccessGateDefaultOff documents the shipped (pre-#32) behavior: with
// EnforceAccess off, every tier and every caller passes - the gate is a
// pass-through and current behavior is byte-identical. When #32 flips the
// default on, this matrix becomes the enforced one above (the refusal
// assertions activate without edits).
func TestAccessGateDefaultOff(t *testing.T) {
	app := &App{} // zero value: no enforcement, no publish, no key
	h := gateMux(app)
	for _, path := range []string{"/clip.mp4", "/app/", "/status", "/play", "/pair", "/directories/add", "/terminate"} {
		req := httptest.NewRequest("GET", "http://x"+path, nil)
		req.RemoteAddr = "192.168.1.41:5557"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("%s from LAN with gate off = %d, want 200 (current ungated behavior)", path, w.Code)
		}
	}
}

// TestTestRemoteOverrideSeam verifies the remote-simulation seam the appsim
// harness relies on: an injected classifier replaces the real RemoteAddr for
// every request (so a test can become "remote" over a loopback dial), and a
// failing override falls back to the real address. The seam is never wired
// by production code, so no header-spoof path exists in the shipped binary.
func TestTestRemoteOverrideSeam(t *testing.T) {
	lanIP := netip.MustParseAddr("192.168.1.41")
	app := &App{EnforceAccess: true, TestRemoteOverride: func(*http.Request) (netip.Addr, bool) { return lanIP, true }}
	h := gateMux(app)

	// Real RemoteAddr is loopback, but the seam says LAN: unpublished T1 is
	// refused, MEDIA stays allowed.
	req := httptest.NewRequest("GET", "http://x/play", nil)
	req.RemoteAddr = "127.0.0.1:5557"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("seam-forced LAN /play = %d, want 403 (remote classification)", w.Code)
	}
	req2 := httptest.NewRequest("GET", "http://x/clip.mp4", nil)
	req2.RemoteAddr = "127.0.0.1:5557"
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Errorf("seam-forced LAN MEDIA = %d, want 200", w2.Code)
	}

	// A failing override falls back to the real (loopback) address.
	app2 := &App{EnforceAccess: true, TestRemoteOverride: func(*http.Request) (netip.Addr, bool) { return netip.Addr{}, false }}
	h2 := gateMux(app2)
	req3 := httptest.NewRequest("GET", "http://x/play", nil)
	req3.RemoteAddr = "127.0.0.1:5557"
	w3 := httptest.NewRecorder()
	h2.ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK {
		t.Errorf("failing override fell back to real loopback: /play = %d, want 200", w3.Code)
	}
}

// TestClassifyStaysCheap guards the gate's poll cost: /status is polled
// continuously by the clients, so classify must stay an allocation-light
// map/prefix lookup. AllocsPerRun is deterministic (no wall clock), so this
// cannot flake.
func TestClassifyStaysCheap(t *testing.T) {
	allocs := testing.AllocsPerRun(500, func() {
		for _, p := range []string{"/status", "/play", "/directories/add", "/sess-9/media", "/app/sw.js", "/unknown/x"} {
			_ = classify(p)
		}
	})
	if allocs > 8 {
		t.Errorf("classify averaged %.1f allocs per 6-route pass, want ≤ 8 (the gate is on the /status polling path)", allocs)
	}
}
