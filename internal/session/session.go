package session

// session.go puts the parts together: library, playback, cast, subtitles and
// playlists. It implements the keystone DesktopSession interface.

import (
	"cmp"
	"encoding/base64"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/fs"
	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media"
	"github.com/DigitalCyberSoft/upcast/internal/media/encoder"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
	"github.com/DigitalCyberSoft/upcast/internal/store"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
)

// client is who a session tells what happens: the admin page, or nobody (headlessSession).
type client interface {
	ID() string
	Done() <-chan struct{}
	SendEvent(name string, data ...interface{}) error
	SendEventRaw(name string, data ...interface{}) error
	SendRPC(name string, args ...interface{}) (<-chan []interface{}, error)
}

// DesktopSession plays films: it has the library, one cast, and all that belongs to it. The server has
// one that is always there, and another for each admin page that is open.
type DesktopSession struct {
	m  *Manager
	s  client
	id string // protocol session id - also the media-route prefix

	st     *store.Store
	lib    *library.MediaLibrary
	pc     *media.PlaybackController
	tracks *subtitles.TracksManager
	cast   *CastSession
	loader *media.Loader
	pl     *store.PlaylistController

	// onClose ends what belongs to the client the session was made for.
	onClose []func()
	// onRecent is called when something was watched (watched is true) or the
	// library has something new. nil when the client does not show either.
	onRecent func(watched bool)

	// styleUnsub cancels the SUBTITLE_DEFAULT_STYLES subscription that
	// restyles a live cast session (issue #30); nil until wired.
	styleUnsub func()

	// reach is the cast-reachability watchdog (armed on each LOAD; surfaces a
	// firewall/Local-Network block as a /status diagnostic + castError event).
	reach *reachabilityWatchdog
	// inhibitor keeps the desktop awake while this session is actively casting
	// (engaged on PLAYING/BUFFERING, released on IDLE/stop/disconnect/unload,
	// and finally released+closed by Close). The wake-lock belongs to the cast
	// lifetime, not the UI connection: CloseUI leaves it engaged so a headless
	// (mobile-driven) cast keeps the machine awake.
	inhibitor wakeLocker

	mu     sync.Mutex
	closed bool
	// uiClosed marks the UI-facing teardown (CloseUI). Distinct from closed:
	// a session retired from its UI still serves the mobile API (its cast and
	// keystone state survive), so Close() must still be able to run later.
	uiClosed bool

	// ipAddress is the last loader-chosen LAN IP (the base of the media
	// URLs the cast device fetches).
	ipAddress string

	lastLoad       *loadArgs
	pendingNext    *store.Doc
	nextEpTimer    *time.Timer
	nextEpDeadline time.Time // when the headless auto-advance timer fires (for nextEpisodeIn)
	subtitleOffset int       // ms, setSubtitleOffset
	audioBoostGain float64   // cast audio loudness multiplier (1..2), 1 = off (SetAudioBoost)

	// qualityPresets/selectedPreset are the last load's PresetsFor output and
	// its selected index - the /status quality surface (contract quality /
	// qualityPresets). Empty/nil until a load lands; both are read under mu.
	qualityPresets []source.QualityPreset
	selectedPreset int // -1 when no preset is selected

	// transcode state + client device specs of the last load (refs #47,
	// surfaced additively on /status).
	deviceSpecs *keystone.DeviceSpecs
	transcode   *keystone.TranscodeStatus

	// advanceSeason is the season scope of the current playback chain (""
	// = unbounded, the default). A season-scoped "Watch All Season N" chain
	// sets it on load; onMediaComplete then stops at the season boundary
	// instead of advancing into the next season. It is carried forward on
	// each auto-advance and cleared by any load without a scope.
	advanceSeason string

	// closedCh is closed when the session tears down (stops the cast loop).
	closedCh chan struct{}
}

// wakeLocker is the sleep-inhibitor seam on DesktopSession: *fs.SleepInhibitor
// in production, a recording spy in tests. Engage/Release are safe to call
// repeatedly (idempotent); Close is the final release, called once when the
// whole session tears down.
type wakeLocker interface {
	Engage(reason string)
	Release()
	Close()
}

type loadArgs struct {
	path          string
	startTime     float64
	qualityPres   string
	advanceSeason string // season scope of the chain this load starts ("" = unbounded)
}

// nextEpisodeAutoAdvance is how long the headless (server-as-desktop) session
// waits after a series episode completes before auto-loading the next one. The
// window gives keystone clients time to show the next-episode prompt and veto
// (5s was too short to react). It is a var so tests can
// shorten it.
var nextEpisodeAutoAdvance = 10 * time.Second

// NewDesktopSession builds the session over the protocol session: playback
// controller + loader + cast adapter + tracks manager + playlist controller.
func NewDesktopSession(m *Manager, s client) *DesktopSession {
	ds := &DesktopSession{
		m:              m,
		s:              s,
		id:             s.ID(),
		st:             m.st,
		lib:            m.lib,
		closedCh:       make(chan struct{}),
		audioBoostGain: 1, // boost off by default
	}
	ds.cast = NewCastSession(ds)
	ds.pc = media.NewPlaybackController(ds.cast, m.cfg.Port)
	ds.tracks = subtitles.NewTracksManager()
	ds.loader = media.NewLoader(ds.id, ds.pc, m.cfg.Port)
	// Issue #43: thread the engine-free frontier lookup into the loader so
	// the direct media source caps every Range response to the safe
	// contiguous prefix of an in-progress download (the TV must never pull
	// past written bytes).
	ds.loader.FrontierFor = func(path string) (int64, bool) { return ds.lib.FrontierFor(path) }
	ds.pl = store.NewPlaylistController(m.st.Playlists(), m.st.Settings())

	// Robustness features: keep the desktop awake while casting, and detect a
	// silent "TV can't reach this desktop" firewall/Local-Network block.
	ds.inhibitor = fs.NewSleepInhibitor()
	ds.reach = newReachabilityWatchdog(ds.pc.MediaFetched, ds.IsPlaying, func(msg, url string) {
		// Reuse the existing cast-error path to the UI (relayCastMethods'
		// castError); /status carries the same message additively.
		_ = ds.s.SendEventRaw("castError", msg)
	})

	ds.applySettingsPolicies()
	ds.installSubtitleBackend()
	ds.wireSubtitleStyle()
	ds.wireEvents()
	ds.wireLoader()
	ds.wirePlaylist()
	ds.wireLibrary()
	return ds
}

// wireSubtitleStyle subscribes the session to the SUBTITLE_DEFAULT_STYLES
// setting (the single source of truth for size/color/position on every
// client - issue #30). Any writer of the key - settingsSet, the keystone
// /subtitle-style endpoint, the PWA's settings-sync - lands here and
// restyles the live cast session without reloading where the receiver
// supports it.
func (ds *DesktopSession) wireSubtitleStyle() {
	ds.styleUnsub = ds.st.Settings().Subscribe(store.KeySubtitleDefaultStyles, func(value interface{}) {
		if err := ds.cast.ApplySubtitleStyle(subtitles.ParseStyle(value)); err != nil {
			log.Debugf(ns, "subtitle restyle: %v", err)
		}
	})
}

// subtitleStyle returns the parsed SUBTITLE_DEFAULT_STYLES setting (the
// store default when unset).
func (ds *DesktopSession) subtitleStyle() *subtitles.Style {
	v, err := ds.st.Settings().Get(store.KeySubtitleDefaultStyles)
	if err != nil {
		return subtitles.DefaultStyle()
	}
	return subtitles.ParseStyle(v)
}

// applySettingsPolicies takes over the settings that say how films are played.
func (ds *DesktopSession) applySettingsPolicies() {
	settings, pc, loader := ds.st.Settings(), ds.pc, ds.loader
	pc.ScreenshotBackgroundEnabled = settingBool(settings, store.KeyScreenshotBackgroundEnabled, pc.ScreenshotBackgroundEnabled)
	pc.SplashImagesEnabled = settingBool(settings, store.KeySplashImagesEnabled, pc.SplashImagesEnabled)
	pc.SplashImages = ds.m.splash
	// Preferred audio language: fall back to the OS locale (English when
	// unknown) when the setting is unset/empty, so the audio auto-pick is on by
	// default instead of disabled. Derived at read time - never persisted into
	// the user's settings (an explicit user choice still wins).
	pc.PreferredAudioLanguage = preferredAudioLanguage(settings)
	// Preferred subtitle language: same locale-or-English fallback as audio, so
	// the auto-subtitle pick (TracksManager.SelectFirst) prefers the OS
	// language / English instead of just taking the first track. Derived at
	// read time; an explicit user choice still wins.
	loader.PreferredSubtitleLanguage = cmp.Or(settingString(settings, store.KeyPreferredSubtitleLanguage), defaultPreferredLanguage())
	loader.AutoLoadingSubtitlesEnabled = settingBool(settings, store.KeyAutoLoadingSubtitlesEnabled, loader.AutoLoadingSubtitlesEnabled)
	loader.AudioSurroundPolicy = cmp.Or(settingString(settings, store.KeyAudioSurroundPolicy), loader.AudioSurroundPolicy)
	loader.VideoEncodingSpeed = cmp.Or(settingString(settings, store.KeyVideoEncodingSpeed), loader.VideoEncodingSpeed)
	// Temporary transcode-height ceiling from config (UPCAST_MAX_TRANSCODE_HEIGHT;
	// 0 = off). A source taller than the cap is force-downscaled so a too-heavy
	// title (a 1080p 10-bit HEVC) plays.
	loader.MaxTranscodeHeight = ds.m.cfg.MaxTranscodeHeight
}

// wireEvents forwards the PlaybackController events to the UI.
func (ds *DesktopSession) wireEvents() {
	pc := ds.pc
	pc.OnLoaded = func(metadata *media.MediaMetadata, src source.MediaSource) {
		// The subtitle controller gets the media source's internal tracks
		// before the load completes.
		ds.syncTracksFromSource()
		if metadata != nil {
			ds.s.SendEvent("mediaLoaded", metadata)
		}
	}
	pc.OnUnloaded = func(path string, currentTime, duration float64) {
		// Media unloaded: no active cast - drop any reachability alarm and let
		// the machine sleep again.
		ds.reach.disarm()
		ds.inhibitor.Release()
		ds.s.SendEvent("mediaUnloaded")
		if path != "" {
			_ = ds.st.Progress().SetFileProgress(path, currentTime, duration)
		}
		ds.tracks.Reset()
		ds.cast.forgetSubtitlesOff()
		ds.recent(true)
	}
	// The receiver fetching the media proves the TV can reach this desktop -
	// clear the reachability watchdog. Logged as the positive counterpart to
	// the watchdog's "never fetched" line, so a cast that works is visible in
	// the log too (issue #106: confirms the receiver reached the media URL).
	pc.OnMediaFetch = func() {
		log.Infof(ns, "cast media fetched by receiver - reachable (media=%s)", ds.MediaID())
		ds.reach.disarm()
	}
	pc.OnPlaying = func() {
		ds.reach.disarm() // reaching PLAYING clears any reachability alarm
		ds.s.SendEvent("playing")
	}
	pc.OnPaused = func() { ds.s.SendEvent("paused") }
	pc.OnBuffering = func() { ds.s.SendEvent("buffering") }
	pc.OnProgress = func(t, d float64) {
		ds.s.SendEvent("progress", t, d)
		// Progress is NO LONGER persisted from this server-side poll of the receiver
		//. The client/receiver reports its own real playhead via /set-progress
		// (the patch beacons it on a real cast; the PWA and APK player already do), so
		// a client that disconnects simply stops reporting - the server can no longer
		// advance its position or promote it to FINISHED for footage the viewer never
		// watched. This event still drives the live seek bar (SendEvent) and the poll
		// still refreshes the in-memory /status position; only the persistent write is
		// gone. (maybeSaveProgress/storePosition are retained, dormant, so the poll
		// persist can be restored if a receiver ever plays without the patch beacon.)
	}
	pc.OnVolume = func(level float64, muted bool) {
		ds.s.SendEvent("volume", level, muted)
	}
	pc.OnComplete = func(path string) { ds.onMediaComplete(path) }
	pc.OnTrackAdded = func(tt string, t interface{}) {
		ds.s.SendEvent("trackAdded", tt, t)
	}
	pc.OnTrackRemoved = func(tt string, t interface{}) {
		ds.s.SendEvent("trackRemoved", tt, t)
	}
	pc.OnTrackSelected = func(tt string, t interface{}) {
		ds.s.SendEvent("trackSelected", tt, t)
	}

	ds.tracks.SetTrackListeners(
		func(t *subtitles.Track) { ds.s.SendEvent("trackAdded", "subtitle", t) },
		func(t *subtitles.Track) { ds.s.SendEvent("trackRemoved", "subtitle", t) },
		func(t *subtitles.Track) { ds.s.SendEvent("trackSelected", "subtitle", t) },
	)
}

// syncTracksFromSource feeds the media source's embedded subtitle tracks to
// the TracksManager.
func (ds *DesktopSession) syncTracksFromSource() {
	src := ds.pc.Source()
	if src == nil {
		return
	}
	internal := make([]subtitles.InternalTrack, 0, len(src.SubtitleTracks()))
	for _, st := range src.SubtitleTracks() {
		internal = append(internal, subtitles.InternalTrack{
			Identifier: st.Identifier,
			Language:   st.Language,
			Format:     st.Format,
			Track:      strconv.Itoa(st.Track),
			Supported:  st.Supported,
		})
	}
	ds.tracks.SetMediaSource(internal)
}

// wireLoader wires the Loader callbacks: the media profile comes
// from the native cast stack (cast.GetMediaProfile - never the UI), the
// ip-route from the cast session, and the events forward to the UI.
func (ds *DesktopSession) wireLoader() {
	l := ds.loader
	l.GetMediaProfile = func() (*source.Profile, error) {
		// The ACTIVE device's model/eureka-derived media profile drives the
		// transcode decision (refs #47): real HEVC/codec support, so the
		// engine no longer transcodes files the device plays natively. The
		// AC3 5.1 passthrough surround policy (issue #3) is preserved through
		// this profile - the model table's TV-class profiles advertise the
		// ac3/eac3 codecs, so a surround track still stream-copies while the
		// policy is "ac3" (the loader combines profile + policy).
		p := castProfileFrom(*ds.cast.MediaProfile())
		return &p, nil
	}
	l.PickIPRoute = func(urls []string) (string, error) {
		// When a cast session exists, the device tells us which route it
		// can reach; without one the
		// load proceeds with the first LAN IP (no session = the UI drives the user to cast first, but the load itself survives).
		if ip := ds.cast.LocalIP(); ip != "" {
			return ip, nil
		}
		if len(urls) == 0 {
			return "", errNoAddress
		}
		u := urls[0]
		if i := strings.IndexByte(u, ':'); i >= 0 {
			u = strings.TrimPrefix(u, "http://")
			if j := strings.IndexByte(u, ':'); j >= 0 {
				return u[:j], nil
			}
		}
		return "", errNoAddress
	}
	l.LocalSubtitles = func(path string) ([]media.SubtitleFile, error) {
		paths, err := ds.lib.GetSubtitlesInFolder(filepath.Dir(path))
		if err != nil {
			return nil, err
		}
		out := make([]media.SubtitleFile, 0, len(paths))
		for _, p := range paths {
			out = append(out, media.SubtitleFile{Path: p})
		}
		return out, nil
	}
	// Auto-attach sidecar subtitles at load time (refs #4): basename matches
	// win, a direct directory scan covers videos outside the store index,
	// and the whole-folder listing is the low-priority fallback.
	l.OnLocalSubtitles = ds.autoLoadSidecarSubtitles
	l.OnLoading = func() { ds.s.SendEvent("loaderLoading") }
	l.OnLoadComplete = func() { ds.s.SendEvent("loaderLoadComplete") }
	l.OnQualityPresets = func(presets []source.QualityPreset) {
		ds.s.SendEvent("loaderQualityPresets", qualityPresetsPayload(presets))
	}
}

// autoLoadSidecarSubtitles attaches the subtitle files discovered next to the
// loaded media to the TracksManager as external tracks (refs #4). The cast
// LOAD's SelectFirst/buildTracks then auto-picks the best one (preferred
// language), so subtitles appear on the TV without manual selection.
//
// Matching order:
//  1. basename matches from the store's subtitle index (Movie.en.srt next to Movie.mkv - getSubtitlesByFilename semantics);
//  2. a direct directory scan for basename matches, covering videos opened
//     outside any watched root (which the store index never sees);
//  3. the whole-folder listing, kept as a low-priority fallback only when no
//     basename match exists anywhere.
func (ds *DesktopSession) autoLoadSidecarSubtitles(path string, subs []media.SubtitleFile) {
	if ds.tracks == nil {
		return
	}
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	matches := func(p string) bool {
		return strings.Contains(strings.ToLower(p), strings.ToLower(stem))
	}
	candidates := make([]media.SubtitleFile, 0, len(subs))
	for _, sf := range subs {
		if matches(sf.Path) {
			candidates = append(candidates, sf)
		}
	}
	if len(candidates) == 0 {
		candidates = ds.scanSidecarDir(filepath.Dir(path), matches)
	}
	if len(candidates) == 0 {
		candidates = subs
	}
	seen := make(map[string]bool, len(candidates))
	for _, sf := range candidates {
		p := sf.Path
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		if subtitles.GetFormatByFilename(p) == "" {
			// Not a subtitle format we can serve - buildTracks skips it
			// anyway; don't surface a dead track in the UI.
			continue
		}
		if _, err := ds.tracks.AddExternalSubtitleFile(p); err != nil {
			log.Errorf(ns, "auto sidecar subtitle %s: %v", p, err)
		}
	}
}

// scanSidecarDir lists subtitle files directly inside dir whose path matches
// pred - the direct-directory fallback for videos outside the store index.
func (ds *DesktopSession) scanSidecarDir(dir string, pred func(string) bool) []media.SubtitleFile {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []media.SubtitleFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if subtitles.GetFormatByFilename(p) == "" || !pred(p) {
			continue
		}
		out = append(out, media.SubtitleFile{Path: p})
	}
	return out
}

func (ds *DesktopSession) wirePlaylist() {
	ds.pl.OnPlaylistUpdated(func(pl *store.Playlist, sel, mode string) {
		ds.s.SendEvent("playlistUpdated", pl, sel, mode)
	})
	ds.pl.OnPlaylistListUpdated(func(list []store.Doc) {
		ds.s.SendEvent("playlistListUpdated", list)
	})
	ds.pl.OnSelectedItemRemoved(func() {
		ds.pc.UnloadMedia(nil)
	})
}

func (ds *DesktopSession) wireLibrary() {
	ds.lib.OnWatchedDirectoriesUpdated(func(dirs []string) {
		if dirs == nil {
			dirs = []string{}
		}
		ds.s.SendEvent("watchedDirectoriesUpdated", dirs)
		ds.recent(false)
	})
	ds.lib.OnBusy(func() {
		ds.s.SendEvent("watchedDirectoriesScanning")
	})
	ds.lib.OnReady(func() {
		ds.s.SendEvent("watchedDirectoriesComplete")
		ds.recent(false)
	})
}

// start loads the playlist of last time.
func (ds *DesktopSession) start() { ds.pl.InitializePlaylist() }

// recent tells the client of a change to what was watched, or else to what is new.
func (ds *DesktopSession) recent(watched bool) {
	if ds.onRecent != nil {
		ds.onRecent(watched)
	}
}

// Close tears the session down. It is the single guaranteed
// release+close of the wake-lock: it runs for the boot headless session, for
// a live UI session at server shutdown, and for a session already retired by
// CloseUI (the cast/keystone survivor of the mobile API) - Release is a
// no-op when the cast already ended, so this is safe either way.
func (ds *DesktopSession) Close() {
	ds.mu.Lock()
	if ds.closed {
		ds.mu.Unlock()
		return
	}
	ds.closed = true
	close(ds.closedCh)
	ds.mu.Unlock()

	if ds.nextEpTimer != nil {
		ds.nextEpTimer.Stop()
	}
	ds.closeClient()
	ds.reach.disarm()
	ds.cast.Close()
	ds.pc.UnloadMedia(nil)
	ds.inhibitor.Release()
	ds.inhibitor.Close()
	ds.pl.Close()
	if ds.styleUnsub != nil {
		ds.styleUnsub()
		ds.styleUnsub = nil
	}
}

// CloseUI tears down the UI-facing parts of the session but keeps the cast
// session and the keystone state alive (headless: the mobile API keeps
// reporting sessionId/isPlaying from the server-owned cast client).
//
// The wake-lock intentionally survives CloseUI: it belongs to the cast
// lifetime, not the UI connection (issue #27). A UI that closes mid-cast must
// not free the host to sleep while the headless cast keeps playing - so the
// cast event loop also keeps running, releasing the lock on the cast's own
// IDLE/disconnect/unload events, and Close() releases+closes it when the
// whole session finally tears down. The closedCh channel is left open so the
// loop is not stopped.
func (ds *DesktopSession) CloseUI() {
	ds.mu.Lock()
	if ds.uiClosed || ds.closed {
		ds.mu.Unlock()
		return
	}
	ds.uiClosed = true
	ds.mu.Unlock()

	if ds.nextEpTimer != nil {
		ds.nextEpTimer.Stop()
	}
	ds.reach.disarm()
	ds.closeClient()
	ds.pl.Close()
}

// closeClient runs the onClose hooks, once.
func (ds *DesktopSession) closeClient() {
	ds.mu.Lock()
	hooks := ds.onClose
	ds.onClose = nil
	ds.mu.Unlock()
	for _, f := range hooks {
		f()
	}
}

// --- helpers -----------------------------------------------------------------

func (ds *DesktopSession) loadMedia(path string, startTime float64, preset, advanceSeason string) []interface{} {
	// Issue #43 readiness gate: refuse to load an in-progress download until
	// the readiness predictor says it is playable now (2-sample confirmed).
	// The PWA gates Play the same way; this is the server-side enforcement so
	// no client can start playback that outruns the download.
	if inProgress, streamable := ds.lib.InProgressGate(path); inProgress && !streamable {
		return []interface{}{"still-downloading"}
	}
	ds.mu.Lock()
	ds.lastLoad = &loadArgs{path: path, startTime: startTime, qualityPres: preset, advanceSeason: advanceSeason}
	// Each load re-declares the chain's season scope: a season-scoped
	// "Watch All Season N" keeps its boundary; any plain load clears it and
	// the auto-advance is unbounded again.
	ds.advanceSeason = advanceSeason
	// Loading new media invalidates any next-episode pending from the media
	// that was playing: stop its countdown and clear the /status nextEpisode
	// so it can't go stale. onMediaComplete re-arms when this media finishes.
	ds.pendingNext = nil
	if ds.nextEpTimer != nil {
		ds.nextEpTimer.Stop()
		ds.nextEpTimer = nil
	}
	ds.nextEpDeadline = time.Time{}
	// A fresh load invalidates the previous media's transcode state.
	ds.transcode = nil
	ds.mu.Unlock()

	res, err := ds.loader.LoadMediaByPath(path, startTime, preset)
	if err != nil {
		log.Errorf(ns, "loadMediaByPath %s: %v", path, err)
		return []interface{}{err.Error()}
	}
	ds.mu.Lock()
	ds.ipAddress = res.IP
	tc := buildTranscodeStatus(res.Source)
	ds.transcode = tc
	// Snapshot the loader's preset list (only presets that fit the source,
	// marked recommended/selected) for the /status quality surface. A failed
	// load keeps the previous snapshot, so /status keeps reporting the last
	// applied quality.
	ds.qualityPresets = res.QualityPresets
	ds.selectedPreset = res.SelectedPreset
	ds.mu.Unlock()
	// Media-source decision (issue #47/#106): the why behind HLS-vs-direct, so a
	// grep of one playback shows whether the receiver got a transcode/remux and
	// the reason (source codec/container). Lifecycle → info.
	if tc != nil {
		log.Infof(ns, "loadMedia %s @%.0fs preset=%q → direct=%t hls=%t transcodeV=%t transcodeA=%t remux=%t src=%s/%s",
			path, startTime, preset, tc.Direct, tc.HLS, tc.TranscodeVideo, tc.TranscodeAudio, tc.Remux, tc.SourceCodec, tc.SourceContainer)
	} else {
		log.Infof(ns, "loadMedia %s @%.0fs preset=%q → (no transcode decision)", path, startTime, preset)
	}
	return []interface{}{nil}
}

// buildTranscodeStatus summarises the factory decision + the host's encoder
// capability for /status (refs #47). nil when the source reports nothing.
func buildTranscodeStatus(src source.MediaSource) *keystone.TranscodeStatus {
	if src == nil {
		return nil
	}
	d, ok := src.(interface{ Decision() source.Decision })
	if !ok {
		return nil
	}
	dec := d.Decision()
	st := &keystone.TranscodeStatus{
		Direct:           dec.Direct,
		HLS:              dec.HLS,
		TranscodeVideo:   dec.TranscodeVideo,
		TranscodeAudio:   dec.TranscodeAudio,
		Remux:            dec.Remux,
		HLSRequiredTypes: dec.HLSRequiredTypes,
	}
	if md := src.Metadata(); md != nil {
		st.SourceContainer = md.Source.FormatName
		if len(md.Source.VideoTracks) > 0 {
			st.SourceCodec = md.Source.VideoTracks[0].Codec
		} else if len(md.Source.AudioTracks) > 0 {
			st.SourceCodec = md.Source.AudioTracks[0].Codec
		}
	}
	if hls, ok := src.(*source.TranscodeMediaSource); ok {
		if cfg := hls.HLSConfig(); cfg != nil && len(cfg.Groups) > 0 {
			for _, t := range cfg.Groups[0].Streams {
				if t.Type == "video" && t.Transcode {
					// What the pipeline actually emits today; the
					// hardware-encoder args are a deferred milestone.
					st.Encoder = t.Codec
					st.EncoderTier = "software"
					break
				}
			}
		}
	}
	cap := encoder.Cached()
	st.TranscodeAvailable = cap.Available
	if st.Encoder == "" {
		// Direct or remux-only: no encoder runs; report the pipeline's
		// actual encoder anyway so clients see the server's state.
		st.Encoder = "libx264"
		st.EncoderTier = "software"
	}
	// The capability record (what the host CAN do - validated hw encoders)
	// when it differs from the pipeline's current output.
	if cap.Available && cap.Tier == encoder.TierGPU {
		st.HardwareEncoder = cap.PreferredH264Encoder
		st.HardwareTier = string(cap.Tier)
	}
	st.Message = transcodeMessage(st)
	return st
}

// transcodeMessage renders the human badge string (plan: a readable line
// like "Transcoding - H.265→H.264").
func transcodeMessage(st *keystone.TranscodeStatus) string {
	if !st.TranscodeVideo && !st.TranscodeAudio {
		if st.Remux {
			return "Remuxing - codecs direct, container re-wrapped"
		}
		return ""
	}
	src := source.CodecLabel(st.SourceCodec)
	if src == "" {
		src = "the source"
	}
	dst := "H.264"
	if st.TranscodeAudio && !st.TranscodeVideo {
		dst = "AAC"
	}
	if !st.TranscodeAvailable {
		return "Transcoding needed (" + src + "→" + dst + ") but no usable ffmpeg encoder is available on this server."
	}
	return "Transcoding - " + src + "→" + dst + " (" + st.Encoder + ")"
}

// maybeSaveProgress persists the playback position to the
// progress store on 10s boundaries. Near the end it stores the full duration
// (FINISHED) rather than zero, so a watched title reads as finished - not as an
// ambiguous 0 - and never resumes at the tail (see storePosition).
func (ds *DesktopSession) maybeSaveProgress(t, duration float64) {
	v, ok := storePosition(t, duration)
	if !ok {
		return
	}
	src := ds.pc.Source()
	if src == nil {
		return
	}
	_ = ds.st.Progress().SetFileProgress(src.Path(), v, duration)
}

// markEpisodeFinished stores a finished progress record for path (progress ==
// duration) so episodeFinished()/resumeFor count it watched and it leaves
// Continue Watching. Duration comes from the live media, falling back to any
// duration already on the record; a no-op when no duration is known.
func (ds *DesktopSession) markEpisodeFinished(path string) {
	if path == "" {
		return
	}
	dur, err := ds.GetDuration()
	if err != nil || dur <= 0 {
		if _, d, e := ds.st.Progress().GetFileProgress(path); e == nil && d > 0 {
			dur = d
		}
	}
	if dur <= 0 {
		return
	}
	if err := ds.st.Progress().SetFileProgress(path, dur, dur); err != nil {
		log.Debugf(ns, "markEpisodeFinished %s: %v", path, err)
	}
}

// storePosition decides what to persist for a live playback position: within
// the last FinishedWindowSeconds it returns the full duration (the title is
// finished, so it reads as watched and drops off Continue Watching WITHOUT
// resuming at the tail, and WITHOUT the old zero that was indistinguishable
// from unwatched); otherwise the position on a 10s boundary. The very start
// (< 10s) is skipped so a just-started title leaves no 0 record. ok=false means
// "do not save this tick". FinishedWindowSeconds is the single constant the PWA
// reads from /status.finishedWindow, so client and server cannot drift apart.
func storePosition(t, duration float64) (float64, bool) {
	if duration > 0 && duration-t < keystone.FinishedWindowSeconds {
		return duration, true
	}
	pos := int(t)
	if pos < 10 || pos%10 != 0 {
		return 0, false
	}
	return float64(pos), true
}

// onMediaComplete goes on when a film has ended: with the playlist when there is one, else with the
// next episode, for which the viewer has a while to say no.
func (ds *DesktopSession) onMediaComplete(path string) {
	// Record the just-finished title as watched. The player's last near-end
	// progress save is 0 (progressForStore drops the tail so it leaves Continue
	// Watching), which episodeFinished()/resumeFor read as UNWATCHED, and the
	// next-episode advance loads the successor without an unload-save - so an
	// episode finished via auto-advance / the up-next prompt was never marked
	// watched. Store a finished record (progress == duration) so both WatchAll /
	// GetNextEpisode and Continue Watching agree it is done.
	ds.markEpisodeFinished(path)
	if _, ok := ds.pl.GetCurrentItem(); ok {
		ds.playlistNext(false)
		return
	}
	ds.mu.Lock()
	seasonScoped := ds.advanceSeason != ""
	ds.mu.Unlock()
	// Season-scoped chains ("Watch All Season N") advance within the season
	// and STOP at the boundary - the finale's successor is the next season's
	// E01 and is not an advance. Unscoped playback keeps the whole-series
	// advance.
	ep, found, err := ds.lib.GetNextEpisodeByPath(path)
	if seasonScoped {
		ep, found, err = ds.lib.GetNextEpisodeByPathWithinSeason(path)
	}
	if err != nil || !found {
		return
	}
	nextPath := ep.GetString("path")
	_, isHeadless := ds.s.(headlessSession)
	ds.mu.Lock()
	ds.pendingNext = &ep
	if ds.nextEpTimer != nil {
		ds.nextEpTimer.Stop()
	}
	if isHeadless {
		// Headless (server-as-desktop): there is no UI to answer the next-
		// episode prompt, so auto-play the next episode after the auto-advance
		// window. Clients reflect nextEpisode/nextEpisodeIn over /status and may
		// veto (/cancel-next-episode) or advance now (/play-next) before it.
		ds.nextEpDeadline = time.Now().Add(nextEpisodeAutoAdvance)
		ds.nextEpTimer = time.AfterFunc(nextEpisodeAutoAdvance, func() {
			ds.confirmNextEpisode()
		})
		log.Infof(ns, "next episode available: %s - auto-playing in %s (headless)", nextPath, nextEpisodeAutoAdvance)
	} else {
		// The page asks whether to go on; pendingNext
		// expires if the user does not confirm. No server auto-advance, so the
		// countdown (nextEpisodeIn) stays 0 - the client offers a manual play.
		ds.nextEpDeadline = time.Time{}
		ds.nextEpTimer = time.AfterFunc(15*time.Second, func() {
			ds.mu.Lock()
			ds.pendingNext = nil
			ds.mu.Unlock()
		})
		log.Debugf(ns, "next episode available: %s (waiting for UI confirm)", nextPath)
	}
	ds.mu.Unlock()

	// Show the receiver's native "up next" countdown on the TV during the
	// headless auto-advance window (custom receiver only; a no-op otherwise).
	// Server-driven, so it works regardless of which UI is casting; the actual
	// load is the auto-advance timer above, and the next LOAD's 'loading' event
	// dismisses the prompt on the receiver. Emitted after the lock so the socket
	// write never runs under ds.mu.
	if isHeadless {
		series := ep.GetString("series")
		if series == "" {
			series, _ = library.ParseShortTitleSubtitle(nextPath)
		}
		season, _ := strconv.Atoi(strings.TrimSpace(ep.GetString("season")))
		ds.cast.PromptNextEpisode(series, season, parseEpisodeNumbers(ep.GetString("episode")))
	}
}

// parseEpisodeNumbers turns a library episode field ("5", "05") into the
// receiver's episodes array; empty or unparseable yields nil, so the on-TV
// prompt then shows only the season line.
func parseEpisodeNumbers(s string) []int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return nil
	}
	return []int{n}
}

// playlistNext plays what comes next in the playlist. In the mode that repeats one title that is the
// same again, unless skip asks for another: a viewer who presses Next wants one.
func (ds *DesktopSession) playlistNext(skip bool) { ds.playItem(ds.pl.GetNextItem(skip)) }

// playItem plays an item of the playlist, or ends when there is none.
func (ds *DesktopSession) playItem(item store.Doc, ok bool) {
	if !ok {
		ds.pl.SetSelected("")
		ds.pc.UnloadMedia(nil)
		return
	}
	ds.pl.SetSelected(item.GetString("id")) // what comes after it is counted from here
	ds.loadMedia(item.GetString("path"), 0, "", "")
}

// confirmNextEpisode loads the pending next episode now. The
// headless auto-advance timer, the /play-next endpoint, the confirmNextEpisode
// RPC and the mobile confirm event all route here. The pending episode is
// captured (and consumed) BEFORE the countdown is cancelled: the other way round,
// cancelNextEpisode nil'd pendingNext before it was read and the load never fired.
func (ds *DesktopSession) confirmNextEpisode() {
	ds.mu.Lock()
	ep := ds.pendingNext
	ds.pendingNext = nil       // consume it: we are advancing to this episode
	ds.subtitleOffset = 0      // next episode restarts subtitle sync (no carry-over)
	season := ds.advanceSeason // the chain's season scope carries into the next episode
	ds.mu.Unlock()
	ds.cancelNextEpisode() // stop the countdown and notify the UI
	if ep == nil {
		return
	}
	ds.loadMedia(ep.GetString("path"), 0, "", season)
}

// cancelNextEpisode stops the pending auto-advance countdown (timer + deadline)
// but KEEPS pendingNext, so a client that vetoed the auto-advance can still
// offer a manual "Play next" (contract: /cancel-next-episode clears
// nextEpisodeIn, keeps nextEpisode). confirmNextEpisode consumes pendingNext
// itself before calling this; a fresh loadMedia clears it.
func (ds *DesktopSession) cancelNextEpisode() {
	ds.mu.Lock()
	if ds.nextEpTimer != nil {
		ds.nextEpTimer.Stop()
		ds.nextEpTimer = nil
	}
	ds.nextEpDeadline = time.Time{}
	ds.mu.Unlock()
	ds.s.SendEvent("cancelNextEpisode")
	// Dismiss the receiver's on-TV up-next prompt too (custom receiver only).
	// Reached on a veto and, before the load, on confirm - in both cases the
	// countdown should leave the screen.
	ds.cast.HideNextEpisode()
}

// pendingNextInfo snapshots the pending next episode's path and display title,
// or ("", "", false) when none is armed.
func (ds *DesktopSession) pendingNextInfo() (path, title string, ok bool) {
	ds.mu.Lock()
	ep := ds.pendingNext
	ds.mu.Unlock()
	if ep == nil {
		return "", "", false
	}
	path = ep.GetString("path")
	title = ep.GetString("title")
	if title == "" {
		title, _ = library.ParseShortTitleSubtitle(path)
	}
	return path, title, true
}

// cachedThumbnail returns a base64 JPEG from the image cache only - it never
// generates one (no ffmpeg), so it is safe on the /status hot path. "" on a
// miss (contract: next-episode art from the existing cache, "" if none, don't
// block). The library full-sync warms the "doc-screenshot:" cache for synced
// docs, so a paired client's next episode is usually already present.
func (ds *DesktopSession) cachedThumbnail(path, key string) string {
	if path == "" {
		return ""
	}
	if _, raw, ok := ds.st.ImageCache().Get(key + path); ok {
		return base64.StdEncoding.EncodeToString(raw)
	}
	return ""
}

// thumbnail returns a base64 JPEG thumbnail of path at the given max height,
// cached 30 days. On any error it returns "".
func (ds *DesktopSession) thumbnail(path string, key string, height int) string {
	if path == "" {
		return ""
	}
	cacheKey := key + path
	if _, raw, ok := ds.st.ImageCache().Get(cacheKey); ok {
		return base64.StdEncoding.EncodeToString(raw)
	}
	raw, err := media.Screenshot(path, media.ScreenshotOptions{
		Height:        height,
		Percentage:    0.2,
		HasPercentage: true,
	})
	if err != nil {
		return ""
	}
	if err := ds.st.ImageCache().Set(cacheKey, "jpeg", raw); err != nil {
		log.Errorf("upcast:session", "thumbnail cache: %v", err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// SubtitleOffset returns the current subtitle offset in ms.
func (ds *DesktopSession) SubtitleOffset() int {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	return ds.subtitleOffset
}

// IPAddress returns the last loader-chosen LAN IP.
func (ds *DesktopSession) IPAddress() string {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	return ds.ipAddress
}

// --- os details ---------------------------------------------------------------
