package metadata

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/metadata/artcache"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// art_test.go covers the SERVE + FALLBACK halves of issue #105 without any
// live network: the resolved-metadata cache is seeded directly and the
// on-disk art cache is seeded by writing the content-addressed file, then
// CachedPoster / ResolvedPosterURL are asserted. The provider is never called.

func newMetaColl(t *testing.T) *store.Collection {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st.Collection(store.CollResolvedMeta)
}

// seedArt writes bytes to the cache at the content-addressed path for url,
// simulating a completed background download.
func seedArt(t *testing.T, c *artcache.Cache, url string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(c.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.PathFor(url), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResolvedPosterURLPrefersPoster(t *testing.T) {
	coll := newMetaColl(t)
	const path = "/movies/Matrix.mkv"
	if err := store.SetResolvedMeta(coll, path, store.ResolvedMetaCache{
		Series:  "The Matrix",
		ArtURLs: map[string]string{"poster": "https://img/p.jpg", "backdrop": "https://img/b.jpg"},
		MTimeMS: 1, Size: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if got := ResolvedPosterURL(coll, path); got != "https://img/p.jpg" {
		t.Fatalf("ResolvedPosterURL = %q, want the poster URL", got)
	}
}

func TestResolvedPosterURLFallsBackToBackdrop(t *testing.T) {
	coll := newMetaColl(t)
	const path = "/movies/OnlyBackdrop.mkv"
	if err := store.SetResolvedMeta(coll, path, store.ResolvedMetaCache{
		ArtURLs: map[string]string{"backdrop": "https://img/b.jpg"},
		MTimeMS: 1, Size: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if got := ResolvedPosterURL(coll, path); got != "https://img/b.jpg" {
		t.Fatalf("ResolvedPosterURL = %q, want the backdrop fallback", got)
	}
}

func TestResolvedPosterURLNoRecord(t *testing.T) {
	coll := newMetaColl(t)
	if got := ResolvedPosterURL(coll, "/movies/Unknown.mkv"); got != "" {
		t.Fatalf("ResolvedPosterURL for an unresolved path = %q, want empty", got)
	}
	if got := ResolvedPosterURL(nil, "/movies/Unknown.mkv"); got != "" {
		t.Fatalf("ResolvedPosterURL(nil coll) = %q, want empty", got)
	}
}

// TestCachedPosterHit - the SERVE path: a resolved poster whose image is on
// disk returns the cached bytes.
func TestCachedPosterHit(t *testing.T) {
	coll := newMetaColl(t)
	cache := artcache.New(filepath.Join(t.TempDir(), "artcache"))
	const path = "/movies/Matrix.mkv"
	const url = "https://image.tmdb.org/t/p/w500/matrix.jpg"
	want := []byte{0xFF, 0xD8, 'p', 'o', 's', 't', 'e', 'r', 0xFF, 0xD9}
	if err := store.SetResolvedMeta(coll, path, store.ResolvedMetaCache{
		ArtURLs: map[string]string{"poster": url}, MTimeMS: 1, Size: 1,
	}); err != nil {
		t.Fatal(err)
	}
	seedArt(t, cache, url, want)

	got := CachedPoster(coll, cache, path)
	if string(got) != string(want) {
		t.Fatalf("CachedPoster = %v, want the seeded poster bytes %v", got, want)
	}
}

// TestCachedPosterMissFallsBack - the FALLBACK path: a resolved poster whose
// image is NOT yet cached returns nil (the /art handler then serves the
// thumbnail). No error, no panic.
func TestCachedPosterMissFallsBack(t *testing.T) {
	coll := newMetaColl(t)
	cache := artcache.New(filepath.Join(t.TempDir(), "artcache"))
	const path = "/movies/NotFetched.mkv"
	if err := store.SetResolvedMeta(coll, path, store.ResolvedMetaCache{
		ArtURLs: map[string]string{"poster": "https://img/never-fetched.jpg"}, MTimeMS: 1, Size: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if got := CachedPoster(coll, cache, path); got != nil {
		t.Fatalf("CachedPoster on a cache miss = %v, want nil (fall back to thumbnail)", got)
	}
}

// TestCachedPosterNoResolvedArt - a path with no resolved art (the offline
// baseline / a doc with no provider match) returns nil.
func TestCachedPosterNoResolvedArt(t *testing.T) {
	coll := newMetaColl(t)
	cache := artcache.New(filepath.Join(t.TempDir(), "artcache"))
	const path = "/movies/Parsed.mkv"
	if err := store.SetResolvedMeta(coll, path, store.ResolvedMetaCache{
		Series: "Parsed", Confidence: ConfidenceLow, Source: SourceParse, MTimeMS: 1, Size: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if got := CachedPoster(coll, cache, path); got != nil {
		t.Fatalf("CachedPoster with no resolved art = %v, want nil", got)
	}
	// A nil cache is tolerated (art capture disabled).
	if got := CachedPoster(coll, nil, path); got != nil {
		t.Fatalf("CachedPoster(nil cache) = %v, want nil", got)
	}
}

// fakeFetcher records the URLs the enricher asks it to cache.
type fakeFetcher struct {
	got chan string
}

func (f *fakeFetcher) Fetch(url string) error {
	select {
	case f.got <- url:
	default:
	}
	return nil
}

const artPosterURL = "https://image.tmdb.org/t/p/w500/matrix.jpg"

// netProvider is a network provider whose lookups are never reached - the
// enricher tests below seed a valid resolved-metadata cache hit, so Enrich
// resolves from cache (no provider call, no filename-parse dependency) while
// still taking the network branch that captures art.
type netProvider struct{}

func (netProvider) Name() string                     { return "net" }
func (netProvider) Network() bool                    { return true }
func (netProvider) MovieHash(string) (string, error) { return "", ErrNoMatch }
func (netProvider) MatchMovie(MovieQuery) (MovieMatch, error) {
	return MovieMatch{}, ErrNoMatch
}
func (netProvider) MatchEpisode(EpisodeQuery) (EpisodeMatch, error) {
	return EpisodeMatch{}, ErrNoMatch
}

// seedResolvedArt writes a valid (mtime/size 0 - matching a nonexistent file)
// resolved-metadata record carrying a poster URL, so ResolveCached returns it
// as a cache hit.
func seedResolvedArt(t *testing.T, coll *store.Collection, path, poster string) {
	t.Helper()
	if err := store.SetResolvedMeta(coll, path, store.ResolvedMetaCache{
		Series:  "Matrix",
		ArtURLs: map[string]string{"poster": poster},
		MTimeMS: 0, Size: 0,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestEnricherCapturesPoster - the CAPTURE wiring: with an ArtFetcher
// installed, enriching a movie doc whose resolution carries a poster URL
// triggers a background Fetch of that poster.
func TestEnricherCapturesPoster(t *testing.T) {
	coll := newMetaColl(t)
	const path = "/movies/Matrix.mkv"
	seedResolvedArt(t, coll, path, artPosterURL)

	er := NewEnrichmentResolver(NewResolver(coll, netProvider{}))
	ff := &fakeFetcher{got: make(chan string, 1)}
	er.SetArtFetcher(ff)

	er.Enrich(store.Doc{"type": "movie", "path": path}, path)

	select {
	case url := <-ff.got:
		if url != artPosterURL {
			t.Fatalf("captured art URL = %q, want %q", url, artPosterURL)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("enricher never captured the poster URL")
	}
}

// TestEnricherNoFetcherNoop - without an ArtFetcher, enriching never attempts
// a download (art capture disabled; behavior unchanged, no panic).
func TestEnricherNoFetcherNoop(t *testing.T) {
	coll := newMetaColl(t)
	const path = "/movies/Matrix.mkv"
	seedResolvedArt(t, coll, path, artPosterURL)

	er := NewEnrichmentResolver(NewResolver(coll, netProvider{})) // no SetArtFetcher
	if out := er.Enrich(store.Doc{"type": "movie", "path": path}, path); out == nil {
		t.Fatal("Enrich returned nil doc")
	}
}
