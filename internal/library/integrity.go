package library

import (
	"io"
	"os"
	"sync"
)

// Broken-download detection. A finished download whose data was never written
// still has the right size: the downloader reserved the file and filled it
// with zeros, or wrote only part of it. The scanner's completion test (the
// file is no longer sparse) passes, so it was listed as a normal title that
// then failed to play. A video file is compressed data, so a region of tens of KB that
// is entirely zero bytes does not occur in a healthy one (measured: none in
// 605 library files, at any of 16 points).
const (
	integrityWindow  = 64 << 10 // bytes read at each sample point
	integritySamples = 16       // sample points spread over the file, the first at 0
)

// Broken reasons stored on a library doc ("broken"), read by the clients.
const (
	BrokenEmpty      = "empty"      // the start of the file is all zeros: nothing can open it
	BrokenIncomplete = "incomplete" // part of the file is all zeros: it stops or breaks there
)

// brokenReason samples path and returns "" for a file that looks whole, else
// BrokenEmpty or BrokenIncomplete. 16 reads of 64 KiB (~3 ms per file); a file
// it cannot read is not judged ("").
func brokenReason(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() < integrityWindow {
		return ""
	}
	buf := make([]byte, integrityWindow)
	for k := int64(0); k < integritySamples; k++ {
		off := st.Size() * k / integritySamples
		n, err := f.ReadAt(buf, off)
		if err != nil && err != io.EOF {
			return "" // unreadable right now: do not judge
		}
		if n == 0 || !allZero(buf[:n]) {
			continue
		}
		if k == 0 {
			return BrokenEmpty
		}
		return BrokenIncomplete
	}
	return ""
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// BrokenNow re-judges a file a library doc says is broken, at serve time: "" when it
// is still downloading (sparse) or now reads whole, else the reason. The stored flag
// is only rewritten when the scanner sees the file change, and a download can finish
// without that, so the clients get the live answer.
// The verdict is cached per size and mtime, so a library poll re-reads a file only
// after it changed.
func BrokenNow(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if isSparse(path) {
		return ""
	}
	key := brokenKey{st.Size(), st.ModTime().UnixNano()}
	brokenMu.Lock()
	c, ok := brokenCache[path]
	brokenMu.Unlock()
	if ok && c.key == key {
		return c.reason
	}
	r := brokenReason(path)
	brokenMu.Lock()
	brokenCache[path] = brokenVerdict{key, r}
	brokenMu.Unlock()
	return r
}

type brokenKey struct{ size, mtime int64 }

type brokenVerdict struct {
	key    brokenKey
	reason string
}

var (
	brokenMu    sync.Mutex
	brokenCache = map[string]brokenVerdict{}
)
