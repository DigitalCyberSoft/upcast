package fs

// inhibit_test.go - public-API behaviour of the SleepInhibitor (module 70,
// stay-awake). The state machine (idempotent Engage/Release, safe Close, nil
// receiver) lives in the shared type, independent of the OS backend, so these
// tests run on every platform. Every test runs with PATH="" so the OS
// backends that look up an external tool (systemd-inhibit / caffeinate) take
// their no-op fallback - hermetic, no child processes. The Linux backend's
// real spawn/release cycle is covered separately in inhibit_linux_test.go.

import "testing"

// noPathInhibitor returns a fresh inhibitor with PATH="" so Engage is a
// logged no-op at the backend level (the engaged state still flips - that is
// exactly what the no-op contract promises the callers).
func noPathInhibitor(t *testing.T) *SleepInhibitor {
	t.Helper()
	t.Setenv("PATH", "")
	return NewSleepInhibitor()
}

func TestSleepInhibitorEngageReleaseReengage(t *testing.T) {
	s := noPathInhibitor(t)

	// Engage from idle: engaged.
	s.Engage("test-reason")
	if !s.engaged {
		t.Fatal("Engage did not set engaged")
	}

	// Engage while engaged: no-op (idempotent - the second BUFFERING/PLAYING
	// event must not double-engage the backend).
	s.Engage("test-reason")
	if !s.engaged {
		t.Fatal("idempotent Engage dropped the lock")
	}

	// Release: back to idle.
	s.Release()
	if s.engaged {
		t.Fatal("Release did not clear engaged")
	}

	// Release while idle: no-op.
	s.Release()
	if s.engaged {
		t.Fatal("Release while idle engaged")
	}

	// Engage -> Release -> Engage re-engages (a new cast after an old one).
	s.Engage("test-reason")
	if !s.engaged {
		t.Fatal("re-Engage after Release did not engage")
	}
	s.Close()
}

func TestSleepInhibitorCloseIsIdempotent(t *testing.T) {
	s := noPathInhibitor(t)
	s.Engage("test-reason")
	if !s.engaged {
		t.Fatal("Engage did not set engaged")
	}

	// Close releases a held lock.
	s.Close()
	if s.engaged {
		t.Fatal("Close left the lock engaged")
	}

	// A second Close (and a stray Engage/Release afterwards) are safe.
	s.Close()
	s.Engage("after-close")
	s.Release()
	s.Close()
}

func TestSleepInhibitorNilReceiverSafe(t *testing.T) {
	var s *SleepInhibitor
	// All methods guard s == nil; none may panic.
	s.Engage("test-reason")
	s.Release()
	s.Close()
}

func TestSleepInhibitorConcurrentEngageRelease(t *testing.T) {
	// The mutex must serialize Engage/Release/Close from multiple goroutines
	// without a data race (run with -race). No assertions beyond completion:
	// a race or a panic fails the test.
	s := noPathInhibitor(t)
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 50; j++ {
				s.Engage("test-reason")
				s.Release()
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	s.Close()
}
