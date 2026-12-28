package rtc

import (
	"strings"
	"testing"

	"github.com/pion/webrtc/v4"
)

// hasFlag reports whether args contains flag immediately followed by value.
func hasFlag(args []string, flag, value string) bool {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func hasArg(args []string, a string) bool {
	for _, x := range args {
		if x == a {
			return true
		}
	}
	return false
}

// TestBuildWebRTCFFmpegArgs verifies the pure ffmpeg arg builder emits the
// WebRTC-baseline encode (H.264 constrained-baseline + Opus), the two
// elementary-stream pipes (fd 3 / fd 4), a short forced GOP, and the seek/
// bitrate-ladder knobs. This is the SDP/track-wiring-adjacent logic that can be
// checked without ffmpeg or a network peer.
func TestBuildWebRTCFFmpegArgs(t *testing.T) {
	// Default (transcode-everything) encode at a resume offset.
	args := buildWebRTCFFmpegArgs("/media/movie.mkv", 42.5, DefaultEncodeOptions())

	if !hasFlag(args, "-i", "/media/movie.mkv") {
		t.Errorf("input not mapped: %v", args)
	}
	if !hasArg(args, "-re") {
		t.Error("missing -re (native-rate pacing)")
	}
	if !hasFlag(args, "-ss", "42.5") {
		t.Errorf("seek offset not applied: %v", args)
	}
	// Video: libx264 constrained-baseline, no B-frames, into pipe:3.
	if !hasFlag(args, "-c:v", "libx264") || !hasFlag(args, "-profile:v", "baseline") {
		t.Errorf("video not constrained-baseline H.264: %v", args)
	}
	if !hasFlag(args, "-bf", "0") {
		t.Error("B-frames not disabled (bad for low-latency WebRTC)")
	}
	if !hasFlag(args, "-f", "h264") {
		t.Error("video elementary-stream format not h264")
	}
	if !hasArg(args, "pipe:3") {
		t.Error("video not routed to fd 3 (pipe:3)")
	}
	// GOP forced to fps*GOPSeconds = 30*2 = 60, with min-keyint pinned to match.
	if !hasFlag(args, "-g", "60") || !hasFlag(args, "-keyint_min", "60") {
		t.Errorf("short GOP not forced: %v", args)
	}
	// Audio: libopus 48k stereo into pipe:4, optionally mapped.
	if !hasFlag(args, "-c:a", "libopus") || !hasFlag(args, "-f", "ogg") {
		t.Errorf("audio not Opus/ogg: %v", args)
	}
	if !hasFlag(args, "-map", "0:a:0?") {
		t.Error("audio map not optional (video-only sources would fail)")
	}
	if !hasArg(args, "pipe:4") {
		t.Error("audio not routed to fd 4 (pipe:4)")
	}

	// No -ss at position 0.
	if hasArg(buildWebRTCFFmpegArgs("/x.mp4", 0, DefaultEncodeOptions()), "-ss") {
		t.Error("-ss emitted for startTime 0")
	}

	// Remux path: copy the video stream instead of re-encoding.
	remux := buildWebRTCFFmpegArgs("/x.mp4", 0, WebRTCEncodeOptions{CopyVideo: true})
	if !hasFlag(remux, "-c:v", "copy") || !hasFlag(remux, "-bsf:v", "h264_mp4toannexb") {
		t.Errorf("CopyVideo did not remux: %v", remux)
	}
	if hasFlag(remux, "-c:v", "libx264") {
		t.Error("CopyVideo still re-encoded")
	}

	// #47 down-transcode ladder: explicit resolution + bitrate cap.
	ladder := buildWebRTCFFmpegArgs("/x.mp4", 0, WebRTCEncodeOptions{
		Width: 1280, Height: 720, FPS: 30, VideoBitrateK: 2500,
	})
	if !hasFlag(ladder, "-vf", "scale=1280:720") {
		t.Errorf("scale filter not applied: %v", ladder)
	}
	if !hasFlag(ladder, "-b:v", "2500k") || !hasFlag(ladder, "-maxrate", "2500k") {
		t.Errorf("bitrate cap not applied: %v", ladder)
	}
}

// TestAddMediaTracks verifies the track-wiring side (no network): a media peer
// carries an H.264 video track and an Opus audio track, and the PeerConnection
// gained the two transceivers that will ride the answer SDP. Constructing the
// peer allocates no ICE and opens no socket.
func TestAddMediaTracks(t *testing.T) {
	p, err := NewPeer(PeerOptions{ID: "phone-1", Offerer: false, ICEServers: nil})
	if err != nil {
		t.Fatalf("NewPeer: %v", err)
	}
	defer p.Close()

	if err := p.AddMediaTracks(); err != nil {
		t.Fatalf("AddMediaTracks: %v", err)
	}
	if p.VideoTrack() == nil || p.AudioTrack() == nil {
		t.Fatal("tracks nil after AddMediaTracks")
	}
	if got := p.VideoTrack().Codec().MimeType; got != webrtc.MimeTypeH264 {
		t.Errorf("video codec = %q, want %q", got, webrtc.MimeTypeH264)
	}
	if got := p.AudioTrack().Codec().MimeType; got != webrtc.MimeTypeOpus {
		t.Errorf("audio codec = %q, want %q", got, webrtc.MimeTypeOpus)
	}
	var kinds []string
	for _, tr := range p.PC().GetTransceivers() {
		kinds = append(kinds, tr.Kind().String())
	}
	if len(kinds) < 2 || !strings.Contains(strings.Join(kinds, ","), "video") ||
		!strings.Contains(strings.Join(kinds, ","), "audio") {
		t.Errorf("transceivers = %v, want video+audio", kinds)
	}
}
