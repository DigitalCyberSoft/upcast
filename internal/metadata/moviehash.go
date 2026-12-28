package metadata

import (
	"encoding/binary"
	"io"
	"os"
)

// moviehash.go implements the OpenSubtitles 64-bit movie hash (issue #37
// step 4, "file-hash match for exact identity"): filesize (little-endian)
// plus the little-endian 8-byte word sum of the first and last 64 KiB. The
// hash is stable across containers of the same video (it only depends on
// size + first/last chunks) and is the identity subtitle
// and metadata lookups go by. The canonical reference vector is the
// OpenSubtitles sample "breakdance.avi" → 8e245d9679d31e12.
//
// This module is the standalone primitive; the OpenSubtitles XML-RPC client
// (internal/subtitles/opensubtitles.go) is revived on top of it in a later
// milestone step - this package only owns the hash itself.
const (
	movieHashChunk = 64 * 1024
	movieHashMin   = movieHashChunk * 2
)

// MovieHash returns the OpenSubtitles 64-bit movie hash of the file at
// path. Files smaller than 128 KiB hash as their own size (documented
// OpenSubtitles behavior for tiny files).
func MovieHash(path string) (uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := uint64(info.Size())
	if size < movieHashMin {
		return size, nil
	}

	buf := make([]byte, movieHashChunk*2)
	if _, err := io.ReadFull(f, buf[:movieHashChunk]); err != nil {
		return 0, err
	}
	if _, err := f.Seek(int64(size)-movieHashChunk, io.SeekStart); err != nil {
		return 0, err
	}
	if _, err := io.ReadFull(f, buf[movieHashChunk:]); err != nil {
		return 0, err
	}

	hash := size
	for i := 0; i < len(buf); i += 8 {
		hash += binary.LittleEndian.Uint64(buf[i : i+8])
	}
	return hash, nil
}
