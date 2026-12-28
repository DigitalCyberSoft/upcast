//go:build !windows

package localhls

import "syscall"

// freeBytes is the space an unprivileged writer can still use on path's
// filesystem; ok is false when it cannot be read.
func freeBytes(path string) (int64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, false
	}
	return int64(st.Bavail) * int64(st.Bsize), true
}
