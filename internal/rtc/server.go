package rtc

import (
	"context"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/pion/webrtc/v4"
)

// Server owns the WebRTC peer surface of one upcast process (issue #49
// milestone 1): the authorized-pubkey allow-list, the persisted Nostr
// identity, the LAN HTTP signaling path (keystone /rtc/*) and the Nostr
// relay path. It is constructed only when WebRTC is enabled (config
// default: off); a nil Server means the /rtc/* routes answer 404.
//
// The channel key seam (#50): both references derive the shared AES-GCM
// signaling key from the pairing secret (SHA-256). The pairing secret
// arrives with #50; until then the server derives the channel key from its
// own persisted identity secret so the full relay path is exercisable. The
// swap is one line in NewServer.
type Server struct {
	cfg        Config
	id         *Identity
	auth       *Authorizer
	registry   *PeerRegistry
	signaler   *NostrSignaler
	iceServers []webrtc.ICEServer
	httpPeers  *httpPeers
	version    string

	mu          sync.Mutex
	stopSignals context.CancelFunc
	closeOnce   sync.Once
	resolver    MediaResolver       // media leg (#49 M2); nil ⇒ control-only
	encOpts     WebRTCEncodeOptions // ffmpeg encode options for the media leg
}

// NewServer builds the RTC surface over the settings store (identity +
// allow-list persisted there).
func NewServer(cfg Config, st SettingsStore, version string) (*Server, error) {
	id, err := LoadOrCreateIdentity(st)
	if err != nil {
		return nil, err
	}
	npub, err := id.Npub()
	if err != nil {
		return nil, err
	}
	// #50 seam: once the pairing secret exists, derive the channel key from
	// it (DeriveChannelKey) instead of from the server identity secret -
	// the machinery below is identical.
	channelKey := DeriveChannelKey([]byte(id.PrivateKey))
	s := &Server{
		cfg:        cfg,
		id:         id,
		auth:       NewAuthorizer(st),
		registry:   NewPeerRegistry(),
		iceServers: cfg.ICEServers(),
		version:    version,
	}
	s.httpPeers = newHTTPPeers(s)
	s.signaler = NewNostrSignaler(channelKey, cfg.Relays, npub, version, nil)
	return s, nil
}

// Identity returns the server's Nostr identity (npub feeds the #50 QR).
func (s *Server) Identity() *Identity { return s.id }

// Authorizer exposes the allow-list (desktop Settings / appsim manage it).
func (s *Server) Authorizer() *Authorizer { return s.auth }

// SignalAuthor returns the derived channel author pubkey (debug/status).
func (s *Server) SignalAuthor() string { return s.signaler.Author() }

// StartNostr launches the relay path: publish the discovery record once and
// listen for encrypted offers. Relays empty ⇒ no-op (HTTP path only).
// The listener runs until Close.
func (s *Server) StartNostr(ctx context.Context) {
	if len(s.signaler.Relays()) == 0 {
		return
	}
	cctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.stopSignals = cancel
	s.mu.Unlock()
	if err := s.signaler.PublishDiscovery(cctx); err != nil {
		return
	}
	go s.signaler.Listen(cctx, func(sig *Signal) {
		s.handleSignal(sig)
	})
}

// handleSignal is the verify-then-act sink for relay offers: allow-list
// check, stale-offer dedup, peer allocation - the SAME gate as the HTTP
// path (RTCOffer). The answer is published back over the relay.
func (s *Server) handleSignal(sig *Signal) {
	if sig.Type != MsgOffer {
		return // answers/presence are the phone's side in this topology
	}
	req := &keystone.RTCOfferRequest{
		SDP:      sig.SDP,
		Npub:     sig.Npub,
		DeviceID: sig.PeerID,
		Gen:      sig.Gen,
		Ufrag:    sig.Ufrag,
	}
	resp, err := s.RTCOffer(req)
	if err != nil {
		return // unauthorized/invalid: already rejected before allocation
	}
	s.signaler.PublishSignal(context.Background(), &Signal{
		Type: MsgAnswer, Gen: sig.Gen, Ufrag: resp.Ufrag,
		SDP: resp.SDP, PeerID: sig.PeerID,
		Time: time.Now().UnixMilli(),
	})
}

// RTCConfig implements keystone.RTC: the config clients negotiate with.
func (s *Server) RTCConfig() keystone.RTCConfigResponse {
	npub, _ := s.id.Npub()
	out := keystone.RTCConfigResponse{
		Enabled:  true,
		Relays:   s.signaler.Relays(),
		Exposure: string(s.cfg.Exposure()),
		Npub:     npub,
	}
	for _, is := range s.iceServers {
		out.ICE = append(out.ICE, keystone.ICEServer{
			URLs:       is.URLs,
			Username:   is.Username,
			Credential: iceServerCredential(is),
		})
	}
	return out
}

// iceServerCredential extracts the TURN credential from a pion ICE server
// (pion models it as any - string or OAuth2 - we only use string creds).
func iceServerCredential(is webrtc.ICEServer) string {
	if s, ok := is.Credential.(string); ok {
		return s
	}
	return ""
}

// Close shuts down the relay listener and every active peer.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		if s.stopSignals != nil {
			s.stopSignals()
		}
		s.mu.Unlock()
		s.httpPeers.closeAll()
	})
}
