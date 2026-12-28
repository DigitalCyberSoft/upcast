package session

// session_watchall_test.go - the session side of the "Watch All" close-out
// (Gap B): a season-scoped chain (advanceSeason set by /load-media?season=N)
// auto-advances within its season and STOPS at the finale, while an
// unscoped chain keeps crossing seasons (whole-series Watch All). Reuses the
// autoplay_test.go helpers: newHeadlessManager, withAutoAdvance,
// readLastLoad, and the ep2Path/pendingEp2 fixtures.

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// s1ePath/s2ePath build the two-season fixture paths.
func s1ePath(n int) string { return fmt.Sprintf("/lib/Saga/Season 01/Saga.S01E%02d.mkv", n) }
func s2ePath(n int) string { return fmt.Sprintf("/lib/Saga/Season 02/Saga.S02E%02d.mkv", n) }

// addSeasonSeries seeds a two-season, three-episode show (S1E1..S1E3,
// S2E1..S2E3) - enough to prove the S1 finale has a real successor in S2,
// so a season-scoped stop at S1E3 is the boundary guard, not end-of-series.
func addSeasonSeries(t *testing.T, st *store.Store) {
	t.Helper()
	for i := 1; i <= 3; i++ {
		for _, doc := range []struct {
			path, season string
		}{{s1ePath(i), "1"}, {s2ePath(i), "2"}} {
			if err := st.Library().AddShow(store.Doc{
				"type": "show", "path": doc.path, "normalizedName": "saga",
				"season": doc.season, "episodes": []interface{}{strconv.Itoa(i)},
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// pendingAfterComplete runs onMediaComplete and returns what got armed.
func pendingAfterComplete(ds *DesktopSession, path string) *store.Doc {
	ds.onMediaComplete(path)
	ds.mu.Lock()
	defer ds.mu.Unlock()
	return ds.pendingNext
}

// clearPending drops the armed next-episode state between steps (a cancel
// KEEPS pendingNext by contract, so a boundary check must start clean).
func clearPending(ds *DesktopSession) {
	ds.mu.Lock()
	ds.pendingNext = nil
	ds.mu.Unlock()
	ds.cancelNextEpisode()
}

// TestSeasonScopedWatchAll_StopsAtSeasonBoundary: with advanceSeason set (the
// /load-media?season=N contract), the auto-advance walks the season in order
// and the finale arms nothing - S1E3 must NOT advance to S2E01. Without a
// scope, the same finale DOES advance into season 2 (whole-series Watch All
// keeps playing in order).
func TestSeasonScopedWatchAll_StopsAtSeasonBoundary(t *testing.T) {
	defer withAutoAdvance(30 * time.Second)() // timer never fires mid-test
	mgr, st := newHeadlessManager(t)
	ds := mgr.headless
	addSeasonSeries(t, st)

	// Unscoped (whole-series Watch All): S1 finale advances into S2.
	if pend := pendingAfterComplete(ds, s1ePath(3)); pend == nil || pend.GetString("path") != s2ePath(1) {
		t.Fatalf("unscoped advance after S1E3 = %v, want S2E1", pend)
	}
	clearPending(ds) // stop the countdown and drop the armed episode

	// Season-scoped to 1: mid-season advance works…
	ds.mu.Lock()
	ds.advanceSeason = "1"
	ds.mu.Unlock()
	if pend := pendingAfterComplete(ds, s1ePath(2)); pend == nil || pend.GetString("path") != s1ePath(3) {
		t.Fatalf("scoped advance after S1E2 = %v, want S1E3", pend)
	}
	clearPending(ds)

	// …and the S1 finale stops: no bleed into season 2.
	if pend := pendingAfterComplete(ds, s1ePath(3)); pend != nil {
		t.Fatalf("season-scoped chain advanced past the S1 finale: %v", pend)
	}

	// Season-scoped to 2: the series finale stops too (boundary AND end).
	ds.mu.Lock()
	ds.advanceSeason = "2"
	ds.mu.Unlock()
	if pend := pendingAfterComplete(ds, s2ePath(2)); pend == nil || pend.GetString("path") != s2ePath(3) {
		t.Fatalf("scoped advance after S2E2 = %v, want S2E3", pend)
	}
	clearPending(ds)
	if pend := pendingAfterComplete(ds, s2ePath(3)); pend != nil {
		t.Fatalf("season-scoped chain advanced past the S2 finale: %v", pend)
	}
}

// TestSeasonScopedWatchAll_ScopeCarriesIntoAdvance: the season scope rides
// each auto-advance (loadArgs.advanceSeason), so a chain stays bounded
// episode after episode instead of unbinding after the first advance.
func TestSeasonScopedWatchAll_ScopeCarriesIntoAdvance(t *testing.T) {
	mgr, _ := newHeadlessManager(t)
	ds := mgr.headless
	ep := pendingEp2() // the ep2 fixture doc (same-series successor)

	ds.mu.Lock()
	ds.pendingNext = &ep
	ds.advanceSeason = "2"
	ds.mu.Unlock()

	ds.confirmNextEpisode() // load fails fast on the fake path; the state machine still runs
	if ll := readLastLoad(ds); ll == nil || ll.path != ep2Path {
		t.Fatalf("advance did not load episode 2 (lastLoad=%v)", ll)
	} else if ll.advanceSeason != "2" {
		t.Fatalf("advance dropped the season scope: loadArgs.advanceSeason = %q, want \"2\"", ll.advanceSeason)
	}
}
