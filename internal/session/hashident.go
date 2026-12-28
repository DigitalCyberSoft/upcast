package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/metadata"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles/opensubtitles"
)

// hashident.go adapts the anonymous OpenSubtitles provider into the metadata
// resolver's HashIdentifier (refs #99): it turns a media file into an exact
// IMDb identity via the file's OpenSubtitles moviehash - keyless - which the
// keyless Cinemeta/metahub provider then turns into poster art. It reuses the
// same provider the local player's subtitle search uses (anonymous XML-RPC, no
// key), so it inherits that provider's live enable gate and client-side rate
// limit; a file with no hash match returns not-found and the resolver falls
// back to the Cinemeta name search.

// osHashTimeout bounds one OpenSubtitles moviehash lookup.
const osHashTimeout = 15 * time.Second

// osHashIdentifier resolves a file's IMDb id through OpenSubtitles' anonymous
// moviehash search. Answers are memoized per (hash, size) so a repeat resolve
// of the same file never re-queries (a positive or a negative both stick).
type osHashIdentifier struct {
	prov *opensubtitles.Provider

	mu    sync.Mutex
	cache map[string]metadata.HashIdentity
	seen  map[string]bool
}

// newOSHashIdentifier builds the adapter over an OpenSubtitles provider.
func newOSHashIdentifier(prov *opensubtitles.Provider) *osHashIdentifier {
	return &osHashIdentifier{
		prov:  prov,
		cache: map[string]metadata.HashIdentity{},
		seen:  map[string]bool{},
	}
}

// IdentifyByHash implements metadata.HashIdentifier. It is best-effort: any
// disabled gate, read error, network error or empty result yields ok=false and
// the resolver name-searches instead.
func (o *osHashIdentifier) IdentifyByHash(path string) (metadata.HashIdentity, bool) {
	if o == nil || o.prov == nil || !o.prov.Enabled() {
		return metadata.HashIdentity{}, false
	}
	hash, err := metadata.MovieHash(path)
	if err != nil {
		return metadata.HashIdentity{}, false
	}
	info, err := os.Stat(path)
	if err != nil {
		return metadata.HashIdentity{}, false
	}
	size := info.Size()
	key := fmt.Sprintf("%016x|%d", hash, size)

	o.mu.Lock()
	if o.seen[key] {
		id := o.cache[key]
		o.mu.Unlock()
		return id, id != (metadata.HashIdentity{})
	}
	o.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), osHashTimeout)
	defer cancel()
	// Query by moviehash + moviebytesize AND (so a file OpenSubtitles has no
	// hash for is still identified) by the release-name tag / free text (refs
	// #99). The XML-RPC backend builds all three query structs from these fields
	// in one call; the tag/free-text results carry the same IDMovieImdb /
	// SeriesIMDBParent, which then keys Cinemeta/metahub.
	results, err := o.prov.Search(ctx, opensubtitles.SearchRequest{
		MovieHash:     hash,
		MovieByteSize: size,
		Query:         filepath.Base(path),
	})

	id, ok := metadata.HashIdentity{}, false
	if err == nil {
		// Prefer an exact match (moviehash / tag) over a fuzzy full-text guess.
		if id, ok = pickIdentity(results, true); !ok {
			id, ok = pickIdentity(results, false)
		}
	}

	o.mu.Lock()
	o.seen[key] = true
	o.cache[key] = id
	o.mu.Unlock()
	return id, ok
}

// pickIdentity returns the most frequent IMDb identity among the results,
// optionally restricted to exact (moviehash / tag) matches so a confident
// identity wins over a fuzzy full-text guess. The majority vote matters: one
// mislabeled OpenSubtitles entry (e.g. a "Plane" subtitle uploaded against a
// Covenant file's hash) must not outvote the consistent majority that identify
// the film correctly. Ties break toward the earliest result.
func pickIdentity(results []opensubtitles.Result, exactOnly bool) (metadata.HashIdentity, bool) {
	type tally struct {
		id    metadata.HashIdentity
		count int
		first int
	}
	byKey := map[string]*tally{}
	for i, r := range results {
		if exactOnly && r.MatchedBy != "moviehash" && r.MatchedBy != "tag" {
			continue
		}
		series := metadata.NormalizeIMDbID(r.SeriesIMDBParent)
		movie := metadata.NormalizeIMDbID(r.IMDBID)
		if series == "" && movie == "" {
			continue
		}
		key := series + "|" + movie
		t := byKey[key]
		if t == nil {
			t = &tally{
				id:    metadata.HashIdentity{SeriesIMDB: series, MovieIMDB: movie, Name: r.VideoName, Season: r.Season, Episode: r.Episode},
				first: i,
			}
			byKey[key] = t
		}
		t.count++
	}
	var best *tally
	for _, t := range byKey {
		if best == nil || t.count > best.count || (t.count == best.count && t.first < best.first) {
			best = t
		}
	}
	if best == nil {
		return metadata.HashIdentity{}, false
	}
	return best.id, true
}

var _ metadata.HashIdentifier = (*osHashIdentifier)(nil)
