package metadata

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cinemeta_test.go exercises the keyless Cinemeta + metahub provider against a
// recorded mock server (no live network in CI): the IMDb-exact path (skip the
// name search), the name-search fallback, graceful no-match, HTML stripping,
// the in-memory per-series/imdb cache, the metahub URL shapes, and that the
// rate limiter never deadlocks.

// newTestCinemeta points the provider at srv and disables the rate limiter so
// tests run fast.
func newTestCinemeta(srv *httptest.Server) *Cinemeta {
	c := newCinemeta(srv.URL)
	c.limiter = newMinIntervalLimiter(0)
	return c
}

func TestCinemetaMatchEpisodeByIMDb(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if !strings.Contains(r.URL.Path, "/meta/series/tt10062652.json") {
			t.Errorf("unexpected path %q (imdb should skip the search)", r.URL.Path)
		}
		w.Write([]byte(`{"meta":{"imdb_id":"tt10062652","name":"COBRA","year":"2020","description":"<p>A national crisis.</p>","videos":[{"season":1,"episode":1,"name":"Episode 1","overview":"The lights go out.","thumbnail":"https://episodes.metahub.space/tt10062652/1/1/w780.jpg"}]}}`))
	}))
	defer srv.Close()

	c := newTestCinemeta(srv)
	m, err := c.MatchEpisode(EpisodeQuery{Series: "Cobra", Season: "1", Episode: "1", IMDb: "tt10062652"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Series != "COBRA" || m.EpisodeTitle != "Episode 1" || m.ID != "tt10062652" {
		t.Fatalf("match = %+v", m)
	}
	if m.Description != "The lights go out." {
		t.Fatalf("description = %q, want episode overview", m.Description)
	}
	// The episode tile poster is the per-episode still, distinct from the series
	// poster (which stays available under seriesPoster).
	if m.Art["poster"] != "https://episodes.metahub.space/tt10062652/1/1/w780.jpg" {
		t.Fatalf("poster = %q, want the episode still", m.Art["poster"])
	}
	if m.Art["seriesPoster"] != "https://images.metahub.space/poster/medium/tt10062652/img" {
		t.Fatalf("seriesPoster = %q", m.Art["seriesPoster"])
	}
	if m.Art["backdrop"] != "https://images.metahub.space/background/medium/tt10062652/img" {
		t.Fatalf("backdrop = %q, want the series backdrop", m.Art["backdrop"])
	}
	if m.Art["poster"] == m.Art["seriesPoster"] {
		t.Fatalf("episode still and series poster must differ")
	}
	if len(paths) != 1 {
		t.Fatalf("http calls = %v, want a single meta fetch (no catalog search)", paths)
	}
}

// TestCinemetaEpisodeStillFallback - an episode Cinemeta lists WITHOUT a
// thumbnail (no still) falls the tile poster back to the series poster.
func TestCinemetaEpisodeStillFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"meta":{"imdb_id":"tt10062652","name":"COBRA","videos":[{"season":1,"episode":2,"name":"Episode 2"}]}}`))
	}))
	defer srv.Close()

	c := newTestCinemeta(srv)
	m, err := c.MatchEpisode(EpisodeQuery{Series: "Cobra", Season: "1", Episode: "2", IMDb: "tt10062652"})
	if err != nil {
		t.Fatal(err)
	}
	want := "https://images.metahub.space/poster/medium/tt10062652/img"
	if m.Art["poster"] != want {
		t.Fatalf("poster = %q, want the series poster fallback", m.Art["poster"])
	}
	if m.Art["seriesPoster"] != want {
		t.Fatalf("seriesPoster = %q", m.Art["seriesPoster"])
	}
}

func TestCinemetaMatchEpisodeByName(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch {
		case strings.HasPrefix(r.URL.Path, "/catalog/series/top/search="):
			w.Write([]byte(`{"metas":[{"imdb_id":"tt13315664","name":"Landman"}]}`))
		case r.URL.Path == "/meta/series/tt13315664.json":
			w.Write([]byte(`{"meta":{"imdb_id":"tt13315664","name":"Landman","year":"2024","videos":[{"season":1,"number":2,"title":"Ep Two"}]}}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := newTestCinemeta(srv)
	m, err := c.MatchEpisode(EpisodeQuery{Series: "Landman", Season: "1", Episode: "2"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Series != "Landman" || m.EpisodeTitle != "Ep Two" || m.ID != "tt13315664" {
		t.Fatalf("match = %+v", m)
	}
	if len(paths) != 2 {
		t.Fatalf("http calls = %v, want catalog search + meta", paths)
	}
}

func TestCinemetaMatchEpisodeNoMatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/catalog/") {
			w.Write([]byte(`{"metas":[]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := newTestCinemeta(srv)
	m, err := c.MatchEpisode(EpisodeQuery{Series: "Nonexistent Zzz", Season: "1", Episode: "1"})
	if err != nil {
		t.Fatalf("no-match must not error, got %v", err)
	}
	if m.Series != "" || m.ID != "" || len(m.Art) != 0 {
		t.Fatalf("no-match should be empty, got %+v", m)
	}
}

func TestCinemetaMatchMovie(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/catalog/movie/top/search="):
			w.Write([]byte(`{"metas":[{"imdb_id":"tt0133093","name":"The Matrix"}]}`))
		case r.URL.Path == "/meta/movie/tt0133093.json":
			w.Write([]byte(`{"meta":{"imdb_id":"tt0133093","name":"The Matrix","year":"1999","description":"A hacker learns the truth."}}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := newTestCinemeta(srv)
	m, err := c.MatchMovie(MovieQuery{Title: "The Matrix", Year: "1998"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Title != "The Matrix" || m.Year != "1999" || m.ID != "tt0133093" {
		t.Fatalf("match = %+v", m)
	}
	if m.Description != "A hacker learns the truth." {
		t.Fatalf("description = %q", m.Description)
	}
	if m.Art["poster"] != "https://images.metahub.space/poster/medium/tt0133093/img" ||
		m.Art["backdrop"] != "https://images.metahub.space/background/medium/tt0133093/img" {
		t.Fatalf("art = %v", m.Art)
	}
}

// TestCinemetaSeriesCacheDedup - a second episode of the same series (by imdb)
// reuses the cached meta without a second HTTP call.
func TestCinemetaSeriesCacheDedup(t *testing.T) {
	var metaCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/meta/series/") {
			metaCalls++
		}
		w.Write([]byte(`{"meta":{"imdb_id":"tt10062652","name":"COBRA","videos":[{"season":1,"episode":1,"name":"One"},{"season":1,"episode":2,"name":"Two"}]}}`))
	}))
	defer srv.Close()

	c := newTestCinemeta(srv)
	if _, err := c.MatchEpisode(EpisodeQuery{Series: "Cobra", Season: "1", Episode: "1", IMDb: "tt10062652"}); err != nil {
		t.Fatal(err)
	}
	m2, err := c.MatchEpisode(EpisodeQuery{Series: "Cobra", Season: "1", Episode: "2", IMDb: "tt10062652"})
	if err != nil {
		t.Fatal(err)
	}
	if m2.EpisodeTitle != "Two" {
		t.Fatalf("second episode title = %q", m2.EpisodeTitle)
	}
	if metaCalls != 1 {
		t.Fatalf("meta fetched %d times, want 1 (series cache)", metaCalls)
	}
}

func TestCinemetaMetahubURLsAndNormalize(t *testing.T) {
	if got := normalizeIMDb("10062652"); got != "tt10062652" {
		t.Fatalf("normalizeIMDb(bare 8-digit) = %q", got)
	}
	if got := normalizeIMDb("68646"); got != "tt0068646" {
		t.Fatalf("normalizeIMDb(short) = %q, want zero-padded", got)
	}
	if got := normalizeIMDb("tt0133093"); got != "tt0133093" {
		t.Fatalf("normalizeIMDb(tt-prefixed) = %q", got)
	}
	if got := normalizeIMDb("n/a"); got != "" {
		t.Fatalf("normalizeIMDb(non-numeric) = %q, want empty", got)
	}
	if got := normalizeIMDb("0"); got != "" {
		t.Fatalf("normalizeIMDb(all-zero sentinel) = %q, want empty", got)
	}
	if got := metahubEpisodeStill("tt1", "01", "07"); got != "https://episodes.metahub.space/tt1/1/7/w780.jpg" {
		t.Fatalf("episode still = %q (should strip zero-pad)", got)
	}
	if got := metahubEpisodeStill("tt1", "", ""); got != "" {
		t.Fatalf("episode still with no numbers = %q, want empty", got)
	}
}

func TestStripHTML(t *testing.T) {
	got := stripHTML("<p>Hello &amp; <b>welcome</b>.</p>")
	if got != "Hello & welcome." {
		t.Fatalf("stripHTML = %q", got)
	}
	if stripHTML("") != "" {
		t.Fatal("stripHTML(empty) must be empty")
	}
}

// TestCinemetaRetryThenSucceed - a transient 429 is retried and then succeeds.
func TestCinemetaRetryThenSucceed(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(`{"metas":[{"imdb_id":"tt13315664","name":"Landman"}]}`))
	}))
	defer srv.Close()
	c := newTestCinemeta(srv)
	c.sleep = func(time.Duration) {}
	if id := c.searchIMDB("series", "Landman"); id != "tt13315664" {
		t.Fatalf("imdb = %q, want tt13315664 after retry", id)
	}
	if got := atomic.LoadInt32(&n); got != 2 {
		t.Fatalf("requests = %d, want 2 (one 429 then one 200)", got)
	}
}

// TestCinemetaNoRetryOn404 - a 404 is a permanent no-result: no retry, and it
// is cached so a repeat lookup makes no new request.
func TestCinemetaNoRetryOn404(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := newTestCinemeta(srv)
	c.sleep = func(time.Duration) { t.Error("must not back off on a 404") }
	if id := c.searchIMDB("movie", "Zzz Nothing"); id != "" {
		t.Fatalf("imdb = %q, want empty", id)
	}
	c.searchIMDB("movie", "Zzz Nothing") // served from the negative cache
	if got := atomic.LoadInt32(&n); got != 1 {
		t.Fatalf("requests = %d, want 1 (404 cached, no retry)", got)
	}
}

// TestCinemetaTransientNotNegativelyCached - an exhausted transient failure
// (persistent 5xx) is NOT cached, so a later call retries instead of returning
// a poisoned negative.
func TestCinemetaTransientNotNegativelyCached(t *testing.T) {
	var n, fail int32 = 0, 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		if atomic.LoadInt32(&fail) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"metas":[{"imdb_id":"tt10062652","name":"COBRA"}]}`))
	}))
	defer srv.Close()
	c := newTestCinemeta(srv)
	c.sleep = func(time.Duration) {}

	if id := c.searchIMDB("series", "Cobra"); id != "" {
		t.Fatalf("imdb = %q, want empty on 5xx", id)
	}
	if got := atomic.LoadInt32(&n); got != int32(cinemetaMaxRetries+1) {
		t.Fatalf("requests = %d, want %d (1 + retries)", got, cinemetaMaxRetries+1)
	}
	// Service recovers; the later call must retry, not return a poisoned negative.
	atomic.StoreInt32(&fail, 0)
	if id := c.searchIMDB("series", "Cobra"); id != "tt10062652" {
		t.Fatalf("imdb = %q, want tt10062652 after recovery (transient not cached)", id)
	}
}

// TestMinIntervalLimiterNoDeadlock - many concurrent waiters with a tiny
// interval all complete (the limiter reserves outside the lock).
func TestMinIntervalLimiterNoDeadlock(t *testing.T) {
	l := newMinIntervalLimiter(time.Millisecond)
	var wg sync.WaitGroup
	done := make(chan struct{})
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); l.wait() }()
	}
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("rate limiter deadlocked")
	}
}
