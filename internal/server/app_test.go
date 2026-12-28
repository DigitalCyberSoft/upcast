package server

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestAppFSEmbed guards the go:embed layout: /app must serve the PWA files
// at the served root (fs.Sub(appFS, "app") - go:embed keeps the app/
// directory prefix).
func TestAppFSEmbed(t *testing.T) {
	root, err := fs.Sub(appFS, "app")
	if err != nil {
		t.Fatalf("fs.Sub(appFS, app): %v", err)
	}
	for _, f := range []string{"index.html", "app.js", "app.css", "sw.js", "manifest.webmanifest", "icon-192.png", "icon-512.png", "favicon.ico"} {
		if _, err := root.Open(f); err != nil {
			t.Errorf("appFS missing %s: %v", f, err)
		}
	}
}

// TestAppQualityPickerWiring guards the PWA quality picker (issue #5): the
// control must exist in the markup and be driven from /status.qualityPresets
// via /load-media?quality= - the wiring that makes the setting apply.
func TestAppQualityPickerWiring(t *testing.T) {
	root, err := fs.Sub(appFS, "app")
	if err != nil {
		t.Fatalf("fs.Sub(appFS, app): %v", err)
	}
	read := func(name string) string {
		t.Helper()
		b, err := fs.ReadFile(root, name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(b)
	}
	html := read("index.html")
	js := read("app.js")
	css := read("app.css")
	for _, want := range []string{`id="quality"`, `id="quality-menu"`} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html missing %s (quality picker markup)", want)
		}
	}
	for _, want := range []string{
		"function renderQuality", "qualityPresets", "quality=",
		"'quality-label'", "quality-menu",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing %q (quality picker wiring)", want)
		}
	}
	for _, want := range []string{".quality-menu", ".quality-row", ".quality-btn"} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css missing %q (quality picker styles)", want)
		}
	}
}

// --- night-mode token parity --------------------------------------------------
//
// app.css keeps two dark-palette layers that must stay in sync: the
// OS-driven @media (prefers-color-scheme: dark) override and the explicit
// :root[data-theme="dark"] choice (manual dark must look identical to Auto
// on a dark OS). And every token the dark layers override must exist in the
// :root light defaults - a dark-only token would silently inherit nothing
// and render as the initial (black) value.

var cssTokenRe = regexp.MustCompile(`--([a-z0-9-]+)\s*:`)

func TestPWADarkTokenParity(t *testing.T) {
	css, err := appFS.ReadFile("app/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	s := string(css)
	root := cssTokenSet(t, s, ":root {")
	dark := cssTokenSet(t, s, `:root[data-theme="dark"] {`)
	media := cssTokenSet(t, s, `:root:not([data-theme="light"]) {`)
	for name := range dark {
		if !root[name] {
			t.Errorf("dark palette overrides --%s, but :root never defines it", name)
		}
	}
	if !cssSetsEqual(dark, media) {
		t.Errorf("the two dark layers drifted apart:\n  [data-theme=dark]: %s\n  media query:      %s",
			cssSortedKeys(dark), cssSortedKeys(media))
	}
}

// cssTokenSet extracts the custom-property names of the first block that
// follows the LAST occurrence of selector (the file's header comment quotes
// the selectors too - the real block is the last one).
func cssTokenSet(t *testing.T, css, selector string) map[string]bool {
	t.Helper()
	i := strings.LastIndex(css, selector)
	if i < 0 {
		t.Fatalf("selector %q not found in app.css", selector)
	}
	open := strings.Index(css[i:], "{")
	if open < 0 {
		t.Fatalf("no block after %q", selector)
	}
	end := strings.Index(css[i+open:], "}")
	if end < 0 {
		t.Fatalf("unterminated block after %q", selector)
	}
	block := css[i+open : i+open+end]
	tokens := map[string]bool{}
	for _, m := range cssTokenRe.FindAllStringSubmatch(block, -1) {
		tokens[m[1]] = true
	}
	if len(tokens) == 0 {
		t.Fatalf("no custom properties found in the block after %q", selector)
	}
	return tokens
}

func cssSetsEqual(a, b map[string]bool) bool {
	for k := range a {
		if !b[k] {
			return false
		}
	}
	for k := range b {
		if !a[k] {
			return false
		}
	}
	return true
}

func cssSortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, "--"+k)
	}
	sort.Strings(out)
	return out
}

// TestAppMediaSessionAnchor guards the issue-#14 close-out wiring: the PWA is
// a remote controller (the phone plays nothing locally), and Android Chrome
// only surfaces lock-screen/media controls while an <audio>/<video> element
// plays - so a hidden silent-audio anchor was added. This test is a
// structural regression guard (the repo has no JS test runner): the anchor
// element must exist in index.html, app.js must start it in the cast user
// gesture, sync it to the cast play state on every status poll, and pause it
// on every stop path. The pure state mapping (anchorTargetState: the anchor
// plays iff sessionId && isPlaying) is kept to one line for reviewability;
// real-device verification (TV2 + Android phone) is tracked on the issue.
func TestAppMediaSessionAnchor(t *testing.T) {
	root, err := fs.Sub(appFS, "app")
	if err != nil {
		t.Fatalf("fs.Sub(appFS, app): %v", err)
	}
	read := func(name string) string {
		t.Helper()
		b, err := fs.ReadFile(root, name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(b)
	}
	html := read("index.html")
	css := read("app.css")
	js := read("app.js")

	// index.html: the anchor element exists, is inert, and uses a silent
	// data-URI source (no network, CSP-safe).
	for _, want := range []string{
		`id="ms-anchor"`, "loop", "playsinline", "hidden",
		`src="data:audio/wav;base64,`, "volume=\"0.01\"",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html missing ms-anchor attribute/feature %q", want)
		}
	}
	if !strings.Contains(css, "#ms-anchor { display: none; }") {
		t.Errorf("app.css missing the #ms-anchor hide rule")
	}

	// app.js: the anchor is grabbed at boot and driven by the state mapping.
	for _, want := range []string{
		"function anchorTargetState", "function syncMsAnchor",
		"function startMsAnchor", "function pauseMsAnchor",
		"document.getElementById('ms-anchor')", // boot grab
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing %q", want)
		}
	}

	// app.js: the anchor is started inside the cast user gesture (pickDevice),
	// synced from every status snapshot, and paused on every stop/failure path
	// so the lock-screen notification appears and clears with the cast.
	for _, want := range []string{
		"startMsAnchor(); // user gesture",                                      // pickDevice
		"syncMsAnchor(j); // anchor plays only while a live session is playing", // pollStatus
		"syncMsAnchor(j); // mirror cast play state",                            // updateMediaSession
		"pauseMsAnchor(); // clear the lock-screen notification immediately",    // stopPlayback
		"pauseMsAnchor(); // no session → no lock-screen notification",          // disconnectCast
		"pauseMsAnchor(); // cast failed",                                       // pickDevice catch
		"pauseMsAnchor(); // server gone/slow",                                  // pollStatus fetch error/timeout
		"pauseMsAnchor(); updateDiagnosticBanner(null); return; }",              // pollStatus !success branch
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing anchor call site %q", want)
		}
	}
}

// TestPWAViewStateContract keeps the F5 view-restore pieces (issue #46) in
// sync across the two files that touch them: app.js owns the descriptor logic
// and index.html's pre-paint inline script owns the first-paint stamp. If the
// storage key or the data-view stamp ever drifts between the two, a reload
// silently loses the saved view - the exact failure this feature exists to fix.
func TestPWAViewStateContract(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := fs.ReadFile(appFS, "app/"+name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(b)
	}
	js := read("app.js")
	html := read("index.html")

	const viewKey = "upcast.pwa.view"       // sessionStorage F5 descriptor
	const lastTabKey = "upcast.pwa.lastTab" // localStorage tab for new tabs
	for _, f := range []struct{ name, body string }{
		{"app.js", js},
		{"index.html", html},
	} {
		if !strings.Contains(f.body, viewKey) {
			t.Errorf("%s: missing %s key (descriptor is written/read from it)", f.name, viewKey)
		}
	}
	if !strings.Contains(js, lastTabKey) {
		t.Errorf("app.js: missing %s key (last-tab mirror)", lastTabKey)
	}
	// The pre-paint script must stamp html[data-view] for the series/player
	// views and app.js must clear it once boot+restore own the DOM, or the
	// CSS stand-in rules keep hiding the library view forever.
	if !strings.Contains(html, "data-view") || !strings.Contains(html, "sessionStorage.getItem('"+viewKey+"'") {
		t.Errorf("index.html: pre-paint script must read %s and stamp data-view", viewKey)
	}
	if !strings.Contains(js, "removeAttribute('data-view')") {
		t.Errorf("app.js: boot/restore must remove the pre-paint data-view stamp")
	}
	// The descriptor version is shared between the pre-paint stamp and the
	// restore logic - a future descriptor change must touch both.
	if !strings.Contains(html, "v.v === 1") || !strings.Contains(js, "VIEW_STATE_VERSION = 1") {
		t.Errorf("descriptor version must stay in sync between index.html and app.js")
	}
	// Address-bar routing (issue #106): entering a series/movie now updates the
	// URL via the history API, and a popstate listener reconciles the browser
	// Back button. This deliberately reverses the original issue #46 no-routing
	// stance per the user request. sessionStorage remains the F5-restore
	// authority (the router only reflects state and drives Back/Forward).
	if !strings.Contains(js, "history.pushState") || !strings.Contains(js, "popstate") {
		t.Errorf("app.js: series/player navigation must update the address bar via history routing (pushState + popstate)")
	}
}

// TestAppRoutesNoPublicDir: the main mux needs no files on disk. The favicon comes
// from the binary for any caller, and the root leads to the web app.
func TestAppRoutesNoPublicDir(t *testing.T) {
	app := NewApp(nil, nil)
	mux := app.MainHandler(nil)

	do := func(method, path, remote string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// /favicon.ico is served from the embed (TierMedia - always reachable), so
	// it works with no public/ dir on disk and from any caller (loopback or LAN).
	for _, remote := range []string{"127.0.0.1:1234", "192.168.1.23:4567"} {
		rec := do("GET", "/favicon.ico", remote)
		if rec.Code != http.StatusOK {
			t.Fatalf("/favicon.ico from %s: got %d, want 200 (embedded, no public/ dir)", remote, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "image/x-icon" {
			t.Errorf("/favicon.ico from %s Content-Type: got %q, want image/x-icon", remote, ct)
		}
		if rec.Body.Len() == 0 {
			t.Errorf("/favicon.ico from %s: empty body", remote)
		}
	}

	// Root redirects to the PWA.
	rec := do("GET", "/", "127.0.0.1:1234")
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/app/" {
		t.Fatalf("/ (loopback): got %d Location=%q, want 302 /app/", rec.Code, rec.Header().Get("Location"))
	}

	// The PWA itself still serves (the redirect's target).
	rec = do("GET", "/app/", "127.0.0.1:1234")
	if rec.Code != http.StatusOK {
		t.Errorf("/app/: got %d, want 200", rec.Code)
	}
}
