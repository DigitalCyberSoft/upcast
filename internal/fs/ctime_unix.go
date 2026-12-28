//go:build linux

package fs

import (
	"os"
	"syscall"
)

// ctimeMs returns the change time in epoch milliseconds.
func ctimeMs(info os.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ctim.Sec*1000 + st.Ctim.Nsec/1e6
	}
	return info.ModTime().UnixMilli()
}
