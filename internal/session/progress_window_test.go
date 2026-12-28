package session

// progress_window_test.go pins the unified "finished" threshold (issue #12)
// and the finished-not-zero behavior: within the last FinishedWindowSeconds a
// title is stored as the FULL duration (finished), never as 0, so a watched
// title reads as watched and is distinguishable from unwatched. Both sides
// share keystone.FinishedWindowSeconds, exposed on /status.finishedWindow.

import (
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
)

// TestStorePositionFinishedWindow pins storePosition: the very start is not
// saved (no 0 record), a mid-title position is saved on 10s boundaries, and a
// near-end position is stored as the full duration (finished), NOT as 0.
func TestStorePositionFinishedWindow(t *testing.T) {
	cases := []struct {
		pos, dur float64
		wantVal  float64
		wantSave bool
	}{
		{0, 600, 0, false},    // the very start: not saved (no 0 record)
		{5, 600, 0, false},    // < 10s: skipped
		{10, 600, 10, true},   // first real save
		{25, 600, 0, false},   // off a 10s boundary: skipped
		{540, 600, 540, true}, // 60s left: kept, resumable
		{570, 600, 570, true}, // exactly FinishedWindowSeconds left: still resumable
		{580, 600, 600, true}, // 20s left: finished -> stored as the FULL duration, not 0
		{599, 600, 600, true}, // finished
		{600, 600, 600, true}, // finished
		{100, 0, 100, true},   // unknown duration: store the position, do not mark finished
	}
	for _, c := range cases {
		gotVal, gotSave := storePosition(c.pos, c.dur)
		if gotVal != c.wantVal || gotSave != c.wantSave {
			t.Errorf("storePosition(%v, %v) = (%v, %v), want (%v, %v)", c.pos, c.dur, gotVal, gotSave, c.wantVal, c.wantSave)
		}
	}
	// The boundary is the single constant both sides read: the session writer
	// uses it here and the PWA reads it from /status.finishedWindow, falling
	// back to 30 before the first status snapshot arrives.
	if keystone.FinishedWindowSeconds != 30 {
		t.Errorf("FinishedWindowSeconds = %d, want 30 (the PWA's pre-snapshot fallback)", keystone.FinishedWindowSeconds)
	}
}
