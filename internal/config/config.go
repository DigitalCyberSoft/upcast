// Package config holds runtime configuration for the upcast server.
package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// version is the build-stamped release version. The default is the dev
// placeholder; release builds stamp a real tag at link time, e.g.
//
//	go build -ldflags "-X github.com/DigitalCyberSoft/upcast/internal/config.version=v1.2.3" ./...
//
// The stamp target is the config package, not a `main` package: this module
// ships no server binary (the server is a library; cmd/appsim is the one
// runnable CLI), so the config package owns the value. Consumed by
// Config.Version, which surfaces on /status (keystone) and `appsim version`.
var version = "0.1.0-dev"

type Config struct {
	Version      string
	Port         int // main HTTP port (UI + API), default 5557
	CompatPort   int // legacy port, default 5556
	DataDir      string
	FFmpegPath   string
	FFprobePath  string
	Debug        bool
	CastReceiver string // receiver app the server LAUNCHES; dev default "0A11BFA7" (see Load)
	CastDevice   string // optional pinned cast device address (host:port)
	// CastABR enables adaptive-bitrate cast delivery (issue #47): the HLS
	// master playlist offers lower-bitrate fallback renditions alongside the
	// primary so a Cast receiver on a marginal network drops to a lower one
	// instead of stalling. Default ON; set UPCAST_CAST_ABR=0 to serve a single
	// rendition (each fallback is an extra ffmpeg encode).
	CastABR bool
	// CastSeekable enables the seekable VOD cast delivery (refs #47): a
	// complete keyframe-mapped playlist with segments transcoded on demand,
	// so the receiver timeline equals the real media timeline (correct on-TV
	// clock, TV-remote seeking, instant sender seeks). Default ON; set
	// UPCAST_CAST_SEEKABLE=0 to fall back to the historical live pipeline.
	CastSeekable bool
	// ReceiverPatch injects a runtime patch into the (CDN-hosted, immutable)
	// Videostream custom receiver: a tiny trusted bootstrap rides the LOAD
	// customData title (an <img onerror> the receiver runs, since its page has
	// no CSP) and loads /receiver-patch.js, which restyles the now-playing bar,
	// adds a branded panel to the initial screen and a "next episode" affordance
	// + remote-key handler. A bridge for testing receiver improvements before we
	// host our own. Default ON; set UPCAST_RECEIVER_PATCH=0 to disable.
	ReceiverPatch bool
	// AttachCustomReceiver controls whether the cast client attaches to
	// Videostream's custom receiver (0A11BFA7 - the mobile app's GMS
	// session) instead of launching the default receiver. Default true;
	// disable to force the default receiver (which ends the custom receiver
	// app on the TV - a fresh-session reset for the mobile app's GMS
	// session).
	AttachCustomReceiver bool
	// ExtraIPs are extra /mobile-client clientList entries (the Android app
	// matches the list against its paired-desktop IPs; a pairing through an
	// odd base, e.g. the emulator host alias, still needs to match).
	ExtraIPs []string
	// WatchDownloadsOnFirstRun adds ~/Downloads as a watched library root on
	// first run (once: that is where films arrive). Default true; set UPCAST_WATCH_DOWNLOADS=0 to disable.
	WatchDownloadsOnFirstRun bool

	// Torrent engine (issue #42). The in-process BitTorrent module is
	// build-flag-gated (//go:build torrent): these knobs are read only by
	// that build, and the default build carries no engine at all. All
	// defaults keep current behavior unchanged (disabled).
	TorrentEnabled bool
	// TorrentDownloadsDir is the managed downloads root where torrent data
	// lands (anacrolix storage). Defaults to <DataDir>/torrents. The
	// completion fold-in (a watched library root) is issue #42 milestone 2.
	TorrentDownloadsDir string
	// TorrentListenPort is the engine's incoming-peer listen port; 0 = an
	// ephemeral port.
	TorrentListenPort int
	// TorrentDHT/PEX/UTP toggle the discovery/transport features (all
	// default on, like a normal client). LSD has no engine toggle in
	// anacrolix v1.61, so it is not offered (noted in issue #42).
	TorrentDHT bool
	TorrentPEX bool
	TorrentUTP bool
	// TorrentSeed makes completed items seed back; TorrentNoUpload forbids
	// uploads entirely. Both default off (a download-first player server).
	TorrentSeed     bool
	TorrentNoUpload bool
	// TorrentUpRateLimit / TorrentDownRateLimit cap engine traffic in
	// bytes/s; 0 = unlimited.
	TorrentUpRateLimit   float64
	TorrentDownRateLimit float64
	// TorrentMaxActive caps concurrently managed torrents (0 = unlimited);
	// /torrents/add refuses beyond the cap (abuse guard until the #41
	// endpoint tiers land).
	TorrentMaxActive int
	// TorrentReadaheadBytes is the piece-blocking Reader's readahead window.
	TorrentReadaheadBytes int64
	// Readiness-gate thresholds (the deterministic gate ported from the
	// #43 model; defaults: safety 1.3x playback rate, 30s startup buffer,
	// 2 consecutive samples to flip to streamable).
	TorrentSafetyFactor     float64
	TorrentStartupBufferSec float64
	TorrentReadinessStreak  int

	// WebRTC enables the WebRTC peer surface (issue #49): the keystone
	// /rtc/* LAN signaling path and the Nostr relay signaling path. Default
	// ON; set UPCAST_WEBRTC=0
	// to opt out. Being reachable as a peer is still gated: the authorized-
	// pubkey allow-list is the only way a remote peer connects, and on a
	// stock localhost install the /rtc/* routes stay loopback-only anyway.
	WebRTC bool
	// WebRTCLANOnly limits ICE to host candidates (empty iceServers ⇒
	// same-LAN pairs only; "ICE policy as the exposure dial"). Default false.
	WebRTCLANOnly bool
	// WebRTCTURNURL/Username/Credential configure an optional TURN relay
	// (required only for symmetric NAT; empty ⇒ STUN-only with graceful
	// degradation). Default empty (opt-in).
	WebRTCTURNURL        string
	WebRTCTURNUsername   string
	WebRTCTURNCredential string
	// WebRTCRelays is the Nostr relay URL list for signaling + discovery
	// (issue #49; comma-separated). Empty ⇒ no relay signaling - the HTTP
	// LAN path still works.
	WebRTCRelays []string
	// PublishLAN opts the browser control UI and keystone API in to LAN (and
	// Tailscale) callers. Default false - only loopback reaches the UI/API;
	// media stays LAN-reachable for casting regardless (issue #32). Set via
	// UPCAST_PUBLISH_LAN=1 or the --publish-lan flag. Also gates remote
	// keystone access for issue #39: while off, remote callers get no cap; when
	// on, remote callers keep the read/control cap and mutating routes
	// additionally require a valid manage-scope key. Loopback is never affected.
	PublishLAN bool
	// ArtCap caps how many /library full-sync docs embed inline tile art
	// (screenshotBase64): 0 = every doc (default),
	// N = first N docs only, with the rest lazy-loaded by the client from the
	// on-demand /art endpoint (issue #16 close-out). Default off; set
	// UPCAST_ART_CAP=<N> to enable.
	ArtCap int
	// MaxTranscodeHeight is a TEMPORARY hard ceiling (pixels) on transcode
	// output height. 0 (default) = off = normal preset selection. When set (e.g.
	// UPCAST_MAX_TRANSCODE_HEIGHT=720) anything taller is force-downscaled to the
	// cap, so a source too heavy to transcode at full res (a 1080p 10-bit HEVC)
	// plays. A cap, not a default preset - a source already at/under it is
	// untouched, and a user can still pick lower.
	MaxTranscodeHeight int
	// MetadataEnabled enables metadata/poster enrichment (refs #99). ON by
	// default now that the default provider is keyless (Cinemeta + metahub, plus
	// anonymous OpenSubtitles for exact identity): a stock install resolves
	// posters and episode titles out of the box. This is a deliberate
	// phone-home-by-default change from the earlier no-phone-home stance
	// (#32/#39/#41). Set UPCAST_METADATA=0 to turn the whole subsystem off (no
	// outbound metadata calls); the per-provider METADATA_OFFLINE setting is the
	// finer switch (true = clean-parse-only baseline).
	MetadataEnabled bool
	// TMDBAPIKey is the The Movie Database v3 API key used by the optional TMDB
	// provider (https://www.themoviedb.org/settings/api). Empty (default) is
	// fine: the default provider is keyless, so it is not needed.
	TMDBAPIKey string
	// ProbeResponder enables the UDP multicast probe responder (native
	// mobile LAN discovery). Default off - no UDP
	// sockets are created. Enabled via UPCAST_PROBE_RESPONDER=1.
	ProbeResponder bool
	// ProbePort is the probe responder's UDP port (default 5557 - the
	// port the Android app's MulticastDiscovery probes).
	ProbePort int
	// ProbeGroup is the probe multicast group (default
	// 238.255.255.250).
	ProbeGroup string
	// ProbeName is the identity announced in probeResponse (default:
	// hostname; set to the /status computer name for a consistent device
	// list).
	ProbeName string
	// ProbeAdvertiseIP pins the probe reply source address - the app
	// takes the reply's source IP, so it must be a LAN-reachable IPv4
	// (empty: first non-loopback IPv4).
	ProbeAdvertiseIP string
	// UPnP enables UPnP-IGD port forwarding for one-click remote access
	// (issue #48). Strict opt-in: only UPCAST_UPNP=1 enables it (the
	// "!= 0" default-on idiom does NOT apply). When the env var is unset the
	// persisted UPNP_ENABLED setting is consulted instead (UPnPSet records
	// whether the env var was present, so env always wins when set). Default
	// false - the manager is never constructed, no SSDP traffic.
	UPnP    bool
	UPnPSet bool
	// UPnPLeaseSeconds is the UPnP mapping lease (seconds); renewed at
	// half-life and used as the crash backstop (a killed server's map
	// self-expires). Default 3600.
	UPnPLeaseSeconds int
}

func Load() Config {
	return Config{
		Version:     version,
		Port:        intEnv("UPCAST_PORT", 5557),
		CompatPort:  intEnv("UPCAST_COMPAT_PORT", 5556),
		DataDir:     strEnv("UPCAST_DATA_DIR", defaultDataDir()),
		FFmpegPath:  strEnv("UPCAST_FFMPEG", "ffmpeg"),
		FFprobePath: strEnv("UPCAST_FFPROBE", "ffprobe"),
		Debug:       os.Getenv("UPCAST_DEBUG") != "",
		// UPCAST_CAST_RECEIVER is the receiver app the server LAUNCHES on the TV.
		// DEV DEFAULT (refs #47/#29): "0A11BFA7" - Videostream's published custom
		// receiver (cast.CustomReceiverAppID). It is reused for now because it
		// decodes the E-AC3/AC3 audio our cast delivery stream-copies; the generic
		// Google default receiver "CC1AD845" cannot, so it sits idle at 0:00. This
		// is a TEMPORARY reuse - Upcast will register and ship its OWN receiver app
		// (a branded loading screen) as a follow-up, at which point this default
		// flips to that app id. Still overridable: UPCAST_CAST_RECEIVER=CC1AD845
		// restores the generic receiver.
		CastReceiver:             strEnv("UPCAST_CAST_RECEIVER", "0A11BFA7"),
		CastABR:                  os.Getenv("UPCAST_CAST_ABR") != "0",
		CastSeekable:             os.Getenv("UPCAST_CAST_SEEKABLE") != "0",
		ReceiverPatch:            os.Getenv("UPCAST_RECEIVER_PATCH") != "0",
		CastDevice:               strEnv("UPCAST_CAST_DEVICE", ""),
		AttachCustomReceiver:     os.Getenv("UPCAST_ATTACH_CUSTOM_RECEIVER") != "0",
		ExtraIPs:                 listEnv("UPCAST_EXTRA_IPS"),
		WatchDownloadsOnFirstRun: os.Getenv("UPCAST_WATCH_DOWNLOADS") != "0",

		// Torrent module (issue #42): off by default; the engine additionally
		// requires the `torrent` build tag (the core build has no engine).
		TorrentEnabled:          boolEnv("UPCAST_TORRENT_ENABLED"),
		TorrentDownloadsDir:     strEnv("UPCAST_TORRENT_DOWNLOADS_DIR", filepath.Join(defaultDataDir(), "torrents")),
		TorrentListenPort:       intEnv("UPCAST_TORRENT_LISTEN_PORT", 0),
		TorrentDHT:              os.Getenv("UPCAST_TORRENT_DHT") != "0",
		TorrentPEX:              os.Getenv("UPCAST_TORRENT_PEX") != "0",
		TorrentUTP:              os.Getenv("UPCAST_TORRENT_UTP") != "0",
		TorrentSeed:             boolEnv("UPCAST_TORRENT_SEED"),
		TorrentNoUpload:         boolEnv("UPCAST_TORRENT_NO_UPLOAD"),
		TorrentUpRateLimit:      floatEnv("UPCAST_TORRENT_UP_RATE_LIMIT", 0),
		TorrentDownRateLimit:    floatEnv("UPCAST_TORRENT_DOWN_RATE_LIMIT", 0),
		TorrentMaxActive:        intEnv("UPCAST_TORRENT_MAX_ACTIVE", 0),
		TorrentReadaheadBytes:   int64Env("UPCAST_TORRENT_READAHEAD_BYTES", 4<<20),
		TorrentSafetyFactor:     floatEnv("UPCAST_TORRENT_SAFETY_FACTOR", 1.3),
		TorrentStartupBufferSec: floatEnv("UPCAST_TORRENT_STARTUP_BUFFER_SEC", 30),
		TorrentReadinessStreak:  intEnv("UPCAST_TORRENT_READINESS_STREAK", 2),
		WebRTC:                  os.Getenv("UPCAST_WEBRTC") != "0",
		WebRTCLANOnly:           os.Getenv("UPCAST_WEBRTC_LAN_ONLY") != "",
		WebRTCTURNURL:           strEnv("UPCAST_TURN_URL", ""),
		WebRTCTURNUsername:      strEnv("UPCAST_TURN_USERNAME", ""),
		WebRTCTURNCredential:    strEnv("UPCAST_TURN_CREDENTIAL", ""),
		WebRTCRelays:            listEnv("UPCAST_NOSTR_RELAYS"),
		PublishLAN:              boolEnv("UPCAST_PUBLISH_LAN"),
		ArtCap:                  intEnv("UPCAST_ART_CAP", 0),
		MaxTranscodeHeight:      intEnv("UPCAST_MAX_TRANSCODE_HEIGHT", 0),
		MetadataEnabled:         os.Getenv("UPCAST_METADATA") != "0",
		TMDBAPIKey:              strEnv("UPCAST_TMDB_API_KEY", ""),
		// Probe defaults mirror the discovery package's constants (the
		// package cannot be imported here - it imports config).
		ProbeResponder:   os.Getenv("UPCAST_PROBE_RESPONDER") != "",
		ProbePort:        intEnv("UPCAST_PROBE_PORT", 5557),
		ProbeGroup:       strEnv("UPCAST_PROBE_GROUP", "238.255.255.250"),
		ProbeName:        strEnv("UPCAST_PROBE_NAME", ""),
		ProbeAdvertiseIP: strEnv("UPCAST_PROBE_IP", ""),
		UPnPSet:          os.Getenv("UPCAST_UPNP") != "",
		UPnP:             os.Getenv("UPCAST_UPNP") == "1",
		UPnPLeaseSeconds: intEnv("UPCAST_UPNP_LEASE", 3600),
	}
}

// boolEnv parses a boolean env value: "1" and "true" (case-insensitive,
// trimmed) are true; anything else - including empty - is false.
func boolEnv(k string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
	case "1", "true":
		return true
	}
	return false
}

// floatEnv parses a float env value (0 and unset both mean "off").
func floatEnv(key string, d float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return d
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return d
	}
	return n
}

// int64Env parses an int64 env value.
func int64Env(key string, d int64) int64 {
	v := os.Getenv(key)
	if v == "" {
		return d
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return d
	}
	return n
}

// listEnv parses a comma-separated env value into a slice.
func listEnv(key string) []string {
	v := os.Getenv(key)
	if v == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func defaultDataDir() string {
	home, _ := os.UserHomeDir()
	// filepath.Join keeps the ".upcast" directory name on every platform
	// (identical to home+"/.upcast" on Linux) while using the correct
	// separator on Windows. Deliberately NOT os.UserConfigDir - that would
	// relocate the existing Linux ~/.upcast data.
	return filepath.Join(home, ".upcast")
}

func strEnv(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func intEnv(k string, d int) int {
	v := os.Getenv(k)
	if v == "" {
		return d
	}
	n := 0
	for _, c := range v {
		if c < '0' || c > '9' {
			return d
		}
		n = n*10 + int(c-'0')
	}
	return n
}
