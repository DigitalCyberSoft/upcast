package rtc

import (
	"fmt"

	"github.com/pion/webrtc/v4"
)

// The media leg of issue #49 (milestone 2). M1 shipped a control-data-channel
// -only peer and deliberately deferred the media track - the "primary
// implementation risk of the epic". This file adds the tracks; mediapipe.go
// feeds them from ffmpeg.
//
// Codec choice: H.264 (constrained baseline) video + Opus audio - the WebRTC
// baseline every browser can decode, so the phone needs no codec negotiation
// (issue #49 "Codec/cast constraints"). HEVC/AC3/VP9 sources are transcoded
// down to this set by the ffmpeg pipeline (mediapipe.go), never sent raw.

// Media stream + track identifiers. Both tracks share one MediaStream id so a
// browser groups them as a single <video> source (SDP a=msid); the phone
// attaches the combined MediaStream to the in-page <video> element that
// PR #45 introduced.
const (
	mediaStreamID = "upcast"
	videoTrackID  = "video"
	audioTrackID  = "audio"
)

// AddMediaTracks adds one H.264 video track and one Opus audio track to the
// PeerConnection. It MUST run on the answerer BEFORE AcceptOffer, so the
// tracks ride the answer SDP and pair with the phone's recvonly m-lines
// (AddTrack before SetRemoteDescription - the canonical pion offer/answer
// order). The tracks stay silent until a MediaPipe feeds them once ICE
// reaches "connected".
func (p *Peer) AddMediaTracks() error {
	video, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000},
		videoTrackID, mediaStreamID)
	if err != nil {
		return fmt.Errorf("rtc: new video track: %w", err)
	}
	if _, err := p.pc.AddTrack(video); err != nil {
		return fmt.Errorf("rtc: add video track: %w", err)
	}
	audio, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2},
		audioTrackID, mediaStreamID)
	if err != nil {
		return fmt.Errorf("rtc: new audio track: %w", err)
	}
	if _, err := p.pc.AddTrack(audio); err != nil {
		return fmt.Errorf("rtc: add audio track: %w", err)
	}
	p.dcMu.Lock()
	p.videoTrack = video
	p.audioTrack = audio
	p.dcMu.Unlock()
	return nil
}

// VideoTrack returns the H.264 sample track (nil until AddMediaTracks).
func (p *Peer) VideoTrack() *webrtc.TrackLocalStaticSample {
	p.dcMu.Lock()
	defer p.dcMu.Unlock()
	return p.videoTrack
}

// AudioTrack returns the Opus sample track (nil until AddMediaTracks).
func (p *Peer) AudioTrack() *webrtc.TrackLocalStaticSample {
	p.dcMu.Lock()
	defer p.dcMu.Unlock()
	return p.audioTrack
}

// attachPipe records the ffmpeg feeder so Peer.Close tears it down (kills
// ffmpeg) even when the teardown is not driven by an ICE state change.
func (p *Peer) attachPipe(mp *MediaPipe) {
	p.dcMu.Lock()
	p.pipe = mp
	p.dcMu.Unlock()
}
