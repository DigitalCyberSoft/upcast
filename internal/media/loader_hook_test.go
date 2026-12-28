package media

// loader_hook_test.go exercises the OnLocalSubtitles auto-attach hook
// (refs #4): it must fire when AutoLoadingSubtitlesEnabled is on, be skipped
// when off, receive exactly the discovered local subtitle files, and fire
// BEFORE the media reaches the playback controller (the cast LOAD builds its
// track list synchronously inside src.Start, so external tracks must already
// be attached by then).

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
)

// sidecarFixture copies the shared ffmpeg fixture into a fresh temp dir as
// "Movie.mp4" with a matching "Movie.en.srt" sidecar, so tests never mutate
// the shared fixture set.
func sidecarFixture(t *testing.T) (video string, sidecar string) {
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
	sidecar = filepath.Join(dir, "Movie.en.srt")
	if err := os.WriteFile(sidecar, []byte("1\n00:00:01,000 --> 00:00:03,000\nHi\n"), 0o644); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	return video, sidecar
}

func newHookLoader(t *testing.T) (*Loader, *fakeCast) {
	t.Helper()
	pc, cast := newTestPC()
	// A successful load leaves a DirectMediaSource holding the video file open
	// for the session's lifetime (its intended fd-reuse behaviour). Release it
	// before the sidecarFixture TempDir is removed: on Windows an open handle
	// blocks os.RemoveAll, so t.TempDir's cleanup would fail the test (on Unix
	// an open file can still be unlinked, so this is a harmless no-op). Every
	// test calls sidecarFixture before newHookLoader, so this cleanup is
	// registered later and therefore runs first (LIFO) - before the removal.
	t.Cleanup(func() { pc.UnloadMedia(nil) })
	loader := NewLoader("session9", pc, 5557)
	loader.GetIPs = func() []string { return []string{"192.168.1.50"} }
	loader.GetMediaProfile = func() (*source.Profile, error) {
		p := defaultReceiverProfileForTest(t)
		return &p, nil
	}
	loader.PickIPRoute = func(urls []string) (string, error) {
		if len(urls) == 0 {
			return "", errors.New("no-address-found")
		}
		u := urls[0]
		if i := strings.IndexByte(u, ':'); i >= 0 {
			u = strings.TrimPrefix(u, "http://")
			if j := strings.IndexByte(u, ':'); j >= 0 {
				return u[:j], nil
			}
		}
		return "", errors.New("no-address-found")
	}
	return loader, cast
}

// TestLoaderOnLocalSubtitlesFiresBeforeLoad: with the setting on, the hook
// receives the discovered sidecar and fires before the cast LOAD.
func TestLoaderOnLocalSubtitlesFiresBeforeLoad(t *testing.T) {
	video, sidecar := sidecarFixture(t)
	loader, cast := newHookLoader(t)
	loader.AutoLoadingSubtitlesEnabled = true
	loader.LocalSubtitles = func(path string) ([]SubtitleFile, error) {
		if path != video {
			t.Errorf("LocalSubtitles path = %q, want %q", path, video)
		}
		return []SubtitleFile{{Path: sidecar}}, nil
	}

	var hooked []SubtitleFile
	hookLoadsBefore := -1
	loader.OnLocalSubtitles = func(path string, subs []SubtitleFile) {
		if path != video {
			t.Errorf("hook path = %q, want %q", path, video)
		}
		hooked = subs
		// Ordering guard: the cast LOAD must not have happened yet - it
		// fires inside loadOnController, which runs after the hook.
		cast.mu.Lock()
		hookLoadsBefore = len(cast.loads)
		cast.mu.Unlock()
	}

	if _, err := loader.LoadMediaByPath(video, 0, ""); err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(hooked) != 1 || hooked[0].Path != sidecar {
		t.Fatalf("hook subs = %+v, want [%s]", hooked, sidecar)
	}
	if hookLoadsBefore != 0 {
		t.Fatalf("hook fired after %d cast load(s), want 0 (must precede the LOAD)", hookLoadsBefore)
	}
	cast.mu.Lock()
	loads := len(cast.loads)
	cast.mu.Unlock()
	if loads != 1 {
		t.Fatalf("cast loads = %d, want 1", loads)
	}
}

// TestLoaderOnLocalSubtitlesDisabled: the hook must not fire when the
// setting is off (default) - current behavior unchanged.
func TestLoaderOnLocalSubtitlesDisabled(t *testing.T) {
	video, sidecar := sidecarFixture(t)
	loader, _ := newHookLoader(t)
	loader.AutoLoadingSubtitlesEnabled = false
	loader.LocalSubtitles = func(string) ([]SubtitleFile, error) {
		return []SubtitleFile{{Path: sidecar}}, nil
	}
	fired := false
	loader.OnLocalSubtitles = func(string, []SubtitleFile) { fired = true }

	if _, err := loader.LoadMediaByPath(video, 0, ""); err != nil {
		t.Fatalf("load: %v", err)
	}
	if fired {
		t.Fatal("OnLocalSubtitles must not fire while AutoLoadingSubtitlesEnabled is off")
	}
}

// TestLoaderOnLocalSubtitlesNoDiscovery: with no LocalSubtitles discovery
// wired, the hook still fires with an empty list (callers handle it).
func TestLoaderOnLocalSubtitlesNoDiscovery(t *testing.T) {
	video, _ := sidecarFixture(t)
	loader, _ := newHookLoader(t)
	loader.AutoLoadingSubtitlesEnabled = true
	fired := false
	loader.OnLocalSubtitles = func(_ string, subs []SubtitleFile) {
		fired = true
		if len(subs) != 0 {
			t.Fatalf("hook subs = %+v, want none", subs)
		}
	}
	if _, err := loader.LoadMediaByPath(video, 0, ""); err != nil {
		t.Fatalf("load: %v", err)
	}
	if !fired {
		t.Fatal("OnLocalSubtitles must fire even with no discovery callback")
	}
}
