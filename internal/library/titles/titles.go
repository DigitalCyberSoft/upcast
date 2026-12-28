// Package titles resolves human-readable episode titles for library show
// docs (issue #35). A file name seldom has them, so they are looked up - opt-in ONLY, when a TMDB API key is
// configured - keyed by the series + season/episode numbers the name reader
// extracts reliably. With no key the NoopProvider is used and the
// library makes zero outbound calls (the localhost-default posture of
// issues #32/#39/#41).
//
// Resolved titles are cached (see the Cache interface; the server wires a
// store-backed cache) so a series is looked up once across scans and
// restarts. Every failure - network, rate limit, missing fields - degrades
// to a cache miss and the UI falls back to the sanitized title or a clean
// "Episode NN".
package titles

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// EpisodeTitleProvider resolves the display title of one episode.
type EpisodeTitleProvider interface {
	// Resolve returns the episode's title and true, or ("", false) when the
	// title is unknown (never an error: enrichment degrades silently).
	Resolve(ctx context.Context, series string, season, episode int) (string, bool)
}

// Cache persists resolved titles keyed by the normalized series name plus
// season and episode numbers.
type Cache interface {
	Get(series string, season, episode int) (string, bool)
	Set(series string, season, episode int, title string)
}

// NoopProvider resolves nothing: the provider used when no TMDB API key is
// configured, so a stock localhost install performs zero outbound calls
// (issues #32/#39/#41 posture).
type NoopProvider struct{}

// Resolve implements EpisodeTitleProvider.
func (NoopProvider) Resolve(context.Context, string, int, int) (string, bool) {
	return "", false
}

// NewProvider returns the configured provider: NoopProvider without an API
// key, otherwise a TMDB-backed provider over cache. The returned provider is
// safe for concurrent use (TMDB lookups are serialized on the HTTP client,
// which is concurrency-safe; the cache is store-backed and locked).
func NewProvider(apiKey string, cache Cache) EpisodeTitleProvider {
	if strings.TrimSpace(apiKey) == "" {
		return NoopProvider{}
	}
	return &TMDBProvider{
		apiKey: strings.TrimSpace(apiKey),
		cache:  cache,
		client: &http.Client{Timeout: tmdbTimeout},
	}
}

const tmdbBaseURL = "https://api.themoviedb.org/3"

// tmdbTimeout bounds a single provider HTTP request (search or episode).
const tmdbTimeout = 10 * time.Second

// retryBackoff is the pause before retrying a rate-limited (429) request.
const retryBackoff = time.Second

// TMDBProvider resolves episode titles from The Movie Database v3 API:
// /search/tv for the series id, then /tv/{id}/season/{s}/episode/{e} for the
// episode name. client is injectable for tests (stubbed transport; network is
// never touched in tests).
type TMDBProvider struct {
	apiKey string
	cache  Cache
	client *http.Client
}

// Resolve consults the cache first, then the TMDB API. Any failure returns
// false so enrichment can never block or break playback.
func (p *TMDBProvider) Resolve(ctx context.Context, series string, season, episode int) (string, bool) {
	if p.cache != nil {
		if t, ok := p.cache.Get(normalizeKey(series), season, episode); ok {
			return t, true
		}
	}
	t, ok := p.lookup(ctx, series, season, episode)
	if ok && p.cache != nil {
		p.cache.Set(normalizeKey(series), season, episode, t)
	}
	return t, ok
}

// lookup performs the two-step TMDB lookup. On a 429 the request is retried
// once after retryBackoff; every other failure is a plain miss.
func (p *TMDBProvider) lookup(ctx context.Context, series string, season, episode int) (string, bool) {
	id, ok := p.searchSeries(ctx, series)
	if !ok {
		return "", false
	}
	name, ok := p.episodeName(ctx, id, season, episode)
	if !ok {
		return "", false
	}
	return name, true
}

// searchSeries resolves the series' TMDB id via /search/tv (first result).
func (p *TMDBProvider) searchSeries(ctx context.Context, series string) (int, bool) {
	q := url.Values{}
	q.Set("api_key", p.apiKey)
	q.Set("query", series)
	var out struct {
		Results []struct {
			ID int `json:"id"`
		} `json:"results"`
	}
	if err := p.get(ctx, "/search/tv?"+q.Encode(), &out); err != nil {
		return 0, false
	}
	if len(out.Results) == 0 {
		return 0, false
	}
	return out.Results[0].ID, true
}

// episodeName fetches the episode's display name.
func (p *TMDBProvider) episodeName(ctx context.Context, id, season, episode int) (string, bool) {
	q := url.Values{}
	q.Set("api_key", p.apiKey)
	var out struct {
		Name string `json:"name"`
	}
	path := fmt.Sprintf("/tv/%d/season/%d/episode/%d?%s", id, season, episode, q.Encode())
	if err := p.get(ctx, path, &out); err != nil {
		return "", false
	}
	return out.Name, out.Name != ""
}

// get performs one GET with a single retry on 429 and decodes the JSON body.
func (p *TMDBProvider) get(ctx context.Context, path string, out interface{}) error {
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, tmdbBaseURL+path, nil)
		if err != nil {
			return err
		}
		resp, err := p.client.Do(req)
		if err != nil {
			return err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			select {
			case <-time.After(retryBackoff):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("tmdb: HTTP %d", resp.StatusCode)
		}
		return json.Unmarshal(body, out)
	}
	return fmt.Errorf("tmdb: rate limited")
}

// normalizeKey mirrors library.normalizeName (the store-side canonical series
// key) so the cache dedupes "South Park" / "south.park" / "The 100" / "100"
// style variants across folders. Kept here (not shared with the library
// package) to avoid an import cycle: internal/library imports titles.
func normalizeKey(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	t = strings.ReplaceAll(t, "&", "and")
	t = strings.TrimPrefix(t, "the ")
	if strings.HasSuffix(t, ", the") {
		t = strings.TrimSuffix(t, ", the")
	}
	var sb strings.Builder
	for _, r := range t {
		if r < 0x30 || (r > 0x39 && r < 0x41) || (r > 0x5A && r < 0x61) || r > 0x7A {
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}
