package cast

import (
	"math"
	"time"
)

// round3 snaps wire values (float32 on the wire) to 3 decimals so the cache
// does not carry float32 noise (e.g. 0.4 -> 0.4000000059604645).
func round3(f float64) float64 {
	return math.Round(f*1000) / 1000
}

// Status is a snapshot of the current session state, kept fresh by pushed
// MEDIA_STATUS / RECEIVER_STATUS messages and the GET_STATUS poll loop.
// GetStatus returns a freshly fetched snapshot; Status returns the cache.
// The JSON shape is stable so the integration agent can marshal it directly
// into RPC responses if convenient.
type Status struct {
	Connected      bool    `json:"connected"`
	AppID          string  `json:"appId,omitempty"`
	TransportID    string  `json:"transportId,omitempty"`
	PlayerState    string  `json:"playerState,omitempty"` // "" | IDLE | BUFFERING | PLAYING | PAUSED
	MediaSessionID int     `json:"mediaSessionId"`
	CurrentTime    float64 `json:"currentTime"`
	Duration       float64 `json:"duration,omitempty"`
	IdleReason     string  `json:"idleReason,omitempty"`
	ContentID      string  `json:"contentId,omitempty"`
	ContentType    string  `json:"contentType,omitempty"`
	Title          string  `json:"title,omitempty"`
	VolumeLevel    float64 `json:"volumeLevel"`
	Muted          bool    `json:"muted"`
}

// state is the client's internal session state, guarded by Client.mu.
type state struct {
	connected   bool
	transportID string
	appID       string

	mediaSessionID int
	playerState    string
	idleReason     string
	currentTime    float64
	duration       float64
	contentID      string
	contentType    string
	title          string

	volumeLevel float64
	muted       bool

	lastProgressAt time.Time
}

// Status returns the latest cached session snapshot (no network I/O).
func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statusSnapshot()
}

func (c *Client) statusSnapshot() Status {
	return Status{
		Connected:      c.state.connected,
		AppID:          c.state.appID,
		TransportID:    c.state.transportID,
		PlayerState:    c.state.playerState,
		MediaSessionID: c.state.mediaSessionID,
		CurrentTime:    c.state.currentTime,
		Duration:       c.state.duration,
		IdleReason:     c.state.idleReason,
		ContentID:      c.state.contentID,
		ContentType:    c.state.contentType,
		Title:          c.state.title,
		VolumeLevel:    c.state.volumeLevel,
		Muted:          c.state.muted,
	}
}
