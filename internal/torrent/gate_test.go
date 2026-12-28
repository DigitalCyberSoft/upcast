//go:build torrent

package torrent

import "testing"

// gateTest fixtures: a 1 GiB file with a 1-hour runtime => B = ~305 KB/s.
// Vars (not consts) so the float arithmetic is runtime, not constant-folded.
var (
	gSize     = int64(1 << 30)
	gDuration = 3600.0
	gPlayback = float64(gSize) / gDuration // 305177.7 B/s
	gSafety   = 1.3
	gStartupK = 30.0                         // seconds
	gStartupB = int64(gPlayback * gStartupK) // 9.1 MiB buffer
)

func TestComputeGateRequiresRuntimeAndTail(t *testing.T) {
	cases := []struct {
		name       string
		size, pref int64
		rate       float64
		dur        float64
		tail       bool
		want       bool
	}{
		{"no runtime", gSize, gSize / 2, 2 * gPlayback, 0, true, false},
		{"no tail", gSize, gSize / 2, 2 * gPlayback, gDuration, false, false},
		{"no prefix", gSize, 0, 2 * gPlayback, gDuration, true, false},
		{"below startup buffer", gSize, gStartupB - 1, 2 * gPlayback, gDuration, true, false},
		{"at startup buffer", gSize, gStartupB, 2 * gPlayback, gDuration, true, true},
		{"zero size", 0, 0, 2 * gPlayback, gDuration, true, false},
	}
	for _, c := range cases {
		if got := computeGate(c.size, c.pref, c.rate, c.dur, c.tail, gSafety, gStartupK); got != c.want {
			t.Errorf("%s: computeGate = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestComputeGateSafetyBranch(t *testing.T) {
	// R below safety*B but the download still finishes before the playhead:
	// the raw-model branch keeps the item streamable (decision 5's OR).
	size := int64(1 << 30)
	dur := 3600.0
	b := float64(size) / dur
	// R = 1.1*B: safety branch off, raw branch on when (S-d0)/R <= D.
	prefix := int64(0.1 * float64(size)) // ~10% contiguous
	rate := 1.1 * b
	if got := computeGate(size, prefix, rate, dur, true, gSafety, gStartupK); !got {
		t.Fatalf("R=1.1B raw-branch: computeGate = false, want true (ETA_complete = %.0fs <= D)",
			float64(size-prefix)/rate)
	}
	// Same prefix, but R below the raw-branch bound: (S-d0)/R > D, so
	// neither branch holds (1.1B with the startup-buffer prefix still
	// satisfies the raw branch - ETA_to_complete ~= 53 min < 60 min).
	slow := 0.8 * b
	if got := computeGate(size, prefix, slow, dur, true, gSafety, gStartupK); got {
		t.Fatalf("R=0.8B: computeGate = true, want false")
	}
	// R = 1.3*B with the startup buffer: the safety branch alone flips it.
	rate = gSafety * b
	if got := computeGate(size, gStartupB, rate, dur, true, gSafety, gStartupK); !got {
		t.Fatalf("R=safety*B at buffer: computeGate = false, want true")
	}
}

func TestComputeGateStalledNeverReady(t *testing.T) {
	if got := computeGate(gSize, gSize/2, 0, gDuration, true, gSafety, gStartupK); got {
		t.Fatalf("stalled: computeGate = true, want false")
	}
}

func TestComputeGateCompletePrefix(t *testing.T) {
	// Full contiguous prefix = complete; the gate (rightly) reports ready
	// regardless of the (stalled) rate - the file is fully present.
	if got := computeGate(gSize, gSize, 0, gDuration, true, gSafety, gStartupK); !got {
		t.Fatalf("complete prefix: computeGate = false, want true")
	}
}

// Cross-check against the raw model: with safety=1 and a zero startup
// buffer the policy reduces to the raw (S-d0)/R <= D model plus the tail.
func TestComputeGateMatchesRawModelWithNeutralPolicy(t *testing.T) {
	// R = 50 KB/s on the 1 GiB / 1 h fixture: (S-d0)/R <= D requires
	// d0 >= S - R*D ~= 0.82 GiB.
	size := int64(1 << 30)
	dur := 3600.0
	r := 50.0 * 1024
	threshold := int64(float64(size) - r*dur) // ~880 MB
	if got := computeGate(size, threshold, r, dur, true, 1, 0); !got {
		t.Fatalf("at threshold with neutral policy: false, want true")
	}
	if got := computeGate(size, threshold-1, r, dur, true, 1, 0); got {
		t.Fatalf("below threshold with neutral policy: true, want false")
	}
}
