package keystone

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// A 600x900 WebP, the format most cached posters are in.
const webpPoster = "UklGRlYEAABXRUJQVlA4IEoEAACweQCdASpYAoQDPxGIwVosKSckIAgBgCIJaW7hd2Ee3AAAE9gHvtk5D32ych77ZOQ99snIe+2TkPfbJyHvtk5D32ych8CMi2HRCYA+hfTRZnzL9YX0u2KbJosz5l+sL6aLM+ZfrC+l2xTZi3gUmH2qvxYQZgZuoWoWoQmAPfbJyHvtk5D32ych77ZOQ99snIe+2TkPfbJyHvtk5H/PJyHvtk5D32ych77ZOQ+A/S7Xi5OQ99snIe+2TkPfbMZae2TkPfbJyHvtk5D32ycj/nk5D32ych77ZOQ99snIfAfpdrxcnIe+2TkPfbJyHvtmMtPbJyHvtk5D32ych77ZOR/zych77ZOQ99snIe+2TkPgP0u14uTkPfbJyHvtk5D32zGWntk5D32ych77ZOQ99snI/55OQ99snIe+2TkPfbJyHwH6Xa8XJyHvtk5D32ych77ZjLT2ych77ZOQ99snIe+2Tkf88nIe+2TkPfbJyHvtk5D4D9LteLk5D32ych77ZOQ99sxlp7ZOQ99snIe+2TkPfbJyP+eTkPfbJyHvtk5D32ych8B+l2vFych77ZOQ99snIe+2Yy09snIe+2TkPfbJyHvtk5H/PJyHvtk5D32ych77ZOQ+A/S7Xi5OQ99snIe+2TkPfbMZae2TkPfbJyHvtk5D32ycj/nk5D32ych77ZOQ99snIfAfpdrxcnIe+2TkPfbJyHvtmMtPbJyHvtk5D32ych77ZOR/zych77ZOQ99snIe+2TkPgP0u14uTkPfbJyHvtk5D32zGWntk5D32ych77ZOQ99snI/55OQ99snIe+2TkPfbJyHwH6Xa8XJyHvtk5D32ych77ZjLT2ych77ZOQ99snIe+2Tkf88nIe+2TkPfbJyHvtk5D4D9LteLk5D32ych77ZOQ99sxlp7ZOQ99snIe+2TkPfbJyP+eTkPfbJyHvtk5D32ych8B+l2vFych77ZOQ99snIe+2Yy09snIe+2TkPfbJyHvtk5H/PJyHvtk5D32ych77ZOQ+A/S7Xi5OQ99snIe+2TkPfbMZae2TkPfbJyHvtk5D32ycj/nk5D32ych77ZOQ99snIfAfpdrxcnIe+2TkPfbJyHvtmMtPbJyHvtk5D32ych77ZOR/zych77ZOQ99snIe+2TkPgP0u14uTkPfbJyHvtk5D32zGWntk5D32ych77ZOQ99snI/55OQ99snIe+2TkPfbJyHwH6Xa8XJyHvtk5D32ych77ZjLT2ych77ZOQ99snIe+2Tkf88nIe+2TkPfbJyHvtk5D4D9LteLk5D32ych77ZOQ9YAAP7/dVf//8K1vZ7A9dX/9Q4pDwXjITvx9MhO/H0yE78fTITvx9MhO/H0yE78fTITvx9CeJcKAAcxQYEsYFQCIgQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="

func jpegB64(t *testing.T, w, h int) string {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

func artHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, nil)
	h.ks.ArtCap = 1
	h.library.docs = []*LibraryDoc{{Type: "movie", Path: "/movies/A.mkv", Title: "A"}}
	return h
}

func (h *harness) raw(t *testing.T, path string, hdr map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", h.srv.URL+path, nil)
	req.Header.Set("Accept-Encoding", "identity")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return r, b
}

const artQ = "&keystoneId=receiver&keystoneVersion=2&path=%2Fmovies%2FA.mkv"

func TestArtRawIsSizedForTheTile(t *testing.T) {
	for _, tc := range []struct {
		name, art, w string
		wantW, wantH int
		wantType     string
	}{
		{"webp poster scaled", webpPoster, "300", 300, 450, "image/jpeg"},
		{"jpeg poster scaled", "", "300", 300, 450, "image/jpeg"},
		{"already narrow: untouched", webpPoster, "", 600, 900, "image/webp"},
	} {
		h := artHarness(t)
		art := tc.art
		if art == "" {
			art = jpegB64(t, 500, 750)
		}
		h.ks.SeriesPoster = func(string) string { return art }
		r, b := h.raw(t, "/art?raw=1&role=card&w="+tc.w+artQ, nil)
		if r.StatusCode != 200 || r.Header.Get("Content-Type") != tc.wantType {
			t.Fatalf("%s: status %d type %q", tc.name, r.StatusCode, r.Header.Get("Content-Type"))
		}
		cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
		if err != nil || cfg.Width != tc.wantW || cfg.Height != tc.wantH {
			t.Errorf("%s: %dx%d err %v, want %dx%d", tc.name, cfg.Width, cfg.Height, err, tc.wantW, tc.wantH)
		}
		if cc := r.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
			t.Errorf("%s: a real poster must cache for good, got %q", tc.name, cc)
		}
	}
}

// role=card falls back cover -> poster -> video frame in ONE request, and a frame
// standing in for a poster that may still be found is cached for a day, not a month.
func TestArtCardFallsBackInOneRequest(t *testing.T) {
	h := artHarness(t)
	h.ks.SeriesPoster = func(string) string { return "" }
	h.ks.Poster = func(string) string { return "" }
	h.ks.Screenshot = func(string) string { return jpegB64(t, 284, 160) }
	r, b := h.raw(t, "/art?raw=1&role=card&w=300"+artQ, nil)
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(b)); r.StatusCode != 200 || err != nil || cfg.Width != 284 {
		t.Fatalf("frame fallback: status %d width %d err %v", r.StatusCode, cfg.Width, err)
	}
	if cc := r.Header.Get("Cache-Control"); strings.Contains(cc, "immutable") || !strings.Contains(cc, "max-age=86400") {
		t.Errorf("a stand-in frame must not be cached for good, got %q", cc)
	}
	h.ks.Poster = func(string) string { return jpegB64(t, 500, 750) }
	if r, _ := h.raw(t, "/art?raw=1&role=card&w=300"+artQ, nil); !strings.Contains(r.Header.Get("Cache-Control"), "immutable") {
		t.Errorf("the title's own poster is settled art, got %q", r.Header.Get("Cache-Control"))
	}
}

func TestArtRawRefusals(t *testing.T) {
	h := artHarness(t)
	h.ks.SeriesPoster = func(string) string { return "" }
	h.ks.Screenshot = func(string) string { return "" }
	for _, tc := range []struct {
		name, path string
		want       int
	}{
		{"no art", "/art?raw=1&role=card&w=300" + artQ, 404},
		{"no backdrop", "/art?raw=1&role=backdrop" + artQ, 404},
		{"not in library", "/art?raw=1&keystoneId=r&keystoneVersion=2&path=" + url.QueryEscape("/etc/passwd"), 404},
	} {
		if r, _ := h.raw(t, tc.path, nil); r.StatusCode != tc.want || r.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: status %d cache %q, want %d no-store", tc.name, r.StatusCode, r.Header.Get("Cache-Control"), tc.want)
		}
	}
	h.ks.Screenshot = func(string) string { return jpegB64(t, 500, 750) }
	if r, _ := h.raw(t, "/art?raw=1&w=4000"+artQ, nil); r.StatusCode != 400 {
		t.Errorf("a width outside the fixed set = %d, want 400", r.StatusCode)
	}
	// A truncated image is an error the TV sees, so it can ask another server.
	full, _ := base64.StdEncoding.DecodeString(jpegB64(t, 500, 750))
	h.ks.Screenshot = func(string) string { return base64.StdEncoding.EncodeToString(full[:len(full)/2]) }
	if r, _ := h.raw(t, "/art?raw=1&w=300"+artQ, nil); r.StatusCode != 500 || r.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("truncated image: status %d cache %q, want 500 no-store", r.StatusCode, r.Header.Get("Cache-Control"))
	}
}

func TestLibraryAndPatchGzipWhenAccepted(t *testing.T) {
	h := artHarness(t)
	for i := 0; i < 50; i++ {
		h.library.docs = append(h.library.docs, &LibraryDoc{Type: "movie", Path: "/movies/" + strings.Repeat("x", i+1) + ".mkv", Title: "T"})
	}
	for _, p := range []string{"/mock-receiver/library?all=1", "/receiver-patch.js"} {
		rp, plain := h.raw(t, p, nil)
		rz, packed := h.raw(t, p, map[string]string{"Accept-Encoding": "gzip"})
		if rp.Header.Get("Content-Encoding") != "" || rz.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("%s: encodings %q / %q", p, rp.Header.Get("Content-Encoding"), rz.Header.Get("Content-Encoding"))
		}
		zr, err := gzip.NewReader(bytes.NewReader(packed))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if got, err := io.ReadAll(zr); err != nil || !bytes.Equal(got, plain) {
			t.Errorf("%s: gzipped body differs from the plain one (err %v)", p, err)
		}
		if len(packed)*2 > len(plain) {
			t.Errorf("%s: %d bytes gzipped from %d", p, len(packed), len(plain))
		}
	}
	var lib map[string]interface{}
	_, b := h.raw(t, "/mock-receiver/library?all=1", nil)
	if err := json.Unmarshal(b, &lib); err != nil || lib["artRaw"] != true {
		t.Errorf("library must advertise artRaw: %v err %v", lib["artRaw"], err)
	}
}

// Only the URL that names exactly the current patch and build may be cached: a
// cached stale patch would keep a TV on old code.
func TestReceiverPatchCacheableOnlyByItsOwnVersion(t *testing.T) {
	h := newHarness(t, nil)
	v, b := receiverPatchVersion(), h.ks.receiverPatchBuild()
	if r, _ := h.raw(t, "/receiver-patch.js?v="+v+"&b="+b, nil); !strings.Contains(r.Header.Get("Cache-Control"), "immutable") {
		t.Errorf("current version+build: %q", r.Header.Get("Cache-Control"))
	}
	for _, q := range []string{"", "?v=" + v, "?v=old&b=" + b, "?v=" + v + "&b=old"} {
		if r, _ := h.raw(t, "/receiver-patch.js"+q, nil); r.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%q must not be cached: %q", q, r.Header.Get("Cache-Control"))
		}
	}
	for _, p := range []string{"/mock-receiver", "/receiver-patch-version.js"} {
		if _, body := h.raw(t, p, nil); !strings.Contains(string(body), v) || !strings.Contains(string(body), b) {
			t.Errorf("%s must hand out the current version and build", p)
		}
	}
}
