package library

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// TestReplacedFileStays: a file that goes and comes back under its name, like a better copy of an
// episode, stays in the library after the time in which the old one could have been moved.
func TestReplacedFileStays(t *testing.T) {
	root := t.TempDir()
	film := filepath.Join(root, "Films", "Some.Film.2020.mkv")
	synctest.Test(t, func(t *testing.T) {
		s, _ := quietScanner(t)
		there := false
		s.OnFileAdded(func(path string) { there = there || path == film })
		s.OnFileRemoved(func(path string) { there = there && path != film })
		writeAt(t, film, 48*time.Hour)
		if err := s.AddDirectory(root); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(film); err != nil {
			t.Fatal(err)
		}
		if err := s.ScanByPriority(""); err != nil {
			t.Fatal(err)
		}
		writeAt(t, film, 24*time.Hour) // another file, under the same name
		if err := s.ScanByPriority(""); err != nil {
			t.Fatal(err)
		}
		if !there {
			t.Fatal("not added")
		}
		time.Sleep(10 * movePairWindow)
		synctest.Wait()
		if !there {
			t.Fatal("gone again, though the file is there")
		}
		if docs, err := s.files.Find(store.Query{"path": film}); err != nil || len(docs) != 1 {
			t.Fatalf("%d records, %v", len(docs), err)
		}
	})
}
