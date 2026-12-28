package library

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// isShort classifies a fixture file by basename so the stub prober can return a
// deterministic duration without touching ffprobe or real media.
func isShort(path string) bool {
	return strings.Contains(strings.ToLower(filepath.Base(path)), "short")
}

// TestDurationFilterExcludesShortVideos: a video shorter than its watched
// root's minimum builds no library doc; a video at/above the minimum does.
func TestDurationFilterExcludesShortVideos(t *testing.T) {
	f := newScannerFixture(t)
	f.scanner.SetDurationProber(func(path string) float64 {
		if isShort(path) {
			return 60 // 1 min  < 300 default
		}
		return 1800 // 30 min >= 300 default
	})
	short := f.writeFile("Movies/Short.Clip.2020.mkv")
	long := f.writeFile("Movies/Long.Movie.2020.mkv")
	f.scan() // AddDirectory → default minimum (300s)

	if _, ok := f.findDoc(short); ok {
		t.Fatal("sub-minimum video was imported")
	}
	if _, ok := f.findDoc(long); !ok {
		t.Fatal("above-minimum video was not imported")
	}
}

// TestDurationFilterZeroMinimumImportsAll: a minimum of 0 disables the filter.
func TestDurationFilterZeroMinimumImportsAll(t *testing.T) {
	f := newScannerFixture(t)
	probed := int32(0)
	f.scanner.SetDurationProber(func(path string) float64 {
		atomic.AddInt32(&probed, 1)
		return 5 // way under any real minimum
	})
	clip := f.writeFile("Movies/Tiny.Clip.2020.mkv")
	if err := f.library.AddDirectoryWithMinDuration(f.root, 0); err != nil {
		t.Fatal(err)
	}
	f.waitReady()
	if _, ok := f.findDoc(clip); !ok {
		t.Fatal("minimum 0 should import everything")
	}
	// With no minimum the filter never probes.
	if n := atomic.LoadInt32(&probed); n != 0 {
		t.Fatalf("prober called %d times with minimum 0, want 0", n)
	}
}

// TestDurationFilterCachingAvoidsReprobe: the probed duration is cached on the
// file record and reused until the file's mtime/size change.
func TestDurationFilterCachingAvoidsReprobe(t *testing.T) {
	f := newScannerFixture(t)
	var calls int32
	f.scanner.SetDurationProber(func(path string) float64 {
		atomic.AddInt32(&calls, 1)
		return 1800
	})
	p := f.writeFile("Movies/Long.Movie.2020.mkv")
	f.scan() // probes once (cache miss)
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("initial probe count = %d, want 1", n)
	}
	// A second filter check hits the cache - no new probe.
	if !f.scanner.PassesDurationFilter(p) {
		t.Fatal("cached long video should pass")
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("cache hit re-probed: count = %d, want 1", n)
	}
	// Changing the file's mtime invalidates the cache → one re-probe.
	future := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}
	f.scanner.PassesDurationFilter(p)
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("mtime change should re-probe: count = %d, want 2", n)
	}
}

// TestSetMinDurationRefilters: raising the minimum drops now-short imported
// videos; lowering it re-imports the ones that qualify again - no remove/re-add.
func TestSetMinDurationRefilters(t *testing.T) {
	f := newScannerFixture(t)
	f.scanner.SetDurationProber(func(path string) float64 {
		if isShort(path) {
			return 300 // 5 min
		}
		return 1800 // 30 min
	})
	short := f.writeFile("Movies/Short.Thing.2020.mkv")
	long := f.writeFile("Movies/Long.Thing.2020.mkv")

	// Start permissive: both import (300 ≥ 60, 1800 ≥ 60).
	if err := f.library.AddDirectoryWithMinDuration(f.root, 60); err != nil {
		t.Fatal(err)
	}
	f.waitReady()
	if _, ok := f.findDoc(short); !ok {
		t.Fatal("short missing at minimum 60")
	}
	if _, ok := f.findDoc(long); !ok {
		t.Fatal("long missing at minimum 60")
	}

	// Raise to 900: the 5-minute clip drops, the 30-minute movie stays.
	if err := f.library.SetMinDuration(f.root, 900); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.findDoc(short); ok {
		t.Fatal("short not dropped after raising the minimum")
	}
	if _, ok := f.findDoc(long); !ok {
		t.Fatal("long dropped by mistake after raising the minimum")
	}

	// Lower back to 60: the clip is re-imported.
	if err := f.library.SetMinDuration(f.root, 60); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.findDoc(short); !ok {
		t.Fatal("short not re-imported after lowering the minimum")
	}
}

// TestWatchedDirectoryInfos reports each root's minimum (default when unset).
func TestWatchedDirectoryInfos(t *testing.T) {
	f := newScannerFixture(t)
	sub := filepath.Join(f.root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.library.AddDirectory(f.root); err != nil { // no explicit minimum
		t.Fatal(err)
	}
	f.waitReady()
	infos, err := f.library.WatchedDirectoryInfos()
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].Path != f.root {
		t.Fatalf("infos = %v", infos)
	}
	if infos[0].MinDuration != 300 {
		t.Fatalf("default minimum = %d, want 300", infos[0].MinDuration)
	}
}

// TestMinDurationForPathNestedRoots: a file under a child watched root uses the
// CHILD's minimum, not the parent's. addDirectory refuses containment (adding a
// parent replaces the child), so nested roots only coexist through store data
// that predates the API - MinDurationForPath must still resolve the deepest
// containing root.
func TestMinDurationForPathNestedRoots(t *testing.T) {
	f := newScannerFixture(t)
	dirs, _ := f.store.ScannerCollections()
	parent := filepath.Join(f.root, "parent")
	child := filepath.Join(parent, "child")
	// The watched-root directories must exist on disk: the scanner's periodic
	// rescan prunes any watched root whose directory has disappeared, and pruning
	// the parent also drops the nested child root (its path is under the parent).
	// Without the real directories that background scan races the assertions -
	// harmless on Linux but flaky on macOS and a hard failure on Windows.
	// Creating child creates parent too.
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	// Insert both root records directly (addDirectory would refuse the nesting).
	for _, r := range []struct {
		path string
		min  int
	}{{parent, 900}, {child, 120}} {
		if _, err := dirs.Insert(store.Doc{
			"path": r.path, "isRootDirectory": true, "priority": 0, "minDuration": r.min,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Files under the child resolve to the child's minimum...
	if got := f.scanner.MinDurationForPath(filepath.Join(child, "Clip.2020.mkv")); got != 120 {
		t.Fatalf("child-rooted path resolved to %d, want 120 (the child's minimum)", got)
	}
	// ...while files under the parent but outside the child use the parent's.
	if got := f.scanner.MinDurationForPath(filepath.Join(parent, "Movie.2020.mkv")); got != 900 {
		t.Fatalf("parent-rooted path resolved to %d, want 900 (the parent's minimum)", got)
	}
	// A path under no watched root has no minimum (always passes).
	if got := f.scanner.MinDurationForPath(filepath.Join(f.root, "elsewhere", "x.mkv")); got != 0 {
		t.Fatalf("unwatched path resolved to %d, want 0", got)
	}
}
