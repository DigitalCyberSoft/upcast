package session

import (
	"strings"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/fs"
)

// TestReachabilityWatchdogNoFetch: a LOAD whose media is never fetched (and
// which never reaches PLAYING) trips the diagnostic and emits it with a help
// URL - the firewall/Local-Network block turned into an actionable signal.
func TestReachabilityWatchdogNoFetch(t *testing.T) {
	emitted := make(chan [2]string, 1)
	wd := newReachabilityWatchdog(
		func() bool { return false }, // media handler never hit
		func() bool { return false }, // receiver never PLAYING
		func(msg, url string) {
			select {
			case emitted <- [2]string{msg, url}:
			default:
			}
		},
	)
	wd.timeout = 20 * time.Millisecond
	wd.arm()

	if msg, _ := wd.diagnostic(); msg != "" {
		t.Fatalf("diagnostic set before the window elapsed: %q", msg)
	}

	select {
	case got := <-emitted:
		if got[0] == "" {
			t.Fatal("watchdog emitted an empty diagnostic message")
		}
		if got[1] == "" {
			t.Fatal("watchdog emitted a diagnostic with no help URL")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watchdog never fired for an unreachable load")
	}

	msg, url := wd.diagnostic()
	if msg == "" || url == "" {
		t.Fatalf("diagnostic()/url empty after fire: msg=%q url=%q", msg, url)
	}
}

// TestReachabilityWatchdogFetched: when the media handler is hit the watchdog
// is disarmed and no diagnostic is raised, even past the original window - no
// false positive on a working (or slow-but-working) network.
func TestReachabilityWatchdogFetched(t *testing.T) {
	wd := newReachabilityWatchdog(
		func() bool { return true }, // the receiver fetched the media
		func() bool { return false },
		func(msg, url string) { t.Errorf("onDiag fired for a healthy load: %q", msg) },
	)
	wd.timeout = 20 * time.Millisecond
	wd.arm()
	wd.disarm() // the OnMediaFetch wiring disarms once the handler is hit

	time.Sleep(120 * time.Millisecond) // well past the original window
	if msg, _ := wd.diagnostic(); msg != "" {
		t.Fatalf("diagnostic set on a fetched load: %q", msg)
	}
}

// TestReachabilityWatchdogPlayingNoDiag: reaching PLAYING (even without an
// observed fetch, e.g. the first status arrives late) suppresses the
// diagnostic when the window elapses.
func TestReachabilityWatchdogPlayingNoDiag(t *testing.T) {
	wd := newReachabilityWatchdog(
		func() bool { return false },
		func() bool { return true }, // receiver reports PLAYING
		func(msg, url string) { t.Errorf("onDiag fired while PLAYING: %q", msg) },
	)
	wd.timeout = 20 * time.Millisecond
	wd.arm()

	time.Sleep(120 * time.Millisecond)
	if msg, _ := wd.diagnostic(); msg != "" {
		t.Fatalf("diagnostic set while the receiver was PLAYING: %q", msg)
	}
}

// TestReachabilityMessageWindowsHint: on Windows, when the boot-time firewall
// self-heal could not add the rule (needs elevation or failed), the diagnostic
// appends the one-step fix hint while keeping the base message (with its
// 5556-5557 instruction) as the fallback; every other self-heal state keeps
// the plain message.
func TestReachabilityMessageWindowsHint(t *testing.T) {
	if msg := reachabilityMessageFor(fs.FirewallUnsupported); msg != reachabilityMessage {
		t.Fatalf("non-Windows state changed the diagnostic: %q", msg)
	}
	if msg := reachabilityMessageFor(fs.FirewallPresent); msg != reachabilityMessage {
		t.Fatalf("healthy self-heal state changed the diagnostic: %q", msg)
	}
	for _, st := range []fs.FirewallState{fs.FirewallNeedsElevation, fs.FirewallFailed} {
		msg := reachabilityMessageFor(st)
		if !strings.HasPrefix(msg, reachabilityMessage) {
			t.Fatalf("windows hint dropped the base message (state %s): %q", st, msg)
		}
		if !strings.Contains(msg, "administrator") {
			t.Fatalf("windows hint lacks the elevated-fix pointer (state %s): %q", st, msg)
		}
		if !strings.Contains(msg, "5556-5557") {
			t.Fatalf("windows hint dropped the port instruction (state %s): %q", st, msg)
		}
	}
}
