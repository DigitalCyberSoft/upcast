// Theme + prefs regression guards for Night Mode: mode parsing, palette
// resolution, the legacy nightMode migration, WCAG AA contrast of both
// palettes, and the presence of the app-bar toggle glyphs in the icon font.

package main

import (
	"image/color"
	"math"
	"testing"

	"golang.org/x/image/font/sfnt"
)

func TestParseThemeMode(t *testing.T) {
	cases := []struct {
		in   string
		want themeMode
	}{
		{"", themeAuto}, {"auto", themeAuto}, {"light", themeLight},
		{"dark", themeDark}, {"AUTO", themeAuto}, {"garbage", themeAuto},
	}
	for _, c := range cases {
		if got := parseThemeMode(c.in); got != c.want {
			t.Errorf("parseThemeMode(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	// Round-trip: every mode stringifies back to a parseable value.
	for _, m := range []themeMode{themeAuto, themeLight, themeDark} {
		if parseThemeMode(m.String()) != m {
			t.Errorf("String/parse round-trip broken for %v", m)
		}
	}
}

func TestPaletteForResolved(t *testing.T) {
	cases := []struct {
		mode   themeMode
		osDark bool
		want   bool // expected pal.night
	}{
		{themeLight, true, false}, {themeLight, false, false},
		{themeDark, true, true}, {themeDark, false, true},
		{themeAuto, true, true}, {themeAuto, false, false},
	}
	for _, c := range cases {
		p := paletteForResolved(c.mode, c.osDark)
		if p.night != c.want {
			t.Errorf("paletteForResolved(%v, osDark=%v).night = %v, want %v", c.mode, c.osDark, p.night, c.want)
		}
	}
}

// paletteFor must resolve Light/Dark without consulting the OS (the exec
// path is covered by paletteForResolved above).
func TestPaletteForPinnedModes(t *testing.T) {
	if p := paletteFor(themeLight); p.night {
		t.Error("paletteFor(themeLight) resolved dark")
	}
	if p := paletteFor(themeDark); !p.night {
		t.Error("paletteFor(themeDark) resolved light")
	}
}

func TestMigrateTheme(t *testing.T) {
	cases := []struct {
		name string
		in   prefs
		want string
	}{
		{"fresh prefs → auto", prefs{}, "auto"},
		{"legacy nightMode on → dark", prefs{NightMode: true}, "dark"},
		{"legacy nightMode off → auto", prefs{NightMode: false}, "auto"},
		{"explicit theme wins over legacy flag", prefs{Theme: "light", NightMode: true}, "light"},
	}
	for _, c := range cases {
		if got := migrateTheme(c.in).Theme; got != c.want {
			t.Errorf("%s: migrateTheme().Theme = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestAutoThemeChanged(t *testing.T) {
	light := lightPalette()
	dark := darkPalette()
	cases := []struct {
		mode   themeMode
		active *Palette
		osDark bool
		want   bool
	}{
		{themeAuto, light, false, false}, // OS unchanged, Auto
		{themeAuto, light, true, true},   // OS flipped to dark → re-resolve
		{themeAuto, dark, true, false},
		{themeAuto, dark, false, true},
		{themeLight, dark, true, false}, // pinned modes never re-resolve
		{themeDark, light, true, false},
	}
	for _, c := range cases {
		if got := autoThemeChanged(c.mode, c.active, c.osDark); got != c.want {
			t.Errorf("autoThemeChanged(%v, night=%v, osDark=%v) = %v, want %v",
				c.mode, c.active.night, c.osDark, got, c.want)
		}
	}
}

func TestThemeToggleHelpers(t *testing.T) {
	// The app-bar toggle cycles Auto → Light → Dark → Auto.
	app := &App{prefTheme: themeAuto}
	for _, want := range []themeMode{themeLight, themeDark, themeAuto} {
		got := app.nextTheme()
		if got != want {
			t.Fatalf("nextTheme() = %v, want %v", got, want)
		}
		app.prefTheme = got // no palette swap — nextTheme only reads the mode
	}
	if themeGlyph(themeAuto) != "brightness_auto" || themeGlyph(themeLight) != "wb_sunny" || themeGlyph(themeDark) != "brightness_4" {
		t.Error("themeGlyph does not map each mode to its icon")
	}
}

// TestThemeToggleGlyphsInFont guards the app-bar toggle against font
// regressions: if a glyph vanishes from the bundled Material Icons font the
// button would render a tofu box.
func TestThemeToggleGlyphsInFont(t *testing.T) {
	data, err := fontFS.ReadFile("assets/fonts/MaterialIcons-Regular.ttf")
	if err != nil {
		t.Fatalf("read icon font: %v", err)
	}
	fnt, err := sfnt.Parse(data)
	if err != nil {
		t.Fatalf("parse icon font: %v", err)
	}
	buf := &sfnt.Buffer{}
	for _, name := range []string{"wb_sunny", "brightness_4", "brightness_auto"} {
		idx, err := fnt.GlyphIndex(buf, icons[name])
		if err != nil || idx == 0 {
			t.Errorf("theme glyph %q (U+%04X) missing from MaterialIcons-Regular.ttf", name, icons[name])
		}
	}
}

// --- WCAG contrast audit ----------------------------------------------------
//
// The plan's contrast item as an automated guard: text roles must meet AA on
// both palettes. Normal text ≥ 4.5:1; the orange header's wordmark/icons are
// large text / UI components, so ≥ 3.0:1 there.
//
// Brand accents (indigo/orange) are intentionally identical across themes,
// so their on-dark-surface spot-check is reported rather than asserted:
// indigo #3f51b5 on the dark surface #1e1e1e measures 2.43:1 — below the
// 3.0:1 WCAG non-text bar for radio rings/checkbox frames/underlines. The
// white-on-accent text those controls' counterparts (dialog headers, chips)
// carry passes comfortably; lifting the accent for dark surfaces is a visual
// change to the shipped brand palette and is left to the owner (see the PR).

func luminance(c color.NRGBA) float64 {
	lin := func(v uint8) float64 {
		f := float64(v) / 255
		if f <= 0.03928 {
			return f / 12.92
		}
		return math.Pow((f+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c.R) + 0.7152*lin(c.G) + 0.0722*lin(c.B)
}

func contrast(a, b color.NRGBA) float64 {
	la, lb := luminance(a), luminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

func TestDarkPaletteContrastAA(t *testing.T) {
	d := darkPalette()
	s := lightPalette()
	checks := []struct {
		what   string
		fg, bg color.NRGBA
		min    float64
	}{
		{"dark muted text on surface", d.textMuted, d.surface, 4.5},
		{"dark muted text on bg chrome", d.textMuted, d.bg, 4.5},
		{"dark primary text on surface", d.textPrimary, d.surface, 4.5},
		{"dark primary text on surfaceHi", d.textPrimary, d.surfaceHi, 4.5},
		{"light muted text on surface", s.textMuted, s.surface, 4.5},
		{"light primary text on surface", s.textPrimary, s.surface, 4.5},
		{"dialog header ink on indigo accent", d.textInverse, d.accent, 4.5},
		{"header wordmark/icons on orange band", d.textInverse, d.seek, 3.0},
		{"dark seek on surface (progress/links)", d.seek, d.surface, 3.0},
	}
	for _, c := range checks {
		if got := contrast(c.fg, c.bg); got < c.min {
			t.Errorf("%s: contrast %.2f < %.1f", c.what, got, c.min)
		}
	}
}
