//go:build !linux && !darwin

package fs

import "os"

// ctimeMs falls back to the modification time on platforms without a ctime.
func ctimeMs(info os.FileInfo) int64 {
	return info.ModTime().UnixMilli()
}
