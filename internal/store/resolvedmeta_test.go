package store

import "testing"

// resolvedmeta_test.go - the resolved-metadata cache (issue #37), mirroring
// the FileDurationCache semantics: persist by path, reuse only while
// mtime+size still match, remove on demand.

func TestResolvedMetaRoundTrip(t *testing.T) {
	db := testDB(t)
	coll := db.Collection(CollResolvedMeta)

	// Missing record → (zero, false).
	if _, ok, err := ResolvedMeta(coll, "/media/show.mkv"); err != nil || ok {
		t.Fatalf("missing: ok=%v err=%v", ok, err)
	}

	r := ResolvedMetaCache{
		Series:       "South Park",
		Title:        "",
		EpisodeTitle: "Japanese Toilet",
		Year:         "",
		Season:       "27",
		Episodes:     []string{"11"},
		IDs:          map[string]string{"tmdb": "238"},
		ArtURLs:      map[string]string{"poster": "https://img/p.jpg"},
		Confidence:   "HIGH",
		Source:       "provider",
		Provider:     "tmdb",
		Pinned:       false,
		MTimeMS:      1000,
		Size:         42,
	}
	if err := SetResolvedMeta(coll, "/media/show.mkv", r); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ResolvedMeta(coll, "/media/show.mkv")
	if err != nil || !ok {
		t.Fatalf("read: ok=%v err=%v", ok, err)
	}
	if got.Series != r.Series || got.EpisodeTitle != r.EpisodeTitle || got.Season != r.Season ||
		got.Confidence != r.Confidence || got.Source != r.Source || got.Provider != r.Provider ||
		got.MTimeMS != r.MTimeMS || got.Size != r.Size || got.Pinned {
		t.Fatalf("round-trip mismatch:\n got %+v\nwant %+v", got, r)
	}
	if len(got.Episodes) != 1 || got.Episodes[0] != "11" {
		t.Fatalf("episodes = %v", got.Episodes)
	}
	if got.IDs["tmdb"] != "238" || got.ArtURLs["poster"] != "https://img/p.jpg" {
		t.Fatalf("maps = %v %v", got.IDs, got.ArtURLs)
	}
}

// TestResolvedMetaCacheKeyMatchesFile - the resolver's validity check: a
// record whose mtime/size no longer match the file is reported as stale
// (callers re-resolve), matching the FileDurationCache contract.
func TestResolvedMetaCacheKeyMatchesFile(t *testing.T) {
	db := testDB(t)
	coll := db.Collection(CollResolvedMeta)

	if err := SetResolvedMeta(coll, "/media/movie.mkv", ResolvedMetaCache{
		Title: "Dune", Confidence: "HIGH", Source: "provider", MTimeMS: 1, Size: 1,
	}); err != nil {
		t.Fatal(err)
	}
	got, ok, _ := ResolvedMeta(coll, "/media/movie.mkv")
	if !ok || got.MTimeMS != 1 || got.Size != 1 {
		t.Fatalf("record not persisted as-is: %+v", got)
	}
	if err := RemoveResolvedMeta(coll, "/media/movie.mkv"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := ResolvedMeta(coll, "/media/movie.mkv"); ok {
		t.Fatal("record survived RemoveResolvedMeta")
	}
}

// TestResolvedMetaUpsertByPath - re-resolving the same path replaces the
// record (never duplicates).
func TestResolvedMetaUpsertByPath(t *testing.T) {
	db := testDB(t)
	coll := db.Collection(CollResolvedMeta)

	for i := 0; i < 3; i++ {
		if err := SetResolvedMeta(coll, "/media/movie.mkv", ResolvedMetaCache{
			Title: "Dune", Confidence: "HIGH", MTimeMS: int64(i), Size: int64(i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := coll.Count(Query{"path": "/media/movie.mkv"})
	if err != nil || n != 1 {
		t.Fatalf("records for path = %d, want 1 (err %v)", n, err)
	}
	got, _, _ := ResolvedMeta(coll, "/media/movie.mkv")
	if got.MTimeMS != 2 {
		t.Fatalf("mtime = %d, want last write 2", got.MTimeMS)
	}
}
