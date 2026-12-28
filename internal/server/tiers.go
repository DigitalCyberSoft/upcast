package server

// tiers.go is the issue #41 audit's canonical deliverable: the endpoint-tier
// inventory (T0 read / T1 control / T2 manage, plus media/UI/lifecycle and
// the compat kill switch) encoded as data, and the shared loopback primitive
// the access gate (issue #32) and this audit's tests both consume. Nothing
// in this file changes request behavior by itself: the tier table is data,
// classify is a pure function, and the enforcement middleware lives in
// accessgate.go behind a default-off switch.

import (
	"net"
	"net/netip"
	"strings"
)

// Tier classifies an endpoint by how much trust its caller needs (issues
// #32/#41 tier model). Higher tiers do more damage, so they demand a closer
// caller.
type Tier int

const (
	// TierMedia: media payloads the TV/receiver pulls - bare library
	// basenames and /<sessionId>/media|screenshot|subtitles|... Always
	// reachable from any caller: casting must keep working even on a
	// localhost-only install (the audit's MEDIA-always assertion).
	TierMedia Tier = iota
	// TierUI: the control UI itself (/app, /).
	TierUI
	// TierRead: T0 - read-only status/library state.
	TierRead
	// TierControl: T1 - playback/transport commands (the phone remote and
	// the lock-screen Media Session controls all resolve here).
	TierControl
	// TierLifecycle: pairing/unpairing.
	TierLifecycle
	// TierManage: T2 - folder-management mutations. Loopback only; a remote
	// caller needs an elevated key (#39), never plain LAN.
	TierManage
	// TierTerminate: the compat-port (5556) /terminate kill switch.
	// Loopback only, never elevated.
	TierTerminate
)

// String names the tier for diagnostics and test output.
func (t Tier) String() string {
	switch t {
	case TierMedia:
		return "MEDIA"
	case TierUI:
		return "UI"
	case TierRead:
		return "T0-read"
	case TierControl:
		return "T1-control"
	case TierLifecycle:
		return "lifecycle"
	case TierManage:
		return "T2-manage"
	case TierTerminate:
		return "terminate"
	}
	return "unknown"
}

// routeTiers is the canonical tier inventory: every path registered on the
// main mux (keystone.RegisterRoutes + the App.root dispatch table + the
// UI mounts) and the compat port's /terminate. The inventory
// guard test (inventory_test.go) fails the build when a registered route
// has no tier entry, or a tier entry has no registered route - a new
// endpoint (e.g. #33/#34/#36/#2) cannot ship ungated.
var routeTiers = map[string]Tier{
	// -- keystone mobile API (internal/keystone routeInventory / Routes) --
	// T0 read
	"/status":                    TierRead,
	"/receiver-patch.js":         TierRead, // runtime patch the cast receiver fetches over the LAN
	"/receiver-patch-version.js": TierRead, // idle auto-refresh probe the live patch polls
	"/receiver-log":              TierRead, // device-side exceptions/telemetry the patch beacons back
	"/receiver-debug":            TierRead, // Settings "Send debug info": store bundle + phone copy page
	"/receiver-debug/qr":         TierRead, // QR of the debug phone URL for the TV to display
	"/get.apk":                   TierRead, // sideloadable Android TV app (thin WebView receiver)
	"/app-version":               TierRead, // receiver commit + app version, so the TV app picks the newest server
	"/get.apk/qr":                TierRead, // QR of the /get.apk URL for the Settings download link
	"/mock":                      TierUI,   // friendly /mock alias of the receiver mock, a regular-UI page (safe if stumbled onto)
	"/mock-receiver":             TierRead, // desktop mock of the cast receiver (dev/debug harness)
	"/mock-receiver/sample.mp4":  TierRead, // seekable test clip the mock plays
	"/mock-receiver/thumbs.jpg":  TierRead, // scrub-preview sprite sheet for the sample
	"/mock-receiver/logo.png":    TierRead, // Upcast brand mark for the receiver screens
	"/mock-receiver/library":     TierRead, // same-network library list (mock + LAN cast receiver) for the browse rows
	"/mock-receiver/scores":      TierRead, // same-network IMDb-style ratings (Cinemeta, cached)
	"/mock-receiver/certs":       TierRead, // same-network MPAA movie certs (Wikidata, cached)
	"/receiver-intro.mp4":        TierRead, // branded startup/loading clip
	"/library":                   TierRead,
	"/devices":                   TierRead,
	"/progress":                  TierRead,
	"/mobile-client":             TierRead,
	"/events":                    TierRead, // SSE live-update stream the UI subscribes to
	"/art":                       TierRead, // library tile thumbnails (#16), same-origin UI fetch
	// T1 transport/control
	"/join-session":        TierControl,
	"/load-media":          TierControl,
	"/play":                TierControl,
	"/pause":               TierControl,
	"/stop":                TierControl,
	"/seek":                TierControl,
	"/volume":              TierControl,
	"/audio-boost":         TierControl,
	"/tracks":              TierControl,
	"/play-next":           TierControl,
	"/cancel-next-episode": TierControl,
	"/set-progress":        TierControl,
	"/rescan":              TierControl,
	"/subtitle-style":      TierControl, // subtitle styling on the live session (#30)
	"/track-list":          TierControl, // list media tracks (#2)
	"/select-subtitle":     TierControl, // pick a subtitle track (#2)
	"/select-audio":        TierControl, // pick an audio track (#2)
	"/video-zoom":          TierControl, // aspect-ratio / zoom preset on the cast receiver
	"/next-now":            TierControl, // receiver-patch next-episode control
	"/watch-all":           TierControl, // mark a series watched (#17)
	// WebRTC signaling (#49): the T1 stream/control surface.
	"/rtc/config":    TierControl,
	"/rtc/offer":     TierControl,
	"/rtc/candidate": TierControl,
	// WebRTC allow-list management (#49): T2 - loopback/desktop or an elevated
	// #39 key, like folder management. The handler also self-checks loopback.
	"/rtc/authorize": TierManage,
	// Server-owned playlists: reads T0, mutations T1 - never T2
	// (the phone PWA must be able to build a queue).
	"/playlists":             TierRead,
	"/playlists/get":         TierRead,
	"/playlists/create":      TierControl,
	"/playlists/update":      TierControl,
	"/playlists/remove":      TierControl,
	"/playlists/select":      TierControl,
	"/playlists/select-item": TierControl,
	"/playlists/repeat-mode": TierControl,
	// lifecycle (pairing) - an unpaired phone must reach these; the presented
	// one-time secret / code is the credential and the handlers rate-limit.
	"/pair":         TierLifecycle,
	"/cancel-pair":  TierLifecycle,
	"/unpair":       TierLifecycle,
	"/pair/claim":   TierLifecycle, // QR phone-facing claim (#50)
	"/pair/confirm": TierLifecycle, // QR phone-facing confirm (#50)
	"/redeem-code":  TierLifecycle, // pairing-code redemption (the code IS the credential)
	// T2 folder management - loopback only, or an elevated #39 key.
	"/directories":                  TierManage,
	"/directories/add":              TierManage,
	"/directories/remove":           TierManage,
	"/directories/set-min-duration": TierManage,
	"/edit-folders":                 TierManage,
	// #39 key management + pairing-code mint (localhost or admin-scope key).
	"/keys":        TierManage,
	"/keys/issue":  TierManage,
	"/keys/revoke": TierManage,
	"/keys/rotate": TierManage,
	"/pair-code":   TierManage,
	// QR mint + paired-devices registry (#50): loopback-only management; the
	// handlers also self-check IsLoopback as a backstop.
	"/pair/qr.json":          TierManage,
	"/pair/qr.png":           TierManage,
	"/paired-devices":        TierManage,
	"/paired-devices/revoke": TierManage,
	// Library management + settings + remote-access + torrent add/remove:
	// loopback/elevated (mutating or sensitive). /browse self-checks loopback.
	"/browse":          TierManage,
	"/library/hide":    TierManage,
	"/library/unhide":  TierManage,
	"/library/hidden":  TierManage,
	"/set-settings":    TierManage,
	"/remote-access":   TierManage,
	"/torrents/add":    TierManage,
	"/torrents/remove": TierManage,
	// Torrent read + media payload.
	"/torrents":       TierRead,  // list torrents (read)
	"/torrents/media": TierMedia, // serves torrent media bytes (the player pulls it)
	// -- App.root dispatch table (app.go appRootRoutes) --
	"/":                TierUI,    // leads to the web app
	"/favicon.ico":     TierMedia, // public img the app always fetches
	"/vs-installed":    TierMedia, // cast-probe answer
	"/ip-check":        TierMedia, // cast-probe answer
	"/payment-success": TierUI,    // always answers yes
	// -- App.MainHandler direct mounts (session-independent browser surfaces) --
	"/local-subtitle": TierRead, // sidecar/embedded WebVTT for the local "This device" player (#33/#113)
	"/local-tracks":   TierRead, // local player's subtitle + audio track list (#113/#2)
	// Remote subtitle source for the local player (#100): search returns
	// candidate rows, subtitle downloads one as WebVTT. Read tier like the
	// local subtitle surfaces; both no-op when the provider is disabled.
	"/opensubtitles/search":   TierRead,
	"/opensubtitles/subtitle": TierRead,
	"/client-caps":            TierRead, // browser codec/device-spec handshake (#47)
	"/client-log":             TierRead, // local-player diagnostic beacon (chosen path + decode sample)
	"/diagnostics":            TierRead, // redacted "Report a problem" bundle (#108) - reachable like /status
	// -- UI mounts (MainHandler): /app is the embedded PWA static tree (TierUI:
	// loopback / published-LAN / Tailscale). --
	"/app":  TierUI,
	"/app/": TierUI,
	// -- compat port (5556) only --
	"/terminate": TierTerminate,
}

// sessionMediaNames are the second path segments of the per-session media
// routes (app.go handleSessionRoute: /<sessionId>/<name>) - always
// LAN-reachable like every other media payload.
var sessionMediaNames = map[string]bool{
	"media": true, "screenshot": true, "subtitles": true,
	"subtitle-styles": true, "subtitle-fonts": true, "font": true,
}

// classify returns the tier for a request path. Exact routes win, then the
// media-by-path rules (bare library basenames and /<sessionId>/media etc.),
// then the UI prefix. Anything unclassified fails closed to
// TierManage - a new route is loopback/elevated-only until someone gives it
// an explicit tier, and the inventory guard makes forgetting to do so a
// build failure.
func classify(path string) Tier {
	if t, ok := routeTiers[path]; ok {
		return t
	}
	segs := strings.Split(strings.TrimPrefix(path, "/"), "/")
	switch len(segs) {
	case 1:
		// Bare-basename library media (app.go serveLibraryFile): /test.mp4.
		// A single segment with no exact tier is either library media or a
		// 404 - MEDIA is the safe classification either way (never gate a
		// TV's LOAD URL as control).
		if segs[0] != "" {
			return TierMedia
		}
	case 2:
		// Per-session media: /<sessionId>/media|screenshot|subtitles|...
		if sessionMediaNames[segs[1]] {
			return TierMedia
		}
	}
	// The files of the web app.
	for _, p := range []struct {
		prefix string
		tier   Tier
	}{
		{"/app/", TierUI},
	} {
		if strings.HasPrefix(path, p.prefix) {
			return p.tier
		}
	}
	return TierManage
}

// isLoopback reports whether remoteAddr (a TCP RemoteAddr string, "ip:port"
// or bare "ip") is a loopback address. It relies on netip.Addr.IsLoopback so
// 127.0.0.0/8, ::1 and the IPv4-mapped form ::ffff:127.0.0.1 all count,
// identically on linux/mac/win - the audit's loopback-correctness table test
// pins those exact forms. X-Forwarded-For is deliberately never consulted:
// the gate classifies the real TCP peer only.
func isLoopback(remoteAddr string) bool {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// tailscaleCGNAT is Tailscale's default tailnet range: the RFC 6598
// carrier-grade NAT block 100.64.0.0/10. Every node on a tailnet is handed an
// address in this range.
var tailscaleCGNAT = netip.MustParsePrefix("100.64.0.0/10")

// isTailscale reports whether ip falls in the Tailscale CGNAT range
// (100.64.0.0/10). The tailnet is a private, authenticated WireGuard mesh, so
// the access gate (#107) trusts a Tailscale caller like a LAN caller: it
// reaches the UI/read/control/lifecycle tiers even when PublishLAN is off (as
// if PublishLAN were on just for it). It deliberately does NOT lift TierManage
// - folder management stays loopback-or-elevated-key, the same posture a plain
// LAN caller gets - nor TierTerminate (the true-loopback-only kill switch).
// Unmap folds the IPv4-mapped IPv6 form (::ffff:100.64.x.x) so classification
// is identical on linux/mac/windows, the same portability isLoopback gives.
func isTailscale(ip netip.Addr) bool {
	return tailscaleCGNAT.Contains(ip.Unmap())
}
