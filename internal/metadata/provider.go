package metadata

import (
	"errors"
	"fmt"

	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// provider.go defines the Provider seam (issue #37 step 4): movies by
// title+year, shows by series → episode via SxxEyy, and the moviehash
// identity probe. Providers are behind an opt-in gate (METADATA_OFFLINE
// defaults true - the server never phones home unless the user opts in,
// consistent with #22/#32); the NullProvider is the offline default and the
// resolver's short-circuit.

// ErrNoMatch is returned by providers when nothing in their catalog matches
// the query; the resolver falls back to the clean parse.
var ErrNoMatch = errors.New("metadata: no provider match")

// MovieQuery is the provider lookup for a movie (clean parse fields). IMDb, when
// non-empty, is the exact IMDb id the resolver already resolved (from the file's
// OpenSubtitles moviehash); a provider that keys on IMDb (Cinemeta) uses it and
// skips its own name search.
type MovieQuery struct {
	Title string
	Year  string
	IMDb  string
}

// EpisodeQuery is the provider lookup for one episode of a series. IMDb, when
// non-empty, is the exact parent-series IMDb id the resolver already resolved
// (from the file's OpenSubtitles moviehash), used in preference to a name search.
type EpisodeQuery struct {
	Series  string
	Season  string
	Episode string
	IMDb    string
}

// MovieMatch is a provider's movie answer.
type MovieMatch struct {
	// Title is the provider's canonical title (replaces the parse title
	// when non-empty).
	Title string
	// Year is the provider's release year ("1999"), "" when unknown.
	Year string
	// ID is the provider catalog id (e.g. TMDB movie id "603").
	ID string
	// Art holds provider art URLs keyed by role ("poster", "backdrop").
	Art map[string]string
	// Description is the provider's plot overview/synopsis ("" when unknown).
	Description string
}

// EpisodeMatch is a provider's episode answer.
type EpisodeMatch struct {
	// Series is the provider's canonical series title ("" = keep parse).
	Series string
	// Season/Episode are the provider's numbers (strings, "" = keep parse).
	Season  string
	Episode string
	// EpisodeTitle is the human episode title (e.g. "12:00 A.M.-1:00 A.M.").
	EpisodeTitle string
	// ID is the provider catalog id.
	ID string
	// Art holds provider art URLs keyed by role ("poster", "backdrop").
	Art map[string]string
	// Description is the episode's plot overview/synopsis ("" when unknown).
	Description string
}

// Provider resolves movies and episodes. Implementations must be safe for
// concurrent use. MovieHash returns ErrNoMatch when the provider has no
// hash-identity lookup (TMDB/TVDB), so the interface stays uniform.
type Provider interface {
	// Name identifies the provider in resolved-metadata records.
	Name() string
	// Network reports whether lookups require outbound HTTP. The scan path
	// uses it to keep network provider calls off the scan goroutine
	// (resolve offline, fill in the background).
	Network() bool
	// MatchMovie looks up a movie by title (and year when known).
	MatchMovie(q MovieQuery) (MovieMatch, error)
	// MatchEpisode looks up one episode of a series.
	MatchEpisode(q EpisodeQuery) (EpisodeMatch, error)
	// MovieHash performs an exact identity lookup by file hash.
	MovieHash(path string) (string, error)
}

// NullProvider is the offline provider: it never matches anything and never
// performs network I/O. It is the default (METADATA_OFFLINE default true),
// making the clean parse the guaranteed baseline.
type NullProvider struct{}

// Name implements Provider.
func (NullProvider) Name() string { return "null" }

// Network implements Provider (offline - never performs I/O).
func (NullProvider) Network() bool { return false }

// MatchMovie implements Provider.
func (NullProvider) MatchMovie(MovieQuery) (MovieMatch, error) { return MovieMatch{}, ErrNoMatch }

// MatchEpisode implements Provider.
func (NullProvider) MatchEpisode(EpisodeQuery) (EpisodeMatch, error) {
	return EpisodeMatch{}, ErrNoMatch
}

// MovieHash implements Provider.
func (NullProvider) MovieHash(string) (string, error) { return "", ErrNoMatch }

// ProviderFromSettings builds the provider configured in settings, honoring
// the no-phone-home default: METADATA_OFFLINE true (or unset) always yields
// NullProvider. METADATA_PROVIDER names the client ("tmdb" / "tvdb"); a
// provider whose API key is missing degrades to NullProvider (offline
// baseline, never a raw token). Provider selection is fixed at boot -
// changing the setting takes effect on restart.
func ProviderFromSettings(s *store.Settings) Provider {
	if v, err := s.Get(store.KeyMetadataOffline); err != nil || v == true {
		return NullProvider{}
	}
	name, _ := s.Get(store.KeyMetadataProvider)
	switch name {
	case "cinemeta":
		// Cinemeta + metahub is keyless (refs #99): unlike tmdb/tvdb it is never
		// degraded to NullProvider for a missing key, so it works out of the box.
		return NewCinemeta()
	case "tmdb":
		key, _ := s.Get(store.KeyTMDBAPIKey)
		if k, ok := key.(string); ok && k != "" {
			return NewTMDB(k)
		}
		log.Infof("upcast:metadata", "METADATA_PROVIDER=tmdb but TMDB_API_KEY is empty; using NullProvider")
	case "tvdb":
		key, _ := s.Get(store.KeyTVDBAPIKey)
		if k, ok := key.(string); ok && k != "" {
			return NewTVDB(k)
		}
		log.Infof("upcast:metadata", "METADATA_PROVIDER=tvdb but TVDB_API_KEY is empty; using NullProvider")
	default:
		log.Infof("upcast:metadata", "no metadata provider configured (%q); using NullProvider", fmt.Sprint(name))
	}
	return NullProvider{}
}

var _ Provider = NullProvider{}

// library.Confidence values are reused as the single source of truth for
// ranking; re-exported here so metadata callers need no extra import.
const (
	ConfidenceHigh   = library.ConfidenceHigh
	ConfidenceMedium = library.ConfidenceMedium
	ConfidenceLow    = library.ConfidenceLow
)

// Source names for resolved-metadata records (issue #37 design rule 2).
const (
	SourceEmbedded = "embedded" // future: container tags beat filename guesses
	SourceProvider = "provider"
	SourceParse    = "parse" // offline baseline: token-stripped scrape
)
