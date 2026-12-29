package library

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// roots.go has the folders that somebody added to the library, and the shortest video each takes.

// GetWatchedDirectories lists the roots, sorted.
func (s *FileScanner) GetWatchedDirectories() ([]string, error) {
	docs, err := s.dirs.Find(store.Query{"isRootDirectory": true})
	if err != nil {
		return nil, err
	}
	roots := make([]string, len(docs))
	for i, d := range docs {
		roots[i] = d.GetString("path")
	}
	slices.Sort(roots)
	return roots, nil
}

// AddDirectory adds a root and reads it. Its shortest video is the default, store.DefaultMinDuration.
func (s *FileScanner) AddDirectory(dir string) error { return s.addDirectory(dir, -1, false) }

// AddDirectoryWithMinDuration adds a root that takes videos from this many seconds on, 0 for all.
func (s *FileScanner) AddDirectoryWithMinDuration(dir string, minDurationSec int) error {
	return s.addDirectory(dir, max(minDurationSec, 0), false)
}

// WatchDirectory adds a root like AddDirectoryWithMinDuration, -1 for the default, and does not wait
// until it has been read: each title is a write to the disk of its own, and with a large folder, or a
// slow disk, that is no time to keep somebody waiting for. A scan is on from here on (Scanning).
func (s *FileScanner) WatchDirectory(dir string, minDurationSec int) error {
	return s.addDirectory(dir, max(minDurationSec, -1), true)
}

// addDirectory adds a root, with minDur -1 to leave it to the default. Roots are never inside each
// other: one that is in the new one goes up in it, and a new one that is in another adds nothing.
func (s *FileScanner) addDirectory(dir string, minDur int, later bool) error {
	dir = cleanDir(dir)
	if dir == "" {
		return nil // no folder was picked
	}
	roots, err := s.GetWatchedDirectories()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(roots, func(root string) bool { return within(dir, root) }) {
		return nil
	}
	for _, root := range roots {
		if !within(root, dir) {
			continue
		}
		if _, err := s.dirs.Remove(store.Query{"path": root, "isRootDirectory": true}); err != nil {
			return err
		}
	}
	doc := store.Doc{"path": dir, "isRootDirectory": true, "priority": priorityValues[PriorityVeryLikely]}
	if minDur >= 0 {
		doc["minDuration"] = minDur
	}
	if _, err := s.dirs.Insert(doc); err != nil {
		return err
	}
	s.rootWatcher.add(dir)
	if err := s.tellRoots(); err != nil {
		return err
	}
	if !s.beginFor(dir) {
		return nil
	}
	if !later {
		return s.readAndEnd(dir)
	}
	go func() {
		if err := s.readAndEnd(dir); err != nil {
			log.Errorf(scanLog, "reading %s, which was just added: %v", dir, err) // tried again by the next scan
		}
	}()
	return nil
}

// RemoveDirectory removes a root and all that is known of what is in it.
func (s *FileScanner) RemoveDirectory(dir string) error {
	if err := s.forget(dir); err != nil {
		return err
	}
	if _, err := s.dirs.Remove(store.Query{"path": dir, "isRootDirectory": true}); err != nil {
		return err
	}
	return s.tellRoots()
}

func (s *FileScanner) tellRoots() error {
	roots, err := s.GetWatchedDirectories()
	if err != nil {
		return err
	}
	s.rootsChanged.tell(roots)
	return nil
}

// cleanDir writes a folder the way its record has it, without a separator at the end unless it is
// the top of a drive: "D:" alone would be whichever folder is the current one there.
func cleanDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	if len(dir) == 2 && dir == filepath.VolumeName(dir) {
		dir += string(filepath.Separator)
	}
	return filepath.Clean(dir)
}

// SetMinDuration updates the minimum video duration (seconds) for the watched
// root at dir without a remove/re-add (0 = no minimum). It reports whether a
// root record existed to update.
func (s *FileScanner) SetMinDuration(dir string, minDurationSec int) (bool, error) {
	return store.SetDirMinDuration(s.dirs, cleanDir(dir), minDurationSec)
}

// WatchedDir is a watched library root with its minimum video duration
// (seconds) - the shape the clients render in the folder list.
type WatchedDir struct {
	Path        string
	MinDuration int
}

// WatchedDirectoryInfos lists the watched roots with their per-root minimum
// video duration (store.DefaultMinDuration when a root has no explicit value),
// sorted by path.
func (s *FileScanner) WatchedDirectoryInfos() ([]WatchedDir, error) {
	docs, err := s.dirs.Find(store.Query{"isRootDirectory": true})
	if err != nil {
		return nil, err
	}
	out := make([]WatchedDir, 0, len(docs))
	for _, d := range docs {
		p := d.GetString("path")
		if p == "" {
			continue
		}
		min := store.DefaultMinDuration
		if _, ok := d["minDuration"]; ok {
			min = int(d.GetInt64("minDuration"))
		}
		out = append(out, WatchedDir{Path: p, MinDuration: min})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// MinDurationForPath returns the minimum video duration (seconds) that applies
// to path: the minDuration of the deepest watched root containing path
// (store.DefaultMinDuration when that root has no explicit value), or 0 when
// path is under no watched root.
func (s *FileScanner) MinDurationForPath(path string) int {
	roots, err := s.dirs.Find(store.Query{"isRootDirectory": true})
	if err != nil {
		return 0
	}
	best := ""
	for _, r := range roots {
		rp := r.GetString("path")
		if rp == "" {
			continue
		}
		if within(path, rp) && len(rp) > len(best) {
			best = rp
		}
	}
	if best == "" {
		return 0
	}
	sec, ok, err := store.DirMinDuration(s.dirs, best)
	if err != nil || !ok {
		return 0
	}
	return sec
}

// PassesDurationFilter reports whether the video file at path meets the minimum
// duration configured for its watched root. It probes the file's duration,
// caching the result on the file record and re-probing only when the file's
// mtime or size changed, so a rescan of a big library never re-probes unchanged
// files. A minimum of 0 (or a path under no watched root) always passes; an
// undeterminable duration (probe failure) is imported rather than dropped.
func (s *FileScanner) PassesDurationFilter(path string) bool {
	min := s.MinDurationForPath(path)
	if min <= 0 {
		return true
	}
	info, err := os.Stat(path)
	if err != nil {
		return true // cannot stat → do not exclude
	}
	dur := s.probeCached(path, info.ModTime().UnixMilli(), info.Size())
	if dur <= 0 {
		return true // unknown duration → import (safe side)
	}
	return dur >= float64(min)
}

// probeCached returns the file's duration in seconds, reusing the cached value
// when the file's mtime/size are unchanged and otherwise probing and caching.
func (s *FileScanner) probeCached(path string, mtimeMS, size int64) float64 {
	if c, err := store.FileDuration(s.files, path); err == nil && c.OK && c.MTimeMS == mtimeMS && c.Size == size {
		return c.Duration
	}
	s.mu.Lock()
	prober := s.prober
	s.mu.Unlock()
	dur := 0.0
	if prober != nil {
		dur = prober(path)
	}
	_, _ = store.SetFileDuration(s.files, path, dur, mtimeMS, size)
	return dur
}

// TrackedMediaFilesUnder returns the paths of every tracked file under dir
// to filter a root anew after its minimum duration changed.
func (s *FileScanner) TrackedMediaFilesUnder(dir string) ([]string, error) {
	dir = cleanDir(dir)
	docs, err := s.files.Find(store.Query{})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range docs {
		p := d.GetString("path")
		if within(p, dir) {
			out = append(out, p)
		}
	}
	return out, nil
}
