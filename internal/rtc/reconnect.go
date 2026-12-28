package rtc

import "time"

// Reconnection policy, adopted from the battle-tested eduke32 reference
// (peer.ts:31-54,488-527; tasktank corroborates the 2s→60s backoff):
//
//   - resend the offer/answer on a timer until a channel opens: 1.2s × 12
//     (≈14s) - a lost ephemeral event on a public relay must not stall the
//     handshake;
//   - "disconnected" is transient (ICE consent blips under load): a 45s
//     grace before a PeerConnection counts as failed;
//   - reconnect with exponential backoff, initiator-only: 2s → ×2 → 60s cap.
//
// Milestone 1 ships the policy + the Backoff helper; the goroutine state
// machine that drives them lands with the media milestone (it has no
// payload to reconnect for until then).
const (
	ResendInterval    = 1200 * time.Millisecond
	ResendMax         = 12
	DisconnectedGrace = 45 * time.Second
	BackoffInitial    = 2 * time.Second
	BackoffMax        = 60 * time.Second
	GatheringTimeout  = 2500 * time.Millisecond // non-trickle gather cap (reference: 2.5s)
)

// Backoff is the exponential reconnect delay sequence (2s → ×2 → 60s cap).
type Backoff struct {
	delay time.Duration
}

// NextDelay returns the next delay and advances the sequence.
func (b *Backoff) NextDelay() time.Duration {
	if b.delay == 0 {
		b.delay = BackoffInitial
		return b.delay
	}
	b.delay *= 2
	if b.delay > BackoffMax {
		b.delay = BackoffMax
	}
	return b.delay
}

// Reset restarts the sequence at BackoffInitial.
func (b *Backoff) Reset() { b.delay = 0 }
