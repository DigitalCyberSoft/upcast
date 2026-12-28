package source

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
	"github.com/DigitalCyberSoft/upcast/internal/media/transcode"
)

// TestActiveTranscodeIDs locks the contract the stray-transcode reaper depends
// on: a source reports its primary AND every ABR variant module id, so the
// reaper's keep set never mistakes a live variant for an orphan.
func TestActiveTranscodeIDs(t *testing.T) {
	dir := t.TempDir()
	primary := transcode.New("ffmpeg", dir, dir, nil)
	v1 := transcode.New("ffmpeg", dir, dir, nil)
	v2 := transcode.New("ffmpeg", dir, dir, nil)
	s := &TranscodeMediaSource{
		mod:    primary,
		lowers: []*castVariant{{mod: v1}, {mod: v2}},
	}
	ids := s.ActiveTranscodeIDs()
	if len(ids) != 3 {
		t.Fatalf("ActiveTranscodeIDs = %v, want 3 ids (primary + 2 variants)", ids)
	}
	want := map[int64]bool{primary.ID(): true, v1.ID(): true, v2.ID(): true}
	for _, id := range ids {
		if !want[id] {
			t.Errorf("unexpected id %d in %v", id, ids)
		}
	}
	if got := (&TranscodeMediaSource{}).ActiveTranscodeIDs(); len(got) != 0 {
		t.Errorf("empty source ActiveTranscodeIDs = %v, want none", got)
	}
}

// startHLS runs the full factory → TranscodeMediaSource flow for path and
// waits for the first segment.
func startHLS(t *testing.T, path string) *TranscodeMediaSource {
	t.Helper()
	return startHLSWith(t, path, defaultReceiverProfile(), DefaultPolicies())
}

// startHLSWith is startHLS with an explicit profile and policies. These tests
// pin the LIVE pipeline (Module/ssegment), which remains the fallback when no
// segment map can be built - so the seekable mode is forced off for the test
// (hls_seekable_test.go covers the seekable pipeline).
func startHLSWith(t *testing.T, path string, profile Profile, policies Policies) *TranscodeMediaSource {
	t.Helper()
	prev := SeekableEnabled
	SeekableEnabled = false
	t.Cleanup(func() { SeekableEnabled = prev })
	f := NewMediaSourceFactory(path, profile, policies)
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	hls, ok := src.(*TranscodeMediaSource)
	if !ok {
		t.Fatalf("source = %T, want HLS", src)
	}
	done := make(chan struct{})
	var startErr error
	hls.Start(0, func(err error, id string) {
		startErr = err
		close(done)
	})
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("HLS start timed out")
	}
	if startErr != nil {
		t.Fatalf("HLS start: %v", startErr)
	}
	t.Cleanup(func() { hls.Stop(nil) })
	return hls
}

func hlsGET(t *testing.T, hls *TranscodeMediaSource, query string) *httptest.ResponseRecorder {
	t.Helper()
	url := "/media?id=" + hls.ID()
	if query != "" {
		url += "&" + query
	}
	req := httptest.NewRequest(http.MethodGet, url, nil)
	rec := httptest.NewRecorder()
	hls.HandleMediaRequest(rec, req)
	return rec
}

func newRequest(t *testing.T, url string) *http.Request {
	t.Helper()
	return httptest.NewRequest(http.MethodGet, url, nil)
}

func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

// TestHLSMasterPlaylist: the master playlist shape from module 80.
func TestHLSMasterPlaylist(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startHLS(t, fx.MKV)
	rec := hlsGET(t, hls, "")
	body := rec.Body.String()

	for _, want := range []string{
		"#EXTM3U\n",
		"#EXT-X-VERSION:4\n",
		"#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=",
		",BANDWIDTH=",
		",CODECS=\"avc1.640028,mp4a.40.5\"",
		",RESOLUTION=",
		"media?id=" + hls.ID() + "&file=playlist&dir=",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("master playlist missing %q:\n%s", want, body)
		}
	}
	if !strings.HasPrefix(body, "#EXTM3U\n") {
		t.Errorf("master playlist must start with #EXTM3U:\n%s", body)
	}
	// Every STREAM-INF sets AVERAGE-BANDWIDTH == BANDWIDTH (module 80 used the
	// group bitrate for both); collect the bandwidths in listed order.
	var bws []int
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			continue
		}
		var ab, b string
		for _, part := range strings.Split(line, ",") {
			part = strings.TrimPrefix(part, "#EXT-X-STREAM-INF:")
			switch {
			case strings.HasPrefix(part, "AVERAGE-BANDWIDTH="):
				ab = strings.TrimPrefix(part, "AVERAGE-BANDWIDTH=")
			case strings.HasPrefix(part, "BANDWIDTH="):
				b = strings.TrimPrefix(part, "BANDWIDTH=")
			}
		}
		if ab == "" || ab != b {
			t.Errorf("bandwidths %q vs %q in:\n%s", ab, b, body)
		}
		n, _ := strconv.Atoi(ab)
		bws = append(bws, n)
	}
	// ABR (issue #47): a 640x360 source yields the primary plus at least one
	// lower-bandwidth fallback, listed highest-bandwidth first.
	if len(bws) < 2 {
		t.Errorf("expected >=2 ABR variants, got %d:\n%s", len(bws), body)
	}
	for i := 1; i < len(bws); i++ {
		if bws[i] >= bws[i-1] {
			t.Errorf("variant %d bandwidth %d not below the previous %d:\n%s", i, bws[i], bws[i-1], body)
		}
	}
}

// TestHLSMediaPlaylist: the media playlist lists chunks with EXTINF and the
// relative segment URL shape.
func TestHLSMediaPlaylist(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startHLS(t, fx.MKV)
	mod := hls.mod
	if mod == nil {
		t.Fatal("no transcode module")
	}
	rec := hlsGET(t, hls, "file=playlist&dir="+mod.OutputDir())
	body := rec.Body.String()

	for _, want := range []string{
		"#EXTM3U\n",
		"#EXT-X-TARGETDURATION:",
		"#EXT-X-VERSION:3\n",
		"#EXT-X-MEDIA-SEQUENCE:0\n",
		"#EXTINF:",
		"media?id=" + hls.ID() + "&dir=" + mod.OutputDir() + "&file=c0000000000.ts",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("media playlist missing %q:\n%s", want, body)
		}
	}
	// EXTINF durations carry 10 decimal places (toFixed(10)).
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "#EXTINF:") {
			d := strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ",")
			parts := strings.Split(d, ".")
			if len(parts) == 2 && len(parts[1]) != 10 {
				t.Errorf("EXTINF %q not toFixed(10)", line)
			}
		}
	}
}

// TestHLSWrongDirRejected: playlists/segments from an unknown dir are refused.
func TestHLSWrongDirRejected(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startHLS(t, fx.MKV)
	rec := hlsGET(t, hls, "file=playlist&dir=/etc")
	if rec.Body.Len() != 0 {
		t.Errorf("wrong dir should be refused, got %d bytes", rec.Body.Len())
	}
}

// TestHLSSegmentServed: the first segment is served as MPEG-TS and is
// playable (ffprobe can parse it).
func TestHLSSegmentServed(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startHLS(t, fx.MKV)
	mod := hls.mod
	if mod == nil {
		t.Fatal("no transcode module")
	}
	// Find the first produced chunk name.
	chunks, _, _ := mod.GetChunkList()
	if len(chunks) == 0 {
		t.Fatal("no chunks produced")
	}
	name := chunks[0].Name
	if name != "c0000000000.ts" {
		t.Errorf("first chunk = %q", name)
	}

	rec := hlsGET(t, hls, "dir="+mod.OutputDir()+"&file="+name)
	if ct := rec.Header().Get("Content-Type"); ct != "video/MP2T" {
		t.Errorf("Content-Type = %q, want video/MP2T", ct)
	}
	body := rec.Body.Bytes()
	if len(body) < 188*3 {
		t.Fatalf("segment too small: %d bytes", len(body))
	}
	// MPEG-TS sync byte.
	if body[0] != 0x47 {
		t.Errorf("segment does not start with the TS sync byte (0x47)")
	}

	// The segment must be playable: ffprobe parses it as mpegts with an
	// h264 video stream.
	seg := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(seg, body, 0o644); err != nil {
		t.Fatal(err)
	}
	probeOut, err := exec.Command("ffprobe", "-v", "quiet",
		"-show_entries", "stream=codec_type,codec_name",
		"-print_format", "json", seg).Output()
	if err != nil {
		t.Fatalf("ffprobe on produced segment failed: %v (the transcode output is not playable)", err)
	}
	out := string(probeOut)
	if !strings.Contains(out, `"codec_type": "video"`) || !strings.Contains(out, `"codec_name": "h264"`) {
		t.Errorf("segment streams wrong:\n%s", out)
	}
}

// TestHLSTranscodeVideoCopy: the mkv's h264 must be stream-copied, and the
// ffmpeg args must carry the exact segmenter flag set from module 80. The
// surround policy is pinned to disabled so the audio asserts the default
// receiver's stereo-aac path (the ac3 policy changes audio, not video).
func TestHLSTranscodeVideoCopy(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startHLSWith(t, fx.MKV, defaultReceiverProfile(), directPolicies())
	cfg := hls.HLSConfig()
	var video *HLSTrack
	for i := range cfg.Groups[0].Streams {
		if cfg.Groups[0].Streams[i].Type == "video" {
			video = &cfg.Groups[0].Streams[i]
		}
	}
	if video == nil || video.Transcode {
		t.Fatalf("video = %+v, want copy", video)
	}
	args := strings.Join(hls.buildFFmpegArgs(0), " ")
	for _, want := range []string{
		"-map 0:0 -vcodec copy -bsf:v h264_mp4toannexb",
		// The aac stereo track is compatible with the receiver, so the HLS
		// muxer stream-copies it (issue #3: processAudioStreamHLS now
		// honors the no-transcode decision instead of force-encoding aac).
		"-map 0:1 -acodec copy",
		"-f ssegment", "-segment_time 4", "-segment_format mpegts",
		"-segment_list_type csv", "-segment_start_number 0", "-segment_list_flags +live",
		"-flags +cgop-global_header", "-muxdelay 0", "-muxpreload 0", "-copyts",
		filepath.Join(hls.chunksDir, "c%010d.ts"),
		"-map 0:3 -f srt",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("args missing %q:\n%s", want, args)
		}
	}
	if strings.Contains(args, "-acodec aac") || strings.Contains(args, "-strict") {
		t.Errorf("compatible audio must not be re-encoded:\n%s", args)
	}
}

// TestHLSAudioBoostFilter: a boost gain > 1 adds the -af volume,alimiter filter
// on a transcoded-audio encode (clamped to 2x), and never on a passthrough
// (-acodec copy) track, where boost is refused upstream instead.
func TestHLSAudioBoostFilter(t *testing.T) {
	fx := mediatest.Ensure(t)
	// Transcoded audio (vp9 webm re-encodes to aac): gain adds the LABELED filter
	// (labels let azmq change it live).
	hls := startHLS(t, fx.WebM)
	off := strings.Join(hls.buildFFmpegArgs(0), " ")
	if azmqSupported() {
		// With azmq the filter is kept open even at unity gain (so boost can be
		// toggled live), with a transparent limiter.
		if !strings.Contains(off, "-af volume@vol=1,alimiter@lim=limit=1.0") || !strings.Contains(off, "azmq=bind_address=") {
			t.Fatalf("azmq build: off must keep a live volume filter open:\n%s", off)
		}
	} else if strings.Contains(off, "-af ") {
		t.Fatalf("no-azmq build: gain off must not add -af:\n%s", off)
	}
	hls.SetBoostGain(1.5)
	if a := strings.Join(hls.buildFFmpegArgs(0), " "); !strings.Contains(a, "-af volume@vol=1.5,alimiter@lim=limit=0.95") {
		t.Errorf("gain 1.5 must add the labeled boost filter:\n%s", a)
	}
	hls.SetBoostGain(5) // clamps to 2
	if a := strings.Join(hls.buildFFmpegArgs(0), " "); !strings.Contains(a, "-af volume@vol=2,alimiter@lim=limit=0.95") {
		t.Errorf("gain must clamp to 2x:\n%s", a)
	}
	// Passthrough audio (aac copy): the copy branch cannot filter, so no -af
	// even with a gain set (the endpoint refuses boost for a passthrough track).
	cp := startHLSWith(t, fx.MKV, defaultReceiverProfile(), directPolicies())
	cp.SetBoostGain(2)
	if a := strings.Join(cp.buildFFmpegArgs(0), " "); strings.Contains(a, "-af ") {
		t.Errorf("passthrough (copy) audio must not get -af:\n%s", a)
	}
}

// TestHLSTranscodeVideoEncode: the webm's vp9 forces a full encode; the args
// carry the x264 flag set from module 75 (with the -bsf:v alias fix).
func TestHLSTranscodeVideoEncode(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startHLS(t, fx.WebM)
	args := strings.Join(hls.buildFFmpegArgs(0), " ")
	for _, want := range []string{
		"-vcodec libx264",
		"-preset veryfast",
		"-pix_fmt yuv420p",
		"-vprofile high",
		"-vlevel 4.1",
		"-keyint_min 48",
		"-sc_threshold 0",
		"-refs 1",
		"-bsf:v h264_mp4toannexb",
		"scale=s=640x360:flags=bilinear",
		"-acodec aac",
		"-strict -2",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("encode args missing %q:\n%s", want, args)
		}
	}
}

// TestHLSSeekRestarts: seeking restarts the transcode at the new position.
func TestHLSSeekRestarts(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startHLS(t, fx.MKV)
	old := hls.mod
	done := make(chan struct{})
	hls.SeekSeconds(2, func() { close(done) })
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("seek timed out")
	}
	if hls.mod == old {
		t.Error("seek did not restart the transcode")
	}
	if !strings.Contains(strings.Join(hls.buildFFmpegArgs(2), " "), "-ss 2") {
		t.Errorf("seek args missing -ss 2")
	}
}

// TestHLSStopCleansUp: Stop kills ffmpeg and removes scratch directories.
func TestHLSStopCleansUp(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startHLS(t, fx.MKV)
	chunksDir := hls.chunksDir
	attachmentsDir := hls.attachmentsDir
	done := make(chan struct{})
	hls.Stop(func() { close(done) })
	<-done
	if fileExists(chunksDir) || fileExists(attachmentsDir) {
		t.Error("scratch dirs not cleaned up")
	}
	if hls.mod != nil {
		t.Error("module not released")
	}
}

// TestHLSAudioTrackSwitch: changing the audio track restarts with the new
// stream mapped.
func TestHLSAudioTrackSwitch(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startHLS(t, fx.MKV)
	tracks := hls.AudioTracks()
	if len(tracks) != 2 {
		t.Fatalf("audio tracks = %d", len(tracks))
	}
	other := tracks[1].Identifier
	done := make(chan struct{})
	hls.ChangeAudioTrack(other, 0, func() { close(done) })
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("track switch timed out")
	}
	if hls.AudioTrack() == nil || hls.AudioTrack().Identifier != other {
		t.Errorf("audio track = %+v, want %s", hls.AudioTrack(), other)
	}
	args := strings.Join(hls.buildFFmpegArgs(0), " ")
	if !strings.Contains(args, "-map 0:2 -acodec aac") {
		t.Errorf("switched args missing ac3 map:\n%s", args)
	}
}

// TestHLSAC3PassthroughCopy: with the AC3-capable profile and the ac3 policy,
// the ac3 5.1 stream's HLS track is a stream copy - selecting it maps 0:2
// with "-acodec copy" and no AAC re-encode anywhere in the built args. This
// is the HLS side of issue #3 (the mkv fixture forces HLS via the remux
// decision: multiple audio + subtitle).
func TestHLSAC3PassthroughCopy(t *testing.T) {
	fx := mediatest.Ensure(t)
	p := DefaultPolicies()
	p.FivePointOne = FivePointOneAC3Passthrough
	hls := startHLSWith(t, fx.MKV, surroundReceiverProfile(), p)

	cfg := hls.HLSConfig()
	if cfg == nil || len(cfg.Groups) != 1 {
		t.Fatalf("hls config = %+v", cfg)
	}
	var ac3Track *HLSTrack
	for i := range cfg.Groups[0].Streams {
		tr := cfg.Groups[0].Streams[i]
		if tr.Type == "audio" && tr.Stream == 2 {
			ac3Track = &tr
		}
	}
	if ac3Track == nil {
		t.Fatalf("no ac3 HLS track in %+v", cfg.Groups[0].Streams)
	}
	if ac3Track.Transcode || ac3Track.Codec != "copy" {
		t.Errorf("ac3 HLS track = %+v, want stream copy", ac3Track)
	}
	if ac3Track.Channels != 6 {
		t.Errorf("ac3 track channels = %d, want 6", ac3Track.Channels)
	}

	// Select the ac3 track and rebuild the ffmpeg args (the switch restarts
	// the transcode; args reflect the selected audio stream).
	tracks := hls.AudioTracks()
	if len(tracks) != 2 {
		t.Fatalf("audio tracks = %d, want 2", len(tracks))
	}
	ac3ID := ""
	for _, tr := range tracks {
		if tr.Track == 2 {
			ac3ID = tr.Identifier
		}
	}
	if ac3ID == "" {
		t.Fatalf("no ac3 audio track in %+v", tracks)
	}
	done := make(chan struct{})
	hls.ChangeAudioTrack(ac3ID, 0, func() { close(done) })
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("track switch timed out")
	}
	args := strings.Join(hls.buildFFmpegArgs(0), " ")
	if !strings.Contains(args, "-map 0:2 -acodec copy") {
		t.Errorf("passthrough args missing ac3 copy:\n%s", args)
	}
	if strings.Contains(args, "-acodec aac") {
		t.Errorf("passthrough args must not re-encode audio:\n%s", args)
	}
	if strings.Contains(args, "-ab ") || strings.Contains(args, "-strict") {
		t.Errorf("copy args must not carry AAC bitrate/strict flags:\n%s", args)
	}
}

// TestHLSFontExtraction: attached fonts are dumped and served, and
// GetFontCSS builds @font-face blocks (skipped without a system font).
func TestHLSFontExtraction(t *testing.T) {
	fx := mediatest.Ensure(t)
	if fx.FontMKV == "" {
		t.Skip("no system TrueType font available")
	}
	hls := startHLS(t, fx.FontMKV)
	// Wait for the attachment dump (cwd = attachments dir).
	deadline := time.Now().Add(15 * time.Second)
	var entries []os.DirEntry
	for {
		entries, _ = os.ReadDir(hls.attachmentsDir)
		if len(entries) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no font extracted")
		}
		time.Sleep(200 * time.Millisecond)
	}
	css, fonts := hls.GetFontCSS()
	if len(fonts) == 0 {
		t.Fatalf("no fonts reported; entries=%v", entries)
	}
	if !strings.Contains(css, "@font-face") || !strings.Contains(css, `url("./font?name=`) {
		t.Errorf("font CSS malformed:\n%s", css)
	}
	// Serve the font file.
	name := entries[0].Name()
	rec := newRecorder()
	hls.HandleFontRequest(name, rec)
	if rec.Code != http.StatusOK || rec.Body.Len() < 10000 {
		t.Errorf("font request: status=%d len=%d", rec.Code, rec.Body.Len())
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
