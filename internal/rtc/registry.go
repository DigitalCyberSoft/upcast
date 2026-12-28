package rtc

import (
	"sync"
	"time"
)

// PendingOffer tracks one incoming offer for the stale-offer guard. Nostr
// relays redeliver ephemeral events for minutes - to multiple relays at
// once - so the server must (a) dedup a redelivered offer to the SAME cached
// answer (instead of allocating N PeerConnections) and (b) reject an answer
// that pairs a DIFFERENT offer generation (wrong DTLS fingerprint → channels
// never open). This is the gen/ufrag guard adopted from the eduke32
// reference (peer.ts:24-29,271-335; the 'gen' wire field signaling.ts:16).
type PendingOffer struct {
	Gen    uint32
	Ufrag  string
	PeerID string
	At     time.Time
	// Answer caches the answer SDP for this offer generation, so a relay
	// redelivery of the same offer is answered without a new PeerConnection.
	Answer string
}

// offerTTL bounds how long a tracked offer accepts redeliveries (longer
// than the reference's ~14s resend window; relay redelivery is the hazard).
const offerTTL = 2 * time.Minute

// PeerRegistry tracks incoming offers keyed by the caller's signaling
// address (device id).
type PeerRegistry struct {
	mu     sync.Mutex
	offers map[string]*PendingOffer
}

// NewPeerRegistry creates an empty registry.
func NewPeerRegistry() *PeerRegistry {
	return &PeerRegistry{offers: map[string]*PendingOffer{}}
}

// TrackOffer records an incoming offer from peerID (the caller supplies its
// own generation and the offer's ICE ufrag). Returns (rec, isNew):
// isNew=false when an identical offer was already handled - a relay
// redelivery - and the caller must reuse rec.Answer instead of allocating a
// second PeerConnection (dedup across relays, nn_relay.hpp:317-324). A
// re-offer with a fresh generation or fresh ICE replaces the old record.
func (r *PeerRegistry) TrackOffer(peerID string, gen uint32, ufrag string) (*PendingOffer, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if o, ok := r.offers[peerID]; ok && time.Since(o.At) <= offerTTL {
		if o.Gen == gen && o.Ufrag == ufrag {
			return o, false // relay redelivery of the same offer
		}
	}
	o := &PendingOffer{Gen: gen, Ufrag: ufrag, PeerID: peerID, At: now}
	r.offers[peerID] = o
	return o, true
}

// MatchAnswer accepts an answer only when it pairs a tracked offer with the
// same generation and ICE ufrag (the stale-offer guard). False for an
// unknown peer, a mismatched generation, a ufrag mismatch, or an expired
// offer.
func (r *PeerRegistry) MatchAnswer(peerID string, gen uint32, ufrag string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	o, ok := r.offers[peerID]
	if !ok || o.Gen != gen {
		return false
	}
	if time.Since(o.At) > offerTTL {
		delete(r.offers, peerID)
		return false
	}
	if o.Ufrag != "" && ufrag != "" && o.Ufrag != ufrag {
		return false
	}
	return true
}

// Get returns the tracked offer for peerID (nil when none).
func (r *PeerRegistry) Get(peerID string) *PendingOffer {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.offers[peerID]
}

// Expire drops tracked offers older than before (the zombie sweep).
func (r *PeerRegistry) Expire(before time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, o := range r.offers {
		if o.At.Before(before) {
			delete(r.offers, id)
		}
	}
}
