package localhls

import "testing"

func TestAudioStreamIn(t *testing.T) {
	is := func(lang string) func(string) bool { return func(l string) bool { return l == lang } }
	p := &Plan{AudioStream: 1, Audios: []AudioTrack{
		{Stream: 1, Language: "ita"},
		{Stream: 2, Language: "eng", Title: "Director's Commentary"},
		{Stream: 3, Language: "eng", Title: "English 5.1"},
		{Stream: 4, Language: "fre", Title: "Audio Description"},
	}}
	for _, c := range []struct {
		name string
		is   func(string) bool
		want int
	}{
		{"past the commentary", is("eng"), 3},
		{"only a description", is("fre"), 4},
		{"none in it", is("jpn"), 1},
		{"no preference", nil, 1},
	} {
		if got := p.AudioStreamIn(c.is); got != c.want {
			t.Errorf("%s: stream %d, want %d", c.name, got, c.want)
		}
	}
}
