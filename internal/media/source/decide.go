package source

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
)

// Decision says how a file reaches the device, and why.
type Decision struct {
	MediaType        string
	Direct           bool
	HLS              bool
	TranscodeVideo   bool
	TranscodeAudio   bool
	Remux            bool
	HLSForced        bool
	HLSRequiredTypes []string
	// MissingAudio is how many seconds of sound the first audio track lacks
	// (probe.Stream.MissingAudio). A browser playing such a file directly plays the
	// rest back to back, so the sound runs ahead of the picture by as much.
	MissingAudio float64
}

// MediaSourceFactory decides how to play a file on a device: as it is, in another container, or
// encoded again, and in that case which of its streams.
type MediaSourceFactory struct {
	path     string
	profile  Profile
	policies Policies
	hls      string         // when to use HLS, by what the device can load
	preset   *QualityPreset // the quality somebody asked for, nil for none

	// FrontierFor (issue #43) returns the live safe contiguous prefix of an
	// in-progress download for the given path (0 when the file is not one).
	// Stamped onto every DirectMediaSource the factory creates so cast
	// serving never pulls past written bytes. Nil = complete-file behavior.
	FrontierFor func(path string) (int64, bool)
}

// NewMediaSourceFactory prepares the decision for a file on a device.
func NewMediaSourceFactory(path string, profile Profile, policies Policies) *MediaSourceFactory {
	// ffmpeg runs in another folder, so a relative path would be lost on it.
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	f := &MediaSourceFactory{path: path, profile: profile, policies: policies, hls: PolicyNever, preset: PresetByID(policies.QualityPreset)}
	if !slices.Contains(profile.Protocols.Direct, "http") {
		f.hls = PolicyAlways
		note("the device does not support HTTP direct streaming, forcing HLS always on")
	} else if !slices.Contains(profile.Protocols.Transcode, "http") {
		f.hls = PolicyAvoidTranscode
	}
	return f
}

// HLSStreamingPolicy says when this device gets HLS: always, only for what is not played as it is
// ("sometimes"), or never.
func (f *MediaSourceFactory) HLSStreamingPolicy() string { return f.hls }

// Run probes the file and returns what plays it, the qualities it can be had in, which of them is
// chosen, and an error that is one of the Error constants.
func (f *MediaSourceFactory) Run() (MediaSource, []QualityPreset, int, error) {
	if _, err := os.Stat(f.path); err != nil {
		return nil, nil, -1, errors.New(ErrorFileNotFound)
	}
	if f.policies.TranscodePolicy == PolicyNever {
		return f.unprobed(), nil, -1, nil
	}
	res, err := probe.ProbeMedia(f.path, false)
	var tail *probe.Packets
	if end := 0; err == nil && res.Format.FormatName == mp4FamilyName {
		if end = int(res.Format.DurationFloat()); end > 0 {
			tail, err = probe.ProbeInterlacedMedia(f.path, end-1, end)
		}
	}
	if errors.Is(err, probe.ErrProbeTimeout) {
		// A slow disk says nothing about the file, and most files play as they are.
		log.Debugf(decideNS, "%s: no answer from ffprobe in time, playing it as it is", f.path)
		return f.unprobed(), nil, -1, nil
	}
	if err != nil {
		log.Debugf(decideNS, "%s: %v", f.path, err)
		return nil, nil, -1, errors.New(ErrorIncompatible)
	}
	return f.plan(res, tail)
}

// unprobed plays a file that nothing is known about.
func (f *MediaSourceFactory) unprobed() MediaSource {
	return &DirectMediaSource{sourceBase: sourceBase{info: newMediaInfo(f.path)}, FrontierFor: f.FrontierFor}
}

// unplayable says why ffprobe's answer is not that of a film or a song, "" if it is. ffprobe finds
// something in nearly every file: a picture is a video of one frame, a text a recording of a terminal.
func unplayable(res *probe.Result) string {
	switch {
	case res.Format.DurationFloat() == 0:
		return "it has no duration"
	case res.Format.BitRateInt() == 0:
		return "it has no bitrate"
	case res.Format.FormatName == "image2":
		return "it is a picture"
	case res.Format.FormatName == "tty":
		return "it is a text"
	}
	for _, s := range res.Streams {
		if s.CodecType == "video" && !s.IsAttachedPicture() && s.CodecName == "ansi" {
			return "it is a text"
		}
	}
	return ""
}

// plan decides from what ffprobe found; tail holds the packets of the last second of an MP4.
func (f *MediaSourceFactory) plan(res *probe.Result, tail *probe.Packets) (MediaSource, []QualityPreset, int, error) {
	if why := unplayable(res); why != "" {
		note("%s cannot be played: %s", f.path, why)
		return nil, nil, -1, errors.New(ErrorIncompatible)
	}
	info := newMediaInfo(f.path)
	info.PrettyProbeData = describe(res)
	log.Debugf(decideNS, "%s\n%s", f.path, info.PrettyProbeData)
	info.Source.FormatName, info.Source.Bitrate = res.Format.FormatName, int(res.Format.BitRateInt())
	info.Duration, info.Size = res.Format.DurationFloat(), res.Format.SizeInt()
	info.Title = FormatTitle(res.Format.Tags)

	// What each stream needs. A stream the device cannot take at all has to be left out, which is a
	// remux as well.
	presets, selected := []QualityPreset{}, -1
	var tracks []TrackParams
	remux, sound := false, false
	for i := range res.Streams {
		s := &res.Streams[i]
		var track *TrackParams
		wanted := true
		switch {
		case s.CodecType == "video" && s.IsAttachedPicture():
			info.PictureTracks = append(info.PictureTracks, PictureTrack{Identifier: trackID(info, "p", len(info.PictureTracks)), Track: s.Index})
			wanted = false
		case s.CodecType == "video" && len(info.VideoTracks) == 0:
			if track, presets, selected, _ = f.processVideoStream(s, res.Format.BitRateInt()); track != nil {
				info.addVideo(s, track)
			} else {
				presets = []QualityPreset{}
			}
		case s.CodecType == "audio":
			if !sound {
				sound = true
				info.missingAudio = s.MissingAudio()
			}
			if track, _ = f.processAudioStream(s); track != nil {
				info.addAudio(s, track)
			}
		case s.CodecType == "subtitle":
			track = f.subtitle(s)
			info.addSubtitle(s, track)
		default: // a second picture, fonts, data
			wanted = false
		}
		if track != nil {
			tracks = append(tracks, *track)
		} else if wanted {
			remux = true
		}
	}
	switch {
	case len(info.VideoTracks) > 0:
		info.MediaType = MediaTypeVideo
	case len(info.AudioTracks) > 0:
		info.MediaType = MediaTypeAudio
	case len(info.PictureTracks) > 0:
		info.MediaType = MediaTypeImage
	}

	// A device plays the first audio track of a file and none of its subtitles, so a choice of
	// either takes the server to make it.
	always := f.hls == PolicyAlways
	info.IsRemuxing = remux || always || len(info.AudioTracks) > 1 || len(info.SubtitleTracks) > 0 ||
		!formatSupported(f.profile.Format.Formats, res.Format.FormatName) ||
		tail != nil && f.analyzeInterlacement(tail.Packets, f.profile.Format.MaxTrackInterlacementSpread)

	d := Decision{
		MediaType: info.MediaType, TranscodeVideo: info.IsTranscodingVideo, TranscodeAudio: info.IsTranscodingAudio,
		Remux: info.IsRemuxing, HLSForced: always, HLSRequiredTypes: info.requiredHLS(), MissingAudio: info.missingAudio,
	}
	if !d.TranscodeVideo && !d.TranscodeAudio && !d.Remux {
		d.Direct = true
		return &DirectMediaSource{sourceBase: sourceBase{info: info}, FrontierFor: f.FrontierFor, decision: d}, presets, selected, nil
	}
	able := slices.ContainsFunc(d.HLSRequiredTypes, func(t string) bool { return slices.Contains(f.profile.Protocols.Transcode, t) })
	d.HLS = always || able && f.hls != PolicyNever
	config := &TranscodeConfig{} // without HLS in it, Start says that the device cannot be served
	if d.HLS {
		config.HLS = f.hlsConfig(tracks, res.Format.BitRateInt())
	}
	log.Debugf(decideNS, "%s: %+v", f.path, d)
	src := NewTranscodeMediaSource(info, config)
	src.decision = d
	return src, presets, selected, nil
}

// requiredHLS is the kind of HLS the work comes to, in the words of a device profile.
func (m *MediaInfo) requiredHLS() []string {
	switch {
	case m.IsTranscodingVideo && m.IsTranscodingAudio:
		return []string{"hls-av"}
	case m.IsTranscodingVideo:
		return []string{"hls-vo"}
	case m.IsTranscodingAudio:
		return []string{"hls-ao"}
	case m.IsRemuxing:
		return []string{"hls-fo"}
	}
	return nil
}

func trackID(m *MediaInfo, kind string, n int) string { return fmt.Sprintf("%s:%s:%d", m.ID, kind, n) }

func (m *MediaInfo) addVideo(s *probe.Stream, t *TrackParams) {
	id := trackID(m, "v", len(m.VideoTracks))
	m.VideoTracks = append(m.VideoTracks, VideoTrack{Identifier: id, Track: s.Index})
	m.Source.VideoTracks = append(m.Source.VideoTracks, SourceVideoTrack{
		Identifier: id, Codec: s.CodecName, FourCC: s.CodecTagString, PixelFormat: s.PixFmt, Profile: s.Profile, Level: s.Level, ReFrames: s.Refs,
	})
	m.SourceFPS, m.TargetFPS = t.SourceFPS, t.TargetFPS
	m.SourceWidth, m.SourceHeight = t.SourceWidth, t.SourceHeight
	m.TargetWidth, m.TargetHeight = t.TargetWidth, t.TargetHeight
	m.IsTranscodingVideo = t.Transcode
	if t.TargetHeight > 0 {
		shape := probe.AspectRatio(s.DisplayAspectRatio)
		if shape == 0 {
			shape = float64(t.TargetWidth) / float64(t.TargetHeight)
		}
		// The receiver lays its page out for this size, whatever the TV has.
		m.ScaleStretch.ScaleX, m.ScaleStretch.ScaleY = ScaleStretch(int(shape*float64(t.TargetHeight)), t.TargetHeight, 1280, 720)
	}
}

func (m *MediaInfo) addAudio(s *probe.Stream, t *TrackParams) {
	id, lang := trackID(m, "a", len(m.AudioTracks)), streamLanguage(s)
	m.AudioTracks = append(m.AudioTracks, AudioTrack{Identifier: id, Track: s.Index, Language: lang, Transcoded: t.Transcode, Supported: true})
	m.Source.AudioTracks = append(m.Source.AudioTracks, SourceAudioTrack{Identifier: id, Language: lang, Codec: s.CodecName})
	m.IsTranscodingAudio = m.IsTranscodingAudio || t.Transcode
}

// addSubtitle lists a subtitle track, also one that cannot be shown: t is nil for it.
func (m *MediaInfo) addSubtitle(s *probe.Stream, t *TrackParams) {
	track := SubtitleTrack{Identifier: trackID(m, "s", len(m.SubtitleTracks)), Track: s.Index, Language: streamLanguage(s), Supported: t != nil}
	if t != nil {
		track.Format = t.Format
	}
	m.SubtitleTracks = append(m.SubtitleTracks, track)
}

// analyzeInterlacement reports whether an MP4 keeps its picture and its sound far apart. A device
// then jumps back and forth in the file, a request each time, and stops to load. packets are those
// of the last second; the first step is not counted, as it is where ffprobe began to read.
func (f *MediaSourceFactory) analyzeInterlacement(packets []probe.Packet, maxSpread int) bool {
	for i := 2; i < len(packets); i++ {
		a, b := packets[i-1], packets[i]
		if a.StreamIndex != b.StreamIndex && max(a.Pos-b.Pos, b.Pos-a.Pos) > int64(maxSpread) {
			note("Will remux because the MP4 is not optimized for HTTP streaming: %d kB between its tracks, %d kB is the most", max(a.Pos-b.Pos, b.Pos-a.Pos)>>10, maxSpread>>10)
			return true
		}
	}
	return false
}

// streamLanguage is the language a file gives a stream: "language" holds the code, "LANGUAGE" of
// some programs a name with the code in brackets, "French [Fre]".
func streamLanguage(s *probe.Stream) string {
	if lang, ok := s.Tags["language"]; ok {
		return lang
	}
	_, rest, _ := strings.Cut(s.Tags["LANGUAGE"], "[")
	if code, _, ok := strings.Cut(rest, "]"); ok && (len(code) == 2 || len(code) == 3) {
		return strings.ToLower(code)
	}
	return ""
}

// describe sums up a file for the log and the media details of the admin page.
func describe(res *probe.Result) string {
	f := &res.Format
	var b strings.Builder
	fmt.Fprintf(&b, "%s, %.0f s, %d kbit/s, %d MB", f.FormatName, f.DurationFloat(), f.BitRateInt()/1000, f.SizeInt()/1e6)
	for i := range res.Streams {
		s := &res.Streams[i]
		fmt.Fprintf(&b, "\n%d %s: %s", s.Index, s.CodecType, s.CodecName)
		switch s.CodecType {
		case "video":
			fmt.Fprintf(&b, " %s level %d, %dx%d %s, %.3g fps, %d reference frames, tag %s", s.Profile, s.Level, s.Width, s.Height, s.PixFmt, s.FrameRate(), s.Refs, s.CodecTagString)
		case "audio":
			fmt.Fprintf(&b, " %s, %d channels, %s Hz", s.Profile, s.Channels, s.SampleRate)
		}
		if lang := streamLanguage(s); lang != "" {
			b.WriteString(", " + lang)
		}
	}
	return b.String()
}

const decideNS = "upcast:decide"

// The reasons for a transcode go to the log, and the latest are kept for the tests to ask for.
var reasons struct {
	sync.Mutex
	list []string
}

const reasonsKept = 200

func note(format string, args ...any) {
	why := fmt.Sprintf(format, args...)
	log.Debugf(decideNS, "%s", why)
	reasons.Lock()
	defer reasons.Unlock()
	reasons.list = append(reasons.list, why)
	if n := len(reasons.list); n > reasonsKept {
		reasons.list = slices.Clone(reasons.list[n-reasonsKept:])
	}
}

// FlushTranscodeReasons returns the reasons noted since the last call, a line each.
func FlushTranscodeReasons() string {
	reasons.Lock()
	defer reasons.Unlock()
	all := strings.Join(reasons.list, "\n")
	reasons.list = nil
	return all
}

func newMediaInfo(path string) *MediaInfo {
	id := make([]byte, 16)
	rand.Read(id) // never fails
	return &MediaInfo{
		ID: hex.EncodeToString(id), Path: path, Filename: filepath.Base(path),
		SourceWidth: -1, SourceHeight: -1, TargetWidth: -1, TargetHeight: -1,
		ScaleStretch: Scale{ScaleX: 1, ScaleY: 1}, Source: SourceInfo{Bitrate: -1},
		VideoTracks: []VideoTrack{}, AudioTracks: []AudioTrack{}, SubtitleTracks: []SubtitleTrack{}, PictureTracks: []PictureTrack{},
	}
}
