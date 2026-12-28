package metadata

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// tmdb_test.go - the TMDB client against a recorded mock server (issue
// #37 testing rule: no live network in CI).

func TestTMDBMatchMovie(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		if !strings.Contains(r.URL.Path, "/search/movie") {
			t.Errorf("path = %q, want /search/movie", r.URL.Path)
		}
		w.Write([]byte(`{"results":[
			{"id":603,"title":"The Matrix","release_date":"1999-03-30","poster_path":"/f89U3ADr1oiB1s9GkdPOEpXUk5H.jpg","backdrop_path":"/fNG7i7RqMErkcqhohV2a6cV1Ehy.jpg"},
			{"id":624860,"title":"The Matrix Resurrections","release_date":"2021-12-16"}
		]}`))
	}))
	defer srv.Close()

	c := newTMDB("test-key", srv.URL)
	m, err := c.MatchMovie(MovieQuery{Title: "The Matrix", Year: "1999"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Title != "The Matrix" || m.Year != "1999" || m.ID != "603" {
		t.Fatalf("match = %+v", m)
	}
	if m.Art["poster"] == "" || m.Art["backdrop"] == "" {
		t.Fatalf("art urls missing: %v", m.Art)
	}
	if !strings.Contains(gotQuery, "api_key=test-key") || !strings.Contains(gotQuery, "year=1999") {
		t.Fatalf("query params = %q", gotQuery)
	}
}

func TestTMDBMatchMovieNoResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()

	c := newTMDB("test-key", srv.URL)
	_, err := c.MatchMovie(MovieQuery{Title: "Zzz Nothing"})
	if err != ErrNoMatch {
		t.Fatalf("no-result lookup err = %v, want ErrNoMatch", err)
	}
}

func TestTMDBMatchEpisode(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		switch {
		case strings.Contains(r.URL.Path, "/search/tv"):
			w.Write([]byte(`{"results":[{"id":1403,"name":"24"}]}`))
		case strings.Contains(r.URL.Path, "/tv/1403/season/1/episode/1"):
			w.Write([]byte(`{"name":"12:00 A.M.-1:00 A.M.","air_date":"2001-11-06","still_path":"/stills/ab.jpg"}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := newTMDB("test-key", srv.URL)
	m, err := c.MatchEpisode(EpisodeQuery{Series: "24", Season: "1", Episode: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Series != "24" || m.EpisodeTitle != "12:00 A.M.-1:00 A.M." || m.ID != "1403" {
		t.Fatalf("match = %+v", m)
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %v, want search + episode", calls)
	}
}

// TestTMDBMatchDescription asserts the overview → Description mapping (issue
// #99) for both a movie search and an episode lookup, against the mock server
// (no live network).
func TestTMDBMatchDescription(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/search/movie"):
			w.Write([]byte(`{"results":[{"id":603,"title":"The Matrix","release_date":"1999-03-30","overview":"A computer hacker learns the true nature of his reality."}]}`))
		case strings.Contains(r.URL.Path, "/search/tv"):
			w.Write([]byte(`{"results":[{"id":1403,"name":"24"}]}`))
		case strings.Contains(r.URL.Path, "/tv/1403/season/1/episode/1"):
			w.Write([]byte(`{"name":"12:00 A.M.-1:00 A.M.","air_date":"2001-11-06","overview":"Jack Bauer races against the clock to stop an assassination."}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := newTMDB("test-key", srv.URL)
	mv, err := c.MatchMovie(MovieQuery{Title: "The Matrix", Year: "1999"})
	if err != nil {
		t.Fatal(err)
	}
	if mv.Description != "A computer hacker learns the true nature of his reality." {
		t.Fatalf("movie description = %q", mv.Description)
	}
	ep, err := c.MatchEpisode(EpisodeQuery{Series: "24", Season: "1", Episode: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if ep.Description != "Jack Bauer races against the clock to stop an assassination." {
		t.Fatalf("episode description = %q", ep.Description)
	}
}

func TestTMDBErrorPropagates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	c := newTMDB("test-key", srv.URL)
	if _, err := c.MatchMovie(MovieQuery{Title: "x"}); err == nil {
		t.Fatal("401 must error")
	}
	if _, err := c.MatchEpisode(EpisodeQuery{Series: "x", Season: "1", Episode: "1"}); err == nil {
		t.Fatal("401 must error")
	}
}
