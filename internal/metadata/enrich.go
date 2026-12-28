package metadata

import (
	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/store"
	"regexp"
)

// enrich.go - the library.Enricher adapter (issue #37 "wire into
// BuildMediaDoc behind a flag"). The library package cannot import
// metadata, so the MediaLibrary carries the hook and the manager installs
// this adapter behind a default-off config flag. Enrich keeps the scan
// path synchronous and network-free: cache hits return instantly, misses
// resolve the token-stripped parse offline, and a network provider pass is
// deferred to a bounded background goroutine whose result lands on the
// next scan (or a later refresh). A nil result is never produced - the
// enricher only upgrades.

// maxConcurrentResolves bounds background provider passes so a large scan
// never fans out unbounded network lookups.
const maxConcurrentResolves = 4

// nsArt is the log namespace for art-capture (issue #105).
const nsArt = "upcast:metadata"

// ArtFetcher downloads and caches poster/cover art off the scan path (issue
// #105). It is the subset of *artcache.Cache the enricher needs. nil (the
// default, and every offline/unconfigured deployment) disables art capture:
// the enricher then behaves exactly as before, resolving names only.
type ArtFetcher interface {
	// Fetch downloads url into the on-disk cache, best-effort. It must be a
	// no-op for an empty URL or an already-cached image and must not panic on
	// failure (a network error just leaves the cache empty).
	Fetch(url string) error
}

// EnrichmentResolver adapts a metadata.Resolver to the library.Enricher
// hook, applying resolved fields onto the scanned store.Doc.
type EnrichmentResolver struct {
	r *Resolver
	// gate bounds concurrent background provider passes.
	gate chan struct{}
	// art caches resolved poster/cover art off the scan path (issue #105);
	// nil disables art capture. artGate bounds concurrent downloads.
	art     ArtFetcher
	artGate chan struct{}
	// resolved is told the path of a file whose provider result has just been stored.
	resolved func(path string)
}

// OnResolved implements library.ResolveNotifier. Call before scans start.
func (e *EnrichmentResolver) OnResolved(fn func(path string)) { e.resolved = fn }

// NewEnrichmentResolver builds the library hook adapter around resolver.
func NewEnrichmentResolver(r *Resolver) *EnrichmentResolver {
	return &EnrichmentResolver{
		r:       r,
		gate:    make(chan struct{}, maxConcurrentResolves),
		artGate: make(chan struct{}, maxConcurrentResolves),
	}
}

// SetArtFetcher installs the poster/cover-art cache (issue #105). When set,
// resolutions that carry a provider poster URL trigger a bounded, best-effort
// background download so the /art endpoint can later serve a real poster.
// Passing nil disables art capture. Call before scans start.
func (e *EnrichmentResolver) SetArtFetcher(a ArtFetcher) { e.art = a }

// captureArt kicks bounded, best-effort background downloads of the resolved
// poster and the backdrop (issue #99) into the on-disk art cache. It never
// blocks the caller (safe on the scan goroutine) and silently drops a request
// when the download budget is saturated - a later scan, or the serve-time lazy
// fill, downloads it then. No-op when art capture is disabled or the resolution
// carries no art.
func (e *EnrichmentResolver) captureArt(art map[string]string) {
	if e.art == nil {
		return
	}
	poster := posterURL(art)
	e.fetchArt(poster)
	// The backdrop is a distinct wide image (issue #99: the player/detail
	// backdrop). Fetch it too when it is not simply the poster fallback, so the
	// Backdrop hook serves the real backdrop instead of a blurred poster.
	if bd := backdropURL(art); bd != "" && bd != poster {
		e.fetchArt(bd)
	}
}

// fetchArt kicks one bounded, best-effort background download into the art
// cache. It is a no-op for an empty URL and drops the request when the download
// budget is saturated (best-effort - a later scan or the serve-time lazy fill
// retries).
func (e *EnrichmentResolver) fetchArt(url string) {
	if url == "" {
		return
	}
	select {
	case e.artGate <- struct{}{}:
	default:
		return // budget saturated; best-effort - try again next scan
	}
	go func() {
		defer func() { <-e.artGate }()
		if err := e.art.Fetch(url); err != nil {
			log.Debugf(nsArt, "art fetch %s: %v", url, err)
		}
	}()
}

// Enrich implements library.Enricher: it applies the resolved metadata onto
// movie/show docs (other doc types pass through unchanged). Network
// providers are kept off the scan goroutine - the offline result is applied
// now and the provider pass runs in the background - while offline-capable
// providers (NullProvider and sync fakes) resolve fully in place.
func (e *EnrichmentResolver) Enrich(doc store.Doc, path string) store.Doc {
	t := doc.GetString("type")
	if t != "movie" && t != "show" {
		return doc
	}
	parsed := library.ParseMediaView(path)
	if e.r.Provider().Network() {
		res := e.r.ResolveCached(path, parsed)
		if res.NeedsProvider {
			go e.fillProvider(path, parsed)
		}
		// A warm cache hit already carries the provider's art URLs; capture
		// the poster (best-effort) so a doc resolved before the art cache
		// existed still gets a real poster on this scan.
		e.captureArt(res.ArtURLs)
		return applyEnrichment(doc, res.Resolved)
	}
	res := e.r.ResolveFull(path, parsed)
	e.captureArt(res.ArtURLs)
	return applyEnrichment(doc, res)
}

// fillProvider runs the network provider pass off the scan goroutine. The
// result is persisted in the resolved-metadata cache, and the library is told, so
// the entry it already built from the bare name is brought up to date.
// The freshly resolved poster is captured into the art cache here too, so a
// first-time resolution downloads its poster in the background.
func (e *EnrichmentResolver) fillProvider(path string, parsed library.ParsedMedia) {
	e.gate <- struct{}{}
	defer func() { <-e.gate }()
	res := e.r.ResolveProvider(path, parsed)
	e.captureArt(res.ArtURLs)
	if res.Source == SourceProvider && e.resolved != nil {
		e.resolved(path)
	}
}

// placeholderRe matches what a provider calls an episode whose title it does not have
// yet; the one in the file's name is better, and none is as good.
var placeholderRe = regexp.MustCompile(`(?i)^(tba|tbd)$`)

// applyEnrichment overlays the resolved fields onto the doc. It never
// removes parse-provided values - resolution only upgrades (a LOW parse
// result keeps the (cleaned) parse fields; provider results replace them).
// Sentinels ("_HOMEMOVIE_" / "_UNCATAGORIZED_") pass through untouched -
// their display identity is intentional, not a parse artifact.
func applyEnrichment(doc store.Doc, res Resolved) store.Doc {
	if t := doc.GetString("title"); t == "_HOMEMOVIE_" || t == "_UNCATAGORIZED_" {
		return doc
	}
	switch doc.GetString("type") {
	case "movie":
		if res.Series != "" {
			doc["title"] = res.Series
		}
		if res.Title != "" {
			doc["subtitle"] = res.Title
		}
		if res.Year != "" {
			doc["year"] = res.Year
		}
	case "show":
		if res.Series != "" {
			doc["series"] = res.Series
		}
		// The doc title is the episode title token: prefer the provider's
		// human title, else the token-stripped parse title.
		// A lookup is of one episode: a double one keeps both its numbers and its own title.
		had, _ := doc["episodes"].([]interface{})
		double := len(had) > 1
		if double && doc.GetString("title") != "" {
			// as it is
		} else if res.EpisodeTitle != "" && !placeholderRe.MatchString(res.EpisodeTitle) {
			doc["title"] = res.EpisodeTitle
			doc["episodeTitle"] = res.EpisodeTitle
		} else if res.Title != "" {
			doc["title"] = res.Title
		}
		if res.Season != "" {
			doc["season"] = res.Season
		}
		if len(res.Episodes) > 0 && !double {
			eps := make([]interface{}, 0, len(res.Episodes))
			for _, ep := range res.Episodes {
				eps = append(eps, ep)
			}
			doc["episodes"] = eps
		}
	}
	if res.Confidence != "" {
		doc["confidence"] = res.Confidence
	}
	if res.Source != "" {
		doc["source"] = res.Source
	}
	if res.Provider != "" {
		doc["provider"] = res.Provider
	}
	if len(res.IDs) > 0 {
		doc["ids"] = res.IDs
	}
	if len(res.ArtURLs) > 0 {
		doc["artURLs"] = res.ArtURLs
	}
	// Provider plot overview (issue #99): surfaced on the detail view. The
	// offline parse carries none, so an empty description never clobbers a
	// previously resolved one - resolution only upgrades.
	if res.Description != "" {
		doc["description"] = res.Description
	}
	return doc
}

var (
	_ library.Enricher        = (*EnrichmentResolver)(nil)
	_ library.ResolveNotifier = (*EnrichmentResolver)(nil)
)
