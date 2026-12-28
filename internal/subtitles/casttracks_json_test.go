package subtitles

// casttracks_json_test.go - T2 feature test: TracksManager.CastTracks emits
// the exact JSON LOAD payload shape proven by upcast-probe/main.go's track
// struct (trackId/type/trackContentId/trackContentType/subtype/name/language).

import (
	"encoding/json"
	"testing"
)

func TestCastTracksJSONShape(t *testing.T) {
	m := NewTracksManager()
	m.SetMediaSource([]InternalTrack{
		{Identifier: "s1", Language: "en", Format: "srt", Supported: true},
	})
	tracks := m.CastTracks(func(tr *Track) string {
		return "http://192.168.1.41:5557/sess/subtitles?identifier=" + tr.Identifier
	})
	if len(tracks) != 1 {
		t.Fatalf("cast tracks = %d", len(tracks))
	}
	b, err := json.Marshal(tracks[0])
	if err != nil {
		t.Fatal(err)
	}
	// The field-name set must equal the probe's proven LOAD track shape.
	want := map[string]interface{}{
		"trackId":          float64(1),
		"type":             "TEXT",
		"trackContentId":   "http://192.168.1.41:5557/sess/subtitles?identifier=s1",
		"trackContentType": "text/vtt",
		"subtype":          "subtitles",
		"name":             "",
		"language":         "en",
	}
	var got map[string]interface{}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("cast track JSON keys = %v, want exactly %v", keysOf(got), keysOf(want))
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("cast track JSON %s = %v, want %v (doc %s)", k, got[k], v, b)
		}
	}
}

func keysOf(m map[string]interface{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
