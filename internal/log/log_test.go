package log

import (
	"strings"
	"testing"
	"time"
)

// TestDebugfEvery: a poll-repeated debug line logs the first time its key is seen,
// is suppressed within the interval, logs again after it, and keys are independent.
func TestDebugfEvery(t *testing.T) {
	Init("test:every", false)
	// The ring buffer and everyLast are package globals: reset this test's
	// keys and count relative to a baseline so -count=N reruns stay valid.
	everyMu.Lock()
	for _, k := range []string{"k1", "k2", "k3"} {
		delete(everyLast, k)
	}
	everyMu.Unlock()
	raw := func(msg string) int {
		n := 0
		for _, l := range Tail(1000) {
			if strings.Contains(l, msg) {
				n++
			}
		}
		return n
	}
	base := map[string]int{}
	for _, m := range []string{"still downloading A", "still downloading B", "disabled namespace"} {
		base[m] = raw(m)
	}
	count := func(msg string) int { return raw(msg) - base[msg] }
	for i := 0; i < 5; i++ {
		DebugfEvery("test:every", "k1", time.Hour, "still downloading A")
		DebugfEvery("test:every", "k2", time.Hour, "still downloading B")
	}
	if a, b := count("still downloading A"), count("still downloading B"); a != 1 || b != 1 {
		t.Fatalf("within the interval: logged A %d and B %d times, want once each", a, b)
	}
	everyMu.Lock()
	everyLast["k1"] = time.Now().Add(-2 * time.Hour) // the interval has passed for k1
	everyMu.Unlock()
	DebugfEvery("test:every", "k1", time.Hour, "still downloading A")
	if a := count("still downloading A"); a != 2 {
		t.Fatalf("after the interval: logged A %d times, want 2", a)
	}
	DebugfEvery("test:off", "k3", time.Hour, "disabled namespace")
	if count("disabled namespace") != 0 {
		t.Fatal("a disabled namespace logged")
	}
}
