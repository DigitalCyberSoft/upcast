package source

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
)

// defaultReceiverProfile models a Chromecast/Google TV default-receiver media
// profile: direct HTTP for compatible media, HLS-only for transcodes. This
// mirrors the reference's castGetMediaProfile payload shape (which in the
// original arrived from the UI; Wave 2 wires the real device profile).
func defaultReceiverProfile() Profile {
	return Profile{
		Protocols: Protocols{
			Direct:    []string{"http"},
			Transcode: []string{"hls-av", "hls-vo", "hls-ao", "hls-fo"},
		},
		Video: VideoProfile{
			Supported: true,
			Codecs: []VideoCodec{{
				Name:         "h264",
				Profiles:     []string{"high", "main", "baseline", "constrained baseline", "extended"},
				FourCC:       []int64{0, 0x31637661, 0x34363268}, // 0 = tag-less (mkv), avc1, h264
				MinLevel:     0,
				MaxLevel:     41,
				MaxDpbMbs:    32768,
				PixelFormats: []string{"yuv420p"},
			}},
			MaxFps:             60,
			HlsTranscodeAlways: false,
		},
		Audio: AudioProfile{
			Supported: true,
			Codecs: []AudioCodec{
				{Name: "aac", Surround: true},
				{Name: "opus"},
			},
			SampleRates: []int{7350, 8000, 11025, 12000, 16000, 22050, 24000, 32000, 44100, 48000, 64000, 88200, 96000},
		},
		Subtitle: SubtitleProfile{
			Supported: true,
			Codecs:    []Codec{{Name: "webvtt"}},
		},
		Format: FormatProfile{
			Formats:                     []string{"mp4", "mov,mp4,m4a,3gp,3g2,mj2"},
			MaxBitrate:                  0,
			MaxTrackInterlacementSpread: 1 << 20, // 1MB track drift allowed
		},
	}
}

// surroundReceiverProfile is defaultReceiverProfile with the ac3 codec
// advertised (surround + surroundOnly), mirroring the AC3-capable profile the
// session selects for video-capable devices under the ac3 policy
// (cast.SurroundReceiverMediaProfile via castProfile).
func surroundReceiverProfile() Profile {
	p := defaultReceiverProfile()
	p.Audio.Codecs = append(p.Audio.Codecs, AudioCodec{Name: "ac3", Surround: true, SurroundOnly: true})
	return p
}

// directPolicies is DefaultPolicies with the surround policy pinned to
// "disabled" - the pre-issue-#3 default. Tests that exercise the direct path
// or video-only transcodes pin it explicitly so the ac3 default does not
// turn their audio into an ac3 re-encode (which forces HLS); the surround
// tests set their own policies.
func directPolicies() Policies {
	p := DefaultPolicies()
	p.FivePointOne = FivePointOneDisabledPassthrough
	return p
}

func runFactory(t *testing.T, path string, profile Profile) (MediaSource, []QualityPreset, int, error) {
	t.Helper()
	FlushTranscodeReasons()
	f := NewMediaSourceFactory(path, profile, directPolicies())
	return f.Run()
}

// genMkv builds a 6s 640x360 h264 (high, yuv420p) + aac-stereo mkv, optionally
// with an embedded srt subtitle stream (the mediatest.genMKV mux pattern).
// Video/audio alone are direct-playable under defaultReceiverProfile; the
// subtitle stream is the only feature that should force a remux.
func genMkv(t *testing.T, path string, subs bool) {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "6", "-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-profile:v", "high", "-pix_fmt", "yuv420p", "-b:v", "800k",
		"-c:a", "aac", "-b:a", "128k", "-ar:a", "48000", "-ac:a", "2",
		"-shortest", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg mkv: %v (%s)", err, out)
	}
	if !subs {
		return
	}
	srt := path + ".srt"
	if err := os.WriteFile(srt, []byte("1\n00:00:00,500 --> 00:00:02,000\nHello from the upcast tests\n"), 0o644); err != nil {
		t.Fatalf("write srt: %v", err)
	}
	defer os.Remove(srt)
	subbed := path + ".sub.mkv"
	cmd = exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-i", path, "-i", srt, "-map", "0", "-map", "1",
		"-c", "copy", "-c:s", "srt", "-metadata:s:s:0", "language=eng",
		subbed)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg sub-mux: %v (%s)", err, out)
	}
	if err := os.Rename(subbed, path); err != nil {
		t.Fatalf("rename subbed mkv: %v", err)
	}
}

// TestFactoryEmbeddedSubtitlesForceRemux: an otherwise direct-playable mkv
// (h264 + aac stereo, matroska in the profile's Formats) must be remuxed as
// soon as it carries an embedded subtitle track - the len(SubtitleTracks) > 0
// coupling in analyze. The internal-subtitle path silently depends on this:
// serveInternalTrack only exists on the TranscodeMediaSource, so without the
// remux the receiver's track fetch would 404.
func TestFactoryEmbeddedSubtitlesForceRemux(t *testing.T) {
	dir := t.TempDir()
	profile := defaultReceiverProfile()
	profile.Format.Formats = append(profile.Format.Formats, "matroska,webm")

	plain := filepath.Join(dir, "plain.mkv")
	genMkv(t, plain, false)
	src, _, _, err := runFactory(t, plain, profile)
	if err != nil {
		t.Fatalf("Run (plain): %v", err)
	}
	if _, ok := src.(*DirectMediaSource); !ok {
		t.Fatalf("plain mkv source = %T, want *DirectMediaSource", src)
	}

	subbed := filepath.Join(dir, "subs.mkv")
	genMkv(t, subbed, true)
	src, _, _, err = runFactory(t, subbed, profile)
	if err != nil {
		t.Fatalf("Run (subbed): %v", err)
	}
	hls, ok := src.(*TranscodeMediaSource)
	if !ok {
		t.Fatalf("subbed mkv source = %T, want *TranscodeMediaSource", src)
	}
	if d := hls.Decision(); !d.Remux || d.Direct {
		t.Errorf("decision = %+v, want remux (subtitle track is the only trigger)", d)
	}
	if len(hls.SubtitleTracks()) != 1 || !hls.SubtitleTracks()[0].Supported {
		t.Errorf("subtitle tracks = %+v, want 1 supported track", hls.SubtitleTracks())
	}
	if hls.SubtitleTracks()[0].Format != "srt" {
		t.Errorf("subtitle format = %q, want srt", hls.SubtitleTracks()[0].Format)
	}
}

// TestFactoryMP4Direct: h264/aac in an mp4 is served directly.
func TestFactoryMP4Direct(t *testing.T) {
	fx := mediatest.Ensure(t)
	src, presets, sel, err := runFactory(t, fx.MP4, defaultReceiverProfile())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	direct, ok := src.(*DirectMediaSource)
	if !ok {
		t.Fatalf("source = %T, want *DirectMediaSource", src)
	}
	if direct.Decision().Direct != true || direct.Decision().HLS != false {
		t.Errorf("decision = %+v, want direct", direct.Decision())
	}
	if direct.MediaType() != MediaTypeVideo {
		t.Errorf("mediaType = %q", direct.MediaType())
	}
	if direct.ID() == "" || strings.Contains(direct.ID(), ".m3u8") {
		t.Errorf("direct id = %q", direct.ID())
	}
	if direct.Duration() < 5.5 || direct.Duration() > 6.5 {
		t.Errorf("duration = %v", direct.Duration())
	}
	// Quality presets: 640x360 source area fits 360p (640*360=230400).
	if len(presets) != 3 {
		t.Fatalf("presets = %d, want 3 (Original, 360p, 240p): %+v", len(presets), presets)
	}
	if presets[0].Identifier != "Original" || !presets[0].Selected || !presets[0].Recommended {
		t.Errorf("presets[0] = %+v", presets[0])
	}
	if presets[1].Identifier != "360p" {
		t.Errorf("presets[1] = %+v", presets[1])
	}
	if sel != 0 {
		t.Errorf("selected preset index = %d, want 0", sel)
	}
	// Metadata wiring.
	if direct.Metadata().Source.FormatName != "mov,mp4,m4a,3gp,3g2,mj2" {
		t.Errorf("source format = %q", direct.Metadata().Source.FormatName)
	}
	if direct.SourceFPS() != 24 {
		t.Errorf("sourceFPS = %v", direct.SourceFPS())
	}
	if w, h := direct.TargetResolution(); w != 640 || h != 360 {
		t.Errorf("target resolution = %dx%d", w, h)
	}
	reasons := FlushTranscodeReasons()
	// The constructor's HLS-policy note is expected (the reference logged
	// it too); nothing else may claim a transcode.
	for _, line := range strings.Split(reasons, "\n") {
		if strings.Contains(line, "will transcode") {
			t.Errorf("unexpected transcode reason for direct media: %s", line)
		}
	}
}

// TestFactoryMP4DirectBrowserFormatToken reproduces the "plays a preview but
// won't play" bug: a browser/receiver reports the BARE container token "mp4"
// (canPlayType), never ffprobe's joined "mov,mp4,m4a,3gp,3g2,mj2". An H.264/AAC
// MP4 must still be DIRECT for that profile - before the fix the exact-string
// format match failed, IsRemuxing was set, and the server delivered an HLS
// playlist at the bare media URL that a direct <video> could not demux.
func TestFactoryMP4DirectBrowserFormatToken(t *testing.T) {
	fx := mediatest.Ensure(t)
	p := defaultReceiverProfile()
	p.Format.Formats = []string{"mp4"} // ONLY the bare browser token, no joined name
	src, _, _, err := runFactory(t, fx.MP4, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	direct, ok := src.(*DirectMediaSource)
	if !ok {
		t.Fatalf("source = %T, want *DirectMediaSource (a browser that reports \"mp4\" demuxes an MP4 directly)", src)
	}
	if d := direct.Decision(); !d.Direct || d.HLS || d.Remux {
		t.Errorf("decision = %+v, want direct (no remux/HLS)", d)
	}
}

// TestFormatSupported guards the container-demux match: a bare MP4-family token
// clears ffprobe's joined MP4 family, while the ambiguous matroska/webm family
// is cleared only by an exact entry (an .mkv reports the same name as a .webm,
// and a browser demuxes only webm).
func TestFormatSupported(t *testing.T) {
	cases := []struct {
		name      string
		supported []string
		format    string
		want      bool
	}{
		{"browser mp4 token clears mp4 family", []string{"mp4"}, mp4FamilyName, true},
		{"browser m4v token clears mp4 family", []string{"m4v"}, mp4FamilyName, true},
		{"exact joined name (cast profile)", []string{mp4FamilyName}, mp4FamilyName, true},
		{"unrelated token does not clear mp4", []string{"webm"}, mp4FamilyName, false},
		{"empty profile clears nothing", nil, mp4FamilyName, false},
		{"mp4 token does NOT clear matroska", []string{"mp4"}, "matroska,webm", false},
		{"bare webm token does NOT clear matroska,webm", []string{"webm"}, "matroska,webm", false},
		{"exact matroska,webm (TV) clears it", []string{"matroska,webm"}, "matroska,webm", true},
		{"exact single-name format (mp3)", []string{"mp3"}, "mp3", true},
	}
	for _, c := range cases {
		if got := formatSupported(c.supported, c.format); got != c.want {
			t.Errorf("%s: formatSupported(%v, %q) = %v, want %v", c.name, c.supported, c.format, got, c.want)
		}
	}
}

// googleTVProfile models the profile the cast profile table (refs #47)
// yields for Google TV Streamer / Chromecast Ultra / Nest Hub-class devices:
// the default receiver profile plus HEVC and AC3/EAC3.
func googleTVProfile() Profile {
	p := defaultReceiverProfile()
	p.Video.Codecs = append(p.Video.Codecs, VideoCodec{
		Name:         "hevc",
		Profiles:     []string{"main", "main 10"},
		FourCC:       []int64{0, 0x31637668, 0x31766568}, // tag-less, hvc1, hev1
		PixelFormats: []string{"yuv420p"},
	})
	p.Audio.Codecs = append(p.Audio.Codecs,
		AudioCodec{Name: "ac3", Surround: true},
		AudioCodec{Name: "eac3", Surround: true},
	)
	// TV-class receivers demux Matroska directly (the cast profile table's
	// default profile carries "matroska,webm").
	p.Format.Formats = append(p.Format.Formats, "matroska,webm")
	return p
}

// TestFactoryHEVCDirectOnTVClass: the refs #47 regression guard - a HEVC
// file must be DIRECT against the TV-class profile (Google TV Streamer
// decodes HEVC natively; before the profile table the engine transcoded it
// because the hardcoded default receiver profile had no HEVC).
func TestFactoryHEVCDirectOnTVClass(t *testing.T) {
	fx := mediatest.Ensure(t)
	if fx.HEVC == "" {
		t.Skip("libx265 unavailable - no HEVC fixture")
	}
	src, _, _, err := runFactory(t, fx.HEVC, googleTVProfile())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	direct, ok := src.(*DirectMediaSource)
	if !ok {
		t.Fatalf("source = %T, want *DirectMediaSource (HEVC must direct-play on a TV-class profile)", src)
	}
	if d := direct.Decision(); d.Direct != true || d.HLS != false || d.TranscodeVideo != false {
		t.Errorf("decision = %+v, want direct", d)
	}
	for _, line := range strings.Split(FlushTranscodeReasons(), "\n") {
		if strings.Contains(line, "will transcode") {
			t.Errorf("unexpected transcode reason for TV-class HEVC: %s", line)
		}
	}
}

// TestFactoryHEVCTranscodesOnDefault: the same HEVC file against the
// default receiver profile (plain Chromecast / unknown model) must still
// transcode (hls-vo) - the pre-table behavior, unchanged.
func TestFactoryHEVCTranscodesOnDefault(t *testing.T) {
	fx := mediatest.Ensure(t)
	if fx.HEVC == "" {
		t.Skip("libx265 unavailable - no HEVC fixture")
	}
	src, _, _, err := runFactory(t, fx.HEVC, defaultReceiverProfile())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	hls, ok := src.(*TranscodeMediaSource)
	if !ok {
		t.Fatalf("source = %T, want *TranscodeMediaSource", src)
	}
	d := hls.Decision()
	if d.Direct != false || d.HLS != true || d.TranscodeVideo != true {
		t.Errorf("decision = %+v, want HLS video transcode", d)
	}
	if !strings.Contains(strings.Join(d.HLSRequiredTypes, ","), "hls-vo") {
		t.Errorf("required types = %v, want hls-vo", d.HLSRequiredTypes)
	}
	if !hls.IsTranscodingVideo() {
		t.Errorf("video must transcode (hevc not in default profile)")
	}
	// The HLS track params must carry the libx264 encoder args.
	cfg := hls.HLSConfig()
	if cfg == nil || len(cfg.Groups) == 0 {
		t.Fatal("no HLS groups")
	}
	for _, s := range cfg.Groups[0].Streams {
		if s.Type == "video" {
			if s.Codec != "libx264" {
				t.Errorf("video stream codec = %q, want libx264", s.Codec)
			}
			if !s.Transcode {
				t.Errorf("video stream must be flagged transcode")
			}
		}
	}
}

// TestFactoryMKVHLS: the mkv needs a remux (container + multi-audio +
// subtitles) → HLS, with the compatible h264 copied.
func TestFactoryMKVHLS(t *testing.T) {
	fx := mediatest.Ensure(t)
	src, presets, _, err := runFactory(t, fx.MKV, defaultReceiverProfile())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	hls, ok := src.(*TranscodeMediaSource)
	if !ok {
		t.Fatalf("source = %T, want *TranscodeMediaSource", src)
	}
	if !strings.HasSuffix(hls.ID(), ".m3u8") {
		t.Errorf("HLS id = %q, want .m3u8 suffix", hls.ID())
	}
	d := hls.Decision()
	if d.HLS != true || d.Direct != false || d.Remux != true {
		t.Errorf("decision = %+v", d)
	}
	// Only the audio transcodes (ac3), so the device must support hls-ao
	// (the reference's U check; container remux alone would need hls-fo).
	if !strings.Contains(strings.Join(d.HLSRequiredTypes, ","), "hls-ao") {
		t.Errorf("required types = %v, want hls-ao", d.HLSRequiredTypes)
	}
	if hls.IsTranscodingVideo() != false {
		t.Errorf("video should not transcode (h264 is compatible)")
	}
	if hls.IsTranscodingAudio() != true {
		t.Errorf("audio should transcode (ac3 5.1)")
	}
	if len(hls.AudioTracks()) != 2 {
		t.Fatalf("audio tracks = %d, want 2", len(hls.AudioTracks()))
	}
	if at := hls.AudioTrack(); at == nil || at.Identifier != hls.AudioTracks()[0].Identifier {
		t.Errorf("default audio track = %+v", at)
	}
	// The ac3 stream must be flagged transcoded.
	var ac3Transcoded bool
	for _, a := range hls.AudioTracks() {
		if a.Transcoded {
			ac3Transcoded = true
		}
	}
	if !ac3Transcoded {
		t.Errorf("no audio track flagged as transcoded")
	}
	// The subtitle track must be extracted.
	if len(hls.SubtitleTracks()) != 1 || !hls.SubtitleTracks()[0].Supported {
		t.Errorf("subtitle tracks = %+v", hls.SubtitleTracks())
	}
	if hls.SubtitleTracks()[0].Format != "srt" {
		t.Errorf("subtitle format = %q, want srt", hls.SubtitleTracks()[0].Format)
	}
	if len(presets) == 0 {
		t.Error("expected quality presets")
	}
	reasons := FlushTranscodeReasons()
	if strings.Contains(reasons, "incompatible codec. [Codec: h264]") {
		t.Errorf("mkv h264 should be compatible; reasons: %s", reasons)
	}
	if !strings.Contains(reasons, "incompatible codec. [Codec: ac3]") {
		t.Errorf("ac3 transcode reason missing; reasons: %s", reasons)
	}
}

// TestFactoryWebMHLS: vp9 forces a video transcode → HLS with a reason log.
func TestFactoryWebMHLS(t *testing.T) {
	fx := mediatest.Ensure(t)
	src, _, _, err := runFactory(t, fx.WebM, defaultReceiverProfile())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	hls, ok := src.(*TranscodeMediaSource)
	if !ok {
		t.Fatalf("source = %T, want *TranscodeMediaSource", src)
	}
	d := hls.Decision()
	if d.HLS != true || d.TranscodeVideo != true {
		t.Errorf("decision = %+v", d)
	}
	if !strings.Contains(strings.Join(d.HLSRequiredTypes, ","), "hls-vo") {
		t.Errorf("required types = %v, want hls-vo", d.HLSRequiredTypes)
	}
	reasons := FlushTranscodeReasons()
	if !strings.Contains(reasons, "will transcode due to an incompatible codec. [Codec: vp9]") {
		t.Errorf("transcode reason missing; got:\n%s", reasons)
	}
}

// TestFactoryMissingFile.
func TestFactoryMissingFile(t *testing.T) {
	_, _, _, err := runFactory(t, "/nonexistent/nope.mp4", defaultReceiverProfile())
	if err == nil || !strings.Contains(err.Error(), ErrorFileNotFound) {
		t.Fatalf("err = %v, want %s", err, ErrorFileNotFound)
	}
}

// TestFactoryIncompatibleProbe: a non-media file must yield ErrorIncompatible.
func TestFactoryIncompatibleProbe(t *testing.T) {
	fx := mediatest.Ensure(t)
	// A text file is not media.
	bad := fx.Dir + "/notmedia.txt"
	if err := writeFile(bad, "hello world, definitely not a video"); err != nil {
		t.Fatal(err)
	}
	defer removeFile(bad)
	_, _, _, err := runFactory(t, bad, defaultReceiverProfile())
	if err == nil || !strings.Contains(err.Error(), ErrorIncompatible) {
		t.Fatalf("err = %v, want %s", err, ErrorIncompatible)
	}
}

// TestFactoryForcedFileSource: transcode policy NEVER bypasses probing.
func TestFactoryForcedFileSource(t *testing.T) {
	fx := mediatest.Ensure(t)
	p := DefaultPolicies()
	p.TranscodePolicy = PolicyNever
	f := NewMediaSourceFactory(fx.WebM, defaultReceiverProfile(), p)
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := src.(*DirectMediaSource); !ok {
		t.Fatalf("source = %T, want direct fallback", src)
	}
}

// TestFactoryQualityPresetForcesTranscode: requesting "720p" with the ALWAYS
// policy transcodes a compatible 1080p stream down to 720p with the preset's
// bitrate.
func TestFactoryQualityPresetForcesTranscode(t *testing.T) {
	p := DefaultPolicies()
	p.QualityPresetPolicy = PolicyAlways
	p.QualityPreset = "720p"
	FlushTranscodeReasons()
	f := NewMediaSourceFactory("/tmp/preset.mp4", defaultReceiverProfile(), p)
	stream := &probeStream{
		Index: 0, CodecType: "video", CodecName: "h264", Profile: "High",
		CodecTag: "0x31637661", Level: 41, Refs: 1, PixFmt: "yuv420p",
		Width: 1920, Height: 1080, RFrameRate: "24/1",
	}
	params, presets, sel, ok := f.processVideoStream(stream, 10000000)
	if !ok || params == nil {
		t.Fatal("processVideoStream failed")
	}
	if !params.Transcode {
		t.Fatal("expected transcode from forced preset")
	}
	if params.TargetWidth != 1280 || params.TargetHeight != 720 {
		t.Errorf("target = %dx%d, want 1280x720", params.TargetWidth, params.TargetHeight)
	}
	joined := strings.Join(params.Parameters, " ")
	for _, want := range []string{"-s 1280x720", "-vb 6291456", "-maxrate 6291456", "-bufsize 1M", "-preset veryfast"} {
		if !strings.Contains(joined, want) {
			t.Errorf("parameters missing %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "-crf") {
		t.Errorf("parameters should use the preset bitrate, not crf: %s", joined)
	}
	if sel != 1 { // Original, 720p, ...
		t.Errorf("selected index = %d, want 1", sel)
	}
	if len(presets) < 3 || !presets[1].Selected || !presets[1].Recommended {
		t.Errorf("presets = %+v", presets)
	}
	reasons := FlushTranscodeReasons()
	if !strings.Contains(reasons, "forced quality preset policy. [Preset: 720p]") {
		t.Errorf("preset reason missing:\n%s", reasons)
	}
}

// TestFactoryQualityPreset360p: the same forced-preset machinery on another
// table row - a 720p source downscaled to 360p must emit -s 640x360 and the
// 360p row's bitrate (-vb 2097152), proving the preset table drives the args.
func TestFactoryQualityPreset360p(t *testing.T) {
	p := DefaultPolicies()
	p.QualityPresetPolicy = PolicyAlways
	p.QualityPreset = "360p"
	f := NewMediaSourceFactory("/tmp/preset360.mp4", defaultReceiverProfile(), p)
	stream := &probeStream{
		Index: 0, CodecType: "video", CodecName: "h264", Profile: "High",
		CodecTag: "0x31637661", Level: 41, Refs: 1, PixFmt: "yuv420p",
		Width: 1280, Height: 720, RFrameRate: "24/1",
	}
	params, _, sel, ok := f.processVideoStream(stream, 6000000)
	if !ok || params == nil || !params.Transcode {
		t.Fatal("processVideoStream did not transcode for the forced preset")
	}
	if params.TargetWidth != 640 || params.TargetHeight != 360 {
		t.Errorf("target = %dx%d, want 640x360", params.TargetWidth, params.TargetHeight)
	}
	joined := strings.Join(params.Parameters, " ")
	for _, want := range []string{"-s 640x360", "-vb 2097152", "-maxrate 2097152", "-bufsize 1M"} {
		if !strings.Contains(joined, want) {
			t.Errorf("parameters missing %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "-crf") {
		t.Errorf("parameters should use the preset bitrate, not crf: %s", joined)
	}
	// Original, 720p, 576p, 480p, 360p, 240p - all fit a 1280x720 source;
	// the selected row is 360p (index 4).
	if sel != 4 {
		t.Errorf("selected index = %d, want 4 (360p)", sel)
	}
}

// TestFactoryResolutionCapPolicy.
func TestFactoryResolutionCapPolicy(t *testing.T) {
	fx := mediatest.Ensure(t)
	p := DefaultPolicies()
	p.ResolutionCap = 240
	p.ResolutionCapPolicy = PolicyAlways
	FlushTranscodeReasons()
	f := NewMediaSourceFactory(fx.MP4, defaultReceiverProfile(), p)
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}
	hls, ok := src.(*TranscodeMediaSource)
	if !ok {
		t.Fatalf("source = %T, want transcode (resolution cap)", src)
	}
	if w, h := hls.TargetResolution(); w != 426 || h != 240 {
		t.Errorf("target = %dx%d, want 426x240", w, h)
	}
	reasons := FlushTranscodeReasons()
	if !strings.Contains(reasons, "forced resolution cap policy. [Max: 240p, Got: 360p]") {
		t.Errorf("cap reason missing:\n%s", reasons)
	}
}

// TestFactoryHLSForcedWhenNoDirectHTTP: a device without http direct forces
// HLS always.
func TestFactoryHLSForcedWhenNoDirectHTTP(t *testing.T) {
	fx := mediatest.Ensure(t)
	profile := defaultReceiverProfile()
	profile.Protocols.Direct = []string{}
	FlushTranscodeReasons()
	f := NewMediaSourceFactory(fx.MP4, profile, DefaultPolicies())
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := src.(*TranscodeMediaSource); !ok {
		t.Fatalf("source = %T, want HLS forced", src)
	}
	if f.HLSStreamingPolicy() != PolicyAlways {
		t.Errorf("HLS policy = %q", f.HLSStreamingPolicy())
	}
	reasons := FlushTranscodeReasons()
	if !strings.Contains(reasons, "does not support HTTP direct streaming, forcing HLS always on") {
		t.Errorf("forced reason missing:\n%s", reasons)
	}
}

// TestProcessVideoCodecPixelFormatQuirk: pixel formats outside the supported
// list transcode (the reference's inverted indexOf behavior).
func TestProcessVideoCodecPixelFormatQuirk(t *testing.T) {
	fx := mediatest.Ensure(t)
	f := NewMediaSourceFactory(fx.MP4, defaultReceiverProfile(), DefaultPolicies())
	res, err := probeFile(fx.MP4)
	if err != nil {
		t.Fatal(err)
	}
	stream := &res.Streams[0]
	if f.processVideoCodec(stream, f.profile.Video) {
		t.Errorf("yuv420p should be compatible")
	}
	profile := defaultReceiverProfile()
	profile.Video.Codecs[0].PixelFormats = []string{"yuv444p"}
	if !f.processVideoCodec(stream, profile.Video) {
		t.Errorf("yuv420p should transcode when only yuv444p is supported (reference quirk)")
	}
	profile2 := defaultReceiverProfile()
	profile2.Video.Codecs[0].PixelFormats = nil
	if f.processVideoCodec(stream, profile2.Video) {
		t.Errorf("no pixel format list should skip the check")
	}
}

// TestProcessVideoCodecLevel: level outside the profile range transcodes.
func TestProcessVideoCodecLevel(t *testing.T) {
	fx := mediatest.Ensure(t)
	f := NewMediaSourceFactory(fx.MP4, defaultReceiverProfile(), DefaultPolicies())
	res, err := probeFile(fx.MP4)
	if err != nil {
		t.Fatal(err)
	}
	stream := &res.Streams[0]
	profile := defaultReceiverProfile()
	profile.Video.Codecs[0].MaxLevel = 20 // fixture is level 30
	FlushTranscodeReasons()
	if !f.processVideoCodec(stream, profile.Video) {
		t.Errorf("level 30 > max 20 should transcode")
	}
	reasons := FlushTranscodeReasons()
	// MinLevel 0 is "unset" in the reference (JS truthiness), so only the
	// max-side check fires, exactly like the original.
	if !strings.Contains(reasons, "out of range level. [Max: 20, Got: 30]") {
		t.Errorf("level reason missing:\n%s", reasons)
	}
}

// TestProcessAudioSurround: (a) with an AC3-capable profile the ac3 policy
// stream-copies the AC3 5.1 track - no transcode, the passthrough path the
// factory's surround machinery exists for; (b) without ac3 in the profile the
// ac3 policy falls back to the ac3 re-encode (6 channels, bumped bitrate);
// (c) with "disabled" it downmixes to stereo vorbis.
func TestProcessAudioSurround(t *testing.T) {
	fx := mediatest.Ensure(t)
	res, err := probeFile(fx.MKV)
	if err != nil {
		t.Fatal(err)
	}
	var ac3 *probeStream
	for i := range res.Streams {
		if res.Streams[i].CodecType == "audio" && res.Streams[i].CodecName == "ac3" {
			s := res.Streams[i]
			ac3 = &s
		}
	}
	if ac3 == nil {
		t.Fatal("no ac3 stream in fixture")
	}

	// (a) AC3-capable profile + policy ac3 → true passthrough (stream copy).
	p := DefaultPolicies()
	p.FivePointOne = FivePointOneAC3Passthrough
	f := NewMediaSourceFactory(fx.MKV, surroundReceiverProfile(), p)
	params, ok := f.processAudioStream(ac3)
	if !ok || params == nil {
		t.Fatal("processAudioStream failed")
	}
	if params.Transcode {
		t.Errorf("params = %+v, want ac3 passthrough (no transcode)", params)
	}
	if params.Codec != "ac3" {
		t.Errorf("codec = %q, want source codec ac3", params.Codec)
	}
	if params.Channels != 6 {
		t.Errorf("channels = %d, want 6 (source)", params.Channels)
	}

	// (b) No ac3 in the profile + policy ac3 → ac3 re-encode fallback.
	f2 := NewMediaSourceFactory(fx.MKV, defaultReceiverProfile(), p)
	params2, ok := f2.processAudioStream(ac3)
	if !ok || params2 == nil {
		t.Fatal("processAudioStream failed")
	}
	if !params2.Transcode || params2.Codec != "ac3" {
		t.Errorf("params2 = %+v, want ac3 re-encode", params2)
	}
	if params2.Channels != 6 {
		t.Errorf("channels = %d, want 6", params2.Channels)
	}
	if params2.Bitrate < 768000 {
		t.Errorf("bitrate = %d, want >= 768000", params2.Bitrate)
	}
	if params2.SampleRate != 48000 {
		t.Errorf("sample rate = %d, want 48000", params2.SampleRate)
	}

	// (c) Policy disabled → stereo vorbis downmix (SurroundOnly fires).
	p3 := DefaultPolicies()
	p3.FivePointOne = FivePointOneDisabledPassthrough
	f3 := NewMediaSourceFactory(fx.MKV, surroundReceiverProfile(), p3)
	params3, ok := f3.processAudioStream(ac3)
	if !ok || params3 == nil {
		t.Fatal("processAudioStream failed")
	}
	if !params3.Transcode || params3.Codec != "libvorbis" {
		t.Errorf("params3 = %+v, want vorbis downmix", params3)
	}
	if params3.Channels != 2 || params3.Quality != 7 {
		t.Errorf("downmix = %+v", params3)
	}
}

// TestProcessAudioStreamHLS: a passthrough audio param (AC3 5.1) becomes an
// "-acodec copy" HLS track carrying the source channels; a transcode param
// keeps the AAC path with the -strict -2 flags.
func TestProcessAudioStreamHLS(t *testing.T) {
	grp := hlsLadder[0]
	passthrough := TrackParams{
		Type: "audio", Stream: 2, Codec: "ac3", Transcode: false,
		Channels: 6, SampleRate: 48000, Bitrate: 224000, ChannelLayout: "5.1",
	}
	tr := processAudioStreamHLS(passthrough, grp)
	if tr.Transcode || tr.Codec != "copy" {
		t.Errorf("passthrough track = %+v, want stream copy", tr)
	}
	if tr.Channels != 6 || tr.SampleRate != 48000 {
		t.Errorf("passthrough metadata = %+v, want source channels/rate", tr)
	}
	if len(tr.Parameters) != 0 {
		t.Errorf("copy track must not carry AAC flags: %+v", tr.Parameters)
	}

	transcode := TrackParams{
		Type: "audio", Stream: 1, Codec: "ac3", Transcode: true,
		Channels: 6, SampleRate: 48000, Bitrate: 768000,
	}
	tr2 := processAudioStreamHLS(transcode, grp)
	if !tr2.Transcode || tr2.Codec != "aac" {
		t.Errorf("transcode track = %+v, want aac", tr2)
	}
	if tr2.Bitrate != grp.AudioBitrate {
		t.Errorf("bitrate = %d, want group %d", tr2.Bitrate, grp.AudioBitrate)
	}
	if len(tr2.Parameters) != 2 || tr2.Parameters[0] != "-strict" || tr2.Parameters[1] != "-2" {
		t.Errorf("aac flags = %+v, want -strict -2", tr2.Parameters)
	}
}

// TestHLSGroupConfig: master-playlist group shape for the mkv.
func TestHLSGroupConfig(t *testing.T) {
	fx := mediatest.Ensure(t)
	f := NewMediaSourceFactory(fx.MKV, defaultReceiverProfile(), DefaultPolicies())
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}
	hls := src.(*TranscodeMediaSource)
	cfg := hls.HLSConfig()
	if cfg == nil {
		t.Fatal("no HLS config")
	}
	if cfg.KeyframeInterval != DefaultHLSKeyframeInterval {
		t.Errorf("keyframe interval = %d", cfg.KeyframeInterval)
	}
	if len(cfg.Groups) != 1 {
		t.Fatalf("groups = %d, want 1", len(cfg.Groups))
	}
	g := cfg.Groups[0]
	if g.Codecs != "avc1.640028,mp4a.40.5" {
		t.Errorf("codecs = %q", g.Codecs)
	}
	if g.Bitrate <= 0 {
		t.Errorf("bitrate = %d", g.Bitrate)
	}
	// Video stream: h264 copied (not transcoded), scaled to fit 1280x720.
	var video *HLSTrack
	var audio *HLSTrack
	for i := range g.Streams {
		switch g.Streams[i].Type {
		case "video":
			video = &g.Streams[i]
		case "audio":
			audio = &g.Streams[i]
		}
	}
	if video == nil || audio == nil {
		t.Fatalf("streams = %+v", g.Streams)
	}
	if video.Transcode {
		t.Errorf("video should be copied, got transcode")
	}
	if video.TargetWidth != 640 || video.TargetHeight != 360 {
		t.Errorf("video target = %dx%d", video.TargetWidth, video.TargetHeight)
	}
	if audio.Transcode != true || audio.Codec != "aac" {
		t.Errorf("audio = %+v, want aac transcode", audio)
	}
	if audio.SampleRate > 48000 {
		t.Errorf("audio sample rate = %d", audio.SampleRate)
	}
	// The audio bitrate comes from the group (192000 = $i.audioBitrate).
	if audio.Bitrate != 192000 {
		t.Errorf("audio bitrate = %d, want 192000", audio.Bitrate)
	}
	// Subtitle extraction config.
	if len(cfg.Subtitles) != 1 {
		t.Fatalf("hls subtitles = %+v", cfg.Subtitles)
	}
	if cfg.Subtitles[0].Format != "srt" || cfg.Subtitles[0].Stream == 0 {
		t.Errorf("hls subtitle = %+v", cfg.Subtitles[0])
	}
	// Video parameters carry the exact flag set from the reference.
	params := strings.Join(video.Parameters, " ")
	for _, want := range []string{
		"-preset veryfast",
		"-pix_fmt yuv420p",
		"-vprofile high",
		"-vlevel 4.1",
		"-sc_threshold 0",
		"-refs 1",
		"-bsf:v h264_mp4toannexb",
		"scale=s=640x360:flags=bilinear",
	} {
		if !strings.Contains(params, want) {
			t.Errorf("video parameters missing %q: %s", want, params)
		}
	}
	// -g / -keyint_min = round(keyframeInterval * targetFPS) = 48.
	if !strings.Contains(params, "-g 48") || !strings.Contains(params, "-keyint_min 48") {
		t.Errorf("gop flags missing: %s", params)
	}
}

// TestAnalyzeInterlacement: synthetic packet drift beyond the spread remuxes.
func TestAnalyzeInterlacement(t *testing.T) {
	f := NewMediaSourceFactory("/tmp/x.mp4", defaultReceiverProfile(), DefaultPolicies())
	FlushTranscodeReasons()
	// Packets alternating video/audio with a huge pos gap.
	packets := []probePacket{
		{Pos: 0, StreamIndex: 0},
		{Pos: 1000000, StreamIndex: 1},
		{Pos: 2000000, StreamIndex: 0},
		{Pos: 3000000, StreamIndex: 1},
	}
	if !f.analyzeInterlacement(packets, 1024) {
		t.Error("expected remux for drifted packets")
	}
	reasons := FlushTranscodeReasons()
	if !strings.Contains(reasons, "Will remux because the MP4 is not optimized for HTTP streaming") {
		t.Errorf("interlacement reason missing:\n%s", reasons)
	}
	if f.analyzeInterlacement(packets, 1<<30) {
		t.Error("no remux expected for small drift")
	}
}

// TestFormatTitle.
func TestFormatTitle(t *testing.T) {
	if FormatTitle(nil) != "" {
		t.Error("nil tags should be empty")
	}
	if got := FormatTitle(map[string]string{"title": "T", "artist": "A", "album": "B"}); got != "T <i>on</i> B <i>by</i> A" {
		t.Errorf("full = %q", got)
	}
	if got := FormatTitle(map[string]string{"TITLE": "T", "ARTIST": "A"}); got != "T <i>by</i> A" {
		t.Errorf("uppercase = %q", got)
	}
	if got := FormatTitle(map[string]string{"title": "T"}); got != "T" {
		t.Errorf("title only = %q", got)
	}
}

// TestHLSAudioCodecFor: the master-playlist audio codec must be honest for a
// stream-COPIED track (eac3 → ec-3, ac3 → ac-3, …) so a Cast receiver decodes
// the real bytes instead of sitting IDLE on a false AAC advertisement
// (refs #47 #29). Transcoded audio and plain AAC keep the AAC string.
func TestHLSAudioCodecFor(t *testing.T) {
	cases := []struct {
		codec     string
		transcode bool
		want      string
	}{
		{"eac3", false, "ec-3"},         // copied E-AC3 - the "stuck at 0:00" bug
		{"ac3", false, "ac-3"},          // copied AC-3
		{"aac", false, "mp4a.40.5"},     // copied AAC keeps the AAC string
		{"eac3", true, "mp4a.40.5"},     // transcoded to AAC → AAC string
		{"opus", false, "opus"},         // copied Opus
		{"flac", false, "fLaC"},         // copied FLAC
		{"mp3", false, "mp4a.40.34"},    // copied MP3
		{"unknown", false, "mp4a.40.5"}, // unknown copied → historical default
	}
	for _, c := range cases {
		got := hlsAudioCodecFor(&TrackParams{Type: "audio", Codec: c.codec, Transcode: c.transcode})
		if got != c.want {
			t.Errorf("hlsAudioCodecFor(codec=%q transcode=%v) = %q, want %q", c.codec, c.transcode, got, c.want)
		}
	}
	if got := hlsAudioCodecFor(nil); got != "mp4a.40.5" {
		t.Errorf("hlsAudioCodecFor(nil) = %q, want mp4a.40.5", got)
	}
}
