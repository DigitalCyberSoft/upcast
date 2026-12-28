package metadata

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// tmdb.go - the TMDB provider client (issue #37 step 4). Movies by
// title+year, TV series by name, and the per-episode title lookup that
// supplies real episode names. Poster/backdrop URLs are returned as
// metadata only (art download/re-encode into the ImageCache is a later
// step, #16). The client is plain net/http with a short timeout; all
// traffic is gated behind METADATA_OFFLINE=false + an API key.

const tmdbBaseURL = "https://api.themoviedb.org/3"

// TMDB is a minimal TMDB v3 client.
type TMDB struct {
	apiKey  string
	baseURL string
	client  *http.Client
}

// NewTMDB builds a TMDB client for the public API with the given API key.
func NewTMDB(apiKey string) *TMDB {
	return newTMDB(apiKey, tmdbBaseURL)
}

// newTMDB is the constructor with an overridable base URL (tests point it
// at an httptest server; no live network in CI).
func newTMDB(apiKey, baseURL string) *TMDB {
	return &TMDB{
		apiKey:  apiKey,
		baseURL: strings.TrimSuffix(baseURL, "/"),
		client:  &http.Client{Timeout: 10 * time.Second},
	}
}

// Name implements Provider.
func (t *TMDB) Name() string { return "tmdb" }

// Network implements Provider.
func (t *TMDB) Network() bool { return true }

// MovieHash implements Provider: TMDB has no file-hash identity lookup.
func (t *TMDB) MovieHash(string) (string, error) { return "", ErrNoMatch }

// MatchMovie implements Provider: GET /search/movie with query + optional
// year. The best result (first in TMDB's relevance order) wins.
func (t *TMDB) MatchMovie(q MovieQuery) (MovieMatch, error) {
	params := url.Values{"api_key": {t.apiKey}, "query": {q.Title}}
	if q.Year != "" {
		params.Set("year", q.Year)
	}
	var out struct {
		Results []struct {
			ID           int64  `json:"id"`
			Title        string `json:"title"`
			ReleaseDate  string `json:"release_date"`
			PosterPath   string `json:"poster_path"`
			BackdropPath string `json:"backdrop_path"`
			Overview     string `json:"overview"`
		} `json:"results"`
	}
	if err := t.get("/search/movie", params, &out); err != nil {
		return MovieMatch{}, err
	}
	if len(out.Results) == 0 {
		return MovieMatch{}, ErrNoMatch
	}
	r := out.Results[0]
	m := MovieMatch{Title: r.Title, ID: fmt.Sprint(r.ID), Description: r.Overview}
	if len(r.ReleaseDate) >= 4 {
		m.Year = r.ReleaseDate[:4]
	}
	if r.PosterPath != "" {
		m.Art = map[string]string{"poster": tmdbImageURL(r.PosterPath)}
	}
	if r.BackdropPath != "" {
		if m.Art == nil {
			m.Art = map[string]string{}
		}
		m.Art["backdrop"] = tmdbImageURL(r.BackdropPath)
	}
	return m, nil
}

// MatchEpisode implements Provider: find the series by name, then fetch
// /tv/{id}/season/{s}/episode/{e} for the episode title.
func (t *TMDB) MatchEpisode(q EpisodeQuery) (EpisodeMatch, error) {
	params := url.Values{"api_key": {t.apiKey}, "query": {q.Series}}
	var out struct {
		Results []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"results"`
	}
	if err := t.get("/search/tv", params, &out); err != nil {
		return EpisodeMatch{}, err
	}
	if len(out.Results) == 0 {
		return EpisodeMatch{}, ErrNoMatch
	}
	seriesID := out.Results[0].ID
	season, episode := q.Season, q.Episode
	if season == "" {
		season = "1"
	}
	if episode == "" {
		episode = "1"
	}
	var ep struct {
		Name      string `json:"name"`
		AirDate   string `json:"air_date"`
		StillPath string `json:"still_path"`
		Overview  string `json:"overview"`
	}
	if err := t.get(fmt.Sprintf("/tv/%d/season/%s/episode/%s", seriesID, season, episode), params, &ep); err != nil {
		return EpisodeMatch{}, err
	}
	m := EpisodeMatch{
		Series:       out.Results[0].Name,
		Season:       season,
		Episode:      episode,
		EpisodeTitle: ep.Name,
		Description:  ep.Overview,
		ID:           fmt.Sprint(seriesID),
	}
	if ep.StillPath != "" {
		m.Art = map[string]string{"poster": tmdbImageURL(ep.StillPath)}
	}
	return m, nil
}

// get performs one authenticated GET and decodes the JSON response.
func (t *TMDB) get(path string, params url.Values, out interface{}) error {
	u := t.baseURL + path + "?" + params.Encode()
	resp, err := t.client.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tmdb: %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// tmdbImageURL expands a TMDB image path to the https image CDN URL.
func tmdbImageURL(path string) string {
	if strings.HasPrefix(path, "http") {
		return path
	}
	return "https://image.tmdb.org/t/p/w500" + path
}
