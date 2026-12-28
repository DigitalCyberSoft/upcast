package session

// autoplay_test.go - audit test for the "auto-play next episode of a series"
// feature in the HEADLESS (server-as-desktop) flow that the mobile PWA and the
// desktop client drive over keystone.
//
// The chain under test:
//   cast IDLE/FINISHED push
//     -> CastSession.handleEvent (cast.go: PlayerStateIDLE + "FINISHED")
//     -> pc.OnComplete = ds.onMediaComplete            (session.go)
//     -> GetNextEpisodeByPath picks episode 2          (store/library.go)
//     -> headless: 5s timer -> ds.confirmNextEpisode() (session.go)
//     -> ds.loadMedia(nextPath, 0, "")  <-- episode 2 must load
//
// lastLoad is recorded as the very first statement of loadMedia (before the
// loader runs), so it is a reliable sentinel for "did we reach loadMedia and
// with what path/startTime" without needing ffmpeg or a real device.

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// withAutoAdvance temporarily shortens the headless auto-advance window so the
// timer-driven tests stay fast and deterministic. Returns a restore func.
func withAutoAdvance(d time.Duration) func() {
	prev := nextEpisodeAutoAdvance
	nextEpisodeAutoAdvance = d
	return func() { nextEpisodeAutoAdvance = prev }
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// newHeadlessManager builds a real Manager whose desktop session is the
// server-as-desktop headless session (exactly what NewManager installs at
// boot for the mobile/keystone flow). No listener is bound; the loader never
// needs to complete for these tests.
func newHeadlessManager(t *testing.T) (*Manager, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cfg := config.Config{
		Version:      "test",
		Port:         freeTCPPort(t),
		CompatPort:   freeTCPPort(t),
		DataDir:      dir,
		FFmpegPath:   "ffmpeg",
		FFprobePath:  "ffprobe",
		CastReceiver: "CC1AD845",
	}
	// noopReg suppresses the keystone first-boot cloud registration (a real
	// network POST that otherwise stalls ~8s per test on an offline CI box).
	mgr, err := NewManager(cfg, st, noopReg{})
	if err != nil {
		st.Close()
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		mgr.Close()
		st.Close()
	})
	return mgr, st
}

// readLastLoad returns a copy of ds.lastLoad under the lock.
func readLastLoad(ds *DesktopSession) *loadArgs {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.lastLoad == nil {
		return nil
	}
	cp := *ds.lastLoad
	return &cp
}

const (
	ep1Path = "/lib/Show/Show.S01E01.mkv"
	ep2Path = "/lib/Show/Show.S01E02.mkv"
)

func addTwoEpisodeSeries(t *testing.T, st *store.Store) {
	t.Helper()
	ep1 := store.Doc{"type": "show", "path": ep1Path, "normalizedName": "show", "season": "01", "episodes": []interface{}{"01"}}
	ep2 := store.Doc{"type": "show", "path": ep2Path, "normalizedName": "show", "season": "01", "episodes": []interface{}{"02"}}
	if err := st.Library().AddShow(ep1); err != nil {
		t.Fatalf("AddShow ep1: %v", err)
	}
	if err := st.Library().AddShow(ep2); err != nil {
		t.Fatalf("AddShow ep2: %v", err)
	}
}

// TestHeadlessAutoPlay_ConfirmLoadsPendingEpisode is the deterministic core:
// with a pending next episode set, confirmNextEpisode() must load it. The
// load itself is fired in a goroutine and observed via lastLoad, so a slow /
// blocking loader cannot hang the test.
func TestHeadlessAutoPlay_ConfirmLoadsPendingEpisode(t *testing.T) {
	mgr, _ := newHeadlessManager(t)
	ds := mgr.headless

	// Confirm the installed session really is the headless one (this is the
	// branch onMediaComplete keys off of).
	if _, ok := ds.s.(headlessSession); !ok {
		t.Fatalf("installed desktop session is not headless: %T", ds.s)
	}

	ep := store.Doc{"type": "show", "path": ep2Path, "normalizedName": "show", "season": "01", "episodes": []interface{}{"02"}}
	ds.mu.Lock()
	ds.pendingNext = &ep
	ds.mu.Unlock()

	go ds.confirmNextEpisode()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ll := readLastLoad(ds); ll != nil {
			if ll.path != ep2Path {
				t.Fatalf("confirmNextEpisode loaded %q, want episode 2 %q", ll.path, ep2Path)
			}
			if ll.startTime != 0 {
				t.Fatalf("confirmNextEpisode startTime = %v, want 0 (restart from beginning)", ll.startTime)
			}
			return // success: episode 2 was loaded
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("confirmNextEpisode never loaded the pending episode (lastLoad stayed nil) - " +
		"pendingNext is cleared by cancelNextEpisode() before it is read")
}

// TestHeadlessAutoPlay_OnCompleteAutoLoadsNextEpisode exercises the full
// headless chain: onMediaComplete (the pc.OnComplete target fired by a cast
// IDLE/FINISHED push) must, with no playlist and no UI, auto-load the next
// episode after the headless timer.
func TestHeadlessAutoPlay_OnCompleteAutoLoadsNextEpisode(t *testing.T) {
	defer withAutoAdvance(500 * time.Millisecond)() // production window is 10s; keep the test fast
	mgr, st := newHeadlessManager(t)
	ds := mgr.headless
	addTwoEpisodeSeries(t, st)

	// The library ordering must resolve ep1 -> ep2 (sanity for the fixture).
	nxt, found, err := ds.lib.GetNextEpisodeByPath(ep1Path)
	if err != nil || !found {
		t.Fatalf("GetNextEpisodeByPath(ep1): found=%v err=%v", found, err)
	}
	if nxt.GetString("path") != ep2Path {
		t.Fatalf("next episode = %q, want %q", nxt.GetString("path"), ep2Path)
	}

	// Simulate the cast device signalling that episode 1 finished.
	ds.onMediaComplete(ep1Path)

	// pendingNext must be armed immediately.
	ds.mu.Lock()
	pend := ds.pendingNext
	ds.mu.Unlock()
	if pend == nil || pend.GetString("path") != ep2Path {
		t.Fatalf("pendingNext not armed to ep2 after completion: %v", pend)
	}

	// The headless auto-play timer must confirm and load episode 2.
	deadline := time.Now().Add(9 * time.Second)
	for time.Now().Before(deadline) {
		if ll := readLastLoad(ds); ll != nil && ll.path == ep2Path {
			return // success: headless series auto-play loaded episode 2
		}
		time.Sleep(50 * time.Millisecond)
	}
	ll := readLastLoad(ds)
	t.Fatalf("episode 2 did not auto-load within the window (lastLoad=%v) - "+
		"HEADLESS series auto-play is broken", ll)
}

// getJSON issues a GET against the keystone handler and decodes the JSON body.
func getJSON(t *testing.T, h http.Handler, path string) map[string]interface{} {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("GET %s: decode: %v", path, err)
	}
	return out
}

// TestPlayNextEndpoint_LoadsNextEpisode drives the real keystone /play-next
// endpoint against the headless Manager: with a next episode pending, the
// endpoint must load it now (server-driven advance).
func TestPlayNextEndpoint_LoadsNextEpisode(t *testing.T) {
	mgr, _ := newHeadlessManager(t)
	ds := mgr.headless

	ep := store.Doc{"type": "show", "path": ep2Path, "normalizedName": "show", "season": "01", "episodes": []interface{}{"02"}}
	ds.mu.Lock()
	ds.pendingNext = &ep
	ds.mu.Unlock()

	body := getJSON(t, mgr.Keystone().Handler(), "/play-next?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("/play-next response: %v", body)
	}
	// PlayNext -> confirmNextEpisode -> loadMedia(ep2, 0). lastLoad is set at
	// the first statement of loadMedia, so it is observable once the endpoint
	// (which drives the load synchronously) has returned.
	ll := readLastLoad(ds)
	if ll == nil || ll.path != ep2Path {
		t.Fatalf("/play-next did not load episode 2 (lastLoad=%v)", ll)
	}
	if ll.startTime != 0 {
		t.Fatalf("/play-next startTime = %v, want 0 (restart from beginning)", ll.startTime)
	}
	// The pending episode is consumed by the advance.
	if ds.NextEpisode() != nil {
		t.Errorf("nextEpisode must be cleared after /play-next, got %+v", ds.NextEpisode())
	}
}

// TestCancelNextEpisodeEndpoint_StopsAutoAdvance drives the real keystone
// /cancel-next-episode endpoint: it must stop the pending auto-advance (no
// load fires) and clear the countdown, while KEEPING nextEpisode populated so
// a client can still offer a manual "Play next".
func TestCancelNextEpisodeEndpoint_StopsAutoAdvance(t *testing.T) {
	mgr, _ := newHeadlessManager(t)
	ds := mgr.headless

	ep := store.Doc{"type": "show", "path": ep2Path, "normalizedName": "show", "season": "01", "episodes": []interface{}{"02"}}
	// Arm a short real countdown, exactly as onMediaComplete would (headless).
	ds.mu.Lock()
	ds.pendingNext = &ep
	ds.nextEpDeadline = time.Now().Add(500 * time.Millisecond)
	ds.nextEpTimer = time.AfterFunc(500*time.Millisecond, func() { ds.confirmNextEpisode() })
	ds.mu.Unlock()

	body := getJSON(t, mgr.Keystone().Handler(), "/cancel-next-episode?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("/cancel-next-episode response: %v", body)
	}

	// The countdown is cleared immediately.
	if in := ds.NextEpisodeIn(); in != 0 {
		t.Errorf("nextEpisodeIn after cancel = %d, want 0", in)
	}
	// nextEpisode stays populated for a manual play.
	if ne := ds.NextEpisode(); ne == nil || ne.Path != ep2Path {
		t.Errorf("nextEpisode after cancel = %v, want it kept at %q", ne, ep2Path)
	}
	// Past the original deadline, the auto-advance must NOT have fired.
	time.Sleep(800 * time.Millisecond)
	if ll := readLastLoad(ds); ll != nil {
		t.Fatalf("/cancel-next-episode did not stop the auto-advance (loaded %q)", ll.path)
	}
}
