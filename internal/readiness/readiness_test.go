package readiness

import (
	"math"
	"testing"
)

// The fixture numbers are the live case from the docs/torrent-stream-
// feasibility-43 branch (scripts/readiness_model.py + issue #43 comments):
// a real still-downloading MKV with a front-loaded ffprobe duration.
const (
	fixtureS = 1497815950 // total size (bytes)
	fixtureD = 5703.85    // ffprobe runtime (s)
	fixtureB = 262611.51  // playback byte-rate S/D
)

// near compares floats with a small tolerance.
func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestEvaluateCappedRateNotReady(t *testing.T) {
	// Deluge capped at 50 KB/s (the plan's "capped 44-50 KB/s -> not ready
	// ~6-7 h"): d0 is a small leading prefix (8.6 MiB, the live sample).
	d0 := int64(math.Floor(8.6 * 1024 * 1024))
	res := Evaluate(Inputs{
		TotalSizeBytes:  fixtureS,
		RuntimeSeconds:  fixtureD,
		RateBps:         50 * 1024,
		ContiguousBytes: d0,
	})
	if res.Streamable {
		t.Fatalf("capped rate: streamable = true, want false")
	}
	if res.State != StateDownloading {
		t.Fatalf("capped rate: state = %q, want downloading", res.State)
	}
	// ETA_to_playable ~= (S-d0)/R - D lands in the 6-7 h band from #43.
	if res.ETASeconds < 5*3600 || res.ETASeconds > 8*3600 {
		t.Fatalf("capped rate: ETA_to_playable = %.0fs, want ~6-7 h", res.ETASeconds)
	}
	if want := 100 * float64(d0) / fixtureS; !near(res.ProgressPct, want, 0.01) {
		t.Fatalf("capped rate: progress = %.2f%%, want %.2f%%", res.ProgressPct, want)
	}
	// threshold = S - R*D exactly matches the script.
	if want := float64(fixtureS) - 50*1024*fixtureD; !near(float64(res.ThresholdBytes), want, 1) {
		t.Fatalf("capped rate: threshold = %d, want %.0f", res.ThresholdBytes, want)
	}
	// Readiness is tiny at this progress.
	if res.ReadinessPct >= 1 || res.ReadinessPct < 0 {
		t.Fatalf("capped rate: readiness = %.2f%%, want in [0,1)", res.ReadinessPct)
	}
}

func TestEvaluateUncappedFlipsAt31Percent(t *testing.T) {
	// The live proof (issue #43 comments): at the uncapped ~176 KB/s the
	// item flipped to ready at ~31% downloaded. threshold/S = (S-R*D)/S.
	r := 176 * 1024.0
	threshold := float64(fixtureS) - r*fixtureD
	if got := threshold / float64(fixtureS); !near(got, 0.314, 0.002) {
		t.Fatalf("flip point = %.3f of the file, want ~0.314 (the live ~31%% flip)", got)
	}
	// Just below the threshold: not ready.
	below := int64(threshold) - 1
	res := Evaluate(Inputs{
		TotalSizeBytes:  fixtureS,
		RuntimeSeconds:  fixtureD,
		RateBps:         r,
		ContiguousBytes: below,
	})
	if res.Streamable {
		t.Fatalf("below threshold: streamable = true, want false")
	}
	if want := 100 * float64(below) / threshold; !near(res.ReadinessPct, want, 0.01) {
		t.Fatalf("below threshold: readiness = %.2f%%, want %.2f%%", res.ReadinessPct, want)
	}
	// At/above the threshold: ready, readiness capped at 100. Ceil: a
	// truncated floor(threshold) is one byte short of the exact boundary.
	for _, d0 := range []int64{int64(math.Ceil(threshold)), int64(threshold) + 1000} {
		res = Evaluate(Inputs{
			TotalSizeBytes:  fixtureS,
			RuntimeSeconds:  fixtureD,
			RateBps:         r,
			ContiguousBytes: d0,
		})
		if !res.Streamable {
			t.Fatalf("at threshold (d0=%d): streamable = false, want true", d0)
		}
		if res.State != StateReady {
			t.Fatalf("at threshold: state = %q, want ready", res.State)
		}
		if res.ReadinessPct != 100 {
			t.Fatalf("at threshold: readiness = %.2f%%, want 100", res.ReadinessPct)
		}
		if res.ETASeconds != 0 {
			t.Fatalf("at threshold: ETA = %.1f, want 0", res.ETASeconds)
		}
	}
}

func TestEvaluateRateAbovePlaybackReadyAtAnyProgress(t *testing.T) {
	// R >= B => threshold <= 0 => playable at any progress (the script's
	// "B/R > 1 in every scenario" branch).
	for _, d0 := range []int64{1, 1000, fixtureS / 10} {
		res := Evaluate(Inputs{
			TotalSizeBytes:  fixtureS,
			RuntimeSeconds:  fixtureD,
			RateBps:         2 * fixtureB,
			ContiguousBytes: d0,
		})
		if !res.Streamable {
			t.Fatalf("R >= B with d0=%d: streamable = false, want true", d0)
		}
		if res.ReadinessPct != 100 {
			t.Fatalf("R >= B with d0=%d: readiness = %.2f%%, want 100", d0, res.ReadinessPct)
		}
		if res.ThresholdBytes > 0 {
			t.Fatalf("R >= B: threshold = %d, want <= 0", res.ThresholdBytes)
		}
	}
}

func TestEvaluateComplete(t *testing.T) {
	res := Evaluate(Inputs{
		TotalSizeBytes:  fixtureS,
		RuntimeSeconds:  fixtureD,
		RateBps:         1024,
		ContiguousBytes: fixtureS,
	})
	if res.State != StateComplete {
		t.Fatalf("complete: state = %q, want complete", res.State)
	}
	if !res.Streamable {
		t.Fatalf("complete: streamable = false, want true")
	}
	if res.ProgressPct != 100 {
		t.Fatalf("complete: progress = %.2f%%, want 100", res.ProgressPct)
	}
}

func TestEvaluateNoMetainfoQueued(t *testing.T) {
	res := Evaluate(Inputs{})
	if res.State != StateQueued {
		t.Fatalf("no metainfo: state = %q, want queued", res.State)
	}
	if res.Streamable {
		t.Fatalf("no metainfo: streamable = true, want false")
	}
}

func TestEvaluateNoRuntimeNeverStreamable(t *testing.T) {
	// Without ffprobe's D there is no deterministic answer: the gate must
	// stay closed instead of guessing (this is what keeps "ready" honest).
	res := Evaluate(Inputs{
		TotalSizeBytes:  fixtureS,
		RuntimeSeconds:  0,
		RateBps:         2 * fixtureB,
		ContiguousBytes: fixtureS / 2,
	})
	if res.Streamable {
		t.Fatalf("no runtime: streamable = true, want false")
	}
	if res.State != StateDownloading {
		t.Fatalf("no runtime: state = %q, want downloading", res.State)
	}
}

func TestEvaluateStalledClampedETA(t *testing.T) {
	res := Evaluate(Inputs{
		TotalSizeBytes:  fixtureS,
		RuntimeSeconds:  fixtureD,
		RateBps:         0,
		ContiguousBytes: fixtureS / 2,
	})
	if res.Streamable {
		t.Fatalf("stalled: streamable = true, want false")
	}
	if res.ETASeconds != noRateETA {
		t.Fatalf("stalled: ETA = %v, want clamped %v", res.ETASeconds, noRateETA)
	}
}

// The streak gate is the anti-blip refinement proven by #43's live flip
// test (a bursty rate caused a false ready flip on a single sample).
func TestStreakGateRequiresConsecutiveSamples(t *testing.T) {
	g := NewStreakGate(2)
	if g.Sample(true) {
		t.Fatalf("first passing sample: accepted, want rejected (streak 1/2)")
	}
	if !g.Sample(true) {
		t.Fatalf("second consecutive passing sample: rejected, want accepted")
	}
	if g.Streak() != 2 {
		t.Fatalf("streak = %d, want 2", g.Streak())
	}

	// A failing sample resets the streak.
	if g.Sample(false) {
		t.Fatalf("failing sample: accepted, want rejected")
	}
	if g.Streak() != 0 {
		t.Fatalf("streak after failing sample = %d, want 0", g.Streak())
	}
	if g.Sample(true) {
		t.Fatalf("one good sample after reset: accepted, want rejected (streak 1/2)")
	}
}

func TestStreakGateNeedOnePassesImmediately(t *testing.T) {
	g := NewStreakGate(1)
	if !g.Sample(true) {
		t.Fatalf("need=1: first passing sample rejected, want accepted")
	}
	if g.Sample(false) {
		t.Fatalf("failing sample: accepted, want rejected")
	}
}

// End-to-end: the anti-blip sequence the manager feeds (model verdicts from
// a bursty rate) must flip only after two consecutive passes.
func TestStreakGateOnModelVerdicts(t *testing.T) {
	in := Inputs{
		TotalSizeBytes:  fixtureS,
		RuntimeSeconds:  fixtureD,
		RateBps:         2 * fixtureB,
		ContiguousBytes: fixtureS / 10,
	}
	g := NewStreakGate(2)
	bursty := []bool{true, true, false, true, true, true}
	want := []bool{false, true, false, false, true, true}
	for i, pass := range bursty {
		// Simulate: a bursty rate briefly drops below the threshold.
		if !pass {
			in.RateBps = 50 * 1024
		} else {
			in.RateBps = 2 * fixtureB
		}
		raw := Evaluate(in).Streamable
		if got := g.Sample(raw); got != want[i] {
			t.Fatalf("sample %d: streak verdict = %v, want %v (raw=%v)", i, got, want[i], raw)
		}
	}
}
