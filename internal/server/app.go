package server

// app.go is the route table: the UI static files, the desktop-manager HTTP
// endpoints, and the per-session media router delegation. Keystone routes
// are registered by the integration layer (keystone.RegisterRoutes).

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"mime"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/DigitalCyberSoft/upcast/internal/httprange"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media"
	"github.com/DigitalCyberSoft/upcast/internal/media/encoder"
	"github.com/DigitalCyberSoft/upcast/internal/media/localhls"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles/opensubtitles"
)

// appFS is the embedded mobile PWA (the /app static root). The embed nests
// the files under app/ (go:embed keeps the pattern's directory prefix), so
// the served root is fs.Sub(appFS, "app"). The directory pattern is recursive,
// so every shell file - including the service worker (app/sw.js), served at
// /app/sw.js by the FileServer below for PWA installability/offline - is
// embedded automatically.
//
//go:embed app
var appFS embed.FS

// assetVersion is a content fingerprint of the PWA code shell, computed once at
// startup. It cache-busts the embedded client (refs #103): index.html's asset
// refs are rewritten to app.js?v=<assetVersion> (served immutable) and sw.js's
// cache name is stamped with it, so a rebuilt binary is picked up on the next
// navigation without a manual hard-reload. It changes iff the shell content
// changes, so unchanged rebuilds keep caches warm.
var assetVersion = computeAssetVersion()

func computeAssetVersion() string {
	h := sha256.New()
	for _, f := range []string{"app/app.js", "app/app.css", "app/sw.js", "app/index.html", "app/hls.min.js"} {
		if b, err := appFS.ReadFile(f); err == nil {
			h.Write(b)
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// devAssetsDir, set to the repo root via UPCAST_DEV_ASSETS, serves the PWA shell
// from DISK so an /app edit is picked up with no Go rebuild or restart (mirrors
// the receiver-patch dev mode). Empty in production. See keystone.devAssetsDir.
var devAssetsDir = strings.TrimSpace(os.Getenv("UPCAST_DEV_ASSETS"))

// currentAssetVersion is the PWA cache-bust token: recomputed from disk in dev
// mode (so an edit rotates it and the browser re-fetches), else the startup hash.
func currentAssetVersion() string {
	if devAssetsDir == "" {
		return assetVersion
	}
	h := sha256.New()
	for _, f := range []string{"app.js", "app.css", "sw.js", "index.html", "hls.min.js"} {
		if b, err := os.ReadFile(filepath.Join(devAssetsDir, "internal", "server", "app", f)); err == nil {
			h.Write(b)
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// swCacheRe matches the service worker's cache-name constant so the served
// sw.js can be stamped with assetVersion (rotating its precache per build).
var swCacheRe = regexp.MustCompile(`const CACHE = '[^']*'`)

const ns = "upcast:server"

// MediaController is the media-route surface of a desktop session (module
// 44's router: /media, /screenshot, /subtitles, /subtitle-styles,
// /subtitle-fonts, /font under /<sessionId>/).
type MediaController interface {
	HandleMediaRequest(w http.ResponseWriter, r *http.Request)
	HandleScreenshotRequest(w http.ResponseWriter, r *http.Request)
	HandleSubtitleRequest(w http.ResponseWriter, r *http.Request)
	HandleSubtitleStyleRequest(w http.ResponseWriter, r *http.Request)
	HandleSubtitleFontRequest(w http.ResponseWriter, r *http.Request)
	HandleFontRequest(w http.ResponseWriter, r *http.Request)
}

// App is the main-port HTTP application.
type App struct {
	// Media resolves a desktop session's media controller by session id.
	// May be nil.
	Media func(sessionID string) MediaController

	// OnTerminate is invoked by the compat-port /terminate endpoint.
	// May be nil (the endpoint still answers).
	OnTerminate func()

	// PublishLAN opts the browser control UI + keystone API in to LAN (and
	// Tailscale) callers (issue #32). Default false: only loopback reaches
	// the UI/read/control/lifecycle tiers; media stays LAN-reachable
	// regardless (the cast device pulls it), so casting works on a
	// localhost-only install. Set from config in the server bootstrap.
	PublishLAN bool
	// AuthorizeElevated, when set, lets a /directories* or /edit-folders
	// request through from a non-loopback source (issue #39's elevated-key
	// seam). nil (default) keeps folder management loopback-only even when
	// PublishLAN is on.
	AuthorizeElevated func(*http.Request) bool

	// ResolveFile resolves a bare basename (the mobile app's cast LOAD URLs:
	// http://<desktop>:5557/<basename>) against the media library. May be
	// nil (the catch-all then falls through to the session routes).
	ResolveFile func(basename string) (string, bool)

	// PreferredAudioLanguage is the audio language to play when a client names none
	// (an ISO 639 code; "" leaves a file's first track). Nil behaves like "".
	PreferredAudioLanguage func() string

	// OpenSubtitles is the remote subtitle provider (issue #100), surfaced in
	// the local "This device" player's subtitle selector as a "Search online"
	// source when a file has no embedded/sidecar subtitles. nil (or a disabled
	// provider) makes the remote source invisible and issues zero outbound
	// requests - the offline default. Wired by the integration layer from
	// settings (OPEN_SUBTITLES_ENABLED && !METADATA_OFFLINE).
	OpenSubtitles *opensubtitles.Provider

	// FrontierFor (issue #43) returns the live safe contiguous prefix of an
	// in-progress download for a resolved path (0 when the file is not one).
	// When set, serveLibraryFile caps every response to that prefix so a
	// player can never read past written bytes; the cap is recomputed per
	// request so the servable region grows as the download proceeds.
	// Wired by the integration layer from the media library.
	FrontierFor func(path string) (int64, bool)

	// Diagnostics (issue #108) supplies the live server state the /diagnostics
	// bundle reports (version, library/scan summary, discovered cast devices,
	// now-playing/session, feature flags and the secret VALUES to scrub). Wired
	// by the integration layer from the session manager; nil (bare &App{} test
	// values and the appsim rig) renders a minimal bundle from the runtime +
	// request facts the server package gathers on its own.
	Diagnostics func() DiagnosticsData

	// Access-control seam (issues #32/#39/#41; see accessgate.go). PublishLAN
	// and AuthorizeElevated are declared above (main's #32/#39 fields); the two
	// below complete the #41 audit's seam. EnforceAccess arms the whole-mux
	// tier gate MainHandler wraps: NewApp sets it (production is gated as main
	// shipped), while the audit tests and the appsim rig build bare &App{}
	// values and set it per case to exercise the tier matrix on and off. With
	// it false the gate is a pass-through.
	EnforceAccess bool
	// TestRemoteOverride is the remote-simulation seam: when set, replaces
	// the caller classification (the real TCP RemoteAddr) for every request,
	// so the audit harness and appsim rig can force a synthetic LAN source
	// without opening a header-spoof hole in prod. X-Forwarded-For is never
	// trusted.
	TestRemoteOverride func(*http.Request) (netip.Addr, bool)

	// Local transcode delivery (issue #104). The browser posts /client-caps
	// with its codec matrix before playing; capsSeen remembers it (keyed by
	// caller IP) so the media serve path can decide direct-vs-transcode from
	// the stored caps + source probe without a new URL param, and localHLS
	// delivers the seekable H.264/AAC HLS transcode when a codec is
	// undecodable. Both are lazily initialised so bare &App{} test values and
	// the appsim rig keep working. A client that never posts caps (a cast
	// receiver pulling the same /<basename> URL) has no entry and is served
	// directly - casting and the #43 range serving never regress.
	capsMu   sync.Mutex
	capsSeen map[string]capsEntry
	localHLS *localhls.Transcoder
}

// NewApp creates the app with defaults. EnforceAccess is on: the production
// wiring (cmd/*) constructs the App here, so the source-IP/tier gate is live
// exactly as main shipped it (loopback-or-PublishLAN for UI/read/control/
// lifecycle; loopback-or-elevated-key for manage; media always reachable).
// The audit harness and appsim rig bypass this constructor with bare &App{}
// literals to drive the gate on and off explicitly.
func NewApp(media func(string) MediaController, onTerminate func()) *App {
	return &App{Media: media, OnTerminate: onTerminate, EnforceAccess: true}
}

// MainHandler builds the main-port mux (UI + desktop endpoints + session
// routes) and wraps it in the source-IP/tier access gate (accessgate.go, issue
// #32), so every route - current or future - passes the gate exactly once. The
// gate is inert unless App.EnforceAccess is set; NewApp turns it on, so the
// production wiring (cmd/*) is gated exactly as main shipped, while the audit
// harness and the appsim rig build bare &App{} values to drive the gate on and
// off explicitly. Keystone routes are registered by the caller afterwards
// (each also carries its own #39 inner gate). Longer
// mux patterns (static, keystone) take precedence over the "/"
// catch-all.
func (a *App) MainHandler(keystoneMount func(mux *http.ServeMux)) http.Handler {
	mux := http.NewServeMux()

	// The mobile PWA (the rebuilt client: library + cast + transport over
	// the keystone API, same-origin - works from Android/iOS/desktop
	// browsers with no store and no GMS dependency). Embedded, so the
	// binary is self-contained.
	var appRoot fs.FS
	if devAssetsDir != "" { // dev: serve the PWA from disk, no rebuild
		appRoot = os.DirFS(filepath.Join(devAssetsDir, "internal", "server", "app"))
	} else {
		sub, err := fs.Sub(appFS, "app")
		if err != nil {
			panic("upcast: embedded PWA missing: " + err.Error())
		}
		appRoot = sub
	}
	appUI := http.StripPrefix("/app", http.FileServer(http.FS(appRoot)))
	mux.Handle("/app/", a.appShellHandler(appUI))
	mux.Handle("/app", http.RedirectHandler("/app/", http.StatusFound))

	// Keystone mobile API.
	if keystoneMount != nil {
		keystoneMount(mux)
	}

	// Subtitles + track lists for the local "This device" player
	// (session-independent, unlike the per-session /<sid>/subtitles route).
	// /local-subtitle serves WebVTT (sidecar or embedded); /local-tracks lists
	// the file's subtitle + audio tracks for the in-player selector (#113/#2).
	mux.HandleFunc("/local-subtitle", a.handleLocalSubtitle)
	mux.HandleFunc("/local-tracks", a.handleLocalTracks)
	mux.HandleFunc("/local-screenshot", a.handleLocalScreenshot)

	// Remote subtitle search (issue #100): the local player's subtitle selector
	// offers "Search online" (OpenSubtitles) when a file has no embedded/sidecar
	// track. /opensubtitles/search returns ranked candidates as JSON;
	// /opensubtitles/subtitle downloads one and serves it as WebVTT through the
	// same pipeline as the local tracks. Both no-op (404) when the provider is
	// disabled - the offline gate.
	mux.HandleFunc("/opensubtitles/search", a.handleOpenSubtitlesSearch)
	mux.HandleFunc("/opensubtitles/subtitle", a.handleOpenSubtitlesSubtitle)

	// Browser capability handshake (refs #47): the PWA POSTs its codec
	// matrix + device specs and gets the factory decision before pointing
	// <video> at a file. Same endpoint tier as serveLibraryFile (name
	// resolved via ResolveFile, library-scoped).
	mux.HandleFunc("/client-caps", a.handleClientCaps)

	// Client playback beacon (the "log everything" ask): the local player POSTs
	// the delivery path it chose and a later decode-counter sample so a
	// silent-audio failure shows up in the host log. Best-effort, redacted,
	// TierRead like the other browser surfaces.
	mux.HandleFunc("/client-log", a.handleClientLog)

	// Diagnostics bundle (issue #108): the "Report a problem" download the PWA
	// and desktop attach to a GitHub issue. TierRead in tiers.go (the payload
	// is redacted - no keys/tokens), so it is reachable exactly like /status.
	mux.HandleFunc("/diagnostics", a.handleDiagnostics)

	// Everything else: header middleware + route dispatch.
	mux.HandleFunc("/", a.root)
	return a.accessGate(mux)
}

// appShellHandler wraps the embedded-PWA file server with content-hash cache
// busting (refs #103). A rebuilt binary is picked up without a manual
// hard-reload: index.html is served no-cache with its asset refs fingerprinted
// (app.js?v=<hash>), the hashed assets are served immutable, and sw.js's cache
// name is stamped so its precache rotates. Everything else under /app/ passes
// straight through to the file server.
func (a *App) appShellHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/", "/app/index.html":
			serveVersionedShell(w)
			return
		case "/app/sw.js":
			serveVersionedSW(w)
			return
		case "/app/app.js", "/app/app.css", "/app/hls.min.js":
			if strings.Contains(r.URL.RawQuery, "v=") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
		}
		next.ServeHTTP(w, r)
	})
}

// serveVersionedShell serves index.html with its asset references fingerprinted
// (app.js?v=<hash>, app.css?v=<hash>) and marked no-cache, so the browser always
// revalidates the shell and then loads the hashed (immutable) assets.
// appFile reads an /app shell file from disk in dev mode (UPCAST_DEV_ASSETS),
// else from the embedded tree, so serveVersionedShell/SW pick up edits too.
func appFile(name string) ([]byte, error) {
	if devAssetsDir != "" {
		if b, err := os.ReadFile(filepath.Join(devAssetsDir, "internal", "server", "app", name)); err == nil {
			return b, nil
		}
	}
	return appFS.ReadFile("app/" + name)
}

func serveVersionedShell(w http.ResponseWriter) {
	b, err := appFile("index.html")
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	v := currentAssetVersion()
	s := string(b)
	s = strings.ReplaceAll(s, `src="app.js"`, `src="app.js?v=`+v+`"`)
	s = strings.ReplaceAll(s, `href="app.css"`, `href="app.css?v=`+v+`"`)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	io.WriteString(w, s) //nolint:errcheck
}

// serveVersionedSW serves the service worker with its cache name stamped with
// assetVersion so a new build rotates the SW precache (its activate step purges
// the old one), and no-cache so the browser always revalidates the SW itself.
func serveVersionedSW(w http.ResponseWriter) {
	b, err := appFile("sw.js")
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	s := swCacheRe.ReplaceAllString(string(b), `const CACHE = 'upcast-shell-`+currentAssetVersion()+`'`)
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	io.WriteString(w, s) //nolint:errcheck
}

// appRootRoutes is the catch-all's exact-path dispatch table: the routes App.root serves before falling through to bare-basename
// library media and the per-session media routes. Driving the dispatch by a
// table - instead of bare switch cases - keeps the route inventory the audit
// guard enumerates (inventory_test.go) mechanically in sync with what root
// actually serves; a new catch-all route must be added here (and get a tier
// entry in tiers.go).
var appRootRoutes = []struct {
	path  string
	serve func(a *App, w http.ResponseWriter, r *http.Request)
}{
	{"/", func(a *App, w http.ResponseWriter, r *http.Request) {
		// GH #102/#107: the root lands a browser on the real PWA. The old
		// behavior (loopback → /ui, everyone else → empty 200)
		// pointed at the dead legacy bundle and left LAN/Tailscale browsers on
		// a blank page. The access gate already refuses an unauthorized caller
		// before root runs (TierUI: loopback / published-LAN / Tailscale), so a
		// request that reaches here is allowed to see the app.
		http.Redirect(w, r, "/app/", http.StatusFound)
	}},
	{"/favicon.ico", func(a *App, w http.ResponseWriter, r *http.Request) {
		// The favicon. Serve
		// the embedded one so the route needs no filesystem
		// public/ dir - the legacy /ui client and its assets were removed
		// (refs #40).
		b, err := appFS.ReadFile("app/favicon.ico")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/x-icon")
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Write(b) //nolint:errcheck
	}},
	{"/vs-installed", func(a *App, w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]interface{}{"success": true})
	}},
	{"/ip-check", func(a *App, w http.ResponseWriter, r *http.Request) {
		// The LAN IP the request arrived on, from the Host
		// header (the cast device probes http://<ip>:<port>/ip-check and
		// the server echoes the IP so the device knows which route works).
		host := r.Host
		if i := strings.IndexByte(host, ':'); i >= 0 {
			host = host[:i]
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(host))
	}},
	{"/payment-success", func(a *App, w http.ResponseWriter, r *http.Request) {
		// There is nothing to pay for; clients that still ask get
		// {success: true}.
		writeJSON(w, map[string]interface{}{"success": true})
	}},
}

// root sets the headers every answer has and dispatches the remaining routes.
func (a *App) root(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		// Cast receivers ask for Accept-Encoding, Content-Type and Range.
		w.Header().Set("Access-Control-Allow-Headers", "Accept, Accept-Encoding, Content-Type, Range, X-Requested-With")
	}
	w.Header().Set("Connection", "close")

	for _, rr := range appRootRoutes {
		if r.URL.Path == rr.path {
			rr.serve(a, w, r)
			return
		}
	}
	// The mobile app's cast LOAD builds media URLs as
	// http://<desktop>:5557/<basename> (verified live on the Android
	// emulator: LOAD http://10.0.2.2:5557/test.mp4). Serve library files
	// by basename so both the app's direct cast and a real receiver can
	// fetch them. The per-session routes take precedence via the mux.
	if a.serveLibraryFile(w, r) {
		return
	}
	a.handleSessionRoute(w, r)
}

// serveLibraryFile resolves a bare-path request (e.g. "/test.mp4") against
// the media library by basename and serves the file with Range support.
// Returns false when nothing matches (the request falls through to the
// session routes).
func (a *App) serveLibraryFile(w http.ResponseWriter, r *http.Request) bool {
	if a.ResolveFile == nil || r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" || strings.Contains(name, "/") {
		return false
	}
	path, ok := a.ResolveFile(name)
	if !ok {
		return false
	}
	// Issue #104: when the requesting browser posted /client-caps and the
	// source's video and/or audio codec is undecodable for it, serve a
	// seekable H.264/AAC HLS transcode at this same URL instead of raw bytes.
	// serveTranscode returns false for an already-compatible source, an
	// unknown client (no caps - e.g. a cast receiver), an unanalyzable file,
	// or a host without a usable encoder, so the direct byte-serving path
	// below (and #43's frontier cap) is unchanged for all of them.
	if a.serveTranscode(w, r, name, path) {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false
	}
	// Advertise a MIME type + range support so a same-origin browser <video>
	// (the "This device" local player) direct-plays and scrubs reliably; the
	// cast receivers that also fetch this URL are unaffected.
	w.Header().Set("Content-Type", libraryContentType(path))
	w.Header().Set("Accept-Ranges", "bytes")
	// Issue #43: cap the servable length to the live safe contiguous prefix
	// when the file is an in-progress download (recomputed per request, so
	// the resource grows as the download proceeds - the ported safePrefix()
	// from the feasibility branch). Range support.
	limit := st.Size()
	if a.FrontierFor != nil {
		if fr, ok := a.FrontierFor(path); ok && fr > 0 && fr < limit {
			limit = fr
		}
	}
	if rng := r.Header.Get("Range"); rng != "" {
		start, end, ok := httprange.Parse(rng, limit)
		if !ok {
			// 416 for anything unsatisfiable: past the frontier (the
			// thread's live evidence - the identical request flipped
			// 416→206 as the prefix grew) or malformed.
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", limit))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return true
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, limit))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		f.Seek(start, io.SeekStart)
		io.CopyN(w, f, end-start+1)
		return true
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", limit))
	w.WriteHeader(http.StatusOK)
	io.CopyN(w, f, limit)
	return true
}

// serveTranscode implements issue #104's local transcode delivery. It handles
// the request (returning true) only when the requesting browser posted
// /client-caps AND the factory decides the source needs a video/audio
// re-encode for that browser AND the host has a usable encoder - serving a
// seekable H.264/AAC VOD HLS stream: the media playlist at the bare media URL,
// each MPEG-TS segment under ?hls=seg&n=N (the server mints those sub-resource
// URLs, so the PWA still loads only mediaUrl(path)). It returns false for an
// already-compatible source, an unknown client (no stored caps - e.g. a cast
// receiver pulling the same URL), an unanalyzable file, or a host without a
// working encoder, leaving each to the direct byte-serving path.
func (a *App) serveTranscode(w http.ResponseWriter, r *http.Request, name, path string) bool {
	// A segment fetch self-describes entirely from the cached transcode plan
	// (PlanFor by path+maxh; see serveHLSSegment) and needs NO stored client
	// caps. Handle it BEFORE the caps gate so a capless client still gets every
	// segment instead of raw bytes: the /client-caps POST can be missed/raced,
	// and cross-origin or over Tailscale the media GET and the POST do not share
	// a caps key, so the store lookup fails on the very requests that need HLS.
	switch r.URL.Query().Get("hls") {
	case "seg":
		return a.serveHLSSegment(w, r, path, r.URL.Query().Get("n"))
	case "init":
		return a.serveHLSInit(w, r, path)
	case "1":
		// One level of an adaptive master playlist (&v=<delivery>): the master
		// already made the caps decision and minted this URI, so the level is
		// self-describing, like a segment.
		if v := r.URL.Query().Get("v"); v != "" {
			return a.serveVariantPlaylist(w, r, path, v)
		}
	}
	caps, ok := a.lookupCaps(r)
	// initial = the first request of a playback (no Range), so the decision is
	// logged once per play instead of once per byte-range.
	initial := r.Header.Get("Range") == ""
	maxH := parseMaxHParam(r)
	// A ?hls=1 request SELF-DESCRIBES a local browser play that needs the
	// H.264/AAC transcode: the mock and the PWA local player append it when
	// their /client-caps verdict says transcodeNeeded. Like ?maxh it does not
	// depend on the IP-keyed caps store, which is missed/raced cross-origin and
	// over Tailscale - the "NO stored client-caps -> direct raw bytes -> video-
	// but-silent on an E-AC-3 file" a regular play hit.
	wantXcode := r.URL.Query().Get("hls") == "1"
	if !ok {
		if maxH <= 0 && !wantXcode {
			// No stored caps and no self-describing transcode request: never
			// disturb the direct path (a cast receiver pulls the same bare URL
			// and wants the raw source, which the TV decodes natively).
			if initial {
				ip, _ := a.callerIP(r)
				log.Infof(ns, "localplay serve %q: NO stored client-caps for %s -> direct raw bytes (client decodes the source codec itself; a browser will drop an undecodable audio track, i.e. video-but-silent)", name, ip)
			}
			return false
		}
		// Self-described (?maxh preview or ?hls=1 local play): use the default
		// browser profile (H.264/AAC/MP4) so any HEVC/other video and any
		// non-AAC audio (AC-3/E-AC-3/DTS) is re-encoded to a browser-playable
		// stream, POST or no POST. The playlist mints capless segment URIs
		// (?hls=seg), which the early return above already serves.
		caps = defaultBrowserCaps()
		if initial {
			ip, _ := a.callerIP(r)
			log.Infof(ns, "localplay serve %q: self-described transcode (maxh=%d hls=%v) from %s, no stored caps -> default browser profile", name, maxH, wantXcode, ip)
		}
	}
	// Initial media request: decide direct-vs-transcode from the stored caps.
	src, err := a.factoryDecision(path, caps)
	if err != nil {
		if maxH > 0 || wantXcode {
			// A request that self-describes a transcode (?hls=1 from the TV, ?maxh= from a
			// preview) can only ever use a playlist. Handing it the raw file instead (the old
			// fallback) streamed a damaged file's bytes to a player waiting for a playlist: the
			// TV sat on its loading screen 45s, then went back with no message. Say so at once.
			if initial {
				log.Infof(ns, "localplay serve %q: cannot analyze (%v) -> 422, the file is unreadable", name, err)
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Upcast-Error", "unreadable")
			if origin := r.Header.Get("Origin"); origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
			}
			w.WriteHeader(http.StatusUnprocessableEntity)
			io.WriteString(w, "This file cannot be read: it may be damaged or incomplete.\n") //nolint:errcheck
			return true
		}
		return false // could not analyze → direct; the PWA's error path shows its overlay
	}
	// The decision source may have created scratch dirs (transcode case);
	// release them - the decision is all we need, delivery uses localHLS.
	defer src.Stop(nil)
	d, ok := browserDecision(src)
	// Deliver HLS whenever the browser cannot DIRECT-play the source as-is
	// (d.HLS && !d.Direct). That covers two failure modes, not just one:
	//   1. a codec the browser can't decode (HEVC / E-AC3) -> transcode, and
	//   2. a container the browser can't DEMUX even though it could decode the
	//      codecs -- above all a .mkv on iOS/Safari, which never demux Matroska.
	// The old gate keyed only on a codec re-encode (transcodeVideo||Audio) and
	// left case 2 to "try direct playback", handing the phone raw .mkv bytes it
	// then failed on: a black screen ("Boat Story shows no video"), or video
	// that plays while the undecodable audio track is silently dropped. Now the
	// client reports container support honestly (probeContainer), so a false
	// d.Direct no longer happens for a container it can't demux. A genuinely
	// direct-playable source (d.Direct) still takes the raw byte path below, and
	// a capless client (a cast receiver) already returned above.
	needHLS := ok && d.HLS && !d.Direct
	// A ?maxh downscale request (the hover preview) ALWAYS requires a transcode:
	// you cannot downscale a direct-play source without re-encoding. Forcing the
	// HLS path also guarantees the preview is a receiver-friendly H.264/AAC stream
	// for a source whose raw format the receiver could not play (the "preview
	// never plays for some videos" report).
	if maxH > 0 || wantXcode {
		needHLS = true
	}
	if initial {
		sv, sa := sourceCodecLabels(src)
		switch {
		case !needHLS:
			log.Infof(ns, "localplay serve %q: caps hit, decision=DIRECT (src=%s/%s direct=%v) -> direct raw bytes", name, sv, sa, ok && d.Direct)
		case !d.TranscodeVideo && !d.TranscodeAudio:
			log.Infof(ns, "localplay serve %q: caps hit, decision=REMUX (src=%s/%s container the browser can't demux -> h264/aac HLS) -> HLS playlist", name, sv, sa)
		default:
			log.Infof(ns, "localplay serve %q: caps hit, decision=TRANSCODE (src=%s/%s -> h264/aac HLS, transcodeVideo=%v transcodeAudio=%v) -> HLS playlist", name, sv, sa, d.TranscodeVideo, d.TranscodeAudio)
		}
	}
	if !needHLS {
		return false
	}
	if !encoder.Cached().Available {
		return false // transcode needed but no usable encoder → direct (honest PWA overlay)
	}
	// Copy the video (no re-encode) when this client plays the source video (the
	// caps decision needs no video transcode) and nothing is downscaled: the
	// ORIGINAL video is delivered (HEVC 10-bit survives, and an audio-only boost
	// costs no video re-encode) while only the audio is re-encoded to AAC (+gain).
	// Which container carries it is a question for the client's MediaSource, not
	// its chip: HEVC-in-TS stalled the TV at t=0 although the chip decodes HEVC
	// ("Minions and Monsters" x265), because hls.js/MSE plays HEVC only from
	// fragmented MP4. So H.264 rides MPEG-TS, and HEVC/AV1 ride fMP4 only when the
	// client reported (caps.mse) that its MediaSource plays that codec at the
	// source's bit depth (copyDelivery). A codec transcode, a ?maxh downscale, or
	// ?recode=1 keeps the re-encode: recode=1 is the client's fatal-error fallback
	// ("the copy did not play"), so a bad copy self-heals rather than dead-ending.
	// The plan itself falls back to re-encode when no keyframe map can be built.
	//
	// A quality cap at or above the source's own height changes nothing on screen,
	// yet the TV's Default quality sends one with every title: such a cap must not
	// force a downscale re-encode where the original could be copied (a 720p
	// source under a 720p cap was re-encoded to the same 720p). A copy then runs
	// uncapped; when no copy is possible the cap applies exactly as before.
	srcW, srcH := 0, 0
	if md := src.Metadata(); md != nil {
		srcW, srcH = md.SourceWidth, md.SourceHeight
	}
	// A quality names a 16:9 box (720p = 1280x720), not just a height: a scope film
	// (1920x800) under a 720p cap must shrink to 1280x534, so only a frame that
	// already fits the box is a no-op cap.
	capNoop := maxH > 0 && localhls.FitsBox(srcW, srcH, maxH)
	planMaxH := maxH
	delivery, why := localhls.Reencode, ""
	switch {
	case r.URL.Query().Get("recode") == "1":
		why = "client asked for recode=1 (its copy did not play)"
	case maxH > 0 && !capNoop:
		why = "downscale to " + strconv.Itoa(maxH) + "p needs an encode"
		// A client that plays the original gets the same rung the adaptive ladder
		// would give it: the original's codec family (HEVC for HEVC), cut on its
		// keyframe map, rather than an H.264 re-encode on the fixed grid.
		if ok && !d.TranscodeVideo {
			if cd, _ := copyDelivery(sourceVideoTrack(src), caps.MSE.Video); cd != localhls.Reencode {
				if rd, can := localhls.RungDelivery(cd, sourceVideoTrack(src).Codec); can {
					delivery = rd
					why += " (" + rd.String() + ", the original's codec family)"
				}
			}
		}
	case !ok:
		why = "no factory decision"
	case d.TranscodeVideo:
		why = "client cannot decode the source video"
	default:
		delivery, why = copyDelivery(sourceVideoTrack(src), caps.MSE.Video)
		if delivery != localhls.Reencode && capNoop {
			planMaxH = 0
			why += fmt.Sprintf("; the %dp cap is at or above the %dp source, so nothing is downscaled", maxH, srcH)
		}
	}
	plan, err := a.transcoder().PlanFor(path, planMaxH, delivery)
	if err != nil {
		log.Debugf(ns, "transcode plan %s: %v", name, err)
		return false
	}
	if initial {
		if plan.Delivery() != delivery {
			why += "; " + delivery.String() + " unavailable (no keyframe map), re-encoding"
		}
		log.Infof(ns, "localplay serve %q: HLS delivery=%s (%s; client video-transcode=%v, mse=%v, maxh=%d)", name, plan.Delivery(), why, d.TranscodeVideo, caps.MSE.Video, maxH)
	}
	// Auto quality (?abr=1, no manual cap): the adaptive master playlist, so the
	// player moves between the original and lighter renditions by itself as the
	// connection allows. No ladder (a codec with no same-family encoder, or the
	// switch is off) falls through to the single playlist.
	if r.URL.Query().Get("abr") == "1" && maxH <= 0 && localhls.ABREnabled() {
		if master, desc := a.abrMaster(r, path, plan, a.audioStreamFor(r, plan, caps)); master != "" {
			if initial {
				log.Infof(ns, "localplay serve %q: HLS delivery=abr (%s)", name, desc)
			}
			setPlaylistHeaders(w, r)
			if r.Method != http.MethodHead {
				io.WriteString(w, master) //nolint:errcheck
			}
			return true
		}
	}
	setPlaylistHeaders(w, r)
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return true
	}
	audioStream := a.audioStreamFor(r, plan, caps)
	if from, ok := parsePreviewParam(r); ok {
		io.WriteString(w, plan.PreviewPlaylistAudio(r.URL.EscapedPath(), audioStream, from)) //nolint:errcheck
		return true
	}
	// Issue #2: an ?audio=<streamIndex> selects a non-default audio track; the
	// playlist propagates it into each segment URI (invalid choices clamp to the
	// default). r.URL.EscapedPath() carries no query, so the playlist mints it.
	io.WriteString(w, plan.MediaPlaylistAudio(r.URL.EscapedPath(), audioStream, parseGainParam(r))) //nolint:errcheck
	return true
}

// setPlaylistHeaders marks an HLS playlist response: never cached (it is minted
// per request), no byte ranges, and CORS for a cross-origin player.
func setPlaylistHeaders(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", localhls.PlaylistContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Accept-Ranges", "none")
	if origin := r.Header.Get("Origin"); origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
	}
}

// abrMaster renders the adaptive master playlist of a title whose top level is
// top: the delivery the caps decision picked (the original copied, or a full-
// resolution re-encode when the client cannot take a copy). Below it go the
// ladder's rungs in the SAME codec family, since hls.js only switches between
// levels of one codec set: HEVC rungs under an HEVC original, H.264 under H.264,
// all cut on the source keyframe map on the original's timeline (so every level
// starts its segments at the same times), or fixed-grid H.264 re-encodes under a
// re-encoded top. Returns "" when there is no ladder, plus a log description.
func (a *App) abrMaster(r *http.Request, path string, top *localhls.Plan, audioStream int) (string, string) {
	rungD, codec := localhls.Reencode, "h264"
	if top.Delivery() != localhls.Reencode {
		d, ok := localhls.RungDelivery(top.Delivery(), top.VideoCodec)
		if !ok {
			return "", ""
		}
		rungD, codec = d, localhls.RungCodec(top.VideoCodec)
		// Every level of a ladder shares one container: an H.264 original, which
		// plays alone as a TS copy, is copied into fMP4 here like its rungs.
		if top.Delivery() == localhls.CopyTS {
			fm, err := a.transcoder().PlanFor(path, 0, localhls.CopyFMP4)
			if err != nil || fm.Delivery() != localhls.CopyFMP4 {
				return "", ""
			}
			top = fm
		}
	}
	type level struct {
		plan  *localhls.Plan
		label int
	}
	levels := []level{{top, 0}}
	for _, rr := range localhls.LadderFor(top, codec) {
		p, err := a.transcoder().PlanFor(path, rr.Label, rungD)
		if err != nil || p.Delivery() != rungD {
			continue // a rung that could not be built as its family is left out, never mixed in
		}
		levels = append(levels, level{p, rr.Label})
	}
	if len(levels) < 2 {
		return "", ""
	}
	// The audio track and boost ride on every level (each level's playlist mints
	// them into its segment URIs, exactly as the single playlist does).
	sel := ""
	if audioStream != top.AudioStream {
		sel += "&audio=" + strconv.Itoa(audioStream)
	}
	if g := parseGainParam(r); g > 1 {
		sel += "&gain=" + strconv.FormatFloat(g, 'f', 3, 64)
	}
	base := r.URL.EscapedPath()
	var b strings.Builder
	var desc []string
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	for _, l := range levels {
		v := l.plan.Variant()
		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d", v.Bandwidth, v.AverageBandwidth)
		if v.Width > 0 && v.Height > 0 {
			fmt.Fprintf(&b, ",RESOLUTION=%dx%d", v.Width, v.Height)
		}
		if v.FrameRate > 0 {
			fmt.Fprintf(&b, ",FRAME-RATE=%.3f", v.FrameRate)
		}
		if v.Codecs != "" {
			fmt.Fprintf(&b, ",CODECS=\"%s\"", v.Codecs)
		}
		uri := base + "?hls=1&v=" + variantParam(l.plan.Delivery())
		if l.label > 0 {
			uri += "&maxh=" + strconv.Itoa(l.label)
		}
		b.WriteString("\n" + uri + sel + "\n")
		desc = append(desc, fmt.Sprintf("%s %dx%d ~%dk", l.plan.Delivery(), v.Width, v.Height, v.AverageBandwidth/1000))
	}
	return b.String(), strings.Join(desc, ", ")
}

// variantParam is a level's &v= value: its delivery's segment param, or "r" for
// the fixed-grid re-encode (whose segment param is empty).
func variantParam(d localhls.Delivery) string {
	if p := d.Param(); p != "" {
		return p
	}
	return "r"
}

// serveVariantPlaylist answers one level of an adaptive master playlist
// (?hls=1&v=<delivery>[&maxh=][&audio=][&gain=]): that plan's media playlist.
// The master minted the URI after the caps decision, so it needs no stored caps.
func (a *App) serveVariantPlaylist(w http.ResponseWriter, r *http.Request, path, v string) bool {
	if !encoder.Cached().Available {
		http.Error(w, "no usable encoder", http.StatusServiceUnavailable)
		return true
	}
	plan, err := a.transcoder().PlanFor(path, parseMaxHParam(r), localhls.DeliveryFromParam(v))
	if err != nil {
		http.Error(w, "cannot analyze source", http.StatusInternalServerError)
		return true
	}
	setPlaylistHeaders(w, r)
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return true
	}
	audioStream := plan.AudioStreamOrDefault(parseAudioParam(r))
	io.WriteString(w, plan.MediaPlaylistAudio(r.URL.EscapedPath(), audioStream, parseGainParam(r))) //nolint:errcheck
	return true
}

// copyDelivery picks the stream-copy container for a source video the client
// can decode, with the reason for the log. H.264 rides MPEG-TS, which hls.js
// demuxes everywhere. HEVC and AV1 play through MSE only from fragmented MP4,
// so they are copied only when the client's MediaSource reported the codec at
// the source's bit depth (mse, from MediaSource.isTypeSupported: "hevc",
// "hevc10", "av1", "av1_10"). Anything else re-encodes to H.264. The TV chip's
// own decode support (caps.codecs) is necessary but not sufficient: the browser
// layer (hls.js/MSE), not the chip, takes the segment.
func copyDelivery(v source.SourceVideoTrack, mse []string) (localhls.Delivery, string) {
	codec := strings.ToLower(v.Codec)
	depth := pixelBitDepth(v.PixelFormat)
	var need string
	switch codec {
	case "h264", "avc1", "h.264":
		return localhls.CopyTS, "h264 stream copy into MPEG-TS"
	case "hevc", "h265":
		need = "hevc"
	case "av1":
		need = "av1"
	default:
		return localhls.Reencode, codec + " is not stream-copied for browsers"
	}
	switch {
	case depth == 10 && need == "hevc":
		need = "hevc10"
	case depth == 10:
		need += "_10"
	case depth > 10:
		return localhls.Reencode, fmt.Sprintf("%d-bit %s is not stream-copied", depth, codec)
	}
	if !localhls.FMP4Enabled() {
		return localhls.Reencode, "fMP4 copy switched off (UPCAST_HLS_FMP4=0 or UPCAST_HLS_COPY=0)"
	}
	for _, m := range mse {
		if m == need {
			return localhls.CopyFMP4, codec + " stream copy into fMP4 (client MSE plays " + need + ")"
		}
	}
	return localhls.Reencode, "client MSE does not report " + need + ", re-encoding to H.264"
}

// pixelBitDepthRe matches the per-component depth ffmpeg pixel formats spell
// before their endianness (yuv420p10le, p010le, yuv444p12be).
var pixelBitDepthRe = regexp.MustCompile(`(\d+)(?:le|be)$`)

// pixelBitDepth reports the per-component bit depth of an ffmpeg pixel format:
// 8 for the plain formats (yuv420p, nv12), else the depth it spells out.
func pixelBitDepth(pixFmt string) int {
	if m := pixelBitDepthRe.FindStringSubmatch(strings.ToLower(pixFmt)); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 8 {
			return n
		}
	}
	return 8
}

// parseAudioParam reads the ?audio=<streamIndex> selector (issue #2); -1 (the
// default sentinel) when absent or malformed, which AudioStreamOrDefault maps
// to the plan's default audio stream.
func parseAudioParam(r *http.Request) int {
	v := r.URL.Query().Get("audio")
	if v == "" {
		return -1
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return -1
	}
	return n
}

// parseGainParam reads the ?gain=<multiplier> volume boost applied as an audio
// filter in the segment encode (the app's boost, so the loudness is IN the stream
// and needs no client Web Audio that would drift A/V). Returns 1 (no boost) when
// absent, malformed, or <=1; capped at 4 (+12 dB) so a bad value cannot blast out.
func parseGainParam(r *http.Request) float64 {
	v := r.URL.Query().Get("gain")
	if v == "" {
		return 1
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || n <= 1 {
		return 1
	}
	if n > 8 {
		n = 8 // ceiling: 8x = +18 dB (very quiet old-movie masters need it); a limiter in the encode keeps it clip-safe
	}
	return n
}

// originalAudio is the audio language that asks for the file's own first track.
const originalAudio = "orig"

// wantsAudio is the test for the audio language a client listens in: lang, else the
// one it stored with its caps, else this server's PREFERRED_AUDIO_LANGUAGE (the
// server's own language when unset), which casting already goes by. nil when it
// wants the file's first track whatever its language.
func (a *App) wantsAudio(lang string, caps clientCapsRequest) func(string) bool {
	if lang == "" {
		lang = caps.AudioLang
	}
	if lang == "" && a.PreferredAudioLanguage != nil {
		lang = a.PreferredAudioLanguage()
	}
	name := media.Languages[strings.ToLower(lang)]
	if lang == originalAudio || name == "" {
		return nil
	}
	return func(l string) bool { return media.Languages[strings.ToLower(l)] == name }
}

// audioStreamFor is the track a request plays: the one it names (?audio=), else the
// first in the language it listens in (?alang=, see wantsAudio).
func (a *App) audioStreamFor(r *http.Request, plan *localhls.Plan, caps clientCapsRequest) int {
	if as := parseAudioParam(r); as >= 0 && plan.AudioStreamOrDefault(as) == as {
		return as
	}
	return plan.AudioStreamIn(a.wantsAudio(r.URL.Query().Get("alang"), caps))
}

// parsePreviewParam reads ?preview=<seconds>|auto, a menu preview asking for only
// the stretch it will play (localhls.PreviewPlaylist). auto is -1: the server
// knows the title's length, the menu often does not.
func parsePreviewParam(r *http.Request) (from float64, ok bool) {
	v := r.URL.Query().Get("preview")
	if v == "auto" {
		return -1, true
	}
	from, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(from) || math.IsInf(from, 0) || from < 0 {
		return 0, false
	}
	return from, true
}

// parseMaxHParam reads the ?maxh=<height> preview downscale hint (the hover
// preview asks for 240 so it is never a full source-resolution encode). Returns
// 0 (= source resolution, the "This device" player) when absent, malformed, or
// outside a sane [144, 2160] range.
func parseMaxHParam(r *http.Request) int {
	v := r.URL.Query().Get("maxh")
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 144 || n > 2160 {
		return 0
	}
	return n
}

// defaultBrowserCaps is a generic browser profile (H.264 video, AAC audio, MP4
// container) used for a ?maxh preview transcode when the client has no stored
// /client-caps. It forces any HEVC/other video and any non-AAC audio to be
// re-encoded, so the preview is always a receiver-playable H.264/AAC stream.
func defaultBrowserCaps() clientCapsRequest {
	var c clientCapsRequest
	c.Codecs.Video = []string{"h264"}
	c.Codecs.Audio = []string{"aac"}
	c.Formats = []string{"mp4"}
	return c
}

// serveHLSSegment transcodes and streams one segment (issue #104). The
// segment URLs are minted by serveTranscode's playlist, so reaching here means
// the client already has stored caps; it is still gated on a usable encoder.
func (a *App) serveHLSSegment(w http.ResponseWriter, r *http.Request, path, nStr string) bool {
	n, err := strconv.Atoi(nStr)
	if err != nil || n < 0 {
		http.Error(w, "bad segment index", http.StatusBadRequest)
		return true
	}
	if !encoder.Cached().Available {
		http.Error(w, "no usable encoder", http.StatusServiceUnavailable)
		return true
	}
	// &vcopy=<1|fmp4> (minted by the playlist) rebuilds the matching COPY plan, so
	// the segment's keyframe boundaries and container match the playlist the
	// client fetched. Absent, this is the re-encode plan.
	plan, err := a.transcoder().PlanForFormat(path, parseMaxHParam(r), localhls.DeliveryFromParam(r.URL.Query().Get("vcopy")), r.URL.Query().Get("fmt")) // &fmt: the format the playlist was minted in (a pre-upgrade playlist keeps its format)
	if err != nil {
		http.Error(w, "cannot analyze source", http.StatusInternalServerError)
		return true
	}
	if n >= plan.SegmentCount() {
		http.Error(w, "segment out of range", http.StatusNotFound)
		return true
	}
	w.Header().Set("Content-Type", plan.SegmentMIME())
	w.Header().Set("Cache-Control", "no-store")
	if origin := r.Header.Get("Origin"); origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return true
	}
	w.WriteHeader(http.StatusOK)
	audioStream := plan.AudioStreamOrDefault(parseAudioParam(r)) // issue #2 audio track
	clientAddr, _ := a.callerIP(r)                               // a cast and an APK are separate devices: each gets its own transcode session for the same title
	if err := plan.WriteSegmentAudio(r.Context(), w, n, audioStream, parseGainParam(r), clientAddr.String()); err != nil {
		// The 200 status and headers are already committed (early, so a slow cold
		// segment never trips the player's time-to-first-byte timeout); the transcode
		// failed or the client disconnected. Log it.
		log.Debugf(ns, "hls segment %d (audio %d) for %s: %v", n, audioStream, path, err)
		if r.Context().Err() == nil {
			// The client is still there and got no bytes. Abort the connection rather
			// than end an empty 200: hls.js reads an empty body as a corrupt fragment
			// (fragParsingError) and switches LEVEL on it - with an adaptive ladder, up
			// to the full-rate original on a slow link - whereas a network error it
			// simply retries on the same level.
			panic(http.ErrAbortHandler)
		}
	}
	return true
}

// serveHLSInit answers a CopyFMP4 playlist's #EXT-X-MAP: the init segment
// (ftyp+moov) the player fetches once, before its first media segment. The init
// depends on the chosen audio track, so its URI carries the segments' selectors.
func (a *App) serveHLSInit(w http.ResponseWriter, r *http.Request, path string) bool {
	if !encoder.Cached().Available {
		http.Error(w, "no usable encoder", http.StatusServiceUnavailable)
		return true
	}
	plan, err := a.transcoder().PlanForFormat(path, parseMaxHParam(r), localhls.DeliveryFromParam(r.URL.Query().Get("vcopy")), r.URL.Query().Get("fmt")) // &fmt: the format the playlist was minted in (a pre-upgrade playlist keeps its format)
	if err != nil {
		http.Error(w, "cannot analyze source", http.StatusInternalServerError)
		return true
	}
	if !plan.HasInit() {
		http.Error(w, "this delivery has no init segment", http.StatusNotFound)
		return true
	}
	audioStream := plan.AudioStreamOrDefault(parseAudioParam(r))
	init, err := plan.InitSegment(r.Context(), audioStream)
	if err != nil {
		log.Infof(ns, "hls init segment (audio %d) for %s: %v", audioStream, path, err)
		http.Error(w, "init segment unavailable", http.StatusInternalServerError)
		return true
	}
	w.Header().Set("Content-Type", localhls.FMP4ContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(init)))
	if origin := r.Header.Get("Origin"); origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return true
	}
	w.Write(init) //nolint:errcheck
	return true
}

// sourceVideoTrack returns the source's first video track (codec, pixel format)
// from the factory metadata; the zero value when there is none.
func sourceVideoTrack(src source.MediaSource) source.SourceVideoTrack {
	if md := src.Metadata(); md != nil && len(md.Source.VideoTracks) > 0 {
		return md.Source.VideoTracks[0]
	}
	return source.SourceVideoTrack{}
}

// sourceCodecLabels returns the source's first video/audio codec names (for
// diagnostic logging of the local-playback decision); "-" when a track is
// absent, "?" when metadata is unavailable.
func sourceCodecLabels(src source.MediaSource) (video, audio string) {
	video, audio = "?", "?"
	md := src.Metadata()
	if md == nil {
		return
	}
	video, audio = "-", "-"
	if len(md.Source.VideoTracks) > 0 {
		video = md.Source.VideoTracks[0].Codec
	}
	if len(md.Source.AudioTracks) > 0 {
		audio = md.Source.AudioTracks[0].Codec
	}
	return
}

// decisionOf extracts the factory decision from a media source (both the
// direct and the HLS source expose Decision()).
func decisionOf(src source.MediaSource) (source.Decision, bool) {
	d, ok := src.(interface{ Decision() source.Decision })
	if !ok {
		return source.Decision{}, false
	}
	return d.Decision(), true
}

// maxMissingAudio is how much sound a file may lack, in seconds, and still be
// played as it is: about where the picture and the sound visibly part.
const maxMissingAudio = 0.1

// browserDecision is decisionOf for a browser (the TV app's page, the phone). A
// browser plays audio blocks back to back whatever their timestamps, so a file
// with small gaps in its sound drifts out of sync when it is played as it is: 7s
// by the end of a film whose track lacked 323 slivers of it. Such a file is delivered as HLS, whose audio encode fills the gaps.
func browserDecision(src source.MediaSource) (source.Decision, bool) {
	d, ok := decisionOf(src)
	if ok && d.Direct && d.MissingAudio > maxMissingAudio {
		d.Direct, d.HLS, d.TranscodeAudio = false, true, true
	}
	return d, ok
}

// transcoder lazily builds the local HLS transcoder (its plan cache is shared
// across the playlist request and the segment requests that follow).
func (a *App) transcoder() *localhls.Transcoder {
	a.capsMu.Lock()
	defer a.capsMu.Unlock()
	if a.localHLS == nil {
		a.localHLS = localhls.NewTranscoder()
	}
	return a.localHLS
}

// libraryContentType maps a media extension to a MIME type for browser
// playback (the local "This device" <video>). Falls back to Go's mime DB, then
// a generic octet-stream. Mirrors internal/media/source's content typing.
func libraryContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v", ".mov":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".ogv":
		return "video/ogg"
	case ".mkv":
		return "video/x-matroska"
	case ".avi":
		return "video/x-msvideo"
	case ".ts", ".m2ts", ".mts":
		return "video/mp2t"
	case ".wmv":
		return "video/x-ms-wmv"
	case ".flv":
		return "video/x-flv"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a", ".aac":
		return "audio/mp4"
	case ".flac":
		return "audio/flac"
	case ".wav":
		return "audio/wav"
	}
	if ct := mime.TypeByExtension(filepath.Ext(path)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

// handleLocalTracks answers GET /local-tracks?name=<basename> with the local
// "This device" player's selectable tracks - subtitles (embedded text streams +
// any sidecar, issue #113) AND audio streams (issue #2) - as
// {success:true, subtitle:[...], audio:[...]}. It is session-independent (the
// per-session /<sid>/track-list needs a live cast session, which local playback
// deliberately does not create). The row shape mirrors the cast /track-list so
// the PWA renders it with the same selector UI.
// handleLocalScreenshot answers GET /local-screenshot?name=<basename>&pct=<0..1>
// with a small JPEG frame at that fraction of the file: the scrub-preview
// thumbnail the receiver patch overlays while moving the progress bar. The
// client sends pct (it knows the media duration), so no extra probe is needed.
// Session-independent (keyed by basename like /local-tracks), CORS-enabled.
func (a *App) handleLocalScreenshot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if a.ResolveFile == nil {
		http.NotFound(w, r)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	mediaPath, ok := a.ResolveFile(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	// The scrub preview sends the absolute second (&sec=); the server then skips
	// the duration ffprobe (one process per preview instead of two). Library
	// tiles and older clients still send a fraction (&pct=). sec wins when both
	// are present.
	opts := media.ScreenshotOptions{Width: 320}
	if secStr := r.URL.Query().Get("sec"); secStr != "" {
		if sec, err := strconv.ParseFloat(secStr, 64); err == nil {
			if sec < 0 {
				sec = 0
			}
			opts.Seconds = sec
			opts.HasSeconds = true
		}
	}
	if !opts.HasSeconds {
		pct, _ := strconv.ParseFloat(r.URL.Query().Get("pct"), 64)
		if pct < 0 {
			pct = 0
		} else if pct > 0.999 {
			pct = 0.999
		}
		opts.Percentage = pct
		opts.HasPercentage = true
	}
	img, err := media.Screenshot(mediaPath, opts)
	if err != nil {
		http.Error(w, "screenshot failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write(img) //nolint:errcheck
}

func (a *App) handleLocalTracks(w http.ResponseWriter, r *http.Request) {
	if a.ResolveFile == nil {
		http.NotFound(w, r)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	mediaPath, ok := a.ResolveFile(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	subs := a.localSubtitleRows(mediaPath)
	caps, _ := a.lookupCaps(r)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	resp := map[string]interface{}{
		"success":  true,
		"subtitle": subs,
		"audio":    a.localAudioRows(mediaPath, a.wantsAudio(r.URL.Query().Get("alang"), caps)),
	}
	// Offer the OpenSubtitles "Search online" source only when the provider is
	// enabled AND the file has no embedded/sidecar subtitle of its own (issue
	// #100: the remote source is the fallback, not a competitor to local subs).
	if a.OpenSubtitles.Enabled() && len(subs) == 0 {
		resp["remote"] = map[string]interface{}{"available": true, "provider": "OpenSubtitles"}
	}
	writeJSON(w, resp)
}

// handleLocalSubtitle serves subtitle WebVTT for the local "This device" player
// (?name=<basename> resolves the media file), the session-independent
// counterpart of the per-session /<sid>/subtitles route (issue #113):
//
//   - ?track=<streamIdx> → the embedded subtitle stream extracted to WebVTT via
//     ffmpeg (the transcode plan carries the extractable stream indices).
//   - (default)          → the sidecar sibling with the same stem, if present
//     (unchanged legacy path: .vtt served as-is, .srt converted inline).
//
// The track LIST lives at /local-tracks. No match → 404.
func (a *App) handleLocalSubtitle(w http.ResponseWriter, r *http.Request) {
	if a.ResolveFile == nil {
		http.NotFound(w, r)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	mediaPath, ok := a.ResolveFile(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if ts := r.URL.Query().Get("track"); ts != "" {
		a.serveEmbeddedSubtitle(w, r, mediaPath, ts)
		return
	}
	a.serveSidecarSubtitle(w, r, mediaPath)
}

// localSubtitleRow is one entry of the local player's subtitle-track list. Track
// is the ffmpeg stream index for an embedded track (-1 for a sidecar); Source is
// "embedded" or "sidecar". The shape carries language/codec/title so the PWA's
// existing track-selector rows render it exactly like the cast /track-list.
type localSubtitleRow struct {
	Index    int    `json:"index"`
	Track    int    `json:"track"`
	Language string `json:"language,omitempty"`
	Codec    string `json:"codec,omitempty"`
	Title    string `json:"title,omitempty"`
	Source   string `json:"source"`
}

// localAudioRow is one entry of the local player's audio-track list (issue #2).
// Track is the ffmpeg stream index (the ?audio= selector value); Default marks
// the stream served when no ?audio= is requested.
type localAudioRow struct {
	Index    int    `json:"index"`
	Track    int    `json:"track"`
	Language string `json:"language,omitempty"`
	Codec    string `json:"codec,omitempty"`
	Channels int    `json:"channels,omitempty"`
	Title    string `json:"title,omitempty"`
	Default  bool   `json:"default"`
}

// localSubtitleRows lists the file's subtitle tracks: a sidecar row (if a
// sibling exists) followed by every embedded text-subtitle stream the transcode
// plan can extract to WebVTT.
func (a *App) localSubtitleRows(mediaPath string) []localSubtitleRow {
	rows := []localSubtitleRow{}
	if _, _, ok := findSidecar(mediaPath); ok {
		rows = append(rows, localSubtitleRow{Index: 0, Track: -1, Title: "Subtitles", Language: "en", Source: "sidecar"})
	}
	if plan, err := a.transcoder().PlanFor(mediaPath, 0, localhls.Reencode); err == nil {
		for _, s := range plan.Subs {
			rows = append(rows, localSubtitleRow{
				Index:    len(rows),
				Track:    s.Stream,
				Language: s.Language,
				Codec:    s.Codec,
				Title:    s.Title,
				Source:   "embedded",
			})
		}
	}
	return rows
}

// localAudioRows lists the file's audio streams for the local player's audio
// selector (issue #2). Every track is delivered re-encoded to stereo AAC by the
// transcode, so any of them is browser-playable regardless of source codec.
func (a *App) localAudioRows(mediaPath string, wants func(string) bool) []localAudioRow {
	rows := []localAudioRow{}
	plan, err := a.transcoder().PlanFor(mediaPath, 0, localhls.Reencode)
	if err != nil {
		return rows
	}
	playing := plan.AudioStreamIn(wants)
	for i, at := range plan.Audios {
		rows = append(rows, localAudioRow{
			Index:    i,
			Track:    at.Stream,
			Language: at.Language,
			Codec:    at.Codec,
			Channels: at.Channels,
			Title:    at.Title,
			Default:  at.Stream == playing,
		})
	}
	return rows
}

// serveEmbeddedSubtitle answers ?track=<streamIdx> with the embedded subtitle
// stream extracted to WebVTT. The stream index is validated against the plan's
// extractable tracks (SubtitleVTT rejects anything else), so an arbitrary -map
// target cannot be injected.
func (a *App) serveEmbeddedSubtitle(w http.ResponseWriter, r *http.Request, mediaPath, ts string) {
	stream, err := strconv.Atoi(ts)
	if err != nil || stream < 0 {
		http.NotFound(w, r)
		return
	}
	plan, err := a.transcoder().PlanFor(mediaPath, 0, localhls.Reencode)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	vtt, err := plan.SubtitleVTT(r.Context(), stream)
	if err != nil {
		log.Debugf(ns, "local embedded subtitle %s#%d: %v", filepath.Base(mediaPath), stream, err)
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Write(ensureVTTHeader(vtt)) //nolint:errcheck
}

// serveSidecarSubtitle serves the sidecar sibling with the media's stem, if one
// exists (.vtt as-is, .srt converted inline); 404 otherwise.
func (a *App) serveSidecarSubtitle(w http.ResponseWriter, r *http.Request, mediaPath string) {
	path, ext, ok := findSidecar(mediaPath)
	if !ok {
		http.NotFound(w, r)
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if strings.HasSuffix(ext, ".vtt") {
		w.Write(ensureVTTHeader(b)) //nolint:errcheck
	} else {
		w.Write([]byte(srtToVTT(string(b)))) //nolint:errcheck
	}
}

// findSidecar looks for a subtitle file sitting next to the media with the same
// stem. Returns the path and the matched extension.
func findSidecar(mediaPath string) (path, ext string, ok bool) {
	dir := filepath.Dir(mediaPath)
	stem := strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath))
	for _, e := range []string{".vtt", ".en.vtt", ".srt", ".en.srt"} {
		p := filepath.Join(dir, stem+e)
		if _, err := os.Stat(p); err == nil {
			return p, e, true
		}
	}
	return "", "", false
}

// ensureVTTHeader prepends the WEBVTT signature if a .vtt file somehow lacks it.
func ensureVTTHeader(b []byte) []byte {
	if strings.HasPrefix(strings.TrimSpace(string(b)), "WEBVTT") {
		return b
	}
	return append([]byte("WEBVTT\n\n"), b...)
}

// srtToVTT is a minimal SubRip→WebVTT conversion: add the header and switch the
// millisecond comma to a dot on cue-timing lines. (Styled ASS/SSA and embedded
// tracks are not handled locally - a documented limitation.)
func srtToVTT(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		if strings.Contains(ln, "-->") {
			lines[i] = strings.ReplaceAll(ln, ",", ".")
		}
	}
	return "WEBVTT\n\n" + strings.Join(lines, "\n")
}

// handleSessionRoute delegates /<sessionId>/media etc. to the current
// desktop session.
func (a *App) handleSessionRoute(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) < 2 || a.Media == nil {
		http.NotFound(w, r)
		return
	}
	sessionID, name := parts[0], parts[1]
	pc := a.Media(sessionID)
	if pc == nil {
		http.NotFound(w, r)
		return
	}
	switch name {
	case "media":
		pc.HandleMediaRequest(w, r)
	case "screenshot":
		pc.HandleScreenshotRequest(w, r)
	case "subtitles":
		pc.HandleSubtitleRequest(w, r)
	case "subtitle-styles":
		pc.HandleSubtitleStyleRequest(w, r)
	case "subtitle-fonts":
		pc.HandleSubtitleFontRequest(w, r)
	case "font":
		pc.HandleFontRequest(w, r)
	default:
		http.NotFound(w, r)
	}
}

// CompatHandler builds the compat-port mux: the legacy
// /terminate lifecycle endpoint that the master/worker shell used to stop
// the old instance.
//
// The audit's 5556 correction (issue #41): /terminate lives on THIS
// listener only - a middleware on the main mux cannot cover it - and the
// tier gate classifies it as loopback-only (never elevated), so a LAN
// caller cannot kill the server. The gate is inert until EnforceAccess is
// set (#32); the audit asserts both states.
func (a *App) CompatHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/terminate", func(w http.ResponseWriter, r *http.Request) {
		// The compat port is a kill switch - loopback-only (issues #32/#41):
		// classify pins /terminate to TierTerminate and the gate allows it
		// from loopback only (never elevated), so a LAN caller can't stop the
		// server. The desktop's own restart flow always calls it from loopback.
		log.Infof(ns, "/terminate hit on compat port")
		writeJSON(w, map[string]interface{}{"success": true})
		if a.OnTerminate != nil {
			a.OnTerminate()
		}
	})
	return a.accessGate(mux)
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}
