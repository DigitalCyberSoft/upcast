package subtitles

import (
	"encoding/json"
	"testing"
)

// TestFontScaleTable pins every size → fontScale mapping (the legacy
// preview table public/css/index.css .size-example-*).
func TestFontScaleTable(t *testing.T) {
	want := map[string]float64{
		"tiny":        0.8,
		"small":       1.0,
		"medium":      1.2,
		"large":       1.4,
		"extra-large": 1.6,
		"humongous":   1.8,
	}
	for _, size := range SubtitleSizes {
		if scale, ok := subtitleFontScale[size]; !ok || scale != want[size] {
			t.Errorf("subtitleFontScale[%q] = %v, %v (want %v)", size, scale, ok, want[size])
		}
	}
}

// TestColorTable pins every color id → (foreground, edge) pair (the legacy
// preview table .color-example-*).
func TestColorTable(t *testing.T) {
	want := map[string][2]string{
		"1": {"#fefefe", "#111111"},
		"2": {"#000000", "gainsboro"},
		"3": {"#ffffff", "#0b346e"},
		"4": {"#ffffff", "#d0104c"},
		"5": {"#ffff00", "#111111"},
	}
	for _, c := range SubtitleColors {
		got, ok := subtitleColors[c]
		if !ok {
			t.Errorf("subtitleColors[%q] missing", c)
			continue
		}
		w := want[c]
		if got.fg != w[0] || got.edge != w[1] {
			t.Errorf("subtitleColors[%q] = (%s, %s) (want (%s, %s))", c, got.fg, got.edge, w[0], w[1])
		}
	}
}

// TestTextTrackStyle pins the cast payload for representative styles: the
// default, humongous+yellow (the live-TV2 check), and a top position.
func TestTextTrackStyle(t *testing.T) {
	tests := []struct {
		name  string
		style *Style
		want  *castTextTrackStyle
	}{
		{
			name:  "default small bottom 1",
			style: DefaultStyle(),
			want: &castTextTrackStyle{
				FontScale: 1.0, ForegroundColor: "#fefefeFF", EdgeColor: "#111111FF",
				EdgeType: "OUTLINE", WindowType: "NONE",
			},
		},
		{
			name:  "humongous yellow",
			style: &Style{Size: "humongous", Position: "bottom", Color: "5"},
			want: &castTextTrackStyle{
				FontScale: 1.8, ForegroundColor: "#ffff00FF", EdgeColor: "#111111FF",
				EdgeType: "OUTLINE", WindowType: "NONE",
			},
		},
		{
			name:  "large white-on-blue-outline top",
			style: &Style{Size: "large", Position: "top", Color: "3"},
			want: &castTextTrackStyle{
				FontScale: 1.4, ForegroundColor: "#ffffffFF", EdgeColor: "#0b346eFF",
				EdgeType: "OUTLINE", WindowType: "NORMAL", WindowRelativeOffset: 0.9,
			},
		},
		{
			name:  "medium black-on-gainsboro bottom-overscan",
			style: &Style{Size: "medium", Position: "bottom-overscan", Color: "2"},
			want: &castTextTrackStyle{
				FontScale: 1.2, ForegroundColor: "#000000FF", EdgeColor: "gainsboro",
				EdgeType: "OUTLINE", WindowType: "NORMAL", WindowRelativeOffset: 0.05,
			},
		},
		{
			name:  "unknown size keeps zero fontScale",
			style: &Style{Size: "bogus", Position: "bottom", Color: "1"},
			want: &castTextTrackStyle{
				ForegroundColor: "#fefefeFF", EdgeColor: "#111111FF",
				EdgeType: "OUTLINE", WindowType: "NONE",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.style.TextTrackStyle()
			if got == nil {
				t.Fatal("TextTrackStyle() = nil")
			}
			// Compare through JSON so the wire shape (json tags) is pinned
			// at the same time.
			gb, _ := json.Marshal(got)
			wb, _ := json.Marshal(tt.want)
			if string(gb) != string(wb) {
				t.Fatalf("TextTrackStyle()\n got: %s\nwant: %s", gb, wb)
			}
		})
	}
}

// castTextTrackStyle mirrors cast.TextTrackStyle fields with json tags so
// the expected values can be compared over JSON (keeps the cast import out
// of the wire-shape assertion).
type castTextTrackStyle struct {
	FontScale            float64 `json:"fontScale,omitempty"`
	ForegroundColor      string  `json:"foregroundColor,omitempty"`
	BackgroundColor      string  `json:"backgroundColor,omitempty"`
	EdgeType             string  `json:"edgeType,omitempty"`
	EdgeColor            string  `json:"edgeColor,omitempty"`
	WindowType           string  `json:"windowType,omitempty"`
	WindowRelativeOffset float64 `json:"windowRelativeOffset,omitempty"`
}

// TestCueCSS pins the ::cue output for the style endpoint.
func TestCueCSS(t *testing.T) {
	got := DefaultStyle().CueCSS()
	want := "::cue { color: #fefefe; text-shadow: 1px 1px 0px #111111, 1px -1px 0px #111111, -1px 1px 0px #111111, -1px -1px 0px #111111; font-size: 1.0em; }\n"
	if got != want {
		t.Fatalf("CueCSS()\n got: %q\nwant: %q", got, want)
	}
	got = (&Style{Size: "humongous", Position: "top", Color: "5"}).CueCSS()
	want = "::cue { color: #ffff00; text-shadow: 1px 1px 0px #111111, 1px -1px 0px #111111, -1px 1px 0px #111111, -1px -1px 0px #111111; font-size: 1.8em; }\n"
	if got != want {
		t.Fatalf("CueCSS(humongous/yellow)\n got: %q\nwant: %q", got, want)
	}
}

// TestParseStyle covers the raw-value shapes the setting can arrive as:
// nil (default), the map (settings-sync), and a JSON string (keystone).
func TestParseStyle(t *testing.T) {
	if got := ParseStyle(nil); got.Size != "small" || got.Position != "bottom" || got.Color != "1" {
		t.Fatalf("ParseStyle(nil) = %+v", got)
	}
	got := ParseStyle(map[string]interface{}{"size": "large", "position": "top", "color": "5"})
	if got.Size != "large" || got.Position != "top" || got.Color != "5" {
		t.Fatalf("ParseStyle(map) = %+v", got)
	}
	got = ParseStyle(`{"size":"tiny","position":"top-overscan","color":"3"}`)
	if got.Size != "tiny" || got.Position != "top-overscan" || got.Color != "3" {
		t.Fatalf("ParseStyle(json) = %+v", got)
	}
	// Partial maps keep the defaults for the missing axes.
	got = ParseStyle(map[string]interface{}{"color": "2"})
	if got.Size != "small" || got.Position != "bottom" || got.Color != "2" {
		t.Fatalf("ParseStyle(partial) = %+v", got)
	}
}

// TestStyleUpdate checks the merge semantics of Update (empty = unchanged)
// and the changed flag.
func TestStyleUpdate(t *testing.T) {
	s := DefaultStyle()
	if s.Update("", "", "") {
		t.Fatal("Update with no fields changed the style")
	}
	if !s.Update("large", "top", "5") {
		t.Fatal("Update with fields did not report a change")
	}
	if s.Size != "large" || s.Position != "top" || s.Color != "5" {
		t.Fatalf("Update result = %+v", s)
	}
	if !s.Valid() {
		t.Fatal("updated style should be valid")
	}
	s.Size = "bogus"
	if s.Valid() {
		t.Fatal("style with unknown size should be invalid")
	}
}
