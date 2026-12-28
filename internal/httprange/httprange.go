// Package httprange parses a single HTTP Range header. It is the shared
// home of the single-range parser that the media server (internal/server,
// direct serving) and the torrent Reader handler
// (internal/torrent, issue #42) both use - moved out of app.go so the
// build-tagged torrent module reuses it instead of duplicating it.
package httprange

import (
	"strconv"
	"strings"
)

// Parse resolves a single "bytes=start-end" / "bytes=start-" / "bytes=-N"
// range against a resource of the given size. Returns ok=false when the header is
// malformed or unsatisfiable (the caller answers 416 RequestedRangeNotSatisfiable).
//
// Semantics are intentionally plain:
//   - only the "bytes=" unit is accepted;
//   - a suffix range ("bytes=-N") covers the last N bytes (N capped at size);
//   - an open-ended range ("bytes=start-") covers to the end of the resource;
//   - a start at or past the end, or an end before the start, is unsatisfiable;
//   - an end past the resource is clamped to size-1.
func Parse(h string, size int64) (start, end int64, ok bool) {
	// An empty resource has no satisfiable range (the caller answers 416).
	if size <= 0 {
		return 0, 0, false
	}
	if !strings.HasPrefix(h, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(h, "bytes=")
	i := strings.IndexByte(spec, '-')
	if i < 0 {
		return 0, 0, false
	}
	startS, endS := spec[:i], spec[i+1:]
	if startS == "" {
		// suffix range: last N bytes
		n, err := strconv.ParseInt(endS, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true
	}
	var err error
	start, err = strconv.ParseInt(startS, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	if endS == "" {
		end = size - 1
	} else {
		end, err = strconv.ParseInt(endS, 10, 64)
		if err != nil || end < start {
			return 0, 0, false
		}
		if end >= size {
			end = size - 1
		}
	}
	return start, end, true
}
