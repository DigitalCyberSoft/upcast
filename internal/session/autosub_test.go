package session

// autosub_test.go - integration coverage for automatic sidecar subtitle
// loading (refs #4): loading a video with a sibling subtitle file must attach
// the sidecar as an external track BEFORE the cast LOAD (basename-matched,
// preferred-language auto-pick via SelectFirst, buildTracks emission), and
// must be gated by the AUTO_LOADING_SUBTITLES_ENABLED setting.
//
// The loader hook fires inside LoadMediaByPath before loadOnController; the
// cast LOAD is staged (no device) here, so SelectFirst/buildTracks are
// invoked directly - the exact functions the connected-device LOAD calls.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
	"github.com/DigitalCyberSoft/upcast/internal/store"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
)

// newAutoSubManager builds a headless manager with the auto-loading setting
// pre-set - the loader reads it at session construction (applySettingsPolicies).
func newAutoSubManager(t *testing.T, enabled bool) (*Manager, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := st.Settings().Set(store.KeyAutoLoadingSubtitlesEnabled, enabled); err != nil {
		st.Close()
		t.Fatalf("set AUTO_LOADING_SUBTITLES_ENABLED: %v", err)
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

// sidecarScene copies the shared fixture into a fresh temp dir as Movie.mp4
// and writes the given sidecar files next to it (returning their paths).
func sidecarScene(t *testing.T, mgr *Manager, sidecars ...string) (video string, paths []string) {
	t.Helper()
	fx := mediatest.Ensure(t)
	dir := t.TempDir()
	raw, err := os.ReadFile(fx.MP4)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	video = filepath.Join(dir, "Movie.mp4")
	if err := os.WriteFile(video, raw, 0o644); err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	for _, name := range sidecars {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("1\n00:00:01,000 --> 00:00:03,000\nHi\n"), 0o644); err != nil {
			t.Fatalf("write sidecar %s: %v", name, err)
		}
		paths = append(paths, p)
	}
	// Loading this video attaches a DirectMediaSource that holds Movie.mp4 open
	// for the session's lifetime. Release it before this TempDir is removed: on
	// Windows an open handle blocks os.RemoveAll, so t.TempDir's cleanup would
	// fail the test (on Unix an open file can still be unlinked, so this is a
	// harmless no-op). Registered after the TempDir's own cleanup, so it runs
	// first (LIFO) - before the removal, and before the manager-close cleanup.
	t.Cleanup(func() {
		if mgr != nil && mgr.headless != nil {
			mgr.headless.pc.UnloadMedia(nil)
		}
	})
	return video, paths
}

// indexSubtitles puts sidecar paths into the store's subtitle collection
// (what the scanner does for files under a watched root).
func indexSubtitles(t *testing.T, st *store.Store, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := st.Library().AddSubtitle(store.Doc{"type": "subtitle", "path": p}); err != nil {
			t.Fatalf("AddSubtitle %s: %v", p, err)
		}
	}
}

// externalTracks returns the attached external tracks, keyed by path (the
// Track field of an external track is the subtitle file's path).
func externalTracks(ds *DesktopSession) map[string]subtitles.Track {
	out := map[string]subtitles.Track{}
	for _, tr := range ds.tracks.Tracks() {
		if tr.Type == subtitles.TrackTypeExternal {
			out[tr.Track] = tr
		}
	}
	return out
}

// TestAutoLoadSidecarBasenameMatch: with the setting on, loading Movie.mp4
// attaches the basename-matched Movie.en.srt and ignores Other.en.srt in the
// same folder (both indexed). SelectFirst("en") then buildTracks emit it as
// the active track - the exact functions the cast LOAD calls.
func TestAutoLoadSidecarBasenameMatch(t *testing.T) {
	mgr, st := newAutoSubManager(t, true)
	video, paths := sidecarScene(t, mgr, "Movie.en.srt", "Other.en.srt")
	indexSubtitles(t, st, paths...)
	ds := mgr.headless

	if res := ds.loadMedia(video, 0, "", ""); len(res) != 1 || res[0] != nil {
		t.Fatalf("loadMedia: %v", res)
	}
	ext := externalTracks(ds)
	if _, ok := ext[paths[0]]; !ok {
		t.Fatalf("basename match %s not attached (external tracks: %v)", paths[0], ext)
	}
	if _, ok := ext[paths[1]]; ok {
		t.Fatalf("unrelated %s attached despite no basename match", paths[1])
	}
	if len(ext) != 1 {
		t.Fatalf("external tracks = %d, want 1", len(ext))
	}
	tr := ext[paths[0]]
	if tr.Language != "en" || !tr.Supported || tr.Format != "srt" {
		t.Fatalf("sidecar track = %+v, want supported en srt", tr)
	}

	// The cast LOAD path: SelectFirst picks the preferred language, and
	// buildTracks emits it as the single active track.
	ds.tracks.SelectFirst("en")
	selected := ds.tracks.SelectedTrack()
	if selected == nil || selected.Identifier != tr.Identifier {
		t.Fatalf("SelectFirst(en) selected %+v, want the en sidecar track", selected)
	}
	tracks, active, firstID := ds.cast.buildTracks()
	if len(tracks) != 1 || tracks[0].Language != "en" || tracks[0].Subtype != "SUBTITLES" {
		t.Fatalf("buildTracks = %+v, want one en TEXT track", tracks)
	}
	if active != 1 || firstID != 1 || active != firstID {
		t.Fatalf("buildTracks active=%d first=%d, want the single track active", active, firstID)
	}
}

// TestAutoLoadSidecarDirectScanFallback: a video opened outside any watched
// root has no store-indexed sidecars - the direct directory scan must still
// attach the basename match (Other.en.srt stays excluded).
func TestAutoLoadSidecarDirectScanFallback(t *testing.T) {
	mgr, st := newAutoSubManager(t, true)
	video, paths := sidecarScene(t, mgr, "Movie.en.srt", "Other.en.srt")
	_ = st // nothing indexed: the folder is outside any watched root
	ds := mgr.headless

	if res := ds.loadMedia(video, 0, "", ""); len(res) != 1 || res[0] != nil {
		t.Fatalf("loadMedia: %v", res)
	}
	ext := externalTracks(ds)
	if _, ok := ext[paths[0]]; !ok {
		t.Fatalf("basename match %s not attached by the direct scan (external tracks: %v)", paths[0], ext)
	}
	if _, ok := ext[paths[1]]; ok {
		t.Fatalf("unrelated %s attached despite no basename match", paths[1])
	}
}

// TestAutoLoadSidecarWholeFolderFallback: with no basename match anywhere,
// the whole-folder listing is the low-priority fallback.
func TestAutoLoadSidecarWholeFolderFallback(t *testing.T) {
	mgr, st := newAutoSubManager(t, true)
	video, paths := sidecarScene(t, mgr, "Other.en.srt")
	indexSubtitles(t, st, paths...)
	ds := mgr.headless

	if res := ds.loadMedia(video, 0, "", ""); len(res) != 1 || res[0] != nil {
		t.Fatalf("loadMedia: %v", res)
	}
	ext := externalTracks(ds)
	if _, ok := ext[paths[0]]; !ok {
		t.Fatalf("whole-folder fallback not attached (external tracks: %v)", ext)
	}
}

// TestAutoLoadSidecarDisabled: the setting defaults to off - nothing must be
// attached (current behavior unchanged).
func TestAutoLoadSidecarDisabled(t *testing.T) {
	mgr, st := newAutoSubManager(t, false)
	video, paths := sidecarScene(t, mgr, "Movie.en.srt")
	indexSubtitles(t, st, paths...)
	ds := mgr.headless

	if res := ds.loadMedia(video, 0, "", ""); len(res) != 1 || res[0] != nil {
		t.Fatalf("loadMedia: %v", res)
	}
	if ext := externalTracks(ds); len(ext) != 0 {
		t.Fatalf("external tracks = %d, want none while the setting is off", len(ext))
	}
}

// TestAutoLoadSidecarResetOnReload: unloading clears the external tracks
// (Reset), and the next load re-attaches them.
func TestAutoLoadSidecarResetOnReload(t *testing.T) {
	mgr, st := newAutoSubManager(t, true)
	video, paths := sidecarScene(t, mgr, "Movie.en.srt")
	indexSubtitles(t, st, paths...)
	ds := mgr.headless

	if res := ds.loadMedia(video, 0, "", ""); len(res) != 1 || res[0] != nil {
		t.Fatalf("loadMedia: %v", res)
	}
	if ext := externalTracks(ds); len(ext) != 1 {
		t.Fatalf("first load: external tracks = %d, want 1", len(ext))
	}
	// Unload: the controller's OnUnloaded runs tracks.Reset().
	ds.pc.UnloadMedia(nil)
	if ext := externalTracks(ds); len(ext) != 0 {
		t.Fatalf("after unload: external tracks = %d, want 0", len(ext))
	}
	if res := ds.loadMedia(video, 0, "", ""); len(res) != 1 || res[0] != nil {
		t.Fatalf("second load: %v", res)
	}
	if ext := externalTracks(ds); len(ext) != 1 {
		t.Fatalf("second load: external tracks = %d, want 1", len(ext))
	}
}
