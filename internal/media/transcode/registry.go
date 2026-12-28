package transcode

import (
	"sync"
	"time"
)

// --- live transcode registry -------------------------------------------------
// Every running ffmpeg registers here so the server can (a) stop them ALL on
// shutdown - UnloadMedia's teardown is async and races os.Exit, which is how
// encoders were orphaned on restart - and (b) reap a stray that outlived its
// session. The highest id is the most recent; primary marks the main rendition.
// Both the chunked Module and the pipe-fed StreamRun (the seekable cast
// pipeline) register through the same table.
type liveTranscode interface {
	ID() int64
	PrimaryFlag() bool
	StartedAtTime() time.Time
	OutputDir() string
	Stop(cb func())
}

var (
	regMu   sync.Mutex
	regSeq  int64
	regLive = map[int64]liveTranscode{}
)

func nextID() int64 { regMu.Lock(); regSeq++; id := regSeq; regMu.Unlock(); return id }
func register(m liveTranscode) {
	regMu.Lock()
	regLive[m.ID()] = m
	n := len(regLive)
	regMu.Unlock()
	debugf("transcode %d registered (primary=%t) - %d live", m.ID(), m.PrimaryFlag(), n) // >1 non-variant live = a leak
}
func deregister(m liveTranscode) {
	regMu.Lock()
	delete(regLive, m.ID())
	n := len(regLive)
	regMu.Unlock()
	debugf("transcode %d deregistered - %d live", m.ID(), n)
}

// ID is the module's registry id (monotonic; the highest live id is the most
// recently started transcode). SetPrimary marks the primary rendition (set
// before Start, so it is race-free vs the registry).
func (m *Module) ID() int64         { return m.id }
func (m *Module) SetPrimary(p bool) { m.primary = p }

// PrimaryFlag / StartedAtTime satisfy the registry's liveTranscode view.
func (m *Module) PrimaryFlag() bool        { return m.primary }
func (m *Module) StartedAtTime() time.Time { return m.startedAt }

// LiveInfo is a snapshot row (highest ID = most recent).
type LiveInfo struct {
	ID        int64
	Primary   bool
	OutputDir string
	Age       time.Duration
}

// Live snapshots the running transcodes for diagnostics + reaping.
func Live() []LiveInfo {
	regMu.Lock()
	defer regMu.Unlock()
	now := time.Now()
	out := make([]LiveInfo, 0, len(regLive))
	for _, m := range regLive {
		out = append(out, LiveInfo{ID: m.ID(), Primary: m.PrimaryFlag(), OutputDir: m.OutputDir(), Age: now.Sub(m.StartedAtTime())})
	}
	return out
}

// StopAll stops every live transcode and BLOCKS until each ffmpeg has actually
// exited. Call on server shutdown so no encoder is orphaned when the process
// exits (UnloadMedia's async teardown otherwise races os.Exit).
func StopAll() {
	regMu.Lock()
	mods := make([]liveTranscode, 0, len(regLive))
	for _, m := range regLive {
		mods = append(mods, m)
	}
	regMu.Unlock()
	var wg sync.WaitGroup
	for _, m := range mods {
		wg.Add(1)
		go func(mm liveTranscode) {
			defer wg.Done()
			done := make(chan struct{})
			mm.Stop(func() { close(done) })
			<-done
		}(m)
	}
	wg.Wait()
}

// Reap stops every live transcode whose id is NOT in keep and that has run
// longer than minAge (the age guard avoids killing a just-started module whose
// owner has not recorded it yet). Best-effort + async; returns how many were
// reaped. Cleans up a stray that outlived its session.
func Reap(keep map[int64]bool, minAge time.Duration) int {
	regMu.Lock()
	now := time.Now()
	var strays []liveTranscode
	for id, m := range regLive {
		if !keep[id] && now.Sub(m.StartedAtTime()) >= minAge {
			strays = append(strays, m)
		}
	}
	regMu.Unlock()
	for _, m := range strays {
		m.Stop(nil)
	}
	return len(strays)
}
