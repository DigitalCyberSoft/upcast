package store

import (
	"encoding/json"
	"sync"
	"testing"
)

func testController(t *testing.T) (*PlaylistDB, *PlaylistController) {
	t.Helper()
	db := testDB(t)
	playlists := NewPlaylistDB(db.Collection("playlists"))
	pc := NewPlaylistController(playlists, NewSettings(db.Collection("settings")))
	t.Cleanup(pc.Close)
	return playlists, pc
}

// When the title that plays is taken out, the page must not go on showing it as selected.
func TestSelectedItemRemoved(t *testing.T) {
	_, pc := testController(t)
	pl, err := pc.CreatePlaylist("P")
	if err != nil {
		t.Fatal(err)
	}
	pl.Items = []Doc{{"id": "a"}, {"id": "b"}}
	if err := pc.UpdatePlaylist(pl); err != nil {
		t.Fatal(err)
	}
	pc.SetSelected("b")
	var heard []string
	pc.OnSelectedItemRemoved(func() { heard = append(heard, "removed") })
	pc.OnPlaylistUpdated(func(_ *Playlist, selected, _ string) { heard = append(heard, "selected "+selected) })
	pl.Items = pl.Items[:1]
	if err := pc.UpdatePlaylist(pl); err != nil {
		t.Fatal(err)
	}
	if len(heard) != 2 || heard[0] != "removed" || heard[1] != "selected " {
		t.Fatalf("heard %q", heard)
	}
}

func TestUpdateOfRemovedPlaylist(t *testing.T) {
	playlists, pc := testController(t)
	pl, err := pc.CreatePlaylist("P")
	if err != nil {
		t.Fatal(err)
	}
	if err := playlists.RemovePlaylistById(pl.ID); err != nil {
		t.Fatal(err)
	}
	if err := pc.UpdatePlaylist(pl); err == nil {
		t.Fatal("titles added to a playlist that is gone, and no error")
	}
}

// Two sessions share the playlists, and what one has sent out the other must not write to.
func TestPlaylistSharedBySessions(t *testing.T) {
	playlists, a := testController(t)
	b := NewPlaylistController(playlists, a.settings)
	defer b.Close()
	pl, _, _ := a.Current()
	if err := a.UpdatePlaylist(&Playlist{ID: pl.ID, Name: "P", Items: []Doc{{"id": "a", "path": "/a"}}}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, pc := range []*PlaylistController{a, b} {
		wg.Go(func() {
			for range 200 {
				pc.InitializePlaylist()
			}
		})
		wg.Go(func() {
			for range 200 {
				open, _, _ := pc.Current()
				if _, err := json.Marshal(open); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
}
