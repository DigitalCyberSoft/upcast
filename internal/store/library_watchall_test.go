package store

// library_watchall_test.go - unit coverage for the "Watch All" close-out
// fixes: the authoritative start-episode resolver (GetFirstUnwatchedEpisode,
// which must see ALL progress rows - never the 5-row recent list) and the
// season-boundary guard (GetNextEpisodeByPathWithinSeason, which stops a
// season-scoped chain at the finale instead of advancing into the next
// season).

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// watchAllSeries adds a two-season series (S1E1..S1E3, S2E1..S2E3) with
// realistic paths and unpadded season/episode tokens, as the scraper stores
// them; returns the paths keyed "s1e1".."s2e3".
func watchAllSeries(t *testing.T, l *Library) map[string]string {
	t.Helper()
	paths := map[string]string{}
	for _, se := range []struct{ s, e string }{
		{"1", "1"}, {"1", "2"}, {"1", "3"},
		{"2", "1"}, {"2", "2"}, {"2", "3"},
	} {
		key := "s" + se.s + "e" + se.e
		p := filepath.FromSlash("/lib/Show/Season " + se.s + "/Show.S0" + se.s + "E0" + se.e + ".mkv")
		paths[key] = p
		if err := l.AddShow(Doc{
			"type": "show", "path": p, "normalizedName": "show",
			"season": se.s, "episodes": []interface{}{se.e},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return paths
}

// assertFirstUnwatched resolves the series and checks the start path.
func assertFirstUnwatched(t *testing.T, l *Library, p *Progress, season, want string) {
	t.Helper()
	doc, found, err := l.GetFirstUnwatchedEpisode(p, "show", season)
	if err != nil || !found {
		t.Fatalf("GetFirstUnwatchedEpisode(season=%q): found=%v err=%v", season, found, err)
	}
	if got := doc.GetString("path"); got != want {
		t.Fatalf("first unwatched (season=%q) = %q, want %q", season, got, want)
	}
}

// TestGetFirstUnwatchedEpisode_SeesAllProgressRows pins Gap A: the resolver
// must be driven by the FULL progress store, not the 5-row recent-watched
// list. Here the first FIVE episodes of a six-episode series are finished -
// the recent list would report nothing useful for episodes 6+ (or, with
// other titles watched more recently, nothing at all), and Watch All would
// silently restart at episode 1. Per-path progress (unbounded) must find
// episode 6.
func TestGetFirstUnwatchedEpisode_SeesAllProgressRows(t *testing.T) {
	l := testLibrary(t)
	p := NewProgress(testDB(t).Collection("progress"))
	paths := watchAllSeries(t, l)

	// S1E1..S1E3 + S2E1..S2E2 fully watched; S2E3 untouched.
	for _, key := range []string{"s1e1", "s1e2", "s1e3", "s2e1", "s2e2"} {
		if err := p.SetFileProgress(paths[key], 1800, 1800); err != nil {
			t.Fatal(err)
		}
	}
	assertFirstUnwatched(t, l, p, "", paths["s2e3"])
}

// TestGetFirstUnwatchedEpisode_NoProgressStartsAtEpisode1: a series with no
// progress records starts at the first episode.
func TestGetFirstUnwatchedEpisode_NoProgressStartsAtEpisode1(t *testing.T) {
	l := testLibrary(t)
	p := NewProgress(testDB(t).Collection("progress"))
	paths := watchAllSeries(t, l)
	assertFirstUnwatched(t, l, p, "", paths["s1e1"])
}

// TestGetFirstUnwatchedEpisode_AllWatchedRestarts: when every episode is
// "basically finished" Watch All restarts from the first episode.
func TestGetFirstUnwatchedEpisode_AllWatchedRestarts(t *testing.T) {
	l := testLibrary(t)
	p := NewProgress(testDB(t).Collection("progress"))
	paths := watchAllSeries(t, l)
	for _, key := range []string{"s1e1", "s1e2", "s1e3", "s2e1", "s2e2", "s2e3"} {
		if err := p.SetFileProgress(paths[key], 3600, 3600); err != nil {
			t.Fatal(err)
		}
	}
	assertFirstUnwatched(t, l, p, "", paths["s1e1"])
}

// TestGetFirstUnwatchedEpisode_PartialProgressResumes: an episode whose
// progress is mid-file (not finished) is the resume point; the shared watched
// rule (watched.Finished: 90% in, the credits) counts as watched.
func TestGetFirstUnwatchedEpisode_PartialProgressResumes(t *testing.T) {
	l := testLibrary(t)
	p := NewProgress(testDB(t).Collection("progress"))
	paths := watchAllSeries(t, l)
	for _, key := range []string{"s1e1", "s1e2", "s1e3"} {
		if err := p.SetFileProgress(paths[key], 1800, 1800); err != nil {
			t.Fatal(err)
		}
	}
	// S2E1 watched to 50% - the chain resumes there, not at S2E2.
	if err := p.SetFileProgress(paths["s2e1"], 900, 1800); err != nil {
		t.Fatal(err)
	}
	assertFirstUnwatched(t, l, p, "", paths["s2e1"])

	// 90% in counts as finished (stopped at the credits); just under does not.
	if err := p.SetFileProgress(paths["s2e1"], 1620, 1800); err != nil {
		t.Fatal(err)
	}
	assertFirstUnwatched(t, l, p, "", paths["s2e2"])
	if err := p.SetFileProgress(paths["s2e1"], 1619, 1800); err != nil {
		t.Fatal(err)
	}
	assertFirstUnwatched(t, l, p, "", paths["s2e1"])
}

// TestGetFirstUnwatchedEpisode_ExpandsFinishedEpisodes: watching on past an
// episode means it was seen. An episode stopped half way, or never played,
// BEFORE a later episode was finished counts as watched (watched.Expand); one
// played again AFTER that finish keeps its own state.
func TestGetFirstUnwatchedEpisode_ExpandsFinishedEpisodes(t *testing.T) {
	l := testLibrary(t)
	p := NewProgress(testDB(t).Collection("progress"))
	paths := watchAllSeries(t, l)
	step := func(key string, prog float64) {
		t.Helper()
		time.Sleep(3 * time.Millisecond) // distinct lastWatched stamps, in call order
		if err := p.SetFileProgress(paths[key], prog, 1800); err != nil {
			t.Fatal(err)
		}
	}
	step("s1e1", 1800)
	step("s1e2", 600) // stopped a third in, then S1E3 (not S1E2) was played to the end
	step("s1e3", 1800)
	// S1E2 was left behind by the finished S1E3: seen. S2E1 was never played.
	assertFirstUnwatched(t, l, p, "", paths["s2e1"])
	step("s2e2", 1800) // S2E2 finished: the never-played S2E1 before it counts as seen too
	assertFirstUnwatched(t, l, p, "", paths["s2e3"])
	step("s1e2", 700) // a return to S1E2 after those finishes: its own progress counts again
	assertFirstUnwatched(t, l, p, "", paths["s1e2"])
}

// TestGetFirstUnwatchedEpisode_FreshEpisodesAreUnwatched: an episode added to
// the library after a later episode was finished was not there to be watched
// past, so it is the start point, not inferred as seen.
func TestGetFirstUnwatchedEpisode_FreshEpisodesAreUnwatched(t *testing.T) {
	l := testLibrary(t)
	p := NewProgress(testDB(t).Collection("progress"))
	add := func(se, ep string, added int64) string {
		t.Helper()
		path := filepath.FromSlash("/lib/Show/Season " + se + "/Show.S0" + se + "E0" + ep + ".mkv")
		if err := l.AddShow(Doc{"type": "show", "path": path, "normalizedName": "show", "season": se,
			"episodes": []interface{}{ep}, "dateAdded": added}); err != nil {
			t.Fatal(err)
		}
		return path
	}
	old := time.Now().Add(-48 * time.Hour).UnixMilli()
	add("1", "2", old)
	e3 := add("1", "3", old)
	if err := p.SetFileProgress(e3, 1800, 1800); err != nil { // S1E3 finished now
		t.Fatal(err)
	}
	// S1E2 was in the library before that finish: seen. S1E1 arrives afterwards: not seen.
	e1 := add("1", "1", time.Now().Add(time.Minute).UnixMilli())
	assertFirstUnwatched(t, l, p, "", e1)
}

// TestGetFirstUnwatchedEpisode_SeasonScope: the season filter scopes the
// search - an unfinished episode in another season is invisible to the
// scoped resolver.
func TestGetFirstUnwatchedEpisode_SeasonScope(t *testing.T) {
	l := testLibrary(t)
	p := NewProgress(testDB(t).Collection("progress"))
	paths := watchAllSeries(t, l)
	// Season 1 fully watched; Season 2 untouched.
	for _, key := range []string{"s1e1", "s1e2", "s1e3"} {
		if err := p.SetFileProgress(paths[key], 1800, 1800); err != nil {
			t.Fatal(err)
		}
	}
	assertFirstUnwatched(t, l, p, "", paths["s2e1"])
	assertFirstUnwatched(t, l, p, "2", paths["s2e1"])
	assertFirstUnwatched(t, l, p, "1", paths["s1e1"]) // all of season 1 finished → restarts at S1E1
}

// TestGetFirstUnwatchedEpisode_UnknownSeries: no match for the normalized
// name → not found.
func TestGetFirstUnwatchedEpisode_UnknownSeries(t *testing.T) {
	l := testLibrary(t)
	p := NewProgress(testDB(t).Collection("progress"))
	if _, found, _ := l.GetFirstUnwatchedEpisode(p, "no-such-show", ""); found {
		t.Fatal("unknown series must not resolve")
	}
	if _, found, _ := l.GetFirstUnwatchedEpisode(p, "", ""); found {
		t.Fatal("empty series key must not resolve")
	}
}

// TestGetNextEpisodeByPathWithinSeason pins Gap B at the store level: the
// season-scoped advance walks the season in numeric order and stops at the
// season boundary (S2 finale must NOT advance to S3E01) and at end of series.
func TestGetNextEpisodeByPathWithinSeason(t *testing.T) {
	l := testLibrary(t)
	paths := make(map[string]string)
	for s := 1; s <= 2; s++ {
		for e := 1; e <= 3; e++ {
			key := "s" + strconv.Itoa(s) + "e" + strconv.Itoa(e)
			p := filepath.FromSlash("/lib/Show/Season " + strconv.Itoa(s) + "/Show.S0" + strconv.Itoa(s) + "E0" + strconv.Itoa(e) + ".mkv")
			paths[key] = p
			if err := l.AddShow(Doc{
				"type": "show", "path": p, "normalizedName": "show",
				"season": strconv.Itoa(s), "episodes": []interface{}{strconv.Itoa(e)},
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	assertNext(t, l, paths["s1e1"], paths["s1e2"])
	assertNext(t, l, paths["s1e2"], paths["s1e3"])
	assertNext(t, l, paths["s2e1"], paths["s2e2"])
	assertNext(t, l, paths["s2e2"], paths["s2e3"])

	// Season boundary: the S2 finale has no next episode within its season
	// (the unbounded resolver would return S3E01 here - that is the bleed
	// this guard exists to stop).
	if _, found, _ := l.GetNextEpisodeByPathWithinSeason(paths["s2e3"]); found {
		t.Fatal("season finale must not advance into the next season")
	}
	if _, found, _ := l.GetNextEpisodeByPathWithinSeason(paths["s1e3"]); found {
		t.Fatal("S1 finale must not advance into S2 when season-scoped")
	}

	// Sanity: the unbounded resolver still crosses the boundary - whole-
	// series Watch All keeps playing in order across seasons (S1 finale →
	// S2E01), which is exactly the bleed the season-scoped variant stops.
	if next, found, _ := l.GetNextEpisodeByPath(paths["s1e3"]); !found {
		t.Fatal("unbounded resolver must cross the season boundary")
	} else if got := next.GetString("path"); got != paths["s2e1"] {
		t.Fatalf("unbounded next after S1E3 = %q, want S2E1", got)
	}
}
