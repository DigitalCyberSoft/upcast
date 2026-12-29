package library

import (
	"path/filepath"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/fsnotify/fsnotify"
)

// This file adds the live library watcher (issue #38): an fsnotify-based
// RootWatcher that watches every *tracked* directory - not just the roots -
// and feeds filesystem events back into the scanner's existing per-directory
// diff. fsnotify is non-recursive on every platform, so watches are added as
// the diff discovers subdirectories and dropped when a directory tree is
// removed; the periodic priority scans stay as the self-healing backstop for
// events the watcher misses (inotify overflow, unmounted drives, watch cap).
//
// Events are coalesced per parent directory into a short debounce window and
// one diff per tick; during an active file copy the stream of Write events
// keeps re-arming the timer, so the diff runs once the writes settle.

// liveWatchDebounce is how long a directory's events are coalesced before the
// scanner diffs it. Package-level so tests can shrink it.
var liveWatchDebounce = 750 * time.Millisecond

// writeRediffInterval rate-limits progress-driven re-diffs: a directory that is only being
// WRITTEN to (a download in progress, or a modified file that keeps changing) is re-verified at
// most this often, instead of every couple of seconds. Re-checking every partial's progress on
// each write burst pegged the CPU + spammed the scanner log. Structural changes
// (Create/Remove/Rename - a file added, removed, or a download finishing by rename) bypass this
// and diff promptly. The periodic priority scan (5 min) is the backstop for anything missed.
var writeRediffInterval = 3 * time.Minute

// liveWatchRetry is the delay before retrying a diff that was deferred
// because a scan was in flight.
var liveWatchRetry = 500 * time.Millisecond

// liveWatchMaxDirs caps the number of live fsnotify watches (one inotify
// watch / kqueue descriptor per directory). Trees larger than the cap are
// covered by the periodic scans rather than exhausting max_user_watches.
var liveWatchMaxDirs = 1024

// modifiedSettleWindow is how long a modified file must be quiet (mtime age)
// before MODIFIED is emitted: a file still being written keeps a fresh mtime
// and its diff is re-scheduled instead, so an active overwrite never storms
// the journal with MODIFIED entries.
var modifiedSettleWindow = 2 * time.Second

// movePairWindow is how long a removal stays pending for move pairing: a
// rename shows up as a removal in one directory's diff and an addition in
// another's (or the same one, one tick later); the removal is held back for
// this window so the two can be paired into one MOVED. A real delete's
// DELETED journal entry therefore lands up to this window after its diff.
var movePairWindow = 2 * time.Second

// pendingDiff is one watched directory's coalescing state.
type pendingDiff struct {
	timer *time.Timer
	// fresh re-diffs the directory once after modifiedSettleWindow when a
	// tracked file changed but was still being written.
	fresh bool
}

// RootWatcher owns the fsnotify watcher over the tracked directories.
type RootWatcher struct {
	s *FileScanner

	mu         sync.Mutex
	w          *fsnotify.Watcher
	watched    map[string]struct{}
	pending    map[string]*pendingDiff
	lastDiffAt map[string]int64 // unix ms of the last diff per dir, to rate-limit progress re-diffs
	closed     bool
	capHit     bool // liveWatchMaxDirs reached: some folders are on periodic scans only
	osLimitHit bool // fsnotify Add failed (likely the OS inotify max_user_watches limit)
}

// WatcherStats reports live-watch health for the Settings page: how many folders are
// watched, the cap, and whether the cap or the OS inotify limit has been hit (either
// means new downloads in unwatched folders are not seen in real time).
type WatcherStats struct {
	Watched    int  `json:"watched"`
	Cap        int  `json:"cap"`
	CapHit     bool `json:"capHit"`
	OSLimitHit bool `json:"osLimitHit"`
}

func (rw *RootWatcher) stats() WatcherStats {
	if rw == nil {
		return WatcherStats{Cap: liveWatchMaxDirs}
	}
	rw.mu.Lock()
	defer rw.mu.Unlock()
	return WatcherStats{Watched: len(rw.watched), Cap: liveWatchMaxDirs, CapHit: rw.capHit, OSLimitHit: rw.osLimitHit}
}

// newRootWatcher creates the watcher and starts its event loop. On failure
// (rare: fd exhaustion) it returns nil and the scanner runs on periodic scans
// alone.
func newRootWatcher(s *FileScanner) *RootWatcher {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		log.Errorf("upcast:scanner", "live library watcher unavailable: %v", err)
		return nil
	}
	rw := &RootWatcher{
		s:       s,
		w:       w,
		watched: map[string]struct{}{},
		pending: map[string]*pendingDiff{},
	}
	go rw.run()
	return rw
}

// close stops the watcher and cancels every pending diff.
func (rw *RootWatcher) close() {
	if rw == nil {
		return
	}
	rw.mu.Lock()
	if rw.closed {
		rw.mu.Unlock()
		return
	}
	rw.closed = true
	for _, p := range rw.pending {
		if p.timer != nil {
			p.timer.Stop()
		}
	}
	rw.pending = map[string]*pendingDiff{}
	rw.mu.Unlock()
	if rw.w != nil {
		_ = rw.w.Close()
	}
}

// add starts watching dir. Dirs at/over the cap are skipped (the periodic
// scan covers them); idempotent.
func (rw *RootWatcher) add(dir string) {
	if rw == nil {
		return
	}
	rw.mu.Lock()
	if rw.closed || rw.w == nil {
		rw.mu.Unlock()
		return
	}
	if _, ok := rw.watched[dir]; ok {
		rw.mu.Unlock()
		return
	}
	if len(rw.watched) >= liveWatchMaxDirs {
		rw.capHit = true
		rw.mu.Unlock()
		log.Debugf("upcast:scanner", "live watch cap reached (%d); %s covered by periodic scans", liveWatchMaxDirs, dir)
		return
	}
	rw.watched[dir] = struct{}{}
	rw.mu.Unlock()
	// Not under the lock: on Windows Add waits for the thread that delivers the events, which waits
	// for run to take them, which waits for the lock. With 50 events on their way that was for ever.
	if err := rw.w.Add(dir); err != nil {
		rw.mu.Lock()
		delete(rw.watched, dir)
		rw.osLimitHit = true // typically ENOSPC = inotify max_user_watches exhausted
		rw.mu.Unlock()
		log.Debugf("upcast:scanner", "watch add failed for %s: %v", dir, err)
	}
}

// remove stops watching dir and drops any pending diff for it.
func (rw *RootWatcher) remove(dir string) {
	if rw == nil {
		return
	}
	rw.mu.Lock()
	if _, ok := rw.watched[dir]; !ok {
		rw.mu.Unlock()
		return
	}
	delete(rw.watched, dir)
	if p, ok := rw.pending[dir]; ok {
		if p.timer != nil {
			p.timer.Stop()
		}
		delete(rw.pending, dir)
	}
	rw.mu.Unlock()
	if rw.w != nil {
		_ = rw.w.Remove(dir)
	}
}

// watchedDirs returns a snapshot of the currently watched directory paths.
func (rw *RootWatcher) watchedDirs() []string {
	if rw == nil {
		return nil
	}
	rw.mu.Lock()
	defer rw.mu.Unlock()
	out := make([]string, 0, len(rw.watched))
	for d := range rw.watched {
		out = append(out, d)
	}
	return out
}

// schedule arms (or re-arms) the debounce timer for dir. after overrides the
// default debounce window (used for the fresh-file re-diff and scan retry).
func (rw *RootWatcher) schedule(dir string, after time.Duration) {
	if rw == nil {
		return
	}
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.closed || rw.w == nil {
		return
	}
	if _, ok := rw.watched[dir]; !ok {
		return
	}
	p, ok := rw.pending[dir]
	if !ok {
		p = &pendingDiff{}
		rw.pending[dir] = p
	}
	if p.timer != nil {
		p.timer.Stop()
	}
	if after <= 0 {
		after = liveWatchDebounce
	}
	p.timer = time.AfterFunc(after, func() { rw.diffNow(dir) })
}

// diffNow runs the scanner's per-directory diff for dir (on a fresh
// goroutine; the fsnotify read loop must never block on probes/scans). If a
// scan is in flight the diff is deferred and retried, since the scan will
// itself visit the directory. If a tracked file changed but is still being
// written, the diff is re-scheduled after the settle window so MODIFIED is
// emitted once the file is quiet.
func (rw *RootWatcher) diffNow(dir string) {
	rw.mu.Lock()
	if _, ok := rw.watched[dir]; !ok {
		rw.mu.Unlock()
		return
	}
	delete(rw.pending, dir)
	if rw.lastDiffAt == nil {
		rw.lastDiffAt = map[string]int64{}
	}
	rw.lastDiffAt[dir] = time.Now().UnixMilli()
	rw.mu.Unlock()

	added, fresh, err := rw.s.diffDirectory(dir)
	if err == ErrBusy {
		// Merge with the in-flight scan: retry shortly after (the scan's own
		// diff will have covered this directory by then; the retry is a no-op
		// diff in the common case).
		rw.schedule(dir, liveWatchRetry)
		return
	}
	if err != nil {
		log.Errorf("upcast:scanner", "live diff of %s failed: %v", dir, err)
		return
	}
	if fresh {
		// A still-writing file wants a re-diff to emit MODIFIED once it settles. For a long-running
		// write (a download) that would loop every modifiedSettleWindow (~2s) and peg the CPU, so
		// rate-limit it to writeRediffInterval like any other progress re-diff. A quick
		// in-place overwrite's MODIFIED is therefore delayed up to that window - fine for a library.
		rw.scheduleProgressDiff(dir)
	}
	// Newly discovered subdirectories need their contents scanned now: the
	// parent diff only inserted their dir records. scanDirWhenReady defers to
	// a running scan (BUSY) exactly like addDirectory does.
	for _, d := range added {
		// WATCH the new subdirectory too. A download lands in its OWN subdir, and the file
		// finishes (later writes / a rename) AFTER this first scan - which usually sees only an
		// empty or in-progress file. Without a watch on the subdir the completion is never seen,
		// so a new download never appears. add() is
		// idempotent and cascades: once d is watched, a nested subdir's Create diffs d and gets
		// added the same way.
		rw.add(d)
		if err := rw.s.scanDirWhenReady(d); err != nil {
			log.Errorf("upcast:scanner", "scan of new dir %s failed: %v", d, err)
		}
	}
}

// run is the fsnotify event loop. Every create/remove/rename/write under a
// watched directory coalesces into that directory's debounce; an overflow
// error forces a full priority scan (the backstop for lost events).
func (rw *RootWatcher) run() {
	for {
		select {
		case ev, ok := <-rw.w.Events:
			if !ok {
				return
			}
			rw.handleEvent(ev)
		case err, ok := <-rw.w.Errors:
			if !ok {
				return
			}
			log.Errorf("upcast:scanner", "live watcher error: %v", err)
			if err == fsnotify.ErrEventOverflow {
				log.Infof("upcast:scanner", "inotify queue overflow - forcing a rescan")
				// Not here: the scan adds watches, for which the events have to keep flowing.
				go func() {
					if err := rw.s.ScanByPriority(PriorityVeryLikely); err != nil && err != ErrBusy {
						log.Errorf("upcast:scanner", "the scan after an overflow failed: %v", err)
					}
				}()
			}
		}
	}
}

func (rw *RootWatcher) handleEvent(ev fsnotify.Event) {
	if ev.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename|fsnotify.Write) == 0 {
		return
	}
	// A Write only changes a file's CONTENT (download progress); Create/Remove/Rename change the
	// directory's file SET. Structural changes diff promptly; a pure Write is rate-limited so an
	// actively downloading folder is not re-verified every couple of seconds.
	structural := ev.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0
	// A child change surfaces on the parent directory; a removed/renamed
	// directory surfaces on the directory itself. Diff whichever of the two
	// is actually watched.
	parent := filepath.Dir(ev.Name)
	rw.mu.Lock()
	_, parentWatched := rw.watched[parent]
	_, selfWatched := rw.watched[ev.Name]
	rw.mu.Unlock()
	if parentWatched {
		rw.scheduleEvent(parent, structural)
	}
	if selfWatched && !parentWatched {
		rw.scheduleEvent(ev.Name, structural)
	}
}

// scheduleEvent schedules a diff of dir: promptly (liveWatchDebounce) for a structural change
// (file added/removed/renamed), or after the settle window for a progress-only (Write) change so
// a one-off in-place modification (or a completed download) is journaled once the file goes quiet.
func (rw *RootWatcher) scheduleEvent(dir string, structural bool) {
	if structural {
		rw.schedule(dir, liveWatchDebounce)
		return
	}
	rw.scheduleSettleDiff(dir)
}

// scheduleSettleDiff schedules a Write-triggered diff after modifiedSettleWindow, so an in-place
// modification (or a completed download) is journaled PROMPTLY once the file is quiet. While a diff
// is already pending the timer is left as-is (a write storm does not move it); a diff that then
// finds the file STILL being written re-arms via scheduleProgressDiff, which rate-limits an actively
// downloading folder to writeRediffInterval. So the settled case stays prompt (it lands in ~2s, not
// after the 3-min progress cooldown) without reintroducing the old every-couple-of-seconds re-diff
// loop that pegged the CPU on a folder full of in-progress downloads.
func (rw *RootWatcher) scheduleSettleDiff(dir string) {
	rw.mu.Lock()
	if p, ok := rw.pending[dir]; ok && p.timer != nil {
		rw.mu.Unlock()
		return
	}
	rw.mu.Unlock()
	rw.schedule(dir, modifiedSettleWindow)
}

// scheduleProgressDiff schedules a Write/progress re-diff of dir no sooner than writeRediffInterval
// after its last diff, so an actively downloading folder is re-verified every few minutes, not every
// couple of seconds. If a re-diff is already queued
// for dir the timer is left as-is (the cooldown target does not move), so a fast download's write
// storm does not churn the timer.
func (rw *RootWatcher) scheduleProgressDiff(dir string) {
	now := time.Now().UnixMilli()
	rw.mu.Lock()
	if p, ok := rw.pending[dir]; ok && p.timer != nil {
		rw.mu.Unlock()
		return
	}
	last := int64(0)
	if rw.lastDiffAt != nil {
		last = rw.lastDiffAt[dir]
	}
	rw.mu.Unlock()
	wait := liveWatchDebounce
	if last > 0 {
		if rem := time.Duration(last+writeRediffInterval.Milliseconds()-now) * time.Millisecond; rem > wait {
			wait = rem
		}
	}
	rw.schedule(dir, wait)
}
