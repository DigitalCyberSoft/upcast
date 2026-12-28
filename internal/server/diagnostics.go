package server

// diagnostics.go builds the upcast "Report a problem" bundle (issue #108): a
// single, self-contained, human-readable text report the PWA and the desktop
// download and attach to a GitHub issue.
//
// Endpoint: GET /diagnostics (also HEAD). Tier: TierRead (tiers.go) - the
// payload is redacted, so it is reachable from loopback always and from a
// published-LAN / Tailscale caller, exactly like /status and the PWA that
// fetches it. It never reaches a plain-LAN caller on a localhost-only box.
//
// Redaction (never emit, then scrub): secret VALUES are never printed - the
// bundle reports booleans/counts instead (TMDB key "[configured]", "N auth
// keys") - and, as a backstop against a secret that leaked into a log line, the
// whole assembled text has every value in DiagnosticsData.RedactValues replaced
// with "[redacted]" before it is written. Building the bundle makes no outbound
// call, so it works headless and offline.

import (
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/encoder"
)

// processStart stamps (approximately) process start, so the bundle can report
// uptime without any wiring. Package init runs once per process.
var processStart = time.Now()

// redactedMarker is what every secret value is replaced with in the bundle.
const redactedMarker = "[redacted]"

// DiagCastDevice is one discovered cast receiver in the bundle (name/model/
// address) - the redaction-safe shape of keystone.CastDevice.
type DiagCastDevice struct {
	Name    string
	Address string
	Model   string
}

// DiagRecentItem is one recently-watched entry (basename + percent complete).
type DiagRecentItem struct {
	Name    string
	Percent int
}

// DiagnosticsData is the live server state the integration layer (the session
// manager) supplies to the /diagnostics bundle. Everything here is non-secret;
// the exact secret strings that must be scrubbed from the WHOLE bundle (the log
// tail included) ride in RedactValues, and secret presence is reported as a
// boolean/count only.
type DiagnosticsData struct {
	// Build / host.
	Version      string
	ComputerName string
	DataDir      string
	FFmpegPath   string
	FFprobePath  string

	// Listen surface.
	Port       int
	CompatPort int
	LocalIPs   []string

	// Access mode / features (booleans and counts - never secret values).
	PublishLAN        bool
	MetadataEnabled   bool
	TMDBKeyConfigured bool
	WebRTCEnabled     bool
	UPnPEnabled       bool
	TorrentEnabled    bool
	AuthKeyCount      int
	WebRTCPubkeyCount int

	// Library / scan summary.
	Scanning       bool
	LastSyncUnixMs int64
	MediaFileCount int64
	WatchedRoots   []string
	RecentWatched  []DiagRecentItem

	// Cast.
	CastDevices       []DiagCastDevice
	CastDiscoverError string
	CastDiagnostic    string
	CastDiagnosticURL string

	// Now playing / session.
	SessionID        string
	DesktopConnected bool
	Playing          bool
	NowPlayingTitle  string
	NowPlayingPath   string
	CurrentTime      float64
	Duration         float64

	// RedactValues are exact secret strings scrubbed from the whole bundle
	// (belt-and-suspenders behind never-emitting them). Empty/short values are
	// ignored so scrubbing can never blank out ordinary text.
	RedactValues []string
}

// diagReport is everything the renderer needs: the provider data plus the
// runtime + request-derived facts the server package gathers itself. Kept as a
// plain struct so renderDiagnostics is a pure, fully testable function.
type diagReport struct {
	Data DiagnosticsData

	Now        time.Time
	Uptime     time.Duration
	GOOS       string
	GOARCH     string
	GoVersion  string
	NumCPU     int
	Goroutines int

	Encoder encoder.Capability

	EnforceAccess bool
	CallerIP      string
	CallerClass   string
	CallerManage  bool // may this caller reach folder-management (T2)?

	ClientCaps   *clientCapsRequest // nil when this client posted no /client-caps
	LogTail      []string
	RecentErrors []string
}

// handleDiagnostics serves GET/HEAD /diagnostics: the self-contained upcast
// diagnostics bundle as a downloadable text attachment.
func (a *App) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	rep := diagReport{
		Now:           time.Now(),
		Uptime:        time.Since(processStart),
		GOOS:          runtime.GOOS,
		GOARCH:        runtime.GOARCH,
		GoVersion:     runtime.Version(),
		NumCPU:        runtime.NumCPU(),
		Goroutines:    runtime.NumGoroutine(),
		Encoder:       encoder.Cached(),
		EnforceAccess: a.EnforceAccess,
		LogTail:       log.Tail(300),
		RecentErrors:  log.RecentErrors(50),
	}
	if a.Diagnostics != nil {
		rep.Data = a.Diagnostics()
	}
	rep.CallerIP, rep.CallerClass = a.callerClass(r)
	rep.CallerManage = a.allowTier(TierManage, r)
	if caps, ok := a.lookupCaps(r); ok {
		rep.ClientCaps = &caps
	}

	body := renderDiagnostics(rep)

	filename := "upcast-diagnostics-" + rep.Now.UTC().Format("20060102-150405") + ".txt"
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Write([]byte(body)) //nolint:errcheck
}

// callerClass classifies the requesting peer for the bundle: its address plus a
// human label (loopback / Tailscale / LAN-or-other). Uses the same seam the
// access gate uses (callerIP), never X-Forwarded-For.
func (a *App) callerClass(r *http.Request) (addr, class string) {
	ip, ok := a.callerIP(r)
	if !ok {
		return "unknown", "unclassified"
	}
	switch {
	case ip.IsLoopback():
		return ip.String(), "loopback (this machine)"
	case isTailscale(ip):
		return ip.String(), "Tailscale (100.64.0.0/10)"
	default:
		return ip.String(), "LAN / other"
	}
}

// renderDiagnostics assembles the bundle text and then scrubs every configured
// secret value from the whole result. Pure function of rep - no I/O - so the
// redaction and section contract are unit-testable.
func renderDiagnostics(rep diagReport) string {
	d := rep.Data
	var b strings.Builder
	line := func(format string, args ...interface{}) {
		fmt.Fprintf(&b, format+"\n", args...)
	}
	section := func(title string) {
		b.WriteString("\n== " + title + " ==\n")
	}

	line("UPCAST DIAGNOSTICS")
	line("Generated: %s", rep.Now.UTC().Format(time.RFC3339))
	line("This bundle is safe to share: API keys, auth keys and tokens are redacted.")

	section("upcast")
	line("Version:        %s", orNA(d.Version))
	line("Computer name:  %s", orNA(d.ComputerName))
	line("OS / arch:      %s/%s", rep.GOOS, rep.GOARCH)
	line("Go runtime:     %s", rep.GoVersion)
	line("Uptime:         %s", rep.Uptime.Round(time.Second))
	line("CPUs:           %d", rep.NumCPU)
	line("Goroutines:     %d", rep.Goroutines)
	line("Data dir:       %s", orNA(d.DataDir))

	section("Access / network")
	line("Main port:      %s", portStr(d.Port))
	line("Compat port:    %s", portStr(d.CompatPort))
	if d.PublishLAN {
		line("Access mode:    LAN published (loopback + LAN + Tailscale reach the UI/API)")
	} else {
		line("Access mode:    localhost-only (LAN callers are refused; Tailscale is trusted)")
	}
	line("Gate enforced:  %t", rep.EnforceAccess)
	line("This request:   %s - %s", rep.CallerIP, rep.CallerClass)
	line("  can manage folders (T2): %t", rep.CallerManage)
	if len(d.LocalIPs) > 0 {
		line("Local IPv4:     %s", strings.Join(d.LocalIPs, ", "))
	}

	section("Transcode capability")
	line("ffmpeg path:    %s", orNA(d.FFmpegPath))
	line("ffprobe path:   %s", orNA(d.FFprobePath))
	line("ffmpeg version: %s", orNA(rep.Encoder.FFmpegVersion))
	line("Encoder ready:  %t", rep.Encoder.Available)
	line("Encoder tier:   %s", orNA(string(rep.Encoder.Tier)))
	line("Preferred H264: %s", orNA(rep.Encoder.PreferredH264Encoder))
	if len(rep.Encoder.HWAccels) > 0 {
		line("HW accels:      %s", strings.Join(rep.Encoder.HWAccels, ", "))
	}
	if len(rep.Encoder.VideoEncoders) > 0 {
		line("Video encoders: %s", strings.Join(clip(rep.Encoder.VideoEncoders, 24), ", "))
	}
	if rep.Encoder.Error != "" {
		line("Encoder error:  %s", rep.Encoder.Error)
	}

	section("Cast devices")
	if d.CastDiscoverError != "" {
		line("Discovery error: %s", d.CastDiscoverError)
	}
	if len(d.CastDevices) == 0 {
		line("(none discovered)")
	} else {
		line("Discovered %d:", len(d.CastDevices))
		for _, dev := range d.CastDevices {
			model := dev.Model
			if model == "" {
				model = "unknown model"
			}
			line("  - %s (%s) @ %s", orNA(dev.Name), model, orNA(dev.Address))
		}
	}
	if d.CastDiagnostic != "" {
		line("Last cast diagnostic: %s", d.CastDiagnostic)
		if d.CastDiagnosticURL != "" {
			line("  help: %s", d.CastDiagnosticURL)
		}
	} else {
		line("Last cast diagnostic: none")
	}

	section("Library")
	line("Scanning now:   %t", d.Scanning)
	line("Last sync:      %s", unixMS(d.LastSyncUnixMs))
	line("Media files:    %d (from the last scan)", d.MediaFileCount)
	if len(d.WatchedRoots) == 0 {
		line("Watched roots:  (none)")
	} else {
		line("Watched roots:")
		for _, root := range d.WatchedRoots {
			line("  - %s", root)
		}
	}
	if len(d.RecentWatched) == 0 {
		line("Recently watched: (none)")
	} else {
		line("Recently watched (up to %d):", len(d.RecentWatched))
		for _, it := range d.RecentWatched {
			line("  - %s (%d%%)", it.Name, it.Percent)
		}
	}

	section("Now playing / session")
	if d.SessionID == "" && d.NowPlayingTitle == "" && d.NowPlayingPath == "" {
		line("(nothing loaded)")
	}
	if d.SessionID != "" {
		line("Session id:     %s", d.SessionID)
	}
	line("Desktop UI connected: %t", d.DesktopConnected)
	line("Playing:        %t", d.Playing)
	if d.NowPlayingTitle != "" {
		line("Title:          %s", d.NowPlayingTitle)
	}
	if d.NowPlayingPath != "" {
		line("Path:           %s", d.NowPlayingPath)
	}
	if d.Duration > 0 || d.CurrentTime > 0 {
		line("Position:       %s / %s", secs(d.CurrentTime), secs(d.Duration))
	}

	section("Features (redaction-safe)")
	line("Metadata enabled: %t", d.MetadataEnabled)
	line("TMDB API key:   %s", configured(d.TMDBKeyConfigured))
	line("WebRTC peer:    %s", enabledStr(d.WebRTCEnabled))
	line("UPnP forward:   %s", enabledStr(d.UPnPEnabled))
	line("Torrent engine: %s", enabledStr(d.TorrentEnabled))
	line("Authorization keys stored: %d", d.AuthKeyCount)
	line("WebRTC authorized pubkeys: %d", d.WebRTCPubkeyCount)

	section("This client's reported capabilities (/client-caps)")
	if rep.ClientCaps == nil {
		line("(this client has not posted /client-caps in this session)")
	} else {
		c := rep.ClientCaps
		line("Video codecs:   %s", orNA(strings.Join(c.Codecs.Video, ", ")))
		line("Audio codecs:   %s", orNA(strings.Join(c.Codecs.Audio, ", ")))
		if len(c.Formats) > 0 {
			line("Container fmts: %s", strings.Join(c.Formats, ", "))
		}
		if c.Screen.Width > 0 {
			line("Screen:         %dx%d @%dx DPR", c.Screen.Width, c.Screen.Height, c.Screen.DPR)
		}
		if c.Net.EffectiveType != "" || c.Net.Type != "" {
			line("Network:        %s / %s (saveData=%t)", orNA(c.Net.Type), orNA(c.Net.EffectiveType), c.Net.SaveData)
		}
	}

	section("Recent errors")
	if len(rep.RecentErrors) == 0 {
		line("(none recorded)")
	} else {
		for _, l := range rep.RecentErrors {
			b.WriteString(l + "\n")
		}
	}

	section("Server log (tail)")
	if len(rep.LogTail) == 0 {
		line("(empty - logs stream to stdout/stderr; nothing captured yet)")
	} else {
		for _, l := range rep.LogTail {
			b.WriteString(l + "\n")
		}
	}

	return redact(b.String(), d.RedactValues)
}

// redact replaces every non-trivial secret value with redactedMarker across the
// whole bundle. Values shorter than 6 bytes are skipped so scrubbing can never
// blank out ordinary words. Longest-first, so a value that is a prefix of
// another does not leave a tail behind.
func redact(text string, secrets []string) string {
	uniq := make([]string, 0, len(secrets))
	seen := map[string]bool{}
	for _, s := range secrets {
		if len(s) < 6 || seen[s] {
			continue
		}
		seen[s] = true
		uniq = append(uniq, s)
	}
	sort.Slice(uniq, func(i, j int) bool { return len(uniq[i]) > len(uniq[j]) })
	for _, s := range uniq {
		text = strings.ReplaceAll(text, s, redactedMarker)
	}
	return text
}

func orNA(s string) string {
	if s == "" {
		return "(n/a)"
	}
	return s
}

func portStr(p int) string {
	if p == 0 {
		return "(n/a)"
	}
	return fmt.Sprintf("%d", p)
}

func configured(b bool) string {
	if b {
		return "[configured] (redacted)"
	}
	return "[not set]"
}

func enabledStr(b bool) string {
	if b {
		return "enabled"
	}
	return "disabled"
}

func unixMS(ms int64) string {
	if ms <= 0 {
		return "never"
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func secs(s float64) string {
	if s < 0 {
		s = 0
	}
	total := int(s)
	h := total / 3600
	m := (total % 3600) / 60
	sec := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, sec)
	}
	return fmt.Sprintf("%d:%02d", m, sec)
}

// clip caps a slice to n entries, appending an ellipsis marker when it truncates.
func clip(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	out := append([]string{}, s[:n]...)
	return append(out, fmt.Sprintf("… (+%d more)", len(s)-n))
}
