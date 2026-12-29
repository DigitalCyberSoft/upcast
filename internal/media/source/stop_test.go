package source

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
)

// TestSeekableStopLeavesNothing: a cast that stops takes its folders along, also when a device is
// still loading a segment, which on Windows keeps the folder from being removed for that long.
func TestSeekableStopLeavesNothing(t *testing.T) {
	hls := startSeekableHLS(t, mediatest.Ensure(t).MKV)
	dirs := []string{hls.chunksDir, hls.attachmentsDir}
	for _, v := range hls.vstores {
		dirs = append(dirs, v.dir)
	}
	segments, _ := filepath.Glob(filepath.Join(hls.chunksDir, "*.ts"))
	if len(segments) == 0 {
		t.Fatal("no segment to load")
	}
	device, err := os.Open(segments[0])
	if err != nil {
		t.Fatal(err)
	}
	hls.Stop(nil)
	time.AfterFunc(500*time.Millisecond, func() { device.Close() })
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var left []string
		for _, d := range dirs {
			if fileExists(d) {
				left = append(left, d)
			}
		}
		if len(left) == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("still there: %v", left)
		}
	}
}
