// Theme: Roboto/Lato and Material Icons, with the colours of Google's Material
// palette (indigo and orange on grey).

package main

import (
	"embed"
	"image"
	"image/color"
	"os/exec"
	"runtime"
	"strings"

	"gioui.org/font"
	"gioui.org/font/opentype"
	"gioui.org/gesture"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
	"golang.org/x/image/draw"
)

// Palette holds every themeable colour by ROLE (not by literal), so a given
// call site keeps its meaning across light/dark. Brand
// accents (accent/seek/fire) are intentionally identical in both themes.
type Palette struct {
	night bool // dark theme active (drives the idle-couch dim)

	bg        color.NRGBA // dark app chrome: player footer, toast, dropdown, art placeholder
	surface   color.NRGBA // cards & dialog bodies
	surfaceHi color.NRGBA // hover / elevated fill on surfaces (rail, row hover, search box)

	border  color.NRGBA // hairline separators (#e0e0e0-class)
	control color.NRGBA // control outlines on surfaces (radio ring, checkbox/switch border, underline, swatch frame)
	track   color.NRGBA // muted track on dark chrome (seeker/volume track, quality frame, tile placeholder)

	textPrimary color.NRGBA // primary text on surfaces
	textMuted   color.NRGBA // secondary / muted text
	textInverse color.NRGBA // text/icons on accent or dark chrome — light in BOTH themes

	accent   color.NRGBA // indigo brand (headers, switches, selection)
	accentHi color.NRGBA // indigo hover
	seek     color.NRGBA // orange brand (header band, seeker/progress)
	seekHi   color.NRGBA // orange hover
	fire     color.NRGBA // tile progress bar

	thumbCore    color.NRGBA // seeker thumb light core — light in BOTH themes
	controlInner color.NRGBA // radio/checkbox inner fill

	success color.NRGBA // green (media / OK)
	errorC  color.NRGBA // red (error)
	info    color.NRGBA // blue (CC on / info)
}

// lightPalette is dark text on white, with dark bars above and below.
func lightPalette() *Palette {
	return &Palette{
		bg:           rgb(0x212121),
		surface:      rgb(0xfefefe),
		surfaceHi:    rgb(0xeeeeee),
		border:       rgb(0xe0e0e0),
		control:      rgb(0x424242),
		track:        rgb(0x424242),
		textPrimary:  rgb(0x212121),
		textMuted:    rgb(0x757575),
		textInverse:  rgb(0xfefefe),
		accent:       rgb(0x3f51b5),
		accentHi:     rgb(0x5c6bc0),
		seek:         rgb(0xef6c00),
		seekHi:       rgb(0xfb8c00),
		fire:         rgb(0xfa6e00),
		thumbCore:    rgb(0xfefefe),
		controlInner: rgb(0xf5f5f5),
		success:      rgb(0x4caf50),
		errorC:       rgb(0xd32f2f),
		info:         rgb(0x2196f3),
	}
}

// darkPalette keeps the brand accents but flips the neutrals to Material-dark
// values (bg #121212 / surface #1e1e1e / …). thumbCore/textInverse stay light.
func darkPalette() *Palette {
	p := lightPalette()
	p.night = true
	p.bg = rgb(0x121212)
	p.surface = rgb(0x1e1e1e)
	p.surfaceHi = rgb(0x2a2a2a)
	p.border = rgb(0x333333)
	p.control = rgb(0x5a5a5a) // outlines need lifting on a dark card
	p.track = rgb(0x3a3a3a)
	p.textPrimary = rgb(0xeceff1)
	p.textMuted = rgb(0x9e9e9e)
	p.controlInner = rgb(0x161616)
	return p
}

// pal is the ACTIVE palette. Free functions and *App methods both read it (a
// package var is simplest for a single-window app); setTheme swaps it.
var pal = lightPalette()

// themeMode is the user's Appearance choice (Settings › Video › Night mode).
type themeMode int

const (
	themeAuto themeMode = iota // follow the OS (Linux best-effort; else light)
	themeLight
	themeDark
)

func (m themeMode) String() string {
	switch m {
	case themeLight:
		return "light"
	case themeDark:
		return "dark"
	default:
		return "auto"
	}
}

func parseThemeMode(s string) themeMode {
	switch s {
	case "light":
		return themeLight
	case "dark":
		return themeDark
	default:
		return themeAuto
	}
}

// paletteFor resolves a mode to a palette. Auto follows the OS (GNOME
// gsettings on Linux, `defaults` on macOS, the registry on Windows) and
// falls back to light when detection is unavailable.
func paletteFor(m themeMode) *Palette {
	return paletteForResolved(m, osPrefersDark())
}

// paletteForResolved is paletteFor with the OS dark-preference injected —
// split out so tests can exercise every mode deterministically without
// shelling out.
func paletteForResolved(m themeMode, osDark bool) *Palette {
	switch m {
	case themeDark:
		return darkPalette()
	case themeLight:
		return lightPalette()
	}
	if osDark {
		return darkPalette()
	}
	return lightPalette()
}

// osPrefersDark best-effort reads the OS colour-scheme: GNOME gsettings on
// Linux, the AppleInterfaceStyle global default on macOS, and the
// AppsUseLightTheme registry value on Windows. Any failure (tool missing,
// non-GNOME desktop, private settings) reports false, so Auto renders light.
func osPrefersDark() bool {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("defaults", "read", "-g", "AppleInterfaceStyle").Output()
		if err != nil {
			return false
		}
		return strings.Contains(string(out), "Dark")
	case "windows":
		out, err := exec.Command("reg", "query", `HKCU\Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, "/v", "AppsUseLightTheme").Output()
		if err != nil {
			return false
		}
		// The DWORD is 0x0 when the user prefers dark, 0x1 for light.
		return !strings.Contains(string(out), "0x1")
	default:
		out, err := exec.Command("gsettings", "get", "org.gnome.desktop.interface", "color-scheme").Output()
		if err != nil {
			return false
		}
		return strings.Contains(string(out), "prefer-dark")
	}
}

// themeLabel is the human label for a mode (the toast after a toggle).
func themeLabel(m themeMode) string {
	switch m {
	case themeLight:
		return "Light"
	case themeDark:
		return "Dark"
	default:
		return "Auto (system)"
	}
}

func rgb(v uint32) color.NRGBA {
	return color.NRGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 0xff}
}

func alpha(c color.NRGBA, a uint8) color.NRGBA {
	c.A = a
	return c
}

// Icon glyphs (Material Icons PUA codepoints).
var icons = map[string]rune{
	"play_arrow":         '',
	"pause":              '',
	"stop":               '',
	"settings":           '',
	"help":               '',
	"bug_report":         '',
	"cast":               '',
	"cast_connected":     '',
	"closed_caption":     '',
	"volume_up":          '',
	"volume_down":        '',
	"volume_off":         '',
	"refresh":            '',
	"add":                '',
	"close":              '',
	"check":              '',
	"delete":             '',
	"folder":             '',
	"folder_open":        '',
	"search":             '',
	"arrow_back":         '',
	"movie":              '',
	"video_library":      '',
	"playlist_play":      '',
	"keyboard_down":      '',
	"keyboard_up":        '',
	"skip_next":          '',
	"skip_previous":      '',
	"replay":             '',
	"home":               '',
	"lock":               '',
	"notifications":      '',
	"info":               '',
	"error":              '',
	"check_circle":       '',
	"expand_more":        '',
	"subtitles":          '',
	"image":              '',
	"computer":           '',
	"playlist_add":       '',
	"keyboard_backspace": '',
	"arrow_forward":      '',
	"arrow_upward":       '',
	"warning":            '',
	"phone_iphone":       '', // QR pairing section (issue #50)
	"devices":            '', // paired-devices section (issue #50)
	"tv":                 '',
	"replay_30":          '', "forward_30": '', "fullscreen": '', "storage": '', "hd": '', "volume_mute": '', "chevron_left": '',
	"visibility_off": '',
	// Theme quick-toggle glyphs (parity with the PWA's app-bar theme button):
	// wb_sunny (light), brightness_4 (the crescent — dark), brightness_auto.
	"wb_sunny":        '',
	"brightness_4":    '',
	"brightness_auto": '',
}

//go:embed assets/fonts/*.ttf
var fontFS embed.FS

//go:embed assets/*.png
var assetFS embed.FS

type Theme struct {
	*material.Theme
}

func newTheme() *Theme {
	var faces []text.FontFace
	add := func(tf font.Typeface, style font.Style, weight font.Weight, name string) {
		b, err := fontFS.ReadFile("assets/fonts/" + name)
		if err != nil {
			panic(err)
		}
		face, err := opentype.Parse(b)
		if err != nil {
			panic(err)
		}
		faces = append(faces, text.FontFace{
			Font: font.Font{Typeface: tf, Style: style, Weight: weight},
			Face: face,
		})
	}
	add("Roboto", font.Regular, font.Medium, "Roboto-Regular.ttf")
	add("Roboto", font.Regular, font.Light, "Roboto-Light.ttf")
	add("Roboto", font.Regular, font.Thin, "Roboto-Thin.ttf")
	add("Roboto", font.Regular, font.Bold, "Roboto-Bold.ttf")
	add("Roboto", font.Italic, font.Normal, "Roboto-Italic.ttf")
	add("Lato", font.Regular, font.Light, "Lato-Light.ttf")
	add("Lato", font.Regular, font.Normal, "Lato-Regular.ttf")
	add("Lato", font.Regular, font.Bold, "Lato-Bold.ttf")
	add("MaterialIcons", font.Regular, font.Normal, "MaterialIcons-Regular.ttf")

	shaper := text.NewShaper(text.WithCollection(faces), text.NoSystemFonts())
	th := material.NewTheme()
	th.Shaper = shaper
	return &Theme{th}
}

// text lays out a label with an explicit face.
func (t *Theme) text(gtx layout.Context, tf font.Typeface, w font.Weight,
	size unit.Sp, c color.NRGBA, s string) layout.Dimensions {
	l := material.Label(t.Theme, size, s)
	l.Font.Typeface = tf
	l.Font.Weight = w
	l.Color = c
	return l.Layout(gtx)
}

func (t *Theme) roboto(gtx layout.Context, w font.Weight, size unit.Sp, c color.NRGBA, s string) layout.Dimensions {
	return t.text(gtx, "Roboto", w, size, c, s)
}

func (t *Theme) lato(gtx layout.Context, w font.Weight, size unit.Sp, c color.NRGBA, s string) layout.Dimensions {
	return t.text(gtx, "Lato", w, size, c, s)
}

// icon lays out a Material icon glyph.
func (t *Theme) icon(gtx layout.Context, name string, size unit.Dp, c color.NRGBA) layout.Dimensions {
	l := material.Label(t.Theme, unit.Sp(size*0.66), string(icons[name]))
	l.Font.Typeface = "MaterialIcons"
	l.Color = c
	return l.Layout(gtx)
}

// iconBtn is a flat icon button with a hover background (the header's
// transparent buttons). Detect clicks with b.click.Clicked(gtx) after layout.
type iconBtn struct {
	click widget.Clickable
	name  string
}

func (t *Theme) iconBtn(gtx layout.Context, b *iconBtn, size unit.Dp, c color.NRGBA, hover color.NRGBA) layout.Dimensions {
	hovered := b.click.Hovered()
	sz := gtx.Dp(size) + gtx.Dp(8)
	if hovered {
		fill(gtx.Ops, hover, image.Rect(0, 0, sz, sz))
	}
	return material.Clickable(gtx, &b.click, func(gtx layout.Context) layout.Dimensions {
		return t.icon(gtx, b.name, size, c)
	})
}

// seeker is a 2px track with an orange progress bar
// and a circular thumb. Drag to scrub; onChange fires on release.
type seeker struct {
	drag     gesture.Drag
	dragging bool
	frac     float64 // preview while dragging
	onChange func(frac float64)
	alt      bool // .seeker.alt-style: grey (#424242) progress+thumb (the volume slider)
}

func (s *seeker) layout(gtx layout.Context, frac float64, height unit.Dp) layout.Dimensions {
	width := gtx.Constraints.Max.X
	size := image.Pt(width, gtx.Dp(height))

	// Drag input.
	s.drag.Add(gtx.Ops)
	for {
		ev, ok := s.drag.Update(gtx.Metric, gtx.Source, gesture.Horizontal)
		if !ok {
			break
		}
		switch ev.Kind {
		case pointer.Press, pointer.Drag:
			if size.X > 0 {
				f := float64(ev.Position.X) / float64(size.X)
				if f < 0 {
					f = 0
				}
				if f > 1 {
					f = 1
				}
				s.frac = f
				s.dragging = true
			}
		case pointer.Release:
			if s.dragging && s.onChange != nil {
				s.onChange(s.frac)
			}
			s.dragging = false
		}
	}

	show := frac
	if s.dragging {
		show = s.frac
	}
	// .seeker.alt-style (the volume slider) paints progress + thumb with the
	// muted track colour; the default seeker paints them the brand seek colour.
	prog := pal.seek
	if s.alt {
		prog = pal.track
	}
	mid := size.Y / 2
	// Track.
	trackRect := image.Rect(0, mid-1, size.X, mid+1)
	fill(gtx.Ops, pal.track, trackRect)
	// Progress.
	w := int(float64(size.X) * show)
	if w > 0 {
		fill(gtx.Ops, prog, image.Rect(0, mid-1, w, mid+1))
	}
	// Thumb (16px circle with a white core — .seeker-thumb).
	th := 8
	tx := w - th
	if tx < 0 {
		tx = 0
	}
	if tx > size.X-th {
		tx = size.X - th
	}
	center := image.Pt(tx+th, mid)
	fill(gtx.Ops, prog, ellipse(center, th))
	fill(gtx.Ops, pal.thumbCore, ellipse(center, th-2))
	return layout.Dimensions{Size: size}
}

func ellipse(center image.Point, r int) image.Rectangle {
	return image.Rect(center.X-r, center.Y-r, center.X+r, center.Y+r)
}

// coverImage draws img scaled to fill dst, cropping to the image aspect
// (background-size: cover). The crop+scale happen in Go (x/image/draw) — a
// pre-scaled RGBA is painted; no affine transform touches the op stream (a
// leaked transform corrupts every subsequent widget).
func coverImage(ops *op.Ops, img paint.ImageOp, dst image.Rectangle, src image.Image) {
	scaled := scaleCover(src, dst)
	scaledOp := paint.NewImageOp(scaled)
	scaledOp.Add(ops)
	defer clip.Rect(dst).Push(ops).Pop()
	paint.PaintOp{}.Add(ops)
}

// coverCircle draws img cover-scaled and clipped to a circle inscribed in dst
// (dst.Min must be the origin, like coverImage) — the playlist row icons.
func coverCircle(ops *op.Ops, dst image.Rectangle, src image.Image) {
	scaled := scaleCover(src, dst)
	sop := paint.NewImageOp(scaled)
	sop.Add(ops)
	defer clip.Ellipse(dst).Push(ops).Pop()
	paint.PaintOp{}.Add(ops)
}

// scaleCover crops src to dst's aspect ratio and scales it into a new RGBA.
func scaleCover(src image.Image, dst image.Rectangle) *image.RGBA {
	out := image.NewRGBA(image.Rect(0, 0, dst.Dx(), dst.Dy()))
	if dst.Dx() <= 0 || dst.Dy() <= 0 {
		return out
	}
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	if sw <= 0 || sh <= 0 {
		return out
	}
	dw, dh := dst.Dx(), dst.Dy()
	// Crop the source to the dst aspect ratio.
	var sr image.Rectangle
	if float64(dw)/float64(dh) > float64(sw)/float64(sh) {
		// dst wider: crop vertically.
		ch := int(float64(sw) * float64(dh) / float64(dw))
		if ch > sh {
			ch = sh
		}
		cy := (sh - ch) / 2
		sr = image.Rect(0, cy, sw, cy+ch)
	} else {
		cw := int(float64(sh) * float64(dw) / float64(dh))
		if cw > sw {
			cw = sw
		}
		cx := (sw - cw) / 2
		sr = image.Rect(cx, 0, cx+cw, sh)
	}
	draw.BiLinear.Scale(out, out.Bounds(), src, sr, draw.Over, nil)
	return out
}

// centerIn centers a widget in the available space. layout.Center only
// centers when the constraints' Min is set to the full area — the Stack's
// Stacked children have Min=(0,0), so a bare Center.Layout would place the
// widget at the top-left.
func centerIn(gtx layout.Context, w layout.Widget) layout.Dimensions {
	gtx.Constraints.Min = gtx.Constraints.Max
	return layout.Center.Layout(gtx, w)
}

// fill is a solid-color rect helper.
func fill(ops *op.Ops, c color.NRGBA, r image.Rectangle) {
	paint.FillShape(ops, c, clip.Rect(r).Op())
}

// fillCircle is a solid-color disc helper (a real ellipse clip, unlike the
// square `ellipse`+`fill` used by the seeker thumb) — the radio dots and the
// playlist row icons need round shapes.
func fillCircle(ops *op.Ops, c color.NRGBA, center image.Point, r int) {
	rect := image.Rect(center.X-r, center.Y-r, center.X+r, center.Y+r)
	paint.FillShape(ops, c, clip.Ellipse(rect).Op(ops))
}
