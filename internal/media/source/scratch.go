package source

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// What ffmpeg makes for a cast goes into folders like chunks-4711-ABCDEFGH, with the number of the
// process that made them.
func scratchRoot() string { return filepath.Join(os.TempDir(), "upcast-cast") }

// scratchDir names a new one; the caller makes it. The end is random: folders named by the time were
// shared by two streams that started in the same millisecond, and stopping one took the files of the
// other. It is short as well, as the azmq socket in it may have a path of about a hundred characters
// at most.
func scratchDir(kind string) string {
	return filepath.Join(scratchRoot(), fmt.Sprintf("%s-%d-%s", kind, os.Getpid(), rand.Text()[:8]))
}

// SweepScratch removes the folders of servers that were killed. A server that stops takes its own
// along.
func SweepScratch() {
	dirs, err := os.ReadDir(scratchRoot())
	if err != nil {
		return // nothing was cast on this computer yet
	}
	for _, d := range dirs {
		part := strings.Split(d.Name(), "-")
		if len(part) != 3 {
			continue
		}
		pid, err := strconv.Atoi(part[1])
		if err != nil || pid == os.Getpid() || running(pid) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(scratchRoot(), d.Name())); err != nil {
			hlsDebugf("left over from process %d: %v", pid, err)
		}
	}
}

func running(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	defer p.Release()
	if runtime.GOOS == "windows" {
		return true // there FindProcess has looked already
	}
	err = p.Signal(syscall.Signal(0)) // sends nothing, only asks
	return err == nil || errors.Is(err, os.ErrPermission)
}
