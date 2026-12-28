package session

// manager.go holds what the sessions share: the stores, the library and the
// keystone server. The HTTP app resolves the media routes against the current
// session.

import (
	"context"
	"encoding/base64"
	"errors"
	iofs "io/fs"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/discovery"
	"github.com/DigitalCyberSoft/upcast/internal/fs"
	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/library/titles"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media"
	"github.com/DigitalCyberSoft/upcast/internal/media/encoder"
	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
	"github.com/DigitalCyberSoft/upcast/internal/media/transcode"
	"github.com/DigitalCyberSoft/upcast/internal/metadata"
	"github.com/DigitalCyberSoft/upcast/internal/metadata/artcache"
	"github.com/DigitalCyberSoft/upcast/internal/rtc"
	"github.com/DigitalCyberSoft/upcast/internal/server"
	"github.com/DigitalCyberSoft/upcast/internal/store"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles/opensubtitles"
	"github.com/DigitalCyberSoft/upcast/internal/torrent"
	"github.com/DigitalCyberSoft/upcast/internal/upnp"
)

const ns = "upcast:session"

// Manager owns the desktop session lifecycle for the server.
type Manager struct {
	cfg config.Config
	st  *store.Store
	ks  *keystone.KeystoneServer
	lib *library.MediaLibrary
	// scanner is lib's file scanner; Close stops it so its fsnotify
	// instance and timers do not outlive the manager.
	scanner *library.FileScanner
	splash  []string
	upnp    upnpManager // UPnP port-map manager (issue #48); nil when disabled

	// torrentMgr is the build-tagged torrent engine (issue #42), nil when
	// disabled or not compiled in; closed with the manager.
	torrentMgr torrent.Manager

	mu       sync.Mutex
	desktop  *DesktopSession
	headless *DesktopSession // server-as-desktop session (no UI), installed at boot
	rtc      *rtc.Server     // WebRTC peer surface (issue #49); nil when disabled
	// retired are UI sessions whose browser closed but whose cast + keystone
	// state outlived the connection for the mobile API (see retireDesktop).
	// They keep their wake-lock alive while casting and are fully closed
	// (wake-lock released) when the server shuts down.
	retired []*DesktopSession

	probe *discovery.ProbeResponder // LAN probe responder (default-off); guarded by mu
	// probeStop ends a pending probe-responder retry (closed in Close), and
	// probeDone closes when that retry goroutine has exited.
	probeStop, probeDone chan struct{}

	reapStop chan struct{} // stops the periodic stray-transcode reaper (closed in Close)
}

// upnpManager is the UPnP surface the manager drives. It is an interface so
// tests can substitute a stub without real SSDP multicast.
type upnpManager interface {
	Start()
	Close()
	Status() upnp.RemoteAccessStatus
}

// newUpnpManager is a package var so tests can substitute a stub. The default
// wires the real manager.
var newUpnpManager = func(opts upnp.Options) upnpManager { return upnp.New(opts) }

// upnpManagerEnabled decides whether UPnP port forwarding runs at boot:
// the UPCAST_UPNP env var wins when set (UPCAST_UPNP=1 enables), otherwise
// the persisted UPNP_ENABLED setting (the PWA's remote-access toggle) is
// consulted. Strictly off by default - no manager, no SSDP traffic.
func upnpManagerEnabled(cfg config.Config, st *store.Store) bool {
	if cfg.UPnPSet {
		return cfg.UPnP
	}
	v, err := st.Settings().Get(store.KeyUPnPEnabled)
	if err != nil {
		return false
	}
	b, _ := v.(bool)
	return b
}

// NewManager builds them. reg may be nil (the keystone
// package supplies its default registration client).
//
// Keystone construction is network-free by design (refs #1): the first-boot
// registration with the discovery registry is deferred to StartKeystone, which
// the server main must call AFTER the HTTP listeners are bound so the registry
// POST can never delay startup on an offline or firewalled box.
func NewManager(cfg config.Config, st *store.Store, reg keystone.RegistrationClient) (*Manager, error) {
	// Transcode tool wiring (refs #47): pin the media packages' binaries to
	// the configured ffmpeg/ffprobe (UPCAST_FFMPEG / UPCAST_FFPROBE or the
	// PATH defaults) and detect the host's encode capability once at
	// startup - the first /status or load is never delayed by detection.
	if cfg.FFmpegPath != "" {
		media.FFmpegPath = cfg.FFmpegPath
		source.FFmpegPath = cfg.FFmpegPath
		encoder.SetFFmpegPath(cfg.FFmpegPath)
	}
	source.ABREnabled = cfg.CastABR
	source.SeekableEnabled = cfg.CastSeekable
	go source.SweepScratch()
	if cfg.FFprobePath != "" {
		media.FFprobePath = cfg.FFprobePath
		probe.FFprobePath = cfg.FFprobePath
	}
	if cfg.DataDir != "" {
		// Keyframe lists survive restarts: a stream-copy play (and the cast segment
		// map) reads the whole file to build one, up to ~2.4s for a 5 GB mkv.
		probe.SetKeyframeCacheDir(filepath.Join(cfg.DataDir, "cache", "keyframes"))
		go probe.PruneKeyframeCache(90 * 24 * time.Hour)
	}
	cap := encoder.Cached()
	log.Infof(ns, "transcode capability: available=%v tier=%s preferred=%s version=%s",
		cap.Available, cap.Tier, cap.PreferredH264Encoder, cap.FFmpegVersion)

	dirs, files := st.ScannerCollections()
	scanner := library.NewFileScanner(dirs, files, st.Settings())
	lib := library.NewMediaLibrary(scanner, st.Library(), st.Devices())
	// A library rename re-keys the progress record too, so resume survives
	// the move (issue #38 MOVED deltas).
	lib.MoveProgress = func(oldPath, newPath string) {
		_ = st.Progress().MovePath(oldPath, newPath)
	}
	// Episode-title enrichment (issue #35): opt-in, off by default. A stock
	// localhost install has MetadataEnabled=false (no outbound metadata
	// calls - issues #32/#39/#41 posture); the provider is additionally a
	// Noop without an API key. Failures degrade to the sanitized title.
	if cfg.MetadataEnabled {
		lib.SetTitleProvider(titles.NewProvider(cfg.TMDBAPIKey, st.EpisodeTitles()))
	}

	m := &Manager{
		cfg:     cfg,
		st:      st,
		lib:     lib,
		scanner: scanner,
		splash:  []string{},
	}

	// Optional UPnP port forwarding (issue #48), strictly opt-in: the env
	// var wins when set, otherwise the persisted UPNP_ENABLED setting (the
	// PWA's remote-access toggle). When enabled, pairing is NOT auto-approved
	// (a public port must not auto-pair strangers) and the manager is torn
	// down first in Close so the router map is removed on shutdown.
	upnpEnabled := upnpManagerEnabled(cfg, st)
	if upnpEnabled {
		m.upnp = newUpnpManager(upnp.Options{
			Port:         cfg.Port,
			LeaseSeconds: cfg.UPnPLeaseSeconds,
		})
		m.upnp.Start()
	}

	m.ks = keystone.NewWithOptions(
		&ksSettings{s: st.Settings()},
		&ksDevices{d: st.Devices()},
		&ksLibrary{l: lib},
		reg,
		keystone.Options{AutoPair: !upnpEnabled},
	)
	// Torrent module (issue #42): the build-tagged engine when enabled and
	// compiled in; nil otherwise (routes unmounted, /status unchanged). The
	// persistence store (milestone 2) is backed by the shared bbolt DB so
	// added torrents survive a restart; the core build's stub ignores it.
	torrentMgr, terr := torrent.New(cfg, torrent.NewStore(st.Collection(store.CollTorrents)))
	if terr != nil {
		log.Errorf(ns, "torrent module: %v", terr)
	}
	m.torrentMgr = torrentMgr
	if m.torrentMgr != nil {
		m.ks.Torrents = &ksTorrents{m: m.torrentMgr}
		log.Infof(ns, "torrent module enabled (downloads dir %s)", cfg.TorrentDownloadsDir)
	}
	m.ks.ExtraIPs = cfg.ExtraIPs
	m.ks.Version = cfg.Version // build-stamped release version, surfaced on /status
	m.ks.OnLaunchDesktop = m.onLaunchDesktop
	m.ks.HTTPPort = cfg.Port                     // the QR payload URLs must carry the real main port
	m.ks.ProgressDB = &ksProgress{st.Progress()} // module-50 progress DB (watched/resume)
	m.ks.Auth = &ksAuth{a: st.AuthKeys()}        // issue #39: the tier gate's key store
	m.ks.PublishLAN = cfg.PublishLAN             // issue #39/#32: remote read/control gate
	if m.upnp != nil {
		m.ks.RemoteAccess = m.upnp.Status
	}
	// Issue #113: expose the live OpenSubtitles-online enablement on /status so
	// the PWA Settings toggle mirrors the true current state.
	m.ks.OpenSubtitlesEnabled = m.OpenSubtitlesOnlineEnabled
	// Issue #43: expose the live in-progress streaming enablement on /status so
	// the PWA Settings toggle mirrors the true current state.
	m.ks.InProgressStreamingEnabled = m.InProgressStreamingEnabled

	// WebRTC peer surface (issue #49 milestone 1), default OFF: enabling it
	// is explicit consent to be reachable as a peer. The keystone /rtc/*
	// routes answer 404 while it stays nil.
	if cfg.WebRTC {
		var turn *rtc.TURNConfig
		if cfg.WebRTCTURNURL != "" {
			turn = &rtc.TURNConfig{
				URL:        cfg.WebRTCTURNURL,
				Username:   cfg.WebRTCTURNUsername,
				Credential: cfg.WebRTCTURNCredential,
			}
		}
		rtcSrv, err := rtc.NewServer(rtc.Config{
			LANOnly:    cfg.WebRTCLANOnly,
			TURN:       turn,
			Relays:     cfg.WebRTCRelays,
			UDPPortMin: 0, // the #48 UPnP coordination seam sets the range
			UDPPortMax: 0,
		}, &rtcSettings{s: st.Settings()}, cfg.Version)
		if err != nil {
			return nil, err
		}
		m.rtc = rtcSrv
		m.ks.RTC = rtcSrv
		// Media leg (issue #49 milestone 2): wire the mediaId→file resolver and
		// the ffmpeg encoder so an authorized offer naming a library file gets
		// an H.264/Opus track. Fail-closed - an unresolvable id ⇒ control-only.
		rtcSrv.SetMedia(rtcMediaResolver{lib: lib}, cfg.FFmpegPath, rtc.DefaultEncodeOptions())
		rtcSrv.StartNostr(context.Background())
	}

	// Headless: install the desktop session at boot so the mobile app's
	// keystone flow (join-session / load-media / status) runs against the
	// real cast machinery with no browser UI connected. A browser that
	// connects later replaces it (SetDesktopSession flushes queued ops).
	m.headless = NewDesktopSession(m, headlessSession{})
	m.mu.Lock()
	m.desktop = m.headless
	m.mu.Unlock()
	m.ks.SetDesktopSession(m.headless)
	m.headless.start()

	// The /library full-sync docs embed the media thumbnails (the mobile
	// app's tiles render screenshotBase64) - the headless session owns the
	// ffmpeg thumbnail generator and the image cache.
	m.ks.Screenshot = func(path string) string {
		return m.headless.thumbnail(path, "doc-screenshot:", 160)
	}
	// Issue #16 close-out: with UPCAST_ART_CAP=<N> the server embeds inline
	// art only on the first N full-sync docs and the client lazy-loads the
	// rest from /art?path= (advertised via libraryResponse.ArtOnDemand).
	// Default 0 = embed on every doc, exactly as before.
	m.ks.ArtCap = cfg.ArtCap

	// First-run default: watch ~/Downloads (in the background so a large
	// Downloads tree does not block boot). Gated by config so tests, which
	// build a bare config.Config, never scan the real home directory.
	if cfg.WatchDownloadsOnFirstRun {
		go maybeAddDownloadsFolder(st, lib)
	}

	// Resolved-metadata enrichment (issue #37 milestone 1): a default-off
	// hook on the library docs. The provider is chosen from settings
	// (METADATA_OFFLINE defaults true → NullProvider, no phone-home).
	if cfg.MetadataEnabled {
		metaColl := st.Collection(store.CollResolvedMeta)
		resolver := metadata.NewResolver(metaColl, metadata.ProviderFromSettings(st.Settings()))
		// Exact identity (refs #99): the anonymous OpenSubtitles moviehash ->
		// IMDb id, resolved ahead of the keyless Cinemeta/metahub name search so
		// a file with a known hash gets the right title. It reuses the subtitle
		// provider (anonymous XML-RPC, no key) and its live enable gate; only a
		// network metadata provider (Cinemeta) benefits from it.
		if resolver.Provider().Network() {
			resolver.SetHashIdentifier(newOSHashIdentifier(m.OpenSubtitles()))
		}
		enricher := metadata.NewEnrichmentResolver(resolver)
		// Poster / cover-art capture (issue #105): the resolver already records
		// provider poster/backdrop URLs; the art cache downloads them once, off
		// the scan path, under <DataDir>/artcache. Best-effort - an offline or
		// unconfigured provider resolves no art, so the cache stays empty and
		// /art keeps returning the ffmpeg thumbnail.
		artCache := artcache.New(filepath.Join(cfg.DataDir, "artcache"))
		enricher.SetArtFetcher(artCache)
		lib.SetEnricher(enricher)
		// /art prefers a cached poster over the thumbnail. The hook is
		// network-free on the request path (it only reads the cache); on a
		// miss it kicks a bounded background download so a doc resolved before
		// its poster was fetched self-heals for the next request. It returns
		// "" - the thumbnail fallback - whenever no real poster is cached.
		m.ks.Poster = func(path string) string {
			url := metadata.ResolvedPosterURL(metaColl, path)
			if url == "" {
				return ""
			}
			if b, ok := artCache.Read(url); ok {
				return base64.StdEncoding.EncodeToString(b)
			}
			go func() { _ = artCache.Fetch(url) }() // warm the cache for next time
			return ""
		}
		// /art?role=backdrop serves the wide TMDb backdrop (issue #99). Same
		// network-free read + lazy background warm as Poster, but keyed on the
		// backdrop URL and with no poster fallback - "" tells the PWA to keep
		// the blurred poster behind the player.
		m.ks.Backdrop = func(path string) string {
			url := metadata.ResolvedBackdropURL(metaColl, path)
			if url == "" {
				return ""
			}
			if b, ok := artCache.Read(url); ok {
				return base64.StdEncoding.EncodeToString(b)
			}
			go func() { _ = artCache.Fetch(url) }() // warm the cache for next time
			return ""
		}
		// /art?role=seriesPoster serves the whole-show cover so a series tile
		// shows the show art, not its first episode's still. Same network-free
		// read + lazy background warm as Poster; ResolvedSeriesPosterURL falls
		// back to the plain poster for a movie.
		m.ks.SeriesPoster = func(path string) string {
			url := metadata.ResolvedSeriesPosterURL(metaColl, path)
			if url == "" {
				return ""
			}
			if b, ok := artCache.Read(url); ok {
				return base64.StdEncoding.EncodeToString(b)
			}
			go func() { _ = artCache.Fetch(url) }() // warm the cache for next time
			return ""
		}
		log.Infof(ns, "resolved-metadata enrichment enabled (provider %q); poster cache %s", resolver.Provider().Name(), artCache.Dir())
	}

	// Windows: best-effort inbound-firewall self-heal (issue #8). Cast is
	// pull-based - the TV opens an inbound connection to this machine to
	// fetch the media - so the default Windows firewall silently breaks
	// casting unless the allow rule exists. The installer adds it at install
	// time (packaging/windows/upcast.iss); this re-asserts it for
	// portable/zip installs and after a "reset firewall defaults". It never
	// blocks boot and never raises UAC on its own: when adding needs
	// elevation the state is recorded (fs.FirewallSelfHealState) so the
	// cast-reachability diagnostic can point at the one-step fix. No-op on
	// other platforms (internal/fs/firewall_other.go); skipped when no real
	// ports are configured.
	if ports := fs.FirewallPortRange(cfg.CompatPort, cfg.Port); ports != "" {
		exe, err := os.Executable()
		if err != nil {
			log.Errorf(ns, "firewall self-heal: resolve executable: %v", err)
		} else {
			go func() {
				st := fs.EnsureCastFirewallRule(exe, ports)
				log.Infof(ns, "firewall self-heal: rule %s (program %s, ports %s)", st, exe, ports)
			}()
		}
	}

	// LAN probe responder (native mobile discovery):
	// default-off. When enabled, the server answers the Android app's
	// multicast probes so it can discover this machine without manual IP
	// entry (alongside the /mobile-client fallback). The probeResponse
	// name mirrors the /status computer name so both surfaces agree.
	if cfg.ProbeResponder {
		pc := discovery.FromServerConfig(cfg)
		// An explicit UPCAST_PROBE_NAME wins over the computer name setting: a fresh data
		// dir seeds that setting with the stock "Videostream for Linux", which then named a
		// new server that in the TV's picker instead of its configured name.
		if v, err := st.Settings().Get(keystone.KeyComputerName); err == nil && cfg.ProbeName == "" {
			if name, _ := v.(string); name != "" {
				pc.Name = name
			}
		}
		m.startProbe(pc)
	}

	// Belt-and-suspenders cleanup: periodically sweep any orphaned ffmpeg
	// transcode that outlived its session. The ownership teardown paths
	// (UnloadMedia, source swap on quality change, StopAll on shutdown)
	// should leave nothing; this is the net for anything that slips through.
	// The goroutines take the channel, not the field: Close nils the field.
	reapStop := make(chan struct{})
	m.reapStop = reapStop
	go m.reapStrayTranscodeLoop(reapStop)
	// One-time boot clean of duplicate library docs a prior churn left behind.
	go func() {
		t := time.NewTimer(6 * time.Second)
		defer t.Stop()
		select {
		case <-t.C:
			m.lib.DedupeLibraryByPath()
		case <-reapStop:
		}
	}()

	return m, nil
}

// probeStart is discovery.Start, swappable so a test can make the group join
// fail the way it does before the network is up.
var probeStart = discovery.Start

// probeRetryFirst and probeRetryMax set the probe-responder retry schedule:
// the first wait, then doubling up to the cap (vars so tests can shorten it).
var probeRetryFirst, probeRetryMax = time.Second, 30 * time.Second

// startProbe starts the LAN probe responder the TV app finds servers with.
// Joining the probe group needs a LAN interface, and at boot the server can
// start before Wi-Fi has an address: the join then fails ("setsockopt: no
// such device") and, without a retry, the server stayed undiscoverable until
// its next restart while everything else looked healthy. A network error is
// therefore retried (1s, doubling to probeRetryMax) until the join succeeds
// or the manager closes. A config error (a bad group address) is not.
func (m *Manager) startProbe(pc discovery.ProbeConfig) {
	resp, err := probeStart(context.Background(), pc)
	if err == nil {
		m.mu.Lock()
		m.probe = resp
		m.mu.Unlock()
		return
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		log.Errorf(ns, "probe responder disabled: %v", err)
		return
	}
	log.Errorf(ns, "probe responder not started, retrying until the network is up: %v", err)
	stop, done := make(chan struct{}), make(chan struct{})
	m.mu.Lock()
	m.probeStop, m.probeDone = stop, done
	m.mu.Unlock()
	go func() {
		defer close(done)
		delay := probeRetryFirst
		for attempt := 2; ; attempt++ {
			select {
			case <-stop:
				return
			case <-time.After(delay):
			}
			resp, err := probeStart(context.Background(), pc)
			if err != nil {
				if delay *= 2; delay > probeRetryMax {
					delay = probeRetryMax
				}
				continue
			}
			m.mu.Lock()
			select {
			case <-stop: // Close ran while this attempt was starting
				m.mu.Unlock()
				resp.Close()
				return
			default:
			}
			m.probe = resp
			m.mu.Unlock()
			log.Infof(ns, "probe responder started on attempt %d", attempt)
			return
		}
	}()
}

// reapInterval / reapMinAge tune the stray-transcode reaper. minAge is generous:
// a live module is KEPT by the session keep set regardless of age, so minAge only
// guards the brief window before a just-started module's id is reachable.
const (
	reapInterval = 90 * time.Second
	reapMinAge   = 120 * time.Second
)

// reapStrayTranscodeLoop runs the reaper on a ticker until Close.
func (m *Manager) reapStrayTranscodeLoop(stop <-chan struct{}) {
	t := time.NewTicker(reapInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if n := m.reapStrayTranscodes(); n > 0 {
				log.Infof(ns, "reaped %d stray transcode(s)", n)
			}
		}
	}
}

// reapStrayTranscodes builds the keep set from every live session's source and
// stops any registered transcode not in it (older than the age guard). Returns
// how many were reaped.
func (m *Manager) reapStrayTranscodes() int {
	m.mu.Lock()
	sessions := make([]*DesktopSession, 0, 2+len(m.retired))
	if m.desktop != nil {
		sessions = append(sessions, m.desktop)
	}
	if m.headless != nil && m.headless != m.desktop {
		sessions = append(sessions, m.headless)
	}
	sessions = append(sessions, m.retired...)
	m.mu.Unlock()

	keep := map[int64]bool{}
	for _, ds := range sessions {
		if ds == nil || ds.pc == nil {
			continue
		}
		for _, id := range ds.pc.SourceTranscodeIDs() {
			keep[id] = true
		}
	}
	return transcode.Reap(keep, reapMinAge)
}

// maybeAddDownloadsFolder adds ~/Downloads as a watched library root on first
// run - a one-time migration guarded by the DOWNLOADS_FOLDER_ADDED setting so a
// user who removes the folder is not re-added on the next boot. It watches with
// the default minimum video duration
// "Download Complete" watching of Downloads.
func maybeAddDownloadsFolder(st *store.Store, lib *library.MediaLibrary) {
	res := addDownloadsFolder(st, lib, os.Stat)
	switch res {
	case downloadsDenied:
		// The headline macOS failure (issue #7): the server is a child of the
		// .app GUI so the prompt can surface, but if the user still denies it
		// (or an earlier background run was denied silently) we must say so -
		// not silently skip the watch forever.
		log.Errorf(ns, "permission denied reading ~/Downloads (macOS: grant Files and Folders access in System Settings → Privacy & Security, then restart); the first-run watch is deferred, not cancelled")
	case downloadsAdded:
		log.Infof(ns, "watching ~/Downloads on first run (minimum video length %ds)", store.DefaultMinDuration)
	}
}

// downloadsResult classifies one first-run ~/Downloads attempt.
type downloadsResult int

const (
	downloadsSkipped downloadsResult = iota // already watched, disabled, or no-op
	downloadsMissing                        // folder absent - retry on a later boot
	downloadsAdded                          // now watched
	downloadsDenied                         // permission denied (macOS TCC) - surfaced, not silent
)

// addDownloadsFolder is the testable core of maybeAddDownloadsFolder. statFn
// is injectable so tests can simulate a TCC denial (os.Stat returning
// fs.ErrPermission) without a real macOS prompt. On a denial the one-shot
// DOWNLOADS_FOLDER_ADDED flag is NOT burned and DOWNLOADS_TCC_DENIED is set,
// so a later boot after the user grants access still applies the default.
func addDownloadsFolder(st *store.Store, lib *library.MediaLibrary, statFn func(string) (os.FileInfo, error)) downloadsResult {
	settings := st.Settings()
	if v, err := settings.Get(store.KeyDownloadsFolderAdded); err != nil || v == true {
		return downloadsSkipped
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return downloadsSkipped
	}
	downloads := filepath.Join(home, "Downloads")
	info, err := statFn(downloads)
	if err != nil {
		// os.Stat of ~/Downloads trips TCC on macOS (metadata is gated too);
		// a permission error is a denial, anything else (absent) just means
		// "retry a later boot". Leave both flags alone in either case.
		if errors.Is(err, iofs.ErrPermission) {
			_ = settings.Set(store.KeyDownloadsTCCDenied, true)
			return downloadsDenied
		}
		return downloadsMissing
	}
	if !info.IsDir() {
		return downloadsMissing
	}
	// Mark migrated before adding so a transient failure is not retried into a
	// loop; the folder stays removable like any other. A permission denial
	// below un-burns it again so the user's later grant still applies.
	if err := settings.Set(store.KeyDownloadsFolderAdded, true); err != nil {
		log.Errorf(ns, "persist %s: %v", store.KeyDownloadsFolderAdded, err)
	}
	if infos, err := lib.WatchedDirectoryInfos(); err == nil {
		for _, w := range infos {
			if w.Path == downloads {
				// Already watched. Keep the auto-added first-run root's minimum in sync
				// with the (possibly lowered) default, but only ever LOWER it so a smaller
				// value the user set by hand is preserved. This is what makes lowering
				// DefaultMinDuration re-import now-qualifying short episodes (kids shows).
				if w.MinDuration > store.DefaultMinDuration {
					if serr := lib.SetMinDuration(downloads, store.DefaultMinDuration); serr == nil {
						log.Infof(ns, "lowered ~/Downloads minimum video length to %ds (was %ds); re-importing now-qualifying titles", store.DefaultMinDuration, w.MinDuration)
					}
				}
				return downloadsSkipped // already watched (e.g. added manually)
			}
		}
	}
	if err := lib.AddDirectoryWithMinDuration(downloads, store.DefaultMinDuration); err != nil {
		// The directory enumeration inside the library add is the other TCC
		// trigger; treat an EPERM there as a surfaced denial instead of a
		// one-shot burn.
		if errors.Is(err, iofs.ErrPermission) {
			_ = settings.Set(store.KeyDownloadsFolderAdded, false)
			_ = settings.Set(store.KeyDownloadsTCCDenied, true)
			return downloadsDenied
		}
		log.Errorf(ns, "watch ~/Downloads: %v", err)
		return downloadsSkipped
	}
	// Success: clear any earlier denial so the surfaced nudge goes away.
	_ = settings.Set(store.KeyDownloadsTCCDenied, false)
	return downloadsAdded
}

// Keystone returns the keystone server (for route registration).
func (m *Manager) Keystone() *keystone.KeystoneServer { return m.ks }

// Library returns the media library (watched roots, scanner, store wiring).
func (m *Manager) Library() *library.MediaLibrary { return m.lib }

// SetTitleProvider overrides the episode-title provider installed from
// config (issue #35). Used by harnesses/tests to inject a fake provider;
// setting nil disables enrichment.
func (m *Manager) SetTitleProvider(p titles.EpisodeTitleProvider) {
	m.lib.SetTitleProvider(p)
}

// StartKeystone performs the keystone first-boot registration with the
// discovery registry and starts its periodic loops. The server main must
// call it AFTER the HTTP listeners are bound: construction is network-free
// by design, and running the registry POST on the boot path is what stalled
// startup ~8s on offline/firewalled boxes (refs #1). Safe to call once
// (subsequent calls are no-ops).
func (m *Manager) StartKeystone() { m.ks.Start() }

// Close stops the keystone loops, the RTC surface, the probe responder, and
// the library scanner, and fully closes every desktop session - the boot
// headless session, a live UI session, and the retired ones kept for the
// mobile API - so no wake-lock (or cast client) outlives the server.
func (m *Manager) Close() {
	if m.reapStop != nil {
		close(m.reapStop) // stop the stray-transcode reaper
		m.reapStop = nil
	}
	// UPnP first: the router map must be removed before the listeners die
	// (the shutdown closure calls this before os.Exit; the lease is the
	// backstop if the process is killed instead).
	if m.upnp != nil {
		m.upnp.Close()
	}
	if m.rtc != nil {
		m.rtc.Close()
	}
	m.mu.Lock()
	stop, done := m.probeStop, m.probeDone
	m.probeStop, m.probeDone = nil, nil
	m.mu.Unlock()
	if stop != nil {
		// End a pending probe-responder retry and wait for it: an attempt
		// may be mid-start, and nothing may start after Close returns.
		close(stop)
		<-done
	}
	m.mu.Lock()
	probe := m.probe
	m.probe = nil
	m.mu.Unlock()
	if probe != nil {
		probe.Close()
	}
	m.mu.Lock()
	var all []*DesktopSession
	for _, ds := range m.retired {
		all = append(all, ds)
	}
	m.retired = nil
	if m.headless != nil {
		all = append(all, m.headless)
	}
	if m.desktop != nil && m.desktop != m.headless {
		all = append(all, m.desktop)
	}
	m.mu.Unlock()
	for _, ds := range all {
		ds.Close()
	}
	if m.ks != nil {
		m.ks.Close()
	}
	if m.lib != nil {
		m.lib.Close()
	}
	if m.scanner != nil {
		m.scanner.Close()
	}
	if m.torrentMgr != nil {
		if err := m.torrentMgr.Close(); err != nil {
			log.Errorf(ns, "torrent module close: %v", err)
		}
	}
}

// RTC returns the WebRTC peer surface (nil when disabled).
func (m *Manager) RTC() *rtc.Server { return m.rtc }

// Desktop returns the current desktop session (nil when the UI is not
// connected).
func (m *Manager) Desktop() *DesktopSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.desktop
}

// SetSplashImages sets the remote splash-image URL list (fetched at boot, may be empty offline).
func (m *Manager) SetSplashImages(urls []string) { m.splash = urls }

// retireDesktop is invoked when a UI session's protocol connection ends. The
// UI-facing parts close (CloseUI), but the session's cast and keystone state
// survive for the mobile API - and so does its wake-lock while that cast is
// still playing (issue #27: closing the browser mid-cast must not let the
// host sleep under a mobile-driven cast). The session is fully closed - and
// its wake-lock released+closed - only at server shutdown (Close), so a
// retired session is never leaked awake.
func (m *Manager) retireDesktop(ds *DesktopSession) {
	ds.CloseUI()
	m.mu.Lock()
	if m.desktop == ds {
		m.desktop = nil
		log.Infof(ns, "desktop session %s closed (cast+keystone kept for mobile API)", ds.id)
	}
	m.retired = append(m.retired, ds)
	m.mu.Unlock()
}

// ResolveMedia returns the media controller for a session id (the HTTP app's /<sessionId>/media routing).
func (m *Manager) ResolveMedia(sessionID string) server.MediaController {
	ds := m.Desktop()
	if ds == nil || ds.id != sessionID {
		return nil
	}
	return ds.pc
}

// onLaunchDesktop is keystone's LAUNCH_DESKTOP hook.
// Headless: log it (a connected UI
// may arrive on its own and flush the queued request). The hint points at the
// PWA (/app/) - the legacy /ui web client was removed (refs #40).
func (m *Manager) onLaunchDesktop() {
	log.Infof(ns, "LAUNCH_DESKTOP: a keystone request is waiting for the desktop UI; open http://localhost:%d/app/ to resolve it", m.cfg.Port)
}

// ResolveFile resolves a bare basename against the media library (the mobile
// app's direct-cast media URLs).
func (m *Manager) ResolveFile(basename string) (string, bool) {
	return m.lib.ResolveByBasename(basename)
}

// FrontierFor returns the live safe contiguous prefix for a path (issue #43):
// 0 when the file is not an in-progress download. The HTTP app and the cast
// direct source both cap Range serving to it.
func (m *Manager) FrontierFor(path string) (int64, bool) {
	return m.lib.FrontierFor(path)
}

// InProgressStreamingEnabled reports, live from settings, whether the
// in-progress streaming feature (issue #43) is on: when true, the library
// scanner surfaces sequential in-progress downloads that have a usable
// contiguous prefix as playable items instead of excluding them until they
// finish. It reads the STREAM_IN_PROGRESS_ENABLED registry key (default false),
// backing the /status inProgressStreamingEnabled flag so the PWA Settings
// toggle mirrors the true current state. The scanner reads the same key per
// scan, so flipping it applies on the next (auto or manual) rescan.
func (m *Manager) InProgressStreamingEnabled() bool {
	return settingBool(m.st.Settings(), store.KeyStreamInProgressEnabled, false)
}

// OpenSubtitlesOnlineEnabled reports, live from settings, whether the
// OpenSubtitles provider may make outbound requests (issue #113). It is true
// when the feature master switch OPEN_SUBTITLES_ENABLED is on AND the user has
// opted in - either through the dedicated OPEN_SUBTITLES_ONLINE_ENABLED toggle
// (the PWA Settings control) or the legacy METADATA_OFFLINE=false gate. The
// default (toggle off + METADATA_OFFLINE true) keeps the no-phone-home stance
// and makes zero outbound requests. It backs the provider's live EnabledFunc
// and the /status openSubtitlesEnabled flag, so the toggle takes effect without
// a restart and mirrors the true current state.
func (m *Manager) OpenSubtitlesOnlineEnabled() bool {
	s := m.st.Settings()
	enabled := settingBool(s, store.KeyOpenSubtitlesEnabled, true)
	offline := settingBool(s, store.KeyMetadataOffline, true)
	online := settingBool(s, store.KeyOpenSubtitlesOnlineEnabled, false)
	return enabled && (online || !offline)
}

// OpenSubtitles builds the remote subtitle provider from settings (issue #100),
// wired into server.App for the local player's "Search online" subtitle source.
// The outbound gate is live (EnabledFunc → OpenSubtitlesOnlineEnabled): the
// provider issues zero requests until the user opts in, and the PWA toggle
// applies without a restart. A REST Api-Key selects the modern API; empty uses
// the anonymous XML-RPC backend - that backend selection stays fixed at boot,
// mirroring metadata.ProviderFromSettings.
func (m *Manager) OpenSubtitles() *opensubtitles.Provider {
	s := m.st.Settings()
	ua := "upcast v1"
	if m.cfg.Version != "" {
		ua = "upcast v" + m.cfg.Version
	}
	lang := settingString(s, store.KeyPreferredSubtitleLanguage)
	if lang == "" {
		// Same locale-or-English fallback the session applies to the preferred
		// subtitle setting, so the OpenSubtitles fetch language matches what the
		// player auto-selects instead of always defaulting to English.
		lang = defaultPreferredLanguage()
	}
	cfg := opensubtitles.Config{
		Enabled:     m.OpenSubtitlesOnlineEnabled(),
		EnabledFunc: m.OpenSubtitlesOnlineEnabled,
		APIKey:      settingString(s, store.KeyOpenSubtitlesAPIKey),
		Username:    settingString(s, store.KeyOpenSubtitlesUsername),
		Password:    settingString(s, store.KeyOpenSubtitlesPassword),
		Languages:   []string{lang},
		UserAgent:   ua,
	}
	return opensubtitles.New(cfg)
}

// settingBool reads a boolean setting, falling back to def on any error or type
// mismatch.
func settingBool(s *store.Settings, key string, def bool) bool {
	v, err := s.Get(key)
	if err != nil {
		return def
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return def
}

// settingString reads a string setting, returning "" when unset or not a string.
func settingString(s *store.Settings, key string) string {
	v, err := s.Get(key)
	if err != nil {
		return ""
	}
	if str, ok := v.(string); ok {
		return str
	}
	return ""
}

// Diagnostics gathers the live server state for the /diagnostics bundle (issue
// #108). It is wired into server.App.Diagnostics by the bootstrap. It makes no
// outbound call: the only network touch is the LAN mDNS cast discovery (bounded
// by its own timeout, empty offline), so the bundle builds headless and offline.
// Secret VALUES are never placed in the human-readable fields - only booleans/
// counts - and the exact secret strings ride in RedactValues so the renderer
// scrubs them from the whole bundle (log tail included).
func (m *Manager) Diagnostics() server.DiagnosticsData {
	d := server.DiagnosticsData{
		Version:           m.cfg.Version,
		DataDir:           m.cfg.DataDir,
		FFmpegPath:        m.cfg.FFmpegPath,
		FFprobePath:       m.cfg.FFprobePath,
		Port:              m.cfg.Port,
		CompatPort:        m.cfg.CompatPort,
		LocalIPs:          localIPv4s(),
		PublishLAN:        m.cfg.PublishLAN,
		MetadataEnabled:   m.cfg.MetadataEnabled,
		TMDBKeyConfigured: m.cfg.TMDBAPIKey != "",
		WebRTCEnabled:     m.rtc != nil,
		UPnPEnabled:       m.upnp != nil,
		TorrentEnabled:    m.torrentMgr != nil,
	}

	// Computer name (the user-facing device label surfaced on /status).
	if v, err := m.st.Settings().Get(keystone.KeyComputerName); err == nil {
		if name, _ := v.(string); name != "" {
			d.ComputerName = name
		}
	}

	// Library / scan summary.
	d.Scanning = m.lib.IsBusy()
	d.LastSyncUnixMs = m.lib.LastScanTime()
	d.MediaFileCount = int64FromAny(m.lib.ScanProgress()["totalMediaFiles"])
	if roots, err := m.lib.GetWatchedDirectories(); err == nil {
		d.WatchedRoots = roots
	}
	if recent, err := m.st.Progress().GetRecentlyWatched(5); err == nil {
		for _, rw := range recent {
			pct := 0
			if rw.Duration > 0 {
				pct = int(rw.Progress / rw.Duration * 100)
			}
			d.RecentWatched = append(d.RecentWatched, server.DiagRecentItem{
				Name: filepath.Base(rw.Path), Percent: pct,
			})
		}
	}

	// Cast: discovered receivers + the last reachability diagnostic.
	if ds := m.Desktop(); ds != nil {
		if devs, err := ds.DiscoverDevices(); err != nil {
			d.CastDiscoverError = err.Error()
		} else {
			for _, cd := range devs {
				d.CastDevices = append(d.CastDevices, server.DiagCastDevice{
					Name: cd.Name, Address: cd.Address, Model: cd.Model,
				})
			}
		}
		d.CastDiagnostic, d.CastDiagnosticURL = ds.CastDiagnostic()
		d.SessionID = ds.SessionID()
		d.DesktopConnected = ds.HasDesktopUI()
		d.Playing = ds.IsPlaying()
		d.NowPlayingTitle = ds.MediaTitle()
		d.NowPlayingPath = ds.MediaID()
		if t, err := ds.GetCurrentTime(); err == nil {
			d.CurrentTime = t
		}
		if dur, err := ds.GetDuration(); err == nil {
			d.Duration = dur
		}
	}

	// Feature secret presence (counts only) + the exact values to scrub.
	if keys, err := m.st.AuthKeys().List(); err == nil {
		d.AuthKeyCount = len(keys)
	}
	pubkeys := rtc.NewAuthorizer(&rtcSettings{s: m.st.Settings()}).List()
	d.WebRTCPubkeyCount = len(pubkeys)

	redact := []string{
		m.cfg.TMDBAPIKey,
		m.cfg.WebRTCTURNUsername,
		m.cfg.WebRTCTURNCredential,
	}
	if v, err := m.st.Settings().Get(store.KeyWebRTCAuthorized); err == nil {
		if raw, _ := v.(string); raw != "" {
			redact = append(redact, raw)
		}
	}
	for _, e := range pubkeys {
		redact = append(redact, e.Npub)
	}
	d.RedactValues = redact
	return d
}

// int64FromAny coerces the scanner's untyped ScanProgress counters to int64.
func int64FromAny(v interface{}) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

// localIPv4s returns the host's non-loopback IPv4 addresses (best-effort), for
// the diagnostics listen-surface summary. Never fails: an error yields nil.
func localIPv4s() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		if v4 := ipnet.IP.To4(); v4 != nil {
			out = append(out, v4.String())
		}
	}
	return out
}
