//go:build linux

package fs

// inhibit_linux_test.go - the Linux systemd-inhibit backend (module 70). The
// no-op fallback path is asserted hermetically (PATH="" so LookPath fails);
// the real spawn/release cycle runs only when systemd-inhibit is actually
// present, otherwise it is skipped so CI without logind stays green.

import (
	"os/exec"
	"syscall"
	"testing"
)

func TestInhibitLinuxNoProcessWithoutSystemdInhibit(t *testing.T) {
	t.Setenv("PATH", "")
	s := NewSleepInhibitor()
	s.Engage("test-reason")
	if !s.engaged {
		t.Fatal("Engage did not set engaged")
	}
	if s.st.cmd != nil {
		t.Fatal("Engage with systemd-inhibit missing spawned a process")
	}
	// Release on the no-op path must be a clean no-op too.
	s.Release()
	if s.engaged {
		t.Fatal("Release did not clear engaged")
	}
	if s.st.cmd != nil {
		t.Fatal("Release left a process behind")
	}
	s.Close()
}

func TestInhibitLinuxSpawnAndRelease(t *testing.T) {
	if _, err := exec.LookPath("systemd-inhibit"); err != nil {
		t.Skip("systemd-inhibit not present; skipping live backend check")
	}
	s := NewSleepInhibitor()

	s.Engage("upcast-test")
	if !s.engaged {
		t.Fatal("Engage did not set engaged")
	}
	if s.st.cmd == nil || s.st.cmd.Process == nil {
		t.Fatal("Engage did not spawn systemd-inhibit")
	}
	// The inhibit+sleep pair must be alive while engaged.
	if err := s.st.cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("systemd-inhibit not alive while engaged: %v", err)
	}

	s.Release()
	if s.engaged {
		t.Fatal("Release did not clear engaged")
	}
	if s.st.cmd != nil {
		t.Fatal("Release did not reap the systemd-inhibit process")
	}
	s.Close()
}
