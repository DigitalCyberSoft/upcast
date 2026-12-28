package session

// probe_test.go - wiring test for the LAN multicast probe responder
// (native mobile discovery): the Manager starts it
// only when config enables it (default off), announces the /status computer
// name, and stops it on Close.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/discovery"
	"github.com/DigitalCyberSoft/upcast/internal/discovery/probetest"
	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// freeUDPPort reserves an ephemeral UDP port for the test (mirrors
// freeTCPPort; the responder must never use the live 5557/5556 ports).
func freeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free UDP port: %v", err)
	}
	defer pc.Close()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

// newProbeManager builds a Manager with the probe responder enabled (or
// not, per cfg) and a COMPUTER_NAME setting set, so the name wiring is
// exercised. advertise pins the reply source (config ProbeAdvertiseIP);
// empty keeps the production default (first LAN IPv4).
func newProbeManager(t *testing.T, probe bool, name, advertise string) (*Manager, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cfg := config.Config{
		Version:        "test",
		Port:           freeTCPPort(t),
		CompatPort:     freeTCPPort(t),
		DataDir:        dir,
		FFmpegPath:     "ffmpeg",
		FFprobePath:    "ffprobe",
		CastReceiver:   "CC1AD845",
		ProbeResponder: probe,
		ProbePort:      freeUDPPort(t),
		// Explicit: a bare config.Config (not config.Load) leaves the group
		// empty, and the test used to probe that empty group - i.e. 0.0.0.0,
		// which only Linux treats as "this host" (macOS: no route to host,
		// Windows: address not valid in its context).
		ProbeGroup:       discovery.DefaultProbeGroup,
		ProbeAdvertiseIP: advertise,
	}
	if name != "" {
		if err := st.Settings().Set(keystone.KeyComputerName, name); err != nil {
			t.Fatalf("set computer name: %v", err)
		}
	}
	mgr, err := NewManager(cfg, st, noopReg{})
	if err != nil {
		st.Close()
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		mgr.Close()
		st.Close()
	})
	return mgr, st
}

// probeOnce sends a probe to the group from client and returns the reply
// (or "" on timeout).
func probeOnce(t *testing.T, client *probetest.Client, group string, port int, d time.Duration) string {
	t.Helper()
	client.Send(t, group, port, probetest.Probe)
	got, src := client.Read(t, d)
	if src == nil {
		return ""
	}
	return string(got)
}

// TestManagerProbeDefaultOff asserts the default contract: without the
// config flag, the manager binds no probe socket.
func TestManagerProbeDefaultOff(t *testing.T) {
	mgr, _ := newProbeManager(t, false, "", "")
	if mgr.probe != nil {
		t.Fatal("probe responder started with ProbeResponder=false; want nil")
	}
}

// TestManagerProbeResponder asserts the full wiring: when enabled, the
// manager's responder answers probes on the configured port, announces the
// /status computer name, and stops answering after Close.
func TestManagerProbeResponder(t *testing.T) {
	// The client and the reply source are chosen together so the unicast
	// reply is routable on every OS (see probetest: a LAN-IP reply to a
	// loopback-sourced probe, or vice versa, is refused on Windows).
	client := probetest.NewClient(t, discovery.DefaultProbeGroup)
	mgr, _ := newProbeManager(t, true, "test-pc", client.AdvertiseIP)
	if mgr.probe == nil {
		t.Fatal("probe responder not started with ProbeResponder=true")
	}
	cfg := mgr.cfg
	if cfg.ProbePort == 0 {
		t.Fatal("test used no probe port")
	}

	reply := probeOnce(t, client, cfg.ProbeGroup, cfg.ProbePort, 5*time.Second)
	if reply == "" {
		t.Fatalf("no probeResponse from the manager's responder on %s:%d", cfg.ProbeGroup, cfg.ProbePort)
	}
	if !strings.Contains(reply, "probeResponse") {
		t.Fatalf("reply = %q; want a probeResponse", reply)
	}
	// The announced name must be the /status computer name (consistency
	// between discovery and /status).
	if !strings.Contains(reply, "\"name\":\"test-pc\"") {
		t.Fatalf("reply = %q; want name test-pc", reply)
	}

	// After Close the responder must be gone (no reply).
	mgr.probe.Close()
	if got := probeOnce(t, client, cfg.ProbeGroup, cfg.ProbePort, 500*time.Millisecond); got != "" {
		t.Fatalf("reply %q after Close; want no reply", got)
	}
}

// TestManagerProbeStartErrorSurvives asserts a responder start failure
// (here: a malformed group) degrades gracefully: boot continues, the
// responder is nil, and Close is safe - discovery must never take the
// server down.
func TestManagerProbeStartErrorSurvives(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cfg := config.Config{
		Version:        "test",
		Port:           freeTCPPort(t),
		CompatPort:     freeTCPPort(t),
		DataDir:        dir,
		FFmpegPath:     "ffmpeg",
		FFprobePath:    "ffprobe",
		CastReceiver:   "CC1AD845",
		ProbeResponder: true,
		ProbeGroup:     "not-an-ip", // Start must reject this
	}
	mgr, err := NewManager(cfg, st, noopReg{})
	if err != nil {
		t.Fatalf("NewManager must survive a probe start failure: %v", err)
	}
	if mgr.probe != nil {
		t.Fatal("probe responder unexpectedly started with an invalid group")
	}
	mgr.Close()
	st.Close()
}

// notReadyErr is what joining the probe group returns before the LAN is up
// (seen at boot: "setsockopt: no such device"), wrapped as discovery.Start
// wraps it.
func notReadyErr() error {
	return fmt.Errorf("discovery: join probe group: %w",
		&net.OpError{Op: "listen", Net: "udp4", Err: errors.New("setsockopt: no such device")})
}

// fastProbeRetry shortens the retry schedule and swaps the start function for
// the test, restoring both afterwards.
func fastProbeRetry(t *testing.T, start func(context.Context, discovery.ProbeConfig) (*discovery.ProbeResponder, error)) {
	t.Helper()
	first, max, orig := probeRetryFirst, probeRetryMax, probeStart
	probeRetryFirst, probeRetryMax, probeStart = 10*time.Millisecond, 40*time.Millisecond, start
	t.Cleanup(func() { probeRetryFirst, probeRetryMax, probeStart = first, max, orig })
}

// TestManagerProbeRetriesUntilNetworkUp: a responder that cannot join the
// group because the network is not up yet (the boot race) is retried until
// the join succeeds, instead of leaving the server undiscoverable.
func TestManagerProbeRetriesUntilNetworkUp(t *testing.T) {
	var calls atomic.Int32
	fastProbeRetry(t, func(ctx context.Context, pc discovery.ProbeConfig) (*discovery.ProbeResponder, error) {
		if calls.Add(1) <= 2 {
			return nil, notReadyErr()
		}
		return discovery.Start(ctx, pc)
	})
	mgr, _ := newProbeManager(t, true, "retry-pc", "")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		up := mgr.probe != nil
		mgr.mu.Unlock()
		if up {
			if n := calls.Load(); n != 3 {
				t.Fatalf("responder up after %d start attempts; want 3 (two network failures, then success)", n)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("probe responder never started after %d attempts", calls.Load())
}

// TestManagerProbeRetryStopsOnClose: Close ends a pending retry, so a server
// shut down while offline leaves no goroutine starting a responder later.
func TestManagerProbeRetryStopsOnClose(t *testing.T) {
	var calls atomic.Int32
	fastProbeRetry(t, func(context.Context, discovery.ProbeConfig) (*discovery.ProbeResponder, error) {
		calls.Add(1)
		return nil, notReadyErr()
	})
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	cfg := config.Config{
		Version:        "test",
		Port:           freeTCPPort(t),
		CompatPort:     freeTCPPort(t),
		DataDir:        dir,
		FFmpegPath:     "ffmpeg",
		FFprobePath:    "ffprobe",
		CastReceiver:   "CC1AD845",
		ProbeResponder: true,
		ProbePort:      freeUDPPort(t),
	}
	mgr, err := NewManager(cfg, st, noopReg{})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	for calls.Load() < 3 { // the retry loop is running
		time.Sleep(5 * time.Millisecond)
	}
	mgr.Close()
	after := calls.Load()
	time.Sleep(200 * time.Millisecond) // five times the capped retry interval
	if n := calls.Load(); n != after {
		t.Fatalf("start attempts went from %d to %d after Close; the retry must stop", after, n)
	}
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	if mgr.probe != nil {
		t.Fatal("probe responder set after Close")
	}
}
