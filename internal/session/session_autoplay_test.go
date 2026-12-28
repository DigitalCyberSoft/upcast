package session

// session_autoplay_test.go - white-box coverage of the series auto-play
// (next-episode) state machine that autoplay_test.go does not already exercise.
//
// Already covered there (not repeated here):
//   - confirmNextEpisode loads the pending episode  (the crux ordering regression)
//   - the headless timer auto-advances on the deadline
//   - the keystone /play-next and /cancel-next-episode endpoints
//
// This file adds: arming/deadline + /status countdown, the NextEpisodeIn ceil
// math, cancel semantics (clears the countdown, KEEPS pendingNext - the real
// contract), confirm being a safe no-op when nothing is armed, subtitleOffset
// reset on advance, end-of-series (the finale arms nothing), and the
// non-headless branch (UI attached: pendingNext armed, NO countdown).
//
// Helpers reused from autoplay_test.go: newHeadlessManager, readLastLoad,
// withAutoAdvance, addTwoEpisodeSeries, and the ep1Path/ep2Path fixtures.

import (
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// noopReg is a keystone.RegistrationClient (structural: Register([]string) error)
// that does nothing, injected by newHeadlessManager so the Manager's keystone
// first-boot cloud registration doesn't make a real network POST (which stalls
// ~8s per test on an offline box). Production keeps the default client.
type noopReg struct{}

func (noopReg) Register([]string) error { return nil }

// clearLastLoad resets the loadMedia sentinel so a later load is observable.
func clearLastLoad(ds *DesktopSession) {
	ds.mu.Lock()
	ds.lastLoad = nil
	ds.mu.Unlock()
}

// pendingEp2 is the doc onMediaComplete would arm for episode 2.
func pendingEp2() store.Doc {
	return store.Doc{"type": "show", "path": ep2Path, "normalizedName": "show", "season": "01", "episodes": []interface{}{"02"}}
}

// TestArmNextEpisode_SetsDeadlineAndStatus (behavior 3): finishing an episode in
// the headless flow arms pendingNext, sets nextEpDeadline ~nextEpisodeAutoAdvance
// ahead, and surfaces it on /status as nextEpisode{...} + a counting-down
// nextEpisodeIn.
func TestArmNextEpisode_SetsDeadlineAndStatus(t *testing.T) {
	defer withAutoAdvance(30 * time.Second)() // far enough out that the timer never fires mid-test
	mgr, st := newHeadlessManager(t)
	ds := mgr.headless
	addTwoEpisodeSeries(t, st)

	before := time.Now()
	ds.onMediaComplete(ep1Path) // cast FINISHED for episode 1

	ds.mu.Lock()
	pend, deadline, timer := ds.pendingNext, ds.nextEpDeadline, ds.nextEpTimer
	ds.mu.Unlock()
	if pend == nil || pend.GetString("path") != ep2Path {
		t.Fatalf("pendingNext = %v, want ep2 %q", pend, ep2Path)
	}
	if timer == nil {
		t.Fatal("headless arm did not start the auto-advance timer")
	}
	lo, hi := before.Add(nextEpisodeAutoAdvance-time.Second), time.Now().Add(nextEpisodeAutoAdvance+time.Second)
	if deadline.Before(lo) || deadline.After(hi) {
		t.Fatalf("nextEpDeadline = %v, want ~%s ahead (within [%v,%v])", deadline, nextEpisodeAutoAdvance, lo, hi)
	}

	// /status snapshot.
	ne := ds.NextEpisode()
	if ne == nil || ne.Path != ep2Path {
		t.Fatalf("NextEpisode = %v, want ep2 %q", ne, ep2Path)
	}
	if in := ds.NextEpisodeIn(); in <= 0 || in > int(nextEpisodeAutoAdvance/time.Second) {
		t.Fatalf("nextEpisodeIn = %d, want a live countdown in (0,%d]", in, int(nextEpisodeAutoAdvance/time.Second))
	}

	ds.cancelNextEpisode() // stop the pending timer (t.Cleanup would too)
}

// TestNextEpisodeIn_CountsDownFromDeadline (behavior 3, deterministic): the
// /status countdown is whole seconds remaining, ceil-rounded (a fresh 10s window
// reports 10, not 9), decreasing as the deadline nears, and 0 when nothing is
// armed or the deadline has passed. Driven with injected deadlines - no sleeps.
func TestNextEpisodeIn_CountsDownFromDeadline(t *testing.T) {
	mgr, _ := newHeadlessManager(t)
	ds := mgr.headless
	ep := pendingEp2()

	if in := ds.NextEpisodeIn(); in != 0 {
		t.Fatalf("nextEpisodeIn with nothing armed = %d, want 0", in)
	}

	cases := []struct {
		d    time.Duration
		want int
	}{
		{10 * time.Second, 10}, // ceil: a fresh 10s window is 10, not 9
		{4500 * time.Millisecond, 5},
		{1200 * time.Millisecond, 2},
		{500 * time.Millisecond, 1}, // still 1 near the very end, never 0 early
	}
	last := 1 << 30
	for _, c := range cases {
		ds.mu.Lock()
		ds.pendingNext = &ep
		ds.nextEpDeadline = time.Now().Add(c.d)
		ds.mu.Unlock()
		got := ds.NextEpisodeIn()
		if got != c.want {
			t.Fatalf("nextEpisodeIn(%v) = %d, want %d", c.d, got, c.want)
		}
		if got > last {
			t.Fatalf("countdown not monotonically decreasing: %d then %d", last, got)
		}
		last = got
	}

	// A deadline in the past reports 0 (never negative).
	ds.mu.Lock()
	ds.nextEpDeadline = time.Now().Add(-time.Second)
	ds.mu.Unlock()
	if in := ds.NextEpisodeIn(); in != 0 {
		t.Fatalf("nextEpisodeIn past the deadline = %d, want 0", in)
	}
}

// TestConfirmNextEpisode_ResetsSubtitleOffset (behavior 6): advancing to the next
// episode restarts subtitle sync - subtitleOffset must reset to 0 (no carry-over
// from the finished episode).
func TestConfirmNextEpisode_ResetsSubtitleOffset(t *testing.T) {
	mgr, _ := newHeadlessManager(t)
	ds := mgr.headless

	ep := pendingEp2()
	ds.mu.Lock()
	ds.pendingNext = &ep
	ds.subtitleOffset = 4200 // a carried-over offset from the episode that just ended
	ds.mu.Unlock()

	ds.confirmNextEpisode() // load fails fast on the fake path, but the state machine still runs

	if off := ds.SubtitleOffset(); off != 0 {
		t.Fatalf("subtitleOffset after advance = %d, want 0", off)
	}
	if ll := readLastLoad(ds); ll == nil || ll.path != ep2Path {
		t.Fatalf("advance did not load episode 2 (lastLoad=%v)", ll)
	}
}

// TestConfirmNextEpisode_NoopWhenNothingPending (behavior 2): with nothing armed,
// confirmNextEpisode is a safe no-op - no panic, no load.
func TestConfirmNextEpisode_NoopWhenNothingPending(t *testing.T) {
	mgr, _ := newHeadlessManager(t)
	ds := mgr.headless

	ds.confirmNextEpisode() // must not panic
	if ll := readLastLoad(ds); ll != nil {
		t.Fatalf("confirm with no pending episode loaded %q, want no load", ll.path)
	}
	if ne := ds.NextEpisode(); ne != nil {
		t.Errorf("NextEpisode = %+v, want nil", ne)
	}
}

// TestConfirmNextEpisode_ConsumesPendingNoDoubleLoad (behavior 2): confirm
// consumes pendingNext, so a second confirm loads nothing (idempotent advance).
func TestConfirmNextEpisode_ConsumesPendingNoDoubleLoad(t *testing.T) {
	mgr, _ := newHeadlessManager(t)
	ds := mgr.headless

	ep := pendingEp2()
	ds.mu.Lock()
	ds.pendingNext = &ep
	ds.mu.Unlock()

	ds.confirmNextEpisode() // consumes pendingNext, loads ep2
	if ll := readLastLoad(ds); ll == nil || ll.path != ep2Path {
		t.Fatalf("first confirm did not load ep2 (lastLoad=%v)", ll)
	}
	if ne := ds.NextEpisode(); ne != nil {
		t.Errorf("pendingNext not consumed: NextEpisode = %+v", ne)
	}

	clearLastLoad(ds)       // reset the sentinel
	ds.confirmNextEpisode() // nothing pending now
	if ll := readLastLoad(ds); ll != nil {
		t.Fatalf("second confirm re-loaded %q; pendingNext should already be consumed", ll.path)
	}
}

// TestVeto_CancelBeforeDeadlineStopsAutoAdvance (behaviors 2 & 5): a cancel
// before the deadline clears the countdown (timer + deadline) and prevents the
// auto-advance from firing, while KEEPING pendingNext so a client can still offer
// a manual "Play next" (the real /cancel-next-episode contract).
func TestVeto_CancelBeforeDeadlineStopsAutoAdvance(t *testing.T) {
	defer withAutoAdvance(200 * time.Millisecond)()
	mgr, st := newHeadlessManager(t)
	ds := mgr.headless
	addTwoEpisodeSeries(t, st)

	ds.onMediaComplete(ep1Path) // arms a real 200ms auto-advance timer
	ds.cancelNextEpisode()      // veto before it fires

	// The countdown is cleared immediately (deadline + timer).
	ds.mu.Lock()
	timer, deadline := ds.nextEpTimer, ds.nextEpDeadline
	ds.mu.Unlock()
	if timer != nil {
		t.Error("nextEpTimer not cleared by cancel")
	}
	if !deadline.IsZero() {
		t.Errorf("nextEpDeadline not cleared by cancel: %v", deadline)
	}
	if in := ds.NextEpisodeIn(); in != 0 {
		t.Errorf("nextEpisodeIn after veto = %d, want 0", in)
	}
	// pendingNext is KEPT for a manual play (contract).
	if ne := ds.NextEpisode(); ne == nil || ne.Path != ep2Path {
		t.Errorf("NextEpisode after veto = %v, want it kept at ep2", ne)
	}

	// Well past the original deadline, the auto-advance must NOT have fired.
	time.Sleep(350 * time.Millisecond)
	if ll := readLastLoad(ds); ll != nil {
		t.Fatalf("veto failed: auto-advance loaded %q after cancel", ll.path)
	}
}

// TestOnComplete_LastEpisodeArmsNothing (behavior 7): finishing the series finale
// arms nothing - no pendingNext, no timer/deadline, no /status next episode, and
// no auto-advance load.
func TestOnComplete_LastEpisodeArmsNothing(t *testing.T) {
	mgr, st := newHeadlessManager(t)
	ds := mgr.headless
	addTwoEpisodeSeries(t, st) // ep1, ep2 - ep2 is the finale

	if _, found, _ := ds.lib.GetNextEpisodeByPath(ep2Path); found {
		t.Fatal("fixture broken: ep2 must be the last episode")
	}

	ds.onMediaComplete(ep2Path) // series finale completes

	ds.mu.Lock()
	pend, timer, deadline := ds.pendingNext, ds.nextEpTimer, ds.nextEpDeadline
	ds.mu.Unlock()
	if pend != nil {
		t.Fatalf("pendingNext armed after the finale: %v", pend)
	}
	if timer != nil {
		t.Error("auto-advance timer armed after the finale")
	}
	if !deadline.IsZero() {
		t.Errorf("nextEpDeadline set after the finale: %v", deadline)
	}
	if ne := ds.NextEpisode(); ne != nil {
		t.Errorf("NextEpisode after finale = %+v, want nil", ne)
	}
	if in := ds.NextEpisodeIn(); in != 0 {
		t.Errorf("nextEpisodeIn after finale = %d, want 0", in)
	}
	if ll := readLastLoad(ds); ll != nil {
		t.Fatalf("finale wrongly triggered a load: %q", ll.path)
	}
}

// fakeDesktopUI is a client that is NOT a headlessSession - it
// stands in for a browser desktop UI connected over the websocket, so
// onMediaComplete takes the non-headless branch. No-op bodies: this test only
// exercises the arming branch, not UI round-trips.
type fakeDesktopUI struct{}

func (fakeDesktopUI) ID() string                                          { return "fake-ui" }
func (fakeDesktopUI) Done() <-chan struct{}                               { return make(chan struct{}) }
func (fakeDesktopUI) SendEvent(name string, data ...interface{}) error    { return nil }
func (fakeDesktopUI) SendEventRaw(name string, data ...interface{}) error { return nil }
func (fakeDesktopUI) SendRPC(name string, args ...interface{}) (<-chan []interface{}, error) {
	return nil, nil
}

// TestOnComplete_NonHeadlessArmsNoCountdown (behavior 4 of the issue-11 plan):
// with a browser desktop UI attached, onMediaComplete arms pendingNext but NO
// auto-advance countdown - the UI owns the next-episode prompt. The client
// contract follows: /status shows nextEpisode (manual "Play next") with
// nextEpisodeIn == 0, and pendingNext still expires after 15s if the UI never
// answers.
func TestOnComplete_NonHeadlessArmsNoCountdown(t *testing.T) {
	mgr, st := newHeadlessManager(t)
	addTwoEpisodeSeries(t, st)

	// A real UI gets its own DesktopSession (manager.go: NewDesktopSession(m,
	// s)). Build one rather than swapping ds.s on the headless session: s is
	// fixed at construction and read unlocked by library callbacks, so the
	// swap raced the manager's boot scan (refreshRecentlyDownloaded).
	ds := NewDesktopSession(mgr, fakeDesktopUI{})
	t.Cleanup(ds.Close)

	ds.onMediaComplete(ep1Path)

	ds.mu.Lock()
	pend, deadline, timer := ds.pendingNext, ds.nextEpDeadline, ds.nextEpTimer
	ds.mu.Unlock()
	if pend == nil || pend.GetString("path") != ep2Path {
		t.Fatalf("pendingNext = %v, want ep2 %q", pend, ep2Path)
	}
	if !deadline.IsZero() {
		t.Fatalf("non-headless arm must not set a countdown deadline, got %v", deadline)
	}
	if timer == nil {
		t.Fatal("non-headless arm must still run the pendingNext expiry timer")
	}

	// Client-facing contract: nextEpisode present, nextEpisodeIn == 0.
	if ne := ds.NextEpisode(); ne == nil || ne.Path != ep2Path {
		t.Fatalf("NextEpisode = %v, want ep2 %q", ne, ep2Path)
	}
	if in := ds.NextEpisodeIn(); in != 0 {
		t.Fatalf("nextEpisodeIn with a UI attached = %d, want 0 (no server countdown)", in)
	}

	ds.cancelNextEpisode() // stop the expiry timer (t.Cleanup would too)
}
