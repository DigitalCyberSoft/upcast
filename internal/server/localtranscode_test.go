package server

// localtranscode_test.go covers issue #104: the media serve path decides
// direct-vs-transcode from the requesting browser's stored /client-caps and,
// when the source's video and/or audio codec is undecodable, delivers a
// seekable H.264/AAC HLS transcode at the SAME media URL. These tests drive the
// real factory (ffprobe) over the committed fixtures and, for the end-to-end
// case, real ffmpeg - proving the delivered segment is H.264/AAC via ffprobe.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/localhls"
	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
)

const testClient = "192.0.2.7:5555" // shared RemoteAddr → same caps key

// fixturesDir is internal/media/testdata (a sibling of internal/server).
func fixturesDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "media", "testdata"))
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// appForFixtures builds an App resolving basenames against the fixtures dir.
func appForFixtures(t *testing.T) *App {
	t.Helper()
	if _, err := exec.LookPath(probe.FFprobePath); err != nil {
		t.Skipf("ffprobe unavailable: %v", err)
	}
	dir := fixturesDir(t)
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

func fixtureExists(t *testing.T, name string) bool {
	_, err := os.Stat(filepath.Join(fixturesDir(t), name))
	return err == nil
}

// caps builds a stored codec matrix. formats defaults to the browser-native set
// so container support never masks a codec transcode.
func caps(video, audio []string) clientCapsRequest {
	var req clientCapsRequest
	req.Codecs.Video = video
	req.Codecs.Audio = audio
	req.Formats = []string{"mp4", "webm", "ogg", "matroska,webm", "mov,mp4,m4a,3gp,3g2,mj2", "mp3", "flac"}
	return req
}

// getMedia issues GET /<name> as testClient and returns the response.
func getMedia(a *App, name string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/"+name, nil)
	r.RemoteAddr = testClient
	a.serveLibraryFile(rec, r)
	return rec
}

// storeClientCaps records caps for testClient (the /client-caps post the PWA
// makes before playing).
func storeClientCaps(a *App, req clientCapsRequest) {
	r := httptest.NewRequest(http.MethodPost, "/client-caps?name=x", nil)
	r.RemoteAddr = testClient
	a.storeCaps(r, req)
}

// TestServeDecisionCompatibleDirect: an H.264/AAC MP4 a browser can decode is
// served directly (raw bytes, not a playlist) - no regression for the common
// case or the #43 range path.
func TestServeDecisionCompatibleDirect(t *testing.T) {
	if !fixtureExists(t, "sample.mp4") {
		t.Skip("sample.mp4 fixture missing")
	}
	a := appForFixtures(t)
	storeClientCaps(a, caps([]string{"h264"}, []string{"aac"}))

	res := getMedia(a, "sample.mp4").Result()
	if ct := res.Header.Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("Content-Type = %q, want video/mp4 (direct)", ct)
	}
	if res.Header.Get("Accept-Ranges") != "bytes" {
		t.Errorf("compatible source must keep byte-range serving")
	}
	body, _ := io.ReadAll(res.Body)
	if strings.HasPrefix(string(body), "#EXTM3U") {
		t.Errorf("compatible source was transcoded to HLS, want direct bytes")
	}
}

// TestServeDecisionUnsupportedVideo: an HEVC source a browser cannot decode is
// delivered as an H.264/AAC HLS VOD playlist at the same URL (Boat Story: audio
// plays, video doesn't).
func TestServeDecisionUnsupportedVideo(t *testing.T) {
	if !fixtureExists(t, "sample-hevc.mkv") {
		t.Skip("sample-hevc.mkv fixture missing")
	}
	a := appForFixtures(t)
	// Browser decodes H.264/AAC but not HEVC.
	storeClientCaps(a, caps([]string{"h264"}, []string{"aac"}))

	res := getMedia(a, "sample-hevc.mkv").Result()
	if ct := res.Header.Get("Content-Type"); ct != localhls.PlaylistContentType {
		t.Fatalf("Content-Type = %q, want %q (HLS playlist)", ct, localhls.PlaylistContentType)
	}
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), "#EXTM3U") || !strings.Contains(string(body), "#EXT-X-ENDLIST") {
		t.Errorf("expected a VOD playlist, got:\n%s", body)
	}
	if !strings.Contains(string(body), "hls=seg&n=0") {
		t.Errorf("playlist missing segment URIs:\n%s", body)
	}
}

// TestServeDecisionUnsupportedAudio: an H.264 video whose (selected) audio the
// browser cannot decode is delivered as HLS (Futurama: video plays, audio
// doesn't). The video is fine but must be re-encoded to cut segments.
func TestServeDecisionUnsupportedAudio(t *testing.T) {
	if !fixtureExists(t, "sample.mp4") {
		t.Skip("sample.mp4 fixture missing")
	}
	a := appForFixtures(t)
	// Browser decodes the H.264 video but NOT the AAC audio (stand-in for
	// AC-3/E-AC-3/DTS - the browser advertises only opus here).
	storeClientCaps(a, caps([]string{"h264"}, []string{"opus"}))

	res := getMedia(a, "sample.mp4").Result()
	if ct := res.Header.Get("Content-Type"); ct != localhls.PlaylistContentType {
		t.Fatalf("Content-Type = %q, want %q (HLS playlist for audio transcode)", ct, localhls.PlaylistContentType)
	}
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), "#EXT-X-ENDLIST") {
		t.Errorf("expected a VOD playlist:\n%s", body)
	}
}

// TestServeRemuxOnlyContainerGoesHLS: when the codecs are decodable but the
// browser did NOT advertise the source's container (here: caps advertise no
// container formats, so the H.264/AAC MP4 is "remux-only"), the media is
// delivered as HLS rather than raw bytes. The old contract tried direct
// playback here, betting the browser would demux the container itself; that bet
// fails on iOS/Safari with a .mkv (they never demux Matroska), giving a black
// screen or video-but-silent. Now the client reports container support honestly
// (probeContainer), so a container it can't demux is delivered via HLS like any
// other undecodable source (the "Boat Story shows no video" fix).
func TestServeRemuxOnlyContainerGoesHLS(t *testing.T) {
	if !fixtureExists(t, "sample.mp4") {
		t.Skip("sample.mp4 fixture missing")
	}
	a := appForFixtures(t)
	// Codecs supported, but no container format advertised → the browser can't
	// demux this container itself → HLS delivery, not raw bytes.
	req := caps([]string{"h264"}, []string{"aac"})
	req.Formats = nil
	storeClientCaps(a, req)

	res := getMedia(a, "sample.mp4").Result()
	if ct := res.Header.Get("Content-Type"); ct != localhls.PlaylistContentType {
		t.Fatalf("Content-Type = %q, want %q: a container the browser can't demux must be delivered as HLS", ct, localhls.PlaylistContentType)
	}
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), "#EXTM3U") {
		t.Errorf("expected an HLS playlist for a container the browser can't demux:\n%s", body)
	}
}

// TestServeNoCapsStaysDirect: a client that never posted /client-caps (a cast
// receiver pulling the same /<basename> URL) is served directly even for HEVC -
// the transcode path must never disturb casting.
func TestServeNoCapsStaysDirect(t *testing.T) {
	if !fixtureExists(t, "sample-hevc.mkv") {
		t.Skip("sample-hevc.mkv fixture missing")
	}
	a := appForFixtures(t) // no storeClientCaps

	res := getMedia(a, "sample-hevc.mkv").Result()
	if ct := res.Header.Get("Content-Type"); ct == localhls.PlaylistContentType {
		t.Errorf("no-caps client got an HLS playlist; must stay direct (cast regression)")
	}
	if res.Header.Get("Accept-Ranges") != "bytes" {
		t.Errorf("no-caps client must get direct range serving")
	}
}

// TestServeEndToEndSegmentH264AAC: the full path - GET the playlist, follow a
// segment URL through serveLibraryFile, and prove via ffprobe that the served
// segment bytes are H.264 + AAC.
func TestServeEndToEndSegmentH264AAC(t *testing.T) {
	if _, err := exec.LookPath(localhls.FFmpegPath); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	if !fixtureExists(t, "sample-hevc.mkv") {
		t.Skip("sample-hevc.mkv fixture missing")
	}
	a := appForFixtures(t)
	storeClientCaps(a, caps([]string{"h264"}, []string{"aac"}))

	// Playlist.
	body, _ := io.ReadAll(getMedia(a, "sample-hevc.mkv").Result().Body)
	segURI := firstSegmentURI(t, string(body))

	// Fetch the segment through the real serve path.
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, segURI, nil)
	r.RemoteAddr = testClient
	a.serveLibraryFile(rec, r)
	res := rec.Result()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("segment status = %d, want 200", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); ct != localhls.SegmentContentType {
		t.Errorf("segment Content-Type = %q, want %q", ct, localhls.SegmentContentType)
	}
	seg, _ := io.ReadAll(res.Body)
	if len(seg) == 0 {
		t.Fatal("empty segment")
	}
	out := filepath.Join(t.TempDir(), "seg.ts")
	if err := os.WriteFile(out, seg, 0o644); err != nil {
		t.Fatal(err)
	}
	probed, err := probe.ProbeMedia(out, false)
	if err != nil {
		t.Fatalf("ffprobe segment: %v", err)
	}
	var video, audio string
	for i := range probed.Streams {
		s := &probed.Streams[i]
		if s.CodecType == "video" && video == "" {
			video = s.CodecName
		}
		if s.CodecType == "audio" && audio == "" {
			audio = s.CodecName
		}
	}
	if video != "h264" {
		t.Errorf("served segment video = %q, want h264", video)
	}
	if audio != "aac" {
		t.Errorf("served segment audio = %q, want aac", audio)
	}
}

// firstSegmentURI returns the first "?hls=seg" URI line from a media playlist.
func firstSegmentURI(t *testing.T, playlist string) string {
	t.Helper()
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") && strings.Contains(line, "hls=seg") {
			return line
		}
	}
	t.Fatalf("no segment URI in playlist:\n%s", playlist)
	return ""
}

// TestCopyDelivery: the stream-copy container follows the client's MediaSource,
// not its chip. H.264 rides MPEG-TS; HEVC/AV1 ride fMP4 only when caps.mse lists
// the codec at the source's bit depth; everything else re-encodes.
func TestCopyDelivery(t *testing.T) {
	tv := []string{"h264", "hevc", "hevc10", "av1"}
	for _, tc := range []struct {
		codec, pixFmt string
		mse           []string
		want          localhls.Delivery
	}{
		{"h264", "yuv420p", nil, localhls.CopyTS},
		{"hevc", "yuv420p", tv, localhls.CopyFMP4},
		{"hevc", "yuv420p10le", tv, localhls.CopyFMP4},
		{"hevc", "yuv420p10le", []string{"h264", "hevc"}, localhls.Reencode}, // Main only: no Main10
		{"hevc", "yuv420p", nil, localhls.Reencode},                          // an older client reports no MSE list
		{"hevc", "yuv420p12le", tv, localhls.Reencode},
		{"av1", "yuv420p", tv, localhls.CopyFMP4},
		{"av1", "yuv420p10le", tv, localhls.Reencode}, // needs av1_10
		{"vp9", "yuv420p", tv, localhls.Reencode},
		{"mpeg4", "yuv420p", tv, localhls.Reencode},
	} {
		got, why := copyDelivery(source.SourceVideoTrack{Codec: tc.codec, PixelFormat: tc.pixFmt}, tc.mse)
		if got != tc.want {
			t.Errorf("%s %s mse=%v: %v (%s), want %v", tc.codec, tc.pixFmt, tc.mse, got, why, tc.want)
		}
	}
	for pf, want := range map[string]int{"yuv420p": 8, "nv12": 8, "yuv410p": 8, "yuv420p10le": 10, "p010le": 10, "yuv444p12be": 12} {
		if got := pixelBitDepth(pf); got != want {
			t.Errorf("pixelBitDepth(%q) = %d, want %d", pf, got, want)
		}
	}
}

// TestServeHEVCCopiesToFMP4WhenMSEPlaysIt: a client whose MediaSource plays HEVC
// (the Google TV Streamer) gets the ORIGINAL HEVC stream-copied into fMP4: the
// playlist declares an init segment, the init and the first segment are served
// as video/mp4, and together they probe as HEVC + AAC. Without the MSE report,
// or after the client's recode=1 fallback, the same file re-encodes.
func TestServeHEVCCopiesToFMP4WhenMSEPlaysIt(t *testing.T) {
	if _, err := exec.LookPath(localhls.FFmpegPath); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	if !fixtureExists(t, "sample-hevc.mkv") {
		t.Skip("sample-hevc.mkv fixture missing")
	}
	a := appForFixtures(t)
	tvCaps := caps([]string{"h264", "hevc"}, []string{"aac"})
	tvCaps.MSE.Video = []string{"h264", "hevc", "hevc10"}
	storeClientCaps(a, tvCaps)

	get := func(uri string) *http.Response {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, uri, nil)
		r.RemoteAddr = testClient
		a.serveLibraryFile(rec, r)
		return rec.Result()
	}
	body, _ := io.ReadAll(get("/sample-hevc.mkv?hls=1").Body)
	pl := string(body)
	for _, want := range []string{"#EXT-X-VERSION:7", `#EXT-X-MAP:URI="/sample-hevc.mkv?hls=init&vcopy=fmp4&fmt=3"`, "vcopy=fmp4"} {
		if !strings.Contains(pl, want) {
			t.Fatalf("fMP4 playlist missing %q:\n%s", want, pl)
		}
	}
	initRes := get("/sample-hevc.mkv?hls=init&vcopy=fmp4")
	if initRes.StatusCode != http.StatusOK || initRes.Header.Get("Content-Type") != localhls.FMP4ContentType {
		t.Fatalf("init: status %d type %q", initRes.StatusCode, initRes.Header.Get("Content-Type"))
	}
	init, _ := io.ReadAll(initRes.Body)
	if len(init) < 8 || string(init[4:8]) != "ftyp" {
		t.Fatalf("init segment does not start with ftyp (%d bytes)", len(init))
	}
	segRes := get(firstSegmentURI(t, pl))
	if segRes.StatusCode != http.StatusOK || segRes.Header.Get("Content-Type") != localhls.FMP4ContentType {
		t.Fatalf("segment: status %d type %q", segRes.StatusCode, segRes.Header.Get("Content-Type"))
	}
	seg, _ := io.ReadAll(segRes.Body)
	out := filepath.Join(t.TempDir(), "seg0.mp4")
	if err := os.WriteFile(out, append(init, seg...), 0o644); err != nil {
		t.Fatal(err)
	}
	probed, err := probe.ProbeMedia(out, false)
	if err != nil {
		t.Fatalf("ffprobe init+segment: %v", err)
	}
	var video, audio string
	for i := range probed.Streams {
		s := &probed.Streams[i]
		if s.CodecType == "video" && video == "" {
			video = s.CodecName
		}
		if s.CodecType == "audio" && audio == "" {
			audio = s.CodecName
		}
	}
	if video != "hevc" || audio != "aac" {
		t.Errorf("fMP4 segment = %s/%s, want the original hevc + aac", video, audio)
	}

	// A quality cap the source frame already fits (the TV's Default quality sends
	// one with every title) changes nothing on screen, so the copy still wins; a
	// cap below it needs a downscale, which re-encodes: on a GPU that encodes HEVC,
	// as an HEVC rung cut on the keyframe map (the original's codec family, the
	// same rung the adaptive ladder offers), else as an H.264 fixed-grid encode.
	if pl := readAll(t, get("/sample-hevc.mkv?hls=1&maxh=720")); !strings.Contains(pl, "vcopy=fmp4") || strings.Contains(pl, "maxh=") {
		t.Errorf("a 720p cap over a 360p source must still copy, uncapped:\n%s", pl)
	}
	if pl := readAll(t, get("/sample-hevc.mkv?hls=1&maxh=240")); strings.Contains(pl, "vcopy=fmp4") || strings.Contains(pl, "vcopy=1") || !strings.Contains(pl, "maxh=240") {
		t.Errorf("a 240p cap over a 360p source must downscale (re-encode), not copy:\n%s", pl)
	}

	// The client's fatal-error fallback re-encodes the same file.
	if pl := readAll(t, get("/sample-hevc.mkv?hls=1&recode=1")); strings.Contains(pl, "EXT-X-MAP") || strings.Contains(pl, "vcopy") {
		t.Errorf("recode=1 must re-encode, got:\n%s", pl)
	}
	// A client that does not report MSE HEVC support re-encodes too.
	storeClientCaps(a, caps([]string{"h264", "hevc"}, []string{"aac"}))
	if pl := readAll(t, get("/sample-hevc.mkv?hls=1")); strings.Contains(pl, "EXT-X-MAP") || strings.Contains(pl, "vcopy") {
		t.Errorf("no MSE report must re-encode, got:\n%s", pl)
	}
}

func readAll(t *testing.T, res *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A file whose sound has gaps is not handed to the browser as it is, though it
// plays every codec in it: the browser would let the sound run ahead of the
// picture. Both the preflight answer and the media URL itself must say HLS.
func TestMissingAudioIsNotPlayedDirect(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil || !fixtureExists(t, "sample.mp4") {
		t.Skip("needs ffmpeg and sample.mp4")
	}
	a, dir := appForFixtures(t), t.TempDir()
	src := filepath.Join(fixturesDir(t), "sample.mp4")
	if out, err := exec.Command(ff, "-v", "error", "-y", "-i", src, "-c", "copy", "-bsf:a", "noise=drop='not(mod(n\\,10))*gt(n\\,3)'", filepath.Join(dir, "gappy.mp4")).CombinedOutput(); err != nil {
		t.Skipf("cannot make a file with gaps: %v %s", err, out)
	}
	fixtures := a.ResolveFile
	a.ResolveFile = func(name string) (string, bool) {
		if name == "gappy.mp4" {
			return filepath.Join(dir, name), true
		}
		return fixtures(name)
	}
	req := caps([]string{"h264"}, []string{"aac"})
	storeClientCaps(a, req)
	for name, direct := range map[string]bool{"sample.mp4": true, "gappy.mp4": false} {
		path, _ := a.ResolveFile(name)
		if resp := a.decideClientCaps(path, name, req); resp.Direct != direct || resp.HLS == direct || resp.TranscodeNeeded == direct {
			t.Errorf("%s: direct=%v hls=%v needed=%v, want direct=%v", name, resp.Direct, resp.HLS, resp.TranscodeNeeded, direct)
		}
		ct := getMedia(a, name).Result().Header.Get("Content-Type")
		if got := ct == "video/mp4"; got != direct {
			t.Errorf("GET %s: Content-Type %q, want direct=%v", name, ct, direct)
		}
	}
}

// A file with an Italian track first and an English one second plays in the language
// the viewer listens in: the one the request names, else the one the client stored,
// else the server's. A file with several tracks is never handed over directly, where
// the browser could play only the first.
func TestAudioLanguage(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil || !fixtureExists(t, "sample.mp4") {
		t.Skip("needs ffmpeg and sample.mp4")
	}
	a, file := appForFixtures(t), filepath.Join(t.TempDir(), "two.mp4")
	if out, err := exec.Command(ff, "-v", "error", "-y", "-i", filepath.Join(fixturesDir(t), "sample.mp4"),
		"-map", "0:v:0", "-map", "0:a:0", "-map", "0:a:0", "-c", "copy", "-metadata:s:a:0", "language=ita", "-metadata:s:a:1", "language=eng", file).CombinedOutput(); err != nil {
		t.Fatalf("cannot make a file with two tracks: %v %s", err, out)
	}
	a.ResolveFile = func(string) (string, bool) { return file, true }
	serverLang := ""
	a.PreferredAudioLanguage = func() string { return serverLang }
	req := caps([]string{"h264"}, []string{"aac"})
	get := func(query string) string {
		rec, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/two.mp4"+query, nil)
		r.RemoteAddr = testClient
		a.serveLibraryFile(rec, r)
		return rec.Body.String()
	}
	for _, c := range []struct {
		name, server, client, query string
		english                     bool
	}{
		{"the server's language", "en", "", "?hls=1", true},
		{"the client's language", "it", "eng", "?hls=1", true},
		{"a bare URL too", "en", "", "", true},
		{"a preview", "en", "", "?hls=1&preview=1", true},
		{"every level of the adaptive playlist", "en", "", "?hls=1&abr=1", true},
		{"the first track is it", "en", "it", "?hls=1", false},
		{"the file's own", "en", "orig", "?hls=1", false},
		{"not in the file", "en", "ja", "?hls=1", false},
		{"no preference", "", "", "?hls=1", false},
		{"named in the request", "it", "it", "?hls=1&alang=en", true},
		{"a picked track wins", "en", "en", "?hls=1&alang=en&audio=1", false},
	} {
		serverLang, req.AudioLang = c.server, c.client
		storeClientCaps(a, req)
		body, uris := get(c.query), 0
		for _, line := range strings.Split(body, "\n") {
			if line == "" || line[0] == '#' {
				continue
			}
			uris++
			if strings.Contains(line, "&audio=2") != c.english || (!c.english && strings.Contains(line, "&audio=")) {
				t.Errorf("%s: %s, want English=%v", c.name, line, c.english)
				break
			}
		}
		if uris == 0 {
			t.Errorf("%s: no playlist: %.200s", c.name, body)
		}
	}
	serverLang, req.AudioLang = "en", ""
	rows := a.localAudioRows(file, a.wantsAudio("", req))
	if len(rows) != 2 || rows[0].Default || !rows[1].Default {
		t.Errorf("track list: %+v, want the English one marked", rows)
	}
}
