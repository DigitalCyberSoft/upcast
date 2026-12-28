package session

// finish_guard_test.go pins finishLooksReal: a cast IDLE=FINISHED only counts
// as a real end-of-media (mark watched + auto-advance) when the last observed
// position is at the tail. A finish reported mid-title is spurious (a reload /
// idle the receiver mislabeled) and must be ignored so it never wipes a resume
// point - the bug that reset "The Serpent Queen" from 41 of 54 minutes to 0.

import "testing"

func TestFinishLooksReal(t *testing.T) {
	cases := []struct {
		name                 string
		lastT, lastD, mediaD float64
		want                 bool
	}{
		{"mid-media spurious", 2464, 3269, 0, false},           // 41 of 54 min: ignore
		{"near end real", 3260, 3269, 0, true},                 // 9s from the end
		{"tail within window real", 3160, 3269, 0, true},       // ~109s from end, < 120s window
		{"no position observed", 0, 3269, 0, false},            // never played: not confident
		{"unknown duration trusts receiver", 2464, 0, 0, true}, // no duration at all
		{"duration from mediaDuration", 3260, 0, 3269, true},   // falls back to the LOAD duration
		{"long-content spurious", 10200, 10800, 0, false},      // 10 min from a 3h end: 5% window
		{"long-content real", 10770, 10800, 0, true},           // 30s from a 3h end
	}
	for _, c := range cases {
		cs := &CastSession{lastProgTime: c.lastT, lastProgDur: c.lastD, mediaDuration: c.mediaD}
		if got := cs.finishLooksReal(); got != c.want {
			t.Errorf("%s: finishLooksReal(t=%v d=%v md=%v) = %v, want %v", c.name, c.lastT, c.lastD, c.mediaD, got, c.want)
		}
	}
}
