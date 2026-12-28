package source

// segstore.go is the per-rendition segment store of the seekable cast
// pipeline: it owns one StreamRun (ffmpeg -> TS on stdout, cut by SplitTS
// into map-aligned segment files) and produces segments ON DEMAND. The
// receiver's playlist is the complete VOD map, so any segment can be
// requested at any time:
//   - already produced        -> served from disk
//   - near the running head   -> the run gets there (pacing keeps it close)
//   - anywhere else           -> the run RESTARTS at that segment (a seek)
// Pacing bounds how far the run produces past the receiver's last request
// (the old SIGSTOP throttle, now just read-pacing on the pipe), and pruning
// bounds the on-disk window behind it.

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/media/transcode"
)

const (
	segKeepBehind = 12               // produced segments kept behind the last request (fast small back-seeks)
	segMaxAhead   = 15               // produce at most this many segments past the last request
	segAheadJump  = 20               // a request further than this past the head restarts the run there
	segEnsureWait = 12 * time.Second // how long a segment request may wait before erroring (MPL retries twice)
	// segRestartDebounce coalesces near-simultaneous restart triggers: the
	// receiver fetches a seek window as several requests one index apart, and
	// each used to TERM the run the previous one just started (a restart
	// stampede, observed live: three runs killed within 1ms). Within the
	// window, later triggers wait; the wait loop re-evaluates as segments
	// arrive and restarts again only if the settled run still cannot serve.
	segRestartDebounce = 1200 * time.Millisecond
	segMaxRestarts     = 3 // per ensure call, before giving up
	// A request that lands within segProbeGrace of a run (re)start AND more than
	// segProbeMargin segments BELOW that run's start is treated as the receiver's
	// timeline PROBE - its segment #0 fetch right after a deep resume - not a
	// seek. It is produced OUT-OF-BAND (a throwaway one-segment run) so it cannot
	// reset lastReq (which stalls the resume run's producer via pace) or force an
	// i<=head restart (which kills the resume run and tears a hole in the
	// sequence: the "resume breaks after a minute, no more video data" bug). A
	// genuine back-seek lands outside the grace window and still restarts the run.
	segProbeGrace  = 20 * time.Second
	segProbeMargin = segAheadJump
)

var (
	errSegOutOfRange = errors.New("segment index out of range")
	errSegStopped    = errors.New("segment store stopped")
	errSegTimeout    = errors.New("segment not produced in time")
	errSegThrash     = errors.New("segment run keeps failing")
)

type segStore struct {
	label     string
	dir       string
	workDir   string
	ffmpeg    string
	m         *SegMap
	primary   bool
	mkArgs    func(from float64) []string
	probeArgs func(from float64) []string // one out-of-band probe segment: no sub/attachment sinks

	mu          sync.Mutex
	cond        *sync.Cond
	produced    map[int]bool
	pinned      map[int]bool // produced out-of-band (a probe); kept across prunes
	oob         map[int]bool // segments currently being produced out-of-band (dedup)
	lastReq     int
	head        int // highest index the current run has reached (-1 before the first)
	run         *transcode.StreamRun
	runStart    int
	runGen      int
	lastRestart time.Time // when the current run was started (restart debounce)
	lastRunErr  error     // why the most recent current run died (reported with errSegThrash)
	stopped     bool
}

func newSegStore(label, dir, workDir, ffmpegPath string, m *SegMap, primary bool, mkArgs, probeArgs func(from float64) []string) *segStore {
	st := &segStore{
		label:     label,
		dir:       dir,
		workDir:   workDir,
		ffmpeg:    ffmpegPath,
		m:         m,
		primary:   primary,
		mkArgs:    mkArgs,
		probeArgs: probeArgs,
		produced:  map[int]bool{},
		pinned:    map[int]bool{},
		oob:       map[int]bool{},
		head:      -1,
	}
	st.cond = sync.NewCond(&st.mu)
	return st
}

// start launches the producer at segment idx.
func (st *segStore) start(idx int) {
	st.mu.Lock()
	st.startLocked(idx, "start")
	st.mu.Unlock()
}

func (st *segStore) startLocked(idx int, reason string) {
	if st.stopped {
		return
	}
	if idx < 0 {
		idx = 0
	}
	if idx >= st.m.Count() {
		idx = st.m.Count() - 1
	}
	st.runGen++
	gen := st.runGen
	if old := st.run; old != nil {
		st.run = nil
		old.Stop(nil)
	}
	st.runStart = idx
	st.head = idx - 1
	st.lastReq = idx
	st.lastRestart = time.Now()
	hlsDebugf("segstore %s: run gen%d at #%d (t=%.1f, %s)", st.label, gen, idx, st.m.Start(idx), reason)
	run, err := transcode.StartStreamRun(st.ffmpeg, st.workDir, st.dir, st.mkArgs(st.m.Start(idx)), st.primary)
	if err != nil {
		hlsDebugf("segstore %s: ffmpeg start failed: %v", st.label, err)
		st.cond.Broadcast()
		return
	}
	st.run = run
	go st.runLoop(gen, run, idx)
}

// runLoop is the run's owner goroutine: it drains stdout through the splitter
// and reaps ffmpeg (the StreamRun contract), finalizing the tail segment only
// on a clean exit.
func (st *segStore) runLoop(gen int, run *transcode.StreamRun, startIdx int) {
	last := st.m.Count() - 1
	tail, splitErr := transcode.SplitTS(run.Stdout(), transcode.SplitSpec{
		Dir:      st.dir,
		Name:     SegName,
		FirstIdx: startIdx,
		StartAt:  st.m.Start(startIdx),
		LastIdx:  -1,
		EndAt: func(i int) float64 {
			if i >= last {
				return math.Inf(1) // the last segment ends at EOF
			}
			return st.m.End(i)
		},
		Pace:  func(next int) bool { return st.pace(gen, next) },
		OnSeg: func(i int) { st.onSeg(gen, i) },
	})
	err := run.WaitErr()

	st.mu.Lock()
	current := gen == st.runGen && !st.stopped
	st.mu.Unlock()
	if current && err == nil && splitErr == nil && tail >= 0 {
		// Clean EOF: the open tail is the run's final, complete segment.
		if transcode.FinalizeSegment(st.dir, SegName(tail)) == nil {
			st.onSeg(gen, tail)
		}
	} else if tail >= 0 {
		os.Remove(filepath.Join(st.dir, SegName(tail)+".part"))
	}
	if current && err != nil && !run.Stopped() {
		hlsDebugf("segstore %s: run at #%d died: %v", st.label, startIdx, err)
	}
	st.mu.Lock()
	if current && err != nil && !run.Stopped() {
		st.lastRunErr = err
	}
	if gen == st.runGen {
		st.run = nil
	}
	st.cond.Broadcast()
	st.mu.Unlock()
}

// pace blocks the producer before it opens segment `next` while it is far
// enough ahead of the receiver; returns false when the run was superseded.
func (st *segStore) pace(gen int, next int) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	for gen == st.runGen && !st.stopped && next-st.lastReq > segMaxAhead {
		st.cond.Wait()
	}
	return gen == st.runGen && !st.stopped
}

func (st *segStore) onSeg(gen int, i int) {
	st.mu.Lock()
	if gen != st.runGen || st.stopped {
		st.mu.Unlock()
		os.Remove(filepath.Join(st.dir, SegName(i)))
		return
	}
	st.produced[i] = true
	if i > st.head {
		st.head = i
	}
	st.pruneLocked()
	st.cond.Broadcast()
	st.mu.Unlock()
}

// pruneLocked drops produced segments far behind the receiver so the on-disk
// (tmpfs) window stays bounded; a later request for one regenerates it.
func (st *segStore) pruneLocked() {
	floor := st.lastReq - segKeepBehind
	for k := range st.produced {
		if k < floor && !st.pinned[k] {
			delete(st.produced, k)
			os.Remove(filepath.Join(st.dir, SegName(k)))
		}
	}
}

// ensure blocks until segment i exists (producing/restarting as needed) and
// returns its path.
func (st *segStore) ensure(i int, timeout time.Duration) (string, error) {
	if i < 0 || i >= st.m.Count() {
		return "", errSegOutOfRange
	}
	// Far-behind PROBE fast path: the receiver's #0 timeline fetch just after a
	// deep resume. Serve it out-of-band so it never resets lastReq or restarts
	// the run the player is actually consuming. Only within the grace window of
	// a run start, and only well below the run's start, so a genuine back-seek
	// (which lands outside the grace window) is untouched.
	st.mu.Lock()
	if st.produced[i] {
		p := filepath.Join(st.dir, SegName(i))
		st.mu.Unlock()
		return p, nil
	}
	isProbe := st.probeArgs != nil && st.run != nil && !st.stopped &&
		i+segProbeMargin < st.runStart && time.Since(st.lastRestart) < segProbeGrace
	st.mu.Unlock()
	if isProbe {
		if p, err := st.oobProduce(i, timeout); err == nil {
			return p, nil
		}
		// OOB failed (no encoder slot, etc.): fall through to the normal path so
		// the request is never worse off than before this change.
	}
	deadline := time.Now().Add(timeout)
	var wake *time.Timer
	defer func() {
		if wake != nil {
			wake.Stop()
		}
	}()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.lastReq = i
	st.cond.Broadcast() // a request landed: unblock pacing
	restarts := 0
	for {
		if st.produced[i] {
			return filepath.Join(st.dir, SegName(i)), nil
		}
		if st.stopped {
			return "", errSegStopped
		}
		// Restart when the current run can NEVER deliver i:
		//   - no run at all,
		//   - i is at or behind the head: the run already passed it (it was
		//     pruned, or predates the run) and production only moves forward -
		//     waiting would starve until timeout (observed live: a back-seek
		//     segment waited 25s while the run marched on ahead),
		//   - i is a far-forward jump (an input -ss restart beats transcoding
		//     the whole span in between).
		// Debounced: near-simultaneous triggers (the receiver fetches a seek
		// window as several requests) coalesce onto one restart instead of
		// TERMing each other's runs; while debounced, the wait below
		// re-evaluates on every produced segment.
		if st.run == nil || i <= st.head || i > st.head+segAheadJump {
			if time.Since(st.lastRestart) >= segRestartDebounce {
				if restarts >= segMaxRestarts {
					if st.lastRunErr != nil {
						return "", fmt.Errorf("%w: %v", errSegThrash, st.lastRunErr)
					}
					return "", errSegThrash
				}
				restarts++
				st.startLocked(i, "ensure #"+strconv.Itoa(i))
			}
		}
		if time.Now().After(deadline) {
			return "", errSegTimeout
		}
		if wake == nil {
			// Wake at the deadline, and periodically so a debounced trigger
			// re-evaluates even when no segments are arriving.
			wake = time.AfterFunc(segRestartDebounce, st.cond.Broadcast)
		} else {
			wake.Reset(segRestartDebounce)
		}
		st.cond.Wait()
	}
}

// waitUntil blocks on the cond until a broadcast or the deadline, returning
// false once the deadline has passed (sync.Cond has no timed wait; a one-shot
// timer broadcasts at the deadline, same pattern the ensure loop uses). Caller
// holds st.mu.
func (st *segStore) waitUntil(deadline time.Time) bool {
	d := time.Until(deadline)
	if d <= 0 {
		return false
	}
	t := time.AfterFunc(d, st.cond.Broadcast)
	st.cond.Wait()
	t.Stop()
	return time.Now().Before(deadline)
}

// oobProduce transcodes EXACTLY segment i on a throwaway run and pins it,
// without touching the main run's state (run / lastReq / head / gen). It backs
// the far-behind probe path in ensure so the receiver's timeline probe gets its
// segment while the resume run keeps producing forward, uninterrupted. Concurrent
// probes for the same segment coalesce onto the first.
func (st *segStore) oobProduce(i int, timeout time.Duration) (string, error) {
	name := SegName(i)
	deadline := time.Now().Add(timeout)
	st.mu.Lock()
	for st.oob[i] && !st.produced[i] && !st.stopped {
		if !st.waitUntil(deadline) {
			break
		}
	}
	if st.produced[i] {
		st.mu.Unlock()
		return filepath.Join(st.dir, name), nil
	}
	if st.stopped {
		st.mu.Unlock()
		return "", errSegStopped
	}
	st.oob[i] = true
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		delete(st.oob, i)
		st.cond.Broadcast()
		st.mu.Unlock()
	}()

	run, err := transcode.StartStreamRun(st.ffmpeg, st.workDir, st.dir, st.probeArgs(st.m.Start(i)), false)
	if err != nil {
		return "", err
	}
	last := st.m.Count() - 1
	got := make(chan struct{})
	var once sync.Once
	go transcode.SplitTS(run.Stdout(), transcode.SplitSpec{
		Dir:      st.dir,
		Name:     SegName,
		FirstIdx: i,
		StartAt:  st.m.Start(i),
		LastIdx:  i,
		EndAt: func(k int) float64 {
			if k >= last {
				return math.Inf(1)
			}
			return st.m.End(k)
		},
		Pace: func(next int) bool { return next <= i },
		OnSeg: func(k int) {
			if k == i {
				once.Do(func() { close(got) })
			}
		},
	})
	var perr error
	select {
	case <-got:
	case <-time.After(time.Until(deadline)):
		perr = errSegTimeout
	}
	run.Stop(nil)
	if perr != nil {
		return "", perr
	}
	st.mu.Lock()
	if st.stopped {
		st.mu.Unlock()
		os.Remove(filepath.Join(st.dir, name))
		return "", errSegStopped
	}
	st.produced[i] = true
	st.pinned[i] = true
	rs := st.runStart
	st.cond.Broadcast()
	st.mu.Unlock()
	hlsDebugf("segstore %s: probe #%d served out-of-band (run at #%d untouched)", st.label, i, rs)
	return filepath.Join(st.dir, name), nil
}

// invalidate wipes every produced segment (their encode parameters changed:
// audio track / gain) and restarts production at the given time.
func (st *segStore) invalidate(at float64) {
	st.mu.Lock()
	if st.stopped {
		st.mu.Unlock()
		return
	}
	for k := range st.produced {
		os.Remove(filepath.Join(st.dir, SegName(k)))
	}
	st.produced = map[int]bool{}
	st.pinned = map[int]bool{} // probe segments encoded with the old params are stale too
	if parts, err := filepath.Glob(filepath.Join(st.dir, "*.part")); err == nil {
		for _, p := range parts {
			os.Remove(p)
		}
	}
	st.startLocked(st.m.IndexFor(at), "invalidate")
	st.mu.Unlock()
}

// stop tears the store down (the run is stopped; files are the caller's to
// remove with the dir).
func (st *segStore) stop() {
	st.mu.Lock()
	st.stopped = true
	st.runGen++
	run := st.run
	st.run = nil
	st.cond.Broadcast()
	st.mu.Unlock()
	if run != nil {
		run.Stop(nil)
	}
}

// runIDs returns the live ffmpeg registry ids (for the stray-reaper keep set).
func (st *segStore) runIDs() []int64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.run == nil {
		return nil
	}
	return []int64{st.run.ID()}
}
