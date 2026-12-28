package subtitles

// style.go is the single mapping from the SUBTITLE_DEFAULT_STYLES setting
// ({size, position, color} - internal/store/settings.go) to the two things
// that consume it:
//
//   - a cast.TextTrackStyle for the native cast LOAD / EDIT_TRACKS_INFO
//     payload (the lever the stock default receiver CC1AD845 honours), and
//     - a `::cue` CSS block for the /<sess>/subtitle-styles endpoint (the
//     route a future custom receiver would fetch).
//
// The tables below are the legacy UI's own style previews
// (public/css/index.css .size-example-* / .color-example-*): sizes map to
// the font-size em values, colors map to the (fill, text-shadow outline)
// pairs. Position is expressed via the cast window placement fields - ::cue
// CSS has no placement property, so the CSS leg emits size/color only.

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/DigitalCyberSoft/upcast/internal/cast"
)

// Default subtitle style values (mirrors the settings-store default for
// KeySubtitleDefaultStyles).
const (
	DefaultSubtitleSize     = "small"
	DefaultSubtitlePosition = "bottom"
	DefaultSubtitleColor    = "1"
)

// Subtitle sizes in the order the UI presents them (tiny → humongous) and
// their cast fontScale (the receiver's default text size is 1.0). The
// scales reuse the legacy preview table (index.css size-example-*:
// font-size 0.8em…1.8em), so the "small" default renders at the receiver's
// default size.
var SubtitleSizes = []string{"tiny", "small", "medium", "large", "extra-large", "humongous"}

// subtitleFontScale maps each size to its cast fontScale.
var subtitleFontScale = map[string]float64{
	"tiny":        0.8,
	"small":       1.0,
	"medium":      1.2,
	"large":       1.4,
	"extra-large": 1.6,
	"humongous":   1.8,
}

// Subtitle colors in the order the UI presents them ("1"…"5"). The legacy
// swatches (index.css color-example-*) are (fill, outline) pairs; colors 3/4
// are white text with a colored outline, not colored text - the cast edge
// fields carry the outline, the CSS leg carries a text-shadow.
var SubtitleColors = []string{"1", "2", "3", "4", "5"}

// subtitleColors maps each color id to (foreground, edge) as #RRGGBB. The
// cast receiver wants #RRGGBBAA, so TextTrackStyle appends "FF" alpha.
var subtitleColors = map[string]struct{ fg, edge string }{
	"1": {"#fefefe", "#111111"}, // white on near-black outline (legacy default)
	"2": {"#000000", "gainsboro"},
	"3": {"#ffffff", "#0b346e"}, // white text, blue outline
	"4": {"#ffffff", "#d0104c"}, // white text, red outline
	"5": {"#ffff00", "#111111"}, // yellow on black outline
}

// Subtitle positions in the order the UI presents them. "overscan" variants
// push the caption to the very edge of the safe area (legacy semantics).
var SubtitlePositions = []string{"bottom", "bottom-overscan", "top-overscan", "top"}

// subtitlePositionWindow maps each position to the cast window placement:
// windowType NONE keeps the receiver's default bottom placement; the others
// use a NORMAL window pinned to the requested edge (windowRelativeOffset is
// 0 = bottom, 1 = top).
var subtitlePositionWindow = map[string]struct {
	windowType string
	offset     float64
}{
	"bottom":          {"NONE", 0},
	"bottom-overscan": {"NORMAL", 0.05},
	"top-overscan":    {"NORMAL", 0.95},
	"top":             {"NORMAL", 0.9},
}

// Style is the parsed SUBTITLE_DEFAULT_STYLES value.
type Style struct {
	Size     string `json:"size"`
	Position string `json:"position"`
	Color    string `json:"color"`
}

// DefaultStyle returns the default style (the settings-store default).
func DefaultStyle() *Style {
	return &Style{Size: DefaultSubtitleSize, Position: DefaultSubtitlePosition, Color: DefaultSubtitleColor}
}

// ParseStyle builds a Style from a raw settings value (map, JSON string or
// nil). Unknown size/color/position values fall back to the defaults; the
// fields keep the parsed keys otherwise, so the setting round-trips verbatim
// through the sync channel. Returns the default style for nil input.
func ParseStyle(v interface{}) *Style {
	m := map[string]interface{}{}
	switch t := v.(type) {
	case map[string]interface{}:
		m = t
	case string:
		// The value may arrive as a JSON object string (the keystone
		// Settings.Get string surface serializes maps to JSON).
		if err := json.Unmarshal([]byte(t), &m); err != nil {
			return DefaultStyle()
		}
	default:
		return DefaultStyle()
	}
	s := DefaultStyle()
	if str, ok := m["size"].(string); ok && str != "" {
		s.Size = str
	}
	if str, ok := m["position"].(string); ok && str != "" {
		s.Position = str
	}
	if str, ok := m["color"].(string); ok && str != "" {
		s.Color = str
	}
	return s
}

// Map returns the raw key/value map for settings persistence.
func (s *Style) Map() map[string]interface{} {
	return map[string]interface{}{"size": s.Size, "position": s.Position, "color": s.Color}
}

// Valid reports whether the style values are all known (size/color/position
// in the UI tables). A style with unknown values still renders with the
// receiver's default handling for the unknown axis.
func (s *Style) Valid() bool {
	_, okSize := subtitleFontScale[s.Size]
	if !okSize {
		return false
	}
	if _, okColor := subtitleColors[s.Color]; !okColor {
		return false
	}
	if _, okPos := subtitlePositionWindow[s.Position]; !okPos {
		return false
	}
	return true
}

// Update merges non-empty fields onto the style and reports whether it
// changed. Empty means "leave unchanged" - the keystone /subtitle-style
// endpoint accepts any subset of the three axes.
func (s *Style) Update(size, position, color string) bool {
	changed := false
	if size != "" && size != s.Size {
		s.Size = size
		changed = true
	}
	if position != "" && position != s.Position {
		s.Position = position
		changed = true
	}
	if color != "" && color != s.Color {
		s.Color = color
		changed = true
	}
	return changed
}

// TextTrackStyle converts the style to the cast receiver's textTrackStyle
// payload (media.textTrackStyle in LOAD / EDIT_TRACKS_INFO). Colors become
// #RRGGBBAA (the receiver wants alpha); position becomes the window
// placement; unknown axes are left at their zero value so the receiver keeps
// its own default for them.
func (s *Style) TextTrackStyle() *cast.TextTrackStyle {
	ts := &cast.TextTrackStyle{}
	if scale, ok := subtitleFontScale[s.Size]; ok {
		ts.FontScale = scale
	}
	if c, ok := subtitleColors[s.Color]; ok {
		ts.ForegroundColor = rgba(c.fg)
		ts.EdgeColor = rgba(c.edge)
		ts.EdgeType = "OUTLINE"
	}
	if w, ok := subtitlePositionWindow[s.Position]; ok {
		ts.WindowType = w.windowType
		ts.WindowRelativeOffset = w.offset
	}
	return ts
}

// CueCSS renders the style as a `::cue` rule (the /<sess>/subtitle-styles
// endpoint). ::cue has no placement property, so position is not
// expressible here - the cast window placement covers it on the receiver.
func (s *Style) CueCSS() string {
	var rules []string
	if c, ok := subtitleColors[s.Color]; ok {
		rules = append(rules, "color: "+c.fg+";")
		rules = append(rules, "text-shadow: 1px 1px 0px "+c.edge+", 1px -1px 0px "+c.edge+", -1px 1px 0px "+c.edge+", -1px -1px 0px "+c.edge+";")
	}
	if scale, ok := subtitleFontScale[s.Size]; ok {
		rules = append(rules, fmt.Sprintf("font-size: %.1fem;", scale))
	}
	return "::cue { " + strings.Join(rules, " ") + " }\n"
}

// rgba expands #RRGGBB to #RRGGBBAA (the cast receiver's color format). A
// named color (gainsboro) passes through.
func rgba(c string) string {
	if strings.HasPrefix(c, "#") && len(c) == 7 {
		return c + "FF"
	}
	return c
}
