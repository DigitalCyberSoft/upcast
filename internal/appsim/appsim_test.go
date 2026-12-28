package appsim

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/DigitalCyberSoft/upcast/internal/keystone/keystonetest"
	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/server"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// ---------------------------------------------------------------------------
// Scripted fake keystone server
//
// It audits EVERY request for keystoneId + keystoneVersion=2 (the contract the
// client must satisfy), and models a series so the App's next-episode /
// auto-advance behaviour can be driven hermetically. No real network, no real
// server, no casting.
// ---------------------------------------------------------------------------

type fakeKeystone struct {
	mu sync.Mutex

	serverID string // the server's own keystone identity (returned in responses)

	// request audit
	requests   int
	violations []string // paths that arrived without keystoneId / keystoneVersion=2
	pairedID   string   // keystoneId seen on the last /pair

	// captured raw params for scale/absolute assertions
	lastVolumeLevel string
	lastSeekSeconds string
	lastHidePath    string // issue 34: path on the last /library/hide|unhide

	// subtitle-style capture (issue #30)
	lastStyleSize     string
	lastStyleColor    string
	lastStylePosition string

	// captured track-selection params (issue #2)
	lastSelectSubtitle string
	lastSelectAudio    string

	// seek modeling for the skip-30 tests: when seekTracks is set, /seek moves
	// the modeled currentTime (a receiver acknowledging the seek) so tests can
	// assert the position actually moves by ±30 and clamps at the boundaries.
	seekTracks bool
	pos        float64 // modeled currentTime used when seekTracks is set

	// series model
	episodes         []string // ordered numeric episode paths (E1..En)
	current          string
	playing          bool
	vetoed           bool
	lexical          bool // buggy successor: return the lexical-next episode
	autoAdvanceAfter int  // /status polls before a server-driven advance (0 disables)
	countdown        int

	// remote access (issue #48) surface the fake echoes on /status
	remoteAccessState  string
	publicURL          string
	remoteAccessReason string

	// progress store: the server-side watched-position DB, shared by every
	// paired client (the cross-device contract under test).
	progress map[string][2]float64 // path -> {progress, duration}
}

func newFake(episodes []string, autoAdvanceAfter int, lexical bool) (*httptest.Server, *fakeKeystone) {
	f := &fakeKeystone{
		serverID:         "srv-uuid-a:srv-uuid-b",
		episodes:         episodes,
		lexical:          lexical,
		autoAdvanceAfter: autoAdvanceAfter,
		progress:         map[string][2]float64{},
	}
	return httptest.NewServer(http.HandlerFunc(f.handle)), f
}

// successorLocked returns the next episode after ep. Numeric mode returns the
// next element in the numerically-ordered slice; lexical (buggy) mode sorts the
// paths as strings first, so E1's successor becomes E10.
func (f *fakeKeystone) successorLocked(ep string) (string, bool) {
	list := f.episodes
	if f.lexical {
		sorted := append([]string(nil), f.episodes...)
		sort.Strings(sorted)
		list = sorted
	}
	for i, e := range list {
		if e == ep {
			if i+1 < len(list) {
				return list[i+1], true
			}
			return "", false
		}
	}
	return "", false
}

func (f *fakeKeystone) doLoadLocked(ep string) {
	f.current = ep
	f.playing = true
	f.vetoed = false
	f.countdown = f.autoAdvanceAfter
}

func (f *fakeKeystone) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	q := r.URL.Query()
	f.requests++
	if q.Get("keystoneId") == "" || q.Get("keystoneVersion") != "2" {
		f.violations = append(f.violations, r.URL.Path+"?"+r.URL.RawQuery)
	}

	basicOK := map[string]interface{}{
		"success": true, "keystoneId": f.serverID, "keystoneVersion": 2,
	}

	switch r.URL.Path {
	case "/pair":
		f.pairedID = q.Get("keystoneId")
		writeJSON(w, basicOK)

	case "/status":
		// Server-driven auto-advance simulation (deterministic, poll-driven).
		if f.autoAdvanceAfter > 0 && !f.vetoed {
			if succ, ok := f.successorLocked(f.current); ok {
				if f.countdown > 0 {
					f.countdown--
				}
				if f.countdown == 0 {
					f.doLoadLocked(succ)
				}
			}
		}
		writeJSON(w, f.statusLocked())

	case "/load-media":
		f.doLoadLocked(q.Get("mediaId"))
		writeJSON(w, basicOK)

	case "/play-next":
		if succ, ok := f.successorLocked(f.current); ok {
			f.doLoadLocked(succ)
		}
		writeJSON(w, basicOK)

	case "/cancel-next-episode":
		// Veto: stop the auto-advance but keep nextEpisode populated.
		f.vetoed = true
		f.countdown = 0
		writeJSON(w, basicOK)

	case "/devices":
		writeJSON(w, map[string]interface{}{
			"success": true,
			"devices": []keystone.CastDevice{
				{Name: "Living Room TV", Address: "192.168.1.179:8009", Model: "Google TV Streamer"},
			},
		})

	case "/library":
		writeJSON(w, map[string]interface{}{
			"success": true, "keystoneId": f.serverID, "keystoneVersion": 2, "resync": true,
			"changes": []map[string]interface{}{
				{"type": "movie", "path": "/movies/Matrix.mkv", "shortPath": "/movies/Matrix.mkv", "title": "The Matrix", "year": "1999"},
			},
		})

	case "/library/hide", "/library/unhide":
		f.lastHidePath = q.Get("path")
		writeJSON(w, basicOK)

	case "/library/hidden":
		writeJSON(w, map[string]interface{}{
			"success": true, "keystoneId": f.serverID, "keystoneVersion": 2,
			"hidden": []keystone.HiddenEntry{
				{Path: "/movies/Matrix.mkv", Basename: "Matrix.mkv", Size: 1234, DateHidden: 1700000000000},
			},
		})

	case "/volume":
		f.lastVolumeLevel = q.Get("level")
		writeJSON(w, basicOK)

	case "/seek":
		f.lastSeekSeconds = q.Get("seconds")
		if f.seekTracks {
			if s, err := strconv.ParseFloat(q.Get("seconds"), 64); err == nil {
				f.pos = s
			}
		}
		writeJSON(w, basicOK)

	case "/subtitle-style":
		f.lastStyleSize = q.Get("size")
		f.lastStyleColor = q.Get("color")
		f.lastStylePosition = q.Get("position")
		writeJSON(w, basicOK)

	case "/select-subtitle":
		f.lastSelectSubtitle = q.Get("identifier")
		writeJSON(w, basicOK)

	case "/select-audio":
		f.lastSelectAudio = q.Get("identifier")
		writeJSON(w, basicOK)

	case "/track-list":
		writeJSON(w, map[string]interface{}{
			"success": true,
			"subtitle": []map[string]interface{}{
				{"index": 0, "identifier": "sub-eng", "language": "eng", "codec": "subrip", "title": "English", "supported": true, "selected": true},
				{"index": 1, "identifier": "sub-fre", "language": "fre", "codec": "subrip", "supported": true, "selected": false},
			},
			"audio": []map[string]interface{}{
				{"index": 0, "identifier": "aud-eng", "language": "eng", "codec": "aac", "supported": true, "selected": true},
				{"index": 1, "identifier": "aud-fre", "language": "fre", "codec": "ac3", "supported": false, "selected": false},
			},
		})

	case "/set-progress":
		// Mirrors the real server: upsert {path -> {seconds, duration}} in
		// the shared store. Any paired client's write is visible to all.
		if path := q.Get("mediaId"); path != "" {
			secs, _ := strconv.ParseFloat(q.Get("seconds"), 64)
			dur, _ := strconv.ParseFloat(q.Get("duration"), 64)
			f.progress[path] = [2]float64{secs, dur}
		}
		writeJSON(w, basicOK)

	case "/progress":
		if q.Get("recent") != "" {
			// Continue-watching list, newest first (wire shape of the real
			// store's GetRecentlyWatched; ordering is not asserted here).
			recent := make([]keystone.ProgressDoc, 0, len(f.progress))
			for p, pd := range f.progress {
				recent = append(recent, keystone.ProgressDoc{
					Path: p, Progress: pd[0], Duration: pd[1], LastWatched: 1,
				})
			}
			writeJSON(w, map[string]interface{}{"success": true, "recent": recent})
			return
		}
		p := q.Get("mediaId")
		pd, ok := f.progress[p]
		if !ok {
			writeJSON(w, map[string]interface{}{"success": true, "progress": 0.0, "duration": 0.0})
			return
		}
		writeJSON(w, map[string]interface{}{"success": true, "progress": pd[0], "duration": pd[1]})

	default:
		// /play, /pause, /stop, /tracks, /rescan, /unpair, /edit-folders,
		// /directories, /directories/add|remove, ...
		writeJSON(w, basicOK)
	}
}

// statusLocked builds the /status snapshot from the current model (caller holds
// the lock). Static playback fields (title/duration/currentTime/volume/subs)
// let the parse + skip tests assert concrete values; volume is 0 to prove a
// muted level is still reported and parsed. When seekTracks is set the modeled
// currentTime starts at 42 and follows /seek.
func (f *fakeKeystone) statusLocked() StatusResponse {
	vol, dur, cur := 0.0, 90.0, 42.0
	if f.seekTracks {
		cur = f.pos
	}
	title, subs := "test-clip", true
	resp := StatusResponse{
		Success:         true,
		KeystoneID:      f.serverID,
		KeystoneVersion: 2,
		IsPlaying:       f.playing,
		MediaID:         f.current,
		MediaTitle:      &title,
		Duration:        &dur,
		CurrentTime:     &cur,
		Volume:          &vol,
		Subtitles:       &subs,
		SubtitleStyle:   SubtitleStyle{Size: "small", Position: "bottom", Color: "1"},
		FinishedWindow:  keystone.FinishedWindowSeconds,
		// The rig models the standalone server: no desktop UI attached -
		// the phone-only premise of the PWA flow these tests drive.
		DesktopConnected: false,
	}
	if succ, ok := f.successorLocked(f.current); ok {
		resp.NextEpisode = &keystone.NextEpisode{Path: succ, Title: "Next " + succ, Art: "QUJD"}
		if !f.vetoed {
			resp.NextEpisodeIn = f.countdown
		}
	}
	resp.RemoteAccessState = f.remoteAccessState
	resp.PublicURL = f.publicURL
	resp.RemoteAccessReason = f.remoteAccessReason
	return resp
}

func (f *fakeKeystone) audit() (requests int, violations []string, paired string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests, append([]string(nil), f.violations...), f.pairedID
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// makeEpisodes builds n non-zero-padded episode paths (E1..En), so lexical and
// numeric ordering diverge (E1, E10, E11, E2, ... lexically).
func makeEpisodes(n int) []string {
	eps := make([]string, n)
	for i := 0; i < n; i++ {
		eps[i] = fmt.Sprintf("/lib/Show/Show.S01E%d.mkv", i+1)
	}
	return eps
}

func testCtx(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 5*time.Second)
}

// ---------------------------------------------------------------------------
// Pairing + identity
// ---------------------------------------------------------------------------

func TestPairSetsKeystoneID(t *testing.T) {
	srv, fake := newFake(nil, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL) // no KeystoneID injected
	if c.KeystoneID != "" {
		t.Fatalf("KeystoneID should start empty, got %q", c.KeystoneID)
	}
	resp, err := c.Pair(ctx, "appsim test")
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if !resp.Success {
		t.Fatalf("Pair response not success: %+v", resp)
	}
	if c.KeystoneID == "" {
		t.Fatal("Pair must set the client KeystoneID")
	}
	// The response carries the SERVER's id; the client keeps its own.
	if resp.KeystoneID == c.KeystoneID {
		t.Errorf("client adopted the server id %q as its own identity", resp.KeystoneID)
	}
	_, _, paired := fake.audit()
	if paired != c.KeystoneID {
		t.Errorf("server saw /pair keystoneId %q, want the client id %q", paired, c.KeystoneID)
	}
}

// TestEveryRequestCarriesKeystone drives the client through every endpoint and
// asserts the fake server never saw a request missing keystoneId /
// keystoneVersion=2. A trailing raw request proves the audit is not vacuous.
func TestEveryRequestCarriesKeystone(t *testing.T) {
	srv, fake := newFake(makeEpisodes(2), 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL)
	c.KeystoneID = "dev-appsim" // inject a known id (bypass pairing)

	// One call per endpoint (ignore results; we only audit the wire).
	calls := []func() error{
		func() error { _, e := c.Pair(ctx, "n"); return e },
		func() error { _, e := c.Status(ctx); return e },
		func() error { _, e := c.Library(ctx, true); return e },
		func() error { _, e := c.Devices(ctx); return e },
		func() error { _, e := c.JoinSession(ctx, "Living Room TV"); return e },
		func() error { _, e := c.LoadMedia(ctx, "/x.mkv", 30, "/x.srt"); return e },
		func() error { _, e := c.Play(ctx); return e },
		func() error { _, e := c.Pause(ctx); return e },
		func() error { _, e := c.Seek(ctx, 10); return e },
		func() error { _, e := c.Volume(ctx, 50); return e },
		func() error { _, e := c.Stop(ctx); return e },
		func() error { _, e := c.Tracks(ctx, true); return e },
		func() error { _, e := c.TrackList(ctx); return e },
		func() error { _, e := c.SelectSubtitle(ctx, "sub-fre"); return e },
		func() error { _, e := c.SelectAudio(ctx, "aud-fre"); return e },
		func() error { _, e := c.Progress(ctx, "/x.mkv"); return e },
		func() error { _, e := c.RecentProgress(ctx); return e },
		func() error { _, e := c.SetProgress(ctx, "/x.mkv", 5); return e },
		func() error { _, e := c.Directories(ctx); return e },
		func() error { _, e := c.AddDirectory(ctx, "/d", 900); return e },
		func() error { _, e := c.SetMinDuration(ctx, "/d", 600); return e },
		func() error { _, e := c.RemoveDirectory(ctx, "/d"); return e },
		func() error { _, e := c.Rescan(ctx); return e },
		func() error { _, e := c.PlayNext(ctx); return e },
		func() error { _, e := c.CancelNextEpisode(ctx); return e },
		func() error { _, e := c.EditFolders(ctx); return e },
		func() error { _, e := c.Unpair(ctx); return e },
		func() error { _, e := c.SkipBack30(ctx); return e }, // Status + Seek
		func() error { _, e := c.SkipFwd30(ctx); return e },  // Status + Seek
	}
	for i, call := range calls {
		if err := call(); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	reqs, violations, _ := fake.audit()
	if reqs == 0 {
		t.Fatal("no requests reached the server")
	}
	if len(violations) != 0 {
		t.Fatalf("requests missing keystoneId/keystoneVersion=2: %v", violations)
	}

	// Negative control: a raw request without the params must be flagged.
	resp, err := http.Get(srv.URL + "/status")
	if err != nil {
		t.Fatalf("raw GET: %v", err)
	}
	resp.Body.Close()
	if _, violations, _ = fake.audit(); len(violations) != 1 {
		t.Fatalf("audit did not flag the raw request: %v", violations)
	}
}

func TestVolumeAndSeekWireShape(t *testing.T) {
	srv, fake := newFake(nil, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL)
	c.KeystoneID = "dev"

	if _, err := c.Volume(ctx, 50); err != nil {
		t.Fatalf("Volume: %v", err)
	}
	if _, err := c.Volume(ctx, 33); err != nil {
		t.Fatalf("Volume: %v", err)
	}
	fake.mu.Lock()
	lastVol := fake.lastVolumeLevel
	fake.mu.Unlock()
	if lastVol != "0.33" { // 33/100, not an integer percentage
		t.Errorf("volume level on the wire = %q, want 0.33", lastVol)
	}

	// SkipBack30: currentTime is 42 → absolute seek to 12.
	if _, err := c.SkipBack30(ctx); err != nil {
		t.Fatalf("SkipBack30: %v", err)
	}
	fake.mu.Lock()
	back := fake.lastSeekSeconds
	fake.mu.Unlock()
	if back != "12" {
		t.Errorf("SkipBack30 seek seconds = %q, want 12 (42-30)", back)
	}
	// SkipFwd30: 42+30 = 72, below the 90 duration → 72.
	if _, err := c.SkipFwd30(ctx); err != nil {
		t.Fatalf("SkipFwd30: %v", err)
	}
	fake.mu.Lock()
	fwd := fake.lastSeekSeconds
	fake.mu.Unlock()
	if fwd != "72" {
		t.Errorf("SkipFwd30 seek seconds = %q, want 72 (42+30)", fwd)
	}
}

// TestTrackSelectionWireShape drives the issue-2 track endpoints: the
// select calls must carry the identifier param on the right paths, and
// TrackList must parse the subtitle/audio arrays with their
// selection/switchability flags.
func TestTrackSelectionWireShape(t *testing.T) {
	srv, fake := newFake(nil, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL)
	c.KeystoneID = "dev"

	if _, err := c.SelectSubtitle(ctx, "sub-fre"); err != nil {
		t.Fatalf("SelectSubtitle: %v", err)
	}
	if _, err := c.SelectAudio(ctx, "aud-fre"); err != nil {
		t.Fatalf("SelectAudio: %v", err)
	}
	fake.mu.Lock()
	sub, aud := fake.lastSelectSubtitle, fake.lastSelectAudio
	fake.mu.Unlock()
	if sub != "sub-fre" {
		t.Errorf("SelectSubtitle identifier = %q, want sub-fre", sub)
	}
	if aud != "aud-fre" {
		t.Errorf("SelectAudio identifier = %q, want aud-fre", aud)
	}

	tl, err := c.TrackList(ctx)
	if err != nil {
		t.Fatalf("TrackList: %v", err)
	}
	if !tl.Success {
		t.Fatalf("TrackList success = false")
	}
	if len(tl.Subtitle) != 2 || len(tl.Audio) != 2 {
		t.Fatalf("TrackList counts = %d subtitle / %d audio, want 2/2", len(tl.Subtitle), len(tl.Audio))
	}
	if tl.Subtitle[0].Identifier != "sub-eng" || !tl.Subtitle[0].Selected || tl.Subtitle[0].Title != "English" {
		t.Errorf("TrackList subtitle[0] = %+v", tl.Subtitle[0])
	}
	if tl.Subtitle[1].Identifier != "sub-fre" || tl.Subtitle[1].Selected {
		t.Errorf("TrackList subtitle[1] = %+v", tl.Subtitle[1])
	}
	if tl.Audio[1].Supported {
		t.Errorf("TrackList audio[1].Supported = true, want false (direct-source switch)")
	}
}

// TestSkip30MovesPositionAndClamps drives SkipBack30/SkipFwd30 against a fake
// whose /seek moves the modeled currentTime (a receiver acknowledging each
// seek). Asserts the position moves by exactly ±30 per tap and clamps at both
// boundaries (0 and the 90s duration) - the close-out contract for the ±30
// buttons, which compute an absolute target from /status and re-read it on
// every tap.
func TestSkip30MovesPositionAndClamps(t *testing.T) {
	srv, fake := newFake(nil, 0, false)
	defer srv.Close()
	fake.mu.Lock()
	fake.seekTracks = true
	fake.pos = 42 // mirror the wire-shape test's starting position
	fake.mu.Unlock()

	ctx, cancel := testCtx(t)
	defer cancel()
	c := NewClient(srv.URL)
	c.KeystoneID = "dev"

	pos := func() int {
		st, err := c.Status(ctx)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		return int(*st.CurrentTime)
	}

	// back30: 42 → 12.
	if _, err := c.SkipBack30(ctx); err != nil {
		t.Fatalf("SkipBack30: %v", err)
	}
	if got := pos(); got != 12 {
		t.Errorf("position after back30 = %d, want 12 (42-30)", got)
	}

	// back30 again: 12 → 0, clamped at the start; a third tap stays pinned.
	if _, err := c.SkipBack30(ctx); err != nil {
		t.Fatalf("SkipBack30: %v", err)
	}
	if got := pos(); got != 0 {
		t.Errorf("position after second back30 = %d, want 0 (clamped)", got)
	}
	if _, err := c.SkipBack30(ctx); err != nil {
		t.Fatalf("SkipBack30: %v", err)
	}
	if got := pos(); got != 0 {
		t.Errorf("position after third back30 = %d, want 0 (clamped)", got)
	}

	// fwd30 from 0: → 30, → 60.
	if _, err := c.SkipFwd30(ctx); err != nil {
		t.Fatalf("SkipFwd30: %v", err)
	}
	if got := pos(); got != 30 {
		t.Errorf("position after fwd30 = %d, want 30", got)
	}
	if _, err := c.SkipFwd30(ctx); err != nil {
		t.Fatalf("SkipFwd30: %v", err)
	}
	if got := pos(); got != 60 {
		t.Errorf("position after second fwd30 = %d, want 60", got)
	}

	// fwd30 again: 60 → 90, clamped at the duration; one more stays pinned.
	if _, err := c.SkipFwd30(ctx); err != nil {
		t.Fatalf("SkipFwd30: %v", err)
	}
	if got := pos(); got != 90 {
		t.Errorf("position after third fwd30 = %d, want 90 (clamped)", got)
	}
	if _, err := c.SkipFwd30(ctx); err != nil {
		t.Fatalf("SkipFwd30: %v", err)
	}
	if got := pos(); got != 90 {
		t.Errorf("position after fourth fwd30 = %d, want 90 (clamped)", got)
	}
}

// ---------------------------------------------------------------------------
// /status parsing (incl. next-episode contract)
// ---------------------------------------------------------------------------

// TestSubtitleStyleWireShape covers the client half of the shared subtitle
// style (issue #30): SetSubtitleStyle sends the axes to /subtitle-style, and
// /status parses the subtitleStyle snapshot the server publishes.
func TestSubtitleStyleWireShape(t *testing.T) {
	srv, fake := newFake(nil, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL)
	c.KeystoneID = "dev"

	if _, err := c.SetSubtitleStyle(ctx, "large", "5", "top"); err != nil {
		t.Fatalf("SetSubtitleStyle: %v", err)
	}
	fake.mu.Lock()
	sz, co, po := fake.lastStyleSize, fake.lastStyleColor, fake.lastStylePosition
	fake.mu.Unlock()
	if sz != "large" || co != "5" || po != "top" {
		t.Fatalf("SetSubtitleStyle wire = %q/%q/%q, want large/5/top", sz, co, po)
	}
	// A subset write sends only the given axis.
	if _, err := c.SetSubtitleStyle(ctx, "", "3", ""); err != nil {
		t.Fatalf("SetSubtitleStyle subset: %v", err)
	}
	fake.mu.Lock()
	sz, co, po = fake.lastStyleSize, fake.lastStyleColor, fake.lastStylePosition
	fake.mu.Unlock()
	if sz != "" || co != "3" || po != "" {
		t.Fatalf("subset wire = %q/%q/%q, want /3/", sz, co, po)
	}
	// /status carries the style snapshot (defaults here).
	st, err := c.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.SubtitleStyle.Size != "small" || st.SubtitleStyle.Position != "bottom" || st.SubtitleStyle.Color != "1" {
		t.Fatalf("status subtitleStyle = %+v", st.SubtitleStyle)
	}
}

func TestStatusParsesNextEpisode(t *testing.T) {
	eps := makeEpisodes(2) // E1, E2
	srv, _ := newFake(eps, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL)
	c.KeystoneID = "dev"
	if _, err := c.LoadMedia(ctx, eps[0], 0, ""); err != nil {
		t.Fatalf("LoadMedia: %v", err)
	}

	st, err := c.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.MediaID != eps[0] {
		t.Errorf("mediaId = %q, want %q", st.MediaID, eps[0])
	}
	if st.NextEpisode == nil {
		t.Fatal("nextEpisode must be present when a successor is armed")
	}
	if st.NextEpisode.Path != eps[1] {
		t.Errorf("nextEpisode.path = %q, want %q", st.NextEpisode.Path, eps[1])
	}
	if st.NextEpisode.Art != "QUJD" || st.NextEpisode.Title == "" {
		t.Errorf("nextEpisode fields wrong: %+v", st.NextEpisode)
	}
	// Volume 0 must round-trip as present-and-zero, not absent.
	if st.Volume == nil {
		t.Fatal("volume must be reported even at 0")
	}
	if *st.Volume != 0 {
		t.Errorf("volume = %v, want 0", *st.Volume)
	}
	if st.Duration == nil || *st.Duration != 90 || st.CurrentTime == nil || *st.CurrentTime != 42 {
		t.Errorf("playback snapshot wrong: dur=%v cur=%v", st.Duration, st.CurrentTime)
	}
	// finishedWindow is the single server-owned finished threshold the app
	// mirrors in its resume/Continue-watching logic (issue #12 close-out).
	if st.FinishedWindow != keystone.FinishedWindowSeconds {
		t.Errorf("finishedWindow = %d, want %d", st.FinishedWindow, keystone.FinishedWindowSeconds)
	}
	// The standalone server has no desktop UI attached - the phone-only
	// premise of issue #20: the whole flow (pair → library → cast →
	// transport) must work with desktopConnected false, and the client
	// must keep the /edit-folders affordance marked unavailable.
	if st.DesktopConnected {
		t.Error("desktopConnected = true, want false (standalone server)")
	}
}

// ---------------------------------------------------------------------------
// Cross-device progress (issue #12): the watched-position store lives on the
// server and is shared by every paired client - a position saved by one
// device reads back on another, and lands in the other's Continue-watching
// list. Both clients must carry their keystone identity on every request
// (audited by the fake).
// ---------------------------------------------------------------------------

func TestProgressCrossDeviceRead(t *testing.T) {
	srv, fake := newFake(nil, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	// Device A and device B: two paired clients of the same server.
	a := NewClient(srv.URL)
	a.KeystoneID = "phone-A"
	b := NewClient(srv.URL)
	b.KeystoneID = "phone-B"

	const path = "/movies/The Matrix.mkv"
	if _, err := a.SetProgress(ctx, path, 42); err != nil {
		t.Fatalf("device A SetProgress: %v", err)
	}

	// Device B reads the same shared position back.
	got, err := b.Progress(ctx, path)
	if err != nil {
		t.Fatalf("device B Progress: %v", err)
	}
	if !got.Success || got.Progress != 42 {
		t.Fatalf("device B read-back = %+v, want success + progress 42", got)
	}
	recent, err := b.RecentProgress(ctx)
	if err != nil || !recent.Success || len(recent.Recent) != 1 || recent.Recent[0].Path != path {
		t.Fatalf("device B recent = %+v (err %v), want exactly the path", recent, err)
	}

	// And a second write from device B is read back on device A - the store
	// is a single shared upsert, not per-device state.
	if _, err := b.SetProgress(ctx, path, 300); err != nil {
		t.Fatalf("device B SetProgress: %v", err)
	}
	got, err = a.Progress(ctx, path)
	if err != nil || !got.Success || got.Progress != 300 {
		t.Fatalf("device A read-back after B's write = %+v (err %v), want 300", got, err)
	}

	if _, violations, _ := fake.audit(); len(violations) != 0 {
		t.Fatalf("keystone-id violations: %v", violations)
	}
}

// TestStatusParsesRemoteAccess covers the issue-48 /status surface: the app
// simulator parses remoteAccessState / publicUrl / remoteAccessReason from a
// polled /status (the PWA Settings row reads exactly these fields).
func TestStatusParsesRemoteAccess(t *testing.T) {
	eps := makeEpisodes(1)
	srv, f := newFake(eps, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL)
	c.KeystoneID = "dev"

	// UPnP off: fields absent.
	st, err := c.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.RemoteAccessState != "" || st.PublicURL != "" {
		t.Errorf("off state leaked fields: %+v", st)
	}

	// Mapped: state + public URL.
	f.mu.Lock()
	f.remoteAccessState = "mapped"
	f.publicURL = "http://8.8.8.8:5557"
	f.mu.Unlock()
	st, err = c.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.RemoteAccessState != "mapped" || st.PublicURL != "http://8.8.8.8:5557" {
		t.Errorf("mapped surface = %+v", st)
	}

	// Failure: state + reason, no URL.
	f.mu.Lock()
	f.remoteAccessState = "no-igd"
	f.publicURL = ""
	f.remoteAccessReason = "no UPnP-capable router found"
	f.mu.Unlock()
	st, err = c.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.RemoteAccessState != "no-igd" || st.RemoteAccessReason != "no UPnP-capable router found" || st.PublicURL != "" {
		t.Errorf("no-igd surface = %+v", st)
	}
}

// ---------------------------------------------------------------------------
// App state machine + scenario helpers
// ---------------------------------------------------------------------------

func newAppFor(t *testing.T, srv *httptest.Server) *App {
	t.Helper()
	c := NewClient(srv.URL)
	c.KeystoneID = "dev"
	a := NewApp(c)
	a.PollInterval = time.Millisecond // fast polling for tests
	return a
}

func TestCastAndWaitReachesPlaying(t *testing.T) {
	eps := makeEpisodes(2)
	srv, _ := newFake(eps, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	a := newAppFor(t, srv)
	if err := a.CastAndWait(ctx, eps[0]); err != nil {
		t.Fatalf("CastAndWait: %v", err)
	}
	if a.State() != StatePlaying {
		t.Errorf("state = %q, want playing", a.State())
	}
	if a.MediaID() != eps[0] {
		t.Errorf("mediaId = %q, want %q", a.MediaID(), eps[0])
	}
	if a.Volume() != 0 {
		t.Errorf("volume = %d, want 0", a.Volume())
	}
	if !a.SubtitlesActive() {
		t.Error("subtitles should be active per the snapshot")
	}
}

// TestAutoAdvanceNumericOrder is the core assertion: the App drives the whole
// series E1→E2→…→E10→E11 in NUMERIC order (never the lexical E1→E10).
func TestAutoAdvanceNumericOrder(t *testing.T) {
	eps := makeEpisodes(11) // E1..E11
	srv, _ := newFake(eps, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	a := newAppFor(t, srv)
	if err := a.LoadMedia(ctx, eps[0], 0); err != nil {
		t.Fatalf("LoadMedia: %v", err)
	}
	played, err := a.AutoAdvanceSeries(ctx)
	if err != nil {
		t.Fatalf("AutoAdvanceSeries: %v", err)
	}
	if len(played) != len(eps) {
		t.Fatalf("played %d episodes, want %d: %v", len(played), len(eps), played)
	}
	for i, p := range played {
		if p != eps[i] {
			t.Errorf("played[%d] = %q, want %q", i, p, eps[i])
		}
		_, ep, ok := parseSeasonEp(p)
		if !ok || ep != i+1 {
			t.Errorf("played[%d] episode number = %d (ok=%v), want %d", i, ep, ok, i+1)
		}
	}
	// Explicitly confirm the E1→E2 hop is not the lexical E1→E10.
	if played[1] != eps[1] {
		t.Errorf("second episode = %q, want %q (numeric next, not a lexical jump)", played[1], eps[1])
	}
}

// TestAutoAdvanceRejectsLexicalJump proves the numeric assertion catches a
// server that hands back the lexical-next episode (E1→E10).
func TestAutoAdvanceRejectsLexicalJump(t *testing.T) {
	eps := makeEpisodes(11)
	srv, _ := newFake(eps, 0, true) // lexical (buggy) successor mode
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	a := newAppFor(t, srv)
	if err := a.LoadMedia(ctx, eps[0], 0); err != nil {
		t.Fatalf("LoadMedia: %v", err)
	}
	played, err := a.AutoAdvanceSeries(ctx)
	if err == nil {
		t.Fatalf("expected an out-of-order error, drove: %v", played)
	}
	if len(played) != 1 || played[0] != eps[0] {
		t.Errorf("no advance should have happened, got %v", played)
	}
	// Sanity: the lexical successor of E1 really is E10 here.
	f := struct{ episodes []string }{eps}
	sorted := append([]string(nil), f.episodes...)
	sort.Strings(sorted)
	if sorted[1] != eps[9] { // E10 is eps[9]
		t.Fatalf("test setup wrong: lexical-next of E1 = %q, want E10", sorted[1])
	}
}

// TestVetoStopsAdvance proves a veto halts the server-driven auto-advance while
// leaving the next episode available.
func TestVetoStopsAdvance(t *testing.T) {
	eps := makeEpisodes(3)
	srv, _ := newFake(eps, 2, false) // auto-advance after 2 status polls
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	a := newAppFor(t, srv)

	// Part A - without a veto the series auto-advances off E1.
	if err := a.LoadMedia(ctx, eps[0], 0); err != nil {
		t.Fatalf("LoadMedia: %v", err)
	}
	if _, err := a.poll(ctx, func(s StatusResponse) bool { return s.MediaID != eps[0] }); err != nil {
		t.Fatalf("expected an auto-advance off E1: %v", err)
	}
	if a.MediaID() != eps[1] {
		t.Errorf("auto-advanced to %q, want %q", a.MediaID(), eps[1])
	}

	// Part B - with a veto the series stays put.
	if err := a.LoadMedia(ctx, eps[0], 0); err != nil { // reset to E1
		t.Fatalf("LoadMedia reset: %v", err)
	}
	if err := a.VetoNext(ctx); err != nil {
		t.Fatalf("VetoNext: %v", err)
	}
	for i := 0; i < 6; i++ { // more polls than the auto-advance threshold
		if _, err := a.Refresh(ctx); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
	}
	if a.MediaID() != eps[0] {
		t.Errorf("after veto mediaId = %q, want %q (advance must be stopped)", a.MediaID(), eps[0])
	}
	// The next episode stays available for a manual confirm, with no countdown.
	if a.NextEpisode() == nil || a.NextEpisode().Path != eps[1] {
		t.Errorf("veto must keep nextEpisode populated, got %+v", a.NextEpisode())
	}
	if a.NextEpisodeIn() != 0 {
		t.Errorf("nextEpisodeIn after veto = %d, want 0", a.NextEpisodeIn())
	}
}

func TestWaitForNextEpisodePrompt(t *testing.T) {
	eps := makeEpisodes(2)
	srv, _ := newFake(eps, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	a := newAppFor(t, srv)
	if err := a.LoadMedia(ctx, eps[0], 0); err != nil {
		t.Fatalf("LoadMedia: %v", err)
	}
	ne, err := a.WaitForNextEpisodePrompt(ctx)
	if err != nil {
		t.Fatalf("WaitForNextEpisodePrompt: %v", err)
	}
	if ne.Path != eps[1] {
		t.Errorf("prompt path = %q, want %q", ne.Path, eps[1])
	}
}

func TestLibraryAndDevicesParse(t *testing.T) {
	srv, _ := newFake(nil, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL)
	c.KeystoneID = "dev"

	lib, err := c.Library(ctx, true)
	if err != nil {
		t.Fatalf("Library: %v", err)
	}
	if !lib.Success || lib.Resync == nil || !*lib.Resync {
		t.Fatalf("library resync flag wrong: %+v", lib)
	}
	if len(lib.Changes) != 1 || lib.Changes[0].Title != "The Matrix" || lib.Changes[0].ShortPath == "" {
		t.Fatalf("library changes wrong: %+v", lib.Changes)
	}

	devs, err := c.Devices(ctx)
	if err != nil {
		t.Fatalf("Devices: %v", err)
	}
	if !devs.Success || len(devs.Devices) != 1 || devs.Devices[0].Name != "Living Room TV" {
		t.Fatalf("devices wrong: %+v", devs)
	}
}

// ---------------------------------------------------------------------------
// Issue #41 audit: access-mode matrix over the REAL server
//
// Boots the real wrapped MainHandler (keystone API + UI mounts + the tier
// gate) over keystonetest stubs and drives the transport loop with the real
// App/Client in each mode of the security model: localhost-only,
// published-LAN, and key-authorized remote - plus the current ungated
// behavior as the baseline. The server's remote classification uses the
// audit override classifier (server.App.TestRemoteOverride), which keys on
// the X-Upcast-Audit-Remote marker header (Client.AuditRemote, cmd/appsim
// --as-remote): production never installs that classifier, so no
// header-spoof path exists in the shipped binary. T1 must pass in every
// mode (the phone remote + lock-screen controls ride on it); T2 must be
// refused for plain remote callers and activate when #32 flips the gate on.
// ---------------------------------------------------------------------------

// auditOverride classifies a request as remote iff it carries the audit
// marker header; otherwise it falls back to the real RemoteAddr (loopback
// for the harness's local dial).
func auditOverride(r *http.Request) (netip.Addr, bool) {
	if r.Header.Get("X-Upcast-Audit-Remote") == "1" {
		return netip.MustParseAddr("192.168.1.41"), true
	}
	return netip.Addr{}, false // fall back to the real RemoteAddr
}

// realEnv is one booted real server (gate + keystone + UI) with two
// clients: loop (real loopback dial) and remote (audit-marker → classified
// as LAN by the harness override).
type realEnv struct {
	t      *testing.T
	fix    *keystonetest.Fixture
	loop   *App
	remote *App
	url    string
}

func newRealEnv(t *testing.T, app *server.App) *realEnv {
	t.Helper()
	fix := keystonetest.NewServer(t)
	app.TestRemoteOverride = auditOverride
	srv := httptest.NewServer(app.GatedMainHandler(fix.Server.RegisterRoutes))
	t.Cleanup(srv.Close)
	mk := func(remote bool) *App {
		c := NewClient(srv.URL)
		c.KeystoneID = "audit-appsim"
		if remote {
			c.KeystoneID = "audit-appsim-remote"
		}
		c.AuditRemote = remote
		a := NewApp(c)
		a.PollInterval = time.Millisecond
		return a
	}
	return &realEnv{t: t, fix: fix, loop: mk(false), remote: mk(true), url: srv.URL}
}

// driveTransport runs the client-side transport loop the PWA uses - join →
// load → play → pause → seek → volume → tracks → next → cancel-next →
// set-progress → skip±30 → stop - and asserts the server-side effects
// (recorded dispatches + /status-derived state), exactly the loop the phone
// remote and the lock-screen Media Session controls run.
func driveTransport(t *testing.T, a *App, fix *keystonetest.Fixture) {
	t.Helper()
	ctx, cancel := testCtx(t)
	defer cancel()

	if err := a.JoinSession(ctx, "Living Room TV"); err != nil {
		t.Fatalf("JoinSession: %v", err)
	}
	if err := a.CastAndWait(ctx, "/media/shows/E02.mkv"); err != nil {
		t.Fatalf("CastAndWait: %v", err)
	}
	if a.State() != StatePlaying {
		t.Errorf("state = %q, want playing", a.State())
	}
	if _, err := a.Client.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if _, err := a.WaitForState(ctx, StatePaused); err != nil {
		t.Fatalf("WaitForState(paused): %v", err)
	}
	if _, err := a.Client.Seek(ctx, 42); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	if _, err := a.Client.Volume(ctx, 33); err != nil {
		t.Fatalf("Volume: %v", err)
	}
	if _, err := a.Client.Tracks(ctx, true); err != nil {
		t.Fatalf("Tracks: %v", err)
	}
	// Server-authoritative state surfaced on /status after each command.
	st, err := a.Refresh(ctx)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if st.CurrentTime == nil || int(*st.CurrentTime) != 42 {
		t.Errorf("position = %v, want 42 (server-authoritative seek)", st.CurrentTime)
	}
	if st.Volume == nil || int(*st.Volume*100+0.5) != 33 {
		t.Errorf("volume = %v, want 33", st.Volume)
	}
	if st.Subtitles == nil || !*st.Subtitles {
		t.Errorf("subtitles = %v, want on", st.Subtitles)
	}

	// Next-episode contract: arm E03, confirm it (play-next loads it), then
	// veto the next arm.
	fix.Session.SetNextEpisode(&keystone.NextEpisode{Path: "/media/shows/E03.mkv", Title: "E03"}, 30)
	if err := a.ConfirmNext(ctx); err != nil {
		t.Fatalf("ConfirmNext: %v", err)
	}
	st, _ = a.Refresh(ctx)
	if st.MediaID != "/media/shows/E03.mkv" {
		t.Errorf("mediaId after play-next = %q, want /media/shows/E03.mkv", st.MediaID)
	}
	fix.Session.SetNextEpisode(&keystone.NextEpisode{Path: "/media/shows/E04.mkv", Title: "E04"}, 30)
	if err := a.VetoNext(ctx); err != nil {
		t.Fatalf("VetoNext: %v", err)
	}
	if fix.Session.CancelNextCalls != 1 {
		t.Errorf("cancel-next-episode dispatched %d, want 1", fix.Session.CancelNextCalls)
	}

	if _, err := a.Client.SetProgress(ctx, "/media/shows/E03.mkv", 12); err != nil {
		t.Fatalf("SetProgress: %v", err)
	}
	if _, err := a.Client.SkipBack30(ctx); err != nil {
		t.Fatalf("SkipBack30: %v", err)
	}
	if _, err := a.Client.SkipFwd30(ctx); err != nil {
		t.Fatalf("SkipFwd30: %v", err)
	}
	if _, err := a.Client.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if fix.Session.StopCalls != 1 {
		t.Errorf("stop dispatched %d, want 1", fix.Session.StopCalls)
	}
}

// TestAccessModeMatrix is the appsim regression across the security model.
func TestAccessModeMatrix(t *testing.T) {
	t.Run("localhost-only: loopback full access, remote cut off (T1+T2)", func(t *testing.T) {
		e := newRealEnv(t, &server.App{EnforceAccess: true})
		ctx, cancel := testCtx(t)
		defer cancel()

		// The loopback client is the desktop itself: full transport + T2.
		driveTransport(t, e.loop, e.fix)
		if _, err := e.loop.Client.AddDirectory(ctx, "/media/shows", 0); err != nil {
			t.Fatalf("loopback AddDirectory: %v", err)
		}

		// A remote caller is refused on T1 and T2 - but NOT on media (the
		// bare-basename probe below is gated to MEDIA and must reach the
		// handler, which 404s on the unset ResolveFile - never 403).
		if _, err := e.remote.Client.Play(ctx); err == nil || !strings.Contains(err.Error(), "403") {
			t.Errorf("remote Play = %v, want a 403 (localhost-only)", err)
		}
		if _, err := e.remote.Client.AddDirectory(ctx, "/media/hax", 0); err == nil || !strings.Contains(err.Error(), "403") {
			t.Errorf("remote AddDirectory = %v, want a 403 (T2 loopback/elevated-only)", err)
		}
		if len(e.fix.Library.AddCalls) != 1 {
			t.Errorf("library AddCalls = %d, want 1 (only the loopback add reached the library)", len(e.fix.Library.AddCalls))
		}
		if len(e.fix.Session.LoadCalls) != 1 {
			t.Errorf("session load-media dispatches = %d, want 1 (only the loopback drive)", len(e.fix.Session.LoadCalls))
		}
		resp, err := http.Get(e.url + "/clip.mp4")
		if err != nil {
			t.Fatalf("GET /clip.mp4: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusForbidden {
			t.Error("remote bare-basename media was gated 403 - MEDIA must always be reachable")
		}
	})

	t.Run("published-LAN: remote T1 passes (phone remote + lock-screen), T2 still refused", func(t *testing.T) {
		e := newRealEnv(t, &server.App{EnforceAccess: true, PublishLAN: true})
		ctx, cancel := testCtx(t)
		defer cancel()

		driveTransport(t, e.remote, e.fix)
		if _, err := e.remote.Client.AddDirectory(ctx, "/media/hax", 0); err == nil || !strings.Contains(err.Error(), "403") {
			t.Errorf("remote AddDirectory when published = %v, want a 403 (T2 never plain-LAN)", err)
		}
		if len(e.fix.Library.AddCalls) != 0 {
			t.Errorf("library AddCalls = %d, want 0 (refused remote T2 must not reach the library)", len(e.fix.Library.AddCalls))
		}
	})

	t.Run("key-authorized remote: T1 passes, T2 passes via the elevated hook (#39 seam)", func(t *testing.T) {
		e := newRealEnv(t, &server.App{
			EnforceAccess: true,
			PublishLAN:    true,
			AuthorizeElevated: func(r *http.Request) bool {
				// Stand-in for #39: a key-bearing request is elevated.
				return r.Header.Get("X-Upcast-Audit-Remote") == "1"
			},
		})
		ctx, cancel := testCtx(t)
		defer cancel()

		driveTransport(t, e.remote, e.fix)
		if _, err := e.remote.Client.AddDirectory(ctx, "/media/shows", 0); err != nil {
			t.Fatalf("key-authorized remote AddDirectory: %v", err)
		}
		if len(e.fix.Library.AddCalls) != 1 {
			t.Errorf("library AddCalls = %d, want 1 (elevated remote T2)", len(e.fix.Library.AddCalls))
		}
	})

	t.Run("ungated baseline: remote T1+T2 pass - documents the pre-#32 behavior", func(t *testing.T) {
		e := newRealEnv(t, &server.App{}) // shipped default until #32
		ctx, cancel := testCtx(t)
		defer cancel()

		driveTransport(t, e.remote, e.fix)
		if _, err := e.remote.Client.AddDirectory(ctx, "/media/shows", 0); err != nil {
			t.Errorf("remote AddDirectory ungated = %v, want success (current behavior; #32 flips this)", err)
		}
		if len(e.fix.Library.AddCalls) != 1 {
			t.Errorf("library AddCalls = %d, want 1 (ungated remote T2)", len(e.fix.Library.AddCalls))
		}
	})

	t.Run("status latency through the gate stays cheap under polling", func(t *testing.T) {
		e := newRealEnv(t, &server.App{EnforceAccess: true, PublishLAN: true})
		ctx, cancel := testCtx(t)
		defer cancel()
		const n = 100
		start := time.Now()
		for i := 0; i < n; i++ {
			if _, err := e.remote.Client.Status(ctx); err != nil {
				t.Fatalf("status %d: %v", i, err)
			}
		}
		avg := time.Since(start) / n
		t.Logf("remote /status through the gate: mean %v (n=%d)", avg, n)
		if avg > 25*time.Millisecond {
			t.Errorf("gated /status mean latency %v, want ≤ 25ms (gate must stay cheap on the polling path)", avg)
		}
	})
}

// TestHideSurfaceParse covers the issue-34 mobile-API surface the appsim
// drives: hide/unhide round-trip the path and /library/hidden parses the
// hide-list payload.
func TestHideSurfaceParse(t *testing.T) {
	srv, f := newFake(nil, 0, false)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL)
	c.KeystoneID = "dev"

	r, err := c.Hide(ctx, "/movies/Matrix.mkv")
	if err != nil || !r.Success {
		t.Fatalf("Hide: %v %v", r, err)
	}
	if f.lastHidePath != "/movies/Matrix.mkv" {
		t.Fatalf("hide path = %q", f.lastHidePath)
	}
	r, err = c.Unhide(ctx, "/movies/Matrix.mkv")
	if err != nil || !r.Success {
		t.Fatalf("Unhide: %v %v", r, err)
	}
	if f.lastHidePath != "/movies/Matrix.mkv" {
		t.Fatalf("unhide path = %q", f.lastHidePath)
	}
	h, err := c.Hidden(ctx)
	if err != nil {
		t.Fatalf("Hidden: %v", err)
	}
	if !h.Success || len(h.Hidden) != 1 || h.Hidden[0].Path != "/movies/Matrix.mkv" || h.Hidden[0].Size != 1234 {
		t.Fatalf("hidden wrong: %+v", h)
	}
}

// ---------------------------------------------------------------------------
// /browse folder-picker suite (refs #36) - boots a REAL keystone server (not
// the fake) so the appsim Client drives the actual endpoint: browse a temp
// tree, drill into a subdir, add it, verify it is watched. The loopback-only
// T2 gate is pinned here too (the detailed gate tests live in
// internal/keystone/keystone_test.go).
// ---------------------------------------------------------------------------

// browseStubSettings/… are minimal keystone interface implementations for the
// real-server boot. Only the methods the browse flow touches do real work.
type browseStubSettings struct{ data map[string]string }

func (s *browseStubSettings) Get(key string) (string, error) { return s.data[key], nil }
func (s *browseStubSettings) Set(key string, value interface{}) error {
	str, _ := value.(string)
	s.data[key] = str
	return nil
}
func (s *browseStubSettings) GetBool(key string) (bool, error) { return s.data[key] == "true", nil }
func (s *browseStubSettings) IsValidKey(key string) bool       { return true }

type browseStubDevices struct{}

func (browseStubDevices) AddDevice(string) error                              { return nil }
func (browseStubDevices) RemoveDevice(string) error                           { return nil }
func (browseStubDevices) GetDevice(string) (*keystone.Device, error)          { return nil, nil }
func (browseStubDevices) GetDeviceChangeCount(string) (int64, error)          { return 0, nil }
func (browseStubDevices) GetDeviceChanges(string) ([]*keystone.Change, error) { return nil, nil }
func (browseStubDevices) ClearChanges([]*keystone.Change) error               { return nil }
func (browseStubDevices) SetDeviceNeedsRefresh(string, bool) error            { return nil }
func (browseStubDevices) SetDeviceTotalChangeCount(string, int64) error       { return nil }
func (browseStubDevices) SubscribeChanges(string) (<-chan struct{}, func()) {
	return make(chan struct{}, 1), func() {}
}

type browseStubProgress struct{}

func (browseStubProgress) GetFileProgress(string) (float64, float64, error) { return 0, 0, nil }
func (browseStubProgress) SetFileProgress(string, float64, float64) error   { return nil }
func (browseStubProgress) GetRecentlyWatched() ([]keystone.ProgressDoc, error) {
	return nil, nil
}

type browseStubReg struct{}

func (browseStubReg) Register([]string) error { return nil }

// browseStubLibrary records adds and serves them back as watched roots.
type browseStubLibrary struct {
	infos []keystone.WatchedDir
}

func (l *browseStubLibrary) IsScanning() bool { return false }
func (l *browseStubLibrary) ScanProgress() keystone.ScanProgress {
	return keystone.ScanProgress{}
}
func (l *browseStubLibrary) LastSyncDate() int64                 { return 0 }
func (l *browseStubLibrary) ScanByPriority()                     {}
func (l *browseStubLibrary) WatcherStats() keystone.WatcherStats { return keystone.WatcherStats{} }
func (l *browseStubLibrary) GetLibraryList() ([]*keystone.LibraryDoc, error) {
	return nil, nil
}
func (l *browseStubLibrary) GetWatchedDirectories() ([]string, error) {
	out := make([]string, len(l.infos))
	for i, in := range l.infos {
		out[i] = in.Path
	}
	return out, nil
}
func (l *browseStubLibrary) GetWatchedDirectoryInfos() ([]keystone.WatchedDir, error) {
	return l.infos, nil
}
func (l *browseStubLibrary) AddDirectory(dir string, minSec int) error {
	l.infos = append(l.infos, keystone.WatchedDir{Path: dir, MinDuration: minSec})
	return nil
}
func (l *browseStubLibrary) SetMinDuration(dir string, minSec int) error {
	for i := range l.infos {
		if l.infos[i].Path == dir {
			l.infos[i].MinDuration = minSec
		}
	}
	return nil
}
func (l *browseStubLibrary) RemoveDirectory(dir string) error {
	out := l.infos[:0]
	for _, in := range l.infos {
		if in.Path != dir {
			out = append(out, in)
		}
	}
	l.infos = out
	return nil
}
func (l *browseStubLibrary) GetFirstUnwatchedEpisode(probe keystone.WatchedProber, normalizedName, season string) (*keystone.LibraryDoc, bool, error) {
	return nil, false, nil
}
func (l *browseStubLibrary) HideByPath(path string) error   { return nil }
func (l *browseStubLibrary) UnhideByPath(path string) error { return nil }
func (l *browseStubLibrary) ListHidden() ([]keystone.HiddenEntry, error) {
	return nil, nil
}
func (l *browseStubLibrary) Readiness(path string) (keystone.InProgressStream, bool) {
	return keystone.InProgressStream{}, false
}

func TestBrowseToAddFolderEndToEnd(t *testing.T) {
	// Real server boot: keystone over httptest (127.0.0.1 → loopback gate OK).
	ks := keystone.New(
		&browseStubSettings{data: map[string]string{}},
		browseStubDevices{},
		&browseStubLibrary{},
		browseStubReg{},
	)
	srv := httptest.NewServer(ks.Handler())
	t.Cleanup(func() { srv.Close(); ks.Close() })

	ctx, cancel := testCtx(t)
	defer cancel()
	c := NewClient(srv.URL)
	c.KeystoneID = "dev-browse"

	// Temp tree: root/sub1/sub2 (+ a media file and a plain file that must
	// not show up in the dirs-only listing).
	root := filepath.Join(t.TempDir(), "root")
	sub1 := filepath.Join(root, "sub1")
	sub2 := filepath.Join(sub1, "sub2")
	for _, p := range []string{root, sub1, sub2} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "movie.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub1, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Browse the root: only the directory entry, with navigation context.
	b, err := c.Browse(ctx, root)
	if err != nil {
		t.Fatalf("Browse(root): %v", err)
	}
	if !b.Success || len(b.Entries) != 1 || b.Entries[0].Name != "sub1"+string(os.PathSeparator) {
		t.Fatalf("Browse(root) = %+v, want only sub1/", b)
	}
	if b.Path != root || b.Parent != filepath.Dir(root) || b.Sep != string(os.PathSeparator) {
		t.Fatalf("Browse(root) context = %+v", b)
	}
	if home, _ := os.UserHomeDir(); b.Home != home {
		t.Fatalf("Browse(root) home = %q, want %q", b.Home, home)
	}

	// Drill in: sub2 is the only entry (notes.txt excluded).
	b, err = c.Browse(ctx, sub1)
	if err != nil {
		t.Fatalf("Browse(sub1): %v", err)
	}
	if !b.Success || len(b.Entries) != 1 || b.Entries[0].Name != "sub2"+string(os.PathSeparator) {
		t.Fatalf("Browse(sub1) = %+v, want only sub2/", b)
	}

	// Select the folder: add it (min 15 min = 900s) and verify it is watched.
	ok, err := c.AddDirectory(ctx, sub1, 900)
	if err != nil || !ok.Success {
		t.Fatalf("AddDirectory(sub1): ok=%+v err=%v", ok, err)
	}
	dirs, err := c.Directories(ctx)
	if err != nil {
		t.Fatalf("Directories: %v", err)
	}
	found := false
	for _, d := range dirs.Directories {
		if d == sub1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("Directories = %v, want %q watched", dirs.Directories, sub1)
	}
}

func TestBrowseRejectsRemoteCaller(t *testing.T) {
	ks := keystone.New(
		&browseStubSettings{data: map[string]string{}},
		browseStubDevices{},
		&browseStubLibrary{},
		browseStubReg{},
	)
	srv := httptest.NewServer(ks.Handler())
	t.Cleanup(func() { srv.Close(); ks.Close() })

	// A LAN caller must be refused outright (T2 tier, refs #36) - the same
	// ServeHTTP gate keystone_test pins, exercised against a real server.
	req := httptest.NewRequest(http.MethodGet, "/browse", nil)
	req.RemoteAddr = "192.168.1.50:41234"
	rec := httptest.NewRecorder()
	srv.Config.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("remote /browse: code=%d, want 403", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// Real-server scenario: per-folder minimum video duration
//
// The scripted fake server above cannot model the duration filter (it has no
// scanner), so this scenario builds the REAL stack - store + scanner +
// library + keystone server - behind an httptest listener with a stub
// duration prober, and drives it with the appsim Client over HTTP. It asserts
// the whole path end-to-end: /directories/add at the default minimum (900s)
// imports only the long fixture; /directories/set-min-duration to 0 re-imports
// the short clip (the library's refilterRoot re-filters both directions); and
// /directories reports the per-folder minDuration both times.
// ---------------------------------------------------------------------------

// scenarioSettings adapts store.Settings to keystone.Settings (the session
// package's ksSettings does the same in production).
type scenarioSettings struct{ s *store.Settings }

func (k *scenarioSettings) Get(key string) (string, error) {
	v, err := k.s.Get(key)
	if err != nil {
		return "", err
	}
	str, _ := v.(string)
	return str, nil
}

func (k *scenarioSettings) Set(key string, value interface{}) error { return k.s.Set(key, value) }

func (k *scenarioSettings) IsValidKey(key string) bool { return k.s.IsValidKey(key) }

func (k *scenarioSettings) GetBool(key string) (bool, error) {
	v, err := k.s.Get(key)
	if err != nil {
		return false, err
	}
	b, ok := v.(bool)
	if !ok {
		return false, nil
	}
	return b, nil
}

// scenarioDevices adapts store.Devices to keystone.DeviceStore (the /library
// full sync needs a paired device + the change journal).
type scenarioDevices struct{ d *store.Devices }

func (k *scenarioDevices) AddDevice(keystoneID string) error { return k.d.AddDevice(keystoneID) }

func (k *scenarioDevices) RemoveDevice(keystoneID string) error { return k.d.RemoveDevice(keystoneID) }

func (k *scenarioDevices) GetDevice(keystoneID string) (*keystone.Device, error) {
	dev, found, err := k.d.GetDevice(keystoneID)
	if err != nil || !found {
		return nil, err
	}
	return &keystone.Device{
		KeystoneID:       dev.KeystoneID,
		TotalChangeCount: dev.TotalChangeCount,
		NeedsRefresh:     dev.NeedsRefresh,
		DateAdded:        dev.DateAdded,
	}, nil
}

func (k *scenarioDevices) GetDeviceChangeCount(keystoneID string) (int64, error) {
	n, err := k.d.GetDeviceChangeCount(keystoneID)
	return int64(n), err
}

func (k *scenarioDevices) GetDeviceChanges(keystoneID string) ([]*keystone.Change, error) {
	changes, err := k.d.GetDeviceChanges(keystoneID)
	if err != nil {
		return nil, err
	}
	out := make([]*keystone.Change, 0, len(changes))
	for _, c := range changes {
		out = append(out, &keystone.Change{
			ID:          strconv.FormatInt(c.ID, 10),
			ChangeType:  c.ChangeType,
			DateChanged: c.DateChanged,
			Document:    c.Document,
		})
	}
	return out, nil
}

func (k *scenarioDevices) ClearChanges(changes []*keystone.Change) error {
	ids := make([]int64, 0, len(changes))
	for _, c := range changes {
		if n, err := strconv.ParseInt(c.ID, 10, 64); err == nil {
			ids = append(ids, n)
		}
	}
	return k.d.ClearChanges(ids)
}

func (k *scenarioDevices) SetDeviceNeedsRefresh(keystoneID string, needsRefresh bool) error {
	return k.d.SetDeviceNeedsRefresh(keystoneID, needsRefresh)
}

func (k *scenarioDevices) SetDeviceTotalChangeCount(keystoneID string, count int64) error {
	return k.d.SetDeviceTotalChangeCount(keystoneID, count)
}

func (k *scenarioDevices) SubscribeChanges(keystoneID string) (<-chan struct{}, func()) {
	return k.d.SubscribeChanges(keystoneID)
}

// scenarioLibrary adapts the real library to keystone.Library (the session
// package's ksLibrary does the same in production).
type scenarioLibrary struct{ l *library.MediaLibrary }

func (k *scenarioLibrary) IsScanning() bool                    { return k.l.IsBusy() }
func (k *scenarioLibrary) WatcherStats() keystone.WatcherStats { return keystone.WatcherStats{} }

func (k *scenarioLibrary) ScanProgress() keystone.ScanProgress {
	m := k.l.ScanProgress()
	toInt := func(v interface{}) int64 {
		switch n := v.(type) {
		case int64:
			return n
		case int:
			return int64(n)
		case float64:
			return int64(n)
		}
		return 0
	}
	return keystone.ScanProgress{
		TotalMediaFiles:  toInt(m["totalMediaFiles"]),
		TotalFiles:       toInt(m["totalFiles"]),
		TotalDirectories: toInt(m["totalDirectories"]),
		ScanTime:         toInt(m["scanTime"]),
	}
}

func (k *scenarioLibrary) LastSyncDate() int64 { return k.l.LastScanTime() }

func (k *scenarioLibrary) ScanByPriority() { _ = k.l.ScanByPriority(library.PriorityUnlikely) }

func (k *scenarioLibrary) GetLibraryList() ([]*keystone.LibraryDoc, error) {
	docs, err := k.l.GetLibraryList()
	if err != nil {
		return nil, err
	}
	out := make([]*keystone.LibraryDoc, 0, len(docs))
	for _, d := range docs {
		out = append(out, &keystone.LibraryDoc{
			Type:         d.GetString("type"),
			Path:         d.GetString("path"),
			Series:       d.GetString("series"),
			Season:       d.GetString("season"),
			Title:        d.GetString("title"),
			Subtitle:     d.GetString("subtitle"),
			Year:         d.GetString("year"),
			DateAdded:    d.GetInt64("dateAdded"),
			DateModified: d.GetInt64("dateModified"),
		})
	}
	return out, nil
}

func (k *scenarioLibrary) GetWatchedDirectories() ([]string, error) {
	return k.l.GetWatchedDirectories()
}

func (k *scenarioLibrary) GetWatchedDirectoryInfos() ([]keystone.WatchedDir, error) {
	infos, err := k.l.WatchedDirectoryInfos()
	if err != nil {
		return nil, err
	}
	out := make([]keystone.WatchedDir, 0, len(infos))
	for _, in := range infos {
		out = append(out, keystone.WatchedDir{Path: in.Path, MinDuration: in.MinDuration})
	}
	return out, nil
}

func (k *scenarioLibrary) AddDirectory(dir string, minDurationSec int) error {
	if minDurationSec < 0 {
		return k.l.AddDirectory(dir)
	}
	return k.l.AddDirectoryWithMinDuration(dir, minDurationSec)
}

func (k *scenarioLibrary) SetMinDuration(dir string, minDurationSec int) error {
	return k.l.SetMinDuration(dir, minDurationSec)
}

func (k *scenarioLibrary) RemoveDirectory(dir string) error { return k.l.RemoveDirectory(dir) }

func (k *scenarioLibrary) GetFirstUnwatchedEpisode(probe keystone.WatchedProber, normalizedName, season string) (*keystone.LibraryDoc, bool, error) {
	return nil, false, nil
}
func (k *scenarioLibrary) Readiness(path string) (keystone.InProgressStream, bool) {
	rs, ok := k.l.Readiness(path)
	if !ok {
		return keystone.InProgressStream{}, false
	}
	return keystone.InProgressStream{
		InProgress:    rs.InProgress,
		Streamable:    rs.Streamable,
		Sequential:    rs.Sequential,
		Readiness:     rs.ReadinessPct,
		EtaSeconds:    rs.EtaSeconds,
		FrontierBytes: rs.FrontierBytes,
		Size:          rs.Size,
		RateBps:       rs.RateBps,
	}, true
}
func (k *scenarioLibrary) HideByPath(path string) error   { return k.l.HideByPath(path) }
func (k *scenarioLibrary) UnhideByPath(path string) error { return k.l.UnhideByPath(path) }
func (k *scenarioLibrary) ListHidden() ([]keystone.HiddenEntry, error) {
	entries, err := k.l.ListHidden()
	if err != nil {
		return nil, err
	}
	out := make([]keystone.HiddenEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, keystone.HiddenEntry{Path: e.Path, Basename: e.Basename, Size: e.Size, DateHidden: e.DateHidden})
	}
	return out, nil
}

// noopReg suppresses the keystone first-boot cloud registration (a real
// network POST that otherwise stalls on an offline CI box).
type noopReg struct{}

func (noopReg) Register([]string) error { return nil }

// waitForDocs polls /library (full sync) until the wanted paths are present and
// the unwanted ones absent. The scan triggered by add/set-min-duration is
// asynchronous, so the client polls exactly like the mobile app's sync.
func waitForDocs(t *testing.T, ctx context.Context, c *Client, want map[string]bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		lib, err := c.Library(ctx, true)
		if err != nil {
			t.Fatalf("Library: %v", err)
		}
		have := map[string]bool{}
		for _, ch := range lib.Changes {
			if ch.Path != "" {
				have[ch.Path] = true
			}
		}
		ok := true
		for p, wanted := range want {
			if have[p] != wanted {
				ok = false
			}
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for library state %v; have %v", want, have)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestMinDurationFilterOverHTTP drives the real server stack with the appsim
// Client: a short clip is dropped at the default 15-min minimum and re-imported
// once the minimum is set to 0 (refilterRoot in both directions), with the
// per-folder minimum reported on /directories throughout.
func TestMinDurationFilterOverHTTP(t *testing.T) {
	// Real stack (the scripted fake can't model the duration filter).
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	dirs, files := st.ScannerCollections()
	scanner := library.NewFileScanner(dirs, files, st.Settings())
	// Stub the duration prober (deterministic, no ffprobe): the fixture media
	// are tiny stub files, and the "short" basename classifies the short clip.
	scanner.SetDurationProber(func(path string) float64 {
		if strings.Contains(strings.ToLower(filepath.Base(path)), "short") {
			return 60 // 1 min < 900s default
		}
		return 1800 // 30 min ≥ 900s default
	})
	t.Cleanup(scanner.Close)
	ml := library.NewMediaLibrary(scanner, st.Library(), st.Devices())
	t.Cleanup(ml.Close)

	ks := keystone.New(
		&scenarioSettings{s: st.Settings()},
		&scenarioDevices{d: st.Devices()},
		&scenarioLibrary{l: ml},
		noopReg{},
	)
	t.Cleanup(ks.Close)
	mux := http.NewServeMux()
	ks.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// The fixture root must NOT live under /tmp (/etc, /usr, ... - module 33
	// excludes those by design), so use a small scratch tree in the home dir,
	// exactly like the library scanner fixture.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(home, ".upcast-test-"+fmt.Sprintf("%d", time.Now().UnixNano()))
	root := filepath.Join(base, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	short := filepath.Join(root, "Short.Clip.2020.mkv")
	long := filepath.Join(root, "Long.Movie.2020.mkv")
	for _, p := range []string{short, long} {
		if err := os.WriteFile(p, []byte("media"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL)
	if resp, err := c.Pair(ctx, "appsim scenario"); err != nil || !resp.Success {
		t.Fatalf("Pair: %+v %v", resp, err)
	}

	// Watch the folder at the default minimum (900s): only the long clip imports.
	if resp, err := c.AddDirectory(ctx, root, 900); err != nil || !resp.Success {
		t.Fatalf("AddDirectory: %+v %v", resp, err)
	}
	waitForDocs(t, ctx, c, map[string]bool{long: true, short: false})

	// The folder list reports the per-root minimum.
	dirsResp, err := c.Directories(ctx)
	if err != nil {
		t.Fatalf("Directories: %v", err)
	}
	if len(dirsResp.Folders) != 1 || dirsResp.Folders[0].Path != root || dirsResp.Folders[0].MinDuration != 900 {
		t.Fatalf("folders = %+v, want one root with min 900", dirsResp.Folders)
	}
	if len(dirsResp.Directories) != 1 || dirsResp.Directories[0] != root {
		t.Fatalf("legacy directories = %+v, want the root (back-compat)", dirsResp.Directories)
	}

	// Lower the minimum to 0: the short clip is re-imported (refilterRoot
	// re-filters both directions; the long clip must survive).
	if resp, err := c.SetMinDuration(ctx, root, 0); err != nil || !resp.Success {
		t.Fatalf("SetMinDuration: %+v %v", resp, err)
	}
	waitForDocs(t, ctx, c, map[string]bool{long: true, short: true})

	dirsResp, err = c.Directories(ctx)
	if err != nil {
		t.Fatalf("Directories: %v", err)
	}
	if len(dirsResp.Folders) != 1 || dirsResp.Folders[0].MinDuration != 0 {
		t.Fatalf("folders after set-min-duration = %+v, want min 0", dirsResp.Folders)
	}
}

// ---------------------------------------------------------------------------
// Real-keystone integration: tile art embedding + color+letter fallback
// (issue #16 close-out)
//
// The fake above scripts /library by hand; these tests boot a REAL keystone
// server (keystone.New with in-memory stubs) behind the appsim client, so the
// art contract is exercised end to end: the Screenshot hook's output lands in
// the decoded ChangeDoc.ScreenshotBase64, a doc without a thumbnail stays
// empty (the client takes the color+letter fallback), and incremental syncs
// do not re-embed art.
// ---------------------------------------------------------------------------

type artStubSettings map[string]string

func (s artStubSettings) Get(k string) (string, error) { return s[k], nil }
func (s artStubSettings) Set(k string, v interface{}) error {
	str, _ := v.(string)
	s[k] = str
	return nil
}
func (s artStubSettings) GetBool(k string) (bool, error) { return s[k] == "true", nil }
func (s artStubSettings) IsValidKey(k string) bool       { return true }

type artStubDevices struct {
	mu      sync.Mutex
	devices map[string]*keystone.Device
	changes map[string][]*keystone.Change
}

func (d *artStubDevices) AddDevice(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.devices[id] = &keystone.Device{KeystoneID: id, NeedsRefresh: true, DateAdded: time.Now().UnixMilli()}
	return nil
}
func (d *artStubDevices) RemoveDevice(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.devices, id)
	delete(d.changes, id)
	return nil
}
func (d *artStubDevices) GetDevice(id string) (*keystone.Device, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	dev, ok := d.devices[id]
	if !ok {
		return nil, nil
	}
	cp := *dev
	return &cp, nil
}
func (d *artStubDevices) GetDeviceChangeCount(id string) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return int64(len(d.changes[id])), nil
}
func (d *artStubDevices) GetDeviceChanges(id string) ([]*keystone.Change, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]*keystone.Change(nil), d.changes[id]...), nil
}
func (d *artStubDevices) ClearChanges(changes []*keystone.Change) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	gone := map[string]bool{}
	for _, c := range changes {
		gone[c.ID] = true
	}
	for id := range d.changes {
		kept := d.changes[id][:0]
		for _, c := range d.changes[id] {
			if !gone[c.ID] {
				kept = append(kept, c)
			}
		}
		d.changes[id] = kept
	}
	return nil
}
func (d *artStubDevices) SetDeviceNeedsRefresh(id string, v bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if dev, ok := d.devices[id]; ok {
		dev.NeedsRefresh = v
	}
	return nil
}
func (d *artStubDevices) SetDeviceTotalChangeCount(id string, n int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if dev, ok := d.devices[id]; ok {
		dev.TotalChangeCount = n
	}
	return nil
}
func (d *artStubDevices) SubscribeChanges(id string) (<-chan struct{}, func()) {
	return make(chan struct{}, 1), func() {}
}

type artStubLibrary struct {
	docs []*keystone.LibraryDoc
}

func (l *artStubLibrary) IsScanning() bool                    { return false }
func (l *artStubLibrary) WatcherStats() keystone.WatcherStats { return keystone.WatcherStats{} }
func (l *artStubLibrary) ScanProgress() keystone.ScanProgress { return keystone.ScanProgress{} }
func (l *artStubLibrary) LastSyncDate() int64                 { return 0 }
func (l *artStubLibrary) ScanByPriority()                     {}
func (l *artStubLibrary) GetLibraryList() ([]*keystone.LibraryDoc, error) {
	return append([]*keystone.LibraryDoc(nil), l.docs...), nil
}
func (l *artStubLibrary) GetWatchedDirectories() ([]string, error) { return nil, nil }
func (l *artStubLibrary) GetWatchedDirectoryInfos() ([]keystone.WatchedDir, error) {
	return nil, nil
}
func (l *artStubLibrary) AddDirectory(dir string, minDurationSec int) error { return nil }
func (l *artStubLibrary) SetMinDuration(dir string, minDurationSec int) error {
	return nil
}
func (l *artStubLibrary) RemoveDirectory(dir string) error { return nil }
func (l *artStubLibrary) GetFirstUnwatchedEpisode(probe keystone.WatchedProber, normalizedName, season string) (*keystone.LibraryDoc, bool, error) {
	return nil, false, nil
}
func (l *artStubLibrary) HideByPath(path string) error                { return nil }
func (l *artStubLibrary) UnhideByPath(path string) error              { return nil }
func (l *artStubLibrary) ListHidden() ([]keystone.HiddenEntry, error) { return nil, nil }
func (l *artStubLibrary) Readiness(path string) (keystone.InProgressStream, bool) {
	return keystone.InProgressStream{}, false
}

type artStubReg struct{}

func (r *artStubReg) Register(ips []string) error { return nil }

// newArtServer boots a real keystone server (no-op registration client) with
// the given library docs and a Screenshot hook returning the per-path art
// (empty = no thumbnail, the ffmpeg-failure path). Returns the HTTP server,
// the underlying device store (for journal injection) and the hook call count.
func newArtServer(t *testing.T, docs []*keystone.LibraryDoc) (*httptest.Server, *artStubDevices, *int) {
	t.Helper()
	devices := &artStubDevices{
		devices: map[string]*keystone.Device{},
		changes: map[string][]*keystone.Change{},
	}
	ks := keystone.New(artStubSettings{}, devices, &artStubLibrary{docs: docs}, &artStubReg{})
	calls := 0
	ks.Screenshot = func(path string) string {
		calls++
		if path == "/lib/WithArt.mkv" {
			return "QUJDRA==" // a real thumbnail would be a base64 JPEG
		}
		return "" // no thumbnail → the client takes the color+letter fallback
	}
	ks.ArtCap = 0
	srv := httptest.NewServer(ks.Handler())
	t.Cleanup(func() {
		srv.Close()
		ks.Close()
	})
	return srv, devices, &calls
}

// TestLibraryArtIntegration drives the real server + real client through the
// pair → full-sync flow and asserts the art contract: the doc with a
// thumbnail carries its art, the doc without stays empty (the client renders
// the color+letter fallback), and an incremental sync does not re-embed art.
func TestLibraryArtIntegration(t *testing.T) {
	docs := []*keystone.LibraryDoc{
		{Type: "movie", Path: "/lib/WithArt.mkv", Title: "With Art", DateAdded: 1, DateModified: 2},
		{Type: "movie", Path: "/lib/NoArt.mkv", Title: "No Art", DateAdded: 3, DateModified: 4},
	}
	srv, _, calls := newArtServer(t, docs)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL)
	pr, err := c.Pair(ctx, "appsim art test")
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if !pr.Success {
		t.Fatalf("Pair response: %+v", pr)
	}

	lib, err := c.Library(ctx, true)
	if err != nil {
		t.Fatalf("Library full sync: %v", err)
	}
	if !lib.Success || lib.Resync == nil || !*lib.Resync {
		t.Fatalf("full sync flag wrong: %+v", lib)
	}
	if len(lib.Changes) != 2 {
		t.Fatalf("full sync changes = %d, want 2", len(lib.Changes))
	}
	if lib.Changes[0].ScreenshotBase64 != "QUJDRA==" {
		t.Errorf("doc with a thumbnail: art = %q, want %q", lib.Changes[0].ScreenshotBase64, "QUJDRA==")
	}
	if lib.Changes[1].ScreenshotBase64 != "" {
		t.Errorf("doc without a thumbnail: art = %q, want empty (color+letter fallback)", lib.Changes[1].ScreenshotBase64)
	}
	if got := *calls; got != 2 {
		t.Errorf("Screenshot hook calls = %d, want 2 (one per full-sync doc)", got)
	}

	// Incremental sync (the full sync cleared needsRefresh): the journal is
	// empty, no docs, and the hook must not run.
	prev := *calls
	lib2, err := c.Library(ctx, false)
	if err != nil {
		t.Fatalf("Library incremental: %v", err)
	}
	if lib2.Success != true || lib2.Resync == nil || *lib2.Resync {
		t.Fatalf("incremental flag wrong: %+v", lib2)
	}
	if len(lib2.Changes) != 0 {
		t.Errorf("incremental changes = %d, want 0 (empty journal)", len(lib2.Changes))
	}
	if got := *calls; got != prev {
		t.Errorf("Screenshot hook ran on an incremental sync: %d -> %d calls", prev, got)
	}
}

// TestLibraryArtIncrementalChangeOmitsArt: a CREATED journal entry served by
// an incremental sync must not carry art either - the client falls back to
// the color+letter tile until the next full sync embeds the thumbnail.
func TestLibraryArtIncrementalChangeOmitsArt(t *testing.T) {
	docs := []*keystone.LibraryDoc{
		{Type: "movie", Path: "/lib/WithArt.mkv", Title: "With Art", DateAdded: 1, DateModified: 2},
	}
	srv, devices, calls := newArtServer(t, docs)
	defer srv.Close()
	ctx, cancel := testCtx(t)
	defer cancel()

	c := NewClient(srv.URL)
	c.KeystoneID = "dev-art"
	if err := devices.AddDevice("dev-art"); err != nil {
		t.Fatalf("AddDevice: %v", err)
	}
	if _, err := c.Library(ctx, true); err != nil {
		t.Fatalf("Library full sync: %v", err)
	}
	prev := *calls

	// A library change lands in the journal as a CREATED entry.
	devices.mu.Lock()
	devices.changes["dev-art"] = []*keystone.Change{
		{ID: "c1", ChangeType: keystone.ChangeTypeCreated, DateChanged: 100, Document: &keystone.LibraryDoc{
			Type: "movie", Path: "/lib/New.mkv", Title: "New", DateAdded: 5, DateModified: 6,
		}},
	}
	devices.mu.Unlock()

	lib, err := c.Library(ctx, false)
	if err != nil {
		t.Fatalf("Library incremental: %v", err)
	}
	if lib.Success != true || lib.Resync == nil || *lib.Resync {
		t.Fatalf("incremental flag wrong: %+v", lib)
	}
	if len(lib.Changes) != 1 || lib.Changes[0].Path != "/lib/New.mkv" {
		t.Fatalf("incremental changes = %+v, want the CREATED entry", lib.Changes)
	}
	if lib.Changes[0].ScreenshotBase64 != "" {
		t.Errorf("incremental CREATED doc must not embed art, got %q", lib.Changes[0].ScreenshotBase64)
	}
	if got := *calls; got != prev {
		t.Errorf("Screenshot hook ran during the incremental sync: %d -> %d calls", prev, got)
	}
}
