package session

// cast_controls_test.go covers the receiver control helpers added for the
// aspect-ratio/zoom, next-episode and toast features: the pure mappings that
// decide what goes on the wire.

import (
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
)

// TestVideoScaleFor pins the aspect-ratio / zoom preset → (scaleX, scaleY)
// mapping. "normal" must be exactly (1,1) so reapplyVideoScale treats it as a
// no-op; unknown presets fall back to normal rather than sending garbage.
func TestVideoScaleFor(t *testing.T) {
	cases := []struct {
		mode string
		x, y float64
	}{
		{"normal", 1, 1},
		{"", 1, 1},
		{"fit", 1, 1},
		{"bogus", 1, 1},
		{"zoom", 1.18, 1.18},
		{"stretch", 1.33, 1.0},
	}
	for _, c := range cases {
		if x, y := videoScaleFor(c.mode); x != c.x || y != c.y {
			t.Errorf("videoScaleFor(%q) = (%v,%v), want (%v,%v)", c.mode, x, y, c.x, c.y)
		}
	}
}

// TestParseEpisodeNumbers: a library episode field becomes the receiver's
// episodes array; blank or unparseable yields nil so the on-TV prompt shows
// only the season line.
func TestParseEpisodeNumbers(t *testing.T) {
	cases := []struct {
		in   string
		want []int
	}{
		{"5", []int{5}},
		{"05", []int{5}},
		{" 12 ", []int{12}},
		{"", nil},
		{"abc", nil},
		{"0", nil},
		{"-3", nil},
	}
	for _, c := range cases {
		got := parseEpisodeNumbers(c.in)
		if len(got) != len(c.want) || (len(got) == 1 && got[0] != c.want[0]) {
			t.Errorf("parseEpisodeNumbers(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// TestSubtitleToastLabel: the on-TV subtitle toast prefers the track
// description, then its language, then a generic "On"; a nil track is "On".
func TestSubtitleToastLabel(t *testing.T) {
	cases := []struct {
		name  string
		track *subtitles.Track
		want  string
	}{
		{"nil", nil, "On"},
		{"description", &subtitles.Track{Description: "English (SDH)", Language: "en"}, "English (SDH)"},
		{"language-only", &subtitles.Track{Language: "fr"}, "fr"},
		{"empty", &subtitles.Track{}, "On"},
	}
	for _, c := range cases {
		if got := subtitleToastLabel(c.track); got != c.want {
			t.Errorf("%s: subtitleToastLabel = %q, want %q", c.name, got, c.want)
		}
	}
}
