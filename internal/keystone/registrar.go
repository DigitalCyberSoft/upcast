package keystone

import "time"

// noRegistry is the default registry of server addresses: there is none. The original app
// reported them to its maker; this server tells nobody.
type noRegistry struct{}

func (noRegistry) Register([]string) error { return nil }

// defaultRetryDelay implements the failure backoff: 5s, 10s, 20s, ... capped
// at 10 minutes.
func defaultRetryDelay(attempt int) time.Duration {
	const base = 5 * time.Second
	const cap = 10 * time.Minute
	delay := base
	for i := 0; i < attempt && delay < cap; i++ {
		delay *= 2
	}
	if delay > cap {
		delay = cap
	}
	return delay
}
