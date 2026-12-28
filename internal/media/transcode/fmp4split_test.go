package transcode

// fmp4split_test.go exercises the fMP4 splitter against REAL ffmpeg output: a
// continuous fragmented-MP4 stream (the exact muxer flags the local HLS copy
// path uses, B-frames included) with keyframes on a known 2s grid is split on
// 4s map boundaries; each segment, played behind the shared init segment, must
// begin with a keyframe at its boundary. Skipped when ffmpeg/ffprobe are not
// installed.

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const fmp4TestBase = 10.0 // the constant timestamp base the copy path adds

func fmp4TestName(i int) string { return fmt.Sprintf("seg_%d.m4s", i) }

// genTestFMP4 renders a 20s H.264+AAC continuous fragmented MP4 with keyframes
// exactly on 0,2,4.. and absolute timestamps offset by fmp4TestBase.
func genTestFMP4(t *testing.T) string {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	out := filepath.Join(t.TempDir(), "src.mp4")
	cmd := exec.Command(ffmpeg,
		"-loglevel", "error", "-nostats",
		"-f", "lavfi", "-i", "testsrc2=duration=20:size=320x180:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=20",
		"-map", "0:v", "-map", "1:a",
		// veryfast keeps B-frames, so the first sample of a fragment carries a
		// composition offset the splitter must honor.
		"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-force_key_frames", "expr:gte(t,n_forced*2)", "-sc_threshold", "0", "-g", "999",
		"-c:a", "aac", "-ac", "2",
		"-muxdelay", "0", "-muxpreload", "0", "-output_ts_offset", strconv.FormatFloat(fmp4TestBase, 'f', -1, 64),
		"-f", "mp4", "-movflags", "+frag_keyframe+empty_moov+default_base_moof+frag_discont+skip_trailer",
		"-use_editlist", "0", "-avoid_negative_ts", "disabled",
		out, "-y",
	)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg test stream failed: %v (%s)", err, msg)
	}
	return out
}

// firstVideoKeyFMP4 returns the pts of the first key video packet of a media
// segment played behind init (what a player's MSE buffer receives).
func firstVideoKeyFMP4(t *testing.T, init []byte, seg string) float64 {
	t.Helper()
	body, err := os.ReadFile(seg)
	if err != nil {
		t.Fatalf("read %s: %v", seg, err)
	}
	joined := filepath.Join(t.TempDir(), "joined.mp4")
	if err := os.WriteFile(joined, append(append([]byte(nil), init...), body...), 0o644); err != nil {
		t.Fatal(err)
	}
	return firstVideoKey(t, joined)
}

func fmp4Bounds(bounds []float64) func(i int) float64 {
	return func(i int) float64 {
		if i+1 < len(bounds) {
			return bounds[i+1] + fmp4TestBase
		}
		return math.Inf(1)
	}
}

func TestSplitFMP4CutsOnMapBoundaries(t *testing.T) {
	src := genTestFMP4(t)
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dir := t.TempDir()
	bounds := []float64{0, 4, 8, 12, 16} // 5 segments over 20s
	var produced []int
	var init []byte
	inits := 0
	tail, err := SplitFMP4(f, SplitSpec{
		Dir:      dir,
		Name:     fmp4TestName,
		FirstIdx: 0,
		StartAt:  fmp4TestBase,
		LastIdx:  -1,
		EndAt:    fmp4Bounds(bounds),
		OnSeg:    func(i int) { produced = append(produced, i) },
	}, func(b []byte) { init = append([]byte(nil), b...); inits++ })
	if err != nil {
		t.Fatalf("SplitFMP4: %v", err)
	}
	if tail != 4 {
		t.Fatalf("tail = %d, want 4 (the open last segment)", tail)
	}
	if err := FinalizeSegment(dir, fmp4TestName(tail)); err != nil {
		t.Fatalf("finalize tail: %v", err)
	}
	if len(produced) != 4 {
		t.Fatalf("OnSeg fired %d times (%v), want 4 cut segments", len(produced), produced)
	}
	if inits != 1 || len(init) == 0 {
		t.Fatalf("onInit fired %d times with %d bytes, want once with the ftyp+moov", inits, len(init))
	}
	// The init handed out is exactly the stream's prefix, and ReadFMP4Init agrees.
	raw, _ := os.ReadFile(src)
	if !bytes.HasPrefix(raw, init) || !bytes.Equal(init[4:8], []byte("ftyp")) {
		t.Errorf("init is not the stream's ftyp+moov prefix")
	}
	rf, _ := os.Open(src)
	defer rf.Close()
	if got, err := ReadFMP4Init(rf); err != nil || !bytes.Equal(got, init) {
		t.Errorf("ReadFMP4Init = %d bytes (err %v), want the same %d-byte init", len(got), err, len(init))
	}
	for i := 0; i < 5; i++ {
		p := filepath.Join(dir, fmp4TestName(i))
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("segment %d missing: %v", i, err)
		}
		got := firstVideoKeyFMP4(t, init, p)
		if want := bounds[i] + fmp4TestBase; math.Abs(got-want) > 0.05 {
			t.Errorf("segment %d starts at %v, want %v", i, got, want)
		}
	}
}

// TestSplitFMP4MidStartDropsPreRoll: a restarted run's seek lands EARLY (cue
// granularity); the splitter must drop every fragment before the requested
// map boundary so segment i always starts at Start(i), while the init segment
// is still handed out.
func TestSplitFMP4MidStartDropsPreRoll(t *testing.T) {
	src := genTestFMP4(t)
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dir := t.TempDir()
	bounds := []float64{0, 4, 8, 12, 16}
	var init []byte
	// Simulate: the run was restarted for segment 2 (t=8) but ffmpeg landed at
	// 0 (the whole stream before 8 is the pre-roll).
	tail, err := SplitFMP4(f, SplitSpec{
		Dir:      dir,
		Name:     fmp4TestName,
		FirstIdx: 2,
		StartAt:  8 + fmp4TestBase,
		LastIdx:  -1,
		EndAt:    fmp4Bounds(bounds),
	}, func(b []byte) { init = append([]byte(nil), b...) })
	if err != nil {
		t.Fatalf("SplitFMP4: %v", err)
	}
	if tail != 4 {
		t.Fatalf("tail = %d, want 4", tail)
	}
	if err := FinalizeSegment(dir, fmp4TestName(tail)); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, 1} {
		if _, err := os.Stat(filepath.Join(dir, fmp4TestName(i))); !os.IsNotExist(err) {
			t.Errorf("pre-roll segment %d must not exist", i)
		}
	}
	if got := firstVideoKeyFMP4(t, init, filepath.Join(dir, fmp4TestName(2))); math.Abs(got-(8+fmp4TestBase)) > 0.05 {
		t.Errorf("segment 2 starts at %v, want %v (pre-roll dropped)", got, 8+fmp4TestBase)
	}
	// Every produced file is final (no .part left behind).
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".part") {
			t.Errorf("leftover partial segment %s", e.Name())
		}
	}
}

// TestSplitFMP4LastIdxStops: a bounded run stops after cutting its last
// segment instead of consuming the rest of the stream.
func TestSplitFMP4LastIdxStops(t *testing.T) {
	src := genTestFMP4(t)
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dir := t.TempDir()
	var produced []int
	tail, err := SplitFMP4(f, SplitSpec{
		Dir:      dir,
		Name:     fmp4TestName,
		FirstIdx: 0,
		StartAt:  fmp4TestBase,
		LastIdx:  1, // stop after segment 1 is cut
		EndAt:    fmp4Bounds([]float64{0, 4, 8, 12, 16}),
		OnSeg:    func(i int) { produced = append(produced, i) },
	}, nil)
	if err != nil {
		t.Fatalf("SplitFMP4: %v", err)
	}
	if tail != -1 {
		t.Fatalf("tail = %d, want -1 (all requested segments cut)", tail)
	}
	if len(produced) != 2 || produced[0] != 0 || produced[1] != 1 {
		t.Fatalf("produced %v, want [0 1]", produced)
	}
	if _, err := os.Stat(filepath.Join(dir, fmp4TestName(2))); !os.IsNotExist(err) {
		t.Error("segment 2 must not be produced with LastIdx=1")
	}
}

// packetSpans reads one segment played behind init with ffprobe (independent of
// the splitter's own parsing): the video's earliest presented picture, and the
// audio's first packet start, last packet end and packet count, in seconds.
func packetSpans(t *testing.T, init []byte, seg string) (vMin, aStart, aEnd float64, aCount int) {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	body, err := os.ReadFile(seg)
	if err != nil {
		t.Fatalf("read %s: %v", seg, err)
	}
	joined := filepath.Join(t.TempDir(), "joined.mp4")
	if err := os.WriteFile(joined, append(append([]byte(nil), init...), body...), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-show_entries", "packet=codec_type,pts_time,duration_time",
		"-of", "csv=p=0", joined).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", seg, err)
	}
	vMin, aStart = math.Inf(1), math.Inf(1)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, ",")
		if len(f) < 3 {
			continue
		}
		pts, err := strconv.ParseFloat(f[1], 64)
		if err != nil {
			continue
		}
		dur, _ := strconv.ParseFloat(f[2], 64) // N/A on a file's first audio packet

		switch f[0] {
		case "video":
			vMin = math.Min(vMin, pts)
		case "audio":
			aStart = math.Min(aStart, pts)
			aEnd = math.Max(aEnd, pts+dur)
			aCount++
		}
	}
	return vMin, aStart, aEnd, aCount
}

// splitAll splits src from segment `first` (a run started for it) and returns the
// init and each produced segment's path.
func splitAll(t *testing.T, src string, bounds []float64, first int, align bool) ([]byte, []string) {
	t.Helper()
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dir := t.TempDir()
	var init []byte
	tail, err := SplitFMP4(f, SplitSpec{
		Dir: dir, Name: fmp4TestName, FirstIdx: first, StartAt: bounds[first] + fmp4TestBase,
		LastIdx: -1, EndAt: fmp4Bounds(bounds), AlignAudio: align,
	}, func(b []byte) { init = append([]byte(nil), b...) })
	if err != nil {
		t.Fatalf("SplitFMP4: %v", err)
	}
	if err := FinalizeSegment(dir, fmp4TestName(tail)); err != nil {
		t.Fatalf("finalize tail: %v", err)
	}
	var segs []string
	for i := first; i <= tail; i++ {
		segs = append(segs, filepath.Join(dir, fmp4TestName(i)))
	}
	return init, segs
}

// With AlignAudio every segment's audio starts at its first displayed picture and
// runs on unbroken into the next segment; nothing is lost or duplicated.
func TestSplitFMP4AlignAudio(t *testing.T) {
	src := genTestFMP4(t)
	bounds := []float64{0, 4, 8, 12, 16}
	_, plain := splitAll(t, src, bounds, 0, false)
	init, segs := splitAll(t, src, bounds, 0, true)
	if len(segs) != len(plain) {
		t.Fatalf("%d aligned segments, %d plain", len(segs), len(plain))
	}
	plainCount, count := 0, 0
	misaligned := false
	prevEnd := 0.0
	for i, seg := range segs {
		_, _, _, pc := packetSpans(t, init, plain[i])
		plainCount += pc
		if i == 0 {
			// The run's first segment drops the audio before its first picture (the
			// encoder's priming frame here): it would belong to a previous segment.
			plainCount--
		}
		vMin, aStart, aEnd, c := packetSpans(t, init, seg)
		count += c
		// The un-aligned muxer starts a later segment's audio before its picture (the
		// B-frame reorder delay): the case this exists for.
		if _, pa, _, _ := packetSpans(t, init, plain[i]); i > 0 && pa < vMin-0.002 {
			misaligned = true
		}
		if i > 0 {
			if aStart < vMin-0.002 || aStart > vMin+0.024 {
				t.Errorf("segment %d: audio starts at %.4f, want within one frame after its first picture %.4f", i, aStart, vMin)
			}
			if math.Abs(aStart-prevEnd) > 0.0005 {
				t.Errorf("segment %d: audio starts at %.4f but segment %d's ends at %.4f", i, aStart, i-1, prevEnd)
			}
		}
		prevEnd = aEnd
	}
	if !misaligned {
		t.Error("the plain split already starts audio at the picture: this stream does not exercise alignment")
	}
	if count != plainCount {
		t.Errorf("aligned segments hold %d audio packets, the plain split %d: samples were lost or duplicated", count, plainCount)
	}
	// A run started mid-file drops the audio before its first segment's picture (it
	// belongs to the previous segment, which another run produced) and joins the
	// segments the full run produced exactly.
	_, mid := splitAll(t, src, bounds, 2, true)
	vMin, aStart, _, _ := packetSpans(t, init, mid[0])
	_, _, fullPrevEnd, _ := packetSpans(t, init, segs[1])
	if aStart < vMin-0.002 || math.Abs(aStart-fullPrevEnd) > 0.024 {
		t.Errorf("mid-file run: segment 2 audio starts at %.4f (picture %.4f, the full run's segment 1 ends at %.4f)", aStart, vMin, fullPrevEnd)
	}
	// Every aligned segment still decodes behind the init.
	ffmpeg, _ := exec.LookPath("ffmpeg")
	var all []byte
	all = append(all, init...)
	for _, seg := range segs {
		b, _ := os.ReadFile(seg)
		all = append(all, b...)
	}
	joined := filepath.Join(t.TempDir(), "all.mp4")
	os.WriteFile(joined, all, 0o644) //nolint:errcheck
	if out, err := exec.Command(ffmpeg, "-v", "error", "-i", joined, "-f", "null", "-").CombinedOutput(); err != nil || len(bytes.TrimSpace(out)) > 0 {
		t.Errorf("aligned stream does not decode cleanly: %v %s", err, out)
	}
}
