package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newLocalApp builds an App whose ResolveFile maps a basename to a file in dir
// (the same contract the session manager provides in production).
func newLocalApp(dir string) *App {
	a := NewApp(nil, nil)
	a.ResolveFile = func(name string) (string, bool) {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err != nil {
			return "", false
		}
		return p, true
	}
	return a
}

// TestServeLibraryFileHeaders: the local "This device" <video> needs a MIME
// type + advertised range support, and correct 206 partial content.
func TestServeLibraryFileHeaders(t *testing.T) {
	dir := t.TempDir()
	body := []byte("0123456789abcdef")
	if err := os.WriteFile(filepath.Join(dir, "clip.mp4"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	a := newLocalApp(dir)

	// Full GET.
	rec := httptest.NewRecorder()
	a.serveLibraryFile(rec, httptest.NewRequest(http.MethodGet, "/clip.mp4", nil))
	res := rec.Result()
	if ct := res.Header.Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("Content-Type = %q, want video/mp4", ct)
	}
	if ar := res.Header.Get("Accept-Ranges"); ar != "bytes" {
		t.Errorf("Accept-Ranges = %q, want bytes", ar)
	}
	if res.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", res.StatusCode)
	}

	// Range GET → 206 with the requested slice.
	rec = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/clip.mp4", nil)
	r.Header.Set("Range", "bytes=4-7")
	a.serveLibraryFile(rec, r)
	res = rec.Result()
	if res.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status = %d, want 206", res.StatusCode)
	}
	if cr := res.Header.Get("Content-Range"); cr != "bytes 4-7/16" {
		t.Errorf("Content-Range = %q, want bytes 4-7/16", cr)
	}
	if res.Header.Get("Content-Type") != "video/mp4" || res.Header.Get("Accept-Ranges") != "bytes" {
		t.Errorf("range response missing Content-Type/Accept-Ranges: %v", res.Header)
	}
	got := rec.Body.String()
	if got != "4567" {
		t.Errorf("range body = %q, want 4567", got)
	}
}

func TestLibraryContentType(t *testing.T) {
	cases := map[string]string{
		"a.mp4":  "video/mp4",
		"a.m4v":  "video/mp4",
		"a.mkv":  "video/x-matroska",
		"a.webm": "video/webm",
		"a.avi":  "video/x-msvideo",
	}
	for name, want := range cases {
		if got := libraryContentType(name); got != want {
			t.Errorf("libraryContentType(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestHandleLocalSubtitle: a .vtt sidecar is served as text/vtt; a .srt sidecar
// is converted to WebVTT (header added, comma→dot on timing lines); no sidecar
// → 404.
func TestHandleLocalSubtitle(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "movie.mp4"), "x")
	mustWrite(t, filepath.Join(dir, "movie.vtt"), "WEBVTT\n\n00:00.000 --> 00:01.000\nhi\n")
	mustWrite(t, filepath.Join(dir, "srtonly.mp4"), "x")
	mustWrite(t, filepath.Join(dir, "srtonly.srt"), "1\n00:00:00,000 --> 00:00:01,000\nhi\n")
	mustWrite(t, filepath.Join(dir, "bare.mp4"), "x")
	a := newLocalApp(dir)

	// .vtt sidecar.
	res := doSub(a, "movie.mp4")
	if res.Code != 200 || !strings.HasPrefix(res.Header().Get("Content-Type"), "text/vtt") {
		t.Fatalf("vtt: code=%d ct=%q", res.Code, res.Header().Get("Content-Type"))
	}
	if !strings.HasPrefix(res.Body.String(), "WEBVTT") {
		t.Errorf("vtt body missing WEBVTT: %q", res.Body.String())
	}

	// .srt sidecar → converted.
	res = doSub(a, "srtonly.mp4")
	if res.Code != 200 {
		t.Fatalf("srt: code=%d", res.Code)
	}
	b := res.Body.String()
	if !strings.HasPrefix(b, "WEBVTT") {
		t.Errorf("srt not given WEBVTT header: %q", b)
	}
	if !strings.Contains(b, "00:00:00.000 --> 00:00:01.000") {
		t.Errorf("srt timing not converted comma→dot: %q", b)
	}

	// no sidecar → 404.
	if res = doSub(a, "bare.mp4"); res.Code != http.StatusNotFound {
		t.Errorf("bare: code=%d, want 404", res.Code)
	}
	// unknown media → 404.
	if res = doSub(a, "nope.mp4"); res.Code != http.StatusNotFound {
		t.Errorf("nope: code=%d, want 404", res.Code)
	}
}

func doSub(a *App, name string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	a.handleLocalSubtitle(rec, httptest.NewRequest(http.MethodGet, "/local-subtitle?name="+name, nil))
	return rec
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
