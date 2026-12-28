//go:build linux

package library

import (
	"os"
	"syscall"
)

// seekHole is lseek's SEEK_HOLE whence (Linux: 4 - Go's syscall package only
// exports SEEK_SET/CUR/END).
const seekHole = 4

// contiguousPrefix returns the leading contiguous written extent of a sparse
// file, floored to a whole-piece boundary: the safe playable prefix of an
// in-progress sequential download. It is the ported safePrefix() from the
// #43 feasibility branch (scripts/prefix_serve.go): the first hole found by
// lseek(SEEK_HOLE) marks the end of the leading written run from byte 0, and
// flooring drops the partially-written trailing piece.
//
// ok=true only when a hole was actually found strictly below the file size -
// a fully-allocated file (no holes) gives no evidence of an in-progress
// download, so prefix is 0 and the caller falls back to the client bitmap
// or serves the file unchanged.
func contiguousPrefix(path string, align int64) (prefix, size int64, ok bool) {
	if align <= 0 {
		align = DefaultFrontierAlign
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, 0, false
	}
	size = fi.Size()
	hole, err := f.Seek(0, seekHole) // end of the leading written extent
	if err != nil || hole <= 0 || hole >= size {
		return 0, size, false // no hole evidence (preallocated / complete)
	}
	prefix = (hole / align) * align
	if prefix > size {
		prefix = size
	}
	if prefix <= 0 {
		return 0, size, false
	}
	return prefix, size, true
}

// bytesOnDisk reports how many bytes of the file are actually allocated on
// disk (st_blocks × 512). It is the engine-free proxy for the client's
// "total_done": contiguous prefix + scattered pieces. ok=false when the
// platform cannot report it.
func bytesOnDisk(path string) (int64, bool) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, false
	}
	return st.Blocks * 512, true
}
