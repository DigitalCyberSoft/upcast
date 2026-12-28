package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// makeSparse writes [0,written) real bytes then a hole to size - an
// in-progress sequential download as it looks on disk.
func makeSparse(t *testing.T, size, written int64) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mutiny.mkv")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, written)
	for i := range buf {
		buf[i] = 0xAB
	}
	if _, err := f.Write(buf); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

// newFrontierApp builds an App that resolves one basename to path and reports
// a live frontier via the provided func (issue #43 serving cap).
func newFrontierApp(t *testing.T, path string, frontierFor func(string) (int64, bool)) *App {
	t.Helper()
	a := NewApp(nil, nil)
	a.ResolveFile = func(basename string) (string, bool) {
		if filepath.Base(path) == basename {
			return path, true
		}
		return "", false
	}
	a.FrontierFor = frontierFor
	return a
}

func appGET(t *testing.T, a *App, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	a.serveLibraryFile(rec, req)
	return rec
}

// TestServeLibraryFileFrontierCap: the /<basename> route caps every response
// to the live safe prefix of an in-progress download - 206 inside the
// frontier, 416 (Content-Range: bytes */<frontier>) past it, full responses
// capped - and the identical past request flips 416→206 as the frontier
// grows (the thread's live evidence, ported into the product route).
func TestServeLibraryFileFrontierCap(t *testing.T) {
	size := int64(80 * 1048576)
	frontier := int64(8 * 1048576)
	p := makeSparse(t, size, 8*1048576)
	a := newFrontierApp(t, p, func(string) (int64, bool) { return frontier, true })

	// Range inside the frontier: 206, Content-Range total is the frontier.
	rec := appGET(t, a, "/mutiny.mkv", map[string]string{"Range": "bytes=0-1048575"})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("inside status = %d, want 206", rec.Code)
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes 0-1048575/8388608" {
		t.Errorf("Content-Range = %q, want bytes 0-1048575/8388608", cr)
	}
	if rec.Body.Len() != 1048576 {
		t.Errorf("body = %d, want 1048576", rec.Body.Len())
	}

	// Wholly past the frontier (inside the file): 416 + capped resource.
	rec = appGET(t, a, "/mutiny.mkv", map[string]string{"Range": "bytes=16777216-"})
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("past status = %d, want 416", rec.Code)
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes */8388608" {
		t.Errorf("Content-Range = %q, want bytes */8388608", cr)
	}

	// Full response (no Range): Content-Length is the frontier.
	rec = appGET(t, a, "/mutiny.mkv", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("full status = %d, want 200", rec.Code)
	}
	if n := rec.Header().Get("Content-Length"); n != "8388608" {
		t.Errorf("Content-Length = %q, want 8388608", n)
	}
	if rec.Body.Len() != int(frontier) {
		t.Errorf("body = %d bytes, want %d", rec.Body.Len(), frontier)
	}

	// The download progressed: the identical past request now serves 206.
	frontier = 20 * 1048576
	rec = appGET(t, a, "/mutiny.mkv", map[string]string{"Range": "bytes=16777216-"})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("grown status = %d, want 206 (416→206 flip)", rec.Code)
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes 16777216-20971519/20971520" {
		t.Errorf("Content-Range = %q, want bytes 16777216-20971519/20971520", cr)
	}
}

// TestServeLibraryFileNoFrontier: without a frontier hook (or for complete
// files) the route serves the whole file unchanged.
func TestServeLibraryFileNoFrontier(t *testing.T) {
	p := makeSparse(t, 16*1048576, 16*1048576) // fully written
	a := newFrontierApp(t, p, func(string) (int64, bool) { return 0, false })

	rec := appGET(t, a, "/mutiny.mkv", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if n := rec.Header().Get("Content-Length"); n != "16777216" {
		t.Errorf("Content-Length = %q, want 16777216", n)
	}
	body, _ := io.ReadAll(rec.Body)
	if len(body) != 16*1048576 {
		t.Errorf("body = %d bytes, want full file", len(body))
	}
}

// TestServeLibraryFileHeadAndUnresolved: HEAD and unknown basenames keep
// their existing behavior under the cap.
func TestServeLibraryFileHeadAndUnresolved(t *testing.T) {
	p := makeSparse(t, 40*1048576, 4*1048576)
	a := newFrontierApp(t, p, func(string) (int64, bool) { return 4 * 1048576, true })

	req := httptest.NewRequest(http.MethodHead, "/mutiny.mkv", nil)
	rec := httptest.NewRecorder()
	if !a.serveLibraryFile(rec, req) {
		t.Fatal("HEAD not handled")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", rec.Code)
	}
	if n := rec.Header().Get("Content-Length"); n != "4194304" {
		t.Errorf("HEAD Content-Length = %q, want 4194304 (frontier)", n)
	}

	if a.serveLibraryFile(rec, httptest.NewRequest(http.MethodGet, "/nope.mkv", nil)) {
		t.Fatal("unresolved basename handled")
	}
}
