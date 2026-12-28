package rtc

// MediaPipe is the ffmpeg → pion-sample-track feeder: the media leg the epic
// flagged as net-new (neither the eduke32 nor the tasktank reference proves a
// media/SRTP pipeline - both are data-channel only). It runs one ffmpeg that
// emits two elementary streams over extra file descriptors - H.264 Annex-B on
// fd 3, Ogg-Opus on fd 4 - which pion's h264reader/oggreader parse into media
// samples written to the tracks. Seek restarts ffmpeg at -ss (mirroring
// TranscodeMediaSource.SeekSeconds); a short forced GOP keeps the post-seek
// gap under one keyframe interval.
//
// This ADDS a WebRTC sink alongside the existing HLS transcode
// (internal/media/source) - it does not replace or modify it; the cast/HLS
// path is untouched.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"github.com/pion/webrtc/v4/pkg/media/oggreader"
)

func mediaDebugf(format string, args ...interface{}) {
	log.Debugf("upcast:rtc:media", format, args...)
}

// WebRTCEncodeOptions parameterizes the ffmpeg WebRTC encode. Defaults target
// constrained-baseline H.264 + Opus with a short GOP (issue #49
// "Seek/keyframe alignment"). Width/Height/FPS/VideoBitrateK feed the #47
// device/bitrate down-transcode ladder (the phone reports specs on connect);
// zero values keep the source characteristic.
type WebRTCEncodeOptions struct {
	FFmpegPath    string  // ffmpeg binary (config.FFmpegPath); "" ⇒ "ffmpeg"
	Width         int     // scaled output width; 0 ⇒ source width
	Height        int     // scaled output height; 0 ⇒ source height
	FPS           int     // frame-rate cap; 0 ⇒ 30
	VideoBitrateK int     // target video kbps; 0 ⇒ CRF (quality) mode
	AudioBitrateK int     // Opus kbps; 0 ⇒ 128
	GOPSeconds    float64 // keyframe interval, seconds; 0 ⇒ 2
	CopyVideo     bool    // remux H.264 instead of re-encoding (CPU-saver; the
	//                       caller must know the source is already H.264 - the
	//                       #47 remux-when-possible decision)
}

// DefaultEncodeOptions is the safe transcode-everything default (correct for
// any source at the cost of CPU). The #47 factory decision can later flip
// CopyVideo on when the source is already H.264 to skip the re-encode.
func DefaultEncodeOptions() WebRTCEncodeOptions {
	return WebRTCEncodeOptions{FPS: 30, AudioBitrateK: 128, GOPSeconds: 2}
}

// buildWebRTCFFmpegArgs assembles the ffmpeg arguments emitting H.264 Annex-B
// on pipe:3 and Ogg-Opus on pipe:4. Pure (no exec) so it is unit-testable
// without running ffmpeg.
//
//   - "-re" paces reading at native frame rate so WriteSample is naturally
//     real-time (no separate ticker); a file otherwise dumps at disk speed.
//   - "-ss" before "-i" = fast input seek (the TranscodeMediaSource convention).
//   - baseline/no-B-frames + "repeat-headers=1" put SPS/PPS before every
//     keyframe so a mid-stream joiner and a post-seek restart both decode.
func buildWebRTCFFmpegArgs(inputPath string, startTime float64, opt WebRTCEncodeOptions) []string {
	fps := opt.FPS
	if fps <= 0 {
		fps = 30
	}
	gopSec := opt.GOPSeconds
	if gopSec <= 0 {
		gopSec = 2
	}
	gop := int(float64(fps) * gopSec)
	if gop < 1 {
		gop = fps
	}
	audioK := opt.AudioBitrateK
	if audioK <= 0 {
		audioK = 128
	}

	args := []string{"-loglevel", "warning", "-hide_banner", "-nostats", "-re"}
	if startTime > 0 {
		args = append(args, "-ss", strconv.FormatFloat(startTime, 'f', -1, 64))
	}
	args = append(args, "-i", inputPath)

	// Video → fd 3.
	args = append(args, "-map", "0:v:0")
	if opt.CopyVideo {
		args = append(args, "-c:v", "copy", "-bsf:v", "h264_mp4toannexb")
	} else {
		if opt.Width > 0 && opt.Height > 0 {
			args = append(args, "-vf", "scale="+strconv.Itoa(opt.Width)+":"+strconv.Itoa(opt.Height))
		}
		args = append(args,
			"-c:v", "libx264",
			"-profile:v", "baseline",
			"-level", "3.1",
			"-pix_fmt", "yuv420p",
			"-preset", "veryfast",
			"-tune", "zerolatency",
			"-r", strconv.Itoa(fps),
			"-g", strconv.Itoa(gop),
			"-keyint_min", strconv.Itoa(gop),
			"-sc_threshold", "0",
			"-bf", "0",
			"-x264-params", "repeat-headers=1",
		)
		if opt.VideoBitrateK > 0 {
			br := strconv.Itoa(opt.VideoBitrateK) + "k"
			args = append(args, "-b:v", br, "-maxrate", br,
				"-bufsize", strconv.Itoa(opt.VideoBitrateK*2)+"k")
		} else {
			args = append(args, "-crf", "23")
		}
	}
	args = append(args, "-f", "h264", "pipe:3")

	// Audio → fd 4. "0:a:0?" makes audio optional: a video-only source just
	// leaves the ogg stream empty and the audio feeder EOFs harmlessly.
	args = append(args,
		"-map", "0:a:0?",
		"-c:a", "libopus",
		"-ar", "48000",
		"-ac", "2",
		"-b:a", strconv.Itoa(audioK)+"k",
		"-f", "ogg", "pipe:4",
	)
	return args
}

// MediaPipe owns one ffmpeg process feeding a peer's video+audio tracks.
type MediaPipe struct {
	opt   WebRTCEncodeOptions
	input string
	video *webrtc.TrackLocalStaticSample
	audio *webrtc.TrackLocalStaticSample

	mu      sync.Mutex
	cmd     *exec.Cmd
	cancel  context.CancelFunc
	gen     int // restart generation; a feeder from an older ffmpeg self-exits
	stopped bool
}

// NewMediaPipe builds a feeder for input → (video, audio). Start/Seek spawn
// ffmpeg; Stop kills it. The tracks come from Peer.AddMediaTracks.
func NewMediaPipe(input string, video, audio *webrtc.TrackLocalStaticSample, opt WebRTCEncodeOptions) *MediaPipe {
	if opt.FFmpegPath == "" {
		opt.FFmpegPath = "ffmpeg"
	}
	return &MediaPipe{opt: opt, input: input, video: video, audio: audio}
}

// Start begins feeding at startTime (seconds). Safe to call once ICE connects.
func (mp *MediaPipe) Start(startTime float64) error { return mp.restart(startTime) }

// Seek restarts ffmpeg at startTime (the phone's control-channel seek). The
// old ffmpeg + its feeders are torn down first; the generation counter makes
// any late sample from the old process a no-op.
func (mp *MediaPipe) Seek(startTime float64) error { return mp.restart(startTime) }

func (mp *MediaPipe) restart(startTime float64) error {
	mp.mu.Lock()
	if mp.stopped {
		mp.mu.Unlock()
		return errors.New("rtc: media pipe stopped")
	}
	if mp.cancel != nil {
		mp.cancel()
	}
	if mp.cmd != nil && mp.cmd.Process != nil {
		_ = mp.cmd.Process.Kill()
	}
	mp.gen++
	gen := mp.gen
	ctx, cancel := context.WithCancel(context.Background())
	mp.cancel = cancel
	mp.mu.Unlock()

	videoR, videoW, err := os.Pipe()
	if err != nil {
		cancel()
		return fmt.Errorf("rtc: video pipe: %w", err)
	}
	audioR, audioW, err := os.Pipe()
	if err != nil {
		cancel()
		videoR.Close()
		videoW.Close()
		return fmt.Errorf("rtc: audio pipe: %w", err)
	}

	args := buildWebRTCFFmpegArgs(mp.input, startTime, mp.opt)
	mediaDebugf("ffmpeg %s", strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, mp.opt.FFmpegPath, args...)
	// ExtraFiles[0] becomes fd 3, [1] becomes fd 4 in the child (fd 0/1/2 are
	// stdin/out/err), matching "pipe:3"/"pipe:4" above.
	cmd.ExtraFiles = []*os.File{videoW, audioW}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		videoR.Close()
		videoW.Close()
		audioR.Close()
		audioW.Close()
		return fmt.Errorf("rtc: start ffmpeg: %w", err)
	}
	// The child holds its own dups now; close our write ends so a finished
	// ffmpeg propagates EOF to the readers.
	videoW.Close()
	audioW.Close()

	mp.mu.Lock()
	mp.cmd = cmd
	mp.mu.Unlock()

	go mp.feedVideo(gen, videoR)
	go mp.feedAudio(gen, audioR)
	go func() {
		err := cmd.Wait()
		videoR.Close()
		audioR.Close()
		if err != nil && ctx.Err() == nil {
			mediaDebugf("ffmpeg exited: %v (%s)", err, strings.TrimSpace(stderr.String()))
		}
	}()
	return nil
}

// feedVideo parses the H.264 Annex-B elementary stream and writes one sample
// per VCL NAL, caching SPS/PPS and prepending them to each IDR keyframe.
func (mp *MediaPipe) feedVideo(gen int, r *os.File) {
	defer r.Close()
	reader, err := h264reader.NewReader(r)
	if err != nil {
		mediaDebugf("h264 reader: %v", err)
		return
	}
	fps := mp.opt.FPS
	if fps <= 0 {
		fps = 30
	}
	frameDur := time.Second / time.Duration(fps)
	startCode := []byte{0x00, 0x00, 0x00, 0x01}
	var paramSets []byte
	for {
		if mp.staleOrStopped(gen) {
			return
		}
		nal, err := reader.NextNAL()
		if errors.Is(err, io.EOF) || err == io.ErrUnexpectedEOF {
			return
		}
		if err != nil {
			mediaDebugf("nextNAL: %v", err)
			return
		}
		// h264reader strips the start code; the pion H.264 packetizer wants
		// Annex-B, so re-prepend it.
		data := append(append([]byte{}, startCode...), nal.Data...)
		switch nal.UnitType {
		case h264reader.NalUnitTypeSPS, h264reader.NalUnitTypePPS:
			paramSets = append(paramSets, data...)
			continue
		case h264reader.NalUnitTypeAUD, h264reader.NalUnitTypeSEI:
			continue // access-unit delimiters / SEI aren't needed downstream
		case h264reader.NalUnitTypeCodedSliceIdr:
			if len(paramSets) > 0 {
				data = append(append([]byte{}, paramSets...), data...)
			}
		}
		if err := mp.video.WriteSample(media.Sample{Data: data, Duration: frameDur}); err != nil {
			mediaDebugf("write video sample: %v", err)
			return
		}
	}
}

// feedAudio parses Ogg-Opus pages and writes one sample per page, pacing by
// the granule-position delta (the pion play-from-disk convention).
func (mp *MediaPipe) feedAudio(gen int, r *os.File) {
	defer r.Close()
	ogg, _, err := oggreader.NewWith(r)
	if err != nil {
		// A video-only source produces no ogg stream - expected, not fatal.
		mediaDebugf("ogg reader (no audio?): %v", err)
		return
	}
	var lastGranule uint64
	for {
		if mp.staleOrStopped(gen) {
			return
		}
		data, hdr, err := ogg.ParseNextPage()
		if errors.Is(err, io.EOF) || err == io.ErrUnexpectedEOF {
			return
		}
		if err != nil {
			mediaDebugf("ogg page: %v", err)
			return
		}
		sampleCount := float64(hdr.GranulePosition - lastGranule)
		lastGranule = hdr.GranulePosition
		dur := time.Duration((sampleCount/48000)*1000) * time.Millisecond
		if err := mp.audio.WriteSample(media.Sample{Data: data, Duration: dur}); err != nil {
			mediaDebugf("write audio sample: %v", err)
			return
		}
	}
}

// staleOrStopped reports whether this feeder belongs to a superseded ffmpeg
// generation (post-seek) or the pipe has been stopped.
func (mp *MediaPipe) staleOrStopped(gen int) bool {
	mp.mu.Lock()
	defer mp.mu.Unlock()
	return mp.stopped || gen != mp.gen
}

// Stop tears the pipe down permanently (kills ffmpeg, stops the feeders).
// Idempotent.
func (mp *MediaPipe) Stop() {
	mp.mu.Lock()
	if mp.stopped {
		mp.mu.Unlock()
		return
	}
	mp.stopped = true
	cancel := mp.cancel
	cmd := mp.cmd
	mp.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
