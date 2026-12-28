package rtc

import (
	"context"

	"github.com/nbd-wtf/go-nostr"
)

// SimpleRelayPool is the production RelayPool over go-nostr's SimplePool
// (the same pool abstraction both references use: nostr-tools SimplePool
// browser-side, go-nostr SimplePool server-side). Events are deduplicated
// across relays by event id - a relay set delivers each event many times.
type SimpleRelayPool struct{}

// NewSimpleRelayPool creates the go-nostr-backed pool.
func NewSimpleRelayPool() *SimpleRelayPool { return &SimpleRelayPool{} }

// Publish sends the event to every relay; returns the first non-nil relay
// error (a partially-reached relay set is a soft failure - the ephemeral
// signal still lands on the relays that accepted it).
func (p *SimpleRelayPool) Publish(ctx context.Context, relays []string, evt nostr.Event) error {
	pool := nostr.NewSimplePool(ctx)
	defer pool.Close("publish done")
	for res := range pool.PublishMany(ctx, relays, evt) {
		if res.Error != nil {
			return res.Error
		}
	}
	return nil
}

// Subscribe opens a kind/filter subscription on every relay and delivers
// matching events (deduplicated by event id) to onEvent until ctx is done.
func (p *SimpleRelayPool) Subscribe(ctx context.Context, relays []string, filter nostr.Filter, onEvent func(nostr.Event)) {
	pool := nostr.NewSimplePool(ctx)
	defer pool.Close("subscribe done")
	seen := map[string]bool{}
	for re := range pool.SubscribeMany(ctx, relays, filter) {
		if re.Event == nil {
			continue
		}
		if seen[re.Event.ID] {
			continue
		}
		seen[re.Event.ID] = true
		onEvent(*re.Event)
	}
}
