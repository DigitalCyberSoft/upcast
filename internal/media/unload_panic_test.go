package media

// unload_panic_test.go guards the "close of closed channel" server crash: the
// unload BUSY-retry installed a one-shot OnReady wait-hook that was never
// swapped back out and whose close was unguarded, so a later READY (the retry's
// own setBusy(false), or any subsequent readiness) re-entered the closure and
// closed an already-closed channel -- panicking the whole process mid-unload
// and orphaning the transcode ffmpeg. The fix swaps the hook out after the wait
// (under the controller lock) and guards the close with sync.Once.

import (
	"testing"
	"time"
)

// TestUnloadWithRetry_LaterReadyDoesNotPanic drives the BUSY-retry path (first
// UnloadMedia reports BUSY, so the wait-hook is installed) and then fires READY
// again after the unload has returned. With the bug this second READY panics
// with "close of closed channel"; with the fix it is a safe no-op.
func TestUnloadWithRetry_LaterReadyDoesNotPanic(t *testing.T) {
	pc, _ := newTestPC()
	loader := NewLoader("s-unload", pc, 5557)

	hookInstalled := func() bool {
		pc.mu.Lock()
		defer pc.mu.Unlock()
		return pc.OnReady != nil
	}

	// Make the first UnloadMedia report BUSY (source is nil, so the retry then
	// completes immediately once busy clears). This forces the wait-hook path.
	pc.setBusy(true)

	done := make(chan error, 1)
	go func() { done <- loader.unloadWithRetry() }()

	// Wait until the wait-hook is actually installed before clearing busy, so the
	// retry path is genuinely exercised (not skipped by clearing busy too early).
	deadline := time.Now().Add(2 * time.Second)
	for !hookInstalled() {
		if time.Now().After(deadline) {
			t.Fatal("unloadWithRetry never installed the READY wait-hook")
		}
		time.Sleep(time.Millisecond)
	}

	// Controller becomes READY: fires the hook once, unblocks + clears busy so
	// the retried unload (nil source) returns.
	pc.setBusy(false)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unloadWithRetry returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unloadWithRetry did not return after READY")
	}

	// Later READY events from normal operation must be safe no-ops, not a
	// double-close panic on a stale hook.
	pc.setBusy(false)
	pc.setBusy(true)
	pc.setBusy(false)
}
