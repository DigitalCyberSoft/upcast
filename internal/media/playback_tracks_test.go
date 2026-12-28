package media

// playback_tracks_test.go covers the issue-2 audio-track switching surface
// of the PlaybackController: the unsupported sentinel for direct sources,
// the HLS restart + re-LOAD path, and the unknown-identifier guard.

import (
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/source"
)

// stubTrackedSource is a non-transcoding (direct) source with two audio
// tracks - the fixture for the unsupported-switch assertion.
type stubTrackedSource struct {
	source.MediaSource // embed; only the track accessors are used here
	audio              []source.AudioTrack
	current            *source.AudioTrack
	info               *source.MediaInfo
}

func (s *stubTrackedSource) AudioTracks() []source.AudioTrack { return s.audio }
func (s *stubTrackedSource) AudioTrack() *source.AudioTrack   { return s.current }
func (s *stubTrackedSource) Metadata() *source.MediaInfo      { return s.info }
func (s *stubTrackedSource) Path() string                     { return "/tmp/direct.mkv" }

func directSourceFixture() *stubTrackedSource {
	return &stubTrackedSource{
		audio: []source.AudioTrack{
			{Identifier: "a1", Track: 1, Language: "eng", Supported: true},
			{Identifier: "a2", Track: 2, Language: "fre", Supported: true},
		},
		current: &source.AudioTrack{Identifier: "a1", Track: 1, Language: "eng", Supported: true},
		info: &source.MediaInfo{
			Path: "/tmp/direct.mkv",
			Source: source.SourceInfo{
				AudioTracks: []source.SourceAudioTrack{
					{Identifier: "a1", Language: "eng", Codec: "aac"},
					{Identifier: "a2", Language: "fre", Codec: "ac3"},
				},
			},
		},
	}
}

// TestSelectAudioTrackDirectUnsupported: a direct (non-transcoding) source
// cannot switch audio - SelectAudioTrack must answer the sentinel, never a
// silent no-op.
func TestSelectAudioTrackDirectUnsupported(t *testing.T) {
	pc, cast := newTestPC()
	pc.mu.Lock()
	pc.source = directSourceFixture()
	pc.ipAddress = "192.168.1.50"
	pc.sessionID = "sid"
	pc.mediaID = "direct"
	pc.mu.Unlock()

	got := "none"
	pc.SelectAudioTrack("a2", func(err error) {
		if err != nil {
			got = err.Error()
		}
	})
	if got != ErrAudioTrackSwitch.Error() {
		t.Fatalf("SelectAudioTrack(direct) = %q, want %q", got, ErrAudioTrackSwitch)
	}
	cast.mu.Lock()
	defer cast.mu.Unlock()
	if len(cast.loads) != 0 {
		t.Fatalf("direct switch must not re-LOAD the device, loads = %v", cast.loads)
	}
}

// TestSelectAudioTrackUnknownIdentifier: an identifier outside the source's
// track list is rejected up front (no transcode restart, no re-LOAD).
func TestSelectAudioTrackUnknownIdentifier(t *testing.T) {
	pc, cast := newTestPC()
	info := &source.MediaInfo{
		ID:   "hls-clip",
		Path: "/tmp/hls.mkv",
		AudioTracks: []source.AudioTrack{
			{Identifier: "a1", Track: 1, Language: "eng", Supported: true},
		},
	}
	hls := source.NewTranscodeMediaSource(info, &source.TranscodeConfig{})
	hls.Stop(nil)
	pc.mu.Lock()
	pc.source = hls
	pc.ipAddress = "192.168.1.50"
	pc.sessionID = "sid"
	pc.mediaID = hls.ID()
	pc.mu.Unlock()

	got := "none"
	pc.SelectAudioTrack("nope", func(err error) {
		if err != nil {
			got = err.Error()
		}
	})
	if got != errNoMedia.Error() {
		t.Fatalf("SelectAudioTrack(unknown) = %q, want %q", got, errNoMedia)
	}
	cast.mu.Lock()
	defer cast.mu.Unlock()
	if len(cast.loads) != 0 {
		t.Fatalf("unknown switch must not re-LOAD the device, loads = %v", cast.loads)
	}
}

// TestSelectAudioTrackHLSReload: on a transcoding source the switch re-maps
// the audio stream and re-issues the cast LOAD at the preserved position
// (the receiver's current time), emitting the TrackTypeAudio selection.
func TestSelectAudioTrackHLSReload(t *testing.T) {
	pc, cast := newTestPC()
	info := &source.MediaInfo{
		ID:       "hls-clip",
		Path:     "/tmp/hls.mkv",
		Duration: 300,
		AudioTracks: []source.AudioTrack{
			{Identifier: "a1", Track: 1, Language: "eng", Supported: true},
			{Identifier: "a2", Track: 2, Language: "fre", Supported: true},
		},
		Source: source.SourceInfo{
			AudioTracks: []source.SourceAudioTrack{
				{Identifier: "a1", Language: "eng", Codec: "aac"},
				{Identifier: "a2", Language: "fre", Codec: "ac3"},
			},
		},
	}
	hls := source.NewTranscodeMediaSource(info, &source.TranscodeConfig{})
	hls.Stop(nil) // stopped: ChangeAudioTrack applies the re-map without ffmpeg

	pc.mu.Lock()
	pc.source = hls
	pc.ipAddress = "192.168.1.50"
	pc.sessionID = "sid"
	pc.mediaID = hls.ID()
	pc.startTime = 42
	pc.mu.Unlock()

	var selected string
	pc.OnTrackSelected = func(tt string, tr interface{}) {
		if tt == TrackTypeAudio {
			if a, ok := tr.(source.AudioTrack); ok {
				selected = a.Identifier
			}
		}
	}

	got := "none"
	pc.SelectAudioTrack("a2", func(err error) {
		if err != nil {
			got = err.Error()
		}
	})
	if got != "none" {
		t.Fatalf("SelectAudioTrack(HLS) = %q, want success", got)
	}
	if hls.AudioTrack() == nil || hls.AudioTrack().Identifier != "a2" {
		t.Fatalf("HLS audioTrack = %+v, want a2", hls.AudioTrack())
	}
	if selected != "a2" {
		t.Fatalf("OnTrackSelected = %q, want a2", selected)
	}
	cast.mu.Lock()
	defer cast.mu.Unlock()
	if len(cast.loads) != 1 {
		t.Fatalf("re-LOAD count = %d, want 1", len(cast.loads))
	}
	wantURL := "http://192.168.1.50:5557/sid/media?id=" + hls.ID()
	if cast.loads[0] != wantURL {
		t.Fatalf("re-LOAD url = %q, want %q", cast.loads[0], wantURL)
	}
	if !cast.played {
		t.Fatal("re-LOAD must resume playback on the device")
	}
}
