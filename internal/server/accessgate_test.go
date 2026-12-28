package server

// accessgate_test.go covers the #107 gate additions: the Tailscale CGNAT
// primitive (isTailscale), the gate treating a Tailscale caller as
// LAN-equivalent for the open tiers while keeping TierManage/TierTerminate
// closed, and the friendly-vs-machine 403 body selection (HTML for a browser
// navigation, JSON for every API/XHR caller). gateMux and lanOverride are
// shared with the rest of the package's gate tests.

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// TestIsTailscale pins the CGNAT-range predicate (100.64.0.0/10, RFC 6598):
// the whole /10 counts, the addresses just outside it do not, RFC1918 LAN and
// loopback are not Tailscale, and the IPv4-mapped IPv6 form folds identically.
func TestIsTailscale(t *testing.T) {
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{"100.64.0.0", true},        // network base of the /10
		{"100.64.0.7", true},        // a typical tailnet node
		{"100.100.100.100", true},   // MagicDNS resolver, mid-range
		{"100.127.255.255", true},   // top of the /10
		{"100.63.255.255", false},   // one below the range
		{"100.128.0.0", false},      // one above the range
		{"192.168.1.41", false},     // RFC1918 LAN
		{"10.0.2.2", false},         // emulator host alias - LAN
		{"127.0.0.1", false},        // loopback is not Tailscale
		{"::ffff:100.64.0.7", true}, // IPv4-mapped IPv6 form of a tailnet addr
		{"2001:db8::1", false},      // real IPv6
	} {
		if got := isTailscale(netip.MustParseAddr(tc.addr)); got != tc.want {
			t.Errorf("isTailscale(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

// TestAccessGateTailscale is the #107 posture: a Tailscale caller
// (100.64.0.0/10) is trusted like the LAN even when PublishLAN is OFF - it
// reaches UI/read/control/lifecycle and pulls media - but folder management
// (TierManage) still needs loopback or an elevated #39 key, and the /terminate
// kill switch (TierTerminate) stays true-loopback-only.
func TestAccessGateTailscale(t *testing.T) {
	tsOverride := func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("100.64.0.7"), true }

	// PublishLAN OFF: LAN-equivalent for the open tiers; no manage, no terminate.
	t.Run("publish off: LAN-equivalent, no manage/terminate", func(t *testing.T) {
		h := gateMux(&App{EnforceAccess: true, TestRemoteOverride: tsOverride})
		for path, want := range map[string]int{
			"/clip.mp4":        200, // TierMedia - always
			"/app/":            200, // TierUI
			"/status":          200, // TierRead
			"/play":            200, // TierControl
			"/pair":            200, // TierLifecycle
			"/directories/add": 403, // TierManage - loopback/elevated only
			"/terminate":       403, // TierTerminate - loopback only
		} {
			assertGate(t, h, path, "100.64.0.7:5557", want)
		}
	})

	// An elevated #39 key lifts TierManage for the Tailscale caller (same seam
	// as a LAN caller), but the loopback-only kill switch stays refused.
	t.Run("elevated key: manage opens, terminate stays closed", func(t *testing.T) {
		h := gateMux(&App{EnforceAccess: true, TestRemoteOverride: tsOverride, AuthorizeElevated: func(*http.Request) bool { return true }})
		for path, want := range map[string]int{"/directories/add": 200, "/terminate": 403} {
			assertGate(t, h, path, "100.64.0.7:5557", want)
		}
	})
}

// assertGate drives one GET through a gated handler and asserts the status.
// When the App carries a TestRemoteOverride the RemoteAddr is cosmetic (the
// seam classifies the caller); it is set for readable intent regardless.
func assertGate(t *testing.T, h http.Handler, path, remote string, want int) {
	t.Helper()
	req := httptest.NewRequest("GET", "http://x"+path, nil)
	req.RemoteAddr = remote
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != want {
		t.Errorf("%s from %s = %d, want %d", path, remote, w.Code, want)
	}
}

// TestAccessGateDeniedResponseFormat pins the #107 friendly-403 selection: a
// denied top-level browser navigation gets a self-contained HTML page (403)
// that links to /app/, while every API/XHR caller keeps the JSON deny body.
// Both stay a generic 403 - neither reveals whether the route exists.
func TestAccessGateDeniedResponseFormat(t *testing.T) {
	// A remote caller on an unpublished box is denied /app/ (TierUI).
	h := gateMux(&App{EnforceAccess: true, TestRemoteOverride: lanOverride})

	t.Run("browser navigation gets an HTML 403", func(t *testing.T) {
		for _, hdr := range []map[string]string{
			{"Sec-Fetch-Mode": "navigate"},                // Fetch-Metadata nav
			{"Accept": "text/html,application/xhtml+xml"}, // older browser GET
			{"Sec-Fetch-Mode": "navigate", "Accept": "text/html"},
		} {
			w := denyWith(t, h, "GET", "/app/", hdr)
			if w.Code != http.StatusForbidden {
				t.Fatalf("nav %v: code %d, want 403", hdr, w.Code)
			}
			if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
				t.Errorf("nav %v: Content-Type %q, want text/html", hdr, ct)
			}
			body := w.Body.String()
			if !strings.Contains(strings.ToLower(body), "<!doctype html") {
				t.Errorf("nav %v: body is not an HTML document: %.60q", hdr, body)
			}
			if !strings.Contains(body, `href="/app/"`) {
				t.Errorf("nav %v: HTML must link to /app/", hdr)
			}
			// The friendly page must not carry the machine JSON payload.
			if strings.Contains(body, `"success"`) || strings.Contains(body, `"error"`) {
				t.Errorf("nav %v: HTML deny leaked the JSON payload", hdr)
			}
		}
	})

	t.Run("API/XHR gets a JSON 403", func(t *testing.T) {
		for _, hdr := range []map[string]string{
			{"Accept": "application/json"},         // fetch() JSON
			{"Sec-Fetch-Mode": "cors"},             // fetch() cross-origin
			{"Sec-Fetch-Mode": "no-cors"},          // fetch() no-cors
			{"X-Requested-With": "XMLHttpRequest"}, // classic XHR
			{},                                     // no signal at all → default JSON
			{"Accept": "*/*"},                      // curl / programmatic default
		} {
			w := denyWith(t, h, "GET", "/app/", hdr)
			if w.Code != http.StatusForbidden {
				t.Fatalf("api %v: code %d, want 403", hdr, w.Code)
			}
			if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("api %v: Content-Type %q, want application/json", hdr, ct)
			}
			if !strings.Contains(w.Body.String(), `"access denied"`) {
				t.Errorf("api %v: body %q, want the JSON deny payload", hdr, w.Body.String())
			}
		}
	})

	// Only a GET navigation opts into HTML: a non-GET that happens to carry an
	// HTML Accept (an API mutation) still gets JSON.
	t.Run("non-GET with HTML Accept stays JSON", func(t *testing.T) {
		w := denyWith(t, h, "POST", "/play", map[string]string{"Accept": "text/html"})
		if w.Code != http.StatusForbidden {
			t.Fatalf("POST deny: code %d, want 403", w.Code)
		}
		if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("POST text/html: Content-Type %q, want application/json (only GET navigations get HTML)", ct)
		}
	})
}

// denyWith drives one request (with the given headers) through a gated handler
// and returns the recorder.
func denyWith(t *testing.T, h http.Handler, method, path string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://x"+path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}
