package transcode

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestHEVCInitHasTheSettingsOfTheStream: an encoder that writes other settings into the stream than
// the header announces, like the AMD one, still gives segments that decode.
func TestHEVCInitHasTheSettingsOfTheStream(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src.mp4")
	if msg, err := exec.Command("ffmpeg", "-loglevel", "error", "-nostats", "-y",
		"-f", "lavfi", "-i", "testsrc2=duration=4:size=320x180:rate=24", "-f", "lavfi", "-i", "sine=duration=4",
		"-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x265-params", "log-level=error:repeat-headers=1:keyint=24:min-keyint=24:scenecut=0",
		"-tag:v", "hev1", "-c:a", "aac", "-f", "mp4", "-movflags", "+frag_keyframe+empty_moov+default_base_moof+frag_discont+skip_trailer",
		"-use_editlist", "0", src).CombinedOutput(); err != nil {
		t.Skipf("this ffmpeg cannot make HEVC: %v (%s)", err, msg)
	}
	stream, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	// The PPS in the header, and one with other settings in its place.
	at := bytes.Index(stream, []byte("hvcC"))
	pps := at + bytes.Index(stream[at:], []byte{0x44, 0x01})
	if at < 0 || pps < at {
		t.Fatal("no PPS in the header")
	}
	right := bytes.Clone(stream[pps : pps+int(binary.BigEndian.Uint16(stream[pps-2:]))])
	copy(stream[pps+2:], []byte{0xC0, 0x62})
	wrong := bytes.Clone(stream[pps : pps+len(right)])
	if bytes.Equal(right, wrong) {
		t.Fatal("the PPS was that one already")
	}

	init, err := ReadFMP4Init(bytes.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(init, right) || bytes.Contains(init, wrong) {
		t.Error("the header does not have the PPS of the stream") // players may go by either
	}
	if !bytes.Contains(init, []byte("hvc1")) || bytes.Contains(init, []byte("hev1")) {
		t.Error("not tagged hvc1")
	}
	dir := t.TempDir()
	var again []byte
	bounds := []float64{0, 2}
	tail, err := SplitFMP4(bytes.NewReader(stream), SplitSpec{Dir: dir, Name: fmp4TestName, EndAt: func(i int) float64 {
		if i+1 < len(bounds) {
			return bounds[i+1]
		}
		return 1e9
	}, LastIdx: -1}, func(b []byte) { again = b })
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(init, again) {
		t.Error("the two ways to the init segment differ")
	}
	if err := FinalizeSegment(dir, fmp4TestName(tail)); err != nil {
		t.Fatal(err)
	}
	for i := range bounds {
		seg, err := os.ReadFile(filepath.Join(dir, fmp4TestName(i)))
		if err != nil {
			t.Fatal(err)
		}
		whole := filepath.Join(t.TempDir(), "whole.mp4")
		if err := os.WriteFile(whole, append(bytes.Clone(init), seg...), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("ffmpeg", "-loglevel", "error", "-i", whole, "-f", "null", "-").CombinedOutput()
		if err != nil || len(out) > 0 {
			t.Errorf("segment %d does not decode: %v\n%.300s", i, err, out)
		}
	}
}
