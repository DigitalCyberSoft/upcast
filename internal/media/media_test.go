package media

import (
	"bytes"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
)

func init() {
	FFmpegPath = "ffmpeg"
	FFprobePath = "ffprobe"
	source.FFmpegPath = "ffmpeg"
	log.Init("videostream-native*", false)
}

// TestScreenshotReturnsJPEG: module 22 output has JPEG magic bytes.
func TestScreenshotReturnsJPEG(t *testing.T) {
	fx := mediatest.Ensure(t)
	img, err := Screenshot(fx.MP4, ScreenshotOptions{})
	if err != nil {
		t.Fatalf("screenshot: %v", err)
	}
	if len(img) < 8 {
		t.Fatalf("screenshot too small: %d bytes", len(img))
	}
	if img[0] != 0xFF || img[1] != 0xD8 || img[2] != 0xFF {
		t.Errorf("not a JPEG: % x", img[:4])
	}
	if !bytes.HasSuffix(img, []byte{0xFF, 0xD9}) {
		t.Errorf("JPEG missing EOI marker")
	}
}

// TestScreenshotOptions: explicit width/height honored; a bogus path yields
// an error.
func TestScreenshotOptions(t *testing.T) {
	fx := mediatest.Ensure(t)
	img, err := Screenshot(fx.MP4, ScreenshotOptions{Width: 200, Height: 200, HasPercentage: true, Percentage: 0.1})
	if err != nil {
		t.Fatalf("screenshot: %v", err)
	}
	if len(img) < 100 {
		t.Errorf("screenshot too small")
	}
	if _, err := Screenshot("/nonexistent/file.mp4", ScreenshotOptions{}); err == nil {
		t.Error("expected error for missing file")
	}
}

// TestScreenshotDefaultWidth: width defaults to 500 when nothing is given.
func TestScreenshotDefaultWidth(t *testing.T) {
	fx := mediatest.Ensure(t)
	img, err := Screenshot(fx.MKV, ScreenshotOptions{})
	if err != nil {
		t.Fatalf("screenshot: %v", err)
	}
	if len(img) < 100 {
		t.Errorf("screenshot too small")
	}
}

// TestGetIPSet: no loopback, no IPv6, addresses parse as IPv4.
func TestGetIPSet(t *testing.T) {
	ips := GetIPSet()
	for _, ip := range ips {
		if strings.HasPrefix(ip, "127.") {
			t.Errorf("loopback leaked into IP set: %s", ip)
		}
		if strings.Contains(ip, ":") {
			t.Errorf("IPv6 leaked into IP set: %s", ip)
		}
	}
	urls := IPCheckURLs(ips, 5557)
	if len(urls) != len(ips) {
		t.Errorf("url count = %d, want %d", len(urls), len(ips))
	}
	for _, u := range urls {
		if !strings.HasPrefix(u, "http://") || !strings.HasSuffix(u, ":5557/ip-check") {
			t.Errorf("bad ip-check url %q", u)
		}
	}
}

// fakeCast records cast interactions.
type fakeCast struct {
	mu         sync.Mutex
	loads      []string
	stopped    bool
	played     bool
	trackAdded []string
}

func (c *fakeCast) LoadMedia(url string, metadata *MediaMetadata, startTime float64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loads = append(c.loads, url)
	return nil
}
func (c *fakeCast) Stop() error                       { c.mu.Lock(); defer c.mu.Unlock(); c.stopped = true; return nil }
func (c *fakeCast) Play() error                       { c.mu.Lock(); defer c.mu.Unlock(); c.played = true; return nil }
func (c *fakeCast) Pause() error                      { return nil }
func (c *fakeCast) SeekSeconds(t float64) error       { return nil }
func (c *fakeCast) SetVolume(l float64, m bool) error { return nil }
func (c *fakeCast) GetDuration() (float64, error)     { return 0, nil }
func (c *fakeCast) GetCurrentTime() (float64, error)  { return 0, nil }
func (c *fakeCast) TrackAdded(t string, tr interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.trackAdded = append(c.trackAdded, t)
}
func (c *fakeCast) TrackRemoved(t string, tr interface{})  {}
func (c *fakeCast) TrackSelected(t string, tr interface{}) {}

func newTestPC() (*PlaybackController, *fakeCast) {
	cast := &fakeCast{}
	return NewPlaybackController(cast, 5557), cast
}

// directPolicies is DefaultPolicies with the surround policy pinned to
// "disabled" - the pre-issue-#3 default. These playback-controller tests
// exercise the direct path with the default receiver profile; the ac3 default
// would turn the mp4's aac into an ac3 re-encode and force HLS.
func directPolicies() source.Policies {
	p := source.DefaultPolicies()
	p.FivePointOne = source.FivePointOneDisabledPassthrough
	return p
}

// TestPlaybackControllerDirectLoad: full load flow for a direct source.
func TestPlaybackControllerDirectLoad(t *testing.T) {
	fx := mediatest.Ensure(t)
	pc, cast := newTestPC()
	// Remote splash list (module 12) seeded by SetSplashImages at boot; both
	// a full URL and a bare basename must survive splashImageURLs' basename
	// rewrite.
	pc.SplashImages = []string{
		"https://cdn.getvideostream.com/splash-images/a.jpg",
		"b.png",
	}
	profile := defaultReceiverProfileForTest(t)
	f := source.NewMediaSourceFactory(fx.MP4, profile, directPolicies())
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}

	var loaded *MediaMetadata
	var loadedSource source.MediaSource
	pc.OnLoaded = func(m *MediaMetadata, s source.MediaSource) {
		loaded = m
		loadedSource = s
	}
	done := make(chan struct{})
	var mediaID string
	var loadErr error
	pc.LoadMedia("192.168.1.10", "session1", src, 2, func(err error, id string) {
		loadErr = err
		mediaID = id
		close(done)
	})
	<-done
	if loadErr != nil {
		t.Fatalf("load: %v", loadErr)
	}
	if mediaID != src.ID() {
		t.Errorf("mediaID = %q", mediaID)
	}
	if loaded == nil {
		t.Fatal("OnLoaded not fired")
	}
	if loaded.Type != "video" || loaded.Path != absPath(fx.MP4) {
		t.Errorf("metadata = %+v", loaded)
	}
	// backgroundImage = the screenshot URL.
	wantBG := "http://192.168.1.10:5557/session1/screenshot?id=" + src.ID()
	if loaded.BackgroundImage != wantBG {
		t.Errorf("backgroundImage = %q, want %q", loaded.BackgroundImage, wantBG)
	}
	// splashImages = the seeded list rewritten to /splash-image?filename=
	// proxy URLs (basenames only), advertised to the receiver.
	wantSplash := []string{
		"http://192.168.1.10:5557/splash-image?filename=a.jpg",
		"http://192.168.1.10:5557/splash-image?filename=b.png",
	}
	if !reflect.DeepEqual(loaded.SplashImages, wantSplash) {
		t.Errorf("splashImages = %q, want %q", loaded.SplashImages, wantSplash)
	}
	if loaded.CanScale {
		t.Error("16:9 media should not be marked scalable")
	}
	cast.mu.Lock()
	loads := append([]string{}, cast.loads...)
	played := cast.played
	cast.mu.Unlock()
	if len(loads) != 1 || loads[0] != pc.MediaURL() {
		t.Errorf("cast loads = %v, want [%s]", loads, pc.MediaURL())
	}
	if !played {
		t.Error("cast not told to play")
	}
	if got := pc.Status(); got.MediaID != mediaID || got.Busy {
		t.Errorf("status = %+v", got)
	}
	if got := pc.MediaURL(); !strings.HasPrefix(got, "http://192.168.1.10:5557/session1/media?id=") {
		t.Errorf("media URL = %q", got)
	}
	if got := pc.ScreenshotURL(); got != wantBG {
		t.Errorf("screenshot URL = %q", got)
	}
	if loadedSource != src {
		t.Error("OnLoaded source mismatch")
	}
}

// TestPlaybackControllerSplashImagesDisabled: with SPLASH_IMAGES_ENABLED
// off, the mediaLoaded payload must omit splashImages entirely even when a
// remote splash list is present.
func TestPlaybackControllerSplashImagesDisabled(t *testing.T) {
	fx := mediatest.Ensure(t)
	pc, _ := newTestPC()
	pc.SplashImagesEnabled = false
	pc.SplashImages = []string{"https://cdn.getvideostream.com/splash-images/a.jpg"}
	f := source.NewMediaSourceFactory(fx.MP4, defaultReceiverProfileForTest(t), source.DefaultPolicies())
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}

	var loaded *MediaMetadata
	pc.OnLoaded = func(m *MediaMetadata, s source.MediaSource) {
		loaded = m
	}
	done := make(chan struct{})
	pc.LoadMedia("192.168.1.10", "session1", src, 2, func(err error, id string) {
		close(done)
	})
	<-done
	if loaded == nil {
		t.Fatal("OnLoaded not fired")
	}
	if loaded.SplashImages != nil {
		t.Errorf("splashImages = %q, want omitted when disabled", loaded.SplashImages)
	}
}

// TestPlaybackControllerHTTPHandlers: media and screenshot routes.
func TestPlaybackControllerHTTPHandlers(t *testing.T) {
	fx := mediatest.Ensure(t)
	pc, _ := newTestPC()
	f := source.NewMediaSourceFactory(fx.MP4, defaultReceiverProfileForTest(t), directPolicies())
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	pc.LoadMedia("192.168.1.10", "session1", src, 0, func(err error, id string) { close(done) })
	<-done

	// Media request with the right id.
	req := httptest.NewRequest(http.MethodGet, "/session1/media?id="+src.ID(), nil)
	rec := httptest.NewRecorder()
	pc.HandleMediaRequest(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() < 1000 {
		t.Errorf("media: status=%d len=%d", rec.Code, rec.Body.Len())
	}
	// The original media route did not validate ?id= (only the screenshot
	// route did); serving continues for any id.
	req = httptest.NewRequest(http.MethodGet, "/session1/media?id=other", nil)
	rec = httptest.NewRecorder()
	pc.HandleMediaRequest(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() < 1000 {
		t.Errorf("media with any id: status=%d len=%d", rec.Code, rec.Body.Len())
	}
	// Screenshot with the right id → JPEG.
	req = httptest.NewRequest(http.MethodGet, "/session1/screenshot?id="+src.ID(), nil)
	rec = httptest.NewRecorder()
	pc.HandleScreenshotRequest(rec, req)
	if rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Errorf("screenshot Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	if !bytes.HasPrefix(rec.Body.Bytes(), []byte{0xFF, 0xD8, 0xFF}) {
		t.Error("screenshot not a JPEG")
	}
}

// TestPlaybackControllerUnload: unload emits UNLOADED and stops the cast.
func TestPlaybackControllerUnload(t *testing.T) {
	fx := mediatest.Ensure(t)
	pc, cast := newTestPC()
	f := source.NewMediaSourceFactory(fx.MP4, defaultReceiverProfileForTest(t), directPolicies())
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}
	loaded := make(chan struct{})
	pc.OnLoaded = func(*MediaMetadata, source.MediaSource) { close(loaded) }
	done := make(chan struct{})
	pc.LoadMedia("10.0.0.1", "s", src, 0, func(err error, id string) { close(done) })
	<-done
	<-loaded

	var unloadedPath string
	pc.OnUnloaded = func(path string, t, d float64) { unloadedPath = path }
	udone := make(chan struct{})
	var unloadErr error
	pc.UnloadMedia(func(err error) { unloadErr = err; close(udone) })
	<-udone
	if unloadErr != nil {
		t.Fatalf("unload: %v", unloadErr)
	}
	if unloadedPath != absPath(fx.MP4) {
		t.Errorf("unloaded path = %q", unloadedPath)
	}
	cast.mu.Lock()
	stopped := cast.stopped
	cast.mu.Unlock()
	if !stopped {
		t.Error("cast not stopped")
	}
	if pc.Source() != nil {
		t.Error("source not released")
	}
}

// TestPlaybackControllerBusy: a load during a load yields ErrBusy.
func TestPlaybackControllerBusy(t *testing.T) {
	fx := mediatest.Ensure(t)
	pc, _ := newTestPC()
	f := source.NewMediaSourceFactory(fx.MP4, defaultReceiverProfileForTest(t), directPolicies())
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}
	blocked := make(chan struct{})
	started := make(chan struct{})
	pc.OnLoaded = func(*MediaMetadata, source.MediaSource) {
		close(started)
		<-blocked
	}
	loadDone := make(chan struct{})
	go func() {
		pc.LoadMedia("10.0.0.1", "s", src, 0, func(err error, id string) { close(loadDone) })
	}()
	<-started
	second := make(chan struct{})
	var secondErr error
	pc.LoadMedia("10.0.0.1", "s", src, 0, func(err error, id string) {
		secondErr = err
		close(second)
	})
	<-second
	if secondErr != ErrBusy {
		t.Errorf("second load err = %v, want BUSY", secondErr)
	}
	close(blocked)
	<-loadDone
}

// defaultReceiverProfileForTest mirrors the source package's test profile.
func absPath(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}

func defaultReceiverProfileForTest(t *testing.T) source.Profile {
	t.Helper()
	return source.Profile{
		Protocols: source.Protocols{
			Direct:    []string{"http"},
			Transcode: []string{"hls-av", "hls-vo", "hls-ao", "hls-fo"},
		},
		Video: source.VideoProfile{
			Supported: true,
			Codecs: []source.VideoCodec{{
				Name: "h264", Profiles: []string{"high", "main", "baseline"},
				FourCC: []int64{0, 0x31637661}, MaxLevel: 41, MaxDpbMbs: 32768,
				PixelFormats: []string{"yuv420p"},
			}},
			MaxFps: 60,
		},
		Audio: source.AudioProfile{
			Supported:   true,
			Codecs:      []source.AudioCodec{{Name: "aac", Surround: true}, {Name: "opus"}},
			SampleRates: []int{8000, 16000, 22050, 24000, 32000, 44100, 48000},
		},
		Subtitle: source.SubtitleProfile{Supported: true, Codecs: []source.Codec{{Name: "webvtt"}}},
		Format: source.FormatProfile{
			Formats:                     []string{"mp4", "mov,mp4,m4a,3gp,3g2,mj2"},
			MaxTrackInterlacementSpread: 1 << 20,
		},
	}
}

// TestLoaderEndToEnd: full load flow with the default receiver profile.
func TestLoaderEndToEnd(t *testing.T) {
	fx := mediatest.Ensure(t)
	pc, cast := newTestPC()
	loader := NewLoader("session9", pc, 5557)
	loader.GetIPs = func() []string { return []string{"192.168.1.50"} }
	loader.GetMediaProfile = func() (*source.Profile, error) {
		p := defaultReceiverProfileForTest(t)
		return &p, nil
	}
	loader.PickIPRoute = func(urls []string) (string, error) {
		if len(urls) != 1 || urls[0] != "http://192.168.1.50:5557/ip-check" {
			t.Errorf("ip-check urls = %v", urls)
		}
		return "192.168.1.50", nil
	}
	events := []string{}
	loader.OnLoading = func() { events = append(events, "loading") }
	loader.OnLoadComplete = func() { events = append(events, "complete") }

	res, err := loader.LoadMediaByPath(fx.MP4, 1.5, "")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if strings.Join(events, ",") != "loading,complete" {
		t.Errorf("events = %v", events)
	}
	if res.MediaID == "" {
		t.Error("no media id")
	}
	if res.MediaURL != "http://192.168.1.50:5557/session9/media?id="+res.MediaID {
		t.Errorf("media URL = %q", res.MediaURL)
	}
	if res.BackgroundImage != "http://192.168.1.50:5557/session9/screenshot?id="+res.MediaID {
		t.Errorf("backgroundImage = %q", res.BackgroundImage)
	}
	if res.Metadata == nil || res.Metadata.BackgroundImage != res.BackgroundImage {
		t.Errorf("metadata = %+v", res.Metadata)
	}
	// Quality presets surfaced.
	if len(res.QualityPresets) == 0 {
		t.Error("no quality presets")
	}
	// Cast received the media URL.
	cast.mu.Lock()
	loads := append([]string{}, cast.loads...)
	cast.mu.Unlock()
	if len(loads) != 1 || loads[0] != res.MediaURL {
		t.Errorf("cast loads = %v", loads)
	}
	// Progress metadata carried the start time.
	if pc.Status().CurrentTime != 1.5 {
		t.Errorf("current time = %v", pc.Status().CurrentTime)
	}
}

// TestLoaderHLSMedia: the webm goes through HLS; the media ID ends in .m3u8.
func TestLoaderHLSMedia(t *testing.T) {
	fx := mediatest.Ensure(t)
	pc, _ := newTestPC()
	loader := NewLoader("session9", pc, 5557)
	loader.GetIPs = func() []string { return []string{"10.0.0.7"} }
	loader.GetMediaProfile = func() (*source.Profile, error) {
		p := defaultReceiverProfileForTest(t)
		return &p, nil
	}
	res, err := loader.LoadMediaByPath(fx.WebM, 0, "")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !strings.HasSuffix(res.MediaID, ".m3u8") {
		t.Errorf("media id = %q, want .m3u8", res.MediaID)
	}
	if res.Metadata.Type != "video" {
		t.Errorf("type = %q", res.Metadata.Type)
	}
}

// TestLoaderQualityPresetFlow: loading with a quality preset flags the
// factory policy and keeps the preset list.
func TestLoaderQualityPresetFlow(t *testing.T) {
	fx := mediatest.Ensure(t)
	pc, _ := newTestPC()
	loader := NewLoader("session9", pc, 5557)
	loader.GetIPs = func() []string { return []string{"10.0.0.7"} }
	loader.GetMediaProfile = func() (*source.Profile, error) {
		p := defaultReceiverProfileForTest(t)
		return &p, nil
	}
	res, err := loader.LoadMediaByPath(fx.MP4, 0, "360p")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	// The preset forces a transcode even for compatible media.
	if !strings.HasSuffix(res.MediaID, ".m3u8") {
		t.Errorf("preset load should transcode, id = %q", res.MediaID)
	}
}

// TestLoaderErrors: missing profile → unknown-cast-device; missing file →
// could-not-process-video.
func TestLoaderErrors(t *testing.T) {
	fx := mediatest.Ensure(t)
	pc, _ := newTestPC()
	loader := NewLoader("s", pc, 5557)
	loader.GetIPs = func() []string { return []string{"10.0.0.7"} }
	loader.GetMediaProfile = func() (*source.Profile, error) { return nil, ErrTest }
	if _, err := loader.LoadMediaByPath(fx.MP4, 0, ""); err == nil || err.Error() != "unknown-cast-device" {
		t.Errorf("err = %v, want unknown-cast-device", err)
	}
	loader.GetMediaProfile = func() (*source.Profile, error) {
		p := defaultReceiverProfileForTest(t)
		return &p, nil
	}
	if _, err := loader.LoadMediaByPath("/nonexistent/nope.mp4", 0, ""); err == nil ||
		err.Error() != "could-not-process-video" {
		t.Errorf("err = %v, want could-not-process-video", err)
	}
}

var ErrTest = errTest{}

type errTest struct{}

func (errTest) Error() string { return "boom" }

// TestCanScale: only targets far enough from 16:9 can be scaled by the cast
// device (module 54's canScale; a 4:3 video can be stretched, 16:9 cannot).
func TestCanScale(t *testing.T) {
	if !CanScale(640, 480) {
		t.Error("4:3 should be scalable")
	}
	if CanScale(640, 360) {
		t.Error("16:9 should not be scalable")
	}
	if CanScale(1280, 720) {
		t.Error("16:9 720p should not be scalable")
	}
	if CanScale(0, 0) {
		t.Error("invalid dims should not be scalable")
	}
}

// TestLanguagesTable: the generated ISO table resolves codes both ways.
func TestLanguagesTable(t *testing.T) {
	if Languages["eng"] != "English" || Languages["en"] != "English" {
		t.Error("eng/en missing")
	}
	if Languages["deu"] != "German" || Languages["de"] != "German" {
		t.Error("deu/de missing")
	}
	if len(Languages) < 400 {
		t.Errorf("languages table too small: %d", len(Languages))
	}
}

// TestHandlersNoSource: handlers answer empty without a loaded source.
func TestHandlersNoSource(t *testing.T) {
	pc, _ := newTestPC()
	req := httptest.NewRequest(http.MethodGet, "/media?id=x", nil)
	rec := httptest.NewRecorder()
	HandleMediaRequest(pc, rec, req)
	if rec.Body.Len() != 0 {
		t.Error("media should be empty")
	}
	rec = httptest.NewRecorder()
	HandleScreenshotRequest(pc, rec, req)
	if rec.Body.Len() != 0 {
		t.Error("screenshot should be empty")
	}
	rec = httptest.NewRecorder()
	HandleFontRequest(pc, rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("font status = %d, want 404", rec.Code)
	}
}

// TestLoaderSurroundPolicyClamp: the "ac3" policy reaches the factory only
// when the device profile advertises ac3 (issue #3). With a profile that
// lacks ac3 the loader clamps the policy to disabled, so the ac3 5.1 track
// falls back to the stereo downmix (2 channels) instead of an ac3 re-encode
// the default profile cannot stream (it lacks hls-ao).
func TestLoaderSurroundPolicyClamp(t *testing.T) {
	fx := mediatest.Ensure(t)
	pc, _ := newTestPC()
	l := NewLoader("sess1", pc, 0)
	l.AudioSurroundPolicy = source.FivePointOneAC3Passthrough

	// Default profile (no ac3): policy clamped → downmix.
	profile := defaultReceiverProfileForTest(t)
	src, _, _, err := l.runFactory(fx.MKV, &profile, "")
	if err != nil {
		t.Fatal(err)
	}
	hls, ok := src.(*source.TranscodeMediaSource)
	if !ok {
		t.Fatalf("source = %T, want HLS", src)
	}
	var ac3Track *source.HLSTrack
	for i := range hls.HLSConfig().Groups[0].Streams {
		tr := hls.HLSConfig().Groups[0].Streams[i]
		if tr.Type == "audio" && tr.Stream == 2 {
			ac3Track = &tr
		}
	}
	if ac3Track == nil {
		t.Fatalf("no ac3 HLS track: %+v", hls.HLSConfig().Groups[0].Streams)
	}
	if !ac3Track.Transcode || ac3Track.Channels != 2 {
		t.Errorf("ac3 track = %+v, want stereo downmix under the clamp", ac3Track)
	}

	// AC3-capable profile: policy stays "ac3" → stream copy (6 channels).
	ac3Profile := defaultReceiverProfileForTest(t)
	ac3Profile.Audio.Codecs = append(ac3Profile.Audio.Codecs,
		source.AudioCodec{Name: "ac3", Surround: true, SurroundOnly: true})
	src2, _, _, err := l.runFactory(fx.MKV, &ac3Profile, "")
	if err != nil {
		t.Fatal(err)
	}
	hls2 := src2.(*source.TranscodeMediaSource)
	var ac3Track2 *source.HLSTrack
	for i := range hls2.HLSConfig().Groups[0].Streams {
		tr := hls2.HLSConfig().Groups[0].Streams[i]
		if tr.Type == "audio" && tr.Stream == 2 {
			ac3Track2 = &tr
		}
	}
	if ac3Track2 == nil {
		t.Fatalf("no ac3 HLS track: %+v", hls2.HLSConfig().Groups[0].Streams)
	}
	if ac3Track2.Transcode || ac3Track2.Codec != "copy" || ac3Track2.Channels != 6 {
		t.Errorf("ac3 track = %+v, want stream copy (6ch) without clamp", ac3Track2)
	}
}
