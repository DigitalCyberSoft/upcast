package metadata

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// moviehash_test.go - the OpenSubtitles 64-bit movie hash (issue #37 step
// 4). The known vector is the OpenSubtitles documentation sample
// "breakdance.avi" (12,909,756 bytes) → 8e245d9679d31e12, verified against
// the real file during development (its first/last 64 KiB edge chunks are
// committed under testdata/ - the middle content is irrelevant to the
// algorithm, so the reconstructed file hashes identically).
const (
	breakdanceVector   = "8e245d9679d31e12"
	breakdanceSize     = 12909756
	breakdanceEdgesLen = movieHashChunk * 2 // first + last 64 KiB
)

// TestMovieHashKnownVector pins the canonical OpenSubtitles sample hash,
// reconstructing the file from the committed edge chunks.
func TestMovieHashKnownVector(t *testing.T) {
	edges, err := os.ReadFile(filepath.Join("testdata", "breakdance-edges.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(edges) != breakdanceEdgesLen {
		t.Fatalf("testdata edge chunks = %d bytes, want %d", len(edges), breakdanceEdgesLen)
	}
	path := filepath.Join(t.TempDir(), "breakdance.avi")
	middle := bytes.Repeat([]byte{0x00}, breakdanceSize-len(edges))
	data := append(append([]byte{}, edges[:movieHashChunk]...), middle...)
	data = append(data, edges[movieHashChunk:]...)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := MovieHash(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := hashHex(h); got != breakdanceVector {
		t.Fatalf("MovieHash = %s, want %s (OpenSubtitles canonical vector)", got, breakdanceVector)
	}
}

// TestMovieHashSensitiveToEdgeChunks - the hash must change when a byte in
// either 64 KiB edge chunk changes, and stay stable when only the middle
// changes (the middle is not part of the hash).
func TestMovieHashSensitiveToEdgeChunks(t *testing.T) {
	write := func(t *testing.T, first, middle, last byte) uint64 {
		t.Helper()
		path := filepath.Join(t.TempDir(), "movie.bin")
		data := make([]byte, movieHashChunk*2+1000)
		for i := range data {
			data[i] = first
		}
		for i := movieHashChunk; i < movieHashChunk+1000; i++ {
			data[i] = middle
		}
		for i := movieHashChunk + 1000; i < len(data); i++ {
			data[i] = last
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		h, err := MovieHash(path)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	base := write(t, 0x01, 0x02, 0x03)
	if h := write(t, 0xFF, 0x02, 0x03); h == base {
		t.Error("first-chunk change did not change the hash")
	}
	if h := write(t, 0x01, 0x02, 0xFF); h == base {
		t.Error("last-chunk change did not change the hash")
	}
	if h := write(t, 0x01, 0xAA, 0x03); h != base {
		t.Error("middle-only change must not change the hash")
	}
}

// TestMovieHashSmallFile - files under 128 KiB hash as their own size
// (documented OpenSubtitles behavior).
func TestMovieHashSmallFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tiny.mkv")
	if err := os.WriteFile(path, []byte("tiny media stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := MovieHash(path)
	if err != nil {
		t.Fatal(err)
	}
	if uint64(h) != uint64(st.Size()) {
		t.Fatalf("small file hash = %d, want size %d", h, st.Size())
	}
}

// TestMovieHashMissingFile - errors propagate.
func TestMovieHashMissingFile(t *testing.T) {
	if _, err := MovieHash(filepath.Join(t.TempDir(), "nope.mkv")); err == nil {
		t.Fatal("missing file must error")
	}
}

func hashHex(h uint64) string {
	return hex16(h)
}

// hex16 formats h as 16 lowercase hex digits (kept separate so the test
// reads like the documented vector).
func hex16(h uint64) string {
	const digits = "0123456789abcdef"
	buf := make([]byte, 16)
	for i := 15; i >= 0; i-- {
		buf[i] = digits[h&0xF]
		h >>= 4
	}
	return string(buf)
}
