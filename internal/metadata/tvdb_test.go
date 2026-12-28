package metadata

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// tvdb_test.go - the TVDB v4 client against a recorded mock server (issue
// #37 testing rule: no live network in CI). Covers the login→search→
// episode flow and the 401 re-login path.

func TestTVDBMatchEpisode(t *testing.T) {
	var logins int32
	var sawBearer []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/login":
			atomic.AddInt32(&logins, 1)
			w.Write([]byte(`{"data":{"token":"tok-123"}}`))
		default:
			sawBearer = append(sawBearer, r.Header.Get("Authorization"))
			switch {
			case strings.Contains(r.URL.Path, "/search"):
				w.Write([]byte(`{"data":[{"id":71663,"name":"Boat Story","year":"2023"}]}`))
			case strings.Contains(r.URL.Path, "/series/71663/episodes/1/1"):
				w.Write([]byte(`{"data":{"name":"Wrestling Shed"}}`))
			default:
				t.Errorf("unexpected path %q", r.URL.Path)
			}
		}
	}))
	defer srv.Close()

	c := newTVDB("api-key", srv.URL)
	m, err := c.MatchEpisode(EpisodeQuery{Series: "Boat Story", Season: "1", Episode: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Series != "Boat Story" || m.EpisodeTitle != "Wrestling Shed" || m.ID != "71663" {
		t.Fatalf("match = %+v", m)
	}
	if got := atomic.LoadInt32(&logins); got != 1 {
		t.Fatalf("logins = %d, want 1", got)
	}
	if len(sawBearer) != 2 || sawBearer[0] != "Bearer tok-123" || sawBearer[1] != "Bearer tok-123" {
		t.Fatalf("auth headers = %v", sawBearer)
	}
}

// TestTVDBReloginOn401 - a rejected token triggers one re-login and retry.
func TestTVDBReloginOn401(t *testing.T) {
	var logins, unauthCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			atomic.AddInt32(&logins, 1)
			w.Write([]byte(`{"data":{"token":"tok-2"}}`))
			return
		}
		if atomic.AddInt32(&unauthCalls, 1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.Contains(r.URL.Path, "/search") {
			w.Write([]byte(`{"data":[{"id":1,"name":"Boat Story"}]}`))
			return
		}
		w.Write([]byte(`{"data":{"name":"Wrestling Shed"}}`))
	}))
	defer srv.Close()

	c := newTVDB("api-key", srv.URL)
	m, err := c.MatchEpisode(EpisodeQuery{Series: "Boat Story", Season: "1", Episode: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Series != "Boat Story" {
		t.Fatalf("match = %+v", m)
	}
	if got := atomic.LoadInt32(&logins); got != 2 {
		t.Fatalf("logins = %d, want 2 (initial + re-login)", got)
	}
}

func TestTVDBNoResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			w.Write([]byte(`{"data":{"token":"tok"}}`))
			return
		}
		w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()

	c := newTVDB("api-key", srv.URL)
	if _, err := c.MatchEpisode(EpisodeQuery{Series: "Zzz", Season: "1", Episode: "1"}); err != ErrNoMatch {
		t.Fatalf("no-result err = %v, want ErrNoMatch", err)
	}
}

// TestTVDBMovieUnsupported - TVDB is the episode-title provider.
func TestTVDBMovieUnsupported(t *testing.T) {
	c := newTVDB("api-key", "http://unused.invalid")
	if _, err := c.MatchMovie(MovieQuery{Title: "x"}); err != ErrNoMatch {
		t.Fatalf("MatchMovie err = %v, want ErrNoMatch", err)
	}
	if _, err := c.MovieHash("x"); err != ErrNoMatch {
		t.Fatalf("MovieHash err = %v, want ErrNoMatch", err)
	}
	if c.Network() != true {
		t.Fatal("TVDB is a network provider")
	}
}
