package metadata

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// resolver.go - the resolution pipeline (issue #37 design rule 2, layered
// and confidence-ranked): cache-first (path + mtime + size key), then
// token-strip what the file name reader found, then query the provider, ranking
// every candidate so a LOW-confidence result can never overwrite a good
// clean parse (and a pinned user correction is never overwritten at all).

// Resolved is the domain result of one resolution.
type Resolved struct {
	// Series is the clean display series/collection name.
	Series string
	// Title is the clean episode/movie title token (parsed, token-stripped).
	Title string
	// EpisodeTitle is the provider-resolved human episode title ("" when
	// unknown - clients fall back to "Episode NN").
	EpisodeTitle string
	Year         string
	Season       string
	Episodes     []string
	// IDs holds provider identifiers (e.g. "tmdb": "603").
	IDs map[string]string
	// ArtURLs holds provider art URLs keyed by role ("poster", "backdrop").
	ArtURLs map[string]string
	// Description is the provider plot overview/synopsis ("" when unknown or
	// from the offline parse - the clean parse carries no synopsis).
	Description string
	// Confidence ranks the result (ConfidenceHigh/Medium/Low).
	Confidence string
	// Source names where the result came from ("provider" | "parse").
	Source string
	// Provider names the provider that produced a non-parse result.
	Provider string
	// Pinned marks a user correction that automatic resolution preserves.
	Pinned bool
}

// Resolution pairs a Resolved with a hint whether a network provider pass is
// still worthwhile (the scan path resolves offline and defers network hits).
type Resolution struct {
	Resolved
	// NeedsProvider is true when the returned result is the offline
	// baseline (LOW) and a provider pass could still improve it.
	NeedsProvider bool
}

// HashIdentity is the IMDb identity OpenSubtitles returns for a file's
// moviehash: the parent series' id for a TV episode (SeriesIMDB) and the
// title's own id for a movie (MovieIMDB), plus optional descriptive fields. Ids
// are "tt"-prefixed.
type HashIdentity struct {
	SeriesIMDB string
	MovieIMDB  string
	Name       string
	Year       string
	Season     string
	Episode    string
}

// HashIdentifier resolves a media file to its IMDb identity by the file's
// OpenSubtitles moviehash - the exact-identity input to the keyless art
// pipeline, ahead of the provider's name search (refs #99). It is best-effort:
// ok is false on any miss or error and the resolver falls back to the name
// search. Implementations perform network I/O and are invoked only on the
// background provider pass.
type HashIdentifier interface {
	IdentifyByHash(path string) (HashIdentity, bool)
}

// Resolver orchestrates the pipeline over one resolved-metadata collection.
// It is safe for concurrent use.
type Resolver struct {
	coll     *store.Collection
	provider Provider
	// hasher resolves a file's IMDb id from its OpenSubtitles moviehash (the
	// exact-identity input); nil disables hash matching (name search only).
	hasher HashIdentifier
	// seriesIMDB memoizes a resolved series IMDb per normalized series name so
	// sibling episodes reuse one identity per scan (skipping the hash + name
	// lookups). Positive entries only.
	seriesIMDB sync.Map
}

// NewResolver builds a resolver over the resolved-metadata collection.
// provider may be nil (equivalent to NullProvider - offline only).
func NewResolver(coll *store.Collection, provider Provider) *Resolver {
	if provider == nil {
		provider = NullProvider{}
	}
	return &Resolver{coll: coll, provider: provider}
}

// SetHashIdentifier installs the OpenSubtitles-moviehash IMDb identifier used
// as the exact-identity input ahead of the provider's name search (refs #99).
// nil (the default) disables hash matching. Call before scans start.
func (r *Resolver) SetHashIdentifier(h HashIdentifier) { r.hasher = h }

// Provider returns the configured provider (tests assert on gating).
func (r *Resolver) Provider() Provider { return r.provider }

// ResolveCached is the synchronous, network-free path used while scanning:
// a valid cache record (mtime + size match) returns immediately; a miss or
// stale record resolves the token-stripped parse offline, applies the
// never-downgrade rule against the stale record, and persists. NeedsProvider
// reports when a background provider pass (ResolveFull) is still worthwhile.
func (r *Resolver) ResolveCached(path string, parsed library.ParsedMedia) Resolution {
	file := stampOf(path)
	cached, ok, _ := store.ResolvedMeta(r.coll, path)
	if ok && file.unchanged(cached) && !readDifferently(cached, parsed) {
		if r.provider.Network() && doubtful(cached, parsed) {
			return Resolution{Resolved: offlineResolved(parsed), NeedsProvider: true}
		}
		// Valid cache hit: a provider result (and any pinned correction) is
		// returned network-free and never re-hit (issue #37 rule). A parse
		// baseline (the provider found nothing, or has not run yet) is retried
		// in the background only once its negative-cache TTL has elapsed, so a
		// rescan never re-queries the network for an already-resolved title but
		// a title the provider had not yet indexed is eventually retried.
		needs := r.provider.Network() && !cached.Pinned &&
			cached.Source != SourceProvider && negativeCacheExpired(cached.ResolvedAtMS)
		return Resolution{Resolved: fromCache(cached), NeedsProvider: needs}
	}

	base := offlineResolved(parsed)
	var existing *store.ResolvedMetaCache
	if ok && !readDifferently(cached, parsed) && !(r.provider.Network() && doubtful(cached, parsed)) {
		existing = &cached
	}
	res := ranked(base, existing)
	r.persist(path, res, file)
	return Resolution{
		Resolved:      res,
		NeedsProvider: r.provider.Network() && !res.Pinned && res.Confidence == ConfidenceLow,
	}
}

// matchRules is the version of the rules in match; a cached answer they might now
// reject is checked again once (doubtful). 1: an identity is checked against the name.
const matchRules = 1

// readDifferently reports a cached record that is only the name as it used to be read
// (no provider answer, no pinned correction), when the scraper reads it differently now.
func readDifferently(cached store.ResolvedMetaCache, parsed library.ParsedMedia) bool {
	return !cached.Pinned && cached.Source != SourceProvider && cached.Series != offlineResolved(parsed).Series
}

// doubtful reports a cached provider answer from before matchRules that goes by
// another name than the file does.
func doubtful(cached store.ResolvedMetaCache, parsed library.ParsedMedia) bool {
	if cached.Pinned || cached.Source != SourceProvider || cached.Rules >= matchRules {
		return false
	}
	_, named := rankTitle(offlineResolved(parsed).Series, cached.Series)
	return !named
}

// ResolveFull runs the entire pipeline synchronously - cache check, then
// provider lookup when the parse alone is not good enough, applying the
// never-downgrade rule and persisting. The caller is responsible for not
// blocking the scan on it (network providers should be hit from a
// background goroutine via the NeedsProvider hint).
func (r *Resolver) ResolveFull(path string, parsed library.ParsedMedia) Resolved {
	file := stampOf(path)
	cached, ok, _ := store.ResolvedMeta(r.coll, path)
	if ok && file.unchanged(cached) {
		return fromCache(cached)
	}
	base := offlineResolved(parsed)
	var existing *store.ResolvedMetaCache
	if ok {
		existing = &cached
	}
	cand := base
	if m := r.match(path, parsed, ""); m != nil {
		cand = *m
	}
	res := ranked(cand, existing)
	r.persist(path, res, file)
	return res
}

// ResolveProvider runs the network provider pass for path off the scan
// goroutine - the background counterpart to ResolveCached's NeedsProvider hint.
// ResolveCached persists the offline baseline synchronously; this then queries
// the provider (which may hit the network) and persists any upgrade. It
// short-circuits only on a record a provider already resolved (or a pinned
// correction), so it never re-queries an enriched file; a parse baseline (the
// synchronous ResolveCached persist, or a negative-cache retry) still runs the
// provider. Without this, the baseline ResolveCached just persisted would make
// the ordinary ResolveFull short-circuit before the provider ever ran.
func (r *Resolver) ResolveProvider(path string, parsed library.ParsedMedia) Resolved {
	file := stampOf(path)
	cached, ok, _ := store.ResolvedMeta(r.coll, path)
	recheck := ok && doubtful(cached, parsed)
	if ok && file.unchanged(cached) && !recheck &&
		(cached.Pinned || cached.Source == SourceProvider) {
		return fromCache(cached)
	}
	base := offlineResolved(parsed)
	var existing *store.ResolvedMetaCache
	known := ""
	if recheck {
		known = normalizeIMDb(cached.IDs[r.provider.Name()]) // checked like any identity; kept only if match keeps it
	} else if ok {
		existing = &cached
	}
	cand := base
	if m := r.match(path, parsed, known); m != nil {
		cand = *m
	}
	res := ranked(cand, existing)
	r.persist(path, res, file)
	return res
}

// match runs the provider query for the parsed media and returns a
// confidence-ranked candidate, or nil when the provider has no trustworthy
// answer (ErrNoMatch, network failure, or a name so different that the
// match cannot be trusted - the parse stays the baseline).
func (r *Resolver) match(path string, parsed library.ParsedMedia, known string) *Resolved {
	cleaned := Clean(parsed)
	switch parsed.MediaType {
	case library.MediaTypeMovie:
		q := MovieQuery{Title: cleaned.Series, Year: parsed.Year}
		if known != "" {
			q.IMDb = known
		} else if id := r.imdbForFile(path, false); id != "" {
			q.IMDb = id
		}
		m, err := r.provider.MatchMovie(q)
		if err != nil {
			return nil
		}
		// An identity can be plain wrong (see the shows below). One that goes by another
		// name than the file gives way to the movie of that name, and is believed only
		// if the year is the file's.
		if _, named := rankTitle(cleaned.Series, m.Title); q.IMDb != "" && !named {
			byName, err := r.provider.MatchMovie(MovieQuery{Title: q.Title, Year: q.Year})
			if c, _ := rankTitle(cleaned.Series, byName.Title); err == nil && byName.ID != "" && c == ConfidenceHigh {
				m = byName
			} else if parsed.Year == "" || m.Year != parsed.Year {
				return nil
			}
		}
		conf, ok := gradeMatch(q.IMDb, m.ID, cleaned.Series, m.Title)
		if !ok {
			return nil
		}
		return &Resolved{
			Series:      m.Title,
			Title:       cleaned.Title,
			Year:        firstNonEmpty(m.Year, parsed.Year),
			Confidence:  conf,
			Source:      SourceProvider,
			Provider:    r.provider.Name(),
			IDs:         singleID(r.provider.Name(), m.ID),
			ArtURLs:     m.Art,
			Description: m.Description,
		}
	case library.MediaTypeTVSeries:
		season := parsed.Season
		if season == "" {
			season = "1" // series without an explicit season are S1
		}
		if len(parsed.Episodes) == 0 {
			return nil // no SxxEyy - nothing to look up
		}
		q := EpisodeQuery{Series: cleaned.Series, Season: season, Episode: parsed.Episodes[0]}
		seriesKey := NormalizeKey(cleaned.Series)
		// Reuse a series IMDb already resolved for a sibling episode this scan;
		// otherwise resolve it exactly from this file's moviehash.
		if id, ok := r.seriesIMDB.Load(seriesKey); ok {
			q.IMDb, _ = id.(string)
		} else if id := r.siblingIMDB(path, cleaned.Series); id != "" {
			q.IMDb = id
		} else if known != "" {
			q.IMDb = known
		} else if id := r.imdbForFile(path, true); id != "" {
			q.IMDb = id
		}
		m, err := r.provider.MatchEpisode(q)
		if err != nil {
			return nil
		}
		// An identity can be plain wrong: OpenSubtitles knows an episode of Rivals as one
		// of "Secret World of Sound". When its show is not called what the file is, and
		// there is a show that is, that one wins.
		if _, named := rankTitle(cleaned.Series, m.Series); q.IMDb != "" && !named {
			byName, err := r.provider.MatchEpisode(EpisodeQuery{Series: q.Series, Season: q.Season, Episode: q.Episode})
			if c, _ := rankTitle(cleaned.Series, byName.Series); err == nil && byName.ID != "" && c == ConfidenceHigh {
				m = byName
			}
		}
		conf, ok := gradeMatch(q.IMDb, m.ID, cleaned.Series, m.Series)
		if !ok {
			return nil
		}
		// Memoize the resolved series IMDb (real "tt" ids only) so sibling
		// episodes skip the hash + name lookups.
		if strings.HasPrefix(m.ID, "tt") {
			if id := normalizeIMDb(m.ID); id != "" {
				r.seriesIMDB.Store(seriesKey, id)
			}
		}
		eps := append([]string{}, parsed.Episodes...)
		if m.Episode != "" {
			eps = []string{m.Episode}
		}
		return &Resolved{
			Series:       firstNonEmpty(m.Series, cleaned.Series),
			Title:        cleaned.Title,
			EpisodeTitle: m.EpisodeTitle,
			Year:         parsed.Year,
			Season:       firstNonEmpty(m.Season, season),
			Episodes:     eps,
			Confidence:   conf,
			Source:       SourceProvider,
			Provider:     r.provider.Name(),
			IDs:          singleID(r.provider.Name(), m.ID),
			ArtURLs:      m.Art,
			Description:  m.Description,
		}
	}
	return nil
}

// imdbForFile resolves a file's IMDb id via the OpenSubtitles-moviehash
// identifier (best-effort). isSeries selects the parent-series id for a TV
// episode; a movie takes the title's own id. "" when no identifier is set, the
// file has no hash match, or the lookup fails - the provider then name-searches.
func (r *Resolver) imdbForFile(path string, isSeries bool) string {
	if r.hasher == nil || path == "" {
		return ""
	}
	id, ok := r.hasher.IdentifyByHash(path)
	if !ok {
		return ""
	}
	if isSeries {
		return id.SeriesIMDB
	}
	return id.MovieIMDB
}

// negativeCacheTTL bounds how long a parse baseline (a provider miss, or a
// not-yet-resolved file) is trusted before a background retry: long enough that
// rescans never re-query the network for the same unresolved file, short enough
// that a title the provider had not yet indexed is eventually retried.
const negativeCacheTTL = 7 * 24 * time.Hour

// negativeCacheExpired reports whether a record resolved at resolvedAtMS (unix
// ms) is old enough to retry. A zero timestamp (a record written before the
// stamp existed) is treated as expired so it is retried once and then stamped.
func negativeCacheExpired(resolvedAtMS int64) bool {
	if resolvedAtMS <= 0 {
		return true
	}
	return time.Now().UnixMilli()-resolvedAtMS > negativeCacheTTL.Milliseconds()
}

// offlineResolved is the token-stripped parse: the guaranteed baseline that
// never surfaces release tokens and never requires the network.
func offlineResolved(parsed library.ParsedMedia) Resolved {
	c := Clean(parsed)
	return Resolved{
		Series:     c.Series,
		Title:      c.Title,
		Year:       parsed.Year,
		Season:     parsed.Season,
		Episodes:   append([]string{}, parsed.Episodes...),
		Confidence: ConfidenceLow,
		Source:     SourceParse,
	}
}

// gradeMatch grades a provider answer. When the resolver supplied a confident
// external identity (queryIMDb, from the OpenSubtitles moviehash / release-name
// tag) and the provider returned a result keyed on it, the answer is trusted
// HIGH without the parse-name gate: a hash/tag identity is more reliable than
// the filename, which may be too mangled to name-match (e.g. "The Coven" parsed
// from "The Covenant"). Otherwise (a provider name-search answer) the parse-name
// similarity gate applies so a wrong name match can never overwrite the parse.
func gradeMatch(queryIMDb, resultID, parseTitle, providerTitle string) (string, bool) {
	if queryIMDb != "" && resultID != "" {
		return ConfidenceHigh, true
	}
	return rankTitle(parseTitle, providerTitle)
}

// rankTitle grades a provider's series/title answer against the clean
// parse: exact normalized equality is HIGH, a close Levenshtein match is
// MEDIUM, anything else is untrusted (returns ok=false - the parse wins).
func rankTitle(parseTitle, providerTitle string) (string, bool) {
	if providerTitle == "" {
		return "", false
	}
	if NormalizeKey(providerTitle) == NormalizeKey(parseTitle) {
		return ConfidenceHigh, true
	}
	if fuzzySeriesMatch(parseTitle, providerTitle) {
		return ConfidenceMedium, true
	}
	return "", false
}

// rankOrder maps a confidence value to a comparable rank ("" = 0).
func rankOrder(confidence string) int {
	switch confidence {
	case ConfidenceHigh:
		return 3
	case ConfidenceMedium:
		return 2
	case ConfidenceLow:
		return 1
	}
	return 0
}

// siblingIMDB returns the show another episode in path's folder was matched to, one
// whose file calls the show the same: the one matched under that very name, else the
// one they all agree on. It keeps a season together when one of its files has no
// answer of its own, and outlives the in-memory seriesIMDB.
func (r *Resolver) siblingIMDB(path, series string) string {
	recs, err := store.ResolvedMetaIn(r.coll, filepath.Dir(path))
	if err != nil {
		return "" // as if there were none: the file's own identity and name decide
	}
	agreed, split := "", false
	for p, rec := range recs {
		id := normalizeIMDb(rec.IDs[r.provider.Name()])
		if p == path || rec.Source != SourceProvider || id == "" {
			continue
		}
		parsed := library.ParseMediaView(p)
		if parsed.MediaType != library.MediaTypeTVSeries || NormalizeKey(Clean(parsed).Series) != NormalizeKey(series) {
			continue
		}
		if NormalizeKey(rec.Series) == NormalizeKey(series) {
			return id
		}
		split = split || agreed != "" && agreed != id
		agreed = id
	}
	if split {
		return ""
	}
	return agreed
}

// ranked applies the never-downgrade rule: a pinned existing record always
// wins; otherwise the higher-ranked result wins (ties go to the candidate).
func ranked(cand Resolved, existing *store.ResolvedMetaCache) Resolved {
	if existing == nil {
		return cand
	}
	if existing.Pinned || rankOrder(existing.Confidence) > rankOrder(cand.Confidence) {
		return fromCache(*existing)
	}
	return cand
}

// persist stores the resolved result with the stamp of the file it is for.
func (r *Resolver) persist(path string, res Resolved, file stamp) {
	_ = store.SetResolvedMeta(r.coll, path, store.ResolvedMetaCache{
		Series:       res.Series,
		Title:        res.Title,
		EpisodeTitle: res.EpisodeTitle,
		Year:         res.Year,
		Season:       res.Season,
		Episodes:     res.Episodes,
		IDs:          res.IDs,
		ArtURLs:      res.ArtURLs,
		Description:  res.Description,
		Confidence:   res.Confidence,
		Source:       res.Source,
		Provider:     res.Provider,
		Pinned:       res.Pinned,
		MTimeMS:      file.ms,
		MTimeNS:      file.ns,
		Size:         file.size,
		ResolvedAtMS: time.Now().UnixMilli(),
		Rules:        matchRules,
	})
}

// fromCache converts a stored record back to the domain result.
func fromCache(c store.ResolvedMetaCache) Resolved {
	return Resolved{
		Series:       c.Series,
		Title:        c.Title,
		EpisodeTitle: c.EpisodeTitle,
		Year:         c.Year,
		Season:       c.Season,
		Episodes:     c.Episodes,
		IDs:          c.IDs,
		ArtURLs:      c.ArtURLs,
		Description:  c.Description,
		Confidence:   c.Confidence,
		Source:       c.Source,
		Provider:     c.Provider,
		Pinned:       c.Pinned,
	}
}

// stamp is what a file is recognized by without reading it: when it was last written, in ms and in ns
// within the second, and its size.
type stamp struct{ ms, ns, size int64 }

// stampOf is the stamp of a file, all zero when it cannot be examined. No record matches that one,
// so the file is resolved by its name alone.
func stampOf(path string) stamp {
	st, err := os.Stat(path)
	if err != nil {
		return stamp{}
	}
	return stamp{st.ModTime().UnixMilli(), int64(st.ModTime().Nanosecond()), st.Size()}
}

// unchanged reports whether a record was made for the file as it is now.
func (s stamp) unchanged(c store.ResolvedMetaCache) bool {
	return c.MTimeMS == s.ms && c.Size == s.size && (c.MTimeNS == 0 || c.MTimeNS == s.ns)
}

func singleID(provider, id string) map[string]string {
	if id == "" {
		return nil
	}
	return map[string]string{provider: id}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
