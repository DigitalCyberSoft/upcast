package cast

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/vishen/go-chromecast/cast"
	pb "github.com/vishen/go-chromecast/cast/proto"
)

// Track describes a media track (subtitle) attached to a LOAD. The default
// receiver (CC1AD845) accepts WebVTT subtitle tracks - proven end-to-end by
// the upcast-probe against a real Google TV Streamer.
type Track struct {
	TrackID          int    `json:"trackId"`
	Type             string `json:"type"`             // "TEXT"
	TrackContentID   string `json:"trackContentId"`   // URL of the .vtt
	TrackContentType string `json:"trackContentType"` // "text/vtt"
	Subtype          string `json:"subtype"`          // "SUBTITLES"
	Name             string `json:"name"`
	Language         string `json:"language"`
}

// TextTrackStyle is the receiver's subtitle style (media.textTrackStyle in
// LOAD and EDIT_TRACKS_INFO - the lever the stock default receiver
// CC1AD845 honours). Field semantics follow the Cast SDK: fontScale 1.0 is
// the receiver's default caption size, colors are #RRGGBBAA, and the window
// placement pins captions to an edge (windowRelativeOffset 0 = bottom,
// 1 = top). Zero values keep the receiver's own default for that axis.
type TextTrackStyle struct {
	FontScale            float64 `json:"fontScale,omitempty"`
	ForegroundColor      string  `json:"foregroundColor,omitempty"`
	BackgroundColor      string  `json:"backgroundColor,omitempty"`
	EdgeType             string  `json:"edgeType,omitempty"` // "OUTLINE", "DROP_SHADOW", ...
	EdgeColor            string  `json:"edgeColor,omitempty"`
	WindowType           string  `json:"windowType,omitempty"` // "NONE" (receiver default) or "NORMAL"
	WindowRelativeOffset float64 `json:"windowRelativeOffset,omitempty"`
}

// MediaInfo is the media section of a LOAD payload and of MEDIA_STATUS
// events. Ported from the probe.
//
// CustomData is the receiver-specific side channel of the LOAD. It is empty
// for the default receiver (CC1AD845). For Videostream's custom receiver
// (0A11BFA7) the session layer fills it with the fields that receiver's
// VideostreamMedia reads - notably playerId and type, which its
// isSupported() gate requires before it will play at all - plus the
// title/subtitle/artwork/duration it shows on its loading + now-playing
// screens. Marshaled with sorted keys by encoding/json, so the wire shape is
// deterministic.
type MediaInfo struct {
	ContentID      string                 `json:"contentId"`
	ContentType    string                 `json:"contentType"`
	StreamType     string                 `json:"streamType"`
	Metadata       map[string]interface{} `json:"metadata,omitempty"`
	Tracks         []Track                `json:"tracks,omitempty"`
	TextTrackStyle *TextTrackStyle        `json:"textTrackStyle,omitempty"`
	CustomData     map[string]interface{} `json:"customData,omitempty"`
}

// LoadWithTracks is the MEDIA LOAD payload carrying subtitle tracks.
// go-chromecast's LoadMediaCommand lacks track fields, so this hand-rolled
// payload (ported verbatim from the upcast-probe) is used instead. Exported
// for reuse by callers that need the raw payload.
//
// Deviation from the probe: CurrentTime is float64 rather than int, so
// sub-second resume positions are preserved; the JSON shape is unchanged for
// whole seconds.
type LoadWithTracks struct {
	cast.PayloadHeader
	Media          MediaInfo `json:"media"`
	ActiveTrackIDs []int     `json:"activeTrackIds"`
	Autoplay       bool      `json:"autoplay"`
	CurrentTime    float64   `json:"currentTime"`
}

// LoadMediaRequest describes a MEDIA LOAD.
type LoadMediaRequest struct {
	URL            string          // media URL the device must fetch (http(s) on the server's LAN IP)
	ContentType    string          // e.g. "video/mp4", "application/x-mpegurl"
	StartTime      float64         // resume position in seconds (currentTime)
	Autoplay       bool            // start playing immediately after load
	Title          string          // optional metadata title
	Tracks         []Track         // WebVTT subtitle tracks to attach
	ActiveTrackIDs []int           // track ids active at load time; nil/empty = subtitles off
	TextTrackStyle *TextTrackStyle // subtitle style to apply at load (may be nil)
	// CustomData is copied verbatim into media.customData. Nil for the
	// default receiver; set by the session layer to the Videostream custom
	// receiver's required fields (playerId, type, title, ...) - see MediaInfo.
	CustomData map[string]interface{}
}

// LoadMedia sends MEDIA LOAD carrying the given media and optional WebVTT
// subtitle tracks, waits for the receiver's confirmation and returns the
// assigned media session id. The response and all later MEDIA_STATUS pushes
// update the cached Status() and drive MediaStateChange/Progress events.
func (c *Client) LoadMedia(ctx context.Context, req LoadMediaRequest) (int, error) {
	if req.URL == "" {
		return 0, fmt.Errorf("cast: LoadMedia: empty URL")
	}
	active := req.ActiveTrackIDs
	if active == nil {
		active = []int{} // no subtitles active until the user selects one
	}
	media := MediaInfo{
		ContentID:      req.URL,
		ContentType:    req.ContentType,
		StreamType:     "BUFFERED",
		Tracks:         req.Tracks,
		TextTrackStyle: req.TextTrackStyle,
		CustomData:     req.CustomData,
	}
	if req.Title != "" {
		media.Metadata = map[string]interface{}{"metadataType": 0, "title": req.Title}
	}
	load := &LoadWithTracks{
		PayloadHeader:  cast.PayloadHeader{Type: "LOAD"},
		Media:          media,
		ActiveTrackIDs: active,
		Autoplay:       req.Autoplay,
		CurrentTime:    req.StartTime,
	}

	c.mu.Lock()
	conn, transportID, connected := c.conn, c.state.transportID, c.state.connected
	c.mu.Unlock()
	if !connected || conn == nil || transportID == "" {
		return 0, ErrNoSession
	}

	// Most receivers echo the requestId on the LOAD response. Some
	// (Videostream's custom receiver 0A11BFA7 - measured) answer with a
	// requestId-less MEDIA_STATUS PUSH instead: the requestId wait would
	// time out even though the load landed, so after a short wait for the
	// echoed response, treat a pushed media session as success (the push
	// already applied the session state via handlePush).
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	msg, err := c.sendAndWait(waitCtx, conn, load, transportID, nsMedia)
	if err != nil {
		c.mu.Lock()
		sid := c.state.mediaSessionID
		c.mu.Unlock()
		if sid == 0 {
			return 0, fmt.Errorf("cast: LOAD: %w", err)
		}
		infof("cast LOAD completed via requestId-less MEDIA_STATUS push (msid=%d) - custom-receiver path", sid)
		return sid, nil // the push carried the load result
	}
	c.applyMediaStatus(msg)

	c.mu.Lock()
	sessionID := c.state.mediaSessionID
	c.mu.Unlock()
	infof("cast LOAD completed via echoed response (msid=%d)", sessionID)
	return sessionID, nil
}

// EditTracksInfo is the MEDIA EDIT_TRACKS_INFO payload: it changes the
// active track set (subtitle tracks) and/or the textTrackStyle on the live
// media session. Hand-rolled like LoadWithTracks - go-chromecast has no
// track-control command. Both fields are optional: a nil ActiveTrackIDs
// keeps the current active set, a nil TextTrackStyle leaves the style
// alone, so a payload carrying only one of the two touches just that.
type EditTracksInfo struct {
	cast.PayloadHeader
	MediaSessionID int             `json:"mediaSessionId"`
	ActiveTrackIDs *[]int          `json:"activeTrackIds,omitempty"`
	TextTrackStyle *TextTrackStyle `json:"textTrackStyle,omitempty"`
}

// SetActiveTracks sets the active track set on the current media session.
// An empty list disables all tracks (the subtitle toggle).
func (c *Client) SetActiveTracks(active []int) error {
	c.mu.Lock()
	conn, transportID, connected, sessionID := c.conn, c.state.transportID, c.state.connected, c.state.mediaSessionID
	c.mu.Unlock()
	if !connected || conn == nil || transportID == "" {
		return ErrNoSession
	}
	if sessionID == 0 {
		return ErrNoMedia
	}
	return c.sendRaw(conn, &EditTracksInfo{
		PayloadHeader:  cast.PayloadHeader{Type: "EDIT_TRACKS_INFO"},
		MediaSessionID: sessionID,
		ActiveTrackIDs: &active,
	}, c.opts.senderID, transportID, nsMedia)
}

// SetTextTrackStyle applies a new subtitle style to the live media session
// (EDIT_TRACKS_INFO carrying only textTrackStyle - the live-restyle leg of
// subtitle settings; the active track set is untouched). The receiver may
// only honour style at LOAD: callers fall back to a re-LOAD when this
// errors.
func (c *Client) SetTextTrackStyle(style *TextTrackStyle) error {
	c.mu.Lock()
	conn, transportID, connected, sessionID := c.conn, c.state.transportID, c.state.connected, c.state.mediaSessionID
	c.mu.Unlock()
	if !connected || conn == nil || transportID == "" {
		return ErrNoSession
	}
	if sessionID == 0 {
		return ErrNoMedia
	}
	return c.sendRaw(conn, &EditTracksInfo{
		PayloadHeader:  cast.PayloadHeader{Type: "EDIT_TRACKS_INFO"},
		MediaSessionID: sessionID,
		TextTrackStyle: style,
	}, c.opts.senderID, transportID, nsMedia)
}

// Play resumes playback of the current media.
func (c *Client) Play() error {
	return c.sendMedia(&cast.MediaHeader{PayloadHeader: cast.PlayHeader})
}

// Pause pauses playback of the current media.
func (c *Client) Pause() error {
	return c.sendMedia(&cast.MediaHeader{PayloadHeader: cast.PauseHeader})
}

// Seek seeks the current media to seconds. If playback is paused the
// receiver stays paused after the seek (resumeState PLAYBACK_PAUSE);
// otherwise it resumes (PLAYBACK_START).
func (c *Client) Seek(seconds float64) error {
	c.mu.Lock()
	conn, transportID, connected, sessionID := c.conn, c.state.transportID, c.state.connected, c.state.mediaSessionID
	paused := c.state.playerState == PlayerStatePaused
	c.mu.Unlock()
	if !connected || conn == nil || transportID == "" {
		return ErrNoSession
	}
	if sessionID == 0 {
		return ErrNoMedia
	}
	resume := "PLAYBACK_START"
	if paused {
		resume = "PLAYBACK_PAUSE"
	}
	return c.sendRaw(conn, &cast.MediaHeader{
		PayloadHeader:  cast.SeekHeader,
		MediaSessionId: sessionID,
		CurrentTime:    float32(seconds),
		ResumeState:    resume,
	}, c.opts.senderID, transportID, nsMedia)
}

// Stop stops the current media (MEDIA STOP on the media namespace; the
// receiver app stays running).
func (c *Client) Stop() error {
	return c.sendMedia(&cast.MediaHeader{PayloadHeader: cast.StopHeader})
}

// GetStatus fetches a fresh MEDIA_STATUS from the device (blocking up to the
// request timeout) and returns the current snapshot. The cached Status() is
// updated as a side effect. Use Status() for the always-warm cache.
func (c *Client) GetStatus(ctx context.Context) (Status, error) {
	c.mu.Lock()
	conn, transportID, connected := c.conn, c.state.transportID, c.state.connected
	c.mu.Unlock()
	if !connected || conn == nil || transportID == "" {
		return c.Status(), ErrNoSession
	}
	msg, err := c.sendAndWait(ctx, conn, &cast.PayloadHeader{Type: "GET_STATUS"}, transportID, nsMedia)
	if err != nil {
		return c.Status(), err
	}
	c.applyMediaStatus(msg)
	return c.Status(), nil
}

// sendMedia sends a media command tagged with the current media session id.
func (c *Client) sendMedia(payload cast.Payload) error {
	c.mu.Lock()
	conn, transportID, connected, sessionID := c.conn, c.state.transportID, c.state.connected, c.state.mediaSessionID
	c.mu.Unlock()
	if !connected || conn == nil || transportID == "" {
		return ErrNoSession
	}
	if sessionID == 0 {
		return ErrNoMedia
	}
	if h, ok := payload.(*cast.MediaHeader); ok {
		h.MediaSessionId = sessionID
	}
	return c.sendRaw(conn, payload, c.opts.senderID, transportID, nsMedia)
}

// progressThrottle is the minimum interval between Progress events.
const progressThrottle = 250 * time.Millisecond

// applyMediaStatus applies a MEDIA_STATUS payload (push, poll response or
// command response) to the cached state and emits events.
func (c *Client) applyMediaStatus(msg *pb.CastMessage) {
	var ms cast.MediaStatusResponse
	if err := json.Unmarshal([]byte(msg.GetPayloadUtf8()), &ms); err != nil {
		debugf("MEDIA_STATUS parse error: %v", err)
		return
	}

	c.mu.Lock()
	old := c.state
	if len(ms.Status) == 0 {
		// The receiver reports no media session; clear only if we had one.
		if old.mediaSessionID != 0 || (old.playerState != "" && old.playerState != PlayerStateIDLE) {
			c.state.mediaSessionID = 0
			c.state.playerState = PlayerStateIDLE
			c.state.currentTime = 0
			c.state.duration = 0
			c.mu.Unlock()
			infof("MEDIA_STATUS cleared (receiver reports no media) → IDLE")
			c.emit(MediaStateChange{PlayerState: PlayerStateIDLE})
			return
		}
		c.mu.Unlock()
		return
	}

	st := ms.Status[0]
	changed := false
	if st.MediaSessionId != old.mediaSessionID {
		c.state.mediaSessionID = st.MediaSessionId
		changed = true
	}
	if st.PlayerState != old.playerState {
		c.state.playerState = st.PlayerState
		changed = true
	}
	if st.IdleReason != old.idleReason {
		c.state.idleReason = st.IdleReason
	}
	c.state.currentTime = round3(float64(st.CurrentTime))
	if st.Media.Duration > 0 {
		c.state.duration = round3(float64(st.Media.Duration))
	}
	if st.Media.ContentId != "" {
		c.state.contentID = st.Media.ContentId
	}
	if st.Media.ContentType != "" {
		c.state.contentType = st.Media.ContentType
	}
	if st.Media.Metadata.Title != "" {
		c.state.title = st.Media.Metadata.Title
	}
	snap := c.state
	c.mu.Unlock()

	if changed {
		infof("MEDIA_STATUS push msid=%d state=%s idle=%q type=%s", snap.mediaSessionID, snap.playerState, snap.idleReason, snap.contentType)
		c.emit(MediaStateChange{
			PlayerState:    snap.playerState,
			MediaSessionID: snap.mediaSessionID,
			IdleReason:     snap.idleReason,
			Media:          MediaInfo{ContentID: snap.contentID, ContentType: snap.contentType},
		})
	}
	// Progress: throttled to ~4Hz so a burst of pushed statuses does not
	// flood the UI.
	c.mu.Lock()
	throttled := time.Since(c.state.lastProgressAt) < progressThrottle
	if !throttled {
		c.state.lastProgressAt = time.Now()
	}
	cur, dur := c.state.currentTime, c.state.duration
	c.mu.Unlock()
	if !throttled && (cur != old.currentTime || dur != old.duration) {
		posf("push msid=%d pos=%.1f/%.1f state=%s", snap.mediaSessionID, cur, dur, snap.playerState)
		c.emit(Progress{CurrentTime: cur, Duration: dur})
	}
}

// applyPolledProgress folds ONLY the live position (currentTime/duration) from a
// GET_STATUS poll response into the cache - never the player state or media
// session id. Unlike applyMediaStatus, a poll may answer with a snapshot older
// than a command we sent later, and applying its STATE was the T3 regression the
// poll-not-cached rule guarded against (a stale poll reverting PLAYING→PAUSED).
// A stale POSITION is harmless: it advances monotonically and the next 1s poll
// corrects it. Folding it is what keeps /status's currentTime - and the mobile
// seek bar - advancing during steady playback, when the receiver pushes no
// unsolicited MEDIA_STATUS (issue #106/#14).
func (c *Client) applyPolledProgress(msg *pb.CastMessage) {
	if msg == nil {
		return
	}
	var ms cast.MediaStatusResponse
	if err := json.Unmarshal([]byte(msg.GetPayloadUtf8()), &ms); err != nil {
		return
	}
	if len(ms.Status) == 0 {
		return
	}
	st := ms.Status[0]
	c.mu.Lock()
	// Only fold a poll that describes the media session we are tracking: a
	// zero/mismatched session id means the snapshot is not for our media.
	if st.MediaSessionId == 0 || st.MediaSessionId != c.state.mediaSessionID {
		c.mu.Unlock()
		return
	}
	oldCur, oldDur := c.state.currentTime, c.state.duration
	c.state.currentTime = round3(float64(st.CurrentTime))
	if st.Media.Duration > 0 {
		c.state.duration = round3(float64(st.Media.Duration))
	}
	cur, dur := c.state.currentTime, c.state.duration
	throttled := time.Since(c.state.lastProgressAt) < progressThrottle
	if !throttled {
		c.state.lastProgressAt = time.Now()
	}
	msid := c.state.mediaSessionID
	c.mu.Unlock()
	if cur == oldCur && dur == oldDur {
		return // position unchanged (paused, or two polls within the same second)
	}
	posf("poll msid=%d pos=%.1f/%.1f (folded)", msid, cur, dur)
	// The cache is already fresh for /status; the throttled Progress event just
	// keeps the desktop UI + resume-save advancing between pushes.
	if !throttled {
		c.emit(Progress{CurrentTime: cur, Duration: dur})
	}
}
