package config

// config_test.go covers the issue #29 close-out version seam (the
// build-stamped version), the issue #32 PublishLAN knob (UPCAST_PUBLISH_LAN,
// localhost-only by default), the issue #18 first-run ~/Downloads watch
// gate (UPCAST_WATCH_DOWNLOADS), the UPCAST_PROBE_* probe-responder surface
// (native mobile LAN discovery, default off), and the issue #48 UPnP opt-in
// gate (UPCAST_UPNP, strict opt-in, default off).

import (
	"os"
	"testing"
)

// TestLoadReportsStampedVersion guards the version seam (issue #29 close-out):
// Load() must read the package var that release builds stamp via ldflags
// (-X github.com/DigitalCyberSoft/upcast/internal/config.version=…), never a
// re-hard-coded literal that a stamp could not reach.
func TestLoadReportsStampedVersion(t *testing.T) {
	if got := Load().Version; got != version {
		t.Errorf("Load().Version = %q, want the stamped var %q", got, version)
	}
}

// TestVersionDefaultIsDevPlaceholder: an unstamped build must be visibly dev,
// so an accidental release-from-source is obvious. Releases stamp a real tag
// at link time and must not change this source default (the acceptance gate
// checks exactly that; see scripts/accept.sh).
func TestVersionDefaultIsDevPlaceholder(t *testing.T) {
	if version != "0.1.0-dev" {
		t.Errorf("version = %q, want the dev placeholder default", version)
	}
}

func TestBoolEnv(t *testing.T) {
	cases := []struct {
		val  string
		want bool
	}{
		{"1", true},
		{"true", true},
		{"TRUE", true},
		{" True ", true},
		{"0", false},
		{"false", false},
		{"yes", false}, // deliberate: only 1/true opt in
		{"", false},
	}
	for _, tc := range cases {
		t.Setenv("UPCAST_TEST_BOOL", tc.val)
		if got := boolEnv("UPCAST_TEST_BOOL"); got != tc.want {
			t.Errorf("boolEnv(%q) = %v, want %v", tc.val, got, tc.want)
		}
	}
}

func TestLoadPublishLAN(t *testing.T) {
	// Default: localhost-only.
	t.Setenv("UPCAST_PUBLISH_LAN", "")
	if Load().PublishLAN {
		t.Error("PublishLAN must default to false (localhost-only)")
	}
	// Env opt-in.
	t.Setenv("UPCAST_PUBLISH_LAN", "1")
	if !Load().PublishLAN {
		t.Error("UPCAST_PUBLISH_LAN=1 must set PublishLAN")
	}
	t.Setenv("UPCAST_PUBLISH_LAN", "true")
	if !Load().PublishLAN {
		t.Error("UPCAST_PUBLISH_LAN=true must set PublishLAN")
	}
}

// TestWatchDownloadsEnvGate: the first-run ~/Downloads watch (refs #18) is on
// by default and disabled by UPCAST_WATCH_DOWNLOADS=0; any other value (1,
// "false", blank) keeps the default.
func TestWatchDownloadsEnvGate(t *testing.T) {
	if !Load().WatchDownloadsOnFirstRun {
		t.Fatal("default: WatchDownloadsOnFirstRun must be true")
	}
	t.Setenv("UPCAST_WATCH_DOWNLOADS", "0")
	if Load().WatchDownloadsOnFirstRun {
		t.Fatal("UPCAST_WATCH_DOWNLOADS=0 must disable the first-run Downloads watch")
	}
	t.Setenv("UPCAST_WATCH_DOWNLOADS", "")
	if !Load().WatchDownloadsOnFirstRun {
		t.Fatal("blank UPCAST_WATCH_DOWNLOADS must keep the default (on)")
	}
}

// TestProbeDefaults asserts the probe responder defaults to OFF (current
// behavior unchanged: no UDP sockets) with the app's probe contract
// constants as the enabled defaults.
func TestProbeDefaults(t *testing.T) {
	for _, k := range []string{
		"UPCAST_PROBE_RESPONDER", "UPCAST_PROBE_PORT", "UPCAST_PROBE_GROUP",
		"UPCAST_PROBE_NAME", "UPCAST_PROBE_IP",
	} {
		t.Setenv(k, "")
	}
	cfg := Load()
	if cfg.ProbeResponder {
		t.Fatal("ProbeResponder must default to off")
	}
	if cfg.ProbePort != 5557 {
		t.Fatalf("ProbePort = %d; want 5557", cfg.ProbePort)
	}
	if cfg.ProbeGroup != "238.255.255.250" {
		t.Fatalf("ProbeGroup = %q; want 238.255.255.250", cfg.ProbeGroup)
	}
	if cfg.ProbeName != "" {
		t.Fatalf("ProbeName = %q; want empty (hostname default)", cfg.ProbeName)
	}
	if cfg.ProbeAdvertiseIP != "" {
		t.Fatalf("ProbeAdvertiseIP = %q; want empty (auto-select)", cfg.ProbeAdvertiseIP)
	}
}

// TestProbeEnvOverrides asserts the UPCAST_PROBE_* environment surface.
func TestProbeEnvOverrides(t *testing.T) {
	t.Setenv("UPCAST_PROBE_RESPONDER", "1")
	t.Setenv("UPCAST_PROBE_PORT", "18999")
	t.Setenv("UPCAST_PROBE_GROUP", "239.1.2.3")
	t.Setenv("UPCAST_PROBE_NAME", "living-room")
	t.Setenv("UPCAST_PROBE_IP", "192.168.1.5")
	cfg := Load()
	if !cfg.ProbeResponder {
		t.Fatal("ProbeResponder not enabled by UPCAST_PROBE_RESPONDER=1")
	}
	if cfg.ProbePort != 18999 {
		t.Fatalf("ProbePort = %d; want 18999", cfg.ProbePort)
	}
	if cfg.ProbeGroup != "239.1.2.3" {
		t.Fatalf("ProbeGroup = %q; want 239.1.2.3", cfg.ProbeGroup)
	}
	if cfg.ProbeName != "living-room" {
		t.Fatalf("ProbeName = %q; want living-room", cfg.ProbeName)
	}
	if cfg.ProbeAdvertiseIP != "192.168.1.5" {
		t.Fatalf("ProbeAdvertiseIP = %q; want 192.168.1.5", cfg.ProbeAdvertiseIP)
	}
}

// TestUPnPEnvGating covers the issue-48 opt-in rule: only UPCAST_UPNP=1
// enables the manager; unset and any other value leave it off (the "!= 0"
// default-on idiom deliberately does NOT apply to a public-port feature).
func TestUPnPEnvGating(t *testing.T) {
	// Unset → off, and UPnPSet records that the env var was absent (so the
	// integration layer can fall back to the persisted UPNP_ENABLED setting).
	os.Unsetenv("UPCAST_UPNP")
	os.Unsetenv("UPCAST_UPNP_LEASE")
	cfg := Load()
	if cfg.UPnP {
		t.Error("UPnP must default off (UPCAST_UPNP unset)")
	}
	if cfg.UPnPSet {
		t.Error("UPnPSet must be false when the env var is unset")
	}
	if cfg.UPnPLeaseSeconds != 3600 {
		t.Errorf("lease default = %d, want 3600", cfg.UPnPLeaseSeconds)
	}

	// =1 → on (the only enabling value).
	t.Setenv("UPCAST_UPNP", "1")
	cfg = Load()
	if !cfg.UPnP || !cfg.UPnPSet {
		t.Error("UPCAST_UPNP=1 must enable UPnP")
	}

	// Anything else is off (stricter than the != "0" idiom).
	for _, v := range []string{"0", "true", "yes", "2"} {
		t.Setenv("UPCAST_UPNP", v)
		if cfg := Load(); cfg.UPnP {
			t.Errorf("UPCAST_UPNP=%q must NOT enable UPnP (strict opt-in)", v)
		} else if !cfg.UPnPSet {
			t.Error("UPnPSet must be true when the env var is set (env wins over the setting)")
		}
	}

	// Lease override.
	t.Setenv("UPCAST_UPNP_LEASE", "7200")
	if cfg := Load(); cfg.UPnPLeaseSeconds != 7200 {
		t.Errorf("lease override = %d, want 7200", cfg.UPnPLeaseSeconds)
	}
	// Non-numeric lease falls back to the default (intEnv behavior).
	t.Setenv("UPCAST_UPNP_LEASE", "soon")
	if cfg := Load(); cfg.UPnPLeaseSeconds != 3600 {
		t.Errorf("non-numeric lease = %d, want default 3600", cfg.UPnPLeaseSeconds)
	}
}
