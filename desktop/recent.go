// The recent-media bar (.recent-media): the black 767px bar with the
// "CONTINUE WATCHING" / "RECENT DOWNLOADS" toggle and the horizontal strip
// of 145px art tiles (gradient title overlay + orange progress bar).

package main

import (
	"image"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

type recentItem struct {
	path        string
	title       string
	subtitle    string
	progress    float64 // 0..1; -1 = none
	resumeAt    float64 // seconds (0 when none)
	art         *image.Image
	click       *widget.Clickable
	removeClick *widget.Clickable
}

const (
	barWidth    = 767 // five tiles and the arrows
	tileW       = 145
	tileH       = 82
	tabContinue = 0
	tabRecent   = 1
)

func (a *App) recentBar(gtx layout.Context) layout.Dimensions {
	if a.dialog != dialogNone {
		return layout.Dimensions{Size: gtx.Constraints.Max}
	}
	items := a.recentItems()

	dims := layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return layout.Dimensions{Size: gtx.Constraints.Max}
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			// The bar is 767 wide; the outer flex centers it. Cap only the max width
			// — an Exact constraint would force the inner flex to claim the
			// full window height and push the bar to the top.
			gtx.Constraints.Max.X = gtx.Dp(unit.Dp(barWidth))
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				// Toggle row (the .recent-media .buttons) + refresh / rescan.
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if a.recentRefresh.click.Clicked(gtx) {
						go a.refreshAll()
					}
					if a.recentRescan.click.Clicked(gtx) {
						go func() {
							_ = a.cli.Rescan()
							time.Sleep(2 * time.Second)
							a.refreshAll()
						}()
					}
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.tabButton(gtx, "CONTINUE WATCHING", tabContinue)
						}),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.tabButton(gtx, "RECENT DOWNLOADS", tabRecent)
						}),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return layout.Dimensions{Size: image.Pt(gtx.Constraints.Max.X, 0)}
						}),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.recentBtn(gtx, &a.recentRefresh)
						}),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.recentBtn(gtx, &a.recentRescan)
						}),
					)
				}),
				// The strip (.watch-bar-continue-watching).
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					stripH := gtx.Dp(unit.Dp(tileH))
					return layout.Stack{}.Layout(gtx,
						layout.Expanded(func(gtx layout.Context) layout.Dimensions {
							// Claim ONLY the strip's real height — returning
							// gtx.Constraints.Max here would make the strip
							// the full window tall, pushing the Flexed spacer
							// to 0 and the whole bar to the top of the window.
							fill(gtx.Ops, black(), image.Rect(0, 0, gtx.Constraints.Max.X, stripH))
							return layout.Dimensions{Size: image.Pt(gtx.Constraints.Max.X, stripH)}
						}),
						layout.Stacked(func(gtx layout.Context) layout.Dimensions {
							return a.recentList.Layout(gtx, len(items), func(gtx layout.Context, i int) layout.Dimensions {
								return a.tile(gtx, &items[i])
							})
						}),
					)
				}),
			)
		}),
	)
	return dims
}

func (a *App) tabButton(gtx layout.Context, label string, tab int) layout.Dimensions {
	if a.tabClicks[tab].Clicked(gtx) {
		a.recentTab = tab
	}
	w, h := gtx.Dp(unit.Dp(196)), gtx.Dp(30)
	bg := alpha(black(), 230)
	col := alpha(pal.textInverse, 150)
	if a.recentTab == tab {
		bg = black()
		col = pal.textInverse
	}
	return material.Clickable(gtx, &a.tabClicks[tab], func(gtx layout.Context) layout.Dimensions {
		fill(gtx.Ops, bg, image.Rect(0, 0, w, h))
		centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
			return a.th.lato(gtx, font.Normal, 13, col, label)
		})
		// Claim the full button size — the clickable hit area follows the
		// widget's returned dims, not the painted fill.
		return layout.Dimensions{Size: image.Pt(w, h)}
	})
}

// recentBtn: a small black chip icon button (refresh / rescan) at the right of
// the toggle row (the .refresh-recent-media-button / .recent-media-rescan).
func (a *App) recentBtn(gtx layout.Context, b *iconBtn) layout.Dimensions {
	w, h := gtx.Dp(40), gtx.Dp(30)
	return material.Clickable(gtx, &b.click, func(gtx layout.Context) layout.Dimensions {
		bg := alpha(black(), 230)
		if b.click.Hovered() {
			bg = black()
		}
		fill(gtx.Ops, bg, image.Rect(0, 0, w, h))
		gtx.Constraints = layout.Exact(image.Pt(w, h))
		return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
			return a.th.icon(gtx, b.name, 20, alpha(pal.textInverse, 200))
		})
	})
}

// tile: 145x82 art card with the gradient title overlay + progress bar.
func (a *App) tile(gtx layout.Context, it *recentItem) layout.Dimensions {
	w, h := gtx.Dp(unit.Dp(tileW)), gtx.Dp(unit.Dp(tileH))
	if it.click.Clicked(gtx) {
		a.tileClicked(it)
	}
	if it.removeClick != nil && it.removeClick.Clicked(gtx) {
		// Durable hide (issue 34): the server's hide list removes the clip
		// from the library and keeps it out across rescans/restarts. The
		// optimistic local hide keeps the tile off the strip immediately;
		// refreshAll confirms from the server.
		a.recentHidden[it.path] = true
		go func(path string) {
			if err := a.cli.HideFromLibrary(path); err == nil {
				a.refreshAll()
			}
		}(it.path)
	}
	return material.Clickable(gtx, it.click, func(gtx layout.Context) layout.Dimensions {
		// Art (cover).
		if it.art != nil {
			coverImage(gtx.Ops, paint.NewImageOp(*it.art), image.Rect(0, 0, w, h), *it.art)
		} else {
			fill(gtx.Ops, pal.track, image.Rect(0, 0, w, h))
			centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
				return a.th.icon(gtx, "movie", 30, alpha(pal.textInverse, 120))
			})
		}
		// Hover: dim + play button (.item-wrapper:hover .img opacity 0.3).
		if it.click.Hovered() {
			fill(gtx.Ops, alpha(black(), 160), image.Rect(0, 0, w, h))
			centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
				return a.th.icon(gtx, "play_arrow", 48, pal.textInverse)
			})
		}
		// Title gradient overlay (.item-title).
		gradH := 38
		for i := 0; i < gradH; i++ {
			av := uint8(float64(i) / float64(gradH) * 200)
			fill(gtx.Ops, alpha(black(), av), image.Rect(0, h-gradH+i, w, h-gradH+i+1))
		}
		layout.S.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.th.lato(gtx, font.Normal, 13, alpha(pal.textInverse, 220), truncate(it.title, 20))
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					if it.subtitle == "" {
						return layout.Dimensions{}
					}
					return a.th.lato(gtx, font.Normal, 11, alpha(pal.textInverse, 160), it.subtitle)
				}),
			)
		})
		// Progress bar (.progressBar, #fa6e00, 3px).
		if it.progress >= 0 {
			pw := int(float64(w) * it.progress)
			if pw > 0 {
				fill(gtx.Ops, pal.fire, image.Rect(0, h-3, pw, h))
			}
		}
		// Hover remove-X (.remove-item-button), top-right.
		if it.removeClick != nil && (it.click.Hovered() || it.removeClick.Hovered()) {
			sz := gtx.Dp(20)
			trans := op.Offset(image.Pt(w-sz-gtx.Dp(4), gtx.Dp(4))).Push(gtx.Ops)
			material.Clickable(gtx, it.removeClick, func(gtx layout.Context) layout.Dimensions {
				fillCircle(gtx.Ops, alpha(black(), 190), image.Pt(sz/2, sz/2), sz/2)
				gtx.Constraints = layout.Exact(image.Pt(sz, sz))
				return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
					return a.th.icon(gtx, "close", 15, pal.textInverse)
				})
			})
			trans.Pop()
		}
		return layout.Dimensions{Size: image.Pt(w, h)}
	})
}

// recentItems builds the tile list for the active tab.
func (a *App) recentItems() []recentItem {
	if a.recentTab == tabContinue {
		return a.recentTabItems()
	}
	return a.recentDocs()
}

// recentTabItems: in-progress items from the server's progress DB.
func (a *App) recentTabItems() []recentItem {
	out := []recentItem{}
	for _, p := range a.recent {
		if p.Progress <= 30 || p.Duration <= 0 || p.Progress >= p.Duration-30 {
			continue
		}
		if a.recentHidden[p.Path] {
			continue
		}
		it := recentItem{
			path:     p.Path,
			title:    base(p.Path),
			subtitle: fmtTime(p.Progress) + " / " + fmtTime(p.Duration),
			progress: posFrac(p.Progress, p.Duration),
			resumeAt: p.Progress,
		}
		it.click = a.clickFor(p.Path)
		it.removeClick = a.removeClickFor(p.Path)
		if art := a.artFor(p.Path); art != nil {
			it.art = art
		}
		out = append(out, it)
	}
	return out
}

// recentDocs: the newest library docs (the "recent downloads" tab).
func (a *App) recentDocs() []recentItem {
	docs := sortedByAdded(a.docs)
	out := []recentItem{}
	seen := map[string]bool{}
	for _, d := range docs {
		key := d.Path
		if d.Type == "show" {
			if len(d.Episodes) == 0 {
				continue
			}
			key = d.Episodes[0]
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if a.recentHidden[key] {
			continue
		}
		title := d.Series
		if title == "" {
			title = d.Title
		}
		if title == "" {
			title = base(d.Path)
		}
		it := recentItem{path: key, title: title, progress: -1}
		it.click = a.clickFor(key)
		it.removeClick = a.removeClickFor(key)
		if art := a.artFor(key); art != nil {
			it.art = art
		}
		out = append(out, it)
		if len(out) >= 24 {
			break
		}
	}
	return out
}

func (a *App) tileClicked(it *recentItem) {
	// In-progress items offer the resume dialog.
	if it.resumeAt > 30 {
		a.dlgResume = &dlgResume{path: it.path, title: it.title, resumeAt: it.resumeAt}
		a.dialog = dialogResume
		return
	}
	a.cast(it.path, it.title, 0)
}

// clickFor returns the persistent clickable for a tile path (fresh
// clickables per frame would never complete a press+release).
func (a *App) clickFor(path string) *widget.Clickable {
	if c, ok := a.tileClicks[path]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.tileClicks[path] = c
	return c
}

// removeClickFor returns the persistent clickable for a tile's remove-X.
func (a *App) removeClickFor(path string) *widget.Clickable {
	if c, ok := a.removeClicks[path]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.removeClicks[path] = c
	return c
}

func base(p string) string {
	i := len(p) - 1
	for i >= 0 && p[i] != '/' && p[i] != '\\' {
		i--
	}
	return p[i+1:]
}
