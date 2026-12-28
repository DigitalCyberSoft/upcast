// Package opensubtitles is the real remote-subtitle provider for Upcast
// (issue #100), replacing the dead XML-RPC stub the tree carried
// (internal/subtitles/opensubtitles.go's OpenSubtitlesAPI).
//
// Two backends live behind one Search/Download surface:
//
//   - Legacy anonymous XML-RPC (api.opensubtitles.org/xml-rpc):
//     anonymous LogIn (empty user/pass + a UA
//     token) → SearchSubtitles (moviehash+size, tag, query) → download the
//     result. It needs NO API key and is the zero-config default. Verified
//     live in 2026: LogIn and SearchSubtitles still return real results
//     (moviehash matches included); the download step, however, now returns a
//     "Become OpenSubtitles VIP member" placeholder for anonymous callers
//     (real content requires a registered/VIP account or the REST key), so
//     Config carries an optional Username/Password for accounts that still get
//     real XML-RPC downloads.
//
//   - Modern REST (api.opensubtitles.com/api/v1) - used when Config.APIKey is
//     set. Community Api-Key header on every request (+ optional user login for
//     a Bearer JWT), the anti-abuse stack from the Jellyfin plugin the issue
//     validated against (5 req/s client throttle, Retry-After honoring with ≤5
//     retries, daily-quota gating), moviehash-first matching. The REST key is
//     the upgrade over the keyless default.
//
// Offline stance (issue #22/#37/#100): the provider makes NO outbound request
// unless Config.Enabled is true. The wiring computes Enabled from
// OPEN_SUBTITLES_ENABLED && !METADATA_OFFLINE, so the no-phone-home default
// (METADATA_OFFLINE true) keeps the provider silent until the user opts in;
// every failure falls back to local subtitle handling and never blocks
// playback.
package opensubtitles

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// providerName is the canonical name used to derive opaque result ids
// (SubtitleManager.cs:358-373: md5(lowercase(providerName))_<providerId>), so
// the surface stays provider-agnostic and ids never leak a raw file id.
const providerName = "opensubtitles"

// defaultTimeout bounds a single provider operation (search or download).
const defaultTimeout = 20 * time.Second

// Config configures the provider. The zero value is disabled (no outbound
// requests). UserAgent should carry the product token
// ("upcast v<version>") - OpenSubtitles requires a descriptive UA on both
// APIs and blocks generic/empty ones (verified: the REST edge returns
// 403 "kong-user-agent-block" without one).
type Config struct {
	Enabled bool
	// EnabledFunc, when non-nil, is consulted live on every Enabled() call
	// instead of the static Enabled bool (issue #113). The wiring points it at
	// the settings store so the PWA's "Fetch subtitles online" toggle takes
	// effect without a server restart - the backend/API-key selection stays
	// fixed at boot, but the outbound gate is re-read each request.
	EnabledFunc func() bool
	APIKey      string // REST Api-Key; empty selects the anonymous XML-RPC backend
	Username    string // optional account (REST login, or XML-RPC real downloads)
	Password    string
	// Languages is the preferred subtitle language set as ISO codes
	// (e.g. []{"en"}); empty defaults to English.
	Languages []string
	// UserAgent is the outbound product token; defaults to defaultUserAgent.
	UserAgent string
	// Endpoint overrides the API base (the XML-RPC URL for the anonymous
	// backend, or the REST base URL when APIKey is set). Empty uses the public
	// OpenSubtitles defaults; set it for a self-hosted mirror or to point tests
	// at a local server.
	Endpoint string
}

const defaultUserAgent = "upcast v1"

// SearchRequest is one lookup. MovieHash/MovieByteSize come from the file
// (opensubtitles.MovieHash); the caller computes them so the provider stays
// dependency-light. Query is the filename-derived fallback; Season/Episode
// refine an episode query; IMDBID (digits only) is used by the REST backend
// when known.
type SearchRequest struct {
	MovieHash     uint64
	MovieByteSize int64
	Query         string
	Languages     []string // overrides Config.Languages when non-empty
	IMDBID        string
	Season        int
	Episode       int
	// RequirePerfectMatch adds moviehash_match=only to the REST query
	// (RequirePerfectSubtitleMatch in the design) so only exact hash matches
	// come back - used when the auto-loader must not attach a wrong subtitle.
	RequirePerfectMatch bool
}

// Result is one subtitle candidate. ID is the opaque md5(provider)_<id> handle
// the UI passes back to Download; the raw provider identifiers are unexported
// so a client can never craft an arbitrary download target.
type Result struct {
	ID        string  `json:"id"`
	Filename  string  `json:"filename"`
	Format    string  `json:"format"`   // "srt", "ass", ...
	Language  string  `json:"language"` // ISO code (e.g. "en")
	VideoName string  `json:"videoName"`
	VideoType string  `json:"videoType"` // "movie" | "episode"
	Season    string  `json:"season,omitempty"`
	Episode   string  `json:"episode,omitempty"`
	MatchedBy string  `json:"matchedBy"` // "moviehash" | "tag" | "fulltext"
	Downloads int     `json:"downloads"`
	Rating    float64 `json:"rating"`
	Trusted   bool    `json:"trusted"`
	HashMatch bool    `json:"hashMatch"`

	// IMDBID is the title's own IMDb id and SeriesIMDBParent the parent
	// series' IMDb id for a TV episode, as OpenSubtitles returns them
	// (IDMovieImdb / SeriesIMDBParent - bare digits, no "tt" prefix). They feed
	// keyless metadata resolution (a moviehash lookup yields an IMDb id, which
	// keys the Cinemeta/metahub art) and are empty when the row omits them.
	IMDBID           string `json:"imdbId,omitempty"`
	SeriesIMDBParent string `json:"seriesImdbParent,omitempty"`

	// backend-specific download handles (unexported: never serialized).
	fileID  string // REST file_id / XML-RPC IDSubtitleFile
	zipLink string // XML-RPC ZipDownloadLink
}

// backend is the internal search/download surface each API implements.
type backend interface {
	search(ctx context.Context, req SearchRequest, langs []string) ([]Result, error)
	download(ctx context.Context, r Result) (data []byte, format string, err error)
}

// Provider is the public entry point. It is safe for concurrent use.
type Provider struct {
	cfg     Config
	backend backend

	mu      sync.Mutex
	results map[string]Result // opaque id -> result (cache for Download)
	order   []string          // insertion order for bounded eviction

	// blacklist holds opaque ids whose download came back broken/empty (the
	// design's in-memory blacklist of known-broken ids,
	// OpenSubtitleDownloader.cs:155-176): they are dropped from later searches
	// and refused by Download so we stop re-fetching a subtitle that will not
	// work (e.g. the anonymous XML-RPC "VIP member" download placeholder). It
	// is per-process, so a restart clears it.
	blacklist map[string]struct{}
	blOrder   []string // insertion order for bounded eviction
}

// maxCachedResults bounds the id->result cache the provider keeps so Download
// can resolve an opaque id from a prior Search without re-querying (the design
// keeps results in memory; this is that store, bounded).
const maxCachedResults = 512

// maxBlacklist bounds the in-memory known-broken id set so a pathological
// server cannot grow it without limit (broken downloads are rare, so this is
// generous).
const maxBlacklist = 1024

// New builds a provider from cfg. When cfg.APIKey is set the modern REST
// backend is used; otherwise the anonymous XML-RPC backend. A disabled config
// still returns a usable Provider whose Search/Download no-op (Enabled reports
// false) - the caller gates on Enabled and the provider double-checks.
func New(cfg Config) *Provider {
	if cfg.UserAgent == "" {
		cfg.UserAgent = defaultUserAgent
	}
	if len(cfg.Languages) == 0 {
		cfg.Languages = []string{"en"}
	}
	p := &Provider{cfg: cfg, results: map[string]Result{}, blacklist: map[string]struct{}{}}
	client := &http.Client{Timeout: defaultTimeout}
	if cfg.APIKey != "" {
		p.backend = newRESTBackend(cfg, client)
	} else {
		p.backend = newXMLRPCBackend(cfg, client)
	}
	return p
}

// Enabled reports whether the provider will make outbound requests. A live
// EnabledFunc (issue #113) overrides the static bool so a settings toggle is
// honored without a restart; without one it falls back to Config.Enabled.
func (p *Provider) Enabled() bool {
	if p == nil {
		return false
	}
	if p.cfg.EnabledFunc != nil {
		return p.cfg.EnabledFunc()
	}
	return p.cfg.Enabled
}

// Backend reports which API is active ("rest" or "xmlrpc") - for diagnostics.
func (p *Provider) Backend() string {
	if p == nil {
		return ""
	}
	if p.cfg.APIKey != "" {
		return "rest"
	}
	return "xmlrpc"
}

// Search runs a lookup and returns ranked candidates. It is a no-op (nil, nil)
// when the provider is disabled, honoring the offline stance. Results are
// cached by opaque id so a subsequent Download resolves without re-querying.
func (p *Provider) Search(ctx context.Context, req SearchRequest) ([]Result, error) {
	if !p.Enabled() {
		return nil, nil
	}
	langs := req.Languages
	if len(langs) == 0 {
		langs = p.cfg.Languages
	}
	if ctx == nil {
		ctx = context.Background()
	}
	results, err := p.backend.search(ctx, req, langs)
	if err != nil {
		return nil, err
	}
	for i := range results {
		results[i].ID = opaqueID(results[i].fileID, results[i].zipLink)
	}
	results = rank(results)
	results = p.filterResults(results)
	p.cache(results)
	return results, nil
}

// Download fetches the subtitle bytes for an opaque id previously returned by
// Search. It returns the raw subtitle payload and its format (e.g. "srt"); the
// caller converts to WebVTT through the subtitle pipeline. A disabled provider
// or an unknown id yields an error.
func (p *Provider) Download(ctx context.Context, id string) (data []byte, format string, err error) {
	if !p.Enabled() {
		return nil, "", fmt.Errorf("opensubtitles: provider disabled")
	}
	p.mu.Lock()
	_, bad := p.blacklist[id]
	r, ok := p.results[id]
	p.mu.Unlock()
	if bad {
		return nil, "", fmt.Errorf("opensubtitles: result %q is blacklisted (known broken)", id)
	}
	if !ok {
		return nil, "", fmt.Errorf("opensubtitles: unknown result id %q (search first)", id)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	data, format, err = p.backend.download(ctx, r)
	if err != nil {
		// A spent daily quota is a rate-limit state, not a broken id, so it
		// must not poison the blacklist (design: 406/remaining=0 -> rate-limit
		// error, distinct from broken/empty -> blacklist). Any other terminal
		// download failure (the backend already retried transient 429/502)
		// blacklists the id so we stop re-fetching it this session.
		if !errors.Is(err, ErrQuotaExceeded) {
			p.blacklistID(id)
		}
		return nil, "", err
	}
	if looksBroken(data) {
		// Empty payload, or the anonymous "Become VIP member" placeholder the
		// keyless XML-RPC download returns for non-VIP callers in place of the
		// subtitle. Serving it would attach an empty/garbage track, so treat it
		// as broken and blacklist the id.
		p.blacklistID(id)
		return nil, "", fmt.Errorf("opensubtitles: download for %q was empty or a placeholder (blacklisted)", id)
	}
	return data, format, nil
}

// cache stores results by opaque id, evicting oldest entries past the bound.
func (p *Provider) cache(results []Result) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range results {
		if _, exists := p.results[r.ID]; !exists {
			p.order = append(p.order, r.ID)
		}
		p.results[r.ID] = r
	}
	for len(p.order) > maxCachedResults {
		old := p.order[0]
		p.order = p.order[1:]
		delete(p.results, old)
	}
}

// filterResults drops candidates with no usable download handle (the design's
// "skip results with missing file id") and those on the known-broken blacklist,
// preserving the ranked order of the survivors. It filters in place.
func (p *Provider) filterResults(results []Result) []Result {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := results[:0]
	for _, r := range results {
		if r.fileID == "" && r.zipLink == "" {
			continue // no REST file_id and no XML-RPC zip link: undownloadable
		}
		if _, bad := p.blacklist[r.ID]; bad {
			continue
		}
		out = append(out, r)
	}
	return out
}

// blacklistID records an opaque id as known-broken, bounded like the result
// cache so it cannot grow without limit.
func (p *Provider) blacklistID(id string) {
	if id == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.blacklist[id]; ok {
		return
	}
	p.blacklist[id] = struct{}{}
	p.blOrder = append(p.blOrder, id)
	for len(p.blOrder) > maxBlacklist {
		old := p.blOrder[0]
		p.blOrder = p.blOrder[1:]
		delete(p.blacklist, old)
	}
}

// looksBroken reports whether downloaded bytes are empty/whitespace or the
// known OpenSubtitles anonymous "Become VIP member" placeholder (~100 bytes)
// the keyless XML-RPC download returns for non-VIP callers instead of the real
// subtitle. A genuine subtitle is neither empty nor that short-and-VIP-branded,
// so the check is tight enough not to drop legitimate small files.
func looksBroken(data []byte) bool {
	t := bytes.TrimSpace(data)
	if len(t) == 0 {
		return true
	}
	if len(t) < 512 && bytes.Contains(bytes.ToLower(t), []byte("vip")) {
		return true
	}
	return false
}

// opaqueID normalizes a provider identifier to md5(lowercase(provider))_<id>
// (SubtitleManager.cs:358-373), keeping the API surface provider-agnostic. The
// raw id is the REST file_id / XML-RPC IDSubtitleFile when present, else a hash
// of the zip link so every result gets a stable handle.
func opaqueID(fileID, zipLink string) string {
	sum := md5.Sum([]byte(strings.ToLower(providerName)))
	prefix := hex.EncodeToString(sum[:])
	raw := fileID
	if raw == "" {
		h := md5.Sum([]byte(zipLink))
		raw = hex.EncodeToString(h[:8])
	}
	return prefix + "_" + raw
}

// rank orders results the way the design specifies (OpenSubtitleDownloader.cs
// :155-176): moviehash match first, then download count, then rating, then
// trusted. Stable within a tier so the backend's own order is preserved.
func rank(results []Result) []Result {
	sort.SliceStable(results, func(i, j int) bool {
		a, b := results[i], results[j]
		if a.HashMatch != b.HashMatch {
			return a.HashMatch
		}
		if a.Downloads != b.Downloads {
			return a.Downloads > b.Downloads
		}
		if a.Rating != b.Rating {
			return a.Rating > b.Rating
		}
		return a.Trusted && !b.Trusted
	})
	return results
}

// atoiSafe parses an int, returning 0 on failure (the OpenSubtitles numeric
// fields arrive as strings).
func atoiSafe(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

// atofSafe parses a float, returning 0 on failure.
func atofSafe(s string) float64 {
	f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f
}
