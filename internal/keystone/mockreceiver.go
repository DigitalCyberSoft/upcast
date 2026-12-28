package keystone

// mockreceiver.go serves a browser-runnable mock of the Videostream custom
// receiver so receiver work can be developed and debugged in desktop Chrome,
// with no cast device and no Google receiver registration. The mock reproduces
// the receiver's DOM CONTRACT (the ids/classes receiver-patch.js and
// session.waitingScreenCSS query), loads the real /receiver-patch.js through the
// real title-innerHTML bootstrap, and bridges the patch's action + telemetry
// beacons (/seek, /next-now, /receiver-log) to an on-page console. A remote is
// mapped to the keyboard, since the discovery that unlocked this is that the
// TV remote's keys reach the receiver page as ordinary keydown events.
//
// Read-tier (loopback + LAN), like /receiver-patch.js: it is a self-contained
// page whose simulated sender drives only its own <video>; it starts no cast
// and reads no session state. The 60s clip is a burnt-in-timecode testsrc,
// generated with ffmpeg (see the mock's development notes), embedded so the
// page is fully offline.

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

//go:embed mock-receiver.html
var mockReceiverHTML []byte

//go:embed mock-receiver-sample.mp4
var mockReceiverSample []byte

//go:embed receiver-intro.mp4
var receiverIntroMP4 []byte

//go:embed mock-receiver-thumbs.jpg
var mockReceiverThumbs []byte

//go:embed mock-receiver-logo.png
var mockReceiverLogo []byte

// MockReceiver serves GET /mock-receiver: the mock receiver page. Static,
// self-contained; no session state is read.
func (ks *KeystoneServer) MockReceiver(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	body := mockReceiverHTML
	if b, ok := devAsset("internal/keystone/mock-receiver.html"); ok { // dev: serve from disk, no rebuild
		body = b
	}
	// Stamp the receiver with the current asset versions: the page appends ?v= to its
	// includes (hls.min.js, receiver-patch.js) so a changed file is re-fetched and an
	// unchanged one stays cached, and records __UPCAST_HOST_VER so the idle probe can
	// tell when the HOST page itself changed and must be full-reloaded (a patch re-inject
	// cannot pick up a mock-receiver.html edit). The page is no-store, so this is computed
	// per request and always current.
	prelude := []byte(`<script>window.__UPCAST_VER={hls:` + strconv.Quote(assetVer("internal/server/app/hls.min.js")) +
		`,patch:` + strconv.Quote(receiverPatchVersion()) + `,build:` + strconv.Quote(ks.receiverPatchBuild()) + `};window.__UPCAST_HOST_VER=` + strconv.Quote(receiverHostVersion()) + `;</script>` +
		// The patch is loaded by the page's script further down; asking for it here lets the
		// browser fetch and compile it while the page is still being read. Same URL, or it loads twice.
		`<link rel="preload" as="script" href="/receiver-patch.js?keystoneId=receiver&amp;keystoneVersion=2&amp;v=` + receiverPatchVersion() + `&amp;b=` + ks.receiverPatchBuild() + `">`)
	body = bytes.Replace(body, []byte("<!--UPCAST-VER-->"), prelude, 1)
	_, _ = w.Write(body)
}

// MockReceiverSample serves GET /mock-receiver/sample.mp4: the embedded seekable
// test clip the mock plays by default. Range requests (the browser's scrubbing)
// are handled by http.ServeContent over the in-memory bytes.
func (ks *KeystoneServer) MockReceiverSample(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=3600")
	// Zero modtime: ServeContent skips Last-Modified but still serves Range
	// requests (the browser's scrub) from the in-memory bytes.
	http.ServeContent(w, r, "sample.mp4", time.Time{}, bytes.NewReader(mockReceiverSample))
}

// ReceiverIntro serves GET /receiver-intro.mp4: the branded startup/loading clip
// the receiver plays once at startup, before its title screen. Range-served so
// it begins immediately (the file is +faststart, moov-first).
func (ks *KeystoneServer) ReceiverIntro(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeContent(w, r, "receiver-intro.mp4", time.Time{}, bytes.NewReader(receiverIntroMP4))
}

// MockReceiverThumbs serves GET /mock-receiver/thumbs.jpg: a precomputed sprite
// sheet of the sample clip (6x5 tiles of 192x108, one every 2s) for the scrub
// preview. Precomputing the trick-play tiles is exactly what lets the receiver
// show a frame at the scrub target instantly, with no per-seek decode.
func (ks *KeystoneServer) MockReceiverThumbs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(mockReceiverThumbs)
}

// MockReceiverLibrary serves GET /mock-receiver/library: the library list,
// newest-added first and capped, for the receiver's "Recently added" row. The
// real /library needs a paired device (which the desktop mock is not), so this
// reuses the same list for SAME-NETWORK callers: loopback for the dev mock, and
// the cast receiver on the LAN so the on-TV browse shows the real library (the
// same output as the mock) instead of the demo fallback. A remote/public caller
// is still refused. Compact metadata only; artwork is fetched per item from /art.
func (ks *KeystoneServer) MockReceiverLibrary(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if allowCrossOriginRead(w, r) {
		return
	}
	if !clientOnSameNetwork(r) {
		writeJSON(w, map[string]interface{}{"success": false, "reason": "off-network"})
		return
	}
	docs, err := ks.library.GetLibraryList()
	if err != nil {
		writeJSON(w, map[string]interface{}{"success": false, "reason": "library-error"})
		return
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].DateAdded > docs[j].DateAdded })
	// Sizes let the TV recognise the same file on two servers (basename + size).
	// A download still landing is skipped: its growing size would change the ETag
	// on every poll and resend the whole library.
	for _, d := range docs {
		if d.Size == 0 && !d.InProgress {
			if st, serr := os.Stat(d.Path); serr == nil {
				d.Size = st.Size()
			}
		}
	}
	// Default: newest 120 (for the "Recently added" row). ?all=1 returns the
	// whole catalog for the browse-everything library view.
	if r.URL.Query().Get("all") == "" && len(docs) > 120 {
		docs = docs[:120]
	}
	// Durably-hidden paths ride along so the receiver can keep hidden items out of the
	// library grid AND its own local Continue-watching resume list. A remote/read-tier
	// device cannot read the manage-gated /library/hidden, so surface it here.
	// hiddenFiles carries each hidden file's name and size too: a TV merging several servers
	// hides that file's copy on another server as well (the hidden doc itself is not in docs).
	var hidden []string
	var hiddenFiles []map[string]interface{}
	if hs, herr := ks.library.ListHidden(); herr == nil {
		for _, h := range hs {
			if h.Path != "" {
				hidden = append(hidden, h.Path)
			}
			if h.Basename != "" && h.Size > 0 {
				hiddenFiles = append(hiddenFiles, map[string]interface{}{"basename": h.Basename, "size": h.Size})
			}
		}
	}
	// ETag over the grid-relevant content (docs + hidden) so an UNCHANGED library returns
	// 304 Not Modified with no body: the low-spec receiver then skips the whole payload
	// transfer, JSON parse and re-normalize on its 60s poll ("only request what's new").
	// Volatile folder-watch health is deliberately EXCLUDED from the fingerprint so a stats
	// tick does not bust the cache; it still rides the full body whenever docs/hidden change.
	fp, _ := json.Marshal(map[string]interface{}{"c": docs, "h": hidden, "hf": hiddenFiles})
	sum := sha256.Sum256(fp)
	etag := `"lib-` + hex.EncodeToString(sum[:])[:16] + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache") // revalidate every time; the ETag drives the 304
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	// Live folder-watch health, so Settings can warn if the monitor hit the cap or the OS
	// inotify limit (either means new downloads in unwatched folders are not seen live).
	// serverId/serverName identify this server to a TV merging several libraries: the
	// same server reached at two addresses is merged once, and the TV labels its source.
	// artRaw: this server's /art answers ?raw=1 (a sized image, not base64 JSON).
	body, err := json.Marshal(map[string]interface{}{"success": true, "changes": docs, "hidden": hidden, "hiddenFiles": hiddenFiles, "watcher": ks.library.WatcherStats(),
		"serverId": ks.keystoneID, "serverName": ks.serverName(), "artRaw": ks.ArtCap > 0})
	if err != nil {
		log.Errorf(ns, "library json: %v", err)
		http.Error(w, `{"success":false}`, http.StatusInternalServerError)
		return
	}
	writeBody(w, r, "application/json; charset=utf-8", body)
}

// serverName is the name a TV shows for this server: the COMPUTER_NAME setting,
// else the hostname.
func (ks *KeystoneServer) serverName() string {
	if name, err := ks.settings.Get(KeyComputerName); err == nil && name != "" {
		return name
	}
	host, _ := os.Hostname()
	return host
}

// Ratings and certificates barely change, so they are cached AGGRESSIVELY: a
// PERSISTENT on-disk cache (survives restarts) with long TTLs, plus negative
// caching of clean misses (an id the source has no value for) on a shorter TTL
// so it is not re-queried every load but is eventually rechecked. Transient
// failures (network/non-200) are NOT cached, so a hiccup retries next time.
type metaEntry struct {
	V  string `json:"v"`  // "" = a clean miss (negative cache)
	At int64  `json:"at"` // unix ms when fetched
}

var (
	metaMu       sync.Mutex
	metaScores   = map[string]metaEntry{}
	metaCerts    = map[string]metaEntry{}
	metaTitleIDs = map[string]metaEntry{} // titleKey -> resolved imdb id ("" = searched, no match)
	metaLoaded   bool
	metaSaveT    *time.Timer
)

const (
	scoreTTLms = int64(30 * 24 * 60 * 60 * 1000)  // scores drift slowly: 30 days
	certTTLms  = int64(180 * 24 * 60 * 60 * 1000) // certs ~never change: 180 days
	missTTLms  = int64(7 * 24 * 60 * 60 * 1000)   // recheck a clean miss weekly
)

func metaPath() string {
	d := os.Getenv("UPCAST_DATA_DIR")
	if d == "" {
		d = os.TempDir()
	}
	return filepath.Join(d, "mock-metacache.json")
}

// metaLoad reads the disk cache once (call under metaMu).
func metaLoad() {
	if metaLoaded {
		return
	}
	metaLoaded = true
	b, err := os.ReadFile(metaPath())
	if err != nil {
		return
	}
	var f struct {
		Scores   map[string]metaEntry `json:"scores"`
		Certs    map[string]metaEntry `json:"certs"`
		TitleIDs map[string]metaEntry `json:"titleIds"`
	}
	if json.Unmarshal(b, &f) == nil {
		if f.Scores != nil {
			metaScores = f.Scores
		}
		if f.Certs != nil {
			metaCerts = f.Certs
		}
		if f.TitleIDs != nil {
			metaTitleIDs = f.TitleIDs
		}
	}
}

// metaSaveSoon debounces a write of the disk cache (call under metaMu).
func metaSaveSoon() {
	if metaSaveT != nil {
		return
	}
	metaSaveT = time.AfterFunc(2*time.Second, func() {
		metaMu.Lock()
		defer metaMu.Unlock()
		metaSaveT = nil
		f := struct {
			Scores   map[string]metaEntry `json:"scores"`
			Certs    map[string]metaEntry `json:"certs"`
			TitleIDs map[string]metaEntry `json:"titleIds"`
		}{metaScores, metaCerts, metaTitleIDs}
		if b, err := json.Marshal(f); err == nil {
			tmp := metaPath() + ".tmp"
			if os.WriteFile(tmp, b, 0o644) == nil {
				_ = os.Rename(tmp, metaPath())
			}
		}
	})
}

// metaGet returns a fresh cached value (call under metaMu). A clean-miss entry
// ("") uses the shorter miss TTL.
func metaGet(m map[string]metaEntry, id string, ttlMs int64) (string, bool) {
	e, ok := m[id]
	if !ok {
		return "", false
	}
	lim := ttlMs
	if e.V == "" {
		lim = missTTLms
	}
	if time.Now().UnixMilli()-e.At > lim {
		return "", false
	}
	return e.V, true
}

func metaSet(m map[string]metaEntry, id, v string) {
	m[id] = metaEntry{V: v, At: time.Now().UnixMilli()}
}

// ---- Cinemeta politeness: pace + retry + cooldown --------------------------
// Cinemeta is a free community service, so a burst gets rate-limited - which is
// why scores went missing. Every request goes through a global min-interval
// pacer; transient failures retry with backoff; after a 429 the whole client
// backs off for a cooldown instead of hammering; and a per-id hard-fail cooldown
// stops a genuinely bad id being retried every load.
var (
	cineClient        = &http.Client{Timeout: 9 * time.Second}
	cineMu            sync.Mutex
	cineNextAt        time.Time
	cineCooldownUntil time.Time
	cineFailAt        = map[string]int64{}
)

const (
	cineUA             = "Upcast/1.0 (mock receiver metadata)"
	cineMinInterval    = 160 * time.Millisecond
	cineCooldownDur    = 60 * time.Second
	cineFailCooldownMs = int64(20 * 60 * 1000)
	titleIDTTLms       = int64(180 * 24 * 60 * 60 * 1000)
)

// cineReserve blocks until it is polite to fire the next Cinemeta request; false
// when we are inside a rate-limit cooldown or ctx is done.
func cineReserve(ctx context.Context) bool {
	cineMu.Lock()
	if time.Now().Before(cineCooldownUntil) {
		cineMu.Unlock()
		return false
	}
	now := time.Now()
	slot := cineNextAt
	if slot.Before(now) {
		slot = now
	}
	cineNextAt = slot.Add(cineMinInterval)
	cineMu.Unlock()
	wait := time.Until(slot)
	if wait <= 0 {
		return true
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
func cineNoteRateLimited() {
	cineMu.Lock()
	cineCooldownUntil = time.Now().Add(cineCooldownDur)
	cineMu.Unlock()
}
func cineNoteFail(id string) {
	if id == "" {
		return
	}
	cineMu.Lock()
	cineFailAt[id] = time.Now().UnixMilli()
	cineMu.Unlock()
}
func cineNoteOK(id string) {
	if id == "" {
		return
	}
	cineMu.Lock()
	delete(cineFailAt, id)
	cineMu.Unlock()
}
func cineFailedRecently(id string) bool {
	if id == "" {
		return false
	}
	cineMu.Lock()
	defer cineMu.Unlock()
	t, ok := cineFailAt[id]
	return ok && time.Now().UnixMilli()-t < cineFailCooldownMs
}

// cinemetaGet fetches a Cinemeta URL politely (paced, up to 3 attempts with
// backoff). Returns (body, ok, rateLimited); rateLimited means a 429/503 or an
// active cooldown so the caller should stop and let the cooldown pass.
func cinemetaGet(ctx context.Context, u string) ([]byte, bool, bool) {
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			tm := time.NewTimer(time.Duration(300<<uint(attempt-1)) * time.Millisecond)
			select {
			case <-tm.C:
			case <-ctx.Done():
				tm.Stop()
				return nil, false, false
			}
		}
		if !cineReserve(ctx) {
			return nil, false, true
		}
		rctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		req, err := http.NewRequestWithContext(rctx, http.MethodGet, u, nil)
		if err != nil {
			cancel()
			return nil, false, false
		}
		req.Header.Set("User-Agent", cineUA)
		resp, err := cineClient.Do(req)
		if err != nil {
			cancel()
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			resp.Body.Close()
			cancel()
			return nil, false, true
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			cancel()
			continue
		}
		b, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		cancel()
		if rerr != nil {
			continue
		}
		return b, true, false
	}
	return nil, false, false
}

// fetchCinemetaByID returns the imdbRating for a resolved id (/meta). ok=false is
// a transient failure (not cached); ok=true with "" is a clean miss.
func fetchCinemetaByID(ctx context.Context, typ, id string) (string, bool) {
	b, ok, rl := cinemetaGet(ctx, "https://v3-cinemeta.strem.io/meta/"+typ+"/"+id+".json")
	if rl {
		cineNoteRateLimited()
		return "", false
	}
	if !ok {
		cineNoteFail(id)
		return "", false
	}
	var body struct {
		Meta struct {
			ImdbRating string `json:"imdbRating"`
		} `json:"meta"`
	}
	if json.Unmarshal(b, &body) != nil {
		return "", false
	}
	cineNoteOK(id)
	return strings.TrimSpace(body.Meta.ImdbRating), true
}

// searchCinemeta resolves an id-less title to (imdbId, rating) via Cinemeta's
// keyless catalog search, matching on normalized title (+ year when given).
// found=false with ok=true is a confident no-match (negative-cacheable).
func searchCinemeta(ctx context.Context, typ, title, year string) (id, rating string, ok, found bool) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", "", true, false
	}
	b, gok, rl := cinemetaGet(ctx, "https://v3-cinemeta.strem.io/catalog/"+typ+"/top/search="+url.QueryEscape(title)+".json")
	if rl {
		cineNoteRateLimited()
		return "", "", false, false
	}
	if !gok {
		return "", "", false, false
	}
	var body struct {
		Metas []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			ReleaseInfo string `json:"releaseInfo"`
			ImdbRating  string `json:"imdbRating"`
		} `json:"metas"`
	}
	if json.Unmarshal(b, &body) != nil {
		return "", "", false, false
	}
	want := normalizeTitle(title)
	bestScore, bestID, bestRating := 0, "", ""
	for i := range body.Metas {
		m := body.Metas[i]
		if !strings.HasPrefix(m.ID, "tt") {
			continue
		}
		nm := normalizeTitle(m.Name)
		sc := 0
		if nm == want {
			sc += 2
		} else if nm != "" && (strings.Contains(nm, want) || strings.Contains(want, nm)) {
			sc++
		}
		if sc == 0 {
			continue
		}
		if year != "" && strings.Contains(m.ReleaseInfo, year) {
			sc++
		}
		if sc > bestScore {
			bestScore, bestID, bestRating = sc, m.ID, strings.TrimSpace(m.ImdbRating)
		}
	}
	if bestScore < 2 { // require exact name, or a partial name plus a year match
		return "", "", true, false
	}
	return bestID, bestRating, true, true
}

func scoreTitleKey(typ, title, year string) string {
	return typ + "|" + normalizeTitle(title) + "|" + strings.TrimSpace(year)
}

// resolveScore returns one item's rating: by id (/meta) when we have it, else by
// a title search. It caches by imdb id and remembers the title->id resolution so
// we never re-search. "" = no rating (negative-cached).
func (ks *KeystoneServer) resolveScore(ctx context.Context, typ, imdb, title, year string) string {
	id := imdb
	if id == "" {
		tk := scoreTitleKey(typ, title, year)
		metaMu.Lock()
		cid, hit := metaGet(metaTitleIDs, tk, titleIDTTLms)
		metaMu.Unlock()
		if hit {
			if cid == "" {
				return "" // searched before, no match
			}
			id = cid
		} else {
			// Search resolves the id; the catalog result omits imdbRating, so the
			// rating is fetched from /meta below with the resolved id.
			fid, _, ok, found := searchCinemeta(ctx, typ, title, year)
			if !ok {
				return "" // transient: do not cache, retry next time
			}
			metaMu.Lock()
			metaSet(metaTitleIDs, tk, fid) // "" negative-caches a confident no-match
			metaSaveSoon()
			metaMu.Unlock()
			if !found || fid == "" {
				return ""
			}
			id = fid
		}
	}
	metaMu.Lock()
	v, hit := metaGet(metaScores, id, scoreTTLms)
	metaMu.Unlock()
	if hit {
		return v
	}
	rating, ok := fetchCinemetaByID(ctx, typ, id)
	if !ok {
		return ""
	}
	metaMu.Lock()
	metaSet(metaScores, id, rating)
	metaSaveSoon()
	metaMu.Unlock()
	return rating
}

// scoreReq is one item to score (POST body); key is the client's opaque handle.
type scoreReq struct {
	Key   string `json:"key"`
	Type  string `json:"type"`
	Imdb  string `json:"imdb"`
	Title string `json:"title"`
	Year  string `json:"year"`
}

// MockReceiverScores serves the mock's IMDb-style scores from Stremio's Cinemeta
// (keyless). POST {items:[{key,type,imdb,title,year}]} resolves each item by id
// (/meta) or, for the ~75% of titles with no resolved imdb id, by a Cinemeta
// title search - so a rating shows even before the provider resolves an id.
// Legacy GET ?type=&ids=tt (imdb-only) is still accepted. Same-network only
// (loopback for the mock + the LAN cast receiver, so the on-TV browse gets the
// same ratings as the mock; a remote caller is refused); results cached
// persistently with a polite pacer + retry-with-cooldown.
func (ks *KeystoneServer) MockReceiverScores(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if allowCrossOriginRead(w, r) {
		return
	}
	if !clientOnSameNetwork(r) {
		writeJSON(w, map[string]interface{}{"success": false, "reason": "off-network"})
		return
	}
	metaMu.Lock()
	metaLoad()
	metaMu.Unlock()

	var items []scoreReq
	if r.Method == http.MethodPost {
		var body struct {
			Items []scoreReq `json:"items"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<18)).Decode(&body) == nil {
			items = body.Items
		}
	} else {
		typ := r.URL.Query().Get("type")
		if typ != "series" {
			typ = "movie"
		}
		for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
			id = strings.TrimSpace(id)
			if strings.HasPrefix(id, "tt") && len(id) >= 3 {
				items = append(items, scoreReq{Key: id, Type: typ, Imdb: id})
			}
		}
	}
	if len(items) > 120 {
		items = items[:120]
	}

	out := map[string]string{}
	var mu sync.Mutex
	var need []scoreReq
	for _, it := range items {
		if it.Key == "" {
			continue
		}
		if it.Type == "series" || it.Type == "show" {
			it.Type = "series"
		} else {
			it.Type = "movie"
		}
		if it.Imdb != "" {
			metaMu.Lock()
			v, hit := metaGet(metaScores, it.Imdb, scoreTTLms)
			metaMu.Unlock()
			if hit {
				if v != "" {
					out[it.Key] = v
				}
				continue
			}
			if cineFailedRecently(it.Imdb) {
				continue
			}
		} else {
			metaMu.Lock()
			cid, hit := metaGet(metaTitleIDs, scoreTitleKey(it.Type, it.Title, it.Year), titleIDTTLms)
			var v string
			var vhit bool
			if hit && cid != "" {
				v, vhit = metaGet(metaScores, cid, scoreTTLms)
			}
			metaMu.Unlock()
			if hit && cid == "" {
				continue // known no-match
			}
			if vhit {
				if v != "" {
					out[it.Key] = v
				}
				continue
			}
		}
		need = append(need, it)
	}

	if len(need) > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		var wg sync.WaitGroup
		sem := make(chan struct{}, 2) // low concurrency; the global pacer is the real throttle
		for _, it := range need {
			wg.Add(1)
			sem <- struct{}{}
			go func(it scoreReq) {
				defer wg.Done()
				defer func() { <-sem }()
				if rating := ks.resolveScore(ctx, it.Type, it.Imdb, it.Title, it.Year); rating != "" {
					mu.Lock()
					out[it.Key] = rating
					mu.Unlock()
				}
			}(it)
		}
		wg.Wait()
		cancel()
	}
	writeJSON(w, map[string]interface{}{"success": true, "scores": out})
}

// MockReceiverCerts serves GET /mock-receiver/certs?ids=tt..,tt..: US content
// certificates for both film (G/PG/PG-13/R/NC-17) and TV (TV-Y..TV-MA). MOVIES
// come from Wikidata's MPA-film-rating (P1657, keyed by IMDb id P345) in one
// batched keyless SPARQL query; TV - which Wikidata does not carry and TMDB
// gates behind an API key - comes from JustWatch's keyless GraphQL search, which
// also fills any movie the Wikidata pass missed. The title each JustWatch search
// needs is resolved from the library by IMDb id. Same-network only (loopback for
// the mock + the LAN cast receiver so the on-TV browse matches; a remote caller
// is refused), cached per id.
func (ks *KeystoneServer) MockReceiverCerts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if allowCrossOriginRead(w, r) {
		return
	}
	if !clientOnSameNetwork(r) {
		writeJSON(w, map[string]interface{}{"success": false, "reason": "off-network"})
		return
	}
	metaMu.Lock()
	metaLoad()
	metaMu.Unlock()
	out := map[string]string{}
	var need []string
	seen := map[string]bool{}
	for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
		id = strings.TrimSpace(id)
		if !strings.HasPrefix(id, "tt") || len(id) < 3 || seen[id] {
			continue
		}
		seen[id] = true
		metaMu.Lock()
		v, hit := metaGet(metaCerts, id, certTTLms)
		metaMu.Unlock()
		if hit {
			if v != "" {
				out[id] = v
			}
			continue
		}
		need = append(need, id)
		if len(need) >= 80 {
			break
		}
	}
	if len(need) == 0 {
		writeJSON(w, map[string]interface{}{"success": true, "certs": out})
		return
	}

	targets := ks.certTargets()
	var movieNeed, tvNeed []string
	for _, id := range need {
		if targets[id].tv {
			tvNeed = append(tvNeed, id)
		} else {
			movieNeed = append(movieNeed, id)
		}
	}

	// resolved holds only ids with a DEFINITIVE answer ("" = negative-cache a
	// clean miss). Transient failures are omitted so they retry next load.
	resolved := map[string]string{}

	// Movies: one batched Wikidata query, then JustWatch fills the misses.
	if len(movieNeed) > 0 {
		wiki, wikiOK := fetchWikidataCerts(movieNeed)
		for _, id := range movieNeed {
			if wikiOK && wiki[id] != "" {
				resolved[id] = wiki[id]
				continue
			}
			if t := targets[id]; t.name != "" {
				if c, ok := fetchJustWatchCert(t.name, t.year, "movie", id); ok {
					resolved[id] = c
					continue
				}
			}
			if wikiOK {
				resolved[id] = "" // Wikidata answered cleanly: no film rating
			}
		}
	}
	// TV: JustWatch only (keyless; Wikidata has no TV ratings).
	for _, id := range tvNeed {
		t := targets[id]
		if t.name == "" {
			continue // no title to search on yet; let it retry once the library resolves one
		}
		if c, ok := fetchJustWatchCert(t.name, t.year, "tv", id); ok {
			resolved[id] = c
		}
	}

	metaMu.Lock()
	for id, cert := range resolved {
		metaSet(metaCerts, id, cert)
		if cert != "" {
			out[id] = cert
		}
	}
	if len(resolved) > 0 {
		metaSaveSoon()
	}
	metaMu.Unlock()
	writeJSON(w, map[string]interface{}{"success": true, "certs": out})
}

// fetchWikidataCerts batches one SPARQL query for the given IMDb ids and returns
// id -> normalized MPAA cert. Wikidata requires a descriptive User-Agent.
func fetchWikidataCerts(ids []string) (map[string]string, bool) {
	out := map[string]string{}
	var vals strings.Builder
	for _, id := range ids {
		vals.WriteString(`"`)
		vals.WriteString(id)
		vals.WriteString(`" `)
	}
	q := `SELECT ?imdb ?ratingLabel WHERE { VALUES ?imdb { ` + vals.String() +
		`} ?film wdt:P345 ?imdb. ?film wdt:P1657 ?rating. ` +
		`SERVICE wikibase:label { bd:serviceParam wikibase:language "en". } }`
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://query.wikidata.org/sparql?format=json&query="+url.QueryEscape(q), nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("User-Agent", "Upcast/0.1 (cast receiver dev tool)")
	req.Header.Set("Accept", "application/sparql-results+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var body struct {
		Results struct {
			Bindings []struct {
				Imdb struct {
					Value string `json:"value"`
				} `json:"imdb"`
				RatingLabel struct {
					Value string `json:"value"`
				} `json:"ratingLabel"`
			} `json:"bindings"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return nil, false
	}
	for _, bd := range body.Results.Bindings {
		if id := bd.Imdb.Value; id != "" {
			if c := normalizeCert(bd.RatingLabel.Value); c != "" {
				out[id] = c
			}
		}
	}
	return out, true
}

// normalizeCert maps a rating label (a Wikidata "PG-13 (USA)" or a JustWatch
// ageCertification like "TV-MA") to a clean US cert - MPAA for film, TV
// Parental Guidelines for series - or "" when it is not a recognizable rating.
func normalizeCert(s string) string {
	if i := strings.IndexByte(s, '('); i >= 0 {
		s = s[:i]
	}
	u := strings.ToUpper(strings.TrimSpace(s))
	u = strings.TrimPrefix(u, "RATED ")
	for _, c := range []string{
		"NC-17", "PG-13", "PG", "G", "R", "NR",
		"TV-MA", "TV-14", "TV-PG", "TV-Y7-FV", "TV-Y7", "TV-Y", "TV-G",
	} {
		if u == c {
			return c
		}
	}
	return ""
}

// certTarget is the title/year/kind a title-based cert lookup (JustWatch) needs,
// keyed by a resolved IMDb id.
type certTarget struct {
	name string
	year int
	tv   bool
}

// certTargets builds tt -> {title, year, is-tv} from the library so a lookup
// that searches by title (JustWatch) has one for each resolved IMDb id. First
// doc per tt wins; a show uses its series name.
func (ks *KeystoneServer) certTargets() map[string]certTarget {
	m := map[string]certTarget{}
	docs, err := ks.library.GetLibraryList()
	if err != nil {
		return m
	}
	for _, d := range docs {
		tt := d.IMDbID
		if !strings.HasPrefix(tt, "tt") {
			continue
		}
		if _, ok := m[tt]; ok {
			continue
		}
		tv := d.Type == "show"
		name := d.Title
		if tv && d.Series != "" {
			name = d.Series
		}
		if name == "" {
			name = d.Series
		}
		year := 0
		if n, err := strconv.Atoi(strings.TrimSpace(d.Year)); err == nil {
			year = n
		}
		m[tt] = certTarget{name: name, year: year, tv: tv}
	}
	return m
}

// normalizeTitle lowercases a title down to alphanumeric words for fuzzy
// matching.
func normalizeTitle(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	space := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			space = false
		} else if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

// fetchJustWatchCert looks up a US content certificate from JustWatch's keyless
// GraphQL search - the only keyless source that covers TV (Wikidata carries
// film ratings only; TMDB needs an API key). It searches by title, then takes
// the candidate whose externalIds.imdbId matches our resolved tt; failing an id
// match, a title + type (ts* = show, tm* = movie) + release-year score decides.
// Returns (cert, true) on a clean answer ("" = confidently none) and
// ("", false) on a transient failure so the caller does not cache it.
func fetchJustWatchCert(name string, year int, kind, tt string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}
	const query = `query SearchTitles($q: String!) { searchTitles(country: US, source: "web", filter: {searchQuery: $q}, first: 6) { edges { node { id content(country: US, language: "en") { title originalReleaseYear ageCertification externalIds { imdbId } } } } } }`
	body, _ := json.Marshal(map[string]interface{}{"query": query, "variables": map[string]interface{}{"q": name}})
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://apis.justwatch.com/graphql", bytes.NewReader(body))
	if err != nil {
		return "", false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Upcast/0.1 (cast receiver dev tool)")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return "", false
	}
	var jr struct {
		Data struct {
			SearchTitles struct {
				Edges []struct {
					Node struct {
						ID      string `json:"id"`
						Content struct {
							Title               string `json:"title"`
							OriginalReleaseYear int    `json:"originalReleaseYear"`
							AgeCertification    string `json:"ageCertification"`
							ExternalIds         struct {
								ImdbID string `json:"imdbId"`
							} `json:"externalIds"`
						} `json:"content"`
					} `json:"node"`
				} `json:"edges"`
			} `json:"searchTitles"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&jr); err != nil {
		return "", false
	}
	want := normalizeTitle(name)
	movie := kind == "movie"
	bestCert, bestScore := "", -1
	for _, e := range jr.Data.SearchTitles.Edges {
		c := e.Node.Content
		if c.Title == "" {
			continue
		}
		if movie && !strings.HasPrefix(e.Node.ID, "tm") { // type gate
			continue
		}
		if !movie && !strings.HasPrefix(e.Node.ID, "ts") {
			continue
		}
		if tt != "" && c.ExternalIds.ImdbID == tt {
			return normalizeCert(c.AgeCertification), true // id-confirmed match wins outright
		}
		cand := normalizeTitle(c.Title)
		score := -1
		switch {
		case cand == want:
			score = 100
		case "the "+cand == want || cand == "the "+want:
			score = 95
		case strings.HasPrefix(cand, want) || strings.HasPrefix(want, cand):
			score = 75
		default:
			continue
		}
		if year > 0 && c.OriginalReleaseYear > 0 {
			dy := c.OriginalReleaseYear - year
			if dy < 0 {
				dy = -dy
			}
			switch {
			case dy == 0:
				score += 10
			case dy == 1:
				score += 5
			default:
				score -= 15
			}
		}
		if score > bestScore {
			bestScore, bestCert = score, c.AgeCertification
		}
	}
	if bestScore < 90 {
		return "", true // no confident match: confidently none
	}
	return normalizeCert(bestCert), true
}

// MockReceiverLogo serves GET /mock-receiver/logo.png: the Upcast brand mark the
// receiver's title + idle screens show (embedded so the page is self-contained
// and LAN-reachable, unlike the loopback-only /public asset tree).
func (ks *KeystoneServer) MockReceiverLogo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(mockReceiverLogo)
}
