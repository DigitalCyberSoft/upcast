package server

// diagnostics_test.go proves the issue #108 bundle: the renderer emits the
// expected sections AND never leaks a secret (a seeded fake key is scrubbed),
// and the /diagnostics endpoint is TierRead - reachable from loopback, refused
// from a plain-LAN caller on a localhost-only box - and downloads as a named
// attachment.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// sampleDiagData is a representative provider payload carrying a seeded fake
// secret in RedactValues (so the redaction backstop is exercised).
func sampleDiagData(secret string) DiagnosticsData {
	return DiagnosticsData{
		Version:           "vTEST-1.2.3",
		ComputerName:      "test-box",
		DataDir:           "/home/tester/.upcast",
		FFmpegPath:        "ffmpeg",
		FFprobePath:       "ffprobe",
		Port:              5557,
		CompatPort:        5556,
		LocalIPs:          []string{"192.168.1.42"},
		PublishLAN:        false,
		MetadataEnabled:   true,
		TMDBKeyConfigured: true,
		AuthKeyCount:      2,
		WebRTCPubkeyCount: 1,
		Scanning:          false,
		LastSyncUnixMs:    1_700_000_000_000,
		MediaFileCount:    123,
		WatchedRoots:      []string{"/media/movies", "/media/shows"},
		RecentWatched:     []DiagRecentItem{{Name: "E01.mkv", Percent: 42}},
		CastDevices:       []DiagCastDevice{{Name: "Living Room TV", Address: "192.168.1.9:8009", Model: "Chromecast"}},
		CastDiagnostic:    "",
		SessionID:         "cast-session-1",
		DesktopConnected:  true,
		Playing:           true,
		NowPlayingTitle:   "Something",
		NowPlayingPath:    "/media/shows/E01.mkv",
		CurrentTime:       61,
		Duration:          3600,
		RedactValues:      []string{secret},
	}
}

// TestDiagnosticsRenderRedactsSecrets is the pure-builder proof: a secret that
// leaked into a log line is scrubbed, and the required sections are present.
func TestDiagnosticsRenderRedactsSecrets(t *testing.T) {
	const secret = "TMDB_FAKE_KEY_9f8e7d6c5b4a_should_never_appear"
	rep := diagReport{
		Now:          processStart, // any fixed time
		GOOS:         "linux",
		GOARCH:       "amd64",
		GoVersion:    "goX",
		Data:         sampleDiagData(secret),
		CallerIP:     "127.0.0.1",
		CallerClass:  "loopback (this machine)",
		LogTail:      []string{"[00:00:00.000] videostream-native:x leaking " + secret + " into a log line"},
		RecentErrors: []string{"[00:00:00.000] pkg ERROR boom " + secret},
	}
	out := renderDiagnostics(rep)

	if strings.Contains(out, secret) {
		t.Fatalf("bundle leaked the seeded secret %q:\n%s", secret, out)
	}
	if !strings.Contains(out, redactedMarker) {
		t.Errorf("bundle did not contain the %q marker (redaction did not run)", redactedMarker)
	}
	for _, want := range []string{
		"UPCAST DIAGNOSTICS",
		"Version:        vTEST-1.2.3",
		"== Transcode capability ==",
		"== Cast devices ==",
		"Living Room TV",
		"== Library ==",
		"/media/movies",
		"== Features (redaction-safe) ==",
		"TMDB API key:   [configured] (redacted)",
		"== Server log (tail) ==",
		"== Recent errors ==",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("bundle missing expected section/line %q", want)
		}
	}
}

// TestDiagnosticsEndpoint drives the real mounted route through the tier gate:
// loopback downloads the named attachment with the sections, and a plain-LAN
// caller on a localhost-only box is refused (TierRead). A secret seeded into
// the live log ring must not survive into the served body.
func TestDiagnosticsEndpoint(t *testing.T) {
	const secret = "AUTHKEY_FAKE_abcdef0123456789_never_served"
	app := &App{
		EnforceAccess: true,
		Diagnostics: func() DiagnosticsData {
			d := sampleDiagData(secret)
			return d
		},
	}
	h := app.MainHandler(nil)

	// Seed a log line carrying the secret; the handler's tail must include it,
	// and redaction must scrub it end-to-end.
	log.Infof("diagtest", "boot with fake key %s in the log", secret)

	// Loopback: 200, attachment, sections, no secret.
	req := httptest.NewRequest("GET", "http://x/diagnostics", nil)
	req.RemoteAddr = "127.0.0.1:5557"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("loopback /diagnostics = %d, want 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
	cd := w.Header().Get("Content-Disposition")
	if !strings.Contains(cd, "attachment") || !strings.Contains(cd, "upcast-diagnostics-") || !strings.Contains(cd, ".txt") {
		t.Errorf("Content-Disposition = %q, want an upcast-diagnostics-*.txt attachment", cd)
	}
	body := w.Body.String()
	if !strings.Contains(body, "UPCAST DIAGNOSTICS") || !strings.Contains(body, "vTEST-1.2.3") {
		t.Errorf("body missing header/version:\n%s", body)
	}
	if strings.Contains(body, secret) {
		t.Fatalf("served bundle leaked the seeded secret %q", secret)
	}
	if !strings.Contains(body, redactedMarker) {
		t.Errorf("served bundle did not redact the seeded log secret")
	}

	// Plain-LAN caller on a localhost-only box: refused (TierRead, unpublished).
	req2 := httptest.NewRequest("GET", "http://x/diagnostics", nil)
	req2.RemoteAddr = "192.168.1.41:5557"
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusForbidden {
		t.Errorf("LAN /diagnostics on localhost-only = %d, want 403 (TierRead)", w2.Code)
	}

	// HEAD is allowed and carries the headers with no body.
	req3 := httptest.NewRequest("HEAD", "http://x/diagnostics", nil)
	req3.RemoteAddr = "127.0.0.1:5557"
	w3 := httptest.NewRecorder()
	h.ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK || w3.Body.Len() != 0 {
		t.Errorf("HEAD /diagnostics = %d bodylen %d, want 200 with empty body", w3.Code, w3.Body.Len())
	}
}

// TestDiagnosticsNilProviderIsSafe proves a bare App (no Diagnostics wired, the
// audit/appsim shape) still renders a bundle from runtime facts alone.
func TestDiagnosticsNilProviderIsSafe(t *testing.T) {
	app := &App{EnforceAccess: true}
	h := app.MainHandler(nil)
	req := httptest.NewRequest("GET", "http://x/diagnostics", nil)
	req.RemoteAddr = "127.0.0.1:5557"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("nil-provider /diagnostics = %d, want 200", w.Code)
	}
	if !strings.Contains(w.Body.String(), "UPCAST DIAGNOSTICS") {
		t.Errorf("nil-provider bundle missing header:\n%s", w.Body.String())
	}
}
