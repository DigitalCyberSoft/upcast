package transcode

// tssplit_test.go exercises the TS splitter against REAL ffmpeg output: a
// generated test stream with keyframes on a known 2s grid is split on 4s map
// boundaries, and each produced segment must begin with a keyframe at its
// boundary. Skipped when ffmpeg/ffprobe are not installed.

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func segTestName(i int) string { return fmt.Sprintf("c%010d.ts", i) }

// genTestTS renders a 20s H.264+AAC MPEG-TS with keyframes exactly on 0,2,4..
func genTestTS(t *testing.T) string {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	out := filepath.Join(t.TempDir(), "src.ts")
	cmd := exec.Command(ffmpeg,
		"-loglevel", "error", "-nostats",
		"-f", "lavfi", "-i", "testsrc2=duration=20:size=320x180:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=20",
		"-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-force_key_frames", "expr:gte(t,n_forced*2)", "-sc_threshold", "0", "-g", "999",
		"-c:a", "aac",
		"-muxdelay", "0", "-muxpreload", "0",
		"-f", "mpegts", out, "-y",
	)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg test stream failed: %v (%s)", err, msg)
	}
	return out
}

// firstVideoKey returns the pts of a segment's first key-flagged video packet.
func firstVideoKey(t *testing.T, path string) float64 {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts_time,flags", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		i := strings.IndexByte(line, ',')
		if i <= 0 || !strings.Contains(line[i:], "K") {
			continue
		}
		v, err := strconv.ParseFloat(line[:i], 64)
		if err == nil {
			return v
		}
	}
	t.Fatalf("no key video packet in %s", path)
	return 0
}

func TestSplitTSCutsOnMapBoundaries(t *testing.T) {
	src := genTestTS(t)
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dir := t.TempDir()
	bounds := []float64{0, 4, 8, 12, 16} // 5 segments over 20s
	var produced []int
	tail, err := SplitTS(f, SplitSpec{
		Dir:      dir,
		Name:     segTestName,
		FirstIdx: 0,
		StartAt:  0,
		LastIdx:  -1,
		EndAt: func(i int) float64 {
			if i+1 < len(bounds) {
				return bounds[i+1]
			}
			return math.Inf(1)
		},
		OnSeg: func(i int) { produced = append(produced, i) },
	})
	if err != nil {
		t.Fatalf("SplitTS: %v", err)
	}
	if tail != 4 {
		t.Fatalf("tail = %d, want 4 (the open last segment)", tail)
	}
	if err := FinalizeSegment(dir, segTestName(tail)); err != nil {
		t.Fatalf("finalize tail: %v", err)
	}
	if len(produced) != 4 {
		t.Fatalf("OnSeg fired %d times (%v), want 4 cut segments", len(produced), produced)
	}
	for i := 0; i < 5; i++ {
		p := filepath.Join(dir, segTestName(i))
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("segment %d missing: %v", i, err)
		}
		got := firstVideoKey(t, p)
		if math.Abs(got-bounds[i]) > 0.15 {
			t.Errorf("segment %d starts at %v, want ~%v", i, got, bounds[i])
		}
	}
}

// TestSplitTSMidStartDropsPreRoll: a restarted run's seek lands EARLY (cue
// granularity); the splitter must drop everything before the requested map
// boundary so segment i always starts at Start(i).
func TestSplitTSMidStartDropsPreRoll(t *testing.T) {
	src := genTestTS(t)
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dir := t.TempDir()
	bounds := []float64{0, 4, 8, 12, 16}
	// Simulate: the run was restarted for segment 2 (t=8) but ffmpeg landed at
	// 0 (the whole stream is the pre-roll).
	tail, err := SplitTS(f, SplitSpec{
		Dir:      dir,
		Name:     segTestName,
		FirstIdx: 2,
		StartAt:  8,
		LastIdx:  -1,
		EndAt: func(i int) float64 {
			if i+1 < len(bounds) {
				return bounds[i+1]
			}
			return math.Inf(1)
		},
	})
	if err != nil {
		t.Fatalf("SplitTS: %v", err)
	}
	if tail != 4 {
		t.Fatalf("tail = %d, want 4", tail)
	}
	if err := FinalizeSegment(dir, segTestName(tail)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, segTestName(1))); !os.IsNotExist(err) {
		t.Error("pre-roll segment 1 must not exist")
	}
	got := firstVideoKey(t, filepath.Join(dir, segTestName(2)))
	if math.Abs(got-8) > 0.15 {
		t.Errorf("segment 2 starts at %v, want ~8 (pre-roll dropped)", got)
	}
}

// TestSplitTSLastIdxStops: a bounded side-run stops after cutting its last
// segment instead of consuming the rest of the stream.
func TestSplitTSLastIdxStops(t *testing.T) {
	src := genTestTS(t)
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dir := t.TempDir()
	bounds := []float64{0, 4, 8, 12, 16}
	var produced []int
	tail, err := SplitTS(f, SplitSpec{
		Dir:      dir,
		Name:     segTestName,
		FirstIdx: 0,
		StartAt:  0,
		LastIdx:  1, // stop after segment 1 is cut
		EndAt: func(i int) float64 {
			if i+1 < len(bounds) {
				return bounds[i+1]
			}
			return math.Inf(1)
		},
		OnSeg: func(i int) { produced = append(produced, i) },
	})
	if err != nil {
		t.Fatalf("SplitTS: %v", err)
	}
	if tail != -1 {
		t.Fatalf("tail = %d, want -1 (all requested segments cut)", tail)
	}
	if len(produced) != 2 || produced[0] != 0 || produced[1] != 1 {
		t.Fatalf("produced %v, want [0 1]", produced)
	}
	if _, err := os.Stat(filepath.Join(dir, segTestName(2))); !os.IsNotExist(err) {
		t.Error("segment 2 must not be produced with LastIdx=1")
	}
}
