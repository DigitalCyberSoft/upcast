// Input primitives — radio buttons, checkboxes and text fields — the
// foundation controls the settings/file/language/playlist surfaces reuse.
// All follow the binSwitch pattern (dialogs.go): a persistent widget.Clickable
// (or widget.Editor) owned by the caller, mutated in place, checked with
// .Clicked(gtx) inside the method.

package main

import (
	"image"
	"image/color"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

// --- radio button ------------------------------------------------------------

// radioButton is one option of a radio group (the .radio-button): a round
// control-inner + label. The group is a shared *int selection; idx is this
// option's value. Selecting fires when the row is clicked.
func (a *App) radioButton(gtx layout.Context, label string, idx int, sel *int, c *widget.Clickable) layout.Dimensions {
	if c.Clicked(gtx) {
		*sel = idx
	}
	checked := *sel == idx
	return material.Clickable(gtx, c, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(layout.Spacer{Width: 6}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.radioDot(gtx, checked, c.Hovered())
			}),
			layout.Rigid(layout.Spacer{Width: 8}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.th.roboto(gtx, font.Normal, 14, pal.textPrimary, label)
			}),
			layout.Rigid(layout.Spacer{Width: 12}.Layout),
		)
	})
}

// radioDot draws the control-inner circle: a control-outline ring over the
// control-inner fill; when checked, an accent ring + a solid accent dot.
func (a *App) radioDot(gtx layout.Context, checked, hovered bool) layout.Dimensions {
	box := gtx.Dp(22)
	center := image.Pt(box/2, box/2)
	ring := pal.control
	if checked {
		ring = pal.accent
	}
	if hovered {
		halo := alpha(pal.control, 40)
		if checked {
			halo = alpha(pal.accent, 40)
		}
		fillCircle(gtx.Ops, halo, center, gtx.Dp(10))
	}
	fillCircle(gtx.Ops, ring, center, gtx.Dp(9))
	fillCircle(gtx.Ops, pal.controlInner, center, gtx.Dp(7))
	if checked {
		fillCircle(gtx.Ops, pal.accent, center, gtx.Dp(5))
	}
	return layout.Dimensions{Size: image.Pt(box, box)}
}

// radioGroup lays a titled column of radio options; sel is the shared
// selection and clicks are the persistent per-option clickables (len == len
// options). Options may carry a swatch (the subtitle-colour group) — swatch
// nil paints none.
func (a *App) radioGroup(gtx layout.Context, title string, options []string, swatches []color.NRGBA, sel *int, clicks []widget.Clickable) layout.Dimensions {
	n := len(options)
	if swatches != nil {
		n = len(swatches)
	}
	children := make([]layout.FlexChild, 0, n+1)
	if title != "" {
		children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Bottom: 4}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return a.th.roboto(gtx, font.Bold, 13, pal.textPrimary, title)
			})
		}))
	}
	for i := 0; i < n; i++ {
		i := i
		label := ""
		if i < len(options) {
			label = options[i]
		}
		children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if swatches == nil {
				return a.radioButton(gtx, label, i, sel, &clicks[i])
			}
			// Colour group: the option is a swatch chip after the dot.
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.radioButton(gtx, "", i, sel, &clicks[i])
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					sw := gtx.Dp(30)
					fill(gtx.Ops, pal.control, image.Rect(0, 0, sw+2, sw+2))
					fill(gtx.Ops, swatches[i], image.Rect(1, 1, sw+1, sw+1))
					return layout.Dimensions{Size: image.Pt(sw+2, sw+2)}
				}),
			)
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
}

// --- checkbox ----------------------------------------------------------------

// checkbox is a labelled boolean toggle (the .checkbox): a 16px box + label,
// the box filled indigo with a white check when on.
func (a *App) checkbox(gtx layout.Context, label string, on *bool, c *widget.Clickable) layout.Dimensions {
	if c.Clicked(gtx) {
		*on = !*on
	}
	return material.Clickable(gtx, c, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(layout.Spacer{Width: 6}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.checkBox(gtx, *on)
			}),
			layout.Rigid(layout.Spacer{Width: 8}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.th.roboto(gtx, font.Normal, 14, pal.textPrimary, label)
			}),
			layout.Rigid(layout.Spacer{Width: 10}.Layout),
		)
	})
}

// checkBox draws the 16px control-inner: a grey-bordered off-white box; when
// checked, an indigo box with a white check glyph.
func (a *App) checkBox(gtx layout.Context, on bool) layout.Dimensions {
	d := gtx.Dp(16)
	gtx.Constraints = layout.Exact(image.Pt(d, d))
	if on {
		fill(gtx.Ops, pal.accent, image.Rect(0, 0, d, d))
		return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
			return a.th.icon(gtx, "check", 15, pal.textInverse)
		})
	}
	fill(gtx.Ops, pal.control, image.Rect(0, 0, d, d))
	b := gtx.Dp(2)
	fill(gtx.Ops, pal.controlInner, image.Rect(b, b, d-b, d-b))
	return layout.Dimensions{Size: image.Pt(d, d)}
}

// --- text field --------------------------------------------------------------

// textInput wraps a widget.Editor with one-time single-line init (the caller
// owns the struct so the text and caret persist across frames).
type textInput struct {
	ed   widget.Editor
	init bool
}

// Text returns the current editor contents.
func (t *textInput) Text() string { return t.ed.Text() }

// SetText replaces the editor contents (only when it differs, so the caret is
// preserved while the user types).
func (t *textInput) SetText(s string) {
	if t.ed.Text() != s {
		t.ed.SetText(s)
	}
}

// field lays out a bare single-line editor (no underline) — used inside the
// search-wrapper chrome which draws its own frame.
func (a *App) field(gtx layout.Context, ti *textInput, hint string, size unit.Sp, c color.NRGBA) layout.Dimensions {
	if !ti.init {
		ti.ed.SingleLine = true
		ti.init = true
	}
	e := material.Editor(a.th.Theme, &ti.ed, hint)
	e.Font.Typeface = "Roboto"
	e.Font.Weight = font.Light
	e.TextSize = size
	e.Color = c
	e.HintColor = pal.textMuted
	e.SelectionColor = alpha(pal.accent, 80)
	return e.Layout(gtx)
}

// underlinedField lays out a single-line editor with the playlist-name /
// url-input underline: transparent by default, indigo when focused.
func (a *App) underlinedField(gtx layout.Context, ti *textInput, hint string, size unit.Sp, c color.NRGBA) layout.Dimensions {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Min.X = gtx.Constraints.Max.X
			return a.field(gtx, ti, hint, size, c)
		}),
		layout.Rigid(layout.Spacer{Height: 3}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			line := alpha(pal.control, 60)
			if gtx.Focused(&ti.ed) {
				line = pal.accent
			}
			w := gtx.Constraints.Max.X
			fill(gtx.Ops, line, image.Rect(0, 0, w, gtx.Dp(2)))
			return layout.Dimensions{Size: image.Pt(w, gtx.Dp(2))}
		}),
	)
}
