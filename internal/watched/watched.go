// Package watched is the one rule for when a title counts as watched, shared by the server and,
// through /status (finishedFraction, finishedWindow), every client: the TV and the web app.
package watched

const (
	// Fraction: a title 90% in counts as watched, the credits (the Plex and Jellyfin default).
	// Counting only the last 30s left every title stopped at its credits "in progress" with a
	// Resume button: 51 of 143 stored records sat between 90% and 99%.
	Fraction = 0.9
	// TailSeconds: so does a title within its last 30s, for a clip whose credits are under 10%.
	TailSeconds = 30
)

// Finished reports whether a saved position counts as watched. A position under 1s is an
// old end-of-title marker (0 was stored when a title finished); positions under 10s are
// not saved any more, so a fresh start is never mistaken for it.
func Finished(progress, duration float64) bool {
	return duration > 0 && (progress < 1 || progress >= duration*Fraction || progress >= duration-TailSeconds)
}

// Record is one episode's saved state; Has is false for an episode never played.
type Record struct {
	Has         bool
	Progress    float64
	Duration    float64
	LastWatched int64 // ms since the epoch
	Added       int64 // when the episode joined the library, ms since the epoch; 0 = unknown
}

// Expand reports which episodes of a series, given in series order, count as watched: those with a
// finished record, and those never played or last played BEFORE a later episode of the series was
// finished, since watching on past an episode means it was seen. A record saved after that later finish, a deliberate
// return to the episode, keeps its own state. So does an episode added to the library after that
// finish: it was not there to be watched past.
func Expand(recs []Record) []bool {
	out := make([]bool, len(recs))
	latestFinish := int64(-1) // the newest finish among the episodes after i
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		own := r.Has && Finished(r.Progress, r.Duration)
		at := int64(-1)
		if r.Has {
			at = r.LastWatched
		}
		if r.Added > at {
			at = r.Added
		}
		out[i] = own || latestFinish > at
		if own && r.LastWatched > latestFinish {
			latestFinish = r.LastWatched
		}
	}
	return out
}
