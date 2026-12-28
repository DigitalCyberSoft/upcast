package rtc

import (
	"testing"

	"github.com/pion/webrtc/v4"
)

func TestConfigExposure(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want Exposure
	}{
		{"default is STUN", Config{}, ExposureSTUN},
		{"lan-only forces empty servers", Config{LANOnly: true, TURN: &TURNConfig{URL: "turn:x"}}, ExposureLANOnly},
		{"turn opt-in", Config{TURN: &TURNConfig{URL: "turn:example.org"}}, ExposureTURN},
	}
	for _, tc := range cases {
		if got := tc.cfg.Exposure(); got != tc.want {
			t.Errorf("%s: exposure = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestConfigICEServers(t *testing.T) {
	// LAN-only ⇒ empty iceServers ⇒ host-candidate-only gathering ("ICE
	// policy as the exposure dial").
	if got := (Config{LANOnly: true}).ICEServers(); got != nil {
		t.Fatalf("lan-only iceServers = %v, want nil", got)
	}

	// Default: the hardcoded public STUN set (Google ×3 + Cloudflare).
	got := (Config{}).ICEServers()
	if len(got) != 1 || len(got[0].URLs) != 4 {
		t.Fatalf("default iceServers = %+v, want one entry with 4 STUN URLs", got)
	}
	seen := map[string]bool{}
	for _, u := range got[0].URLs {
		seen[u] = true
	}
	for _, want := range DefaultSTUNServers {
		if !seen[want] {
			t.Errorf("default STUN set missing %s", want)
		}
	}

	// Custom STUN replaces the default.
	got = (Config{STUN: []string{"stun:custom:3478"}}).ICEServers()
	if len(got) != 1 || got[0].URLs[0] != "stun:custom:3478" {
		t.Fatalf("custom STUN = %+v", got)
	}

	// TURN rides alongside STUN, with creds.
	turn := &TURNConfig{URL: "turn:relay.example.org:3478", Username: "u", Credential: "p"}
	got = (Config{TURN: turn}).ICEServers()
	if len(got) != 2 {
		t.Fatalf("stun+turn iceServers = %+v, want 2 entries", got)
	}
	if got[1].URLs[0] != turn.URL || got[1].Username != "u" || got[1].Credential != "p" {
		t.Fatalf("turn entry = %+v", got[1])
	}
}

func TestICEServerShape(t *testing.T) {
	// The /rtc/config payload mirrors pion's shape; keep them in sync.
	if _, err := webrtc.NewPeerConnection(webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{{URLs: []string{"stun:stun.l.google.com:19302"}}},
	}); err != nil {
		t.Fatalf("pion rejects our ICE server shape: %v", err)
	}
}
