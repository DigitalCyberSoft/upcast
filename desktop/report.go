// report.go wires the toolbar "bug_report" icon to the upcast "Report a
// problem" flow (issue #108), replacing the dead legacy Videostream mailto/
// "Attach Me" behavior. On click it opens the upcast GitHub issues page in the
// browser and, in the background, fetches the local server's /diagnostics
// bundle and saves it to a file the user can attach.

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// issuesURL is the upcast new-issue page (no Videostream, no getvideostream.com).
const issuesURL = "https://github.com/DigitalCyberSoft/upcast/issues/new"

// openBrowser opens url in the user's default browser (best-effort, per OS).
// It returns without waiting for the browser to exit.
func openBrowser(url string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		return exec.Command("open", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}

// saveDiagnostics writes the bundle to a timestamped file in the user's home
// directory (falling back to the OS temp dir) and returns the path.
func saveDiagnostics(text string) (string, error) {
	name := "upcast-diagnostics-" + time.Now().Format("20060102-150405") + ".txt"
	dir, err := os.UserHomeDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		// Home may be read-only in unusual setups; fall back to the temp dir.
		path = filepath.Join(os.TempDir(), name)
		if err2 := os.WriteFile(path, []byte(text), 0o644); err2 != nil {
			return "", err2
		}
	}
	return path, nil
}

// reportProblem opens the upcast issues page and, off the UI goroutine, fetches
// and saves the local server's diagnostics bundle so the user has a file to
// attach. Robust and non-blocking: failures degrade to a toast, and the browser
// still opens even when the server fetch fails.
func (a *App) reportProblem() {
	if err := openBrowser(issuesURL); err != nil {
		a.toast("Report a problem at " + issuesURL)
	} else {
		a.toast("Opening the upcast issues page…")
	}
	go func() {
		text, err := a.cli.Diagnostics()
		if err != nil {
			a.do(func(a *App) { a.toast("Diagnostics unavailable: " + err.Error()) })
			return
		}
		path, err := saveDiagnostics(text)
		if err != nil {
			a.do(func(a *App) { a.toast("Could not save diagnostics: " + err.Error()) })
			return
		}
		a.do(func(a *App) { a.toast("Diagnostics saved — attach this file: " + path) })
	}()
}
