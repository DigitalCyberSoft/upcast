//go:build linux || darwin

package library

import (
	"os"
	"syscall"
)

// fileID returns the (device, inode) identity of a file from its stat
// record. Two paths with the same identity are the same file object, which
// is how a rename/move is recognized (os.Rename preserves the inode) versus
// a delete + copy. On the platforms without a usable inode the fallback
// build returns ok=false and the size+mtime heuristic is used instead.
func fileID(info os.FileInfo) (dev, ino uint64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}
