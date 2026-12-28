package source

// hls_seekable_test.go covers the seekable VOD cast pipeline end to end
// against a real generated fixture: the map-built VOD playlist, on-demand
// segment production (including a far seek = run restart), the absolute
// timeline flag, and teardown.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
)

// startSeekableHLS runs the factory flow with the seekable pipeline forced on.
func startSeekableHLS(t *testing.T, path string) *TranscodeMediaSource {
	t.Helper()
	prev := SeekableEnabled
	SeekableEnabled = true
	t.Cleanup(func() { SeekableEnabled = prev })
	f := NewMediaSourceFactory(path, defaultReceiverProfile(), DefaultPolicies())
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	hls, ok := src.(*TranscodeMediaSource)
	if !ok {
		t.Fatalf("source is %T, want TranscodeMediaSource", src)
	}
	done := make(chan error, 1)
	hls.Start(0, func(err error, _ string) { done <- err })
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("start: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("start timed out")
	}
	t.Cleanup(func() {
		stopped := make(chan struct{})
		hls.Stop(func() { close(stopped) })
		select {
		case <-stopped:
		case <-time.After(30 * time.Second):
			t.Error("stop timed out")
		}
	})
	return hls
}

func seekableGET(t *testing.T, hls *TranscodeMediaSource, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/media?id="+hls.ID()+"&"+query, nil)
	rec := httptest.NewRecorder()
	hls.HandleMediaRequest(rec, req)
	return rec
}

func TestSeekableVODPlaylistAndTimeline(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startSeekableHLS(t, fx.MKV)
	if !hls.seekable || hls.segMap == nil {
		t.Fatal("seekable pipeline did not engage on a real file")
	}
	if !hls.AbsoluteTimeline() {
		t.Fatal("AbsoluteTimeline must be true in seekable mode")
	}
	// Master playlist lists the primary (and any ABR variants) as usual.
	master := seekableGET(t, hls, "").Body.String()
	if !strings.Contains(master, "#EXT-X-STREAM-INF:") ||
		!strings.Contains(master, "dir="+hls.chunksDir) {
		t.Fatalf("master playlist wrong:\n%s", master)
	}
	// The media playlist is the COMPLETE VOD timeline: every segment, ENDLIST
	// terminated - the receiver (and the TV remote) can seek anywhere in it.
	body := seekableGET(t, hls, "file=playlist&dir="+hls.chunksDir).Body.String()
	for _, want := range []string{
		"#EXT-X-PLAYLIST-TYPE:VOD",
		"#EXT-X-ENDLIST",
		"#EXT-X-MEDIA-SEQUENCE:0",
		"media?id=" + hls.ID() + "&dir=" + hls.chunksDir + "&file=c0000000000.ts",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("VOD playlist missing %q:\n%s", want, body)
		}
	}
	if n := strings.Count(body, "#EXTINF:"); n != hls.segMap.Count() {
		t.Fatalf("playlist has %d EXTINF, want the full map (%d)", n, hls.segMap.Count())
	}
}

func TestSeekableSegmentsOnDemand(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startSeekableHLS(t, fx.MKV)
	// Segment 0 (already produced by the startup buffer).
	rec := seekableGET(t, hls, "dir="+hls.chunksDir+"&file="+SegName(0))
	if rec.Code != http.StatusOK || rec.Body.Len() < 188*3 {
		t.Fatalf("segment 0: code=%d len=%d", rec.Code, rec.Body.Len())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "video/MP2T" {
		t.Errorf("Content-Type = %q", ct)
	}
	if rec.Body.Bytes()[0] != 0x47 {
		t.Error("segment does not start on a TS sync byte")
	}
	// The LAST segment: a far request (a seek) - the store must restart the
	// run there and produce it on demand.
	last := hls.segMap.Count() - 1
	rec = seekableGET(t, hls, "dir="+hls.chunksDir+"&file="+SegName(last))
	if rec.Code != http.StatusOK || rec.Body.Len() < 188*3 {
		t.Fatalf("far segment %d: code=%d len=%d", last, rec.Code, rec.Body.Len())
	}
	// Unknown dir / bogus names are refused.
	if code := seekableGET(t, hls, "dir=/etc&file="+SegName(0)).Code; code != http.StatusNotFound {
		t.Errorf("wrong dir served: %d", code)
	}
	if code := seekableGET(t, hls, "dir="+hls.chunksDir+"&file=zzz.ts").Code; code != http.StatusNotFound {
		t.Errorf("bogus segment name served: %d", code)
	}
}

func TestSeekableSeekIsNoRestart(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startSeekableHLS(t, fx.MKV)
	// SeekSeconds must return immediately (no transcode restart, no reload) -
	// the receiver drives the actual seek by requesting segments.
	done := make(chan struct{})
	hls.SeekSeconds(hls.segMap.Duration()/2, func() { close(done) })
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("seekable SeekSeconds must complete immediately")
	}
	if hls.mod != nil {
		t.Error("seekable mode must not create a live-pipeline Module")
	}
}
