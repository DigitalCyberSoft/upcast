package localhls

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/encoder"
	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
)

// No single GPU step may shrink a frame past what AMD's scaler survives (it
// crashed ffmpeg above 4 times), whatever the source and the rendition.
func TestGPUScaleStepsStayWithinTheLimit(t *testing.T) {
	for _, tc := range []struct {
		srcW, srcH, w, h int
		want             string
	}{
		{1920, 1080, 426, 240, "scale_vaapi=w=852:h=480:format=nv12,scale_vaapi=w=426:h=240:format=nv12"},
		{1280, 720, 426, 240, "scale_vaapi=w=426:h=240:format=nv12"},
		{1920, 1080, 640, 360, "scale_vaapi=w=640:h=360:format=nv12"},
		{1920, 800, 426, 178, "scale_vaapi=w=852:h=356:format=nv12,scale_vaapi=w=426:h=178:format=nv12"},
		{3840, 2160, 426, 240, "scale_vaapi=w=1704:h=960:format=nv12,scale_vaapi=w=852:h=480:format=nv12,scale_vaapi=w=426:h=240:format=nv12"},
		{1920, 1080, 0, 240, "scale_vaapi=w=-2:h=480:format=nv12,scale_vaapi=w=-2:h=240:format=nv12"},
		{0, 0, 426, 240, "scale_vaapi=w=426:h=240:format=nv12"},
	} {
		p := &Plan{MaxHeight: tc.h, SrcWidth: tc.srcW, SrcHeight: tc.srcH, rend: Rendition{Width: tc.w, Height: tc.h}}
		if got := p.gpuScale(); got != tc.want {
			t.Errorf("%dx%d to %dx%d:\n got %s\nwant %s", tc.srcW, tc.srcH, tc.w, tc.h, got, tc.want)
		}
	}
	if got := (&Plan{SrcWidth: 1920, SrcHeight: 1080}).gpuScale(); got != "scale_vaapi=format=nv12" {
		t.Errorf("full resolution: %s", got)
	}
}

func needFFmpeg(t *testing.T) string {
	t.Helper()
	real, err := exec.LookPath(FFmpegPath)
	if err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	return real
}

// A segment whose ffmpeg crashes on the GPU is made on the CPU in the same
// request, and the title does not go back to the GPU.
func TestGPUCrashFallsBackToTheCPU(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script for ffmpeg")
	}
	real := needFFmpeg(t)
	fx := mediatest.Ensure(t)
	dir := t.TempDir()
	calls := filepath.Join(dir, "gpu-runs")
	fake := filepath.Join(dir, "ffmpeg")
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *scale_vaapi*) echo x >> %q; kill -SEGV $$;; esac\nexec %q \"$@\"\n", calls, real)
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UPCAST_HLS_HWACCEL", "1")
	oldPath, oldCap := FFmpegPath, gpuCapability
	FFmpegPath = fake
	gpuCapability = func() encoder.Capability {
		return encoder.Capability{Available: true, Tier: encoder.TierGPU, PreferredH264Encoder: "h264_vaapi", RenderNode: "/dev/dri/renderD128"}
	}
	defer func() { FFmpegPath, gpuCapability = oldPath, oldCap; gpuCrashed.Delete(fx.MP4) }()

	plan, err := buildPlan(fx.MP4, DefaultSegmentSeconds, 240, Reencode)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	if !plan.usesGPU() {
		t.Fatal("the test must start on the GPU")
	}
	for _, n := range []int{0, 1} {
		var seg bytes.Buffer
		if err := plan.WriteSegment(context.Background(), &seg, n); err != nil || seg.Len() == 0 {
			t.Fatalf("segment %d after a GPU crash: %d bytes, err %v", n, seg.Len(), err)
		}
	}
	if b, _ := os.ReadFile(calls); strings.Count(string(b), "x") != 1 {
		t.Errorf("GPU runs = %d, want 1: the title must stay off it", strings.Count(string(b), "x"))
	}
	if plan.usesGPU() {
		t.Error("still marked for the GPU")
	}
}

// An ffmpeg that refuses the file (an ordinary exit) is not a crash: it must not
// send the title to the CPU.
func TestOnlyACrashLeavesTheGPU(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell")
	}
	if err := exec.Command("sh", "-c", "exit 1").Run(); crashed(err) {
		t.Error("exit 1 taken for a crash")
	}
	if err := exec.Command("sh", "-c", "kill -SEGV $$").Run(); !crashed(err) {
		t.Errorf("a segmentation fault was not taken for a crash: %v", err)
	}
	if crashed(nil) || crashed(context.Canceled) {
		t.Error("nil or a cancel taken for a crash")
	}
}

// Sound missing from the source is filled, in every delivery: the blocks that
// come out follow each other with no gap, for as long as the picture runs.
func TestMissingAudioIsFilled(t *testing.T) {
	real := needFFmpeg(t)
	fx := mediatest.Ensure(t)
	gappy := filepath.Join(t.TempDir(), "gappy.mp4")
	if out, err := exec.Command(real, "-v", "error", "-y", "-i", fx.MP4, "-c", "copy", "-bsf:a", "noise=drop='not(mod(n\\,10))*gt(n\\,3)'", gappy).CombinedOutput(); err != nil {
		t.Skipf("cannot make a file with gaps: %v %s", err, out)
	}
	for _, d := range []Delivery{Reencode, CopyTS, CopyFMP4} {
		plan, err := buildPlan(gappy, DefaultSegmentSeconds, 0, d)
		if err != nil || plan.Delivery() != d {
			t.Fatalf("%s: plan %v err %v", d, plan, err)
		}
		var seg bytes.Buffer
		if d.fmp4() {
			init, err := plan.InitSegment(context.Background(), plan.AudioStream)
			if err != nil {
				t.Fatalf("%s init: %v", d, err)
			}
			seg.Write(init)
		}
		if err := plan.WriteSegment(context.Background(), &seg, 0); err != nil {
			t.Fatalf("%s: %v", d, err)
		}
		plan.Close()
		out := filepath.Join(t.TempDir(), "seg")
		if err := os.WriteFile(out, seg.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		b, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "packet=pts_time", "-of", "csv=p=0", out).Output()
		if err != nil {
			t.Fatalf("%s: ffprobe: %v", d, err)
		}
		var last, worst float64
		n := 0
		for _, l := range strings.Fields(string(b)) {
			var at float64
			if _, err := fmt.Sscanf(strings.Trim(l, ","), "%f", &at); err != nil {
				continue
			}
			if n > 0 {
				worst = max(worst, at-last)
			}
			last = at
			n++
		}
		if n < 50 || worst > 0.0225 { // a block is 21.3ms
			t.Errorf("%s: %d audio blocks, the longest step between two is %.1fms, want 21.3ms", d, n, worst*1000)
		}
	}
}
