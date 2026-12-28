package rtc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// harness collects async events from both peers.
type loopbackHarness struct {
	offererMsgs   chan string
	answererMsgs  chan string
	offererState  chan webrtc.PeerConnectionState
	answererState chan webrtc.PeerConnectionState
}

func newLoopbackHarness() *loopbackHarness {
	return &loopbackHarness{
		offererMsgs:   make(chan string, 16),
		answererMsgs:  make(chan string, 16),
		offererState:  make(chan webrtc.PeerConnectionState, 16),
		answererState: make(chan webrtc.PeerConnectionState, 16),
	}
}

// TestLoopbackControlChannel runs a full pion↔pion handshake in-process
// (host candidates on loopback, no STUN - LAN-only exposure): the offerer
// creates the control data channel synchronously, the answerer matches it by
// label, ICE connects, and a message flows each way. Non-trickle: the
// exchanged SDPs are self-contained (candidates embedded).
func TestLoopbackControlChannel(t *testing.T) {
	h := newLoopbackHarness()
	offerer, err := NewPeer(PeerOptions{
		ID: "phone", Offerer: true, ICEServers: nil, // LAN-only: host candidates
		OnMessage:     func(d string) { h.offererMsgs <- d },
		OnStateChange: func(s webrtc.PeerConnectionState) { h.offererState <- s },
	})
	if err != nil {
		t.Fatalf("new offerer: %v", err)
	}
	defer offerer.Close()
	answerer, err := NewPeer(PeerOptions{
		ID: "server", Offerer: false, ICEServers: nil,
		OnMessage:     func(d string) { h.answererMsgs <- d },
		OnStateChange: func(s webrtc.PeerConnectionState) { h.answererState <- s },
	})
	if err != nil {
		t.Fatalf("new answerer: %v", err)
	}
	defer answerer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	offerSDP, ufragO, err := offerer.CreateOffer(ctx)
	if err != nil {
		t.Fatalf("create offer: %v", err)
	}
	if ufragO == "" {
		t.Fatal("offer ufrag empty")
	}
	// Non-trickle: the offer is self-contained (candidates embedded, not
	// trickled later).
	if !strings.Contains(offerSDP, "a=candidate:") {
		t.Fatal("offer SDP has no embedded candidates (trickle ICE?)")
	}

	ansSDP, ufragA, err := answerer.AcceptOffer(ctx, offerSDP)
	if err != nil {
		t.Fatalf("accept offer: %v", err)
	}
	if ufragA == "" {
		t.Fatal("answer ufrag empty")
	}
	if !strings.Contains(ansSDP, "a=candidate:") {
		t.Fatal("answer SDP has no embedded candidates (trickle ICE?)")
	}
	if err := offerer.ApplyAnswer(ansSDP); err != nil {
		t.Fatalf("apply answer: %v", err)
	}

	// Both sides must reach connected (state transitions stream in
	// new → connecting → connected; wait for the terminal one).
	waitConnected := func(name string, ch chan webrtc.PeerConnectionState) {
		for {
			select {
			case st := <-ch:
				if st == webrtc.PeerConnectionStateConnected {
					return
				}
			case <-ctx.Done():
				t.Fatalf("%s never connected: %v", name, ctx.Err())
			}
		}
	}
	waitConnected("offerer", h.offererState)
	waitConnected("answerer", h.answererState)

	// Control channel: the offerer created it; the answerer matched it by
	// label. The SCTP channel opens slightly after ICE connects - poll for
	// the open state, then send each way.
	waitOpen := func(p *Peer, name string) {
		for {
			if dc := p.DataChannel(); dc != nil && dc.ReadyState() == webrtc.DataChannelStateOpen {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("%s control channel never opened: %v", name, ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	waitOpen(offerer, "offerer")
	waitOpen(answerer, "answerer")

	if err := offerer.SendControl(`{"type":"hello-from-phone"}`); err != nil {
		t.Fatalf("offerer send: %v", err)
	}
	select {
	case got := <-h.answererMsgs:
		if got != `{"type":"hello-from-phone"}` {
			t.Fatalf("answerer received %q", got)
		}
	case <-ctx.Done():
		t.Fatal("message never arrived at answerer")
	}

	if dc := answerer.DataChannel(); dc == nil {
		t.Fatal("answerer did not attach the control channel by label")
	} else if dc.Label() != ControlChannelLabel {
		t.Fatalf("attached channel label = %q", dc.Label())
	}
	if err := answerer.SendControl("pong"); err != nil {
		t.Fatalf("answerer send: %v", err)
	}
	select {
	case got := <-h.offererMsgs:
		if got != "pong" {
			t.Fatalf("offerer received %q", got)
		}
	case <-ctx.Done():
		t.Fatal("message never arrived at offerer")
	}
}

// TestUfragExtraction covers the stale-offer guard's SDP parsing directly.
func TestUfragExtraction(t *testing.T) {
	sdp := "v=0\r\n" +
		"a=ice-ufrag:aaaa\r\n" +
		"m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n" +
		"a=ice-ufrag:bbbb\r\n"
	if got := extractUfrag(sdp); got != "aaaa" {
		t.Fatalf("extractUfrag = %q, want the session-level ufrag aaaa", got)
	}
	if got := extractUfrag("v=0"); got != "" {
		t.Fatalf("extractUfrag on ufrag-less SDP = %q", got)
	}
}
