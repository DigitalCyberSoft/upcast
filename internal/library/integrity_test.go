package library

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x.mkv")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// A whole file (random bytes stand in for compressed video) is not broken; one that is all
// zeros (reserved, never written) is empty; one with a hole of zeros is incomplete.
func TestBrokenReason(t *testing.T) {
	const size = 8 << 20
	good := make([]byte, size)
	if _, err := rand.Read(good); err != nil {
		t.Fatal(err)
	}
	if r := brokenReason(writeFile(t, good)); r != "" {
		t.Errorf("a whole file is %q, want healthy", r)
	}
	if r := brokenReason(writeFile(t, make([]byte, size))); r != BrokenEmpty {
		t.Errorf("an all-zero file is %q, want %q", r, BrokenEmpty)
	}
	holed := append([]byte(nil), good...)
	for i := size / 2; i < size/2+(1<<20); i++ { // a 1 MiB unwritten piece in the middle
		holed[i] = 0
	}
	if r := brokenReason(writeFile(t, holed)); r != BrokenIncomplete {
		t.Errorf("a file with a zero hole is %q, want %q", r, BrokenIncomplete)
	}
	if r := brokenReason(writeFile(t, make([]byte, 100))); r != "" {
		t.Errorf("a tiny file is %q, want not judged", r)
	}
	if r := brokenReason(filepath.Join(t.TempDir(), "missing.mkv")); r != "" {
		t.Errorf("a missing file is %q, want not judged", r)
	}
}

// The import path flags a broken download on its library doc, and a later change to the file
// (the download done again) re-judges it, clearing the flag.
func TestImportFlagsBrokenDownload(t *testing.T) {
	f := newScannerFixture(t)
	path := filepath.Join(f.root, "Some.Movie.2021.1080p.mkv")
	if err := os.WriteFile(path, make([]byte, 2<<20), 0o644); err != nil { // reserved, never written
		t.Fatal(err)
	}
	f.library.onFileAdded(path)
	if got := docField(t, f, path, "broken"); got != BrokenEmpty {
		t.Fatalf("an all-zero download imported with broken=%q, want %q", got, BrokenEmpty)
	}
	data := make([]byte, 2<<20)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil { // downloaded again, whole
		t.Fatal(err)
	}
	f.library.onFileModified(path)
	if got := docField(t, f, path, "broken"); got != "" {
		t.Fatalf("after a whole re-download broken=%q, want it cleared", got)
	}
}

func docField(t *testing.T, f *scannerFixture, path, key string) string {
	t.Helper()
	docs, err := f.library.GetLibraryList()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if d.GetString("path") == path {
			return d.GetString(key)
		}
	}
	t.Fatalf("%s is not in the library", path)
	return ""
}

// writeSparse makes a still-downloading file: real data at the start, the rest an
// unwritten hole (what a torrent fetching pieces out of order leaves on disk).
func writeSparse(t *testing.T, path string, size int64) {
	t.Helper()
	head := make([]byte, 1<<20)
	if _, err := rand.Read(head); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, head, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	if !isSparse(path) {
		t.Skip("this filesystem does not keep sparse files")
	}
}

// A download still landing (sparse, not tracked as a stream) is never judged broken,
// on import or on a change.
func TestStillDownloadingIsNotBroken(t *testing.T) {
	f := newScannerFixture(t)
	path := filepath.Join(f.root, "Some.Show.S01E04.1080p.mkv")
	writeSparse(t, path, 64<<20)
	f.library.onFileAdded(path)
	if got := docField(t, f, path, "broken"); got != "" {
		t.Fatalf("a still-downloading file imported with broken=%q", got)
	}
	f.library.onFileModified(path)
	if got := docField(t, f, path, "broken"); got != "" {
		t.Fatalf("a still-downloading file re-judged broken=%q", got)
	}
	if got := BrokenNow(path); got != "" {
		t.Fatalf("BrokenNow on a still-downloading file = %q", got)
	}
}

// BrokenNow gives the live verdict: a file judged broken that has since been written
// whole reads healthy, with no scanner event in between.
func TestBrokenNowRechecks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.mkv")
	if err := os.WriteFile(path, make([]byte, 2<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := BrokenNow(path); got != BrokenEmpty {
		t.Fatalf("an all-zero file = %q, want %q", got, BrokenEmpty)
	}
	data := make([]byte, 2<<20+1) // a different size, so the cached verdict cannot stand
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := BrokenNow(path); got != "" {
		t.Fatalf("after the file was written whole BrokenNow = %q, want healthy", got)
	}
}
