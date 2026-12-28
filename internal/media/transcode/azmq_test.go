package transcode

// azmq_test.go proves the pure-Go zmq4 client drives ffmpeg's azmq to change the
// audio volume in flight, with NO restart: a labeled volume filter runs at unity
// gain, SendFilterCommand raises it, and the segments encoded afterward are
// measurably louder. Skipped when ffmpeg lacks azmq (needs --enable-libzmq).

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var meanRe = regexp.MustCompile(`mean_volume:\s*(-?[0-9.]+) dB`)

func meanVolume(t *testing.T, wav string) float64 {
	t.Helper()
	out, _ := exec.Command("ffmpeg", "-hide_banner", "-i", wav, "-af", "volumedetect", "-f", "null", "-").CombinedOutput()
	m := meanRe.FindSubmatch(out)
	if m == nil {
		t.Fatalf("no mean_volume for %s:\n%s", wav, out)
	}
	v, _ := strconv.ParseFloat(string(m[1]), 64)
	return v
}

func TestAzmqLiveVolumeChange(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	filters, _ := exec.Command("ffmpeg", "-hide_banner", "-filters").Output()
	if !strings.Contains(string(filters), "azmq") {
		t.Skip("ffmpeg built without azmq (needs --enable-libzmq)")
	}
	dir := t.TempDir()
	addr := "tcp://127.0.0.1:5555" // azmq default bind (no bind_address = no filtergraph escaping in the test)
	// A quiet realtime tone through a labeled volume filter + azmq. 1s wav segments.
	args := []string{
		"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=5:sample_rate=48000,volume=0.2",
		"-af", "volume@vol=1.0,azmq",
		"-f", "segment", "-segment_time", "1", filepath.Join(dir, "s_%02d.wav"), "-nostdin",
	}
	cmd := exec.Command("ffmpeg", args...)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start ffmpeg: %v", err)
	}
	defer func() { _ = cmd.Process.Kill() }()

	time.Sleep(1800 * time.Millisecond) // let it run + bind the socket
	if err := SendFilterCommand(addr, "volume@vol", "volume", "5.0"); err != nil {
		t.Fatalf("SendFilterCommand: %v", err)
	}
	_ = cmd.Wait()

	early := meanVolume(t, filepath.Join(dir, "s_00.wav")) // gain 1.0
	late := meanVolume(t, filepath.Join(dir, "s_04.wav"))  // gain 5.0 (+~14 dB)
	if late-early < 8 {
		t.Errorf("live volume command had no effect: early=%.1f dB late=%.1f dB", early, late)
	} else {
		t.Logf("live gain change via zmq4->azmq: %.1f dB -> %.1f dB (+%.1f)", early, late, late-early)
	}
}

// TestSendFilterCommandFailFast: a command to a dead/absent endpoint (a transcode
// that already exited) must return an error quickly, not block - so SetAudioBoost
// can fall back to a restart instead of stalling the request.
func TestSendFilterCommandFailFast(t *testing.T) {
	start := time.Now()
	err := SendFilterCommand("ipc:///nonexistent/upcast_azmq_nope.sock", "volume@vol", "volume", "2.0")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected an error dialing a dead azmq endpoint")
	}
	if elapsed > 2*time.Second {
		t.Errorf("SendFilterCommand blocked %v on a dead endpoint; must fail fast", elapsed)
	}
}
