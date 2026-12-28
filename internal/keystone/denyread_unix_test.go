//go:build !windows

package keystone

import (
	"os"
	"testing"
)

// denyDirRead makes dir unlistable for the test process (mode 0o000) and
// restores it on cleanup. It reports whether the denial actually took
// effect: as root (or with CAP_DAC_OVERRIDE) permission bits are bypassed,
// so callers skip the unreadable-dir assertion rather than test nothing.
func denyDirRead(t *testing.T, dir string) bool {
	t.Helper()
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatalf("chmod %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	_, err := os.ReadDir(dir)
	return err != nil
}
