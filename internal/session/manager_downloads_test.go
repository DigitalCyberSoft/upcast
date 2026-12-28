package session

// manager_downloads_test.go - first-run ~/Downloads watch (refs #18): on a
// clean data dir maybeAddDownloadsFolder adds ~/Downloads as a watched root at
// the default minimum video duration (store.DefaultMinDuration, 15 min); it is
// a one-time migration (the DOWNLOADS_FOLDER_ADDED flag prevents re-adding a
// folder the user removed) and is gated by config.WatchDownloadsOnFirstRun, so
// UPCAST_WATCH_DOWNLOADS=0 keeps the library untouched.

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// newDownloadsStore builds a clean store + library on an empty data dir. The
// scanner's duration prober is stubbed (never shells out to ffprobe) so the
// default 15-min minimum never touches real media.
func newDownloadsStore(t *testing.T) (*store.Store, *library.MediaLibrary) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	dirs, files := st.ScannerCollections()
	scanner := library.NewFileScanner(dirs, files, st.Settings())
	scanner.SetDurationProber(func(string) float64 { return 1800 })
	t.Cleanup(scanner.Close)
	ml := library.NewMediaLibrary(scanner, st.Library(), st.Devices())
	t.Cleanup(ml.Close)
	return st, ml
}

// fakeHomeWithDownloads points the process HOME at a scratch tree (under the
// real home dir - module 33 excludes /tmp, /etc, /usr, ... by design) that
// contains a Downloads folder, and returns the Downloads path. When
// withDownloads is false the folder is omitted (the graceful no-flag path).
func fakeHomeWithDownloads(t *testing.T, withDownloads bool) string {
	t.Helper()
	home, err := os.UserHomeDir() // before t.Setenv, obviously
	if err != nil {
		t.Fatal(err)
	}
	fakeHome := filepath.Join(home, ".upcast-test-dl-"+fmt.Sprintf("%d", time.Now().UnixNano()))
	downloads := filepath.Join(fakeHome, "Downloads")
	if withDownloads {
		if err := os.MkdirAll(downloads, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Redirect os.UserHomeDir to the scratch home on every platform: it reads
	// $HOME on Linux/macOS but %USERPROFILE% on Windows, so setting only HOME
	// leaves Windows pointed at the real profile (and its real ~/Downloads).
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Cleanup(func() { os.RemoveAll(fakeHome) })
	return downloads
}

// TestMaybeAddDownloadsFolderFirstRun: on a clean data dir the first-run watch
// adds ~/Downloads at the default minimum (15 min) and is a one-time migration.
func TestMaybeAddDownloadsFolderFirstRun(t *testing.T) {
	st, ml := newDownloadsStore(t)
	downloads := fakeHomeWithDownloads(t, true)

	maybeAddDownloadsFolder(st, ml)
	infos, err := ml.WatchedDirectoryInfos()
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].Path != downloads {
		t.Fatalf("watched roots = %+v, want only %s", infos, downloads)
	}
	if infos[0].MinDuration != store.DefaultMinDuration {
		t.Fatalf("Downloads minimum = %d, want the default %d", infos[0].MinDuration, store.DefaultMinDuration)
	}
	// The migration flag is set, so a second boot is a no-op.
	if v, err := st.Settings().Get(store.KeyDownloadsFolderAdded); err != nil || v != true {
		t.Fatalf("migration flag = %v (err %v), want true", v, err)
	}
	maybeAddDownloadsFolder(st, ml)
	if infos, _ = ml.WatchedDirectoryInfos(); len(infos) != 1 {
		t.Fatalf("second run re-watched Downloads: %+v", infos)
	}
}

// TestMaybeAddDownloadsFolderMissingDownloads: without a Downloads folder the
// watch is skipped and the migration flag is left unset, so a later boot (once
// the folder exists) still applies the default.
func TestMaybeAddDownloadsFolderMissingDownloads(t *testing.T) {
	st, ml := newDownloadsStore(t)
	fakeHomeWithDownloads(t, false)

	maybeAddDownloadsFolder(st, ml)
	infos, err := ml.WatchedDirectoryInfos()
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 0 {
		t.Fatalf("watched roots = %+v, want none", infos)
	}
	if v, err := st.Settings().Get(store.KeyDownloadsFolderAdded); err != nil || v == true {
		t.Fatalf("migration flag = %v (err %v), want unset", v, err)
	}
}

// TestMaybeAddDownloadsFolderSkipsManualWatch: a Downloads folder the user
// already watches is not added a second time.
func TestMaybeAddDownloadsFolderSkipsManualWatch(t *testing.T) {
	st, ml := newDownloadsStore(t)
	downloads := fakeHomeWithDownloads(t, true)
	if err := ml.AddDirectory(downloads); err != nil { // user watched it manually
		t.Fatal(err)
	}

	maybeAddDownloadsFolder(st, ml)
	infos, err := ml.WatchedDirectoryInfos()
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].Path != downloads {
		t.Fatalf("watched roots = %+v, want only the manual %s", infos, downloads)
	}
}

// newDownloadsManager builds a real Manager whose first-run Downloads watch
// flag is set per the caller (the boot path in NewManager). The fake HOME is
// set before NewManager so the background watch sees it.
func newDownloadsManager(t *testing.T, watchOnFirstRun bool) (*Manager, *store.Store, string) {
	t.Helper()
	downloads := fakeHomeWithDownloads(t, true)
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cfg := config.Config{
		Version:                  "test",
		Port:                     freeTCPPort(t),
		CompatPort:               freeTCPPort(t),
		DataDir:                  dir,
		FFmpegPath:               "ffmpeg",
		FFprobePath:              "ffprobe",
		CastReceiver:             "CC1AD845",
		WatchDownloadsOnFirstRun: watchOnFirstRun,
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
	return mgr, st, downloads
}

// waitDownloadsRoot polls the manager's library until Downloads appears (the
// watch runs in a background goroutine) or fails the test.
func waitDownloadsRoot(t *testing.T, mgr *Manager, downloads string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		infos, err := mgr.lib.WatchedDirectoryInfos()
		if err != nil {
			t.Fatalf("WatchedDirectoryInfos: %v", err)
		}
		if len(infos) == 1 && infos[0].Path == downloads {
			if infos[0].MinDuration != store.DefaultMinDuration {
				t.Fatalf("Downloads minimum = %d, want the default %d", infos[0].MinDuration, store.DefaultMinDuration)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Downloads was not watched on first run: %+v", infos)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestManagerWatchesDownloadsOnFirstRun: the real boot path (NewManager with
// WatchDownloadsOnFirstRun) watches ~/Downloads at the default minimum.
func TestManagerWatchesDownloadsOnFirstRun(t *testing.T) {
	mgr, _, downloads := newDownloadsManager(t, true)
	waitDownloadsRoot(t, mgr, downloads)
}

// TestManagerSkipsDownloadsWhenDisabled: with the flag off (UPCAST_WATCH_
// DOWNLOADS=0 → config.WatchDownloadsOnFirstRun=false) no root is added.
func TestManagerSkipsDownloadsWhenDisabled(t *testing.T) {
	mgr, _, _ := newDownloadsManager(t, false)
	infos, err := mgr.lib.WatchedDirectoryInfos()
	if err != nil {
		t.Fatalf("WatchedDirectoryInfos: %v", err)
	}
	if len(infos) != 0 {
		t.Fatalf("watched roots with the watch disabled: %+v", infos)
	}
}
