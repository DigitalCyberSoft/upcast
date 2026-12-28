//go:build linux || darwin

package library

import "syscall"

// isSparse reports whether a file has holes: less space on the disk than its
// size. So has a torrent that is being downloaded, as the file is made at its
// full size at the start.
func isSparse(path string) bool {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return false
	}
	return st.Blocks*512 < st.Size
}
