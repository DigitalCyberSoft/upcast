// The playback view (.playback-view): the indigo header with the media
// title/subtitle and time, and the dark footer with the seeker, transport
// buttons, CC toggle and volume.

package main

import (
	"image"
	"strings"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget/material"
)

func (a *App) playbackView(gtx layout.Context) layout.Dimensions {
	// Leave room on the right for the playlist panel so the card doesn't sit
	// under it.
	if a.playlistVisible() {
		gtx.Constraints.Max.X -= gtx.Dp(390)
		if gtx.Constraints.Max.X < gtx.Dp(400) {
			gtx.Constraints.Max.X = gtx.Dp(400)
		}
	}
	width := gtx.Dp(unit.Dp(980))
	if w := gtx.Constraints.Max.X * 8 / 10; w < width {
		width = w
	}
	height := gtx.Dp(unit.Dp(400))

	return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
		// Constrain the centered content to the playback card size.
		gtx.Constraints = layout.Exact(image.Pt(width, height))
		return layout.Stack{}.Layout(gtx,
			layout.Expanded(func(gtx layout.Context) layout.Dimensions {
				fill(gtx.Ops, pal.accent, image.Rect(0, 0, width, gtx.Dp(150)))
				fill(gtx.Ops, pal.bg, image.Rect(0, gtx.Dp(150), width, height))
				return layout.Dimensions{Size: gtx.Constraints.Max}
			}),
			layout.Stacked(func(gtx layout.Context) layout.Dimensions {
				gtx.Constraints = layout.Exact(image.Pt(width, height))
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					// Header flexes to fill the space above the footer, so the
					// footer sits at the bottom of the card (Rigid footer is
					// measured first, header takes the remainder).
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return a.playbackHeader(gtx, width)
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return a.playbackFooter(gtx, width)
					}),
				)
			}),
			// The quality-dropdown floats above the footer when open.
			layout.Stacked(func(gtx layout.Context) layout.Dimensions {
				return a.qualityDropdown(gtx, width, height)
			}),
		)
	})
}

// qualityDropdown draws the 120px column of quality presets, anchored just
// above the footer transport row on the right (the .quality-dropdown). The
// rows are the SERVER's qualityPresets list — only presets that fit the loaded
// media — so a bogus "1080p" can never be offered (the preset table tops out
// at 720p).
func (a *App) qualityDropdown(gtx layout.Context, width, height int) layout.Dimensions {
	if !a.qualityOpen {
		return layout.Dimensions{}
	}
	dw := gtx.Dp(120)
	ih := gtx.Dp(30)
	n := len(a.qualityList)
	if n == 0 || len(a.qualBtns) != n {
		return layout.Dimensions{} // no media loaded → nothing to pick
	}
	dh := ih * n
	x := width - gtx.Dp(210)
	y := height - gtx.Dp(46) - dh
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	defer op.Offset(image.Pt(x, y)).Push(gtx.Ops).Pop()
	gtx.Constraints = layout.Exact(image.Pt(dw, dh))
	fill(gtx.Ops, pal.track, image.Rect(-1, -1, dw+1, dh+1)) // 1px frame/shadow
	children := make([]layout.FlexChild, n)
	for i := range a.qualityList {
		i := i
		children[i] = layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return material.Clickable(gtx, &a.qualBtns[i], func(gtx layout.Context) layout.Dimensions {
				bg := pal.bg
				if a.quality == i {
					bg = pal.accent
				} else if a.qualBtns[i].Hovered() {
					bg = pal.accentHi
				}
				fill(gtx.Ops, bg, image.Rect(0, 0, dw, ih))
				gtx.Constraints = layout.Exact(image.Pt(dw, ih))
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Medium, 11, pal.textInverse, strings.ToUpper(a.qualityList[i].ID))
				})
			})
		})
	}
	layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	return layout.Dimensions{Size: image.Pt(dw, dh)}
}

// playbackHeader: title h1 + subtitle h2 right-aligned, time row below.
func (a *App) playbackHeader(gtx layout.Context, width int) layout.Dimensions {
	title := a.curTitle
	if title == "" {
		title = "Now playing"
	}
	return layout.Flex{Axis: layout.Vertical, Alignment: layout.End}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.End}.Layout(gtx,
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return a.th.lato(gtx, font.Light, 38, pal.textInverse, truncate(title, 46))
				}),
				layout.Rigid(layout.Spacer{Width: 14}.Layout),
			)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if a.curSub == "" {
				return layout.Dimensions{}
			}
			return a.th.lato(gtx, font.Normal, 24, pal.textInverse, a.curSub)
		}),
		// "Playing on <device-name>".
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if a.connected == "" {
				return layout.Dimensions{}
			}
			return layout.Inset{Top: 2, Right: 14}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return a.th.lato(gtx, font.Light, 15, alpha(pal.textInverse, 220), "Playing on "+a.connected)
			})
		}),
		// Static "Play next" affordance when a next episode exists but the
		// countdown is not running (cancelled, or autoplay off) — contract §4.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			ne := a.st.NextEpisode
			if ne == nil || a.st.NextEpisodeIn > 0 || a.dialog == dialogNext {
				return layout.Dimensions{}
			}
			return layout.Inset{Top: 6, Right: 14}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return material.Clickable(gtx, &a.playNextChip, func(gtx layout.Context) layout.Dimensions {
					lbl := "Play next: " + truncate(ne.Title, 28)
					return layout.Stack{}.Layout(gtx,
						layout.Expanded(func(gtx layout.Context) layout.Dimensions {
							bg := alpha(black(), 90)
							if a.playNextChip.Hovered() {
								bg = alpha(black(), 140)
							}
							fill(gtx.Ops, bg, image.Rect(0, 0, gtx.Constraints.Min.X, gtx.Constraints.Min.Y))
							return layout.Dimensions{Size: gtx.Constraints.Min}
						}),
						layout.Stacked(func(gtx layout.Context) layout.Dimensions {
							return layout.Inset{Top: 5, Bottom: 5, Left: 10, Right: 10}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return a.th.icon(gtx, "skip_next", 18, pal.textInverse)
									}),
									layout.Rigid(layout.Spacer{Width: 6}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return a.th.roboto(gtx, font.Medium, 13, pal.textInverse, lbl)
									}),
								)
							})
						}),
					)
				})
			})
		}),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return layout.Dimensions{Size: gtx.Constraints.Max}
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
				layout.Rigid(layout.Spacer{Width: 14}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Light, 15, pal.textInverse, fmtTime(a.curTime)+" / "+fmtTime(a.curDur))
				}),
				layout.Rigid(layout.Spacer{Width: 14}.Layout),
			)
		}),
	)
}

// playbackFooter: the scrub seeker stacked above the transport row.
func (a *App) playbackFooter(gtx layout.Context, width int) layout.Dimensions {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			// Seeker drag → seek on release.
			return a.seek.layout(gtx, posFrac(a.curTime, a.curDur), 10)
		}),
		layout.Rigid(layout.Spacer{Height: 8}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.transportRow(gtx, width)
		}),
		layout.Rigid(layout.Spacer{Height: 10}.Layout),
	)
}

// transportRow: left cluster (stop, prev, −30, play/pause, +30, next), then the
// right cluster (stretch, quality, CC, language, volume).
func (a *App) transportRow(gtx layout.Context, width int) layout.Dimensions {
	a.playBtn.name = "play_arrow"
	if a.st.IsPlaying {
		a.playBtn.name = "pause"
	}
	// ±30 skip buttons are dimmed until the receiver reports an actual media
	// position (no media → /seek fails immediately).
	// The plan's proposed `st.HasMedia` does not exist on the desktop Status;
	// "no position ever reported" is the equivalent no-media signal.
	skipColor := pal.textInverse
	if a.curDur == 0 && a.curTime == 0 {
		skipColor = alpha(pal.textInverse, 40)
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(layout.Spacer{Width: 10}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.iconBtn(gtx, &a.stopBtn, 22, pal.textInverse, alpha(pal.textInverse, 40))
		}),
		layout.Rigid(layout.Spacer{Width: 6}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.iconBtn(gtx, &a.prevBtn, 22, pal.textInverse, alpha(pal.textInverse, 40))
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.iconBtn(gtx, &a.back30Btn, 22, skipColor, alpha(pal.textInverse, 40))
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.iconBtn(gtx, &a.playBtn, 40, pal.textInverse, alpha(pal.textInverse, 40))
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.iconBtn(gtx, &a.fwd30Btn, 22, skipColor, alpha(pal.textInverse, 40))
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.iconBtn(gtx, &a.nextBtn, 22, pal.textInverse, alpha(pal.textInverse, 40))
		}),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return layout.Dimensions{Size: gtx.Constraints.Max}
		}),
		// Stretch-to-fullscreen (UI-local toggle — no server endpoint).
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			c := alpha(pal.textInverse, 150)
			if a.stretched {
				c = pal.textInverse
			}
			return a.th.iconBtn(gtx, &a.stretchBtn, 22, c, alpha(pal.textInverse, 40))
		}),
		layout.Rigid(layout.Spacer{Width: 6}.Layout),
		layout.Rigid(a.qualityChip),
		layout.Rigid(layout.Spacer{Width: 6}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			ccColor := alpha(pal.textInverse, 150)
			if a.subsOn {
				ccColor = pal.info
			}
			return a.th.iconBtn(gtx, &a.ccBtn, 22, ccColor, alpha(pal.textInverse, 40))
		}),
		// Language button (the .language-button) → audio/subtitle picker.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.iconBtn(gtx, &a.langBtn, 22, alpha(pal.textInverse, 150), alpha(pal.textInverse, 40))
		}),
		layout.Rigid(layout.Spacer{Width: 6}.Layout),
		// Volume: icon + mini seeker (the .volume-seeker-wrapper, 120px).
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			iconName := "volume_up"
			if a.curVol <= 0 {
				iconName = "volume_off"
			} else if a.curVol < 0.5 {
				iconName = "volume_down"
			}
			return a.th.icon(gtx, iconName, 22, alpha(pal.textInverse, 200))
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
				layout.Rigid(layout.Spacer{Width: 10}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					gtx.Constraints.Max.X = gtx.Dp(120)
					a.vol.layout(gtx, a.curVol, 10)
					return layout.Dimensions{Size: image.Pt(gtx.Dp(120), gtx.Dp(10))}
				}),
				layout.Rigid(layout.Spacer{Width: 14}.Layout),
			)
		}),
	)
}

// qualityChip is the footer quality-wrapper button (the .quality-button): a
// bordered chip showing the applied preset; clicking toggles the dropdown.
// The label is the server's applied identifier ("" → Original).
func (a *App) qualityChip(gtx layout.Context) layout.Dimensions {
	label := "Original"
	if a.quality >= 0 && a.quality < len(a.qualityList) {
		label = strings.ToUpper(a.qualityList[a.quality].ID)
	}
	return material.Clickable(gtx, &a.qualityBtn, func(gtx layout.Context) layout.Dimensions {
		w, h := gtx.Dp(74), gtx.Dp(24)
		col := alpha(pal.textInverse, 170)
		if a.qualityBtn.Hovered() || a.qualityOpen {
			col = pal.textInverse
		}
		fill(gtx.Ops, col, image.Rect(0, 0, w, h)) // 1px border
		fill(gtx.Ops, pal.bg, image.Rect(1, 1, w-1, h-1))
		gtx.Constraints = layout.Exact(image.Pt(w, h))
		return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Medium, 10, col, label)
		})
	})
}

// --- widget wiring (drained each frame after the views layout) -----------------

func (a *App) drainTransport(gtx layout.Context) {
	if a.playBtn.click.Clicked(gtx) {
		a.togglePlay()
	}
	if a.stopBtn.click.Clicked(gtx) {
		a.stopCast()
	}
	if a.ccBtn.click.Clicked(gtx) {
		a.toggleCC()
	}
	// prev has no server "previous episode" endpoint — restart the current
	// item (a sensible fallback).
	if a.prevBtn.click.Clicked(gtx) {
		a.seekClamp(0)
	}
	if a.back30Btn.click.Clicked(gtx) {
		a.seekClamp(a.seekBase() - 30)
	}
	if a.fwd30Btn.click.Clicked(gtx) {
		a.seekClamp(a.seekBase() + 30)
	}
	if a.nextBtn.click.Clicked(gtx) {
		a.playNextEpisode() // GET /play-next (server-driven)
	}
	if a.stretchBtn.click.Clicked(gtx) {
		a.stretched = !a.stretched // UI-local; no server stretch endpoint
	}
	if a.langBtn.click.Clicked(gtx) {
		a.openLanguageDialog()
	}
	if a.playNextChip.Clicked(gtx) {
		a.playNextEpisode()
	}
	if a.qualityBtn.Clicked(gtx) {
		a.qualityOpen = !a.qualityOpen
	}
	for i := range a.qualBtns {
		if a.qualBtns[i].Clicked(gtx) {
			a.qualityOpen = false
			if i != a.quality {
				a.selectQuality(i)
			}
		}
	}
}

// selectQuality applies the quality preset at row i: re-load the CURRENT media
// at the CURRENT position with the chosen identifier. The server's loader
// soft-reloads in place (pause + reload — no full unload) and restarts the
// transcode, so the delivered stream actually changes; /status quality flips
// when the load lands and the picker follows.
func (a *App) selectQuality(i int) {
	if i < 0 || i >= len(a.qualityList) {
		return
	}
	id := a.qualityList[i].ID
	a.quality = i
	path := a.curPath // status.mediaId — the authoritative current path
	if path == "" {
		return
	}
	pos := a.curTime
	if a.curDur > 0 && pos > a.curDur {
		pos = a.curDur // clamp to duration before the reload
	}
	a.loading = "Switching to " + strings.ToUpper(id) + "…"
	go func() { _ = a.cli.LoadMedia(path, pos, id) }()
}

// seekBase is the position relative skips (the ±30 buttons) compute from:
// the last issued seek target while one is still in flight — two quick +30
// taps then land at +60, not both at +30 — falling back to the polled
// position once /status has caught up (applyStatus clears pendingSeek).
func (a *App) seekBase() float64 {
	if a.pendingSeekSet {
		return a.pendingSeek
	}
	return a.curTime
}

// seekClamp seeks to t, clamped to [0, duration].
func (a *App) seekClamp(t float64) {
	if t < 0 {
		t = 0
	}
	if a.curDur > 0 && t > a.curDur {
		t = a.curDur
	}
	a.seekTo(t)
}

func posFrac(t, d float64) float64 {
	if d <= 0 {
		return 0
	}
	f := t / d
	if f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

func fmtTime(s float64) string {
	if s < 0 {
		s = 0
	}
	m := int(s) / 60
	sec := int(s) % 60
	return itoa(m) + ":" + pad2(sec)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func pad2(n int) string {
	if n < 10 {
		return "0" + itoa(n)
	}
	return itoa(n)
}

func truncate(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n])) + "…"
}
