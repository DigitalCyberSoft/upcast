package localhls

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSweepOrphansIn covers the work-root GC that fixes the tmpfs-full freeze:
// a dead incarnation's idle root is reclaimed, while this server's own roots and
// any root a live sibling is still writing into are spared.
func TestSweepOrphansIn(t *testing.T) {
	tmp := t.TempDir()
	own := "upcast-localhls-p999999-"

	mk := func(name string) string {
		d := filepath.Join(tmp, name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}
	age := func(d string) {
		ts := time.Now().Add(-time.Hour)
		if err := os.Chtimes(d, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	ownDir := mk(own + "aaaa") // our own root: never swept here, even when old
	age(ownDir)
	foreignOld := mk("upcast-localhls-p111-bbbb") // dead incarnation, idle -> swept
	age(foreignOld)
	foreignFresh := mk("upcast-localhls-p222-cccc") // live sibling, fresh -> kept

	// Old parent dir but a child written just now (an active session renames
	// segments into the child, bumping ITS mtime): must be kept.
	liveChild := mk("upcast-localhls-p333-dddd")
	if err := os.MkdirAll(filepath.Join(liveChild, "a1-n0-xyz"), 0o755); err != nil {
		t.Fatal(err)
	}
	age(liveChild) // age ONLY the parent; the child stays fresh

	unrelated := mk("something-else") // not a localhls root -> ignored

	sweepOrphansIn(tmp, own, 5*time.Minute, time.Now())

	exists := func(d string) bool { _, err := os.Stat(d); return err == nil }
	if !exists(ownDir) {
		t.Error("own root was swept (should be kept)")
	}
	if exists(foreignOld) {
		t.Error("idle foreign root was NOT swept (should be removed)")
	}
	if !exists(foreignFresh) {
		t.Error("fresh foreign root was swept (should be kept)")
	}
	if !exists(liveChild) {
		t.Error("foreign root with a freshly-written child was swept (should be kept)")
	}
	if !exists(unrelated) {
		t.Error("unrelated dir was swept (should be ignored)")
	}
}

// TestEvictIdle covers idle-based plan eviction: a plan untouched beyond
// planIdleTTL is dropped (and Closed), an in-use one is kept.
func TestEvictIdle(t *testing.T) {
	tr := &Transcoder{cache: map[string]planEntry{}, seg: DefaultSegmentSeconds}
	tr.cache["fresh"] = planEntry{plan: &Plan{Path: "fresh"}, at: time.Now()}
	tr.cache["stale"] = planEntry{plan: &Plan{Path: "stale"}, at: time.Now().Add(-2 * planIdleTTL)}

	tr.evictIdle()

	if _, ok := tr.cache["fresh"]; !ok {
		t.Error("in-use plan was evicted")
	}
	if _, ok := tr.cache["stale"]; ok {
		t.Error("idle plan was NOT evicted")
	}
}

// TestPruneBehindPlayhead: once the playhead (served) advances, finalized segments
// more than keepBehind behind it are deleted and no longer served (a back-seek below
// the floor restarts the encode instead of reading a deleted file).
func TestPruneBehindPlayhead(t *testing.T) {
	dir := t.TempDir()
	segName := (&Plan{}).segName // the re-encode plan's seg_N.ts names
	for i := 0; i <= 10; i++ {
		if err := os.WriteFile(filepath.Join(dir, segName(i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := &segmentSession{dir: dir, name: segName, startSeg: 0, keepBehind: 3, ready: 11, served: 8, floor: 0}

	s.prune()

	if s.floor != 5 {
		t.Fatalf("floor=%d, want 5 (served 8 - keepBehind 3)", s.floor)
	}
	for i := 0; i < 5; i++ {
		if fileExists(filepath.Join(dir, segName(i))) {
			t.Errorf("segment %d should have been pruned", i)
		}
	}
	for i := 5; i <= 10; i++ {
		if !fileExists(filepath.Join(dir, segName(i))) {
			t.Errorf("segment %d should have been kept", i)
		}
	}
	if s.serves(3) {
		t.Error("serves(3) must be false below the floor (forces a restart)")
	}
	if !s.serves(6) {
		t.Error("serves(6) must be true (within [floor, ready))")
	}
}

// TestThrottleDecision covers the consumption-gated forward-buffer control that
// replaced -readrate pacing: the encode runs at full speed, pauses (SIGSTOP) once
// it is fwdCap segments ahead of the playhead, and resumes (SIGCONT) only after the
// lead drains back to fwdResume. The hysteresis band must stop it toggling at the
// cap, and a forward seek (lead goes negative) must resume a paused encode so the
// target is produced at full speed instead of waiting for a paced crawl (the ep5
// "can't skip ahead" bug).
func TestThrottleDecision(t *testing.T) {
	const fwdCap, fwdResume = 15, 8
	cases := []struct {
		name        string
		paused      bool
		lead        int
		wantPaused  bool
		wantChanged bool
	}{
		{"running, buffer filling", false, 10, false, false},
		{"running, hits cap -> pause", false, 15, true, true},
		{"running, past cap -> pause", false, 20, true, true},
		{"paused, still ahead -> stay paused", true, 12, true, false},
		{"paused, at cap -> stay paused", true, 15, true, false},
		{"paused, drained to resume -> resume", true, 8, false, true},
		{"paused, forward seek (lead negative) -> resume", true, -3, false, true},
		{"running, sequential (lead 1) -> keep running", false, 1, false, false},
	}
	for _, c := range cases {
		got, changed := throttleDecision(c.paused, c.lead, fwdCap, fwdResume)
		if got != c.wantPaused || changed != c.wantChanged {
			t.Errorf("%s: throttleDecision(paused=%v, lead=%d) = (%v,%v), want (%v,%v)",
				c.name, c.paused, c.lead, got, changed, c.wantPaused, c.wantChanged)
		}
	}
}

// TestTranscoderCloseDeregisters: a Transcoder registers itself so the server's
// shutdown StopAll can tear its ffmpeg down (else a restart orphans them - a paused
// one never exits). Close must clear the cache and deregister so a closed transcoder
// is not touched again.
func TestTranscoderCloseDeregisters(t *testing.T) {
	tr := &Transcoder{cache: map[string]planEntry{}, seg: DefaultSegmentSeconds}
	register(tr)
	regMu.Lock()
	_, in := regLive[tr]
	regMu.Unlock()
	if !in {
		t.Fatal("register did not add the transcoder to the live set")
	}
	tr.Close() // empty cache: no ffmpeg, just the bookkeeping
	regMu.Lock()
	_, still := regLive[tr]
	n := len(tr.cache)
	regMu.Unlock()
	if still {
		t.Error("Close did not deregister the transcoder (shutdown would revisit it)")
	}
	if n != 0 {
		t.Errorf("Close left %d cached plans, want 0", n)
	}
}

// TestSegsFor: the duration->segment-count helper rounds up and clamps to min, so a
// forward/prune window is never zero segments even for an unusable segment length.
func TestSegsFor(t *testing.T) {
	if n := segsFor(60*time.Second, 4, 2); n != 15 {
		t.Errorf("segsFor(60s, 4s) = %d, want 15", n)
	}
	if n := segsFor(30*time.Second, 4, 1); n != 8 {
		t.Errorf("segsFor(30s, 4s) = %d, want 8", n)
	}
	if n := segsFor(60*time.Second, 0, 2); n != 2 {
		t.Errorf("segsFor with unusable segmentSec must clamp to min 2, got %d", n)
	}
}

// TestReapIdleSessions: a session that has served no request for sessionIdleTTL is
// stopped (its ffmpeg context cancelled) and dropped from the plan, while a
// session with a request still in flight and a recently used one are kept - so an
// abandoned hover preview stops holding its process and memory within about a
// minute instead of for the plan's whole 15-minute idle life.
func TestReapIdleSessions(t *testing.T) {
	now := time.Now()
	mk := func(last time.Time, inflight int) (*segmentSession, context.Context) {
		ctx, cancel := context.WithCancel(context.Background())
		return &segmentSession{dir: t.TempDir(), name: (&Plan{}).segName, lastUse: last, inflight: inflight, ctx: ctx, cancel: cancel}, ctx
	}
	idle, idleCtx := mk(now.Add(-2*sessionIdleTTL), 0)
	busy, busyCtx := mk(now.Add(-2*sessionIdleTTL), 1) // a long wait on a slow segment
	fresh, freshCtx := mk(now.Add(-sessionIdleTTL/2), 0)
	p := &Plan{sessions: map[sessKey]*segmentSession{
		{audio: 1, client: "tv"}:    idle,
		{audio: 1, client: "phone"}: busy,
		{audio: 2, client: "tv"}:    fresh,
	}}
	if n := p.reapIdle(now, sessionIdleTTL); n != 1 {
		t.Fatalf("reapIdle stopped %d sessions, want 1", n)
	}
	if idleCtx.Err() == nil {
		t.Error("the idle session's ffmpeg context was not cancelled")
	}
	if _, ok := p.sessions[sessKey{audio: 1, client: "tv"}]; ok {
		t.Error("the idle session is still registered")
	}
	if busyCtx.Err() != nil || freshCtx.Err() != nil || len(p.sessions) != 2 {
		t.Errorf("in-flight or recently used sessions were reaped (sessions left: %d)", len(p.sessions))
	}
}
