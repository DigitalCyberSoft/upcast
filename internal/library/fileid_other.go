//go:build !linux && !darwin

package library

import "os"

// fileID reports no inode identity on platforms where os.FileInfo.Sys()
// does not expose one (Windows, …); move detection there falls back to the
// size+mtime heuristic inside the debounce window.
func fileID(info os.FileInfo) (dev, ino uint64, ok bool) {
	return 0, 0, false
}
