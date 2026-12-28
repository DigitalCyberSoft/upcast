package session

// cast_startup_assurance_test.go - white-box coverage of the startup
// playback-assurance nudge (nudgePlayIfStarting): a PAUSED that arrives before a
// fresh autoplay LOAD has ever reached PLAYING is not a user pause, so we push
// Play(). The decision function is pure state (client-free), so it is exercised
// directly here with an injected clock.

import (
	"testing"
	"time"
)

func TestStartupAssurance_NudgesOnlyWhileArmed(t *testing.T) {
	cs := &CastSession{}
	base := time.Unix(1_700_000_000, 0)

	// Not armed: a PAUSED before any load must never nudge.
	if cs.startupNudgeDecision(base) {
		t.Fatal("nudged while disarmed (no load yet)")
	}

	// A fresh autoplay LOAD arms the window: the first PAUSED nudges.
	cs.armPlaybackAssurance()
	if !cs.startupNudgeDecision(base) {
		t.Fatal("first PAUSED after an autoplay load did not nudge")
	}

	// A PAUSED within the debounce window is coalesced (no spam).
	if cs.startupNudgeDecision(base.Add(startupNudgeDebounce - time.Millisecond)) {
		t.Fatal("nudged again inside the debounce window")
	}

	// Past the debounce, the next PAUSED nudges again.
	if !cs.startupNudgeDecision(base.Add(startupNudgeDebounce + time.Millisecond)) {
		t.Fatal("did not nudge after the debounce elapsed")
	}
}

func TestStartupAssurance_FirstPlayDisarms(t *testing.T) {
	cs := &CastSession{}
	base := time.Unix(1_700_000_000, 0)
	cs.armPlaybackAssurance()
	if !cs.startupNudgeDecision(base) {
		t.Fatal("expected a startup nudge before first play")
	}
	// The media reached PLAYING: the window closes and later PAUSEs (real user
	// pauses) must never be nudged, no matter how long after.
	cs.endPlaybackAssurance()
	for i, dt := range []time.Duration{0, time.Second, time.Minute, time.Hour} {
		if cs.startupNudgeDecision(base.Add(2*startupNudgeDebounce + dt)) {
			t.Fatalf("nudged a user pause after first play (case %d)", i)
		}
	}
}

func TestStartupAssurance_BoundedNudges(t *testing.T) {
	cs := &CastSession{}
	cs.armPlaybackAssurance()
	base := time.Unix(1_700_000_000, 0)
	// Well-spaced PAUSEs (past the debounce every time) still stop after the cap,
	// so a receiver that can never start playing is not nudged forever.
	nudges := 0
	for i := 0; i < maxStartupNudges+5; i++ {
		if cs.startupNudgeDecision(base.Add(time.Duration(i) * 2 * startupNudgeDebounce)) {
			nudges++
		}
	}
	if nudges != maxStartupNudges {
		t.Fatalf("nudged %d times, want the cap of %d", nudges, maxStartupNudges)
	}
}

func TestStartupAssurance_RearmResetsBudget(t *testing.T) {
	cs := &CastSession{}
	base := time.Unix(1_700_000_000, 0)
	// Burn the whole budget on the first load.
	cs.armPlaybackAssurance()
	for i := 0; i < maxStartupNudges; i++ {
		cs.startupNudgeDecision(base.Add(time.Duration(i) * 2 * startupNudgeDebounce))
	}
	if cs.startupNudgeDecision(base.Add(1000 * startupNudgeDebounce)) {
		t.Fatal("nudged past the cap on the first load")
	}
	// A new LOAD re-arms: the budget (and debounce clock) reset.
	cs.armPlaybackAssurance()
	if !cs.startupNudgeDecision(base.Add(2000 * startupNudgeDebounce)) {
		t.Fatal("a fresh load did not reset the nudge budget")
	}
}
