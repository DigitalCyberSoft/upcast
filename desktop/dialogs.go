// The dialogs: device picker, settings (library/subtitles/video/account),
// the file browser (add-folder / play-file), resume-watching and the
// next-episode prompt: white, with an indigo header.

package main

import (
	"bytes"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

// --- devices -------------------------------------------------------------------

type dlgDevices struct {
	refreshed bool
}

func (a *App) dlgDevices(gtx layout.Context) layout.Dimensions {
	closeBtn := &iconBtn{name: "close"}
	return a.dialogFrame(gtx, "Choose a TV", 520, 420, closeBtn, func(gtx layout.Context) layout.Dimensions {
		if len(a.devices) == 0 {
			return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
				return a.th.lato(gtx, font.Light, 18, pal.textMuted, "No TVs found on this network")
			})
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(layout.Spacer{Height: 8}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				for len(a.dlgDevRows) < len(a.devices) {
					a.dlgDevRows = append(a.dlgDevRows, widget.Clickable{})
				}
				return a.devList.Layout(gtx, len(a.devices), func(gtx layout.Context, i int) layout.Dimensions {
					d := a.devices[i]
					row := &a.dlgDevRows[i]
					if row.Clicked(gtx) {
						a.connectAndLoad(d.Name)
					}
					return material.Clickable(gtx, row, func(gtx layout.Context) layout.Dimensions {
						if row.Hovered() {
							fill(gtx.Ops, pal.surfaceHi, image.Rect(0, 0, gtx.Constraints.Max.X, gtx.Dp(52)))
						}
						return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(layout.Spacer{Width: 16}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return a.th.icon(gtx, "cast_connected", 24, pal.textMuted)
							}),
							layout.Rigid(layout.Spacer{Width: 14}.Layout),
							layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return a.th.roboto(gtx, font.Medium, 15, pal.textPrimary, d.Name)
									}),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, d.Model+" · "+d.Address)
									}),
								)
							}),
							layout.Rigid(layout.Spacer{Width: 12}.Layout),
						)
					})
				})
			}),
			layout.Rigid(layout.Spacer{Height: 10}.Layout),
		)
	})
}

// --- settings ------------------------------------------------------------------

type dlgSettings struct {
	app      *App
	section  int // 0 library, 1 subtitles, 2 video, 3 authorized devices, 4 account, 5 hidden, 6 pair phone, 7 devices
	selected int // selected dir row
}

type sectionDef struct {
	icon string
	name string
}

var sections = []sectionDef{
	{"folder", "Library"},
	{"subtitles", "Subtitles"},
	{"image", "Video"},
	{"lock", "Authorized devices"},
	{"computer", "Account"},
	{"visibility_off", "Hidden"},
	{"phone_iphone", "Pair phone"}, // QR pairing (issue #50)
	{"devices", "Paired devices"},  // revocable registry (issue #50)
}

func (a *App) dlgSettings(gtx layout.Context) layout.Dimensions {
	d := a.dlgSet
	if d == nil {
		return layout.Dimensions{}
	}
	closeBtn := &iconBtn{name: "close"}
	// 720x640 (was 720x540): the Subtitles section grew a third radio group
	// (position, issue #30) and would clip inside the old pane height.
	return a.dialogFrame(gtx, "Settings", 720, 640, closeBtn, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
			// Left column: the section buttons.
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				colW := gtx.Dp(150)
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(layout.Spacer{Height: 10}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						children := make([]layout.FlexChild, 0, len(sections))
						for i := range sections {
							i := i
							s := sections[i]
							btn := &a.dlgSetBtns[i]
							if btn.Clicked(gtx) {
								d.section = i
								if s.name == "Authorized devices" {
									a.loadAuthKeys() // fresh listing when the panel opens
								}
							}
							children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								h := gtx.Dp(58)
								bg := colorNRGBA(0, 0, 0, 0)
								if d.section == i {
									bg = pal.surfaceHi
								}
								return material.Clickable(gtx, btn, func(gtx layout.Context) layout.Dimensions {
									fill(gtx.Ops, bg, image.Rect(0, 0, colW, h))
									return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
										layout.Rigid(layout.Spacer{Width: 14}.Layout),
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											return a.th.icon(gtx, s.icon, 22, pal.textMuted)
										}),
										layout.Rigid(layout.Spacer{Width: 10}.Layout),
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											return a.th.roboto(gtx, font.Normal, 14, pal.textPrimary, s.name)
										}),
									)
								})
							}))
						}
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
					}),
					layout.Rigid(layout.Spacer{Height: 8}.Layout),
					// Fill the rail's remaining height WITHOUT claiming full width
					// (gtx.Constraints.Max here is the whole body — returning it
					// widened the left column and starved the Flexed right pane).
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Dimensions{Size: image.Pt(colW, gtx.Constraints.Max.Y)}
					}),
				)
			}),
			// Right pane.
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				switch d.section {
				case 1:
					return a.settingsSubtitles(gtx)
				case 2:
					return a.settingsVideo(gtx)
				case 3:
					return a.settingsKeys(gtx, d)
				case 4:
					return a.settingsAccount(gtx)
				case 5:
					return a.settingsHidden(gtx)
				case 6:
					return a.settingsPairPhone(gtx)
				case 7:
					return a.settingsPairedDevices(gtx)
				}
				return a.settingsLibrary(gtx, d)
			}),
		)
	})
}

func colorNRGBA(r, g, b, a uint8) color.NRGBA {
	return color.NRGBA{R: r, G: g, B: b, A: a}
}

// settingsLibrary: the watched folders list + add/remove/rescan.
func (a *App) settingsLibrary(gtx layout.Context, d *dlgSettings) layout.Dimensions {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(layout.Spacer{Height: 16}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.lato(gtx, font.Light, 20, pal.textPrimary, "Library folders")
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, "Videos in these folders are scanned into your library")
		}),
		// macOS first-run ~/Downloads TCC denial (issue #7): the default
		// Downloads watch was skipped — surface a grant nudge instead of
		// silently not watching. Cleared automatically once a later boot
		// (after the user grants access) succeeds.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if !a.st.DownloadsTCCDenied {
				return layout.Dimensions{}
			}
			return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return a.th.roboto(gtx, font.Normal, 12, pal.errorC,
					"Upcast can't read ~/Downloads — grant Files and Folders access in System Settings → Privacy & Security, then restart")
			})
		}),
		layout.Rigid(layout.Spacer{Height: 10}.Layout),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			if len(a.dirs) == 0 {
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Normal, 13, pal.textMuted, "No folders yet — add one below")
				})
			}
			return a.dirList.Layout(gtx, len(a.dirs), func(gtx layout.Context, i int) layout.Dimensions {
				return a.libraryFolderRow(gtx, d, i)
			})
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			// dialogButton self-pins to 120×34 (see its comment), so the Rigid
			// below stays at button size instead of claiming the row's width.
			btn := func(label string, c *widget.Clickable, fn func()) layout.FlexChild {
				return layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.dialogButton(gtx, label, c, fn)
				})
			}
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(layout.Spacer{Width: 12}.Layout),
				btn("ADD FOLDER", &a.dlgAddDir, func() {
					a.dlgFile = &dlgFile{app: a, mode: modeAddFolder, cwd: homeDir()}
					a.dialog = dialogFile
				}),
				layout.Rigid(layout.Spacer{Width: 8}.Layout),
				btn("REMOVE", &a.dlgRemoveDir, func() {
					if d.selected >= 0 && d.selected < len(a.dirs) {
						dir := a.dirs[d.selected].Path
						go func() {
							_ = a.cli.RemoveDirectory(dir)
							a.refreshAll()
						}()
						d.selected = -1
					}
				}),
				layout.Rigid(layout.Spacer{Width: 8}.Layout),
				btn("RESCAN", &a.dlgRescan, func() {
					go func() {
						_ = a.cli.Rescan()
						time.Sleep(2 * time.Second)
						a.refreshAll()
					}()
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if !a.scanning {
						return layout.Dimensions{}
					}
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(layout.Spacer{Width: 12}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.spinnerColor(gtx, 18, pal.accent)
						}),
						layout.Rigid(layout.Spacer{Width: 8}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, "Scanning library…")
						}),
					)
				}),
			)
		}),
		layout.Rigid(layout.Spacer{Height: 12}.Layout),
	)
}

// settingsHidden: the durable hide list (issue 34) — every clip the user
// removed from the library, newest first, with an Un-hide button per row.
func (a *App) settingsHidden(gtx layout.Context) layout.Dimensions {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(layout.Spacer{Height: 16}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.lato(gtx, font.Light, 20, pal.textPrimary, "Hidden clips")
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, "Removed from your library until un-hidden — they stay out of every rescan")
		}),
		layout.Rigid(layout.Spacer{Height: 10}.Layout),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			if len(a.hidden) == 0 {
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Normal, 13, pal.textMuted, "Nothing hidden yet — use the ✕ on a recent tile")
				})
			}
			return a.hiddenList.Layout(gtx, len(a.hidden), func(gtx layout.Context, i int) layout.Dimensions {
				return a.hiddenRow(gtx, a.hidden[i])
			})
		}),
		layout.Rigid(layout.Spacer{Height: 12}.Layout),
	)
}

// hiddenUnhideFor returns the persistent Un-hide button for a hide-list path.
func (a *App) hiddenUnhideFor(path string) *widget.Clickable {
	if c, ok := a.hiddenUnhide[path]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.hiddenUnhide[path] = c
	return c
}

// hiddenRow renders one hide-list entry: basename + full path with an
// Un-hide button. Un-hiding clears the hide entry; the clip returns on the
// next scan when it still exists and passes the import filter.
func (a *App) hiddenRow(gtx layout.Context, h HiddenItem) layout.Dimensions {
	click := a.hiddenUnhideFor(h.Path)
	name := h.Basename
	if name == "" {
		name = base(h.Path)
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(layout.Spacer{Width: 12}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.icon(gtx, "visibility_off", 20, pal.textMuted)
		}),
		layout.Rigid(layout.Spacer{Width: 10}.Layout),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical, Alignment: layout.Start}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Normal, 14, pal.textPrimary, truncate(name, 40))
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Normal, 11, pal.textMuted, truncate(h.Path, 56))
				}),
			)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Exact(image.Pt(gtx.Dp(96), gtx.Dp(30)))
			return a.dialogButton(gtx, "UN-HIDE", click, func() {
				path := h.Path
				go func() {
					_ = a.cli.Unhide(path)
					a.refreshAll()
				}()
			})
		}),
		layout.Rigid(layout.Spacer{Width: 12}.Layout),
	)
}

// dirRow is the persistent per-folder widget state in the Library settings
// list: the row's selection clickable plus the inline "minimum length
// (minutes)" editor. Keyed by folder path (like the playlist row clickables)
// so the editors never collide or leak across rows as folders are added or
// removed.
type dirRow struct {
	click   widget.Clickable
	minEd   textInput
	focused bool // minEd focus on the previous frame (drives the blur-commit)
}

// dirRowFor returns the persistent state for a folder path, configuring the
// minutes editor (single-line, digits only, Enter submits) on first use.
func (a *App) dirRowFor(path string) *dirRow {
	if r, ok := a.dirRows[path]; ok {
		return r
	}
	r := &dirRow{}
	r.minEd.ed.SingleLine = true
	r.minEd.ed.Submit = true         // Enter commits
	r.minEd.ed.Filter = "0123456789" // digits only
	r.minEd.ed.MaxLen = 4
	r.minEd.init = true // field() need not re-init (SingleLine already set)
	a.dirRows[path] = r
	return r
}

// libraryFolderRow renders one watched-folder row: the folder path (a selection
// clickable, used by REMOVE) and an inline minutes field. The field commits to
// SetMinDuration(path, minutes*60) on blur or Enter; the model is updated
// optimistically and refreshAll confirms. "None" shows for 0 (no minimum).
func (a *App) libraryFolderRow(gtx layout.Context, d *dlgSettings, i int) layout.Dimensions {
	f := a.dirs[i]
	r := a.dirRowFor(f.Path)
	if r.click.Clicked(gtx) {
		d.selected = i
	}

	// Drain the editor's events first (Enter → SubmitEvent); the material
	// editor layout below would otherwise consume them.
	submitted := false
	for {
		ev, ok := r.minEd.ed.Update(gtx)
		if !ok {
			break
		}
		if _, isSubmit := ev.(widget.SubmitEvent); isSubmit {
			submitted = true
		}
	}
	focused := gtx.Focused(&r.minEd.ed)
	// Commit on blur (focus lost since last frame) or Enter.
	if (r.focused && !focused) || submitted {
		if secs := parseMinutes(r.minEd.Text()) * 60; secs != f.MinDuration {
			a.dirs[i].MinDuration = secs // optimistic; refreshAll confirms
			f.MinDuration = secs
			path := f.Path
			go func() {
				_ = a.cli.SetMinDuration(path, secs)
				a.refreshAll()
			}()
		}
	}
	r.focused = focused
	// Reflect the server (or just-committed) value while not editing.
	if !focused {
		r.minEd.SetText(minutesText(f.MinDuration))
	}

	h := gtx.Dp(44)
	sel := d.selected == i
	bg := colorNRGBA(0, 0, 0, 0)
	if sel {
		bg = pal.accent
	} else if r.click.Hovered() {
		bg = pal.surfaceHi
	}
	fill(gtx.Ops, bg, image.Rect(0, 0, gtx.Constraints.Max.X, h))
	gtx.Constraints.Min.Y, gtx.Constraints.Max.Y = h, h

	textC := pal.textPrimary
	iconC := pal.textMuted
	unitC := pal.textMuted
	if sel {
		textC, iconC, unitC = pal.textInverse, pal.textInverse, pal.textInverse
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		// Path — its own clickable hit area, so clicking the minutes field
		// never selects the row (and vice versa).
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return material.Clickable(gtx, &r.click, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(layout.Spacer{Width: 12}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return a.th.icon(gtx, "folder", 20, iconC)
					}),
					layout.Rigid(layout.Spacer{Width: 10}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return a.th.roboto(gtx, font.Normal, 14, textC, truncate(f.Path, 46))
					}),
				)
			})
		}),
		// Inline minutes editor + "min" unit.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(48), gtx.Dp(48)
			return a.underlinedField(gtx, &r.minEd, "None", 14, textC)
		}),
		layout.Rigid(layout.Spacer{Width: 6}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Normal, 12, unitC, "min")
		}),
		layout.Rigid(layout.Spacer{Width: 12}.Layout),
	)
}

// minutesText formats a per-folder minimum (SECONDS) as MINUTES for the
// editable fields — "" for 0 so the "None" hint shows.
func minutesText(sec int) string {
	if sec <= 0 {
		return ""
	}
	return strconv.Itoa(sec / 60)
}

// parseMinutes reads a minutes field into a non-negative integer of MINUTES;
// blank or invalid → 0 (no minimum).
func parseMinutes(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// dialogButton: a flat raised button. The
// button self-pins to its 120×34 fill: centerIn sets Min = Max (centering the
// label into the FULL constraints), so an unpinned button would claim the whole
// row's width and hide its label off the fill.
func (a *App) dialogButton(gtx layout.Context, label string, c *widget.Clickable, fn func()) layout.Dimensions {
	if c.Clicked(gtx) {
		fn()
	}
	gtx.Constraints = layout.Exact(image.Pt(gtx.Dp(120), gtx.Dp(34)))
	return material.Clickable(gtx, c, func(gtx layout.Context) layout.Dimensions {
		h := gtx.Dp(34)
		if c.Hovered() {
			fill(gtx.Ops, pal.accentHi, image.Rect(0, 0, gtx.Dp(120), h))
		} else {
			fill(gtx.Ops, pal.accent, image.Rect(0, 0, gtx.Dp(120), h))
		}
		return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Medium, 13, pal.textInverse, label)
		})
	})
}

// binary switch (the .binary-switch).
type binSwitch struct {
	on    bool
	click widget.Clickable
}

func (a *App) binSwitch(gtx layout.Context, label string, on *bool, c *widget.Clickable) layout.Dimensions {
	if c.Clicked(gtx) {
		*on = !*on
	}
	return material.Clickable(gtx, c, func(gtx layout.Context) layout.Dimensions {
		h := gtx.Dp(36)
		fill(gtx.Ops, colorNRGBA(0, 0, 0, 0), image.Rect(0, 0, gtx.Constraints.Max.X, h))
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.th.roboto(gtx, font.Normal, 14, pal.textPrimary, label)
			}),
			layout.Rigid(layout.Spacer{Width: 12}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				// The 28px line with the knob.
				w, hh := gtx.Dp(28), gtx.Dp(14)
				line := pal.control
				knob := pal.textInverse
				if *on {
					line = pal.accent
					knob = pal.accent
				}
				fill(gtx.Ops, line, image.Rect(0, hh/2-1, w, hh/2+1))
				kx := 0
				if *on {
					kx = w - hh
				}
				fill(gtx.Ops, knob, ellipse(image.Pt(kx+hh/2, hh/2), hh/2))
				return layout.Dimensions{Size: image.Pt(w, hh)}
			}),
		)
	})
}

// subtitle size / colour / position options (the .radio-button-group-view
// groups). The *_values slices are the SUBTITLE_DEFAULT_STYLES keys in UI
// order — the shared style written through /subtitle-style (issue #30); the
// labels/swatches are the presentation.
var subSizeLabels = []string{"Tiny", "Small", "Medium", "Large", "Extra Large", "Humongous"}
var subSizeValues = []string{"tiny", "small", "medium", "large", "extra-large", "humongous"}

// subColorSwatches: the 5 colour-example presets (representative fill colours).
var subColorSwatches = []color.NRGBA{
	rgb(0xfefefe), // white
	rgb(0x000000), // black
	rgb(0x0b346e), // blue outline
	rgb(0xd0104c), // red outline
	rgb(0xffff00), // yellow
}
var subColorValues = []string{"1", "2", "3", "4", "5"}

var subPosLabels = []string{"Bottom", "Bottom (overscan)", "Top (overscan)", "Top"}
var subPosValues = []string{"bottom", "bottom-overscan", "top-overscan", "top"}

func (a *App) settingsSubtitles(gtx layout.Context) layout.Dimensions {
	dims := layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(layout.Spacer{Height: 14}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.lato(gtx, font.Light, 20, pal.textPrimary, "Subtitles")
		}),
		layout.Rigid(layout.Spacer{Height: 8}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.binSwitch(gtx, "Subtitles on by default", &a.prefSubtitles, &a.dlgSubSwitch)
		}),
		layout.Rigid(layout.Spacer{Height: 6}.Layout),
		// Size radio-group (tiny → humongous).
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.radioGroup(gtx, "Text size", subSizeLabels, nil, &a.prefSubSize, a.subSizeClicks[:])
		}),
		layout.Rigid(layout.Spacer{Height: 8}.Layout),
		// Colour radio-group (5 swatches).
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.radioGroup(gtx, "Text colour", nil, subColorSwatches, &a.prefSubColor, a.subColorClicks[:])
		}),
		layout.Rigid(layout.Spacer{Height: 8}.Layout),
		// Position radio-group (bottom → top; the cast window placement).
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.radioGroup(gtx, "Text position", subPosLabels, nil, &a.prefSubPos, a.subPosClicks[:])
		}),
	)
	// The radio groups above mutate the prefs during layout; push any change
	// to the shared setting now (the server broadcasts it to every client
	// and the live cast session).
	a.pushSubtitleStyleIfChanged()
	return dims
}

func (a *App) settingsVideo(gtx layout.Context) layout.Dimensions {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(layout.Spacer{Height: 16}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.lato(gtx, font.Light, 20, pal.textPrimary, "Video")
		}),
		layout.Rigid(layout.Spacer{Height: 12}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.binSwitch(gtx, "Screenshot background", &a.prefScreenshotBg, &a.dlgBgSwitch)
		}),
		layout.Rigid(layout.Spacer{Height: 4}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, "Shows the loaded video's art behind the player while casting.")
		}),
		layout.Rigid(layout.Spacer{Height: 12}.Layout),
		// Night mode: Auto / Light / Dark (swaps the semantic palette live).
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			sel := int(a.prefTheme)
			dims := a.radioGroup(gtx, "Night mode", []string{"Auto (system)", "Light", "Dark"}, nil, &sel, a.themeClicks[:])
			if themeMode(sel) != a.prefTheme {
				a.setTheme(themeMode(sel))
			}
			return dims
		}),
		layout.Rigid(layout.Spacer{Height: 4}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, "Auto matches your system appearance; Light and Dark override it.")
		}),
		layout.Rigid(layout.Spacer{Height: 16}.Layout),
		// Custom background image (the ui-config url-input).
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Bold, 13, pal.textPrimary, "Custom background image URL")
		}),
		layout.Rigid(layout.Spacer{Height: 4}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints.Max.X = gtx.Dp(300)
			return a.underlinedField(gtx, &a.bgURLInput, "https://…", 14, pal.textPrimary)
		}),
	)
}

func (a *App) settingsAccount(gtx layout.Context) layout.Dimensions {
	name := a.st.Name
	if name == "" {
		name = "(unset)"
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(layout.Spacer{Height: 16}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.lato(gtx, font.Light, 20, pal.textPrimary, "Account")
		}),
		layout.Rigid(layout.Spacer{Height: 12}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Normal, 14, pal.textPrimary, "Computer name: "+name)
		}),
		layout.Rigid(layout.Spacer{Height: 6}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Normal, 13, pal.textMuted, "Server: "+a.cli.base)
		}),
		layout.Rigid(layout.Spacer{Height: 18}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, "Upcast desktop client — v0.1.0")
		}),
	)
}

// --- QR pairing (issue #50) ------------------------------------------------------

// qrRefreshEvery: the minted secret lives ~2 min; refresh the QR well before
// the TTL so the code on screen is always scannable.
const qrRefreshEvery = 85 * time.Second

// fetchQR loads the payload envelope + QR image from the local server
// (loopback-only endpoints) and caches them for the "Pair phone" pane.
func (a *App) fetchQR() {
	if a.qrLoading {
		return
	}
	a.qrLoading = true
	go func() {
		info, err := a.cli.PairQRInfo()
		var png []byte
		if err == nil {
			png, err = a.cli.PairQRPNG()
		}
		a.do(func(a *App) {
			a.qrLoading = false
			if err != nil {
				a.qrErr = err.Error()
				return
			}
			img, _, derr := image.Decode(bytes.NewReader(png))
			if derr != nil {
				a.qrErr = derr.Error()
				return
			}
			a.qrErr = ""
			a.qrImg = &img
			a.qrInfo = info
			a.qrFetchedAt = time.Now()
		})
	}()
}

// fetchPairedDevices loads the revocable paired-devices registry.
func (a *App) fetchPairedDevices() {
	if a.pairedLoading {
		return
	}
	a.pairedLoading = true
	go func() {
		devs, err := a.cli.PairedDevices()
		a.do(func(a *App) {
			a.pairedLoading = false
			if err != nil {
				a.pairedErr = err.Error()
				return
			}
			a.pairedErr = ""
			a.pairedDevs = devs
			if a.pairedRevoke == nil {
				a.pairedRevoke = map[string]*widget.Clickable{}
			}
			for _, d := range devs {
				if a.pairedRevoke[d.DeviceID] == nil {
					a.pairedRevoke[d.DeviceID] = &widget.Clickable{}
				}
			}
		})
	}()
}

// --- authorized devices (issue #39) --------------------------------------------

// loadAuthKeys fetches the /keys listing on a background goroutine and swaps
// it in on the UI thread (the dialogs render from a.authKeys).
func (a *App) loadAuthKeys() {
	go func() {
		keys, err := a.cli.Keys()
		a.do(func(a *App) {
			if err == nil {
				a.authKeys = keys
			}
		})
	}()
}

// settingsPairPhone: the QR the phone scans, the confirm-the-matching-code
// value shown next to it, and the reachable address list. Auto-refreshes
// before the secret's TTL.
func (a *App) settingsPairPhone(gtx layout.Context) layout.Dimensions {
	if a.qrRefresh.Clicked(gtx) {
		a.qrImg, a.qrInfo, a.qrErr = nil, nil, ""
		a.fetchQR()
	}
	if a.qrInfo != nil && time.Since(a.qrFetchedAt) > qrRefreshEvery {
		a.fetchQR()
	}
	if a.qrImg == nil && a.qrInfo == nil && !a.qrLoading && a.qrErr == "" {
		a.fetchQR()
	}

	var code, hosts string
	if a.qrInfo != nil {
		code = a.qrInfo.Code
		hosts = strings.Join(a.qrInfo.Hosts, ", ")
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(layout.Spacer{Height: 16}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.lato(gtx, font.Light, 20, pal.textPrimary, "Pair phone")
		}),
		layout.Rigid(layout.Spacer{Height: 4}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Normal, 12, pal.textMuted,
				"Scan this code with a phone to pair it — no typing needed. The code expires in 2 minutes.")
		}),
		layout.Rigid(layout.Spacer{Height: 12}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			// The QR image (white card like a real print).
			size := gtx.Dp(190)
			fill(gtx.Ops, colorNRGBA(255, 255, 255, 255), image.Rect(0, 0, size+12, size+12))
			if a.qrImg != nil {
				coverImage(gtx.Ops, paint.NewImageOp(*a.qrImg),
					image.Rect(6, 6, size+6, size+6), *a.qrImg)
			}
			return layout.Dimensions{Size: image.Pt(size+12, size+12)}
		}),
		layout.Rigid(layout.Spacer{Height: 12}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if a.qrErr != "" {
				return a.th.roboto(gtx, font.Normal, 13, pal.errorC, "Couldn't load the code: "+a.qrErr)
			}
			if code == "" {
				return a.th.roboto(gtx, font.Normal, 13, pal.textMuted, "Loading code…")
			}
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Bold, 22, pal.seek, spacedCode(code))
				}),
				layout.Rigid(layout.Spacer{Width: 10}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Normal, 13, pal.textMuted, "on your phone")
				}),
			)
		}),
		layout.Rigid(layout.Spacer{Height: 8}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if hosts == "" {
				return layout.Dimensions{}
			}
			return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, "The phone will connect to: "+hosts)
		}),
		layout.Rigid(layout.Spacer{Height: 6}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if a.qrInfo != nil && len(a.qrInfo.Hosts) > 0 {
				return layout.Dimensions{}
			}
			// No reachable candidates: the phone can't open the code at all
			// (the publish-LAN seam, #32, is not implemented yet).
			return a.th.roboto(gtx, font.Normal, 12, pal.errorC,
				"No reachable addresses found — the phone won't be able to open this code. Check your network connection.")
		}),
		layout.Rigid(layout.Spacer{Height: 14}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.dialogButton(gtx, "Refresh code", &a.qrRefresh, func() {})
		}),
	)
}

// spacedCode formats "7429" as "7 4 2 9" for the big server-screen readout.
func spacedCode(code string) string {
	if code == "" {
		return ""
	}
	out := make([]rune, 0, len(code)*2)
	for i, c := range code {
		if i > 0 {
			out = append(out, ' ')
		}
		out = append(out, c)
	}
	return string(out)
}

// settingsPairedDevices: the revocable registry — each device's identity
// with a revoke action (the enforcement gate on live requests is #41's).
func (a *App) settingsPairedDevices(gtx layout.Context) layout.Dimensions {
	if a.pairedRefresh.Clicked(gtx) {
		a.fetchPairedDevices()
	}
	if a.pairedDevs == nil && !a.pairedLoading && a.pairedErr == "" {
		a.fetchPairedDevices()
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(layout.Spacer{Height: 16}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.lato(gtx, font.Light, 20, pal.textPrimary, "Paired devices")
		}),
		layout.Rigid(layout.Spacer{Height: 4}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Normal, 12, pal.textMuted,
				"Devices that paired through the server's QR codes. Revoking stops a device from pairing again.")
		}),
		layout.Rigid(layout.Spacer{Height: 12}.Layout),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			if a.pairedErr != "" {
				return a.th.roboto(gtx, font.Normal, 13, pal.textMuted,
					"Couldn't load the device list: "+a.pairedErr)
			}
			if a.pairedLoading && a.pairedDevs == nil {
				return a.th.roboto(gtx, font.Normal, 13, pal.textMuted, "Loading…")
			}
			if len(a.pairedDevs) == 0 {
				return a.th.roboto(gtx, font.Normal, 13, pal.textMuted, "No paired devices yet — scan a QR code from the Pair phone screen.")
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, func() []layout.FlexChild {
				children := make([]layout.FlexChild, 0, len(a.pairedDevs)*2)
				for _, d := range a.pairedDevs {
					d := d
					children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return a.pairedDevRow(gtx, d)
					}))
					children = append(children, layout.Rigid(layout.Spacer{Height: 6}.Layout))
				}
				return children
			}()...)
		}),
		layout.Rigid(layout.Spacer{Height: 10}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			// Pin the button to its 120×34 size (dialogButton centers its
			// label into the FULL constraints — see settingsLibrary).
			gtx.Constraints = layout.Exact(image.Pt(gtx.Dp(120), gtx.Dp(34)))
			return a.dialogButton(gtx, "Refresh list", &a.pairedRefresh, func() {})
		}),
	)
}

// pairedDevRow is one registry entry: name/platform/date + a revoke button.
func (a *App) pairedDevRow(gtx layout.Context, d PairedDevInfo) layout.Dimensions {
	if a.pairedRevoke == nil {
		a.pairedRevoke = map[string]*widget.Clickable{}
	}
	revoke := a.pairedRevoke[d.DeviceID]
	if revoke == nil {
		revoke = &widget.Clickable{}
		a.pairedRevoke[d.DeviceID] = revoke
	}
	if revoke.Clicked(gtx) {
		go func() {
			err := a.cli.RevokeDevice(d.DeviceID)
			a.do(func(a *App) {
				if err != nil {
					a.toast("Revoke failed: " + err.Error())
					return
				}
				a.toast("Device revoked")
				a.fetchPairedDevices()
			})
		}()
	}
	sub := "device"
	if d.Platform != "" {
		sub = d.Platform
	}
	if t, err := time.Parse(time.RFC3339, d.PairedAt); err == nil {
		sub += " · " + t.Format("Jan 2, 2006")
	}
	if d.Revoked {
		sub += " · revoked"
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(layout.Spacer{Width: 4}.Layout),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Medium, 14, pal.textPrimary, d.Name)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, sub)
				}),
			)
		}),
		layout.Rigid(layout.Spacer{Width: 8}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if d.Revoked {
				return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, "revoked")
			}
			// Pin to 120×34 like settingsLibrary's buttons, and never pass a
			// nil fn (dialogButton calls it unconditionally on click).
			gtx.Constraints = layout.Exact(image.Pt(gtx.Dp(120), gtx.Dp(34)))
			return a.dialogButton(gtx, "Revoke", revoke, func() {})
		}),
	)
}

// settingsKeys: the "Authorized devices" panel — lists the issued keys with a
// per-key revoke button and mints 6-digit pairing codes the owner types into
// the remote device (PWA Settings → Remote access).
func (a *App) settingsKeys(gtx layout.Context, d *dlgSettings) layout.Dimensions {
	// "NEW PAIRING CODE": mint + show the code (10-minute TTL, one-time).
	if a.authCodeBtn.Clicked(gtx) {
		code, _, err := a.cli.PairCode("Desktop host", "desktop", a.cli.id, a.cli.id)
		if err != nil {
			a.toast("Could not create a pairing code: " + err.Error())
		} else {
			a.authCode = code
			a.authCodeAt = time.Now()
		}
	}
	// Revoke buttons: cut the key off — the very next remote request is refused.
	for keyID, c := range a.revokeBtns {
		if c.Clicked(gtx) {
			go func(keyID string) {
				_ = a.cli.RevokeKey(keyID)
				a.loadAuthKeys()
				a.do(func(a *App) { a.toast("Key revoked") })
			}(keyID)
			delete(a.revokeBtns, keyID)
		}
	}

	codeLabel := ""
	if a.authCode != "" {
		remaining := time.Until(a.authCodeAt.Add(10 * time.Minute))
		if remaining <= 0 {
			a.authCode = "" // expired — clear for the next mint
		} else {
			codeLabel = a.authCode + "  ·  valid " + strconv.Itoa(int(remaining.Minutes()+0.5)) + " min"
		}
	}

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(layout.Spacer{Height: 16}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.lato(gtx, font.Light, 20, pal.textPrimary, "Authorized devices")
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.th.roboto(gtx, font.Normal, 12, pal.textMuted,
				"Remote devices need a key to change folders. Keys are revocable — playback and media stay open to the LAN.")
		}),
		layout.Rigid(layout.Spacer{Height: 10}.Layout),
		// Pairing code row (mint + show).
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					gtx.Constraints = layout.Exact(image.Pt(gtx.Dp(190), gtx.Dp(34)))
					return a.dialogButton(gtx, "NEW PAIRING CODE", &a.authCodeBtn, func() {})
				}),
				layout.Rigid(layout.Spacer{Width: 14}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if codeLabel == "" {
						return layout.Dimensions{}
					}
					return a.th.roboto(gtx, font.Bold, 16, pal.accent, codeLabel)
				}),
			)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if codeLabel == "" {
				return layout.Dimensions{}
			}
			return a.th.roboto(gtx, font.Normal, 11, pal.textMuted,
				"Enter this code on the device: Settings → Remote access. One-time, 10 minutes.")
		}),
		layout.Rigid(layout.Spacer{Height: 12}.Layout),
		// The key list.
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			if len(a.authKeys) == 0 {
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Normal, 13, pal.textMuted, "No keys issued yet")
				})
			}
			return a.authList.Layout(gtx, len(a.authKeys), func(gtx layout.Context, i int) layout.Dimensions {
				k := a.authKeys[i]
				row := a.authRowFor(k.KeyID)
				revoked := k.Revoked
				status := "active"
				if revoked {
					status = "revoked"
				}
				label := k.Label
				if label == "" {
					label = "(unnamed device)"
				}
				who := label
				if k.Platform != "" || k.DeviceID != "" {
					who += "  ·  " + k.Platform + " " + k.DeviceID
				}
				return material.Clickable(gtx, row, func(gtx layout.Context) layout.Dimensions {
					if row.Hovered() {
						fill(gtx.Ops, pal.surfaceHi, image.Rect(0, 0, gtx.Constraints.Max.X, gtx.Dp(52)))
					}
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(layout.Spacer{Width: 10}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.th.icon(gtx, "lock", 20, pal.textMuted)
						}),
						layout.Rigid(layout.Spacer{Width: 12}.Layout),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return a.th.roboto(gtx, font.Medium, 14, pal.textPrimary, who)
								}),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									detail := status + " · paired " + fmtDate(k.DateAdded)
									if k.LastUsed > 0 {
										detail += " · last seen " + fmtDate(k.LastUsed)
									}
									return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, detail)
								}),
							)
						}),
						layout.Rigid(layout.Spacer{Width: 8}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							if revoked {
								return layout.Dimensions{}
							}
							gtx.Constraints = layout.Exact(image.Pt(gtx.Dp(92), gtx.Dp(30)))
							return a.dialogButton(gtx, "REVOKE", a.revokeFor(k.KeyID), func() {})
						}),
						layout.Rigid(layout.Spacer{Width: 10}.Layout),
					)
				})
			})
		}),
		layout.Rigid(layout.Spacer{Height: 12}.Layout),
	)
}

// authRowFor returns the persistent row clickable for a key (stable across
// redraws/refreshes; the dialog needs a stable address for the REVOKE button
// and the row's hover highlight).
func (a *App) authRowFor(keyID string) *widget.Clickable {
	if c, ok := a.authRows[keyID]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.authRows[keyID] = c
	return c
}

// revokeFor returns the persistent per-key REVOKE button clickable.
func (a *App) revokeFor(keyID string) *widget.Clickable {
	if c, ok := a.revokeBtns[keyID]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.revokeBtns[keyID] = c
	return c
}

// fmtDate renders a unix-ms timestamp as a local date+time.
func fmtDate(ms int64) string {
	if ms == 0 {
		return "?"
	}
	return time.UnixMilli(ms).Format("2006-01-02 15:04")
}

// --- file browser ---------------------------------------------------------------

const (
	modeAddFolder = iota
	modePlayFile
	modeAddPlaylist // append the chosen video to the local playlist queue
)

type fsEntry struct {
	name     string
	isDir    bool
	isMedia  bool
	isHidden bool
	modTime  time.Time
}

// sideLoc is a side-menu shortcut (Home / a mounted drive) — the .navigation-item.
type sideLoc struct {
	name, path, icon string
}

type dlgFile struct {
	app                        *App
	mode                       int
	cwd                        string
	entries                    []fsEntry
	selected                   int // absolute index into entries (-1 none)
	upBtn, homeBtn, refreshBtn iconBtn
	confirmBtn, cancelBtn      widget.Clickable
	rows                       []widget.Clickable
	loaded                     bool
	waiting                    bool // async read in flight (waiting-cover spinner)
	readErr                    bool // last read failed (the read-dir-error line)
	search                     textInput
	minLen                     textInput // add-folder: minimum length in MINUTES (default 15)
	showHidden                 bool
	showHiddenChk              widget.Clickable
	sideLocs                   []sideLoc
	sideClicks                 []widget.Clickable
	sideList                   layout.List
}

func (d *dlgFile) nav(gtx layout.Context) {
	if d.upBtn.click.Clicked(gtx) {
		parent := filepath.Dir(d.cwd)
		if parent != d.cwd {
			d.cwd = parent
			d.load()
		}
	}
	if d.homeBtn.click.Clicked(gtx) {
		d.cwd = homeDir()
		d.load()
	}
	if d.refreshBtn.click.Clicked(gtx) {
		d.load()
	}
	if d.showHiddenChk.Clicked(gtx) {
		d.showHidden = !d.showHidden
	}
	for i := range d.sideClicks {
		if i < len(d.sideLocs) && d.sideClicks[i].Clicked(gtx) {
			d.cwd = d.sideLocs[i].path
			d.load()
		}
	}
}

// visible returns the absolute indices of entries passing the hidden filter +
// the search box (the directory-list after filtering).
func (d *dlgFile) visible() []int {
	q := strings.ToLower(strings.TrimSpace(d.search.Text()))
	out := make([]int, 0, len(d.entries))
	for i, e := range d.entries {
		if e.isHidden && !d.showHidden {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(e.name), q) {
			continue
		}
		out = append(out, i)
	}
	return out
}

func (a *App) dlgFileView(gtx layout.Context) layout.Dimensions {
	d := a.dlgFile
	if d == nil {
		return layout.Dimensions{}
	}
	if !d.loaded {
		d.loaded = true
		d.sideLocs = sideLocations()
		d.sideClicks = make([]widget.Clickable, len(d.sideLocs))
		// Stack the side-rail rows vertically (a bare layout.List defaults to a
		// horizontal axis). dlgFile is recreated per open, so this must be set
		// on every first frame, not once globally.
		d.sideList.Axis = layout.Vertical
		if d.mode == modeAddFolder {
			// The per-folder minimum-length input (MINUTES; default 15).
			d.minLen.ed.SingleLine = true
			d.minLen.ed.Submit = true
			d.minLen.ed.Filter = "0123456789"
			d.minLen.ed.MaxLen = 4
			d.minLen.init = true
			d.minLen.SetText("15")
		}
		d.load()
	}
	d.nav(gtx)
	title := "Add a folder"
	confirm := "SELECT FOLDER"
	if d.mode == modePlayFile {
		title = "Select a file"
		confirm = "PLAY"
	} else if d.mode == modeAddPlaylist {
		title = "Add to playlist"
		confirm = "ADD"
	}
	closeBtn := &iconBtn{name: "close"}
	return a.dialogFrame(gtx, title, 820, 520, closeBtn, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
			// The 200px side-menu rail (Home + drives).
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return d.sideMenu(gtx, a)
			}),
			// The main pane (nav bar, list, footer) with a waiting overlay.
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return layout.Stack{}.Layout(gtx,
					layout.Expanded(func(gtx layout.Context) layout.Dimensions {
						return d.mainPane(gtx, a, confirm)
					}),
					layout.Stacked(func(gtx layout.Context) layout.Dimensions {
						if !d.waiting {
							return layout.Dimensions{}
						}
						sz := gtx.Constraints.Max
						fill(gtx.Ops, alpha(pal.surface, 180), image.Rect(0, 0, sz.X, sz.Y))
						gtx.Constraints = layout.Exact(sz)
						return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
							return a.spinnerColor(gtx, 48, pal.accent)
						})
					}),
				)
			}),
		)
	})
}

// sideMenu is the left navigation rail (mirrors the settings left rail).
func (d *dlgFile) sideMenu(gtx layout.Context, a *App) layout.Dimensions {
	colW := gtx.Dp(200)
	gtx.Constraints.Max.X = colW
	fill(gtx.Ops, pal.surfaceHi, image.Rect(0, 0, colW, gtx.Constraints.Max.Y))
	// Indigo header strip (the .header-element-switcher).
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			fill(gtx.Ops, pal.accentHi, image.Rect(0, 0, colW, gtx.Dp(46)))
			gtx.Constraints = layout.Exact(image.Pt(colW, gtx.Dp(46)))
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(layout.Spacer{Width: 14}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.lato(gtx, font.Normal, 15, pal.textInverse, "Navigation")
				}),
			)
		}),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return d.sideList.Layout(gtx, len(d.sideLocs), func(gtx layout.Context, i int) layout.Dimensions {
				loc := d.sideLocs[i]
				row := &d.sideClicks[i]
				return material.Clickable(gtx, row, func(gtx layout.Context) layout.Dimensions {
					h := gtx.Dp(40)
					if row.Hovered() {
						fill(gtx.Ops, pal.surfaceHi, image.Rect(0, 0, colW, h))
					}
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(layout.Spacer{Width: 14}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.th.icon(gtx, loc.icon, 20, pal.accent)
						}),
						layout.Rigid(layout.Spacer{Width: 12}.Layout),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return a.th.roboto(gtx, font.Normal, 13, pal.textPrimary, truncate(loc.name, 20))
						}),
					)
				})
			})
		}),
	)
}

// mainPane is the file browser's right column: nav bar + search, list, footer.
func (d *dlgFile) mainPane(gtx layout.Context, a *App, confirm string) layout.Dimensions {
	vis := d.visible()
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		// Nav bar: up / home / refresh + path + search box.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(layout.Spacer{Width: 10}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.iconBtn(gtx, &d.upBtn, 22, pal.textMuted, pal.surfaceHi)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.iconBtn(gtx, &d.homeBtn, 22, pal.textMuted, pal.surfaceHi)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.iconBtn(gtx, &d.refreshBtn, 22, pal.textMuted, pal.surfaceHi)
				}),
				layout.Rigid(layout.Spacer{Width: 8}.Layout),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Normal, 12, pal.textPrimary, truncate(d.cwd, 40))
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return d.searchBox(gtx, a)
				}),
				layout.Rigid(layout.Spacer{Width: 10}.Layout),
			)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			fill(gtx.Ops, pal.border, image.Rect(0, 0, gtx.Constraints.Max.X, 1))
			return layout.Dimensions{Size: image.Pt(0, 1)}
		}),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			if len(vis) == 0 {
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					msg := "Empty folder"
					if d.readErr {
						msg = "There was an error reading from that directory"
					}
					return a.th.roboto(gtx, font.Normal, 13, pal.textMuted, msg)
				})
			}
			for len(d.rows) < len(d.entries) {
				d.rows = append(d.rows, widget.Clickable{})
			}
			return a.fileList.Layout(gtx, len(vis), func(gtx layout.Context, li int) layout.Dimensions {
				idx := vis[li]
				return d.entryRow(gtx, a, idx)
			})
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			fill(gtx.Ops, pal.border, image.Rect(0, 0, gtx.Constraints.Max.X, 1))
			return layout.Dimensions{Size: image.Pt(0, 1)}
		}),
		// Footer: show-hidden checkbox + confirm / cancel.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			// Cap the footer to the control height so the Flexed spacer and the
			// dialogButtons (both fill the available height) don't balloon it
			// and swallow the file list above.
			gtx.Constraints.Max.Y = gtx.Dp(48)
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(layout.Spacer{Width: 6}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.checkbox(gtx, "Show hidden files", &d.showHidden, &d.showHiddenChk)
				}),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return layout.Dimensions{Size: gtx.Constraints.Max}
				}),
				// Add-folder only: the "Minimum length (minutes)" import filter,
				// collected in MINUTES (× 60 → seconds on confirm; blank/0 = none).
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if d.mode != modeAddFolder {
						return layout.Dimensions{}
					}
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.th.roboto(gtx, font.Normal, 12, pal.textMuted, "Minimum length (minutes)")
						}),
						layout.Rigid(layout.Spacer{Width: 8}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(48), gtx.Dp(48)
							return a.underlinedField(gtx, &d.minLen, "15", 14, pal.textPrimary)
						}),
						layout.Rigid(layout.Spacer{Width: 14}.Layout),
					)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.dialogButton(gtx, confirm, &d.confirmBtn, func() { d.confirm(a) })
				}),
				layout.Rigid(layout.Spacer{Width: 8}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.dialogButton(gtx, "CANCEL", &d.cancelBtn, func() { a.dialog = dialogNone })
				}),
				layout.Rigid(layout.Spacer{Width: 10}.Layout),
			)
		}),
	)
}

// searchBox is the search-wrapper: a cream rounded field with a search glyph.
func (d *dlgFile) searchBox(gtx layout.Context, a *App) layout.Dimensions {
	w, h := gtx.Dp(190), gtx.Dp(30)
	gtx.Constraints = layout.Exact(image.Pt(w, h))
	return layout.Stack{}.Layout(gtx,
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			fill(gtx.Ops, pal.surfaceHi, image.Rect(0, 0, w, h))
			return layout.Dimensions{Size: image.Pt(w, h)}
		}),
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(layout.Spacer{Width: 8}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.icon(gtx, "search", 20, pal.textMuted)
				}),
				layout.Rigid(layout.Spacer{Width: 6}.Layout),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return a.field(gtx, &d.search, "Filter", 14, pal.textPrimary)
				}),
				layout.Rigid(layout.Spacer{Width: 8}.Layout),
			)
		}),
	)
}

// entryRow renders one directory-list row (icon, name, date); hidden files are
// dimmed (.hidden-file), the selected row is indigo.
func (d *dlgFile) entryRow(gtx layout.Context, a *App, idx int) layout.Dimensions {
	e := d.entries[idx]
	row := &d.rows[idx]
	if row.Clicked(gtx) {
		d.onEntry(idx)
	}
	return material.Clickable(gtx, row, func(gtx layout.Context) layout.Dimensions {
		h := gtx.Dp(38)
		sel := d.selected == idx
		nameC := pal.textPrimary
		dateC := alpha(pal.textPrimary, 130)
		iconName, iconC := "folder", pal.textMuted
		if e.isMedia {
			iconName, iconC, nameC = "movie", pal.success, pal.success
		}
		if e.isHidden { // .hidden-file dim
			nameC, iconC, dateC = pal.textMuted, pal.textMuted, pal.textMuted
		}
		if sel {
			fill(gtx.Ops, pal.accent, image.Rect(0, 0, gtx.Constraints.Max.X, h))
			nameC, iconC, dateC = pal.textInverse, pal.textInverse, alpha(pal.textInverse, 200)
		} else if row.Hovered() {
			fill(gtx.Ops, pal.surfaceHi, image.Rect(0, 0, gtx.Constraints.Max.X, h))
		}
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(layout.Spacer{Width: 12}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.th.icon(gtx, iconName, 20, iconC)
			}),
			layout.Rigid(layout.Spacer{Width: 10}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return a.th.roboto(gtx, font.Normal, 13, nameC, truncate(e.name, 44))
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if e.modTime.IsZero() {
					return layout.Dimensions{}
				}
				return a.th.roboto(gtx, font.Normal, 11, dateC, e.modTime.Format("2006-01-02"))
			}),
			layout.Rigid(layout.Spacer{Width: 12}.Layout),
		)
	})
}

var mediaExts = map[string]bool{
	".mp4": true, ".mkv": true, ".avi": true, ".mov": true,
	".m4v": true, ".webm": true, ".ts": true, ".mpeg": true, ".mpg": true, ".wmv": true,
}

// load reads d.cwd asynchronously (so the waiting-cover spinner shows) and
// marshals the result back onto the UI goroutine. Hidden files are kept but
// flagged (dimmed / filtered at render), not dropped.
func (d *dlgFile) load() {
	d.waiting = true
	d.readErr = false
	cwd := d.cwd
	go func() {
		list, err := os.ReadDir(cwd)
		built := []fsEntry{}
		if err == nil {
			for _, e := range list {
				name := e.Name()
				ent := fsEntry{name: name, isDir: e.IsDir(), isHidden: strings.HasPrefix(name, ".")}
				if info, ierr := e.Info(); ierr == nil {
					ent.modTime = info.ModTime()
				}
				if !e.IsDir() {
					ent.isMedia = mediaExts[strings.ToLower(filepath.Ext(name))]
				}
				built = append(built, ent)
			}
			sort.Slice(built, func(i, j int) bool {
				if built[i].isDir != built[j].isDir {
					return built[i].isDir
				}
				return strings.ToLower(built[i].name) < strings.ToLower(built[j].name)
			})
		}
		d.app.do(func(a *App) {
			if d.cwd != cwd { // navigated away before this landed
				return
			}
			d.entries = built
			d.readErr = err != nil
			d.selected = -1
			d.rows = d.rows[:0]
			d.waiting = false
		})
	}()
}

func (d *dlgFile) onEntry(i int) {
	e := d.entries[i]
	if e.isDir {
		d.cwd = filepath.Join(d.cwd, e.name)
		d.load()
		return
	}
	if d.mode != modeAddFolder && e.isMedia {
		d.selected = i
	}
}

func (d *dlgFile) confirm(a *App) {
	if d.mode == modeAddFolder {
		cwd := d.cwd
		secs := parseMinutes(d.minLen.Text()) * 60 // MINUTES → seconds (0 = none)
		go func() {
			_ = a.cli.AddDirectory(cwd, secs)
			a.refreshAll()
		}()
		a.dialog = dialogNone
		return
	}
	// play/add-file: the selected media row (or the first media in the folder).
	path := ""
	for _, e := range d.entries {
		if e.isMedia && !e.isDir {
			if path == "" {
				path = filepath.Join(d.cwd, e.name)
			}
		}
	}
	if d.selected >= 0 && d.selected < len(d.entries) {
		path = filepath.Join(d.cwd, d.entries[d.selected].name)
	}
	a.dialog = dialogNone
	if path == "" {
		return
	}
	if d.mode == modeAddPlaylist {
		a.addToPlaylist(path)
		return
	}
	a.playNow(path, base(path), 0)
}

// sideLocations enumerates the side-menu shortcuts: Home, the filesystem root,
// and the mounted drives — /Volumes on macOS, drive letters on Windows, and
// the usual Linux mount points — mirroring internal/fs GetDriveList's
// platforms so the native picker's rail matches the PWA picker's (refs #36).
func sideLocations() []sideLoc {
	locs := []sideLoc{
		{name: "Home", path: homeDir(), icon: "home"},
		{name: "Filesystem", path: "/", icon: "storage"},
	}
	switch runtime.GOOS {
	case "darwin":
		// macOS mounts drives under /Volumes (fs.GetDriveList parity).
		if ents, err := os.ReadDir("/Volumes"); err == nil {
			for _, e := range ents {
				if !e.IsDir() {
					continue
				}
				locs = append(locs, sideLoc{name: e.Name(), path: filepath.Join("/Volumes", e.Name()), icon: "storage"})
			}
		}
	case "windows":
		// Windows exposes drives as letters A:\..Z:\ (fs.GetDriveList parity).
		for letter := 'A'; letter <= 'Z'; letter++ {
			root := string(letter) + ":\\"
			if st, err := os.Stat(root); err == nil && st.IsDir() {
				locs = append(locs, sideLoc{name: string(letter) + ":", path: root, icon: "storage"})
			}
		}
	default:
		user := os.Getenv("USER")
		bases := []string{"/media", "/mnt"}
		if user != "" {
			bases = append(bases, "/media/"+user, "/run/media/"+user)
		}
		seen := map[string]bool{}
		for _, b := range bases {
			ents, err := os.ReadDir(b)
			if err != nil {
				continue
			}
			for _, e := range ents {
				if !e.IsDir() {
					continue
				}
				p := filepath.Join(b, e.Name())
				if seen[p] {
					continue
				}
				seen[p] = true
				locs = append(locs, sideLoc{name: e.Name(), path: p, icon: "storage"})
			}
		}
	}
	return locs
}

func homeDir() string {
	h, _ := os.UserHomeDir()
	if h == "" {
		h = "/"
	}
	return h
}

// --- resume dialog ---------------------------------------------------------------

type dlgResume struct {
	path                           string
	title                          string
	resumeAt                       float64
	btnResume, btnStart, btnCancel widget.Clickable
}

func (a *App) dlgResumeView(gtx layout.Context) layout.Dimensions {
	d := a.dlgResume
	if d == nil {
		return layout.Dimensions{}
	}
	closeBtn := &iconBtn{name: "close"}
	return a.dialogFrame(gtx, "Resume watching?", 560, 240, closeBtn, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(layout.Spacer{Height: 14}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				// centerIn reports the FULL constraint (it sets Min = Max), so
				// the title is pinned to a fixed-height band — otherwise it
				// claims the whole body and the sub-line + button row below
				// are starved to zero (rendering off the card's bottom edge).
				gtx.Constraints = layout.Exact(image.Pt(gtx.Constraints.Max.X, gtx.Dp(36)))
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.th.lato(gtx, font.Light, 24, pal.textPrimary, truncate(d.title, 40))
				})
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				gtx.Constraints = layout.Exact(image.Pt(gtx.Constraints.Max.X, gtx.Dp(20)))
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Normal, 13, pal.textMuted, "You left off at "+fmtTime(d.resumeAt))
				})
			}),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return layout.Dimensions{Size: gtx.Constraints.Max}
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(layout.Spacer{Width: 24}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return a.dialogButton(gtx, "RESUME", &d.btnResume, func() {
							a.dialog = dialogNone
							a.cast(d.path, d.title, d.resumeAt)
						})
					}),
					layout.Rigid(layout.Spacer{Width: 12}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return a.dialogButton(gtx, "START OVER", &d.btnStart, func() {
							a.dialog = dialogNone
							a.cast(d.path, d.title, 0)
						})
					}),
					layout.Rigid(layout.Spacer{Width: 12}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return a.dialogButton(gtx, "CANCEL", &d.btnCancel, func() { a.dialog = dialogNone })
					}),
					layout.Rigid(layout.Spacer{Width: 24}.Layout),
				)
			}),
			layout.Rigid(layout.Spacer{Height: 16}.Layout),
		)
	})
}

// --- next-episode dialog -----------------------------------------------------------

type dlgNext struct {
	path              string
	title             string
	series            string
	art               *image.Image // next-episode-screenshot (server-supplied base64)
	countdown         float64      // seconds until the server auto-advances (nextEpisodeIn)
	btnPlay, btnClose widget.Clickable
}

// dlgNextView is the next-episode prompt:
// the 600×300 screenshot, "Up Next: <title>", a live countdown, and the
// [Play now]/[Cancel] pair wired to the server (/play-next, /cancel-next-episode).
func (a *App) dlgNextView(gtx layout.Context) layout.Dimensions {
	d := a.dlgNext
	if d == nil {
		return layout.Dimensions{}
	}
	return a.dialogFrame(gtx, "Up next", 620, 480, nil, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(layout.Spacer{Height: 12}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				// centerIn reports the FULL constraint (it sets Min = Max), so
				// every centered block below is pinned to a fixed-height band
				// (title, series, art, countdown) — otherwise the first one
				// claims the whole body and everything after is starved to
				// zero (the button row disappears entirely).
				gtx.Constraints = layout.Exact(image.Pt(gtx.Constraints.Max.X, gtx.Dp(36)))
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.th.lato(gtx, font.Bold, 24, pal.textPrimary, truncate("Up Next: "+d.title, 40))
				})
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if d.series == "" {
					return layout.Dimensions{}
				}
				gtx.Constraints = layout.Exact(image.Pt(gtx.Constraints.Max.X, gtx.Dp(24)))
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.th.lato(gtx, font.Light, 15, pal.textMuted, d.series)
				})
			}),
			layout.Rigid(layout.Spacer{Height: 10}.Layout),
			// The 600×300-style screenshot (art), with the play affordance.
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				w := gtx.Dp(560)
				h := gtx.Dp(220)
				gtx.Constraints = layout.Exact(image.Pt(gtx.Constraints.Max.X, h))
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					gtx.Constraints = layout.Exact(image.Pt(w, h))
					return layout.Stack{}.Layout(gtx,
						layout.Expanded(func(gtx layout.Context) layout.Dimensions {
							if d.art != nil {
								coverImage(gtx.Ops, paint.NewImageOp(*d.art), image.Rect(0, 0, w, h), *d.art)
							} else {
								fill(gtx.Ops, pal.bg, image.Rect(0, 0, w, h))
							}
							return layout.Dimensions{Size: image.Pt(w, h)}
						}),
						layout.Stacked(func(gtx layout.Context) layout.Dimensions {
							fill(gtx.Ops, alpha(black(), 90), image.Rect(0, 0, w, h))
							return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
								return a.th.icon(gtx, "play_arrow", 64, pal.textInverse)
							})
						}),
					)
				})
			}),
			layout.Rigid(layout.Spacer{Height: 8}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				gtx.Constraints = layout.Exact(image.Pt(gtx.Constraints.Max.X, gtx.Dp(20)))
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					msg := "Playing next episode"
					if d.countdown > 0 {
						msg = "Playing in " + itoa(int(d.countdown+0.5)) + "s…"
					}
					return a.th.roboto(gtx, font.Normal, 14, pal.textMuted, msg)
				})
			}),
			layout.Rigid(layout.Spacer{Height: 10}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions { return layout.Dimensions{Size: gtx.Constraints.Max} }),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return a.dialogButton(gtx, "PLAY NOW", &d.btnPlay, a.playNextEpisode)
					}),
					layout.Rigid(layout.Spacer{Width: 12}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return a.dialogButton(gtx, "CANCEL", &d.btnClose, a.cancelNextEpisode)
					}),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions { return layout.Dimensions{Size: gtx.Constraints.Max} }),
				)
			}),
			layout.Rigid(layout.Spacer{Height: 16}.Layout),
		)
	})
}

// --- language (audio / subtitles) dialog -------------------------------------

type dlgLanguage struct {
	// Per-track data from /track-list, fetched when the dialog opens (nil
	// until the fetch lands; the rows render once it does).
	subtitle []TrackInfo
	audio    []TrackInfo
	note     string // fetch error / availability note ("" = all good)

	// Radio selections: subSel 0 = Off, else subtitle[subSel-1]; audioSel is
	// an index into audio. The applied fields track what was last pushed to
	// the server (change detection).
	subSel       int
	audioSel     int
	subApplied   int
	audioApplied int

	audioClicks []widget.Clickable
	subClicks   []widget.Clickable
}

func (a *App) openLanguageDialog() {
	// Optimistic default: subtitles On only when /status says they are.
	sub := 0
	if a.subsOn {
		sub = 1
	}
	d := &dlgLanguage{subSel: sub, subApplied: sub, note: "Loading tracks…"}
	a.dlgLang = d
	a.dialog = dialogLanguage
	// Fetch the track list in the background; the view re-renders with it.
	go func() {
		subtitle, audio, err := a.cli.TrackList()
		a.do(func(a *App) {
			if d != a.dlgLang || a.dialog != dialogLanguage {
				return // dialog closed or reopened meanwhile
			}
			if err != nil {
				d.note = "Track list unavailable: " + err.Error()
				return
			}
			d.subtitle, d.audio = subtitle, audio
			// Selections come from the server (authoritative).
			d.subSel = 0
			for i, t := range subtitle {
				if t.Selected {
					d.subSel = i + 1
					break
				}
			}
			d.audioSel = 0
			for i, t := range audio {
				if t.Selected {
					d.audioSel = i
					break
				}
			}
			d.subApplied, d.audioApplied = d.subSel, d.audioSel
			a.subsOn = d.subSel > 0
			switch {
			case len(audio) == 0 && len(subtitle) == 0:
				d.note = "No audio or subtitle tracks available."
			case !audioSwitchSupported(audio):
				d.note = "Audio switching needs transcoding — not available for this file."
			default:
				d.note = ""
			}
		})
	}()
}

// audioSwitchSupported reports whether any audio row is switchable (direct
// sources list their tracks with supported:false).
func audioSwitchSupported(audio []TrackInfo) bool {
	for _, t := range audio {
		if t.Supported {
			return true
		}
	}
	return false
}

// trackOptions builds the radio labels: Audio = one row per track, Subtitles
// = "Off" + one row per track.
func (d *dlgLanguage) trackOptions() (audioOpts, subOpts []string) {
	for _, t := range d.audio {
		audioOpts = append(audioOpts, trackLabel(t))
	}
	subOpts = append(subOpts, "Off")
	for _, t := range d.subtitle {
		subOpts = append(subOpts, trackLabel(t))
	}
	return audioOpts, subOpts
}

// trackLabel renders a track row label: the title when present (subtitle
// descriptions), else the upper-cased language code, with the codec and a
// not-switchable marker when the server says no.
func trackLabel(t TrackInfo) string {
	label := t.Title
	if label == "" {
		label = t.Language
	}
	if label == "" {
		label = "Track " + strconv.Itoa(t.Index+1)
	} else if t.Title == "" {
		label = strings.ToUpper(label)
	}
	if t.Codec != "" {
		label += " · " + t.Codec
	}
	if !t.Supported {
		label += " — not switchable"
	}
	return label
}

// ensureClicks grows the clickable arrays to the option counts (widget state
// must persist across frames).
func (d *dlgLanguage) ensureClicks(audioN, subN int) {
	for len(d.audioClicks) < audioN {
		d.audioClicks = append(d.audioClicks, widget.Clickable{})
	}
	for len(d.subClicks) < subN {
		d.subClicks = append(d.subClicks, widget.Clickable{})
	}
}

func (d *dlgLanguage) trackAt(list []TrackInfo, i int) *TrackInfo {
	if i < 0 || i >= len(list) {
		return nil
	}
	return &list[i]
}

// dlgLanguageView is the language-settings-dialog: real per-track audio and
// subtitle pickers driven by /track-list (the same data the PWA's tracks
// menu renders), applying selections via /select-audio and /select-subtitle.
func (a *App) dlgLanguageView(gtx layout.Context) layout.Dimensions {
	d := a.dlgLang
	if d == nil {
		return layout.Dimensions{}
	}
	closeBtn := &iconBtn{name: "close"}
	audioOpts, subOpts := d.trackOptions()
	d.ensureClicks(len(audioOpts), len(subOpts))
	dims := a.dialogFrame(gtx, "Audio & Subtitles", 600, 420, closeBtn, func(gtx layout.Context) layout.Dimensions {
		return layout.Inset{Left: 24, Right: 20}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(layout.Spacer{Height: 14}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Bold, 15, pal.textPrimary, "Audio")
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if d.audio == nil {
						return layout.Dimensions{Size: gtx.Constraints.Max}
					}
					return a.radioGroup(gtx, "", audioOpts, nil, &d.audioSel, d.audioClicks)
				}),
				layout.Rigid(layout.Spacer{Height: 14}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.roboto(gtx, font.Bold, 15, pal.textPrimary, "Subtitles")
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if d.subtitle == nil {
						return layout.Dimensions{Size: gtx.Constraints.Max}
					}
					return a.radioGroup(gtx, "", subOpts, nil, &d.subSel, d.subClicks)
				}),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return layout.Dimensions{Size: gtx.Constraints.Max}
				}),
				// status / error box ("" hides it).
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if d.note == "" {
						return layout.Dimensions{}
					}
					return layout.Inset{Bottom: 16}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						return layout.Stack{}.Layout(gtx,
							layout.Expanded(func(gtx layout.Context) layout.Dimensions {
								fill(gtx.Ops, pal.accentHi, image.Rect(0, 0, gtx.Constraints.Min.X, gtx.Constraints.Min.Y))
								return layout.Dimensions{Size: gtx.Constraints.Min}
							}),
							layout.Stacked(func(gtx layout.Context) layout.Dimensions {
								return layout.UniformInset(10).Layout(gtx, func(gtx layout.Context) layout.Dimensions {
									return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
										layout.Rigid(func(gtx layout.Context) layout.Dimensions {
											return a.th.icon(gtx, "info", 20, pal.textInverse)
										}),
										layout.Rigid(layout.Spacer{Width: 8}.Layout),
										layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
											return a.th.roboto(gtx, font.Normal, 12, pal.textInverse, d.note)
										}),
									)
								})
							}),
						)
					})
				}),
			)
		})
	})
	// Apply subtitle / audio selection changes to the server.
	if d.subSel != d.subApplied {
		d.subApplied = d.subSel
		if d.subSel == 0 {
			a.subsOn = false
			go func() { _ = a.cli.SelectSubtitle("off") }()
		} else if t := d.trackAt(d.subtitle, d.subSel-1); t != nil {
			a.subsOn = true
			id := t.Identifier
			go func() { _ = a.cli.SelectSubtitle(id) }()
		}
	}
	if d.audioSel != d.audioApplied {
		d.audioApplied = d.audioSel
		if t := d.trackAt(d.audio, d.audioSel); t != nil && t.Supported {
			id := t.Identifier
			go func() { _ = a.cli.SelectAudio(id) }()
		}
	}
	return dims
}
