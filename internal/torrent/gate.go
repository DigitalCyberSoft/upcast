//go:build torrent

package torrent

// computeGate implements the #42 policy on top of the raw readiness model
// (plan decision 5). Streamable iff:
//
//	(a) the header + first-K-seconds buffer is present (d0 >= B*K, K =
//	    startupBufferSec - covers the container header and the MP4 moov /
//	    MKV cues when they sit up front) AND the tail index piece is
//	    present (moov/cues at the tail), AND
//	(b) R >= safety*B  OR  ETA_to_complete <= remaining_playtime (the raw
//	    model's (S-d0)/R <= D branch).
//
// Without a probed runtime D there is no deterministic answer and the gate
// stays closed (never guess). The raw model's verdicts are computed by
// readiness.Evaluate; this function is kept pure and separate so the
// safety/buffer/tail policy is unit-testable without an engine.
func computeGate(size, prefix int64, rate, duration float64, tailPresent bool, safety, startupBufferSec float64) bool {
	if size <= 0 {
		return false
	}
	// Fully contiguous prefix = the file is complete: streamable no matter
	// the (possibly stalled) current rate - nothing can underrun a file
	// that is already fully present.
	if prefix >= size {
		return true
	}
	if duration <= 0 || !tailPresent {
		return false
	}
	if safety <= 0 {
		safety = 1
	}
	b := float64(size) / duration // playback byte-rate
	startupBytes := int64(b * startupBufferSec)
	if startupBytes < 0 {
		startupBytes = 0
	}
	// (a) header + first-K-seconds buffer.
	if prefix < startupBytes {
		return false
	}
	// (b) R >= safety*B (with the buffer already held) ...
	if rate >= safety*b {
		return true
	}
	// ... or the raw model's finish-before-playhead condition.
	if rate <= 0 {
		return false
	}
	return float64(size-prefix)/rate <= duration
}
