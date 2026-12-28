package session

// intro_patch_test.go pins the patch-injection intro clip (castIntroForPatch):
// while it is showing (introActive), handleEvent must treat it as NOT tracked
// media - its progress is never recorded, and its end-of-clip IDLE=FINISHED
// never marks a title watched, auto-advances, or engages the wake-lock. Once a
// real title supersedes it (introActive cleared), normal tracking resumes.
//
// The inhibitor spy is the observable: the intro clip must never engage the
// wake-lock (that only happens for real BUFFERING/PLAYING media), so a zero
// engage count across the clip's whole lifecycle proves handleEvent skipped it.

import (
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/cast"
)

func TestCastIntroSuppressesTracking(t *testing.T) {
	ds, spy := newInhibitTestSession(t)
	cs := ds.cast
	cs.introActive = true

	// The clip PLAYING must not engage the wake-lock (real media would).
	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStatePlaying})
	if spy.lockHeld() {
		t.Fatal("intro clip PLAYING engaged the wake-lock (should be ignored as untracked)")
	}

	// The clip's progress must not be recorded (else a later spurious FINISHED
	// would be judged against the intro's position via finishLooksReal).
	cs.handleEvent(nil, cast.Progress{CurrentTime: 12, Duration: 30})
	if cs.lastProgTime != 0 || cs.lastProgDur != 0 {
		t.Fatalf("intro clip progress was recorded: lastProgTime=%v lastProgDur=%v", cs.lastProgTime, cs.lastProgDur)
	}

	// The clip ending (IDLE=FINISHED) must not mark watched / advance / engage.
	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStateIDLE, IdleReason: "FINISHED"})
	if spy.lockHeld() {
		t.Fatal("intro clip IDLE/FINISHED engaged the wake-lock")
	}
	if engages, _, _ := spy.counts(); engages != 0 {
		t.Fatalf("intro clip lifecycle engaged the inhibitor %d time(s), want 0", engages)
	}

	// A real title supersedes the clip: clearing the flag resumes normal
	// tracking (PLAYING now engages, progress now records).
	cs.introActive = false
	cs.handleEvent(nil, cast.MediaStateChange{PlayerState: cast.PlayerStatePlaying})
	if !spy.lockHeld() {
		t.Fatal("after the intro clip, a real PLAYING did not engage the wake-lock")
	}
	cs.handleEvent(nil, cast.Progress{CurrentTime: 42, Duration: 3600})
	if cs.lastProgTime != 42 {
		t.Fatalf("after the intro clip, real progress was not recorded: lastProgTime=%v", cs.lastProgTime)
	}
}

// TestCastIntroFlagLifecycle pins intro() and the flag's clearing on close.
func TestCastIntroFlagLifecycle(t *testing.T) {
	ds, _ := newInhibitTestSession(t)
	cs := ds.cast

	if cs.intro() {
		t.Fatal("a fresh session reports intro() true")
	}
	cs.introActive = true
	if !cs.intro() {
		t.Fatal("intro() did not reflect introActive")
	}
	// closeSession (no live client) clears the flag so a stale intro can never
	// suppress tracking on the next connect.
	_ = cs.closeSession()
	if cs.intro() {
		t.Fatal("closeSession left introActive set")
	}
}
