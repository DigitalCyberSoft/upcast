package source

import (
	"math"
	"runtime"
	"strconv"
	"strings"

	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
)

// HLSTrack is what happens to one stream of the file.
type HLSTrack struct {
	Type          string // "video", "audio" or "subtitle"
	Stream        int
	Transcode     bool
	Codec         string // the encoder, "copy" for none
	SourceFPS     float64
	TargetFPS     float64
	SourceWidth   int
	SourceHeight  int
	TargetWidth   int
	TargetHeight  int
	Parameters    []string // for ffmpeg, after the codec
	Channels      int
	ChannelLayout string
	Bitrate       int
	SampleRate    int
	Quality       int    // for encoders that go by quality; then Bitrate does not count
	Format        string // of a subtitle file
}

// TrackParams is a track before HLS has put its own limits on it.
type TrackParams = HLSTrack

// HLSGroup is one variant of the master playlist.
type HLSGroup struct {
	Bitrate    int
	Codecs     string
	Resolution string
	Streams    []HLSTrack
}

// HLSConfig is what an HLS stream is made of.
type HLSConfig struct {
	Groups           []HLSGroup
	Subtitles        []HLSTrack
	KeyframeInterval int // seconds
}

// TranscodeConfig is how a file is transcoded. HLS is nil when the device cannot take it.
type TranscodeConfig struct {
	HLS *HLSConfig
}

// x264 is an encode that every device decodes: H.264 High, level 4.1, 8 bits.
func x264(speed string) []string {
	return []string{"-preset", speed, "-threads", strconv.Itoa(runtime.NumCPU()), "-pix_fmt", "yuv420p", "-vprofile", "high", "-vlevel", "4.1"}
}

// filmFPS is what a frame rate the device does not show is brought to.
const filmFPS = 24

// processVideoStream plans the picture: whether it is encoded again, and then how large and how fast.
// Also returned are the qualities to choose from and which of them this is. ok is false for a device
// without a screen.
func (f *MediaSourceFactory) processVideoStream(s *probe.Stream, fileBitrate int64) (t *TrackParams, presets []QualityPreset, selected int, ok bool) {
	if !f.profile.Video.Supported {
		note("stream %d is left out: the device shows no video", s.Index)
		return nil, nil, -1, false
	}
	p, fps := &f.policies, s.FrameRate()
	t = &TrackParams{
		Type: "video", Stream: s.Index, Codec: s.CodecName, SourceFPS: fps, TargetFPS: fps, Bitrate: int(fileBitrate),
		SourceWidth: s.Width, SourceHeight: s.Height, TargetWidth: s.Width, TargetHeight: s.Height,
	}
	// Each of these is enough by itself; all are asked, so that the log has every reason.
	if p.ResolutionCapPolicy == PolicyAlways && s.Height > p.ResolutionCap {
		t.Transcode = needs(s, "is over the forced resolution cap policy. [Max: %dp, Got: %dp]", p.ResolutionCap, s.Height)
	}
	if p.BitrateCapPolicy == PolicyAlways && int(fileBitrate) > p.BitrateCap {
		t.Transcode = needs(s, "is over the bitrate that is set as the most: %d kbit/s, not %d", fileBitrate/1000, p.BitrateCap/1000)
	}
	smaller := f.preset != nil && !f.preset.Original
	if p.QualityPresetPolicy == PolicyAlways && smaller {
		t.Transcode = needs(s, "goes by the forced quality preset policy. [Preset: %s]", f.preset.Identifier)
	}
	if turn, _ := strconv.Atoi(s.Tags["rotate"]); turn%360 != 0 {
		t.Transcode = needs(s, "is recorded on its side, and ffmpeg turns it upright")
	}
	t.Transcode = t.Transcode || f.processVideoCodec(s, f.profile.Video)
	if !t.Transcode {
		presets, selected = presetsFor(s.Width, s.Height, original)
		return t, presets, selected, true
	}

	choice, bitrate := original, 0
	switch {
	case smaller && p.QualityPresetPolicy != PolicyNever:
		choice, bitrate = f.preset.Identifier, f.preset.VideoBitrate
		t.TargetWidth, t.TargetHeight = ScaleToFit(s.Width, s.Height, f.preset.VideoMaxWidth, f.preset.VideoMaxHeight)
	default:
		if p.ResolutionCapPolicy != PolicyNever {
			t.TargetWidth, t.TargetHeight = ScaleToCap(s.Width, s.Height, p.ResolutionCap)
		}
		if p.BitrateCapPolicy != PolicyNever {
			bitrate = p.BitrateCap
		}
	}
	if d := f.profile.Video; d.MinFps != 0 && fps < float64(d.MinFps) || d.MaxFps != 0 && fps > float64(d.MaxFps) {
		t.TargetFPS = filmFPS
	}
	t.Codec = "libx264"
	t.Parameters = append(x264(p.X264Preset), "-s", AspectString(t.TargetWidth, t.TargetHeight))
	if bitrate > 0 {
		b := strconv.Itoa(bitrate)
		t.Parameters = append(t.Parameters, "-vb", b, "-maxrate", b, "-bufsize", "1M")
	}
	presets, selected = presetsFor(s.Width, s.Height, choice)
	return t, presets, selected, true
}

// processAudioStream plans the sound. ok is false for a device without any.
func (f *MediaSourceFactory) processAudioStream(s *probe.Stream) (t *TrackParams, ok bool) {
	if !f.profile.Audio.Supported {
		note("stream %d is left out: the device plays no sound", s.Index)
		return nil, false
	}
	t = &TrackParams{Type: "audio", Stream: s.Index, Codec: s.CodecName, ChannelLayout: s.ChannelLayout, Channels: s.Channels, Bitrate: 224000, SampleRate: s.SampleRateInt()}
	if !f.audioNeedsEncoding(s) {
		return t, true
	}
	t.Transcode, t.ChannelLayout = true, "stereo"
	if f.policies.surround() {
		t.Codec, t.Channels, t.Bitrate = f.policies.FivePointOne, 6, 768000
		t.Parameters = []string{"-strict", "experimental"}
	} else {
		t.Codec, t.Channels, t.Quality = "libvorbis", 2, 7
	}
	// The next rate up that the device plays, or else its highest.
	for _, rate := range f.profile.Audio.SampleRates {
		if rate >= s.SampleRateInt() || rate == f.profile.Audio.SampleRates[len(f.profile.Audio.SampleRates)-1] {
			t.SampleRate = rate
			break
		}
	}
	return t, true
}

// What an HLS stream says it holds: H.264 High level 4.0, and AAC.
const (
	hlsVideoCodec = "avc1.640028"
	hlsAudioCodec = "mp4a.40.5"
)

// hlsAudioCodecFor returns the RFC 6381 codec string to advertise for one audio
// stream in the HLS master playlist. A stream-COPIED non-AAC codec must be
// advertised honestly (eac3 → "ec-3", ac3 → "ac-3", …): advertising AAC while
// the segments actually carry E-AC3 makes a Cast receiver configure an AAC
// decoder and then sit IDLE on the real bytes - the "stuck at 0:00" cast bug
// (refs #47 #29). Transcoded audio (always AAC here) and plain AAC keep the
// historical AAC advertisement.
func hlsAudioCodecFor(t *TrackParams) string {
	if t == nil || t.Transcode {
		return hlsAudioCodec
	}
	switch t.Codec {
	case "eac3":
		return "ec-3"
	case "ac3":
		return "ac-3"
	case "opus":
		return "opus"
	case "flac":
		return "fLaC"
	case "mp3":
		return "mp4a.40.34"
	}
	return hlsAudioCodec
}

const (
	hlsAudioBitrate    = 192000
	hlsMaxVideoBitrate = 10 << 20
)

// hlsConfig plans the HLS stream of a file: one variant with the picture and the sound, and a file
// for each subtitle track.
func (f *MediaSourceFactory) hlsConfig(tracks []TrackParams, fileBitrate int64) *HLSConfig {
	c := &HLSConfig{KeyframeInterval: DefaultHLSKeyframeInterval}
	g := HLSGroup{Bitrate: hlsAudioBitrate}
	video, audio := "", ""
	for _, t := range tracks {
		switch t.Type {
		case "video":
			video = hlsVideoCodec
			g.Bitrate += int(fileBitrate)
			g.Resolution = AspectString(t.TargetWidth, t.TargetHeight)
			g.Streams = append(g.Streams, f.hlsVideo(t, min(int(fileBitrate)/10*9, hlsMaxVideoBitrate), c.KeyframeInterval))
		case "audio":
			if audio == "" {
				audio = hlsAudioCodecFor(&t)
			}
			g.Streams = append(g.Streams, processAudioStreamHLS(t, rung{AudioBitrate: hlsAudioBitrate}))
		case "subtitle":
			c.Subtitles = append(c.Subtitles, t)
		}
	}
	g.Codecs = strings.Trim(video+","+audio, ",")
	c.Groups = []HLSGroup{g}
	return c
}

// hlsVideo is the picture for HLS. The parameters are there for a copied picture too: with some
// devices it is encoded all the same. Every segment has to start at a keyframe, so these come at a
// fixed distance and nowhere else.
func (f *MediaSourceFactory) hlsVideo(t TrackParams, bitrate, keyframeInterval int) HLSTrack {
	filter := "scale=s=" + AspectString(t.TargetWidth, t.TargetHeight) + ":flags=bilinear"
	if t.TargetFPS != t.SourceFPS {
		filter += ",fps=fps=film"
	}
	every := strconv.Itoa(int(math.Round(float64(keyframeInterval) * t.TargetFPS)))
	kbit := bitrate / 1000
	rate := strconv.Itoa(kbit) + "k"
	t.Transcode = t.Transcode || f.profile.Video.HlsTranscodeAlways
	t.Codec, t.Bitrate = "libx264", 0 // the rate is in the parameters
	t.Parameters = append(x264(f.policies.X264Preset),
		"-g", every, "-keyint_min", every, "-sc_threshold", "0", "-refs", "1", "-bsf:v", "h264_mp4toannexb",
		"-vf", filter, "-vb", rate, "-maxrate", rate, "-minrate", rate, "-bufsize", strconv.Itoa(min(kbit, 2000))+"k")
	return t
}

// processAudioStreamHLS is the sound for HLS: AAC, or a copy of what the device plays anyway. MPEG-TS
// segments hold AC-3 as well as AAC, so surround sound passes through untouched.
func processAudioStreamHLS(t TrackParams, quality rung) HLSTrack {
	t.Bitrate, t.SampleRate, t.Quality, t.Parameters = quality.AudioBitrate, min(t.SampleRate, 48000), 0, nil
	if !t.Transcode {
		t.Codec = "copy"
		return t
	}
	t.Codec, t.Parameters = "aac", []string{"-strict", "-2"}
	return t
}
