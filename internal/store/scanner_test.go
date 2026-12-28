package store

import "testing"

func TestDirMinDuration(t *testing.T) {
	db := testDB(t)
	dirs := db.Collection(CollFSScanDirs)

	// No root record at path → (0, false).
	if sec, ok, err := DirMinDuration(dirs, "/media/shows"); err != nil || ok || sec != 0 {
		t.Fatalf("missing root: sec=%d ok=%v err=%v", sec, ok, err)
	}

	// A root record without an explicit minDuration reports the default (900),
	// so libraries that predate the feature keep the 15-minute default.
	if _, err := dirs.Insert(Doc{"path": "/media/shows", "isRootDirectory": true, "priority": 3}); err != nil {
		t.Fatal(err)
	}
	if sec, ok, err := DirMinDuration(dirs, "/media/shows"); err != nil || !ok || sec != DefaultMinDuration {
		t.Fatalf("default: sec=%d ok=%v err=%v, want %d", sec, ok, err, DefaultMinDuration)
	}

	// SetDirMinDuration round-trips, including 0 ("no minimum").
	if updated, err := SetDirMinDuration(dirs, "/media/shows", 600); err != nil || !updated {
		t.Fatalf("set 600: updated=%v err=%v", updated, err)
	}
	if sec, ok, _ := DirMinDuration(dirs, "/media/shows"); !ok || sec != 600 {
		t.Fatalf("after set 600: sec=%d ok=%v", sec, ok)
	}
	if _, err := SetDirMinDuration(dirs, "/media/shows", 0); err != nil {
		t.Fatal(err)
	}
	if sec, ok, _ := DirMinDuration(dirs, "/media/shows"); !ok || sec != 0 {
		t.Fatalf("after set 0 (explicit no-minimum): sec=%d ok=%v", sec, ok)
	}

	// A negative value is clamped to 0.
	if _, err := SetDirMinDuration(dirs, "/media/shows", -5); err != nil {
		t.Fatal(err)
	}
	if sec, _, _ := DirMinDuration(dirs, "/media/shows"); sec != 0 {
		t.Fatalf("negative clamp: sec=%d, want 0", sec)
	}

	// Updating an unknown root reports updated=false.
	if updated, err := SetDirMinDuration(dirs, "/nope", 900); err != nil || updated {
		t.Fatalf("set unknown: updated=%v err=%v", updated, err)
	}
}

func TestFileDurationCache(t *testing.T) {
	db := testDB(t)
	files := db.Collection(CollFSScanFiles)

	// Caching into a file that is not tracked yet is a no-op.
	if updated, err := SetFileDuration(files, "/media/a.mkv", 1200, 111, 222); err != nil || updated {
		t.Fatalf("set untracked: updated=%v err=%v", updated, err)
	}

	// A tracked file with no cached duration reports OK=false.
	if _, err := files.Insert(Doc{"parentPath": "/media/", "path": "/media/a.mkv"}); err != nil {
		t.Fatal(err)
	}
	if c, err := FileDuration(files, "/media/a.mkv"); err != nil || c.OK {
		t.Fatalf("uncached: %+v err=%v", c, err)
	}

	// Cache and read back the probed duration + mtime/size.
	if updated, err := SetFileDuration(files, "/media/a.mkv", 1234.5, 1700000000000, 4096); err != nil || !updated {
		t.Fatalf("cache: updated=%v err=%v", updated, err)
	}
	c, err := FileDuration(files, "/media/a.mkv")
	if err != nil || !c.OK || c.Duration != 1234.5 || c.MTimeMS != 1700000000000 || c.Size != 4096 {
		t.Fatalf("cached read: %+v err=%v", c, err)
	}

	// The file record's identity fields survive the $set update.
	doc, _ := files.FindOne(Query{"path": "/media/a.mkv"})
	if doc.GetString("parentPath") != "/media/" {
		t.Fatalf("parentPath lost: %v", doc)
	}
}
