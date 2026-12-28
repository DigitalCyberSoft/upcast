package store

// scanner.go adds the import-filter accessors over the scanner's collections of
// watched folders and known files: a
// per-watched-root minimum video duration and a per-file cached ffprobe
// duration so rescans do not re-probe unchanged files. The scanner itself
// (internal/library) owns the raw collections via ScannerCollections(); these
// helpers keep the record shapes in one place and unit-testable.

// DefaultMinDuration is the per-watched-root default minimum video duration in
// seconds (5 minutes): a video shorter than its root's minimum is not imported.
// It is applied when a root record predates the feature (no stored minDuration),
// so existing libraries keep the intended default. A stored value of 0 means
// "no minimum". Lowered from 15 to 5 minutes so short-episode content (kids shows
// like Bluey, ~7 min) imports instead of being filtered out as a clip.
const DefaultMinDuration = 300

// DirMinDuration returns the minimum video duration (seconds) configured on the
// watched-root record at path. When the root record exists but carries no
// explicit minDuration it reports (DefaultMinDuration, true) for back-compat;
// when no root record exists at path it reports (0, false).
func DirMinDuration(dirs *Collection, path string) (int, bool, error) {
	doc, err := dirs.FindOne(Query{"path": path, "isRootDirectory": true})
	if err != nil || doc == nil {
		return 0, false, err
	}
	if _, ok := doc["minDuration"]; !ok {
		return DefaultMinDuration, true, nil
	}
	return int(doc.GetInt64("minDuration")), true, nil
}

// SetDirMinDuration stores the minimum video duration (seconds) on the
// watched-root record at path; a negative value is clamped to 0 ("no minimum").
// It reports whether a root record was updated.
func SetDirMinDuration(dirs *Collection, path string, seconds int) (bool, error) {
	if seconds < 0 {
		seconds = 0
	}
	n, err := dirs.Update(Query{"path": path, "isRootDirectory": true}, Doc{"minDuration": seconds})
	return n > 0, err
}

// FileDurationCache is a cached ffprobe result for a scanned file: the probed
// duration in seconds together with the file's mtime (unix ms) and size (bytes)
// at probe time. A rescan reuses the cached duration only when both mtime and
// size still match, so unchanged files are never re-probed. OK is false when no
// duration has been cached for the file yet.
type FileDurationCache struct {
	Duration float64
	MTimeMS  int64
	Size     int64
	OK       bool
}

// FileDuration reads the cached duration record for the tracked file at path.
// A file with no cached duration yields a zero-value cache (OK false).
func FileDuration(files *Collection, path string) (FileDurationCache, error) {
	doc, err := files.FindOne(Query{"path": path})
	if err != nil || doc == nil {
		return FileDurationCache{}, err
	}
	if _, ok := doc["duration"]; !ok {
		return FileDurationCache{}, nil
	}
	return FileDurationCache{
		Duration: doc.GetFloat("duration"),
		MTimeMS:  doc.GetInt64("durationMtime"),
		Size:     doc.GetInt64("durationSize"),
		OK:       true,
	}, nil
}

// SetFileDuration caches duration (seconds) for the tracked file at path
// together with the mtime/size it was probed at. It updates the existing file
// record (the scanner inserts one before it reports the file); when no record exists
// it reports updated=false.
func SetFileDuration(files *Collection, path string, duration float64, mtimeMS, size int64) (bool, error) {
	n, err := files.Update(Query{"path": path}, Doc{
		"duration":      duration,
		"durationMtime": mtimeMS,
		"durationSize":  size,
	})
	return n > 0, err
}
