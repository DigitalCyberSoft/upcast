package probe

import (
	"math"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
)

func TestProbeMediaMP4(t *testing.T) {
	fx := mediatest.Ensure(t)
	res, err := ProbeMedia(fx.MP4, false)
	if err != nil {
		t.Fatalf("ProbeMedia: %v", err)
	}
	if res.Format.FormatName != "mov,mp4,m4a,3gp,3g2,mj2" {
		t.Errorf("format_name = %q", res.Format.FormatName)
	}
	if d := res.Format.DurationFloat(); math.Abs(d-6.0) > 0.1 {
		t.Errorf("duration = %v, want ~6", d)
	}
	if res.Format.BitRateInt() <= 0 {
		t.Errorf("bit_rate = %d, want > 0", res.Format.BitRateInt())
	}
	if res.Format.SizeInt() <= 0 {
		t.Errorf("size = %d, want > 0", res.Format.SizeInt())
	}
	if len(res.Streams) != 2 {
		t.Fatalf("streams = %d, want 2", len(res.Streams))
	}
	v := res.Streams[0]
	if v.CodecType != "video" || v.CodecName != "h264" {
		t.Errorf("stream0 = %s/%s, want video/h264", v.CodecType, v.CodecName)
	}
	if v.Profile != "High" || v.PixFmt != "yuv420p" {
		t.Errorf("video profile/pix = %q/%q", v.Profile, v.PixFmt)
	}
	if v.Width != 640 || v.Height != 360 {
		t.Errorf("video dims = %dx%d", v.Width, v.Height)
	}
	if v.FrameRate() != 24 {
		t.Errorf("frame rate = %v, want 24", v.FrameRate())
	}
	if v.IsAttachedPicture() {
		t.Errorf("video stream marked as attached picture")
	}
	a := res.Streams[1]
	if a.CodecType != "audio" || a.CodecName != "aac" {
		t.Errorf("stream1 = %s/%s, want audio/aac", a.CodecType, a.CodecName)
	}
	if a.Channels != 2 || a.ChannelLayout != "stereo" {
		t.Errorf("audio = %dch %q", a.Channels, a.ChannelLayout)
	}
	if a.SampleRateInt() != 48000 {
		t.Errorf("sample rate = %d, want 48000", a.SampleRateInt())
	}
}

func TestProbeMediaMKVStreams(t *testing.T) {
	fx := mediatest.Ensure(t)
	res, err := ProbeMedia(fx.MKV, false)
	if err != nil {
		t.Fatalf("ProbeMedia: %v", err)
	}
	if len(res.Streams) != 4 {
		t.Fatalf("streams = %d, want 4", len(res.Streams))
	}
	var videoCodec, subtitleCodec string
	var audioCodecs []string
	for _, s := range res.Streams {
		switch s.CodecType {
		case "video":
			videoCodec = s.CodecName
		case "audio":
			audioCodecs = append(audioCodecs, s.CodecName)
		case "subtitle":
			subtitleCodec = s.CodecName
		}
	}
	if videoCodec != "h264" {
		t.Errorf("video codec = %q", videoCodec)
	}
	if len(audioCodecs) != 2 || audioCodecs[0] != "aac" || audioCodecs[1] != "ac3" {
		t.Errorf("audio codecs = %v", audioCodecs)
	}
	if subtitleCodec != "subrip" {
		t.Errorf("subtitle codec = %q", subtitleCodec)
	}
	// The embedded subtitle carries the language tag.
	found := false
	for _, s := range res.Streams {
		if s.CodecType == "subtitle" && s.Tags != nil && s.Tags["language"] == "eng" {
			found = true
		}
	}
	if !found {
		t.Errorf("subtitle stream missing language=eng tag")
	}
}

func TestProbeMediaMissingFile(t *testing.T) {
	_, err := ProbeMedia("/nonexistent/definitely-missing.mp4", false)
	if err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestProbeInterlacedMedia(t *testing.T) {
	fx := mediatest.Ensure(t)
	// The reference probes the final second of the file (percentages).
	res, err := ProbeInterlacedMedia(fx.MP4, 5, 6)
	if err != nil {
		t.Fatalf("ProbeInterlacedMedia: %v", err)
	}
	// Result may legitimately be empty for tiny files; it must parse.
	_ = res
}

func TestGetDurationSync(t *testing.T) {
	fx := mediatest.Ensure(t)
	d := GetDurationSync(fx.MP4)
	if math.Abs(d-6.0) > 0.1 {
		t.Errorf("duration = %v, want ~6", d)
	}
	if d := GetDurationSync("/nonexistent"); d != 0 {
		t.Errorf("missing file duration = %v, want 0", d)
	}
}

func TestCodecTagInt(t *testing.T) {
	fx := mediatest.Ensure(t)
	res, err := ProbeMedia(fx.MP4, false)
	if err != nil {
		t.Fatal(err)
	}
	tag := res.Streams[0].CodecTag // "0x31637661"
	if CodecTagInt(tag) != 0x31637661 {
		t.Errorf("CodecTagInt(%q) = %#x, want 0x31637661", tag, CodecTagInt(tag))
	}
	if CodecTagInt("") != 0 {
		t.Errorf("empty tag should parse as 0")
	}
}

func TestRatioAndAspect(t *testing.T) {
	if Ratio("24/1") != 24 {
		t.Errorf("Ratio 24/1 = %v", Ratio("24/1"))
	}
	if Ratio("30000/1001") < 29.9 || Ratio("30000/1001") > 30 {
		t.Errorf("Ratio 30000/1001 = %v", Ratio("30000/1001"))
	}
	if Ratio("bogus") != 0 {
		t.Errorf("Ratio bogus = %v", Ratio("bogus"))
	}
	if AspectRatio("16:9") < 1.77 || AspectRatio("16:9") > 1.78 {
		t.Errorf("AspectRatio 16:9 = %v", AspectRatio("16:9"))
	}
	if AspectRatio("bogus") != 0 {
		t.Errorf("AspectRatio bogus = %v", AspectRatio("bogus"))
	}
}

func TestProbeVerboseFlag(t *testing.T) {
	fx := mediatest.Ensure(t)
	res, err := ProbeMedia(fx.MP4, true)
	if err != nil {
		t.Fatalf("verbose probe: %v", err)
	}
	if len(res.Streams) == 0 {
		t.Fatal("no streams")
	}
}
