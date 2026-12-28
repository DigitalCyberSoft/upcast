package source

import (
	"slices"
	"strings"

	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
)

// CodecLabel is the name people know a codec by, for the transcode badge (refs #47).
func CodecLabel(codec string) string {
	switch codec {
	case "hevc", "h265":
		return "H.265"
	case "h264", "x264":
		return "H.264"
	case "ac3":
		return "AC-3"
	case "eac3":
		return "E-AC-3"
	case "opus":
		return "Opus"
	case "vorbis":
		return "Vorbis"
	}
	return strings.ToUpper(codec)
}

// mp4FamilyName is the single joined demuxer-family name ffprobe reports for
// every member of the MP4/MOV/M4A/3GP/MJ2 family (an .mp4, .m4v, .mov all probe
// as this exact string).
const mp4FamilyName = "mov,mp4,m4a,3gp,3g2,mj2"

// mp4FamilyTokens are the bare container tokens a browser/receiver reports (via
// canPlayType / MediaSource.isTypeSupported) for a member of the MP4 family. A
// browser that can play an .mp4 reports "mp4", not ffprobe's joined name.
var mp4FamilyTokens = map[string]bool{
	"mp4": true, "mov": true, "m4a": true, "m4v": true,
	"3gp": true, "3g2": true, "mj2": true,
}

// formatSupported reports whether a client that lists the container format_names
// in `supported` can demux a source whose ffprobe format_name is `formatName`.
//
// An exact match is authoritative: the cast-receiver profile lists ffprobe's
// joined family strings verbatim ("mov,mp4,m4a,3gp,3g2,mj2", "matroska,webm").
// A browser probe instead reports a BARE token ("mp4"), which never string-
// equals the joined name - so a plain H.264/AAC .mp4 was wrongly flagged for a
// remux (direct=false), and the server then served an HLS playlist at the bare
// media URL that a direct <video> cannot demux (the "plays a preview but won't
// play" report). Treat any MP4-family token as clearing the whole MP4 family:
// every member is an ISO-BMFF the browser demuxes, so this is unambiguous.
//
// The "matroska,webm" family is deliberately NOT token-expanded: ffprobe reports
// an .mkv and a .webm identically, and a browser demuxes only webm, so a bare
// "webm" token must NOT clear an .mkv - it still remuxes. Only an exact
// "matroska,webm" entry (a real platform player, e.g. the Cast receiver) does.
func formatSupported(supported []string, formatName string) bool {
	if formatName != "" && slices.Contains(supported, formatName) {
		return true
	}
	return formatName == mp4FamilyName && slices.ContainsFunc(supported, func(s string) bool { return mp4FamilyTokens[s] })
}

// processVideoCodec reports whether a device cannot decode a video stream, and notes why.
func (f *MediaSourceFactory) processVideoCodec(s *probe.Stream, device VideoProfile) bool {
	i := slices.IndexFunc(device.Codecs, func(c VideoCodec) bool { return c.Name != "" && strings.Contains(c.Name, s.CodecName) })
	if i < 0 {
		return needs(s, "will transcode due to an incompatible codec. [Codec: %s]", s.CodecName)
	}
	c := device.Codecs[i]
	// A limit the profile leaves out is none, and so is a value the file leaves out no violation.
	if len(c.Profiles) > 0 && s.Profile != "" && !slices.Contains(c.Profiles, strings.ToLower(s.Profile)) {
		return needs(s, "is %s %s, which the device does not decode", s.CodecName, s.Profile)
	}
	if c.FourCC != nil && s.CodecTag != "" && !slices.Contains(c.FourCC, probe.CodecTagInt(s.CodecTag)) {
		return needs(s, "is tagged %s, which the device does not know", s.CodecTagString)
	}
	if c.MaxLevel != 0 && s.Level > c.MaxLevel {
		return needs(s, "has an out of range level. [Max: %d, Got: %d]", c.MaxLevel, s.Level)
	}
	if c.MinLevel != 0 && s.Level != 0 && s.Level < c.MinLevel {
		return needs(s, "has an out of range level. [Min: %d, Got: %d]", c.MinLevel, s.Level)
	}
	if c.MaxDpbMbs != 0 && s.Refs > MaxRefFrames(s.Width, s.Height, c.MaxDpbMbs) {
		return needs(s, "refers to %d frames, more than the device keeps at this size", s.Refs)
	}
	if c.PixelFormats != nil && s.PixFmt != "" && !slices.Contains(c.PixelFormats, s.PixFmt) {
		return needs(s, "has pixels in %s, which the device does not decode", s.PixFmt)
	}
	return false
}

// needs notes why a stream is encoded again. It returns true, for the caller to pass on.
func needs(s *probe.Stream, why string, args ...any) bool {
	note("stream %d "+why, append([]any{s.Index}, args...)...)
	return true
}

// MaxRefFrames is how many frames a decoder with room for maxDpbMbs macroblocks (16x16 pixels) keeps
// of a picture this size, and never more than 16: MaxDpbFrames of the H.264 standard, A.3.1.
func MaxRefFrames(width, height, maxDpbMbs int) int {
	blocks := ((width + 15) / 16) * ((height + 15) / 16)
	if blocks <= 0 {
		return 16
	}
	return min(maxDpbMbs/blocks, 16)
}

// surround reports whether sound with more than two channels is to stay so.
func (p Policies) surround() bool { return p.FivePointOne != FivePointOneDisabledPassthrough }

// audioNeedsEncoding reports whether a device cannot play an audio stream the way the surround
// setting wants it, and notes why.
func (f *MediaSourceFactory) audioNeedsEncoding(s *probe.Stream) bool {
	i := slices.IndexFunc(f.profile.Audio.Codecs, func(c AudioCodec) bool { return c.Name != "" && strings.Contains(c.Name, s.CodecName) })
	if i < 0 {
		return needs(s, "will transcode due to an incompatible codec. [Codec: %s]", s.CodecName)
	}
	c := f.profile.Audio.Codecs[i]
	want := f.policies.FivePointOne
	switch {
	case s.Profile == "HE-AACv2":
		return needs(s, "is HE-AACv2, which devices play in mono at best")
	case f.policies.surround() && !(c.Surround && strings.Contains(c.Name, want)):
		return needs(s, "is %s, and surround sound is set to %s", s.CodecName, want)
	case !f.policies.surround() && c.SurroundOnly:
		return needs(s, "is %s, a surround codec, and surround sound is off", s.CodecName)
	case !f.policies.surround() && s.Channels > 2:
		return needs(s, "has %d channels, and surround sound is off", s.Channels)
	}
	if rates := f.profile.Audio.SampleRates; len(rates) > 0 && !slices.Contains(rates, s.SampleRateInt()) {
		return needs(s, "has a sample rate of %s, which the device does not play", s.SampleRate)
	}
	return false
}

// textSubtitles names the formats of the subtitles that are text, by codec: those the server can
// turn into WebVTT. The others are pictures.
var textSubtitles = map[string]string{"srt": "srt", "subrip": "srt", "ssa": "ass", "ass": "ass", "webvtt": "webvtt"}

// subtitle plans a subtitle stream: it is copied out into a file. nil when it cannot be shown.
func (f *MediaSourceFactory) subtitle(s *probe.Stream) *TrackParams {
	format := textSubtitles[s.CodecName]
	shows := f.profile.Subtitle.Supported && slices.ContainsFunc(f.profile.Subtitle.Codecs, func(c Codec) bool { return strings.Contains(c.Name, "webvtt") })
	if format == "" || !shows {
		note("stream %d is left out: %s subtitles cannot be shown on this device", s.Index, s.CodecName)
		return nil
	}
	codec := s.CodecName
	if format == "ass" {
		codec = "copy"
	}
	return &TrackParams{Type: "subtitle", Stream: s.Index, Transcode: true, Codec: codec, Format: format}
}
