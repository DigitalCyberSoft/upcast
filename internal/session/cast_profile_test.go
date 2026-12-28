package session

// cast_profile_test.go: the active-device media profile resolution (refs #47)
// - model table first, eureka_info fallback, conservative default last.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/cast"
)

func hasCodec(p *cast.MediaProfile, name string) bool {
	for _, c := range p.Video.Codecs {
		for _, n := range c.Name {
			if n == name {
				return true
			}
		}
	}
	return false
}

// TestCastProfileForDeviceModel: a TV-class mDNS model maps to the HEVC
// profile without any network access.
func TestCastProfileForDeviceModel(t *testing.T) {
	p := castProfileForDevice(cast.Device{DeviceType: "Google TV Streamer"})
	if !hasCodec(p, "hevc") {
		t.Errorf("Google TV Streamer profile missing hevc: %+v", p.Video.Codecs)
	}
	if !hasCodec(p, "h264") {
		t.Errorf("Google TV Streamer profile dropped h264")
	}
}

// TestCastProfileForDeviceEurekaFallback: an unknown mDNS model with a
// reachable eureka_info endpoint resolves through the eureka model.
func TestCastProfileForDeviceEurekaFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"model_name":"Chromecast Ultra","build_info":{"build_revision":"1.56"}}`))
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	p := castProfileForDevice(cast.Device{Addr: addr, DeviceType: "Some unknown model"})
	if !hasCodec(p, "hevc") {
		t.Errorf("eureka-resolved profile missing hevc: %+v", p.Video.Codecs)
	}
}

// TestCastProfileForDeviceDefault: unknown model + unreachable eureka → the
// conservative default receiver profile (never worse than pre-#47).
func TestCastProfileForDeviceDefault(t *testing.T) {
	p := castProfileForDevice(cast.Device{Addr: "192.0.2.1:9", DeviceType: "Unknown"})
	if hasCodec(p, "hevc") {
		t.Errorf("unknown device must get the conservative default, got hevc: %+v", p.Video.Codecs)
	}
	// The default profile keeps its H.264/VP8/VP9 entries.
	for _, want := range []string{"h264", "vp8", "vp9"} {
		if !hasCodec(p, want) {
			t.Errorf("default profile missing %s", want)
		}
	}
}

// TestCastProfileForDeviceAudioOnly: speakers get a video-less profile.
func TestCastProfileForDeviceAudioOnly(t *testing.T) {
	p := castProfileForDevice(cast.Device{DeviceType: "Google Nest Audio"})
	if p.Video.Supported {
		t.Errorf("audio-only device must not support video")
	}
	if !p.Audio.Supported {
		t.Errorf("audio-only device must support audio")
	}
}

// TestCastProfileCachePerDevice: MediaProfile() caches per device key and
// does not re-probe for the same device.
func TestCastProfileCachePerDevice(t *testing.T) {
	ds := newCastSessionForTest(t)
	cs := ds.cast

	dev := cast.Device{UUID: "uuid-1", DeviceType: "Chromecast Ultra"}
	cs.mu.Lock()
	cs.device = dev
	cs.mu.Unlock()

	p1 := cs.MediaProfile()
	p2 := cs.MediaProfile()
	if p1 != p2 {
		t.Errorf("same device must return the cached profile")
	}
	if !hasCodec(p1, "hevc") {
		t.Errorf("Chromecast Ultra profile missing hevc")
	}

	// A different device re-resolves.
	cs.mu.Lock()
	cs.device = cast.Device{UUID: "uuid-2", DeviceType: "Chromecast"}
	cs.mu.Unlock()
	p3 := cs.MediaProfile()
	if p3 == p1 {
		t.Errorf("different device must re-resolve")
	}
	if hasCodec(p3, "hevc") {
		t.Errorf("plain Chromecast must not gain hevc")
	}
}

// newCastSessionForTest builds a minimal session shell for cast tests
// (the profile cache only needs the device field).
func newCastSessionForTest(t *testing.T) *DesktopSession {
	t.Helper()
	// A bare DesktopSession with an initialized CastSession - no manager,
	// no network. MediaProfile() only reads cs.device.
	ds := &DesktopSession{}
	ds.cast = NewCastSession(ds)
	ds.mu = sync.Mutex{}
	return ds
}
