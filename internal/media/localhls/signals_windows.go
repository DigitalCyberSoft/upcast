//go:build windows

package localhls

// Pause/resume signals for the consumption-gated forward-buffer control. SIGSTOP
// and SIGCONT are undefined on Windows, so these are no-op values; the throttle
// call site in localhls.go is already guarded by runtime.GOOS != "windows", so
// they are never delivered - they exist only so the package builds on Windows
// (the deployed server is Linux). Mirrors internal/media/transcode.
import "syscall"

var stopSignal = syscall.Signal(0)
var contSignal = syscall.Signal(0)
