//go:build !windows

package transcode

// The pause/resume signal values are the platform contract of the buffering
// control: real signals on unix (the reference's DebugActiveProcess analog),
// no-ops on windows. Locking them here means a regression that turns the unix
// shim into a no-op is caught on every OS leg of CI, not just on Windows.

import (
	"syscall"
	"testing"
)

func TestStopContSignalUnix(t *testing.T) {
	if stopSignal != syscall.SIGSTOP {
		t.Errorf("stopSignal = %v, want SIGSTOP (%v)", stopSignal, syscall.SIGSTOP)
	}
	if contSignal != syscall.SIGCONT {
		t.Errorf("contSignal = %v, want SIGCONT (%v)", contSignal, syscall.SIGCONT)
	}
}
