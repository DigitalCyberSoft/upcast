package transcode

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestStopWaitsForTheListReader: the folder goes when nobody reads in it any more, or Windows keeps it.
func TestStopWaitsForTheListReader(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "chunks")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := New("ffmpeg", t.TempDir(), dir, nil)
	m.tail = NewLineTail(filepath.Join(dir, "chunks.csv"), time.Hour)
	m.done = true // ffmpeg has ended, and the reader is still at the last line
	stopped := make(chan struct{})
	go m.Stop(func() { close(stopped) })
	select {
	case <-stopped:
		t.Fatal("did not wait")
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("removed too early: %v", err)
	}
	close(m.tail.doneCh)
	<-stopped
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("still there: %v", err)
	}
}
