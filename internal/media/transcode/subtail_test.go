package transcode

// subtail_test.go pins the fix for the server-crashing subtitle-tail race:
// on a seek the VTT consumer stops draining and calls stop() while the tail's
// 64-slot buffer is full, so the tail goroutine is blocked in a send. stop()
// must signal (not close the channel under the blocked sender) - closing it
// there panicked "send on closed channel" and took the whole server down.

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestTailSubtitleFileStopWhileBlocked(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "subtitle-track-0.sub")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	lines, stop, err := TailSubtitleFile(path)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // let Start seed last=0 before we append (tail-from-EOF)

	// Append far more than the 64-slot buffer and never drain: the tail reads
	// them on its next poll and blocks on a send once the buffer fills.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ {
		if _, err := f.WriteString("line " + strconv.Itoa(i) + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	time.Sleep(3 * DefaultTailInterval) // let a poll read the appends and block

	// stop() must return promptly and never panic (a panic in the tail goroutine
	// crashes the whole test binary, exactly as it crashed the server).
	returned := make(chan struct{})
	go func() { stop(); close(returned) }()
	select {
	case <-returned:
	case <-time.After(3 * time.Second):
		t.Fatal("stop() blocked - the tail goroutine never released")
	}

	// The tail goroutine is the sole closer: after stop the channel drains its
	// buffered lines and then closes cleanly.
	deadline := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-lines:
			if !ok {
				return // closed cleanly, no panic: fixed
			}
		case <-deadline:
			t.Fatal("channel never closed after stop()")
		}
	}
}

// TestTailSubtitleFileDeliversThenCloses covers the normal path: appended lines
// arrive in order, and stop() closes the channel.
func TestTailSubtitleFileDeliversThenCloses(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "subtitle-track-1.sub")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	lines, stop, err := TailSubtitleFile(path)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // let Start seed last=0 before we append (tail-from-EOF)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("hello\nworld\n") //nolint:errcheck
	f.Close()

	for _, want := range []string{"hello", "world"} {
		select {
		case got, ok := <-lines:
			if !ok {
				t.Fatalf("channel closed before %q", want)
			}
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %q", want)
		}
	}
	stop()
	select {
	case _, ok := <-lines:
		if ok {
			// A trailing line may still be buffered; drain to close.
			for range lines {
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("channel never closed after stop()")
	}
}
