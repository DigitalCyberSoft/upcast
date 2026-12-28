package rtc

import (
	"context"
	"encoding/json"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/nbd-wtf/go-nostr"
)

// The Nostr relay signaling path (issue #49's "from anywhere" leg): the
// server and the phone rendezvous on public relays with NO signaling server.
// NIP choices (adopted from the references, which converge on them):
//
//   - NIP-01 events, ephemeral kind 20079 for offer/answer/presence (relays
//     don't persist ephemeral kinds - ideal for signaling; subscribe with
//     since:now);
//   - NIP-78 addressable kind 30078 (d-tag) for the discovery record;
//   - both parties sign as the SAME derived channel author (the key alone
//     defines the channel - relays can't tell who is talking) and the
//     content is AES-256-GCM encrypted under the channel key;
//   - verify-then-act: event id + schnorr signature + author + allow-list
//     are checked BEFORE a PeerConnection is allocated (the DoS gate);
//   - NO trickle ICE over the relay: offers/answers are self-contained SDPs
//     (one ephemeral event each).
//
// The relay client is abstracted behind RelayPool so the verify/decrypt/
// allow-list logic is unit-testable without network relays.

const (
	// EphemeralSignalingKind is the ephemeral event kind for
	// offer/answer/ICE/presence (tasktank uses 20078, eduke32 20079; the
	// 20000-29999 ephemeral range).
	EphemeralSignalingKind = 20079
	// DiscoveryKind is NIP-78 (addressable/replaceable) kind 30078 for the
	// discovery record, keyed by a d-tag.
	DiscoveryKind = 30078
	// discoveryDTagPrefix names the discovery record's d-tag value; the
	// full tag is "upcast:discovery:<server npub>".
	discoveryDTagPrefix = "upcast:discovery:"
	// PresenceInterval is the presence-heartbeat period (the rendezvous
	// primitive: a peer hears the heartbeat and opens the connection;
	// eduke32 5s, tasktank 30s).
	PresenceInterval = 15 * time.Second
)

// RelayPool abstracts the Nostr relay connection. The production
// implementation is SimpleRelayPool (go-nostr); tests substitute an
// in-memory pool that emulates relay semantics (filter match + delivery).
type RelayPool interface {
	// Publish sends one event to every relay. Returns the first error
	// encountered (an offline relay set is a soft failure).
	Publish(ctx context.Context, relays []string, evt nostr.Event) error
	// Subscribe opens a subscription on every relay and delivers matching
	// events (deduplicated by event id) to onEvent until ctx is done.
	Subscribe(ctx context.Context, relays []string, filter nostr.Filter, onEvent func(nostr.Event))
}

// NostrSignaler owns the relay-side channel: the shared AES-256-GCM key, the
// derived channel author identity, and publish/subscribe of the encrypted
// signaling + discovery events.
type NostrSignaler struct {
	key        [32]byte // AES-256 channel key (the #50 pairing-secret seam)
	author     string   // hex pubkey of the derived channel author
	secret     string   // hex secret signing the channel's events
	relays     []string // relay URLs (empty ⇒ relay path disabled)
	serverNpub string   // server identity npub (advertised in the discovery record)
	version    string
	pool       RelayPool
}

// NewNostrSignaler builds the relay signaler: derives the channel author
// from the channel key and wraps the pool (default: go-nostr SimplePool).
// relays empty ⇒ the relay path is a no-op (HTTP signaling only).
func NewNostrSignaler(key [32]byte, relays []string, serverNpub, version string, pool RelayPool) *NostrSignaler {
	secret, pub := DeriveChannelAuthor(key)
	if pool == nil {
		pool = NewSimpleRelayPool()
	}
	return &NostrSignaler{
		key: key, secret: secret, author: pub,
		relays: relays, serverNpub: serverNpub, version: version, pool: pool,
	}
}

// Relays returns the configured relay list.
func (n *NostrSignaler) Relays() []string { return n.relays }

// Author returns the derived channel author pubkey (for subscriptions).
func (n *NostrSignaler) Author() string { return n.author }

// PublishDiscovery publishes the NIP-78 discovery record (kind 30078,
// d-tag "upcast:discovery:<npub>", content = channel-key-encrypted
// Discovery JSON). No-op when no relays are configured. The record is
// replaceable, so re-publishing updates it in place (presence-heartbeat
// rendezvous - a phone holding the channel key finds the server by npub).
func (n *NostrSignaler) PublishDiscovery(ctx context.Context) error {
	if len(n.relays) == 0 {
		return nil
	}
	disc := Discovery{Npub: n.serverNpub, Version: n.version, Caps: []string{"webrtc-m1"}}
	body, err := json.Marshal(disc)
	if err != nil {
		return err
	}
	ct, err := EncryptShared(n.key[:], body)
	if err != nil {
		return err
	}
	evt := nostr.Event{
		PubKey:    n.author,
		CreatedAt: nostr.Now(),
		Kind:      DiscoveryKind,
		Tags:      nostr.Tags{nostr.Tag{"d", discoveryDTagPrefix + n.serverNpub}},
		Content:   ct,
	}
	if err := evt.Sign(n.secret); err != nil {
		return err
	}
	return n.pool.Publish(ctx, n.relays, evt)
}

// PublishSignal publishes one encrypted signaling message as an ephemeral
// kind 20079 event. One event carries the whole offer/answer (non-trickle).
func (n *NostrSignaler) PublishSignal(ctx context.Context, sig *Signal) error {
	if len(n.relays) == 0 {
		return nil
	}
	ct, err := EncryptSignal(n.key[:], sig)
	if err != nil {
		return err
	}
	evt := nostr.Event{
		PubKey:    n.author,
		CreatedAt: nostr.Now(),
		Kind:      EphemeralSignalingKind,
		Content:   ct,
		Tags:      nostr.Tags{nostr.Tag{"p", sig.PeerID}, nostr.Tag{"t", "upcast-signal"}},
	}
	if err := evt.Sign(n.secret); err != nil {
		return err
	}
	return n.pool.Publish(ctx, n.relays, evt)
}

// Listen subscribes to the signaling channel (kind 20079, since:now) and
// delivers VERIFIED signals to onSignal. Verification order (verify-then-
// act, nn_relay.hpp:317-356):
//
//  1. event id and schnorr signature check;
//  2. author must be the derived channel author;
//  3. decrypt under the channel key;
//  4. the payload's npub must be authorized (the allow-list check - done
//     by the caller via onSignal so the allocator stays in Server).
//
// Runs until ctx is cancelled.
func (n *NostrSignaler) Listen(ctx context.Context, onSignal func(*Signal)) {
	if len(n.relays) == 0 {
		return
	}
	// since:now - relays must not replay the channel's history.
	now := nostr.Now()
	filter := nostr.Filter{
		Kinds:   []int{EphemeralSignalingKind},
		Authors: []string{n.author},
		Since:   &now,
	}
	n.pool.Subscribe(ctx, n.relays, filter, func(evt nostr.Event) {
		// Step 1: verify the event (id + BIP-340 signature) before acting.
		if !evt.CheckID() {
			return
		}
		if ok, err := evt.CheckSignature(); err != nil || !ok {
			return
		}
		// Step 2: author gate.
		if evt.PubKey != n.author {
			return
		}
		// Step 3: decrypt.
		sig, err := DecryptSignal(n.key[:], evt.Content)
		if err != nil {
			log.Debugf("rtc", "nostr signal: undecryptable event %s", evt.ID[:8])
			return
		}
		onSignal(sig)
	})
}
