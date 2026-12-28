package metadata

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// resolver_hash_test.go covers the hash-first identity wiring (refs #99): the
// resolver threads a moviehash-resolved IMDb id into the provider query, reuses
// one series identity across sibling episodes, actually runs the provider on
// the background pass (the ResolveProvider fix), and honors the negative-cache
// TTL. All network is faked.

// imdbRecordingProvider records the IMDb id it was queried with and returns a
// hash-exact style episode match keyed on it (a real "tt" id so the resolver's
// series memo is populated).
type imdbRecordingProvider struct {
	gotIMDb string
	epCalls int
}

func (p *imdbRecordingProvider) Name() string                     { return "cinemeta" }
func (p *imdbRecordingProvider) Network() bool                    { return true }
func (p *imdbRecordingProvider) MovieHash(string) (string, error) { return "", ErrNoMatch }
func (p *imdbRecordingProvider) MatchMovie(MovieQuery) (MovieMatch, error) {
	return MovieMatch{}, nil
}
func (p *imdbRecordingProvider) MatchEpisode(q EpisodeQuery) (EpisodeMatch, error) {
	p.epCalls++
	p.gotIMDb = q.IMDb
	return EpisodeMatch{
		Series:       "Boat Story",
		Season:       q.Season,
		Episode:      q.Episode,
		EpisodeTitle: "Wrestling Shed",
		ID:           "tt15837360",
		Art:          map[string]string{"poster": "https://images.metahub.space/poster/medium/tt15837360/img"},
	}, nil
}

// fixedMovieProvider returns one movie answer regardless of the query, so a
// test can pit a confident hash identity against a parse-name mismatch.
type fixedMovieProvider struct {
	title, id string
}

func (p *fixedMovieProvider) Name() string                     { return "cinemeta" }
func (p *fixedMovieProvider) Network() bool                    { return true }
func (p *fixedMovieProvider) MovieHash(string) (string, error) { return "", ErrNoMatch }
func (p *fixedMovieProvider) MatchEpisode(EpisodeQuery) (EpisodeMatch, error) {
	return EpisodeMatch{}, nil
}
func (p *fixedMovieProvider) MatchMovie(MovieQuery) (MovieMatch, error) {
	return MovieMatch{
		Title: p.title, Year: "2023", ID: p.id,
		Art: map[string]string{"poster": "https://images.metahub.space/poster/medium/" + p.id + "/img"},
	}, nil
}

// TestResolverTrustsHashIdentityOverName - a confident IMDb identity (from the
// OpenSubtitles hash/tag) is trusted even when the mangled filename would not
// name-match the film (the Guy Ritchie's The Covenant case); without that
// identity the same name mismatch is rejected to the parse baseline.
func TestResolverTrustsHashIdentityOverName(t *testing.T) {
	path := writeStub(t, t.TempDir(), "Guy.Ritchies.The.Covenant.2023.720p.WEBRip.x264-GalaxyRG.mkv")
	parsed := library.ParseMediaView(path)

	// Without a hash identity: a name mismatch stays at the parse baseline.
	r1, _ := newTestResolver(t, &fixedMovieProvider{title: "The Covenant", id: "tt6224714"})
	if res := r1.ResolveFull(path, parsed); res.Source == SourceProvider {
		t.Fatalf("name mismatch must not be trusted without an identity: %+v", res)
	}

	// With the hash identity: the confident imdb is trusted despite the name.
	r2, _ := newTestResolver(t, &fixedMovieProvider{title: "The Covenant", id: "tt6224714"})
	r2.SetHashIdentifier(&fakeHasher{id: HashIdentity{MovieIMDB: "tt6224714"}, ok: true})
	res := r2.ResolveFull(path, parsed)
	if res.Source != SourceProvider || res.Series != "The Covenant" || res.Confidence != ConfidenceHigh {
		t.Fatalf("hash identity not trusted over the name gate: %+v", res)
	}
	if res.ArtURLs["poster"] == "" {
		t.Fatal("poster art missing")
	}
}

// fakeHasher returns a fixed identity, counting calls.
type fakeHasher struct {
	id    HashIdentity
	ok    bool
	calls int
}

func (h *fakeHasher) IdentifyByHash(string) (HashIdentity, bool) {
	h.calls++
	return h.id, h.ok
}

func writeStub(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("stub "+name), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestResolverThreadsHashIMDb - the hasher's IMDb id is passed to the provider.
func TestResolverThreadsHashIMDb(t *testing.T) {
	path := writeStub(t, t.TempDir(), "Boat.Story.S01E01.720p.WEB.mkv")
	parsed := library.ParseMediaView(path)
	fp := &imdbRecordingProvider{}
	r, _ := newTestResolver(t, fp)
	h := &fakeHasher{id: HashIdentity{SeriesIMDB: "tt15837360"}, ok: true}
	r.SetHashIdentifier(h)

	res := r.ResolveFull(path, parsed)
	if h.calls != 1 {
		t.Fatalf("hasher calls = %d, want 1", h.calls)
	}
	if fp.gotIMDb != "tt15837360" {
		t.Fatalf("provider queried with IMDb %q, want tt15837360", fp.gotIMDb)
	}
	if res.EpisodeTitle != "Wrestling Shed" || res.ArtURLs["poster"] == "" {
		t.Fatalf("provider result not applied: %+v", res)
	}
}

// TestResolverSeriesIMDbMemo - a sibling episode reuses the memoized series id
// without re-invoking the hasher.
func TestResolverSeriesIMDbMemo(t *testing.T) {
	dir := t.TempDir()
	p1 := writeStub(t, dir, "Boat.Story.S01E01.720p.WEB.mkv")
	p2 := writeStub(t, dir, "Boat.Story.S01E02.720p.WEB.mkv")
	fp := &imdbRecordingProvider{}
	r, _ := newTestResolver(t, fp)
	h := &fakeHasher{id: HashIdentity{SeriesIMDB: "tt15837360"}, ok: true}
	r.SetHashIdentifier(h)

	r.ResolveFull(p1, library.ParseMediaView(p1))
	r.ResolveFull(p2, library.ParseMediaView(p2))
	if h.calls != 1 {
		t.Fatalf("hasher calls = %d, want 1 (sibling reuses the series memo)", h.calls)
	}
	if fp.gotIMDb != "tt15837360" {
		t.Fatalf("second episode IMDb = %q", fp.gotIMDb)
	}
}

// TestResolveProviderRunsAfterBaseline - the background provider pass runs even
// though ResolveCached already persisted the offline baseline (the fix that
// stops the ordinary short-circuit from skipping the provider entirely).
func TestResolveProviderRunsAfterBaseline(t *testing.T) {
	path := writeStub(t, t.TempDir(), "Boat.Story.S01E01.720p.WEB.mkv")
	parsed := library.ParseMediaView(path)
	fp := &imdbRecordingProvider{}
	r, _ := newTestResolver(t, fp)

	first := r.ResolveCached(path, parsed)
	if !first.NeedsProvider {
		t.Fatal("network provider baseline must flag NeedsProvider")
	}
	if fp.epCalls != 0 {
		t.Fatalf("provider must not run on the sync scan path, got %d", fp.epCalls)
	}

	res := r.ResolveProvider(path, parsed)
	if fp.epCalls != 1 {
		t.Fatalf("provider episode lookups = %d, want 1", fp.epCalls)
	}
	if res.Source != SourceProvider || res.EpisodeTitle != "Wrestling Shed" {
		t.Fatalf("provider result not applied: %+v", res)
	}

	// Now cached as a provider result: neither path re-queries.
	if again := r.ResolveCached(path, parsed); again.NeedsProvider {
		t.Fatal("a provider-resolved record must not be retried")
	}
	r.ResolveProvider(path, parsed)
	if fp.epCalls != 1 {
		t.Fatalf("provider re-hit after resolution: epCalls=%d", fp.epCalls)
	}
}

// TestNegativeCacheTTLRetry - a fresh parse baseline is not retried; a stale one
// (past the TTL) is; a provider result never is.
func TestNegativeCacheTTLRetry(t *testing.T) {
	path := writeStub(t, t.TempDir(), "South.Park.S27E11.720p.WEB.mkv")
	parsed := library.ParseMediaView(path)
	fp := &fakeProvider{name: "cinemeta", network: true}
	r, coll := newTestResolver(t, fp)
	mtime, size := statTimes(path)

	set := func(source, conf string, ageMS int64) {
		if err := store.SetResolvedMeta(coll, path, store.ResolvedMetaCache{
			Series: "South Park", Confidence: conf, Source: source,
			MTimeMS: mtime, Size: size, ResolvedAtMS: time.Now().UnixMilli() - ageMS,
		}); err != nil {
			t.Fatal(err)
		}
	}

	set(SourceParse, ConfidenceLow, 0) // just resolved
	if r.ResolveCached(path, parsed).NeedsProvider {
		t.Fatal("fresh parse baseline must not trigger a retry")
	}
	set(SourceParse, ConfidenceLow, negativeCacheTTL.Milliseconds()+3_600_000) // past TTL
	if !r.ResolveCached(path, parsed).NeedsProvider {
		t.Fatal("stale parse baseline past the TTL must trigger a retry")
	}
	set(SourceProvider, ConfidenceHigh, negativeCacheTTL.Milliseconds()+3_600_000)
	if r.ResolveCached(path, parsed).NeedsProvider {
		t.Fatal("a provider result must never be retried")
	}
}
