package store

import (
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
)

// assertNext is a small helper: GetNextEpisodeByPath(from) must resolve to want.
func assertNext(t *testing.T, l *Library, from, want string) {
	t.Helper()
	next, found, err := l.GetNextEpisodeByPath(from)
	if err != nil || !found {
		t.Fatalf("GetNextEpisodeByPath(%q): found=%v err=%v", from, found, err)
	}
	if got := next.GetString("path"); got != want {
		t.Fatalf("next after %q = %q, want %q", from, got, want)
	}
}

// TestGetNextEpisodeByPath_NumericSingleSeason pins the exact regression the
// series auto-play fix rides on: episode ordering must be NUMERIC. The scraper
// stores episode tokens UNPADDED ("1".."12"), so a plain string sort placed E10
// right after E1 ("10" < "2") and broke "play next episode". Realistic library
// paths (spaces, a "Season 01" folder) with unpadded episode tokens.
func TestGetNextEpisodeByPath_NumericSingleSeason(t *testing.T) {
	l := testLibrary(t)
	paths := make([]string, 13) // index 1..12
	for i := 1; i <= 12; i++ {
		paths[i] = filepath.FromSlash(fmt.Sprintf("/lib/Show/Season 01/Show S01E%02d.mkv", i))
		if err := l.AddShow(Doc{
			"type": "show", "path": paths[i], "normalizedName": "show",
			"season": "1", "episodes": []interface{}{strconv.Itoa(i)}, // unpadded, as the scraper stores them
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Every single step is the numeric successor (E1->E2 ... E11->E12).
	for i := 1; i < 12; i++ {
		assertNext(t, l, paths[i], paths[i+1])
	}

	// The named regression steps, called out explicitly.
	assertNext(t, l, paths[1], paths[2])   // E1  -> E2  (a string sort would jump to E10)
	assertNext(t, l, paths[9], paths[10])  // E9  -> E10
	assertNext(t, l, paths[10], paths[11]) // E10 -> E11 (E10 must not sort next to E1)

	// E12 is the last (and only) season's finale: no next episode.
	if _, found, _ := l.GetNextEpisodeByPath(paths[12]); found {
		t.Fatal("E12 (season finale) must have no next episode")
	}
}

// TestGetSubtitlesInFolder_SidecarByBasename verifies the loader's local-subtitle
// lookup (session wireLoader -> LocalSubtitles -> GetSubtitlesInFolder): it
// returns the sidecar subtitles that sit DIRECTLY in a video's folder, matched
// separator-aware (^<dir><sep>[^<sep>]*$), and excludes subtitles in child or
// sibling folders. Paths are built with filepath.FromSlash so the OS separator
// (filepath.Separator) is exercised.
func TestGetSubtitlesInFolder_SidecarByBasename(t *testing.T) {
	l := testLibrary(t)
	sl := filepath.FromSlash
	folder := sl("/lib/Show/Season 01")
	inFolder := []string{
		sl("/lib/Show/Season 01/Show S01E01.en.srt"),
		sl("/lib/Show/Season 01/Show S01E01.srt"),
		sl("/lib/Show/Season 01/Show S01E02.srt"),
	}
	outOfFolder := []string{
		sl("/lib/Show/Season 01/extras/bonus.srt"), // deeper (child) folder
		sl("/lib/Show/Season 02/Show S02E01.srt"),  // sibling folder
	}
	for _, p := range append(append([]string{}, inFolder...), outOfFolder...) {
		if err := l.AddSubtitle(Doc{"type": "subtitle", "path": p}); err != nil {
			t.Fatal(err)
		}
	}

	got, err := l.GetSubtitlesInFolder(folder)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(inFolder) {
		t.Fatalf("GetSubtitlesInFolder(%q) = %v, want the %d direct-child sidecars", folder, got, len(inFolder))
	}
	set := map[string]bool{}
	for _, p := range got {
		set[p] = true
	}
	for _, p := range inFolder {
		if !set[p] {
			t.Errorf("sidecar in the folder was not returned: %q", p)
		}
	}
	for _, p := range outOfFolder {
		if set[p] {
			t.Errorf("subtitle outside the folder was wrongly matched: %q", p)
		}
	}
}

// TestGetNextEpisodeByPath_CrossSeasonBoundary pins the cross-season step of
// the series auto-play chain. GetNextEpisodeByPath spans ALL seasons of a
// series (it queries by normalizedName and sorts season-then-episode), so the
// S01 finale's successor is S02E01 - the season boundary the single-season
// suite above never exercised. Seasons are stored UNPADDED like episodes
// ("1".."12"), so the "9" -> "10" step is the numeric-ordering pin for
// seasons >= 10 (a string sort would order "10" before "9").
func TestGetNextEpisodeByPath_CrossSeasonBoundary(t *testing.T) {
	l := testLibrary(t)
	sl := filepath.FromSlash
	// Season/episode counts: two contiguous seasons, a gap (2 -> 9), and the
	// >=10 boundary. season "9" -> "10" must order numerically.
	seasons := []struct{ n, eps int }{{1, 12}, {2, 3}, {9, 1}, {10, 2}}
	path := map[string]string{}
	for _, s := range seasons {
		for e := 1; e <= s.eps; e++ {
			p := sl(fmt.Sprintf("/lib/Show/Season %02d/Show S%02dE%02d.mkv", s.n, s.n, e))
			if err := l.AddShow(Doc{
				"type": "show", "path": p, "normalizedName": "show",
				"season": strconv.Itoa(s.n), "episodes": []interface{}{strconv.Itoa(e)}, // unpadded, as the scraper stores them
			}); err != nil {
				t.Fatal(err)
			}
			path[fmt.Sprintf("S%dE%d", s.n, e)] = p
		}
	}

	// Within a season the successor is the next numeric episode.
	assertNext(t, l, path["S10E1"], path["S10E2"])

	// The named cross-season steps, called out explicitly.
	assertNext(t, l, path["S1E12"], path["S2E1"]) // S01 finale -> S02E01
	assertNext(t, l, path["S2E3"], path["S9E1"])  // missing seasons are skipped
	assertNext(t, l, path["S9E1"], path["S10E1"]) // season "9" -> "10" (numeric, not lexical)

	// S10E2 is the final episode of the final season: no next episode.
	if _, found, _ := l.GetNextEpisodeByPath(path["S10E2"]); found {
		t.Fatal("S10E2 (final episode) must have no next episode")
	}
}

// TestCompareNumeric_MixedTokens pins the fallback when one token is not a
// number (pseudo-seasons like "extras"/"specials" stored by the scraper):
// both-numeric tokens compare numerically; a non-numeric token vs a numeric
// one falls back to the lexical compare - and because digits sort before
// letters, every pseudo-season places AFTER every numbered season, so
// specials/extras can never interleave with the episode chain. The placement
// is deterministic and must stay that way.
func TestCompareNumeric_MixedTokens(t *testing.T) {
	// Both numeric: pure numeric order ("9" < "10"), never lexical.
	if c := compareNumeric("9", "10"); c != -1 {
		t.Fatalf(`compareNumeric("9", "10") = %d, want -1`, c)
	}
	if c := compareNumeric("10", "9"); c != 1 {
		t.Fatalf(`compareNumeric("10", "9") = %d, want 1`, c)
	}

	// Non-numeric vs numeric: the pseudo-season sorts after every numbered
	// season (including "0" and the >=10 seasons).
	for _, pseudo := range []string{"extras", "specials", "Bonus"} {
		for _, num := range []string{"0", "1", "9", "10", "25"} {
			if c := compareNumeric(pseudo, num); c != 1 {
				t.Errorf("compareNumeric(%q, %q) = %d, want 1 (pseudo-season after numbered)", pseudo, num, c)
			}
			if c := compareNumeric(num, pseudo); c != -1 {
				t.Errorf("compareNumeric(%q, %q) = %d, want -1", num, pseudo, c)
			}
		}
	}

	// Non-numeric vs non-numeric: lexical among themselves; equal tokens tie.
	if c := compareNumeric("extras", "specials"); c != -1 {
		t.Errorf(`compareNumeric("extras", "specials") = %d, want -1 (lexical)`, c)
	}
	if c := compareNumeric("extras", "extras"); c != 0 {
		t.Errorf(`compareNumeric("extras", "extras") = %d, want 0`, c)
	}
}

// TestGetNextEpisodeByPath_NonNumericSeasonsSortLast pins the pseudo-season
// placement at the store level: a series with an "extras" doc must order every
// numbered season before it, so the extras doc never becomes a numbered
// season's successor mid-chain - it is reached only after the last numbered
// season's finale, and the chain ends there.
func TestGetNextEpisodeByPath_NonNumericSeasonsSortLast(t *testing.T) {
	l := testLibrary(t)
	sl := filepath.FromSlash
	add := func(season string, ep int) string {
		p := sl(fmt.Sprintf("/lib/Show/%s/Show %sE%02d.mkv", "Season "+season, season, ep))
		if err := l.AddShow(Doc{
			"type": "show", "path": p, "normalizedName": "show",
			"season": season, "episodes": []interface{}{strconv.Itoa(ep)},
		}); err != nil {
			t.Fatal(err)
		}
		return p
	}
	s1e1, s1e2 := add("1", 1), add("1", 2)
	s2e1 := add("2", 1)
	extras := add("extras", 1) // the pseudo-season, unpadded like the rest

	assertNext(t, l, s1e1, s1e2)
	// "extras" must not interleave: after S01E02 the successor is S02E01.
	assertNext(t, l, s1e2, s2e1)
	// After the last numbered season's finale the (deterministic) successor is
	// the extras doc - non-numeric tokens sort last.
	assertNext(t, l, s2e1, extras)
	// And the chain ends at the extras doc.
	if _, found, _ := l.GetNextEpisodeByPath(extras); found {
		t.Fatal("extras (last doc) must have no next episode")
	}
}
