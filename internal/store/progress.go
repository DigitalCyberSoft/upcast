package store

import "time"

// Progress holds how far each file was watched: a record per path, shared by all
// devices.
type Progress struct {
	c *Collection
}

func NewProgress(c *Collection) *Progress {
	return &Progress{c: c}
}

// ProgressDoc is such a record as GetRecentlyWatched returns it. The times are in
// seconds, lastWatched in ms since the epoch.
type ProgressDoc struct {
	Path        string  `json:"path"`
	Progress    float64 `json:"progress"`
	Duration    float64 `json:"duration"`
	LastWatched int64   `json:"lastWatched"`
}

// resetGuard* protect a resume point from a glitch reset. A receiver reload or
// idle can report the position back at ~the start, and blindly persisting it
// (from the cast session OR a mirroring PWA /set-progress) would erase a good
// resume point - a 41-minute position wiped to 0. So an at-the-start write is
// refused when it would regress a substantial position saved moments ago for
// the SAME title. A deliberate fresh re-watch (an old lastWatched, or a
// different duration) is let through.
const (
	resetGuardNewMax   = 15.0                  // an incoming position at/under this is "at the start"
	resetGuardKeepMin  = 120.0                 // ...must not clobber a saved position above this
	resetGuardWindowMs = int64(10 * 60 * 1000) // ...saved within this recent window (an active glitch)
)

// SetFileProgress records a position as watched now. Without a path there is
// nothing to record. A near-start write that
// would regress a substantial, recently-saved position for the same title is
// ignored (see resetGuard*), so a receiver reset never wipes a resume point.
func (p *Progress) SetFileProgress(path string, progress, duration float64) error {
	if path == "" {
		return nil
	}
	if progress <= resetGuardNewMax {
		cur, err := p.c.FindOne(Query{"path": path})
		if err != nil {
			return err
		}
		if cur != nil {
			curProg, curDur, curLast := cur.GetFloat("progress"), cur.GetFloat("duration"), cur.GetInt64("lastWatched")
			durDelta := curDur - duration
			if durDelta < 0 {
				durDelta = -durDelta
			}
			if curProg > resetGuardKeepMin && curDur > 0 && duration > 0 && durDelta < 2 &&
				time.Now().UnixMilli()-curLast < resetGuardWindowMs {
				return nil // keep the existing resume point; drop the glitch reset
			}
		}
	}
	doc := Doc{
		"path":        path,
		"progress":    progress,
		"duration":    duration,
		"lastWatched": time.Now().UnixMilli(),
	}
	_, err := p.c.Upsert(Query{"path": path}, doc)
	return err
}

// GetFileProgress returns (progress, duration); both are 0 when the path has
// no record.
func (p *Progress) GetFileProgress(path string) (progress, duration float64, err error) {
	doc, err := p.c.FindOne(Query{"path": path})
	if err != nil || doc == nil {
		return 0, 0, err
	}
	return doc.GetFloat("progress"), doc.GetFloat("duration"), nil
}

// GetFileRecord is GetFileProgress with the record's lastWatched (ms since the epoch) and whether
// a record exists at all: what watched.Expand needs to tell an episode seen before a later one was
// finished from one returned to after it.
func (p *Progress) GetFileRecord(path string) (progress, duration float64, lastWatched int64, found bool, err error) {
	doc, err := p.c.FindOne(Query{"path": path})
	if err != nil || doc == nil {
		return 0, 0, 0, false, err
	}
	return doc.GetFloat("progress"), doc.GetFloat("duration"), doc.GetInt64("lastWatched"), true, nil
}

// RemoveFileProgress deletes the record for path.
func (p *Progress) RemoveFileProgress(path string) error {
	_, err := p.c.Remove(Query{"path": path})
	return err
}

// MovePath re-keys a progress record to a new path (issue #38: resume
// survives a library rename - the MOVED delta carries the old path and the
// progress store must follow so "Continue watching" keeps working).
func (p *Progress) MovePath(oldPath, newPath string) error {
	if oldPath == "" || newPath == "" || oldPath == newPath {
		return nil
	}
	_, err := p.c.Update(Query{"path": oldPath}, Doc{"path": newPath})
	return err
}

// GetRecentlyWatched returns up to limit records, the most recently watched
// first. limit <= 0 falls back to 5, the length of the admin page's row
// (TestProgressRecentlyWatched holds it). The store keeps
// every record, so a larger limit lets a client build a fuller cross-device
// history and tile-progress map instead of leaning on per-device localStorage.
func (p *Progress) GetRecentlyWatched(limit int) ([]ProgressDoc, error) {
	if limit <= 0 {
		limit = 5
	}
	docs, err := p.c.FindSorted(Query{}, []SortField{{Field: "lastWatched", Desc: true}}, limit)
	if err != nil {
		return nil, err
	}
	out := make([]ProgressDoc, 0, len(docs))
	for _, d := range docs {
		out = append(out, ProgressDoc{
			Path:        d.GetString("path"),
			Progress:    d.GetFloat("progress"),
			Duration:    d.GetFloat("duration"),
			LastWatched: d.GetInt64("lastWatched"),
		})
	}
	return out, nil
}
