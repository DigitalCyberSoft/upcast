package session

// reachability.go implements the cast-reachability watchdog: it turns the
// silent "TV can't reach this desktop" firewall/Local-Network hang into an
// actionable /status diagnostic and castError event.
//
// Cast is pull-based: after the desktop sends a LOAD, the TV opens an *inbound*
// HTTP connection back to the desktop to fetch the media URL. If that inbound
// path is blocked (host firewall, antivirus, or the macOS Local Network
// permission) the LOAD still "succeeds" but the media handler is never hit and
// the receiver sits in BUFFERING forever - today, silently. Because the
// desktop IS the media server, "LOAD sent but no media fetch arrived (and the
// receiver never reached PLAYING) within a short window" is a reliable signal
// that the TV can't reach us. A desktop self-probe would only exercise
// loopback and wrongly pass, so we instrument the real media handler instead.

import (
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/fs"
	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// reachabilityHelpURL points the user at firewall / Local-Network help. The
// project's issue tracker is the support surface (the old Videostream support
// domain is a placeholder for Upcast). The concrete per-OS steps live in the
// message; per-OS deep links belong with the packaging work in #7 (macOS
// Local Network permission) / #8 (Windows firewall) once those land.
const reachabilityHelpURL = "https://github.com/DigitalCyberSoft/upcast/issues"

// reachabilityMessage names both the cause and the fix. Ports are 5556-5557
// (the current pair; older Videostream docs' 5558 is stale).
const reachabilityMessage = "The TV loaded the media but never started playing it. " +
	"The most common cause is a codec the TV's cast player can't decode (it drops " +
	"the stream before fetching the video); Upcast transcodes incompatible codecs, " +
	"so retrying usually fixes it. Less often, a firewall, antivirus, or (on macOS) " +
	"Local Network permission is blocking the TV from reaching this computer on TCP " +
	"ports 5556-5557 - but if your phone or browser can reach this computer, the " +
	"codec is the likely cause."

// windowsReachabilityHint is appended to the diagnostic on Windows when the
// boot-time firewall self-heal (fs.EnsureCastFirewallRule) could not add the
// rule itself because it needs administrator rights. It points at the one-step
// elevated fix instead of raw netsh text - the installer re-run or a single
// run-as-administrator start, which re-triggers the self-heal elevated - and
// keeps the manual fallback (exact commands in docs/INSTALL-windows.md).
const windowsReachabilityHint = " On Windows, Upcast tried to add its firewall " +
	"rule (inbound TCP 5556-5557, private networks) automatically but needs " +
	"administrator rights: run the Upcast installer once, or start Upcast as " +
	"administrator once - the rule is then added automatically. The manual " +
	"netsh command is in the Upcast Windows install guide."

// reachabilityMessageFor picks the watchdog diagnostic for the current
// firewall self-heal state. On Windows, when the boot-time self-heal could not
// add the rule (elevation required, or failed), the Windows fix hint is
// appended; the base message (and the 5556-5557 instruction) is always kept as
// fallback. On other platforms the self-heal state is FirewallUnsupported and
// the message stays generic.
func reachabilityMessageFor(st fs.FirewallState) string {
	if st == fs.FirewallNeedsElevation || st == fs.FirewallFailed {
		return reachabilityMessage + windowsReachabilityHint
	}
	return reachabilityMessage
}

// defaultReachabilityTimeout is how long after a LOAD the watchdog waits for
// the TV to fetch the media (or reach PLAYING) before concluding it can't. ~9s
// is long enough that a slow-but-working network never trips it, short enough
// to turn a silent hang into a prompt error.
const defaultReachabilityTimeout = 9 * time.Second

// reachabilityWatchdog is armed on each cast LOAD and disarmed the moment the
// media handler is hit or the receiver reaches PLAYING. It is self-contained
// (its inputs are injected funcs) so it can be unit-tested without the full
// cast/session stack.
type reachabilityWatchdog struct {
	timeout time.Duration
	fetched func() bool           // has the media handler been hit since arm?
	playing func() bool           // is the receiver PLAYING?
	onDiag  func(msg, url string) // emit the diagnostic to clients (castError)

	mu    sync.Mutex
	timer *time.Timer
	gen   int // bumped on every arm/disarm to invalidate in-flight timers
	diag  string
}

func newReachabilityWatchdog(fetched, playing func() bool, onDiag func(msg, url string)) *reachabilityWatchdog {
	return &reachabilityWatchdog{
		timeout: defaultReachabilityTimeout,
		fetched: fetched,
		playing: playing,
		onDiag:  onDiag,
	}
}

// arm (re)starts the watchdog for a freshly issued cast LOAD, clearing any
// prior diagnostic. If the window elapses with no media fetch and the receiver
// not PLAYING, the diagnostic is recorded and onDiag fires.
func (w *reachabilityWatchdog) arm() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.timer != nil {
		w.timer.Stop()
	}
	w.gen++
	gen := w.gen
	w.diag = ""
	w.timer = time.AfterFunc(w.timeout, func() { w.fire(gen) })
	w.mu.Unlock()
}

// disarm stops the watchdog and clears any diagnostic - the happy path: the
// media handler was hit, the receiver reached PLAYING, or playback ended. Safe
// to call repeatedly.
func (w *reachabilityWatchdog) disarm() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.gen++
	w.diag = ""
	w.mu.Unlock()
}

func (w *reachabilityWatchdog) fire(gen int) {
	// A late fetch or a race with PLAYING still counts as reachable.
	if w.fetched() || w.playing() {
		return
	}
	w.mu.Lock()
	if gen != w.gen { // disarmed or re-armed since this timer was scheduled
		w.mu.Unlock()
		return
	}
	msg := reachabilityMessageFor(fs.FirewallSelfHealState())
	w.diag = msg
	timeout := w.timeout
	w.mu.Unlock()
	log.Infof(ns, "cast reachability watchdog: the TV never fetched the media within %s - likely an inbound firewall / Local Network block", timeout)
	if w.onDiag != nil {
		w.onDiag(msg, reachabilityHelpURL)
	}
}

// diagnostic returns the current reachability message and help URL, or
// ("", "") when healthy. Surfaced additively on /status.
func (w *reachabilityWatchdog) diagnostic() (string, string) {
	if w == nil {
		return "", ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.diag == "" {
		return "", ""
	}
	return w.diag, reachabilityHelpURL
}
