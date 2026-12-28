package cast

// Event is a typed session event, received from Client.Events(). Dispatch on
// the concrete types with a type switch:
//
//	switch ev := ev.(type) {
//	case cast.SessionConnected:
//		// session is up: ev.TransportID / FriendlyName / Capabilities
//	case cast.MediaStateChange:
//		// ev.PlayerState: IDLE | BUFFERING | PLAYING | PAUSED
//	case cast.Progress:
//		// ev.CurrentTime / ev.Duration (seconds)
//	case cast.Volume:
//		// ev.Level / ev.Muted
//	case cast.Error:
//		// ev.Message
//	}
type Event interface {
	event()
}

// SessionConnected is emitted when a session is established with a device:
// initially by Connect, and again (with Reconnected=true) after the client
// re-attaches following a connection loss.
type SessionConnected struct {
	TransportID  string   // receiver app transport id (media destination)
	FriendlyName string   // device friendly name
	AppID        string   // the launched receiver app id (e.g. CC1AD845)
	Capabilities []string // device mDNS capabilities ("k=v" strings)
	Reconnected  bool     // true when emitted by the auto-reconnect path
}

func (SessionConnected) event() {}

// SessionDisconnected is emitted when the session ends, either because the
// client was closed (Reason "closed") or because the connection was lost
// (Reason "connection lost" or "receiver closed the session"). After a loss
// the client attempts to reconnect unless Close was called.
type SessionDisconnected struct {
	Reason string
}

func (SessionDisconnected) event() {}

// PlayerState values carried by MediaStateChange.
const (
	PlayerStateIDLE      = "IDLE"
	PlayerStateBuffering = "BUFFERING"
	PlayerStatePlaying   = "PLAYING"
	PlayerStatePaused    = "PAUSED"
)

// MediaStateChange is emitted whenever the device reports a change of player
// state or media session (pushed MEDIA_STATUS and the GET_STATUS poll).
// IdleReason is set for terminal states ("FINISHED", "ERROR", "CANCELLED",
// "INTERRUPTED", "STOPPED").
type MediaStateChange struct {
	PlayerState    string // IDLE | BUFFERING | PLAYING | PAUSED
	MediaSessionID int
	IdleReason     string
	Media          MediaInfo // contentId/contentType of the current media
}

func (MediaStateChange) event() {}

// Progress is emitted as playback advances (pushed MEDIA_STATUS, throttled
// to ~4Hz). Duration is 0 until the receiver reports it.
type Progress struct {
	CurrentTime float64
	Duration    float64
}

func (Progress) event() {}

// Volume is emitted when the receiver volume changes (including the response
// to SetVolume/SetMuted).
type Volume struct {
	Level float64 // 0.0-1.0
	Muted bool
}

func (Volume) event() {}

// Error is emitted when the client cannot recover on its own (for example
// reconnection giving up after the configured retry limit).
type Error struct {
	Message string
}

func (Error) event() {}

// emit delivers an event to the client's event channel, dropping it (with a
// debug log) if the consumer is not draining. Never blocks.
func (c *Client) emit(ev Event) {
	select {
	case c.events <- ev:
	default:
		debugf("event channel full; dropping %T", ev)
	}
}
