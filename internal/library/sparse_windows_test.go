//go:build windows

package library

import (
	"os"
	"syscall"
	"testing"
)

// fsctlSetSparse is FSCTL_SET_SPARSE.
const fsctlSetSparse = 0x000900C4

// markSparse flags a freshly created test file sparse, as a torrent client
// does on Windows before writing (libtorrent calls FSCTL_SET_SPARSE unless it
// preallocates). Without the flag NTFS allocates the whole extended range on
// SetEndOfFile, so a Write+Truncate fixture would have no hole at all -
// unlike Linux/macOS, where extending with ftruncate always leaves one.
func markSparse(t *testing.T, f *os.File) {
	t.Helper()
	rc, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var ioErr error
	if err := rc.Control(func(fd uintptr) {
		var n uint32
		ioErr = syscall.DeviceIoControl(syscall.Handle(fd), fsctlSetSparse, nil, 0, nil, 0, &n, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if ioErr != nil {
		t.Skipf("this filesystem does not support sparse files: %v", ioErr)
	}
}

// flushSparse forces the fixture's cached writes to disk before it is probed,
// so FSCTL_QUERY_ALLOCATED_RANGES sees clusters NTFS actually allocated (not
// only reserved for the lazy writer) and the expected prefix is
// deterministic.
func flushSparse(t *testing.T, f *os.File) {
	t.Helper()
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}
