package metadata

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// slowProvider is a network provider that answers once it is let go.
type slowProvider struct{ release chan struct{} }

func (p *slowProvider) Name() string                     { return "cinemeta" }
func (p *slowProvider) Network() bool                    { return true }
func (p *slowProvider) MovieHash(string) (string, error) { return "", ErrNoMatch }
func (p *slowProvider) MatchMovie(MovieQuery) (MovieMatch, error) {
	return MovieMatch{}, ErrNoMatch
}
func (p *slowProvider) MatchEpisode(q EpisodeQuery) (EpisodeMatch, error) {
	<-p.release
	return EpisodeMatch{Series: "Harry Potter", Season: q.Season, Episode: q.Episode, EpisodeTitle: "The Letters", ID: "tt13918446", Description: "Letters arrive."}, nil
}

func (f *enrichFixture) waitFor(path, field, want string) store.Doc {
	f.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		d, ok := f.findDoc(path)
		if ok && d.GetString(field) == want {
			return d
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("%s of %s = %q, want %q", field, path, d.GetString(field), want)
		}
	}
}

// A lookup answers long after the file's entry was built. The entry gets the answer
// where it stands: nothing the library recorded about the file is lost.
func TestLookupReachesTheStoredEntry(t *testing.T) {
	f := newEnrichFixture(t)
	prov := &slowProvider{release: make(chan struct{})}
	f.library.SetEnricher(NewEnrichmentResolver(NewResolver(f.store.Collection("resolved-meta-test"), prov)))
	path := f.writeFile("harrypotter.S01E02.720p.WEB.mkv")
	f.scan()
	before, ok := f.findDoc(path)
	if !ok || before.GetString("source") == SourceProvider {
		t.Fatalf("entry before the lookup answered: ok=%v %v", ok, before)
	}
	if _, err := f.store.Library().PatchByPath(path, store.Doc{"broken": "incomplete"}); err != nil {
		t.Fatal(err)
	}
	close(prov.release)
	d := f.waitFor(path, "title", "The Letters")
	if d.GetString("series") != "Harry Potter" || d.GetString("description") != "Letters arrive." || d.GetString("source") != SourceProvider {
		t.Errorf("entry after the lookup: %v", d)
	}
	if d.GetString("broken") != "incomplete" || d["dateAdded"] == nil || d["dateAdded"] != before["dateAdded"] {
		t.Errorf("the file's own record was not kept: broken=%v dateAdded=%v, was %v", d["broken"], d["dateAdded"], before["dateAdded"])
	}
}

// Entries stored by an earlier version, one without its looked-up name and one read
// as a movie from a name the scraper did not know, are put right when the server
// starts, and stay as they are on the start after.
func TestStoredEntriesAreBroughtUpToDate(t *testing.T) {
	f := newEnrichFixture(t)
	known := f.writeFile("Harry.Potter.S01E01.720p.WEB.mkv")
	terse := f.writeFile("afo-harrypotter-0102-720-web.mkv")
	f.scan()
	lib, coll := f.store.Library(), f.store.Collection("resolved-meta-test")
	if err := lib.UpdateByPath(terse, store.Doc{"type": "movie", "series": "Harrypotter 0102", "path": terse, "broken": "empty"}); err != nil {
		t.Fatal(err)
	}
	was, _ := f.findDoc(terse)
	resolver := NewResolver(coll, &imdbRecordingProvider{})
	resolver.ResolveProvider(known, library.ParseMediaView(known)) // "Boat Story", as this fake answers everything

	f.library.SetEnricher(NewEnrichmentResolver(resolver))
	f.waitFor(terse, "type", "show")
	d := f.waitFor(terse, "season", "01")
	if d.GetString("broken") != "empty" || d["dateAdded"] != was["dateAdded"] {
		t.Errorf("the file's own record was not kept: %v, was %v", d, was)
	}
	if n, _ := lib.GetLibraryList(); len(n) != 2 {
		t.Errorf("%d entries for 2 files", len(n))
	}
}

// A search lists what is popular first, which need not be what was asked for.
func TestCinemetaPrefersTheExactName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/catalog/series/top/search="):
			w.Write([]byte(`{"metas":[{"imdb_id":"tt32374361","name":"Harry Potter: Wizards of Baking"},{"imdb_id":"tt13918446","name":"Harry Potter"}]}`)) //nolint:errcheck
		case r.URL.Path == "/meta/series/tt13918446.json":
			w.Write([]byte(`{"meta":{"imdb_id":"tt13918446","name":"Harry Potter","videos":[{"season":1,"number":2,"title":"Two"}]}}`)) //nolint:errcheck
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	m, err := newTestCinemeta(srv).MatchEpisode(EpisodeQuery{Series: "Harrypotter", Season: "01", Episode: "02"})
	if err != nil || m.ID != "tt13918446" || m.EpisodeTitle != "Two" {
		t.Fatalf("match = %+v, %v", m, err)
	}
}

// An unresolved name that is read differently than when it was cached is looked up
// again at once, not when its negative-cache time is over.
func TestNameReadDifferentlyIsLookedUpAgain(t *testing.T) {
	path := writeStub(t, t.TempDir(), "afo-harrypotter-0102-720-web.mkv")
	r, coll := newTestResolver(t, &fakeProvider{name: "cinemeta", network: true})
	mtime, size := statTimes(path)
	rec := store.ResolvedMetaCache{Series: "Harrypotter 0102", Confidence: ConfidenceLow, Source: SourceParse, MTimeMS: mtime, Size: size, ResolvedAtMS: time.Now().UnixMilli()}
	if err := store.SetResolvedMeta(coll, path, rec); err != nil {
		t.Fatal(err)
	}
	res := r.ResolveCached(path, library.ParseMediaView(path))
	if !res.NeedsProvider || res.Resolved.Series != "Harrypotter" || res.Resolved.Season != "01" {
		t.Fatalf("got %+v", res)
	}
}

// catalogProvider answers by identity, or by name when it knows a show or movie of
// exactly that name.
type catalogProvider struct {
	names map[string]string // id: name
	years map[string]string // id: year
}

func (p *catalogProvider) Name() string                     { return "cinemeta" }
func (p *catalogProvider) Network() bool                    { return true }
func (p *catalogProvider) MovieHash(string) (string, error) { return "", ErrNoMatch }
func (p *catalogProvider) find(id, name string) string {
	for k, n := range p.names {
		if id == "" && NormalizeKey(n) == NormalizeKey(name) {
			return k
		}
	}
	return id
}
func (p *catalogProvider) MatchMovie(q MovieQuery) (MovieMatch, error) {
	id := p.find(q.IMDb, q.Title)
	return MovieMatch{Title: p.names[id], Year: p.years[id], ID: id}, nil
}
func (p *catalogProvider) MatchEpisode(q EpisodeQuery) (EpisodeMatch, error) {
	id := p.find(q.IMDb, q.Series)
	return EpisodeMatch{Series: p.names[id], Season: q.Season, Episode: q.Episode, ID: id}, nil
}

// An identity from a file's hash that goes by another name than the file is believed
// only when nothing is called what the file is and, for a movie, the year agrees.
func TestWrongIdentityGivesWayToTheName(t *testing.T) {
	prov := &catalogProvider{
		names: map[string]string{"tt0000001": "Rivals", "tt0000002": "Secret World of Sound", "tt0000003": "Blade Runner 2099", "tt0000004": "Home", "tt0000005": "The Covenant"},
		years: map[string]string{"tt0000004": "2009", "tt0000005": "2023"},
	}
	for _, c := range []struct{ file, hash, want string }{
		{"Rivals.2024.S01E02.720p.WEBRip.mkv", "tt0000002", "Rivals"},
		{"Blade.Runner.S01E03.720p.WEBRip.mkv", "tt0000003", "Blade Runner 2099"},
		{"Still.Processing.720p.WEBRip.x264.mkv", "tt0000004", "Still Processing"},
		{"Guy.Ritchies.The.Covenant.2023.720p.WEBRip.x264.mkv", "tt0000005", "The Covenant"},
	} {
		path := writeStub(t, t.TempDir(), c.file)
		parsed := library.ParseMediaView(path)
		r, _ := newTestResolver(t, prov)
		r.SetHashIdentifier(&fakeHasher{id: HashIdentity{SeriesIMDB: c.hash, MovieIMDB: c.hash}, ok: true})
		if res := r.ResolveProvider(path, parsed); res.Series != c.want {
			t.Errorf("%s: %q, want %q", c.file, res.Series, c.want)
		}
	}
}

// The same wrong answers already in the cache are checked once more, and a file with
// no answer of its own goes by what the rest of its season was matched to.
func TestCachedAnswersAreCheckedOnce(t *testing.T) {
	dir := t.TempDir()
	prov := &catalogProvider{names: map[string]string{"tt0000001": "Rivals", "tt0000002": "Secret World of Sound", "tt0000003": "Blade Runner 2099"}}
	r, coll := newTestResolver(t, prov)
	put := func(name, series, id string) string {
		path := writeStub(t, dir, name)
		mtime, size := statTimes(path)
		if err := store.SetResolvedMeta(coll, path, store.ResolvedMetaCache{Series: series, Season: "01", Confidence: ConfidenceHigh, Source: SourceProvider, IDs: map[string]string{"cinemeta": id}, MTimeMS: mtime, Size: size}); err != nil {
			t.Fatal(err)
		}
		return path
	}
	wrong := put("Rivals.2024.S01E02.mkv", "Secret World of Sound", "tt0000002")
	right := put("Blade.Runner.S01E03.mkv", "Blade Runner 2099", "tt0000003")
	none := writeStub(t, dir, "Blade.Runner.S01E06.mkv")
	for path, want := range map[string]string{wrong: "Rivals", right: "Blade Runner 2099", none: "Blade Runner 2099"} {
		parsed := library.ParseMediaView(path)
		if first := r.ResolveCached(path, parsed); !first.NeedsProvider || first.Resolved.Source != SourceParse {
			t.Errorf("%s: %+v, want the name as read until it is checked", path, first)
		}
		if res := r.ResolveProvider(path, parsed); res.Series != want {
			t.Errorf("%s: %q, want %q", path, res.Series, want)
		}
		if again := r.ResolveCached(path, parsed); again.NeedsProvider || again.Resolved.Series != want {
			t.Errorf("%s the second time: %+v", path, again)
		}
	}
}

// A doubtful answer does not settle in because its file changed meanwhile.
func TestDoubtfulAnswerOfAChangedFile(t *testing.T) {
	path := writeStub(t, t.TempDir(), "Rivals.2024.S01E02.mkv")
	r, coll := newTestResolver(t, &catalogProvider{names: map[string]string{"tt0000001": "Rivals"}})
	if err := store.SetResolvedMeta(coll, path, store.ResolvedMetaCache{Series: "Secret World of Sound", Confidence: ConfidenceHigh, Source: SourceProvider, MTimeMS: 1, Size: 1}); err != nil {
		t.Fatal(err)
	}
	parsed := library.ParseMediaView(path)
	if first := r.ResolveCached(path, parsed); !first.NeedsProvider || first.Resolved.Series != "Rivals" {
		t.Errorf("%+v", first)
	}
	if res := r.ResolveProvider(path, parsed); res.Series != "Rivals" || res.Source != SourceProvider {
		t.Errorf("%+v", res)
	}
}

// A provider's placeholder does not replace the title in the file's name, and a
// lookup of a double episode's first half does not make it a single one.
func TestEnrichmentKeepsWhatTheNameKnows(t *testing.T) {
	doc := applyEnrichment(store.Doc{"type": "show", "title": "La Premiere"}, Resolved{Series: "Emily in Paris", Title: "La Premiere", EpisodeTitle: "TBA"})
	if doc.GetString("title") != "La Premiere" || doc["episodeTitle"] != nil {
		t.Errorf("placeholder: %v", doc)
	}
	doc = applyEnrichment(store.Doc{"type": "show", "title": "Bloodlines", "episodes": []interface{}{"21", "22"}}, Resolved{Series: "The Pretender", EpisodeTitle: "Bloodlines (1)", Episodes: []string{"21"}, Description: "x"})
	if eps, _ := doc["episodes"].([]interface{}); doc.GetString("title") != "Bloodlines" || len(eps) != 2 || doc.GetString("description") != "x" {
		t.Errorf("double episode: %v", doc)
	}
}
