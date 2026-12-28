package source

// What a device can play, and what the settings say about it. Together with what is in a file, these
// decide how it is played (decide.go).

// Protocols lists the streaming protocols a cast device accepts.
type Protocols struct {
	// Direct are protocols usable for unmodified media ("http").
	Direct []string `json:"direct"`
	// Transcode are protocols usable for transcoded/remuxed media
	// ("http", "hls-av", "hls-vo", "hls-ao", "hls-fo").
	Transcode []string `json:"transcode"`
}

// VideoCodec describes a video codec a device can decode directly.
type VideoCodec struct {
	Name string `json:"name"`
	// Profiles are lower-cased profile names ("high", "main", ...).
	Profiles []string `json:"profiles"`
	// FourCC holds integer codec_tag values (e.g. 828601953 for "avc1").
	// nil = any.
	FourCC []int64 `json:"fourCC"`
	// MinLevel/MaxLevel bound the supported H.264 level (41 = 4.1).
	// 0 = unbounded on that side.
	MinLevel int `json:"minLevel"`
	MaxLevel int `json:"maxLevel"`
	// MaxDpbMbs bounds reference-frame count (e.g. 32768 for level 4.1).
	MaxDpbMbs int `json:"maxDpbMbs"`
	// PixelFormats are accepted pixel formats ("yuv420p"). nil = no check.
	PixelFormats []string `json:"pixelFormats"`
}

// VideoProfile is the device's video capability block.
type VideoProfile struct {
	Supported bool         `json:"supported"`
	Codecs    []VideoCodec `json:"codecs"`
	MinFps    int          `json:"minFps"`
	MaxFps    int          `json:"maxFps"`
	// HlsTranscodeAlways forces transcoding of the video stream whenever
	// HLS is in use, even if the device could decode it directly.
	HlsTranscodeAlways bool `json:"hlsTranscodeAlways"`
}

// AudioCodec describes an audio codec a device can decode directly.
type AudioCodec struct {
	Name string `json:"name"`
	// SurroundOnly codecs (ac3, dts, ...) transcode when the surround
	// passthrough policy is disabled.
	SurroundOnly bool `json:"surroundOnly"`
	// Surround marks codecs that can carry a surround passthrough.
	Surround bool `json:"surround"`
}

// AudioProfile is the device's audio capability block.
type AudioProfile struct {
	Supported bool         `json:"supported"`
	Codecs    []AudioCodec `json:"codecs"`
	// SampleRates the device accepts; a stream outside the list
	// transcodes. nil = no rate check.
	SampleRates []int `json:"sampleRates"`
}

// Codec is a generic codec capability (used for subtitles).
type Codec struct {
	Name string `json:"name"`
}

// SubtitleProfile is the device's subtitle capability block.
type SubtitleProfile struct {
	Supported bool    `json:"supported"`
	Codecs    []Codec `json:"codecs"`
}

// FormatProfile describes container formats the device can demux directly.
type FormatProfile struct {
	// Formats holds format_names that need no remux ("mp4",
	// "mov,mp4,m4a,3gp,3g2,mj2", ...). Anything else forces a remux.
	Formats []string `json:"formats"`
	// MaxBitrate is the most the device takes. Nothing goes by it yet.
	MaxBitrate int `json:"maxBitrate"`
	// MaxTrackInterlacementSpread (bytes) is the track-drift threshold
	// used by the interlacement probe on MP4 files.
	MaxTrackInterlacementSpread int `json:"maxTrackInterlacementSpread"`
}

// Profile is all a device says about what it can play.
type Profile struct {
	Protocols Protocols       `json:"protocols"`
	Video     VideoProfile    `json:"video"`
	Audio     AudioProfile    `json:"audio"`
	Subtitle  SubtitleProfile `json:"subtitle"`
	Format    FormatProfile   `json:"format"`
}

// When something is done: always, only when the file is encoded anyway, or never.
const (
	PolicyAlways         = "always"
	PolicyAvoidTranscode = "sometimes"
	PolicyNever          = "never"
)

// What happens to surround sound (the setting AUDIO_SURROUND_POLICY): it is made stereo, or stays in
// one of these codecs.
const (
	FivePointOneDisabledPassthrough = "disabled"
	FivePointOneAC3Passthrough      = "ac3"
	FivePointOneAACPassthrough      = "aac"
)

// X264PresetVeryfast is the speed x264 encodes at unless VIDEO_ENCODING_SPEED says otherwise.
const X264PresetVeryfast = "veryfast"

// DefaultHLSKeyframeInterval is how many seconds an encoded picture has between its keyframes.
const DefaultHLSKeyframeInterval = 2

// Policies is what the settings and the viewer have to say.
type Policies struct {
	// TranscodePolicy gates probing altogether ("never" skips ffprobe and
	// falls straight back to the direct source).
	TranscodePolicy string
	// ResolutionCap and its policy (always/sometimes/never).
	ResolutionCap       int
	ResolutionCapPolicy string
	// BitrateCap and its policy.
	BitrateCap       int
	BitrateCapPolicy string
	// X264Preset is the VIDEO_ENCODING_SPEED setting ("veryfast").
	X264Preset string
	// FivePointOne is the AUDIO_SURROUND_POLICY setting. Defaults to "ac3"
	// so an AC3 5.1 source passes through automatically when the connected
	// device advertises ac3 (see cast.SurroundReceiverMediaProfile); the
	// profile without ac3 still falls back to a transcode, and "disabled"
	// remains the safe stereo downmix for audio-only sinks.
	FivePointOne string
	// QualityPresetPolicy ("always" when the UI supplied a quality
	// preset, "sometimes" otherwise).
	QualityPresetPolicy string
	// QualityPreset is the requested preset identifier ("" = none).
	QualityPreset string
}

// DefaultPolicies are those of a server nobody has changed the settings of.
func DefaultPolicies() Policies {
	return Policies{
		TranscodePolicy:     PolicyAvoidTranscode,
		ResolutionCap:       720,
		ResolutionCapPolicy: PolicyAvoidTranscode,
		BitrateCap:          6 << 20,
		BitrateCapPolicy:    PolicyNever,
		X264Preset:          X264PresetVeryfast,
		FivePointOne:        FivePointOneAC3Passthrough,
		QualityPresetPolicy: PolicyNever,
	}
}
