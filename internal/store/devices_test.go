package store

import (
	"testing"
	"time"
)

func testDevices(t *testing.T) *Devices {
	t.Helper()
	db := testDB(t)
	return NewDevices(db.Collection("devices"), db.Collection("changes"))
}

func TestDevicesCRUD(t *testing.T) {
	d := testDevices(t)

	if err := d.AddDevice("keystone-1"); err != nil {
		t.Fatal(err)
	}
	dev, found, err := d.GetDevice("keystone-1")
	if err != nil || !found {
		t.Fatalf("get: %v %v", found, err)
	}
	// module 31 addDevice shape: {keystoneId, totalChangeCount: 0, needsRefresh: true, dateAdded}
	if dev.KeystoneID != "keystone-1" || dev.TotalChangeCount != 0 || !dev.NeedsRefresh || dev.DateAdded == 0 {
		t.Fatalf("device shape: %+v", dev)
	}

	all, err := d.GetAllDevices()
	if err != nil || len(all) != 1 {
		t.Fatalf("all: %v %v", all, err)
	}

	if err := d.SetDeviceNeedsRefresh("keystone-1", false); err != nil {
		t.Fatal(err)
	}
	if err := d.SetDeviceTotalChangeCount("keystone-1", 7); err != nil {
		t.Fatal(err)
	}
	dev, _, _ = d.GetDevice("keystone-1")
	if dev.NeedsRefresh || dev.TotalChangeCount != 7 {
		t.Fatalf("updated device: %+v", dev)
	}

	if err := d.RemoveDevice("keystone-1"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := d.GetDevice("keystone-1"); found {
		t.Fatal("device still present")
	}
}

func TestDeviceChangeJournal(t *testing.T) {
	d := testDevices(t)
	if err := d.AddDevice("keystone-1"); err != nil {
		t.Fatal(err)
	}
	if err := d.AddDevice("keystone-2"); err != nil {
		t.Fatal(err)
	}
	// module 31: changes only land for devices with needsRefresh == false
	if err := d.SetDeviceNeedsRefresh("keystone-1", false); err != nil {
		t.Fatal(err)
	}

	if err := d.AddMediaChange(ChangeTypeCreated, Doc{"type": "movie", "path": "/v/movie.mkv"}); err != nil {
		t.Fatal(err)
	}
	if err := d.AddMediaChange(ChangeTypeDeleted, "/v/old.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}

	// device 1 (needsRefresh=false) got both changes stamped with its id
	changes, err := d.GetDeviceChanges("keystone-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 {
		t.Fatalf("device-1 changes = %d, want 2", len(changes))
	}
	if changes[0].ChangeType != string(ChangeTypeCreated) || changes[1].ChangeType != string(ChangeTypeDeleted) {
		t.Fatalf("change types: %+v", changes)
	}
	if changes[0].KeystoneID != "keystone-1" || changes[0].DateChanged == 0 {
		t.Fatalf("stamp missing: %+v", changes[0])
	}
	if changes[0].ID == 0 || changes[1].ID == 0 {
		t.Fatalf("changes need _id")
	}

	// device 2 (needsRefresh=true) got nothing; totalChangeCount incremented per batch
	changes2, err := d.GetDeviceChanges("keystone-2")
	if err != nil || len(changes2) != 0 {
		t.Fatalf("device-2 changes: %v %v", changes2, err)
	}
	dev1, _, _ := d.GetDevice("keystone-1")
	dev2, _, _ := d.GetDevice("keystone-2")
	if dev1.TotalChangeCount != 2 {
		t.Fatalf("totalChangeCount(1) = %d, want 2", dev1.TotalChangeCount)
	}
	if dev2.TotalChangeCount != 0 {
		t.Fatalf("totalChangeCount(2) = %d, want 0", dev2.TotalChangeCount)
	}
	if n, _ := d.GetDeviceChangeCount("keystone-1"); n != 2 {
		t.Fatalf("change count = %d", n)
	}

	// clearChanges removes by _id (module 31 clearChanges)
	ids := []int64{changes[0].ID}
	if err := d.ClearChanges(ids); err != nil {
		t.Fatal(err)
	}
	changes, _ = d.GetDeviceChanges("keystone-1")
	if len(changes) != 1 || changes[0].ID != ids[0]+1 {
		t.Fatalf("after clear: %+v", changes)
	}
}

func TestDeviceJournalBuffering(t *testing.T) {
	d := testDevices(t)
	if err := d.AddDevice("k"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetDeviceNeedsRefresh("k", false); err != nil {
		t.Fatal(err)
	}
	// 50 pending changes flush immediately (module 31: Wa.length >= 50)
	for i := 0; i < 50; i++ {
		if err := d.AddMediaChange(ChangeTypeCreated, Doc{"i": float64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := d.GetDeviceChangeCount("k"); n != 50 {
		t.Fatalf("immediate flush failed: %d", n)
	}
	if dev, _, _ := d.GetDevice("k"); dev.TotalChangeCount != 50 {
		t.Fatalf("totalChangeCount = %d, want 50", dev.TotalChangeCount)
	}
	// a batch of 3 stays buffered until Flush/1s
	if err := d.AddMediaChange(ChangeTypeCreated, Doc{"i": float64(50)}); err != nil {
		t.Fatal(err)
	}
	if n, _ := d.changes.Count(Query{"keystoneId": "k"}); n != 50 {
		t.Fatalf("buffered change leaked: %d", n)
	}
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}
	if n, _ := d.GetDeviceChangeCount("k"); n != 51 {
		t.Fatalf("after flush: %d", n)
	}
}

func TestDeviceJournalSortedByDate(t *testing.T) {
	d := testDevices(t)
	if err := d.AddDevice("k"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetDeviceNeedsRefresh("k", false); err != nil {
		t.Fatal(err)
	}
	// module 31 getDeviceChanges: sort({dateChanged: 1})
	if err := d.AddMediaChange(ChangeTypeCreated, Doc{"p": "/a"}); err != nil {
		t.Fatal(err)
	}
	if err := d.AddMediaChange(ChangeTypeDeleted, "/b"); err != nil {
		t.Fatal(err)
	}
	if err := d.AddMediaChange(ChangeTypeDeletedDirectory, "/c"); err != nil {
		t.Fatal(err)
	}
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}
	changes, err := d.GetDeviceChanges("k")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{string(ChangeTypeCreated), string(ChangeTypeDeleted), string(ChangeTypeDeletedDirectory)}
	for i, c := range changes {
		if c.ChangeType != want[i] {
			t.Fatalf("order[%d] = %s, want %s", i, c.ChangeType, want[i])
		}
	}
}

func TestDeviceJournalNewChangeTypes(t *testing.T) {
	d := testDevices(t)
	if err := d.AddDevice("keystone-1"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetDeviceNeedsRefresh("keystone-1", false); err != nil {
		t.Fatal(err)
	}
	// MOVED carries a MovedDoc; MODIFIED carries the full doc (issue #38).
	if err := d.AddMediaChange(ChangeTypeMoved, MovedDoc{OldPath: "/v/a.mkv", NewPath: "/v/b.mkv"}); err != nil {
		t.Fatal(err)
	}
	if err := d.AddMediaChange(ChangeTypeModified, Doc{"type": "movie", "path": "/v/b.mkv", "title": "B"}); err != nil {
		t.Fatal(err)
	}
	changes, err := d.GetDeviceChanges("keystone-1")
	if err != nil || len(changes) != 2 {
		t.Fatalf("changes: %d %v", len(changes), err)
	}
	moved, ok := changes[0].Document.(map[string]interface{})
	if !ok || moved["oldPath"] != "/v/a.mkv" || moved["newPath"] != "/v/b.mkv" {
		t.Fatalf("MOVED doc: %v", changes[0].Document)
	}
	mod, ok := changes[1].Document.(map[string]interface{})
	if !ok || mod["path"] != "/v/b.mkv" {
		t.Fatalf("MODIFIED doc: %v", changes[1].Document)
	}
}

func TestDeviceSubscribeChangesNotifiedOnFlush(t *testing.T) {
	d := testDevices(t)
	if err := d.AddDevice("keystone-1"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetDeviceNeedsRefresh("keystone-1", false); err != nil {
		t.Fatal(err)
	}
	ch, unsub := d.SubscribeChanges("keystone-1")

	// The journal is per-device: a flush writes every batch to each synced
	// device (module 31), so any flush signals the subscriber.
	if err := d.AddMediaChange(ChangeTypeCreated, "x"); err != nil {
		t.Fatal(err)
	}
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("no notification after flush")
	}

	// Unsubscribe stops notifications.
	unsub()
	if err := d.AddMediaChange(ChangeTypeCreated, "y"); err != nil {
		t.Fatal(err)
	}
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
		t.Fatal("notified after unsubscribe")
	default:
	}
}
