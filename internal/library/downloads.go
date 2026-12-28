package library

import (
	"os"
	"path/filepath"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// downloads.go keeps files out of the library until they are downloaded, or shows them as downloads
// when they can be played from the start already (issue #43).

// stabilityWindow is how often a download is looked at, and so how long it has to be quiet to count
// as finished.
var stabilityWindow = 2 * time.Second

// belongs decides whether the library shows a file. writing says that a download is going on in it.
// finished says that it was shown as a download and is one no longer, so that its entry has to be
// made anew.
//
// A program that downloads a torrent makes the file at its full size and fills it in, so it has
// holes until it is done. That is asked of the file every time it is looked at and never
// remembered: the last write can go unseen (a restart, a lost event), and titles that were long
// finished stayed away or were shown as downloading. How old the file is does not matter either, as
// a stopped download is not a title that can be played.
func (s *FileScanner) belongs(path string, info os.FileInfo) (shown, writing, finished bool) {
	byName := isPartialExt(filepath.Ext(path))
	s.mu.Lock()
	wasShown, known := s.downloads[path]
	s.mu.Unlock()
	if !byName && !isSparse(path) {
		if known {
			s.dropDownload(path)
			log.Debugf(scanLog, "download finished: %s", path)
		}
		return true, false, wasShown
	}
	// One that is shown stays so when it stalls, which is when FrontierFor no longer answers. The
	// setting is asked every time, so switching it takes effect without a restart. A partial name is
	// never shown, as the library goes by the extension at the end and makes no entry for it.
	shown = wasShown && s.streamInProgress() || s.playable(path)
	s.mu.Lock()
	s.downloads[path] = shown
	s.mu.Unlock()
	quiet := time.Since(info.ModTime())
	writing = quiet < partialRecentWindow*time.Millisecond
	if quiet < day { // it may go on; what was given up long ago is not worth the asking
		s.watchDownload(path)
	}
	// Every read of the folder comes by here: said once and then every 10 minutes.
	if shown {
		log.DebugfEvery(scanLog, "download-shown:"+path, 10*time.Minute, "downloading, shown as such: %s", path)
	} else {
		log.DebugfEvery(scanLog, "download-hidden:"+path, 10*time.Minute, "downloading, not in the library yet (by name %v, written to lately %v): %s", byName, writing, path)
	}
	return shown, writing, false
}

// playable reports whether an unfinished download can be shown as one.
func (s *FileScanner) playable(path string) bool {
	if isPartialExt(filepath.Ext(path)) || !s.streamInProgress() {
		return false
	}
	_, ok := s.FrontierFor(path)
	return ok
}

func (s *FileScanner) dropDownload(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.downloads, path)
}

// watchDownload waits until something is to be done about a download and then has its folder read.
// The live watch leaves a folder that is written to alone for writeRediffInterval, so this is what
// sees the end of a download in time. It asks for the file every stabilityWindow instead of for
// events, which can get lost, do not come from network drives, and of which the system has a limited
// number to give.
func (s *FileScanner) watchDownload(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.watching[path] {
		return
	}
	s.watching[path] = true
	go func() {
		if !s.waitForDownload(path) {
			return
		}
		s.mu.Lock()
		delete(s.watching, path)
		s.mu.Unlock()
		if err := s.scanDirWhenReady(filepath.Dir(path)); err != nil {
			log.Errorf(scanLog, "reading the folder of a download, %s: %v", path, err)
		}
	}()
}

// waitForDownload returns true when the file is there no longer, as a program that gives a file a
// partial name renames it when it is done; when it has no holes left and is quiet; or when there is
// enough of it to show. A pause is not the end: taking it for one had the file removed from the
// library and added again each time. It returns false when nobody wants to know any more, because
// the finished file has been come across already or its root was removed.
func (s *FileScanner) waitForDownload(path string) (look bool) {
	tick := time.NewTicker(stabilityWindow)
	defer tick.Stop()
	var before os.FileInfo
	for {
		select {
		case <-s.done:
			return false
		case <-tick.C:
		}
		s.mu.Lock()
		shown, wanted := s.downloads[path]
		if !wanted {
			delete(s.watching, path) // with the same lock, for belongs to start anew if it finds the file again
			s.mu.Unlock()
			return false
		}
		s.mu.Unlock()
		now, err := os.Stat(path)
		if os.IsNotExist(err) {
			s.dropDownload(path)
			return true
		}
		if err != nil {
			continue // a network drive that does not answer now; it may the next time
		}
		quiet := before != nil && now.Size() == before.Size() && now.ModTime().Equal(before.ModTime())
		if quiet && !isPartialExt(filepath.Ext(path)) && !isSparse(path) {
			return true
		}
		before = now
		if !shown && s.playable(path) {
			return true
		}
	}
}

// streamInProgress reports whether the in-progress streaming feature is
// enabled (issue #43). Default off: without it, partials keep today's
// exclude-until-complete behavior exactly.
func (s *FileScanner) streamInProgress() bool {
	v, err := s.settings.Get(store.KeyStreamInProgressEnabled)
	if err != nil {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

// delugeStateDir returns the configured Deluge state directory ("" = off).
func (s *FileScanner) delugeStateDir() string {
	v, err := s.settings.Get(store.KeyDelugeStateDir)
	if err != nil {
		return ""
	}
	str, _ := v.(string)
	return str
}

// frSource is the optional client piece-bitmap source (Deluge fastresume),
// built lazily from settings.
func (s *FileScanner) frSource() *delugeFrontier {
	// Read settings BEFORE taking the scanner lock: delugeStateDir hits the
	// store mutex, and holding the scanner mutex across an unrelated lock let a
	// slow store op (a big ClearChanges) block ScanProgress - and thus /status.
	dir := s.delugeStateDir()
	s.mu.Lock()
	defer s.mu.Unlock()
	if dir == "" {
		s.frClient = nil
		return nil
	}
	if s.frClient != nil && s.frClient.stateDir == dir {
		return s.frClient
	}
	s.frClient = &delugeFrontier{stateDir: dir}
	return s.frClient
}

// FrontierFor computes the live safe contiguous prefix for a possibly
// in-progress download (issue #43): the leading contiguous whole-piece run
// from byte 0, floored to the client's piece length (or a fixed 1 MiB) so
// the partially-written trailing piece is dropped. It combines the two
// layered sources the plan defines, most-authoritative-first:
//
//  1. client state (Deluge fastresume, when configured): the sequential
//     flag, the real piece length and the verified per-piece bitmap;
//  2. the filesystem (SEEK_HOLE): the live written extent.
//
// The served frontier is the MINIMUM of the two - the bitmap lags the live
// head, so never serve more than both agree is written.
//
// ok=true only when the file looks like an in-progress download (recently
// modified) with a usable leading run strictly below its apparent size; a
// complete file (or one without a usable run) returns ok=false and is served
// unchanged.
func (s *FileScanner) FrontierFor(path string) (Frontier, bool) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return Frontier{}, false
	}
	if partialRecentWindow <= time.Now().UnixMilli()-fi.ModTime().UnixMilli() {
		return Frontier{}, false // not recently modified: not in-progress
	}
	size := fi.Size()

	// Layer 1: client state when configured.
	var client *clientLookup
	if src := s.frSource(); src != nil {
		if cl, ok := src.Lookup(path); ok {
			client = &cl
		}
	}
	// Layer 2: filesystem hole probe, floored to the client's real piece
	// length when known (the bitmap path is cross-platform, so this floor
	// is always available on Linux/macOS).
	align := int64(DefaultFrontierAlign)
	if client != nil && client.pieceLen > 0 {
		align = client.pieceLen
	}
	holePrefix, _, holeOK := contiguousPrefix(path, align)

	// Sequential-only gate (issue #43 core requirement): when the client
	// state is available and says non-sequential, there is no guaranteed
	// contiguous prefix from byte 0 - the item is not offered at all.
	if client != nil && !client.sequential {
		return Frontier{}, false
	}
	prefix := holePrefix
	if client != nil && client.bitmapPrefix > 0 && (client.bitmapPrefix < prefix || !holeOK) {
		prefix = client.bitmapPrefix
	}
	if prefix < MinUsableFrontier || prefix >= size {
		return Frontier{}, false
	}
	sequential := true // agnostic path: a usable leading run is the evidence
	if client != nil {
		sequential = client.sequential
	}
	return Frontier{
		Prefix:      prefix,
		Size:        size,
		Sequential:  sequential,
		PieceLength: align,
	}, true
}
