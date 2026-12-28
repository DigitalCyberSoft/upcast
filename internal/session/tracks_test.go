package session

// tracks_test.go unit-tests the subtitle track plumbing of issue #2: the
// identifier→cast-track-id mapping extracted from buildTracks (castTrackIDs)
// and the selectedSubtitleIdentifier fallback - the pieces SelectSubtitleTrack
// computes the EDIT_TRACKS_INFO active id from.

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/media"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
)

// stubTrackSource is a minimal MediaSource that loads instantly (no ffmpeg):
// enough to give the PlaybackController an ipAddress + mediaID so subtitle
// URLs resolve.
type stubTrackSource struct {
	source.MediaSource // embed; the methods below override the hot path
}

func (s *stubTrackSource) Path() string                                              { return "/tmp/stub.mkv" }
func (s *stubTrackSource) ID() string                                                { return "stub-id" }
func (s *stubTrackSource) Filename() string                                          { return "stub.mkv" }
func (s *stubTrackSource) Title() string                                             { return "Stub" }
func (s *stubTrackSource) Subtitle() string                                          { return "" }
func (s *stubTrackSource) Duration() float64                                         { return 60 }
func (s *stubTrackSource) MediaType() string                                         { return source.MediaTypeVideo }
func (s *stubTrackSource) SourceResolution() (int, int)                              { return 640, 360 }
func (s *stubTrackSource) TargetResolution() (int, int)                              { return 640, 360 }
func (s *stubTrackSource) SourceFPS() float64                                        { return 24 }
func (s *stubTrackSource) ScaleStretch() source.Scale                                { return source.Scale{} }
func (s *stubTrackSource) SubtitleTracks() []source.SubtitleTrack                    { return nil }
func (s *stubTrackSource) AudioTracks() []source.AudioTrack                          { return nil }
func (s *stubTrackSource) AudioTrack() *source.AudioTrack                            { return nil }
func (s *stubTrackSource) Metadata() *source.MediaInfo                               { return &source.MediaInfo{} }
func (s *stubTrackSource) Start(startTime float64, cb func(error, string))           { cb(nil, "stub-id") }
func (s *stubTrackSource) Stop(cb func())                                            { cb() }
func (s *stubTrackSource) SeekSeconds(startTime float64, cb func())                  { cb() }
func (s *stubTrackSource) HandleMediaRequest(w http.ResponseWriter, r *http.Request) {}
func (s *stubTrackSource) HandleFontRequest(name string, w http.ResponseWriter)      {}
func (s *stubTrackSource) GetFontCSS() (string, []source.FontFace)                   { return "", nil }

// newCastSessionForTracks builds a CastSession with a loaded (stubbed)
// controller and an empty TracksManager - the unit-test fixture for the
// track-id mapping.
func newCastSessionForTracks(t *testing.T) *CastSession {
	t.Helper()
	ds := &DesktopSession{
		tracks: subtitles.NewTracksManager(),
		m:      &Manager{cfg: config.Config{Port: 5557}},
	}
	cs := NewCastSession(ds)
	pc := media.NewPlaybackController(nil, 0)
	ds.pc = pc
	loaded := false
	pc.LoadMedia("192.168.1.50", "sid", &stubTrackSource{}, 0, func(err error, id string) {
		if err != nil {
			t.Fatalf("LoadMedia: %v", err)
		}
		loaded = true
	})
	if !loaded {
		t.Fatal("LoadMedia never completed")
	}
	return cs
}

// TestCastTrackIDsMapping: the extracted identifier→cast-track-id mapping
// must skip unsupported/formatless tracks and assign ids in deterministic
// (identifier-sorted) order - the same ids buildTracks puts in the LOAD's
// media.tracks array.
func TestCastTrackIDsMapping(t *testing.T) {
	cs := newCastSessionForTracks(t)
	m := cs.ds.tracks
	m.AddTrack("d", &subtitles.Track{Identifier: "d", Language: "eng", Format: "vtt", Supported: true})
	m.AddTrack("a", &subtitles.Track{Identifier: "a", Language: "fra", Format: "srt", Supported: true})
	m.AddTrack("b", &subtitles.Track{Identifier: "b", Language: "deu", Format: "srt", Supported: false})
	m.AddTrack("c", &subtitles.Track{Identifier: "c", Language: "spa", Format: "", Supported: true})

	got := cs.castTrackIDs()
	want := map[string]int{"a": 1, "d": 2} // sorted order, unsupported/empty skipped
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("castTrackIDs() = %v, want %v", got, want)
	}

	// buildTracks must agree with the mapping (same ids in the LOAD array).
	tracks, active, first := cs.buildTracks()
	if len(tracks) != 2 {
		t.Fatalf("buildTracks len = %d, want 2", len(tracks))
	}
	if tracks[0].TrackID != got["a"] || tracks[1].TrackID != got["d"] {
		t.Fatalf("buildTracks ids = [%d %d], want [1 2]", tracks[0].TrackID, tracks[1].TrackID)
	}
	if active != 0 || first != 1 {
		t.Fatalf("buildTracks active/first = %d/%d, want 0/1", active, first)
	}
}

// TestSelectedSubtitleIdentifier: no selection → the first built track (the
// toggle's "on" target); a selection → the selected track, regardless of
// order.
func TestSelectedSubtitleIdentifier(t *testing.T) {
	cs := newCastSessionForTracks(t)
	m := cs.ds.tracks
	m.AddTrack("z", &subtitles.Track{Identifier: "z", Language: "eng", Format: "srt", Supported: true})
	m.AddTrack("a", &subtitles.Track{Identifier: "a", Language: "fra", Format: "srt", Supported: true})

	if got := cs.selectedSubtitleIdentifier(); got != "a" {
		t.Fatalf("selectedSubtitleIdentifier (no selection) = %q, want first built %q", got, "a")
	}
	m.SelectTrack("z")
	if got := cs.selectedSubtitleIdentifier(); got != "z" {
		t.Fatalf("selectedSubtitleIdentifier = %q, want selected %q", got, "z")
	}
	m.SelectTrack("")
	if got := cs.selectedSubtitleIdentifier(); got != "a" {
		t.Fatalf("selectedSubtitleIdentifier (cleared) = %q, want %q", got, "a")
	}
}
