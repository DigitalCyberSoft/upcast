package rtc

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"
)

// fakePool is an in-memory RelayPool that emulates relay semantics: events
// are stored; a subscription first replays the stored events that match its
// filter, then receives matching events published while it is open (a live
// relay subscription), until its ctx is done.
type fakePool struct {
	mu     sync.Mutex
	events []nostr.Event
	subs   []*fakeSub
	// subscribed, when non-nil, is signalled once per Subscribe after the
	// subscription is registered, so a test can publish strictly after the
	// listener is live (see waitSubscribed).
	subscribed chan struct{}
}

type fakeSub struct {
	ctx     context.Context
	filter  nostr.Filter
	onEvent func(nostr.Event)
}

// newFakePool returns a pool whose subscriptions can be awaited.
func newFakePool() *fakePool {
	return &fakePool{subscribed: make(chan struct{}, 16)}
}

func (f *fakePool) Publish(_ context.Context, relays []string, evt nostr.Event) error {
	f.mu.Lock()
	f.events = append(f.events, evt)
	subs := append([]*fakeSub(nil), f.subs...)
	f.mu.Unlock()
	// Live delivery to open subscriptions (synchronous, outside the lock).
	for _, s := range subs {
		if s.ctx.Err() == nil && s.filter.Matches(&evt) {
			s.onEvent(evt)
		}
	}
	return nil
}

func (f *fakePool) Subscribe(ctx context.Context, relays []string, filter nostr.Filter, onEvent func(nostr.Event)) {
	sub := &fakeSub{ctx: ctx, filter: filter, onEvent: onEvent}
	// Snapshot + register under one lock: every event is delivered exactly
	// once, either by the replay below or live by Publish.
	f.mu.Lock()
	events := append([]nostr.Event(nil), f.events...)
	f.subs = append(f.subs, sub)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		for i, s := range f.subs {
			if s == sub {
				f.subs = append(f.subs[:i], f.subs[i+1:]...)
				break
			}
		}
		f.mu.Unlock()
	}()
	if f.subscribed != nil {
		select {
		case f.subscribed <- struct{}{}:
		default:
		}
	}
	for _, evt := range events {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if filter.Matches(&evt) {
			onEvent(evt)
		}
	}
	<-ctx.Done()
}

// waitSubscribed blocks until a subscription is registered on f.
func (f *fakePool) waitSubscribed(t *testing.T) {
	t.Helper()
	select {
	case <-f.subscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("listener never subscribed")
	}
}

// testSignaler builds a signaler over a fake pool with a known channel key;
// returns the signaler and the phone-side derived author secret (the phone
// derives the same identity from the same key).
func testSignaler(t *testing.T, pool RelayPool) (*NostrSignaler, string) {
	t.Helper()
	key := DeriveChannelKey([]byte("pairing-secret"))
	n := NewNostrSignaler(key, []string{"wss://relay.test"}, "npub1server", "0.1.0-dev", pool)
	secret, _ := DeriveChannelAuthor(key)
	return n, secret
}

func TestPublishDiscoveryShape(t *testing.T) {
	pool := &fakePool{}
	n, _ := testSignaler(t, pool)
	if err := n.PublishDiscovery(context.Background()); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if len(pool.events) != 1 {
		t.Fatalf("published %d events, want 1", len(pool.events))
	}
	evt := pool.events[0]
	if evt.Kind != DiscoveryKind {
		t.Fatalf("discovery kind = %d, want %d", evt.Kind, DiscoveryKind)
	}
	if got := evt.Tags.GetD(); got != discoveryDTagPrefix+"npub1server" {
		t.Fatalf("d tag = %q", got)
	}
	if evt.PubKey != n.Author() {
		t.Fatal("discovery event not signed by the channel author")
	}
	if ok, err := evt.CheckSignature(); err != nil || !ok {
		t.Fatalf("discovery signature invalid: %v %v", ok, err)
	}
	// Content is encrypted: the plaintext record round-trips only with the
	// channel key.
	pt, err := DecryptShared(n.key[:], evt.Content)
	if err != nil {
		t.Fatalf("discovery content not encrypted: %v", err)
	}
	if !strings.Contains(string(pt), "npub1server") {
		t.Fatalf("discovery plaintext = %s", pt)
	}
}

// TestNostrListenDeliversVerifiedSignals: the phone (same channel key) signs
// an offer as the derived author; the listener verifies id + signature +
// author, decrypts, and delivers it.
func TestNostrListenDeliversVerifiedSignals(t *testing.T) {
	pool := newFakePool()
	n, _ := testSignaler(t, pool)

	// Listen subscribes with since:now (second granularity), so the offer
	// must be published AFTER the subscription is live - exactly the real
	// flow. Publishing first raced the clock: an offer created in second S
	// was filtered out when Listen's "now" landed in S+1.
	got := make(chan *Signal, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Listen(ctx, func(s *Signal) { got <- s })
	pool.waitSubscribed(t)

	offer := &Signal{Type: MsgOffer, Gen: 1, Ufrag: "ufragX", SDP: "v=0 fake-offer", PeerID: "phone-1", Npub: "npub1phone", Time: time.Now().UnixMilli()}
	if err := n.PublishSignal(context.Background(), offer); err != nil {
		t.Fatalf("phone publish: %v", err)
	}
	pool.mu.Lock()
	kind := pool.events[0].Kind
	pool.mu.Unlock()
	if kind != EphemeralSignalingKind {
		t.Fatalf("signal kind = %d, want %d", kind, EphemeralSignalingKind)
	}

	select {
	case s := <-got:
		if s.Type != MsgOffer || s.Npub != "npub1phone" || s.SDP != "v=0 fake-offer" {
			t.Fatalf("received signal = %+v", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("listener never delivered the verified signal")
	}
}

// TestNostrListenDropsBadEvents is the verify-then-act gate: forged, wrong-
// author, and undecryptable events must never reach the caller.
func TestNostrListenDropsBadEvents(t *testing.T) {
	pool := newFakePool()
	n, phoneSecret := testSignaler(t, pool)

	// Subscribe first (since:now): every event below is created after the
	// listener's "now", so none is dropped by the since filter and the bad
	// ones really reach the verify gates. Publishing before Listen raced the
	// second boundary and could filter out the good offer too.
	got := make(chan *Signal, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Listen(ctx, func(s *Signal) { got <- s })
	pool.waitSubscribed(t)

	// A valid offer (delivered) - the control case.
	good := &Signal{Type: MsgOffer, Gen: 2, SDP: "v=0 good", PeerID: "phone-1", Npub: "npub1phone"}
	if err := n.PublishSignal(context.Background(), good); err != nil {
		t.Fatalf("publish good: %v", err)
	}

	// (a) Forged: correct author pubkey but signed by a DIFFERENT key - the
	// signature check must fail. (b) Wrong author: a VALID signature under a
	// different keypair (real pubkey ≠ channel author) - the author gate must
	// drop it. (c) Undecryptable: correct author, garbage content.
	forged := nostr.Event{PubKey: n.Author(), CreatedAt: nostr.Now(), Kind: EphemeralSignalingKind, Content: "AAAA"}
	if err := forged.Sign(nostr.GeneratePrivateKey()); err != nil {
		t.Fatalf("sign forged: %v", err)
	}
	otherSecret := nostr.GeneratePrivateKey()
	otherPub, _ := nostr.GetPublicKey(otherSecret)
	wrongAuthor := nostr.Event{PubKey: otherPub, CreatedAt: nostr.Now(), Kind: EphemeralSignalingKind, Content: "AAAA"}
	if err := wrongAuthor.Sign(otherSecret); err != nil {
		t.Fatalf("sign wrong-author: %v", err)
	}
	undecryptable := nostr.Event{PubKey: n.Author(), CreatedAt: nostr.Now(), Kind: EphemeralSignalingKind, Content: "not-base64"}
	if err := undecryptable.Sign(phoneSecret); err != nil {
		t.Fatalf("sign undecryptable: %v", err)
	}
	for _, evt := range []nostr.Event{forged, wrongAuthor, undecryptable} {
		if err := pool.Publish(context.Background(), n.Relays(), evt); err != nil {
			t.Fatalf("publish bad event: %v", err)
		}
	}

	// The good offer arrives.
	select {
	case s := <-got:
		if s.SDP != "v=0 good" {
			t.Fatalf("first delivered signal = %+v, want the good offer", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("good signal never delivered")
	}
	// The three bad events must NOT arrive. Live delivery is synchronous in
	// Publish, so anything that passed the gates is already queued.
	select {
	case s := <-got:
		t.Fatalf("bad event delivered: %+v", s)
	case <-time.After(500 * time.Millisecond):
	}
}

// TestPublishSignalEncrypted: an offer published for the relay is kind 20079,
// signed by the channel author, and decryptable only with the channel key.
func TestPublishSignalEncrypted(t *testing.T) {
	pool := &fakePool{}
	n, _ := testSignaler(t, pool)
	sig := &Signal{Type: MsgOffer, Gen: 9, SDP: "v=0", PeerID: "phone-9", Npub: "npub1phone"}
	if err := n.PublishSignal(context.Background(), sig); err != nil {
		t.Fatalf("publish: %v", err)
	}
	evt := pool.events[0]
	if ok, err := evt.CheckSignature(); err != nil || !ok {
		t.Fatalf("signal signature invalid: %v %v", ok, err)
	}
	dec, err := DecryptSignal(n.key[:], evt.Content)
	if err != nil {
		t.Fatalf("signal content not decryptable: %v", err)
	}
	if dec.Gen != 9 || dec.PeerID != "phone-9" {
		t.Fatalf("decrypted signal = %+v", dec)
	}
}
