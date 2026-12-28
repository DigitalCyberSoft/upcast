package server

// cast_connect_test.go runs the Node assertion runner (cast_connect_test.js)
// against the embedded app.js, exercising the PWA's patient cast-connect logic
// (castConnectWithRetry + castAlreadyLive): retry a slow/dropped connect, keep
// the selection, recover a session that came up despite a client-side timeout,
// stop on a definite server rejection, and give up cleanly. The handlers live in
// app.js (which cannot be imported - it touches the DOM at load), so the REAL
// functions are extracted and evaluated against scripted stubs in plain Node -
// no browser, no toolchain (same approach as TestPlayerUXJS). Skipped when node
// is absent.

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCastConnectJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping PWA cast-connect unit test")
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
	cmd := exec.Command(node, "cast_connect_test.js", appjsPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cast-connect JS assertions failed: %v\n%s", err, out)
	}
	t.Logf("PWA cast-connect JS assertions:\n%s", out)
}
