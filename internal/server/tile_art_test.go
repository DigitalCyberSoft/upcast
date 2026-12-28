package server

// tile_art_test.go exercises the PWA's tile-art logic (issue #16 close-out):
// the deterministic color+letter fallback must be stable, bounded and sane so
// a future edit cannot silently reshuffle every tile's color. The three
// functions are pure JS in the embedded app.js (which cannot be imported - it
// touches localStorage/DOM at load), so the assertions run the REAL code by
// extracting the self-contained definitions and evaluating them in plain
// Node - no browser, no toolchain, no dependencies. Skipped when node is not
// installed (the test machine / CI has it).

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestTileArtJS runs the Node assertion runner (tile_art_test.js) against the
// embedded app.js and fails if any assertion fails or the runner exits
// non-zero.
func TestTileArtJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping PWA tile-art unit test")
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
	cmd := exec.Command(node, "tile_art_test.js", appjsPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tile-art JS assertions failed: %v\n%s", err, out)
	}
	t.Logf("PWA tile-art JS assertions:\n%s", out)
}
