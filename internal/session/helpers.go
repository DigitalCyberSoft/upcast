package session

// helpers.go: arg coercion, wire payload builders, and the remote
// settings fetcher used by getRemoteSettings / getMessageFromServer.

import (
	"errors"

	"github.com/DigitalCyberSoft/upcast/internal/cast"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
)

var (
	errNoAddress = errors.New("no-address-found")
)

// receiverMediaProfile picks the cast media profile for the connected device:
// the AC3-capable profile only when the AUDIO_SURROUND_POLICY is "ac3" AND a
// cast session is live with a video-capable device. Audio-only speakers, devices without a session, and any other
// policy keep the default receiver profile, which does not advertise ac3 - so
// the factory never passes AC3 to a sink that cannot decode it (silence);
// the loader clamps the ac3 policy to disabled for such profiles (see
// media.Loader.runFactory), keeping the safe stereo downmix.
func receiverMediaProfile(dev cast.Device, surroundPolicy string) cast.MediaProfile {
	if surroundPolicy == source.FivePointOneAC3Passthrough && dev.Addr != "" && dev.HasVideoOutput() {
		return cast.SurroundReceiverMediaProfile()
	}
	return cast.DefaultReceiverMediaProfile()
}

// castProfile converts the receiver media profile into the source package's Profile shape used by
// the MediaSourceFactory. The selection is capability-aware: the AC3-capable
// profile is used when the surround policy is "ac3" and the connected device
// is video-capable (see receiverMediaProfile).
func castProfile(dev cast.Device, surroundPolicy string) source.Profile {
	return castProfileFrom(receiverMediaProfile(dev, surroundPolicy))
}

// castProfileFrom converts a cast.MediaProfile (castGetMediaProfile answer - for the ACTIVE device since refs #47) into
// the source package's Profile shape used by the MediaSourceFactory.
func castProfileFrom(cp cast.MediaProfile) source.Profile {
	p := source.Profile{
		Protocols: source.Protocols{Direct: cp.Protocols.Direct, Transcode: cp.Protocols.Transcode},
		Video: source.VideoProfile{
			Supported:          cp.Video.Supported,
			HlsTranscodeAlways: cp.Video.HLSAlwaysTranscode,
			MaxFps:             cp.Video.MaxFPS,
		},
		Audio: source.AudioProfile{
			Supported:   cp.Audio.Supported,
			SampleRates: cp.Audio.SampleRates,
		},
		Subtitle: source.SubtitleProfile{
			Supported: cp.Subtitle.Supported,
		},
		Format: source.FormatProfile{
			Formats:                     cp.Format.Formats,
			MaxBitrate:                  cp.Format.MaxBitrate,
			MaxTrackInterlacementSpread: cp.Format.MaxInterlacementSpread,
		},
	}
	for _, c := range cp.Video.Codecs {
		p.Video.Codecs = append(p.Video.Codecs, source.VideoCodec{
			Name:         c.Name[0],
			MinLevel:     c.MinLevel,
			MaxLevel:     c.MaxLevel,
			MaxDpbMbs:    c.MaxDPBMBS,
			Profiles:     c.Profiles,
			FourCC:       fourCCToInt64(c.FourCC),
			PixelFormats: c.PixelFormats,
		})
	}
	for _, c := range cp.Audio.Codecs {
		p.Audio.Codecs = append(p.Audio.Codecs, source.AudioCodec{Name: c.Name[0], Surround: c.Surround, SurroundOnly: c.SurroundOnly})
	}
	for _, c := range cp.Subtitle.Codecs {
		p.Subtitle.Codecs = append(p.Subtitle.Codecs, source.Codec{Name: c.Name[0]})
	}
	return p
}

func fourCCToInt64(fourCC []int) []int64 {
	if fourCC == nil {
		return nil
	}
	out := make([]int64, 0, len(fourCC))
	for _, f := range fourCC {
		out = append(out, int64(f))
	}
	return out
}

// qualityPresetsPayload renders the loaderQualityPresets event payload.
func qualityPresetsPayload(presets []source.QualityPreset) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(presets))
	for _, p := range presets {
		out = append(out, map[string]interface{}{
			"identifier":      p.Identifier,
			"localizableName": p.LocalizableName,
			"videoMaxWidth":   p.VideoMaxWidth,
			"videoMaxHeight":  p.VideoMaxHeight,
			"videoBitrate":    p.VideoBitrate,
			"audioBitrate":    p.AudioBitrate,
			"original":        p.Original,
			"recommended":     p.Recommended,
			"selected":        p.Selected,
		})
	}
	return out
}

// --- remote settings ----------------------------------------------
