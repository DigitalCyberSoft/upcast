package library

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// TestWatchDirectoryDoesNotWait: the answer comes before the folder has been read, and what is in it
// follows.
func TestWatchDirectoryDoesNotWait(t *testing.T) {
	root := t.TempDir()
	s, _ := quietScanner(t)
	film := filepath.Join(root, "Film.2020.mkv")
	if err := os.WriteFile(film, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}
	reading, read := make(chan struct{}), make(chan struct{})
	s.OnFileAdded(func(string) { close(reading); <-read })
	if err := s.WatchDirectory(root, 0); err != nil { // would wait for ever if it read the folder first
		t.Fatal(err)
	}
	<-reading
	if roots, err := s.GetWatchedDirectories(); err != nil || len(roots) != 1 || roots[0] != root {
		t.Fatalf("roots %v, %v", roots, err)
	}
	if err := s.ScanDirectory(root); err != ErrBusy {
		t.Fatalf("no scan is on: %v", err)
	}
	close(read)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		docs, err := s.files.Find(store.Query{"path": film})
		if err != nil {
			t.Fatal(err)
		}
		if len(docs) == 1 {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the film never came")
		}
	}
}

// TestAddWatchesWhileFilesArrive: folders are added while files are written to one that is watched.
func TestAddWatchesWhileFilesArrive(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	dirs, files := st.ScannerCollections()
	s := NewFileScanner(dirs, files, st.Settings())
	t.Cleanup(s.Close)
	s.rootWatcher.add(root)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("%d.part", i%500)), []byte("x"), 0o644); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 200 {
			d := filepath.Join(root, fmt.Sprintf("folder%d", i))
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Error(err)
			}
			s.rootWatcher.add(d)
		}
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Error("stuck")
	}
	close(stop)
	<-stopped
}
