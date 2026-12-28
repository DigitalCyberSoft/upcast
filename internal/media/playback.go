package media

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
)

// ErrBusy is returned while something is being loaded or ended.
var ErrBusy = errors.New("BUSY")

// errNoMedia is the controller's "nothing loaded" error.
var errNoMedia = errors.New("no-media")

// ErrAudioTrackSwitch is returned by SelectAudioTrack when the loaded source
// cannot change audio tracks: a direct (non-transcoding) source serves the
// file unchanged, so switching would require a forced transcode - deferred
// (issue #2 plan's "force transcode to switch audio" follow-up). Surfaced as
// success:false on /select-audio, never a silent no-op.
var ErrAudioTrackSwitch = errors.New("audio-track-switch-unsupported")

// ErrNoBoost is returned by SetAudioBoost when the live source cannot apply an
// audio gain: a direct (non-transcoded) cast, or one whose audio is passthrough
// (-acodec copy), has no ffmpeg audio filter to raise.
var ErrNoBoost = errors.New("audio-boost-unavailable")

// The kinds of tracks in the events about them.
const (
	TrackTypeAudio    = "audio"
	TrackTypeSubtitle = "subtitle"
)

// MediaMetadata is what a client shows of the loaded film.
type MediaMetadata struct {
	Type            string       `json:"type"`
	BackgroundImage string       `json:"backgroundImage,omitempty"`
	SplashImages    []string     `json:"splashImages,omitempty"`
	FullPath        string       `json:"fullPath"`
	Path            string       `json:"path"`
	Title           string       `json:"title"`
	Subtitle        string       `json:"subtitle"`
	Duration        float64      `json:"duration"`
	ScaleStretch    source.Scale `json:"scaleStretch"`
	CanScale        bool         `json:"canScale"`
}

// Status is the state of the controller at one moment.
type Status struct {
	MediaID     string
	Path        string
	MediaURL    string
	CurrentTime float64
	Duration    float64
	Playing     bool
	Busy        bool
}

// Cast is the device the film plays on.
type Cast interface {
	LoadMedia(mediaURL string, metadata *MediaMetadata, startTime float64) error
	Stop() error
	Play() error
	Pause() error
	SeekSeconds(t float64) error
	GetCurrentTime() (float64, error)
}

// PlaybackController plays the films of one session, one at a time.
type PlaybackController struct {
	mu        sync.Mutex
	cast      Cast // nil when nothing is connected; set before anything is loaded
	castPort  int
	sessionID string
	ipAddress string // of this server, as the device reaches it

	source    source.MediaSource
	startTime float64 // where the source was started
	mediaID   string  // "" until the source is ready
	busy      bool
	playing   bool

	// mediaFetched records whether the receiver has fetched the media at
	// least once since the current load began - the cast-reachability signal
	// (the desktop is the media server, so a real fetch proves the TV can
	// reach it). Reset on each LoadMedia, set in HandleMediaRequest.
	mediaFetched bool

	// What the device shows while it loads.
	ScreenshotBackgroundEnabled bool
	SplashImagesEnabled         bool
	SplashImages                []string

	// PreferredAudioLanguage is the language to play a film in when it has it, "" for its first.
	PreferredAudioLanguage string

	subtitleBackend SubtitleBackend

	OnLoaded   func(metadata *MediaMetadata, src source.MediaSource)
	OnUnloaded func(path string, currentTime, duration float64)
	// OnMediaFetch fires once per load, the first time the media handler
	// serves the receiver - the cast-reachability watchdog disarms on it.
	OnMediaFetch    func()
	OnProgress      func(current, duration float64)
	OnPlaying       func()
	OnPaused        func()
	OnBuffering     func()
	OnComplete      func(path string)
	OnVolume        func(level float64, muted bool)
	OnBusy          func()
	OnReady         func()
	OnTrackAdded    func(trackType string, track interface{})
	OnTrackRemoved  func(trackType string, track interface{})
	OnTrackSelected func(trackType string, track interface{})
}

// NewPlaybackController makes the controller of a session. castPort 0 is the usual port.
func NewPlaybackController(cast Cast, castPort int) *PlaybackController {
	if castPort == 0 {
		castPort = defaultCastPort
	}
	return &PlaybackController{cast: cast, castPort: castPort, ScreenshotBackgroundEnabled: true, SplashImagesEnabled: true}
}

// Cast returns the device, nil when none is connected.
func (pc *PlaybackController) Cast() Cast { return pc.cast }

// SetCast connects another device.
func (pc *PlaybackController) SetCast(c Cast) { pc.cast = c }

// LoadMedia plays src on the device, which reaches this server at ip. cb is called when the device has
// it, with its ID.
func (pc *PlaybackController) LoadMedia(ip, sessionID string, src source.MediaSource, startTime float64, cb func(err error, mediaID string)) {
	if cb == nil {
		cb = func(error, string) {}
	}
	pc.mu.Lock()
	if pc.busy {
		pc.mu.Unlock()
		cb(ErrBusy, "")
		return
	}
	pc.busy = true
	// Stop whatever source we are replacing so a load never orphans its
	// transcode. The switch path already unloaded (source is nil here), but a
	// QUALITY/BITRATE change only PAUSES (loader.go) and hands us a brand-new
	// source, so without this the previous ffmpeg leaks and keeps encoding -
	// several of them then starve the CPU (constant rebuffering) and the
	// receiver can end up pulling stale, un-boosted segments. Idempotent +
	// SIGKILL-guarded, and the receiver is paused across a quality swap.
	old := pc.source
	pc.ipAddress, pc.sessionID, pc.source, pc.startTime = ip, sessionID, src, startTime
	pc.mediaID, pc.mediaFetched = "", false
	metadata := pc.describe(src)
	if pc.ScreenshotBackgroundEnabled {
		metadata.BackgroundImage = pc.address("screenshot", src.ID())
	}
	if pc.SplashImagesEnabled {
		metadata.SplashImages = pc.splashImages()
	}
	pc.mu.Unlock()
	if old != nil && old != src {
		old.Stop(nil)
	}
	pc.setBusy(true)
	if pc.OnLoaded != nil {
		pc.OnLoaded(metadata, src)
	}
	for _, t := range src.AudioTracks() {
		emit(pc.OnTrackAdded, t)
	}
	pc.preferLanguage(src, startTime)

	src.Start(startTime, func(err error, mediaID string) {
		if err != nil {
			pc.mu.Lock()
			pc.source = nil
			pc.mu.Unlock()
			pc.setBusy(false)
			if pc.OnUnloaded != nil {
				pc.OnUnloaded(src.Path(), startTime, src.Duration())
			}
			cb(err, "")
			return
		}
		pc.mu.Lock()
		pc.mediaID = mediaID
		pc.mu.Unlock()
		if err := pc.show(metadata, startTime); err != nil {
			pc.mu.Lock()
			pc.mediaID = ""
			pc.mu.Unlock()
			pc.setBusy(false)
			cb(err, "")
			return
		}
		pc.mu.Lock()
		pc.playing = true
		pc.mu.Unlock()
		pc.setBusy(false)
		cb(nil, mediaID)
	})
}

// show has the device load the film as it is served now, and play it.
func (pc *PlaybackController) show(metadata *MediaMetadata, at float64) error {
	if pc.cast == nil {
		return nil
	}
	if err := pc.cast.LoadMedia(pc.MediaURL(), metadata, at); err != nil {
		return err
	}
	pc.Play()
	return nil
}

const playbackNS = "upcast:playback"

// setBusy tells whoever listens that a load or an end begins, or is over.
func (pc *PlaybackController) setBusy(b bool) {
	// Capture the hooks under the lock: the unload BUSY-retry (loader) swaps
	// OnReady in and out from another goroutine, so reading the field unlocked
	// would race that swap.
	pc.mu.Lock()
	pc.busy = b
	hook := pc.OnReady
	if b {
		hook = pc.OnBusy
	}
	pc.mu.Unlock()
	if hook != nil {
		hook()
	}
}

// swapOnReady atomically replaces the one-shot OnReady hook and returns the
// previous one, under the controller lock so it never races setBusy's read of
// the hook. The unload BUSY-retry installs a hook to wait for READY, then swaps
// the previous one back so a later READY cannot re-enter a stale closure.
func (pc *PlaybackController) swapOnReady(fn func()) func() {
	pc.mu.Lock()
	prev := pc.OnReady
	pc.OnReady = fn
	pc.mu.Unlock()
	return prev
}

// preferLanguage chooses the audio track in the language the settings ask for, if the film has it.
func (pc *PlaybackController) preferLanguage(src source.MediaSource, startTime float64) {
	want := Languages[pc.PreferredAudioLanguage]
	if want == "" {
		return
	}
	tracks := src.AudioTracks()
	i := slices.IndexFunc(tracks, func(t source.AudioTrack) bool { return Languages[t.Language] == want })
	if i < 0 {
		return
	}
	if hls, ok := src.(*source.TranscodeMediaSource); ok {
		hls.ChangeAudioTrack(tracks[i].Identifier, startTime, nil)
	}
	emit(pc.OnTrackSelected, tracks[i])
}

// SelectAudioTrack switches the loaded media's audio track mid-playback.
// Only transcoding (HLS) sources support switching: the transcode restarts
// with the new audio stream mapped (`-map 0:<stream>`) and the cast device
// re-LOADs at the preserved position (the master-playlist URL is unchanged;
// the fresh playlist embeds the new chunks dir). Direct sources answer
// ErrAudioTrackSwitch. The busy flag debounces rapid repeated switches.
func (pc *PlaybackController) SelectAudioTrack(identifier string, cb func(err error)) {
	if cb == nil {
		cb = func(error) {}
	}
	pc.mu.Lock()
	busy, src := pc.busy, pc.source
	pc.mu.Unlock()
	if busy {
		cb(ErrBusy)
		return
	}
	if src == nil {
		cb(errNoMedia)
		return
	}
	hls, ok := src.(*source.TranscodeMediaSource)
	if !ok {
		cb(ErrAudioTrackSwitch)
		return
	}
	tracks := src.AudioTracks()
	i := slices.IndexFunc(tracks, func(t source.AudioTrack) bool { return t.Identifier == identifier })
	if i < 0 {
		cb(errNoMedia)
		return
	}
	// Absolute position on the media timeline (offset-corrected for the
	// transcode); falls back to the controller's last-known position when the
	// receiver is unreachable. A raw receiver time would drop the -ss offset and
	// jump the audio switch back toward 0 after a seek.
	pos := pc.CurrentTimeAbsolute()
	pc.setBusy(true)
	hls.ChangeAudioTrack(identifier, pos, func() {
		err := pc.showAgain(pos)
		if err == nil {
			emit(pc.OnTrackSelected, tracks[i])
		}
		cb(err)
	})
}

// showAgain has the device load the film once more, after what is made of it has changed.
func (pc *PlaybackController) showAgain(at float64) error {
	pc.mu.Lock()
	pc.startTime = at
	pc.mediaFetched = false // fresh load: the receiver has not fetched it yet
	pc.mu.Unlock()
	err := pc.show(pc.Metadata(), at)
	pc.setBusy(false)
	return err
}

// SetAudioBoost restarts the transcode with a new audio loudness multiplier
// (1..2) and re-LOADs the receiver at the current position, mirroring
// SelectAudioTrack. Cast gain is a transcode parameter, so this is a restart
// (brief rebuffer), not a smooth change. Only a transcoded-audio HLS source can
// boost; a direct or passthrough cast returns ErrNoBoost so the caller can tell
// the user instead of silently doing nothing.
func (pc *PlaybackController) SetAudioBoost(gain float64, cb func(error)) {
	if cb == nil {
		cb = func(error) {}
	}
	hls, ok := pc.Source().(*source.TranscodeMediaSource)
	if !ok || !hls.IsTranscodingAudio() {
		cb(ErrNoBoost)
		return
	}
	// Preferred: change the gain in flight via azmq - no restart, no rebuffer.
	// The change lands on newly-encoded segments (audible after the receiver's
	// buffer drains), with no interruption.
	if hls.LiveSetGain(gain) {
		cb(nil)
		return
	}
	// Fallback: restart the transcode at the current position (an ffmpeg built
	// without azmq, or the command socket is not up yet).
	pos := pc.CurrentTimeAbsolute()
	pc.setBusy(true)
	hls.ChangeGain(gain, pos, func() { cb(pc.showAgain(pos)) })
}

// Metadata describes the loaded film, nil when there is none.
func (pc *PlaybackController) Metadata() *MediaMetadata {
	src := pc.Source()
	if src == nil {
		return nil
	}
	return pc.describe(src)
}

func (pc *PlaybackController) describe(src source.MediaSource) *MediaMetadata {
	return &MediaMetadata{
		Type: src.MediaType(), FullPath: src.Path(), Path: src.Path(), Title: src.Title(), Subtitle: src.Subtitle(), Duration: src.Duration(),
		ScaleStretch: src.ScaleStretch(), CanScale: CanScale(src.TargetResolution()),
	}
}

// CanScale reports whether a picture leaves enough of a wide screen empty to be worth stretching.
func CanScale(w, h int) bool {
	if w <= 0 || h <= 0 {
		return false
	}
	off := float64(w)/float64(h) - 16.0/9
	return max(off, -off) > 0.05
}

// address is where the device finds something about the loaded film, "" when nothing is.
func (pc *PlaybackController) address(what, mediaID string) string {
	if pc.ipAddress == "" || mediaID == "" {
		return ""
	}
	return pc.server() + "/" + pc.sessionID + "/" + what + "?id=" + mediaID
}

func (pc *PlaybackController) server() string {
	return "http://" + pc.ipAddress + ":" + strconv.Itoa(pc.castPort)
}

// MediaURL is where the device loads the film.
func (pc *PlaybackController) MediaURL() string {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.address("media", pc.mediaID)
}

// ScreenshotURL is a picture of the film, for the background.
func (pc *PlaybackController) ScreenshotURL() string {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.address("screenshot", pc.mediaID)
}

// splashImages are the pictures of a waiting device. It gets them from this server.
func (pc *PlaybackController) splashImages() []string {
	urls := make([]string, len(pc.SplashImages))
	for i, image := range pc.SplashImages {
		name := image[strings.LastIndexAny(image, "/\\")+1:]
		urls[i] = pc.server() + "/splash-image?filename=" + url.QueryEscape(name)
	}
	return urls
}

// IPAddress returns the loader-chosen LAN route of the current load ("" when
// none). The cast adapter uses it for track URLs - it is set when the load
// begins, unlike the desktop session's own ipAddress (set only after the
// load completes).
func (pc *PlaybackController) IPAddress() string {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.ipAddress
}

// UnloadMedia ends the film. It does nothing but report ErrBusy while something is being loaded.
func (pc *PlaybackController) UnloadMedia(cb func(err error)) {
	if cb == nil {
		cb = func(error) {}
	}
	// Capture the LIVE playhead before tearing anything down, so a stop persists
	// the true resume position. pc.startTime is only the -ss offset, so saving it
	// loses everything played since the last load/seek and saves 0 for an at-0
	// cast (which then "resumes" from the beginning). CurrentTimeAbsolute reads
	// the receiver position (offset + relative) while the cast is still alive,
	// and falls back to the offset if the receiver is already gone.
	at := pc.CurrentTimeAbsolute()
	pc.mu.Lock()
	if pc.busy {
		pc.mu.Unlock()
		cb(ErrBusy)
		return
	}
	src := pc.source
	pc.source, pc.mediaID, pc.playing = nil, "", false
	pc.mu.Unlock()
	if src == nil {
		cb(nil)
		return
	}
	pc.setBusy(true)
	pc.tell("stop", Cast.Stop)
	for _, t := range src.AudioTracks() {
		emit(pc.OnTrackRemoved, t)
	}
	src.Stop(func() {
		if pc.OnUnloaded != nil {
			pc.OnUnloaded(src.Path(), at, src.Duration())
		}
		pc.setBusy(false)
		cb(nil)
	})
}

// Source is what is playing, nil for nothing.
func (pc *PlaybackController) Source() source.MediaSource {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.source
}

// SourceTranscodeIDs returns the live transcode ids owned by the current source
// (nil when there is no source, or it is not a transcode source). The
// stray-transcode reaper unions these across sessions to build its keep set.
func (pc *PlaybackController) SourceTranscodeIDs() []int64 {
	if t, ok := pc.Source().(interface{ ActiveTranscodeIDs() []int64 }); ok {
		return t.ActiveTranscodeIDs()
	}
	return nil
}

// Status is the state right now. Its CurrentTime is where the film was started or last sought to;
// see CurrentTimeAbsolute for where it is.
func (pc *PlaybackController) Status() Status {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	s := Status{MediaID: pc.mediaID, MediaURL: pc.address("media", pc.mediaID), CurrentTime: pc.startTime, Playing: pc.playing, Busy: pc.busy}
	if pc.source != nil {
		s.Path, s.Duration = pc.source.Path(), pc.source.Duration()
	}
	return s
}

// Play goes on with the film.
func (pc *PlaybackController) Play() { pc.tell("play", Cast.Play) }

// Pause holds it.
func (pc *PlaybackController) Pause() { pc.tell("pause", Cast.Pause) }

func (pc *PlaybackController) tell(what string, command func(Cast) error) {
	if pc.cast == nil {
		return
	}
	if err := command(pc.cast); err != nil {
		log.Debugf(playbackNS, "%s: %v", what, err)
	}
}

// CurrentTimeAbsolute is the position on the timeline of the file. The
// live transcode restarts at an -ss offset and the receiver then
// reports time RELATIVE to that restart (0-based), so the stream offset
// (startTime) is added back; a direct source plays the whole file and already
// reports absolute time. Used for /status and the skip helpers so the position
// stays correct after a resume-at-offset or a seek. Falls back to the offset
// alone when the receiver is unreachable.
func (pc *PlaybackController) CurrentTimeAbsolute() float64 {
	pc.mu.Lock()
	src := pc.source
	offset := pc.startTime
	cast := pc.cast
	pc.mu.Unlock()
	if cast == nil {
		return offset
	}
	rel, err := cast.GetCurrentTime()
	if err != nil {
		return offset
	}
	if ts, ok := src.(*source.TranscodeMediaSource); ok && !ts.AbsoluteTimeline() {
		return offset + rel
	}
	// Seekable transcode (VOD timeline) and direct sources already report
	// absolute media time.
	return rel
}

// SeekSeconds goes to another place in the film, but not into its last second, which would end it.
func (pc *PlaybackController) SeekSeconds(t float64, cb func()) {
	if cb == nil {
		cb = func() {}
	}
	pc.mu.Lock()
	if pc.busy {
		pc.mu.Unlock()
		cb()
		return
	}
	src, duration := pc.source, 0.0
	if src != nil {
		if duration = src.Duration(); duration > 0 {
			t = min(max(t, 0), duration-1)
		}
	}
	pc.startTime = t
	pc.mu.Unlock()
	if pc.OnProgress != nil {
		pc.OnProgress(t, duration)
	}
	if src == nil {
		cb()
		return
	}
	// Seekable cast delivery: the receiver's element timeline IS the media
	// timeline (complete VOD playlist), so a seek is just a receiver SEEK -
	// it requests the target segment itself and the store produces it. No
	// transcode restart, no re-LOAD, no long rebuffer.
	if ts, ok := src.(*source.TranscodeMediaSource); ok && ts.AbsoluteTimeline() {
		src.SeekSeconds(t, nil) // pre-warm the target segment
		pc.tell("seek", func(c Cast) error { return c.SeekSeconds(t) })
		cb()
		return
	}
	// Restart the transcode at the target, then re-LOAD the cast receiver so it
	// picks up the NEW chunks dir. A seek moves the stream to a fresh output
	// dir; the master-playlist URL is stable but the receiver caches it, so
	// without a re-LOAD it keeps fetching the old, now-removed segments and
	// ABORTS playback (the "seek cancelled the video" bug). This mirrors
	// SelectAudioTrack, which restarts the transcode and re-LOADs the same way.
	// For local playback pc.cast has no connected receiver and LoadMedia is a
	// no-op, so the client re-fetches the playlist itself.
	pc.setBusy(true)
	src.SeekSeconds(t, func() {
		if err := pc.showAgain(t); err != nil {
			log.Errorf(playbackNS, "the device did not load the film again after a seek: %v", err)
		}
		cb()
	})
}

// HandleMediaRequest serves the film. The first request since a load shows that the device reaches
// this server.
func (pc *PlaybackController) HandleMediaRequest(w http.ResponseWriter, r *http.Request) {
	pc.mu.Lock()
	src, hook := pc.source, pc.OnMediaFetch
	if src == nil || pc.mediaFetched {
		hook = nil
	}
	pc.mediaFetched = pc.mediaFetched || src != nil
	pc.mu.Unlock()
	if src == nil {
		return
	}
	if hook != nil {
		hook()
	}
	src.HandleMediaRequest(w, r)
}

// MediaFetched reports whether the receiver has fetched the media at least
// once since the current load began (the cast-reachability signal).
func (pc *PlaybackController) MediaFetched() bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.mediaFetched
}

// HandleScreenshotRequest serves a picture of the loaded film, and only of that: the request names it.
func (pc *PlaybackController) HandleScreenshotRequest(w http.ResponseWriter, r *http.Request) {
	pc.mu.Lock()
	src, id := pc.source, pc.mediaID
	pc.mu.Unlock()
	if src == nil || r.URL.Query().Get("id") != id {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	img, err := Screenshot(src.Path(), ScreenshotOptions{Width: 1280})
	if err != nil {
		log.Debugf(playbackNS, "%v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(img)
}

// SubtitleBackend serves the subtitles of a session.
type SubtitleBackend interface {
	HandleSubtitleRequest(w http.ResponseWriter, r *http.Request)
	HandleSubtitleStyleRequest(w http.ResponseWriter, r *http.Request)
	HandleSubtitleFontRequest(w http.ResponseWriter, r *http.Request)
}

// SetSubtitleBackend sets who serves them.
func (pc *PlaybackController) SetSubtitleBackend(b SubtitleBackend) { pc.subtitleBackend = b }

// HandleFontRequest serves a font that came with the film.
func (pc *PlaybackController) HandleFontRequest(w http.ResponseWriter, r *http.Request) {
	src := pc.Source()
	if src == nil {
		http.NotFound(w, r)
		return
	}
	src.HandleFontRequest(r.URL.Query().Get("name"), w)
}

// HandleSubtitleRequest serves a subtitle track.
func (pc *PlaybackController) HandleSubtitleRequest(w http.ResponseWriter, r *http.Request) {
	if pc.subtitleBackend != nil {
		pc.subtitleBackend.HandleSubtitleRequest(w, r)
	}
}

// HandleSubtitleStyleRequest serves how they look.
func (pc *PlaybackController) HandleSubtitleStyleRequest(w http.ResponseWriter, r *http.Request) {
	if pc.subtitleBackend != nil {
		pc.subtitleBackend.HandleSubtitleStyleRequest(w, r)
	}
}

// HandleSubtitleFontRequest lists the fonts they need.
func (pc *PlaybackController) HandleSubtitleFontRequest(w http.ResponseWriter, r *http.Request) {
	if pc.subtitleBackend != nil {
		pc.subtitleBackend.HandleSubtitleFontRequest(w, r)
	}
}

// emit tells a listener about an audio track.
func emit(listener func(trackType string, track interface{}), t source.AudioTrack) {
	if listener != nil {
		listener(TrackTypeAudio, t)
	}
}
