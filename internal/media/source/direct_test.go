package source

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
)

func newDirectSource(t *testing.T, path string) *DirectMediaSource {
	t.Helper()
	// Surround policy pinned to disabled (directPolicies): the ac3 default
	// would turn the mp4's aac into an ac3 re-encode and force HLS.
	f := NewMediaSourceFactory(path, defaultReceiverProfile(), directPolicies())
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	d, ok := src.(*DirectMediaSource)
	if !ok {
		t.Fatalf("source = %T, want direct", src)
	}
	done := make(chan struct{})
	var startErr error
	d.Start(0, func(err error, id string) {
		startErr = err
		close(done)
	})
	<-done
	if startErr != nil {
		t.Fatalf("start: %v", startErr)
	}
	t.Cleanup(func() { d.Stop(nil) })
	return d
}

func doGET(t *testing.T, h http.HandlerFunc, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

// TestDirectServingFull: 200 with the entire file.
func TestDirectServingFull(t *testing.T) {
	fx := mediatest.Ensure(t)
	src := newDirectSource(t, fx.MP4)
	fi, _ := os.Stat(fx.MP4)
	rec := doGET(t, src.HandleMediaRequest, "/media?id=whatever", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Accept-Ranges") != "bytes" {
		t.Errorf("Accept-Ranges = %q", rec.Header().Get("Accept-Ranges"))
	}
	if ct := rec.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("Content-Type = %q, want video/mp4", ct)
	}
	if n := rec.Header().Get("Content-Length"); n != strconv.FormatInt(fi.Size(), 10) {
		t.Errorf("Content-Length = %q, want %d", n, fi.Size())
	}
	if rec.Body.Len() != int(fi.Size()) {
		t.Errorf("body length = %d, want %d", rec.Body.Len(), fi.Size())
	}
}

// TestDirectServingRange: 206 partial responses with Content-Range.
func TestDirectServingRange(t *testing.T) {
	fx := mediatest.Ensure(t)
	src := newDirectSource(t, fx.MP4)
	data, _ := os.ReadFile(fx.MP4)
	size := len(data)

	tests := []struct {
		name  string
		rng   string
		start int
		end   int
	}{
		{"open start", "bytes=0-99", 0, 99},
		{"middle", "bytes=1000-1999", 1000, 1999},
		{"open end", "bytes=500-", 500, size - 1},
		{"last byte", "bytes=" + strconv.Itoa(size-1) + "-", size - 1, size - 1},
		{"beyond eof clamps", "bytes=1000-99999999", 1000, size - 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := doGET(t, src.HandleMediaRequest, "/media?id=x", map[string]string{"Range": tc.rng})
			if rec.Code != http.StatusPartialContent {
				t.Fatalf("status = %d, want 206", rec.Code)
			}
			want := "bytes " + strconv.Itoa(tc.start) + "-" + strconv.Itoa(tc.end) + "/" + strconv.Itoa(size)
			if got := rec.Header().Get("Content-Range"); got != want {
				t.Errorf("Content-Range = %q, want %q", got, want)
			}
			if n := rec.Header().Get("Content-Length"); n != strconv.Itoa(tc.end-tc.start+1) {
				t.Errorf("Content-Length = %q", n)
			}
			if !bytes.Equal(rec.Body.Bytes(), data[tc.start:tc.end+1]) {
				t.Errorf("partial body mismatch")
			}
		})
	}
}

// TestDirectServingInvalidRange: the reference answered 500 with the full
// length on unparseable ranges; we keep that.
func TestDirectServingInvalidRange(t *testing.T) {
	fx := mediatest.Ensure(t)
	src := newDirectSource(t, fx.MP4)
	fi, _ := os.Stat(fx.MP4)
	for _, rng := range []string{"bytes=abc-", "bytes=-5", "bogus", "bytes=100-50"} {
		rec := doGET(t, src.HandleMediaRequest, "/media?id=x", map[string]string{"Range": rng})
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("range %q: status = %d, want 500", rng, rec.Code)
		}
		if n := rec.Header().Get("Content-Length"); n != strconv.FormatInt(fi.Size(), 10) {
			t.Errorf("range %q: Content-Length = %q", rng, n)
		}
	}
}

// TestDirectServingContentTypes: by-extension content types (the mkv/webm
// fixtures transcode to HLS, so only the direct mp4 is served here; the
// extension map itself is unit-tested in TestContentTypeHelper).
func TestDirectServingContentTypes(t *testing.T) {
	fx := mediatest.Ensure(t)
	src := newDirectSource(t, fx.MP4)
	rec := doGET(t, src.HandleMediaRequest, "/media?id=x", nil)
	if got := rec.Header().Get("Content-Type"); got != "video/mp4" {
		t.Errorf("Content-Type = %q, want video/mp4", got)
	}
}

// TestDirectSourceMetadata: media info accessors.
func TestDirectSourceMetadata(t *testing.T) {
	fx := mediatest.Ensure(t)
	src := newDirectSource(t, fx.MP4)
	if src.ID() == "" {
		t.Error("empty id")
	}
	if src.Filename() != "sample.mp4" {
		t.Errorf("filename = %q", src.Filename())
	}
	if src.MediaType() != MediaTypeVideo {
		t.Errorf("mediaType = %q", src.MediaType())
	}
	if src.Duration() < 5.5 {
		t.Errorf("duration = %v", src.Duration())
	}
	if w, h := src.TargetResolution(); w != 640 || h != 360 {
		t.Errorf("target = %dx%d", w, h)
	}
	if at := src.AudioTrack(); at == nil || at.Track != 1 {
		t.Errorf("audio track = %+v", at)
	}
	if at := src.AudioTracks(); len(at) != 1 {
		t.Errorf("audio tracks = %+v", at)
	}
	// Streams the whole file on each request.
	rec := doGET(t, src.HandleMediaRequest, "/media?id=x", nil)
	if rec.Body.Len() == 0 {
		t.Error("empty body")
	}
}

// TestParseRange unit coverage.
func TestParseRange(t *testing.T) {
	s, e, err := parseRange("bytes=10-20", 100)
	if err != nil || s != 10 || e != 20 {
		t.Errorf("10-20 = %d,%d,%v", s, e, err)
	}
	s, e, err = parseRange("bytes=10-", 100)
	if err != nil || s != 10 || e != 99 {
		t.Errorf("10- = %d,%d,%v", s, e, err)
	}
	if _, _, err := parseRange("bytes=x-5", 100); err == nil {
		t.Error("expected error for bad start")
	}
	if _, _, err := parseRange("nonsense", 100); err == nil {
		t.Error("expected error for non-bytes range")
	}
}

// TestContentTypeHelper.
func TestContentTypeHelper(t *testing.T) {
	for ext, want := range map[string]string{
		"a.mp4": "video/mp4", "b.mkv": "video/x-matroska", "c.webm": "video/webm",
		"d.avi": "video/x-msvideo", "e.mp3": "audio/mpeg", "f.unknownext": "video/mp4",
		"g.ts": "video/mp2t",
	} {
		if got := contentTypeByPath(ext); got != want {
			t.Errorf("%s: %q, want %q", ext, got, want)
		}
	}
}

// TestDirectSeekNoop: seeks complete immediately for the direct source.
func TestDirectSeekNoop(t *testing.T) {
	fx := mediatest.Ensure(t)
	src := newDirectSource(t, fx.MP4)
	done := make(chan struct{})
	src.SeekSeconds(3, func() { close(done) })
	<-done
}

// TestDirectStreamCopy ensures io.Copy style serving of large responses works
// (writes through the response recorder in chunks).
func TestDirectStreamCopy(t *testing.T) {
	fx := mediatest.Ensure(t)
	src := newDirectSource(t, fx.MP4)
	rec := doGET(t, src.HandleMediaRequest, "/media?id=x", map[string]string{"Range": "bytes=0-1023"})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Body.Len() != 1024 {
		t.Errorf("body = %d bytes", rec.Body.Len())
	}
	if !strings.HasPrefix(rec.Body.String()[4:], "ftyp") { // MP4 brand marker
		t.Errorf("mp4 bytes not served correctly")
	}
}

var _ = io.Discard

// --- in-progress frontier cap (issue #43) -----------------------------------

// newSparseFixture writes [0,written) real bytes then a hole to size - an
// in-progress sequential download as it looks on disk.
func newSparseFixture(t *testing.T, size, written int64) string {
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

// TestDirectServingFrontierCap: with a FrontierFor wired, the servable length
// is capped to the safe prefix - 206 inside it, 416 (Content-Range:
// bytes */<prefix>) past it, full responses capped - and the cap grows with
// the frontier (the thread's live 416→206 flip).
func TestDirectServingFrontierCap(t *testing.T) {
	size := int64(100 * 1048576)
	frontier := int64(10 * 1048576)
	p := newSparseFixture(t, size, 10*1048576)

	src := &DirectMediaSource{
		sourceBase: sourceBase{info: newMediaInfo(p)},
		FrontierFor: func(path string) (int64, bool) {
			return frontier, true
		},
	}
	done := make(chan struct{})
	var startErr error
	src.Start(0, func(err error, id string) { startErr = err; close(done) })
	<-done
	if startErr != nil {
		t.Fatalf("start: %v", startErr)
	}
	t.Cleanup(func() { src.Stop(nil) })

	// Range fully inside the frontier: 206, Content-Range capped at prefix.
	rec := doGET(t, src.HandleMediaRequest, "/media?id=whatever", map[string]string{
		"Range": "bytes=0-1048575",
	})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("inside-frontier status = %d, want 206", rec.Code)
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes 0-1048575/10485760" {
		t.Errorf("Content-Range = %q, want bytes 0-1048575/10485760", cr)
	}
	if rec.Body.Len() != 1048576 {
		t.Errorf("body = %d bytes, want 1048576", rec.Body.Len())
	}

	// Range wholly past the frontier (but inside the file): 416 with the
	// capped resource advertised - the "not available yet" signal.
	rec = doGET(t, src.HandleMediaRequest, "/media?id=whatever", map[string]string{
		"Range": "bytes=20971520-",
	})
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("past-frontier status = %d, want 416", rec.Code)
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes */10485760" {
		t.Errorf("Content-Range = %q, want bytes */10485760", cr)
	}

	// A range straddling the frontier is clamped to it.
	rec = doGET(t, src.HandleMediaRequest, "/media?id=whatever", map[string]string{
		"Range": "bytes=10485750-",
	})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("straddle status = %d, want 206", rec.Code)
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes 10485750-10485759/10485760" {
		t.Errorf("Content-Range = %q, want bytes 10485750-10485759/10485760", cr)
	}

	// Full (no Range) response: Content-Length is the frontier, not the file.
	rec = doGET(t, src.HandleMediaRequest, "/media?id=whatever", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("full status = %d, want 200", rec.Code)
	}
	if n := rec.Header().Get("Content-Length"); n != "10485760" {
		t.Errorf("Content-Length = %q, want 10485760 (frontier)", n)
	}
	if rec.Body.Len() != int(frontier) {
		t.Errorf("body = %d bytes, want %d (frontier)", rec.Body.Len(), frontier)
	}

	// The frontier grows (stream while downloading): the identical past
	// request that 416'd now serves 206 - the thread's live evidence.
	frontier = 25 * 1048576
	rec = doGET(t, src.HandleMediaRequest, "/media?id=whatever", map[string]string{
		"Range": "bytes=20971520-",
	})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("grown-frontier status = %d, want 206 (416→206 flip)", rec.Code)
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes 20971520-26214399/26214400" {
		t.Errorf("Content-Range = %q, want bytes 20971520-26214399/26214400", cr)
	}
}

// TestDirectServingNoFrontier: without a FrontierFor (complete files), the
// source serves the whole file unchanged.
func TestDirectServingNoFrontier(t *testing.T) {
	fx := mediatest.Ensure(t)
	src := newDirectSource(t, fx.MP4)
	fi, _ := os.Stat(fx.MP4)
	rec := doGET(t, src.HandleMediaRequest, "/media?id=whatever", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if n := rec.Header().Get("Content-Length"); n != strconv.FormatInt(fi.Size(), 10) {
		t.Errorf("Content-Length = %q, want %d", n, fi.Size())
	}
}
