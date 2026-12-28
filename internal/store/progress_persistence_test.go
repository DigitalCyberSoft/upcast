package store

// progress_persistence_test.go - T2 feature test (check-off #1c): last
// playback position survives a full store close + reopen on the same data dir
// (bbolt persistence, the server-restart scenario).

import (
	"testing"
	"time"
)

func TestProgressPersistenceAcrossReopen(t *testing.T) {
	dir := t.TempDir()

	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	path := "/mnt/media/My Movie (2024).mkv"
	if err := st.Progress().SetFileProgress(path, 42.5, 600); err != nil {
		t.Fatalf("set: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Simulate a server restart: reopen the same data dir.
	st2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	p, d, err := st2.Progress().GetFileProgress(path)
	if err != nil {
		t.Fatalf("get after reopen: %v", err)
	}
	if p != 42.5 || d != 600 {
		t.Fatalf("progress after reopen = (%v, %v), want (42.5, 600)", p, d)
	}

	// A second record also survives (upsert path). Sleep between sets so
	// lastWatched timestamps differ (millisecond resolution).
	time.Sleep(2 * time.Millisecond)
	if err := st2.Progress().SetFileProgress("/mnt/media/B.mkv", 10, 100); err != nil {
		t.Fatalf("set 2: %v", err)
	}
	st2.Close()

	st3, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen 2: %v", err)
	}
	defer st3.Close()
	items, err := st3.Progress().GetRecentlyWatched(5)
	if err != nil {
		t.Fatalf("recently watched after reopen: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("recently watched after reopen = %d, want 2", len(items))
	}
	// Newest first: B.mkv was set last.
	if items[0].Path != "/mnt/media/B.mkv" || items[1].Path != path {
		t.Fatalf("recently watched order after reopen = %v", items)
	}
}

func TestProgressMovePath(t *testing.T) {
	db := testDB(t)
	p := NewProgress(db.Collection("progress"))
	if err := p.SetFileProgress("/v/a.mkv", 100, 300); err != nil {
		t.Fatal(err)
	}
	if err := p.MovePath("/v/a.mkv", "/v/b.mkv"); err != nil {
		t.Fatal(err)
	}
	progress, duration, err := p.GetFileProgress("/v/b.mkv")
	if err != nil || progress != 100 || duration != 300 {
		t.Fatalf("moved progress: %v %v %v", progress, duration, err)
	}
	if progress, _, _ := p.GetFileProgress("/v/a.mkv"); progress != 0 {
		t.Fatalf("old path still has progress: %v", progress)
	}
}
