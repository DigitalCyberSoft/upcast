package session

// cast.go is the native cast wiring:
// the cast client (internal/cast) driven by the cast* RPCs the patched UI
// sends, its events mapped to the cast* BackgroundMethods events the UI
// listens for, and the media.Cast interface implementation the
// PlaybackController drives.

import (
	"context"
	"html"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/cast"
	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
	"github.com/DigitalCyberSoft/upcast/internal/store"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
)

// nsPos is the high-volume position-tick namespace (issue #106/#14): off by
// default (it is not a child of any namespace enabled by log.Init), on with
// UPCAST_DEBUG=1. Lifecycle logs use the session ns; only the per-tick position
// crossing into the UI layer rides nsPos so steady-state logs stay readable.
const nsPos = "upcast:pos"

// CastSession wraps one cast client.
type CastSession struct {
	ds *DesktopSession

	mu     sync.Mutex
	client *cast.Client
	device cast.Device
	ready  bool // castReady already emitted
	opened bool // a session was opened at least once

	// Subtitle-track state of the currently loaded media (set at LOAD from
	// buildTracks; flipped by SetSubtitles).
	subtitleTrackID int
	subtitlesActive bool
	// subtitlesOff is set while the viewer has the subtitles of this film turned
	// off. The track they had stays selected, for the toggle to come back to.
	subtitlesOff bool

	// Per-device media-profile cache (refs #47): the eureka probe runs once
	// per device, not per load.
	profileMu    sync.Mutex
	profileKey   string // device UUID (or addr when UUID-less) the cache is for
	mediaProfile *cast.MediaProfile
	// lastReq is the last cast LOAD request (guarded by mu) - the restyle
	// fallback re-issues it at the current position when the receiver
	// refuses a live EDIT_TRACKS_INFO style push.
	lastReq *cast.LoadMediaRequest
	// mediaDuration is the known full media duration (seconds) captured at LOAD
	// from the source metadata. GetDuration returns it when the receiver's
	// MEDIA_STATUS duration is 0 (the live/growing HLS transcode case), so the
	// sender can render a real timeline, final-time and scrub bar. Guarded by mu.
	mediaDuration float64

	// lastProgTime/lastProgDur are the most recent cast Progress position and
	// duration (guarded by mu). The IDLE=FINISHED handler consults them to tell a
	// REAL end-of-media (position at the tail) from a SPURIOUS finish the receiver
	// reports after an idle/reload mid-playback - which must not mark the title
	// watched or clobber its resume point.
	lastProgTime float64
	lastProgDur  float64

	// introActive marks that the receiver is showing the patch-injection intro
	// clip (castIntroForPatch), NOT real media. While set, handleEvent ignores
	// the clip's progress and its end-of-clip IDLE=FINISHED so it never marks a
	// title watched, auto-advances, or reports a stop. A real LoadMedia (or a
	// closeSession) clears it. Guarded by mu.
	introActive bool
	// introStarted flips true once the intro clip is seen BUFFERING/PLAYING, so
	// castIntroForPatch knows a (cold-receiver) send actually took and skips its
	// retry. Guarded by mu.
	introStarted bool

	// Receiver video-scale preset (aspect ratio / zoom). The custom receiver
	// resets its <video> transform to 1x on every LOAD, so the chosen scale is
	// remembered here and re-emitted after each load (reapplyVideoScale).
	// scaleMode is the user-facing preset name ("normal"/"zoom"/"stretch");
	// scaleX/scaleY are the CSS scale factors actually sent. Guarded by mu.
	scaleMode      string
	scaleX, scaleY float64

	// Startup playback assurance: while a fresh autoplay LOAD has not yet
	// reached PLAYING, a PAUSED push from the receiver is its initial buffer
	// dropping out, not a user pause - nudgePlayIfStarting() sends Play() to
	// push it through startup (and to beat the receiver's paused-timeout stop).
	// Bounded + debounced, disarmed the moment the media first PLAYs or ends, so
	// it never fights a real user pause. Guarded by startupMu.
	startupMu           sync.Mutex
	startupArmed        bool
	startupNudges       int
	startupLastNudge    time.Time
	startupPlayingSince time.Time // start of the current PLAYING streak; the assurance disarms only after it is SUSTAINED
}

// MediaProfile returns the media profile of the active device: the
// model/eureka-derived profile (cast.ProfileForModel) when the table knows
// the device, else the conservative default receiver profile. This replaces
// the hardcoded DefaultReceiverMediaProfile - before refs #47 the decision
// engine believed every target (even a Google TV Streamer) was HEVC-
// incapable and transcoded files the device plays natively.
//
// Best-effort by design: eureka is fetched lazily on first use per device
// with a 2s cap and never blocks a load (mDNS model → eureka model → default
// on any failure).
func (cs *CastSession) MediaProfile() *cast.MediaProfile {
	cs.mu.Lock()
	dev := cs.device
	cs.mu.Unlock()
	key := dev.UUID
	if key == "" {
		key = dev.Addr // DeviceFromAddr (UPCAST_CAST_DEVICE) carries no UUID
	}
	cs.profileMu.Lock()
	defer cs.profileMu.Unlock()
	if cs.mediaProfile != nil && cs.profileKey == key {
		return cs.mediaProfile
	}
	p := castProfileForDevice(dev)
	cs.mediaProfile = p
	cs.profileKey = key
	return p
}

// castProfileForDevice resolves the media profile for one device: the mDNS
// model string first (cheap, always available), then the eureka_info model
// (plain HTTP, 2s cap), then the conservative default. Extractable for
// tests.
func castProfileForDevice(dev cast.Device) *cast.MediaProfile {
	if p, ok := cast.ProfileForModel(dev.DeviceType); ok {
		return &p
	}
	if info, err := cast.FetchEurekaInfo(dev.Addr, 0); err == nil {
		if p, ok := cast.ProfileForModel(info.ModelName); ok {
			return &p
		}
	}
	p := cast.DefaultReceiverMediaProfile()
	return &p
}

// NewCastSession creates the cast adapter for a desktop session.
func NewCastSession(ds *DesktopSession) *CastSession {
	return &CastSession{ds: ds}
}

// Close ends any cast session (Gc destroys the cast proxy).
func (cs *CastSession) Close() {
	cs.mu.Lock()
	cl := cs.client
	cs.client = nil
	cs.mu.Unlock()
	if cl != nil {
		cl.Close()
		cl.Wait()
	}
}

// clientLocked returns the current client under the lock.
func (cs *CastSession) clientLocked() *cast.Client {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.client
}

// HasSession answers castHasSession: (null, bool).
func (cs *CastSession) HasSession() bool {
	cl := cs.clientLocked()
	return cl != nil && cl.IsConnected()
}

// Device returns the connected device (the zero value when none is open).
func (cs *CastSession) Device() cast.Device {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.device
}

// LocalIP returns the LAN IP the cast device should fetch media from
// (cast.LocalIP of the device address; "" when no session).
func (cs *CastSession) LocalIP() string {
	cs.mu.Lock()
	dev := cs.device
	cl := cs.client
	cs.mu.Unlock()
	if cl == nil || !cl.IsConnected() {
		return ""
	}
	ip := cast.LocalIP(dev.Addr)
	// The media/subtitle URLs handed to the receiver are built from this host;
	// log it against the receiver address so the route is visible end-to-end.
	log.Infof(ns, "cast route: receiver=%s → media host=%s", dev.Addr, ip)
	return ip
}

// VolumeLevel returns the receiver volume (castGetVolume).
func (cs *CastSession) VolumeLevel() float64 {
	cl := cs.clientLocked()
	if cl == nil {
		return 0
	}
	return cl.Status().VolumeLevel
}

// CurrentTime returns the current playback position (skip helpers).
func (cs *CastSession) CurrentTime() float64 {
	cl := cs.clientLocked()
	if cl == nil {
		return 0
	}
	return cl.Status().CurrentTime
}

// finishLooksReal reports whether an IDLE=FINISHED is a genuine end-of-media
// rather than a spurious idle/reload the receiver mislabeled. A real finish
// leaves the last observed position in the tail of the media (a generous
// window, since the progress cadence is coarse); a position far from the tail
// means playback was interrupted mid-title, so the FINISHED must be ignored.
// An unknown duration trusts the receiver; a never-seen position does not.
func (cs *CastSession) finishLooksReal() bool {
	cs.mu.Lock()
	t, d := cs.lastProgTime, cs.lastProgDur
	if d <= 0 {
		d = cs.mediaDuration
	}
	cs.mu.Unlock()
	if d <= 0 {
		return true // duration unknown: trust the receiver
	}
	if t <= 0 {
		return false // no position was ever observed: not a confident finish
	}
	window := 120.0
	if w := d * 0.05; w > window {
		window = w
	}
	return d-t < window
}

// openSession discovers the device (by name when given, else the first
// found) and establishes the cast session.
func (cs *CastSession) openSession(deviceName string) error {
	cs.mu.Lock()
	cl, cur := cs.client, cs.device
	cs.mu.Unlock()
	var switched *cast.Device
	if cl != nil {
		if cl.IsConnected() {
			if deviceName != "" && !strings.EqualFold(deviceName, cur.FriendlyName()) {
				// Switching devices: the old idempotent early-return silently
				// KEPT the previous TV when a different one was picked.
				// Discover the NEW target BEFORE touching the live session: a
				// failed switch (target off or gone) must leave the current
				// playback alone - closing first killed the old TV's playback
				// when the new TV was not even there (observed live). Only a
				// confirmed target tears the old session down.
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				dev, err := cast.DiscoverDeviceByName(ctx, deviceName)
				cancel()
				if err != nil {
					log.Errorf(ns, "castOpenSession: switch target %q not found (keeping %q): %v",
						deviceName, cur.FriendlyName(), err)
					return errDeviceNotFound
				}
				log.Infof(ns, "castOpenSession: switching device %q -> %q", cur.FriendlyName(), deviceName)
				cs.closeSession()
				switched = &dev
			} else {
				// Same (or unnamed) device. A live transport does not mean the
				// RECEIVER APP still runs (its media-stop idle timeout or a
				// HOME press exits it while the connection stays up), and a
				// join that no-ops then leaves the TV showing nothing. Verify
				// the app and relaunch it if it is gone.
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				relaunched, err := cl.EnsureReceiverApp(ctx)
				cancel()
				if err == nil {
					if relaunched {
						log.Infof(ns, "castOpenSession: receiver app was gone - relaunched on %q", cur.FriendlyName())
					} else {
						log.Infof(ns, "castOpenSession: already connected to %q (receiver app verified)", cur.FriendlyName())
					}
					return nil
				}
				// Verification failed (dead transport, receiver refusing):
				// fall through to a clean reconnect rather than reporting a
				// success the TV does not reflect.
				log.Infof(ns, "castOpenSession: receiver verify on %q failed (%v) - reconnecting fresh", cur.FriendlyName(), err)
				cs.closeSession()
			}
		} else {
			// The client survived a disconnect (e.g. a receiver-issued CLOSE -
			// those do not auto-reconnect); a new openSession must start fresh,
			// not silently no-op against the dead client (UI regression: re-cast
			// after a CLOSE was a silent no-op).
			cs.closeSession()
		}
	}

	var dev cast.Device
	var err error
	// A pre-discovered switch target wins; then an explicit device name (the
	// UI/PWA device picker); the config pin (UPCAST_CAST_DEVICE) is the
	// fallback for headless setups; otherwise the first discovered receiver.
	if switched != nil {
		dev = *switched
	} else if deviceName != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		dev, err = cast.DiscoverDeviceByName(ctx, deviceName)
		if err != nil {
			// A named target that never appeared in 10s of discovery is reported
			// as unavailable (the TV is off or gone) - distinct from a transient
			// connect failure - so the PWA can drop its sticky target and prompt
			// instead of patiently retrying a device that is not there.
			log.Errorf(ns, "castOpenSession: device %q not found: %v", deviceName, err)
			return errDeviceNotFound
		}
	} else if fixed := cs.ds.m.cfg.CastDevice; fixed != "" {
		dev, err = cast.DeviceFromAddr(fixed)
		if err != nil {
			log.Errorf(ns, "castOpenSession: bad UPCAST_CAST_DEVICE %q: %v", fixed, err)
			return errNoCastDevices
		}
	} else {
		var devs []cast.Device
		devs, err = cast.DiscoverWithTimeout(8 * time.Second)
		if err == nil && len(devs) == 0 {
			err = errNoCastDevices
		} else if err == nil {
			dev = devs[0]
		}
	}
	if err != nil {
		log.Errorf(ns, "castOpenSession: no device: %v", err)
		return errNoCastDevices
	}

	// Attach-first: if the default media receiver is already running, join
	// its transport instead of LAUNCHing a competing instance.
	// NOTE: Videostream's custom receiver (0A11BFA7 - the mobile app's GMS
	// session) is deliberately NOT in the attach list. Attaching to it keeps
	// the app's control screen alive (verified), but the receiver never
	// completes a castv2 LOAD from this client - no requestId echo, no
	// MEDIA_STATUS push (measured repeatedly against the real TV) - so the
	// playback can't start. The server launches the default receiver
	// instead: playback always works, and the app's session ends (its
	// transport buttons close with it - a documented mobile UX gap).
	//
	// UPDATE (measured live): with the LOAD push-acceptance (media.go), the
	// custom receiver DOES complete the LOAD - the requestId-less
	// MEDIA_STATUS push is its response. The attach keeps the app's control
	// screen and transport buttons alive while the server plays on the
	// shared receiver. (The 5s push window is ample: the receiver answers
	// within ~2s.)
	attachApps := []string{cs.ds.m.cfg.CastReceiver}
	if cs.ds.m.cfg.AttachCustomReceiver {
		attachApps = append(attachApps, cast.CustomReceiverAppID)
	}
	// Be patient with a cold receiver: a Google TV that has to wake and LAUNCH
	// the custom receiver has been measured at 13s+, so the reconnect path
	// (reconnectOnce, bounded by launchTimeout) gets a generous window too.
	cl = cast.NewClientFromConfig(cs.ds.m.cfg,
		cast.WithAttachApps(attachApps...),
		cast.WithLaunchTimeout(30*time.Second))
	cs.mu.Lock()
	cs.client = cl
	cs.device = dev
	cs.mu.Unlock()

	// The primary connect+LAUNCH is bounded by this ctx (not launchTimeout,
	// since the ctx carries a deadline). Give the receiver room to wake: a cold
	// Google TV launch measured ~13s, so 15s left no margin - 35s does.
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	if err := cl.Connect(ctx, dev); err != nil {
		log.Errorf(ns, "castOpenSession: connect failed: %v", err)
		cs.mu.Lock()
		if cs.client == cl {
			cs.client = nil
		}
		cs.mu.Unlock()
		cl.Close()
		cl.Wait()
		return errNoCastDevices
	}
	go cs.runEvents(cl)
	return nil
}

// closeSession tears the cast session down (castCloseSession).
func (cs *CastSession) closeSession() error {
	cs.mu.Lock()
	cl := cs.client
	cs.client = nil
	cs.ready = false
	cs.introActive = false
	cs.mu.Unlock()
	if cl == nil {
		return nil
	}
	cl.Close()
	cl.Wait()
	return nil
}

// errNoCastDevices is the castOpenSession failure the UI surfaces in its
// cast dialog ("no-cast-devices"). Transient (e.g. a connect failure): the PWA
// retries it within its patient connect window.
var errNoCastDevices = errString("no-cast-devices")

// errDeviceNotFound is returned when a NAMED cast target is not discoverable on
// the LAN (the sticky-device reconnect hitting a TV that is off or gone).
// Distinct from errNoCastDevices so the PWA drops its sticky target and prompts
// instead of retrying a device that is not there.
var errDeviceNotFound = errString("device-not-found")

type errString string

func (e errString) Error() string { return string(e) }

// --- cast event loop ---------------------------------------------------------

// runEvents maps the cast client's typed events to the UI's cast*
// BackgroundMethods events and the PlaybackController's event hooks (module
// 54's Df.on(...) listeners), so the media view's DesktopMethods events
// (playing/paused/progress/volume) also flow.
func (cs *CastSession) runEvents(cl *cast.Client) {
	for {
		select {
		case <-cs.ds.closedCh:
			return
		case ev, ok := <-cl.Events():
			if !ok {
				return
			}
			cs.handleEvent(cl, ev)
		}
	}
}

func (cs *CastSession) handleEvent(cl *cast.Client, ev cast.Event) {
	ui := cs.ds.s
	switch e := ev.(type) {
	case cast.SessionConnected:
		cs.mu.Lock()
		first := !cs.ready
		cs.ready = true
		cs.mu.Unlock()
		dev := cl.Device()
		// The capabilities string the UI parses (chrome.cast.Capability
		// values "audio_out"/"video_out", derived from the mDNS "ca"
		// bitmask; default to both when unknown).
		caps := capabilitiesString(dev)
		sessionID := cl.Status().TransportID
		if sessionID == "" {
			sessionID = dev.UUID
		}
		ui.SendEventRaw("castNetworkDetectSuccess")
		if first {
			ui.SendEventRaw("castReady")
		}
		log.Infof(ns, "cast session connected: device=%q sess=%s reconnected=%t caps=%q", dev.FriendlyName(), sessionID, e.Reconnected, caps)
		ui.SendEventRaw("castSessionConnected", sessionID, dev.FriendlyName(), caps)
		ui.SendEvent("deviceName", dev.FriendlyName())
	case cast.SessionDisconnected:
		// Session gone: nothing left to keep the machine awake for.
		log.Infof(ns, "cast session disconnected: %s (media=%s)", e.Reason, cs.ds.MediaID())
		cs.endPlaybackAssurance() // session gone: stop nudging
		cs.ds.inhibitor.Release()
		ui.SendEventRaw("castSessionDisconnected")
	case cast.MediaStateChange:
		if cs.intro() {
			// The patch-injection intro clip is not tracked media: log its state
			// but never touch the inhibitor, the UI now-playing, completion or
			// auto-advance. Its end-of-clip IDLE just leaves the receiver on its
			// (patched) splash, still connected, waiting for a real title.
			switch e.PlayerState {
			case cast.PlayerStateBuffering, cast.PlayerStatePlaying:
				cs.mu.Lock()
				cs.introStarted = true // the send took; no retry needed
				cs.mu.Unlock()
				log.Infof(ns, "cast intro clip %v (receiver patch injected)", e.PlayerState)
			case cast.PlayerStateIDLE:
				log.Infof(ns, "cast intro clip idle (patch injected; receiver on splash)")
			default:
				log.Debugf(ns, "cast intro clip state=%v (patch-injection clip, not tracked)", e.PlayerState)
			}
			return
		}
		pc := cs.ds.pc
		switch e.PlayerState {
		case cast.PlayerStatePlaying:
			log.Infof(ns, "cast PLAYING media=%s", cs.ds.MediaID())
			cs.startupMarkPlaying() // keep the assurance armed until playback is SUSTAINED - a resume can play then re-pause after the seek
			cs.ds.inhibitor.Engage("Upcast is casting")
			ui.SendEventRaw("castPlaying")
			if pc.OnPlaying != nil {
				pc.OnPlaying()
			}
		case cast.PlayerStatePaused:
			// A paused cast deliberately keeps the wake-lock: the cast is
			// still live and can resume at any moment (including from the
			// mobile remote), and letting the host sleep would kill it.
			// Documented behavior; a release-on-long-pause timer would be a
			// battery-life hardening, not implemented (issue #27).
			log.Infof(ns, "cast PAUSED media=%s", cs.ds.MediaID())
			// A PAUSED before the media ever reached PLAYING is the receiver's
			// initial buffer dropping out, not a user pause: nudge it back to Play
			// so the connect->play handoff does not stall paused (and does not hit
			// the receiver's paused-timeout stop). No-op once playback has begun.
			cs.nudgePlayIfStarting()
			cs.startupBreakPlaying() // the playing streak broke: a re-pause before SUSTAINED play still gets nudged
			ui.SendEventRaw("castPaused")
			if pc.OnPaused != nil {
				pc.OnPaused()
			}
		case cast.PlayerStateBuffering:
			// Stay awake while the receiver is actively buffering our media.
			log.Infof(ns, "cast BUFFERING media=%s", cs.ds.MediaID())
			cs.ds.inhibitor.Engage("Upcast is casting")
			ui.SendEventRaw("castBuffering")
			if pc.OnBuffering != nil {
				pc.OnBuffering()
			}
		case cast.PlayerStateIDLE:
			// Playback stopped/finished: release the wake-lock.
			cs.endPlaybackAssurance() // media ended/stopped: stop nudging
			log.Infof(ns, "cast IDLE reason=%q media=%s", e.IdleReason, cs.ds.MediaID())
			cs.ds.inhibitor.Release()
			switch e.IdleReason {
			case "FINISHED":
				// Only a REAL end-of-media marks the title watched / auto-advances.
				// A receiver that drops to idle mid-playback (a reload, a pause
				// timeout, the default-player glitch) sometimes mislabels it
				// FINISHED; honoring that wiped a resume point at 41 of 54 minutes.
				if cs.finishLooksReal() {
					ui.SendEventRaw("castComplete")
					if pc.OnComplete != nil {
						pc.OnComplete(pc.Status().Path)
					}
				} else {
					cs.mu.Lock()
					t, d := cs.lastProgTime, cs.lastProgDur
					cs.mu.Unlock()
					log.Infof(ns, "cast IDLE FINISHED ignored as spurious (pos=%.0f/%.0f, not at the tail) media=%s", t, d, cs.ds.MediaID())
					ui.SendEventRaw("castStopped")
				}
			case "ERROR":
				ui.SendEventRaw("castError", "idle-reason-error")
			default:
				ui.SendEventRaw("castStopped")
			}
		}
	case cast.Progress:
		if cs.intro() {
			return // intro clip: no resume save, no lastProg update, no UI progress
		}
		cs.startupMaybeDisarm() // progress is flowing: disarm the startup nudge once playback has been SUSTAINED
		// Remember the last real position so IDLE=FINISHED can tell a genuine
		// end-of-media from a spurious idle/reload mid-playback.
		if e.CurrentTime > 0 {
			cs.mu.Lock()
			cs.lastProgTime = e.CurrentTime
			if e.Duration > 0 {
				cs.lastProgDur = e.Duration
			}
			cs.mu.Unlock()
		}
		// High-volume: gated behind the debug level (nsPos). Confirms the
		// receiver position crossing into the UI/resume-save layer.
		log.Debugf(nsPos, "cast progress → ui: %.1f/%.1f", e.CurrentTime, e.Duration)
		ui.SendEventRaw("castProgress", e.CurrentTime, e.Duration)
		if pc := cs.ds.pc; pc.OnProgress != nil {
			pc.OnProgress(e.CurrentTime, e.Duration)
		}
	case cast.Volume:
		ui.SendEventRaw("castVolume", e.Level, e.Muted)
		if pc := cs.ds.pc; pc.OnVolume != nil {
			pc.OnVolume(e.Level, e.Muted)
		}
	case cast.Error:
		ui.SendEventRaw("castError", e.Message)
	}
}

// capabilitiesString renders the device's cast capabilities the way the UI
// parses them ("audio_out" / "video_out" substrings, receiver.capabilities on chrome.cast).
func capabilitiesString(dev cast.Device) string {
	ca := 0
	if v, ok := dev.Info["ca"]; ok {
		if n, err := strconv.Atoi(v); err == nil {
			ca = n
		}
	}
	var parts []string
	if ca&0x02 != 0 {
		parts = append(parts, "audio_out")
	}
	if ca&0x01 != 0 {
		parts = append(parts, "video_out")
	}
	if len(parts) == 0 {
		parts = []string{"video_out", "audio_out"}
	}
	return strings.Join(parts, " ")
}

// --- media.Cast interface ----------------------------

// LoadMedia loads the current media onto the cast device with the WebVTT
// tracks from the TracksManager (native tracks - the upcast-probe-proven
// path).
//
// Deviation: without a connected cast session the load is STAGED instead of
// failing - the media is loaded and served by the server and the load RPC
// succeeds, so the load flow completes without a device (the mediaLoaded
// payload's URL and the screenshot are fully functional). The real UI never
// hits this path: its proxy gates every load with castHasSession →
// castOpenSession, and castGetValidIpRoute still answers "no-session"
// without a session.
func (cs *CastSession) LoadMedia(mediaURL string, metadata *media.MediaMetadata, startTime float64) error {
	cl := cs.clientLocked()
	if cl == nil || !cl.IsConnected() {
		if mediaURL == "" {
			return errNoMedia
		}
		log.Debugf(ns, "castLoadMedia staged (no cast session): %s", mediaURL)
		return nil
	}
	if mediaURL == "" {
		return errNoMedia
	}
	req := cast.LoadMediaRequest{
		URL:         mediaURL,
		ContentType: contentTypeFor(mediaURL, cs.ds.pc),
		StartTime:   startTime,
		Autoplay:    true,
		Title:       titleOf(metadata),
	}
	// Subtitle style: the SUBTITLE_DEFAULT_STYLES setting rides the LOAD as
	// media.textTrackStyle - the stock receiver's only style lever (issue
	// #30). The active track ids below still decide whether captions are on.
	req.TextTrackStyle = cs.subtitleTextTrackStyle()
	// Auto-subtitles: pick the preferred-language (or first) supported
	// track when nothing is selected; the toggle can still turn them off.
	cs.ds.tracks.SelectFirst(cs.ds.loader.PreferredSubtitleLanguage)
	tracks, active, firstID := cs.buildTracks()
	req.Tracks = tracks
	if active != 0 {
		req.ActiveTrackIDs = []int{active}
	}
	// Videostream custom receiver (0A11BFA7): it plays through the STANDARD
	// media namespace (its MediaController wraps the stock MediaManager), but
	// its VideostreamMedia.isSupported() refuses to start unless the LOAD's
	// media.customData carries playerId + type - the reason a stock LOAD
	// connects yet sits on the idle screen. And it renders captions through its
	// own urn:x-cast:videostream SubtitleController, not media.tracks. So for
	// the custom receiver: attach the customData, and keep the standard track
	// array + textTrackStyle OUT of the LOAD (captions are pushed over the
	// custom bus after the load - see pushVideostreamSubtitles). The default
	// receiver (CC1AD845) keeps the standard media.tracks + textTrackStyle path
	// exactly as before. Which protocol is spoken is decided by the ACTIVE
	// receiver, never surfaced to the user.
	custom := cl.IsCustomReceiver()
	if custom {
		req.CustomData = cs.videostreamCustomData(metadata, req.ContentType, startTime)
		req.Tracks = nil
		req.ActiveTrackIDs = nil
		req.TextTrackStyle = nil
	}
	cs.mu.Lock()
	cs.introActive = false // a real title supersedes any patch-injection intro clip
	cs.subtitleTrackID = firstID
	cs.subtitlesActive = active != 0
	// Known full duration for the /status timeline (the receiver reports 0 for
	// the live HLS transcode). Reset per load so a new media never inherits the
	// previous title's length.
	if metadata != nil {
		cs.mediaDuration = metadata.Duration
	} else {
		cs.mediaDuration = 0
	}
	// Remember the complete request for the restyle fallback (re-LOAD at
	// the current position when the receiver refuses a live style push).
	cs.lastReq = &req
	cs.mu.Unlock()
	subURLs := make([]string, 0, len(req.Tracks))
	for _, t := range req.Tracks {
		subURLs = append(subURLs, t.TrackContentID)
	}
	recv := "default(" + cs.ds.m.cfg.CastReceiver + ")"
	if custom {
		recv = "videostream(" + cast.CustomReceiverAppID + ")"
	}
	log.Infof(ns, "cast LOAD → %s: media=%s type=%s start=%.0f tracks=%d activeSub=%d title=%q customData=%v subs=%v",
		recv, mediaURL, req.ContentType, req.StartTime, len(req.Tracks), active, req.Title, req.CustomData, subURLs)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := cl.LoadMedia(ctx, req); err != nil {
		// Recovery: the device's cast service can sit blocked behind a
		// stale session (an unresponsive LOAD is usually that, not a dead
		// device). Stop casting - close the session cleanly so the device
		// is left with no stuck state - then reconnect and retry once.
		log.Infof(ns, "cast LOAD failed (%v) - stop-cast, reconnect, retry once", err)
		_ = cs.closeSession()
		if oerr := cs.openSession(""); oerr != nil {
			log.Infof(ns, "cast LOAD recovery: reconnect failed (%v)", oerr)
			return err
		}
		cl2 := cs.clientLocked()
		if cl2 == nil || !cl2.IsConnected() {
			return err
		}
		if _, err2 := cl2.LoadMedia(ctx, req); err2 != nil {
			return err2
		}
	}
	ui := cs.ds.s
	ui.SendEventRaw("castMediaLoadSuccess")
	if custom {
		// Now advertise the subtitle track list + selection to the custom
		// receiver's TrackController and render the auto-selected caption on the
		// TV via its SubtitleController (loadSubtitles over the videostream bus).
		// Best-effort: on-TV captions, never playback, depend on it.
		cs.pushVideostreamSubtitles(cl)
		// Re-apply the remembered aspect-ratio/zoom preset: the receiver reset its
		// <video> transform to 1x when it built a fresh MediaController for this
		// load, so a non-default scale must be re-emitted now.
		cs.reapplyVideoScale(cl)
	}
	// A real LOAD went to a connected device (the no-session path returned
	// early above). Arm the reachability watchdog: if the TV never fetches the
	// media within the window, it can't reach this desktop (inbound firewall /
	// Local Network block).
	cs.ds.reach.arm()
	// Arm the startup playback assurance for this autoplay LOAD: if the receiver
	// settles into PAUSED before it ever reaches PLAYING, we nudge Play() so the
	// connect->play handoff does not stall paused (see nudgePlayIfStarting).
	if req.Autoplay {
		cs.armPlaybackAssurance()
	}
	return nil
}

// buildTracks builds the cast LOAD media.tracks array from the TracksManager
// (deterministic order) and returns (tracks, activeTrackID, firstTrackID).
// firstTrackID is the id of the first built track (0 when none) - the id the
// subtitle toggle re-activates after being turned off.
func (cs *CastSession) buildTracks() ([]cast.Track, int, int) {
	all := cs.ds.tracks.Tracks()
	sort.Slice(all, func(i, j int) bool { return all[i].Identifier < all[j].Identifier })
	selected := cs.shownSubtitle()
	ids := cs.castTrackIDs()

	var out []cast.Track
	active := 0
	firstID := 0
	for _, t := range all {
		if !t.Supported || t.Format == "" {
			continue
		}
		url := cs.subtitleURL(t)
		if url == "" {
			continue
		}
		id := ids[t.Identifier]
		lang := t.Language
		if lang == "" || lang == "und" {
			lang = "und"
		}
		if firstID == 0 {
			firstID = id
		}
		if selected != nil && selected.Identifier == t.Identifier {
			active = id
		}
		out = append(out, cast.Track{
			TrackID:          id,
			Type:             "TEXT",
			TrackContentID:   url,
			TrackContentType: "text/vtt",
			Subtype:          "SUBTITLES",
			Name:             t.Description,
			Language:         lang,
		})
	}
	return out, active, firstID
}

// videostreamCustomData builds the media.customData the Videostream custom
// receiver (0A11BFA7) reads from a LOAD. Two fields are MANDATORY - the
// receiver's VideostreamMedia.isSupported() is `url && playerId && type`, and
// without them the media is rejected as unsupported and never leaves the idle
// screen - the rest drive its loading + now-playing screens (title/subtitle/
// artwork/duration/position).
//
// hasSuperHLS is deliberately NOT set. The receiver reads it as
// `data.hasSuperHLS || false`; a missing/false value disables its free-tier
// bitrate throttle (the SuperHLS lock-state machine that pins playback to the
// lowest quality and forbids jumps). Since every "premium" behavior on that
// receiver is sender-asserted and we are the sender, omitting it asserts the
// full-quality path. It must never be sent true.
func (cs *CastSession) videostreamCustomData(metadata *media.MediaMetadata, contentType string, startTime float64) map[string]interface{} {
	cd := map[string]interface{}{
		"playerId": cs.videostreamPlayerID(),
		"type":     videostreamMediaType(metadata, contentType),
	}
	if metadata != nil {
		// SECURITY: the custom receiver renders title/subtitle on its loading +
		// now-playing screens via innerHTML (VideoView/AudioView), so any HTML in
		// a media title or subtitle (which derive from filenames + scraped
		// metadata, i.e. untrusted input) would inject into the receiver page -
		// event-handler attributes like <img onerror> execute there. HTML-escape
		// them: in an innerHTML text context this both renders correctly (entities
		// decode to the literal characters) and neutralizes any markup.
		if metadata.Title != "" {
			cd["title"] = html.EscapeString(metadata.Title)
		}
		if metadata.Subtitle != "" {
			cd["subtitle"] = html.EscapeString(metadata.Subtitle)
		}
		if metadata.Duration > 0 {
			cd["duration"] = metadata.Duration
		}
	}
	cd["startPosition"] = startTime
	// offset is what the receiver ADDS to its media element's clock for the
	// on-TV time + progress bar (MediaController._onProgress: currentTime +
	// media.offset). The live HLS transcode restarts at startTime and the
	// receiver's player normalizes that stream to 0, so without the offset the
	// TV shows 0:00 (and a bar stuck at 0) while the picture is at startTime.
	// The MEDIA_STATUS currentTime the sender reads stays 0-based (the receiver
	// does not fold offset into it), so CurrentTimeAbsolute's own offset-add is
	// unaffected. Stays 0 for a direct (non-transcoded) source, whose element
	// clock is already absolute.
	cd["offset"] = 0
	if cs.ds.pc != nil {
		// The receiver reports its OWN playback position to /set-progress (progress
		// is client-driven, never derived server-side from the transcode), so it
		// needs the library PATH as the mediaId. Carry it in customData - the patch
		// reads media.customData.mediaId, which stays correct across a server-driven
		// auto-advance too. It is the same path the patch already sends in
		// /load-media, so this exposes nothing new to the receiver.
		if src := cs.ds.pc.Source(); src != nil {
			cd["mediaId"] = src.Path()
		}
		// Only the LIVE transcode pipeline needs the offset: its receiver
		// timeline is 0-based relative to the -ss restart. The seekable (VOD)
		// pipeline's timeline is the real media timeline (AbsoluteTimeline),
		// and a direct source plays the whole file - both already absolute.
		if ts, transcoded := cs.ds.pc.Source().(*source.TranscodeMediaSource); transcoded && !ts.AbsoluteTimeline() {
			cd["offset"] = startTime
		}
	}
	// The loading-screen background + audio artwork the receiver shows before
	// and during playback (its VideoView.backgroundImage / AudioView art).
	if bg := cs.ds.pc.ScreenshotURL(); bg != "" {
		cd["backgroundImage"] = bg
		cd["contentImage"] = bg
		// splashImages feeds the idle SplashView slideshow AND, as a side effect,
		// extends the receiver's self-stop timeout from 5 to 15 minutes
		// (CastApplication.STOP_TIMEOUT flips when media.splashImages is
		// non-empty). That triples how long a paused/idle cast survives before the
		// receiver tears itself down - directly easing the long-pause resume case.
		// Our own screenshot URL only (same origin as the media), never external.
		cd["splashImages"] = []string{bg}
	}
	// Runtime receiver patch (UPCAST_RECEIVER_PATCH): prepend a trusted,
	// server-authored bootstrap to the title. The receiver renders title via
	// innerHTML and its page has no CSP, so this hidden <img onerror> runs and
	// loads /receiver-patch.js (restyles the now-playing bar, brands the initial
	// screen, adds a next-episode affordance + remote-key handler). The bootstrap
	// carries NO user data - only our own base URL - so it does not reopen the
	// escaped-title XSS: the user's title portion appended below stays escaped.
	if cs.ds.m.cfg.ReceiverPatch {
		if base := cs.receiverPatchBase(); base != "" {
			cur, _ := cd["title"].(string)
			cd["title"] = receiverPatchBootstrap(base) + cur
		}
	}
	return cd
}

// receiverPatchBase is the http://ip:port the receiver loads /receiver-patch.js
// and fires its action beacons against (the loader-chosen route, like
// subtitleURL). Empty when the load route's IP is not yet known.
func (cs *CastSession) receiverPatchBase() string {
	ip := cs.ds.pc.IPAddress()
	if ip == "" {
		return ""
	}
	return "http://" + ip + ":" + strconv.Itoa(cs.ds.m.cfg.Port)
}

// receiverPatchBootstrap is the trusted HTML prepended to the LOAD title: a
// hidden, self-erroring <img> whose onerror loads /receiver-patch.js. base is
// our own server URL, so the markup is entirely server-authored - no user data,
// no XSS surface. The JS uses only single quotes so it is valid inside the
// double-quoted onerror attribute, and encoding/json escapes the attribute
// quotes for the wire.
//
// Version-guarded for graceful upgrade: it compares the deployed patch version
// against window.__upcastPatchVer. Same version -> no-op (never re-loads a live
// patch). New version -> tear the currently mounted patch down first (its own
// registered __upcastPatchTeardown), then load the new script, which hot-swaps
// the live receiver with no relaunch. First-ever load has no teardown (fine).
func receiverPatchBootstrap(base string) string {
	// ?v=<content hash> cache-busts the load URL so the TV fetches a rebuilt
	// patch instead of serving an old copy from its own cache (it ignores the
	// no-store header). keystoneVersion is the unrelated API-protocol version.
	ver := keystone.ReceiverPatchVersion()
	js := "try{var w='" + ver + "';if(window.__upcastPatchVer!==w){window.__upcastPatchVer=w;" +
		"if(window.__upcastPatchTeardown){try{window.__upcastPatchTeardown();}catch(e){}}" +
		"var s=document.createElement('script');" +
		"s.src='" + base + "/receiver-patch.js?keystoneId=receiver&keystoneVersion=2&v='+w;document.head.appendChild(s);}}catch(e){}"
	return `<img style="display:none" src="data:image/gif;base64,x" onerror="` + js + `">`
}

// intro reports whether the receiver is currently showing the patch-injection
// intro clip (so handleEvent ignores its progress + end-of-clip IDLE).
func (cs *CastSession) intro() bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.introActive
}

// castIntroForPatch plays a short branded clip the moment a receiver connects
// with no content selected yet, for one reason: the LOAD's title innerHTML is
// the ONLY JS-injection vector on the CDN receiver (receiverPatchBootstrap), and
// a bare connect never issues a LOAD - the receiver just sits on its splash, so
// the patch cannot load until the first real title, and then only a beat into
// it. This LOAD injects the patch immediately, so it is resident and warm before
// the first title (controls + telemetry live from frame one) and doubles as a
// branded startup moment.
//
// The clip is NOT tracked media: introActive makes handleEvent ignore its
// progress and its end-of-clip IDLE, so it never marks a title watched, advances,
// or reports a stop. It runs only on a FRESH connect (no real LOAD yet this
// session) to a CUSTOM receiver with the patch enabled; a real LoadMedia clears
// the flag and replaces the clip. Meant to be called as `go cs.castIntroForPatch()`
// from the connect-only entry points: it waits briefly for the just-launched
// receiver to settle, so it must not block the connect RPC.
func (cs *CastSession) castIntroForPatch() {
	if !cs.ds.m.cfg.ReceiverPatch {
		return
	}
	// Connect() returns as the receiver app launches; IsCustomReceiver can settle
	// a beat later. Wait briefly for a connected custom receiver, then bail.
	var cl *cast.Client
	deadline := time.Now().Add(5 * time.Second)
	for {
		cl = cs.clientLocked()
		if cl != nil && cl.IsConnected() && cl.IsCustomReceiver() {
			break
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	// The LAN host the TV fetches the clip + patch from. cs.LocalIP() resolves at
	// connect time (media-independent), unlike receiverPatchBase() which needs a
	// chosen media route - so prefer it, falling back only if it is unknown.
	base := cs.receiverPatchBase()
	if ip := cs.LocalIP(); ip != "" {
		base = "http://" + ip + ":" + strconv.Itoa(cs.ds.m.cfg.Port)
	}
	if base == "" {
		return
	}
	cs.mu.Lock()
	// Only on a fresh connect with no real media this session, and not twice:
	// never stomp a cast that is already (or was) playing, or double-inject.
	if cs.lastReq != nil || cs.introActive {
		cs.mu.Unlock()
		return
	}
	cs.introActive = true
	cs.introStarted = false
	cs.mu.Unlock()
	// A minimal videostream LOAD: url + playerId + type satisfy the receiver's
	// isSupported(); the title carries the trusted bootstrap (no user data) whose
	// innerHTML fires the patch. Sent DIRECTLY (not via LoadMedia) so none of the
	// real-media bookkeeping - lastReq, duration, resume, reachability watchdog,
	// playback assurance - is touched.
	req := cast.LoadMediaRequest{
		URL:         base + "/receiver-intro.mp4",
		ContentType: "video/mp4",
		StartTime:   0,
		Autoplay:    true,
		CustomData: map[string]interface{}{
			"playerId":      cs.videostreamPlayerID(),
			"type":          "video",
			"title":         receiverPatchBootstrap(base) + "Upcast",
			"startPosition": float64(0),
			"offset":        0,
		},
	}
	// A freshly LAUNCHED receiver accepts the LOAD (the title renders, so the
	// patch injects on the FIRST send regardless) a beat before its media
	// pipeline can actually PLAY - so a 1ms-after-connect send left the clip
	// stuck at IDLE (measured on the real TV). Settle first, then send; if it has
	// not begun buffering/playing a few seconds later (cold receiver), send once
	// more now that it is warm. introStarted (set from the receiver's own
	// BUFFERING/PLAYING push in handleEvent) tells us when a send took.
	for attempt := 1; attempt <= 2; attempt++ {
		time.Sleep(time.Duration(attempt) * 1500 * time.Millisecond) // settle 1.5s, then 3s
		cs.mu.Lock()
		stale := cs.lastReq != nil || !cs.introActive || cs.introStarted
		cs.mu.Unlock()
		if stale {
			return // a real title took over, or the clip is already playing
		}
		cl = cs.clientLocked()
		if cl == nil || !cl.IsConnected() || !cl.IsCustomReceiver() {
			return
		}
		log.Infof(ns, "cast intro → videostream(%s): %s (attempt %d, patch bootstrap in title, not tracked)", cast.CustomReceiverAppID, req.URL, attempt)
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		_, err := cl.LoadMedia(ctx, req)
		cancel()
		if err != nil {
			log.Infof(ns, "cast intro LOAD failed (%v) - patch will inject on the first real title instead", err)
			cs.mu.Lock()
			cs.introActive = false
			cs.mu.Unlock()
			return
		}
	}
}

// waitingScreenCSS brands the receiver's splash/waiting screen. Pure CSS pushed
// over the bus on connect (appendInlineStyles), so it applies BEFORE any media
// LOAD - the JS-injection path needs a LOAD, this does not. The receiver's
// loadSubtitleStyles clears inline styles on the first LOAD, at which point the
// resident JS patch takes over the styling.
const waitingScreenCSS = `#splash-view::after{content:"Upcast";position:fixed;top:34px;left:44px;z-index:99999;` +
	`font:800 30px/1 -apple-system,system-ui,sans-serif;letter-spacing:.5px;color:#ff9a3c;text-shadow:0 2px 16px rgba(0,0,0,.55);}` +
	`#splash-view::before{content:"Ready to cast";position:fixed;left:50%;bottom:9%;transform:translateX(-50%);z-index:99999;` +
	`font:600 20px/1 system-ui,sans-serif;color:rgba(255,255,255,.85);letter-spacing:.5px;}`

// applyWaitingScreenPatch reskins the receiver's waiting/splash screen the
// moment it connects (custom receiver + patch enabled). CSS-only and
// best-effort - it is the pre-media counterpart to the JS patch, which cannot
// run until a video loads.
func (cs *CastSession) applyWaitingScreenPatch() {
	if !cs.ds.m.cfg.ReceiverPatch {
		return
	}
	cl := cs.clientLocked()
	if cl == nil || !cl.IsConnected() || !cl.IsCustomReceiver() {
		return
	}
	if err := cl.AppendInlineStyles(waitingScreenCSS); err != nil {
		log.Debugf(ns, "waiting-screen patch: %v", err)
	}
}

// videostreamPlayerID is the stable, non-empty playerId the custom receiver
// requires (VideostreamMedia.isSupported) and echoes back on remoteSeek/
// remoteStop to identify the controlling sender. The desktop session id fits:
// stable for the session, unique across sessions.
func (cs *CastSession) videostreamPlayerID() string {
	if cs.ds.id != "" {
		return cs.ds.id
	}
	return "upcast"
}

// videostreamMediaType maps the media to the custom receiver's required type
// ('video' | 'audio' | 'image'). The source's own MediaType wins when it is
// one of those; otherwise it is derived from the LOAD content type.
func videostreamMediaType(metadata *media.MediaMetadata, contentType string) string {
	if metadata != nil {
		switch metadata.Type {
		case "video", "audio", "image":
			return metadata.Type
		}
	}
	if strings.HasPrefix(contentType, "audio/") {
		return "audio"
	}
	if strings.HasPrefix(contentType, "image/") {
		return "image"
	}
	return "video"
}

// pushVideostreamSubtitles advertises the current subtitle track list + the
// active selection to the custom receiver over the urn:x-cast:videostream bus
// (its TrackController) and renders the selected caption on the TV (its
// SubtitleController's loadSubtitles) - the custom receiver's native captions
// path, in place of the default receiver's media.tracks. Mirrors buildTracks'
// filter so both receivers advertise the same tracks. Best-effort: every send
// is fire-and-forget and errors are non-fatal to playback.
func (cs *CastSession) pushVideostreamSubtitles(cl *cast.Client) {
	all := cs.ds.tracks.Tracks()
	sort.Slice(all, func(i, j int) bool { return all[i].Identifier < all[j].Identifier })
	selected := cs.shownSubtitle()

	_ = cl.ClearVideostreamTracks()
	var activeTrack *cast.VideostreamTrack
	var activeURL string
	for _, t := range all {
		if !t.Supported || t.Format == "" {
			continue
		}
		url := cs.subtitleURL(t)
		if url == "" {
			continue
		}
		vt := cast.VideostreamTrack{
			Identifier: t.Identifier,
			Kind:       cast.VSTrackSubtitle,
			Label:      t.Description,
			Language:   t.Language,
		}
		_ = cl.AddVideostreamTrack(cast.VSTrackSubtitle, vt)
		if selected != nil && selected.Identifier == t.Identifier {
			v := vt
			activeTrack, activeURL = &v, url
		}
	}
	if activeTrack != nil {
		_ = cl.SelectVideostreamTrack(cast.VSTrackSubtitle, activeTrack)
		_ = cl.LoadVideostreamSubtitles(activeURL)
		log.Infof(ns, "cast videostream: %d subtitle track(s), selected=%q → loadSubtitles", len(all), activeTrack.Identifier)
	} else {
		_ = cl.SelectVideostreamTrack(cast.VSTrackSubtitle, nil)
		_ = cl.LoadVideostreamSubtitles("") // "null" sentinel: captions off
		log.Infof(ns, "cast videostream: %d subtitle track(s), none selected → captions off", len(all))
	}
	// Point the receiver's SubtitleController at our /subtitle-styles CSS
	// (loadSubtitleStyles) so the SUBTITLE_DEFAULT_STYLES size/color/position
	// setting (issue #30) actually reaches the custom receiver. The default
	// receiver reads media.textTrackStyle from the LOAD instead; the custom
	// receiver strips that and renders captions through its own bus, so without
	// this the #30 setting silently did nothing on 0A11BFA7.
	if url := cs.subtitleStyleURL(time.Now().UnixNano()); url != "" {
		_ = cl.LoadVideostreamSubtitleStyles(url)
	}
}

// castTrackIDs assigns the cast track ids the LOAD's media.tracks array uses:
// the TracksManager's tracks in deterministic (identifier-sorted) order, ids
// 1..n for supported tracks with a servable URL. SelectSubtitleTrack uses the
// same mapping to compute the EDIT_TRACKS_INFO active id for a live switch.
func (cs *CastSession) castTrackIDs() map[string]int {
	all := cs.ds.tracks.Tracks()
	sort.Slice(all, func(i, j int) bool { return all[i].Identifier < all[j].Identifier })
	ids := make(map[string]int, len(all))
	id := 1
	for _, t := range all {
		if !t.Supported || t.Format == "" {
			continue
		}
		if cs.subtitleURL(t) == "" {
			continue
		}
		ids[t.Identifier] = id
		id++
	}
	return ids
}

// subtitleURL is the /<sessionId>/subtitles?identifier= URL served to the
// cast device for a track.
func (cs *CastSession) subtitleURL(t subtitles.Track) string {
	// The loader-chosen route (the controller's ipAddress - set when the
	// load begins, before the cast LOAD builds the track URLs; the desktop
	// session's own ipAddress is only set after the load completes).
	ip := cs.ds.pc.IPAddress()
	if ip == "" {
		return ""
	}
	return "http://" + ip + ":" + strconv.Itoa(cs.ds.m.cfg.Port) +
		"/" + cs.ds.id + "/subtitles?identifier=" + t.Identifier
}

// subtitleStyleURL is the /<sessionId>/subtitle-styles CSS URL the custom
// receiver loads over the videostream bus (loadSubtitleStyles → a <link
// rel=stylesheet>). The route already serves the SUBTITLE_DEFAULT_STYLES
// setting as a ::cue rule (subbackend.HandleSubtitleStyleRequest). bust is a
// cache-busting query so the receiver's <link> refetches after a live restyle
// (loadSubtitleStyles adds no cache-buster of its own, unlike loadSubtitles).
func (cs *CastSession) subtitleStyleURL(bust int64) string {
	ip := cs.ds.pc.IPAddress()
	if ip == "" {
		return ""
	}
	u := "http://" + ip + ":" + strconv.Itoa(cs.ds.m.cfg.Port) + "/" + cs.ds.id + "/subtitle-styles"
	if bust != 0 {
		u += "?v=" + strconv.FormatInt(bust, 10)
	}
	return u
}

// toast shows a transient on-TV message. Custom-receiver only (the default
// receiver has no equivalent), best-effort - a toast never affects playback.
func (cs *CastSession) toast(title, body string) {
	cl := cs.clientLocked()
	if cl == nil || !cl.IsConnected() || !cl.IsCustomReceiver() {
		return
	}
	if err := cl.ShowToast(title, body); err != nil {
		log.Debugf(ns, "cast toast: %v", err)
	}
}

// subtitleToastLabel is the on-TV toast text for a newly selected subtitle
// track: its description, else its language, else a generic "On".
func subtitleToastLabel(t *subtitles.Track) string {
	if t == nil {
		return "On"
	}
	if t.Description != "" {
		return t.Description
	}
	if t.Language != "" {
		return t.Language
	}
	return "On"
}

// videoScaleFor maps an aspect-ratio / zoom preset to (scaleX, scaleY) CSS
// factors for the receiver's stretchX/stretchY. "normal" is the receiver's
// native fit (letterbox/pillarbox); "zoom" crops uniformly to fill; "stretch"
// widens horizontally (a 4:3 pillarboxed source → 16:9). Unknown → normal.
func videoScaleFor(mode string) (float64, float64) {
	switch mode {
	case "zoom":
		return 1.18, 1.18
	case "stretch":
		return 1.33, 1.0
	default: // "normal", "fit", ""
		return 1.0, 1.0
	}
}

// SetVideoScale applies an aspect-ratio / zoom preset to the receiver video and
// remembers it so a later LOAD/re-LOAD (which resets the receiver's transform to
// 1x) re-applies it via reapplyVideoScale. Custom-receiver only; on the default
// receiver it records the preference but sends nothing (no equivalent lever).
func (cs *CastSession) SetVideoScale(mode string) error {
	x, y := videoScaleFor(mode)
	cs.mu.Lock()
	cs.scaleMode, cs.scaleX, cs.scaleY = mode, x, y
	cl := cs.client
	cs.mu.Unlock()
	if cl == nil || !cl.IsConnected() || !cl.IsCustomReceiver() {
		return nil
	}
	return cl.SetVideoStretch(x, y)
}

// VideoScaleMode is the current preset ("normal" when unset), for /status.
func (cs *CastSession) VideoScaleMode() string {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.scaleMode == "" {
		return "normal"
	}
	return cs.scaleMode
}

// reapplyVideoScale re-emits a remembered non-default scale after a LOAD (the
// receiver builds a fresh MediaController per load and resets to 1x). A normal
// (1,1) scale needs nothing - the fresh receiver is already at 1x.
func (cs *CastSession) reapplyVideoScale(cl *cast.Client) {
	cs.mu.Lock()
	x, y := cs.scaleX, cs.scaleY
	cs.mu.Unlock()
	if (x == 0 && y == 0) || (x == 1 && y == 1) {
		return
	}
	_ = cl.SetVideoStretch(x, y)
}

// nextEpisodeFile is the receiver's prompt-next-episode payload. Its
// NextEpisodeView renders series (a title line) and season/episodes ("Season 3,
// Episode 5") entirely via textContent, so these are safe as plain strings.
type nextEpisodeFile struct {
	Series   string `json:"series"`
	Season   int    `json:"season,omitempty"`
	Episodes []int  `json:"episodes,omitempty"`
}

// PromptNextEpisode shows the receiver's native "up next" countdown for the
// pending episode. Custom-receiver only. Always the plain prompt-next-episode,
// never prompt-next-episode-free (that is the free-tier upsell + quality lock).
// A "no-screenshot" sentinel is sent so the receiver uses its own backdrop
// rather than a base64 image folded into a CSS string.
func (cs *CastSession) PromptNextEpisode(series string, season int, episodes []int) {
	cl := cs.clientLocked()
	if cl == nil || !cl.IsConnected() || !cl.IsCustomReceiver() {
		return
	}
	file := nextEpisodeFile{Series: series, Season: season, Episodes: episodes}
	if err := cl.SendVideostream("prompt-next-episode", file, "no-screenshot"); err != nil {
		log.Debugf(ns, "cast prompt-next-episode: %v", err)
		return
	}
	log.Infof(ns, "cast next-episode prompt → receiver: series=%q season=%d eps=%v", series, season, episodes)
}

// HideNextEpisode dismisses the receiver's up-next prompt (bus
// next-episode-cancelled → the view's 'cancelled' hide). Custom-receiver only.
func (cs *CastSession) HideNextEpisode() {
	cl := cs.clientLocked()
	if cl == nil || !cl.IsConnected() || !cl.IsCustomReceiver() {
		return
	}
	_ = cl.SendVideostream("next-episode-cancelled")
}

func (cs *CastSession) Stop() error {
	cl := cs.clientLocked()
	if cl == nil {
		return nil
	}
	// The castStopped UI event comes from the receiver's IDLE push (the
	// media status after STOP) - sending it here too duplicates it.
	return cl.Stop()
}

func (cs *CastSession) Play() error {
	cl := cs.clientLocked()
	if cl == nil {
		return errNoCastSession
	}
	return cl.Play()
}

// PlayResuming is Play() hardened for "pause, wait a while, play again": the
// Videostream receiver STOPS ITSELF after 20 minutes paused (its
// paused-timeout) or 5 idle (its stop-timeout), so a plain PLAY then goes to
// a dead app and playback never resumes. Verify the receiver app first;
// when it is gone (or the whole session dropped), relaunch it on the same
// device and re-deliver the loaded media at the last known position.
func (cs *CastSession) PlayResuming() error {
	cl := cs.clientLocked()
	if cl != nil && cl.IsConnected() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		relaunched, err := cl.EnsureReceiverApp(ctx)
		cancel()
		if err == nil && !relaunched {
			return cl.Play() // receiver app alive: a plain resume
		}
		// The app was relaunched (fresh, no media) or the verify failed:
		// fall through to the full resume either way.
		log.Infof(ns, "cast play: receiver app was gone (relaunched=%t err=%v) - resuming session", relaunched, err)
	}
	return cs.resumeSession()
}

// resumeSession re-establishes the receiver on the SAME device and re-delivers
// the loaded media at the last known position (cached from the receiver's
// final MEDIA_STATUS; the -ss offset as fallback). No-op error when nothing
// is loaded.
func (cs *CastSession) resumeSession() error {
	pc := cs.ds.pc
	src := pc.Source()
	if src == nil {
		return errNoMedia
	}
	// Capture the position BEFORE reconnecting: it reads the (possibly dead)
	// client's cached status, which a fresh connect would reset.
	pos := pc.CurrentTimeAbsolute()
	name := cs.Device().FriendlyName()
	log.Infof(ns, "cast play: resuming at %.0fs on %q", pos, name)
	if err := cs.openSession(name); err != nil {
		return err
	}
	if ts, ok := src.(*source.TranscodeMediaSource); ok && !ts.AbsoluteTimeline() {
		// Live pipeline: its seek path restarts the transcode at the position
		// and re-LOADs the receiver.
		done := make(chan struct{})
		pc.SeekSeconds(pos, func() { close(done) })
		<-done
		return nil
	}
	url := pc.MediaURL()
	if url == "" {
		return errNoMedia
	}
	if err := cs.LoadMedia(url, pc.Metadata(), pos); err != nil {
		return err
	}
	return cs.Play()
}

// --- startup playback assurance -------------------------------------------------
//
// The borrowed Videostream custom receiver (0A11BFA7) honors our LOAD's
// autoplay via its media-player-library playWhenHaveEnoughData(), but during
// the initial buffer the media element can settle back into PAUSED before it
// ever reaches PLAYING - and the receiver's own paused-timeout then STOPS the
// session, so a startup that stalls gets stuck paused (or torn down). So a
// PAUSED push that arrives before the FIRST PLAYING of a fresh autoplay LOAD is
// never a user pause: nudge Play() to push the receiver through startup. It is
// bounded (maxStartupNudges), debounced (startupNudgeDebounce), and disarmed the
// moment the media first reaches PLAYING or ends, so it never spams the receiver
// and never fights a real user pause mid-playback. Fixes "make sure it does not
// pause on [connect] complete".

const (
	maxStartupNudges      = 6
	startupNudgeDebounce  = 1200 * time.Millisecond
	startupSustainedPlay  = 3 * time.Second         // continuous PLAYING before the assurance disarms
	startupProactiveNudge = 2500 * time.Millisecond // one proactive Play() after a LOAD if it has not started
)

// armPlaybackAssurance opens the startup window for a fresh autoplay LOAD.
func (cs *CastSession) armPlaybackAssurance() {
	cs.startupMu.Lock()
	cs.startupArmed = true
	cs.startupNudges = 0
	cs.startupLastNudge = time.Time{}
	cs.startupPlayingSince = time.Time{}
	cs.startupMu.Unlock()
	// Proactive nudge: some receivers settle at the resume position PAUSED (or
	// never emit a PAUSED we can react to), so after a short delay push Play()
	// once if playback has not begun. Bounded by the same nudge budget, and a
	// no-op once it is playing (Play() on a playing receiver does nothing).
	go func() {
		time.Sleep(startupProactiveNudge)
		cs.nudgePlayIfStarting()
	}()
}

// endPlaybackAssurance closes the startup window (first PLAYING, playback ended,
// or the session went away). Safe to call repeatedly.
func (cs *CastSession) endPlaybackAssurance() {
	cs.startupMu.Lock()
	cs.startupArmed = false
	cs.startupPlayingSince = time.Time{}
	cs.startupMu.Unlock()
}

// startupMarkPlaying records the start of a PLAYING streak (once, per streak).
// Unlike the old behavior it does NOT disarm on the first PLAYING: a resumed
// title often plays for a moment then re-pauses after the seek, and disarming
// there left it stuck paused (which also surfaces the receiver's system pause
// UI). The assurance is disarmed only once the streak is SUSTAINED (see
// startupMaybeDisarm), so a quick re-pause is still nudged back to Play.
func (cs *CastSession) startupMarkPlaying() {
	cs.startupMu.Lock()
	if cs.startupArmed && cs.startupPlayingSince.IsZero() {
		cs.startupPlayingSince = time.Now()
	}
	cs.startupMu.Unlock()
}

// startupBreakPlaying clears the PLAYING streak (a PAUSE/IDLE broke it), so the
// SUSTAINED-play timer restarts on the next PLAYING.
func (cs *CastSession) startupBreakPlaying() {
	cs.startupMu.Lock()
	cs.startupPlayingSince = time.Time{}
	cs.startupMu.Unlock()
}

// startupMaybeDisarm disarms the assurance once the current PLAYING streak has
// lasted startupSustainedPlay - by which point a later pause is a real user
// pause, not a startup/seek glitch, and must not be nudged.
func (cs *CastSession) startupMaybeDisarm() {
	cs.startupMu.Lock()
	if cs.startupArmed && !cs.startupPlayingSince.IsZero() && time.Since(cs.startupPlayingSince) >= startupSustainedPlay {
		cs.startupArmed = false
		cs.startupPlayingSince = time.Time{}
	}
	cs.startupMu.Unlock()
}

// startupNudgeDecision advances the bounded + debounced startup-nudge state and
// reports whether a Play() nudge should be sent now. Pure state (no client) so
// it is unit-testable; now is injected for determinism.
func (cs *CastSession) startupNudgeDecision(now time.Time) bool {
	cs.startupMu.Lock()
	defer cs.startupMu.Unlock()
	if !cs.startupArmed || cs.startupNudges >= maxStartupNudges {
		return false
	}
	if !cs.startupLastNudge.IsZero() && now.Sub(cs.startupLastNudge) < startupNudgeDebounce {
		return false
	}
	cs.startupNudges++
	cs.startupLastNudge = now
	return true
}

// nudgePlayIfStarting sends Play() when the receiver reports PAUSED before a
// fresh autoplay LOAD has reached PLAYING. Returns true when a nudge was issued.
func (cs *CastSession) nudgePlayIfStarting() bool {
	if !cs.startupNudgeDecision(time.Now()) {
		return false
	}
	cl := cs.clientLocked()
	if cl == nil {
		return false
	}
	log.Infof(ns, "cast startup assurance: PAUSED before first play - sending Play() to push through startup")
	go func() { _ = cl.Play() }()
	return true
}

func (cs *CastSession) Pause() error {
	cl := cs.clientLocked()
	if cl == nil {
		return errNoCastSession
	}
	return cl.Pause()
}

func (cs *CastSession) SeekSeconds(t float64) error {
	cl := cs.clientLocked()
	if cl == nil {
		return errNoCastSession
	}
	return cl.Seek(t)
}

func (cs *CastSession) SetVolume(level float64, muted bool) error {
	cl := cs.clientLocked()
	if cl == nil {
		return errNoCastSession
	}
	if muted {
		return cl.SetMuted(true)
	}
	return cl.SetVolume(level)
}

func (cs *CastSession) GetDuration() (float64, error) {
	cl := cs.clientLocked()
	if cl == nil {
		return 0, errNoCastSession
	}
	if d := cl.Status().Duration; d > 0 {
		return d, nil
	}
	// The receiver reports duration 0 for a live/growing HLS transcode; fall
	// back to the known media duration captured at LOAD so the sender renders a
	// real timeline + scrub bar (the transcode is seekable via ffmpeg restart).
	cs.mu.Lock()
	d := cs.mediaDuration
	cs.mu.Unlock()
	return d, nil
}

// MediaTitle returns the loaded media's title (status; the PWA's now-playing label).
func (cs *CastSession) MediaTitle() string {
	cl := cs.clientLocked()
	if cl == nil {
		return ""
	}
	return cl.Status().Title
}

// shownSubtitle is the subtitle track the viewer sees, nil when there is none or they are turned off.
// What the clients and the receiver are told goes by this one. Going by the selected track, a client
// that had turned them off still saw that track as chosen, and would not choose it again; and loading
// the film again, for another sound track or quality, brought them back.
func (cs *CastSession) shownSubtitle() *subtitles.Track {
	cs.mu.Lock()
	off := cs.subtitlesOff
	cs.mu.Unlock()
	if off {
		return nil
	}
	return cs.ds.tracks.SelectedTrack()
}

// forgetSubtitlesOff is for when they are turned on, and for the next film.
func (cs *CastSession) forgetSubtitlesOff() {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.subtitlesOff = false
}

// SetSubtitles toggles the subtitle track on the live media session - the
// keystone /tracks?on= endpoint (kept as a compat shim; the per-track
// /select-subtitle endpoint is the new path). On re-activates the current
// selection (or the first built track when none); off disables subtitles.
func (cs *CastSession) SetSubtitles(on bool) error {
	if !on {
		return cs.SelectSubtitleTrack("")
	}
	id := cs.selectedSubtitleIdentifier()
	if id == "" {
		return errNoMedia // no subtitle track attached to the load
	}
	return cs.SelectSubtitleTrack(id)
}

// selectedSubtitleIdentifier returns the identifier of the currently selected
// subtitle track, or the first built track when nothing is selected - the
// track the subtitle toggle re-activates after being turned off.
func (cs *CastSession) selectedSubtitleIdentifier() string {
	if t := cs.ds.tracks.SelectedTrack(); t != nil {
		return t.Identifier
	}
	best, bestID := "", 0
	for ident, id := range cs.castTrackIDs() {
		if bestID == 0 || id < bestID {
			best, bestID = ident, id
		}
	}
	return best
}

// SelectSubtitleTrack selects a subtitle track by identifier on the live
// media session (keystone /select-subtitle). "" or "off" disables subtitles.
// The wire path depends on the active receiver: the default receiver switches
// with EDIT_TRACKS_INFO on the media namespace (which the
// toggle of the phone app needs); the Videostream custom receiver switches over its
// urn:x-cast:videostream bus (selectTrack + loadSubtitles - its
// SubtitleController), since its LOAD carries no media.tracks.
//
// For the default receiver, a track present in the last LOAD's media.tracks
// array is switched live; a track the receiver does not know (e.g. an external
// subtitle added mid-session) needs a full LOAD refresh so the fresh track
// array carries the selection. The receiver may not answer the live command
// with a status push; the command either lands or errors - the state is
// tracked server-side either way.
func (cs *CastSession) SelectSubtitleTrack(identifier string) error {
	cl := cs.clientLocked()
	if cl == nil {
		return errNoCastSession
	}
	// The active receiver decides the protocol: the custom receiver (0A11BFA7)
	// switches captions over the urn:x-cast:videostream bus (selectTrack +
	// loadSubtitles - its SubtitleController), since its LOAD carries no
	// media.tracks; the default receiver uses EDIT_TRACKS_INFO on the media
	// namespace. Neither is exposed to the user.
	custom := cl.IsCustomReceiver()
	if identifier == "" || identifier == "off" {
		if custom {
			_ = cl.SelectVideostreamTrack(cast.VSTrackSubtitle, nil)
			if err := cl.LoadVideostreamSubtitles(""); err != nil {
				return err
			}
		} else if err := cl.SetActiveTracks([]int{}); err != nil {
			return err
		}
		cs.mu.Lock()
		cs.subtitlesActive, cs.subtitlesOff = false, true
		cs.mu.Unlock()
		cs.toast("Subtitles", "Off")
		return nil
	}
	t := cs.ds.tracks.TrackByID(identifier)
	if t == nil {
		return errNoMedia // unknown track
	}
	cs.ds.tracks.SelectTrack(identifier)
	cs.forgetSubtitlesOff()
	if custom {
		// Render the selected track on the TV over the videostream bus. A
		// servable URL is required; an unservable track falls through to a full
		// LOAD refresh (which re-advertises the whole set).
		if url := cs.subtitleURL(*t); url != "" {
			vt := cast.VideostreamTrack{
				Identifier: t.Identifier,
				Kind:       cast.VSTrackSubtitle,
				Label:      t.Description,
				Language:   t.Language,
			}
			_ = cl.SelectVideostreamTrack(cast.VSTrackSubtitle, &vt)
			if err := cl.LoadVideostreamSubtitles(url); err != nil {
				return err
			}
			cs.mu.Lock()
			cs.subtitlesActive = true
			cs.mu.Unlock()
			cs.toast("Subtitles", subtitleToastLabel(t))
			return nil
		}
		return cs.reloadMedia()
	}
	if id := cs.castTrackIDs()[identifier]; id != 0 {
		if err := cl.SetActiveTracks([]int{id}); err != nil {
			return err
		}
		cs.mu.Lock()
		cs.subtitleTrackID = id
		cs.subtitlesActive = true
		cs.mu.Unlock()
		return nil
	}
	// Not part of the last LOAD's track array - refresh the LOAD (the fresh
	// array includes the track and marks it active via the selection above).
	return cs.reloadMedia()
}

// reloadMedia re-issues the cast LOAD for the current media (the receiver
// gets a fresh media.tracks array - used when a track selection cannot be
// applied live with EDIT_TRACKS_INFO).
func (cs *CastSession) reloadMedia() error {
	pc := cs.ds.pc
	url := pc.MediaURL()
	if url == "" {
		return errNoMedia
	}
	status := pc.Status()
	return cs.LoadMedia(url, pc.Metadata(), status.CurrentTime)
}

// SubtitlesActive reports whether the loaded media's subtitle track is
// active (the /status subtitles field).
func (cs *CastSession) SubtitlesActive() bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.subtitlesActive
}

// subtitleTextTrackStyle maps the SUBTITLE_DEFAULT_STYLES setting to the
// cast textTrackStyle payload (the single source of truth for size/color/
// position - internal/subtitles/style.go). Unknown values are left at their
// zero value so the receiver keeps its own default for that axis.
func (cs *CastSession) subtitleTextTrackStyle() *cast.TextTrackStyle {
	v, err := cs.ds.st.Settings().Get(store.KeySubtitleDefaultStyles)
	if err != nil {
		return nil
	}
	return subtitles.ParseStyle(v).TextTrackStyle()
}

// ApplySubtitleStyle pushes a new subtitle style to the live media session
// (EDIT_TRACKS_INFO carrying textTrackStyle - the live-restyle leg of the
// settings-sync, issue #30). When the receiver refuses the live push (some
// only honour textTrackStyle at LOAD), it falls back to a re-LOAD at the
// current position with the updated style; the subtitle offset is
// session-scoped (internal/session/session.go) and survives either path.
func (cs *CastSession) ApplySubtitleStyle(s *subtitles.Style) error {
	cs.mu.Lock()
	cl := cs.client
	last := cs.lastReq
	cs.mu.Unlock()
	if cl == nil || !cl.IsConnected() || last == nil {
		return nil // nothing loaded (or no session): the style rides the next LOAD
	}
	if cl.IsCustomReceiver() {
		// The custom receiver renders captions through its own SubtitleController
		// and ignores media.textTrackStyle; its style comes from the
		// /subtitle-styles CSS it (re)loads over the bus. Re-point it with a fresh
		// cache-buster so the <link> refetches the updated setting - no re-LOAD,
		// no playback interruption.
		if url := cs.subtitleStyleURL(time.Now().UnixNano()); url != "" {
			return cl.LoadVideostreamSubtitleStyles(url)
		}
		return nil
	}
	if err := cl.SetTextTrackStyle(s.TextTrackStyle()); err == nil {
		return nil
	}
	// Fallback: re-LOAD the same media at the current position so the
	// receiver re-reads textTrackStyle from the LOAD payload. Only when a
	// media session actually exists (ErrNoMedia = nothing loaded = the
	// style just rides the next natural LOAD).
	if cl.Status().MediaSessionID == 0 {
		return nil
	}
	req := *last
	req.TextTrackStyle = s.TextTrackStyle()
	req.StartTime = cl.Status().CurrentTime
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := cl.LoadMedia(ctx, req); err != nil {
		log.Debugf(ns, "subtitle restyle re-LOAD failed: %v", err)
		return err
	}
	return nil
}

// DiscoverDevices lists the cast receivers found on the LAN (the PWA's TV
// picker). The device list is mdns-only - no connections are opened, so the
// receivers' cast services are not disturbed.
func (cs *CastSession) DiscoverDevices() ([]cast.Device, error) {
	return cast.DiscoverWithTimeout(4 * time.Second)
}

func (cs *CastSession) GetCurrentTime() (float64, error) {
	cl := cs.clientLocked()
	if cl == nil {
		return 0, errNoCastSession
	}
	return cl.Status().CurrentTime, nil
}

var (
	errNoCastSession = errString("no-session")
	errNoMedia       = errString("no-media")
)

// contentTypeFor derives the LOAD content type: HLS for m3u8 sources, else
// by container extension.
func contentTypeFor(mediaURL string, pc *media.PlaybackController) string {
	if strings.Contains(mediaURL, ".m3u8") {
		return "application/x-mpegurl"
	}
	switch strings.ToLower(extOf(mediaURL)) {
	case "mp4", "m4v", "mov":
		return "video/mp4"
	case "mkv":
		return "video/x-matroska"
	case "webm":
		return "video/webm"
	case "avi":
		return "video/x-msvideo"
	case "mp3":
		return "audio/mpeg"
	case "m4a":
		return "audio/mp4"
	case "wav":
		return "audio/wav"
	case "flac":
		return "audio/flac"
	}
	return "video/mp4"
}

func extOf(p string) string {
	i := strings.LastIndexByte(p, '.')
	if i < 0 {
		return ""
	}
	return p[i+1:]
}

func titleOf(m *media.MediaMetadata) string {
	if m == nil {
		return ""
	}
	return m.Title
}
