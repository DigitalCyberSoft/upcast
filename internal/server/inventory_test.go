package server

// inventory_test.go is the issue #41 enforced-inventory guard: the tier
// table (tiers.go) and the routes actually registered (keystone's shared
// route table + the App.root dispatch table + the UI mounts) must
// agree in both directions, and /terminate must live on the compat port
// only. A route registered without a tier entry - or a tier entry without a
// registered route - fails the build, so a new endpoint (#33/#34/#36/#2)
// cannot ship ungated.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/DigitalCyberSoft/upcast/internal/keystone/keystonetest"
)

// registeredMainRoutes returns every exact path the main mux serves, from
// the registration code itself: keystone's shared route table, the
// App.root dispatch table, and the UI mounts (two patterns each).
func registeredMainRoutes() []string {
	out := append([]string{}, keystone.Routes()...)
	for _, rr := range appRootRoutes {
		out = append(out, rr.path)
	}
	// Direct MainHandler mounts (registered on the mux alongside the UI, not via keystone or the App.root table).
	out = append(out, "/app", "/app/", "/local-subtitle", "/local-tracks", "/client-caps", "/client-log", "/diagnostics",
		"/opensubtitles/search", "/opensubtitles/subtitle")
	return out
}

// TestInventoryRoutesClassified asserts direction 1 of the guard: every
// route registered on the main mux has an explicit tier entry, and
// classify agrees with the table. A new endpoint that forgets its tier
// breaks the build here.
func TestInventoryRoutesClassified(t *testing.T) {
	for _, path := range registeredMainRoutes() {
		tier, ok := routeTiers[path]
		if !ok {
			t.Errorf("registered route %q has no tier entry - add it to routeTiers in tiers.go", path)
			continue
		}
		if got := classify(path); got != tier {
			t.Errorf("classify(%q) = %v, want %v (table)", path, got, tier)
		}
	}
	// The media-by-path rules cover the per-session routes and bare
	// basenames (prefix rules by design, not exact entries).
	for _, p := range []string{
		"/sess-9/media", "/sess-9/screenshot", "/sess-9/subtitles",
		"/sess-9/subtitle-styles", "/sess-9/subtitle-fonts", "/sess-9/font",
		"/test.mp4", "/E02.mkv",
	} {
		if tier := classify(p); tier != TierMedia {
			t.Errorf("classify(%q) = %v, want MEDIA", p, tier)
		}
	}
}

// TestInventoryTiersRegistered asserts direction 2: every tier entry (except
// the compat-only /terminate) names a route the main mux actually serves -
// a stale tier entry or a route that was never mounted is caught here.
func TestInventoryTiersRegistered(t *testing.T) {
	registered := map[string]bool{}
	for _, p := range registeredMainRoutes() {
		registered[p] = true
	}
	for path, tier := range routeTiers {
		if path == "/terminate" {
			continue // compat port only - asserted by TestTerminateListenerSplit
		}
		if !registered[path] {
			t.Errorf("tier entry for %q (%v) but no such route on the main mux - stale entry or the route was never registered", path, tier)
		}
	}
}

// TestTerminateListenerSplit asserts the audit's 5556 correction: the
// /terminate kill switch lives on the compat listener ONLY. On the main mux
// it must fall through the catch-all to a 404 (never dispatch), and the
// compat handler must serve it. A middleware on the main mux cannot cover
// the 5556 listener, so this split is the guard against a LAN kill.
func TestTerminateListenerSplit(t *testing.T) {
	fix := keystonetest.NewServer(t)
	mux := (&App{}).MainHandler(fix.Server.RegisterRoutes)

	// Main mux: /terminate is not a registered route - the catch-all falls
	// through to the session routes and answers 404.
	rr := httptest.NewRequest("GET", "http://x/terminate", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, rr)
	if w.Code != http.StatusNotFound {
		t.Errorf("main mux /terminate = %d, want 404 (must be compat-port-only)", w.Code)
	}

	// Compat mux: /terminate answers 200 and invokes OnTerminate.
	terminated := false
	compat := (&App{OnTerminate: func() { terminated = true }}).CompatHandler()
	rr2 := httptest.NewRequest("GET", "http://127.0.0.1:5556/terminate", nil)
	w2 := httptest.NewRecorder()
	compat.ServeHTTP(w2, rr2)
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), `"success":true`) {
		t.Fatalf("compat /terminate = %d %s, want 200 success:true", w2.Code, w2.Body.String())
	}
	if !terminated {
		t.Error("compat /terminate did not invoke OnTerminate")
	}
}
