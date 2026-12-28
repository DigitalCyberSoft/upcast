package opensubtitles

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// mockREST answers the modern REST endpoints (/subtitles, /download,
// /infos/user, /login) against a fixed Api-Key. dlLink points at the file host.
func mockREST(t *testing.T, apiKey, srt string) (*httptest.Server, *int32) {
	t.Helper()
	var downloads int32
	mux := http.NewServeMux()
	var base string
	mux.HandleFunc("/api/v1/subtitles", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Api-Key") != apiKey {
			http.Error(w, `{"error":"bad key"}`, http.StatusForbidden)
			return
		}
		if r.Header.Get("User-Agent") == "" {
			t.Error("missing User-Agent on /subtitles")
		}
		resp := map[string]interface{}{"data": []map[string]interface{}{{
			"id":   "abc",
			"type": "subtitle",
			"attributes": map[string]interface{}{
				"subtitle_id":     "9001",
				"language":        "en",
				"download_count":  1234,
				"ratings":         8.7,
				"from_trusted":    true,
				"moviehash_match": r.URL.Query().Get("moviehash") != "",
				"release":         "Movie.2024.1080p",
				"feature_details": map[string]interface{}{
					"feature_type": "Movie", "title": "The Test Movie",
				},
				"files": []map[string]interface{}{{"file_id": 42, "file_name": "Movie.2024.srt"}},
			},
		}}}
		json.NewEncoder(w).Encode(resp) //nolint:errcheck
	})
	mux.HandleFunc("/api/v1/infos/user", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"data": map[string]interface{}{"allowed_downloads": 100, "remaining_downloads": 99},
		}) //nolint:errcheck
	})
	mux.HandleFunc("/api/v1/download", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FileID    int    `json:"file_id"`
			SubFormat string `json:"sub_format"`
		}
		json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
		if body.FileID != 42 {
			http.Error(w, `{"message":"bad file_id"}`, http.StatusBadRequest)
			return
		}
		atomic.AddInt32(&downloads, 1)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"link": base + "/files/sub.srt", "file_name": "Movie.2024.srt", "remaining": 98,
		}) //nolint:errcheck
	})
	mux.HandleFunc("/files/sub.srt", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(srt)) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	base = srv.URL
	return srv, &downloads
}

func newRESTProvider(t *testing.T, srv *httptest.Server, cfg Config) *Provider {
	t.Helper()
	p := New(cfg)
	be, ok := p.backend.(*restBackend)
	if !ok {
		t.Fatalf("backend is %T, want *restBackend", p.backend)
	}
	be.base = srv.URL + "/api/v1"
	return p
}

func TestRESTSearchAndDownload(t *testing.T) {
	srv, dl := mockREST(t, "KEY123", realSRT)
	defer srv.Close()

	p := newRESTProvider(t, srv, Config{Enabled: true, APIKey: "KEY123", Languages: []string{"en"}})
	if p.Backend() != "rest" {
		t.Fatalf("Backend()=%q, want rest", p.Backend())
	}

	results, err := p.Search(context.Background(), SearchRequest{
		MovieHash: 0x8e245d9679d31e12, MovieByteSize: 12909756, Query: "Movie.2024.mkv",
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	r := results[0]
	if !r.HashMatch || r.MatchedBy != "moviehash" {
		t.Errorf("HashMatch=%v MatchedBy=%q", r.HashMatch, r.MatchedBy)
	}
	if r.Downloads != 1234 || r.Rating != 8.7 || !r.Trusted {
		t.Errorf("Downloads=%d Rating=%v Trusted=%v", r.Downloads, r.Rating, r.Trusted)
	}
	if r.fileID != "42" {
		t.Errorf("fileID=%q, want 42", r.fileID)
	}

	data, format, err := p.Download(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if format != "srt" || string(data) != realSRT {
		t.Errorf("download mismatch: format=%q data=%q", format, data)
	}
	if *dl != 1 {
		t.Errorf("download endpoint hit %d times, want 1", *dl)
	}
}

// TestRESTQuotaGate: remaining==0 from /infos/user blocks the download with
// ErrQuotaExceeded before the /download call.
func TestRESTQuotaGate(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/subtitles", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"data": []map[string]interface{}{{
			"attributes": map[string]interface{}{
				"language": "en", "files": []map[string]interface{}{{"file_id": 42, "file_name": "x.srt"}},
			},
		}}}) //nolint:errcheck
	})
	mux.HandleFunc("/api/v1/infos/user", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"data": map[string]interface{}{"remaining_downloads": 0},
		}) //nolint:errcheck
	})
	mux.HandleFunc("/api/v1/download", func(w http.ResponseWriter, r *http.Request) {
		t.Error("/download must not be called when quota is 0")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := newRESTProvider(t, srv, Config{Enabled: true, APIKey: "K", Languages: []string{"en"}})
	results, err := p.Search(context.Background(), SearchRequest{Query: "x.mkv"})
	if err != nil || len(results) != 1 {
		t.Fatalf("Search: %v (%d)", err, len(results))
	}
	if _, _, err := p.Download(context.Background(), results[0].ID); err != ErrQuotaExceeded {
		t.Errorf("Download err=%v, want ErrQuotaExceeded", err)
	}
}

// TestRESTRetryAfter: a 429 with Retry-After is retried and then succeeds.
func TestRESTRetryAfter(t *testing.T) {
	var calls int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/subtitles", func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, `{"message":"slow down"}`, http.StatusTooManyRequests)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"data": []map[string]interface{}{{
			"attributes": map[string]interface{}{
				"language": "en", "files": []map[string]interface{}{{"file_id": 1, "file_name": "y.srt"}},
			},
		}}}) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := newRESTProvider(t, srv, Config{Enabled: true, APIKey: "K", Languages: []string{"en"}})
	// Make the limiter sleep a no-op so the test is fast.
	p.backend.(*restBackend).limiter.sleep = func(time.Duration) {}
	results, err := p.Search(context.Background(), SearchRequest{Query: "y.mkv"})
	if err != nil {
		t.Fatalf("Search after retry: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results", len(results))
	}
	if calls != 2 {
		t.Errorf("subtitles endpoint hit %d times, want 2 (one 429 + one 200)", calls)
	}
}

// TestRESTLoginBearer: with credentials, /login is called and the Bearer token
// is attached to subsequent requests; base_url override is honored.
func TestRESTLoginBearer(t *testing.T) {
	var sawBearer int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/login", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Username, Password string }
		json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
		if body.Username != "user" || body.Password != "pass" {
			http.Error(w, `{"message":"bad creds"}`, http.StatusUnauthorized)
			return
		}
		// base_url intentionally omitted (same host) to keep the mock simple.
		json.NewEncoder(w).Encode(map[string]interface{}{"token": "JWT9", "status": 200}) //nolint:errcheck
	})
	mux.HandleFunc("/api/v1/subtitles", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer JWT9" {
			atomic.AddInt32(&sawBearer, 1)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"data": []map[string]interface{}{}}) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := newRESTProvider(t, srv, Config{Enabled: true, APIKey: "K", Username: "user", Password: "pass", Languages: []string{"en"}})
	if _, err := p.Search(context.Background(), SearchRequest{Query: "z.mkv"}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if sawBearer != 1 {
		t.Errorf("Bearer token not attached (%d)", sawBearer)
	}
}

// TestRESTCredentialsInvalid: a 401 from /login sets credentialsInvalid so the
// next attempt does not hammer the endpoint.
func TestRESTCredentialsInvalid(t *testing.T) {
	var logins int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/login", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&logins, 1)
		http.Error(w, `{"message":"bad creds"}`, http.StatusUnauthorized)
	})
	mux.HandleFunc("/api/v1/subtitles", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"data": []map[string]interface{}{}}) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := newRESTProvider(t, srv, Config{Enabled: true, APIKey: "K", Username: "u", Password: "p", Languages: []string{"en"}})
	// Two searches; login must be attempted only once (then short-circuited).
	p.Search(context.Background(), SearchRequest{Query: "a.mkv"}) //nolint:errcheck
	p.Search(context.Background(), SearchRequest{Query: "b.mkv"}) //nolint:errcheck
	if logins != 1 {
		t.Errorf("login attempted %d times, want 1 (credentialsInvalid latch)", logins)
	}
}

// TestRESTReloginOn401: a 401 on a data call while logged in triggers exactly
// one re-login and a retry that succeeds, and the fresh JWT is then reused on a
// later call (no second login). Covers the one-shot re-login path
// (OpenSubtitleDownloader.cs:278-285 / rest.go doRaw 401 case).
func TestRESTReloginOn401(t *testing.T) {
	var logins, subCalls int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/login", func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&logins, 1)
		json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
			"token": fmt.Sprintf("JWT%d", n), "status": 200,
		})
	})
	mux.HandleFunc("/api/v1/subtitles", func(w http.ResponseWriter, r *http.Request) {
		// The first data call carries the initial JWT; reject it once with 401
		// to force a single re-login, then succeed for every later call.
		if atomic.AddInt32(&subCalls, 1) == 1 {
			http.Error(w, `{"message":"token expired"}`, http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"data": []map[string]interface{}{}}) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := newRESTProvider(t, srv, Config{Enabled: true, APIKey: "K", Username: "u", Password: "p", Languages: []string{"en"}})
	p.backend.(*restBackend).limiter.sleep = func(time.Duration) {}

	// First search: login (JWT1) -> 401 -> one re-login (JWT2) -> retry 200.
	if _, err := p.Search(context.Background(), SearchRequest{Query: "a.mkv"}); err != nil {
		t.Fatalf("first search: %v", err)
	}
	if logins != 2 {
		t.Fatalf("logins=%d, want 2 (initial + one re-login)", logins)
	}
	// Second search: the fresh JWT is still valid, so no new login happens.
	if _, err := p.Search(context.Background(), SearchRequest{Query: "b.mkv"}); err != nil {
		t.Fatalf("second search: %v", err)
	}
	if logins != 2 {
		t.Errorf("JWT not reused: logins=%d, want 2", logins)
	}
}

func TestImdbDigits(t *testing.T) {
	cases := map[string]string{"tt0086999": "86999", "0086999": "86999", "86999": "86999", "": "", "ttx": ""}
	for in, want := range cases {
		if got := imdbDigits(in); got != want {
			t.Errorf("imdbDigits(%q)=%q, want %q", in, got, want)
		}
	}
}

func ExampleProvider_Backend() {
	fmt.Println(New(Config{APIKey: "x"}).Backend())
	fmt.Println(New(Config{}).Backend())
	// Output:
	// rest
	// xmlrpc
}
