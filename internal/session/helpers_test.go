package session

// helpers_test.go - capability-aware media profile selection (issue #3): the
// AC3-capable profile must be selected only when the surround policy is "ac3"
// AND a video-capable device is connected (audio-only speakers and sessions
// without a device never advertise ac3), and the conversion into the
// source.Profile must carry the ac3 codec so the factory stream-copies an AC3
// 5.1 track instead of transcoding it.

import (
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/cast"
	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
)

func testDevice(ca string) cast.Device {
	return cast.Device{Addr: "10.0.0.9", Info: map[string]string{"ca": ca}}
}

func hasAC3Codec(p cast.MediaProfile) bool {
	for _, c := range p.Audio.Codecs {
		if len(c.Name) == 1 && c.Name[0] == "ac3" {
			return true
		}
	}
	return false
}

// TestReceiverMediaProfileSelection: ac3 is advertised only when the policy
// is "ac3" and the connected device is video-capable.
func TestReceiverMediaProfileSelection(t *testing.T) {
	cases := []struct {
		name    string
		dev     cast.Device
		policy  string
		wantAC3 bool
	}{
		{"video chromecast + ac3 policy", testDevice("5"), source.FivePointOneAC3Passthrough, true},
		{"video chromecast + disabled", testDevice("5"), source.FivePointOneDisabledPassthrough, false},
		{"video chromecast + aac policy", testDevice("5"), source.FivePointOneAACPassthrough, false},
		{"audio-only speaker + ac3 policy", testDevice("2"), source.FivePointOneAC3Passthrough, false},
		{"no device + ac3 policy", cast.Device{}, source.FivePointOneAC3Passthrough, false},
	}
	for _, c := range cases {
		got := receiverMediaProfile(c.dev, c.policy)
		if hasAC3Codec(got) != c.wantAC3 {
			t.Errorf("%s: profile advertises ac3 = %v, want %v (codecs: %+v)",
				c.name, hasAC3Codec(got), c.wantAC3, got.Audio.Codecs)
		}
	}
}

// TestCastProfileCarriesAC3: the converted source.Profile keeps the ac3 codec
// with Surround+SurroundOnly, so the factory's audioCodecIndex finds it and
// processAudioCodec returns "no transcode" for an AC3 5.1 stream.
func TestCastProfileCarriesAC3(t *testing.T) {
	p := castProfile(testDevice("5"), source.FivePointOneAC3Passthrough)
	var ac3 *source.AudioCodec
	for i := range p.Audio.Codecs {
		if p.Audio.Codecs[i].Name == "ac3" {
			ac3 = &p.Audio.Codecs[i]
		}
	}
	if ac3 == nil {
		t.Fatalf("converted profile lost ac3: %+v", p.Audio.Codecs)
	}
	if !ac3.Surround || !ac3.SurroundOnly {
		t.Errorf("ac3 codec = %+v, want surround + surroundOnly", ac3)
	}
	// The default-profile conversion never carries ac3.
	d := castProfile(testDevice("2"), source.FivePointOneAC3Passthrough)
	for _, c := range d.Audio.Codecs {
		if c.Name == "ac3" {
			t.Fatalf("audio-only device profile must not carry ac3: %+v", d.Audio.Codecs)
		}
	}
}

// TestCastProfileAC3PassthroughDecision is the integration seam of issue #3
// on the server side: the MKV fixture (h264 + aac + ac3 5.1 + srt) remuxes to
// HLS, and with the capability-aware profile + ac3 policy the ac3 stream's
// HLS track is a stream copy (Transcode=false, Codec "copy") while the aac
// track still transcodes. (The equivalent client-side load test lives in the
// appsim/keystone suites; appsim itself is a pure HTTP client and cannot stub
// the server's GetMediaProfile.)
func TestCastProfileAC3PassthroughDecision(t *testing.T) {
	fx := mediatest.Ensure(t)
	policies := source.DefaultPolicies()
	policies.FivePointOne = source.FivePointOneAC3Passthrough
	f := source.NewMediaSourceFactory(fx.MKV, castProfile(testDevice("5"), source.FivePointOneAC3Passthrough), policies)
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}
	hls, ok := src.(*source.TranscodeMediaSource)
	if !ok {
		t.Fatalf("source = %T, want HLS (remux decision)", src)
	}
	cfg := hls.HLSConfig()
	if cfg == nil || len(cfg.Groups) != 1 {
		t.Fatalf("hls config = %+v", cfg)
	}
	var ac3Track, aacTrack *source.HLSTrack
	for i := range cfg.Groups[0].Streams {
		tr := cfg.Groups[0].Streams[i]
		switch {
		case tr.Type == "audio" && tr.Stream == 2:
			ac3Track = &tr
		case tr.Type == "audio" && tr.Stream == 1:
			aacTrack = &tr
		}
	}
	if ac3Track == nil {
		t.Fatalf("no ac3 HLS track: %+v", cfg.Groups[0].Streams)
	}
	if ac3Track.Transcode || ac3Track.Codec != "copy" {
		t.Errorf("ac3 track = %+v, want stream copy", ac3Track)
	}
	if ac3Track.Channels != 6 {
		t.Errorf("ac3 track channels = %d, want 6", ac3Track.Channels)
	}
	if aacTrack == nil || !aacTrack.Transcode || aacTrack.Codec != "aac" {
		t.Errorf("aac track = %+v, want aac transcode", aacTrack)
	}
}
