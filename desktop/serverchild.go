// The packaged-app layout (issue #7): on macOS the Gio GUI is the .app's main
// executable and the Upcast server ships as a sibling helper binary inside the
// same bundle:
//
//	Upcast.app/Contents/
//	  Info.plist
//	  MacOS/upcast-desktop        # this GUI
//	  Helpers/upcast-server       # the server child (cmd/upcast-server)
//
// One bundle → one signature, one Local-Network prompt, and the server child
// inherits the GUI as its "responsible process" for TCC — which is what lets
// the first-run ~/Downloads prompt actually appear instead of being silently
// denied to a headless process. Off-mac, and in dev layouts without a bundle,
// this file is a no-op: Linux/Windows keep launching the server
// independently, and a dev server already answering (UPCAST_URL /
// -server pointing elsewhere) always wins.

package main

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// spawnBundledServer starts the bundled upcast-server helper when the GUI
// runs from an Upcast.app bundle on macOS and no server is already answering
// at serverURL. Returns the running child, or nil when nothing was spawned.
// The caller is responsible for stopBundledServer on GUI exit.
func spawnBundledServer(serverURL string) (*exec.Cmd, error) {
	if runtime.GOOS != "darwin" {
		return nil, nil // Linux/Windows: the server runs independently
	}
	if serverReachable(serverURL, 400*time.Millisecond) {
		return nil, nil // a server is already up (dev run, or older install)
	}
	helper, _, ok := bundledLayout()
	if !ok {
		return nil, nil // not running from an .app bundle (dev binary)
	}
	if _, err := os.Stat(helper); err != nil {
		return nil, fmt.Errorf("bundled server helper missing: %s", helper)
	}
	cmd := exec.Command(helper)
	// The legacy /ui static tree (public/) was removed (refs #40): the browser
	// client is now the PWA embedded in the server binary, so the child needs no
	// UPCAST_PUBLIC_DIR and just inherits the GUI's environment.
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting bundled server: %v", err)
	}
	// Wait for readiness: the GUI's first /status poll must not race a
	// still-booting server.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if serverReachable(serverURL, 300*time.Millisecond) {
			return cmd, nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	return nil, fmt.Errorf("bundled server did not answer %s within 10s", serverURL)
}

// stopBundledServer terminates the spawned server child on GUI exit (the
// server's own SIGINT handler shuts the HTTP listeners down cleanly).
func stopBundledServer(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(os.Interrupt)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

// serverReachable probes the /vs-installed endpoint with a bounded timeout.
func serverReachable(serverURL string, timeout time.Duration) bool {
	hc := &http.Client{Timeout: timeout}
	resp, err := hc.Get(strings.TrimRight(serverURL, "/") + "/vs-installed")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// bundledLayout resolves the sibling helper and the Resources/public tree
// relative to the running GUI executable. The path is symlink-resolved (an
// .app installed anywhere — or reached through a symlink — must still find
// its helper). ok is false for any non-bundle layout (dev binary,
// /usr/local/bin, …), which makes the spawn a no-op.
func bundledLayout() (helper, publicDir string, ok bool) {
	exe, err := os.Executable()
	if err != nil {
		return "", "", false
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		real = exe
	}
	return resolveBundleLayout(real)
}

// resolveBundleLayout maps a resolved executable path to the bundle layout.
// Pure (no os.Executable), so the layout rules are unit-testable
// cross-platform; the macOS-only gate lives in the spawn caller.
func resolveBundleLayout(exe string) (helper, publicDir string, ok bool) {
	dir := filepath.Dir(exe)
	if filepath.Base(dir) != "MacOS" {
		return "", "", false
	}
	contents := filepath.Dir(dir)
	if filepath.Base(contents) != "Contents" {
		return "", "", false
	}
	return filepath.Join(contents, "Helpers", "upcast-server"),
		filepath.Join(contents, "Resources", "public"), true
}
