package store

import (
	"cmp"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/watched"
)

// Library is the media library database. Episode ("show") and
// movie docs are produced by the library scanner; subtitle docs are
// {type: "subtitle", path}. The hidden collection holds the DURABLE user
// hide list (issue 34): it outlives docs, so a hidden clip stays hidden
// across rescans, restarts and delete→re-add cycles.
type Library struct {
	episodes  *Collection
	movies    *Collection
	subtitles *Collection
	hidden    *Collection
}

// NewLibrary wraps the three library collections plus the durable hide list.
func NewLibrary(episodes, movies, subtitles, hidden *Collection) *Library {
	return &Library{episodes: episodes, movies: movies, subtitles: subtitles, hidden: hidden}
}

// AddSubtitle inserts a subtitle doc.
func (l *Library) AddSubtitle(doc Doc) error {
	_, err := l.subtitles.Insert(doc)
	return err
}

// AddMovie inserts a movie doc.
func (l *Library) AddMovie(doc Doc) error {
	_, err := l.movies.Insert(doc)
	return err
}

// AddShow inserts an episode doc.
func (l *Library) AddShow(doc Doc) error {
	_, err := l.episodes.Insert(doc)
	return err
}

// UpdateTitlesByPath sets the title and subtitle fields on the movie or
// episode doc with the given path (issue #35: title enrichment and junk
// re-sanitization; "" clears a field). Returns true when a doc was updated.
func (l *Library) UpdateTitlesByPath(path, title, subtitle string) (bool, error) {
	partial := Doc{}
	if title == "" {
		partial["title"] = nil
	} else {
		partial["title"] = title
	}
	if subtitle == "" {
		partial["subtitle"] = nil
	} else {
		partial["subtitle"] = subtitle
	}
	return l.PatchByPath(path, partial)
}

// PatchByPath sets just the given fields on the movie or episode doc with the given
// path. Returns true when a doc was updated.
func (l *Library) PatchByPath(path string, fields Doc) (bool, error) {
	for _, c := range []*Collection{l.episodes, l.movies} {
		n, err := c.Update(Query{"path": path}, fields)
		if err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

// RemoveByPath removes docs with the given path from all three collections.
// RemoveAll, not Remove: a healthy library has one doc
// per path (so they behave alike), but a prior churn can leave several - Remove
// deletes only the FIRST, which left duplicates behind and made storeMediaDoc's
// remove-before-insert idempotency and the dedup pass silently no-op.
func (l *Library) RemoveByPath(path string) error {
	for _, c := range []*Collection{l.subtitles, l.episodes, l.movies} {
		if _, err := c.RemoveAll(Query{"path": path}); err != nil {
			return err
		}
	}
	return nil
}

// The type values of the docs the scanner builds: they say which collection a
// doc goes in.
const (
	docTypeMovie = "movie"
	docTypeShow  = "show"
)

// MoveByPath re-keys the movie/show doc at oldPath to newPath (issue #38
// MOVED): the scraper fields come from the freshly built doc for the new
// name while hidden and dateAdded survive from the old doc, so a rename
// keeps the tile's state (resume is re-keyed separately by the progress
// store). Reports whether an old doc existed.
func (l *Library) MoveByPath(oldPath, newPath string, fresh Doc) (Doc, bool, error) {
	var old Doc
	for _, c := range []*Collection{l.movies, l.episodes} {
		d, err := c.FindOne(Query{"path": oldPath})
		if err != nil {
			return nil, false, err
		}
		if d != nil {
			old = d
			break
		}
	}
	if old == nil {
		return nil, false, nil
	}
	merged := mergeDocPreserving(fresh, old)
	merged["path"] = newPath
	for _, c := range []*Collection{l.movies, l.episodes} {
		if _, err := c.Remove(Query{"path": oldPath}); err != nil {
			return nil, false, err
		}
	}
	var err error
	switch merged.GetString("type") {
	case docTypeShow:
		_, err = l.episodes.Insert(merged)
	default:
		_, err = l.movies.Insert(merged)
	}
	if err != nil {
		return nil, false, err
	}
	return merged, true, nil
}

// UpdateByPath replaces the movie/show doc at path in place with freshly
// scraped fields, preserving hidden and dateAdded (issue #38 MODIFIED: a
// re-encoded file re-probes and rebuilds without dropping its state). When
// no doc exists at path the fresh doc is inserted by type.
func (l *Library) UpdateByPath(path string, fresh Doc) error {
	var old Doc
	for _, c := range []*Collection{l.movies, l.episodes} {
		d, err := c.FindOne(Query{"path": path})
		if err != nil {
			return err
		}
		if d != nil {
			old = d
			break
		}
	}
	merged := mergeDocPreserving(fresh, old)
	merged["path"] = path
	for _, c := range []*Collection{l.movies, l.episodes} {
		if _, err := c.Remove(Query{"path": path}); err != nil {
			return err
		}
	}
	var err error
	switch merged.GetString("type") {
	case docTypeShow:
		_, err = l.episodes.Insert(merged)
	default:
		_, err = l.movies.Insert(merged)
	}
	return err
}

// mergeDocPreserving overlays fresh onto old, keeping old's hidden and
// dateAdded (the two state fields a re-key/re-scrape must never drop).
func mergeDocPreserving(fresh, old Doc) Doc {
	merged := make(Doc, len(fresh)+2)
	for k, v := range fresh {
		merged[k] = v
	}
	if old != nil {
		if v, ok := old["hidden"]; ok {
			merged["hidden"] = v
		}
		if v, ok := old["dateAdded"]; ok {
			merged["dateAdded"] = v
		}
	}
	return merged
}

// HideByPath marks the first matching episode/movie doc as hidden. This is the
// legacy transient flag, which only GetRecentDownloads looks at - issue 34's
// durable mechanism is the hide list (Hide/IsHidden/Unhide).
func (l *Library) HideByPath(path string) error {
	for _, c := range []*Collection{l.episodes, l.movies} {
		if _, err := c.Update(Query{"path": path}, Doc{"hidden": true}); err != nil {
			return err
		}
	}
	return nil
}

// HiddenEntry is one durable hide-list record (issue 34): the absolute path
// (primary key) plus a lightweight basename+size content signature so a
// moved/renamed identical file stays hidden without a full content hash.
type HiddenEntry struct {
	Path       string // absolute path (primary key)
	Basename   string // filepath.Base(path) at hide time
	Size       int64  // file size in bytes at hide time
	DateHidden int64  // unix-ms timestamp
}

// Hide durably hides the file at path: the hide-list entry is upserted
// (keyed by absolute path) and the live library doc is removed. Unlike the
// transient hidden flag, this survives delete→re-add: the import pipeline
// consults the list at scan time, so a re-downloaded / moved file stays
// hidden (basename+size signature covers moves).
func (l *Library) Hide(path string, size int64) error {
	doc := Doc{
		"path":       path,
		"basename":   filepath.Base(path),
		"size":       size,
		"dateHidden": time.Now().UnixMilli(),
	}
	if _, err := l.hidden.Upsert(Query{"path": path}, doc); err != nil {
		return err
	}
	return l.RemoveByPath(path)
}

// Unhide removes the hide-list entry for path (the reverse of Hide). The
// file itself is re-imported by the caller (MediaLibrary.UnhideByPath) if it
// still exists and still passes the import filter.
func (l *Library) Unhide(path string) error {
	_, err := l.hidden.RemoveAll(Query{"path": path})
	return err
}

// IsHidden reports whether the file at path is on the durable hide list.
// An exact path match wins; otherwise the basename+size signature matches a
// moved/renamed identical file (basename compared case-insensitively on
// Windows/macOS, where the filesystem is case-insensitive). size <= 0 skips
// the signature leg (no false positives for unknown sizes).
func (l *Library) IsHidden(path string, size int64) bool {
	docs, err := l.hidden.Find(Query{})
	if err != nil {
		return false
	}
	base := filepath.Base(path)
	fold := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	for _, d := range docs {
		if d.GetString("path") == path {
			return true
		}
		if size > 0 && d.GetInt64("size") == size && baseEqual(base, d.GetString("basename"), fold) {
			return true
		}
	}
	return false
}

// ListHidden returns the durable hide-list entries, newest first.
func (l *Library) ListHidden() ([]HiddenEntry, error) {
	docs, err := l.hidden.FindSorted(Query{}, []SortField{{Field: "dateHidden", Desc: true}}, 0)
	if err != nil {
		return nil, err
	}
	out := make([]HiddenEntry, 0, len(docs))
	for _, d := range docs {
		out = append(out, HiddenEntry{
			Path:       d.GetString("path"),
			Basename:   d.GetString("basename"),
			Size:       d.GetInt64("size"),
			DateHidden: d.GetInt64("dateHidden"),
		})
	}
	return out, nil
}

// baseEqual compares two basenames, case-insensitively when fold is set.
func baseEqual(a, b string, fold bool) bool {
	if fold {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// GetLibraryList returns all movie and episode docs, excluding durably hidden paths (issue 34 defense-in-depth:
// the authoritative hide check happens at import time, this keeps stale docs
// out if one ever slipped through).
func (l *Library) GetLibraryList() ([]Doc, error) {
	var out []Doc
	for _, c := range []*Collection{l.movies, l.episodes} {
		docs, err := c.Find(Query{})
		if err != nil {
			return nil, err
		}
		for _, d := range docs {
			if l.IsHidden(d.GetString("path"), 0) {
				continue
			}
			out = append(out, d)
		}
	}
	return out, nil
}

const (
	recentDownloads    = 5
	recentDownloadsAge = 30 * 24 * time.Hour
)

// GetRecentDownloads returns the films and episodes that came last, the newest first: those whose
// files changed in the last 30 days and that are not marked as hidden, five at most.
func (l *Library) GetRecentDownloads() ([]Doc, error) {
	since := time.Now().Add(-recentDownloadsAge).UnixMilli()
	var recent []Doc
	for _, c := range []*Collection{l.movies, l.episodes} {
		docs, err := c.Find(Query{"hidden": false, "dateModified": Doc{"$gte": since}})
		if err != nil {
			return nil, err
		}
		recent = append(recent, docs...)
	}
	slices.SortStableFunc(recent, func(a, b Doc) int {
		return cmp.Compare(b.GetInt64("dateModified"), a.GetInt64("dateModified"))
	})
	return recent[:min(len(recent), recentDownloads)], nil
}

// GetNextEpisodeByPath returns the episode that follows one, in the next season
// after the last of a season. The scraper stores season/episode tokens UNPADDED ("1".."12"), so
// the comparison is numeric (with a lexical fallback for non-numeric tokens):
// a plain string sort would place E10 right after E01 ("10" < "2") and mis-order
// seasons >= 10.
func (l *Library) GetNextEpisodeByPath(path string) (Doc, bool, error) {
	return l.nextEpisode(path, false)
}

// GetNextEpisodeByPathWithinSeason is the season-scoped form of
// GetNextEpisodeByPath: found=false at the season boundary (the finale's
// successor is the next season's E01) and at end of series. Season-scoped
// "Watch All Season N" chains advance with this so they stop at the finale
// instead of bleeding into the next season.
func (l *Library) GetNextEpisodeByPathWithinSeason(path string) (Doc, bool, error) {
	return l.nextEpisode(path, true)
}

func (l *Library) nextEpisode(path string, sameSeason bool) (Doc, bool, error) {
	this, err := l.episodes.FindOne(Query{"path": path})
	if err != nil || this == nil {
		return nil, false, err
	}
	series, err := l.seriesEpisodes(this.GetString("normalizedName"))
	if err != nil {
		return nil, false, err
	}
	i := slices.IndexFunc(series, func(d Doc) bool { return d.GetString("path") == path })
	if i < 0 || i == len(series)-1 {
		return nil, false, nil
	}
	next := series[i+1]
	if sameSeason && next.GetString("season") != this.GetString("season") {
		return nil, false, nil
	}
	return next, true, nil
}

// seriesEpisodes returns every episode doc of one series (matched by
// normalizedName), ordered by season then first episode number, numerically
// (unpadded tokens). Shared by GetNextEpisodeByPath, the season-scoped
// variant and the Watch All start-path resolver so ordering can never drift.
func (l *Library) seriesEpisodes(normalizedName string) ([]Doc, error) {
	sameSeries, err := l.episodes.Find(Query{"normalizedName": normalizedName})
	if err != nil {
		return nil, err
	}
	// Sort by season, then by episodes[0], numerically (unpadded numbers).
	sort.SliceStable(sameSeries, func(i, j int) bool {
		a, b := sameSeries[i], sameSeries[j]
		if c := compareNumeric(a.GetString("season"), b.GetString("season")); c != 0 {
			return c < 0
		}
		return compareNumeric(firstEpisode(a["episodes"]), firstEpisode(b["episodes"])) < 0
	})
	return sameSeries, nil
}

// WatchedProber reports the persisted playback position for a media path.
// It must be the FULL progress store: a lookup by path reaches every record,
// while GetRecentlyWatched caps at 5 rows -
// Watch All start selection over the recent list would silently restart at
// episode 1 for any series longer than that window.
type WatchedProber interface {
	GetFileProgress(path string) (progress, duration float64, err error)
}

// watchedRecorder is the optional richer probe (the progress store implements it): with each
// record's lastWatched, watched.Expand can tell an episode seen before a later one was finished
// from one returned to after it. A plain WatchedProber still gets the finished rule, and counts an
// episode never played before a finished one as seen.
type watchedRecorder interface {
	GetFileRecord(path string) (progress, duration float64, lastWatched int64, found bool, err error)
}

// GetFirstUnwatchedEpisode returns the first episode of the series (matched
// by normalizedName) not yet watched, in the same series order as
// GetNextEpisodeByPath (season then episode, numeric). Watched is the shared
// rule (watched.Finished: 90% in, or the last 30s) expanded over the whole
// series (watched.Expand: an episode last played before a later one was
// finished counts as seen, so a series watched on past its credits no longer
// restarts at an episode stopped at the credits). season optionally scopes
// the pick to one season ("" = whole series). No progress record, or every
// episode watched, restarts from the first episode - the "Watch All"
// behavior. This is the authoritative start-path resolver: the client must
// not reconstruct it from the 5-row recent-watched list.
func (l *Library) GetFirstUnwatchedEpisode(probe WatchedProber, normalizedName, season string) (Doc, bool, error) {
	if normalizedName == "" {
		return nil, false, nil
	}
	sameSeries, err := l.seriesEpisodes(normalizedName)
	if err != nil {
		return nil, false, err
	}
	recs := make([]watched.Record, len(sameSeries))
	rich, _ := probe.(watchedRecorder)
	for i, d := range sameSeries {
		path := d.GetString("path")
		if path == "" {
			continue
		}
		var r watched.Record
		if rich != nil {
			r.Progress, r.Duration, r.LastWatched, r.Has, err = rich.GetFileRecord(path)
		} else {
			r.Progress, r.Duration, err = probe.GetFileProgress(path)
			r.Has = r.Progress != 0 || r.Duration != 0
		}
		if err != nil {
			return nil, false, err
		}
		r.Added = d.GetInt64("dateAdded") // a later finish says nothing about an episode added after it
		recs[i] = r
	}
	seen := watched.Expand(recs)
	var first Doc
	for i, d := range sameSeries {
		if season != "" && d.GetString("season") != season {
			continue
		}
		if first == nil {
			first = d
		}
		if !seen[i] {
			return d, true, nil
		}
	}
	return first, first != nil, nil
}

// GetSubtitlesByFilename lists the subtitles whose path contains the name of a file without its
// extension, in upper or lower case.
func (l *Library) GetSubtitlesByFilename(filename string) ([]string, error) {
	name := strings.ToLower(strings.TrimSuffix(filename, filepath.Ext(filename)))
	return l.subtitlePaths(func(path string) bool { return strings.Contains(strings.ToLower(path), name) })
}

// GetSubtitlesInFolder lists the subtitles in a folder, but not those in folders inside it.
func (l *Library) GetSubtitlesInFolder(dir string) ([]string, error) {
	dir = filepath.Clean(dir)
	return l.subtitlePaths(func(path string) bool { return strings.EqualFold(filepath.Dir(path), dir) })
}

func (l *Library) subtitlePaths(match func(path string) bool) ([]string, error) {
	docs, err := l.subtitles.Find(Query{})
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, d := range docs {
		if path := d.GetString("path"); match(path) {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// compareNumeric orders two tokens numerically when both parse as integers
// (season/episode numbers are stored unpadded). When exactly one token is
// non-numeric (e.g. an "extras"/"specials" pseudo-season), the lexical
// fallback places the non-numeric token AFTER the numeric one - digits sort
// before letters - so pseudo-seasons can never interleave with the numbered
// season chain and always land at its end. Two non-numeric tokens compare
// lexically among themselves. Returns -1, 0, 1.
func compareNumeric(a, b string) int {
	na, ea := strconv.Atoi(strings.TrimSpace(a))
	nb, eb := strconv.Atoi(strings.TrimSpace(b))
	if ea == nil && eb == nil {
		switch {
		case na < nb:
			return -1
		case na > nb:
			return 1
		default:
			return 0
		}
	}
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// firstEpisode returns the first element of an episodes array as a string.
func firstEpisode(v interface{}) string {
	arr, ok := v.([]interface{})
	if !ok || len(arr) == 0 {
		return ""
	}
	s, _ := arr[0].(string)
	return s
}
