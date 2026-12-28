package keystone

// receiverpatch.go serves the runtime patch that the Videostream custom
// receiver loads at play time. The receiver is CDN-hosted and immutable, but
// its page has no CSP, so a tiny trusted bootstrap prepended to the LOAD title
// (session.receiverPatchBootstrap) runs an <img onerror> that loads
// /receiver-patch.js here. The patch restyles the now-playing bar, brands the
// initial screen and adds a next-episode affordance + remote-key handler. Its
// actions fire back as image beacons to /next-now. A bridge for testing
// receiver improvements before Upcast hosts its own receiver.

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// buildTS is the server binary's build time (its mtime), so the Settings tab can
// show HOW OLD the running build is. Computed once.
var buildTS = func() int64 {
	if exe, err := os.Executable(); err == nil {
		if fi, err := os.Stat(exe); err == nil {
			return fi.ModTime().Unix()
		}
	}
	return time.Now().Unix()
}()

// buildCommit is the unix commit time of the source the binary was built from,
// stamped at build time:
//
//	-ldflags "-X github.com/DigitalCyberSoft/upcast/internal/keystone.buildCommit=$(git log -1 --format=%ct)"
//
// Empty in an unstamped build.
var buildCommit = ""

// receiverCommitTS is the commit time of the receiver this server serves: the
// UPCAST_DEV_ASSETS checkout's HEAD in dev mode (the page is read from there), else
// the build's stamped commit, else 0. The TV app loads its page from the server
// with the newest one, so every TV runs the latest receiver on the network.
// The git lookup is cached for a minute.
func receiverCommitTS() int64 {
	commitMu.Lock()
	defer commitMu.Unlock()
	if time.Since(commitAt) < time.Minute {
		return commitTS
	}
	commitAt = time.Now()
	commitTS = 0
	if devAssetsDir != "" {
		if out, err := exec.Command("git", "-C", devAssetsDir, "log", "-1", "--format=%ct").Output(); err == nil {
			if v, perr := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); perr == nil {
				commitTS = v
				return commitTS
			}
		} else {
			log.Debugf(ns, "receiver commit: git log in %s: %v", devAssetsDir, err)
		}
	}
	if v, err := strconv.ParseInt(buildCommit, 10, 64); err == nil {
		commitTS = v
	}
	return commitTS
}

var (
	commitMu sync.Mutex
	commitAt time.Time
	commitTS int64
)

// AppVersion serves GET /app-version: what this server would give a TV, so the app
// can load its receiver from the newest server and update itself from the one with
// the newest app.
func (ks *KeystoneServer) AppVersion(w http.ResponseWriter, r *http.Request) {
	if allowCrossOriginRead(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]interface{}{
		"success":        true,
		"receiverCommit": receiverCommitTS(),
		"apkVersion":     ApkVersion,
		"apkVersionCode": ApkVersionCode,
		"serverId":       ks.keystoneID,
	})
}

// receiverAssets are the files that make up the receiver the TV actually runs:
// the host page + media engine (mock-receiver.html), the shared browse/controls UI
// (receiver-patch.js) and the media library (hls.min.js). A change to ANY of them
// means the live TV is running stale code, so together they drive the Settings
// "updated" age and (via receiverHostVersion) the idle auto-refresh.
var receiverAssets = []string{
	"internal/keystone/mock-receiver.html",
	"internal/keystone/receiver-patch.js",
	"internal/server/app/hls.min.js",
}

// patchTS is when the receiver the TV runs last changed: the NEWEST mtime among
// receiverAssets in dev mode (UPCAST_DEV_ASSETS), else the binary build time. The
// Settings tab shows its age; keying it off the newest asset (not just
// receiver-patch.js) means a host-page edit - e.g. an hls.js buffer-config fix in
// mock-receiver.html - moves it too, so a fresh deploy no longer reads as stale.
func patchTS() int64 {
	if devAssetsDir != "" {
		var newest int64
		for _, rel := range receiverAssets {
			if fi, err := os.Stat(filepath.Join(devAssetsDir, filepath.FromSlash(rel))); err == nil {
				if t := fi.ModTime().Unix(); t > newest {
					newest = t
				}
			}
		}
		if newest > 0 {
			return newest
		}
	}
	return buildTS
}

// assetVer is the cache-busting token appended as ?v= to a served include so a
// changed file gets a fresh URL while unchanged ones stay cached (served immutable):
// the file's mtime in dev mode (UPCAST_DEV_ASSETS), else the binary build time. An
// mtime, not a content hash, so it is cheap and moves the instant a dev saves the file.
func assetVer(rel string) string {
	ts := buildTS
	if devAssetsDir != "" {
		if fi, err := os.Stat(filepath.Join(devAssetsDir, filepath.FromSlash(rel))); err == nil {
			ts = fi.ModTime().Unix()
		}
	}
	return strconv.FormatInt(ts, 36)
}

// receiverHostVersion is a cache-busting token over the HOST page + media library
// (mock-receiver.html, hls.min.js) - the receiver parts that live OUTSIDE
// receiver-patch.js and so cannot be picked up by re-injecting the patch. When it
// changes, the idle probe FULL-reloads the TV (not a patch re-inject), so a host-page
// edit reaches an already-open TV. Only the APK/mock host records it (see MockReceiver);
// on the immutable CDN receiver it is absent and the reload path stays disabled.
func receiverHostVersion() string {
	return assetVer("internal/keystone/mock-receiver.html") + "." + assetVer("internal/server/app/hls.min.js")
}

//go:embed receiver-patch.js
var receiverPatchJS []byte

// devAssetsDir, set to the repo root via UPCAST_DEV_ASSETS, makes the server read
// the receiver patch, the mock receiver and the PWA assets from DISK on each
// request instead of the embedded copies, so a UI edit is picked up with NO Go
// rebuild and NO server restart. The receiver's content-hash version then moves
// on save, so the idle auto-refresh hot-swaps a live TV within ~30s. Empty in
// production (the embedded bytes are authoritative). A dev-only convenience: the
// files it reads are the same ones embedded at build time.
var devAssetsDir = strings.TrimSpace(os.Getenv("UPCAST_DEV_ASSETS"))

// devAsset reads a repo-relative file from devAssetsDir when dev mode is on;
// (nil,false) in production or on any read error, so callers fall back to embed.
func devAsset(rel string) ([]byte, bool) {
	if devAssetsDir == "" {
		return nil, false
	}
	b, err := os.ReadFile(filepath.Join(devAssetsDir, filepath.FromSlash(rel)))
	if err != nil {
		return nil, false
	}
	return b, true
}

// receiverPatchVersion is a short content fingerprint of the embedded patch,
// computed once at startup. The cast device caches /receiver-patch.js by URL and
// ignores our no-store header, so a rebuilt patch would keep serving from the
// TV's stale cache. Callers append it as ?v=<hash> to the load URL so the URL
// changes exactly when the patch bytes change, forcing a fresh fetch (refs #103
// applied the same content-hash cache busting to the PWA shell). The hash covers
// only the stable embedded bytes, not the per-host UPCAST_BASE line prepended at
// serve time, so every TV on the LAN shares one token that moves only on rebuild.
var embeddedPatchVersion = func() string {
	sum := sha256.Sum256(receiverPatchJS)
	return hex.EncodeToString(sum[:])[:12]
}()

// receiverPatchBytes is the patch body to serve: the on-disk copy in dev mode
// (UPCAST_DEV_ASSETS), else the embedded bytes.
func receiverPatchBytes() []byte {
	if b, ok := devAsset("internal/keystone/receiver-patch.js"); ok {
		return b
	}
	return receiverPatchJS
}

// receiverPatchVersion is the content fingerprint of the bytes that WILL be
// served: recomputed from disk in dev mode (so an edit moves the version and the
// auto-refresh fires), else the cached embedded hash.
func receiverPatchVersion() string {
	if b, ok := devAsset("internal/keystone/receiver-patch.js"); ok {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])[:12]
	}
	return embeddedPatchVersion
}

// ReceiverPatchVersion returns the patch content fingerprint used to cache-bust
// the receiver-patch.js URL the cast receiver loads.
func ReceiverPatchVersion() string { return receiverPatchVersion() }

// receiverPatchHead is the identity the served patch opens with, for the Settings
// tab: the server version + build time and the patch's own change time, so the TV
// can show what is running and how old it is, and the LATEST APK version this
// server serves at /get.apk (the running APK reports its own as ?apkv=; Settings
// compares the two to flag an outdated app).
func (ks *KeystoneServer) receiverPatchHead() string {
	return "var UPCAST_SERVER_VER=" + strconv.Quote(ks.Version) + ";\n" +
		"var UPCAST_BUILD_TS=" + strconv.FormatInt(buildTS, 10) + ";\n" +
		"var UPCAST_PATCH_TS=" + strconv.FormatInt(patchTS(), 10) + ";\n" +
		"var UPCAST_APK_VER=" + strconv.Quote(ApkVersion) + ";\n"
}

// receiverPatchBuild fingerprints receiverPatchHead. A URL carrying it as &b= next
// to ?v=<patch version> names exactly one response, so that response can be cached.
func (ks *KeystoneServer) receiverPatchBuild() string {
	sum := sha256.Sum256([]byte(ks.receiverPatchHead()))
	return hex.EncodeToString(sum[:])[:8]
}

// ReceiverPatch serves GET /receiver-patch.js. A `var UPCAST_BASE=...` line is
// prepended so the patch's action beacons target the same host the receiver
// reached us on (the LAN ip:port). No session state is read; it is a plain
// read-tier route the cast device fetches over the LAN.
//
// Asked for by its current ?v= and &b= it is cacheable for good: the TV then skips
// a 290 KB download and, from the second start, the compile (the browser keeps the
// compiled code of a cached script). Any other request is no-store.
func (ks *KeystoneServer) ReceiverPatch(w http.ResponseWriter, r *http.Request) {
	ver, head := receiverPatchVersion(), ks.receiverPatchHead()
	q := r.URL.Query()
	if q.Get("v") == ver && q.Get("b") == ks.receiverPatchBuild() {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-store")
	}
	var body bytes.Buffer
	body.WriteString("var UPCAST_BASE=" + strconv.Quote("http://"+r.Host) + ";\n")
	// The served patch knows its own version so it can hot-swap a live receiver:
	// a same-version load is a no-op, a new version tears the old one down first.
	body.WriteString("var UPCAST_PATCH_VER=" + strconv.Quote(ver) + ";\n" + head)
	body.Write(receiverPatchBytes())
	writeBody(w, r, "application/javascript; charset=utf-8", body.Bytes())
}

// ReceiverPatchVersionScript serves GET /receiver-patch-version.js: a tiny
// self-acting auto-refresh probe. The live patch loads it on an interval during
// idle browse (a script load works cross-origin on the receiver, where a fetch
// is mixed-content blocked from the https CDN page to our http LAN host). Baked
// with the current build version + this host's base, it injects the full
// /receiver-patch.js ONLY when the running patch's mounted version differs from
// the current build; that patch's version-aware mount then tears the stale
// instance down and mounts fresh. So a redeploy reaches an idle TV without a
// re-cast. No-store so the probe itself is never cached.
func (ks *KeystoneServer) ReceiverPatchVersionScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	base := "http://" + r.Host
	body := "(function(){try{var V=" + strconv.Quote(receiverPatchVersion()) +
		",H=" + strconv.Quote(receiverHostVersion()) +
		",B=" + strconv.Quote(base) + ";" +
		// Host page (mock-receiver.html / hls.min.js) changed: re-injecting the patch
		// cannot pick that up (the media engine + inline setup live in the host page),
		// so full-reload the idle TV. __UPCAST_HOST_VER is what the live page booted
		// with (injected by MockReceiver); it is absent on the CDN receiver, so that
		// path never reloads (a reload there would tear down the cast session).
		"if(window.__UPCAST_HOST_VER&&window.__UPCAST_HOST_VER!==H){(window.__UPCAST_RELOAD||function(){location.reload();})();return;}" +
		"if(window.__upcastPatchMounted&&window.__upcastPatchMounted!==V){" +
		"var s=document.createElement('script');s.src=B+'/receiver-patch.js?v='+V+'&b=" + ks.receiverPatchBuild() + "';" +
		"(document.head||document.documentElement).appendChild(s);}}catch(e){}})();"
	_, _ = w.Write([]byte(body))
}

// NextNow serves GET /next-now: advance to the next episode immediately (the
// receiver-patch "Next episode" control + remote key). Transport command,
// classified control tier like /play-next.
func (ks *KeystoneServer) NextNow(w http.ResponseWriter, r *http.Request) {
	ks.transportCommand(w, r, "next now", func(s DesktopSession) error {
		s.PlayNextNow()
		return nil
	})
}

// ReceiverLog records a line the injected receiver patch beacons back from the
// TV: window/promise exceptions, <video> element events (error/stalled/waiting
// with readyState + error code), and patch-internal errors. The receiver device
// is otherwise an opaque black box; this makes it debuggable in server.log. GET
// carries a short msg in the query; a no-cors POST carries the full text/plain
// body (used for stacks). Best-effort, size-capped; the LAN tier is the only
// gate (the receiver is a LAN device, the payload is diagnostic text).
func (ks *KeystoneServer) ReceiverLog(w http.ResponseWriter, r *http.Request) {
	lvl := r.URL.Query().Get("lvl")
	if lvl == "" {
		lvl = "log"
	}
	msg := r.URL.Query().Get("msg")
	if r.Method == http.MethodPost {
		if b, _ := io.ReadAll(io.LimitReader(r.Body, 8192)); len(b) > 0 {
			msg = string(b)
		}
	}
	msg = strings.TrimSpace(msg)
	if msg == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if len(msg) > 4000 {
		msg = msg[:4000]
	}
	// One event per log line: collapse newlines so a stack stays greppable.
	msg = strings.ReplaceAll(strings.ReplaceAll(msg, "\r", " "), "\n", " | ")
	log.Infof(ns, "receiver-device [%s]: %s", lvl, msg)
	w.WriteHeader(http.StatusNoContent)
}
