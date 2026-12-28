package store

import (
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

func testLibrary(t *testing.T) *Library {
	t.Helper()
	db := testDB(t)
	return NewLibrary(
		db.Collection("episodes"),
		db.Collection("movies"),
		db.Collection("subtitles"),
		db.Collection("library_hidden"),
	)
}

func TestLibraryCRUD(t *testing.T) {
	l := testLibrary(t)
	movie := Doc{"type": "movie", "path": "/v/m.mkv", "title": "M"}
	show := Doc{"type": "show", "path": "/v/s.mkv", "series": "S", "normalizedName": "s"}
	sub := Doc{"type": "subtitle", "path": "/v/s.srt"}
	if err := l.AddMovie(movie); err != nil {
		t.Fatal(err)
	}
	if err := l.AddShow(show); err != nil {
		t.Fatal(err)
	}
	if err := l.AddSubtitle(sub); err != nil {
		t.Fatal(err)
	}
	// getLibraryList: movies + episodes concatenated (module 43)
	list, err := l.GetLibraryList()
	if err != nil || len(list) != 2 {
		t.Fatalf("library list: %d %v", len(list), err)
	}
	// hideByPath marks episode and movie docs only (module 43)
	if err := l.HideByPath("/v/m.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := l.HideByPath("/v/s.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := l.HideByPath("/v/s.srt"); err != nil {
		t.Fatal(err)
	}
	// removeByPath removes from all three
	if err := l.RemoveByPath("/v/s.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := l.RemoveByPath("/v/s.srt"); err != nil {
		t.Fatal(err)
	}
	list, _ = l.GetLibraryList()
	if len(list) != 1 || list[0].GetString("path") != "/v/m.mkv" {
		t.Fatalf("after remove: %+v", list)
	}
}

func TestLibraryGetRecentDownloads(t *testing.T) {
	l := testLibrary(t)
	now := time.Now().UnixMilli()
	for i := 0; i < 8; i++ {
		doc := Doc{
			"type":         "movie",
			"path":         "/v/r" + string(rune('a'+i)) + ".mkv",
			"dateModified": now - int64(8-i)*60*1000, // minutes apart
			"hidden":       false,
		}
		if i == 3 {
			doc["hidden"] = true
		}
		if err := l.AddMovie(doc); err != nil {
			t.Fatal(err)
		}
	}
	// module 43: 30-day window, dateModified desc, merged, slice 5
	recent, err := l.GetRecentDownloads()
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 5 {
		t.Fatalf("recent downloads = %d, want 5", len(recent))
	}
	if recent[0].GetString("path") != "/v/rh.mkv" {
		t.Fatalf("first: %v", recent[0].GetString("path"))
	}
	for _, r := range recent {
		if r.GetBool("hidden") {
			t.Fatalf("hidden doc in recent: %v", r)
		}
	}
	// old docs (older than 30 days) excluded
	old := Doc{"type": "movie", "path": "/v/old.mkv", "dateModified": now - 40*24*3600*1000, "hidden": false}
	if err := l.AddMovie(old); err != nil {
		t.Fatal(err)
	}
	recent, _ = l.GetRecentDownloads()
	for _, r := range recent {
		if r.GetString("path") == "/v/old.mkv" {
			t.Fatal("old doc included")
		}
	}
}

func TestLibraryGetNextEpisode(t *testing.T) {
	l := testLibrary(t)
	eps := []Doc{
		{"type": "show", "path": "/v/s01e01.mkv", "normalizedName": "breakingbad", "season": "01", "episodes": []interface{}{"01"}},
		{"type": "show", "path": "/v/s01e02.mkv", "normalizedName": "breakingbad", "season": "01", "episodes": []interface{}{"02"}},
		{"type": "show", "path": "/v/s02e01.mkv", "normalizedName": "breakingbad", "season": "02", "episodes": []interface{}{"01"}},
		{"type": "show", "path": "/v/s02e01.mkv", "normalizedName": "other", "season": "01", "episodes": []interface{}{"01"}},
	}
	// note: the duplicate path doc would be inserted twice; use distinct paths
	eps[3]["path"] = "/v/other01.mkv"
	for _, e := range eps {
		if err := l.AddShow(e); err != nil {
			t.Fatal(err)
		}
	}
	next, found, err := l.GetNextEpisodeByPath("/v/s01e01.mkv")
	if err != nil || !found {
		t.Fatalf("next: %v %v", found, err)
	}
	if next.GetString("path") != "/v/s01e02.mkv" {
		t.Fatalf("next path = %v", next.GetString("path"))
	}
	// season boundary: after s01e02 comes s02e01 (season string sort)
	next, found, _ = l.GetNextEpisodeByPath("/v/s01e02.mkv")
	if !found || next.GetString("path") != "/v/s02e01.mkv" {
		t.Fatalf("season boundary: %v %v", next, found)
	}
	// last episode has no next
	if _, found, _ = l.GetNextEpisodeByPath("/v/s02e01.mkv"); found {
		t.Fatal("last episode should have no next")
	}
	// unknown path
	if _, found, _ = l.GetNextEpisodeByPath("/v/nope.mkv"); found {
		t.Fatal("unknown path found")
	}
}

// TestLibraryGetNextEpisodeNumericOrdering pins the bug-#2 fix: the scraper
// stores season/episode tokens UNPADDED, so ordering must be numeric. A plain
// string sort put E10 right after E01 ("10" < "2") and mis-ordered seasons >= 10.
func TestLibraryGetNextEpisodeNumericOrdering(t *testing.T) {
	l := testLibrary(t)
	// A 12-episode season 1 and a 2-episode season 10, all stored unpadded.
	var eps []Doc
	for i := 1; i <= 12; i++ {
		eps = append(eps, Doc{
			"type": "show", "path": "/v/s1e" + strconv.Itoa(i) + ".mkv",
			"normalizedName": "show", "season": "1",
			"episodes": []interface{}{strconv.Itoa(i)},
		})
	}
	eps = append(eps,
		Doc{"type": "show", "path": "/v/s10e1.mkv", "normalizedName": "show", "season": "10", "episodes": []interface{}{"1"}},
		Doc{"type": "show", "path": "/v/s10e2.mkv", "normalizedName": "show", "season": "10", "episodes": []interface{}{"2"}},
	)
	for _, e := range eps {
		if err := l.AddShow(e); err != nil {
			t.Fatal(err)
		}
	}

	// After E01 the next episode must be E02, NOT E10.
	next, found, err := l.GetNextEpisodeByPath("/v/s1e1.mkv")
	if err != nil || !found {
		t.Fatalf("next after s1e1: found=%v err=%v", found, err)
	}
	if next.GetString("path") != "/v/s1e2.mkv" {
		t.Fatalf("after E01 next = %q, want /v/s1e2.mkv (string sort would give E10)", next.GetString("path"))
	}

	// E09 -> E10 (both single next steps must be numeric).
	next, found, _ = l.GetNextEpisodeByPath("/v/s1e9.mkv")
	if !found || next.GetString("path") != "/v/s1e10.mkv" {
		t.Fatalf("after E09 next = %v (found=%v), want /v/s1e10.mkv", next, found)
	}

	// Last episode of season 1 (E12) rolls into season 10's first episode
	// (season >= 10 must sort after season 1, not before season 2).
	next, found, _ = l.GetNextEpisodeByPath("/v/s1e12.mkv")
	if !found || next.GetString("path") != "/v/s10e1.mkv" {
		t.Fatalf("after S01E12 next = %v (found=%v), want /v/s10e1.mkv", next, found)
	}

	// Last episode overall has no next.
	if _, found, _ = l.GetNextEpisodeByPath("/v/s10e2.mkv"); found {
		t.Fatal("last episode (S10E02) must have no next")
	}
}

func TestLibrarySubtitles(t *testing.T) {
	l := testLibrary(t)
	// Paths use forward slashes here; FromSlash makes them the OS separator so
	// GetSubtitlesInFolder's separator-based regex matches on Windows too.
	sl := filepath.FromSlash
	subs := []string{
		sl("/v/Show.S01E01.english.srt"),
		sl("/v/Show.S01E01.srt"),
		sl("/v/subs/inception.srt"),
		sl("/v/Movie.2020.english.srt"),
	}
	for _, s := range subs {
		if err := l.AddSubtitle(Doc{"type": "subtitle", "path": s}); err != nil {
			t.Fatal(err)
		}
	}
	// getSubtitlesByFilename: stem contains-match, case-insensitive
	paths, err := l.GetSubtitlesByFilename("Show.S01E01.srt")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 {
		t.Fatalf("by filename: %v", paths)
	}
	// getSubtitlesInFolder: only direct children of the folder
	paths, err = l.GetSubtitlesInFolder(sl("/v"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 3 {
		t.Fatalf("in folder: %v", paths)
	}
	paths, _ = l.GetSubtitlesInFolder(sl("/v/subs"))
	if len(paths) != 1 || paths[0] != sl("/v/subs/inception.srt") {
		t.Fatalf("subs folder: %v", paths)
	}
}

// TestLibraryHideList covers the durable hide list (issue 34): Hide upserts
// the entry AND removes the live doc, IsHidden matches by exact path and by
// the basename+size signature, Unhide clears the entry, ListHidden lists
// entries newest-first, and GetLibraryList excludes hidden paths.
func TestLibraryHideList(t *testing.T) {
	l := testLibrary(t)
	for i, p := range []string{"/v/a.mkv", "/v/b.mkv", "/v/c.mkv"} {
		if err := l.AddMovie(Doc{"type": "movie", "path": p, "dateModified": int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Hide("/v/a.mkv", 1234); err != nil {
		t.Fatal(err)
	}
	// Hide removed the live doc (getLibraryList excludes it directly).
	list, err := l.GetLibraryList()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("library list after hide: %d, want 2", len(list))
	}
	for _, d := range list {
		if d.GetString("path") == "/v/a.mkv" {
			t.Fatalf("hidden doc still in library list: %v", d)
		}
	}
	// IsHidden: exact path wins; the signature matches the same basename+size
	// after a move/rename; other sizes or basenames do not.
	if !l.IsHidden("/v/a.mkv", 0) || !l.IsHidden("/v/a.mkv", 1234) {
		t.Fatal("exact path not hidden")
	}
	if !l.IsHidden("/v/moved/a.mkv", 1234) {
		t.Fatal("basename+size signature should match a moved file")
	}
	if l.IsHidden("/v/moved/a.mkv", 9999) {
		t.Fatal("signature must not match a different size")
	}
	if l.IsHidden("/v/b.mkv", 1234) {
		t.Fatal("unhidden file reported hidden")
	}
	// Re-hiding the same path upserts (no duplicate entries).
	if err := l.Hide("/v/a.mkv", 1234); err != nil {
		t.Fatal(err)
	}
	hidden, err := l.ListHidden()
	if err != nil {
		t.Fatal(err)
	}
	if len(hidden) != 1 || hidden[0].Path != "/v/a.mkv" || hidden[0].Size != 1234 || hidden[0].Basename != "a.mkv" {
		t.Fatalf("hidden list: %+v", hidden)
	}
	if hidden[0].DateHidden == 0 {
		t.Fatal("dateHidden not set")
	}
	// Unhide clears the entry; the (removed) doc is not resurrected.
	if err := l.Unhide("/v/a.mkv"); err != nil {
		t.Fatal(err)
	}
	if l.IsHidden("/v/a.mkv", 1234) {
		t.Fatal("still hidden after unhide")
	}
	if n, _ := l.hidden.CountAll(); n != 0 {
		t.Fatalf("hidden collection not empty: %d", n)
	}
}

// TestLibraryHideSignatureCaseFold locks the case-sensitivity rule: the
// basename leg folds case on Windows/macOS (case-insensitive filesystems)
// and is exact on Linux. The store has no OS dependency, so both are
// exercised through the fold parameter directly.
func TestLibraryHideSignatureCaseFold(t *testing.T) {
	l := testLibrary(t)
	if err := l.Hide("/v/Movie.MKV", 42); err != nil {
		t.Fatal(err)
	}
	// Case differs but same bytes otherwise.
	if !baseEqual("movie.mkv", "Movie.MKV", true) {
		t.Fatal("folded compare should match")
	}
	if baseEqual("movie.mkv", "Movie.MKV", false) {
		t.Fatal("exact compare should not match")
	}
	// Linux behavior: a different-case basename must NOT match (IsHidden
	// derives fold from GOOS, so construct the expectation from the rule).
	if runtime.GOOS == "linux" && l.IsHidden("/v/moved/movie.mkv", 42) {
		t.Fatal("case-insensitive signature match on a case-sensitive OS")
	}
	if runtime.GOOS != "linux" && !l.IsHidden("/v/moved/movie.mkv", 42) {
		t.Fatal("case-insensitive signature match expected on this OS")
	}
}

func TestLibraryMoveByPath(t *testing.T) {
	l := testLibrary(t)
	doc := Doc{"type": "movie", "path": "/v/m.mkv", "title": "M", "hidden": true, "dateAdded": 1234, "dateModified": 99}
	if err := l.AddMovie(doc); err != nil {
		t.Fatal(err)
	}
	moved, ok, err := l.MoveByPath("/v/m.mkv", "/v/m2.mkv", Doc{"type": "movie", "path": "/v/m2.mkv", "title": "M2", "dateAdded": 0})
	if err != nil || !ok {
		t.Fatalf("move: %v %v", ok, err)
	}
	// re-keyed with fresh scraper fields; hidden + dateAdded survive.
	if moved.GetString("path") != "/v/m2.mkv" || moved.GetString("title") != "M2" ||
		!moved.GetBool("hidden") || moved.GetInt64("dateAdded") != 1234 {
		t.Fatalf("moved doc: %v", moved)
	}
	if _, ok := l.movies.FindOne(Query{"path": "/v/m.mkv"}); ok != nil {
		t.Fatalf("old path still present")
	}
	// unknown old path reports ok=false (the caller falls back to a plain add).
	if _, ok, err := l.MoveByPath("/nope.mkv", "/x.mkv", doc); err != nil || ok {
		t.Fatalf("move of unknown path: %v %v", ok, err)
	}
}

func TestLibraryUpdateByPath(t *testing.T) {
	l := testLibrary(t)
	doc := Doc{"type": "show", "path": "/v/s.mkv", "series": "Old", "season": "1", "hidden": true, "dateAdded": 42}
	if err := l.AddShow(doc); err != nil {
		t.Fatal(err)
	}
	fresh := Doc{"type": "show", "path": "/v/s.mkv", "series": "New", "season": "1"}
	if err := l.UpdateByPath("/v/s.mkv", fresh); err != nil {
		t.Fatal(err)
	}
	list, _ := l.GetLibraryList()
	if len(list) != 1 {
		t.Fatalf("list: %d", len(list))
	}
	u := list[0]
	if u.GetString("series") != "New" || !u.GetBool("hidden") || u.GetInt64("dateAdded") != 42 {
		t.Fatalf("updated doc: %v", u)
	}
	// Unknown path falls back to inserting the fresh doc.
	if err := l.UpdateByPath("/v/other.mkv", Doc{"type": "movie", "path": "/v/other.mkv", "title": "O"}); err != nil {
		t.Fatal(err)
	}
	list, _ = l.GetLibraryList()
	if len(list) != 2 {
		t.Fatalf("list after insert fallback: %d", len(list))
	}
}
