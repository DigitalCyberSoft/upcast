package cast

import (
	"encoding/json"

	"github.com/vishen/go-chromecast/cast"
	pb "github.com/vishen/go-chromecast/cast/proto"
)

// videostream.go implements the Videostream custom receiver's message-bus
// protocol (App ID 0A11BFA7), reverse-engineered from the receiver source
// (js/MessageController.js, js/TrackController.js, js/SubtitleController.js).
//
// The custom receiver drives LOAD / PLAY / PAUSE / SEEK / STOP through the
// STANDARD Cast media namespace (its MediaController wraps the stock
// cast.receiver.MediaManager), so those commands are unchanged from the
// default-receiver path. What is different, and what this file adds, is:
//
//  1. A second app namespace, urn:x-cast:videostream, carrying an
//     EventEmitter-over-JSON message bus. Frames are {type,id?,args}; an
//     "emit" frame's args are applied straight to the receiver's EventEmitter
//     (args[0] is the event name), so an emit of ["selectTrack","subtitle",t]
//     fires selectTrack("subtitle", t) on the receiver. This is the channel
//     the receiver's SubtitleController / TrackController listen on.
//
//  2. A LOAD whose media.customData carries playerId + type: the receiver's
//     VideostreamMedia.isSupported() requires both (url && playerId && type)
//     or it logs "unsupported" and sits on the idle screen. That gate - not a
//     transport problem - is why a stock LOAD connects but never plays on
//     0A11BFA7. The customData fields are set by the session layer; the media
//     namespace acceptance of the receiver's requestId-less MEDIA_STATUS push
//     (see media.go LoadMedia) completes the LOAD.
//
// The receiver JS is Videostream's copyright; this is a clean-room Go
// implementation of the observed wire contract, not a port of their code.

// nsVideostream is the custom receiver's message-bus namespace
// (MessageController.VIDEOSTREAM_NAMESPACE).
const nsVideostream = "urn:x-cast:videostream"

// Message-bus frame types (MessageController._onMessage switch). We only ever
// send "emit" (fire-and-forget events); "rpc"/"cb"/"ack" are the receiver's
// guaranteed-delivery machinery, used by the mobile app's setup handshake,
// which the server does not need to drive.
const (
	vsTypeEmit = "emit"
	vsTypeRPC  = "rpc"
	vsTypeCb   = "cb"
	vsTypeAck  = "ack"
)

// vsEnvelope is the wire form of one message-bus frame. Embedding
// cast.PayloadHeader gives it Type + a castv2 requestId and satisfies
// cast.Payload; the bus reads only `type` (and, for rpc/cb/ack, its own `id`),
// ignoring the castv2 requestId.
type vsEnvelope struct {
	cast.PayloadHeader               // Type ("emit") + requestId
	ID                 string        `json:"id,omitempty"`
	Args               []interface{} `json:"args,omitempty"`
}

// VideostreamTrack is the track object carried by the custom trackAdded /
// trackSelected / selectTrack events. The receiver keys tracks by
// `identifier` (TrackController._onTrackRemoved compares it) and re-broadcasts
// the whole object to other senders for their track pickers; the extra fields
// are for that UI and are ignored by the receiver itself.
type VideostreamTrack struct {
	Identifier string `json:"identifier"`
	Kind       string `json:"kind,omitempty"` // "subtitle" | "audio"
	Label      string `json:"label,omitempty"`
	Language   string `json:"language,omitempty"`
}

// Track kinds for the custom trackAdded / selectTrack `type` argument
// (TrackController switches on these).
const (
	VSTrackSubtitle = "subtitle"
	VSTrackAudio    = "audio"
)

// vsClearSubtitles is the sentinel URL that turns subtitles OFF via
// loadSubtitles: the receiver's SubtitleController._loadSubtitles loads an
// empty WebVTT track and then skips the real load when the url contains
// "null" (`url.indexOf("null") === -1`).
const vsClearSubtitles = "null"

// IsCustomReceiver reports whether the active session is driving Videostream's
// custom receiver (0A11BFA7) rather than the default media receiver. The
// custom protocol (customData LOAD fields + urn:x-cast:videostream messages)
// is spoken only when this is true; the default receiver keeps the standard
// castv2 media path untouched. The app id is the one actually LAUNCHED or
// ATTACHED to (launchAndAttach records the real attached id), so an attach to
// a running custom receiver is detected even when config names a different
// launch target.
func (c *Client) IsCustomReceiver() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.appID == CustomReceiverAppID
}

// SendVideostream emits a fire-and-forget event on the custom message bus:
// {"type":"emit","args":[event, args...]}. The receiver applies the args to
// its EventEmitter, invoking the handler registered for `event`. No response
// is expected (emit is not acknowledged), so this is a raw send.
func (c *Client) SendVideostream(event string, args ...interface{}) error {
	c.mu.Lock()
	conn, transportID, connected := c.conn, c.state.transportID, c.state.connected
	c.mu.Unlock()
	if !connected || conn == nil || transportID == "" {
		return ErrNoSession
	}
	frame := &vsEnvelope{
		PayloadHeader: cast.PayloadHeader{Type: vsTypeEmit},
		Args:          append([]interface{}{event}, args...),
	}
	infof("cast → videostream: emit %q (%d arg(s)) ns=%s transport=%s", event, len(args), nsVideostream, transportID)
	return c.sendRaw(conn, frame, c.opts.senderID, transportID, nsVideostream)
}

// ClearVideostreamTracks tells the receiver to drop its audio+subtitle track
// lists (TrackController "clearTracks"), the reset the sender sends before
// re-advertising the tracks of a freshly loaded media.
func (c *Client) ClearVideostreamTracks() error {
	return c.SendVideostream("clearTracks")
}

// AddVideostreamTrack advertises one track to the receiver's TrackController
// (trackAdded). kind is VSTrackSubtitle or VSTrackAudio.
func (c *Client) AddVideostreamTrack(kind string, track VideostreamTrack) error {
	return c.SendVideostream("trackAdded", kind, track)
}

// SelectVideostreamTrack selects a track on the receiver (selectTrack). kind
// is VSTrackSubtitle or VSTrackAudio; a nil track deselects (the "off" case).
func (c *Client) SelectVideostreamTrack(kind string, track *VideostreamTrack) error {
	if track == nil {
		return c.SendVideostream("selectTrack", kind, nil)
	}
	return c.SendVideostream("selectTrack", kind, *track)
}

// LoadVideostreamSubtitles points the receiver's SubtitleController at a WebVTT
// URL (loadSubtitles) - this is what actually renders captions on the TV for
// the custom receiver. Passing vsClearSubtitles turns captions off.
func (c *Client) LoadVideostreamSubtitles(url string) error {
	if url == "" {
		url = vsClearSubtitles
	}
	return c.SendVideostream("loadSubtitles", url)
}

// LoadVideostreamSubtitleStyles points the receiver's SubtitleController at a
// stylesheet URL (loadSubtitleStyles) - the custom-receiver equivalent of the
// media namespace textTrackStyle, driving on-TV caption size/color/position
// (issue #30). Optional: a nil/empty url is a no-op.
func (c *Client) LoadVideostreamSubtitleStyles(url string) error {
	if url == "" {
		return nil
	}
	return c.SendVideostream("loadSubtitleStyles", url)
}

// ShowToast displays a transient title + message card on the receiver screen
// (ToastView, urn:x-cast:videostream "toast"). The receiver renders both
// strings via textContent, so they are shown literally with no markup, and the
// card fades on its own after a few seconds. Fire-and-forget.
func (c *Client) ShowToast(title, content string) error {
	return c.SendVideostream("toast", title, content)
}

// AppendInlineStyles injects a <style> block into the receiver page
// (SubtitleController "appendInlineStyles"). Pure CSS - the receiver appends it
// as a first-party <style>, so it works the moment the receiver connects, before
// any media LOAD (the JS-injection path needs a LOAD; this one does not). Used
// to reskin the waiting/splash screen on connect. NOTE: the receiver's
// loadSubtitleStyles clears inline styles, so this is a pre-media/waiting-screen
// treatment; the JS patch takes over the styling once media plays.
func (c *Client) AppendInlineStyles(css string) error {
	return c.SendVideostream("appendInlineStyles", css)
}

// SetVideoStretch scales the receiver's <video> element (MediaController
// stretchX/stretchY): x and y are CSS scale factors, 1.0 = the receiver's
// native fit. Used for aspect-ratio / zoom presets. Values MUST be numbers
// (they are sent as JSON numbers); the receiver applies scaleX()/scaleY()
// transforms and, for the y term, divides into a caption counter-scale, so a
// non-numeric value there is coerced to NaN rather than injected.
func (c *Client) SetVideoStretch(x, y float64) error {
	if err := c.SendVideostream("stretchX", x); err != nil {
		return err
	}
	return c.SendVideostream("stretchY", y)
}

// handleVideostream logs an inbound custom-bus frame (the receiver's
// broadcasts: loading, trackAdded/trackSelected, remoteSeek/remoteStop,
// prompt-next-episode, ...). Playback state itself flows through the standard
// MEDIA_STATUS pushes, so these are surfaced for observability (and to feed
// the liveness monitor) rather than acted on. Logging them makes the custom
// namespace visible in the cast log so a live cast is verifiable end-to-end.
func (c *Client) handleVideostream(msg *pb.CastMessage) {
	var frame struct {
		Type string            `json:"type"`
		Args []json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal([]byte(msg.GetPayloadUtf8()), &frame); err != nil {
		debugf("videostream frame parse error: %v", err)
		return
	}
	switch frame.Type {
	case vsTypeEmit:
		event := ""
		if len(frame.Args) > 0 {
			_ = json.Unmarshal(frame.Args[0], &event)
		}
		switch event {
		case "loading", "remoteSeek", "remoteStop", "trackSelected", "selectTrack",
			"prompt-next-episode", "next-episode-loading", "cancelled":
			infof("cast ← videostream: %q (%d arg(s))", event, max0(len(frame.Args)-1))
		default:
			debugf("cast ← videostream: %q (%d arg(s))", event, max0(len(frame.Args)-1))
		}
	case vsTypeAck, vsTypeCb:
		debugf("cast ← videostream: %s frame", frame.Type)
	default:
		debugf("cast ← videostream: unrecognized frame type %q", frame.Type)
	}
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}
