package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// playlistOf opens a playlist of three copies of a film, with the first one playing.
func playlistOf(t *testing.T, mode string) *DesktopSession {
	t.Helper()
	mgr, st := newAutoSubManager(t, false)
	ds := mgr.headless
	film, err := os.ReadFile("testdata/sample.mp4")
	if err != nil {
		t.Fatal(err)
	}
	pl, err := ds.pl.CreatePlaylist("three")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	next := *pl
	next.Items = nil
	for _, id := range []string{"a", "b", "c"} {
		path := filepath.Join(dir, id+".mp4")
		if err := os.WriteFile(path, film, 0o644); err != nil {
			t.Fatal(err)
		}
		next.Items = append(next.Items, store.Doc{"id": id, "path": path, "title": id})
	}
	if err := ds.pl.UpdatePlaylist(&next); err != nil {
		t.Fatal(err)
	}
	if err := ds.pl.ChangeRepeatMode(mode); err != nil {
		t.Fatal(err)
	}
	ds.pl.SetSelected("a")
	_ = st
	return ds
}

// TestPlaylistGoesThroughAllItems: each time a title ends, the one after it plays, and after the last
// one nothing or the first again, by the repeat mode.
func TestPlaylistGoesThroughAllItems(t *testing.T) {
	for mode, want := range map[string][]string{
		"off": {"b", "c", ""},
		"on":  {"b", "c", "a"},
		"one": {"a", "a", "a"},
	} {
		t.Run(mode, func(t *testing.T) {
			ds := playlistOf(t, mode)
			for i, id := range want {
				item, _ := ds.pl.GetCurrentItem()
				ds.onMediaComplete(item.GetString("path"))
				_, selected, _ := ds.pl.Current()
				if selected != id {
					t.Fatalf("title %d: %q is selected, want %q", i+2, selected, id)
				}
				if id == "" {
					continue
				}
				if got := filepath.Base(ds.pc.Status().Path); got != id+".mp4" {
					t.Fatalf("title %d: %s plays, want %s.mp4", i+2, got, id)
				}
			}
			ds.pc.UnloadMedia(nil)
		})
	}
}
