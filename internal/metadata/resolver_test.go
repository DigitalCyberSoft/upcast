package metadata

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// resolver_test.go - the resolution pipeline (issue #37): cache-first by
// path+mtime+size, token-strip baseline, provider ranking (exact HIGH /
// fuzzy MEDIUM), the never-downgrade rule, and pinned-record preservation.
// All provider interaction goes through fakes - no live network.

// fakeProvider is a deterministic in-memory provider for tests. It records
// every lookup so tests can assert cache hits never re-hit the provider.
type fakeProvider struct {
	name      string
	network   bool
	movies    map[string]MovieMatch   // by normalized query title
	episodes  map[string]EpisodeMatch // by "series|season|episode"
	calls     int32
	epCalls   int32
	err       error // when set, every lookup fails
	movieHash string
}

func (f *fakeProvider) Name() string  { return f.name }
func (f *fakeProvider) Network() bool { return f.network }
func (f *fakeProvider) MovieHash(string) (string, error) {
	if f.movieHash == "" {
		return "", ErrNoMatch
	}
	return f.movieHash, nil
}
func (f *fakeProvider) MatchMovie(q MovieQuery) (MovieMatch, error) {
	atomic.AddInt32(&f.calls, 1)
	if f.err != nil {
		return MovieMatch{}, f.err
	}
	m, ok := f.movies[NormalizeKey(q.Title)]
	if !ok {
		return MovieMatch{}, ErrNoMatch
	}
	return m, nil
}
func (f *fakeProvider) MatchEpisode(q EpisodeQuery) (EpisodeMatch, error) {
	atomic.AddInt32(&f.epCalls, 1)
	if f.err != nil {
		return EpisodeMatch{}, f.err
	}
	key := fmt.Sprintf("%s|%s|%s", NormalizeKey(q.Series), q.Season, q.Episode)
	m, ok := f.episodes[key]
	if !ok {
		return EpisodeMatch{}, ErrNoMatch
	}
	return m, nil
}

// writeMovie creates a real stub media file (mtime/size keyable).
func writeMovie(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "South.Park.S27E11.720p.ATVP.WEBRip.DDP5.1.x264-[EDITH].mkv")
	if err := os.WriteFile(p, []byte("stub content"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func newTestResolver(t *testing.T, p Provider) (*Resolver, *store.Collection) {
	t.Helper()
	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return NewResolver(db.Collection(store.CollResolvedMeta), p), db.Collection(store.CollResolvedMeta)
}

// TestResolveCacheFirst - a valid cached record (path+mtime+size) is
// returned without touching the provider; a second ResolveFull call with an
// unchanged file never re-hits the provider.
func TestResolveCacheFirst(t *testing.T) {
	path := writeMovie(t)
	parsed := library.ParseMediaView(path)
	fp := &fakeProvider{name: "fake", network: true}
	r, _ := newTestResolver(t, fp)

	res := r.ResolveFull(path, parsed)
	if res.Confidence != ConfidenceLow || res.Source != SourceParse {
		t.Fatalf("no-match resolve: confidence=%q source=%q, want parse baseline", res.Confidence, res.Source)
	}
	if res.Series != "South Park" || res.Title != "" {
		t.Fatalf("token strip failed: series=%q title=%q", res.Series, res.Title)
	}
	if got := atomic.LoadInt32(&fp.epCalls); got != 1 {
		t.Fatalf("episode lookups after first resolve = %d, want 1", got)
	}

	// A second resolution with the unchanged file must come from cache.
	r.ResolveFull(path, parsed)
	r.ResolveCached(path, parsed)
	if got := atomic.LoadInt32(&fp.epCalls); got != 1 {
		t.Fatalf("cache miss: provider re-hit %d times on unchanged file", got)
	}
}

// TestResolveProviderMovie - an exact provider match enriches the movie
// (HIGH confidence, provider source, year from the provider) and is cached.
func TestResolveProviderMovie(t *testing.T) {
	path := filepath.Join(t.TempDir(), "The.Godfather.1972.720p.BluRay.x264.mkv")
	if err := os.WriteFile(path, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	parsed := library.ParseMediaView(path)
	fp := &fakeProvider{
		name:    "fake",
		network: true,
		movies: map[string]MovieMatch{
			"godfather": {Title: "The Godfather", Year: "1972", ID: "238", Art: map[string]string{"poster": "https://img/p.jpg"}},
		},
	}
	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	coll := db.Collection(store.CollResolvedMeta)
	r := NewResolver(coll, fp)
	res := r.ResolveFull(path, parsed)
	if res.Confidence != ConfidenceHigh || res.Source != SourceProvider || res.Provider != "fake" {
		t.Fatalf("provider match: confidence=%q source=%q provider=%q", res.Confidence, res.Source, res.Provider)
	}
	if res.Series != "The Godfather" || res.Year != "1972" {
		t.Fatalf("provider fields not applied: series=%q year=%q", res.Series, res.Year)
	}
	if res.IDs["fake"] != "238" || res.ArtURLs["poster"] == "" {
		t.Fatalf("ids/art not persisted: ids=%v art=%v", res.IDs, res.ArtURLs)
	}
	// Cached now: a provider outage must not change the result.
	fp.err = fmt.Errorf("provider down")
	r2 := NewResolver(coll, fp)
	res2 := r2.ResolveFull(path, parsed)
	if res2.Confidence != ConfidenceHigh || res2.Series != "The Godfather" {
		t.Fatalf("provider outage regressed cached result: %+v", res2)
	}
}

// TestResolveProviderEpisode - an exact series match supplies the episode
// title; a fuzzy series match is MEDIUM.
func TestResolveProviderEpisode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Boat.Story.S01E01.720p.ATVP.WEB-DL.DDP5.1.H.264-NTb.mkv")
	if err := os.WriteFile(path, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	parsed := library.ParseMediaView(path)

	// The scraper pads single-digit season/episode numbers to two digits
	// ("01"), so the fake keys carry the padded numbers.
	fp := &fakeProvider{
		name:    "fake",
		network: true,
		episodes: map[string]EpisodeMatch{
			"boatstory|01|01": {Series: "Boat Story", Season: "01", Episode: "01", EpisodeTitle: "Wrestling Shed", ID: "55"},
		},
	}
	r, _ := newTestResolver(t, fp)
	res := r.ResolveFull(path, parsed)
	if res.Confidence != ConfidenceHigh {
		t.Fatalf("exact match confidence = %q, want HIGH", res.Confidence)
	}
	if res.EpisodeTitle != "Wrestling Shed" {
		t.Fatalf("episode title = %q, want %q", res.EpisodeTitle, "Wrestling Shed")
	}

	// A provider title that differs (e.g. regional title) ranks MEDIUM.
	fp2 := &fakeProvider{
		name:    "fake",
		network: true,
		episodes: map[string]EpisodeMatch{
			"boatstory|01|01": {Series: "Boat Story (UK)", Season: "01", Episode: "01", EpisodeTitle: "Wrestling Shed"},
		},
	}
	r2, _ := newTestResolver(t, fp2)
	res2 := r2.ResolveFull(path, parsed)
	if res2.Confidence != ConfidenceMedium {
		t.Fatalf("fuzzy match confidence = %q, want MEDIUM", res2.Confidence)
	}

	// A totally different provider answer is untrusted → parse baseline.
	fp3 := &fakeProvider{
		name:    "fake",
		network: true,
		episodes: map[string]EpisodeMatch{
			"boatstory|01|01": {Series: "The Wire", Season: "1", Episode: "1", EpisodeTitle: "The Target"},
		},
	}
	r3, _ := newTestResolver(t, fp3)
	res3 := r3.ResolveFull(path, parsed)
	if res3.Confidence != ConfidenceLow || res3.Source != SourceParse {
		t.Fatalf("untrusted provider answer applied: %+v", res3)
	}
	if res3.Title != "" || res3.EpisodeTitle != "" {
		t.Fatalf("untrusted provider titles leaked: title=%q episodeTitle=%q", res3.Title, res3.EpisodeTitle)
	}
}

// TestResolveNeverDowngrade - a stale HIGH record survives a re-resolve
// that would only produce the LOW parse baseline (e.g. provider turned off
// or a transient outage).
func TestResolveNeverDowngrade(t *testing.T) {
	path := writeMovie(t)
	parsed := library.ParseMediaView(path)
	fp := &fakeProvider{
		name:    "fake",
		network: true,
		episodes: map[string]EpisodeMatch{
			"southpark|27|11": {Series: "South Park", Season: "27", Episode: "11", EpisodeTitle: "Japanese Toilet"},
		},
	}
	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	coll := db.Collection(store.CollResolvedMeta)
	r := NewResolver(coll, fp)
	res := r.ResolveFull(path, parsed)
	if res.Confidence != ConfidenceHigh {
		t.Fatalf("setup: confidence = %q", res.Confidence)
	}

	// Rewrite the file (same bytes → same size, new mtime) so the cached
	// record is stale and re-resolution happens - with the provider gone,
	// only the parse baseline is available, which must NOT replace the HIGH
	// record.
	if err := os.WriteFile(path, []byte("stub content"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2 := NewResolver(coll, NullProvider{})
	res2 := r2.ResolveFull(path, parsed)
	if res2.Confidence != ConfidenceHigh || res2.EpisodeTitle != "Japanese Toilet" {
		t.Fatalf("never-downgrade violated: %+v", res2)
	}
}

// TestResolvePinnedPreserved - a pinned record is never overwritten by an
// automatic result, even when a different provider answer would win.
func TestResolvePinnedPreserved(t *testing.T) {
	path := writeMovie(t)
	parsed := library.ParseMediaView(path)
	r, coll := newTestResolver(t, NullProvider{})
	// Simulate a user correction (#34 seam): a pinned record exists.
	if err := store.SetResolvedMeta(coll, path, store.ResolvedMetaCache{
		Series:     "South Park",
		Title:      "A User Fixed Title",
		Confidence: ConfidenceHigh,
		Source:     SourceProvider,
		Pinned:     true,
		MTimeMS:    1, // deliberately stale (does not match the file)
		Size:       1,
	}); err != nil {
		t.Fatal(err)
	}
	res := r.ResolveFull(path, parsed)
	if !res.Pinned || res.Title != "A User Fixed Title" {
		t.Fatalf("pinned record overwritten: %+v", res)
	}
	// The pinned record's key was refreshed to the current stat.
	cached, ok, _ := store.ResolvedMeta(coll, path)
	if !ok || cached.MTimeMS == 1 {
		t.Fatalf("pinned record key not refreshed: %+v", cached)
	}
}

// TestResolveCacheInvalidation - mtime or size changes invalidate the
// cache and trigger re-resolution.
func TestResolveCacheInvalidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "The.Godfather.1972.720p.BluRay.x264.mkv")
	if err := os.WriteFile(path, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	parsed := library.ParseMediaView(path)
	fp := &fakeProvider{
		name:    "fake",
		network: true,
		movies:  map[string]MovieMatch{"godfather": {Title: "The Godfather", Year: "1972"}},
	}
	r, _ := newTestResolver(t, fp)
	r.ResolveFull(path, parsed)
	if got := atomic.LoadInt32(&fp.calls); got != 1 {
		t.Fatalf("initial provider calls = %d, want 1", got)
	}

	// Rewrite the file with identical bytes (mtime change, same size) →
	// re-resolve. (Explicit Chtimes is not used: some filesystems/sandboxes
	// ignore utimes, while a real rewrite always bumps mtime.)
	if err := os.WriteFile(path, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.ResolveFull(path, parsed)
	if got := atomic.LoadInt32(&fp.calls); got != 2 {
		t.Fatalf("provider calls after mtime change = %d, want 2", got)
	}

	// Size change → re-resolve.
	if err := os.WriteFile(path, []byte("stub with more content"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.ResolveFull(path, parsed)
	if got := atomic.LoadInt32(&fp.calls); got != 3 {
		t.Fatalf("provider calls after size change = %d, want 3", got)
	}
}

// TestResolveCachedNeedsProvider - the scan path returns the offline
// baseline synchronously and flags when a background provider pass is
// worthwhile; it never flags for offline providers.
func TestResolveCachedNeedsProvider(t *testing.T) {
	path := writeMovie(t)
	parsed := library.ParseMediaView(path)

	r, _ := newTestResolver(t, NullProvider{})
	res := r.ResolveCached(path, parsed)
	if res.NeedsProvider {
		t.Fatal("offline provider must not flag NeedsProvider")
	}
	if res.Confidence != ConfidenceLow || res.Source != SourceParse {
		t.Fatalf("offline resolve: %+v", res)
	}

	r2, _ := newTestResolver(t, &fakeProvider{name: "fake", network: true})
	res2 := r2.ResolveCached(path, parsed)
	if !res2.NeedsProvider {
		t.Fatal("network provider with parse baseline must flag NeedsProvider")
	}
	// A second cached call (same stat) returns from cache without flagging.
	res3 := r2.ResolveCached(path, parsed)
	if res3.NeedsProvider {
		t.Fatal("valid cache hit must not flag NeedsProvider")
	}
}
