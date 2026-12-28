package subtitles

import (
	"fmt"
	"testing"
)

// TestTracksKeepTheirOrder: remotes choose a track by its place in the list.
func TestTracksKeepTheirOrder(t *testing.T) {
	m := NewTracksManager()
	for i := range 20 {
		m.AddTrack(fmt.Sprint(i), &Track{Type: TrackTypeExternal})
	}
	m.AddTrack("7", &Track{Type: TrackTypeExternal, Language: "en"}) // in place of the old one
	for i, tr := range m.Tracks() {
		if tr.Identifier != fmt.Sprint(i) {
			t.Fatalf("track %d is %s", i, tr.Identifier)
		}
	}
	if m.Tracks()[7].Language != "en" {
		t.Error("track 7 was not replaced")
	}
}

// TestSelectionOutlivesNoTrack: a title loaded again keeps the choice, the next one starts anew.
func TestSelectionOutlivesNoTrack(t *testing.T) {
	m := NewTracksManager()
	source := []InternalTrack{{Identifier: "a", Language: "eng", Supported: true}, {Identifier: "b", Language: "spa", Supported: true}}
	m.SetMediaSource(source)
	m.SelectTrack("b")
	m.SetMediaSource(source)
	m.SelectFirst("en")
	if got := m.SelectedTrack(); got == nil || got.Identifier != "b" {
		t.Fatalf("loaded again: %+v", got)
	}
	m.SetMediaSource([]InternalTrack{{Identifier: "c", Language: "eng", Supported: true}})
	if got := m.SelectedTrack(); got != nil {
		t.Fatalf("next title: %+v", got)
	}
	m.SelectFirst("en")
	if got := m.SelectedTrack(); got == nil || got.Identifier != "c" {
		t.Fatalf("next title, chosen: %+v", got)
	}
}

// TestListenersMayAsk: a listener can use the manager that calls it.
func TestListenersMayAsk(t *testing.T) {
	m := NewTracksManager()
	n := 0
	m.SetTrackListeners(func(*Track) { n = len(m.Tracks()) }, nil, func(*Track) { m.SelectedTrack() })
	m.AddTrack("a", &Track{Type: TrackTypeExternal, Supported: true})
	m.SelectTrack("a")
	if n != 1 {
		t.Errorf("the listener saw %d tracks", n)
	}
}
