package keystone

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestMockReceiverServesContract asserts the mock page serves and still carries
// the HARNESS contract. The receiver UI (browse screens + controls) lives in the
// SHARED patch now (receiver-patch.js, checked separately below); the mock is a
// thin harness: the intro + player views, the media element + loading screen +
// subtitle overlay, the endpoints the media engine drives, and it loads the
// patch. If an edit drops one, this fails instead of the mock silently losing
// the media engine or the patch loader.
func TestMockReceiverServesContract(t *testing.T) {
	h := newHarness(t, nil)

	resp, err := http.Get(h.srv.URL + "/mock-receiver")
	if err != nil {
		t.Fatalf("GET /mock-receiver: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mock-receiver = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	html := string(body)

	for _, needle := range []string{
		// harness: intro + player views, media element, loading + subtitle overlay
		`id="intro-video"`, `id="player-view"`, `id="video"`, `id="loading"`, `id="subtitle"`, `id="toast"`,
		"window.UPCAST_MOCK", // the harness identifies itself so the patch plays in-browser
		// endpoints the media engine drives
		"/receiver-intro.mp4",       // startup intro
		"/mock-receiver/sample.mp4", // demo / fallback playback source
		"/local-tracks?name=",       // real subtitle + audio tracks of the selected file
		"/client-caps?name=",        // codec preflight (direct vs HLS transcode)
		"/art?",                     // loading-screen backdrop
		"/receiver-patch.js",        // the harness loads the shared UI patch
		// CDN-patch compat stubs
		`id="video-view"`, `id="splash-view"`,
	} {
		if !strings.Contains(html, needle) {
			t.Errorf("mock harness missing contract hook %q", needle)
		}
	}

	// The SHARED patch carries the receiver UI (one codebase: browse + controls).
	pr, err := http.Get(h.srv.URL + "/receiver-patch.js")
	if err != nil {
		t.Fatalf("GET /receiver-patch.js: %v", err)
	}
	pb, _ := io.ReadAll(pr.Body)
	pr.Body.Close()
	if pr.StatusCode != http.StatusOK {
		t.Fatalf("GET /receiver-patch.js = %d, want 200", pr.StatusCode)
	}
	patch := string(pb)
	for _, needle := range []string{
		"var UPCAST_BASE=",                             // per-host base prepended by the handler
		"var UPCAST_PATCH_VER=",                        // version prepend for the graceful hot-swap
		"__upcastPatchTeardown",                        // unmount hook for the hot-swap
		"upcast-browse",                                // the browse overlay the patch builds
		"home-rows", "lib-grid", "ep-list", "dt-title", // browse sub-views
		"upcast-ctl",                                                            // the control overlay
		"/load-media?mediaId",                                                   // the select-to-play beacon seam
		"/mock-receiver/library", "/progress?recent=1", "/mock-receiver/scores", // browse data
	} {
		if !strings.Contains(patch, needle) {
			t.Errorf("receiver patch missing contract hook %q", needle)
		}
	}

	// The scrub-preview sprite serves as a real JPEG.
	tr, err := http.Get(h.srv.URL + "/mock-receiver/thumbs.jpg")
	if err != nil {
		t.Fatalf("GET thumbs.jpg: %v", err)
	}
	tb, _ := io.ReadAll(tr.Body)
	tr.Body.Close()
	if tr.StatusCode != http.StatusOK || tr.Header.Get("Content-Type") != "image/jpeg" {
		t.Errorf("thumbs.jpg = %d %q, want 200 image/jpeg", tr.StatusCode, tr.Header.Get("Content-Type"))
	}
	if len(tb) < 10000 || tb[0] != 0xFF || tb[1] != 0xD8 {
		t.Errorf("thumbs.jpg not a real JPEG (%d bytes, magic %x %x)", len(tb), tb[0], tb[1])
	}

	// The brand logo serves as a real PNG.
	lr, err := http.Get(h.srv.URL + "/mock-receiver/logo.png")
	if err != nil {
		t.Fatalf("GET logo.png: %v", err)
	}
	lb, _ := io.ReadAll(lr.Body)
	lr.Body.Close()
	if lr.StatusCode != http.StatusOK || lr.Header.Get("Content-Type") != "image/png" {
		t.Errorf("logo.png = %d %q, want 200 image/png", lr.StatusCode, lr.Header.Get("Content-Type"))
	}
	if len(lb) < 1000 || string(lb[1:4]) != "PNG" {
		t.Errorf("logo.png not a real PNG (%d bytes, magic %q)", len(lb), lb[1:4])
	}

	// The loopback library list serves JSON (httptest requests are loopback).
	xr, err := http.Get(h.srv.URL + "/mock-receiver/library")
	if err != nil {
		t.Fatalf("GET /mock-receiver/library: %v", err)
	}
	xb, _ := io.ReadAll(xr.Body)
	xr.Body.Close()
	if xr.StatusCode != http.StatusOK || !strings.Contains(string(xb), "\"success\"") {
		t.Errorf("/mock-receiver/library = %d %q, want 200 with success field", xr.StatusCode, string(xb))
	}
}

// TestMockReceiverClipsRange asserts both embedded clips serve real MP4 bytes
// and honor Range requests (the browser scrubs / starts mid-file by asking for
// byte ranges) - a 200-only handler would break seeking and progressive start.
func TestMockReceiverClipsRange(t *testing.T) {
	h := newHarness(t, nil)
	for _, path := range []string{"/mock-receiver/sample.mp4", "/receiver-intro.mp4"} {
		resp, err := http.Get(h.srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		full, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s = %d, want 200", path, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "video/mp4" {
			t.Errorf("%s Content-Type = %q, want video/mp4", path, ct)
		}
		if len(full) < 100000 {
			t.Fatalf("%s is %d bytes, want a real clip", path, len(full))
		}
		if string(full[4:8]) != "ftyp" {
			t.Errorf("%s is not an MP4 (no ftyp box: %q)", path, full[4:8])
		}

		req, _ := http.NewRequest(http.MethodGet, h.srv.URL+path, nil)
		req.Header.Set("Range", "bytes=0-99")
		pr, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("range GET %s: %v", path, err)
		}
		part, _ := io.ReadAll(pr.Body)
		pr.Body.Close()
		if pr.StatusCode != http.StatusPartialContent {
			t.Fatalf("range GET %s = %d, want 206", path, pr.StatusCode)
		}
		if len(part) != 100 {
			t.Errorf("range %s body = %d bytes, want 100", path, len(part))
		}
	}
}
