package source

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSweepScratch(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TMP", os.Getenv("TMPDIR")) // Windows
	gone := exec.Command(os.Args[0], "-test.run=^$")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	mine := scratchDir("chunks")
	other := filepath.Join(scratchRoot(), fmt.Sprintf("fonts-%d-ABCDEFGH", os.Getppid()))
	killed := filepath.Join(scratchRoot(), fmt.Sprintf("chunks-%d-ABCDEFGH", gone.Process.Pid))
	strange := filepath.Join(scratchRoot(), "notes")
	for _, dir := range []string{mine, other, killed, strange} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	SweepScratch()
	for dir, want := range map[string]bool{mine: true, other: true, killed: false, strange: true} {
		if got := fileExists(dir); got != want {
			t.Errorf("%s is there: %v, want %v", filepath.Base(dir), got, want)
		}
	}
}
