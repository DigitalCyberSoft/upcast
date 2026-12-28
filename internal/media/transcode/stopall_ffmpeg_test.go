//go:build !windows

package transcode

// stopall_ffmpeg_test.go proves the shutdown guarantee end to end with a REAL
// ffmpeg: StopAll must kill a running encode and return only once the process
// is gone. This is exactly what the server's shutdown() relies on so ffmpeg is
// never orphaned on restart. Skipped when ffmpeg is absent.

import (
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestStopAllKillsRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	// A long-running segmenting encode, like the real transcode.
	args := []string{
		"-loglevel", "quiet", "-re", "-f", "lavfi", "-i", "testsrc=size=32x32:rate=5", "-t", "30",
		"-f", "ssegment", "-segment_time", "1",
		"-segment_list", filepath.Join(dir, "chunks.csv"), "-segment_list_type", "csv",
		filepath.Join(dir, "c%03d.ts"),
	}
	m := New("ffmpeg", dir, dir, args)
	m.SetPrimary(true)
	if err := m.Start(func(error) {}); err != nil {
		t.Fatalf("start ffmpeg: %v", err)
	}
	pid := m.cmd.Process.Pid
	time.Sleep(400 * time.Millisecond) // let it actually run
	if !alive(pid) {
		t.Fatalf("ffmpeg %d should be running before StopAll", pid)
	}

	done := make(chan struct{})
	go func() { StopAll(); close(done) }()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("StopAll did not return within 6s")
	}

	if alive(pid) {
		t.Errorf("ffmpeg %d still alive after StopAll (would be orphaned on restart)", pid)
	}
	for _, li := range Live() {
		if li.ID == m.id {
			t.Errorf("module %d still registered after StopAll", m.id)
		}
	}
}
