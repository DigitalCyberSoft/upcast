package rtc

import (
	"encoding/json"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
)

// MediaResolver maps a contract mediaId (the media path/id the phone names in
// its offer) to an absolute file path on the server, or ok=false when the id
// is not a streamable library file. It is the integration seam the session
// layer wires (internal/session), keeping internal/rtc decoupled from the
// library. The resolver MUST be fail-closed: an unknown or out-of-root id
// returns ok=false and the offer is answered control-only (no media track), so
// a remote caller can never stream an arbitrary file off the host.
type MediaResolver interface {
	ResolveMedia(mediaID string) (path string, ok bool)
}

// SetMedia wires the media leg (issue #49 milestone 2): the resolver that maps
// mediaIds to files, the ffmpeg binary, and the encode options. Called once at
// startup when WebRTC is enabled. Until it is called (or with a nil resolver),
// RTCOffer answers control-only - exactly the M1 behavior.
func (s *Server) SetMedia(resolver MediaResolver, ffmpegPath string, opt WebRTCEncodeOptions) {
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	opt.FFmpegPath = ffmpegPath
	s.mu.Lock()
	s.resolver = resolver
	s.encOpts = opt
	s.mu.Unlock()
}

// mediaConfig returns the current resolver + encode options (nil resolver ⇒
// media disabled).
func (s *Server) mediaConfig() (MediaResolver, WebRTCEncodeOptions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resolver, s.encOpts
}

// controlMsg is a phone→server message on the reliable ordered control data
// channel (peer.go ControlChannelLabel). Seek repositions the encode; play/
// pause are handled client-side on the <video> for this milestone (the server
// keeps encoding - a server-side ffmpeg pause is future work).
type controlMsg struct {
	Type    string  `json:"type"`
	Seconds float64 `json:"seconds"`
}

// handleControl applies one control-channel message to the media pipe.
func handleControl(pipe *MediaPipe, data string) {
	var m controlMsg
	if err := json.Unmarshal([]byte(data), &m); err != nil {
		return
	}
	switch m.Type {
	case "seek":
		if err := pipe.Seek(m.Seconds); err != nil {
			mediaDebugf("seek: %v", err)
		}
	}
}

// Authorize adds a device pubkey/token to the WebRTC allow-list - the
// production caller behind the manage-gated /rtc/authorize endpoint. Implements
// keystone.RTC.
func (s *Server) Authorize(pubkey, name string) error { return s.auth.Authorize(pubkey, name) }

// Revoke removes a device from the allow-list (sticky). Implements keystone.RTC.
func (s *Server) Revoke(pubkey string) error { return s.auth.Revoke(pubkey) }

// AuthorizedDevices lists the current allow-list entries (revoked included) for
// the management UI. Implements keystone.RTC.
func (s *Server) AuthorizedDevices() []keystone.RTCAuthorizedDevice {
	entries := s.auth.List()
	out := make([]keystone.RTCAuthorizedDevice, 0, len(entries))
	for _, e := range entries {
		out = append(out, keystone.RTCAuthorizedDevice{
			Pubkey:  e.Npub,
			Name:    e.Name,
			AddedAt: e.AddedAt,
			Revoked: e.Revoked,
		})
	}
	return out
}
