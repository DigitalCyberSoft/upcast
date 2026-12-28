package localhls

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
	"github.com/DigitalCyberSoft/upcast/internal/media/transcode"
)

// TestBuildPlanHEVC: the HEVC fixture (hevc video + aac audio) yields a Plan
// with both a video and an audio stream and a real duration.
func TestBuildPlanHEVC(t *testing.T) {
	fx := mediatest.Ensure(t)
	if fx.HEVC == "" {
		t.Skip("no HEVC fixture (libx265 unavailable)")
	}
	plan, err := buildPlan(fx.HEVC, DefaultSegmentSeconds, 0, Reencode)
	if err != nil {
		t.Fatalf("buildPlan: %v", err)
	}
	if !plan.HasVideo {
		t.Errorf("HasVideo = false, want true")
	}
	if !plan.HasAudio {
		t.Errorf("HasAudio = false, want true")
	}
	if plan.Duration < 5 || plan.Duration > 7 {
		t.Errorf("Duration = %v, want ~6s", plan.Duration)
	}
	if got := plan.SegmentCount(); got != 2 {
		t.Errorf("SegmentCount = %d, want 2 (6s / 4s)", got)
	}
}

// TestBuildPlanVideoCopy: a copy plan stream-copies the video into the container
// its codec needs, as ONE continuous stream on stdout for the splitter (never
// ffmpeg's HLS muxer, never libx264/force_key_frames). HEVC rides fragmented MP4
// (hvc1 tag, version 7 playlist with an EXT-X-MAP init, &vcopy=fmp4 segments);
// HEVC cannot ride MPEG-TS (hls.js/MSE never plays it there), so asking for that
// re-encodes; H.264 rides MPEG-TS (Annex-B bsf, &vcopy=1); a downscale and the
// UPCAST_HLS_FMP4=0 switch re-encode. This is what keeps HEVC 10-bit intact on
// the TV and lets an audio-only boost avoid a video re-encode.
func TestBuildPlanVideoCopy(t *testing.T) {
	fx := mediatest.Ensure(t)
	if fx.HEVC == "" {
		t.Skip("no HEVC fixture (libx265 unavailable)")
	}
	plan, err := buildPlan(fx.HEVC, DefaultSegmentSeconds, 0, CopyFMP4)
	if err != nil {
		t.Fatalf("buildPlan: %v", err)
	}
	if plan.Delivery() != CopyFMP4 || !plan.VideoCopy() {
		t.Fatalf("Delivery() = %v, want copy-fmp4 for an HEVC fMP4 request", plan.Delivery())
	}
	if plan.segMap == nil || plan.segMap.Count() == 0 {
		t.Fatal("copy plan has no keyframe segMap")
	}
	if plan.videoTag != "hvc1" || plan.videoBSF != "" {
		t.Errorf("fMP4 HEVC wants tag hvc1 and no Annex-B bsf, got tag %q bsf %q", plan.videoTag, plan.videoBSF)
	}
	args := strings.Join(plan.runArgs(0, plan.AudioStream, 1, t.TempDir()), " ")
	for _, want := range []string{
		"-copyts", "-c:v copy", "-tag:v hvc1", "-c:a aac", "-ac 2",
		"-output_ts_offset 10", "-f mp4",
		"-movflags +frag_keyframe+empty_moov+default_base_moof+frag_discont+skip_trailer",
		"-use_editlist 0", "-avoid_negative_ts disabled", "pipe:1",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("fMP4 copy args missing %q:\n%s", want, args)
		}
	}
	for _, notWant := range []string{"libx264", "force_key_frames", "-f hls", "-bsf:v", "-ss "} {
		if strings.Contains(args, notWant) {
			t.Errorf("fMP4 copy args must not contain %q:\n%s", notWant, args)
		}
	}
	pl := plan.MediaPlaylistAudio("/x.mkv", plan.AudioStream, 1)
	for _, want := range []string{"#EXT-X-VERSION:7", `#EXT-X-MAP:URI="/x.mkv?hls=init&vcopy=fmp4&fmt=3"`, "/x.mkv?hls=seg&n=0&vcopy=fmp4"} {
		if !strings.Contains(pl, want) {
			t.Errorf("fMP4 playlist missing %q:\n%s", want, pl)
		}
	}
	if plan.SegmentMIME() != FMP4ContentType || plan.segName(3) != "seg_3.m4s" {
		t.Errorf("fMP4 segments: MIME %q name %q", plan.SegmentMIME(), plan.segName(3))
	}

	// HEVC-in-TS decodes on a chip but never plays through MSE: re-encode.
	ts, err := buildPlan(fx.HEVC, DefaultSegmentSeconds, 0, CopyTS)
	if err != nil {
		t.Fatalf("buildPlan HEVC CopyTS: %v", err)
	}
	if ts.Delivery() != Reencode {
		t.Errorf("HEVC CopyTS request: delivery %v, want reencode", ts.Delivery())
	}

	// H.264 rides MPEG-TS.
	h, err := buildPlan(fx.MP4, DefaultSegmentSeconds, 0, CopyTS)
	if err != nil {
		t.Fatalf("buildPlan h264: %v", err)
	}
	if h.Delivery() != CopyTS || h.videoBSF != "h264_mp4toannexb" {
		t.Fatalf("h264 CopyTS: delivery %v bsf %q", h.Delivery(), h.videoBSF)
	}
	hargs := strings.Join(h.runArgs(0, h.AudioStream, 1, t.TempDir()), " ")
	for _, want := range []string{"-copyts", "-c:v copy", "-bsf:v h264_mp4toannexb", "-output_ts_offset 10", "-f mpegts", "pipe:1"} {
		if !strings.Contains(hargs, want) {
			t.Errorf("TS copy args missing %q:\n%s", want, hargs)
		}
	}
	hpl := h.MediaPlaylistAudio("/x.mp4", h.AudioStream, 1)
	if !strings.Contains(hpl, "vcopy=1") || strings.Contains(hpl, "EXT-X-MAP") || !strings.Contains(hpl, "#EXT-X-VERSION:3") {
		t.Errorf("TS copy playlist wants &vcopy=1, version 3 and no EXT-X-MAP:\n%s", hpl)
	}
	if h.SegmentMIME() != SegmentContentType || h.segName(3) != "seg_3.ts" {
		t.Errorf("TS segments: MIME %q name %q", h.SegmentMIME(), h.segName(3))
	}

	// A downscale (?maxh) cannot stream-copy: it must fall back to re-encode.
	dp, err := buildPlan(fx.HEVC, DefaultSegmentSeconds, 240, CopyFMP4)
	if err != nil {
		t.Fatalf("buildPlan downscale: %v", err)
	}
	if dp.VideoCopy() {
		t.Errorf("a downscale plan must NOT be copy mode (delivery %v)", dp.Delivery())
	}

	// UPCAST_HLS_FMP4=0 switches the fMP4 copy off (HEVC back to the re-encode).
	fmp4Enabled = false
	defer func() { fmp4Enabled = true }()
	off, err := buildPlan(fx.HEVC, DefaultSegmentSeconds, 0, CopyFMP4)
	if err != nil {
		t.Fatalf("buildPlan fMP4 disabled: %v", err)
	}
	if off.Delivery() != Reencode {
		t.Errorf("fMP4 disabled: delivery %v, want reencode", off.Delivery())
	}
}

// TestMediaPlaylistVOD: the playlist is a complete VOD list - every segment,
// an EXT-X-ENDLIST, and absolute-path segment URIs carrying ?hls=seg&n=N.
func TestMediaPlaylistVOD(t *testing.T) {
	plan := &Plan{Path: "/x", Duration: 10, HasVideo: true, HasAudio: true, SegmentSec: 4}
	pl := plan.MediaPlaylist("/Boat%20Story.mkv")
	if !strings.HasPrefix(pl, "#EXTM3U") {
		t.Errorf("missing #EXTM3U: %q", pl)
	}
	if !strings.Contains(pl, "#EXT-X-PLAYLIST-TYPE:VOD") {
		t.Errorf("missing VOD type:\n%s", pl)
	}
	if !strings.Contains(pl, "#EXT-X-ENDLIST") {
		t.Errorf("missing ENDLIST (VOD requires it):\n%s", pl)
	}
	// 10s / 4s = 3 segments (4, 4, 2).
	for n := 0; n < 3; n++ {
		want := "/Boat%20Story.mkv?hls=seg&n=" + strconv.Itoa(n)
		if !strings.Contains(pl, want) {
			t.Errorf("playlist missing segment URI %q:\n%s", want, pl)
		}
	}
	if strings.Contains(pl, "n=3") {
		t.Errorf("playlist has an extra segment:\n%s", pl)
	}
	// Last segment carries only the 2s remainder.
	if !strings.Contains(pl, "#EXTINF:2.000000,") {
		t.Errorf("last segment EXTINF should be 2s:\n%s", pl)
	}
}

// TestRunArgs: the continuous session command seeks to the session's first
// segment, forces IDRs on segment boundaries, re-encodes to H.264 + stereo AAC,
// and emits absolute-timestamped MPEG-TS segments via ffmpeg's HLS segmenter
// (no -copyts, no per-segment -t/pipe). Issue #114.
func TestRunArgs(t *testing.T) {
	t.Setenv("UPCAST_HLS_HWACCEL", "0") // assert the software (libx264) arg shape regardless of the host GPU
	plan := &Plan{Path: "/movie.mkv", Duration: 12, HasVideo: true, VideoStream: 0, HasAudio: true, AudioStream: 2, SegmentSec: 4}
	joined := strings.Join(plan.runArgs(1, 2, 1, "/tmp/seg"), " ")
	for _, want := range []string{
		"-ss 4", "-i /movie.mkv",
		"-map 0:0", "-map 0:2",
		"-c:v libx264", "-pix_fmt yuv420p", "-profile:v high",
		"-force_key_frames expr:gte(t,n_forced*4)",
		"-c:a aac", "-ac 2",
		"-output_ts_offset 4",
		"-f hls", "-hls_time 4", "-start_number 1",
		filepath.Join("/tmp/seg", "seg_%d.ts"), // the OS's separator (\tmp\seg\... on Windows)
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("runArgs missing %q in:\n%s", want, joined)
		}
	}
	for _, notWant := range []string{"-copyts", "pipe:1", "-t 4", "-readrate", "-readrate_initial_burst"} {
		if strings.Contains(joined, notWant) {
			t.Errorf("runArgs must not contain %q (per-segment leftover) in:\n%s", notWant, joined)
		}
	}
	// A session that starts at segment 0 must not input-seek.
	if s0 := strings.Join(plan.runArgs(0, 2, 1, "/tmp/seg"), " "); strings.Contains(s0, "-ss ") {
		t.Errorf("runArgs(0) should not seek:\n%s", s0)
	}
}

// TestWriteSegmentProducesH264AAC exercises ffmpeg on the real HEVC fixture and
// proves - via ffprobe - that the delivered segment is H.264 video + AAC audio
// in an MPEG-TS (issue #104's core guarantee: an undecodable HEVC source is
// served to the browser as browser-playable H.264/AAC).
func TestWriteSegmentProducesH264AAC(t *testing.T) {
	if _, err := exec.LookPath(FFmpegPath); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	fx := mediatest.Ensure(t)
	if fx.HEVC == "" {
		t.Skip("no HEVC fixture (libx265 unavailable)")
	}
	plan, err := buildPlan(fx.HEVC, DefaultSegmentSeconds, 0, Reencode)
	if err != nil {
		t.Fatalf("buildPlan: %v", err)
	}
	defer plan.Close()
	out := filepath.Join(t.TempDir(), "seg0.ts")
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.WriteSegment(context.Background(), f, 0); err != nil {
		f.Close()
		t.Fatalf("WriteSegment: %v", err)
	}
	f.Close()
	if fi, err := os.Stat(out); err != nil || fi.Size() == 0 {
		t.Fatalf("segment empty: stat=%v", err)
	}

	video, audio, format := probeSegment(t, out)
	if video != "h264" {
		t.Errorf("segment video codec = %q, want h264 (source was HEVC)", video)
	}
	if audio != "aac" {
		t.Errorf("segment audio codec = %q, want aac", audio)
	}
	if !strings.Contains(format, "mpegts") {
		t.Errorf("segment format = %q, want mpegts", format)
	}
}

// TestMaxHeightPreviewDownscales proves the ?maxh=240 preview path (the hover
// card) actually delivers a 240-tall segment with the cheapest encode, while
// maxh=0 (the "This device" player) stays source resolution. This is the fix
// for "the preview is a full source-resolution CRF-20 encode".
func TestMaxHeightPreviewDownscales(t *testing.T) {
	if _, err := exec.LookPath(FFmpegPath); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	fx := mediatest.Ensure(t)
	if fx.HEVC == "" {
		t.Skip("no HEVC fixture (libx265 unavailable)")
	}
	t.Setenv("UPCAST_HLS_HWACCEL", "0") // assert the software downscale/preset arg shape regardless of the host GPU
	plan, err := buildPlan(fx.HEVC, DefaultSegmentSeconds, 240, Reencode)
	if err != nil {
		t.Fatalf("buildPlan maxh=240: %v", err)
	}
	defer plan.Close()
	// Plumbing: downscale filter, cheapest preset, and a height-tagged playlist.
	args := strings.Join(plan.runArgs(0, plan.AudioStream, 1, t.TempDir()), " ")
	// 240p is a 16:9 box (426x240), not just a height: the 640x360 fixture fits it exactly.
	if !strings.Contains(args, "-vf scale=426:240") {
		t.Errorf("runArgs missing the 240p box downscale:\n%s", args)
	}
	// A bounded bitrate: a rung without a VBV cap cost as much as the original.
	if !strings.Contains(args, "-maxrate ") || !strings.Contains(args, "-bufsize ") {
		t.Errorf("runArgs missing the rate cap:\n%s", args)
	}
	if !strings.Contains(args, "-preset ultrafast") {
		t.Errorf("preview must use the cheapest preset:\n%s", args)
	}
	if pl := plan.MediaPlaylist("/x.mkv"); !strings.Contains(pl, "&maxh=240") {
		t.Errorf("height-specific playlist must carry maxh in its segment URIs:\n%s", pl)
	}
	// Real ffmpeg output really is 240 tall.
	out := filepath.Join(t.TempDir(), "seg0.ts")
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.WriteSegment(context.Background(), f, 0); err != nil {
		f.Close()
		t.Fatalf("WriteSegment: %v", err)
	}
	f.Close()
	res, err := probe.ProbeMedia(out, false)
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	gotH := 0
	for i := range res.Streams {
		if res.Streams[i].CodecType == "video" {
			gotH = res.Streams[i].Height
			break
		}
	}
	if gotH != 240 {
		t.Errorf("preview segment height = %d, want 240", gotH)
	}
	// Regression: the full-res (maxh=0) plan never downscales.
	full, err := buildPlan(fx.HEVC, DefaultSegmentSeconds, 0, Reencode)
	if err != nil {
		t.Fatal(err)
	}
	defer full.Close()
	if fargs := strings.Join(full.runArgs(0, full.AudioStream, 1, t.TempDir()), " "); strings.Contains(fargs, "scale=") {
		t.Errorf("full-res plan must not downscale:\n%s", fargs)
	}
}

// probeSegment probes path (with the same ffprobe wrapper the server uses) and
// returns the first video codec, first audio codec, and container format.
func probeSegment(t *testing.T, path string) (video, audio, format string) {
	t.Helper()
	res, err := probe.ProbeMedia(path, false)
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	format = res.Format.FormatName
	for i := range res.Streams {
		s := &res.Streams[i]
		if s.CodecType == "video" && video == "" {
			video = s.CodecName
		}
		if s.CodecType == "audio" && audio == "" {
			audio = s.CodecName
		}
	}
	return video, audio, format
}

// TestSessionSegmentsAreGapless is the issue #114 regression. The continuous
// session must cut consecutive segments whose AUDIO is exactly gapless across
// each boundary - the next segment's first audio packet lands one frame after
// the previous segment's last, with NO overlap and NO gap.
//
// The old per-segment transcode re-primed the AAC encoder for every segment, so
// each segment's audio began ~a frame early and OVERLAPPED its neighbour at the
// cut (next.first < prev.last). Headless Chrome's null audio sink decoded that
// anyway, but a real browser's audio renderer fell silent on the discontinuity
// at the first boundary - "video plays, no audio". A single continuous encode
// primes once and cuts on frame boundaries, so the audio is truly contiguous.
func TestSessionSegmentsAreGapless(t *testing.T) {
	if _, err := exec.LookPath(FFmpegPath); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	fx := mediatest.Ensure(t)
	if fx.MP4 == "" {
		t.Skip("no MP4 fixture")
	}
	// 2s segments over the ~6s fixture ⇒ 3 segments (two interior boundaries).
	plan, err := buildPlan(fx.MP4, 2.0, 0, Reencode)
	if err != nil {
		t.Fatalf("buildPlan: %v", err)
	}
	defer plan.Close()
	if plan.SegmentCount() < 3 {
		t.Skipf("fixture too short: %d segments", plan.SegmentCount())
	}
	if !plan.HasAudio {
		t.Skip("fixture has no audio")
	}

	dir := t.TempDir()
	// Produce segments 0,1,2 through the real serve entry point (WriteSegment);
	// they are cut by ONE continuous session, so their audio must chain.
	first := make([]float64, 3)
	last := make([]float64, 3)
	for n := 0; n < 3; n++ {
		out := filepath.Join(dir, "seg"+strconv.Itoa(n)+".ts")
		f, err := os.Create(out)
		if err != nil {
			t.Fatal(err)
		}
		if err := plan.WriteSegment(context.Background(), f, n); err != nil {
			f.Close()
			t.Fatalf("WriteSegment(%d): %v", n, err)
		}
		f.Close()
		first[n], last[n] = audioPTSRange(t, out)
	}

	// One AAC frame is 1024 samples; at 44.1/48 kHz that is 0.0213-0.0232 s. A
	// gapless boundary sits in that band: strictly positive (no overlap - the
	// bug) and at most ~1.5 frames (no dropped audio).
	const frame = 1024.0 / 44100.0 // ~0.02322 s (upper bound across common rates)
	for n := 0; n < 2; n++ {
		gap := first[n+1] - last[n]
		if gap <= 0 {
			t.Errorf("boundary %d→%d OVERLAPS by %.4fs (seg%d.last=%.4f seg%d.first=%.4f): audio not continuous (issue #114)",
				n, n+1, -gap, n, last[n], n+1, first[n+1])
		}
		if gap > 1.5*frame {
			t.Errorf("boundary %d→%d has a %.4fs gap (> ~1.5 audio frames): dropped audio (seg%d.last=%.4f seg%d.first=%.4f)",
				n, n+1, gap, n, last[n], n+1, first[n+1])
		}
	}
}

// audioPTSRange returns the first and last audio packet presentation times (in
// seconds) of an MPEG-TS segment.
func audioPTSRange(t *testing.T, path string) (first, last float64) {
	t.Helper()
	out, err := exec.Command(probe.FFprobePath, "-v", "error", "-select_streams", "a:0",
		"-show_entries", "packet=pts_time", "-of", "default=nokey=1:noprint_wrappers=1", path).Output()
	if err != nil {
		t.Fatalf("ffprobe packets %s: %v", path, err)
	}
	var pts []float64
	for _, tok := range strings.Fields(string(out)) {
		if v, err := strconv.ParseFloat(tok, 64); err == nil {
			pts = append(pts, v)
		}
	}
	if len(pts) == 0 {
		t.Fatalf("no audio packets in %s", path)
	}
	return pts[0], pts[len(pts)-1]
}

// genIrregularKeyframes renders a 30s H.264+AAC mkv whose keyframes sit at
// irregular, scene-cut-like times (dense pairs and long gaps): the shape on
// which ffmpeg's HLS muxer cuts differently from the keyframe map.
func genIrregularKeyframes(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath(FFmpegPath); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	out := filepath.Join(t.TempDir(), "irregular.mkv")
	cmd := exec.Command(FFmpegPath, "-loglevel", "error", "-nostats",
		"-f", "lavfi", "-i", "testsrc2=duration=30:size=320x180:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=30",
		"-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-force_key_frames", "0,1.0,4.5,5.2,9.9,12.3,13.0,17.8,21.0,22.1,26.4",
		"-sc_threshold", "0", "-g", "9999",
		"-c:a", "aac", out, "-y")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("fixture render failed: %v (%s)", err, msg)
	}
	return out
}

// firstPTS writes segment n of plan (served to client, fMP4 behind init) to a
// file and returns the pts of its first key video packet and first audio packet.
func firstPTS(t *testing.T, plan *Plan, init []byte, n int, client string) (video, audio float64) {
	t.Helper()
	var buf bytes.Buffer
	if err := plan.WriteSegmentAudio(context.Background(), &buf, n, plan.AudioStream, 1, client); err != nil {
		t.Fatalf("segment %d (client %s): %v", n, client, err)
	}
	path := filepath.Join(t.TempDir(), plan.segName(n))
	if err := os.WriteFile(path, append(append([]byte(nil), init...), buf.Bytes()...), 0o644); err != nil {
		t.Fatal(err)
	}
	return firstPacketPTS(t, path, "v:0", true), firstPacketPTS(t, path, "a:0", false)
}

func firstPacketPTS(t *testing.T, path, stream string, key bool) float64 {
	t.Helper()
	out, err := exec.Command(probe.FFprobePath, "-v", "error", "-select_streams", stream,
		"-show_entries", "packet=pts_time,flags", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(strings.TrimSpace(line), ",")
		if len(f) < 2 || (key && !strings.Contains(f[1], "K")) {
			continue
		}
		if v, err := strconv.ParseFloat(f[0], 64); err == nil {
			return v
		}
	}
	t.Fatalf("no %s packet in %s", stream, path)
	return 0
}

// TestCopySessionsCutOnKeyframeMap is the drift regression. Every segment a copy
// session serves must START exactly at the keyframe map's boundary (the
// playlist's timeline), for a session run from the start AND for one restarted
// mid-file by a seek, in both copy containers. ffmpeg's HLS muxer used to cut
// copy streams on a grid anchored at each run's first packet, which drifts from
// the map on irregular keyframes (20s behind within 90s on a real x265
// episode): the playlist's segment n then held earlier content, seeks landed
// wrong and the end of the file was never requested. The fMP4 init from the
// one-shot must also equal a mid-file run's: the player keeps the first init.
func TestCopySessionsCutOnKeyframeMap(t *testing.T) {
	src := genIrregularKeyframes(t)
	for _, d := range []Delivery{CopyTS, CopyFMP4} {
		t.Run(d.String(), func(t *testing.T) {
			plan, err := buildPlan(src, DefaultSegmentSeconds, 0, d)
			if err != nil {
				t.Fatalf("buildPlan: %v", err)
			}
			defer plan.Close()
			if plan.Delivery() != d {
				t.Fatalf("delivery %v, want %v", plan.Delivery(), d)
			}
			n := plan.SegmentCount()
			if n < 5 {
				t.Fatalf("keyframe map has %d segments, want >= 5", n)
			}
			var init []byte
			if d == CopyFMP4 {
				if init, err = plan.InitSegment(context.Background(), plan.AudioStream); err != nil {
					t.Fatalf("InitSegment: %v", err)
				}
			}
			check := func(i int, client string) {
				v, a := firstPTS(t, plan, init, i, client)
				want := plan.segmentStart(i) + copyTimeBase
				if math.Abs(v-want) > 0.01 {
					t.Errorf("client %s segment %d starts at %.3f, want %.3f (the map boundary)", client, i, v, want)
				}
				if math.Abs(a-v) > 0.5 {
					t.Errorf("client %s segment %d audio starts at %.3f, %.3fs from its video", client, i, a, a-v)
				}
			}
			for i := 0; i < n; i++ { // one continuous session, in order
				check(i, "a")
			}
			check(n-2, "b") // a fresh session started by a seek near the end
			check(2, "c")   // and one started mid-file

			if d == CopyFMP4 {
				// A mid-file run's own header equals the one-shot init served first.
				cmd := exec.Command(FFmpegPath, plan.splitArgs(3, plan.AudioStream, 1, 1)...)
				stdout, err := cmd.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				mid, rerr := transcode.ReadFMP4Init(stdout)
				io.Copy(io.Discard, stdout) //nolint:errcheck
				cmd.Wait()                  //nolint:errcheck
				if rerr != nil || !bytes.Equal(mid, init) {
					t.Errorf("mid-file init (%d bytes, err %v) differs from the one-shot init (%d bytes)", len(mid), rerr, len(init))
				}
			}
		})
	}
}

// A server upgrade must not switch the format under a stream already playing: an
// fMP4 request names the format its playlist was minted in (none before format 2),
// and gets exactly that format's muxing and segment timeline.
func TestOlderFormatsKeepTheirMuxing(t *testing.T) {
	m := source.BuildSegMapKeyframes([]probe.Keyframe{{PTS: 0}, {PTS: 5, Lead: 0.2}, {PTS: 10}}, 15)
	p := &Plan{delivery: CopyFMP4, HasVideo: true, VideoStream: 0, Path: "/x.mkv", segMap: m}
	p.format = formatNumber("")
	if a := strings.Join(p.splitArgs(0, 1, 1, 0), " "); strings.Contains(a, "video_track_timescale") || strings.Contains(a, "map_chapters") {
		t.Errorf("a format-1 plan must keep the pre-format-2 muxing:\n%s", a)
	}
	if pl := p.mediaPlaylist("/x.mkv", ""); strings.Contains(pl, "fmt=") || strings.Contains(pl, "open") || !strings.Contains(pl, "#EXTINF:5.000000,\n") {
		t.Errorf("a format-1 plan must mint no &fmt=, no titles, and keyframe-timed segments:\n%s", pl)
	}
	p.format = formatNumber("2")
	if a := strings.Join(p.splitArgs(0, 1, 1, 0), " "); !strings.Contains(a, "-video_track_timescale 90000") {
		t.Errorf("a format-2 plan must use one video timescale:\n%s", a)
	}
	if pl := p.mediaPlaylist("/x.mkv", ""); !strings.Contains(pl, "&fmt=2") || strings.Contains(pl, "open") || !strings.Contains(pl, "#EXTINF:5.000000,\n") {
		t.Errorf("a format-2 playlist keeps keyframe-timed segments:\n%s", pl)
	}
	if formatNumber("3") != 3 || formatNumber("99") != currentFormat || formatNumber("x") != currentFormat {
		t.Error("formatNumber: known formats parse, anything else is the current one")
	}
}

// The seamless format times every segment by what it displays and titles the copy's
// open-GOP segments; a rung starts (seeks, forces its IDR, cuts) at the copy
// segment's first displayed picture, so the two join without a hole.
func TestSeamlessFormatTimeline(t *testing.T) {
	m := source.BuildSegMapKeyframes([]probe.Keyframe{{PTS: 0}, {PTS: 5, Lead: 0.2}, {PTS: 10}}, 15)
	cp := &Plan{delivery: CopyFMP4, HasVideo: true, HasAudio: true, VideoStream: 0, Path: "/x.mkv", segMap: m, format: 3}
	pl := cp.mediaPlaylist("/x.mkv", "")
	for _, want := range []string{"#EXTINF:4.800000,\n", "#EXTINF:5.200000,open\n", "#EXTINF:5.000000,\n", "&fmt=3"} {
		if !strings.Contains(pl, want) {
			t.Errorf("seamless copy playlist lacks %q:\n%s", want, pl)
		}
	}
	if got := cp.cutStart(1); got != 5 {
		t.Errorf("a copy cuts on the keyframe itself: %v, want 5", got)
	}
	if a := strings.Join(cp.splitArgs(1, 1, 1, 0), " "); !strings.Contains(a, "-ss 4.8 ") {
		t.Errorf("a copy run from segment 1 must seek to its first picture (4.8), so its audio is there:\n%s", a)
	}
	rung := &Plan{delivery: EncodeFMP4, HasVideo: true, HasAudio: true, VideoStream: 0, Path: "/x.mkv", segMap: m, format: 3, MaxHeight: 480}
	if got := rung.cutStart(1); math.Abs(got-4.8) > 1e-9 {
		t.Errorf("a rung starts on the copy segment's first picture: %v, want 4.8", got)
	}
	if bt := rung.boundaryTimes(0); bt != "4.799,9.999" {
		t.Errorf("rung IDRs %q, want 4.799,9.999", bt)
	}
	if a := strings.Join(rung.splitArgs(1, 1, 1, 0), " "); !strings.Contains(a, "-ss 4.8 ") {
		t.Errorf("a rung run from segment 1 must seek to 4.8:\n%s", a)
	}
	if strings.Contains(rung.mediaPlaylist("/x.mkv", ""), "open") {
		t.Error("a rung's segments all open on an IDR: none is titled open")
	}
}

// TestPreviewPlaylist: a preview gets only the stretch it will play, its segments
// under their own numbers (the same ones the full playlist names), and is told
// where that stretch starts.
func TestPreviewPlaylist(t *testing.T) {
	film := &Plan{Path: "/x", Duration: 7200, HasVideo: true, SegmentSec: 4, MaxHeight: 240}
	short := &Plan{Path: "/x", Duration: 100, HasVideo: true, SegmentSec: 4, MaxHeight: 240}
	for _, tc := range []struct {
		name        string
		plan        *Plan
		from        float64
		first, last int
		title       string
	}{
		{"never played: five minutes in", film, -1, 75, 157, "preview=300.000"},
		{"resume, inside a segment", film, 1802, 450, 532, "preview=1800.000"},
		{"from the very start", film, 0, 0, 82, "preview=0.000"},
		{"short: a fifth of the way, to its end", short, -1, 5, 24, "preview=20.000"},
		{"resume near the end", film, 7199, 1799, 1799, "preview=7196.000"},
		{"past the end", short, 500, 24, 24, "preview=96.000"},
	} {
		pl := tc.plan.PreviewPlaylist("/x.mkv", tc.from)
		var segs []string
		for _, l := range strings.Split(pl, "\n") {
			if strings.HasPrefix(l, "/x.mkv?hls=seg") {
				segs = append(segs, l)
			}
		}
		if len(segs) != tc.last-tc.first+1 {
			t.Errorf("%s: %d segments, want %d", tc.name, len(segs), tc.last-tc.first+1)
			continue
		}
		if want := fmt.Sprintf("/x.mkv?hls=seg&n=%d&maxh=240", tc.first); segs[0] != want {
			t.Errorf("%s: first %q, want %q", tc.name, segs[0], want)
		}
		if want := fmt.Sprintf("/x.mkv?hls=seg&n=%d&maxh=240", tc.last); segs[len(segs)-1] != want {
			t.Errorf("%s: last %q, want %q", tc.name, segs[len(segs)-1], want)
		}
		if !strings.Contains(pl, fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d\n", tc.first)) || strings.Count(pl, ","+tc.title+"\n") != 1 || !strings.Contains(pl, "#EXT-X-ENDLIST") {
			t.Errorf("%s: wrong header or title:\n%s", tc.name, pl[:min(len(pl), 300)])
		}
	}
	if pl := film.MediaPlaylist("/x.mkv"); strings.Contains(pl, "preview=") || strings.Count(pl, "hls=seg") != 1800 {
		t.Errorf("the full playlist changed")
	}
}
