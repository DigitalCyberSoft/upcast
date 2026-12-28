package library

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// makeSparse writes [0,written) of a sparse file with apparent size size:
// real bytes at the front, a hole to the end. This mirrors how a sequential
// torrent download looks on disk (pre_allocate_storage=false).
func makeSparse(t *testing.T, dir, name string, size, written int64) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	markSparse(t, f) // Windows: holes need the sparse attribute
	if written > 0 {
		buf := make([]byte, written)
		for i := range buf {
			buf[i] = 0xAB
		}
		if _, err := f.Write(buf); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	flushSparse(t, f)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestContiguousPrefixFloorsToAlignment(t *testing.T) {
	dir := t.TempDir()
	// 10 MiB written of a 100 MiB sparse file, piece length 2 MiB.
	p := makeSparse(t, dir, "mutiny.mkv", 100*1048576, 10*1048576)

	prefix, size, ok := contiguousPrefix(p, 2*1048576)
	if !ok {
		t.Fatalf("contiguousPrefix ok = false")
	}
	if size != 100*1048576 {
		t.Fatalf("size = %d, want %d", size, 100*1048576)
	}
	if prefix != 10*1048576 { // 10 MiB written is already piece-aligned
		t.Fatalf("prefix = %d, want %d", prefix, 10*1048576)
	}

	// 9.5 MiB written: the trailing half-piece must be dropped.
	p2 := makeSparse(t, dir, "partial.mkv", 100*1048576, 9*1048576+524288)
	prefix, _, ok = contiguousPrefix(p2, 2*1048576)
	if !ok {
		t.Fatalf("contiguousPrefix ok = false")
	}
	if prefix != 8*1048576 { // floor(9.5 MiB / 2 MiB) * 2 MiB
		t.Fatalf("prefix = %d, want %d (floor to whole pieces)", prefix, 8*1048576)
	}
}

func TestContiguousPrefixDefaultAlignment(t *testing.T) {
	dir := t.TempDir()
	// No client piece length: the fixed 1 MiB floor applies.
	p := makeSparse(t, dir, "agnostic.mkv", 64*1048576, 2*1048576+400000)
	prefix, _, ok := contiguousPrefix(p, 0)
	if !ok {
		t.Fatalf("contiguousPrefix ok = false")
	}
	if prefix != 2*1048576 {
		t.Fatalf("prefix = %d, want %d (1 MiB floor)", prefix, 2*1048576)
	}
}

func TestContiguousPrefixNoHoleEvidence(t *testing.T) {
	dir := t.TempDir()
	// A fully-written file has no hole: SEEK_HOLE reports EOF, so there is
	// no in-progress evidence and ok=false (callers must not cap it).
	full := filepath.Join(dir, "complete.mkv")
	if err := os.WriteFile(full, make([]byte, 4*1048576), 0o644); err != nil {
		t.Fatal(err)
	}
	prefix, size, ok := contiguousPrefix(full, 0)
	if ok {
		t.Fatalf("contiguousPrefix ok = true for a fully-written file (prefix=%d size=%d)", prefix, size)
	}
}

func TestFrontierForRequiresUsableRunAndRecency(t *testing.T) {
	dir := t.TempDir()
	p := makeSparse(t, dir, "movie.mkv", 80*1048576, 20*1048576)

	// Raw probe finds the run.
	if prefix, _, ok := contiguousPrefix(p, 0); !ok || prefix != 20*1048576 {
		t.Fatalf("contiguousPrefix = %d ok=%v, want 20 MiB", prefix, ok)
	}

	// A stale file (mtime older than the recency window) is not treated as
	// in-progress by the recency-gated layer - see the scanner-level
	// FrontierFor tests in scanner_test.go for the full gate.
	old := time.Now().Add(-2 * partialRecentWindow * time.Millisecond)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	// The raw probe still sees the hole (it has no recency notion).
	if _, _, ok := contiguousPrefix(p, 0); !ok {
		t.Fatalf("raw contiguousPrefix should ignore mtime")
	}
}
