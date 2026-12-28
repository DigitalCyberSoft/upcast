//go:build darwin

package fs

import (
	"os"
	"syscall"
)

// ctimeMs returns the change time in epoch milliseconds. On darwin
// syscall.Stat_t exposes the change time as Ctimespec (Linux uses Ctim).
func ctimeMs(info os.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ctimespec.Sec*1000 + st.Ctimespec.Nsec/1e6
	}
	return info.ModTime().UnixMilli()
}
