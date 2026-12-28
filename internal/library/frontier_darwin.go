//go:build darwin

package library

import (
	"os"
	"syscall"
)

// seekHole is lseek's SEEK_HOLE whence on macOS (darwin: 3 - Go's syscall
// package only exports SEEK_SET/CUR/END; Linux uses 4).
const seekHole = 3

// contiguousPrefix returns the leading contiguous written extent of a sparse
// file, floored to a whole-piece boundary (see frontier_linux.go for the
// full model). macOS exposes the same sparse-file primitives as Linux, but
// with SEEK_HOLE = 3 (Linux uses 4).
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
	hole, err := f.Seek(0, seekHole) // darwin SEEK_HOLE = 3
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
// disk (st_blocks × 512).
func bytesOnDisk(path string) (int64, bool) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, false
	}
	return st.Blocks * 512, true
}
