package rtc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/nbd-wtf/go-nostr"
	"github.com/pion/webrtc/v4"
)

// newTestServer builds an RTC server over a stub settings store, with the
// test phone authorized. pool (when non-nil) replaces the relay pool so the
// relay path is testable without network.
func newTestServer(t *testing.T, pool RelayPool) (*Server, *stubSettings) {
	t.Helper()
	st := newStubSettings()
	cfg := Config{Relays: []string{"wss://relay.test"}}
	s, err := NewServer(cfg, st, "0.1.0-test")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if pool != nil {
		s.signaler = NewNostrSignaler(s.signaler.key, s.signaler.relays, s.signaler.serverNpub, s.version, pool)
	}
	if err := s.auth.Authorize("npub1phone", "test phone"); err != nil {
		t.Fatalf("authorize: %v", err)
	}
	return s, st
}

// newPhoneOffer builds a real (LAN-only) offer SDP from a phone-side pion
// peer and returns (peer, sdp, ufrag).
func newPhoneOffer(t *testing.T) (*Peer, string, string) {
	t.Helper()
	phone, err := NewPeer(PeerOptions{ID: "phone-1", Offerer: true, ICEServers: nil})
	if err != nil {
		t.Fatalf("new phone peer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sdp, ufrag, err := phone.CreateOffer(ctx)
	if err != nil {
		phone.Close()
		t.Fatalf("phone offer: %v", err)
	}
	return phone, sdp, ufrag
}

func TestRTCConfigPayload(t *testing.T) {
	s, _ := newTestServer(t, nil)
	defer s.Close()
	cfg := s.RTCConfig()
	if !cfg.Enabled {
		t.Fatal("enabled = false")
	}
	if len(cfg.ICE) != 1 || len(cfg.ICE[0].URLs) != len(DefaultSTUNServers) {
		t.Fatalf("iceServers = %+v", cfg.ICE)
	}
	if cfg.Exposure != "stun" {
		t.Fatalf("exposure = %q", cfg.Exposure)
	}
	if !strings.HasPrefix(cfg.Npub, "npub1") {
		t.Fatalf("npub = %q", cfg.Npub)
	}
	if len(cfg.Relays) != 1 || cfg.Relays[0] != "wss://relay.test" {
		t.Fatalf("relays = %v", cfg.Relays)
	}
}

func TestRTCOfferUnauthorized(t *testing.T) {
	s, _ := newTestServer(t, nil)
	defer s.Close()
	_, sdp, ufrag := newPhoneOffer(t)
	_, err := s.RTCOffer(&keystone.RTCOfferRequest{
		SDP: sdp, Npub: "npub1stranger", DeviceID: "phone-9", Gen: 1, Ufrag: ufrag,
	})
	if err != keystone.ErrUnauthorized {
		t.Fatalf("stranger err = %v, want ErrUnauthorized", err)
	}
}

func TestRTCOfferInvalid(t *testing.T) {
	s, _ := newTestServer(t, nil)
	defer s.Close()
	if _, err := s.RTCOffer(&keystone.RTCOfferRequest{SDP: "", Npub: "npub1phone"}); err != keystone.ErrInvalidOffer {
		t.Fatalf("empty offer err = %v, want ErrInvalidOffer", err)
	}
	if _, err := s.RTCOffer(&keystone.RTCOfferRequest{SDP: "not an sdp", Npub: "npub1phone"}); err != keystone.ErrInvalidOffer {
		t.Fatalf("garbage offer err = %v, want ErrInvalidOffer", err)
	}
}

// TestRTCOfferAnswersAndConnects is the full HTTP-path handshake: the phone
// POSTs a real offer, the server verifies + answers (non-trickle), the phone
// applies the answer and the pair connects.
func TestRTCOfferAnswersAndConnects(t *testing.T) {
	s, _ := newTestServer(t, nil)
	defer s.Close()
	phone, offerSDP, ufrag := newPhoneOffer(t)
	defer phone.Close()

	resp, err := s.RTCOffer(&keystone.RTCOfferRequest{
		SDP: offerSDP, Npub: "npub1phone", DeviceID: "phone-1", Gen: 1, Ufrag: ufrag,
	})
	if err != nil {
		t.Fatalf("RTCOffer: %v", err)
	}
	if resp.SDP == "" || !strings.Contains(resp.SDP, "a=candidate:") {
		t.Fatal("answer SDP empty or trickled")
	}
	if resp.Gen != 1 {
		t.Fatalf("answer gen = %d, want 1", resp.Gen)
	}
	if resp.Ufrag == "" {
		t.Fatal("answer ufrag empty")
	}
	if err := phone.ApplyAnswer(resp.SDP); err != nil {
		t.Fatalf("apply answer: %v", err)
	}
	connected := make(chan struct{})
	phone.PC().OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		if st == webrtc.PeerConnectionStateConnected {
			close(connected)
		}
	})
	select {
	case <-connected:
	case <-time.After(15 * time.Second):
		t.Fatal("phone never connected to the server over the HTTP path")
	}
}

// TestRTCOfferDedup: a relay redelivery of the SAME offer returns the cached
// answer without allocating a second PeerConnection.
func TestRTCOfferDedup(t *testing.T) {
	s, _ := newTestServer(t, nil)
	defer s.Close()
	_, offerSDP, ufrag := newPhoneOffer(t)
	req := &keystone.RTCOfferRequest{SDP: offerSDP, Npub: "npub1phone", DeviceID: "phone-1", Gen: 1, Ufrag: ufrag}
	resp1, err := s.RTCOffer(req)
	if err != nil {
		t.Fatalf("first offer: %v", err)
	}
	resp2, err := s.RTCOffer(req)
	if err != nil {
		t.Fatalf("redelivered offer: %v", err)
	}
	if resp2.SDP != resp1.SDP {
		t.Fatal("redelivered offer got a DIFFERENT answer (new peer allocated)")
	}
}

func TestRTCCandidate(t *testing.T) {
	s, _ := newTestServer(t, nil)
	defer s.Close()
	_, offerSDP, ufrag := newPhoneOffer(t)
	if _, err := s.RTCOffer(&keystone.RTCOfferRequest{SDP: offerSDP, Npub: "npub1phone", DeviceID: "phone-1", Gen: 1, Ufrag: ufrag}); err != nil {
		t.Fatalf("offer: %v", err)
	}
	// A syntactically valid candidate is accepted.
	if err := s.RTCCandidate("phone-1", 1, "candidate:1 1 UDP 2122260223 127.0.0.1 40000 typ host"); err != nil {
		t.Fatalf("candidate: %v", err)
	}
	// Unknown generation → ErrInvalidOffer.
	if err := s.RTCCandidate("phone-1", 999, "candidate:x"); err != keystone.ErrInvalidOffer {
		t.Fatalf("unknown gen err = %v, want ErrInvalidOffer", err)
	}
}

// TestRelayOfferAnsweredAndConnects is the milestone-1 end-to-end relay
// loop, fully in-process: the phone (holding the channel key) publishes an
// encrypted offer as the derived author; the server's Nostr listener
// verifies (id/signature/author), decrypts, allow-lists, allocates the
// answer peer, and publishes the answer back over the relay; the phone
// applies it and the pair connects.
func TestRelayOfferAnsweredAndConnects(t *testing.T) {
	pool := newFakePool()
	s, _ := newTestServer(t, pool)
	defer s.Close()

	// The listener subscribes with since:now, so start it and wait for the
	// subscription BEFORE the phone publishes (publishing first raced the
	// second boundary: an offer created in second S was filtered out when
	// the listener's "now" landed in S+1).
	s.StartNostr(context.Background())
	pool.waitSubscribed(t)

	// Phone side: same channel key → same derived author.
	phone, offerSDP, ufrag := newPhoneOffer(t)
	defer phone.Close()
	phoneSignaler := NewNostrSignaler(s.signaler.key, s.signaler.relays, "npub1phone", "0.1.0-test", pool)
	offer := &Signal{Type: MsgOffer, Gen: 4, Ufrag: ufrag, SDP: offerSDP, PeerID: "phone-1", Npub: "npub1phone", Time: time.Now().UnixMilli()}
	if err := phoneSignaler.PublishSignal(context.Background(), offer); err != nil {
		t.Fatalf("phone publish: %v", err)
	}

	// The server answers over the relay; poll the fake pool for it.
	var answerSDP string
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		pool.mu.Lock()
		events := append([]nostr.Event(nil), pool.events...)
		pool.mu.Unlock()
		for _, evt := range events {
			dec, err := DecryptSignal(s.signaler.key[:], evt.Content)
			if err != nil || dec.Type != MsgAnswer || dec.Gen != 4 {
				continue
			}
			answerSDP = dec.SDP
		}
		if answerSDP != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if answerSDP == "" {
		t.Fatal("server never published an answer over the relay")
	}
	if err := phone.ApplyAnswer(answerSDP); err != nil {
		t.Fatalf("phone apply relayed answer: %v", err)
	}
	connected := make(chan struct{})
	phone.PC().OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		if st == webrtc.PeerConnectionStateConnected {
			close(connected)
		}
	})
	select {
	case <-connected:
	case <-time.After(15 * time.Second):
		t.Fatal("phone never connected over the relay-negotiated peer")
	}
}
