package metadata

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// tvdb.go - the TVDB provider client (issue #37 step 4, the optional
// episode-title provider). TVDB v4 API: a POST /login with the API key
// yields a bearer token (cached; re-login on 401), then /search for the
// series and /series/{id}/episodes/{season}/{episode} for the episode
// title. Same gating as TMDB: opt-in via METADATA_OFFLINE=false +
// TVDB_API_KEY.

const tvdbBaseURL = "https://api4.thetvdb.com/v4"

// TVDB is a minimal TVDB v4 client.
type TVDB struct {
	apiKey  string
	baseURL string
	client  *http.Client

	mu    sync.Mutex
	token string
}

// NewTVDB builds a TVDB client for the public API with the given API key.
func NewTVDB(apiKey string) *TVDB {
	return newTVDB(apiKey, tvdbBaseURL)
}

// newTVDB is the constructor with an overridable base URL (tests point it
// at an httptest server; no live network in CI).
func newTVDB(apiKey, baseURL string) *TVDB {
	return &TVDB{
		apiKey:  apiKey,
		baseURL: strings.TrimSuffix(baseURL, "/"),
		client:  &http.Client{Timeout: 10 * time.Second},
	}
}

// Name implements Provider.
func (t *TVDB) Name() string { return "tvdb" }

// Network implements Provider.
func (t *TVDB) Network() bool { return true }

// MovieHash implements Provider: TVDB has no file-hash identity lookup.
func (t *TVDB) MovieHash(string) (string, error) { return "", ErrNoMatch }

// MatchMovie implements Provider: TVDB is the episode-title provider; movie
// lookups are not supported (TMDB owns those).
func (t *TVDB) MatchMovie(MovieQuery) (MovieMatch, error) { return MovieMatch{}, ErrNoMatch }

// MatchEpisode implements Provider: find the series via /search, then fetch
// the episode's title.
func (t *TVDB) MatchEpisode(q EpisodeQuery) (EpisodeMatch, error) {
	params := url.Values{"query": {q.Series}, "type": {"series"}}
	var out struct {
		Data []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
			Year string `json:"year"`
		} `json:"data"`
	}
	if err := t.get("/search", params, &out); err != nil {
		return EpisodeMatch{}, err
	}
	if len(out.Data) == 0 {
		return EpisodeMatch{}, ErrNoMatch
	}
	series := out.Data[0]
	season, episode := q.Season, q.Episode
	if season == "" {
		season = "1"
	}
	if episode == "" {
		episode = "1"
	}
	// The v4 episode endpoint wraps the payload in "data".
	var ep struct {
		Data struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := t.get(fmt.Sprintf("/series/%d/episodes/%s/%s", series.ID, season, episode), nil, &ep); err != nil {
		return EpisodeMatch{}, err
	}
	return EpisodeMatch{
		Series:       series.Name,
		Season:       season,
		Episode:      episode,
		EpisodeTitle: ep.Data.Name,
		ID:           fmt.Sprint(series.ID),
	}, nil
}

// get performs one authenticated GET, re-logging-in once when the cached
// token was rejected (401).
func (t *TVDB) get(path string, params url.Values, out interface{}) error {
	u := t.baseURL + path
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	token, err := t.tokenFor(u)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		// Token expired mid-session: re-login once and retry.
		t.mu.Lock()
		t.token = ""
		t.mu.Unlock()
		token, err = t.tokenFor(u)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp.Body.Close()
		resp, err = t.client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tvdb: %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// tokenFor returns a cached login token, logging in once when none is held.
func (t *TVDB) tokenFor(u string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" {
		return t.token, nil
	}
	body, _ := json.Marshal(map[string]string{"apikey": t.apiKey})
	resp, err := t.client.Post(t.baseURL+"/login", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("tvdb: login: %s", resp.Status)
	}
	var out struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	t.token = out.Data.Token
	return t.token, nil
}
