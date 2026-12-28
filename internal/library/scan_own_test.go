package library

import (
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// quietScanner is a scanner that does nothing of its own accord, and the files it has found.
func quietScanner(t *testing.T) (s *FileScanner, added *[]string) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	dirs, files := st.ScannerCollections()
	s = NewFileScanner(dirs, files, st.Settings())
	t.Cleanup(s.Close)
	s.rootWatcher.close()
	s.rootWatcher = nil
	s.scanned = map[Priority]int64{} // Start is not called; a scan sets the timer from these
	for class := range priorityValues {
		s.scanned[class] = time.Now().UnixMilli()
	}
	added = &[]string{}
	s.OnFileAdded(func(path string) { *added = append(*added, filepath.Base(path)) })
	return s, added
}

func writeAt(t *testing.T, path string, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// The folders of the system are for a scan from above to pass by. In a root that somebody added
// inside one (the tests' temporary folder is in /tmp) only the loose files used to be found.
func TestRootInSystemFolder(t *testing.T) {
	s, added := quietScanner(t)
	root := filepath.Join(t.TempDir(), "media")
	writeAt(t, filepath.Join(root, "loose.mkv"), time.Hour)
	writeAt(t, filepath.Join(root, "Films", "Old", "deep.mkv"), time.Hour)
	if err := s.AddDirectory(root); err != nil {
		t.Fatal(err)
	}
	if want := []string{"loose.mkv", "deep.mkv"}; !slices.Equal(*added, want) {
		t.Errorf("found %v, want %v", *added, want)
	}
}

// Removing a root without a name dropped the records of all roots.
func TestRemoveNoFolder(t *testing.T) {
	s, _ := quietScanner(t)
	root := t.TempDir()
	writeAt(t, filepath.Join(root, "a.mkv"), time.Hour)
	if err := s.AddDirectory(root); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveDirectory(""); err != nil {
		t.Fatal(err)
	}
	if files, err := s.TrackedMediaFilesUnder(root); err != nil || len(files) != 1 {
		t.Errorf("known files: %v %v, want the one there is", files, err)
	}
}

// A folder that is asked for during a scan is read before the scanner is free again.
func TestScanWaitsItsTurn(t *testing.T) {
	s, added := quietScanner(t)
	a, b := t.TempDir(), t.TempDir()
	writeAt(t, filepath.Join(a, "a.mkv"), time.Hour)
	writeAt(t, filepath.Join(b, "b.mkv"), time.Hour)
	if !s.begin() {
		t.Fatal("busy at the start")
	}
	for _, dir := range []string{a, b, a} {
		if err := s.scanDirWhenReady(dir); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ScanDirectory(a); err != ErrBusy {
		t.Errorf("a second scan: %v, want ErrBusy", err)
	}
	if len(*added) != 0 {
		t.Errorf("read %v while another scan goes on", *added)
	}
	s.end(nil)
	if want := []string{"a.mkv", "b.mkv"}; !slices.Equal(*added, want) || s.IsBusy() {
		t.Errorf("found %v, busy %v, want %v and free", *added, s.IsBusy(), want)
	}
}

// The timer of the regular scans can go off while the live watch reads a folder. That scan does not
// happen, and used to be the last one.
func TestRegularScansGoOn(t *testing.T) {
	s, _ := quietScanner(t)
	s.scanned = map[Priority]int64{}
	var scans atomic.Int32 // counted on the goroutine of the timer
	s.OnBusy(func() { scans.Add(1) })
	synctest.Test(t, func(t *testing.T) {
		s.Start()
		time.Sleep(5*time.Minute - time.Second)
		if n := scans.Load(); n != 1 {
			t.Errorf("%d scans in the first 5 minutes, want the one at the start", n)
		}
		if !s.begin() {
			t.Error("busy between two scans")
		}
		time.Sleep(2 * time.Second)
		s.end(nil)
		time.Sleep(time.Hour)
		if n := scans.Load(); n < 12 {
			t.Errorf("%d scans in an hour", n)
		}
		s.Close()
	})
}

// What the library is told of a download, look by look.
func TestDownloadLife(t *testing.T) {
	s, _ := quietScanner(t)
	dir := t.TempDir()
	look := func(path string) (shown, writing, finished bool) {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return s.belongs(path, info)
	}
	check := func(what, path string, shown, writing, finished bool) {
		t.Helper()
		if a, b, c := look(path); a != shown || b != writing || c != finished {
			t.Errorf("%s: shown %v, writing %v, finished %v, want %v %v %v", what, a, b, c, shown, writing, finished)
		}
	}
	stream := func(on bool) {
		if err := s.settings.Set(store.KeyStreamInProgressEnabled, on); err != nil {
			t.Fatal(err)
		}
	}
	age := func(path string, d time.Duration) {
		at := time.Now().Add(-d)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	path := makeSparse(t, dir, "film.mkv", 20<<20, 4<<20)
	check("with holes", path, false, true, false)
	stream(true)
	check("the setting is switched on", path, true, true, false)
	age(path, time.Hour)
	check("it stalls", path, true, false, false)
	stream(false)
	check("the setting is switched off", path, false, false, false)
	stream(true)
	check("still stalled, so nothing says how much can be played", path, false, false, false)
	age(path, 0)
	check("it goes on", path, true, true, false)
	makeSparse(t, dir, "film.mkv", 20<<20, 20<<20)
	check("filled", path, true, false, true)
	check("looked at again", path, true, false, false)

	part := filepath.Join(dir, "other.mkv.part")
	writeAt(t, part, 0)
	check("a partial name", part, false, true, false)
	age(part, 48*time.Hour)
	check("a partial name, given up", part, false, false, false)
}

// A second record of a path goes, and the file is not announced again.
func TestDoubleRecord(t *testing.T) {
	s, added := quietScanner(t)
	root := t.TempDir()
	path := filepath.Join(root, "a.mkv")
	writeAt(t, path, time.Hour)
	if err := s.AddDirectory(root); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.files.Insert(fileRecord(folderKey(root), path, statOf(path, info))); err != nil {
		t.Fatal(err)
	}
	if err := s.ScanDirectory(root); err != nil {
		t.Fatal(err)
	}
	if n, err := s.files.CountAll(); err != nil || n != 1 || len(*added) != 1 {
		t.Errorf("%d records %v, announced %v, want one of each", n, err, *added)
	}
}

// The live watch comes back to a folder that is being downloaded into after minutes and not seconds,
// also for a file that is not in the library yet: the folder was read every 2 seconds for as long as
// the download went on.
func TestBusyFolderIsLeftAlone(t *testing.T) {
	s, _ := quietScanner(t)
	root := t.TempDir()
	writeAt(t, filepath.Join(root, "done.mkv"), time.Hour)
	if err := s.AddDirectory(root); err != nil {
		t.Fatal(err)
	}
	check := func(what string, want bool) {
		t.Helper()
		if _, writing, err := s.diffDirectory(root); err != nil || writing != want {
			t.Errorf("%s: writing %v %v, want %v", what, writing, err, want)
		}
	}
	check("nothing going on", false)
	torrent := makeSparse(t, root, "film.mkv", 20<<20, 4<<20)
	check("a torrent", true)
	if err := os.Remove(torrent); err != nil {
		t.Fatal(err)
	}
	writeAt(t, filepath.Join(root, "other.mkv.crdownload"), 0)
	check("a browser", true)
	writeAt(t, filepath.Join(root, "other.mkv.crdownload"), time.Hour)
	check("a browser that has stopped", false)
}

// A download is shown as soon as there is enough of it, without waiting for the live watch.
func TestDownloadIsShownInTime(t *testing.T) {
	s, _ := quietScanner(t)
	if err := s.settings.Set(store.KeyStreamInProgressEnabled, true); err != nil {
		t.Fatal(err)
	}
	found := make(chan string, 1)
	s.OnFileAdded(func(path string) { found <- filepath.Base(path) })
	root := t.TempDir()
	makeSparse(t, root, "film.mkv", 20<<20, 100<<10) // too little
	if err := s.AddDirectory(root); err != nil {
		t.Fatal(err)
	}
	select {
	case name := <-found:
		t.Fatalf("%s is shown with 100 KB of it there", name)
	default:
	}
	makeSparse(t, root, "film.mkv", 20<<20, 4<<20)
	select {
	case <-found:
	case <-time.After(5 * stabilityWindow):
		t.Fatal("not shown")
	}
}

// A download in a root that was removed is no longer waited for: when it was done its folder was
// read, and the file came back.
func TestDownloadInRemovedRoot(t *testing.T) {
	s, _ := quietScanner(t)
	root := t.TempDir()
	path := makeSparse(t, root, "film.mkv", 20<<20, 4<<20)
	if err := s.AddDirectory(root); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveDirectory(root); err != nil {
		t.Fatal(err)
	}
	makeSparse(t, root, "film.mkv", 20<<20, 20<<20)
	if s.waitForDownload(path) {
		t.Error("its folder is to be read")
	}
}
