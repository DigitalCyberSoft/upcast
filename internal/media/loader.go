package media

import (
	"errors"
	"slices"
	"sync"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
)

// defaultCastPort is where the server serves films to a cast device.
const defaultCastPort = 5557

// SubtitleFile is a subtitle file that belongs to a film.
type SubtitleFile struct {
	Path     string
	Language string
}

// Loader takes a file to the device of one session: it finds out how the device can play it, by which
// address it reaches this server, and hands both to the PlaybackController.
type Loader struct {
	sessionID string
	pc        *PlaybackController
	castPort  int

	// GetMediaProfile says what the device can play.
	GetMediaProfile func() (*source.Profile, error)

	// PickIPRoute says by which address the device reaches the server, out of
	// "http://ip:port/ip-check" for each one it has. Without it, the first is taken.
	PickIPRoute func(urls []string) (string, error)

	// GetIPs lists the addresses of the server; GetIPSet when not set.
	GetIPs func() []string

	// LocalSubtitles lists the subtitle files next to a film.
	LocalSubtitles func(path string) ([]SubtitleFile, error)

	// FrontierFor (issue #43) returns the live safe contiguous prefix of an
	// in-progress download for a path (0 when not one). Set by the session
	// manager from the media library; threaded into the source factory so
	// the direct source caps Range serving to the written prefix.
	FrontierFor func(path string) (int64, bool)

	// From the settings.
	AudioSurroundPolicy string
	VideoEncodingSpeed  string
	// MaxTranscodeHeight is a temporary hard ceiling on transcode output height
	// (config UPCAST_MAX_TRANSCODE_HEIGHT). 0 = off (normal). When set, the
	// factory force-downscales anything taller so a too-heavy source plays.
	MaxTranscodeHeight          int
	AudioBoostGain              float64 // audio loudness multiplier (1..2) baked into each new transcode; 1 = off
	AutoLoadingSubtitlesEnabled bool
	PreferredSubtitleLanguage   string

	OnLoading        func()
	OnLoadComplete   func()
	OnQualityPresets func(presets []source.QualityPreset)

	// OnLocalSubtitles auto-attaches the sidecar subtitle files discovered
	// next to the loaded media. It is invoked
	// with the media path and the discovered files before the
	// file is loaded, so external tracks land in the
	// TracksManager before the cast LOAD builds its track list (refs #4).
	OnLocalSubtitles func(path string, subs []SubtitleFile)
}

// NewLoader prepares a loader for a session. castPort 0 is the usual port.
func NewLoader(sessionID string, pc *PlaybackController, castPort int) *Loader {
	if castPort == 0 {
		castPort = defaultCastPort
	}
	return &Loader{
		sessionID: sessionID,
		pc:        pc,
		castPort:  castPort,
		// AAC, not AC3: a Google TV decodes AAC (incl. multichannel) natively,
		// while AC3 is silent on a TV with no AC3 decoder / no AVR (the "audio not
		// working on some videos" report). This transcodes AC3/E-AC3/DTS to AAC and
		// keeps AAC, the same reliable codec the hover preview uses. An AVR user can
		// still pick AC3 passthrough in settings.
		AudioSurroundPolicy:       source.FivePointOneAACPassthrough,
		VideoEncodingSpeed:        source.X264PresetVeryfast,
		AudioBoostGain:            1,
		PreferredSubtitleLanguage: "en",
	}
}

// LoadResult is what the session tells its clients about a loaded file.
type LoadResult struct {
	MediaID         string
	MediaURL        string
	BackgroundImage string
	Metadata        *MediaMetadata
	Source          source.MediaSource
	QualityPresets  []source.QualityPreset
	SelectedPreset  int
	LocalSubtitles  []SubtitleFile
	IP              string
}

// What a load fails with, in the words clients know.
var (
	errNoDevice  = errors.New("unknown-cast-device")
	errNoPlayer  = errors.New("could-not-process-video")
	errNoAddress = errors.New("no-address-found")
)

// LoadMediaByPath plays a file from startTime. qualityPreset is one of the qualities the last load
// offered; choosing one plays the same film again, so that is only paused until the new one is
// there. Without one, what was playing is ended first.
func (l *Loader) LoadMediaByPath(path string, startTime float64, qualityPreset string) (*LoadResult, error) {
	log.Debugf(loaderNS, "load %s from %v, quality %q", path, startTime, qualityPreset)
	if l.OnLoading != nil {
		l.OnLoading()
	}
	if qualityPreset != "" {
		l.pc.Pause()
	} else if err := l.unloadWithRetry(); err != nil {
		return nil, err
	}
	if l.GetMediaProfile == nil {
		return nil, errNoDevice
	}
	profile, err := l.GetMediaProfile()
	if err != nil {
		log.Debugf(loaderNS, "%s: device profile: %v", path, err)
		return nil, errNoDevice
	}
	res := &LoadResult{}
	res.Source, res.QualityPresets, res.SelectedPreset, err = l.runFactory(path, profile, qualityPreset)
	if err != nil {
		log.Debugf(loaderNS, "%s: %v", path, err)
		return nil, errNoPlayer
	}
	if l.OnQualityPresets != nil {
		l.OnQualityPresets(res.QualityPresets)
	}
	if res.IP, err = l.pickIP(); err != nil {
		return nil, err
	}
	// The subtitles have to be known before the film is loaded: the device gets the list of tracks
	// with it (refs #4).
	if l.LocalSubtitles != nil {
		if res.LocalSubtitles, err = l.LocalSubtitles(path); err != nil {
			log.Errorf(loaderNS, "subtitles next to %s: %v", path, err) // the film plays without
		}
	}
	if l.AutoLoadingSubtitlesEnabled && l.OnLocalSubtitles != nil {
		l.OnLocalSubtitles(path, res.LocalSubtitles)
	}
	if res.MediaID, err = l.play(res.IP, res.Source, startTime); err != nil {
		return nil, err
	}
	if l.OnLoadComplete != nil {
		l.OnLoadComplete()
	}
	res.MediaURL, res.Metadata = l.pc.MediaURL(), l.pc.Metadata()
	if l.pc.ScreenshotBackgroundEnabled {
		res.BackgroundImage = l.pc.ScreenshotURL()
		if res.Metadata != nil {
			res.Metadata.BackgroundImage = res.BackgroundImage
		}
	}
	return res, nil
}

const loaderNS = "upcast:loader"

// play hands the file to the controller and waits until the device has it.
func (l *Loader) play(ip string, src source.MediaSource, startTime float64) (mediaID string, err error) {
	// Carry the session's audio boost into each new transcode so a boosted cast
	// keeps its gain across auto-advance / quality changes (a transcoded-audio
	// HLS source only; direct/passthrough sources ignore it).
	if hls, ok := src.(*source.TranscodeMediaSource); ok && l.AudioBoostGain > 1 {
		hls.SetBoostGain(l.AudioBoostGain)
	}
	done := make(chan struct{})
	l.pc.LoadMedia(ip, l.sessionID, src, startTime, func(e error, id string) {
		mediaID, err = id, e
		close(done)
	})
	<-done
	return mediaID, err
}

// unloadWithRetry ends what is playing. When something is being loaded just then, it waits for that.
func (l *Loader) unloadWithRetry() error {
	for {
		result := make(chan error, 1)
		l.pc.UnloadMedia(func(err error) { result <- err })
		if err := <-result; err != ErrBusy {
			return err
		}
		// BUSY: wait for the controller to report READY once, then retry.
		// setBusy(false) can fire OnReady more than once (the retry's own
		// unload toggles busy again), so the close MUST be guarded (sync.Once)
		// and the hook MUST be swapped back out after the wait. Without both, a
		// second READY re-enters this closure and closes an already-closed
		// channel, which panics ("close of closed channel") and takes the whole
		// server down mid-unload, orphaning the transcode ffmpeg. swapOnReady
		// installs/restores under the controller lock so it never races
		// setBusy's read of the hook.
		ready := make(chan struct{})
		var once sync.Once
		before := l.pc.swapOnReady(func() { once.Do(func() { close(ready) }) })
		<-ready
		l.pc.swapOnReady(before)
	}
}

// runFactory decides how the device plays the file, by the settings and the quality asked for.
func (l *Loader) runFactory(path string, profile *source.Profile, qualityPreset string) (source.MediaSource, []source.QualityPreset, int, error) {
	policies := source.DefaultPolicies()
	policies.X264Preset = l.VideoEncodingSpeed
	policies.QualityPreset, policies.QualityPresetPolicy = qualityPreset, source.PolicyAlways
	if qualityPreset == "" {
		policies.QualityPresetPolicy = source.PolicyAvoidTranscode
	}
	// Temporary hard ceiling on transcode output height (config, off by default):
	// force a downscale of anything taller so a source too heavy to transcode at
	// full res (a 1080p 10-bit HEVC that cannot keep up) plays at <=cap. A source
	// already at/under the cap is untouched, and an explicit lower preset (below)
	// still wins.
	if l.MaxTranscodeHeight > 0 {
		policies.ResolutionCap = l.MaxTranscodeHeight
		policies.ResolutionCapPolicy = source.PolicyAlways
	}
	policies.FivePointOne = l.AudioSurroundPolicy
	// Issue #3: the "ac3" policy only means passthrough when the device's
	// profile advertises ac3 (cast.SurroundReceiverMediaProfile). With a
	// profile that lacks ac3 it would re-encode every track to AC3 - a
	// transcode the default profile cannot even stream (hls-ao) - so fall
	// back to the safe stereo downmix ("when the device does not advertise
	// AC3 ... keep today's behavior").
	ac3 := slices.ContainsFunc(profile.Audio.Codecs, func(c source.AudioCodec) bool { return c.Name == "ac3" })
	if policies.FivePointOne == source.FivePointOneAC3Passthrough && !ac3 {
		policies.FivePointOne = source.FivePointOneDisabledPassthrough
	}
	f := source.NewMediaSourceFactory(path, *profile, policies)
	f.FrontierFor = l.FrontierFor
	return f.Run()
}

// pickIP finds the address by which the device reaches the server. A computer can have several, and
// of some, a VPN or a virtual machine, the device knows nothing.
func (l *Loader) pickIP() (string, error) {
	list := l.GetIPs
	if list == nil {
		list = GetIPSet
	}
	ips := list()
	if len(ips) == 0 {
		return "", errNoAddress
	}
	if l.PickIPRoute == nil {
		return ips[0], nil
	}
	ip, err := l.PickIPRoute(IPCheckURLs(ips, l.castPort))
	if err == nil && ip == "" {
		err = errNoAddress
	}
	return ip, err
}
