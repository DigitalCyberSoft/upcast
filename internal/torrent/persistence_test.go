//go:build torrent

package torrent

import (
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// TestPersistenceReloadOffline is the milestone-2 proof: a torrent added to
// one manager is persisted to the bbolt store and RE-ADDED by a second manager
// booting against the same store + downloads dir - cross-restart survival, with
// no network, no peers, no download. It also proves Remove drops the record so
// a removed item does not come back on the next boot.
func TestPersistenceReloadOffline(t *testing.T) {
	torrentBytes, _ := fixtureTorrent(t, "persist.bin", 256<<10)

	// One persistence store + one managed downloads dir shared across the two
	// manager "boots" (the store is owned by the session layer, not the
	// manager, so it stays open across a restart).
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	persist := NewStore(st.Collection(store.CollTorrents))

	downloads := t.TempDir()
	cfg := testCfg(t, func(c *config.Config) { c.TorrentDownloadsDir = downloads })

	// Boot 1: add a .torrent, confirm it is persisted with its metainfo.
	mgr1, err := New(cfg, persist)
	if err != nil {
		t.Fatal(err)
	}
	it, err := mgr1.AddTorrentFile("persist.torrent", torrentBytes)
	if err != nil {
		t.Fatal(err)
	}
	id := it.ID
	recs, err := persist.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("persisted records = %d, want 1", len(recs))
	}
	if recs[0].InfoHash != id {
		t.Fatalf("persisted infohash = %q, want %q", recs[0].InfoHash, id)
	}
	if recs[0].MetainfoB64 == "" {
		t.Fatalf("persisted record has no metainfo (fast-resume needs it)")
	}
	if recs[0].Name != "persist.bin" {
		t.Fatalf("persisted name = %q, want %q", recs[0].Name, "persist.bin")
	}
	mgr1.Close()

	// Boot 2: a fresh manager against the same store re-adds the torrent on
	// boot (reload), so List() reflects it with no re-add call.
	mgr2, err := New(cfg, persist)
	if err != nil {
		t.Fatal(err)
	}
	items := mgr2.List()
	if len(items) != 1 {
		t.Fatalf("after reload: List() = %d items, want 1", len(items))
	}
	if items[0].InfoHash != id {
		t.Fatalf("reloaded infohash = %q, want %q", items[0].InfoHash, id)
	}
	if items[0].Name != "persist.bin" {
		t.Fatalf("reloaded name = %q, want %q (metainfo should resume without peers)", items[0].Name, "persist.bin")
	}

	// Remove drops the persisted record.
	if err := mgr2.Remove(id, false); err != nil {
		t.Fatal(err)
	}
	recs, err = persist.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 0 {
		t.Fatalf("persisted records after Remove = %d, want 0", len(recs))
	}
	mgr2.Close()

	// Boot 3: the removed item does not come back.
	mgr3, err := New(cfg, persist)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr3.Close()
	if n := len(mgr3.List()); n != 0 {
		t.Fatalf("after removing then rebooting: List() = %d items, want 0", n)
	}
}
