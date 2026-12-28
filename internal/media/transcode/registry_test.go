package transcode

// registry_test.go covers the live-transcode registry: monotonic ids + the
// primary flag (so callers can tell the most-recent/primary encode), the
// age-guarded stray Reap, and StopAll (the shutdown path that stops every live
// transcode so none is orphaned on exit). Modules are marked done so Stop takes
// the cleanup path and no real ffmpeg is launched.

import (
	"testing"
	"time"
)

// doneModule builds a registered Module that looks already-exited (Stop then
// uses the safe cleanup path), with a chosen age.
func doneModule(t *testing.T, primary bool, age time.Duration) *Module {
	t.Helper()
	m := New("ffmpeg", t.TempDir(), t.TempDir(), nil)
	m.SetPrimary(primary)
	m.done = true
	m.startedAt = time.Now().Add(-age)
	register(m)
	t.Cleanup(func() { deregister(m) })
	return m
}

func TestRegistryIDsMonotonicAndPrimary(t *testing.T) {
	m1 := doneModule(t, true, time.Minute)
	m2 := doneModule(t, false, 0)
	if m2.id <= m1.id {
		t.Fatalf("ids must be monotonic (newest highest): m1=%d m2=%d", m1.id, m2.id)
	}
	var sawPrimary, sawVariant bool
	for _, li := range Live() {
		if li.ID == m1.id && li.Primary {
			sawPrimary = true
		}
		if li.ID == m2.id && !li.Primary {
			sawVariant = true
		}
	}
	if !sawPrimary || !sawVariant {
		t.Errorf("Live() must carry the primary flag: %+v", Live())
	}
}

// TestReapAgeAndKeep: Reap stops old, un-kept strays but spares a kept module
// and one younger than minAge (the guard against killing a just-started encode).
func TestReapAgeAndKeep(t *testing.T) {
	old := doneModule(t, true, time.Minute) // stray: old, not kept
	kept := doneModule(t, true, time.Minute)
	young := doneModule(t, false, 0) // just started

	n := Reap(map[int64]bool{kept.id: true}, 30*time.Second)

	if !old.stopped {
		t.Error("an old, un-kept transcode must be reaped")
	}
	if kept.stopped {
		t.Error("a kept transcode must not be reaped")
	}
	if young.stopped {
		t.Error("a transcode younger than minAge must be spared by the age guard")
	}
	if n < 1 {
		t.Errorf("Reap returned %d, want >= 1", n)
	}
}

// TestStopAllStopsEveryLive: StopAll stops every registered transcode and
// returns only once each is done (the shutdown guarantee).
func TestStopAllStopsEveryLive(t *testing.T) {
	a := doneModule(t, true, time.Second)
	b := doneModule(t, false, time.Second)
	StopAll()
	if !a.stopped || !b.stopped {
		t.Fatalf("StopAll must stop every live transcode: a=%v b=%v", a.stopped, b.stopped)
	}
}
