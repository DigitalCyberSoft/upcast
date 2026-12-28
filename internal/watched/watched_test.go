package watched

import "testing"

// Real records (user's store, 2026-09-29): titles stopped at their credits count as watched; a
// half-watched episode, and one barely started, do not.
func TestFinished(t *testing.T) {
	for _, c := range []struct {
		p, d float64
		want bool
	}{
		{2558.0, 2644.4, true}, // Lioness S02E01, 96.7%: stopped at the credits
		{1327.3, 1468.8, true}, // Fullmetal Alchemist 08, 90.4%: the next episode followed
		{5580.0, 5984.6, true}, // The End of Oak Street, 93.2%
		{869.0, 1468.9, false}, // Fullmetal Alchemist 09, 59.2%
		{95.7, 2953.5, false},  // Lioness S02E06, 3.2%
		{100, 125, true},       // a 2-minute clip within its last 30s (80%)
		{0, 2868, true},        // the original app's end-of-title zero
		{0, 0, false},          // no duration: unknown
	} {
		if got := Finished(c.p, c.d); got != c.want {
			t.Errorf("Finished(%v, %v) = %v, want %v", c.p, c.d, got, c.want)
		}
	}
}

// Lioness season 2 as the user left it: E01-E04 at the credits, E05 and E06 skipped then started
// after E08 was finished, E07 and E08 finished.
func TestExpand(t *testing.T) {
	const day = int64(24 * 3600 * 1000)
	e08 := 10 * day
	recs := []Record{
		{Has: true, Progress: 2558, Duration: 2644, LastWatched: 5 * day}, // E01 96.7%
		{Has: true, Progress: 1300, Duration: 2792, LastWatched: 5 * day}, // E02 half, before E08
		{}, // E03 never played
		{Has: true, Progress: 2773, Duration: 2828, LastWatched: 7 * day},     // E04 98.1%
		{Has: true, Progress: 133, Duration: 2746, LastWatched: e08 + 600000}, // E05 started after E08
		{Has: true, Progress: 95, Duration: 2953, LastWatched: e08 + 660000},  // E06 started after E08
		{Has: true, Progress: 3369, Duration: 3369, LastWatched: 9 * day},     // E07 finished
		{Has: true, Progress: 3054, Duration: 3056, LastWatched: e08},         // E08 finished
		{}, // S03E01 never played
	}
	want := []bool{true, true, true, true, false, false, true, true, false}
	got := Expand(recs)
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("episode %d watched = %v, want %v (all %v)", i+1, got[i], want[i], got)
		}
	}
}

// An episode added to the library after a later episode was finished was not there to be watched
// past: Carrie S01E01 and S01E02 arrived 10-15, S01E09 was finished 10-10.
func TestExpandIgnoresEpisodesAddedLater(t *testing.T) {
	const day = int64(24 * 3600 * 1000)
	recs := []Record{
		{Added: 15 * day}, // E01, added after the finish
		{Added: 15 * day}, // E02, added after the finish
		{Added: 8 * day},  // E03, there before the finish
		{Has: true, Progress: 2900, Duration: 3000, LastWatched: 10 * day, Added: 8 * day}, // E04 finished on day 10
	}
	want := []bool{false, false, true, true}
	got := Expand(recs)
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("episode %d watched = %v, want %v (all %v)", i+1, got[i], want[i], got)
		}
	}
}
