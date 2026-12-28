// The Upcast desktop UI — a 1:1 visible port of the Videostream server UI:
// placeholder backdrop image, orange header (logo, wordmark, icon bar), the
// centered playback view (indigo header + dark transport footer), the
// recent-media bar (continue watching / recent downloads), and the white
// dialogs (device picker, settings, file picker, resume, next episode).
// All state comes from the keystone HTTP API — the same contract the PWA
// and the mobile apps use.

package main

import (
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

const (
	windowW = 1280
	windowH = 800
)

type dialogKind int

const (
	dialogNone dialogKind = iota
	dialogDevices
	dialogSettings
	dialogFile
	dialogResume
	dialogNext
	dialogLanguage
)

type toastMsg struct {
	text  string
	until time.Time
}

type pendingCast struct {
	path     string
	title    string
	startAt  float64
	fromTile bool // tile click (vs file dialog)
}

// App is the full UI state. All mutation happens on the UI goroutine.
type App struct {
	th   *Theme
	cli  *Client
	acts chan func(*App)

	// server state (polled)
	st           Status
	docs         []Doc
	devices      []Device
	dirs         []Folder
	hidden       []HiddenItem // durable hide list (issue 34) — Settings → Hidden
	recent       []ProgressItem
	art          map[string]*image.Image      // decoded screenshotBase64 by path
	tileClicks   map[string]*widget.Clickable // persistent per-path tile clickables
	removeClicks map[string]*widget.Clickable // persistent per-path tile remove-X
	recentHidden map[string]bool              // session-local removed recent items
	polling      bool
	scanning     bool

	// local prefs
	prefScreenshotBg bool
	prefSubtitles    bool
	prefSubSize      int       // 0..5 (Tiny→Humongous)
	prefSubColor     int       // 0..4 (swatch)
	prefSubPos       int       // 0..3 (Bottom→Top)
	prefTheme        themeMode // Appearance: Auto / Light / Dark
	savedPrefs       prefs     // last-persisted snapshot (change detection)

	// subStyleSent is the last subtitle style ("size|color|position") either
	// pushed to the server or hydrated from it — the change-detection anchor
	// for the settings dialogs (issue #30). The server is authoritative; the
	// local prefs are an offline mirror.
	subStyleSent string

	// playback view state
	playing   bool // media loaded on the receiver
	curTitle  string
	curPath   string // status.mediaId — the authoritative current path
	curSub    string
	curTime   float64
	curDur    float64
	curVol    float64
	subsOn    bool
	connected string // device name ("Living Room TV"); "" = none
	sessionID string
	// Footer quality-dropdown state. The list is SERVER-provided
	// (status.qualityPresets — only presets that fit the loaded media), the
	// selection is applied via /load-media?quality=<id> (see playback.go).
	quality     int // index into qualityList (the applied preset, from /status)
	qualityList []QualityPresetInfo

	// pendingSeek is the last issued absolute /seek target: rapid ±30 taps
	// accumulate from it instead of the stale polled position (two quick +30
	// taps land at +60, not +30). applyStatus clears it once the polled
	// position catches up, decaying back to polled truth.
	pendingSeek    float64
	pendingSeekSet bool

	// media that will play once a device is chosen
	pending *pendingCast

	// recent bar
	recentTab                   int // 0 = continue watching, 1 = recent downloads
	recentRefresh, recentRescan iconBtn

	// playlist state — SERVER-owned (over the /playlists* HTTP surface): the panel renders the active playlist; every mutation goes to
	// the server so all clients (this app, the PWA, the browser UI) share one
	// queue. playlists = the list; playlist = the active playlist's details.
	playlists     []PlaylistSummary
	playlist      *PlaylistDoc
	playlistName  textInput
	plNameFocused bool // focus tracker for commit-on-blur renames
	plList        layout.List
	plClicks      map[string]*widget.Clickable // per-path row clickables (stable across reorders)
	plClearAll    widget.Clickable
	plAddFab      widget.Clickable
	plClearFab    widget.Clickable

	// dialogs
	dialog    dialogKind
	dlgDev    *dlgDevices
	dlgSet    *dlgSettings
	dlgFile   *dlgFile
	dlgResume *dlgResume
	dlgNext   *dlgNext
	dlgLang   *dlgLanguage

	// authorized-devices panel (issue #39)
	authKeys    []AuthKey                    // /keys listing
	authRows    map[string]*widget.Clickable // per-key row clickables (hover + stable address)
	revokeBtns  map[string]*widget.Clickable // per-key REVOKE button clickables
	authList    layout.List
	authCodeBtn widget.Clickable
	authCode    string // the last minted pairing code (shown until it expires)
	authCodeAt  time.Time

	// loading overlay + toasts
	loading string
	toasts  []toastMsg

	// next-episode state (server-authoritative — reflected from /status only).
	nextDismissed string // path the user vetoed via Cancel (suppresses re-prompt)

	// background
	bgImg   *image.Image
	bgOp    paint.ImageOp
	couch   *image.Image
	couchOp paint.ImageOp
	logo    *image.Image
	logoOp  paint.ImageOp

	// invalidate schedules the next frame (wired to the window); async
	// state changes (status polls, load completions) call it so the UI
	// never waits for a pointer event to repaint.
	invalidate func()

	// header widgets
	head headerState

	// persistent lists (scroll state)
	recentList layout.List
	devList    layout.List
	dirList    layout.List
	hiddenList layout.List
	fileList   layout.List

	// seeker/volume widgets
	seek                    seeker
	vol                     seeker
	playBtn, stopBtn, ccBtn iconBtn
	// footer transport (skip / seek±30 / next / stretch / language)
	prevBtn, back30Btn, fwd30Btn, nextBtn, stretchBtn, langBtn iconBtn
	stretched                                                  bool // scale-stretch toggle (UI-local; no server endpoint)
	// footer quality-wrapper (selection applied via /load-media quality; the
	// server is the authority — /status quality flips when the load lands)
	qualityOpen    bool
	qualityBtn     widget.Clickable
	qualBtns       []widget.Clickable // one per qualityList row (rebuilt on list change)
	playNextChip   widget.Clickable   // static "Play next" affordance (countdown == 0)
	nukeDisconnect widget.Clickable   // the nuke-transport "Disconnect" box

	// QR pairing (issue #50): cached QR + confirm code for the "Pair phone"
	// pane; the paired-devices registry for the "Paired devices" pane.
	qrImg         *image.Image
	qrInfo        *QRInfo
	qrFetchedAt   time.Time
	qrLoading     bool
	qrErr         string
	qrRefresh     widget.Clickable
	pairedDevs    []PairedDevInfo
	pairedErr     string
	pairedLoading bool
	pairedRefresh widget.Clickable
	pairedRevoke  map[string]*widget.Clickable // per-device revoke buttons

	// dialog widgets
	scrimClick                         widget.Clickable
	dlgDevRows                         []widget.Clickable
	dlgSetBtns                         [8]widget.Clickable
	dirRows                            map[string]*dirRow           // per-folder row state (clickable + minutes editor), keyed by path
	hiddenUnhide                       map[string]*widget.Clickable // per-path Un-hide buttons in Settings → Hidden
	dlgAddDir, dlgRemoveDir, dlgRescan widget.Clickable
	dlgSubSwitch, dlgBgSwitch          widget.Clickable
	themeClicks                        [3]widget.Clickable // Auto / Light / Dark selector
	subSizeClicks                      [6]widget.Clickable
	subColorClicks                     [5]widget.Clickable
	subPosClicks                       [4]widget.Clickable
	bgURLInput                         textInput
	tabClicks                          [2]widget.Clickable
}

// ui returns the frame callback. The caller owns the event loop.
func newApp(serverURL string) *App {
	a := &App{
		th:               newTheme(),
		acts:             make(chan func(*App), 64),
		art:              make(map[string]*image.Image),
		tileClicks:       make(map[string]*widget.Clickable),
		removeClicks:     make(map[string]*widget.Clickable),
		plClicks:         make(map[string]*widget.Clickable),
		dirRows:          make(map[string]*dirRow),
		authRows:         make(map[string]*widget.Clickable),
		revokeBtns:       make(map[string]*widget.Clickable),
		hiddenUnhide:     make(map[string]*widget.Clickable),
		recentHidden:     make(map[string]bool),
		prefScreenshotBg: true,
		prefSubtitles:    true,
	}
	// Persisted identity in ~/.upcast/desktop.json.
	id, prefs := loadPrefs()
	a.cli = newClient(serverURL, id)
	a.prefScreenshotBg = prefs.ScreenshotBg
	a.prefSubtitles = prefs.Subtitles
	a.prefSubSize = prefs.SubSize
	a.prefSubColor = prefs.SubColor
	a.prefSubPos = prefs.SubPos
	a.prefTheme = parseThemeMode(prefs.Theme)
	pal = paletteFor(a.prefTheme) // apply BEFORE the first frame
	if prefs.BgURL != "" {
		a.bgURLInput.SetText(prefs.BgURL)
	}
	a.savedPrefs = prefs

	// Icon button names (the iconBtn structs are zero-valued otherwise —
	// the name field drives the glyph lookup).
	a.head.cast = iconBtn{name: "cast"}
	a.head.theme = iconBtn{name: "brightness_auto"}
	a.head.settings = iconBtn{name: "settings"}
	a.head.help = iconBtn{name: "help"}
	a.head.bug = iconBtn{name: "bug_report"}
	a.playBtn = iconBtn{name: "play_arrow"}
	a.stopBtn = iconBtn{name: "stop"}
	a.ccBtn = iconBtn{name: "closed_caption"}
	a.prevBtn = iconBtn{name: "skip_previous"}
	a.back30Btn = iconBtn{name: "replay_30"}
	a.fwd30Btn = iconBtn{name: "forward_30"}
	a.nextBtn = iconBtn{name: "skip_next"}
	a.stretchBtn = iconBtn{name: "fullscreen"}
	a.langBtn = iconBtn{name: "subtitles"}
	a.recentRefresh = iconBtn{name: "refresh"}
	a.recentRescan = iconBtn{name: "video_library"}

	// Static art.
	a.couch = loadAssetPNG("orange-couch.png")
	a.couchOp = paint.NewImageOp(*a.couch)
	a.logo = loadAssetPNG("logo-color.png")
	a.logoOp = paint.NewImageOp(*a.logo)

	a.seek.onChange = func(f float64) {
		if a.curDur > 0 {
			a.seekTo(f * a.curDur)
		}
	}
	a.vol.onChange = func(f float64) { a.volTo(f) }
	a.vol.alt = true // .seeker.alt-style — the volume slider is grey, not orange

	// These lists stack their rows vertically (a bare layout.List defaults to a
	// horizontal axis, which lays rows side-by-side with unbounded width): the
	// watched-folders list, the authorized-devices list, the file-browser's
	// entry list, the device picker's rows, and the playlist queue's rows.
	a.dirList.Axis = layout.Vertical
	a.authList.Axis = layout.Vertical
	a.fileList.Axis = layout.Vertical
	a.devList.Axis = layout.Vertical
	a.plList.Axis = layout.Vertical
	return a
}

// --- prefs --------------------------------------------------------------------

type prefs struct {
	KeystoneID   string `json:"keystoneId"`
	ScreenshotBg bool   `json:"screenshotBg"`
	Subtitles    bool   `json:"subtitles"`
	SubSize      int    `json:"subSize"`
	SubColor     int    `json:"subColor"`
	SubPos       int    `json:"subPos"`    // 0..3 (Bottom→Top); offline mirror of the shared style
	Theme        string `json:"theme"`     // "auto" | "light" | "dark"
	NightMode    bool   `json:"nightMode"` // legacy toggle; migrated to Theme on load
	BgURL        string `json:"bgUrl"`
}

func prefsPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".upcast", "desktop.json")
}

func loadPrefs() (string, prefs) {
	p := prefs{ScreenshotBg: true, Subtitles: true, SubSize: 2}
	b, err := os.ReadFile(prefsPath())
	if err == nil {
		_ = json.Unmarshal(b, &p)
	}
	p = migrateTheme(p)
	if p.KeystoneID == "" {
		p.KeystoneID = newKeystoneID()
		savePrefs(p)
	}
	return p.KeystoneID, p
}

// migrateTheme maps the legacy nightMode bool onto the 3-way Theme choice. A
// fresh prefs file has neither set → Auto; a pre-3-way file with nightMode
// on → Dark; an explicit Theme always wins over the legacy flag.
func migrateTheme(p prefs) prefs {
	if p.Theme == "" {
		if p.NightMode {
			p.Theme = "dark"
		} else {
			p.Theme = "auto"
		}
	}
	return p
}

func savePrefs(p prefs) {
	dir := filepath.Dir(prefsPath())
	_ = os.MkdirAll(dir, 0o755)
	b, _ := json.MarshalIndent(p, "", "  ")
	_ = os.WriteFile(prefsPath(), b, 0o644)
}

// curPrefs snapshots the current pref-bearing state for change detection.
func (a *App) curPrefs() prefs {
	return prefs{
		KeystoneID:   a.cli.id,
		ScreenshotBg: a.prefScreenshotBg,
		Subtitles:    a.prefSubtitles,
		SubSize:      a.prefSubSize,
		SubColor:     a.prefSubColor,
		SubPos:       a.prefSubPos,
		Theme:        a.prefTheme.String(),
		BgURL:        a.bgURLInput.Text(),
	}
}

// setTheme swaps the active palette and remembers the choice. The change is
// persisted next frame by persistPrefs, and the continuous render repaints it
// immediately (no explicit Invalidate needed).
func (a *App) setTheme(m themeMode) {
	a.prefTheme = m
	pal = paletteFor(m)
}

// nextTheme cycles Auto → Light → Dark → Auto (the app-bar quick-toggle).
func (a *App) nextTheme() themeMode {
	return themeMode((int(a.prefTheme) + 1) % 3)
}

// watchOSTheme keeps Auto live: when the OS colour-scheme flips while the app
// runs, the palette is re-resolved on the UI goroutine — the desktop
// equivalent of the PWA's matchMedia change listener. One cheap OS read per
// tick (never per frame); in a pinned Light/Dark mode it is a no-op.
// autoThemeChanged reports whether the resolved Auto palette differs from the
// active one (the watchOSTheme decision, extracted for testing).
func autoThemeChanged(mode themeMode, active *Palette, osDark bool) bool {
	return mode == themeAuto && active.night != osDark
}

func (a *App) watchOSTheme() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		dark := osPrefersDark()
		a.do(func(a *App) {
			if autoThemeChanged(a.prefTheme, pal, dark) {
				a.setTheme(themeAuto)
			}
		})
	}
}

// persistPrefs writes prefs to disk when any settings control changed since the
// last save (a cheap comparable-struct compare, run once per frame).
func (a *App) persistPrefs() {
	if p := a.curPrefs(); p != a.savedPrefs {
		a.savedPrefs = p
		savePrefs(p)
	}
}

// --- async helpers -------------------------------------------------------------

func (a *App) do(fn func(*App)) { a.acts <- fn }

// act runs fn on the UI goroutine (called from the event loop).
func (a *App) drainActs() {
	for {
		select {
		case fn := <-a.acts:
			fn(a)
		default:
			return
		}
	}
}

// boot starts pairing/library load and the status poller.
func (a *App) boot() {
	go func() {
		// Pair with the server (auto-approved headless).
		var err error
		for i := 0; i < 3; i++ {
			if err = a.cli.Pair(); err == nil {
				break
			}
			time.Sleep(1500 * time.Millisecond)
		}
		if err != nil {
			a.do(func(a *App) { a.loading = "Could not reach the server — is Upcast running on port 5557?" })
			return
		}
		a.refreshAll()
		go a.poller()
	}()
	// Follow live OS light/dark flips while in Auto (parity with the PWA).
	go a.watchOSTheme()
}

func (a *App) refreshAll() {
	docs, err1 := a.cli.Library()
	recent, err2 := a.cli.ProgressRecent()
	devs, err3 := a.cli.Devices()
	dirs, err4 := a.cli.Directories()
	hidden, err5 := a.cli.HiddenFiles()
	a.do(func(a *App) {
		if err1 == nil {
			a.docs = docs
		}
		if err2 == nil {
			a.recent = recent
		}
		if err3 == nil {
			a.devices = devs
		}
		if err4 == nil {
			a.dirs = dirs
		}
		if err5 == nil {
			a.hidden = hidden
		}
	})
	// The server-owned playlist (the panel renders the ACTIVE playlist, which
	// may already hold items from another client).
	a.refreshPlaylist()
}

func (a *App) poller() {
	for {
		st, err := a.cli.Status()
		if err == nil {
			a.do(func(a *App) { a.applyStatus(st) })
		}
		time.Sleep(2 * time.Second)
	}
}

func (a *App) applyStatus(st *Status) {
	a.st = *st
	a.scanning = st.IsScanning
	if st.SessionID != "" {
		a.sessionID = st.SessionID
	}
	if st.MediaTitle != "" {
		a.curTitle = st.MediaTitle
	}
	// status.mediaId is the authoritative current path (the UI keys the
	// background art + resume/progress off it — no more title-stem guessing).
	if st.MediaID != "" {
		a.curPath = st.MediaID
	}
	if st.CurrentTime != nil {
		a.curTime = *st.CurrentTime
		// Consume a pending skip target once the polled position has caught
		// up to it — decay back to polled truth (see pendingSeek above).
		if a.pendingSeekSet && a.curTime >= a.pendingSeek-0.5 {
			a.pendingSeekSet = false
		}
	}
	if st.Duration != nil {
		a.curDur = *st.Duration
	}
	if st.Volume != nil {
		a.curVol = *st.Volume
	}
	if st.Subtitles != nil {
		a.subsOn = *st.Subtitles
	}
	// Server-owned quality picker: reflect the applied preset and the
	// selectable list. A quality change reloads the media, so the list can
	// shrink/grow — rebuild the row widgets when it does.
	if st.QualityPresets != nil {
		if len(st.QualityPresets) != len(a.qualityList) {
			a.qualBtns = make([]widget.Clickable, len(st.QualityPresets))
		}
		a.qualityList = st.QualityPresets
	}
	if st.Quality != nil {
		a.quality = 0
		for i, p := range a.qualityList {
			if p.ID == *st.Quality {
				a.quality = i
			}
		}
	}
	// Mirror the server's shared subtitle style into the settings dialogs
	// (the server is authoritative; prefs stay an offline mirror).
	if st.SubtitleStyle != nil {
		a.applySubtitleStyle(st.SubtitleStyle)
	}
	if !st.Success {
		return
	}
	// The active playlist changed elsewhere (or first load) — the panel
	// renders the server's active playlist, so re-fetch it. The fetch is
	// debounced by the 2s poll; refreshPlaylist runs in the background.
	if st.Playlist != nil {
		if a.playlist == nil || a.playlist.ID != st.Playlist.ID {
			a.refreshPlaylist()
		}
	}
	// Enter/leave the playback view by session state.
	if st.SessionID == "" {
		a.pendingSeekSet = false // session ended — no media to skip anymore
		if a.playing {
			a.playing = false
			a.loading = ""
		}
		a.dlgNext = nil
		a.nextDismissed = ""
		if a.dialog == dialogNext {
			a.dialog = dialogNone
		}
		return
	}
	if !a.playing && (a.loading != "" || st.SessionID != "") {
		// The session came up (a load landed, or the app booted into an
		// existing session): show the playback view.
		a.playing = true
		a.loading = ""
	}
	a.reflectNextEpisode()
}

// applySubtitleStyle mirrors the server's shared subtitle style into the
// settings dialogs (issue #30). The server is authoritative; the local
// prefs are an offline mirror. Unknown keys are left untouched (an older
// server omits the field; a future server may add axes). No push: the
// change came from the server.
func (a *App) applySubtitleStyle(s *SubtitleStyle) {
	if i := indexOfValue(subSizeValues, s.Size); i >= 0 {
		a.prefSubSize = i
	}
	if i := indexOfValue(subColorValues, s.Color); i >= 0 {
		a.prefSubColor = i
	}
	if i := indexOfValue(subPosValues, s.Position); i >= 0 {
		a.prefSubPos = i
	}
	a.subStyleSent = a.subStyleKey()
}

// subStyleKey renders the current dialog selections as the change-detection
// key ("size|color|position").
func (a *App) subStyleKey() string {
	return subSizeValues[a.prefSubSize] + "|" + subColorValues[a.prefSubColor] + "|" + subPosValues[a.prefSubPos]
}

// pushSubtitleStyleIfChanged sends the subtitle style to the server when any
// axis changed since the last sync (a user click — hydration keeps the key
// in sync, so server-originated changes never loop back).
func (a *App) pushSubtitleStyleIfChanged() {
	if a.subStyleKey() == a.subStyleSent {
		return
	}
	a.subStyleSent = a.subStyleKey()
	size := subSizeValues[a.prefSubSize]
	color := subColorValues[a.prefSubColor]
	pos := subPosValues[a.prefSubPos]
	go func() { _ = a.cli.SetSubtitleStyle(size, color, pos) }()
}

// indexOfValue returns the index of v in values, or -1.
func indexOfValue(values []string, v string) int {
	for i, x := range values {
		if x == v {
			return i
		}
	}
	return -1
}

// reflectNextEpisode mirrors the server's next-episode state onto the UI — the
// server is the sole authority (see the next-episode contract): it computes
// the next episode, arms the countdown, and auto-advances. The client only
// reflects status.nextEpisode + nextEpisodeIn and offers a veto/confirm; it
// does NOT detect or order episodes itself.
func (a *App) reflectNextEpisode() {
	ne := a.st.NextEpisode
	if ne == nil {
		if a.dialog == dialogNext {
			a.dialog = dialogNone
		}
		a.dlgNext = nil
		a.nextDismissed = ""
		return
	}
	// (Re)build when the target changes; refresh the live countdown each poll.
	if a.dlgNext == nil || a.dlgNext.path != ne.Path {
		nd := &dlgNext{path: ne.Path, title: ne.Title, series: a.curTitle}
		if ne.Art != "" {
			nd.art = decodeArt(ne.Art)
		}
		a.dlgNext = nd
		a.nextDismissed = "" // a new episode — allow the prompt again
	}
	a.dlgNext.countdown = a.st.NextEpisodeIn
	// countdown > 0 => modal prompt (over an empty surface, unless vetoed).
	// countdown == 0 => no modal; the static "Play next" chip in the playback
	// view offers a manual advance (cancelled, or autoplay off).
	if a.st.NextEpisodeIn > 0 && a.dialog == dialogNone && a.nextDismissed != ne.Path {
		a.dialog = dialogNext
	}
	if a.st.NextEpisodeIn <= 0 && a.dialog == dialogNext {
		a.dialog = dialogNone
	}
}

// playNextEpisode confirms the pending advance now (GET /play-next).
func (a *App) playNextEpisode() {
	a.dialog = dialogNone
	go func() { _ = a.cli.PlayNext() }()
}

// cancelNextEpisode vetoes the pending auto-advance (GET /cancel-next-episode);
// the server keeps NextEpisode populated so a manual Play next stays available.
func (a *App) cancelNextEpisode() {
	if a.dlgNext != nil {
		a.nextDismissed = a.dlgNext.path
	}
	a.dialog = dialogNone
	go func() { _ = a.cli.CancelNextEpisode() }()
}

// --- casting --------------------------------------------------------------------

func (a *App) cast(path, title string, startAt float64) {
	a.pending = &pendingCast{path: path, title: title, startAt: startAt, fromTile: true}
	if a.sessionID == "" {
		a.openDeviceDialog()
		return
	}
	a.loadPending()
}

func (a *App) openDeviceDialog() {
	a.dlgDev = &dlgDevices{}
	a.dialog = dialogDevices
	// Refresh the device list (SORTED — the mDNS discovery order shuffles
	// between scans and blind taps must never hit a different row).
	go func() {
		devs, err := a.cli.Devices()
		if err == nil {
			sort.Slice(devs, func(i, j int) bool {
				return devs[i].Name < devs[j].Name
			})
		}
		a.do(func(a *App) {
			if err == nil {
				a.devices = devs
			}
			a.dlgDev.refreshed = true
		})
	}()
}

func (a *App) loadPending() {
	if a.pending == nil {
		return
	}
	p := a.pending
	a.pending = nil
	a.dialog = dialogNone
	a.loading = "Loading " + filepath.Base(p.path) + "…"
	qual := a.qualityID() // snapshot on the UI thread; the load runs in a goroutine
	go func() {
		_ = a.cli.LoadMedia(p.path, p.startAt, qual)
	}()
}

func (a *App) playNow(path, title string, startAt float64) {
	a.curTitle = title
	a.curPath = path
	a.curSub = ""
	a.nextDismissed = ""
	a.loading = "Connecting…"
	qual := a.qualityID() // snapshot on the UI thread; the load runs in a goroutine
	go func() {
		// Ensure a session exists (join if needed), then load.
		st, _ := a.cli.Status()
		if st == nil || st.SessionID == "" {
			a.do(func(a *App) {
				a.openDeviceDialog()
				a.pending = &pendingCast{path: path, title: title, startAt: startAt}
			})
			return
		}
		_ = a.cli.LoadMedia(path, startAt, qual)
	}()
}

// qualityID returns the selected preset identifier ("" = Original / no preset)
// so new loads keep the viewer's choice. Reads the server-provided list.
func (a *App) qualityID() string {
	if a.quality >= 0 && a.quality < len(a.qualityList) {
		return a.qualityList[a.quality].ID
	}
	return ""
}

func (a *App) connectAndLoad(device string) {
	a.loading = "Connecting to " + device + "…"
	go func() {
		err := a.cli.JoinSession(device)
		if err != nil {
			// The join may still have landed server-side (the TV's slow
			// 2-13s answers can outlast the HTTP wait) — recover by
			// checking /status for the session before giving up.
			st, serr := a.cli.Status()
			if serr != nil || st.SessionID == "" {
				a.do(func(a *App) {
					a.loading = ""
					a.toast("Could not connect to " + device)
					a.dialog = dialogDevices
				})
				return
			}
		}
		a.do(func(a *App) {
			a.connected = device
			a.loading = ""
			if a.pending != nil {
				a.loadPending()
			}
		})
	}()
}

// --- transport ------------------------------------------------------------------

// seekTo issues an absolute seek and remembers the target so the relative ±30
// buttons accumulate off the last issued target (double-tap coalescing) until
// the polled position catches up (applyStatus clears pendingSeek).
func (a *App) seekTo(t float64) {
	a.pendingSeek = t
	a.pendingSeekSet = true
	go func() { _ = a.cli.Seek(t) }()
}
func (a *App) volTo(f float64) { go func() { _ = a.cli.Volume(f) }() }
func (a *App) togglePlay() {
	if a.st.IsPlaying {
		go func() { _ = a.cli.Pause() }()
	} else {
		go func() { _ = a.cli.Play() }()
	}
}
func (a *App) toggleCC() {
	on := !a.subsOn
	go func() { _ = a.cli.Tracks(on) }()
}
func (a *App) stopCast() {
	go func() {
		_ = a.cli.Stop()
		a.do(func(a *App) {
			a.playing = false
			a.sessionID = ""
			a.connected = ""
			a.loading = ""
			a.dlgNext = nil
			a.nextDismissed = ""
			a.dialog = dialogNone
		})
	}()
}

func (a *App) toast(text string) {
	a.toasts = append(a.toasts, toastMsg{text: text, until: time.Now().Add(4 * time.Second)})
	if len(a.toasts) > 3 {
		a.toasts = a.toasts[1:]
	}
}

// --- art -------------------------------------------------------------------------

func (a *App) artFor(path string) *image.Image {
	if img, ok := a.art[path]; ok {
		return img
	}
	var img *image.Image
	for _, d := range a.docs {
		if d.ScreenshotBase64 == "" {
			continue
		}
		if d.Path == path {
			img = decodeArt(d.ScreenshotBase64)
			break
		}
		for _, ep := range d.Episodes {
			if ep == path {
				img = decodeArt(d.ScreenshotBase64)
				break
			}
		}
		if img != nil {
			break
		}
	}
	a.art[path] = img
	return img
}

func decodeArt(b64 string) *image.Image {
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil
	}
	img, _, err := image.Decode(strings.NewReader(string(b)))
	if err != nil {
		return nil
	}
	return &img
}

// --- layout root -----------------------------------------------------------------

func (a *App) layoutRoot(gtx layout.Context) layout.Dimensions {
	a.drainActs()
	a.persistPrefs()

	// Header clicks.
	if a.head.cast.click.Clicked(gtx) {
		a.openDeviceDialog()
	}
	if a.head.theme.click.Clicked(gtx) {
		a.setTheme(a.nextTheme())
		a.toast("Theme: " + themeLabel(a.prefTheme))
	}
	if a.head.settings.click.Clicked(gtx) {
		a.dlgSet = &dlgSettings{app: a}
		a.dialog = dialogSettings
	}
	if a.head.help.click.Clicked(gtx) {
		a.toast("Upcast — cast your media to any Google Cast device")
	}
	if a.head.bug.click.Clicked(gtx) {
		a.reportProblem()
	}
	// Toasts age out.
	now := time.Now()
	kept := a.toasts[:0]
	for _, t := range a.toasts {
		if t.until.After(now) {
			kept = append(kept, t)
		}
	}
	a.toasts = kept

	var children []layout.StackChild
	children = append(children, layout.Expanded(a.background))
	children = append(children, layout.Stacked(func(gtx layout.Context) layout.Dimensions {
		return a.header(gtx)
	}))
	children = append(children, layout.Stacked(func(gtx layout.Context) layout.Dimensions {
		if a.playing {
			return a.playbackView(gtx)
		}
		return a.idleView(gtx)
	}))
	children = append(children, layout.Stacked(func(gtx layout.Context) layout.Dimensions {
		return a.playlistPanel(gtx)
	}))
	children = append(children, layout.Stacked(func(gtx layout.Context) layout.Dimensions {
		return a.nukeTransport(gtx)
	}))
	children = append(children, layout.Stacked(func(gtx layout.Context) layout.Dimensions {
		return a.recentBar(gtx)
	}))
	children = append(children, layout.Stacked(func(gtx layout.Context) layout.Dimensions {
		return a.dialogs(gtx)
	}))
	children = append(children, layout.Stacked(func(gtx layout.Context) layout.Dimensions {
		return a.loadingOverlay(gtx)
	}))
	children = append(children, layout.Stacked(func(gtx layout.Context) layout.Dimensions {
		return a.toastLayer(gtx)
	}))
	layout.Stack{}.Layout(gtx, children...)
	a.drainTransport(gtx)
	return layout.Dimensions{Size: gtx.Constraints.Max}
}

// background: the couch image (cover); the playing media's art dimmed when
// playing.
func (a *App) background(gtx layout.Context) layout.Dimensions {
	size := gtx.Constraints.Max
	img := a.couch
	imgOp := a.couchOp
	if a.playing && a.prefScreenshotBg {
		if art := a.artFor(a.curPath); art != nil && a.bgImg != art {
			a.bgImg = art
			a.bgOp = paint.NewImageOp(*art)
		}
		if a.bgImg != nil {
			img = a.bgImg
			imgOp = a.bgOp
		}
	}
	coverImage(gtx.Ops, imgOp, image.Rect(0, 0, size.X, size.Y), *img)
	if a.playing {
		// The screenshot overlay dim (rgba(0,0,0,0.3)).
		fill(gtx.Ops, alpha(black(), 77), image.Rect(0, 0, size.X, size.Y))
	} else if pal.night {
		// Night mode dims the idle couch so the main view reads dark too.
		fill(gtx.Ops, alpha(black(), 130), image.Rect(0, 0, size.X, size.Y))
	}
	return layout.Dimensions{Size: size}
}

func black() color.NRGBA { return rgb(0x000000) }

// idleView: the couch alone.
func (a *App) idleView(gtx layout.Context) layout.Dimensions {
	return layout.Dimensions{Size: gtx.Constraints.Max}
}

// loadingOverlay: a dimmed overlay + spinner + status text.
func (a *App) loadingOverlay(gtx layout.Context) layout.Dimensions {
	if a.loading == "" {
		return layout.Dimensions{Size: gtx.Constraints.Max}
	}
	size := gtx.Constraints.Max
	fill(gtx.Ops, alpha(black(), 120), image.Rect(0, 0, size.X, size.Y))
	return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.spinner(gtx, 56)
			}),
			layout.Rigid(layout.Spacer{Height: 18}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.th.lato(gtx, font.Light, 22, pal.textInverse, a.loading)
			}),
		)
	})
}

func (a *App) toastLayer(gtx layout.Context) layout.Dimensions {
	if len(a.toasts) == 0 {
		return layout.Dimensions{Size: gtx.Constraints.Max}
	}
	size := gtx.Constraints.Max
	return layout.Flex{Axis: layout.Vertical, Alignment: layout.End}.Layout(gtx,
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions { return layout.Dimensions{Size: gtx.Constraints.Max} }),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Stack{}.Layout(gtx,
				layout.Expanded(func(gtx layout.Context) layout.Dimensions {
					w := gtx.Dp(420)
					h := gtx.Dp(44)
					fill(gtx.Ops, pal.bg, image.Rect(size.X/2-w/2, size.Y-h-24, size.X/2+w/2, size.Y-24))
					return layout.Dimensions{Size: gtx.Constraints.Max}
				}),
				layout.Stacked(func(gtx layout.Context) layout.Dimensions {
					return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
						return a.th.roboto(gtx, font.Normal, 13, pal.textInverse, a.toasts[len(a.toasts)-1].text)
					})
				}),
			)
		}),
	)
}

// nukeTransport: the indigo floating "Casting to <device> · Disconnect" box
// (top-left, over the couch) while connected but not yet playing.
func (a *App) nukeTransport(gtx layout.Context) layout.Dimensions {
	if a.connected == "" || a.playing || a.dialog != dialogNone {
		return layout.Dimensions{Size: gtx.Constraints.Max}
	}
	if a.nukeDisconnect.Clicked(gtx) {
		a.stopCast()
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(layout.Spacer{Height: 108}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
				layout.Rigid(layout.Spacer{Width: 22}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return material.Clickable(gtx, &a.nukeDisconnect, func(gtx layout.Context) layout.Dimensions {
						return layout.Stack{}.Layout(gtx,
							layout.Expanded(func(gtx layout.Context) layout.Dimensions {
								fill(gtx.Ops, alpha(pal.accent, 230), image.Rect(0, 0, gtx.Constraints.Min.X, gtx.Constraints.Min.Y))
								return layout.Dimensions{Size: gtx.Constraints.Min}
							}),
							layout.Stacked(func(gtx layout.Context) layout.Dimensions {
								return layout.UniformInset(14).Layout(gtx, func(gtx layout.Context) layout.Dimensions {
									return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											return a.th.icon(gtx, "cast_connected", 26, pal.textInverse)
										}),
										layout.Rigid(layout.Spacer{Width: 12}.Layout),
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											gtx.Constraints.Max.X = gtx.Dp(210)
											return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
												layout.Rigid(func(gtx layout.Context) layout.Dimensions {
													return a.th.roboto(gtx, font.Light, 14, pal.textInverse, "Casting to "+a.connected)
												}),
												layout.Rigid(layout.Spacer{Height: 2}.Layout),
												layout.Rigid(func(gtx layout.Context) layout.Dimensions {
													return a.th.roboto(gtx, font.Medium, 12, alpha(pal.textInverse, 210), "Tap to disconnect")
												}),
											)
										}),
									)
								})
							}),
						)
					})
				}),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return layout.Dimensions{Size: gtx.Constraints.Max}
				}),
			)
		}),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return layout.Dimensions{Size: gtx.Constraints.Max}
		}),
	)
}

// spinner: a rotating Material "refresh" glyph.
func (a *App) spinner(gtx layout.Context, size unit.Dp) layout.Dimensions {
	return a.spinnerColor(gtx, size, pal.textInverse)
}

func (a *App) spinnerColor(gtx layout.Context, size unit.Dp, c color.NRGBA) layout.Dimensions {
	now := time.Now()
	ang := float32(float64(now.UnixNano()/1e6%1000) / 1000 * 6.283185)
	sz := gtx.Dp(size)
	defer op.Affine(f32.Affine2D{}.Rotate(f32.Pt(float32(sz)/2, float32(sz)/2), ang)).Push(gtx.Ops).Pop()
	return a.th.icon(gtx, "refresh", size, c)
}

// dialogFrame: the shared white dialog shell with the indigo header.
func (a *App) dialogFrame(gtx layout.Context, title string, w, h unit.Dp, closeBtn *iconBtn, body layout.Widget) layout.Dimensions {
	size := gtx.Constraints.Max
	fill(gtx.Ops, alpha(black(), 128), image.Rect(0, 0, size.X, size.Y))
	// Scrim hit area (registered UNDER the dialog; the dialog's own
	// clickables are added later and win the hit test).
	material.Clickable(gtx, &a.scrimClick, func(gtx layout.Context) layout.Dimensions {
		return layout.Dimensions{Size: size}
	})
	if closeBtn != nil && closeBtn.click.Clicked(gtx) {
		a.dialog = dialogNone
	}
	dims := centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
		dw, dh := gtx.Dp(w), gtx.Dp(h)
		// Pin the dialog to its own size so the centering has something to
		// center (the flexed body would otherwise claim the full area).
		gtx.Constraints = layout.Exact(image.Pt(dw, dh))
		// Shadowed surface body.
		fill(gtx.Ops, pal.surface, image.Rect(0, 0, dw, dh))
		// Indigo header with the title + close.
		fill(gtx.Ops, alpha(pal.accent, 230), image.Rect(0, 0, dw, gtx.Dp(56)))
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(layout.Spacer{Width: 18}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return a.th.lato(gtx, font.Light, 22, pal.textInverse, title)
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if closeBtn == nil {
							return layout.Dimensions{}
						}
						return a.th.iconBtn(gtx, closeBtn, 20, pal.textInverse, alpha(pal.textInverse, 40))
					}),
					layout.Rigid(layout.Spacer{Width: 12}.Layout),
				)
			}),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return body(gtx)
			}),
		)
	})
	// The scrim query runs last (after the dialog's areas registered).
	if a.scrimClick.Clicked(gtx) {
		a.dialog = dialogNone
	}
	return dims
}

// dialogs dispatches the active dialog.
func (a *App) dialogs(gtx layout.Context) layout.Dimensions {
	switch a.dialog {
	case dialogDevices:
		return a.dlgDevices(gtx)
	case dialogSettings:
		return a.dlgSettings(gtx)
	case dialogFile:
		return a.dlgFileView(gtx)
	case dialogResume:
		return a.dlgResumeView(gtx)
	case dialogNext:
		return a.dlgNextView(gtx)
	case dialogLanguage:
		return a.dlgLanguageView(gtx)
	}
	return layout.Dimensions{Size: gtx.Constraints.Max}
}

// sortDocsByAdded for the "recent downloads" tab.
func sortedByAdded(docs []Doc) []Doc {
	out := append([]Doc(nil), docs...)
	sort.Slice(out, func(i, j int) bool { return out[i].DateAdded > out[j].DateAdded })
	return out
}
