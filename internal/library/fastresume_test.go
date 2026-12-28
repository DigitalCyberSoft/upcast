package library

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// --- tiny bencode writer for the test fixtures ------------------------------

func bstr(s string) []byte {
	return append(append([]byte(bdecLen(len(s))), ':'), s...)
}

func bdecLen(n int) []byte {
	if n == 0 {
		return []byte{'0'}
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return b
}

func bint(n int64) []byte {
	return append(append([]byte("i"), []byte(intString(n))...), 'e')
}

func intString(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var d []byte
	for n > 0 {
		d = append([]byte{byte('0' + n%10)}, d...)
		n /= 10
	}
	if neg {
		d = append([]byte{'-'}, d...)
	}
	return string(d)
}

func bdict(pairs ...interface{}) []byte {
	var out []byte
	out = append(out, 'd')
	for i := 0; i < len(pairs); i += 2 {
		k := pairs[i].(string)
		out = append(out, bstr(k)...)
		out = append(out, pairs[i+1].([]byte)...)
	}
	return append(out, 'e')
}

func blist(items ...[]byte) []byte {
	out := []byte{'l'}
	for _, it := range items {
		out = append(out, it...)
	}
	return append(out, 'e')
}

// buildTorrent writes a single-file .torrent metainfo under the given torrent
// id (the fastresume key: <id>.torrent), with the given info name, piece
// length and total size (pieces hash string is 20 zero bytes × n).
func buildTorrent(t *testing.T, dir, id, name string, pieceLen, size int64) string {
	t.Helper()
	numPieces := int((size + pieceLen - 1) / pieceLen)
	pieces := bytes.Repeat([]byte{0}, 20*numPieces)
	info := bdict(
		"name", bstr(name),
		"piece length", bint(pieceLen),
		"pieces", bstr(string(pieces)),
		"length", bint(size),
	)
	meta := bdict("announce", bstr("http://tracker.invalid/announce"), "info", info)
	path := filepath.Join(dir, id+".torrent")
	if err := os.WriteFile(path, meta, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// buildFastresume writes torrents.fastresume: one torrent id → {save_path,
// sequential_download, pieces bitmap}. Bitmap: 1 byte per piece, bit0 = have.
func buildFastresume(t *testing.T, dir string, entries map[string][]byte) {
	t.Helper()
	var pairs []interface{}
	for id, inner := range entries {
		pairs = append(pairs, id, inner)
	}
	if err := os.WriteFile(filepath.Join(dir, "torrents.fastresume"), bdict(pairs...), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDelugeFrontierLookup(t *testing.T) {
	state := t.TempDir()
	dl := t.TempDir()
	pieceLen := int64(2 * 1048576) // 2 MiB pieces
	size := int64(100 * 1048576)   // 100 MiB file

	// Single-file torrent "Mutiny 2026 1080p.mkv", sequential ON, 38 of 50
	// pieces verified contiguously from piece 0.
	file := filepath.Join(dl, "Mutiny 2026 1080p.mkv")
	os.WriteFile(file, make([]byte, 1), 0o644) // the real partial exists on disk

	bitmap := make([]byte, 50)
	for i := 0; i < 38; i++ {
		bitmap[i] = 1
	}
	buildFastresume(t, state, map[string][]byte{
		"abcd1234": bdict(
			"save_path", bstr(dl),
			"sequential_download", bint(1),
			"pieces", bstr(string(bitmap)),
			"allocation", bstr("sparse"),
		),
	})
	buildTorrent(t, state, "abcd1234", "Mutiny 2026 1080p.mkv", pieceLen, size)

	src := &delugeFrontier{stateDir: state}
	cl, ok := src.Lookup(file)
	if !ok {
		t.Fatalf("Lookup: not found")
	}
	if !cl.sequential {
		t.Fatalf("sequential = false, want true")
	}
	if cl.pieceLen != pieceLen {
		t.Fatalf("pieceLen = %d, want %d", cl.pieceLen, pieceLen)
	}
	if cl.bitmapPrefix != 38*pieceLen {
		t.Fatalf("bitmapPrefix = %d, want %d (38 whole pieces)", cl.bitmapPrefix, 38*pieceLen)
	}
}

func TestDelugeFrontierNonSequential(t *testing.T) {
	state := t.TempDir()
	dl := t.TempDir()
	pieceLen := int64(2 * 1048576)
	size := int64(100 * 1048576)
	file := filepath.Join(dl, "scattered.mkv")
	os.WriteFile(file, make([]byte, 1), 0o644)

	bitmap := make([]byte, 50)
	for i := 0; i < 25; i++ {
		bitmap[i] = 1
	}
	buildFastresume(t, state, map[string][]byte{
		"efgh5678": bdict(
			"save_path", bstr(dl),
			"sequential_download", bint(0), // NOT sequential
			"pieces", bstr(string(bitmap)),
		),
	})
	buildTorrent(t, state, "efgh5678", "scattered.mkv", pieceLen, size)

	src := &delugeFrontier{stateDir: state}
	cl, ok := src.Lookup(file)
	if !ok {
		t.Fatalf("Lookup: not found")
	}
	if cl.sequential {
		t.Fatalf("sequential = true, want false (the sequential-only gate must exclude it)")
	}
}

func TestDelugeFrontierMultiFileOffset(t *testing.T) {
	state := t.TempDir()
	dl := t.TempDir()
	pieceLen := int64(1048576) // 1 MiB pieces

	// Two-file torrent: sample.mkv (3 MiB) then feature.mkv (5 MiB).
	// feature.mkv starts at piece 3 (offset 3 MiB); pieces 3..7 are verified
	// (5 pieces) but piece 8 (which starts at 8 MiB > 5 MiB file end - 1)
	// does not exist in the file. The bitmap: piece 0,1,2 of sample.mkv
	// NOT have (scattered), pieces 3-7 have → feature.mkv prefix = 5 MiB.
	bitmap := make([]byte, 8)
	for i := 3; i <= 7; i++ {
		bitmap[i] = 1
	}
	buildFastresume(t, state, map[string][]byte{
		"multifile1": bdict(
			"save_path", bstr(dl),
			"sequential_download", bint(1),
			"pieces", bstr(string(bitmap)),
		),
	})
	// .torrent with two files: paths are segment lists.
	info := bdict(
		"name", bstr("package"),
		"piece length", bint(pieceLen),
		"pieces", bstr(string(bytes.Repeat([]byte{0}, 20*8))),
		"files", blist(
			bdict("length", bint(3*1048576), "path", blist(bstr("sample.mkv"))),
			bdict("length", bint(5*1048576), "path", blist(bstr("feature.mkv"))),
		),
	)
	meta := bdict("announce", bstr("http://tracker.invalid/announce"), "info", info)
	if err := os.WriteFile(filepath.Join(state, "multifile1.torrent"), meta, 0o644); err != nil {
		t.Fatal(err)
	}

	feature := filepath.Join(dl, "feature.mkv")
	os.WriteFile(feature, make([]byte, 1), 0o644)

	src := &delugeFrontier{stateDir: state}
	cl, ok := src.Lookup(feature)
	if !ok {
		t.Fatalf("Lookup(feature.mkv): not found")
	}
	if cl.bitmapPrefix != 5*1048576 {
		t.Fatalf("bitmapPrefix = %d, want %d (pieces 3..7 map to file bytes 0..5 MiB)", cl.bitmapPrefix, 5*1048576)
	}
}

func TestDelugeFrontierMissingState(t *testing.T) {
	src := &delugeFrontier{stateDir: t.TempDir()}
	if _, ok := src.Lookup("/nowhere.mkv"); ok {
		t.Fatalf("Lookup on empty state dir: found")
	}
	// Disabled source (empty stateDir) also reports not-found.
	if _, ok := (&delugeFrontier{}).Lookup("/nowhere.mkv"); ok {
		t.Fatalf("Lookup with disabled source: found")
	}
}
