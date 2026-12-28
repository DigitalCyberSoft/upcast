package artcache

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestFetchRetryThenSucceed - a transient 429 is retried and then the image is
// stored.
func TestFetchRetryThenSucceed(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write(fakeJPEG)
	}))
	defer srv.Close()
	c := New(t.TempDir())
	c.limiter = newHostLimiter(0)
	c.sleep = func(time.Duration) {}
	url := srv.URL + "/p.jpg"
	if err := c.Fetch(url); err != nil {
		t.Fatalf("Fetch after retry: %v", err)
	}
	if _, ok := c.Read(url); !ok {
		t.Fatal("image not cached after a retried 429")
	}
	if got := atomic.LoadInt32(&n); got != 2 {
		t.Fatalf("requests = %d, want 2 (429 then 200)", got)
	}
}

// TestFetchNoRetryOn404Count - a 404 is permanent: exactly one request, nothing
// cached.
func TestFetchNoRetryOn404Count(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := New(t.TempDir())
	c.limiter = newHostLimiter(0)
	c.sleep = func(time.Duration) { t.Error("must not back off on a 404") }
	if err := c.Fetch(srv.URL + "/missing.jpg"); err == nil {
		t.Fatal("Fetch must error on 404")
	}
	if got := atomic.LoadInt32(&n); got != 1 {
		t.Fatalf("requests = %d, want 1 (no retry on 404)", got)
	}
}

// artcache_test.go exercises the on-disk cache with a LOCAL httptest server -
// there is no live-network dependency (the CI/sandbox has none). The provider
// HTTP call is stubbed by an httptest.Server that returns fixed JPEG bytes.

// fakeJPEG is a tiny stand-in image payload (the cache is byte-agnostic; it
// stores whatever the provider returns).
var fakeJPEG = []byte{0xFF, 0xD8, 0xFF, 0xE0, 'j', 'p', 'g', 0xFF, 0xD9}

func TestFetchStoresAndReads(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(fakeJPEG)
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "artcache")
	c := New(dir)
	url := srv.URL + "/poster.jpg"

	if c.Has(url) {
		t.Fatal("Has must be false before any fetch")
	}
	if _, ok := c.Read(url); ok {
		t.Fatal("Read must miss before any fetch")
	}

	if err := c.Fetch(url); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !c.Has(url) {
		t.Fatal("Has must be true after a successful fetch")
	}
	got, ok := c.Read(url)
	if !ok {
		t.Fatal("Read must hit after a successful fetch")
	}
	if string(got) != string(fakeJPEG) {
		t.Fatalf("cached bytes = %v, want %v", got, fakeJPEG)
	}
	// The file lands at the content-addressed path.
	if _, err := os.Stat(c.PathFor(url)); err != nil {
		t.Fatalf("expected cache file at %s: %v", c.PathFor(url), err)
	}

	// A second Fetch is a no-op (cache hit): the origin is not hit again.
	if err := c.Fetch(url); err != nil {
		t.Fatalf("second Fetch: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("origin hits = %d, want 1 (second fetch served from disk)", n)
	}
}

func TestFetchEmptyURLNoop(t *testing.T) {
	c := New(t.TempDir())
	if err := c.Fetch(""); err != nil {
		t.Fatalf("Fetch(\"\") must be a no-op, got %v", err)
	}
	if c.Has("") {
		t.Fatal("Has(\"\") must be false")
	}
	if _, ok := c.Read(""); ok {
		t.Fatal("Read(\"\") must miss")
	}
}

func TestFetchNon200NotCached(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := New(t.TempDir())
	url := srv.URL + "/missing.jpg"
	if err := c.Fetch(url); err == nil {
		t.Fatal("Fetch must return an error for a non-200 response")
	}
	if c.Has(url) {
		t.Fatal("a failed fetch must not leave a cache file")
	}
	if _, ok := c.Read(url); ok {
		t.Fatal("a failed fetch must not be readable")
	}
}

// TestFetchUnreachableGraceful proves the offline posture: a fetch to a dead
// address returns an error (for logging) and caches nothing - the caller keeps
// its thumbnail/letter fallback.
func TestFetchUnreachableGraceful(t *testing.T) {
	c := New(t.TempDir())
	// 127.0.0.1:0 is never listening; the client fails fast.
	url := "http://127.0.0.1:0/poster.jpg"
	if err := c.Fetch(url); err == nil {
		t.Fatal("Fetch to an unreachable host must error")
	}
	if c.Has(url) {
		t.Fatal("nothing must be cached for an unreachable host")
	}
}

// TestFetchConcurrentSingleFlight proves a burst of concurrent fetches of one
// URL downloads it once (a whole series sharing a poster).
func TestFetchConcurrentSingleFlight(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write(fakeJPEG)
	}))
	defer srv.Close()

	c := New(t.TempDir())
	url := srv.URL + "/shared.jpg"
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = c.Fetch(url)
		}()
	}
	wg.Wait()
	if !c.Has(url) {
		t.Fatal("art must be cached after the burst")
	}
	// Single-flight keeps the origin hits low (1 in practice; allow a small
	// race window but never the full fan-out).
	if n := atomic.LoadInt32(&hits); n < 1 || n > 3 {
		t.Fatalf("origin hits = %d, want ~1 (single-flight), never 16", n)
	}
}
