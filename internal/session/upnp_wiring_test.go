package session

// upnp_wiring_test.go covers the issue-48 integration seam: the UPnP
// port-map manager is constructed and started exactly when enabled (env or
// persisted setting), AutoPair is forced off on the public port, the
// keystone /status hook is wired, and Close tears the map down first.

import (
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/store"
	"github.com/DigitalCyberSoft/upcast/internal/upnp"
)

// stubUpnpManager records the lifecycle without any SSDP traffic.
type stubUpnpManager struct {
	started  bool
	closed   bool
	opts     upnp.Options
	statusFn func() upnp.RemoteAccessStatus
}

func (s *stubUpnpManager) Start() { s.started = true }
func (s *stubUpnpManager) Close() { s.closed = true }
func (s *stubUpnpManager) Status() upnp.RemoteAccessStatus {
	if s.statusFn != nil {
		return s.statusFn()
	}
	return upnp.RemoteAccessStatus{State: upnp.StateMapped, PublicURL: "http://8.8.8.8:5557"}
}

// withStubUpnp swaps the package constructor for the duration of the test.
func withStubUpnp(t *testing.T, s *stubUpnpManager) {
	t.Helper()
	orig := newUpnpManager
	newUpnpManager = func(opts upnp.Options) upnpManager {
		s.opts = opts
		return s
	}
	t.Cleanup(func() { newUpnpManager = orig })
}

func TestUPnPManagerEnabled(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	t.Run("env wins when set", func(t *testing.T) {
		t.Setenv("UPCAST_UPNP", "1")
		if !upnpManagerEnabled(config.Config{UPnPSet: true, UPnP: true}, st) {
			t.Fatal("UPCAST_UPNP=1 must enable")
		}
		t.Setenv("UPCAST_UPNP", "0")
		// Env "0" beats a persisted true (env always wins when set).
		if err := st.Settings().Set(store.KeyUPnPEnabled, true); err != nil {
			t.Fatal(err)
		}
		if upnpManagerEnabled(config.Config{UPnPSet: true, UPnP: false}, st) {
			t.Fatal("UPCAST_UPNP=0 must disable even with UPNP_ENABLED=true")
		}
	})

	t.Run("persisted setting when env unset", func(t *testing.T) {
		if err := st.Settings().Set(store.KeyUPnPEnabled, true); err != nil {
			t.Fatal(err)
		}
		if !upnpManagerEnabled(config.Config{}, st) {
			t.Fatal("UPNP_ENABLED=true must enable when the env var is unset")
		}
		if err := st.Settings().Set(store.KeyUPnPEnabled, false); err != nil {
			t.Fatal(err)
		}
		if upnpManagerEnabled(config.Config{}, st) {
			t.Fatal("UPNP_ENABLED=false must disable")
		}
	})
}

func TestNewManagerUPnPWiring(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Off by default: no manager constructed, AutoPair stays true (the
	// existing headless behavior - no behavior change without opting in).
	cfg := config.Config{Version: "test", Port: 5557, CompatPort: 5556, DataDir: dir, CastReceiver: "CC1AD845"}
	mgr, err := NewManager(cfg, st, noopReg{})
	if err != nil {
		t.Fatal(err)
	}
	if mgr.upnp != nil {
		t.Fatal("UPnP manager must not be constructed when disabled")
	}
	if !mgr.ks.AutoPair {
		t.Error("AutoPair must stay true with UPnP off (existing behavior)")
	}
	if mgr.ks.RemoteAccess != nil {
		t.Error("RemoteAccess hook must stay nil with UPnP off")
	}
	mgr.Close()

	// On via env: manager constructed + started, AutoPair forced off (a
	// public port must not auto-pair strangers), hook wired, Close tears
	// down first.
	stub := &stubUpnpManager{}
	withStubUpnp(t, stub)
	cfg.UPnPSet = true
	cfg.UPnP = true
	cfg.UPnPLeaseSeconds = 7200
	mgr, err = NewManager(cfg, st, noopReg{})
	if err != nil {
		t.Fatal(err)
	}
	if !stub.started {
		t.Error("UPnP manager must be started when enabled")
	}
	if stub.opts.Port != 5557 || stub.opts.LeaseSeconds != 7200 {
		t.Errorf("manager options = %+v, want Port 5557, lease 7200", stub.opts)
	}
	if mgr.ks.AutoPair {
		t.Error("AutoPair must be false when UPnP is enabled (public exposure)")
	}
	if mgr.ks.RemoteAccess == nil {
		t.Fatal("RemoteAccess hook must be wired to the upnp manager")
	}
	ra := mgr.ks.RemoteAccess()
	if ra.State != upnp.StateMapped || ra.PublicURL != "http://8.8.8.8:5557" {
		t.Errorf("hook snapshot = %+v", ra)
	}
	mgr.Close()
	if !stub.closed {
		t.Error("Manager.Close must close the UPnP manager (map teardown on shutdown)")
	}

	// On via the persisted setting (env unset).
	stub2 := &stubUpnpManager{}
	withStubUpnp(t, stub2)
	if err := st.Settings().Set(store.KeyUPnPEnabled, true); err != nil {
		t.Fatal(err)
	}
	cfg2 := config.Config{Version: "test", Port: 5557, CompatPort: 5556, DataDir: dir, CastReceiver: "CC1AD845"}
	mgr, err = NewManager(cfg2, st, noopReg{})
	if err != nil {
		t.Fatal(err)
	}
	if !stub2.started || mgr.ks.AutoPair {
		t.Errorf("persisted setting must enable the manager and force AutoPair off (started=%v)", stub2.started)
	}
	if mgr.ks.RemoteAccess == nil {
		t.Error("hook must be wired for the persisted-setting path too")
	}
	mgr.Close()
	if !stub2.closed {
		t.Error("Close must tear down for the persisted-setting path")
	}
}
