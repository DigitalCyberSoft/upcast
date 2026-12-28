package session

// cast_inhibit_test.go - sleep-inhibitor (stay-awake, issue #27) tests at the
// cast-event level. They drive CastSession.handleEvent with a fake cast event
// stream and assert the wake-lock engages/releases on the right transitions,
// plus the G1 regression: closing the UI mid-cast must NOT drop the lock
// while the headless (mobile-driven) cast keeps playing - the lock is
// released only when the cast itself ends or the session finally closes.
//
// The concrete fs.SleepInhibitor is replaced by a recording spy through the
// wakeLocker seam, so no OS sleep mechanism is touched.

import (
	"sync"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/cast"
)

// inhibitorSpy records Engage/Release/Close calls in place of the real
// fs.SleepInhibitor (injected via the wakeLocker seam). It mirrors the real
// inhibitor's semantics exactly: Engage is a no-op while already engaged and
// Release is a no-op while idle, so the counts reflect actual backend
// engages/releases, not call volume.
type inhibitorSpy struct {
	mu       sync.Mutex
	engages  int
	releases int
	closes   int
	engaged  bool
}

func (s *inhibitorSpy) Engage(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.engaged {
		return
	}
	s.engages++
	s.engaged = true
}

func (s *inhibitorSpy) Release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.engaged {
		return
	}
	s.releases++
	s.engaged = false
}

func (s *inhibitorSpy) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closes++
}

// lockHeld reports whether the spy currently holds the wake-lock.
func (s *inhibitorSpy) lockHeld() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.engaged
}

// counts returns the total Engage/Release/Close calls recorded so far.
func (s *inhibitorSpy) counts() (engages, releases, closes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.engages, s.releases, s.closes
}

// newInhibitTestSession builds a DesktopSession (over a headless protocol
// session so UI traffic is dropped) whose inhibitor is a recording spy. The
// manager from newHeadlessManager supplies the store/library/cfg plumbing.
func newInhibitTestSession(t *testing.T) (*DesktopSession, *inhibitorSpy) {
	t.Helper()
	mgr, _ := newHeadlessManager(t)
	ds := NewDesktopSession(mgr, headlessSession{})
	spy := &inhibitorSpy{}
	ds.inhibitor = spy
	t.Cleanup(ds.Close)
	return ds, spy
}

// TestCastInhibitEventTransitions drives BUFFERING→PLAYING→PAUSED→IDLE
// through handleEvent and asserts the wake-lock follows the cast lifetime.
func TestCastInhibitEventTransitions(t *testing.T) {
	ds, spy := newInhibitTestSession(t)
	cs := ds.cast

	// BUFFERING engages (the receiver is actively buffering our media).
	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStateBuffering})
	if !spy.lockHeld() {
		t.Fatal("BUFFERING did not engage the wake-lock")
	}

	// PLAYING re-engages (idempotent - no second backend engage).
	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStatePlaying})
	if !spy.lockHeld() {
		t.Fatal("PLAYING dropped the wake-lock")
	}
	if engages, _, _ := spy.counts(); engages != 1 {
		t.Fatalf("PLAYING after BUFFERING double-engaged: %d engages", engages)
	}

	// PAUSED keeps the lock (documented: the cast is still live and may
	// resume; releasing it would let the host sleep and kill the cast).
	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStatePaused})
	if !spy.lockHeld() {
		t.Fatal("PAUSED dropped the wake-lock")
	}

	// IDLE (FINISHED) releases - nothing left to stay awake for.
	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStateIDLE, IdleReason: "FINISHED"})
	if spy.lockHeld() {
		t.Fatal("IDLE/FINISHED kept the wake-lock")
	}

	// A second IDLE is a no-op at the inhibitor level.
	releases, _, _ := spy.counts()
	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStateIDLE, IdleReason: "STOPPED"})
	if rel2, _, _ := spy.counts(); rel2 != releases {
		t.Fatalf("second IDLE released again (%d -> %d)", releases, rel2)
	}
}

// TestCastInhibitSessionDisconnectedReleases asserts a dead cast session
// releases the wake-lock.
func TestCastInhibitSessionDisconnectedReleases(t *testing.T) {
	ds, spy := newInhibitTestSession(t)
	cs := ds.cast

	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStatePlaying})
	if !spy.lockHeld() {
		t.Fatal("PLAYING did not engage the wake-lock")
	}
	cs.handleEvent(nil, cast.SessionDisconnected{Reason: "receiver closed the session"})
	if spy.lockHeld() {
		t.Fatal("SessionDisconnected kept the wake-lock")
	}
}

// TestCastInhibitUICloseKeepsLockWhilePlaying is the G1 regression: the
// wake-lock is bound to the CAST lifetime, not the UI connection. Closing the
// browser mid-cast must keep the host awake while the headless (mobile-
// driven) cast keeps playing; the lock is released when the cast ends and
// finally released+closed by the session Close.
func TestCastInhibitUICloseKeepsLockWhilePlaying(t *testing.T) {
	ds, spy := newInhibitTestSession(t)
	cs := ds.cast

	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStatePlaying})
	if !spy.lockHeld() {
		t.Fatal("PLAYING did not engage the wake-lock")
	}

	// Browser tab closes while the cast plays.
	ds.CloseUI()
	if !spy.lockHeld() {
		t.Fatal("CloseUI released the wake-lock while the cast is still playing (G1)")
	}
	if _, _, closes := spy.counts(); closes != 0 {
		t.Fatalf("CloseUI closed the inhibitor while the cast is still playing (G1): %d closes", closes)
	}

	// The cast then ends on its own (receiver IDLE) - the still-live event
	// loop releases the lock.
	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStateIDLE, IdleReason: "STOPPED"})
	if spy.lockHeld() {
		t.Fatal("IDLE after CloseUI kept the wake-lock")
	}

	// The final session Close releases+closes the inhibitor (idempotent with
	// the IDLE release above).
	ds.Close()
	if spy.lockHeld() {
		t.Fatal("session Close left the wake-lock engaged")
	}
	if _, _, closes := spy.counts(); closes != 1 {
		t.Fatalf("session Close did not close the inhibitor exactly once: %d closes", closes)
	}
}

// TestCastInhibitUICloseWhileIdleLeavesLockUntouched asserts CloseUI on a
// session with no active cast leaves the inhibitor alone (it stays available
// for a later mobile-driven cast on the surviving session).
func TestCastInhibitUICloseWhileIdleLeavesLockUntouched(t *testing.T) {
	ds, spy := newInhibitTestSession(t)

	ds.CloseUI()
	if engages, releases, closes := spy.counts(); engages != 0 || releases != 0 || closes != 0 {
		t.Fatalf("CloseUI touched the idle wake-lock (engages=%d releases=%d closes=%d)", engages, releases, closes)
	}
}

// TestManagerRetireDesktopKeepsLockUntilShutdown covers the manager half of
// G1: a session retired by its UI disconnect is only fully closed (wake-lock
// released+closed) when the server shuts down - never leaked awake, never
// dropped early.
func TestManagerRetireDesktopKeepsLockUntilShutdown(t *testing.T) {
	mgr, _ := newHeadlessManager(t)
	ds := NewDesktopSession(mgr, headlessSession{})
	spy := &inhibitorSpy{}
	ds.inhibitor = spy

	cs := ds.cast
	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStatePlaying})

	// The UI disconnects; the session survives for the mobile API.
	mgr.retireDesktop(ds)
	if !spy.lockHeld() {
		t.Fatal("retireDesktop released the wake-lock while the cast is still playing (G1)")
	}

	// The cast ends while headless - released by the live event loop.
	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStateIDLE, IdleReason: "STOPPED"})
	if spy.lockHeld() {
		t.Fatal("IDLE after retire kept the wake-lock")
	}

	// Server shutdown: the retired session is fully closed.
	mgr.Close()
	if _, _, closes := spy.counts(); closes != 1 {
		t.Fatalf("Manager.Close did not close the retired session's inhibitor: %d closes", closes)
	}
}
