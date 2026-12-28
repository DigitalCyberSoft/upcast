package server

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// TestVersionedShellFingerprints checks that index.html's asset refs are
// rewritten with the content-hash version and served no-cache (refs #103).
func TestVersionedShellFingerprints(t *testing.T) {
	if assetVersion == "" {
		t.Fatal("assetVersion is empty")
	}
	rec := httptest.NewRecorder()
	serveVersionedShell(rec)
	body := rec.Body.String()
	if !strings.Contains(body, `src="app.js?v=`+assetVersion+`"`) {
		t.Errorf("shell missing fingerprinted app.js (?v=%s)", assetVersion)
	}
	if !strings.Contains(body, `href="app.css?v=`+assetVersion+`"`) {
		t.Errorf("shell missing fingerprinted app.css (?v=%s)", assetVersion)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("shell Cache-Control = %q, want no-cache", got)
	}
}

// TestVersionedSWStampsCacheName checks that sw.js's cache name is stamped with
// the asset version so its precache rotates per build.
func TestVersionedSWStampsCacheName(t *testing.T) {
	rec := httptest.NewRecorder()
	serveVersionedSW(rec)
	body := rec.Body.String()
	if !strings.Contains(body, "upcast-shell-"+assetVersion) {
		t.Errorf("sw.js cache name not stamped with %s", assetVersion)
	}
	if strings.Contains(body, "'upcast-shell-v9'") {
		t.Error("sw.js still carries the static cache name")
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("sw.js Cache-Control = %q, want no-cache", got)
	}
}
