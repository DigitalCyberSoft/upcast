package fs

// inhibit.go is a small, cross-platform
// sleep inhibitor used to keep the desktop awake while it is actively serving
// a cast to a TV.
// The OS-specific mechanism lives in the build-tagged inhibit_<os>.go files.

import "sync"

// SleepInhibitor prevents the host from going to sleep (and, where the
// mechanism supports it, from idling) for as long as it is engaged.
//
// It is safe to call Engage, Release and Close repeatedly and from multiple
// goroutines: Engage is a no-op while already engaged, Release is a no-op
// while not engaged. On a platform with no supported mechanism every call is a
// best-effort no-op (with a single log line), so callers need no build tags of
// their own.
type SleepInhibitor struct {
	mu      sync.Mutex
	engaged bool
	st      inhibitState // OS-specific backing state (build-tagged)
}

// NewSleepInhibitor returns a released inhibitor.
func NewSleepInhibitor() *SleepInhibitor { return &SleepInhibitor{} }

// Engage asks the OS to stay awake. reason is a short human-readable label
// some backends surface (e.g. systemd-inhibit's --why). No-op if already
// engaged.
func (s *SleepInhibitor) Engage(reason string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.engaged {
		return
	}
	s.engaged = true
	s.st.engage(reason)
}

// Release drops the wake request, letting the OS sleep normally. No-op if not
// engaged.
func (s *SleepInhibitor) Release() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.engaged {
		return
	}
	s.engaged = false
	s.st.release()
}

// Close releases the inhibitor and frees any backing resources (e.g. the
// Windows worker goroutine). The inhibitor should not be reused after Close.
func (s *SleepInhibitor) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.engaged {
		s.engaged = false
		s.st.release()
	}
	s.st.close()
}

// inhibitNS is the log namespace shared by the per-OS inhibitor backends.
const inhibitNS = "upcast:fs"
