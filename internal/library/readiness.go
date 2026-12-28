package library

// readiness.go ports the #43 readiness gate (scripts/readiness_model.py,
// validated live in the feasibility thread against a real sequential Deluge
// download): a closed-form, deterministic "when is this in-progress download
// playable?" predictor.
//
//	MODEL (sequential download, real-time playback from byte 0):
//	  S  = total size (bytes)
//	  D  = runtime (s), from ffprobe on the partial file
//	  B  = playback byte-rate = S / D
//	  R  = sustained download rate (bytes/s), measured engine-free by
//	       polling the frontier growth (d0 over time)
//	  d0 = contiguous downloaded bytes now (leading run of whole pieces)
//
//	Playback started now stays ahead of the download for the whole film iff
//	the remaining download finishes before the playhead reaches the end:
//	      (S - d0) / R <= D            => READY NOW
//	Otherwise the wall-clock wait until that becomes true is:
//	      ETA_to_playable ~= (S - d0)/R - D
//	Buffer threshold (min contiguous bytes to start now):
//	      threshold = S - R*D          (<=0 means R >= B: playable at any %)
//	Readiness %:
//	      100 if threshold <= 0 else min(100, d0/threshold*100)
//
// "Ready" only fires after the condition holds for 2 consecutive samples (the
// thread's blip-proof rule: a single rate burst must not flip the gate).

import (
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
)

// Readiness is the live in-progress streaming state for one library item.
type Readiness struct {
	InProgress    bool
	Streamable    bool // ready to play now (2-sample confirmed)
	Sequential    bool
	ReadinessPct  float64 // 0..100 toward being able to start
	EtaSeconds    int64   // wall-clock wait until playable (0 = unknown)
	FrontierBytes int64   // safe contiguous prefix right now
	Size          int64   // apparent (eventual) size
	RateBps       float64 // measured download rate
	DurationSec   float64 // ffprobe duration of the partial (0 = unprobeable)
}

// readinessModel is the pure gate computation (table-tested against the
// thread's live numbers). rateBps <= 0 means "no rate measurement yet":
// not ready, readiness% falls back to plain download progress (d0/S).
func readinessModel(size, durationSec, prefix, rateBps float64) (ready bool, pct float64, etaSec float64) {
	if durationSec <= 0 || size <= 0 {
		return false, 0, 0 // no playable estimate: container header unavailable
	}
	if prefix <= 0 {
		return false, 0, 0
	}
	playbackRate := size / durationSec
	if rateBps <= 0 {
		// No rate sample yet: report download progress only.
		p := prefix / size * 100
		if p > 100 {
			p = 100
		}
		return false, p, 0
	}
	remaining := size - prefix
	if remaining <= 0 {
		return true, 100, 0
	}
	timeToDone := remaining / rateBps
	eta := timeToDone - durationSec
	if eta < 0 {
		eta = 0
	}
	threshold := size - rateBps*durationSec
	if threshold <= 0 || rateBps >= playbackRate {
		return true, 100, 0
	}
	pct = prefix / threshold * 100
	if pct > 100 {
		pct = 100
	}
	return timeToDone <= durationSec, pct, eta
}

// frontierSample is one (time, prefix) observation of an in-progress file.
type frontierSample struct {
	t      time.Time
	prefix int64
}

// readinessItem is the tracked state for one in-progress library item.
type readinessItem struct {
	path          string
	samples       []frontierSample
	durationSec   float64
	durationProbe time.Time // when D was last (re)probed
	readyStreak   int
	ready         bool
	lastRateBps   float64
	lastSnapshot  Readiness
}

// readinessTracker polls in-progress items, measures their frontier growth
// rate and computes the readiness gate. Owned by MediaLibrary; safe for
// concurrent use.
type readinessTracker struct {
	mu       sync.Mutex
	items    map[string]*readinessItem
	prober   func(path string) float64
	frontier func(path string) (Frontier, bool)
}

func newReadinessTracker(frontier func(path string) (Frontier, bool)) *readinessTracker {
	return &readinessTracker{
		items:    map[string]*readinessItem{},
		prober:   probe.GetDurationSync,
		frontier: frontier,
	}
}

// SetDurationProber overrides the ffprobe-backed duration prober (tests).
func (t *readinessTracker) SetDurationProber(fn func(path string) float64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if fn != nil {
		t.prober = fn
	}
}

// Track registers an in-progress path with its discovery-time frontier.
// Repeated Track calls are no-ops. The item starts with an in-progress
// snapshot so the LoadMedia gate refuses it even before the first poll (it
// cannot be ready with no rate measurement).
func (t *readinessTracker) Track(path string, fr Frontier) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.items[path]; ok {
		return
	}
	item := &readinessItem{path: path}
	item.lastSnapshot = Readiness{
		InProgress:    true,
		Sequential:    fr.Sequential,
		FrontierBytes: fr.Prefix,
		Size:          fr.Size,
	}
	t.items[path] = item
}

// Untrack forgets a path (completion, removal).
func (t *readinessTracker) Untrack(path string) {
	t.mu.Lock()
	delete(t.items, path)
	t.mu.Unlock()
}

// trackedPaths returns the current tracked paths.
func (t *readinessTracker) trackedPaths() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.items))
	for p := range t.items {
		out = append(out, p)
	}
	return out
}

// confirmSamples is how many consecutive ready samples are required before an
// item flips to Streamable (the thread's 2-consecutive-sample blip-proof rule).
var confirmSamples = 2

// rateWindow is the sliding time window over which the download rate R is
// measured (frontier growth per second). Matches the thread's 60 s windows.
var rateWindow = 60 * time.Second

// Poll re-measures every tracked item and updates its readiness state.
func (t *readinessTracker) Poll() {
	paths := t.trackedPaths()
	now := time.Now()
	for _, p := range paths {
		t.pollOne(p, now)
	}
}

func (t *readinessTracker) pollOne(path string, now time.Time) {
	t.mu.Lock()
	item, ok := t.items[path]
	if !ok {
		t.mu.Unlock()
		return
	}
	prober := t.prober
	t.mu.Unlock()

	fr, ok := t.frontier(path)
	if !ok {
		// No longer an in-progress file (completed / removed): drop it.
		t.Untrack(path)
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	// Re-probe D (ffprobe on the partial) at most every 30 s - the header is
	// written once, near the front, and stays readable as the file grows.
	if item.durationSec <= 0 || now.Sub(item.durationProbe) > 30*time.Second {
		item.durationSec = prober(path)
		item.durationProbe = now
	}

	// Keep only samples inside the measurement window.
	cutoff := now.Add(-rateWindow)
	kept := item.samples[:0]
	for _, s := range item.samples {
		if s.t.After(cutoff) {
			kept = append(kept, s)
		}
	}
	item.samples = append(kept, frontierSample{t: now, prefix: fr.Prefix})

	var rate float64
	if len(item.samples) >= 2 {
		first := item.samples[0]
		dt := now.Sub(first.t).Seconds()
		if dt > 0 {
			rate = float64(fr.Prefix-first.prefix) / dt
			if rate < 0 {
				rate = 0
			}
		}
	}
	item.lastRateBps = rate

	ready, pct, eta := readinessModel(float64(fr.Size), item.durationSec, float64(fr.Prefix), rate)
	if ready {
		item.readyStreak++
	} else {
		item.readyStreak = 0
	}
	if item.readyStreak >= confirmSamples {
		item.ready = true
	} else {
		item.ready = false
	}
	item.lastSnapshot = Readiness{
		InProgress:    true,
		Streamable:    item.ready,
		Sequential:    fr.Sequential,
		ReadinessPct:  pct,
		EtaSeconds:    int64(eta),
		FrontierBytes: fr.Prefix,
		Size:          fr.Size,
		RateBps:       rate,
		DurationSec:   item.durationSec,
	}
	if item.ready {
		// Refreshed every tick (5s) per download: log it every 10 minutes, not per tick.
		log.DebugfEvery("upcast:readiness", "readiness-streamable:"+path, 10*time.Minute, "in-progress streamable: %s (%.1f%% buffered, %.0f B/s)", path, pct, rate)
	}
}

// Snapshot returns the latest readiness state for a path.
func (t *readinessTracker) Snapshot(path string) (Readiness, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	item, ok := t.items[path]
	if !ok {
		return Readiness{}, false
	}
	return item.lastSnapshot, true
}
