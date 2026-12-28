package library

import (
	"math"
	"testing"
	"time"
)

// The thread's live Mutiny numbers (issue #43): S=1.497 GB, D=5703.85 s
// (1h35m), playback rate B = S/D ≈ 256.4 KB/s.
const (
	mutinySize     = 1497815950.0
	mutinyDuration = 5703.85
)

func almostEq(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

// readinessModel reproduces the exact table from the thread's
// "Re-measurement at the raised cap" comment: capped ~50 KB/s → ETA ~6-7 h /
// readiness ~6.7%; uncapped ~176 KB/s → ETA ~12 min / readiness ~71.5%;
// and the final flip when (S-d0)/R <= D.
func TestReadinessModelReproducesThreadNumbers(t *testing.T) {
	cases := []struct {
		name      string
		rate      float64
		prefix    float64
		wantReady bool
		wantPct   float64 // tolerance 1.5
		wantEta   float64 // seconds, tolerance 120 (2 min)
	}{
		{
			// Capped run: d0=76 MiB, R≈44 KB/s → ready no, ~6.6%, ETA ~7h08m.
			// (Thread: 6.6% buffered, ~7h 08m at 44 KB/s payload.)
			name: "capped 44KBps d0=76MiB", rate: 44 * 1024, prefix: 76 * 1048576,
			wantReady: false, wantPct: 6.6, wantEta: 7*3600 + 8*60,
		},
		{
			// Uncapped avg: d0=320.2 MiB, R≈176 KB/s → 71.5%, ~12 min.
			name: "uncapped 176KBps d0=320MiB", rate: 176 * 1024, prefix: 320 * 1048576,
			wantReady: false, wantPct: 71.5, wantEta: 12 * 60,
		},
		{
			// Uncapped conservative 60s-min: R≈158 KB/s → 58.4%, ~25 min.
			name: "uncapped 158KBps d0=320MiB", rate: 158 * 1024, prefix: 320 * 1048576,
			wantReady: false, wantPct: 58.4, wantEta: 25 * 60,
		},
		{
			// Flip: d0=444.1 MiB, R=178 KB/s → remaining 94.6 min ≤ D 95.1 min.
			name: "flip d0=444MiB R=178KBps", rate: 178 * 1024, prefix: 444 * 1048576,
			wantReady: true, wantPct: 100, wantEta: 0,
		},
		{
			// R ≥ B (256 KB/s playback rate): playable at any buffered %.
			name: "rate above playback d0=10MiB", rate: 400 * 1024, prefix: 10 * 1048576,
			wantReady: true, wantPct: 100, wantEta: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ready, pct, eta := readinessModel(mutinySize, mutinyDuration, c.prefix, c.rate)
			if ready != c.wantReady {
				t.Fatalf("ready = %v, want %v (pct=%.1f eta=%.0fs)", ready, c.wantReady, pct, eta)
			}
			if !almostEq(pct, c.wantPct, 1.5) {
				t.Errorf("pct = %.1f, want %.1f", pct, c.wantPct)
			}
			if !almostEq(eta, c.wantEta, 120) {
				t.Errorf("eta = %.0fs, want ~%.0fs", eta, c.wantEta)
			}
		})
	}
}

func TestReadinessModelNoRateNoDuration(t *testing.T) {
	// No rate sample yet: not ready, readiness falls back to download %.
	ready, pct, eta := readinessModel(mutinySize, mutinyDuration, 100*1048576, 0)
	if ready || eta != 0 {
		t.Fatalf("no-rate: ready=%v eta=%v, want not-ready/0", ready, eta)
	}
	if !almostEq(pct, 100*1048576/mutinySize*100, 0.5) {
		t.Fatalf("no-rate pct = %.1f, want download %%", pct)
	}
	// Unprobeable container (D=0): never ready, no playable estimate.
	ready, pct, eta = readinessModel(mutinySize, 0, 500*1048576, 200*1024)
	if ready || pct != 0 || eta != 0 {
		t.Fatalf("D=0: ready=%v pct=%v eta=%v, want not-ready/0/0", ready, pct, eta)
	}
}

// TestReadinessTrackerRateMeasurement exercises the tracker's rate + gate
// flip with injected frontier growth.
func TestReadinessTrackerRateMeasurement(t *testing.T) {
	frontier := int64(0)
	fr := func(path string) (Frontier, bool) {
		if frontier <= 0 {
			return Frontier{}, false
		}
		return Frontier{Prefix: frontier, Size: mutinySize, Sequential: true}, true
	}
	tr := newReadinessTracker(fr)
	tr.SetDurationProber(func(string) float64 { return mutinyDuration })
	tr.Track("/dl/nightfall.mkv", Frontier{Prefix: 100 * 1048576, Size: mutinySize, Sequential: true})

	// Grow the frontier at ~400 KB/s (above the 256 KB/s playback rate):
	// ready from the first measured sample, confirmed after 2.
	now := time.Now()
	frontier = 100 * 1048576
	tr.pollOne("/dl/nightfall.mkv", now)
	if rs, _ := tr.Snapshot("/dl/nightfall.mkv"); rs.Streamable {
		t.Fatalf("streamable after 1 sample (no rate yet)")
	}
	// +30 s → 112 MiB (400 KB/s).
	now = now.Add(30 * time.Second)
	frontier = 112 * 1048576
	tr.pollOne("/dl/nightfall.mkv", now)
	rs, ok := tr.Snapshot("/dl/nightfall.mkv")
	if !ok {
		t.Fatal("no snapshot")
	}
	if rs.Streamable {
		t.Fatalf("streamable after 1 ready sample (needs 2 consecutive)")
	}
	if rs.ReadinessPct != 100 {
		t.Fatalf("readiness = %.1f, want 100 (R>B)", rs.ReadinessPct)
	}
	// Second consecutive ready sample: flip.
	now = now.Add(30 * time.Second)
	frontier = 124 * 1048576
	tr.pollOne("/dl/nightfall.mkv", now)
	rs, _ = tr.Snapshot("/dl/nightfall.mkv")
	if !rs.Streamable {
		t.Fatalf("not streamable after 2 consecutive ready samples")
	}
	// Growth was 12 MiB over 30 s = 419430 B/s (≈409.6 KiB/s).
	if !almostEq(rs.RateBps, 12*1048576/30.0, 1) {
		t.Fatalf("rate = %.0f, want %.0f", rs.RateBps, 12*1048576/30.0)
	}

	// A non-ready sample resets the streak: a rate dip must unflip the gate.
	now = now.Add(30 * time.Second)
	frontier = 124 * 1048576 // no growth → R=0 → not ready
	tr.pollOne("/dl/nightfall.mkv", now)
	rs, _ = tr.Snapshot("/dl/nightfall.mkv")
	if rs.Streamable {
		t.Fatalf("still streamable after a non-ready sample reset the streak")
	}
}

func TestReadinessTrackerDropsCompletedFiles(t *testing.T) {
	fr := func(path string) (Frontier, bool) {
		return Frontier{}, false // not in-progress anymore
	}
	tr := newReadinessTracker(fr)
	tr.Track("/dl/done.mkv", Frontier{Sequential: true})
	tr.Poll()
	if _, ok := tr.Snapshot("/dl/done.mkv"); ok {
		t.Fatalf("tracker kept a completed file")
	}
}
