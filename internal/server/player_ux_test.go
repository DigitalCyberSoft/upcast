package server

// player_ux_test.go exercises the PWA's local ("This device") player UX logic
// added for the audio-on-by-default (#114), tap-to-pause (#2) and mute-toggle
// (#112) fixes. The handlers live in the embedded app.js (which cannot be
// imported - it touches the DOM/localStorage at load), so the assertions run
// the REAL code by extracting the self-contained functions and evaluating them
// against a tiny DOM/media stub in plain Node - no browser, no toolchain, no
// dependencies (same approach as TestTileArtJS). Skipped when node is absent.
//
// NOTE: this cannot confirm audio is AUDIBLE - headless/Node has no speaker and
// (per issue #114) even decodes muted/disabled streams. It proves the DOM/flag
// contract (unmuted, volume applied, track enabled); real-device confirmation of
// actual sound is still required after a rebuild.

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestPlayerUXJS runs the Node assertion runner (player_ux_test.js) against the
// embedded app.js and fails if any assertion fails or the runner exits non-zero.
func TestPlayerUXJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping PWA local-player UX unit test")
	}
	root, err := fs.Sub(appFS, "app")
	if err != nil {
		t.Fatalf("fs.Sub(appFS, app): %v", err)
	}
	appjs, err := fs.ReadFile(root, "app.js")
	if err != nil {
		t.Fatalf("read embedded app.js: %v", err)
	}
	appjsPath := filepath.Join(t.TempDir(), "app.js")
	if err := os.WriteFile(appjsPath, appjs, 0o600); err != nil {
		t.Fatalf("write app.js fixture: %v", err)
	}
	cmd := exec.Command(node, "player_ux_test.js", appjsPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("local-player UX JS assertions failed: %v\n%s", err, out)
	}
	t.Logf("PWA local-player UX JS assertions:\n%s", out)
}
