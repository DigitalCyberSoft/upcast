package library

import (
	"os"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// moves.go recognises a file that was moved or renamed, so that its entry goes with it instead of
// being made anew (issue #38).

// pendingRemoval is one held-back file removal awaiting move pairing. When
// the timer fires without a matching addition the removal is emitted as a
// plain FILE_REMOVED (a real delete); a matching addition cancels it and the
// pair is emitted as a single FILE_MOVED.
type pendingRemoval struct {
	path    string
	mtimeMS int64
	size    int64
	dev     uint64
	ino     uint64
	idOK    bool
	timer   *time.Timer
}

// fileStat is the stat identity the diff stores on each tracked files record
// (mtime/size always; dev/ino on unix) for move/modify detection.
type fileStat struct {
	mtimeMS int64
	size    int64
	dev     uint64
	ino     uint64
	idOK    bool
}

func statOf(path string, info os.FileInfo) fileStat {
	st := fileStat{mtimeMS: info.ModTime().UnixMilli(), size: info.Size()}
	st.dev, st.ino, st.idOK = fileID(info)
	return st
}

// fileRecord builds the tracked-file store document for a seen file.
func fileRecord(parent, path string, st fileStat) store.Doc {
	doc := store.Doc{
		"parentPath": parent,
		"path":       path,
		"mtimeMS":    st.mtimeMS,
		"size":       st.size,
	}
	if st.idOK {
		doc["dev"] = st.dev
		doc["ino"] = st.ino
	}
	return doc
}

// statFromRecord reads the stat fields a fileRecord carries (zero values for
// records predating live deltas - those fall back to remove+add, never a
// mis-paired move).
func statFromRecord(rec store.Doc) fileStat {
	dev, ino := rec.GetInt64("dev"), rec.GetInt64("ino")
	return fileStat{
		mtimeMS: rec.GetInt64("mtimeMS"),
		size:    rec.GetInt64("size"),
		dev:     uint64(dev),
		ino:     uint64(ino),
		idOK:    dev != 0 || ino != 0,
	}
}

// stashRemoval holds a removed file's stat for movePairWindow so a matching
// addition elsewhere can pair it into FILE_MOVED; when the window expires
// unmatched the removal is emitted as a plain FILE_REMOVED.
func (s *FileScanner) stashRemoval(path string, st fileStat) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.fileRemoved.tell(path)
		return
	}
	entry := &pendingRemoval{path: path, mtimeMS: st.mtimeMS, size: st.size, dev: st.dev, ino: st.ino, idOK: st.idOK}
	s.pendingRemovals[path] = entry
	entry.timer = time.AfterFunc(movePairWindow, func() {
		s.mu.Lock()
		cur, ok := s.pendingRemovals[path]
		if !ok || cur != entry {
			s.mu.Unlock()
			return // paired into a FILE_MOVED meanwhile
		}
		delete(s.pendingRemovals, path)
		s.mu.Unlock()
		s.fileRemoved.tell(path)
	})
	s.mu.Unlock()
}

// takePendingRemoval returns the pending removal that is the same file as st
// (inode identity when available, else size+mtime inside the pairing window),
// or "" when nothing matches. A match consumes the pending removal.
func (s *FileScanner) takePendingRemoval(st fileStat) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for path, e := range s.pendingRemovals {
		if st.idOK && e.idOK && e.dev == st.dev && e.ino == st.ino {
			delete(s.pendingRemovals, path)
			if e.timer != nil {
				e.timer.Stop()
			}
			return path
		}
	}
	for path, e := range s.pendingRemovals {
		if e.size == st.size && e.mtimeMS == st.mtimeMS {
			delete(s.pendingRemovals, path)
			if e.timer != nil {
				e.timer.Stop()
			}
			return path
		}
	}
	return ""
}

// flushPendingRemovalsUnder emits and drops every held-back removal whose
// path is under path (their tree is gone, so no move can pair them).
func (s *FileScanner) flushPendingRemovalsUnder(path string) {
	s.mu.Lock()
	var flushed []*pendingRemoval
	for p, e := range s.pendingRemovals {
		if within(p, path) {
			if e.timer != nil {
				e.timer.Stop()
			}
			delete(s.pendingRemovals, p)
			flushed = append(flushed, e)
		}
	}
	s.mu.Unlock()
	for _, e := range flushed {
		s.fileRemoved.tell(e.path)
	}
}
