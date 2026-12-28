package opensubtitles

import (
	"sync"
	"time"
)

// fixedWindowLimiter is the client-side throttle Jellyfin's OpenSubtitles
// plugin fronts every HTTP call with (ClientSideRateLimiter.cs:14-22): a fixed
// window that admits at most rps leases per window, so we never exceed the
// provider's published 5 requests/second even under a burst of concurrent
// searches. On a full window the caller waits until the window rolls over
// (bounded by the window length) rather than being rejected - a client-side
// throttle, not a hard failure.
type fixedWindowLimiter struct {
	mu       sync.Mutex
	rps      int
	window   time.Duration
	count    int
	winStart time.Time
	now      func() time.Time // injectable for tests
	sleep    func(time.Duration)
}

// newFixedWindowLimiter builds a limiter admitting rps leases per second.
func newFixedWindowLimiter(rps int) *fixedWindowLimiter {
	if rps <= 0 {
		rps = 5
	}
	return &fixedWindowLimiter{
		rps:    rps,
		window: time.Second,
		now:    time.Now,
		sleep:  time.Sleep,
	}
}

// wait blocks until a lease is available in the current window, then records
// it. It returns the duration it waited (0 when it did not block) so callers /
// tests can observe throttling.
func (l *fixedWindowLimiter) wait() time.Duration {
	l.mu.Lock()
	now := l.now()
	if l.winStart.IsZero() || now.Sub(l.winStart) >= l.window {
		l.winStart = now
		l.count = 0
	}
	if l.count < l.rps {
		l.count++
		l.mu.Unlock()
		return 0
	}
	// Window is full: sleep until it rolls over, then take the first lease of
	// the new window.
	delay := l.window - now.Sub(l.winStart)
	l.mu.Unlock()
	if delay > 0 {
		l.sleep(delay)
	}
	l.mu.Lock()
	l.winStart = l.now()
	l.count = 1
	l.mu.Unlock()
	return delay
}
