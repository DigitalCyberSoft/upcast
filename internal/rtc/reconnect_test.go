package rtc

import (
	"testing"
	"time"
)

func TestBackoffSequence(t *testing.T) {
	b := &Backoff{}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if got := b.NextDelay(); got != w {
			t.Fatalf("delay %d = %v, want %v", i, got, w)
		}
	}
}

func TestBackoffReset(t *testing.T) {
	b := &Backoff{}
	b.NextDelay()
	b.NextDelay()
	b.Reset()
	if got := b.NextDelay(); got != BackoffInitial {
		t.Fatalf("after reset = %v, want %v", got, BackoffInitial)
	}
}

// The adopted reference constants (eduke32 peer.ts:31-54) are load-bearing
// wire behavior - pin them so a refactor can't silently drift the machine.
func TestReconnectionConstantsPinned(t *testing.T) {
	if ResendInterval != 1200*time.Millisecond {
		t.Fatalf("ResendInterval = %v", ResendInterval)
	}
	if ResendMax != 12 {
		t.Fatalf("ResendMax = %d", ResendMax)
	}
	if DisconnectedGrace != 45*time.Second {
		t.Fatalf("DisconnectedGrace = %v", DisconnectedGrace)
	}
	if BackoffInitial != 2*time.Second {
		t.Fatalf("BackoffInitial = %v", BackoffInitial)
	}
	if BackoffMax != 60*time.Second {
		t.Fatalf("BackoffMax = %v", BackoffMax)
	}
	if GatheringTimeout != 2500*time.Millisecond {
		t.Fatalf("GatheringTimeout = %v", GatheringTimeout)
	}
}
