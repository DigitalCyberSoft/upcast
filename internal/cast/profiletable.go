package cast

// profiletable.go maps a cast device's model string to the media profile
// the transcode decision engine should use (refs #47). Before this table,
// every target was answered with DefaultReceiverMediaProfile - an
// H.264/VP8/VP9-only profile - so the engine believed even a Google TV
// Streamer (which decodes HEVC natively) was HEVC-incapable and transcoded
// files it plays directly.
//
// The model string is the mDNS "md" field (Device.DeviceType) or the
// eureka_info model_name; both report values like "Google TV Streamer",
// "Chromecast with Google TV (4K)" or "Chromecast Ultra".
//
// Regression guard: unknown models get the conservative default (never worse
// than the pre-table behavior - a wrong table entry could newly force a
// transcode of a file that plays fine today). AV1 stays out of the direct
// set until a known-good build revision confirms it (edge cases in the
// plan).

import "strings"

// googleTVProfile is the default profile plus the HEVC and AC3 entries modern
// TV-class devices decode. E-AC3 (Dolby Digital Plus) is deliberately NOT
// advertised: the cast path plays through the receiver's HLS/MSE pipeline,
// which does not reliably decode E-AC3 even on TV-class devices - the receiver
// rejects the stream up front and never fetches the media, leaving the TV stuck
// on the loading screen at 0:00 (refs #47 #3). Dropping E-AC3 here makes the
// media-source factory transcode E-AC3 audio to AAC (which every receiver
// plays); AC-3 stays advertised so genuine AC-3 5.1 passthrough is preserved.
func googleTVProfile() MediaProfile {
	p := DefaultReceiverMediaProfile()
	p.Video.Codecs = append(p.Video.Codecs, HevcCodec)
	p.Audio.Codecs = append(p.Audio.Codecs, AC3Codec)
	return p
}

// audioOnlyProfile is for speakers/audio devices: no video decode at all
// (the engine then ignores video streams and transcodes audio-only).
func audioOnlyProfile() MediaProfile {
	p := DefaultReceiverMediaProfile()
	p.Video.Supported = false
	p.Video.Codecs = nil
	return p
}

// hevcModels match TV-class devices with HEVC decode (Google TV Streamer,
// Chromecast with Google TV, Chromecast Ultra, Nest Hub/Hub Max, and the
// 3rd-gen+ Chromecast lineup that also decodes HEVC). Keys are substrings of
// the lowercase model string.
var hevcModels = []string{
	"google tv streamer",
	"chromecast with google tv",
	"chromecast ultra",
	"nest hub",
	"google nest hub",
	"chromecast hd",
	"chromecast 4k",
}

// audioOnlyModels are speakers without any video output.
var audioOnlyModels = []string{
	"chromecast audio",
	"google home",
	"google nest audio",
	"nest audio",
	"nest mini",
	"google nest mini",
	"google home mini",
}

// ProfileForModel returns the media profile for a device model string.
// matched is false when the model is unknown (or a plain Chromecast) and the
// caller should keep using DefaultReceiverMediaProfile - conservative by
// design, never worse than the pre-table behavior.
func ProfileForModel(md string) (profile MediaProfile, matched bool) {
	lower := strings.ToLower(strings.TrimSpace(md))
	if lower == "" {
		return MediaProfile{}, false
	}
	for _, key := range audioOnlyModels {
		if strings.Contains(lower, key) {
			return audioOnlyProfile(), true
		}
	}
	for _, key := range hevcModels {
		if strings.Contains(lower, key) {
			return googleTVProfile(), true
		}
	}
	return MediaProfile{}, false
}
