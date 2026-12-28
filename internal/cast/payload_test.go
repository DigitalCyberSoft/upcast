package cast

import (
	"encoding/json"
	"testing"

	"github.com/vishen/go-chromecast/cast"
)

// TestLoadWithTracksJSON pins the exact JSON shape of the LOAD payload the
// upcast-probe proved against a real Google TV Streamer (BUFFERING ->
// PLAYING with WebVTT subtitles). Any change to this shape must be a
// deliberate decision.
func TestLoadWithTracksJSON(t *testing.T) {
	load := &LoadWithTracks{
		PayloadHeader:  cast.PayloadHeader{Type: "LOAD"},
		Autoplay:       true,
		ActiveTrackIDs: []int{1},
		CurrentTime:    0,
		Media: MediaInfo{
			ContentID:   "http://10.0.0.5:34455/test-clip.mp4",
			ContentType: "video/mp4",
			StreamType:  "BUFFERED",
			Metadata:    map[string]interface{}{"metadataType": 0, "title": "Upcast Probe"},
			Tracks: []Track{{
				TrackID:          1,
				Type:             "TEXT",
				TrackContentID:   "http://10.0.0.5:34455/test-subs.vtt",
				TrackContentType: "text/vtt",
				Subtype:          "SUBTITLES",
				Name:             "English",
				Language:         "en-US",
			}},
		},
	}
	load.SetRequestId(42)

	b, err := json.Marshal(load)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"type":"LOAD","requestId":42,` +
		`"media":{"contentId":"http://10.0.0.5:34455/test-clip.mp4","contentType":"video/mp4","streamType":"BUFFERED",` +
		`"metadata":{"metadataType":0,"title":"Upcast Probe"},` +
		`"tracks":[{"trackId":1,"type":"TEXT","trackContentId":"http://10.0.0.5:34455/test-subs.vtt","trackContentType":"text/vtt",` +
		`"subtype":"SUBTITLES","name":"English","language":"en-US"}]},` +
		`"activeTrackIds":[1],"autoplay":true,"currentTime":0}`
	if got := string(b); got != want {
		t.Fatalf("LOAD payload mismatch\n got: %s\nwant: %s", got, want)
	}
}

// TestLoadWithTracksNoTracks pins the shape when no subtitle tracks are
// attached (the default for subtitle-less loads).
func TestLoadWithTracksNoTracks(t *testing.T) {
	load := &LoadWithTracks{
		PayloadHeader:  cast.PayloadHeader{Type: "LOAD"},
		Autoplay:       true,
		ActiveTrackIDs: []int{},
		CurrentTime:    12,
		Media: MediaInfo{
			ContentID:   "http://10.0.0.5:5557/s-1/media?id=42",
			ContentType: "video/mp4",
			StreamType:  "BUFFERED",
		},
	}
	load.SetRequestId(7)
	b, err := json.Marshal(load)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"type":"LOAD","requestId":7,` +
		`"media":{"contentId":"http://10.0.0.5:5557/s-1/media?id=42","contentType":"video/mp4","streamType":"BUFFERED"},` +
		`"activeTrackIds":[],"autoplay":true,"currentTime":12}`
	if got := string(b); got != want {
		t.Fatalf("LOAD payload mismatch\n got: %s\nwant: %s", got, want)
	}
}

// TestLoadWithTextTrackStyle pins the LOAD payload shape with a subtitle
// style attached (issue #30: the setting applied to the receiver at load).
func TestLoadWithTextTrackStyle(t *testing.T) {
	load := &LoadWithTracks{
		PayloadHeader:  cast.PayloadHeader{Type: "LOAD"},
		Autoplay:       true,
		ActiveTrackIDs: []int{1},
		CurrentTime:    0,
		Media: MediaInfo{
			ContentID:   "http://10.0.0.5:5557/s-1/media?id=42",
			ContentType: "video/mp4",
			StreamType:  "BUFFERED",
			Tracks: []Track{{
				TrackID:          1,
				Type:             "TEXT",
				TrackContentID:   "http://10.0.0.5:5557/s-1/subtitles?identifier=x",
				TrackContentType: "text/vtt",
				Subtype:          "SUBTITLES",
				Name:             "English",
				Language:         "en",
			}},
			TextTrackStyle: &TextTrackStyle{
				FontScale:            1.8,
				ForegroundColor:      "#ffff00FF",
				EdgeType:             "OUTLINE",
				EdgeColor:            "#111111FF",
				WindowType:           "NORMAL",
				WindowRelativeOffset: 0.05,
			},
		},
	}
	load.SetRequestId(7)
	b, err := json.Marshal(load)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"type":"LOAD","requestId":7,` +
		`"media":{"contentId":"http://10.0.0.5:5557/s-1/media?id=42","contentType":"video/mp4","streamType":"BUFFERED",` +
		`"tracks":[{"trackId":1,"type":"TEXT","trackContentId":"http://10.0.0.5:5557/s-1/subtitles?identifier=x","trackContentType":"text/vtt",` +
		`"subtype":"SUBTITLES","name":"English","language":"en"}],` +
		`"textTrackStyle":{"fontScale":1.8,"foregroundColor":"#ffff00FF","edgeType":"OUTLINE","edgeColor":"#111111FF",` +
		`"windowType":"NORMAL","windowRelativeOffset":0.05}},` +
		`"activeTrackIds":[1],"autoplay":true,"currentTime":0}`
	if got := string(b); got != want {
		t.Fatalf("LOAD payload mismatch\n got: %s\nwant: %s", got, want)
	}
}

// TestEditTracksInfoShapes pins the two EDIT_TRACKS_INFO variants: the
// active-track toggle (always carries activeTrackIds, empty included) and
// the style-only restyle (no activeTrackIds - the receiver keeps the
// current set).
func TestEditTracksInfoShapes(t *testing.T) {
	active := []int{}
	edit := &EditTracksInfo{
		PayloadHeader:  cast.PayloadHeader{Type: "EDIT_TRACKS_INFO"},
		MediaSessionID: 7,
		ActiveTrackIDs: &active,
	}
	edit.SetRequestId(42)
	b, err := json.Marshal(edit)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"type":"EDIT_TRACKS_INFO","requestId":42,"mediaSessionId":7,"activeTrackIds":[]}`
	if got := string(b); got != want {
		t.Fatalf("EDIT_TRACKS_INFO (tracks) mismatch\n got: %s\nwant: %s", got, want)
	}

	style := &TextTrackStyle{FontScale: 1.4, ForegroundColor: "#ffffffFF", EdgeType: "OUTLINE", EdgeColor: "#0b346eFF"}
	edit = &EditTracksInfo{
		PayloadHeader:  cast.PayloadHeader{Type: "EDIT_TRACKS_INFO"},
		MediaSessionID: 7,
		TextTrackStyle: style,
	}
	edit.SetRequestId(43)
	b, err = json.Marshal(edit)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want = `{"type":"EDIT_TRACKS_INFO","requestId":43,"mediaSessionId":7,` +
		`"textTrackStyle":{"fontScale":1.4,"foregroundColor":"#ffffffFF","edgeType":"OUTLINE","edgeColor":"#0b346eFF"}}`
	if got := string(b); got != want {
		t.Fatalf("EDIT_TRACKS_INFO (style) mismatch\n got: %s\nwant: %s", got, want)
	}
}

// TestMediaCommandPayloads pins the wire shape of PLAY/PAUSE/SEEK and
// SET_VOLUME messages (matching the go-chromecast library's proven usage).
func TestMediaCommandPayloads(t *testing.T) {
	// PLAY / PAUSE: mediaSessionId tagged MediaHeader.
	pause := &cast.MediaHeader{
		PayloadHeader:  cast.PauseHeader,
		MediaSessionId: 7,
	}
	pause.SetRequestId(42)
	b, err := json.Marshal(pause)
	if err != nil {
		t.Fatalf("marshal pause: %v", err)
	}
	wantPause := `{"type":"PAUSE","requestId":42,"mediaSessionId":7,"currentTime":0,"resumeState":""}`
	if got := string(b); got != wantPause {
		t.Fatalf("PAUSE payload mismatch\n got: %s\nwant: %s", got, wantPause)
	}

	// SEEK with resume.
	seek := &cast.MediaHeader{
		PayloadHeader:  cast.SeekHeader,
		MediaSessionId: 7,
		CurrentTime:    30,
		ResumeState:    "PLAYBACK_START",
	}
	seek.SetRequestId(42)
	b, err = json.Marshal(seek)
	if err != nil {
		t.Fatalf("marshal seek: %v", err)
	}
	wantSeek := `{"type":"SEEK","requestId":42,"mediaSessionId":7,"currentTime":30,"resumeState":"PLAYBACK_START"}`
	if got := string(b); got != wantSeek {
		t.Fatalf("SEEK payload mismatch\n got: %s\nwant: %s", got, wantSeek)
	}

	// SET_VOLUME level.
	vol := &cast.SetVolume{
		PayloadHeader: cast.VolumeHeader,
		Volume:        cast.Volume{Level: 0.5},
	}
	vol.SetRequestId(42)
	b, err = json.Marshal(vol)
	if err != nil {
		t.Fatalf("marshal set volume: %v", err)
	}
	wantVol := `{"type":"SET_VOLUME","requestId":42,"volume":{"level":0.5,"muted":false}}`
	if got := string(b); got != wantVol {
		t.Fatalf("SET_VOLUME payload mismatch\n got: %s\nwant: %s", got, wantVol)
	}

	// SET_VOLUME muted only (level omitted).
	mute := &cast.SetVolume{
		PayloadHeader: cast.VolumeHeader,
		Volume:        cast.Volume{Muted: true},
	}
	mute.SetRequestId(42)
	b, err = json.Marshal(mute)
	if err != nil {
		t.Fatalf("marshal mute: %v", err)
	}
	wantMute := `{"type":"SET_VOLUME","requestId":42,"volume":{"muted":true}}`
	if got := string(b); got != wantMute {
		t.Fatalf("SET_VOLUME(mute) payload mismatch\n got: %s\nwant: %s", got, wantMute)
	}
}
