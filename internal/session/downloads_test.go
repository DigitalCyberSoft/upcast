package session

// downloads_test.go - audit test for the TCC-aware first-run ~/Downloads
// watch (issue #7): a macOS permission denial must be SURFACED (the
// DOWNLOADS_TCC_DENIED flag is set so /status can nudge the user) and must
// NOT burn the one-shot DOWNLOADS_FOLDER_ADDED migration flag - otherwise a
// user who grants access after the denial never gets the Downloads watch.

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// newDownloadsEnv builds a store + library the same way NewManager does, so
// addDownloadsFolder runs against the real persistence and the real library
// add path.
func newDownloadsEnv(t *testing.T) (*store.Store, *library.MediaLibrary) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	dirs, files := st.ScannerCollections()
	scanner := library.NewFileScanner(dirs, files, st.Settings())
	lib := library.NewMediaLibrary(scanner, st.Library(), st.Devices())
	t.Cleanup(func() { lib.Close() })
	return st, lib
}

func TestAddDownloadsFolderDenialClassification(t *testing.T) {
	// Point HOME at a temp dir so ~/Downloads lives inside the test sandbox.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads this on Windows
	downloads := filepath.Join(home, "Downloads")

	t.Run("permission denied on stat", func(t *testing.T) {
		st, lib := newDownloadsEnv(t)
		// os.Stat of ~/Downloads trips TCC on macOS; simulate the denial.
		res := addDownloadsFolder(st, lib, func(string) (os.FileInfo, error) {
			return nil, fs.ErrPermission
		})
		if res != downloadsDenied {
			t.Fatalf("result = %v, want downloadsDenied", res)
		}
		if v, err := st.Settings().Get(store.KeyDownloadsFolderAdded); err != nil || v == true {
			t.Errorf("DOWNLOADS_FOLDER_ADDED = %v (err %v), want unset - the one-shot flag must not burn on a denial", v, err)
		}
		if v, err := st.Settings().Get(store.KeyDownloadsTCCDenied); err != nil || v != true {
			t.Errorf("DOWNLOADS_TCC_DENIED = %v (err %v), want true", v, err)
		}
	})

	t.Run("folder absent", func(t *testing.T) {
		st, lib := newDownloadsEnv(t)
		res := addDownloadsFolder(st, lib, func(string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		})
		if res != downloadsMissing {
			t.Fatalf("result = %v, want downloadsMissing", res)
		}
		if v, _ := st.Settings().Get(store.KeyDownloadsFolderAdded); v == true {
			t.Error("DOWNLOADS_FOLDER_ADDED set, want unset when the folder is absent")
		}
		if v, _ := st.Settings().Get(store.KeyDownloadsTCCDenied); v == true {
			t.Error("DOWNLOADS_TCC_DENIED set, want unset when the folder is absent (that is not a denial)")
		}
	})

	t.Run("already migrated", func(t *testing.T) {
		st, lib := newDownloadsEnv(t)
		if err := st.Settings().Set(store.KeyDownloadsFolderAdded, true); err != nil {
			t.Fatal(err)
		}
		if res := addDownloadsFolder(st, lib, os.Stat); res != downloadsSkipped {
			t.Fatalf("result = %v, want downloadsSkipped", res)
		}
	})

	t.Run("success watches and clears a prior denial", func(t *testing.T) {
		st, lib := newDownloadsEnv(t)
		if err := os.MkdirAll(downloads, 0o755); err != nil {
			t.Fatal(err)
		}
		// A previously-recorded denial (user granted access in System
		// Settings since) must be cleared once the watch succeeds.
		if err := st.Settings().Set(store.KeyDownloadsTCCDenied, true); err != nil {
			t.Fatal(err)
		}
		res := addDownloadsFolder(st, lib, os.Stat)
		if res != downloadsAdded {
			t.Fatalf("result = %v, want downloadsAdded", res)
		}
		if v, err := st.Settings().Get(store.KeyDownloadsFolderAdded); err != nil || v != true {
			t.Errorf("DOWNLOADS_FOLDER_ADDED = %v (err %v), want true after success", v, err)
		}
		if v, err := st.Settings().Get(store.KeyDownloadsTCCDenied); err != nil || v == true {
			t.Errorf("DOWNLOADS_TCC_DENIED = %v (err %v), want false after success", v, err)
		}
		dirs, err := lib.GetWatchedDirectories()
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range dirs {
			if d == downloads {
				return // watched - the assertion of this subtest
			}
		}
		t.Errorf("~/Downloads (%s) not among watched directories %v", downloads, dirs)
	})
}
