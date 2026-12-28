package rtc

import (
	"github.com/pion/webrtc/v4"
)

// DefaultSTUNServers is the hardcoded public STUN set, adopted from the
// eduke32 reference (netconfig.ts:69-78): Google ×3 + Cloudflare, so a
// single STUN outage cannot block candidate gathering.
var DefaultSTUNServers = []string{
	"stun:stun.l.google.com:19302",
	"stun:stun1.l.google.com:19302",
	"stun:stun2.l.google.com:19302",
	"stun:stun.cloudflare.com:3478",
}

// TURNConfig is an optional TURN relay (required only for symmetric NAT;
// opt-in, empty by default - eduke32 netconfig.ts:80-93). TURN creds are
// handed to the client via /rtc/config, so they must never be committed to a
// public service (consistent with #22).
type TURNConfig struct {
	URL        string
	Username   string
	Credential string
}

// Exposure is the ICE exposure dial ("ICE policy as the local/internet
// boundary" - eduke32 netconfig.ts:111-118): empty iceServers ⇒ host
// candidates only ⇒ same-LAN pairs only.
type Exposure string

const (
	// ExposureLANOnly means no STUN/TURN: host candidates only.
	ExposureLANOnly Exposure = "lan-only"
	// ExposureSTUN means the public STUN set only (works behind most NATs).
	ExposureSTUN Exposure = "stun"
	// ExposureTURN means STUN plus an optional TURN relay (symmetric NAT).
	ExposureTURN Exposure = "turn"
)

// Config is the RTC peer configuration, assembled by the integration layer
// from process config (internal/config) + the settings store.
type Config struct {
	// LANOnly forces empty iceServers (host candidates only). Default false.
	LANOnly bool
	// STUN is the STUN server URL list. Empty ⇒ DefaultSTUNServers (unless
	// LANOnly).
	STUN []string
	// TURN is the optional TURN relay. Nil ⇒ STUN-only.
	TURN *TURNConfig
	// Relays is the Nostr relay URL list for signaling + discovery. Empty ⇒
	// no relay signaling (the HTTP LAN path still works).
	Relays []string
	// UDPPortMin/UDPPortMax pin the ICE UDP port range. Both zero ⇒
	// ephemeral ports. This is the seam #48's UPnP mapping coordinates with
	// (map this range so ICE traffic bypasses TURN when an IGD is present).
	UDPPortMin uint16
	UDPPortMax uint16
}

// Exposure derives the exposure dial from the config.
func (c Config) Exposure() Exposure {
	if c.LANOnly {
		return ExposureLANOnly
	}
	if c.TURN != nil {
		return ExposureTURN
	}
	return ExposureSTUN
}

// ICEServers builds the pion ICE server list for the exposure dial.
// Empty result ⇒ host-candidate-only (LAN-only) gathering.
func (c Config) ICEServers() []webrtc.ICEServer {
	if c.LANOnly {
		return nil
	}
	stun := c.STUN
	if len(stun) == 0 {
		stun = DefaultSTUNServers
	}
	out := []webrtc.ICEServer{{URLs: stun}}
	if c.TURN != nil {
		out = append(out, webrtc.ICEServer{
			URLs:       []string{c.TURN.URL},
			Username:   c.TURN.Username,
			Credential: c.TURN.Credential,
		})
	}
	return out
}
