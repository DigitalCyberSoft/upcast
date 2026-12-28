package session_test

// startkeystone_test.go: the boot-split contract (refs #1) - building the
// manager must not register with the discovery registry, and the first-boot
// registration fires only once StartKeystone() is called (the server main
// calls it after the HTTP listeners bind, so the ~10s registry timeout can
// never delay startup on an offline or firewalled box).

import (
	"sync"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/session"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// countingReg is a keystone.RegistrationClient that records every call.
type countingReg struct {
	mu    sync.Mutex
	calls int
}

func (r *countingReg) Register([]string) error {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return nil
}

func (r *countingReg) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func TestManagerConstructionDoesNotRegisterAndStartKeystoneDoes(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := config.Config{
		Version:      "test",
		Port:         freePort(t),
		CompatPort:   freePort(t),
		DataDir:      dir,
		FFmpegPath:   "ffmpeg",
		FFprobePath:  "ffprobe",
		CastReceiver: "CC1AD845",
	}

	reg := &countingReg{}
	mgr, err := session.NewManager(cfg, st, reg)
	if err != nil {
		t.Fatalf("session.NewManager: %v", err)
	}
	t.Cleanup(mgr.Close)

	// Offline/firewalled boot: constructing the manager must not touch the
	// registry (that POST is what stalled startup ~8s).
	if got := reg.count(); got != 0 {
		t.Fatalf("NewManager triggered %d registration(s), want 0 (deferred to StartKeystone)", got)
	}

	// The deployed main calls StartKeystone() after the HTTP listeners bind;
	// the first-boot registration then fires (asynchronously) behind it.
	mgr.StartKeystone()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if reg.count() >= 1 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the StartKeystone() boot registration")
}
