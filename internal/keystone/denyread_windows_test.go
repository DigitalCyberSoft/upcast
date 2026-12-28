//go:build windows

package keystone

import (
	"os"
	"os/exec"
	"testing"
)

// denyDirRead makes dir unlistable for the test process and restores it on
// cleanup. Windows ignores POSIX mode bits for directories (os.Chmod only
// toggles the read-only attribute, which does not stop listing), so the
// denial is an explicit DACL deny ACE: Everyone (S-1-1-0) is denied
// FILE_LIST_DIRECTORY (icacls "RD") on dir itself. A deny ACE applies to the
// current user too, including an elevated admin, since SeBackupPrivilege is
// not enabled for os.ReadDir. It reports whether the denial actually took
// effect, so callers skip the assertion rather than test nothing.
func denyDirRead(t *testing.T, dir string) bool {
	t.Helper()
	const everyone = "*S-1-1-0"
	if out, err := exec.Command("icacls", dir, "/deny", everyone+":(RD)").CombinedOutput(); err != nil {
		t.Fatalf("icacls /deny %s: %v\n%s", dir, err, out)
	}
	// Registered after t.TempDir's cleanup, so it runs first (LIFO) and the
	// temp tree is removable again.
	t.Cleanup(func() {
		if out, err := exec.Command("icacls", dir, "/remove:d", everyone).CombinedOutput(); err != nil {
			t.Errorf("icacls /remove:d %s: %v\n%s", dir, err, out)
		}
	})
	_, err := os.ReadDir(dir)
	return err != nil
}
