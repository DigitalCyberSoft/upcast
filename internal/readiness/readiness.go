// Package readiness implements the deterministic "when is this in-progress
// download playable?" gate, ported from scripts/readiness_model.py on the
// docs/torrent-stream-feasibility-43 branch (issue #43) and validated live
// there against a real still-downloading MKV. A pure function of measured
// inputs - no guessing.
//
// MODEL (sequential download, real-time playback from byte 0):
//
//	S = total_size (bytes)
//	D = runtime (s), from ffprobe on the partial file (front metadata)
//	B = playback byte-rate = S / D (CBR approx)
//	R = sustained download rate (bytes/s), measured
//	d0 = contiguous downloaded bytes now (leading run of whole pieces)
//
// Playback started now stays ahead of the download for the whole film iff
// the remaining download finishes before the playhead reaches the end:
//
//	(S - d0) / R <= D        => READY NOW
//
// Otherwise the wall-clock wait until that becomes true is
//
//	ETA_to_playable ~= (S - d0)/R - D     (seconds)
//
// Equivalent buffer threshold (min contiguous bytes to start now):
//
//	threshold = S - R*D     (<= 0 means R >= B: playable at any progress)
//
// Readiness fraction toward being able to start:
//
//	readiness% = 100                       if threshold <= 0 (R >= B)
//	            min(100, d0/threshold*100) otherwise
//
// #43's live flip test proved a bursty rate causes false "ready" flips, so
// the gate carries a consecutive-sample streak anti-blip refinement
// (StreakGate): streamable only after the model says ready for N samples in
// a row. The #42 engine additionally composes its own policy conditions on
// top of this raw model (tail piece present, startup buffer, safety factor -
// plan decision 5) before feeding the result through the StreakGate.
//
// The package is build-tag-free: both #42 (in-process torrent engine, piece
// availability inputs) and #43 (SEEK_HOLE frontier inputs from an external
// client's sparse file) consume the same math.
package readiness

// Inputs are the measured quantities of the model (bytes and seconds).
type Inputs struct {
	// TotalSizeBytes is the complete file size S (0 while the torrent's
	// metainfo is still resolving).
	TotalSizeBytes int64
	// RuntimeSeconds is the media runtime D, from ffprobe on the partial
	// file (0 = not probed yet: the gate cannot evaluate and never says
	// streamable).
	RuntimeSeconds float64
	// RateBps is the sustained download rate R.
	RateBps float64
	// ContiguousBytes is the leading run of whole available pieces d0.
	ContiguousBytes int64
}

// States mirror the per-item lifecycle exposed on /status and /torrents.
const (
	StateQueued      = "queued"
	StateDownloading = "downloading"
	StateReady       = "ready"
	StateComplete    = "complete"
)

// Result is the evaluated gate for one sample.
type Result struct {
	State        string  // queued | downloading | ready | complete
	ProgressPct  float64 // contiguous progress d0/S * 100
	RateBps      float64 // R (echoed)
	ETASeconds   float64 // ETA_to_playable = (S-d0)/R - D (clamped >= 0)
	Streamable   bool    // gate passed for this sample
	ReadinessPct float64 // 0-100, 100 once R >= B or d0 >= threshold
	// PlaybackBps is B = S/D (the measured playback byte-rate).
	PlaybackBps float64
	// ThresholdBytes is S - R*D; d0 must reach it to be ready.
	ThresholdBytes int64
}

// noRateETA is the clamped "effectively never" ETA for a stalled download.
const noRateETA = 1e12

// Evaluate applies the model to one sample. It is the pure, stateless form
// of the gate; StreakGate wraps it with the anti-blip refinement (or the
// engine composes its policy conditions around it first, plan decision 5).
func Evaluate(in Inputs) Result {
	var res Result
	res.RateBps = in.RateBps

	S := float64(in.TotalSizeBytes)
	if in.TotalSizeBytes <= 0 {
		// Metainfo not resolved yet: nothing can be gated.
		res.State = StateQueued
		return res
	}
	d0 := float64(in.ContiguousBytes)
	if d0 > S {
		d0 = S
	}
	res.ProgressPct = 100 * d0 / S

	D := in.RuntimeSeconds
	if D > 0 {
		res.PlaybackBps = S / D
	}

	// Complete = the whole file is contiguous (all pieces verified).
	if d0 >= S {
		res.State = StateComplete
		res.Streamable = true
		res.ReadinessPct = 100
		res.ThresholdBytes = in.TotalSizeBytes
		return res
	}

	// threshold = S - R*D (the script's formula).
	threshold := S - in.RateBps*D
	res.ThresholdBytes = int64(threshold)
	res.ETASeconds = 0
	if in.RateBps > 0 && D > 0 {
		if eta := (S-d0)/in.RateBps - D; eta > 0 {
			res.ETASeconds = eta
		}
	} else if in.RateBps <= 0 && d0 > 0 {
		// A started download that has stalled: keep the gate closed with a
		// clamped ETA. A fresh item (d0 == 0) has no ETA yet.
		res.ETASeconds = noRateETA
	}

	if threshold <= 0 {
		// R >= B: playable at any progress (readiness 100).
		res.ReadinessPct = 100
	} else {
		res.ReadinessPct = 100 * d0 / threshold
		if res.ReadinessPct > 100 {
			res.ReadinessPct = 100
		}
	}

	// A valid runtime is required: without D there is no deterministic
	// answer, so the gate stays closed rather than guessing.
	if D <= 0 {
		res.Streamable = false
		res.State = stateFor(in)
		return res
	}
	res.Streamable = (S-d0)/in.RateBps <= D
	if !res.Streamable {
		res.State = stateFor(in)
		return res
	}
	res.State = StateReady
	return res
}

// stateFor derives the lifecycle state for a non-ready sample.
func stateFor(in Inputs) string {
	if in.ContiguousBytes > 0 {
		return StateDownloading
	}
	return StateQueued
}

// StreakGate applies the consecutive-sample streak anti-blip refinement
// proven by #43's live flip test: a single "ready" sample from a bursty
// rate must not flip the item, so it must pass for need consecutive
// samples. Any non-passing sample resets the streak.
type StreakGate struct {
	need   int
	streak int
}

// NewStreakGate creates a gate requiring need consecutive passing samples
// (need <= 0 means 1: no anti-blip).
func NewStreakGate(need int) *StreakGate { return &StreakGate{need: need} }

// Sample feeds one sample's pass/fail through the streak gate and returns
// the anti-blip verdict.
func (g *StreakGate) Sample(streamable bool) bool {
	if !streamable {
		g.streak = 0
		return false
	}
	g.streak++
	return g.need <= 0 || g.streak >= g.need
}

// Streak returns the current consecutive-pass count.
func (g *StreakGate) Streak() int { return g.streak }
