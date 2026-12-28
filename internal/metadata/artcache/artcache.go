// Package artcache is the on-disk poster / cover-art cache (issue #105).
//
// The metadata resolver (issue #37) already resolves provider art URLs
// (TMDB poster/backdrop, keyed by role) and records them on the library doc
// and the resolved-metadata cache. This package is the missing second half:
// it downloads those images once, best-effort and off the scan path, and
// stores them on disk so the /art endpoint can serve a real poster instead of
// the ffmpeg screenshot thumbnail. It degrades gracefully - a slow, offline,
// or unconfigured provider simply leaves the cache empty and the existing
// thumbnail/letter fallback in place; it never blocks scanning and never
// errors the library.
package artcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// fetchTimeout bounds a single art download (per attempt, via a context) so
	// a hung provider CDN can never tie up a fetch worker.
	fetchTimeout = 10 * time.Second

	// maxArtBytes caps a single cached image. Real posters are ~50-300 KB;
	// the cap is a safety bound against an oversized or hostile response (a
	// larger body is discarded rather than cached truncated).
	maxArtBytes = 8 << 20 // 8 MiB

	// artMinInterval throttles outbound requests to the metahub CDN (a per-host
	// limiter, well under any published rate).
	artMinInterval = 150 * time.Millisecond

	// artMaxRetries is the number of RETRIES on a transient failure (network
	// error, HTTP 429/5xx); attempts = this + 1.
	artMaxRetries = 2

	// artBackoffBase is the first retry backoff; it doubles per retry with
	// jitter, unless a Retry-After header dictates the wait.
	artBackoffBase = 200 * time.Millisecond
)

// Cache is a content-addressed on-disk art cache. Images are keyed by a stable
// SHA-256 of their source URL and stored as JPEG under a single directory
// (conventionally <DataDir>/artcache). The zero value is not usable - call
// New. A Cache is safe for concurrent use.
type Cache struct {
	dir     string
	client  *http.Client
	limiter *hostLimiter
	// sleep performs the retry backoff wait (injectable so tests do not block).
	sleep func(time.Duration)

	mu       sync.Mutex
	inflight map[string]struct{} // de-dupes concurrent fetches of one URL
}

// New builds a cache rooted at dir. The directory is created lazily on the
// first successful fetch, so constructing a cache never touches the disk (a
// read-only / unconfigured deployment stays inert).
func New(dir string) *Cache {
	return &Cache{
		dir:      dir,
		client:   &http.Client{Timeout: fetchTimeout},
		limiter:  newHostLimiter(artMinInterval),
		sleep:    time.Sleep,
		inflight: map[string]struct{}{},
	}
}

// hostLimiter enforces a minimum spacing between outbound requests, reserving
// the next slot before sleeping so concurrent callers are spaced without
// deadlocking.
type hostLimiter struct {
	mu   sync.Mutex
	last time.Time
	min  time.Duration
}

func newHostLimiter(min time.Duration) *hostLimiter { return &hostLimiter{min: min} }

func (l *hostLimiter) wait() {
	l.mu.Lock()
	now := time.Now()
	next := now
	if !l.last.IsZero() && l.last.Add(l.min).After(now) {
		next = l.last.Add(l.min)
	}
	l.last = next
	d := next.Sub(now)
	l.mu.Unlock()
	if d > 0 {
		time.Sleep(d)
	}
}

// Dir returns the cache directory.
func (c *Cache) Dir() string { return c.dir }

// filename hashes a source URL to a stable cache filename. The URL is the
// natural dedup key: two library files that resolve to the same poster share
// one cached image.
func filename(url string) string {
	sum := sha256.Sum256([]byte(url))
	return hex.EncodeToString(sum[:]) + ".jpg"
}

// PathFor returns the on-disk path a URL's art is (or would be) cached at. The
// file may not exist yet.
func (c *Cache) PathFor(url string) string {
	return filepath.Join(c.dir, filename(url))
}

// Has reports whether the URL's art is already cached (a non-empty file).
func (c *Cache) Has(url string) bool {
	if url == "" {
		return false
	}
	st, err := os.Stat(c.PathFor(url))
	return err == nil && st.Size() > 0
}

// Read returns the cached JPEG bytes for a URL; ok is false on a cache miss.
// It performs no network I/O, so it is safe to call on the /art request path.
func (c *Cache) Read(url string) (data []byte, ok bool) {
	if url == "" {
		return nil, false
	}
	b, err := os.ReadFile(c.PathFor(url))
	if err != nil || len(b) == 0 {
		return nil, false
	}
	return b, true
}

// Fetch downloads url into the cache, best-effort and atomically. It is a
// no-op when url is empty or its art is already cached, and de-dupes
// concurrent fetches of the same URL. A returned error is for logging only -
// callers treat a failed fetch as "no poster yet" and keep the existing
// thumbnail/letter fallback. Fetch performs blocking network I/O, so callers
// on the scan path must run it from a background goroutine.
func (c *Cache) Fetch(url string) error {
	if url == "" {
		return nil
	}
	if c.Has(url) {
		return nil
	}
	// Single-flight the download so a burst of docs sharing one poster URL
	// (a whole series' episodes) downloads it once.
	c.mu.Lock()
	if _, busy := c.inflight[url]; busy {
		c.mu.Unlock()
		return nil
	}
	c.inflight[url] = struct{}{}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.inflight, url)
		c.mu.Unlock()
	}()
	// Re-check under the flag: a racing fetch may have just finished.
	if c.Has(url) {
		return nil
	}

	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return err
	}
	data, err := c.download(url)
	if err != nil {
		return err
	}
	return c.store(url, data)
}

// download fetches url with a per-attempt context timeout, the host throttle,
// and bounded retries on transient failures (network error / 429 / 5xx),
// honoring Retry-After. A 404 or other permanent status is not retried.
func (c *Cache) download(url string) ([]byte, error) {
	var lastErr error
	for attempt := 0; ; attempt++ {
		c.limiter.wait()
		data, retryable, retryAfter, err := c.try(url)
		if err == nil {
			return data, nil
		}
		lastErr = err
		if !retryable || attempt >= artMaxRetries {
			return nil, lastErr
		}
		c.sleep(artBackoff(attempt, retryAfter))
	}
}

// try performs one GET attempt. retryable reports whether a failure is
// transient (network error / 429 / 5xx). The body is read one byte past the cap
// so an oversized response is detected rather than cached truncated.
func (c *Cache) try(url string) (data []byte, retryable bool, retryAfter time.Duration, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, true, 0, err // network error / timeout: transient
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		b, rerr := io.ReadAll(io.LimitReader(resp.Body, maxArtBytes+1))
		if rerr != nil {
			return nil, true, 0, rerr // read error mid-stream: transient
		}
		return b, false, 0, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return nil, true, artRetryAfter(resp.Header.Get("Retry-After")), fmt.Errorf("artcache: GET %s: %s", url, resp.Status)
	default:
		return nil, false, 0, fmt.Errorf("artcache: GET %s: %s", url, resp.Status)
	}
}

// store atomically writes the fetched image, rejecting an empty or oversized
// body. A concurrent reader sees either no file or the whole image.
func (c *Cache) store(url string, data []byte) error {
	switch {
	case len(data) == 0:
		return fmt.Errorf("artcache: empty body for %s", url)
	case int64(len(data)) > maxArtBytes:
		return fmt.Errorf("artcache: %s exceeds %d-byte cap", url, maxArtBytes)
	}
	tmp, err := os.CreateTemp(c.dir, ".art-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil {
		os.Remove(tmpName)
		return werr
	}
	if cerr != nil {
		os.Remove(tmpName)
		return cerr
	}
	if err := os.Rename(tmpName, c.PathFor(url)); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// artBackoff is the retry wait: Retry-After when present, else an exponential
// backoff (base, 2x, 4x, ...) with up to base/2 added jitter.
func artBackoff(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return retryAfter
	}
	d := artBackoffBase << uint(attempt)
	return d + time.Duration(rand.Int63n(int64(artBackoffBase/2)+1))
}

// artRetryAfter parses a Retry-After delta-seconds header, or 0 when absent.
func artRetryAfter(h string) time.Duration {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	if n, err := strconv.Atoi(h); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return 0
}
