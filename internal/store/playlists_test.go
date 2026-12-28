package store

import (
	"testing"
	"time"
)

func TestPlaylistDB(t *testing.T) {
	p := NewPlaylistDB(testDB(t).Collection("playlists"))

	// module 72: auto-creates "Playlist #1" when empty
	list, err := p.GetPlaylistList()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].GetString("name") != "Playlist #1" {
		t.Fatalf("auto playlist: %+v", list)
	}
	firstID := list[0].GetID()

	created := make(chan *Playlist, 8)
	updated := make(chan *Playlist, 8)
	removed := make(chan int64, 8)
	_ = p.Subscribe(EventCreated, func(v interface{}) { created <- v.(*Playlist) })
	_ = p.Subscribe(EventUpdated, func(v interface{}) { updated <- v.(*Playlist) })
	_ = p.Subscribe(EventRemoved, func(v interface{}) { removed <- v.(int64) })

	pl, err := p.CreatePlaylist("Favorites")
	if err != nil {
		t.Fatal(err)
	}
	// module 72 shape: {name, dateCreated, dateUpdated, items: []}
	if pl.ID == 0 || pl.Name != "Favorites" || pl.DateCreated == 0 || pl.DateUpdated == 0 || pl.Items == nil {
		t.Fatalf("playlist shape: %+v", pl)
	}
	select {
	case c := <-created:
		if c.ID != pl.ID {
			t.Fatalf("created event id %d", c.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("no created event")
	}

	// getPlaylistDetails bumps dateUpdated (module 72)
	time.Sleep(5 * time.Millisecond)
	got, found, err := p.GetPlaylistDetails(pl.ID)
	if err != nil || !found {
		t.Fatalf("details: %v %v", found, err)
	}
	if got.DateUpdated < pl.DateUpdated {
		t.Fatalf("dateUpdated not bumped: %d < %d", got.DateUpdated, pl.DateUpdated)
	}

	// commitPlaylist replaces the doc and emits UPDATED
	got.Items = []Doc{{"id": "item-1", "path": "/v/a.mkv"}}
	if err := p.CommitPlaylist(got); err != nil {
		t.Fatal(err)
	}
	select {
	case u := <-updated:
		if u.ID != pl.ID || len(u.Items) != 1 {
			t.Fatalf("updated event: %+v", u)
		}
	case <-time.After(time.Second):
		t.Fatal("no updated event")
	}

	// Reorder = whole-document commit with the items in a new order (there is
	// no separate reorder primitive; the client owns item order).
	got.Items = []Doc{
		{"id": "item-2", "path": "/v/b.mkv"},
		{"id": "item-1", "path": "/v/a.mkv"},
	}
	if err := p.CommitPlaylist(got); err != nil {
		t.Fatal(err)
	}
	reordered, found, err := p.GetPlaylistDetails(pl.ID)
	if err != nil || !found {
		t.Fatalf("details after reorder: %v %v", found, err)
	}
	if len(reordered.Items) != 2 || reordered.Items[0].GetString("id") != "item-2" || reordered.Items[1].GetString("id") != "item-1" {
		t.Fatalf("reorder not preserved: %+v", reordered.Items)
	}

	// list is sorted by dateCreated asc: Playlist #1 first
	list, _ = p.GetPlaylistList()
	if len(list) != 2 || list[0].GetID() != firstID || list[1].GetID() != pl.ID {
		t.Fatalf("list order: %+v", list)
	}

	// getLastPlaylistId returns the most recently updated
	lastID, found, err := p.GetLastPlaylistId()
	if err != nil || !found {
		t.Fatalf("last: %v %v", found, err)
	}
	if lastID != pl.ID {
		t.Fatalf("last id = %d, want %d", lastID, pl.ID)
	}

	// removePlaylistById: removing the last playlist recreates "Playlist #1"
	if err := p.RemovePlaylistById(pl.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-removed:
		if r != pl.ID {
			t.Fatalf("removed event id %d", r)
		}
	case <-time.After(time.Second):
		t.Fatal("no removed event")
	}
	if err := p.RemovePlaylistById(firstID); err != nil {
		t.Fatal(err)
	}
	list, _ = p.GetPlaylistList()
	if len(list) != 1 || list[0].GetString("name") != "Playlist #1" {
		t.Fatalf("recreated playlist: %+v", list)
	}
}

func TestPlaylistController(t *testing.T) {
	db := testDB(t)
	settings := NewSettings(db.Collection("settings"))
	plDB := NewPlaylistDB(db.Collection("playlists"))
	pc := NewPlaylistController(plDB, settings)
	defer pc.Close()

	// no playlists existed at creation -> auto "Playlist #1" restored as current
	cur, sel, mode := pc.Current()
	if cur == nil || sel != "" || mode != "off" {
		t.Fatalf("initial state: %+v %q %q", cur, sel, mode)
	}

	// createPlaylist switches to the new playlist (module 71)
	pl, err := pc.CreatePlaylist("Test")
	if err != nil {
		t.Fatal(err)
	}
	cur, _, _ = pc.Current()
	if cur == nil || cur.ID != pl.ID {
		t.Fatalf("current not switched: %+v", cur)
	}

	// items and selection
	pl.Items = []Doc{
		{"id": "a", "path": "/v/a.mkv"},
		{"id": "b", "path": "/v/b.mkv"},
		{"id": "c", "path": "/v/c.mkv"},
	}
	if err := pc.UpdatePlaylist(pl); err != nil {
		t.Fatal(err)
	}
	pc.SetSelected("a")
	item, ok := pc.GetCurrentItem()
	if !ok || item.GetString("id") != "a" {
		t.Fatalf("current item: %v %v", item, ok)
	}
	// module 71: items get an exists flag (Zh)
	if _, hasExists := item["exists"]; !hasExists {
		t.Fatalf("item missing exists flag: %v", item)
	}

	// next/previous with repeat off
	next, ok := pc.GetNextItem(false)
	if !ok || next.GetString("id") != "b" {
		t.Fatalf("next: %v", next)
	}
	pc.SetSelected("c")
	if _, ok := pc.GetNextItem(false); ok { // end of list, "off" -> nothing
		t.Fatalf("next past end should be empty")
	}
	prev, ok := pc.GetPreviousItem()
	if !ok || prev.GetString("id") != "b" {
		t.Fatalf("prev: %v", prev)
	}

	// repeat "all" wraps
	if err := pc.ChangeRepeatMode("on"); err != nil {
		t.Fatal(err)
	}
	pc.SetSelected("c")
	next, ok = pc.GetNextItem(false)
	if !ok || next.GetString("id") != "a" {
		t.Fatalf("wrap next: %v", next)
	}
	pc.SetSelected("a")
	prev, ok = pc.GetPreviousItem()
	if !ok || prev.GetString("id") != "c" {
		t.Fatalf("wrap prev: %v", prev)
	}
	// repeat mode persisted to settings (module 71 changeRepeatMode)
	if v, _ := settings.Get(KeyPlaylistRepeatMode); v != "on" {
		t.Fatalf("repeat mode not persisted: %v", v)
	}

	// repeat "one" returns the current item unless autoNext
	if err := pc.ChangeRepeatMode("one"); err != nil {
		t.Fatal(err)
	}
	pc.SetSelected("b")
	next, ok = pc.GetNextItem(false)
	if !ok || next.GetString("id") != "b" {
		t.Fatalf("one-repeat next: %v", next)
	}
	next, ok = pc.GetNextItem(true)
	if !ok || next.GetString("id") != "c" {
		t.Fatalf("autoNext next: %v", next)
	}

	// removing the current playlist restores the last one (module 71 Vh -> Wh)
	if err := pc.RemovePlaylist(pl.ID); err != nil {
		t.Fatal(err)
	}
	cur, _, _ = pc.Current()
	if cur == nil {
		t.Fatal("no playlist after removal")
	}
}

func TestStoreAssembly(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Settings() == nil || s.Progress() == nil || s.Devices() == nil ||
		s.Playlists() == nil || s.Library() == nil {
		t.Fatal("store assembly incomplete")
	}
	dirs, files := s.ScannerCollections()
	if dirs == nil || files == nil {
		t.Fatal("scanner collections missing")
	}
	if err := s.Progress().SetFileProgress("/x", 1, 2); err != nil {
		t.Fatal(err)
	}
}
