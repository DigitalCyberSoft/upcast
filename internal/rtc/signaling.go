package rtc

import "encoding/json"

// Signaling message types (one shared envelope for the HTTP LAN path and
// the Nostr relay path - the wire layout of the reference implementations'
// signaling, eduke32 signaling.ts:13-49).
const (
	MsgOffer     = "offer"
	MsgAnswer    = "answer"
	MsgHeartbeat = "presence" // presence-heartbeat rendezvous for discovery
	MsgBye       = "bye"
)

// Signal is one signaling message. Content is JSON-serialized and, on the
// Nostr path, AES-256-GCM encrypted under the channel key before it goes
// into the event. Npub is the CALLER's authorized pubkey, carried inside
// the encrypted payload - the Nostr layer can no longer distinguish the two
// parties (both sign as the derived channel author), so authorization rides
// in the payload (#39 model, verified before a peer is allocated).
type Signal struct {
	Type   string `json:"type"`
	Gen    uint32 `json:"gen"`             // offer generation (stale-offer guard)
	Ufrag  string `json:"ufrag,omitempty"` // ICE ufrag the offer was made with
	SDP    string `json:"sdp,omitempty"`   // self-contained SDP (non-trickle ICE)
	PeerID string `json:"peerId,omitempty"`
	Npub   string `json:"npub,omitempty"` // caller's authorized pubkey
	Time   int64  `json:"time"`           // unix ms, for staleness checks
}

// Discovery is the NIP-78 (kind 30078) discovery record the server keeps
// published so a phone holding the pairing secret can find it by npub. The
// content is encrypted under the channel key; only a key-holder can read it.
type Discovery struct {
	Npub    string   `json:"npub"`            // server identity (the #50 QR npub)
	Version string   `json:"version"`         // server version
	Caps    []string `json:"caps"`            // advertised capabilities (#47 seam: codec/bitrate ladder negotiation)
	Relay   string   `json:"relay,omitempty"` // one relay the server listens on
}

// EncryptSignal serializes and encrypts a Signal under the channel key.
func EncryptSignal(key []byte, s *Signal) (string, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return EncryptShared(key, b)
}

// DecryptSignal inverts EncryptSignal.
func DecryptSignal(key []byte, wire string) (*Signal, error) {
	pt, err := DecryptShared(key, wire)
	if err != nil {
		return nil, err
	}
	var s Signal
	if err := json.Unmarshal(pt, &s); err != nil {
		return nil, errSharedDecrypt
	}
	return &s, nil
}
