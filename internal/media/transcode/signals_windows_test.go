//go:build windows

package transcode

// SIGSTOP/SIGCONT are undefined on Windows, so the shim supplies no-op
// signals; the pause/resume call sites in transcode.go are guarded by
// runtime.GOOS != "windows" and never deliver them. This test locks the
// no-op contract so the values cannot drift back into undefined territory.

import (
	"syscall"
	"testing"
)

func TestStopContSignalWindows(t *testing.T) {
	if stopSignal != syscall.Signal(0) {
		t.Errorf("stopSignal = %v, want no-op Signal(0)", stopSignal)
	}
	if contSignal != syscall.Signal(0) {
		t.Errorf("contSignal = %v, want no-op Signal(0)", contSignal)
	}
}
