package titles

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// fakeCache is an in-memory Cache for tests (no store, no network).
type fakeCache struct {
	mu sync.Mutex
	m  map[string]string
}

func newFakeCache() *fakeCache { return &fakeCache{m: map[string]string{}} }

func key(series string, season, episode int) string {
	return series + "|" + itoa(season) + "|" + itoa(episode)
}

func (c *fakeCache) Get(series string, season, episode int) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.m[key(series, season, episode)]
	return t, ok
}

func (c *fakeCache) Set(series string, season, episode int, title string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[key(series, season, episode)] = title
}

func (c *fakeCache) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// stubRoundTripper answers canned TMDB JSON for a recorded set of paths; it
// counts requests so tests can assert cache behavior.
type stubRoundTripper struct {
	mu     sync.Mutex
	calls  map[string]int
	body   map[string]string
	status map[string]int
}

func (s *stubRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The API base lives at /3; key fixtures by the endpoint path alone.
	key := strings.TrimPrefix(req.URL.Path, "/3")
	s.calls[key]++
	if code, ok := s.status[key]; ok {
		return &http.Response{StatusCode: code, Body: http.NoBody, Header: http.Header{}}, nil
	}
	body, ok := s.body[key]
	if !ok {
		return &http.Response{StatusCode: 404, Body: http.NoBody, Header: http.Header{}}, nil
	}
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": {"application/json"}},
	}, nil
}

func (s *stubRoundTripper) called(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[path]
}

func newStub() *stubRoundTripper {
	return &stubRoundTripper{calls: map[string]int{}, body: map[string]string{}, status: map[string]int{}}
}

func newTestProvider(stub *stubRoundTripper) *TMDBProvider {
	return &TMDBProvider{
		apiKey: "test-key",
		cache:  newFakeCache(),
		client: &http.Client{Transport: stub},
	}
}

// NoopProvider: without an API key the provider must never touch a network.
func TestNewProviderWithoutKeyIsNoop(t *testing.T) {
	p := NewProvider("", newFakeCache())
	if _, ok := p.(NoopProvider); !ok {
		t.Fatalf("NewProvider(\"\") = %T, want NoopProvider", p)
	}
	if title, ok := p.Resolve(context.Background(), "Severance", 2, 1); ok || title != "" {
		t.Errorf("NoopProvider.Resolve = (%q, %v), want (\"\", false)", title, ok)
	}
}

// Happy path: search finds the series, the episode endpoint returns the name,
// and the title is cached (a second resolve never re-hits the network).
func TestTMDBResolveAndCacheHit(t *testing.T) {
	stub := newStub()
	stub.body["/search/tv"] = `{"results":[{"id":1234,"name":"Severance"}]}`
	stub.body["/tv/1234/season/2/episode/1"] = `{"name":"Hello, Ms. Cobel","season_number":2}`
	cache := newFakeCache()
	p := newTestProvider(stub)
	p.cache = cache // share the cache under test

	title, ok := p.Resolve(context.Background(), "Severance", 2, 1)
	if !ok || title != "Hello, Ms. Cobel" {
		t.Fatalf("first Resolve = (%q, %v), want (\"Hello, Ms. Cobel\", true)", title, ok)
	}
	if stub.called("/search/tv") != 1 || stub.called("/tv/1234/season/2/episode/1") != 1 {
		t.Fatalf("first resolve should hit both endpoints once, got search=%d episode=%d",
			stub.called("/search/tv"), stub.called("/tv/1234/season/2/episode/1"))
	}
	if cache.count() != 1 {
		t.Fatalf("cache should hold one entry after a hit, got %d", cache.count())
	}

	// Second resolve (same series+episode): pure cache hit, no network.
	title, ok = p.Resolve(context.Background(), "Severance", 2, 1)
	if !ok || title != "Hello, Ms. Cobel" {
		t.Fatalf("cached Resolve = (%q, %v), want the cached title", title, ok)
	}
	if stub.called("/search/tv") != 1 || stub.called("/tv/1234/season/2/episode/1") != 1 {
		t.Fatalf("cache hit must not re-call TMDB, got search=%d episode=%d",
			stub.called("/search/tv"), stub.called("/tv/1234/season/2/episode/1"))
	}
}

// The cache key is the NORMALIZED series name, so a series in two spellings
// resolves (and caches) once.
func TestTMDBResolveNormalizesCacheKey(t *testing.T) {
	stub := newStub()
	stub.body["/search/tv"] = `{"results":[{"id":7,"name":"The 100"}]}`
	stub.body["/tv/7/season/1/episode/1"] = `{"name":"Pilot"}`
	p := newTestProvider(stub)

	if _, ok := p.Resolve(context.Background(), "The 100", 1, 1); !ok {
		t.Fatal("first resolve failed")
	}
	// "100" normalizes to the same key as "The 100" → cache hit, no network.
	if _, ok := p.Resolve(context.Background(), "100", 1, 1); !ok {
		t.Fatal("second resolve failed")
	}
	if stub.called("/search/tv") != 1 {
		t.Fatalf("normalized cache key should dedupe lookups, search called %d times", stub.called("/search/tv"))
	}
}

// Rate limit: the request is retried once after a 429 and succeeds on the
// second attempt.
func TestTMDBRetriesRateLimit(t *testing.T) {
	inner := newStub()
	inner.body["/search/tv"] = `{"results":[{"id":1,"name":"S"}]}`
	inner.body["/tv/1/season/1/episode/1"] = `{"name":"One"}`
	flaky := &flakyTransport{inner: inner, flake: "/search/tv"}
	p := &TMDBProvider{apiKey: "k", cache: newFakeCache(), client: &http.Client{Transport: flaky}}

	title, ok := p.Resolve(context.Background(), "S", 1, 1)
	if !ok || title != "One" {
		t.Fatalf("Resolve after 429 retry = (%q, %v), want (\"One\", true)", title, ok)
	}
	if flaky.seen429 != 1 {
		t.Fatalf("expected exactly one 429, got %d", flaky.seen429)
	}
}

// flakyTransport 429s the first request to flake, then passes through.
type flakyTransport struct {
	inner   *stubRoundTripper
	flake   string
	seen429 int
}

func (f *flakyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// The API base lives at /3; the flake path is the endpoint path alone.
	if f.flake != "" && strings.TrimPrefix(req.URL.Path, "/3") == f.flake && f.seen429 == 0 {
		f.seen429++
		return &http.Response{StatusCode: 429, Body: http.NoBody, Header: http.Header{}}, nil
	}
	return f.inner.RoundTrip(req)
}

// Failure paths degrade to a miss: unknown series, HTTP error, missing name.
func TestTMDBFailuresAreMisses(t *testing.T) {
	stub := newStub()
	stub.body["/search/tv"] = `{"results":[]}`
	p := newTestProvider(stub)
	if _, ok := p.Resolve(context.Background(), "No Such Series", 1, 1); ok {
		t.Fatal("empty search results must be a miss")
	}

	stub.body["/search/tv"] = `{"results":[{"id":5,"name":"S"}]}`
	stub.status["/tv/5/season/1/episode/1"] = 500
	if _, ok := p.Resolve(context.Background(), "S", 1, 1); ok {
		t.Fatal("HTTP 500 on the episode call must be a miss")
	}

	stub.body["/search/tv"] = `{"results":[{"id":6,"name":"S"}]}`
	stub.body["/tv/6/season/1/episode/1"] = `{"name":""}`
	if _, ok := p.Resolve(context.Background(), "S", 1, 1); ok {
		t.Fatal("empty episode name must be a miss")
	}

	// A miss is never cached.
	if stub.called("/search/tv") != 3 {
		t.Fatalf("expected 3 search calls, got %d", stub.called("/search/tv"))
	}
}
