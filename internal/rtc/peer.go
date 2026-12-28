package rtc

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"

	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"
)

// ControlChannelLabel is the reliable+ordered control data channel - the
// seek/play/pause/transport channel of the media milestone. Modeled on the
// reference's split (eduke32 peer.ts:411-427): control and its payload share
// one ordered SCTP stream so a control message cannot be overtaken by queued
// data. The offerer creates it synchronously so it rides the one SDP
// (peer.ts:249-269); the answerer matches it by label (peer.ts:172-185).
const ControlChannelLabel = "upcast-control"

// Peer wraps one pion PeerConnection plus the control data channel and, for a
// media peer (issue #49 milestone 2), the H.264/Opus tracks and their ffmpeg
// feeder.
type Peer struct {
	pc *webrtc.PeerConnection
	id string

	dcMu sync.Mutex
	dc   *webrtc.DataChannel // nil until the channel is open/attached
	// videoTrack/audioTrack are the H.264/Opus media tracks and pipe is their
	// ffmpeg feeder - all nil for a control-only peer (set by AddMediaTracks /
	// attachPipe on the media path).
	videoTrack *webrtc.TrackLocalStaticSample
	audioTrack *webrtc.TrackLocalStaticSample
	pipe       *MediaPipe
}

// PeerOptions configures NewPeer.
type PeerOptions struct {
	// ID is the peer's signaling address (the caller's device id).
	ID string
	// Offerer creates the control channel synchronously; an answerer
	// matches it in OnDataChannel. The phone is always the offerer
	// (deterministic-initiator rule fixed by role - eduke32 peer.ts:236).
	Offerer bool
	// ICEServers from the exposure dial (empty ⇒ host candidates only).
	ICEServers []webrtc.ICEServer
	// UDPPortMin/UDPPortMax pin the ICE port range (the #48 UPnP seam);
	// both zero ⇒ ephemeral.
	UDPPortMin uint16
	UDPPortMax uint16
	// OnMessage receives control-channel messages once the channel opens.
	OnMessage func(data string)
	// OnStateChange observes the connection state (reconnection machine).
	OnStateChange func(webrtc.PeerConnectionState)
}

// NewPeer builds a PeerConnection for the given options.
func NewPeer(opts PeerOptions) (*Peer, error) {
	se := webrtc.SettingEngine{}
	if opts.UDPPortMax > 0 && opts.UDPPortMax >= opts.UDPPortMin {
		se.SetEphemeralUDPPortRange(opts.UDPPortMin, opts.UDPPortMax)
	}
	// Register the default codecs + interceptors so a media peer can negotiate
	// H.264/Opus and emit RTCP sender reports (needed for A/V sync). This is
	// harmless for a control-only (data-channel) peer - M1's peers negotiate
	// no media m-line - so it is applied unconditionally.
	me := &webrtc.MediaEngine{}
	if err := me.RegisterDefaultCodecs(); err != nil {
		return nil, fmt.Errorf("rtc: register codecs: %w", err)
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(me, ir); err != nil {
		return nil, fmt.Errorf("rtc: register interceptors: %w", err)
	}
	api := webrtc.NewAPI(
		webrtc.WithSettingEngine(se),
		webrtc.WithMediaEngine(me),
		webrtc.WithInterceptorRegistry(ir),
	)
	pc, err := api.NewPeerConnection(webrtc.Configuration{ICEServers: opts.ICEServers})
	if err != nil {
		return nil, fmt.Errorf("rtc: new peer connection: %w", err)
	}
	p := &Peer{pc: pc, id: opts.ID}

	if opts.OnStateChange != nil {
		pc.OnConnectionStateChange(opts.OnStateChange)
	}

	attach := func(dc *webrtc.DataChannel) {
		p.dcMu.Lock()
		p.dc = dc
		p.dcMu.Unlock()
		if opts.OnMessage != nil {
			dc.OnMessage(func(msg webrtc.DataChannelMessage) {
				opts.OnMessage(string(msg.Data))
			})
		}
	}
	if opts.Offerer {
		dc, err := pc.CreateDataChannel(ControlChannelLabel, nil)
		if err != nil {
			pc.Close()
			return nil, fmt.Errorf("rtc: create control channel: %w", err)
		}
		attach(dc)
	} else {
		pc.OnDataChannel(func(dc *webrtc.DataChannel) {
			if dc.Label() != ControlChannelLabel {
				return // media-track channels land in a later milestone
			}
			attach(dc)
		})
	}
	return p, nil
}

// CreateOffer performs the offerer side of the handshake with NON-TRICKLE
// ICE: gather to completion, then return one self-contained SDP (eduke32
// peer.ts:478-486; tasktank's per-candidate trickle is deliberately NOT
// followed - one ephemeral event per candidate over lossy public relays
// stalls the handshake). Returns the SDP and its ICE ufrag (for the
// stale-offer guard).
func (p *Peer) CreateOffer(ctx context.Context) (sdp, ufrag string, err error) {
	offer, err := p.pc.CreateOffer(nil)
	if err != nil {
		return "", "", fmt.Errorf("rtc: create offer: %w", err)
	}
	gatherCtx, cancel := context.WithTimeout(ctx, GatheringTimeout)
	defer cancel()
	// The reference waits for gathering with a 2.5s cap (peer.ts:478-486);
	// GatheringCompletePromise fires when the ICE agent finishes gathering.
	gathered := webrtc.GatheringCompletePromise(p.pc)
	if err := p.pc.SetLocalDescription(offer); err != nil {
		return "", "", fmt.Errorf("rtc: set local description: %w", err)
	}
	select {
	case <-gathered:
	case <-gatherCtx.Done():
		return "", "", fmt.Errorf("rtc: ICE gathering timed out after %s", GatheringTimeout)
	}
	sdp = p.pc.LocalDescription().SDP
	return sdp, extractUfrag(sdp), nil
}

// AcceptOffer performs the answerer side: apply the remote offer, answer,
// gather to completion, return the self-contained answer SDP and its ufrag.
func (p *Peer) AcceptOffer(ctx context.Context, offerSDP string) (answerSDP, ufrag string, err error) {
	if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer, SDP: offerSDP,
	}); err != nil {
		return "", "", fmt.Errorf("rtc: set remote offer: %w", err)
	}
	answer, err := p.pc.CreateAnswer(nil)
	if err != nil {
		return "", "", fmt.Errorf("rtc: create answer: %w", err)
	}
	gatherCtx, cancel := context.WithTimeout(ctx, GatheringTimeout)
	defer cancel()
	gathered := webrtc.GatheringCompletePromise(p.pc)
	if err := p.pc.SetLocalDescription(answer); err != nil {
		return "", "", fmt.Errorf("rtc: set local description: %w", err)
	}
	select {
	case <-gathered:
	case <-gatherCtx.Done():
		return "", "", fmt.Errorf("rtc: ICE gathering timed out after %s", GatheringTimeout)
	}
	answerSDP = p.pc.LocalDescription().SDP
	return answerSDP, extractUfrag(answerSDP), nil
}

// ApplyAnswer applies the remote answer on the offerer side.
func (p *Peer) ApplyAnswer(answerSDP string) error {
	if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer, SDP: answerSDP,
	}); err != nil {
		return fmt.Errorf("rtc: set remote answer: %w", err)
	}
	return nil
}

// AddICECandidate applies a trickled candidate (HTTP-path fallback only;
// non-trickle clients send none). Errors for an unknown candidate format.
func (p *Peer) AddICECandidate(candidate string) error {
	if err := p.pc.AddICECandidate(webrtc.ICECandidateInit{Candidate: candidate}); err != nil {
		return fmt.Errorf("rtc: add candidate: %w", err)
	}
	return nil
}

// PC exposes the underlying PeerConnection (state queries, media tracks in
// the later milestone).
func (p *Peer) PC() *webrtc.PeerConnection { return p.pc }

// DataChannel returns the control channel (nil until attached).
func (p *Peer) DataChannel() *webrtc.DataChannel {
	p.dcMu.Lock()
	defer p.dcMu.Unlock()
	return p.dc
}

// SendControl sends one control message on the reliable ordered channel
// (used by the media milestone for seek/play/pause).
func (p *Peer) SendControl(data string) error {
	p.dcMu.Lock()
	dc := p.dc
	open := dc != nil && dc.ReadyState() == webrtc.DataChannelStateOpen
	p.dcMu.Unlock()
	if !open {
		return errors.New("rtc: control channel not open")
	}
	return dc.SendText(data)
}

// Close tears the peer down - and its ffmpeg feeder, if any (a media peer must
// not leave ffmpeg running after the phone disconnects).
func (p *Peer) Close() error {
	p.dcMu.Lock()
	pipe := p.pipe
	p.dcMu.Unlock()
	if pipe != nil {
		pipe.Stop()
	}
	return p.pc.Close()
}

var iceUfragRe = regexp.MustCompile(`(?m)^a=ice-ufrag:(\S+)\r?$`)

// extractUfrag pulls the ICE ufrag out of an SDP (the session-level line
// precedes the media-level ones; any of them identifies the offer
// generation for the stale-offer guard).
func extractUfrag(sdp string) string {
	m := iceUfragRe.FindStringSubmatch(sdp)
	if len(m) == 2 {
		return m[1]
	}
	return ""
}
