package rtc

import (
	"context"
	"sync"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/pion/webrtc/v4"
)

// The HTTP LAN signaling path (keystone /rtc/*): the phone POSTs its offer
// to a reachable server address and receives the answer inline - no relay
// involved. The phone is always the initiator. All verification happens in
// Server.RTCOffer, BEFORE any PeerConnection is allocated.

// httpPeers tracks the pending answer peers for /rtc/candidate (the
// HTTP-path fallback; non-trickle clients send no candidates).
type httpPeers struct {
	mu     sync.Mutex
	peers  map[uint32]*Peer // keyed by the offer generation
	server *Server
}

func newHTTPPeers(s *Server) *httpPeers {
	return &httpPeers{peers: map[uint32]*Peer{}, server: s}
}

func (h *httpPeers) store(gen uint32, p *Peer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if old, ok := h.peers[gen]; ok {
		old.Close()
	}
	h.peers[gen] = p
}

func (h *httpPeers) take(gen uint32) *Peer {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.peers[gen]
	delete(h.peers, gen)
	return p
}

func (h *httpPeers) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.peers {
		p.Close()
	}
	h.peers = map[uint32]*Peer{}
}

// RTCOffer implements keystone.RTC: verify the caller against the
// authorized-pubkey allow-list BEFORE allocating anything, then answer the
// offer with a fresh (or, for a relay-redelivered duplicate, the cached)
// PeerConnection.
func (s *Server) RTCOffer(req *keystone.RTCOfferRequest) (*keystone.RTCOfferResponse, error) {
	if req == nil || req.SDP == "" {
		return nil, keystone.ErrInvalidOffer
	}
	if !s.auth.IsAuthorized(req.Npub) {
		return nil, keystone.ErrUnauthorized
	}
	peerID := req.DeviceID
	if peerID == "" {
		peerID = req.Npub // fall back to the pubkey as the signaling address
	}

	// Relay-redelivery dedup: an identical offer was already answered - reuse
	// the cached answer instead of allocating a second PeerConnection.
	rec, isNew := s.registry.TrackOffer(peerID, req.Gen, req.Ufrag)
	if !isNew && rec.Answer != "" {
		return &keystone.RTCOfferResponse{SDP: rec.Answer, Gen: req.Gen, Ufrag: extractUfrag(rec.Answer)}, nil
	}

	// Media leg (issue #49 milestone 2): when the caller names a mediaId that
	// resolves to a streamable file, answer with H.264 video + Opus audio
	// tracks fed by ffmpeg once ICE connects. With no mediaId (or no resolver
	// wired) the peer is control-only - the M1 behavior, byte-for-byte.
	resolver, encOpts := s.mediaConfig()
	mediaPath, withMedia := "", false
	if req.MediaID != "" && resolver != nil {
		if p, ok := resolver.ResolveMedia(req.MediaID); ok {
			mediaPath, withMedia = p, true
		}
	}

	// pipe is created after NewPeer (it needs the tracks) but referenced by the
	// state/message callbacks passed INTO NewPeer - the closures capture the
	// variable, which is assigned before any callback can fire (both fire only
	// after ICE connects / the channel opens, i.e. after AcceptOffer returns).
	var pipe *MediaPipe
	opts := PeerOptions{
		ID: peerID, Offerer: false, ICEServers: s.iceServers,
		UDPPortMin: s.cfg.UDPPortMin, UDPPortMax: s.cfg.UDPPortMax,
	}
	if withMedia {
		opts.OnStateChange = func(st webrtc.PeerConnectionState) {
			switch st {
			case webrtc.PeerConnectionStateConnected:
				if pipe != nil {
					if err := pipe.Start(req.StartTime); err != nil {
						mediaDebugf("pipe start: %v", err)
					}
				}
			case webrtc.PeerConnectionStateFailed,
				webrtc.PeerConnectionStateClosed,
				webrtc.PeerConnectionStateDisconnected:
				if pipe != nil {
					pipe.Stop()
				}
			}
		}
		opts.OnMessage = func(data string) {
			if pipe != nil {
				handleControl(pipe, data)
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), GatheringTimeout*2)
	defer cancel()
	p, err := NewPeer(opts)
	if err != nil {
		return nil, err
	}
	if withMedia {
		if err := p.AddMediaTracks(); err != nil {
			p.Close()
			return nil, err
		}
		pipe = NewMediaPipe(mediaPath, p.VideoTrack(), p.AudioTrack(), encOpts)
		p.attachPipe(pipe)
	}
	ansSDP, ansUfrag, err := p.AcceptOffer(ctx, req.SDP)
	if err != nil {
		p.Close()
		return nil, keystone.ErrInvalidOffer
	}
	rec.Answer = ansSDP
	s.httpPeers.store(req.Gen, p)
	return &keystone.RTCOfferResponse{SDP: ansSDP, Gen: req.Gen, Ufrag: ansUfrag}, nil
}

// RTCCandidate implements keystone.RTC: apply a trickled candidate to the
// pending answer peer. Unknown peer/generation → keystone.ErrInvalidOffer.
func (s *Server) RTCCandidate(peerID string, gen uint32, candidate string) error {
	p := s.httpPeers.take(gen)
	if p == nil {
		return keystone.ErrInvalidOffer
	}
	if err := p.AddICECandidate(candidate); err != nil {
		return err
	}
	// The candidate is applied; the peer stays alive for the connection.
	s.httpPeers.store(gen, p)
	return nil
}
