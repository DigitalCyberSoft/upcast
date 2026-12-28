package store

import (
	"math"
	"testing"
)

func followedJournal(t *testing.T) *Devices {
	t.Helper()
	d := testDevices(t)
	if err := d.AddDevice("k"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetDeviceNeedsRefresh("k", false); err != nil {
		t.Fatal(err)
	}
	return d
}

// A change in the last second before the server stops was lost, and the device never heard of it.
func TestJournalCloseWritesPending(t *testing.T) {
	d := followedJournal(t)
	if err := d.AddMediaChange(ChangeTypeDeleted, "/v/a.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := d.changes.CountAll(); err != nil || n != 1 {
		t.Fatalf("%d changes written, want 1 (%v)", n, err)
	}
	if err := d.AddMediaChange(ChangeTypeDeleted, "/v/b.mkv"); err == nil {
		t.Fatal("a change after Close is lost, and no error")
	}
}

func TestJournalKeepsPendingAfterError(t *testing.T) {
	d := followedJournal(t)
	if err := d.AddMediaChange(ChangeTypeCreated, math.NaN()); err == nil {
		t.Fatal("a document that cannot be written was taken")
	}
	if err := d.AddMediaChange(ChangeTypeDeleted, "/v/a.mkv"); err != nil {
		t.Fatal(err)
	}
	d.c.db.Close()
	if err := d.Flush(); err == nil {
		t.Fatal("nothing can be written, and no error")
	}
	if len(d.pending) != 1 {
		t.Fatalf("%d changes pending, want 1", len(d.pending))
	}
}

// Keys sort as text in the database, so "10" comes before "9" there.
func TestJournalOrderWithinAMillisecond(t *testing.T) {
	d := followedJournal(t)
	for i := range 12 {
		if err := d.AddChange(DeviceChange{ChangeType: "CREATED", DateChanged: 1, Document: i}); err != nil {
			t.Fatal(err)
		}
	}
	changes, err := d.GetDeviceChanges("k")
	if err != nil || len(changes) != 12 {
		t.Fatalf("%d changes, %v", len(changes), err)
	}
	for i, c := range changes {
		if c.Document != float64(i) {
			t.Fatalf("change %d is %v", i, c.Document)
		}
	}
}
