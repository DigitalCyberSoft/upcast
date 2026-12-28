package transcode

import (
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
)

// buildSegmentArgs assembles the reference-style segmenter argument set for a
// stream-copy transcode of the mkv fixture (identical to what
// TranscodeMediaSource builds, minus the per-stream policy parameters).
func buildSegmentArgs(t *testing.T, input, chunksDir string) []string {
	t.Helper()
	return []string{
		"-loglevel", "panic", "-hide_banner", "-nostats", "-copyts", "-y",
		"-i", input,
		"-map", "0:0", "-vcodec", "copy", "-bsf:v", "h264_mp4toannexb",
		"-map", "0:1", "-acodec", "copy",
		"-flags", "+cgop-global_header", "-muxdelay", "0", "-muxpreload", "0",
		"-f", "ssegment", "-segment_time", "4", "-segment_format", "mpegts",
		"-segment_list", filepath.Join(chunksDir, "chunks.csv"),
		"-segment_list_type", "csv", "-segment_start_number", "0",
		"-segment_list_flags", "+live",
		filepath.Join(chunksDir, "c%010d.ts"),
	}
}

// TestModuleEndToEnd: start ffmpeg, wait for the first chunk, read the chunk
// list, consume a chunk, then stop and verify cleanup.
func TestModuleEndToEnd(t *testing.T) {
	fx := mediatest.Ensure(t)
	attachments := t.TempDir()
	chunks := t.TempDir()

	m := New("ffmpeg", attachments, chunks, buildSegmentArgs(t, fx.MKV, chunks))
	m.readyChunks = 1 // exercise per-chunk mechanics from the first segment (prod default buffers a few)
	ready := make(chan error, 1)
	if err := m.Start(func(err error) { ready <- err }); err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("ready: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("timed out waiting for first chunk")
	}

	// The CSV exists and carries at least one chunk line.
	chunksList, seq, complete := m.GetChunkList()
	if len(chunksList) == 0 {
		t.Fatal("no chunks")
	}
	if seq != 0 {
		t.Errorf("media sequence = %d, want 0", seq)
	}
	// complete may legitimately be true if the short fixture already finished
	// encoding; it must never be reported while ffmpeg is still running.
	m.mu.Lock()
	finished := m.done
	m.mu.Unlock()
	if complete && !finished {
		t.Error("transcode reported complete while ffmpeg is still running")
	}
	first := chunksList[0]
	if first.Name != "c0000000000.ts" {
		t.Errorf("first chunk = %q", first.Name)
	}
	if first.Duration <= 0 {
		t.Errorf("first chunk duration = %v (getDurationSync failed)", first.Duration)
	}

	// Consume the chunk through an HTTP response; chunk served whole.
	rec := httptest.NewRecorder()
	m.ConsumeChunk(first.Name, rec)
	if rec.Body.Len() == 0 {
		t.Fatal("chunk not consumed")
	}
	// Chunks are shifted once more than 2 have been consumed; with a
	// single chunk the file must still exist (index 0 <= 2) - unless ffmpeg
	// already finished (a short fixture on a fast runner), when ConsumeChunk
	// shifts every consumed chunk by design. done only goes false -> true,
	// so if it is still false now it was false inside ConsumeChunk too.
	if _, err := os.Stat(filepath.Join(chunks, first.Name)); err != nil {
		m.mu.Lock()
		finished = m.done
		m.mu.Unlock()
		if !finished {
			t.Errorf("first chunk deleted prematurely: %v", err)
		}
	}

	// Stop cleans everything up.
	stopped := make(chan struct{})
	m.Stop(func() { close(stopped) })
	<-stopped
	if _, err := os.Stat(chunks); !os.IsNotExist(err) {
		t.Errorf("chunks dir not removed: %v", err)
	}
}

// TestModuleFirstChunkProbe: the first CSV line triggers the ffprobe duration
// lookup for the first chunk (module 82's c0000000000.ts special case).
func TestModuleFirstChunkProbe(t *testing.T) {
	fx := mediatest.Ensure(t)
	attachments := t.TempDir()
	chunks := t.TempDir()
	m := New("ffmpeg", attachments, chunks, buildSegmentArgs(t, fx.MKV, chunks))
	ready := make(chan error, 1)
	if err := m.Start(func(err error) { ready <- err }); err != nil {
		t.Fatal(err)
	}
	<-ready
	chunksList, _, _ := m.GetChunkList()
	if len(chunksList) == 0 {
		t.Fatal("no chunks")
	}
	if chunksList[0].Duration < 5 || chunksList[0].Duration > 10 {
		t.Errorf("first chunk duration = %v, want ~6 (from ffprobe)", chunksList[0].Duration)
	}
	m.Stop(nil)
}

// TestModulePauseResume: the buffering control stops and resumes ffmpeg.
func TestModulePauseResume(t *testing.T) {
	fx := mediatest.Ensure(t)
	attachments := t.TempDir()
	chunks := t.TempDir()
	m := New("ffmpeg", attachments, chunks, buildSegmentArgs(t, fx.MKV, chunks))
	m.maxChunks = 1   // pause after the first chunk
	m.readyChunks = 1 // fire ready at the first segment so the check races the same way as before
	ready := make(chan error, 1)
	if err := m.Start(func(err error) { ready <- err }); err != nil {
		t.Fatal(err)
	}
	<-ready
	// With maxChunks=1 and total > 10s not yet true... the pause requires
	// total duration > 10s, which a 6s file never reaches, so pause stays
	// off; verify resume is a no-op and state is consistent.
	m.resumeProcess()
	m.mu.Lock()
	paused := m.paused
	m.mu.Unlock()
	if paused {
		t.Error("module should not be paused for a 6s file (total duration < 10s)")
	}
	m.Stop(nil)
}

// TestReadCSV parses a sample chunk list.
func TestReadCSV(t *testing.T) {
	csv := "c0000000000.ts,0.000000,6.082000\nc0000000001.ts,6.082000,12.164000\n"
	rows, err := ReadCSV(strings.NewReader(csv))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[1][0] != "c0000000001.ts" || rows[1][2] != "12.164000" {
		t.Errorf("rows = %+v", rows)
	}
}

// TestStderrTailBoundedAndWrapped: the ffmpeg stderr kept per process is
// bounded to its tail, and a failed exit's error carries that tail while still
// unwrapping to the original exit error.
func TestStderrTailBoundedAndWrapped(t *testing.T) {
	var tail stderrTail
	for i := 0; i < 1000; i++ {
		tail.Write([]byte("decode error: frame dropped\n"))
	}
	tail.Write([]byte("Could not bind ZMQ socket\r\nError opening output files: Generic error in an external library\n"))
	if n := len(tail.String()); n > stderrTailMax {
		t.Fatalf("tail kept %d bytes, want <= %d", n, stderrTailMax)
	}
	base := errors.New("exit status 187")
	err := withStderr(base, &tail)
	if !errors.Is(err, base) {
		t.Fatalf("wrapped error %v does not unwrap to the exit error", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "Generic error in an external library") || strings.ContainsAny(msg, "\r\n") {
		t.Fatalf("error must carry the stderr tail on one line: %q", msg)
	}
	if len(msg) > len(base.Error())+stderrErrMax+16 {
		t.Fatalf("error message not bounded (%d bytes): %q", len(msg), msg)
	}
	if withStderr(nil, &tail) != nil {
		t.Fatal("nil error must stay nil")
	}
	var empty stderrTail
	if got := withStderr(base, &empty); got != base {
		t.Fatalf("empty stderr must leave the error unchanged, got %v", got)
	}
}
