// The playlist-view: the ~350px right-side queue panel (playlist-name,
// clear-all, the playlist-row list, and the add/clear fab buttons).
//
// The playlists are SERVER-owned (over the keystone /playlists* HTTP surface — the same model the PWA and the old browser UI's socket RPCs drive). This panel renders the ACTIVE playlist: it fetches the list +
// details on boot / when /status.playlist changes, and every mutation (add,
// clear, rename, play-from-here) goes through the server, so all clients see
// one shared queue. Whole-document updates are last-writer-wins.

package main

import (
	"image"
	"image/color"
	"strconv"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

type playlistItem struct {
	path   string
	title  string
	art    *image.Image
	exists bool // server-stamped (os.Stat on the server); false = unplayable
}

// addToPlaylist appends a video to the ACTIVE server playlist (the add fab's
// file picker runs on the server machine, so picked paths are server paths).
// The server is the source of truth: the current playlist is re-fetched, the
// item appended, and the whole document committed.
func (a *App) addToPlaylist(path string) {
	go func() {
		st, err := a.cli.Status()
		id := int64(0)
		if err == nil && st.Playlist != nil {
			id = st.Playlist.ID
		}
		if id == 0 {
			// No /status.playlist yet (or disabled) — fall back to the first
			// playlist the server reports (the store auto-creates
			// "Playlist #1", so the list is never empty).
			if pls, err := a.cli.Playlists(); err == nil && len(pls) > 0 {
				id = pls[0].ID
			}
		}
		if id == 0 {
			a.do(func(a *App) { a.toast("No playlist is available") })
			return
		}
		pl, err := a.cli.Playlist(id)
		if err != nil {
			a.do(func(a *App) { a.toast("Could not load the playlist") })
			return
		}
		items := append(append([]PlaylistItem{}, pl.Items...), PlaylistItem{
			ID:    "desktop-" + strconv.FormatInt(time.Now().UnixMilli(), 10),
			Path:  path,
			Title: base(path),
		})
		if err := a.cli.UpdatePlaylist(id, "", items); err != nil {
			a.do(func(a *App) { a.toast("Could not add to the playlist") })
			return
		}
		a.do(func(a *App) { a.refreshPlaylist() })
	}()
}

// playlistHasItems reports whether the active server playlist has rows — the
// panel shows when playing OR the (server-side) playlist is non-empty.
func (a *App) playlistHasItems() bool {
	return a.playlist != nil && len(a.playlist.Items) > 0
}

// playlistItems is the rendered queue: the active server playlist's items,
// with the currently playing item prepended when it is not already queued.
func (a *App) playlistItems() []playlistItem {
	items := []playlistItem{}
	if a.playlist != nil {
		for _, it := range a.playlist.Items {
			items = append(items, playlistItem{
				path:   it.Path,
				title:  it.Title,
				art:    a.artFor(it.Path),
				exists: it.Exists,
			})
		}
	}
	if a.playing && a.curPath != "" {
		found := false
		for _, it := range items {
			if it.path == a.curPath {
				found = true
				break
			}
		}
		if !found {
			cur := playlistItem{path: a.curPath, title: a.curTitle, art: a.artFor(a.curPath), exists: true}
			items = append([]playlistItem{cur}, items...)
		}
	}
	return items
}

// playlistVisible reports whether the queue panel is currently on screen — the
// same condition playlistPanel uses to draw. playbackView calls it to leave
// room on the right so the card isn't hidden under the panel.
func (a *App) playlistVisible() bool {
	return a.dialog == dialogNone && (a.playing || a.playlistHasItems())
}

// playlistPanel is the right-side queue panel, shown while playing or when the
// server playlist is non-empty (and hidden behind an open dialog, like the
// recent bar).
func (a *App) playlistPanel(gtx layout.Context) layout.Dimensions {
	if a.dialog != dialogNone {
		return layout.Dimensions{Size: gtx.Constraints.Max}
	}
	if !a.playing && !a.playlistHasItems() {
		return layout.Dimensions{Size: gtx.Constraints.Max}
	}
	items := a.playlistItems()

	// Card height: content height, capped to the space below the header.
	cardW := gtx.Dp(350)
	rowH := gtx.Dp(62)
	top := gtx.Dp(120)
	contentH := gtx.Dp(52) + len(items)*rowH + gtx.Dp(28)
	availH := gtx.Constraints.Max.Y - top - gtx.Dp(40)
	cardH := contentH
	if cardH > availH {
		cardH = availH
	}
	if cardH < gtx.Dp(140) {
		cardH = gtx.Dp(140)
	}

	// Widget events.
	if a.plClearAll.Clicked(gtx) || a.plClearFab.Clicked(gtx) {
		a.clearPlaylist()
	}
	if a.plAddFab.Clicked(gtx) {
		a.dlgFile = &dlgFile{app: a, mode: modeAddPlaylist, cwd: homeDir()}
		a.dialog = dialogFile
	}

	// The playlist name is editable: commit a rename on Enter or focus-loss
	// (the server owns the name — a whole-document update with the new name).
	focused := gtx.Focused(&a.playlistName.ed)
	submitted := false
	for {
		ev, ok := a.playlistName.ed.Update(gtx)
		if !ok {
			break
		}
		if _, isSubmit := ev.(widget.SubmitEvent); isSubmit {
			submitted = true
		}
	}
	if (submitted || (a.plNameFocused && !focused)) && a.playlist != nil {
		name := a.playlistName.Text()
		if name != "" && name != a.playlist.Name {
			a.renamePlaylist(name)
		}
	}
	a.plNameFocused = focused

	return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return layout.Dimensions{Size: gtx.Constraints.Max}
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(layout.Spacer{Height: 120}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.playlistCard(gtx, cardW, cardH, items)
				}),
			)
		}),
		layout.Rigid(layout.Spacer{Width: 22}.Layout),
	)
}

func (a *App) playlistCard(gtx layout.Context, w, h int, items []playlistItem) layout.Dimensions {
	gtx.Constraints = layout.Exact(image.Pt(w, h))
	return layout.Stack{}.Layout(gtx,
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			fill(gtx.Ops, pal.surface, image.Rect(0, 0, w, h))
			return layout.Dimensions{Size: image.Pt(w, h)}
		}),
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Exact(image.Pt(w, h))
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				// Header row: editable playlist-name + clear-all.
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(layout.Spacer{Width: 10}.Layout),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return layout.Inset{Top: 8, Bottom: 8}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
								return a.underlinedField(gtx, &a.playlistName, "Playlist name", 17, pal.textPrimary)
							})
						}),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.dialogButton(gtx, "CLEAR ALL", &a.plClearAll, func() {})
						}),
						layout.Rigid(layout.Spacer{Width: 10}.Layout),
					)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					fill(gtx.Ops, pal.border, image.Rect(0, 0, gtx.Constraints.Max.X, 1))
					return layout.Dimensions{Size: image.Pt(0, 1)}
				}),
				// Item list.
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					if len(items) == 0 {
						return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
							return a.th.roboto(gtx, font.Normal, 13, pal.textMuted, "Queue is empty")
						})
					}
					return a.plList.Layout(gtx, len(items), func(gtx layout.Context, i int) layout.Dimensions {
						return a.playlistRow(gtx, items[i])
					})
				}),
			)
		}),
		// Fab buttons (add / clear), bottom-right.
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Exact(image.Pt(w, h))
			return layout.SE.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Right: 12, Bottom: 10}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.fab(gtx, "delete", pal.textMuted, &a.plClearFab)
						}),
						layout.Rigid(layout.Spacer{Width: 10}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return a.fab(gtx, "playlist_add", pal.accent, &a.plAddFab)
						}),
					)
				})
			})
		}),
	)
}

// plClickFor returns the persistent per-path row clickable (stable even when
// the now-playing item is prepended and the list reorders).
func (a *App) plClickFor(path string) *widget.Clickable {
	if c, ok := a.plClicks[path]; ok {
		return c
	}
	c := &widget.Clickable{}
	a.plClicks[path] = c
	return c
}

// playlistRow is one queue entry (the .playlist-row): a 42px circular art icon
// + title; the currently-playing row is highlighted, server-missing rows are
// dimmed (never cast — the server stamps exists). Tapping a row plays it
// "from here": the item is selected on the server first, so next/prev walk
// the server-owned selection.
func (a *App) playlistRow(gtx layout.Context, it playlistItem) layout.Dimensions {
	row := a.plClickFor(it.path)
	active := it.path == a.curPath && a.playing
	if row.Clicked(gtx) && !active {
		a.playFromPlaylist(it)
	}
	return material.Clickable(gtx, row, func(gtx layout.Context) layout.Dimensions {
		h := gtx.Dp(62)
		if active {
			fill(gtx.Ops, alpha(pal.accent, 30), image.Rect(0, 0, gtx.Constraints.Max.X, h))
		} else if row.Hovered() {
			fill(gtx.Ops, pal.surfaceHi, image.Rect(0, 0, gtx.Constraints.Max.X, h))
		}
		// bottom border
		fill(gtx.Ops, pal.border, image.Rect(0, h-1, gtx.Constraints.Max.X, h))
		titleColor := pal.textPrimary
		if !it.exists {
			titleColor = pal.textMuted
		}
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(layout.Spacer{Width: 12}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				d := gtx.Dp(42)
				gtx.Constraints = layout.Exact(image.Pt(d, d))
				if it.art != nil {
					coverCircle(gtx.Ops, image.Rect(0, 0, d, d), *it.art)
				} else {
					fillCircle(gtx.Ops, rgb(0xffa726), image.Pt(d/2, d/2), d/2) // brand amber fallback (reads on both themes)
					centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
						return a.th.icon(gtx, "movie", 20, pal.textInverse)
					})
				}
				return layout.Dimensions{Size: image.Pt(d, d)}
			}),
			layout.Rigid(layout.Spacer{Width: 12}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				c := titleColor
				if active {
					c = pal.accent
				}
				return a.th.roboto(gtx, font.Normal, 13, c, truncate(it.title, 40))
			}),
			layout.Rigid(layout.Spacer{Width: 10}.Layout),
		)
	})
}

// playFromPlaylist plays a playlist row "from here": the item is selected on
// the server first (next/prev walk the server-owned selection), then the
// normal cast flow. Server-missing items are refused (greyed out rows).
func (a *App) playFromPlaylist(it playlistItem) {
	if !it.exists {
		a.toast("This file is no longer on the server")
		return
	}
	if a.playlist != nil {
		for _, s := range a.playlist.Items {
			if s.Path == it.path {
				id := s.ID
				go func() { _ = a.cli.SelectPlaylistItem(id) }()
				break
			}
		}
	}
	a.cast(it.path, it.title, 0)
}

// clearPlaylist empties the ACTIVE playlist on the server (whole-document
// commit of an empty item list).
func (a *App) clearPlaylist() {
	go func() {
		st, err := a.cli.Status()
		if err != nil || st.Playlist == nil {
			return
		}
		if err := a.cli.UpdatePlaylist(st.Playlist.ID, "", []PlaylistItem{}); err != nil {
			a.do(func(a *App) { a.toast("Could not clear the playlist") })
			return
		}
		a.do(func(a *App) { a.refreshPlaylist() })
	}()
}

// renamePlaylist commits the editable name to the server (whole-document
// update with the new name; items untouched).
func (a *App) renamePlaylist(name string) {
	go func() {
		st, err := a.cli.Status()
		if err != nil || st.Playlist == nil {
			return
		}
		if err := a.cli.UpdatePlaylist(st.Playlist.ID, name, nil); err != nil {
			a.do(func(a *App) { a.toast("Could not rename the playlist") })
			return
		}
		a.do(func(a *App) { a.refreshPlaylist() })
	}()
}

// refreshPlaylist reloads the playlist list + the active playlist details
// from the server (called after every mutation, on boot, and when
// /status.playlist shows the active playlist changed elsewhere). The fetches
// run in the background; results land via a.do.
func (a *App) refreshPlaylist() {
	go func() {
		st, err := a.cli.Status()
		id := int64(0)
		if err == nil && st.Playlist != nil {
			id = st.Playlist.ID
		}
		pls, err1 := a.cli.Playlists()
		var pl *PlaylistDoc
		if id != 0 {
			pl, err = a.cli.Playlist(id)
		} else if len(pls) > 0 {
			pl, err = a.cli.Playlist(pls[0].ID)
		}
		a.do(func(a *App) {
			if err1 == nil {
				a.playlists = pls
			}
			if err == nil {
				a.playlist = pl
			}
		})
	}()
}

// fab draws a circular floating action button.
func (a *App) fab(gtx layout.Context, iconName string, bg color.NRGBA, c *widget.Clickable) layout.Dimensions {
	d := gtx.Dp(44)
	return material.Clickable(gtx, c, func(gtx layout.Context) layout.Dimensions {
		col := bg
		if c.Hovered() {
			col = alpha(bg, 220)
		}
		fillCircle(gtx.Ops, col, image.Pt(d/2, d/2), d/2)
		gtx.Constraints = layout.Exact(image.Pt(d, d))
		return centerIn(gtx, func(gtx layout.Context) layout.Dimensions {
			return a.th.icon(gtx, iconName, 22, pal.textInverse)
		})
	})
}
