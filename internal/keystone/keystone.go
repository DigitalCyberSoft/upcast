package keystone

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/fs"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
	"github.com/DigitalCyberSoft/upcast/internal/upnp"
	"github.com/google/uuid"
	qrcode "github.com/skip2/go-qrcode"
)

const ns = "upcast:keystone"

// nsPos is the high-volume position-tick namespace (issue #106/#14): off by
// default (not a child of any namespace log.Init enables), on with
// UPCAST_DEBUG=1. /status is polled ~every 2s, so the position it hands the PWA
// rides nsPos to keep normal logs readable while a debug run traces the seek
// bar end-to-end (receiver → cast cache → /status → PWA).
const nsPos = "upcast:pos"

// KeystoneServer is the mobile remote API. It
// serves the /status, /pair, /cancel-pair, /unpair, /join-session,
// /load-media, /rescan, /edit-folders and /library GET endpoints and handles
// cloud registration of the server's local IPs for mobile discovery.
//
// Requests that need a desktop session (pair, join-session, edit-folders) are
// executed immediately when a session is set, otherwise queued until a
// session arrives (SetDesktopSession) or the queue timeout fires; queuing
// invokes OnLaunchDesktop so the integration layer can launch the desktop.
type KeystoneServer struct {
	settings Settings
	devices  DeviceStore
	library  Library
	progress ProgressStore
	reg      RegistrationClient

	keystoneID string

	// OnLaunchDesktop is invoked when a request is queued because no desktop
	// session is available.
	OnLaunchDesktop func()

	// QueueTimeout bounds how long queued requests wait for a desktop
	// session. Injectable for
	// tests.
	QueueTimeout time.Duration

	// AutoPair approves pairing requests when no desktop UI session is
	// connected (headless operation: the server is the desktop). The
	// original required the browser UI's pair dialog; without a UI that
	// would time out. User-authorized 2026-08-20; disable for
	// consent-required deployments.
	AutoPair bool

	// IPCheckInterval is how often the local IP set is re-checked for
	// changes (default 60s).
	IPCheckInterval time.Duration

	// RegisterInterval is how often the IPs are re-registered with the
	// discovery registry (default every minute, see NewWithOptions).
	RegisterInterval time.Duration

	// ExtraIPs are extra client-list entries for /mobile-client (the app
	// filters the list against its PAIRED desktop IPs; the pairing may have
	// happened through an address outside the server's own set, e.g. the
	// emulator host alias).
	ExtraIPs []string

	// Version is the server's build-stamped release version (config.version
	// via ldflags), reported on /status. Wired by the manager from
	// config.Config.Version. Empty omits the field from the payload.
	Version string

	// Screenshot returns the base64 JPEG thumbnail for a media path
	// (embedded in the /library full-sync docs - the app's tile art).
	// Wired by the manager to the headless session's thumbnail generator.
	Screenshot func(path string) string

	// Poster returns the base64 JPEG of a cached poster / cover-art image for
	// a media path (issue #105), or "" when no real poster is cached. The
	// /art endpoint prefers it over the ffmpeg Screenshot thumbnail and falls
	// back to the thumbnail when it yields "" (offline, no provider key, or
	// not fetched yet). Wired by the manager to the on-disk art cache; nil
	// (the default, and every deployment without a metadata provider)
	// preserves the screenshot-only behavior exactly.
	Poster func(path string) string

	// Backdrop returns the base64 JPEG of a cached wide backdrop image for a
	// media path (issue #99), or "" when no real backdrop is cached (a TV
	// episode, an offline/keyless deployment, or not fetched yet). The /art
	// endpoint serves it for ?role=backdrop and answers no-art on "" so the
	// client falls back to the blurred poster it already holds. Wired by the
	// manager to the same on-disk art cache as Poster; nil (the default, and
	// every deployment without a metadata provider) leaves the client on the
	// blurred-poster backdrop exactly as before.
	Backdrop func(path string) string

	// SeriesPoster returns the base64 JPEG of a cached WHOLE-SHOW poster for a
	// media path, or "" when none is cached. Unlike Poster (which for a TV
	// episode is the per-episode still), this is the series cover, so a series
	// TILE shows the show art rather than its first episode's frame. The /art
	// endpoint serves it for ?role=seriesPoster. Wired by the manager to the
	// same art cache (it resolves the "seriesPoster" art URL, falling back to
	// the plain poster for movies); nil leaves ?role=seriesPoster answering
	// no-art.
	SeriesPoster func(path string) string

	// Auth is the authorization-key store (issue #39). Wired by the manager
	// from the store; nil means no key can ever authorize a remote T2/T3
	// request (the endpoints answer failure, the gate stays closed).
	Auth AuthStore

	// PublishLAN reports whether the server is reachable from the LAN
	// (UPCAST_PUBLISH_LAN, default false - localhost-only per #32). Remote
	// callers keep the read/control cap only while it is on, and mutating
	// routes additionally require a valid manage-scope key. Loopback callers
	// are unaffected.
	PublishLAN bool

	// ArtCap caps how many /library full-sync docs embed inline
	// screenshotBase64 (issue #16 close-out: payload-weight hardening).
	// 0 (default) embeds art on every doc, the simplest for a client -
	// current behavior unchanged. > 0 embeds art only on the first ArtCap
	// docs, sets libraryResponse.ArtOnDemand so the client lazy-loads the
	// rest from /art?path=, and enables the /art endpoint (which stays
	// inert otherwise). Wired by the manager from config UPCAST_ART_CAP.
	ArtCap int

	// Progress is the playback-progress database. Wired by the manager from the store.
	ProgressDB ProgressStore

	// Torrents is the download-manager surface (issue #42). Nil when the
	// feature is disabled or not compiled in: the /torrents routes stay
	// unmounted and /status carries no torrents field.
	Torrents TorrentController

	// RetryDelay computes the delay before retrying a failed registration.
	// Default: defaultRetryDelay (5s base, doubling, capped at 10m).
	RetryDelay func(attempt int) time.Duration

	// IPs returns the current local IPv4 addresses (default getIPSet).
	// Injectable for tests.
	IPs func() []string

	// HTTPPort is the main UI+API port the server is served on (config
	// UPCAST_PORT, default 5557). The QR pairing payload's URLs embed it so a
	// scanned code opens the PWA on the right port even when it is non-default.
	HTTPPort int

	// PairTTL overrides the one-time pairing secret's lifetime (default
	// 2 minutes; the plan's short-TTL window). Injectable for tests.
	PairTTL time.Duration

	// MagicDNS returns the server's MagicDNS hostname (best-effort; default
	// env UPCAST_MAGICDNS or a lazy `tailscale status --json` read). The QR
	// carries it as the last address candidate.
	MagicDNS func() string

	// pairing is the one-time-secret store behind the QR flow; registry is
	// the revocable paired-devices store; rl rate-limits /pair/claim and
	// /pair/confirm per source IP.
	pairing  *pairingTokenStore
	registry *pairingRegistry
	rl       *pairRateLimiter

	// RTC is the WebRTC peer surface (issue #49), nil when disabled - the
	// /rtc/* routes then answer 404. Wired by the manager from
	// internal/rtc.Server (only when config.WebRTC is set).
	RTC RTC

	// RemoteAccess returns the UPnP port-map manager's snapshot (issue #48).
	// Nil (or left nil) when UPnP is not enabled - /status then omits the
	// remoteAccess* fields, so the default-off state is byte-identical to
	// builds without the feature. Wired by the integration layer.
	RemoteAccess func() upnp.RemoteAccessStatus

	// OpenSubtitlesEnabled reports whether online OpenSubtitles fetching is
	// currently enabled (issue #113), read live from settings by the manager.
	// Nil (bare test servers) leaves the /status openSubtitlesEnabled flag
	// false. Wired by the integration layer.
	OpenSubtitlesEnabled func() bool

	// InProgressStreamingEnabled reports whether the in-progress streaming
	// feature (issue #43) is currently enabled, read live from settings by the
	// manager (the STREAM_IN_PROGRESS_ENABLED registry key). Nil (bare test
	// servers) leaves the /status inProgressStreamingEnabled flag false. Wired
	// by the integration layer.
	InProgressStreamingEnabled func() bool

	mu         sync.Mutex
	session    DesktopSession
	pending    []*pendingOp
	reportedIP []string

	// Pairing codes (issue #39 short-code flow); codesMu guards the map.
	codesMu sync.Mutex
	codes   *pairCodes

	regMu        sync.Mutex
	retryTimer   *time.Timer
	retryAttempt int

	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup

	// startOnce/startMu/started guard Start(): the once makes a double call
	// harmless and startMu serializes the loop-start against Close's stopCh
	// close, so goroutines are never added to wg after wg.Wait has begun.
	startOnce sync.Once
	startMu   sync.Mutex
	started   bool

	// artPathSet caches the set of library paths so /art can validate a request
	// in O(1) instead of running a full GetLibraryList() per thumbnail (the
	// library page fires one /art per tile). Rebuilt at most every artPathTTL.
	artPathMu  sync.Mutex
	artPathSet map[string]struct{}
	artPathAt  time.Time
}

// New creates the keystone server. It loads (or generates and persists) the
// keystone identity; construction performs no network I/O and starts no
// loops, so it never blocks on the discovery registry (an offline or
// firewalled box must not delay the HTTP listeners). Call Start once the
// listeners are bound to perform the first-boot registration and start the
// IP-change (60s) and re-registration loops. Call Close to stop the loops.
func New(settings Settings, devices DeviceStore, library Library, reg RegistrationClient) *KeystoneServer {
	return NewWithOptions(settings, devices, library, reg, Options{AutoPair: true})
}

// Options configures a KeystoneServer beyond the constructor arguments.
type Options struct {
	AutoPair bool
}

// NewWithOptions builds a KeystoneServer with explicit options.
func NewWithOptions(settings Settings, devices DeviceStore, library Library, reg RegistrationClient, opts Options) *KeystoneServer {
	ks := &KeystoneServer{
		settings: settings,
		devices:  devices,
		library:  library,
		reg:      reg,
		AutoPair: opts.AutoPair,
		// PublishLAN defaults ON: today the server binds all interfaces and
		// remote clients keep read/control; #32 flips this default (and the
		// listener bind) to localhost-only.
		PublishLAN:      true,
		QueueTimeout:    10 * time.Second,
		IPCheckInterval: 60 * time.Second,
		// The discovery registry's listing TTL is short (observed: the app
		// lost the desktop ~30 min after a single boot registration), so
		// re-register every minute - a tiny POST that keeps the mobile
		// app's discovery deterministic.
		RegisterInterval: 60 * time.Second,
		RetryDelay:       defaultRetryDelay,
		IPs:              getIPSet,
		HTTPPort:         5557,
		pairing:          newPairingTokenStore(),
		registry:         newPairingRegistry(),
		rl:               newPairRateLimiter(),
		stopCh:           make(chan struct{}),
	}
	if ks.PairTTL > 0 {
		ks.pairing.ttl = ks.PairTTL
	}
	if ks.reg == nil {
		ks.reg = noRegistry{}
	}
	ks.loadKeystoneID()
	// Construction is deliberately network-free: the first registration and the
	// periodic loops wait for Start(), so the registry POST can never delay the
	// HTTP listeners (refs #1).
	return ks
}

// Start performs the first-boot registration with the discovery registry and
// starts the IP-change (60s) and re-registration loops. Like the scanner's boot
// scan (2e240c4) it is not part of construction, which
// must stay local and instant so the HTTP listeners
// can bind before the registry POST blocks on an offline/firewalled box.
// Start must be called AFTER the listeners are bound; it returns immediately
// and the boot registration runs in its own tracked goroutine. Calling it
// more than once is harmless; calling it after Close is a no-op.
func (ks *KeystoneServer) Start() {
	ks.startOnce.Do(func() {
		ks.startMu.Lock()
		defer ks.startMu.Unlock()
		if ks.started {
			return
		}
		select {
		case <-ks.stopCh:
			// Already closed: never spawn loops that would outlive shutdown.
			return
		default:
		}
		ks.started = true
		// Boot registration runs off the hot path so Start() never blocks on
		// the registry (its POST can hang for the whole client timeout when
		// the network is down); the periodic loops call CheckIPs/ReportIPs
		// synchronously exactly as before.
		ks.wg.Add(3)
		go func() {
			defer ks.wg.Done()
			ks.CheckIPs()
		}()
		go ks.ipLoop()
		go ks.registerLoop()
	})
}

// Close stops the periodic loops and any pending registration retry. It is
// safe whether or not Start() was ever called (the loops are only added to
// wg inside Start, so wg.Wait returns immediately when nothing was started).
func (ks *KeystoneServer) Close() {
	ks.closeOnce.Do(func() {
		// pairing/rl may be nil when a test constructs the server literal
		// (only NewWithOptions wires them).
		if ks.pairing != nil {
			ks.pairing.Close()
		}
		if ks.rl != nil {
			ks.rl.Close()
		}
		// startMu serializes the stopCh close against Start()'s check-and-add
		// so no goroutines are registered with wg after Wait has begun.
		ks.startMu.Lock()
		close(ks.stopCh)
		ks.startMu.Unlock()
		ks.regMu.Lock()
		if ks.retryTimer != nil {
			ks.retryTimer.Stop()
			ks.retryTimer = nil
		}
		ks.regMu.Unlock()
		ks.wg.Wait()
	})
}

// KeystoneID returns the server's keystone identity ("<uuid>:<uuid>").
func (ks *KeystoneServer) KeystoneID() string {
	return ks.keystoneID
}

// IsLoopback reports whether the request arrived from the local machine
// (127.0.0.1 / ::1). Shared by the server's
// root redirect (internal/server/app.go) and the loopback-only pairing
// endpoints (/pair/qr.json, /pair/qr.png, /paired-devices,
// /paired-devices/revoke - the #41 management tier, T2-equivalent).
func IsLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return host == "127.0.0.1" || host == "::1"
}

func (ks *KeystoneServer) loadKeystoneID() {
	id, err := ks.settings.Get(KeyKeystoneID)
	if err != nil || id == "" {
		id = uuid.NewString() + ":" + uuid.NewString()
		if err := ks.settings.Set(KeyKeystoneID, id); err != nil {
			log.Errorf(ns, "could not persist keystoneId: %v", err)
		}
	}
	ks.keystoneID = id
}

func (ks *KeystoneServer) ipLoop() {
	defer ks.wg.Done()
	t := time.NewTicker(ks.IPCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			ks.CheckIPs()
		case <-ks.stopCh:
			return
		}
	}
}

func (ks *KeystoneServer) registerLoop() {
	defer ks.wg.Done()
	t := time.NewTicker(ks.RegisterInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			ks.ReportIPs()
		case <-ks.stopCh:
			return
		}
	}
}

// CheckIPs registers this computer again when its addresses have changed.
func (ks *KeystoneServer) CheckIPs() {
	ips := ks.localIPs()
	ks.mu.Lock()
	same := slices.Equal(ips, ks.reportedIP)
	ks.reportedIP = ips
	ks.mu.Unlock()
	if !same {
		ks.ReportIPs()
	}
}

func (ks *KeystoneServer) localIPs() []string {
	ips := ks.IPs()
	sort.Strings(ips)
	return ips
}

// ReportIPs posts the current local IPs to the discovery registry; on failure
// it schedules a retry with backoff.
func (ks *KeystoneServer) ReportIPs() {
	ips := ks.localIPs()
	if len(ips) == 0 {
		return
	}
	ks.regMu.Lock()
	if ks.retryTimer != nil {
		ks.retryTimer.Stop()
		ks.retryTimer = nil
	}
	attempt := ks.retryAttempt
	ks.regMu.Unlock()

	log.Debugf(ns, "registering %v", ips)
	if err := ks.reg.Register(ips); err != nil {
		log.Errorf(ns, "cloud registration failed: %v", err)
		ks.scheduleRetry(attempt)
		return
	}
	ks.regMu.Lock()
	ks.retryAttempt = 0
	ks.regMu.Unlock()
}

func (ks *KeystoneServer) scheduleRetry(attempt int) {
	ks.regMu.Lock()
	defer ks.regMu.Unlock()
	if ks.retryTimer != nil {
		return // a retry is already scheduled
	}
	delay := ks.RetryDelay(attempt)
	if delay <= 0 {
		delay = time.Second
	}
	ks.retryAttempt = attempt + 1
	ks.retryTimer = time.AfterFunc(delay, func() {
		ks.regMu.Lock()
		ks.retryTimer = nil
		ks.regMu.Unlock()
		ks.ReportIPs()
	})
}

// ---------------------------------------------------------------------------
// Desktop session / pending queue
// ---------------------------------------------------------------------------

// pendingOp is a queued request waiting for a desktop session. Exactly one of
// the timeout path and the session path may deliver a response (sync.Once).
type pendingOp struct {
	timer *time.Timer
	once  sync.Once
	ch    chan interface{}
	run   func(s DesktopSession) interface{}
}

func (op *pendingOp) send(v interface{}) {
	op.once.Do(func() { op.ch <- v })
}

// SetDesktopSession installs the desktop session and flushes any queued
// requests. Pass nil to detach.
func (ks *KeystoneServer) SetDesktopSession(s DesktopSession) {
	ks.mu.Lock()
	ks.session = s
	ops := ks.pending
	ks.pending = nil
	ks.mu.Unlock()
	for _, op := range ops {
		if op.timer != nil {
			op.timer.Stop()
		}
		go func(op *pendingOp) {
			op.send(op.run(s))
		}(op)
	}
}

func (ks *KeystoneServer) currentSession() DesktopSession {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	return ks.session
}

func (ks *KeystoneServer) removePending(op *pendingOp) {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	for i, p := range ks.pending {
		if p == op {
			ks.pending = append(ks.pending[:i], ks.pending[i+1:]...)
			return
		}
	}
}

// handleQueued runs run immediately when a desktop session is set; otherwise
// it queues the request, invokes OnLaunchDesktop, and sends fail after the
// queue timeout.
func (ks *KeystoneServer) handleQueued(w http.ResponseWriter, r *http.Request, fail interface{}, run func(s DesktopSession) interface{}) {
	ks.mu.Lock()
	if ks.session != nil {
		s := ks.session
		ks.mu.Unlock()
		writeJSON(w, run(s))
		return
	}
	if ks.AutoPair {
		ks.mu.Unlock()
		// Headless: no desktop UI to ask - the server IS the desktop.
		log.Infof(ns, "auto-pairing keystone request (no desktop session connected)")
		writeJSON(w, run(autoPairSession{}))
		return
	}
	op := &pendingOp{ch: make(chan interface{}, 1), run: run}
	op.timer = time.AfterFunc(ks.queueTimeout(), func() {
		ks.removePending(op)
		op.send(fail)
	})
	ks.pending = append(ks.pending, op)
	ks.mu.Unlock()

	if ks.OnLaunchDesktop != nil {
		ks.OnLaunchDesktop()
	}
	select {
	case resp := <-op.ch:
		writeJSON(w, resp)
	case <-r.Context().Done():
		// Client went away; the op stays queued until the timeout.
	}
}

// ---------------------------------------------------------------------------
// Response helpers
// ---------------------------------------------------------------------------

// answer says whether a request was done, and who says so.
func (ks *KeystoneServer) answer(ok bool) basicResponse {
	return basicResponse{Success: ok, KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion}
}

// client is the device a request comes from, "" when it does not say so in full.
func client(q url.Values) string {
	if q.Get("keystoneVersion") == "" {
		return ""
	}
	return q.Get("keystoneId")
}

// noClient answers a request that has to say which device it comes from, and does not.
func noClient(w http.ResponseWriter) {
	writeJSON(w, basicResponse{Reason: "invalid-params"})
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	b, err := json.Marshal(v)
	if err != nil {
		log.Errorf(ns, "json marshal failed: %v", err)
		http.Error(w, `{"success":false}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(b)
}

// ---------------------------------------------------------------------------
// Endpoints
// ---------------------------------------------------------------------------

// Status serves GET /status: all a remote control shows. A client that names itself also learns
// whether the library has changed since it last asked for it.
func (ks *KeystoneServer) Status(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sp := ks.library.ScanProgress()
	resp := statusResponse{
		Success:          true,
		KeystoneID:       ks.keystoneID,
		KeystoneVersion:  KeystoneVersion,
		IsScanning:       ks.library.IsScanning(),
		ScanProgress:     &sp,
		SubtitleStyle:    subtitleStyleFromSettings(ks.settings),
		FinishedWindow:   FinishedWindowSeconds,
		FinishedFraction: FinishedFraction,
		Version:          ks.Version,
	}
	// Issue #43: the mediaId query parameter asks for the live in-progress
	// readiness snapshot of one item (the PWA polls it per visible
	// in-progress row). Falls back to the currently-loaded session media
	// when no parameter is given ("currently-relevant item").
	if mid := q.Get("mediaId"); mid != "" {
		if rs, ok := ks.library.Readiness(mid); ok {
			resp.InProgressStream = &rs
		}
	}
	if name, err := ks.settings.Get(KeyComputerName); err == nil && name != "" {
		resp.Name = &name
	}
	// The first-run ~/Downloads watch was denied by macOS TCC (issue #7):
	// surface it so clients can nudge the user to grant access instead of
	// silently not watching Downloads.
	if denied, err := ks.settings.GetBool(KeyDownloadsTCCDenied); err == nil && denied {
		resp.DownloadsTCCDenied = true
	}
	if lastSync := ks.library.LastSyncDate(); lastSync > 0 {
		resp.LastSyncDate = &lastSync
	}
	if ks.Torrents != nil {
		resp.TorrentsEnabled = true
		resp.Torrents = ks.Torrents.List()
	}
	if s := ks.currentSession(); s != nil {
		resp.DesktopConnected = s.HasDesktopUI()
		resp.IsPlaying = s.IsPlaying()
		if sid := s.SessionID(); sid != "" {
			resp.SessionID = &sid
		}
		if t := s.MediaTitle(); t != "" {
			resp.MediaTitle = &t
		}
		// The receiver a session is casting to, so a freshly opened client can
		// adopt it and fully join the live cast (control + load new media to it),
		// not just watch a read-only now-playing bar.
		if dev := s.CastDevice(); dev != "" {
			resp.CastDevice = &dev
		}
		// Aspect-ratio / zoom preset for the cast receiver, reported only when
		// non-default so clients reflect it without drift (absent = Fit).
		if scale := s.VideoScaleMode(); scale != "" && scale != "normal" {
			resp.VideoScale = scale
		}
		subs := s.SubtitlesActive()
		resp.Subtitles = &subs
		if d, err := s.GetDuration(); err == nil && d > 0 {
			resp.Duration = &d
		}
		if t, err := s.GetCurrentTime(); err == nil {
			resp.CurrentTime = &t
		}
		// B5: always report volume, including 0 (the guard dropped an explicit
		// muted/zero level, so clients could never see volume 0).
		v := s.VolumeLevel()
		resp.Volume = &v
		// Cast audio boost (1 = off): reported so every remote reflects the shared
		// gain applied to the transcode.
		if lvl := s.AudioBoostLevel(); lvl > 1 {
			resp.AudioBoost = &lvl
		}
		// Server-authoritative next-episode surface: the current path, the
		// pending next episode (if any), and the auto-advance countdown.
		resp.MediaID = s.MediaID()
		// Position the PWA reads for the seek bar (issue #106/#14). Gated on
		// nsPos so this ~0.5Hz line is silent unless UPCAST_DEBUG=1; it is the
		// downstream end of the position trace (receiver → cast cache → here).
		if resp.CurrentTime != nil || resp.Duration != nil {
			cur, dur, sid := 0.0, 0.0, ""
			if resp.CurrentTime != nil {
				cur = *resp.CurrentTime
			}
			if resp.Duration != nil {
				dur = *resp.Duration
			}
			if resp.SessionID != nil {
				sid = *resp.SessionID
			}
			log.Debugf(nsPos, "/status sess=%q media=%s pos=%.1f/%.1f playing=%t", sid, resp.MediaID, cur, dur, resp.IsPlaying)
		}
		resp.NextEpisode = s.NextEpisode()
		resp.NextEpisodeIn = s.NextEpisodeIn()
		// Server-owned playlist snapshot (additive; omitted when the session
		// has no current playlist or playlists are disabled).
		resp.Playlist = s.PlaylistStatus()
		// Cast-reachability diagnostic: non-empty when the TV accepted the LOAD
		// but never fetched the media (inbound firewall / Local Network block).
		if msg, url := s.CastDiagnostic(); msg != "" {
			resp.CastDiagnostic = msg
			resp.CastDiagnosticURL = url
		}
		// Quality picker surface: the applied preset + the presets that fit the
		// loaded media (contract quality / qualityPresets). Omitted when
		// nothing is loaded.
		if presets := s.QualityPresets(); len(presets) > 0 {
			resp.QualityPresets = presets
		}
		if cq := s.CurrentQuality(); cq != "" {
			resp.Quality = &cq
		}
		// Transcode state of the loaded media + the client device specs
		// carried on the last /load-media (refs #47). Additive/omitempty:
		// older clients that don't know the fields are unaffected.
		resp.Transcode = s.TranscodeStatus()
		resp.DeviceSpecs = s.DeviceSpecs()
		// Issue #43: without an explicit mediaId parameter, report the live
		// readiness of the currently-loaded media when it is an in-progress
		// item (the gate the control screen reflects while streaming one).
		if resp.InProgressStream == nil {
			if mid := s.MediaID(); mid != "" {
				if rs, ok := ks.library.Readiness(mid); ok {
					resp.InProgressStream = &rs
				}
			}
		}
	}

	// Remote-access (UPnP) surface, populated before the invalid-params guard
	// (callers without keystone params read the same fields from
	// /remote-access).
	if ks.RemoteAccess != nil {
		ra := ks.RemoteAccess()
		resp.RemoteAccessState = ra.State
		if ra.PublicURL != "" {
			resp.PublicURL = ra.PublicURL
		}
		if ra.Reason != "" {
			resp.RemoteAccessReason = ra.Reason
		}
	}
	// Issue #113: the live OpenSubtitles-online enablement so the PWA Settings
	// toggle reflects the true current state (and the "Search online" subtitle
	// source appears only when it is on).
	if ks.OpenSubtitlesEnabled != nil {
		resp.OpenSubtitlesEnabled = ks.OpenSubtitlesEnabled()
	}
	// Issue #43: the live in-progress streaming enablement so the PWA Settings
	// toggle reflects the true current state (whether sequential in-progress
	// downloads are surfaced as playable before they finish).
	if ks.InProgressStreamingEnabled != nil {
		resp.InProgressStreamingEnabled = ks.InProgressStreamingEnabled()
	}

	id := client(q)
	if id == "" {
		noClient(w)
		return
	}
	if dev, err := ks.devices.GetDevice(id); err != nil {
		log.Errorf(ns, "device %s: %v", id, err)
	} else if dev != nil {
		changed := dev.NeedsRefresh
		if !changed {
			waiting, err := ks.devices.GetDeviceChangeCount(id)
			if err != nil {
				log.Errorf(ns, "changes for %s: %v", id, err)
			}
			changed = waiting > 0
		}
		resp.HasChanges, resp.ChangeCount = &changed, &dev.TotalChangeCount
	}
	writeJSON(w, resp)
}

// subtitleStyleFromSettings reads the shared SUBTITLE_DEFAULT_STYLES setting
// (issue #30) through the Settings string surface (maps arrive JSON-encoded;
// the store default when unset). The parsed keys are echoed back verbatim,
// so a partial/unknown stored value is visible to every client unchanged.
func subtitleStyleFromSettings(s Settings) SubtitleStyle {
	raw, err := s.Get(KeySubtitleDefaultStyles)
	if err != nil {
		raw = ""
	}
	st := subtitles.ParseStyle(raw)
	return SubtitleStyle{Size: st.Size, Position: st.Position, Color: st.Color}
}

// Pair serves GET /pair: a device asks to be let in, by a name to show whoever has to say yes.
func (ks *KeystoneServer) Pair(w http.ResponseWriter, r *http.Request) {
	id, name := r.URL.Query().Get("keystoneId"), r.URL.Query().Get("name")
	log.Debugf(ns, "pair %s %q", id, name)
	add := func() {
		if err := ks.devices.AddDevice(id); err != nil {
			log.Errorf(ns, "pair %s: %v", id, err)
		}
	}
	// Already-paired devices must not re-prompt the desktop. The PWA re-announces
	// itself with a /pair on every boot, and with a desktop UI session connected
	// each of those would otherwise pop the "Pair a phone" dialog again, because
	// the desktop shows it unconditionally. If this keystoneId is already in the
	// paired registry, approve without asking the desktop; only a genuinely new
	// device reaches the approval dialog. AddDevice still runs: its update resets
	// needsRefresh=true so /library answers this reconnect with a FULL sync, the
	// same post-pair contract a fresh pair gets. Skipping it left needsRefresh
	// false and a freshly loaded client got an empty incremental sync.
	if id != "" {
		if dev, err := ks.devices.GetDevice(id); err == nil && dev != nil {
			add()
			writeJSON(w, ks.answer(true))
			return
		}
	}
	ks.handleQueued(w, r, ks.answer(false), func(s DesktopSession) interface{} {
		if err := s.PairWithDevice(id, name); err != nil {
			return ks.answer(false)
		}
		add()
		return ks.answer(true)
	})
}

// CancelPair serves GET /cancel-pair: the device does not want in any more.
func (ks *KeystoneServer) CancelPair(w http.ResponseWriter, r *http.Request) {
	if s := ks.currentSession(); s != nil {
		s.CancelPairRequest(r.URL.Query().Get("keystoneId"))
	}
	writeJSON(w, basicResponse{Success: true})
}

// Unpair serves GET /unpair: the server forgets the device.
func (ks *KeystoneServer) Unpair(w http.ResponseWriter, r *http.Request) {
	id := client(r.URL.Query())
	if id == "" {
		noClient(w)
		return
	}
	if err := ks.devices.RemoveDevice(id); err != nil {
		log.Errorf(ns, "unpair %s: %v", id, err)
	}
	writeJSON(w, basicResponse{Success: true})
}

// ---------------------------------------------------------------------------
// QR pairing (issue #50)
//
// Flow: the desktop/server screen mints a one-time secret and shows a QR
// (loopback-only /pair/qr.json + /pair/qr.png) encoding the PWA URL with the
// secret in the fragment. The phone scans with its native camera, the PWA
// claims the secret (POST /pair/claim, LAN-reachable + rate-limited), gets a
// set of candidate codes, and the user taps the one shown on the server
// screen (POST /pair/confirm) - a wrong pick or timeout burns the secret.
// The device identity captured at claim lives in the revocable
// paired-devices registry (management: /paired-devices + /paired-devices/
// revoke, loopback-only).
// ---------------------------------------------------------------------------

// PairQRJSON serves GET /pair/qr.json - the QR payload envelope for the
// server screen (desktop pane / localhost UI): the PWA URL + fragment, the
// upcast:// deep-link form, the confirm-the-matching-code value and the
// ordered address candidates. Loopback-only (T2-equivalent, #41): only
// someone at the machine can create a pairing QR.
func (ks *KeystoneServer) PairQRJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"success":false}`, http.StatusMethodNotAllowed)
		return
	}
	if !IsLoopback(r) {
		log.Infof(ns, "pair/qr.json refused for non-loopback client %s", r.RemoteAddr)
		writeJSON(w, basicResponse{Success: false})
		return
	}
	payload, _ := ks.pairPayload()
	writeJSON(w, payload)
}

// PairQRPNG serves GET /pair/qr.png - the QR image itself, rendered from the
// same payload as /pair/qr.json. Loopback-only like the JSON form.
func (ks *KeystoneServer) PairQRPNG(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"success":false}`, http.StatusMethodNotAllowed)
		return
	}
	if !IsLoopback(r) {
		log.Infof(ns, "pair/qr.png refused for non-loopback client %s", r.RemoteAddr)
		writeJSON(w, basicResponse{Success: false})
		return
	}
	payload, _ := ks.pairPayload()
	png, err := qrcode.Encode(payload.Payload, qrcode.Medium, 256)
	if err != nil {
		log.Errorf(ns, "pair/qr.png: qr encode failed: %v", err)
		writeJSON(w, basicResponse{Success: false})
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(png)
}

// PairClaim serves POST /pair/claim - the phone presents the one-time secret
// (from the scanned QR) plus its device identity and receives the candidate
// codes for the confirm-the-matching-code step. LAN-reachable (the phone is
// not on loopback) but rate-limited per source IP, so a broadcast/stolen QR
// cannot be brute-forced. Failures are deliberately generic: the response
// never says whether the token was unknown, expired or already claimed.
func (ks *KeystoneServer) PairClaim(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"success":false}`, http.StatusMethodNotAllowed)
		return
	}
	if !ks.claimAllowed(r) {
		log.Infof(ns, "pair/claim rate-limited for %s", r.RemoteAddr)
		http.Error(w, `{"success":false}`, http.StatusTooManyRequests)
		return
	}
	var body struct {
		Token    string `json:"token"`
		Keystone string `json:"keystoneId"`
		Name     string `json:"name"`
		Platform string `json:"platform"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || body.Token == "" {
		writeJSON(w, basicResponse{Success: false})
		return
	}
	// A revoked device must not re-pair through the QR path.
	if body.Keystone != "" && ks.registry.revoked(body.Keystone) {
		writeJSON(w, basicResponse{Success: false})
		return
	}
	if body.Name == "" {
		body.Name = "Upcast Web"
	}
	candidates, ok := ks.pairing.claim(body.Token, body.Keystone, body.Name, body.Platform)
	if !ok {
		writeJSON(w, basicResponse{Success: false})
		return
	}
	writeJSON(w, map[string]interface{}{
		"success":    true,
		"candidates": candidates,
	})
}

// PairConfirm serves POST /pair/confirm - the phone picks the code that
// matches the server screen. A correct pick pairs the device (DeviceStore,
// like /pair) and records it in the paired-devices registry; a wrong pick or
// a timeout burns the secret, so the QR must be regenerated. The response's
// "key" field is the #39 integration seam: until durable per-device keys
// land, it is "" and the pairing behaves like today's auto-pair.
func (ks *KeystoneServer) PairConfirm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"success":false}`, http.StatusMethodNotAllowed)
		return
	}
	if !ks.claimAllowed(r) {
		log.Infof(ns, "pair/confirm rate-limited for %s", r.RemoteAddr)
		http.Error(w, `{"success":false}`, http.StatusTooManyRequests)
		return
	}
	var body struct {
		Token    string `json:"token"`
		Code     string `json:"code"`
		Keystone string `json:"keystoneId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || body.Token == "" || body.Code == "" {
		writeJSON(w, basicResponse{Success: false})
		return
	}
	tok, ok := ks.pairing.confirm(body.Token, body.Code)
	if !ok {
		// Wrong pick / expired / unknown: the secret is burned; answer
		// generic so the client must regenerate the QR.
		writeJSON(w, basicResponse{Success: false})
		return
	}
	// The confirm's keystoneId must be the one that claimed the secret, and
	// a revoked device may not complete a pairing.
	if body.Keystone == "" || body.Keystone != tok.keystoneID || ks.registry.revoked(body.Keystone) {
		writeJSON(w, basicResponse{Success: false})
		return
	}
	if err := ks.devices.AddDevice(body.Keystone); err != nil {
		log.Errorf(ns, "pair/confirm addDevice failed: %v", err)
	}
	ks.registry.add(PairedDevice{
		Name:     tok.name,
		Platform: tok.platform,
		DeviceID: body.Keystone,
		// KeyID stays "" until #39 mints durable per-device keys; the PWA
		// receives it here once as the integration seam.
		PairedAt: time.Now(),
	})
	log.Infof(ns, "device paired via QR: %s (%s)", tok.name, body.Keystone)
	writeJSON(w, map[string]interface{}{
		"success":         true,
		"keystoneId":      ks.keystoneID,
		"keystoneVersion": KeystoneVersion,
		"key":             "",
	})
}

// PairedDevices serves GET /paired-devices - the owner-facing registry list
// (management tier, loopback-only). Enforced rejection of revoked devices on
// live requests is the #41 tier-gate seam.
func (ks *KeystoneServer) PairedDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"success":false}`, http.StatusMethodNotAllowed)
		return
	}
	if !IsLoopback(r) {
		writeJSON(w, basicResponse{Success: false})
		return
	}
	writeJSON(w, map[string]interface{}{
		"success": true,
		"devices": ks.registry.list(),
	})
}

// PairRevoke serves POST /paired-devices/revoke - marks a paired device
// revoked (idempotent), so it can no longer pair through the QR path (and,
// once #41's gate lands, is rejected on live requests). Loopback-only.
func (ks *KeystoneServer) PairRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"success":false}`, http.StatusMethodNotAllowed)
		return
	}
	if !IsLoopback(r) {
		writeJSON(w, basicResponse{Success: false})
		return
	}
	var body struct {
		DeviceID string `json:"deviceId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || body.DeviceID == "" {
		writeJSON(w, basicResponse{Success: false})
		return
	}
	if !ks.registry.revoke(body.DeviceID) {
		writeJSON(w, basicResponse{Success: false})
		return
	}
	log.Infof(ns, "paired device revoked: %s", body.DeviceID)
	writeJSON(w, basicResponse{Success: true})
}

// claimAllowed rate-limits the phone-facing pairing endpoints per source IP.
func (ks *KeystoneServer) claimAllowed(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return ks.rl.allow(host)
}

// RemoteAccess serves GET /remote-access - the UPnP port-map snapshot for
// callers without keystone params (the /status invalid-params answer stays
// exactly {success:false, reason:"invalid-params"}, so an unpaired local
// caller or the desktop UI reads the remote-access state here instead).
// Read-only; answers {success:false, reason:"disabled"} when UPnP is off.
func (ks *KeystoneServer) RemoteAccessRoute(w http.ResponseWriter, r *http.Request) {
	log.Debugf(ns, "remote access")
	if ks.RemoteAccess == nil {
		writeJSON(w, basicResponse{Success: false, Reason: "disabled"})
		return
	}
	ra := ks.RemoteAccess()
	resp := statusResponse{Success: true, KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion}
	resp.RemoteAccessState = ra.State
	if ra.PublicURL != "" {
		resp.PublicURL = ra.PublicURL
	}
	if ra.Reason != "" {
		resp.RemoteAccessReason = ra.Reason
	}
	writeJSON(w, resp)
}

// SetSettings serves GET /set-settings?key=<registry key>&value=<JSON> - an
// upcast addition so the PWA can persist settings that apply at server start
// (e.g. UPNP_ENABLED, the remote-access toggle). Only keys in the settings
// registry are writable; value is a JSON literal (true, 12, "x"). The change
// is emitted to subscribers exactly like the desktop's settingsSet RPC.
func (ks *KeystoneServer) SetSettings(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	key := q.Get("key")
	raw := q.Get("value")
	log.Debugf(ns, "set settings %s %s", key, raw)
	if !ks.settings.IsValidKey(key) {
		writeJSON(w, basicResponse{Reason: "invalid-params"})
		return
	}
	var value interface{}
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		writeJSON(w, basicResponse{Reason: "invalid-params"})
		return
	}
	if err := ks.settings.Set(key, value); err != nil {
		log.Errorf(ns, "setSettings %s failed: %v", key, err)
		writeJSON(w, basicResponse{Success: false})
		return
	}
	writeJSON(w, basicResponse{Success: true})
}

// JoinSession serves GET /join-session: the server is to control a cast, on the receiver named by
// device, or on the one the session belongs to.
func (ks *KeystoneServer) JoinSession(w http.ResponseWriter, r *http.Request) {
	session, device := r.URL.Query().Get("sessionId"), r.URL.Query().Get("device")
	log.Debugf(ns, "join session %q, device %q", session, device)
	if session == "" {
		writeJSON(w, ks.answer(false))
		return
	}
	ks.handleQueued(w, r, basicResponse{}, func(s DesktopSession) interface{} {
		err := s.JoinSession(session, device)
		a := ks.answer(err == nil)
		if err != nil {
			// Carry the join error reason (e.g. "device-not-found" for an off/gone
			// TV) so the PWA can drop a sticky target instead of retrying it.
			a.Reason = err.Error()
		}
		return a
	})
}

// Devices serves GET /devices. Lists the cast receivers found on the LAN
// (the PWA's TV picker). Without a desktop session it answers
// {success:false}; otherwise {success:true, devices:[{name,address,model}]}.
// Directories serves GET /directories - the watched library roots (the
// desktop UI's Settings → Library screen).
func (ks *KeystoneServer) Directories(w http.ResponseWriter, r *http.Request) {
	log.Debugf(ns, "directories %s %s", r.URL.Query().Get("keystoneId"), r.URL.Query().Get("keystoneVersion"))
	infos, err := ks.library.GetWatchedDirectoryInfos()
	if err != nil {
		log.Errorf(ns, "getWatchedDirectoryInfos failed: %v", err)
		writeJSON(w, ks.answer(false))
		return
	}
	// directories (plain paths) is kept for back-compat; folders carries the
	// per-root minimum video duration (seconds) the clients render + edit.
	dirs := make([]string, 0, len(infos))
	folders := make([]WatchedDir, 0, len(infos))
	for _, in := range infos {
		dirs = append(dirs, in.Path)
		folders = append(folders, in)
	}
	writeJSON(w, struct {
		Success     bool         `json:"success"`
		Directories []string     `json:"directories"`
		Folders     []WatchedDir `json:"folders"`
	}{Success: true, Directories: dirs, Folders: folders})
}

// AddDirectory serves GET /directories/add?path=<abs>[&minDuration=<seconds>] -
// watches a library directory (the desktop UI's folder picker adds via this).
// minDuration is the per-root minimum video duration in seconds (0 = no
// minimum); when omitted the store default (15 min) applies.
func (ks *KeystoneServer) AddDirectory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path := q.Get("path")
	if path == "" {
		writeJSON(w, ks.answer(false))
		return
	}
	minDur := -1 // unspecified → store default
	if v := q.Get("minDuration"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			minDur = n
		}
	}
	log.Debugf(ns, "add directory %s minDuration=%d", path, minDur)
	writeJSON(w, basicResponse{Success: ks.library.AddDirectory(path, minDur) == nil, KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion})
}

// SetMinDuration serves GET /directories/set-min-duration?path=<abs>&
// minDuration=<seconds> - updates a watched root's minimum video duration
// (seconds; 0 or blank = no minimum) without a remove/re-add.
func (ks *KeystoneServer) SetMinDuration(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path := q.Get("path")
	if path == "" {
		writeJSON(w, ks.answer(false))
		return
	}
	minDur := 0 // blank/invalid → no minimum
	if n, err := strconv.Atoi(q.Get("minDuration")); err == nil && n > 0 {
		minDur = n
	}
	log.Debugf(ns, "set min duration %s minDuration=%d", path, minDur)
	writeJSON(w, basicResponse{Success: ks.library.SetMinDuration(path, minDur) == nil, KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion})
}

// RemoveDirectory serves GET /directories/remove?path=<abs> - unwatches a
// library directory.
func (ks *KeystoneServer) RemoveDirectory(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeJSON(w, ks.answer(false))
		return
	}
	log.Debugf(ns, "remove directory %s", path)
	writeJSON(w, ks.answer(ks.library.RemoveDirectory(path) == nil))
}

// LibraryHide serves GET /library/hide?path=<abs> - durably hides a clip
// (issue 34): the hide list is upserted, the live doc is removed, and a
// DELETED journal entry is emitted so already-synced mobile devices drop the
// tile on their next incremental sync. Mutating → the #41 tier gate must
// classify this route T2 (localhost-only always, or an elevated #39 key -
// never plain-remote).
func (ks *KeystoneServer) LibraryHide(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeJSON(w, ks.answer(false))
		return
	}
	log.Debugf(ns, "library hide %s", path)
	writeJSON(w, ks.answer(ks.library.HideByPath(path) == nil))
}

// LibraryUnhide serves GET /library/unhide?path=<abs> - reverses
// /library/hide: the hide entry is cleared and, when the file still exists
// and passes the import filter, it is re-imported (CREATED journal entry).
// Mutating → T2 in the #41 tier gate, like LibraryHide.
func (ks *KeystoneServer) LibraryUnhide(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeJSON(w, ks.answer(false))
		return
	}
	log.Debugf(ns, "library unhide %s", path)
	writeJSON(w, ks.answer(ks.library.UnhideByPath(path) == nil))
}

// LibraryHidden serves GET /library/hidden - the durable hide list (newest
// first) backing the clients' Hidden-items views. Read-only → T0 in the #41
// tier gate.
func (ks *KeystoneServer) LibraryHidden(w http.ResponseWriter, r *http.Request) {
	log.Debugf(ns, "library hidden")
	entries, err := ks.library.ListHidden()
	if err != nil {
		log.Errorf(ns, "listHidden failed: %v", err)
		writeJSON(w, ks.answer(false))
		return
	}
	if entries == nil {
		entries = []HiddenEntry{} // "hidden":[] rather than null
	}
	writeJSON(w, struct {
		Success         bool          `json:"success"`
		KeystoneID      string        `json:"keystoneId"`
		KeystoneVersion int           `json:"keystoneVersion"`
		Hidden          []HiddenEntry `json:"hidden"`
	}{Success: true, KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion, Hidden: entries})
}

// isLoopbackRequest reports whether r arrived from the machine itself
// (RemoteAddr 127.0.0.1 / ::1). Only the socket address is trusted - never
// X-Forwarded-For or Host - so a remote caller can't spoof past the gate.
//
// refs #36: /browse is a T2 (mutating/manage) route - the directory tree is
// as sensitive as folder management, so it is loopback-only until the #39 key
// exchange exists. This helper is the shared gate #41's single tier
// middleware will absorb (along with /directories/*); #41 lands the broader
// change, this issue only wires /browse.
func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return host == "127.0.0.1" || host == "::1"
}

// BrowseResponse is the GET /browse payload (refs #36): the listing context -
// current path, its parent, home, the OS path separator, the mounted drives
// (side-rail shortcuts) and the directory entries.
type BrowseResponse struct {
	Success bool       `json:"success"`
	Path    string     `json:"path"`
	Parent  string     `json:"parent"`
	Sep     string     `json:"sep"`
	Home    string     `json:"home"`
	Error   string     `json:"error,omitempty"` // read failure detail (entries empty)
	Drives  []fs.Drive `json:"drives"`
	Entries []fs.Entry `json:"entries"` // directories only
}

// Browse serves GET /browse?path=<abs> - the folder-picker lister for the PWA
// "Browse…" flow (refs #36). It reuses fs.ReadDir (the UI-shaped lister the
// desktop readDir RPC already serves) with fs.GetDriveList for the shortcut
// rail, and returns directories only: the picker selects folders, and the
// dirs-only payload stays small even in huge roots.
//
// Empty / "." / omitted path resolves to the user's home directory (ReadDir
// does that). An unreadable or missing path is NOT a hard failure: the
// response carries success:true with empty entries plus Error so the picker
// can show "can't read this folder" while keeping the breadcrumb navigation
// usable - the same inline-error behavior as the desktop picker's readErr.
//
// Security: T2 tier (refs #32 requirement 3, #41 table) - loopback-only for
// now; the #39 key is the only path to a remote grant. Directory names leak
// the machine layout; file contents are never read.
func (ks *KeystoneServer) Browse(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRequest(r) {
		log.Debugf(ns, "browse %s REJECTED (non-loopback)", r.URL.Query().Get("path"))
		w.WriteHeader(http.StatusForbidden) // 403 + {success:false} for remote callers
		writeJSON(w, ks.answer(false))
		return
	}
	path, entries, sep, err := fs.ReadDir(r.URL.Query().Get("path"))
	// Directories only - ReadDir sorts dirs first, so filtering in place
	// preserves the order without a re-sort.
	dirs := entries[:0]
	for _, e := range entries {
		if e.IsDirectory {
			dirs = append(dirs, e)
		}
	}
	home, _ := os.UserHomeDir()
	drives, _ := fs.GetDriveList()
	if drives == nil {
		drives = []fs.Drive{} // "drives":[] rather than null
	}
	resp := BrowseResponse{
		Success: true,
		Path:    path,
		Parent:  filepath.Dir(path),
		Sep:     sep,
		Home:    home,
		Drives:  drives,
		Entries: dirs,
	}
	if err != nil {
		resp.Error = err.Error()
	}
	log.Debugf(ns, "browse %s (%d dirs)", path, len(dirs))
	writeJSON(w, resp)
}

func (ks *KeystoneServer) Devices(w http.ResponseWriter, r *http.Request) {
	log.Debugf(ns, "devices %s %s", r.URL.Query().Get("keystoneId"), r.URL.Query().Get("keystoneVersion"))
	fail := ks.answer(false)
	s := ks.currentSession()
	if s == nil {
		writeJSON(w, fail)
		return
	}
	devs, err := s.DiscoverDevices()
	if err != nil {
		log.Errorf(ns, "device discovery failed: %v", err)
		writeJSON(w, fail)
		return
	}
	if devs == nil {
		devs = []CastDevice{} // "devices":[] rather than null
	}
	writeJSON(w, struct {
		Success bool         `json:"success"`
		Devices []CastDevice `json:"devices"`
	}{Success: true, Devices: devs})
}

// LoadMedia serves GET /load-media. Query
// params: keystoneId, keystoneVersion, mediaId, startTime (int, default 0),
// quality (preset identifier from /status.qualityPresets; "" = Original / no
// preset - current behavior; unknown identifiers are rejected server-side -
// the identifier is only ever used to look up a fixed preset, never
// interpolated into ffmpeg args), season (optional - scopes the playback
// chain to one season: a season-scoped "Watch All Season N" auto-advances
// only within that season). Device-spec params (refs #47 requirement
// comment): screenW, screenH, dpr, netType, effectiveType, saveData,
// maxBitrate, qualityPref - the client reports its screen/network so the
// server can decide whether to transcode down; the server records and echoes
// them (the consuming resolution/bitrate ladder is tracked in #48/#49). Does
// not queue: without a desktop session or mediaId it answers {success:false}.
func (ks *KeystoneServer) LoadMedia(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mediaID, quality, season := q.Get("mediaId"), q.Get("quality"), q.Get("season")
	startTime, _ := strconv.Atoi(q.Get("startTime")) // from the start when it is none
	log.Debugf(ns, "load %s from %d, season %q, quality %q", mediaID, startTime, season, quality)
	fail := ks.answer(false)
	s := ks.currentSession()
	if s == nil || mediaID == "" {
		writeJSON(w, fail)
		return
	}
	// Device specs (refs #47) ride on the same load; the transcode decision
	// they inform lands on /status. season (issue #66) scopes a "Watch All
	// Season N" chain. quality (issue #5) is the applied preset identifier.
	// LoadMediaWithSpecs records the specs, applies the season scope and the
	// quality preset, and runs the load in one call.
	specs := parseDeviceSpecs(q)
	if err := s.LoadMediaWithSpecs(mediaID, startTime, season, quality, specs); err != nil {
		// Carry the server-side reason (e.g. the in-progress readiness gate
		// refusing a not-yet-playable download, issue #43; or an unknown
		// quality preset, issue #5) so the client can show a specific message
		// instead of a generic failure.
		fail.Reason = err.Error()
		writeJSON(w, fail)
		return
	}
	writeJSON(w, ks.answer(true))
}

// parseDeviceSpecs reads the client device-spec query params carried on
// /load-media (refs #47 requirement comment). Malformed params are ignored
// (empty DeviceSpecs → the session records nothing).
func parseDeviceSpecs(q url.Values) DeviceSpecs {
	var s DeviceSpecs
	if w, h := q.Get("screenW"), q.Get("screenH"); w != "" || h != "" {
		s.Resolution = w + "x" + h
	}
	s.DPR = q.Get("dpr")
	s.NetType = q.Get("netType")
	s.EffectiveType = q.Get("effectiveType")
	if v := q.Get("saveData"); v != "" {
		s.SaveData = v == "1" || strings.EqualFold(v, "true")
	}
	if v := q.Get("maxBitrate"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			s.MaxBitrate = n
		}
	}
	s.QualityPref = q.Get("qualityPref")
	return s
}

// transportCommand is the shared body of the transport endpoints (/play,
// /pause, /seek, /volume, /stop): log, run against the current session,
// answer {success:...}. Without a session (or when the command fails - e.g.
// no media loaded) the answer is {success:false}.
func (ks *KeystoneServer) transportCommand(w http.ResponseWriter, r *http.Request, name string, run func(s DesktopSession) error) {
	log.Debugf(ns, "%s %s %s", name, r.URL.Query().Get("keystoneId"), r.URL.Query().Get("keystoneVersion"))
	fail := ks.answer(false)
	s := ks.currentSession()
	if s == nil {
		writeJSON(w, fail)
		return
	}
	ok := run(s) == nil
	writeJSON(w, ks.answer(ok))
}

// Play serves GET /play. Resumes playback of the current media.
func (ks *KeystoneServer) Play(w http.ResponseWriter, r *http.Request) {
	ks.transportCommand(w, r, "play", func(s DesktopSession) error { return s.Play() })
}

// Pause serves GET /pause. Pauses playback of the current media.
func (ks *KeystoneServer) Pause(w http.ResponseWriter, r *http.Request) {
	ks.transportCommand(w, r, "pause", func(s DesktopSession) error { return s.Pause() })
}

// Stop serves GET /stop. Stops the current media (the receiver app stays
// running).
func (ks *KeystoneServer) Stop(w http.ResponseWriter, r *http.Request) {
	ks.transportCommand(w, r, "stop", func(s DesktopSession) error { return s.Stop() })
}

// Seek serves GET /seek?seconds=<float>. Seeks the current media to the given
// position in seconds.
func (ks *KeystoneServer) Seek(w http.ResponseWriter, r *http.Request) {
	seconds := 0.0
	if v := r.URL.Query().Get("seconds"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			seconds = f
		}
	}
	ks.transportCommand(w, r, "seek", func(s DesktopSession) error { return s.SeekTo(seconds) })
}

// Volume serves GET /volume?level=<float>. Sets the receiver volume level in
// [0.0, 1.0].
func (ks *KeystoneServer) Volume(w http.ResponseWriter, r *http.Request) {
	level := 0.0
	if v := r.URL.Query().Get("level"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			level = f
		}
	}
	ks.transportCommand(w, r, "volume", func(s DesktopSession) error { return s.SetVolume(level) })
}

// AudioBoost serves GET /audio-boost?gain=<float>. Sets the cast transcode's
// audio loudness multiplier (1..2, 1 = off); the transcode restarts to apply it
// (a brief rebuffer), so unlike /volume this is not a smooth live change. An
// error (e.g. a direct or passthrough cast that cannot be filtered) surfaces as
// success:false so the client can tell the user boost is unavailable here.
func (ks *KeystoneServer) AudioBoost(w http.ResponseWriter, r *http.Request) {
	gain := 1.0
	if v := r.URL.Query().Get("gain"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			gain = f
		}
	}
	ks.transportCommand(w, r, "audio boost", func(s DesktopSession) error { return s.SetAudioBoost(gain) })
}

// Progress serves GET /progress (over HTTP - the cross-device watched/resume store the PWA reads). Two modes:
//   - /progress?mediaId=<path> → {success, progress, duration} for one path
//   - /progress?recent=1 → {success, recent:[{path, progress, duration,
//     lastWatched}]} for the "Continue watching" section
func (ks *KeystoneServer) Progress(w http.ResponseWriter, r *http.Request) {
	if allowCrossOriginRead(w, r) {
		return
	}
	q := r.URL.Query()
	log.Debugf(ns, "progress %s %s mediaId=%s", q.Get("keystoneId"), q.Get("keystoneVersion"), q.Get("mediaId"))
	base := ks.answer(false)
	if ks.ProgressDB == nil {
		writeJSON(w, base)
		return
	}
	if q.Get("recent") != "" {
		recent, err := ks.ProgressDB.GetRecentlyWatched()
		if err != nil {
			log.Errorf(ns, "getRecentlyWatched failed: %v", err)
			writeJSON(w, base)
			return
		}
		if recent == nil {
			recent = []ProgressDoc{}
		}
		// Drop durably-hidden clips so a hidden item never lingers in Continue
		// watching. The client also filters, but a remote device cannot read the
		// manage-gated /library/hidden list, so the exclusion must happen here.
		if hidden, herr := ks.library.ListHidden(); herr == nil && len(hidden) > 0 {
			hset := make(map[string]struct{}, len(hidden))
			for _, h := range hidden {
				hset[h.Path] = struct{}{}
			}
			kept := recent[:0]
			for _, p := range recent {
				if _, bad := hset[p.Path]; !bad {
					kept = append(kept, p)
				}
			}
			recent = kept
		}
		writeJSON(w, struct {
			Success bool          `json:"success"`
			Recent  []ProgressDoc `json:"recent"`
		}{Success: true, Recent: recent})
		return
	}
	if q.Get("watched") != "" {
		all, err := ks.ProgressDB.GetAllWatched()
		if err != nil {
			log.Errorf(ns, "getAllWatched failed: %v", err)
			writeJSON(w, base)
			return
		}
		// Compact {path, progress, duration} for EVERY watched record, so the receiver stamps
		// the whole library grid's finished/progress ticks in ONE request instead of a per-tile
		// /progress storm. Durably-hidden clips excluded, matching the recent=1 branch.
		if hidden, herr := ks.library.ListHidden(); herr == nil && len(hidden) > 0 {
			hset := make(map[string]struct{}, len(hidden))
			for _, h := range hidden {
				hset[h.Path] = struct{}{}
			}
			kept := all[:0]
			for _, p := range all {
				if _, bad := hset[p.Path]; !bad {
					kept = append(kept, p)
				}
			}
			all = kept
		}
		if all == nil {
			all = []ProgressDoc{}
		}
		writeJSON(w, struct {
			Success bool          `json:"success"`
			Watched []ProgressDoc `json:"watched"`
		}{Success: true, Watched: all})
		return
	}
	path := q.Get("mediaId")
	if path == "" {
		writeJSON(w, base)
		return
	}
	progress, duration, err := ks.ProgressDB.GetFileProgress(path)
	if err != nil {
		log.Errorf(ns, "getFileProgress failed: %v", err)
		writeJSON(w, base)
		return
	}
	writeJSON(w, struct {
		Success  bool    `json:"success"`
		Progress float64 `json:"progress"`
		Duration float64 `json:"duration"`
	}{Success: true, Progress: progress, Duration: duration})
}

// SetProgress serves GET /set-progress?mediaId=<path>&seconds=<float>&
// duration=<float>. Saves a playback position (the PWA's resume - positions
// follow the user across devices).
func (ks *KeystoneServer) SetProgress(w http.ResponseWriter, r *http.Request) {
	// The TV app writes progress to every server that holds the title, not only
	// the one that served its page, so peers must let it read the answer.
	if allowCrossOriginRead(w, r) {
		return
	}
	q := r.URL.Query()
	path := q.Get("mediaId")
	log.Debugf(ns, "set progress %s %s %s %s", q.Get("keystoneId"), q.Get("keystoneVersion"), path, q.Get("seconds"))
	base := ks.answer(false)
	seconds, _ := strconv.ParseFloat(q.Get("seconds"), 64)
	duration, _ := strconv.ParseFloat(q.Get("duration"), 64)
	if ks.ProgressDB == nil || path == "" {
		writeJSON(w, base)
		return
	}
	if err := ks.ProgressDB.SetFileProgress(path, seconds, duration); err != nil {
		log.Errorf(ns, "setFileProgress failed: %v", err)
		writeJSON(w, base)
		return
	}
	writeJSON(w, ks.answer(true))
}

// Tracks serves GET /tracks?on=1|0. Toggles the subtitle track on the live
// media session (EDIT_TRACKS_INFO - the PWA's CC button). Kept as a compat
// shim for older app builds; /select-subtitle is the per-track endpoint.
func (ks *KeystoneServer) Tracks(w http.ResponseWriter, r *http.Request) {
	on := r.URL.Query().Get("on") == "1"
	ks.transportCommand(w, r, "tracks", func(s DesktopSession) error { return s.SetSubtitles(on) })
}

// SubtitleStyle serves GET /subtitle-style?size=&color=&position=. Writes
// the shared SUBTITLE_DEFAULT_STYLES setting (any subset of the three axes;
// empty = unchanged) - the same key the settings-sync channel broadcasts, so
// every client (PWA, desktop, remotes) and the live cast session converge on
// the new style (issue #30). Classified like the other transport commands:
// cosmetic, kept working for local/trusted clients (#41 tier).
func (ks *KeystoneServer) SubtitleStyle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ks.transportCommand(w, r, "subtitle style", func(s DesktopSession) error {
		return s.SetSubtitleStyle(q.Get("size"), q.Get("color"), q.Get("position"))
	})
}

// VideoZoom serves GET /video-zoom?mode=<normal|zoom|stretch>. Sets the cast
// receiver's aspect-ratio / zoom preset on the live session (custom receiver
// only; a no-op on the default receiver). Cosmetic transport command, same
// control tier as /subtitle-style.
func (ks *KeystoneServer) VideoZoom(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	ks.transportCommand(w, r, "video zoom", func(s DesktopSession) error {
		return s.SetVideoScale(mode)
	})
}

// TrackList serves GET /track-list: the loaded media's subtitle and audio
// tracks (read-only, same tier as /status - no session state is mutated).
// Answers {success:true, subtitle:[...], audio:[...]} with per-track
// index/identifier/language/codec/title/supported/selected; success:false
// when no session or no media is loaded.
func (ks *KeystoneServer) TrackList(w http.ResponseWriter, r *http.Request) {
	if allowCrossOriginRead(w, r) {
		return
	}
	log.Debugf(ns, "track list %s %s", r.URL.Query().Get("keystoneId"), r.URL.Query().Get("keystoneVersion"))
	base := trackListResponse{Success: false, KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion}
	s := ks.currentSession()
	if s == nil {
		writeJSON(w, base)
		return
	}
	subtitle, audio, err := s.TrackList()
	if err != nil {
		base.Reason = err.Error()
		writeJSON(w, base)
		return
	}
	base.Success = true
	base.Subtitle = subtitle
	base.Audio = audio
	writeJSON(w, base)
}

// SelectSubtitle serves GET /select-subtitle?identifier=<id>. Selects a
// subtitle track by identifier; "off" (or an empty identifier) disables
// subtitles. The ?index=<n> form resolves to the identifier of the entry at
// that position in /track-list (the PWA's rows carry both). Mutating
// transport tier (same as /tracks, /seek, /volume).
func (ks *KeystoneServer) SelectSubtitle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	identifier := q.Get("identifier")
	if identifier == "" && q.Get("index") != "" {
		index, _ := strconv.Atoi(q.Get("index"))
		identifier = ks.trackIdentifierByIndex(index, 0)
	}
	ks.transportCommand(w, r, "select subtitle", func(s DesktopSession) error {
		return s.SelectSubtitleTrack(identifier)
	})
}

// SelectAudio serves GET /select-audio?identifier=<id> (index= accepted too).
// Switches the loaded media's audio track: the HLS transcode restarts with
// the new stream mapped and the cast device re-LOADs at the preserved
// position. Direct (non-transcoding) sources answer success:false - audio
// switching is impossible without transcoding (deferred follow-up).
// Mutating transport tier (same as /tracks, /seek, /volume).
func (ks *KeystoneServer) SelectAudio(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	identifier := q.Get("identifier")
	if identifier == "" && q.Get("index") != "" {
		index, _ := strconv.Atoi(q.Get("index"))
		identifier = ks.trackIdentifierByIndex(index, 1)
	}
	ks.transportCommand(w, r, "select audio", func(s DesktopSession) error {
		return s.SelectAudioTrack(identifier)
	})
}

// trackIdentifierByIndex resolves an ?index= alias to a track identifier
// from the live session's /track-list (kind 0 = subtitle, 1 = audio).
// Returns "" when no session/media is loaded or the index does not resolve.
func (ks *KeystoneServer) trackIdentifierByIndex(index, kind int) string {
	s := ks.currentSession()
	if s == nil {
		return ""
	}
	subtitle, audio, err := s.TrackList()
	if err != nil {
		return ""
	}
	list := subtitle
	if kind == 1 {
		list = audio
	}
	if index < 0 || index >= len(list) {
		return ""
	}
	return list[index].Identifier
}

// Rescan serves GET /rescan: the library folders are read again.
func (ks *KeystoneServer) Rescan(w http.ResponseWriter, _ *http.Request) {
	ks.library.ScanByPriority()
	writeJSON(w, ks.answer(true))
}

// PlayNext serves GET /play-next: load the pending next episode now
// (server-driven advance - the server already knows the next path). Query
// params: keystoneId, keystoneVersion. Always answers {success:true}.
func (ks *KeystoneServer) PlayNext(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	log.Debugf(ns, "play next %s %s", q.Get("keystoneId"), q.Get("keystoneVersion"))
	if s := ks.currentSession(); s != nil {
		s.PlayNext()
	}
	writeJSON(w, ks.answer(true))
}

// watchAllResponse is the /watch-all answer: the authoritative start path
// for "Watch All", resolved server-side over the FULL progress store.
type watchAllResponse struct {
	basicResponse
	Path  string `json:"path,omitempty"`
	Title string `json:"title,omitempty"`
}

// WatchAll serves GET /watch-all: resolve the "Watch All" start episode for a
// series - the first episode (in series order, season then episode number)
// that is not "basically finished", optionally scoped to one season. Query
// params: series (normalizedName, required), season (optional). Read-tier
// like /library: no desktop session needed, and no session is required - the
// resolution is pure library + progress store. The client then loads the
// returned path and the server drives every advance (see /status
// nextEpisode); when the load carries the season, the advance stops at the
// season boundary.
func (ks *KeystoneServer) WatchAll(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	series := q.Get("series")
	season := q.Get("season")
	log.Debugf(ns, "watch all series=%s season=%s", series, season)

	fail := watchAllResponse{basicResponse: ks.answer(false)}
	if ks.ProgressDB == nil || series == "" {
		writeJSON(w, fail)
		return
	}
	doc, found, err := ks.library.GetFirstUnwatchedEpisode(ks.ProgressDB, series, season)
	if err != nil || !found {
		if err != nil {
			log.Errorf(ns, "getFirstUnwatchedEpisode %s: %v", series, err)
		}
		writeJSON(w, fail)
		return
	}
	writeJSON(w, watchAllResponse{
		basicResponse: ks.answer(true),
		Path:          doc.Path,
		Title:         doc.Title,
	})
}

// CancelNextEpisode serves GET /cancel-next-episode: cancel the pending
// auto-advance (the server will NOT auto-load) while keeping nextEpisode
// populated so the client can still offer a manual "Play next". Query params:
// keystoneId, keystoneVersion. Always answers {success:true}.
func (ks *KeystoneServer) CancelNextEpisode(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	log.Debugf(ns, "cancel next episode %s %s", q.Get("keystoneId"), q.Get("keystoneVersion"))
	if s := ks.currentSession(); s != nil {
		s.CancelNextEpisode()
	}
	writeJSON(w, ks.answer(true))
}

// EditFolders serves GET /edit-folders: the desktop is to show the settings of the library.
func (ks *KeystoneServer) EditFolders(w http.ResponseWriter, r *http.Request) {
	ks.handleQueued(w, r, basicResponse{}, func(s DesktopSession) interface{} {
		s.EditLibraryDirectories()
		return basicResponse{Success: true}
	})
}

// maxIncrementalChanges is the live-delta journal cap (issue #38): when a
// device's pending journal exceeds this, /library answers a full resync
// instead of streaming a huge delta (a fresh full sync is cheaper than
// thousands of per-file changes, and it repairs any client that fell behind).
const maxIncrementalChanges = 1000

// Library serves GET /library: what a client has to know to have the same library as the server.
//
// A client that is new, asks for everything (forceFullSync), or is more than maxIncrementalChanges
// behind gets the whole library, with resync:true. Any other gets what has changed since it last
// asked, and the server forgets those changes.
func (ks *KeystoneServer) Library(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := client(q)
	if id == "" {
		noClient(w)
		return
	}
	a := libraryResponse{KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion}
	dev, err := ks.devices.GetDevice(id)
	if err != nil {
		log.Errorf(ns, "device %s: %v", id, err)
	}
	if dev == nil {
		writeJSON(w, a) // it has to pair first
		return
	}
	whole := dev.NeedsRefresh || q.Get("forceFullSync") != ""
	if !whole {
		waiting, err := ks.devices.GetDeviceChangeCount(id)
		if err != nil {
			log.Errorf(ns, "changes for %s: %v", id, err)
		}
		whole = waiting > maxIncrementalChanges
	}
	send := ks.incrementalSync
	if whole {
		send = ks.fullLibrarySync
	}
	changes, err := send(id, &a)
	if err != nil {
		log.Errorf(ns, "library for %s: %v", id, err)
		writeJSON(w, libraryResponse{KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion})
		return
	}
	if err := ks.devices.SetDeviceNeedsRefresh(id, false); err != nil {
		log.Errorf(ns, "library for %s: %v", id, err) // it gets everything once more
	}
	log.Debugf(ns, "library for %s: %d entries, whole=%t", id, len(changes), whole)
	a.Success, a.Resync, a.Changes = true, &whole, &changes
	writeJSON(w, a)
}

// fullLibrarySync is the whole library.
func (ks *KeystoneServer) fullLibrarySync(id string, a *libraryResponse) ([]interface{}, error) {
	docs, err := ks.library.GetLibraryList()
	if err != nil {
		return nil, err
	}
	all := make([]interface{}, len(docs))
	for i, d := range docs {
		c := *d
		c.ShortPath = d.Path
		if ks.Screenshot != nil {
			// The mobile app's library tiles render screenshotBase64. With ArtCap > 0
			// only the first ArtCap docs embed inline art; the rest stay
			// empty and the client lazy-loads them from /art?path= (artOnDemand).
			if ks.ArtCap <= 0 || i < ks.ArtCap {
				// Prefer a cached poster (issue #105) over the ffmpeg thumbnail so
				// these inline tiles match the lazy-loaded /art ones; a "" result
				// (no poster cached) falls back to the thumbnail.
				if ks.Poster != nil {
					c.ScreenshotBase64 = ks.Poster(d.Path)
				}
				if c.ScreenshotBase64 == "" {
					c.ScreenshotBase64 = ks.Screenshot(d.Path)
				}
			}
		}
		all[i] = &c
	}
	a.ArtOnDemand = ks.ArtCap > 0
	if err := ks.devices.SetDeviceTotalChangeCount(id, int64(len(docs))); err != nil {
		log.Errorf(ns, "library for %s: %v", id, err) // only the count in /status is off
	}
	return all, nil
}

// mapChanges turns journal entries into what clients get, from /library and from the /events SSE
// stream (issue #38). A removed file or folder is only its path; anything else comes whole, with
// the path it had before when it was moved.
func (ks *KeystoneServer) mapChanges(changes []*Change) []interface{} {
	out := make([]interface{}, 0, len(changes))
	for _, c := range changes {
		switch doc := c.Document.(type) {
		case string:
			out = append(out, changeDoc{ChangeType: c.ChangeType, Path: doc})
		case *MovedDoc:
			d := newChangeDoc(c.ChangeType, LibraryDoc{
				Type: doc.Type, Path: doc.NewPath, Series: doc.Series, Season: doc.Season, Episodes: doc.Episodes, AirDate: doc.AirDate, Part: doc.Part,
				Title: doc.Title, Subtitle: doc.Subtitle, Year: doc.Year, DateAdded: doc.DateAdded, DateModified: doc.DateModified,
			})
			d.OldPath = doc.OldPath
			out = append(out, d)
		case *LibraryDoc:
			out = append(out, newChangeDoc(c.ChangeType, *doc))
		default:
			log.Errorf(ns, "change %q of a %T", c.ChangeType, doc)
		}
	}
	return out
}

func newChangeDoc(change string, d LibraryDoc) changeDoc {
	now := time.Now().UnixMilli()
	return changeDoc{
		ChangeType: change, DocumentType: d.Type, Path: d.Path, ShortPath: d.Path, Series: d.Series, Season: d.Season, Episodes: d.Episodes,
		AirDate: d.AirDate, Part: d.Part, Title: d.Title, Subtitle: d.Subtitle, Year: d.Year,
		DateAdded: cmp.Or(d.DateAdded, now), DateModified: cmp.Or(d.DateModified, now),
	}
}

// incrementalSync is what has changed for a client, which is then forgotten.
func (ks *KeystoneServer) incrementalSync(id string, _ *libraryResponse) ([]interface{}, error) {
	changes, err := ks.devices.GetDeviceChanges(id)
	if err != nil {
		return nil, err
	}
	if err := ks.devices.ClearChanges(changes); err != nil {
		log.Errorf(ns, "changes of %s: %v", id, err) // it gets them again
	}
	return ks.mapChanges(changes), nil
}

// Events serves GET /events - the live-delta SSE stream (issue #38). Query
// params: keystoneId, keystoneVersion. It pushes one `delta` event per
// journal flush, each carrying the same compact changeDoc payloads as an
// incremental /library sync, and clears the journal on delivery (exactly
// like incrementalSync - a reconnecting client's /library poll covers any
// gap). A `library-changed` event is sent on connect so a client that just
// opened the stream immediately fetches one incremental /library. Read-only
// and paired-gated like /library: unpaired callers are rejected, so deltas
// never leak library contents to unpaired LAN clients. The client's own
// /status + /library polling remains the degraded fallback when the stream
// cannot be held (sleep, network drop - the browser reconnects EventSource
// automatically).
func (ks *KeystoneServer) Events(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	keystoneID := q.Get("keystoneId")
	keystoneVersion := q.Get("keystoneVersion")
	if keystoneID == "" || keystoneVersion == "" {
		writeJSON(w, basicResponse{Reason: "invalid-params"})
		return
	}
	log.Debugf(ns, "events %s %s", keystoneID, keystoneVersion)
	base := libraryResponse{Success: false, KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion}
	dev, err := ks.devices.GetDevice(keystoneID)
	if err != nil || dev == nil {
		writeJSON(w, base)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// Connected ping: the client fetches one incremental /library right away
	// (a device that just paired full-syncs; one that missed pushes while
	// offline drains its journal here).
	fmt.Fprintf(w, "event: library-changed\ndata: {\"connected\":true}\n\n")
	flusher.Flush()

	ch, unsub := ks.devices.SubscribeChanges(keystoneID)
	defer unsub()
	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			// Comment-only frame keeps intermediaries from closing an idle
			// stream.
			fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()
		case <-ch:
			changes, err := ks.devices.GetDeviceChanges(keystoneID)
			if err != nil {
				log.Errorf(ns, "getDeviceChanges failed: %v", err)
				continue
			}
			mapped := ks.mapChanges(changes)
			if err := ks.devices.ClearChanges(changes); err != nil {
				log.Errorf(ns, "clearChanges failed: %v", err)
			}
			if err := ks.devices.SetDeviceNeedsRefresh(keystoneID, false); err != nil {
				log.Errorf(ns, "setDeviceNeedsRefresh failed: %v", err)
			}
			if len(mapped) == 0 {
				continue
			}
			payload := struct {
				Changes []interface{} `json:"changes"`
			}{Changes: mapped}
			b, err := json.Marshal(payload)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: delta\ndata: %s\n\n", b)
			flusher.Flush()
		}
	}
}

// Art serves GET /art (issue #16 close-out): on-demand tile art for docs past
// the inline-art cap (ArtCap > 0 / config UPCAST_ART_CAP). It sits in the
// same tier as /library - read-only, keystoneId + keystoneVersion required -
// and validates path against the current library set, so it can never be
// used to thumbnail arbitrary files. It prefers a real cached poster /
// cover-art (issue #105, Poster hook) and falls back to the ffmpeg Screenshot
// thumbnail when none is cached. Answers {success:false} when not enabled (the
// default), for a path that is not a library doc, or when neither source
// yields art; {success:true, art:<base64>} otherwise.
// artPathTTL bounds how stale the /art path-validation set may be: a brand-new
// item's art can 404 for up to this long, then works. Library changes are rare
// relative to thumbnail requests, so this trades a little staleness for skipping
// a full GetLibraryList() on every /art call.
var artPathTTL = 30 * time.Second

// artPathKnown reports whether path is a current library item, using a cached
// path-set rebuilt at most every artPathTTL. /art used to run a full
// GetLibraryList() per thumbnail (O(images x library)); this makes it O(1).
func (ks *KeystoneServer) artPathKnown(path string) bool {
	ks.artPathMu.Lock()
	if ks.artPathSet != nil && time.Since(ks.artPathAt) < artPathTTL {
		_, ok := ks.artPathSet[path]
		ks.artPathMu.Unlock()
		return ok
	}
	ks.artPathMu.Unlock()
	docs, err := ks.library.GetLibraryList()
	if err != nil {
		return false
	}
	set := make(map[string]struct{}, len(docs))
	for _, d := range docs {
		if d != nil && d.Path != "" {
			set[d.Path] = struct{}{}
		}
	}
	ks.artPathMu.Lock()
	ks.artPathSet = set
	ks.artPathAt = time.Now()
	_, ok := set[path]
	ks.artPathMu.Unlock()
	return ok
}

// writeArtOK stamps a long immutable cache header (a month) on a resolved-art
// response so the WebView caches the thumbnail across reloads, then writes
// it. The art bytes for a path never change, so immutable is safe.
func writeArtOK(w http.ResponseWriter, art string) {
	w.Header().Set("Cache-Control", "public, max-age=2592000, immutable")
	writeJSON(w, map[string]interface{}{"success": true, "art": art})
}

func (ks *KeystoneServer) Art(w http.ResponseWriter, r *http.Request) {
	if allowCrossOriginRead(w, r) {
		return
	}
	q := r.URL.Query()
	if q.Get("keystoneId") == "" || q.Get("keystoneVersion") == "" || q.Get("path") == "" {
		writeJSON(w, basicResponse{Reason: "invalid-params"})
		return
	}
	if ks.ArtCap <= 0 {
		writeJSON(w, basicResponse{Success: false, Reason: "not-enabled"})
		return
	}
	if ks.Screenshot == nil && ks.Poster == nil && ks.SeriesPoster == nil && ks.Backdrop == nil {
		writeJSON(w, basicResponse{Success: false, Reason: "no-thumbnails"})
		return
	}
	path := q.Get("path")
	log.Debugf(ns, "art request %s", path)
	if !ks.artPathKnown(path) {
		w.Header().Set("Cache-Control", "no-store") // may become known after enrichment: never cache the miss
		if q.Get("raw") == "1" {
			http.Error(w, "not-in-library", http.StatusNotFound)
			return
		}
		writeJSON(w, basicResponse{Success: false, Reason: "not-in-library"})
		return
	}
	// Role selects which art the client wants. ?role=seriesPoster serves the
	// whole-show cover (issue #105 follow-up): a series TILE asks for it so it
	// shows the show art, not its first episode's per-episode still.
	// ?role=backdrop serves the wide TMDb backdrop (issue #99). Neither falls back
	// to anything else: no-art tells the client to keep what it shows. The default
	// role prefers a real cached poster / cover-art (issue #105) over the ffmpeg
	// thumbnail, and ?role=card tries the show cover first. The Poster hooks are
	// network-free (they only read what enrichment already downloaded).
	art, settled := ks.artFor(q.Get("role"), path)
	raw := q.Get("raw") == "1"
	if art == "" {
		w.Header().Set("Cache-Control", "no-store") // no art yet; may appear after enrichment
		if raw {
			http.Error(w, "no-art", http.StatusNotFound) // an <img> only learns a miss from the status
			return
		}
		writeJSON(w, basicResponse{Success: false, Reason: "no-art"})
		return
	}
	if !raw {
		writeArtOK(w, art) // {success, art}: the shape the PWA's lazy-load path (b64Art) renders
		return
	}
	width, ok := artWidths[q.Get("w")]
	if !ok {
		http.Error(w, "invalid-params", http.StatusBadRequest)
		return
	}
	if err := writeArtRaw(w, art, width, settled); err != nil {
		log.Errorf(ns, "art %s (role %q, w %d): %v", path, q.Get("role"), width, err)
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "bad-art", http.StatusInternalServerError)
	}
}

// ---------------------------------------------------------------------------
// Playlist endpoints (over HTTP - the server-owned playlist model shared by every client)
// ---------------------------------------------------------------------------
// The playlists are a server-owned model driven by the same PlaylistController
// the socket RPCs (createPlaylist / updatePlaylist / …) use, so the HTTP
// clients (PWA, native desktop) and the socket clients (old browser UI) all
// mutate one state and the existing playlistUpdated / playlistListUpdated
// events keep the socket UI in sync. These handlers REQUIRE a desktop session
// (the controller lives on it) and fail immediately without one, like
// /load-media. Reads (/playlists, /playlists/get) are classified T0 and
// mutations T1 for the #41 access-tier audit - never T2, or a phone PWA could
// not edit a playlist (see the PR notes).
//
// Security tiering is additive here: the routes are plain handlers today and
// plug into the single #41 gate when it lands; no per-handler auth is added
// in this change (existing keystone surface has none either).

// playlistID is a shared id-param parse: missing/non-numeric → ok=false.
func (ks *KeystoneServer) playlistID(q url.Values) (int64, bool) {
	id, err := strconv.ParseInt(q.Get("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// playlistSession runs a playlist operation against the current desktop
// session, answering {success:false, keystoneId, keystoneVersion} when no
// session is connected (fail-immediately, like /load-media) or the operation
// errors. Errors carry a static reason ("playlists-disabled",
// "playlist-not-found", "invalid-mode", …) clients can act on.
func (ks *KeystoneServer) playlistSession(w http.ResponseWriter, r *http.Request, run func(s DesktopSession) (interface{}, error)) {
	base := ks.answer(false)
	s := ks.currentSession()
	if s == nil {
		writeJSON(w, base)
		return
	}
	v, err := run(s)
	if err != nil {
		base.Reason = err.Error()
		writeJSON(w, base)
		return
	}
	writeJSON(w, v)
}

// Playlists serves GET /playlists - the [{id, name}] list (the playlist
// panel's row list). Fails with reason "playlists-disabled" while the
// PLAYLIST_ENABLED setting is explicitly false (the desktop.js gate).
func (ks *KeystoneServer) Playlists(w http.ResponseWriter, r *http.Request) {
	log.Debugf(ns, "playlists %s %s", r.URL.Query().Get("keystoneId"), r.URL.Query().Get("keystoneVersion"))
	ks.playlistSession(w, r, func(s DesktopSession) (interface{}, error) {
		list, err := s.PlaylistList()
		if err != nil {
			return nil, err
		}
		if list == nil {
			list = []PlaylistSummary{}
		}
		return struct {
			Success   bool              `json:"success"`
			Playlists []PlaylistSummary `json:"playlists"`
		}{Success: true, Playlists: list}, nil
	})
}

// PlaylistDetails serves GET /playlists/get?id=<int> - the full playlist doc
// (items with server-stamped exists) plus the current selection + repeat mode.
func (ks *KeystoneServer) PlaylistDetails(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id, ok := ks.playlistID(q)
	log.Debugf(ns, "playlist details %s %s id=%d", q.Get("keystoneId"), q.Get("keystoneVersion"), id)
	if !ok {
		writeJSON(w, basicResponse{Success: false, Reason: "invalid-params", KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion})
		return
	}
	ks.playlistSession(w, r, func(s DesktopSession) (interface{}, error) {
		pl, err := s.PlaylistDetails(id)
		if err != nil {
			return nil, err
		}
		return struct {
			Success  bool         `json:"success"`
			Playlist *PlaylistDoc `json:"playlist"`
		}{Success: true, Playlist: pl}, nil
	})
}

// CreatePlaylist serves GET /playlists/create?name=<urlenc> - creates a
// playlist and makes it current.
func (ks *KeystoneServer) CreatePlaylist(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := q.Get("name")
	log.Debugf(ns, "create playlist %s %s name=%s", q.Get("keystoneId"), q.Get("keystoneVersion"), name)
	if name == "" {
		writeJSON(w, basicResponse{Success: false, Reason: "invalid-params", KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion})
		return
	}
	ks.playlistSession(w, r, func(s DesktopSession) (interface{}, error) {
		pl, err := s.CreatePlaylist(name)
		if err != nil {
			return nil, err
		}
		return struct {
			Success  bool         `json:"success"`
			Playlist *PlaylistDoc `json:"playlist"`
		}{Success: true, Playlist: pl}, nil
	})
}

// UpdatePlaylist serves GET /playlists/update?id=<int>&name=<urlenc>&
// items=<urlenc-json-array> - rename + add + remove-item + reorder in one
// (whole-document commit, last-writer-wins). name and items are both optional:
// omitted name keeps the stored name, omitted items keeps the stored items.
func (ks *KeystoneServer) UpdatePlaylist(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id, ok := ks.playlistID(q)
	name := q.Get("name")
	var items []PlaylistItem
	itemsParam := q.Get("items")
	log.Debugf(ns, "update playlist %s %s id=%d", q.Get("keystoneId"), q.Get("keystoneVersion"), id)
	if !ok {
		writeJSON(w, basicResponse{Success: false, Reason: "invalid-params", KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion})
		return
	}
	if name == "" && itemsParam == "" {
		writeJSON(w, basicResponse{Success: false, Reason: "invalid-params", KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion})
		return
	}
	if itemsParam != "" {
		if err := json.Unmarshal([]byte(itemsParam), &items); err != nil {
			writeJSON(w, basicResponse{Success: false, Reason: "invalid-params", KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion})
			return
		}
	}
	ks.playlistSession(w, r, func(s DesktopSession) (interface{}, error) {
		if err := s.UpdatePlaylist(id, name, items); err != nil {
			return nil, err
		}
		return ks.answer(true), nil
	})
}

// RemovePlaylist serves GET /playlists/remove?id=<int> - removes a playlist
// (a fresh "Playlist #1" is auto-created when none remain).
func (ks *KeystoneServer) RemovePlaylist(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id, ok := ks.playlistID(q)
	log.Debugf(ns, "remove playlist %s %s id=%d", q.Get("keystoneId"), q.Get("keystoneVersion"), id)
	if !ok {
		writeJSON(w, basicResponse{Success: false, Reason: "invalid-params", KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion})
		return
	}
	ks.playlistSession(w, r, func(s DesktopSession) (interface{}, error) {
		if err := s.RemovePlaylist(id); err != nil {
			return nil, err
		}
		return ks.answer(true), nil
	})
}

// SelectPlaylist serves GET /playlists/select?id=<int> - loads a playlist as
// the current one.
func (ks *KeystoneServer) SelectPlaylist(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id, ok := ks.playlistID(q)
	log.Debugf(ns, "select playlist %s %s id=%d", q.Get("keystoneId"), q.Get("keystoneVersion"), id)
	if !ok {
		writeJSON(w, basicResponse{Success: false, Reason: "invalid-params", KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion})
		return
	}
	ks.playlistSession(w, r, func(s DesktopSession) (interface{}, error) {
		if err := s.SelectPlaylist(id); err != nil {
			return nil, err
		}
		return ks.answer(true), nil
	})
}

// SelectPlaylistItem serves GET /playlists/select-item?id=<urlenc> - sets the
// selected item within the current playlist (the "play from here" anchor for
// the server-owned next/prev). An empty id clears the selection.
func (ks *KeystoneServer) SelectPlaylistItem(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	itemID := q.Get("id")
	log.Debugf(ns, "select playlist item %s %s id=%s", q.Get("keystoneId"), q.Get("keystoneVersion"), itemID)
	ks.playlistSession(w, r, func(s DesktopSession) (interface{}, error) {
		if err := s.SelectPlaylistItem(itemID); err != nil {
			return nil, err
		}
		return ks.answer(true), nil
	})
}

// SetPlaylistRepeatMode serves GET /playlists/repeat-mode?mode=<off|on|one> -
// persists + applies the repeat mode.
func (ks *KeystoneServer) SetPlaylistRepeatMode(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mode := q.Get("mode")
	log.Debugf(ns, "set playlist repeat mode %s %s mode=%s", q.Get("keystoneId"), q.Get("keystoneVersion"), mode)
	if mode == "" {
		writeJSON(w, basicResponse{Success: false, Reason: "invalid-params", KeystoneID: ks.keystoneID, KeystoneVersion: KeystoneVersion})
		return
	}
	ks.playlistSession(w, r, func(s DesktopSession) (interface{}, error) {
		if err := s.SetPlaylistRepeatMode(mode); err != nil {
			return nil, err
		}
		return ks.answer(true), nil
	})
}

// ---------------------------------------------------------------------------
// Route registration
// ---------------------------------------------------------------------------

// routeInventory is the canonical list of every mobile API route pattern the
// KeystoneServer mounts - the inventory the server access-control audit
// (issue #41) consumes via Routes. It must stay in step with RegisterRoutes
// below: a route added there must be added here (and given a tier entry in
// internal/server/tiers.go), or the server-package inventory guard
// (inventory_test.go) fails the build. Torrent routes are listed
// unconditionally even though RegisterRoutes mounts them only when a torrent
// controller is wired - the inventory describes the endpoint surface, not the
// runtime mount.
var routeInventory = []string{
	// T0 read.
	"/status", "/library", "/devices", "/progress", "/receiver-patch.js", "/receiver-patch-version.js", "/app-version", "/receiver-log", "/receiver-debug", "/receiver-debug/qr", "/get.apk", "/get.apk/qr",
	"/mock", "/mock-receiver", "/mock-receiver/sample.mp4", "/mock-receiver/thumbs.jpg", "/mock-receiver/logo.png", "/mock-receiver/library", "/mock-receiver/scores", "/mock-receiver/certs", // desktop receiver dev/debug harness (/mock = friendly regular-UI alias)
	"/receiver-intro.mp4", // branded startup/loading clip the receiver plays

	// T1 control / transport.
	"/join-session", "/load-media", "/play", "/pause", "/stop", "/seek",
	"/volume", "/audio-boost", "/tracks", "/play-next", "/cancel-next-episode", "/set-progress",
	"/video-zoom", "/next-now", "/rescan", "/unpair",
	// T2 folder management.
	"/directories", "/directories/add", "/directories/set-min-duration",
	"/directories/remove", "/edit-folders",
	// #39 key management + pairing-code redemption.
	"/keys", "/keys/issue", "/keys/revoke", "/keys/rotate", "/pair-code",
	"/redeem-code",
	// Pairing lifecycle.
	"/pair", "/cancel-pair",
	// QR pairing (#50): loopback mint + phone-facing claim/confirm + registry.
	"/pair/qr.json", "/pair/qr.png", "/pair/claim", "/pair/confirm",
	"/paired-devices", "/paired-devices/revoke",
	// Library browse / tracks / subtitle / watched-state (#2/#16/#17/#30/#34/#36).
	"/browse", "/subtitle-style", "/track-list", "/select-subtitle",
	"/select-audio", "/watch-all", "/library/hide", "/library/unhide",
	"/library/hidden", "/events", "/art", "/mobile-client",
	// Torrents (#42) - listed unconditionally (see doc above).
	"/torrents", "/torrents/add", "/torrents/remove", "/torrents/media",
	// WebRTC signaling (#49) + allow-list management + settings + remote-access.
	"/rtc/config", "/rtc/offer", "/rtc/candidate", "/rtc/authorize",
	"/set-settings", "/remote-access",
	// Server-owned playlists.
	"/playlists", "/playlists/get", "/playlists/create", "/playlists/update",
	"/playlists/remove", "/playlists/select", "/playlists/select-item",
	"/playlists/repeat-mode",
}

// RegisterRoutes mounts the mobile endpoints on mux (/status, /join-session, /load-media, /rescan, /edit-folders, /pair, /cancel-pair, /unpair, /library), plus
// /mobile-client - the cloudbot discovery contract the Android app's
// MatchmakerDiscovery calls; served locally so the emulator rig (and any
// LAN client) can point the app at this server deterministically.
//
// Every route is wrapped in its tier gate here (authz.go - issue #39/#41):
// loopback callers pass all tiers, remote callers get the read/control cap
// and mutating routes need a valid manage-scope key. Session-lifecycle and
// discovery routes (/pair /cancel-pair /mobile-client) stay ungated so
// pairing keeps working remotely; /redeem-code presents the pairing code
// itself as the credential (one-time, rate-limited, short TTL).
func (ks *KeystoneServer) RegisterRoutes(mux *http.ServeMux) {
	// T0 - keyless read (polled constantly; no store lookup on this path).
	mux.HandleFunc("/status", ks.Gate(ks.Status, TierRead))
	mux.HandleFunc("/library", ks.Gate(ks.Library, TierRead))
	mux.HandleFunc("/devices", ks.Gate(ks.Devices, TierRead))
	mux.HandleFunc("/progress", ks.Gate(ks.Progress, TierRead))
	// T1 - control/transport (the remote cap without a key).
	mux.HandleFunc("/join-session", ks.Gate(ks.JoinSession, TierControl))
	mux.HandleFunc("/load-media", ks.Gate(ks.LoadMedia, TierControl))
	mux.HandleFunc("/play", ks.Gate(ks.Play, TierControl))
	mux.HandleFunc("/pause", ks.Gate(ks.Pause, TierControl))
	mux.HandleFunc("/stop", ks.Gate(ks.Stop, TierControl))
	mux.HandleFunc("/seek", ks.Gate(ks.Seek, TierControl))
	mux.HandleFunc("/volume", ks.Gate(ks.Volume, TierControl))
	mux.HandleFunc("/audio-boost", ks.Gate(ks.AudioBoost, TierControl))
	mux.HandleFunc("/tracks", ks.Gate(ks.Tracks, TierControl))
	mux.HandleFunc("/play-next", ks.Gate(ks.PlayNext, TierControl))
	mux.HandleFunc("/cancel-next-episode", ks.Gate(ks.CancelNextEpisode, TierControl))
	mux.HandleFunc("/set-progress", ks.Gate(ks.SetProgress, TierControl))
	mux.HandleFunc("/rescan", ks.Gate(ks.Rescan, TierControl))
	mux.HandleFunc("/unpair", ks.Gate(ks.Unpair, TierControl)) // T1-for-self
	// T2 - mutating (manage-folders key remotely; loopback always).
	mux.HandleFunc("/directories", ks.Gate(ks.Directories, TierManage))
	mux.HandleFunc("/directories/add", ks.Gate(ks.AddDirectory, TierManage))
	mux.HandleFunc("/directories/set-min-duration", ks.Gate(ks.SetMinDuration, TierManage))
	mux.HandleFunc("/directories/remove", ks.Gate(ks.RemoveDirectory, TierManage))
	mux.HandleFunc("/edit-folders", ks.Gate(ks.EditFolders, TierManage))
	// T3 - key management (localhost or admin-scope key).
	mux.HandleFunc("/keys", ks.Gate(ks.Keys, TierKeys))
	mux.HandleFunc("/keys/issue", ks.Gate(ks.IssueKey, TierKeys))
	mux.HandleFunc("/keys/revoke", ks.Gate(ks.RevokeKey, TierKeys))
	mux.HandleFunc("/keys/rotate", ks.Gate(ks.RotateKey, TierKeys))
	mux.HandleFunc("/pair-code", ks.Gate(ks.PairCode, TierKeys))
	// Pairing-code redemption is remote-reachable by design: presenting the
	// code IS the credential (one-time, rate-limited, 10-minute TTL).
	mux.HandleFunc("/redeem-code", ks.RedeemCode)
	// Session-lifecycle / discovery - ungated (pairing must work remotely).
	mux.HandleFunc("/pair", ks.Pair)
	mux.HandleFunc("/cancel-pair", ks.CancelPair)
	// QR pairing (issue #50): loopback-gated mint + phone-facing claim/
	// confirm (rate-limited) + the owner-facing paired-devices registry.
	// Registered plain like /pair, /cancel-pair: the whole-mux server
	// accessGate (internal/server/accessgate.go, tiered by tiers.go) tiers
	// them - claim/confirm are TierLifecycle (phone-reachable, exactly like
	// /pair); the mint + registry routes are TierManage (loopback-only) and
	// their handlers also self-check IsLoopback as a backstop.
	mux.HandleFunc("/pair/qr.json", ks.PairQRJSON)
	mux.HandleFunc("/pair/qr.png", ks.PairQRPNG)
	mux.HandleFunc("/pair/claim", ks.PairClaim)
	mux.HandleFunc("/pair/confirm", ks.PairConfirm)
	mux.HandleFunc("/paired-devices", ks.PairedDevices)
	mux.HandleFunc("/paired-devices/revoke", ks.PairRevoke)

	// Routes merged from main (issues #2/#16/#17/#30/#34/#36). These predate
	// the #39 inner gate above and lean on the server-layer accessGate (issue
	// #32's whole-mux tier gate, internal/server/accessgate.go); the T0/T1 ones
	// stay registered plain to preserve that mechanism - the two gates coexist -
	// while the mutating T2 management routes among them are ALSO inner-gated
	// below (#101 hardening, defense-in-depth). /browse additionally self-checks
	// loopback (isLoopbackRequest): as a bare-basename path the access gate would
	// otherwise treat it as media.
	mux.HandleFunc("/browse", ks.Browse)
	mux.HandleFunc("/subtitle-style", ks.SubtitleStyle)
	mux.HandleFunc("/track-list", ks.TrackList)
	mux.HandleFunc("/select-subtitle", ks.SelectSubtitle)
	mux.HandleFunc("/select-audio", ks.SelectAudio)
	mux.HandleFunc("/video-zoom", ks.VideoZoom)
	mux.HandleFunc("/next-now", ks.NextNow)
	mux.HandleFunc("/receiver-patch.js", ks.ReceiverPatch)
	mux.HandleFunc("/receiver-patch-version.js", ks.ReceiverPatchVersionScript) // idle auto-refresh probe
	mux.HandleFunc("/app-version", ks.AppVersion)                               // which server the TV app should load from / update from
	mux.HandleFunc("/receiver-log", ks.ReceiverLog)
	mux.HandleFunc("/receiver-debug", ks.ReceiverDebug)      // Settings "Send debug info" store+page
	mux.HandleFunc("/receiver-debug/qr", ks.ReceiverDebugQR) // QR of the debug phone URL
	mux.HandleFunc("/get.apk", ks.GetApk)                    // sideloadable Android TV app
	mux.HandleFunc("/get.apk/qr", ks.GetApkQR)               // QR of the APK download URL (Settings)
	mux.HandleFunc("/mock", ks.MockReceiver)                 // friendly alias in the regular UI
	mux.HandleFunc("/mock-receiver", ks.MockReceiver)
	mux.HandleFunc("/mock-receiver/sample.mp4", ks.MockReceiverSample)
	mux.HandleFunc("/mock-receiver/thumbs.jpg", ks.MockReceiverThumbs)
	mux.HandleFunc("/mock-receiver/logo.png", ks.MockReceiverLogo)
	mux.HandleFunc("/mock-receiver/library", ks.MockReceiverLibrary)
	mux.HandleFunc("/mock-receiver/scores", ks.MockReceiverScores)
	mux.HandleFunc("/mock-receiver/certs", ks.MockReceiverCerts)
	mux.HandleFunc("/receiver-intro.mp4", ks.ReceiverIntro)
	mux.HandleFunc("/watch-all", ks.WatchAll)
	// Library hide/unhide mutate persistent state and /library/hidden lists it -
	// T2 management (#34), double-gated at the inner keystone gate too (#101) so a
	// remote caller needs a valid manage-folders key even if the outer accessGate
	// is ever bypassed; loopback (the desktop UI) still passes.
	mux.HandleFunc("/library/hide", ks.Gate(ks.LibraryHide, TierManage))
	mux.HandleFunc("/library/unhide", ks.Gate(ks.LibraryUnhide, TierManage))
	mux.HandleFunc("/library/hidden", ks.Gate(ks.LibraryHidden, TierManage))
	mux.HandleFunc("/events", ks.Events)
	mux.HandleFunc("/art", ks.Art)
	mux.HandleFunc("/mobile-client", ks.MobileClient)

	// Torrent module (issue #42, milestone 1): mounted only when the
	// integration layer wired a controller (build-tagged engine enabled).
	if ks.Torrents != nil {
		mux.HandleFunc("/torrents", ks.TorrentsList)
		// add/remove mutate the library - T2 management, double-gated (#101).
		mux.HandleFunc("/torrents/add", ks.Gate(ks.TorrentsAdd, TierManage))
		mux.HandleFunc("/torrents/remove", ks.Gate(ks.TorrentsRemove, TierManage))
		mux.HandleFunc("/torrents/media", ks.TorrentsMedia)
	}
	mux.HandleFunc("/rtc/config", ks.RTCConfig)
	mux.HandleFunc("/rtc/offer", ks.RTCOffer)
	mux.HandleFunc("/rtc/candidate", ks.RTCCandidate)
	// WebRTC allow-list management (#49): the production caller for
	// Authorize/Revoke. Registered plain (self-checks loopback) like the #50
	// paired-devices registry; tiered TierManage in the access gate.
	mux.HandleFunc("/rtc/authorize", ks.RTCAuthorize)
	// /set-settings writes allow-listed registry settings; /remote-access exposes
	// the UPnP snapshot - both T2 management, double-gated (#101) so a remote
	// caller needs a manage-folders key (loopback/desktop UI still passes).
	mux.HandleFunc("/set-settings", ks.Gate(ks.SetSettings, TierManage))
	mux.HandleFunc("/remote-access", ks.Gate(ks.RemoteAccessRoute, TierManage))
	// Server-owned playlists. Reads T0 / mutations T1
	// in the #41 access-tier audit - never T2 (the phone PWA must be able to
	// build a queue). The single gate, when it lands, covers these routes.
	mux.HandleFunc("/playlists", ks.Playlists)
	mux.HandleFunc("/playlists/get", ks.PlaylistDetails)
	mux.HandleFunc("/playlists/create", ks.CreatePlaylist)
	mux.HandleFunc("/playlists/update", ks.UpdatePlaylist)
	mux.HandleFunc("/playlists/remove", ks.RemovePlaylist)
	mux.HandleFunc("/playlists/select", ks.SelectPlaylist)
	mux.HandleFunc("/playlists/select-item", ks.SelectPlaylistItem)
	mux.HandleFunc("/playlists/repeat-mode", ks.SetPlaylistRepeatMode)
}

// Routes returns the canonical mobile API route patterns (the inventory the
// server access-control audit, issue #41, consumes). Keep routeInventory in
// step with RegisterRoutes above; the server-package inventory guard
// (internal/server/inventory_test.go) cross-checks this list against the tier
// table in both directions.
func Routes() []string {
	out := make([]string, len(routeInventory))
	copy(out, routeInventory)
	return out
}

// ---------------------------------------------------------------------------
// WebRTC routes (issue #49 milestone 1): the LAN signaling path. T1
// stream/control capability in the #41 tier table; the #39 elevated-key
// check for remote callers lands with the tier middleware. All three answer
// 404 when WebRTC is disabled (ks.RTC == nil) so the surface is invisible.
// ---------------------------------------------------------------------------

// clientOnSameNetwork reports whether the request comes from a client on the
// same network as the server: loopback, a private LAN address (RFC1918 / ULA),
// a link-local address, or the Tailscale CGNAT range (100.64.0.0/10). In those
// cases direct LAN streaming already works, so the WebRTC "remote" path is
// unnecessary. A public source address means the client reached us over the
// internet (a different network), where WebRTC is the streaming path. Only a
// confident local classification returns true; anything unparseable keeps the
// remote option visible so a genuinely remote caller is never cut off.
func clientOnSameNetwork(r *http.Request) bool {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return true
	}
	// Tailscale CGNAT (100.64.0.0/10) is a private, authenticated mesh - the
	// same logical network, where a direct connection works (IsPrivate does not
	// cover the shared-CGNAT range, so check it explicitly).
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
		return true
	}
	return false
}

// allowCrossOriginRead lets a cross-origin browser page READ this endpoint's
// JSON. The receiver patch runs on the immutable CDN receiver page (a different
// origin) but fetches its browse data (library / progress / art / scores / certs
// / tracks) from THIS LAN server, so without an Access-Control-Allow-Origin the
// browser rejects the read and the on-TV browse falls back to demo/empty. The
// data is still gated by the route tier + clientOnSameNetwork; ACAO only permits
// the browser to expose an already-authorized response, so a public origin still
// cannot reach a same-network-only endpoint. For a preflighted request (a POST
// with a JSON content-type) it answers the OPTIONS preflight and returns true so
// the caller returns; same-origin callers (the mock, the PWA) are unaffected.
func allowCrossOriginRead(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Expose-Headers", "ETag")
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		// If-None-Match: the TV revalidates a peer server's library by ETag.
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, If-None-Match")
		w.Header().Set("Access-Control-Max-Age", "600")
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return false
}

// RTCConfig serves the ICE/TURN/relay config (GET /rtc/config). LocalClient is
// filled per-request so the PWA hides the WebRTC "remote" option when the caller
// is already on the same network (issue #49).
func (ks *KeystoneServer) RTCConfig(w http.ResponseWriter, r *http.Request) {
	if ks.RTC == nil {
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, map[string]interface{}{"error": ErrRTCNotEnabled.Error()})
		return
	}
	cfg := ks.RTC.RTCConfig()
	cfg.LocalClient = clientOnSameNetwork(r)
	writeJSON(w, cfg)
}

// RTCOffer answers an SDP offer (POST /rtc/offer). The caller's pubkey is
// verified against the allow-list before any PeerConnection is allocated.
func (ks *KeystoneServer) RTCOffer(w http.ResponseWriter, r *http.Request) {
	if ks.RTC == nil {
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, map[string]interface{}{"error": ErrRTCNotEnabled.Error()})
		return
	}
	var req RTCOfferRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"error": "invalid json: " + err.Error()})
		return
	}
	resp, err := ks.RTC.RTCOffer(&req)
	switch {
	case err == nil:
		writeJSON(w, resp)
	case errors.Is(err, ErrUnauthorized):
		w.WriteHeader(http.StatusForbidden)
		writeJSON(w, map[string]interface{}{"error": err.Error()})
	case errors.Is(err, ErrInvalidOffer):
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"error": err.Error()})
	default:
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]interface{}{"error": err.Error()})
	}
}

// RTCCandidate applies a trickled ICE candidate (POST /rtc/candidate).
// Non-trickle clients send none (see relay.go); the route
// exists for the HTTP path's fallback.
func (ks *KeystoneServer) RTCCandidate(w http.ResponseWriter, r *http.Request) {
	if ks.RTC == nil {
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, map[string]interface{}{"error": ErrRTCNotEnabled.Error()})
		return
	}
	var req struct {
		PeerID    string `json:"peerId"`
		Gen       uint32 `json:"gen"`
		Candidate string `json:"candidate"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"error": "invalid json: " + err.Error()})
		return
	}
	if err := ks.RTC.RTCCandidate(req.PeerID, req.Gen, req.Candidate); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]interface{}{"success": true})
}

// RTCAuthorize manages the WebRTC allow-list (issue #49): the production caller
// the allow-list needs (milestone 1 shipped Authorize/Revoke with no caller,
// so every offer was rejected). GET lists entries; POST {pubkey,name}
// authorizes; POST {pubkey,revoke:true} revokes. T2 management (loopback /
// desktop UI or an elevated #39 key): tiered TierManage by the server access
// gate, and the handler also self-checks loopback as a backstop - the same
// defense-in-depth as the #50 paired-devices registry. The allow-list stays
// fail-closed: it starts empty, so an unauthorized offer is rejected before any
// PeerConnection is allocated. 404 when WebRTC is disabled.
func (ks *KeystoneServer) RTCAuthorize(w http.ResponseWriter, r *http.Request) {
	if ks.RTC == nil {
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, map[string]interface{}{"error": ErrRTCNotEnabled.Error()})
		return
	}
	if !IsLoopback(r) {
		writeJSONStatus(w, http.StatusForbidden, basicResponse{Success: false})
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, map[string]interface{}{"success": true, "devices": ks.RTC.AuthorizedDevices()})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, `{"success":false}`, http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Pubkey string `json:"pubkey"`
		Name   string `json:"name"`
		Revoke bool   `json:"revoke"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || body.Pubkey == "" {
		writeJSON(w, basicResponse{Success: false})
		return
	}
	var err error
	if body.Revoke {
		err = ks.RTC.Revoke(body.Pubkey)
	} else {
		err = ks.RTC.Authorize(body.Pubkey, body.Name)
	}
	if err != nil {
		writeJSON(w, basicResponse{Success: false})
		return
	}
	if body.Revoke {
		log.Infof(ns, "webrtc device revoked: %s", body.Pubkey)
	} else {
		log.Infof(ns, "webrtc device authorized: %s (%s)", body.Pubkey, body.Name)
	}
	writeJSON(w, map[string]interface{}{"success": true, "devices": ks.RTC.AuthorizedDevices()})
}

// MobileClient serves the app's desktop-discovery contract
// ({"success":true,"clientList":[...]} - the cloudbot shape) with the
// server's own LAN IPs, so the app finds THIS server deterministically
// when its MatchmakerDiscovery endpoint is pointed here (the emulator rig
// patches the app's endpoint to http://<host>:5557/mobile-client).
func (ks *KeystoneServer) MobileClient(w http.ResponseWriter, r *http.Request) {
	ips := ks.localIPs()
	// The app filters clientList against its PAIRED desktop IPs (Keystone$10
	// matches Desktop.ip), and the pairing can have happened through any
	// address the app could reach (e.g. the emulator host alias 10.0.2.2) -
	// list the extra candidates too so a paired-but-odd-base desktop still
	// matches (rig: UPCAST_EXTRA_IPS=10.0.2.2).
	for _, ip := range ks.ExtraIPs {
		if ip == "" {
			continue
		}
		found := false
		for _, have := range ips {
			if have == ip {
				found = true
				break
			}
		}
		if !found {
			ips = append(ips, ip)
		}
	}
	writeJSON(w, map[string]interface{}{
		"success":    true,
		"clientList": ips,
	})
}

// Handler returns an http.Handler serving just the mobile API endpoints.
func (ks *KeystoneServer) Handler() http.Handler {
	mux := http.NewServeMux()
	ks.RegisterRoutes(mux)
	return mux
}

// autoPairSession approves pairing without a UI (the pair dialog is in the browser; headless, the server answers yes).
type autoPairSession struct{}

func (autoPairSession) SessionID() string                              { return "" }
func (autoPairSession) IsPlaying() bool                                { return false }
func (autoPairSession) PairWithDevice(keystoneID, name string) error   { return nil }
func (autoPairSession) CancelPairRequest(keystoneID string)            {}
func (autoPairSession) JoinSession(sessionID, deviceName string) error { return nil }
func (autoPairSession) DiscoverDevices() ([]CastDevice, error)         { return nil, nil }
func (autoPairSession) LoadMedia(mediaID string, startTime int, advanceSeason string, quality string) error {
	return nil
}
func (autoPairSession) LoadMediaWithSpecs(mediaID string, startTime int, advanceSeason string, quality string, specs DeviceSpecs) error {
	return nil
}
func (autoPairSession) CurrentQuality() string                              { return "" }
func (autoPairSession) QualityPresets() []QualityPresetInfo                 { return nil }
func (autoPairSession) DeviceSpecs() *DeviceSpecs                           { return nil }
func (autoPairSession) TranscodeStatus() *TranscodeStatus                   { return nil }
func (autoPairSession) Play() error                                         { return nil }
func (autoPairSession) Pause() error                                        { return nil }
func (autoPairSession) SeekTo(seconds float64) error                        { return nil }
func (autoPairSession) SetVolume(level float64) error                       { return nil }
func (autoPairSession) SetAudioBoost(gain float64) error                    { return nil }
func (autoPairSession) AudioBoostLevel() float64                            { return 1 }
func (autoPairSession) CastDevice() string                                  { return "" }
func (autoPairSession) Stop() error                                         { return nil }
func (autoPairSession) GetDuration() (float64, error)                       { return 0, nil }
func (autoPairSession) GetCurrentTime() (float64, error)                    { return 0, nil }
func (autoPairSession) VolumeLevel() float64                                { return 0 }
func (autoPairSession) MediaTitle() string                                  { return "" }
func (autoPairSession) SetSubtitles(on bool) error                          { return nil }
func (autoPairSession) SubtitlesActive() bool                               { return false }
func (autoPairSession) TrackList() ([]TrackInfo, []TrackInfo, error)        { return nil, nil, nil }
func (autoPairSession) SelectSubtitleTrack(identifier string) error         { return nil }
func (autoPairSession) SelectAudioTrack(identifier string) error            { return nil }
func (autoPairSession) EditLibraryDirectories()                             {}
func (autoPairSession) HasDesktopUI() bool                                  { return false }
func (autoPairSession) MediaID() string                                     { return "" }
func (autoPairSession) NextEpisode() *NextEpisode                           { return nil }
func (autoPairSession) NextEpisodeIn() int                                  { return 0 }
func (autoPairSession) PlayNext()                                           {}
func (autoPairSession) CancelNextEpisode()                                  {}
func (autoPairSession) CastDiagnostic() (string, string)                    { return "", "" }
func (autoPairSession) SetSubtitleStyle(size, color, position string) error { return nil }
func (autoPairSession) SetVideoScale(mode string) error                     { return nil }
func (autoPairSession) VideoScaleMode() string                              { return "normal" }
func (autoPairSession) PlayNextNow()                                        {}
func (autoPairSession) PlaylistList() ([]PlaylistSummary, error)            { return nil, nil }
func (autoPairSession) PlaylistDetails(id int64) (*PlaylistDoc, error)      { return nil, nil }
func (autoPairSession) CreatePlaylist(name string) (*PlaylistDoc, error) {
	return &PlaylistDoc{Name: name, Items: []PlaylistItem{}}, nil
}
func (autoPairSession) UpdatePlaylist(id int64, name string, items []PlaylistItem) error {
	return nil
}
func (autoPairSession) RemovePlaylist(id int64) error           { return nil }
func (autoPairSession) SelectPlaylist(id int64) error           { return nil }
func (autoPairSession) SelectPlaylistItem(itemID string) error  { return nil }
func (autoPairSession) SetPlaylistRepeatMode(mode string) error { return nil }
func (autoPairSession) PlaylistStatus() *PlaylistStatus         { return nil }
