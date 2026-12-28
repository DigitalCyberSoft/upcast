package cast

import (
	"testing"
)

// hasCodec reports whether the video codec list contains name.
func hasVideoCodec(p MediaProfile, name string) bool {
	for _, c := range p.Video.Codecs {
		for _, n := range c.Name {
			if n == name {
				return true
			}
		}
	}
	return false
}

func hasAudioCodec(p MediaProfile, name string) bool {
	for _, c := range p.Audio.Codecs {
		for _, n := range c.Name {
			if n == name {
				return true
			}
		}
	}
	return false
}

// TestProfileForModelTVClass: Google TV / Ultra / Nest Hub models gain HEVC
// + AC3 on top of the default profile (the regression-guarded win: a HEVC file
// that today transcodes for these devices must become direct). E-AC3 is NOT
// advertised - the cast HLS/MSE path can't reliably decode it, so it must
// transcode to AAC instead of stream-copying (refs #47 #3).
func TestProfileForModelTVClass(t *testing.T) {
	for _, md := range []string{
		"Google TV Streamer",
		"Google TV Streamer (4K)",
		"Chromecast with Google TV (4K)",
		"Chromecast with Google TV (HD)",
		"Chromecast Ultra",
		"Nest Hub",
		"Nest Hub Max",
	} {
		p, matched := ProfileForModel(md)
		if !matched {
			t.Errorf("ProfileForModel(%q): not matched", md)
			continue
		}
		if !hasVideoCodec(p, "hevc") {
			t.Errorf("ProfileForModel(%q): missing hevc", md)
		}
		if !hasVideoCodec(p, "h264") {
			t.Errorf("ProfileForModel(%q): dropped h264", md)
		}
		if !hasAudioCodec(p, "ac3") {
			t.Errorf("ProfileForModel(%q): missing ac3", md)
		}
		if hasAudioCodec(p, "eac3") {
			t.Errorf("ProfileForModel(%q): must NOT advertise eac3 (cast HLS/MSE can't decode it; it must transcode to AAC)", md)
		}
		if !hasAudioCodec(p, "aac") {
			t.Errorf("ProfileForModel(%q): dropped aac", md)
		}
		// AV1 stays conservative (out of the direct set until a
		// known-good build revision confirms it).
		if hasVideoCodec(p, "av1") {
			t.Errorf("ProfileForModel(%q): av1 must stay out of the direct set", md)
		}
	}
}

// TestProfileForModelFallbacks: unknown models and plain Chromecasts keep the
// conservative default (matched=false → caller uses DefaultReceiverMediaProfile).
func TestProfileForModelFallbacks(t *testing.T) {
	for _, md := range []string{
		"Chromecast",
		"Chromecast (2nd gen)",
		"Chromecast (3rd gen)",
		"Unknown TV brand model",
		"",
	} {
		if _, matched := ProfileForModel(md); matched {
			t.Errorf("ProfileForModel(%q): must not match", md)
		}
	}
}

// TestProfileForModelAudioOnly: speakers map to a video-less profile so the
// engine never tries to transcode video for a device with no display.
func TestProfileForModelAudioOnly(t *testing.T) {
	for _, md := range []string{
		"Chromecast Audio",
		"Google Home",
		"Nest Mini",
	} {
		p, matched := ProfileForModel(md)
		if !matched {
			t.Errorf("ProfileForModel(%q): not matched", md)
			continue
		}
		if p.Video.Supported {
			t.Errorf("ProfileForModel(%q): video must be unsupported", md)
		}
		if !p.Audio.Supported || !hasAudioCodec(p, "aac") {
			t.Errorf("ProfileForModel(%q): audio must stay supported", md)
		}
	}
}

// TestProfileForModelCaseInsensitive: models arrive mixed-case from mDNS.
func TestProfileForModelCaseInsensitive(t *testing.T) {
	p, matched := ProfileForModel("google tv streamer")
	if !matched || !hasVideoCodec(p, "hevc") {
		t.Errorf("lowercase model must match: matched=%v hevc=%v", matched, hasVideoCodec(p, "hevc"))
	}
}

// TestGoogleTVProfileKeepsDirectBase: the TV-class profile must keep every
// capability of the default receiver (the direct-play regression guard).
func TestGoogleTVProfileKeepsDirectBase(t *testing.T) {
	p, _ := ProfileForModel("Google TV Streamer")
	def := DefaultReceiverMediaProfile()
	if !hasVideoCodec(p, "vp8") || !hasVideoCodec(p, "vp9") {
		t.Errorf("TV profile dropped a default codec: %v", p.Video.Codecs)
	}
	if len(p.Video.Codecs) != len(def.Video.Codecs)+1 {
		t.Errorf("TV profile codecs = %d, want default+hevc (%d)", len(p.Video.Codecs), len(def.Video.Codecs)+1)
	}
	if p.Protocols.Direct[0] != "http" {
		t.Errorf("protocols.direct changed: %v", p.Protocols.Direct)
	}
}
