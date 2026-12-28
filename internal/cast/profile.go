package cast

import "encoding/json"

// MediaProfile describes what a cast receiver can play. The UI's
// castGetMediaProfile RPC must be answered with the profile of the active
// receiver; DefaultReceiverMediaProfile is the profile of the default media
// receiver (CC1AD845).
type MediaProfile struct {
	Protocols ProfileProtocols `json:"protocols"`
	Video     ProfileVideo     `json:"video"`
	Audio     ProfileAudio     `json:"audio"`
	Subtitle  ProfileSubtitle  `json:"subtitle"`
	Format    ProfileFormat    `json:"format"`
}

// ProfileProtocols lists the content protocols the receiver accepts.
type ProfileProtocols struct {
	Direct    []string `json:"direct"`    // e.g. ["http"]
	Transcode []string `json:"transcode"` // e.g. ["hls-av", "hls-vo"]
}

// ProfileVideo describes the video capabilities of a receiver.
type ProfileVideo struct {
	Supported          bool         `json:"supported"`
	SupportsMultiTrack bool         `json:"supportsMultiTrack"`
	SupportsScale      bool         `json:"supportsScale"`
	HLSAlwaysTranscode bool         `json:"hlsTranscodeAlways"`
	Codecs             []VideoCodec `json:"codecs"`
	MaxFPS             int          `json:"maxFps,omitempty"`
}

// VideoCodec describes one supported video codec.
type VideoCodec struct {
	Name         CodecName `json:"name"`
	MinLevel     int       `json:"minLevel,omitempty"`
	MaxLevel     int       `json:"maxLevel,omitempty"`
	MaxDPBMBS    int       `json:"maxDpbMbs,omitempty"`
	Profiles     []string  `json:"profiles,omitempty"`
	FourCC       []int     `json:"fourCC,omitempty"`
	PixelFormats []string  `json:"pixelFormats,omitempty"`
}

// ProfileAudio describes the audio capabilities of a receiver.
type ProfileAudio struct {
	Supported          bool         `json:"supported"`
	SupportsMultiTrack bool         `json:"supportsMultiTrack"`
	Codecs             []AudioCodec `json:"codecs"`
	MaxChannels        int          `json:"maxChannels"`
	SampleRates        []int        `json:"sampleRates"`
}

// AudioCodec describes one supported audio codec.
type AudioCodec struct {
	Name         CodecName `json:"name"`
	Surround     bool      `json:"surround,omitempty"`
	SurroundOnly bool      `json:"surroundOnly,omitempty"`
}

// ProfileSubtitle describes the subtitle capabilities of a receiver.
type ProfileSubtitle struct {
	Supported          bool            `json:"supported"`
	SupportsMultiTrack bool            `json:"supportsMultiTrack"`
	Codecs             []SubtitleCodec `json:"codecs"`
}

// SubtitleCodec describes one supported subtitle codec.
type SubtitleCodec struct {
	Name CodecName `json:"name"`
}

// ProfileFormat describes the container/bitrate limits of a receiver.
type ProfileFormat struct {
	Formats                []string `json:"formats"`
	MaxBitrate             int      `json:"maxBitrate"`
	MaxInterlacementSpread int      `json:"maxTrackInterlacementSpread"`
}

// CodecName is written as a client reads it: a single codec as a
// bare string, several codecs as an array ("vp8" vs ["h264","x264"]).
type CodecName []string

// MarshalJSON renders a single-element CodecName as a string.
func (n CodecName) MarshalJSON() ([]byte, error) {
	if len(n) == 1 {
		return json.Marshal(n[0])
	}
	return json.Marshal([]string(n))
}

// Codec entries shared by the device profile table (profiletable.go): the
// codecs the default receiver does NOT declare but Google TV / Chromecast
// Ultra / Nest Hub-class devices do. Kept here so the table (and tests)
// reference one definition.
var (
	// HevcCodec is the HEVC/H.265 entry for modern devices. Level bounds are
	// left open (ffprobe reports HEVC levels in a different scale than
	// H.264), and 10-bit pixel formats are deliberately NOT listed: 10-bit
	// sources still transcode (conservative - never worse than the default
	// profile, which has no HEVC at all).
	HevcCodec = VideoCodec{
		Name:         CodecName{"hevc", "h265"},
		Profiles:     []string{"main", "main 10"},
		FourCC:       []int{0, 0x31637668, 0x31766568}, // tag-less (mkv), hvc1, hev1
		PixelFormats: []string{"yuv420p"},
	}
	// AC3Codec is the Dolby Digital entry (surround-capable for the AC3
	// passthrough policy).
	AC3Codec = AudioCodec{Name: CodecName{"ac3"}, Surround: true}
	// EAC3Codec is the Dolby Digital Plus entry.
	EAC3Codec = AudioCodec{Name: CodecName{"eac3"}, Surround: true}
)

// DefaultReceiverMediaProfile returns the media profile of the default media
// receiver (CC1AD845).
func DefaultReceiverMediaProfile() MediaProfile {
	return receiverMediaProfile(false)
}

// SurroundReceiverMediaProfile returns the AC3-capable receiver profile. The session selects it for video-capable devices
// when AUDIO_SURROUND_POLICY is "ac3": it advertises the ac3 audio codec with
// Surround+SurroundOnly, which makes the media-source factory stream-copy an
// AC3 5.1 track straight to the TV instead of downmixing or re-encoding it.
// HLS video is always transcoded for it, and it has no vp9 or opus.
func SurroundReceiverMediaProfile() MediaProfile {
	return receiverMediaProfile(true)
}

// receiverMediaProfile builds the default-receiver profile, or the one for
// surround sound (see SurroundReceiverMediaProfile).
func receiverMediaProfile(surround bool) MediaProfile {
	p := MediaProfile{
		Protocols: ProfileProtocols{
			Direct: []string{"http"},
			// The default media receiver can play HLS with a transcoded AUDIO
			// track, so advertise the audio-only (hls-ao) and font-only (hls-fo)
			// HLS protocols too - matching the browser profile
			// (server/clientcaps.go). Without these, a file needing only an audio transcode
			// (e.g. an h264 video with E-AC3 audio) failed to cast entirely with
			// "cannot-start-hls: device profile does not support HLS" (refs #47).
			Transcode: []string{"hls-av", "hls-vo", "hls-ao", "hls-fo"},
		},
		Video: ProfileVideo{
			Supported:          true,
			SupportsMultiTrack: false,
			SupportsScale:      false,
			HLSAlwaysTranscode: false,
			MaxFPS:             30,
			Codecs: []VideoCodec{
				{
					Name:         CodecName{"h264", "x264"},
					MinLevel:     1,
					MaxLevel:     50,
					MaxDPBMBS:    34816, // that of level 4.2, H.264 table A-1
					Profiles:     []string{"main", "high"},
					FourCC:       []int{0, 0x31637661}, // none (mkv), avc1
					PixelFormats: []string{"yuv420p", "yuvj420p"},
				},
				{Name: CodecName{"vp8"}},
				{Name: CodecName{"vp9"}},
			},
		},
		Audio: ProfileAudio{
			Supported:          true,
			SupportsMultiTrack: false,
			MaxChannels:        2,
			SampleRates:        []int{44100, 48000, 96000},
			Codecs: []AudioCodec{
				{Name: CodecName{"aac"}, Surround: true},
				{Name: CodecName{"mp3"}},
				{Name: CodecName{"vorbis"}},
				{Name: CodecName{"opus"}},
				{Name: CodecName{"flac"}},
			},
		},
		Subtitle: ProfileSubtitle{
			Supported:          true,
			SupportsMultiTrack: false,
			Codecs:             []SubtitleCodec{{Name: CodecName{"webvtt"}}},
		},
		Format: ProfileFormat{
			Formats: []string{
				"matroska,webm",
				"mov,mp4,m4a,3gp,3g2,mj2",
				"mp3",
				"ogg",
				"flac",
			},
			MaxBitrate:             5242880,
			MaxInterlacementSpread: 960 << 10,
		},
	}
	if !surround {
		return p
	}
	// SurroundOnly: the factory only copies AC3 while surround is enabled.
	p.Video.HLSAlwaysTranscode = true
	p.Video.Codecs = p.Video.Codecs[:2] // h264/x264 + vp8; drop vp9
	p.Audio.Codecs = []AudioCodec{
		{Name: CodecName{"aac"}, Surround: true},
		{Name: CodecName{"mp3"}},
		{Name: CodecName{"vorbis"}},
		{Name: CodecName{"ac3"}, Surround: true, SurroundOnly: true},
		{Name: CodecName{"flac"}},
	}
	return p
}
