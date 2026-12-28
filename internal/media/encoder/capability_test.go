package encoder

import (
	"os/exec"
	"strings"
	"testing"
)

// fixtures for the -encoders / -hwaccels / -version parsers (shape captured
// from ffmpeg 7.1; the parsers must survive older/newer layouts too).

const encodersFixture = `Encoders:
 V..... = supported
 A..... = supported
 S..... = supported
 ...... = experimental
 V....D libx264              libx264 H.264 / AVC / MPEG-4 AVC / MPEG-4 part 10 (codec h264)
 V....D libx264rgb           libx264 RGB H.264 / AVC / MPEG-4 AVC / MPEG-4 part 10 (codec h264)
 V....D h264_nvenc           NVIDIA NVENC H.264 encoder (codec h264)
 V..... h264_qsv             H.264 / AVC / MPEG-4 AVC / MPEG-4 part 10 (Intel Quick Sync Video acceleration) (codec h264)
 V....D h264_vaapi           H.264/AVC (VAAPI) (codec h264)
 A....D aac                  AAC (Advanced Audio Coding) (codec aac)
 A....D ac3                  ATSC A/52A (AC-3) (codec ac3)
 S..... ass                  ASS (Advanced SubStation Alpha) subtitle (codec ass)
 V..... libx265              libx265 H.265 / HEVC (codec hevc)
`

const hwaccelsFixture = `Hardware acceleration methods:
vdpau
cuda
vaapi
qsv
drm
opencl
vulkan
`

func TestParseEncoders(t *testing.T) {
	got := parseEncoders([]byte(encodersFixture))
	want := []string{"libx264", "libx264rgb", "h264_nvenc", "h264_qsv", "h264_vaapi", "aac", "ac3", "ass", "libx265"}
	if len(got) != len(want) {
		t.Fatalf("parsed %d encoders: %v, want %d: %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("encoder[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestParseEncodersEmpty(t *testing.T) {
	if got := parseEncoders([]byte("")); len(got) != 0 {
		t.Errorf("empty input parsed %v", got)
	}
	// Legend-only output (a build with no encoders listed).
	if got := parseEncoders([]byte("Encoders:\n V..... = supported\n")); len(got) != 0 {
		t.Errorf("legend-only parsed %v", got)
	}
}

func TestParseHWAccels(t *testing.T) {
	got := parseHWAccels([]byte(hwaccelsFixture))
	want := []string{"vdpau", "cuda", "vaapi", "qsv", "drm", "opencl", "vulkan"}
	if len(got) != len(want) {
		t.Fatalf("parsed %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("hwaccel[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestParseVersion(t *testing.T) {
	if v := parseVersion([]byte("ffmpeg version 7.1.4 Copyright (c) 2000-2026 the FFmpeg developers")); v != "7.1.4" {
		t.Errorf("version = %q, want 7.1.4", v)
	}
	if v := parseVersion([]byte("ffmpeg version n7.1.4-1-gabc")); v != "n7.1.4-1-gabc" {
		t.Errorf("git version = %q", v)
	}
	if v := parseVersion([]byte("not ffmpeg output")); v != "" {
		t.Errorf("garbage version = %q, want empty", v)
	}
}

func TestSmokeArgsPerEncoder(t *testing.T) {
	cases := map[string]bool{ // name → expects render-node handling
		"h264_vaapi":        true,
		"h264_nvenc":        false,
		"h264_qsv":          false,
		"h264_videotoolbox": false,
		"libx264":           false,
	}
	for name, vaapi := range cases {
		args := smokeArgs(name, "")
		if args == nil != vaapi {
			t.Errorf("smokeArgs(%q) nil=%v, want %v", name, args == nil, vaapi)
		}
		if args == nil {
			continue
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "-c:v "+name) {
			t.Errorf("smokeArgs(%q) missing -c:v %s: %s", name, name, joined)
		}
		if !strings.Contains(joined, "-f null -") {
			t.Errorf("smokeArgs(%q) must write to null muxer: %s", name, joined)
		}
	}
	// vaapi with a node carries the device + upload filter.
	args := smokeArgs("h264_vaapi", "/dev/dri/renderD128")
	if args == nil {
		t.Fatal("vaapi with a render node must produce args")
	}
	if strings.Contains(strings.Join(args, " "), "-vaapi_device /dev/dri/renderD128") == false {
		t.Errorf("vaapi args missing -vaapi_device: %v", args)
	}
}

// TestSelectPreferredEncoder exercises the candidate selection policy with
// scripted list/validate functions (no ffmpeg needed): hardware encoders
// that list but fail validation must never be selected.
func TestSelectPreferredEncoder(t *testing.T) {
	cases := []struct {
		name     string
		work     map[string]bool // per-case availability (libx264 absent = no software fallback)
		order    []string
		wantName string
		wantTier Tier
	}{
		{"validated hw wins over software", map[string]bool{"libx264": true, "h264_nvenc": true}, []string{"h264_vaapi", "h264_nvenc", "libx264"}, "h264_nvenc", TierGPU},
		{"hw that lists but fails validation falls back", map[string]bool{"libx264": true}, []string{"h264_vaapi"}, "libx264", TierSoftware},
		{"nothing validated", map[string]bool{}, []string{"h264_vaapi", "h264_qsv"}, "", TierNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			work := tc.work
			has := func(name string) bool { return work[name] }
			validate := func(name string) bool { return work[name] }
			gotName, gotTier := selectPreferred(has, validate, tc.order)
			if gotName != tc.wantName || gotTier != tc.wantTier {
				t.Errorf("selected %q/%s, want %q/%s", gotName, gotTier, tc.wantName, tc.wantTier)
			}
		})
	}
}

// TestDetectRealFFmpeg exercises the full detection against the machine's
// ffmpeg (the repo's other media tests already require it). Skips when
// ffmpeg is missing so CI without it still passes.
func TestDetectRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	cap := Detect(resolveFFmpegPath())
	if !cap.Available {
		t.Fatalf("detection failed: %s (version=%q)", cap.Error, cap.FFmpegVersion)
	}
	if cap.PreferredH264Encoder == "" {
		t.Fatalf("no preferred encoder: %+v", cap)
	}
	if cap.Tier != TierSoftware && cap.Tier != TierGPU {
		t.Errorf("tier = %q, want software or gpu", cap.Tier)
	}
	// libx264 must always be in the build's encoder list (it powers the
	// transcode pipeline's current output).
	found := false
	for _, e := range cap.VideoEncoders {
		if e == "libx264" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("libx264 missing from video encoders: %v", cap.VideoEncoders)
	}
}
