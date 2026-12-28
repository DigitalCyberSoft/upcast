package session

import (
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
)

// TestSubtitlesTurnedOff: once the viewer has turned the subtitles off, no track counts as chosen, not
// for the clients and not when the film is loaded again; and the one they had can be chosen again.
func TestSubtitlesTurnedOff(t *testing.T) {
	cs := newCastSessionForTracks(t)
	ds := cs.ds
	ds.cast = cs
	for _, id := range []string{"a", "b"} {
		ds.tracks.AddTrack(id, &subtitles.Track{Type: subtitles.TrackTypeExternal, Format: "srt", Supported: true})
	}
	ds.tracks.SelectTrack("b")
	chosen := func() string {
		t.Helper()
		subs, _, err := ds.TrackList()
		if err != nil {
			t.Fatal(err)
		}
		_, active, _ := cs.buildTracks()
		for _, s := range subs {
			if s.Selected {
				if active != cs.castTrackIDs()[s.Identifier] {
					t.Errorf("%s is chosen, but the receiver would show %d", s.Identifier, active)
				}
				return s.Identifier
			}
		}
		if active != 0 {
			t.Errorf("none is chosen, but the receiver would show %d", active)
		}
		return ""
	}
	if got := chosen(); got != "b" {
		t.Fatalf("at first: %q", got)
	}
	cs.subtitlesOff = true
	if got := chosen(); got != "" {
		t.Fatalf("turned off: %q", got)
	}
	if got := cs.selectedSubtitleIdentifier(); got != "b" {
		t.Fatalf("the toggle would turn on %q, not the one they had", got)
	}
	cs.forgetSubtitlesOff()
	if got := chosen(); got != "b" {
		t.Fatalf("turned on again: %q", got)
	}
}
