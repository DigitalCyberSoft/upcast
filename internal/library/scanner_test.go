package library

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// scannerFixture builds a real temp-dir media library with the store,
// scanner, library DB and change journal wired together (modules 31/32/33/43).
type scannerFixture struct {
	t       *testing.T
	store   *store.Store
	scanner *FileScanner
	library *MediaLibrary
	root    string
	busyEv  int32
	readyEv int32

	// evMu guards the event slices: with live deltas (issue #38) some events
	// fire from the watcher / move-pairing timer goroutines, so the test
	// harness must not read them unsynchronized.
	evMu     sync.Mutex
	added    []store.Doc
	removed  []string
	dirsGone []string
}

// addedEvents / removedEvents / dirsGoneEvents are lock-protected reads of
// the recorded media events.
func (f *scannerFixture) addedEvents() []store.Doc {
	f.evMu.Lock()
	defer f.evMu.Unlock()
	return append([]store.Doc{}, f.added...)
}

func (f *scannerFixture) removedEvents() []string {
	f.evMu.Lock()
	defer f.evMu.Unlock()
	return append([]string{}, f.removed...)
}

func (f *scannerFixture) dirsGoneEvents() []string {
	f.evMu.Lock()
	defer f.evMu.Unlock()
	return append([]string{}, f.dirsGone...)
}

func newScannerFixture(t *testing.T) *scannerFixture {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	dirs, files := st.ScannerCollections()
	scanner := NewFileScanner(dirs, files, st.Settings())
	// The fixture media are tiny stub files, not real videos; use a stub
	// duration prober (well above any minimum) so scans neither shell out to
	// ffprobe nor depend on it. Duration-filter tests override this.
	scanner.SetDurationProber(func(string) float64 { return 36000 })
	t.Cleanup(scanner.Close)
	ml := NewMediaLibrary(scanner, st.Library(), st.Devices())
	t.Cleanup(ml.Close)

	// The fixture root must NOT live under /tmp, /etc, /usr, ... - module 33
	// excludes those by design. Use a small scratch tree in the home dir
	// (base/root) so that adding the PARENT as a watched dir stays small.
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

	f := &scannerFixture{t: t, store: st, scanner: scanner, library: ml, root: root}
	ml.OnMediaAdded(func(doc store.Doc) {
		f.evMu.Lock()
		f.added = append(f.added, doc)
		f.evMu.Unlock()
	})
	ml.OnMediaRemoved(func(p string) {
		f.evMu.Lock()
		f.removed = append(f.removed, p)
		f.evMu.Unlock()
	})
	ml.OnDirectoryRemoved(func(p string) {
		f.evMu.Lock()
		f.dirsGone = append(f.dirsGone, p)
		f.evMu.Unlock()
	})
	ml.OnBusy(func() { atomic.AddInt32(&f.busyEv, 1) })
	ml.OnReady(func() { atomic.AddInt32(&f.readyEv, 1) })
	// NewMediaLibrary calls scanner.Start(), which schedules an immediate
	// auto-scan on a timer goroutine (time.AfterFunc). Wait for that boot scan
	// to actually finish so tests start quiescent.
	f.waitBootScan()
	return f
}

// waitReady blocks until the scanner is idle (scan timers and the busy
// flag are on the timer goroutine, mirroring the original's event loop).
// It is used after a *synchronous* caller-driven scan (AddDirectory /
// ScanByPriority run inline on the calling goroutine), so by the time it
// runs the busy flag has already been cleared and this returns promptly.
func (f *scannerFixture) waitReady() {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for f.scanner.IsBusy() {
		if time.Now().After(deadline) {
			f.t.Fatal("scanner never became ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitBootScan blocks until the constructor's ASYNCHRONOUS auto-scan has run
// to completion - not merely "has not started yet". Start() arms the boot scan
// with time.AfterFunc, so there is a window between arming the timer and the
// scan flipping the busy flag during which IsBusy() reads false; polling
// IsBusy() alone (as waitReady does) can therefore return before the boot scan
// even begins and let it fire mid-test - resetting the ScanProgress counters
// and racing the LAST_FILE_SYSTEM_SCAN_TIMES write (both observed as flakes on
// slower CI runners). The boot scan is a ScanByPriority whose completeScan
// stamps lastScanTimes (0 on a fresh store), so a nonzero LastScanTime is an
// idempotent "boot scan done" signal that, unlike a READY event, cannot be
// missed if the scan completes before we start waiting.
func (f *scannerFixture) waitBootScan() {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for f.scanner.LastScanTime() == 0 || f.scanner.IsBusy() {
		if time.Now().After(deadline) {
			f.t.Fatal("boot scan never completed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// writeFile creates a file inside the fixture root and returns its path.
func (f *scannerFixture) writeFile(rel string) string {
	f.t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("media"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// scan runs a full scan of the watched root (AddDirectory may defer the
// scan to the READY event when the auto-scan timer is busy; wait for it).
func (f *scannerFixture) scan() {
	f.t.Helper()
	if err := f.library.AddDirectory(f.root); err != nil {
		f.t.Fatal(err)
	}
	f.waitReady()
}

// rescanAll runs a full-priority scan (module 33 scanByPriority re-walks
// every tracked directory; ScanDirectory only walks new subdirectories).
func (f *scannerFixture) rescanAll() {
	f.t.Helper()
	err := f.library.ScanByPriority("")
	for end := time.Now().Add(10 * time.Second); err == ErrBusy && time.Now().Before(end); err = f.library.ScanByPriority("") {
		time.Sleep(5 * time.Millisecond) // the live watcher is reading a folder
	}
	if err != nil {
		f.t.Fatal(err)
	}
	f.waitReady()
}

// journal returns the flushed device changes.
func (f *scannerFixture) journal() []store.DeviceChange {
	f.t.Helper()
	if err := f.store.Devices().Flush(); err != nil {
		f.t.Fatal(err)
	}
	// the journal needs a device with needsRefresh=false to persist
	changes, err := f.store.Devices().GetDeviceChanges("test-device")
	if err != nil {
		f.t.Fatal(err)
	}
	return changes
}

// findDoc returns the library doc with the given path.
func (f *scannerFixture) findDoc(path string) (store.Doc, bool) {
	f.t.Helper()
	list, err := f.store.Library().GetLibraryList()
	if err != nil {
		f.t.Fatal(err)
	}
	for _, d := range list {
		if d.GetString("path") == path {
			return d, true
		}
	}
	return nil, false
}

// waitForRemoved blocks until the library doc for path is gone. Deletions
// land up to movePairWindow after their scan: the removal is held back for
// move pairing (issue #38) before the DELETED journal entry fires.
// waitForRemoved waits for the doc to leave the store AND for its
// MEDIA_REMOVED event: onFileRemoved deletes the doc before it emits, so the
// doc alone being gone does not mean listeners have heard.
func (f *scannerFixture) waitForRemoved(path string) {
	f.t.Helper()
	deadline := time.Now().Add(movePairWindow + 3*time.Second)
	for time.Now().Before(deadline) {
		if _, ok := f.findDoc(path); !ok {
			for _, p := range f.removedEvents() {
				if p == path {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, still := f.findDoc(path)
	f.t.Fatalf("doc %s not removed with its MEDIA_REMOVED event (doc still stored: %v, events: %v)", path, still, f.removedEvents())
}

func TestScannerProducesLibraryDocsAndChanges(t *testing.T) {
	f := newScannerFixture(t)
	if err := f.store.Devices().AddDevice("test-device"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Devices().SetDeviceNeedsRefresh("test-device", false); err != nil {
		t.Fatal(err)
	}

	tv := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.720p.mkv")
	tv2 := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E02.720p.mkv")
	movie := f.writeFile("Movies/Inception (2010)/Inception.2010.1080p.mkv")
	sub := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.english.srt")
	f.writeFile("TV Shows/Breaking Bad/Season 1/sample.mkv") // ignored
	f.writeFile("Movies/Inception (2010)/poster.jpg")        // not a media ext
	f.writeFile("TV Shows/Breaking Bad/Season 1/readme.txt") // not a media ext
	f.writeFile("movies-2020/Movie.2020.mkv")

	f.scan()

	// library docs (module 32 doc shapes)
	if d, ok := f.findDoc(tv); !ok {
		t.Fatal("tv doc missing")
	} else {
		if d.GetString("type") != "show" || d.GetString("series") != "Breaking Bad" ||
			d.GetString("normalizedName") != "breakingbad" || d.GetString("season") != "01" {
			t.Fatalf("tv doc: %v", d)
		}
		eps := d["episodes"].([]interface{})
		if len(eps) != 1 || eps[0] != "01" {
			t.Fatalf("episodes: %v", eps)
		}
	}
	if _, ok := f.findDoc(tv2); !ok {
		t.Fatal("tv2 doc missing")
	}
	if d, ok := f.findDoc(movie); !ok {
		t.Fatal("movie doc missing")
	} else if d.GetString("type") != "movie" || d.GetString("title") != "Inception" || d.GetString("year") != "2010" {
		t.Fatalf("movie doc: %v", d)
	}
	// subtitles live in their own collection (module 43: GetLibraryList
	// concatenates movies + episodes only)
	if d, err := f.store.Collection(store.CollSubtitles).FindOne(store.Query{"path": sub}); err != nil || d == nil {
		t.Fatalf("subtitle doc: %v %v", d, err)
	}
	if _, ok := f.findDoc(filepath.Join(f.root, "TV Shows/Breaking Bad/Season 1/sample.mkv")); ok {
		t.Fatal("sample file was added to the library")
	}

	// watched directories
	dirs, err := f.library.GetWatchedDirectories()
	if err != nil || len(dirs) != 1 || dirs[0] != f.root {
		t.Fatalf("watched dirs: %v %v", dirs, err)
	}

	// events
	if added := f.addedEvents(); len(added) != 4 { // 2 shows + 1 movie + ... subtitle has no MEDIA_ADDED event
		t.Fatalf("MEDIA_ADDED events = %d, want 4", len(added))
	}
	if atomic.LoadInt32(&f.busyEv) < 1 || atomic.LoadInt32(&f.readyEv) < 1 {
		t.Fatalf("busy=%d ready=%d", f.busyEv, f.readyEv)
	}

	// change journal: CREATED entries with the media docs
	changes := f.journal()
	created := 0
	for _, c := range changes {
		if c.ChangeType != string(store.ChangeTypeCreated) {
			t.Fatalf("unexpected change type: %+v", c)
		}
		if doc, ok := c.Document.(map[string]interface{}); ok {
			if doc["path"] == tv {
				created++
			}
		} else {
			t.Fatalf("CREATED document should be a doc, got %T", c.Document)
		}
	}
	if created != 1 {
		t.Fatalf("created entries for tv = %d", created)
	}
	dev, _, _ := f.store.Devices().GetDevice("test-device")
	if dev.TotalChangeCount != int64(len(changes)) {
		t.Fatalf("totalChangeCount = %d, want %d", dev.TotalChangeCount, len(changes))
	}
}

func TestScannerDeletions(t *testing.T) {
	f := newScannerFixture(t)
	if err := f.store.Devices().AddDevice("test-device"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Devices().SetDeviceNeedsRefresh("test-device", false); err != nil {
		t.Fatal(err)
	}

	tv := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.mkv")
	gone := f.writeFile("TV Shows/Game of Thrones/Season 3/Game.of.Thrones.S03E04.mkv")
	movie := f.writeFile("Movies/Inception (2010)/Inception.2010.mkv")
	f.scan()

	if _, ok := f.findDoc(tv); !ok {
		t.Fatal("setup failed")
	}

	// delete a single file, rescan the root. The removal is held back for
	// move pairing (issue #38), so wait for it.
	if err := os.Remove(tv); err != nil {
		t.Fatal(err)
	}
	f.rescanAll()
	f.waitForRemoved(tv)
	if removed := f.removedEvents(); len(removed) == 0 || removed[len(removed)-1] != tv {
		t.Fatalf("MEDIA_REMOVED events: %v", removed)
	}

	// remove an entire directory, rescan
	if err := os.RemoveAll(filepath.Dir(gone)); err != nil {
		t.Fatal(err)
	}
	f.rescanAll()
	if _, ok := f.findDoc(gone); ok {
		t.Fatal("dir-deleted doc still in library")
	}
	if dirsGone := f.dirsGoneEvents(); len(dirsGone) == 0 || dirsGone[len(dirsGone)-1] != filepath.Dir(gone) {
		t.Fatalf("DIRECTORY_REMOVED events: %v", dirsGone)
	}

	// journal has DELETED for the file and DELETED_DIRECTORY for the dir
	changes := f.journal()
	var deleted, deletedDir bool
	for _, c := range changes {
		switch c.ChangeType {
		case string(store.ChangeTypeDeleted):
			if p, ok := c.Document.(string); ok && p == tv {
				deleted = true
			}
		case string(store.ChangeTypeDeletedDirectory):
			if p, ok := c.Document.(string); ok && p == filepath.Dir(gone) {
				deletedDir = true
			}
		}
	}
	if !deleted {
		t.Fatal("no DELETED journal entry")
	}
	if !deletedDir {
		t.Fatal("no DELETED_DIRECTORY journal entry")
	}

	// movie untouched
	if _, ok := f.findDoc(movie); !ok {
		t.Fatal("movie doc removed by accident")
	}
}

func TestScannerRescanIsIdempotent(t *testing.T) {
	f := newScannerFixture(t)
	f.writeFile("Movies/Movie.2020.mkv")
	f.scan()
	first := len(f.added)
	f.rescanAll()
	if len(f.added) != first {
		t.Fatalf("rescan added %d new docs", len(f.added)-first)
	}
	list, err := f.store.Library().GetLibraryList()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("library has %d docs after rescan", len(list))
	}
}

func TestScannerBusyAndInvalidParams(t *testing.T) {
	f := newScannerFixture(t)
	if err := f.library.ScanByPriority("NOT_A_PRIORITY"); err == nil {
		t.Fatal("invalid priority accepted")
	}
	if err := f.library.ScanByPriority(""); err != nil {
		t.Fatalf("empty priority (UNLIKELY) failed: %v", err)
	}
	// priorities land in the dirs collection (module 33 sb)
	dirs, err := f.store.Collection(store.CollFSScanDirs).Find(store.Query{"isRootDirectory": false})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if d.GetFloat("priority") < 0 || d.GetFloat("priority") > 3 {
			t.Fatalf("priority out of range: %v", d)
		}
	}
}

func TestScannerSkipsPartialDownloads(t *testing.T) {
	f := newScannerFixture(t)
	// an old .part file (mtime > 24h) is skipped (module 33 _isPartialFile)
	old := f.writeFile("Downloads/movie.mkv.part")
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	f.scan()
	if _, ok := f.findDoc(old); ok {
		t.Fatal("old part file added")
	}
}

func TestScannerPartialDownloadCompletesOnRename(t *testing.T) {
	f := newScannerFixture(t)
	// a fresh .part file is treated as an in-progress download: skipped and
	// watched; renaming it to its final name completes it and the rescan
	// adds the file (module 33/34 flow).
	part := f.writeFile("Downloads/movie.mkv.part")
	f.scan()
	if _, ok := f.findDoc(strings.TrimSuffix(part, ".part")); ok {
		t.Fatal("in-progress part file added")
	}
	done := strings.TrimSuffix(part, ".part")
	if err := os.Rename(part, done); err != nil {
		t.Fatal(err)
	}
	// wait for the watcher's completion + rescan
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := f.findDoc(done); ok {
			return // success
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("renamed download never appeared in the library")
}

func TestScannerNestedAndRemovedWatchedDirs(t *testing.T) {
	f := newScannerFixture(t)
	sub := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.mkv")
	f.scan()
	if added := f.addedEvents(); len(added) != 1 {
		t.Fatalf("added %d", len(added))
	}
	// adding a parent of an existing watched root replaces it (module 33 addDirectory)
	parent := filepath.Dir(f.root)
	if err := f.library.AddDirectory(parent); err != nil {
		t.Fatal(err)
	}
	dirs, _ := f.library.GetWatchedDirectories()
	if len(dirs) != 1 || dirs[0] != parent {
		t.Fatalf("after parent add: %v", dirs)
	}
	// removing the watched root drops its tracked files (module 33 removeDirectory)
	if err := f.library.RemoveDirectory(parent); err != nil {
		t.Fatal(err)
	}
	dirs, _ = f.library.GetWatchedDirectories()
	if len(dirs) != 0 {
		t.Fatalf("dirs after remove: %v", dirs)
	}
	if _, ok := f.findDoc(sub); ok {
		t.Fatal("doc survives unwatch")
	}
	changes := f.journal()
	// journal is empty: no device registered, so changes are dropped (module 31)
	if len(changes) != 0 {
		t.Fatalf("unexpected changes: %v", changes)
	}
}

func TestScannerExcludesHiddenAndSystemDirs(t *testing.T) {
	f := newScannerFixture(t)
	f.writeFile(".hidden/Secret.Movie.2020.mkv")
	f.writeFile("node_modules/pkg/x.mkv")
	f.scan()
	list, err := f.store.Library().GetLibraryList()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("hidden/system files scanned: %v", list)
	}
}

func TestScannerSubtitleQueries(t *testing.T) {
	f := newScannerFixture(t)
	f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.mkv")
	sub := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.english.srt")
	f.writeFile("TV Shows/Breaking Bad/Season 1/subs/inception.srt")
	f.scan()

	paths, err := f.library.GetSubtitlesByFilename("Breaking.Bad.S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != sub {
		t.Fatalf("by filename: %v", paths)
	}
	paths, err = f.library.GetSubtitlesInFolder(filepath.Dir(sub))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != sub {
		t.Fatalf("in folder: %v", paths)
	}
	// module 32 getSubtitlesByPath style: filename + folder + subs + subtitles
	paths, _ = f.library.GetSubtitlesByFilename("Breaking.Bad.S01E01.mkv")
	subs, _ := f.library.GetSubtitlesInFolder(filepath.Dir(sub))
	subs2, _ := f.library.GetSubtitlesInFolder(filepath.Join(filepath.Dir(sub), "subs"))
	all := append(append(paths, subs...), subs2...)
	if len(all) != 3 {
		t.Fatalf("combined subtitle search: %v", all)
	}
}

func TestScannerGetNextEpisode(t *testing.T) {
	f := newScannerFixture(t)
	f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.mkv")
	ep2 := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E02.mkv")
	ep3 := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E03.mkv")
	f.scan()

	next, found, err := f.library.GetNextEpisodeByPath(ep2)
	if err != nil || !found {
		t.Fatalf("next: %v %v", found, err)
	}
	if next.GetString("path") != ep3 {
		t.Fatalf("next = %v, want %v", next.GetString("path"), ep3)
	}
	if _, found, _ := f.library.GetNextEpisodeByPath(ep3); found {
		t.Fatal("last episode has a next")
	}
}

// TestScannerGroupsEpisodesNumericOrder is the #15 close-out integration
// check: scanning a fixture tree with modern multi-token release names (real
// ~/Downloads names from #35) must group every episode under ONE series
// (normalizedName) and order next-episode continuation NUMERICALLY across
// seasons. The docs asserted here are exactly what the keystone /library
// endpoint serves (GetLibraryList + GetNextEpisodeByPath; the passthrough
// shape is pinned by TestLibraryFullSync in internal/keystone).
func TestScannerGroupsEpisodesNumericOrder(t *testing.T) {
	f := newScannerFixture(t)
	// Unpadded seasons (27/28) from modern streaming releases; folder names
	// are irrelevant to grouping - the filename parse decides.
	s27 := f.writeFile("TV Shows/South Park/south.park.s27e04.1080p.web.h264-successfulcrab.mkv")
	s28 := f.writeFile("TV Shows/South Park/South.Park.S28E02.1080p.WEB.h264-EDITH.mkv")
	f.scan()

	// One series, grouped: both episodes land under the same normalizedName
	// with the correct season/episode numbers.
	docs := map[string]store.Doc{}
	for _, p := range []string{s27, s28} {
		d, ok := f.findDoc(p)
		if !ok {
			t.Fatalf("doc missing for %s", p)
		}
		if d.GetString("type") != "show" || d.GetString("series") != "South Park" ||
			d.GetString("normalizedName") != "southpark" {
			t.Fatalf("doc not grouped under series: %v", d)
		}
		docs[p] = d
	}
	if got := docs[s27].GetString("season"); got != "27" {
		t.Fatalf("s27 season = %q, want 27", got)
	}
	if got := docs[s27]["episodes"].([]interface{}); len(got) != 1 || got[0] != "04" {
		t.Fatalf("s27 episodes = %v, want [04]", got)
	}
	if got := docs[s28].GetString("season"); got != "28" {
		t.Fatalf("s28 season = %q, want 28", got)
	}
	if got := docs[s28]["episodes"].([]interface{}); len(got) != 1 || got[0] != "02" {
		t.Fatalf("s28 episodes = %v, want [02]", got)
	}

	// Numeric continuation: S27E04 -> S28E02. The unpadded-token pitfall
	// ("E10" sorting next to "E1") is pinned by
	// store.TestGetNextEpisodeByPath_NumericSingleSeason; this adds the
	// cross-season hop through the real scan pipeline.
	next, found, err := f.library.GetNextEpisodeByPath(s27)
	if err != nil || !found {
		t.Fatalf("next after s27e04: found=%v err=%v", found, err)
	}
	if next.GetString("path") != s28 {
		t.Fatalf("next after s27e04 = %q, want %q", next.GetString("path"), s28)
	}
	if _, found, _ := f.library.GetNextEpisodeByPath(s28); found {
		t.Fatal("S28E02 (last episode of the last season) must have no next")
	}
}

// TestScannerHideByPath is issue 34's durable-hide core: HideByPath must
// remove the live doc NOW (not just flag it), record the hide in the durable
// list (path + basename+size signature), emit a DELETED journal entry so
// already-synced remote devices drop the clip on their next incremental
// sync, and keep the clip out of recent downloads and every subsequent scan.
func TestScannerHideByPath(t *testing.T) {
	f := newScannerFixture(t)
	// The journal needs a paired device with needsRefresh=false to persist.
	if err := f.store.Devices().AddDevice("test-device"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Devices().SetDeviceNeedsRefresh("test-device", false); err != nil {
		t.Fatal(err)
	}
	tv := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.mkv")
	f.scan()
	if err := f.library.HideByPath(tv); err != nil {
		t.Fatal(err)
	}
	// The live doc is removed immediately.
	if _, ok := f.findDoc(tv); ok {
		t.Fatal("hidden doc still in library")
	}
	// The durable hide list holds it (exact path and the signature leg).
	if !f.store.Library().IsHidden(tv, 0) || !f.library.isHiddenPath(tv) {
		t.Fatal("path not on the durable hide list")
	}
	// A DELETED journal entry reaches already-synced devices.
	changes := f.journal()
	found := false
	for _, c := range changes {
		if c.ChangeType == string(store.ChangeTypeDeleted) && c.Document == tv {
			found = true
		}
	}
	if !found {
		t.Fatalf("no DELETED journal entry for %s in %+v", tv, changes)
	}
	// Hidden files are excluded from recent downloads.
	recent, err := f.library.GetRecentDownloads()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recent {
		if r.GetString("path") == tv {
			t.Fatal("hidden file in recent downloads")
		}
	}
	// A rescan must not resurrect it (the fs_files record is still tracked,
	// and the import pipeline consults the hide list anyway).
	f.rescanAll()
	if _, ok := f.findDoc(tv); ok {
		t.Fatal("hidden doc resurrected by rescan")
	}
}

// TestScannerHideByPathSurvivesDeleteReAdd is issue 34's acceptance core:
// a hidden clip must stay hidden across the delete→re-add cycle the old
// per-doc hidden flag could not survive (the flag died with the doc). The
// file vanishes (torrent re-download), a scan drops its fs_files record,
// the file comes back - and the next scan must NOT re-import it.
func TestScannerHideByPathSurvivesDeleteReAdd(t *testing.T) {
	f := newScannerFixture(t)
	if err := f.store.Devices().AddDevice("test-device"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Devices().SetDeviceNeedsRefresh("test-device", false); err != nil {
		t.Fatal(err)
	}
	tv := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.mkv")
	f.scan()
	if err := f.library.HideByPath(tv); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.findDoc(tv); ok {
		t.Fatal("hidden doc still in library")
	}
	// The file disappears; a scan drops its fs_files record.
	if err := os.Remove(tv); err != nil {
		t.Fatal(err)
	}
	f.rescanAll()
	// The file is re-created at the same path (re-download).
	if err := os.WriteFile(tv, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.rescanAll()
	// Still hidden: the import pipeline (onFileAdded) consults the durable
	// list, so the fresh doc is never built.
	if _, ok := f.findDoc(tv); ok {
		t.Fatal("re-added hidden clip was re-imported")
	}
	if !f.library.isHiddenPath(tv) {
		t.Fatal("hide list entry lost")
	}
	// Unhide re-imports it (file exists, passes the (zero) duration filter).
	if err := f.library.UnhideByPath(tv); err != nil {
		t.Fatal(err)
	}
	d, ok := f.findDoc(tv)
	if !ok || d.GetString("path") != tv {
		t.Fatalf("unhidden doc not re-imported: %v %v", d, ok)
	}
	// Unhide emitted a CREATED journal entry so remote devices see it return.
	changes := f.journal()
	found := false
	for _, c := range changes {
		if c.ChangeType == string(store.ChangeTypeCreated) {
			if doc, ok := c.Document.(map[string]interface{}); ok {
				if doc["path"] == tv {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatalf("no CREATED journal entry for %s in %+v", tv, changes)
	}
}

// TestScannerHideSeasonEpisodesStayHidden covers issue 34's "hide a season /
// series" follow-up: the PWA hides a series or a whole season by putting EVERY
// episode path on the durable hide list (one HideByPath per episode, driven by
// the series-row and season-header eye-slash). All of them must leave the
// library at once, none may reappear on a later scan, and un-hiding brings the
// whole season back.
func TestScannerHideSeasonEpisodesStayHidden(t *testing.T) {
	f := newScannerFixture(t)
	eps := []string{
		f.writeFile("TV Shows/Lounge/Season 1/Lounge.S01E01.mkv"),
		f.writeFile("TV Shows/Lounge/Season 1/Lounge.S01E02.mkv"),
		f.writeFile("TV Shows/Lounge/Season 1/Lounge.S01E03.mkv"),
	}
	f.scan()
	for _, p := range eps {
		if _, ok := f.findDoc(p); !ok {
			t.Fatalf("episode %s not imported before hide", p)
		}
	}
	// Hide the whole season: one HideByPath per episode.
	for _, p := range eps {
		if err := f.library.HideByPath(p); err != nil {
			t.Fatal(err)
		}
	}
	// Every episode leaves the library immediately and lands on the hide list.
	for _, p := range eps {
		if _, ok := f.findDoc(p); ok {
			t.Fatalf("episode %s still in library after hide", p)
		}
		if !f.library.isHiddenPath(p) {
			t.Fatalf("episode %s not on the durable hide list", p)
		}
	}
	// A rescan must not resurrect any of them.
	f.rescanAll()
	for _, p := range eps {
		if _, ok := f.findDoc(p); ok {
			t.Fatalf("episode %s resurrected by rescan", p)
		}
	}
	// Un-hiding every episode brings the season back on the next scan.
	for _, p := range eps {
		if err := f.library.UnhideByPath(p); err != nil {
			t.Fatal(err)
		}
	}
	f.rescanAll()
	for _, p := range eps {
		if _, ok := f.findDoc(p); !ok {
			t.Fatalf("episode %s not restored after unhide", p)
		}
		if f.library.isHiddenPath(p) {
			t.Fatalf("episode %s still on hide list after unhide", p)
		}
	}
}

// TestScannerHideByPathSurvivesMove locks the signature leg: a hidden clip
// that is MOVED to another folder keeping its filename (same basename+size)
// must still be skipped by the next scan - the path leg misses, the
// basename+size signature catches it. Unhide is keyed by the path recorded
// in the hide list (what the Hidden-items view shows).
func TestScannerHideByPathSurvivesMove(t *testing.T) {
	f := newScannerFixture(t)
	tv := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.mkv")
	f.scan()
	if err := f.library.HideByPath(tv); err != nil {
		t.Fatal(err)
	}
	// Move the file to another folder, keeping its basename.
	dir2 := filepath.Join(f.root, "TV Shows/Breaking Bad/Season 2")
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dir2, "Breaking.Bad.S01E01.mkv")
	if err := os.Rename(tv, moved); err != nil {
		t.Fatal(err)
	}
	f.rescanAll()
	if _, ok := f.findDoc(moved); ok {
		t.Fatal("moved hidden clip was re-imported")
	}
	if !f.library.isHiddenPath(moved) {
		t.Fatal("signature leg did not match the moved file")
	}
	// Unhide by the RECORDED path (the original): the entry clears; the file
	// is gone from that path so nothing re-imports, and a later re-scan of
	// the moved file (delete→re-add) sees it is no longer hidden.
	if err := f.library.UnhideByPath(tv); err != nil {
		t.Fatal(err)
	}
	if f.library.isHiddenPath(moved) {
		t.Fatal("hide entry not cleared by unhide")
	}
	if err := os.Remove(moved); err != nil {
		t.Fatal(err)
	}
	f.rescanAll()
	if err := os.WriteFile(moved, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.rescanAll()
	if _, ok := f.findDoc(moved); !ok {
		t.Fatal("moved clip not re-imported after unhide + re-add")
	}
}

// TestScannerHideByPathRefilterRoot locks the min-duration interaction: a
// hidden clip must stay hidden even when a min-duration change re-filters
// the root (the #18 filter must never resurrect a hidden clip). The skip
// runs independent of PassesDurationFilter.
func TestScannerHideByPathRefilterRoot(t *testing.T) {
	f := newScannerFixture(t)
	tv := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.mkv")
	f.scan()
	if err := f.library.HideByPath(tv); err != nil {
		t.Fatal(err)
	}
	// Any min-duration change refilters the root (lowering it would
	// otherwise re-import everything above the new minimum).
	f.library.SetMinDuration(f.root, 0)
	f.waitReady()
	if _, ok := f.findDoc(tv); ok {
		t.Fatal("hidden clip resurrected by refilterRoot")
	}
}

// TestScannerHideByPathKeepsSubtitleScope locks issue 34's scope: hiding a
// clip never touches its sidecar subtitle.
func TestScannerHideByPathKeepsSubtitleScope(t *testing.T) {
	f := newScannerFixture(t)
	tv := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.mkv")
	sub := f.writeFile("TV Shows/Breaking Bad/Season 1/Breaking.Bad.S01E01.english.srt")
	f.scan()
	if err := f.library.HideByPath(tv); err != nil {
		t.Fatal(err)
	}
	subs, err := f.store.Library().GetSubtitlesByFilename("Breaking.Bad.S01E01.english.srt")
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) != 1 || subs[0] != sub {
		t.Fatalf("subtitle lost by hide: %v", subs)
	}
}

func TestScannerScanProgressAndLastScanTime(t *testing.T) {
	f := newScannerFixture(t)
	f.writeFile("Movies/Movie.2020.mkv")
	f.writeFile("TV Shows/Show/Season 1/Show.S01E01.mkv")
	f.scan()
	if !f.scanner.IsBusy() {
		// scan completed synchronously; counters should be populated
		prog := f.scanner.ScanProgress()
		if prog["totalFiles"].(int64) < 2 || prog["totalDirectories"].(int64) < 2 {
			t.Fatalf("scan progress: %v", prog)
		}
	}
	// lastScanTime setting persisted (module 33 rb writes LAST_FILE_SYSTEM_SCAN_TIMES)
	v, err := f.store.Settings().Get(store.KeyLastFileSystemScanTimes)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := v.(map[string]interface{}); !ok {
		t.Fatalf("scan times: %T", v)
	} else if m["VERY_LIKELY"].(float64) == 0 && m["UNLIKELY"].(float64) == 0 {
		t.Fatalf("scan times not updated: %v", m)
	}
}

// TestScannerRestartPopulatesLibrary reproduces the deployed "library not
// updating after a restart / rescan" bug and guards its fix.
//
// The deployed wiring (session.NewManager) builds the scanner and THEN the
// MediaLibrary, which subscribes to the scanner's FILE_ADDED event. On a
// restart the scanner's dirs collection already holds a watched root and the
// files collection is empty, so the boot auto-scan walks that root and, for
// every file, inserts a row into the files collection ("known") and emits
// FILE_ADDED. If that boot scan runs before FILE_ADDED is subscribed, the
// emits go nowhere: no movie/show docs are ever built, yet the files are now
// marked "known", so every later /rescan skips them (diffAndIndex only emits
// for files it hasn't seen). The library stays permanently empty.
//
// Root cause: NewFileScanner used to schedule the boot scan in its
// constructor, before NewMediaLibrary could wire OnFileAdded. The fix moves
// the initial scheduling into FileScanner.Start(), which NewMediaLibrary calls
// after subscribing - so the boot scan can never outrun the consumer.
//
// The existing scanner tests miss this because their fixture starts with an
// empty dirs collection (no watched root exists at construction time, so the
// boot scan walks nothing).
func TestScannerRestartPopulatesLibrary(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	// A media directory with real, non-sparse, aged files (so nothing is
	// treated as an in-progress download). Under $HOME because module 33
	// excludes /tmp etc.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(home, ".upcast-restart-test-"+fmt.Sprintf("%d", time.Now().UnixNano()))
	media := filepath.Join(base, "media")
	if err := os.MkdirAll(media, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	names := []string{
		"Blade Runner (1982).mkv",
		"Inception (2010).mp4",
		"Breaking.Bad.S01E01.720p.mkv",
		"The Matrix (1999).mkv",
	}
	aged := time.Now().Add(-6 * time.Hour)
	for _, n := range names {
		p := filepath.Join(media, n)
		if err := os.WriteFile(p, []byte("non-sparse media bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, aged, aged); err != nil {
			t.Fatal(err)
		}
	}

	// Simulate a restart: the watched root persisted from a prior session.
	dirs, files := st.ScannerCollections()
	if _, err := dirs.Insert(store.Doc{
		"path":            media,
		"priority":        priorityValues[PriorityVeryLikely],
		"isRootDirectory": true,
	}); err != nil {
		t.Fatal(err)
	}

	// Deployed construction order.
	scanner := NewFileScanner(dirs, files, st.Settings())
	// Stub the duration prober (the fixture files are not real videos).
	scanner.SetDurationProber(func(string) float64 { return 36000 })
	t.Cleanup(scanner.Close)
	// If the boot scan were (incorrectly) scheduled by the constructor, this
	// gap lets it walk the watched root and poison the files collection before
	// the consumer below is wired - which is exactly the bug.
	time.Sleep(60 * time.Millisecond)

	ml := NewMediaLibrary(scanner, st.Library(), st.Devices())
	t.Cleanup(ml.Close)

	// Wait for the boot scan (started by NewMediaLibrary) to run and settle.
	waitIdle := func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if !scanner.IsBusy() {
				// require a short stable-idle window (scans reschedule at 0ms
				// on first boot because ScanDirectory doesn't stamp scan times)
				time.Sleep(30 * time.Millisecond)
				if !scanner.IsBusy() {
					return
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("scanner never became idle")
	}
	waitIdle()

	// The user's explicit Rescan must also work (and must not be the only
	// thing that works - the boot scan alone should already have populated).
	if err := ml.ScanByPriority(PriorityUnlikely); err != nil && err != ErrBusy {
		t.Fatal(err)
	}
	waitIdle()

	list, err := st.Library().GetLibraryList()
	if err != nil {
		t.Fatal(err)
	}
	tracked, err := files.Find(store.Query{})
	if err != nil {
		t.Fatal(err)
	}
	// 3 movies + 1 show = 4 library docs; all 4 files tracked as "known".
	if len(list) != 4 {
		t.Fatalf("library has %d docs after restart+rescan, want 4 (files marked known: %d) - "+
			"the boot scan ran before OnFileAdded was wired and poisoned the files collection",
			len(list), len(tracked))
	}
}

// --- in-progress streaming (issue #43) --------------------------------------

// enableStreaming turns the STREAM_IN_PROGRESS_ENABLED setting on.
func (f *scannerFixture) enableStreaming() {
	f.t.Helper()
	if err := f.store.Settings().Set(store.KeyStreamInProgressEnabled, true); err != nil {
		f.t.Fatal(err)
	}
}

// syncedDevice pairs a test device with needsRefresh=false so journal
// entries persist for it (module 31: only synced devices receive entries).
func (f *scannerFixture) syncedDevice() {
	f.t.Helper()
	if err := f.store.Devices().AddDevice("test-device"); err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.Devices().SetDeviceNeedsRefresh("test-device", false); err != nil {
		f.t.Fatal(err)
	}
}

// makeSparseMedia writes a sparse, in-progress-looking media file in the
// fixture root: real bytes up to `written`, a hole to `size` (a sequential
// download with pre_allocate_storage=false).
func (f *scannerFixture) makeSparseMedia(rel string, size, written int64) string {
	f.t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	ff, err := os.Create(p)
	if err != nil {
		f.t.Fatal(err)
	}
	markSparse(f.t, ff) // Windows: holes need the sparse attribute
	buf := make([]byte, written)
	for i := range buf {
		buf[i] = 0xAB
	}
	if _, err := ff.Write(buf); err != nil {
		f.t.Fatal(err)
	}
	if err := ff.Truncate(size); err != nil {
		f.t.Fatal(err)
	}
	flushSparse(f.t, ff)
	if err := ff.Close(); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// TestScannerStreamablePartialSurfaced: with the feature on, an in-progress
// sparse download with a usable leading run is surfaced as an in-progress
// streamable item (instead of being excluded until it completes).
func TestScannerStreamablePartialSurfaced(t *testing.T) {
	f := newScannerFixture(t)
	f.enableStreaming()
	p := f.makeSparseMedia("Downloads/Mutiny 2026 1080p.mkv", 100*1048576, 12*1048576)
	f.scan()

	doc, ok := f.findDoc(p)
	if !ok {
		t.Fatal("in-progress sequential download not surfaced")
	}
	if !doc.GetBool("inProgress") {
		t.Fatalf("inProgress = false, want true")
	}
	if doc.GetBool("streamable") {
		t.Fatalf("streamable = true at discovery, want false (gate not fired yet)")
	}
	if !doc.GetBool("sequential") {
		t.Fatalf("sequential = false on the agnostic path (usable leading run)")
	}
	if doc.GetInt64("frontierBytes") != 12*1048576 {
		t.Fatalf("frontierBytes = %d, want %d", doc.GetInt64("frontierBytes"), 12*1048576)
	}
	// The readiness tracker registered the item; after one poll it carries a
	// live snapshot (rate not yet measurable from a single sample).
	f.library.readiness.Poll()
	rs, ok := f.library.Readiness(p)
	if !ok || !rs.InProgress {
		t.Fatalf("readiness tracker did not register the item (rs=%+v ok=%v)", rs, ok)
	}
	if rs.FrontierBytes != 12*1048576 {
		t.Fatalf("tracker frontierBytes = %d, want %d", rs.FrontierBytes, 12*1048576)
	}
	if rs.Streamable {
		t.Fatalf("streamable before any rate sample")
	}
}

// TestScannerStreamablePartialDefaultOff: the feature is off by default -
// the exact same file keeps today's exclude-until-complete behavior.
func TestScannerStreamablePartialDefaultOff(t *testing.T) {
	f := newScannerFixture(t)
	p := f.makeSparseMedia("Downloads/Mutiny 2026 1080p.mkv", 100*1048576, 12*1048576)
	f.scan()
	if _, ok := f.findDoc(p); ok {
		t.Fatal("in-progress download surfaced with the feature disabled")
	}
}

// TestScannerStreamableRequiresUsablePrefix: a sparse file whose leading run
// is below the usable minimum (or a complete-looking file) is not surfaced.
func TestScannerStreamableRequiresUsablePrefix(t *testing.T) {
	f := newScannerFixture(t)
	f.enableStreaming()
	// Leading run below MinUsableFrontier (1 MiB): no usable run.
	tiny := f.makeSparseMedia("Downloads/tiny.mkv", 50*1048576, 200*1024)
	f.scan()
	if _, ok := f.findDoc(tiny); ok {
		t.Fatal("below-minimum prefix surfaced")
	}
}

// TestScannerNonSequentialExcluded: with a Deluge state dir configured and
// reporting sequential_download=false, the item is NOT surfaced (the
// sequential-only gate: no guaranteed contiguous prefix from byte 0).
func TestScannerNonSequentialExcluded(t *testing.T) {
	f := newScannerFixture(t)
	f.enableStreaming()

	state := t.TempDir()
	dl := f.root
	pieceLen := int64(2 * 1048576)
	size := int64(100 * 1048576)
	bitmap := make([]byte, 50)
	for i := 0; i < 25; i++ {
		bitmap[i] = 1
	}
	buildFastresume(t, state, map[string][]byte{
		"nonseq1": bdict(
			"save_path", bstr(dl),
			"sequential_download", bint(0), // NOT sequential
			"pieces", bstr(string(bitmap)),
		),
	})
	buildTorrent(t, state, "nonseq1", "scattered.mkv", pieceLen, size)
	if err := f.store.Settings().Set(store.KeyDelugeStateDir, state); err != nil {
		t.Fatal(err)
	}
	p := f.makeSparseMedia("scattered.mkv", size, 12*1048576)
	f.scan()
	if _, ok := f.findDoc(p); ok {
		t.Fatal("non-sequential download surfaced (sequential-only gate)")
	}
}

// TestScannerStreamableCompletesAndConverts: when the download finishes, the
// watcher fires and the item converts from an in-progress doc to a normal
// one (inProgress dropped, no duplicate docs).
func TestScannerStreamableCompletesAndConverts(t *testing.T) {
	f := newScannerFixture(t)
	f.enableStreaming()
	p := f.makeSparseMedia("Downloads/movie.mkv", 20*1048576, 4*1048576)
	f.scan()
	if _, ok := f.findDoc(p); !ok {
		t.Fatal("in-progress item not surfaced")
	}

	// Complete the download: fill the hole so the file is no longer sparse,
	// then wait for the watcher's quiet window + completion rescan.
	fill := make([]byte, 20*1048576)
	for i := range fill {
		fill[i] = 0xCD
	}
	full, err := os.OpenFile(p, os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := full.Write(fill); err != nil {
		t.Fatal(err)
	}
	flushSparse(t, full) // Windows: allocation visible before the watcher's stability check
	if err := full.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		docs := 0
		list, err := f.store.Library().GetLibraryList()
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range list {
			if d.GetString("path") == p {
				docs++
				if !d.GetBool("inProgress") {
					return // converted to a normal item
				}
			}
		}
		if docs > 1 {
			t.Fatalf("duplicate docs for %s after completion", p)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("in-progress doc never converted to a normal item")
}

// TestScannerFrontierForGate: the FrontierFor serving-cap gate - recent
// sparse file with a usable run reports a prefix; stale files and complete
// files do not.
func TestScannerFrontierForGate(t *testing.T) {
	f := newScannerFixture(t)
	f.enableStreaming()

	inProgress := f.makeSparseMedia("Downloads/frontier.mkv", 80*1048576, 20*1048576)
	fr, ok := f.scanner.FrontierFor(inProgress)
	if !ok {
		t.Fatal("FrontierFor: no frontier for an in-progress file")
	}
	if fr.Prefix != 20*1048576 {
		t.Fatalf("prefix = %d, want %d", fr.Prefix, 20*1048576)
	}
	if fr.Size != 80*1048576 {
		t.Fatalf("size = %d, want %d", fr.Size, 80*1048576)
	}
	if !fr.Sequential {
		t.Fatalf("sequential = false on the agnostic path")
	}

	// Stale (older than the recency window): not in-progress.
	stale := f.makeSparseMedia("Downloads/stale.mkv", 80*1048576, 20*1048576)
	past := time.Now().Add(-2 * partialRecentWindow * time.Millisecond)
	if err := os.Chtimes(stale, past, past); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.scanner.FrontierFor(stale); ok {
		t.Fatal("FrontierFor: stale file reported as in-progress")
	}

	// Complete (fully written): no frontier.
	done := filepath.Join(f.root, "Downloads/done.mkv")
	if err := os.WriteFile(done, make([]byte, 4*1048576), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.scanner.FrontierFor(done); ok {
		t.Fatal("FrontierFor: complete file reported as in-progress")
	}
}

// TestScannerFrontierForClientBitmapPrefersPieceLength: with a Deluge state
// dir configured, the real piece length aligns the floor and the bitmap is
// the upper bound (min with the hole prefix).
func TestScannerFrontierForClientBitmapPrefersPieceLength(t *testing.T) {
	f := newScannerFixture(t)
	f.enableStreaming()

	state := t.TempDir()
	pieceLen := int64(2 * 1048576)
	size := int64(100 * 1048576)
	bitmap := make([]byte, 50)
	for i := 0; i < 30; i++ {
		bitmap[i] = 1 // 30 pieces verified = 60 MiB
	}
	buildFastresume(t, state, map[string][]byte{
		"seq1": bdict(
			"save_path", bstr(f.root),
			"sequential_download", bint(1),
			"pieces", bstr(string(bitmap)),
		),
	})
	buildTorrent(t, state, "seq1", "precise.mkv", pieceLen, size)
	if err := f.store.Settings().Set(store.KeyDelugeStateDir, state); err != nil {
		t.Fatal(err)
	}
	// On disk: 65 MiB written (hole prefix would floor to 64 MiB at 2 MiB
	// pieces); the bitmap says 60 MiB → the served frontier is 60 MiB.
	p := f.makeSparseMedia("precise.mkv", size, 65*1048576)
	fr, ok := f.scanner.FrontierFor(p)
	if !ok {
		t.Fatal("FrontierFor: no frontier")
	}
	if fr.Prefix != 60*1048576 {
		t.Fatalf("prefix = %d, want %d (bitmap min with hole prefix)", fr.Prefix, 60*1048576)
	}
	if fr.PieceLength != pieceLen {
		t.Fatalf("pieceLength = %d, want %d (client's real piece length)", fr.PieceLength, pieceLen)
	}
}

// waitForChange polls the journal until a change matching want appears.
// Live deltas land after the debounce/pairing windows, so tests must wait
// rather than asserting synchronously.
func (f *scannerFixture) waitForChange(want func(c store.DeviceChange) bool, timeout time.Duration) store.DeviceChange {
	f.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, c := range f.journal() {
			if want(c) {
				return c
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	f.t.Fatalf("change never landed in the journal")
	return store.DeviceChange{}
}

func (f *scannerFixture) journalHas(want func(c store.DeviceChange) bool) bool {
	for _, c := range f.journal() {
		if want(c) {
			return true
		}
	}
	return false
}

// TestScannerLiveWatcherDeltas drives the live watcher end-to-end (issue
// #38): a file dropped into a watched root appears in the journal with NO
// rescan at all, a rename becomes one MOVED, a delete becomes a DELETED.
func TestScannerLiveWatcherDeltas(t *testing.T) {
	f := newScannerFixture(t)
	f.syncedDevice()
	f.scan()

	// add: fsnotify Create → debounce → diff → CREATED (no rescan called)
	p := filepath.Join(f.root, "Live.Drop.2024.mkv")
	if err := os.WriteFile(p, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.waitForChange(func(c store.DeviceChange) bool {
		if c.ChangeType != string(store.ChangeTypeCreated) {
			return false
		}
		m, ok := c.Document.(map[string]interface{})
		return ok && m["path"] == p
	}, 15*time.Second)
	if _, ok := f.findDoc(p); !ok {
		t.Fatalf("live-added doc missing")
	}

	// rename: same directory, both sides inside one debounce tick → one MOVED
	p2 := filepath.Join(f.root, "Live.Drop.2024.Remux.mkv")
	if err := os.Rename(p, p2); err != nil {
		t.Fatal(err)
	}
	f.waitForChange(func(c store.DeviceChange) bool {
		if c.ChangeType != string(store.ChangeTypeMoved) {
			return false
		}
		m, ok := c.Document.(map[string]interface{})
		return ok && m["oldPath"] == p && m["newPath"] == p2
	}, 15*time.Second)
	if _, ok := f.findDoc(p2); !ok {
		t.Fatalf("moved doc missing at new path")
	}
	if _, ok := f.findDoc(p); ok {
		t.Fatalf("moved doc still at old path")
	}

	// delete: Remove event → diff → pairing window → DELETED
	if err := os.Remove(p2); err != nil {
		t.Fatal(err)
	}
	f.waitForRemoved(p2)
	f.waitForChange(func(c store.DeviceChange) bool {
		path, _ := c.Document.(string)
		return c.ChangeType == string(store.ChangeTypeDeleted) && path == p2
	}, 15*time.Second)
}

// TestScannerRenamePreservesStateAndJournalsMoved checks the scan-driven
// same-directory rename: the journal carries one MOVED (never a
// DELETED+CREATED pair), the hidden flag and dateAdded survive the re-key,
// and resume progress follows the new path.
func TestScannerRenamePreservesStateAndJournalsMoved(t *testing.T) {
	f := newScannerFixture(t)
	f.syncedDevice()
	f.library.MoveProgress = func(oldPath, newPath string) {
		_ = f.store.Progress().MovePath(oldPath, newPath)
	}

	p := f.writeFile("Movies/Movie.One.2024.mkv")
	f.scan()
	if _, ok := f.findDoc(p); !ok {
		t.Fatal("setup failed")
	}
	// Set the legacy transient "hidden" doc flag (module-43 parity) to prove a
	// re-key preserves arbitrary doc state across a rename. issue 34's durable
	// hide (MediaLibrary.HideByPath) instead removes the doc - its
	// move-signature survival is covered by TestScannerHideByPathSurvivesMove.
	if err := f.store.Library().HideByPath(p); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Progress().SetFileProgress(p, 123, 456); err != nil {
		t.Fatal(err)
	}

	p2 := filepath.Join(filepath.Dir(p), "Movie.One.2024.Remux.mkv")
	if err := os.Rename(p, p2); err != nil {
		t.Fatal(err)
	}
	f.rescanAll()

	moved := f.waitForChange(func(c store.DeviceChange) bool {
		if c.ChangeType != string(store.ChangeTypeMoved) {
			return false
		}
		m, ok := c.Document.(map[string]interface{})
		return ok && m["oldPath"] == p && m["newPath"] == p2
	}, 15*time.Second)
	if m, ok := moved.Document.(map[string]interface{}); !ok || m["oldPath"] != p || m["newPath"] != p2 {
		t.Fatalf("MOVED journal doc: %+v", moved.Document)
	}

	// No DELETED or CREATED for the renamed file: the pair is one MOVED.
	if f.journalHas(func(c store.DeviceChange) bool {
		path, _ := c.Document.(string)
		return (c.ChangeType == string(store.ChangeTypeDeleted) && path == p) ||
			(c.ChangeType == string(store.ChangeTypeCreated) && c.Document != nil && c.Document.(map[string]interface{})["path"] == p2)
	}) {
		t.Fatalf("rename was journaled as DELETED+CREATED, not MOVED")
	}

	// hidden + dateAdded survive the re-key; resume follows the new path.
	d, ok := f.findDoc(p2)
	if !ok || !d.GetBool("hidden") {
		t.Fatalf("moved doc lost hidden flag: %v (ok=%v)", d, ok)
	}
	progress, duration, err := f.store.Progress().GetFileProgress(p2)
	if err != nil || progress != 123 || duration != 456 {
		t.Fatalf("progress after move = (%v,%v,%v), want (123,456,nil)", progress, duration, err)
	}
	// The old progress record is gone (re-keyed, not duplicated).
	oldProgress, _, _ := f.store.Progress().GetFileProgress(p)
	if oldProgress != 0 {
		t.Fatalf("old-path progress survived the move: %v", oldProgress)
	}
}

// TestScannerCrossDirMovePairs checks the cross-directory move: the removal
// (root) and the addition (subdirectory) land in different diff passes but
// pair into one MOVED inside the pairing window.
func TestScannerCrossDirMovePairs(t *testing.T) {
	f := newScannerFixture(t)
	f.syncedDevice()

	// The target subdirectory must be tracked before the move: give it a
	// non-media file so it is not skipped as EMPTY_ON_SCAN.
	f.writeFile("Empty/keep.txt")
	p := f.writeFile("Movie.Cross.2024.mkv")
	f.scan()
	if _, ok := f.findDoc(p); !ok {
		t.Fatal("setup failed")
	}

	p2 := filepath.Join(f.root, "Empty", "Movie.Cross.2024.mkv")
	if err := os.Rename(p, p2); err != nil {
		t.Fatal(err)
	}
	f.rescanAll()

	f.waitForChange(func(c store.DeviceChange) bool {
		if c.ChangeType != string(store.ChangeTypeMoved) {
			return false
		}
		m, ok := c.Document.(map[string]interface{})
		return ok && m["oldPath"] == p && m["newPath"] == p2
	}, 15*time.Second)
	if _, ok := f.findDoc(p2); !ok {
		t.Fatalf("cross-dir moved doc missing at new path")
	}
}

// TestScannerModifiedAfterSettle checks MODIFIED: an in-place content change
// is journaled only once the file is quiet (the settle window), and a later
// rescan does not re-emit it (the stored stat was updated).
func TestScannerModifiedAfterSettle(t *testing.T) {
	f := newScannerFixture(t)
	f.syncedDevice()

	p := f.writeFile("Movies/Modified.Movie.2024.mkv")
	f.scan()
	if _, ok := f.findDoc(p); !ok {
		t.Fatal("setup failed")
	}

	// Rewrite the file with different content: size + mtime change. The
	// watcher sees the Write events, defers through the settle window, then
	// emits MODIFIED.
	if err := os.WriteFile(p, []byte("rewritten media content"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.waitForChange(func(c store.DeviceChange) bool {
		if c.ChangeType != string(store.ChangeTypeModified) {
			return false
		}
		m, ok := c.Document.(map[string]interface{})
		return ok && m["path"] == p
	}, 20*time.Second)

	// Idempotency: the stored stat was updated, so a rescan emits nothing
	// new (the journal accumulates, so compare counts).
	countModified := func() int {
		n := 0
		for _, c := range f.journal() {
			if c.ChangeType != string(store.ChangeTypeModified) {
				continue
			}
			if m, ok := c.Document.(map[string]interface{}); ok && m["path"] == p {
				n++
			}
		}
		return n
	}
	before := countModified()
	f.rescanAll()
	if after := countModified(); after != before {
		t.Fatalf("MODIFIED re-emitted on an unchanged rescan: %d → %d", before, after)
	}
	// The doc is still in the library (update in place, not removed).
	if _, ok := f.findDoc(p); !ok {
		t.Fatalf("modified doc missing")
	}
}
