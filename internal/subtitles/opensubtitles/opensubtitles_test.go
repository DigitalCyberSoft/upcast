package opensubtitles

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"testing"
	"time"
)

// TestDisabledMakesNoRequest: a disabled provider returns (nil,nil) from Search
// and errors from Download without touching the backend - the offline gate.
func TestDisabledMakesNoRequest(t *testing.T) {
	p := New(Config{Enabled: false})
	p.backend = panicBackend{t} // any call fails the test
	if res, err := p.Search(context.Background(), SearchRequest{Query: "x"}); err != nil || res != nil {
		t.Errorf("disabled Search = %v, %v; want nil,nil", res, err)
	}
	if _, _, err := p.Download(context.Background(), "anything"); err == nil {
		t.Errorf("disabled Download must error")
	}
	if p.Enabled() {
		t.Error("Enabled() true for disabled config")
	}
}

type panicBackend struct{ t *testing.T }

func (b panicBackend) search(context.Context, SearchRequest, []string) ([]Result, error) {
	b.t.Fatal("backend.search called while disabled")
	return nil, nil
}
func (b panicBackend) download(context.Context, Result) ([]byte, string, error) {
	b.t.Fatal("backend.download called while disabled")
	return nil, "", nil
}

func TestOpaqueID(t *testing.T) {
	sum := md5.Sum([]byte("opensubtitles"))
	want := hex.EncodeToString(sum[:]) + "_555"
	if got := opaqueID("555", ""); got != want {
		t.Errorf("opaqueID=%q, want %q", got, want)
	}
	// No file id: falls back to a stable hash of the zip link.
	a := opaqueID("", "http://x/1")
	b := opaqueID("", "http://x/1")
	c := opaqueID("", "http://x/2")
	if a != b {
		t.Error("opaqueID not stable for same zip link")
	}
	if a == c {
		t.Error("opaqueID collided across different zip links")
	}
}

func TestRank(t *testing.T) {
	in := []Result{
		{fileID: "a", Downloads: 10, Rating: 5},
		{fileID: "b", HashMatch: true, Downloads: 1},
		{fileID: "c", Downloads: 100, Rating: 1},
		{fileID: "d", Downloads: 100, Rating: 9},
	}
	got := rank(in)
	order := []string{got[0].fileID, got[1].fileID, got[2].fileID, got[3].fileID}
	// hash match first; then by downloads desc; ties broken by rating desc.
	want := []string{"b", "d", "c", "a"}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("rank order = %v, want %v", order, want)
		}
	}
}

func TestSubLanguageID(t *testing.T) {
	cases := map[string]string{}
	if got := subLanguageID([]string{"en"}); got != "eng" {
		t.Errorf("en -> %q, want eng", got)
	}
	if got := subLanguageID([]string{"en", "es"}); got != "eng,spa" {
		t.Errorf("en,es -> %q, want eng,spa", got)
	}
	if got := subLanguageID(nil); got != "all" {
		t.Errorf("nil -> %q, want all", got)
	}
	_ = cases
}

func TestSearchTagAndQuery(t *testing.T) {
	if got := searchTag("/movies/M&M.2024.mkv"); got != "MM.2024.mkv" {
		t.Errorf("searchTag=%q", got)
	}
	if got := searchQuery("/movies/The.Movie.2024.mkv"); got != "The.Movie.2024" {
		t.Errorf("searchQuery=%q", got)
	}
}

// TestRateLimiterThrottles: with rps=2 and injected time, the 3rd call in a
// window sleeps until the window rolls over.
func TestRateLimiterThrottles(t *testing.T) {
	l := newFixedWindowLimiter(2)
	base := time.Unix(0, 0)
	cur := base
	l.now = func() time.Time { return cur }
	var slept time.Duration
	l.sleep = func(d time.Duration) { slept += d; cur = cur.Add(d) }

	if d := l.wait(); d != 0 { // 1st
		t.Errorf("call 1 waited %v", d)
	}
	if d := l.wait(); d != 0 { // 2nd
		t.Errorf("call 2 waited %v", d)
	}
	// 3rd: window full, must sleep ~1s.
	if d := l.wait(); d <= 0 {
		t.Errorf("call 3 did not throttle (waited %v)", d)
	}
	if slept <= 0 {
		t.Errorf("limiter did not sleep on a full window")
	}
}

func TestCacheEviction(t *testing.T) {
	p := New(Config{Enabled: true})
	// Overfill the cache and confirm it stays bounded.
	for i := 0; i < maxCachedResults+50; i++ {
		p.cache([]Result{{ID: string(rune('A'+i%26)) + intStr(i+1)}})
	}
	p.mu.Lock()
	n := len(p.results)
	p.mu.Unlock()
	if n > maxCachedResults {
		t.Errorf("cache holds %d, want <= %d", n, maxCachedResults)
	}
}

// stubBackend is a controllable backend for the Provider-level blacklist tests:
// search returns a copy of results (so the Provider's id assignment/filtering
// does not mutate the template), and download returns the configured payload or
// error while counting how many times it was actually called.
type stubBackend struct {
	results   []Result
	downloads int
	dlData    []byte
	dlErr     error
}

func (b *stubBackend) search(context.Context, SearchRequest, []string) ([]Result, error) {
	out := make([]Result, len(b.results))
	copy(out, b.results)
	return out, nil
}

func (b *stubBackend) download(context.Context, Result) ([]byte, string, error) {
	b.downloads++
	return b.dlData, "srt", b.dlErr
}

// TestSkipMissingHandle: a search hit with neither a REST file id nor an
// XML-RPC zip link is undownloadable and dropped (design: skip missing file id).
func TestSkipMissingHandle(t *testing.T) {
	be := &stubBackend{results: []Result{
		{fileID: "", zipLink: ""},         // no handle -> dropped
		{fileID: "5", Filename: "ok.srt"}, // kept
	}}
	p := New(Config{Enabled: true})
	p.backend = be
	res, err := p.Search(context.Background(), SearchRequest{Query: "q.mkv"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(res) != 1 || res[0].fileID != "5" {
		t.Fatalf("want only the result with a handle, got %+v", res)
	}
}

// TestBlacklistBrokenDownload: an empty/broken download errors, blacklists the
// id, and thereafter the id is refused by Download WITHOUT touching the backend
// and no longer offered by Search.
func TestBlacklistBrokenDownload(t *testing.T) {
	be := &stubBackend{
		results: []Result{{fileID: "77", Filename: "a.srt", Format: "srt"}},
		dlData:  []byte("   "), // whitespace-only -> broken
	}
	p := New(Config{Enabled: true})
	p.backend = be

	res, err := p.Search(context.Background(), SearchRequest{Query: "a.mkv"})
	if err != nil || len(res) != 1 {
		t.Fatalf("search: %v (%d results)", err, len(res))
	}
	id := res[0].ID

	if _, _, err := p.Download(context.Background(), id); err == nil {
		t.Fatal("broken (empty) download must error")
	}
	if be.downloads != 1 {
		t.Fatalf("backend download called %d times, want 1", be.downloads)
	}
	// Second attempt: refused from the blacklist, backend not hit again.
	if _, _, err := p.Download(context.Background(), id); err == nil {
		t.Fatal("blacklisted download must error")
	}
	if be.downloads != 1 {
		t.Errorf("backend hit again after blacklist (downloads=%d)", be.downloads)
	}
	// A fresh search no longer offers the blacklisted id.
	res2, _ := p.Search(context.Background(), SearchRequest{Query: "a.mkv"})
	for _, r := range res2 {
		if r.ID == id {
			t.Error("blacklisted id still offered in search results")
		}
	}
	if len(res2) != 0 {
		t.Errorf("want 0 results after blacklist, got %d", len(res2))
	}
}

// TestBlacklistVIPPlaceholder: the anonymous "VIP member" download placeholder
// is treated as broken (not served as a real subtitle) and blacklisted.
func TestBlacklistVIPPlaceholder(t *testing.T) {
	be := &stubBackend{
		results: []Result{{fileID: "9", Format: "srt"}},
		dlData:  []byte("Please become an OpenSubtitles VIP member to remove ads and access this file."),
	}
	p := New(Config{Enabled: true})
	p.backend = be
	res, err := p.Search(context.Background(), SearchRequest{Query: "x.mkv"})
	if err != nil || len(res) != 1 {
		t.Fatalf("search: %v (%d)", err, len(res))
	}
	if _, _, err := p.Download(context.Background(), res[0].ID); err == nil {
		t.Fatal("VIP placeholder download must be treated as broken")
	}
}

// TestQuotaErrorNotBlacklisted: a spent-quota error is a rate-limit state, not a
// broken id, so the id must survive for a later retry (design keeps 406/quota
// distinct from broken/empty).
func TestQuotaErrorNotBlacklisted(t *testing.T) {
	be := &stubBackend{
		results: []Result{{fileID: "3", Format: "srt"}},
		dlErr:   ErrQuotaExceeded,
	}
	p := New(Config{Enabled: true})
	p.backend = be
	res, err := p.Search(context.Background(), SearchRequest{Query: "m.mkv"})
	if err != nil || len(res) != 1 {
		t.Fatalf("search: %v (%d)", err, len(res))
	}
	id := res[0].ID
	if _, _, err := p.Download(context.Background(), id); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Download err=%v, want ErrQuotaExceeded", err)
	}
	res2, _ := p.Search(context.Background(), SearchRequest{Query: "m.mkv"})
	found := false
	for _, r := range res2 {
		if r.ID == id {
			found = true
		}
	}
	if !found {
		t.Error("quota error must not blacklist the id")
	}
}
