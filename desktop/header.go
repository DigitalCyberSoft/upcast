// The orange header (.header-view): logo, wordmark, and the icon bar
// (cast / theme / settings / help / bug). Collapses to the translucent
// "small" state while media is loaded.

package main

import (
	"image"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
)

type headerState struct {
	cast, theme, settings, help, bug iconBtn
}

// themeGlyph returns the glyph that mirrors the current mode — the desktop
// counterpart of the PWA's three-state app-bar theme icon (auto diamond,
// sun for light, crescent for dark).
func themeGlyph(m themeMode) string {
	switch m {
	case themeLight:
		return "wb_sunny"
	case themeDark:
		return "brightness_4"
	default:
		return "brightness_auto"
	}
}

func (a *App) header(gtx layout.Context) layout.Dimensions {
	small := a.playing
	height := gtx.Dp(unit.Dp(96))
	bg := pal.seek // the brand orange header band
	if small {
		height = gtx.Dp(unit.Dp(60))
		bg = alpha(pal.seek, 0)
	}
	fill(gtx.Ops, bg, image.Rect(0, 0, gtx.Constraints.Max.X, height))
	// Shadow.
	shadow := image.Rect(0, height-3, gtx.Constraints.Max.X, height)
	fill(gtx.Ops, alpha(black(), 30), shadow)

	logoSize := gtx.Dp(unit.Dp(52))
	if small {
		logoSize = gtx.Dp(unit.Dp(36))
	}
	titleSize := unit.Sp(34)
	if small {
		titleSize = unit.Sp(24)
	}

	// Constrain the flex to the header band's height — otherwise the
	// Flexed spacer (the remaining width) reports the full window height
	// and the content centers mid-window instead of inside the band.
	gtx.Constraints = layout.Exact(image.Pt(gtx.Constraints.Max.X, height))
	dims := layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(layout.Spacer{Width: 18}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			defer clip.Rect(image.Rect(0, 0, logoSize, logoSize)).Push(gtx.Ops).Pop()
			a.logoOp.Add(gtx.Ops)
			paint.PaintOp{}.Add(gtx.Ops)
			return layout.Dimensions{Size: image.Pt(logoSize, logoSize)}
		}),
		layout.Rigid(layout.Spacer{Width: 14}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.lato(gtx, font.Light, titleSize, pal.textInverse, "Upcast")
		}),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return layout.Dimensions{Size: gtx.Constraints.Max}
		}),
		// Icon bar.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.connectedHeader(gtx)
		}),
		// Theme quick-toggle (parity with the PWA's app-bar #theme-btn):
		// the glyph mirrors the current mode and the click cycles it.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			a.head.theme.name = themeGlyph(a.prefTheme)
			return a.th.iconBtn(gtx, &a.head.theme, 26, pal.textInverse, alpha(pal.textInverse, 40))
		}),
		layout.Rigid(layout.Spacer{Width: 22}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.iconBtn(gtx, &a.head.settings, 26, pal.textInverse, alpha(pal.textInverse, 40))
		}),
		layout.Rigid(layout.Spacer{Width: 22}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.iconBtn(gtx, &a.head.help, 26, pal.textInverse, alpha(pal.textInverse, 40))
		}),
		layout.Rigid(layout.Spacer{Width: 22}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.iconBtn(gtx, &a.head.bug, 26, pal.textInverse, alpha(pal.textInverse, 40))
		}),
		layout.Rigid(layout.Spacer{Width: 16}.Layout),
	)
	return dims
}

// connectedHeader: the cast button + the connected device name.
func (a *App) connectedHeader(gtx layout.Context) layout.Dimensions {
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			// The cast glyph fills in when connected (cast_connected).
			a.head.cast.name = "cast"
			if a.connected != "" {
				a.head.cast.name = "cast_connected"
			}
			return a.th.iconBtn(gtx, &a.head.cast, 26, pal.textInverse, alpha(pal.textInverse, 40))
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if a.connected == "" {
				return layout.Dimensions{}
			}
			return a.th.roboto(gtx, font.Light, 13, pal.textInverse, a.connected)
		}),
		layout.Rigid(layout.Spacer{Width: 22}.Layout),
	)
}
