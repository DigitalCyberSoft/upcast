package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/library/titles"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// LibraryStore is the library database surface the MediaLibrary needs
// (implemented by store.Library). The Hide/Unhide/IsHidden/
// ListHidden group is the durable hide list (issue 34) - the source of truth
// consulted at import time so a hidden clip stays hidden across rescans,
// restarts and delete→re-add cycles.
type LibraryStore interface {
	AddMovie(doc store.Doc) error
	AddShow(doc store.Doc) error
	AddSubtitle(doc store.Doc) error
	RemoveByPath(path string) error
	Hide(path string, size int64) error
	Unhide(path string) error
	IsHidden(path string, size int64) bool
	ListHidden() ([]store.HiddenEntry, error)
	GetLibraryList() ([]store.Doc, error)
	GetRecentDownloads() ([]store.Doc, error)
	GetNextEpisodeByPath(path string) (store.Doc, bool, error)
	GetNextEpisodeByPathWithinSeason(path string) (store.Doc, bool, error)
	GetFirstUnwatchedEpisode(probe store.WatchedProber, normalizedName, season string) (store.Doc, bool, error)
	GetSubtitlesByFilename(filename string) ([]string, error)
	GetSubtitlesInFolder(dir string) ([]string, error)
	// MoveByPath re-keys the doc at oldPath to newPath with freshly scraped
	// fields, preserving hidden/dateAdded; reports whether a doc existed.
	MoveByPath(oldPath, newPath string, fresh store.Doc) (store.Doc, bool, error)
	// UpdateByPath replaces the doc at path in place (re-scrape of a
	// modified file), preserving hidden/dateAdded.
	UpdateByPath(path string, fresh store.Doc) error
	// UpdateTitlesByPath sets the title/subtitle fields on the movie or
	// episode doc with the given path (issue #35: title enrichment and junk
	// re-sanitization; "" clears the field). Returns true when a doc was
	// updated.
	UpdateTitlesByPath(path, title, subtitle string) (bool, error)
	// PatchByPath sets just the given fields on the movie or episode doc with the
	// path. Returns true when a doc was updated.
	PatchByPath(path string, fields store.Doc) (bool, error)
}

// ChangeJournal receives scan change notifications; implemented by
// store.Devices.
type ChangeJournal interface {
	AddMediaChange(changeType store.ChangeType, document interface{}) error
}

// Enricher augments a scanned library doc with resolved metadata (issue
// #37). It is the seam between the frozen parse layer (BuildMediaDoc - the
// offline baseline) and the metadata-resolution layer: the resolver
// implementation lives in internal/metadata, which may not be imported here,
// so the library only carries the hook. A nil enricher leaves current
// behavior byte-for-byte unchanged (default; the server enables it behind a
// config flag).
type Enricher interface {
	// Enrich returns the doc with resolved title/episodeTitle/year and
	// confidence/source fields applied; non-video docs are returned
	// unchanged.
	Enrich(doc store.Doc, path string) store.Doc
}

// ResolveNotifier is an Enricher that resolves in the background and says when a
// file's result is in, so the entry built before it arrived can be brought up to
// date. fn may be called from any goroutine.
type ResolveNotifier interface {
	OnResolved(fn func(path string))
}

// libraryLog is the name the library logs under.
const libraryLog = "upcast:library"

// MediaLibrary turns what the FileScanner finds into library entries, and tells the paired devices
// what changed. The scanner cannot be answered, so what goes wrong in between is logged here.
type MediaLibrary struct {
	scanner *FileScanner
	lib     LibraryStore
	journal ChangeJournal

	// MoveProgress is invoked when a file moves so the playback-progress
	// store can re-key its path records (resume survives a rename). Wired by
	// the integration layer; may be nil.
	MoveProgress func(oldPath, newPath string)

	enricher Enricher // issue #37 resolution hook (nil = unchanged behavior)
	// titleProvider resolves real episode titles (issue #35). nil (the
	// default) disables enrichment entirely: no outbound calls, no
	// goroutines - a stock localhost install performs zero external egress
	// (issues #32/#39/#41 posture).
	titleProvider titles.EpisodeTitleProvider

	mediaAdded    listeners[store.Doc]
	mediaRemoved  listeners[string]
	folderRemoved listeners[string]

	mu     sync.Mutex
	unsubs []func() // end the subscriptions to the scanner
	// readiness tracks in-progress items and computes the playable-gate
	// (issue #43); stopPoll stops its polling goroutine on Close.
	readiness *readinessTracker
	stopPoll  chan struct{}
	// sanitized closes when the boot pass over stored titles is done, which the
	// pass that brings entries up to date (refreshStored) waits for.
	sanitized chan struct{}

	// readinessTiles caches the buffered-% shown on the downloading TILES, per
	// path, so GetLibraryList refreshes it at most once per readinessTileTTL
	//. Guarded by mu.
	readinessTiles map[string]readinessTileEntry
}

// readinessTileEntry is one cached tile percentage and when it was measured.
type readinessTileEntry struct {
	pct float64 // 0..1 buffered (contiguous prefix / apparent size)
	at  time.Time
}

// NewMediaLibrary makes the library and starts the scanner. It listens first: files that a scan
// finds before that would be recorded as known without an entry, which no later scan makes up for,
// and left the library empty after a restart.
func NewMediaLibrary(scanner *FileScanner, lib LibraryStore, journal ChangeJournal) *MediaLibrary {
	m := &MediaLibrary{scanner: scanner, lib: lib, journal: journal}
	m.readiness = newReadinessTracker(scanner.FrontierFor)
	m.unsubs = []func(){
		scanner.OnFileAdded(m.onFileAdded),
		scanner.OnFileModified(m.onFileModified),
		scanner.OnFileMoved(m.onFileMoved),
		scanner.OnFileRemoved(m.onFileRemoved),
		scanner.OnDirectoryRemoved(m.onDirRemoved),
	}
	scanner.Start()
	// In-progress readiness poller (issue #43): re-measures each surfaced
	// partial's frontier growth and the readiness gate. Stopped on Close.
	m.stopPoll = make(chan struct{})
	go m.readinessLoop()
	// Re-sanitize titles persisted before the junk-title sanitizer existed
	// (issue #35): docs imported by an older build can still carry a source
	// tag as their title (e.g. "Atvp"). Rebuilding the doc from the path is
	// deterministic and cheap (stat + parse; no probe, no network) and only
	// writes when the sanitized title differs. Async so boot never waits.
	m.sanitized = make(chan struct{})
	go func() {
		defer close(m.sanitized)
		m.reSanitizeStoredTitles()
	}()
	return m
}

// SetEnricher installs the resolved-metadata hook (issue #37). Nil removes
// it, restoring the plain BuildMediaDoc output. It must be called before
// scans start to affect them.
func (m *MediaLibrary) SetEnricher(e Enricher) {
	m.mu.Lock()
	m.enricher = e
	m.mu.Unlock()
	if e == nil {
		return
	}
	if n, ok := e.(ResolveNotifier); ok {
		n.OnResolved(m.refreshPath)
	}
	go m.refreshStored()
}

// refreshStored brings every stored movie and episode up to date with what its
// name reads as now and what has been resolved for it since. An entry is built when
// its file appears, before a network lookup answers; without this the answer was
// used only if the file appeared again, and on one server none of 336 titles ever
// got its proper name. Store-only, like reSanitizeStoredTitles: clients see it on
// their next sync.
func (m *MediaLibrary) refreshStored() {
	<-m.sanitized
	docs, err := m.lib.GetLibraryList()
	if err != nil {
		log.Errorf(libraryLog, "refreshStored: %v", err)
		return
	}
	n := 0
	for _, d := range docs {
		if m.refreshDoc(d) != nil {
			n++
		}
	}
	if n > 0 {
		log.Infof(libraryLog, "brought %d of %d library entries up to date with their names and resolved metadata", n, len(docs))
	}
}

// refreshPath is refreshStored for one file, called when its lookup has answered.
func (m *MediaLibrary) refreshPath(path string) {
	docs, err := m.lib.GetLibraryList()
	if err != nil {
		log.Errorf(libraryLog, "refresh %s: %v", path, err)
		return
	}
	for _, d := range docs {
		if d.GetString("path") != path {
			continue
		}
		if up := m.refreshDoc(d); up != nil {
			m.mediaAdded.tell(up)
			m.tellDevices(store.ChangeTypeModified, up)
		}
		return
	}
}

// refreshFields are the entry's fields that are read from the file's name or resolved
// for it, as opposed to what it records about the file itself (a download in progress,
// damage, when it was added).
var refreshFields = []string{"series", "title", "subtitle", "episodeTitle", "year", "airDate", "season", "episodes", "part", "description", "confidence", "source", "provider", "ids", "artURLs"}

// refreshDoc rebuilds one stored entry and stores the refreshFields that changed,
// returning the new entry; nil when it was already right. A field the rebuild has
// nothing for is left as it is: a title can also come from the title provider, and
// junk ones are cleared by reSanitizeStoredTitles.
func (m *MediaLibrary) refreshDoc(old store.Doc) store.Doc {
	path, t := old.GetString("path"), old.GetString("type")
	if path == "" || (t != docTypeMovie && t != docTypeShow) {
		return nil
	}
	fresh := m.buildDoc(path)
	if fresh == nil {
		return nil // the file is gone; the scanner removes its entry
	}
	ft := fresh.GetString("type")
	if ft != docTypeMovie && ft != docTypeShow {
		return nil
	}
	up := make(store.Doc, len(old)+4)
	for k, v := range old {
		up[k] = v
	}
	// A movie that turns out to be an episode, or the reverse, or a looked-up answer
	// that no longer holds: nothing it was called does either.
	if ft != t || old.GetString("source") == "provider" && fresh.GetString("source") != "provider" {
		for _, k := range refreshFields {
			delete(up, k)
		}
		delete(up, "_id")
		for k, v := range fresh {
			up[k] = v
		}
		if err := m.lib.UpdateByPath(path, up); err != nil {
			log.Errorf(libraryLog, "refresh %s: %v", path, err)
			return nil
		}
		return up
	}
	changed := store.Doc{}
	for _, k := range refreshFields {
		if v := fresh[k]; !blank(v) && fmt.Sprint(v) != fmt.Sprint(old[k]) {
			changed[k], up[k] = v, v
		}
	}
	if len(changed) == 0 {
		return nil
	}
	if ok, err := m.lib.PatchByPath(path, changed); err != nil || !ok {
		if err != nil {
			log.Errorf(libraryLog, "refresh %s: %v", path, err)
		}
		return nil
	}
	return up
}

// blank reports a doc field that holds nothing: absent, "" or an empty list or map.
func blank(v interface{}) bool {
	s := fmt.Sprint(v)
	return v == nil || s == "" || s == "[]" || s == "map[]"
}

// buildDoc runs the offline BuildMediaDoc baseline and then the enrichment
// hook (when installed). The enricher only upgrades: a nil or non-video
// result is returned unchanged.
func (m *MediaLibrary) buildDoc(path string) store.Doc {
	doc := BuildMediaDoc(path)
	if doc == nil {
		return nil
	}
	m.mu.Lock()
	e := m.enricher
	m.mu.Unlock()
	if e != nil {
		doc = e.Enrich(doc, path)
	}
	return doc
}

// SetTitleProvider installs the optional episode-title provider (issue #35).
// Enrichment is OFF by default: with no provider set, show docs keep their
// sanitized titles and the library never resolves metadata.
func (m *MediaLibrary) SetTitleProvider(p titles.EpisodeTitleProvider) {
	m.mu.Lock()
	m.titleProvider = p
	m.mu.Unlock()
}

// Close unsubscribes from the scanner and stops the readiness poller.
func (m *MediaLibrary) Close() {
	select {
	case <-m.stopPoll:
	default:
		close(m.stopPoll)
	}
	m.mu.Lock()
	unsubs := m.unsubs
	m.unsubs = nil
	m.mu.Unlock()
	for _, end := range unsubs {
		end()
	}
}

// readinessPollInterval is how often the in-progress readiness poller
// re-measures frontier growth (var so tests can shorten it).
var readinessPollInterval = 5 * time.Second

// readinessTileTTL throttles how often the downloading TILE percentage is
// recomputed and refreshed,
// so a slow download's tile does not churn and the per-item frontier probe stays
// cheap. Independent of readinessPollInterval, which feeds the live player gate.
var readinessTileTTL = 5 * time.Minute

// tileReadiness returns the buffered fraction (0..1) to show on an in-progress
// download's tile, recomputed from the live frontier at most once per
// readinessTileTTL per path. A path whose frontier is gone (finished, or
// no usable prefix) reports 0.
func (m *MediaLibrary) tileReadiness(path string) float64 {
	m.mu.Lock()
	if e, ok := m.readinessTiles[path]; ok && time.Since(e.at) < readinessTileTTL {
		m.mu.Unlock()
		return e.pct
	}
	m.mu.Unlock()
	// Compute outside the lock: FrontierFor does a SEEK_HOLE probe (file I/O).
	pct := 0.0
	if fr, ok := m.scanner.FrontierFor(path); ok && fr.Size > 0 {
		if pct = float64(fr.Prefix) / float64(fr.Size); pct > 1 {
			pct = 1
		}
	}
	log.Debugf("upcast:readiness", "downloading-tile buffered pct for %s = %.0f%% (recomputed, throttled to %s)", path, pct*100, readinessTileTTL)
	m.mu.Lock()
	if m.readinessTiles == nil {
		m.readinessTiles = map[string]readinessTileEntry{}
	}
	m.readinessTiles[path] = readinessTileEntry{pct: pct, at: time.Now()}
	m.mu.Unlock()
	return pct
}

func (m *MediaLibrary) readinessLoop() {
	tick := time.NewTicker(readinessPollInterval)
	defer tick.Stop()
	for {
		select {
		case <-m.stopPoll:
			return
		case <-tick.C:
			m.readiness.Poll()
		}
	}
}

// tellDevices notes a change for the paired devices, which fetch it with their next sync.
func (m *MediaLibrary) tellDevices(change store.ChangeType, what interface{}) {
	if m.journal == nil {
		return
	}
	if err := m.journal.AddMediaChange(change, what); err != nil {
		log.Errorf(libraryLog, "the paired devices do not hear of %s %v: %v", change, what, err)
	}
}

func isVideo(doc store.Doc) bool {
	t := doc.GetString("type")
	return t == docTypeMovie || t == docTypeShow
}

// onFileAdded makes the entry of a new file. Sound files are known to the
// scanner but have none. A video on the durable hide list stays out, also when
// it is long enough; so does one shorter than its root takes, whatever its name
// says. Subtitles are not held to either.
func (m *MediaLibrary) onFileAdded(path string) {
	doc := m.buildDoc(path)
	if doc == nil {
		return
	}
	if doc.GetString("type") == docTypeSubtitle {
		if err := m.lib.AddSubtitle(doc); err != nil {
			log.Errorf(libraryLog, "no entry for %s: %v", path, err)
		}
		return
	}
	if !isVideo(doc) || m.isHiddenPath(path) || !m.scanner.PassesDurationFilter(path) {
		return
	}
	// Issue #43: when the file is an in-progress download with a usable
	// contiguous prefix, decorate the doc with the in-progress fields
	// and register it with the readiness tracker. The live readiness
	// state is served over /status; the doc carries the discovery-time
	// snapshot (inProgress/streamable/sequential/frontierBytes).
	// GUARD isSparse: a COMPLETE file that is still seeding keeps a torrent
	// frontier, so FrontierFor stays ok - without the sparseness check a
	// finished + seeding title is (re-)imported as "downloading" forever.
	if fr, ok := m.scanner.FrontierFor(path); ok && isSparse(path) {
		doc["inProgress"] = true
		doc["streamable"] = false
		doc["sequential"] = fr.Sequential
		doc["frontierBytes"] = fr.Prefix
		doc["readiness"] = float64(0)
		doc["etaSeconds"] = int64(0)
		m.readiness.Track(path, fr)
	} else {
		markBroken(doc, path)
	}
	// A sparse file that FrontierFor DECLINED (a non-sequential torrent has no
	// reliable growing prefix, so it is not offered for streaming) is still an
	// incomplete download that must not be played into a decode crash. It is not
	// flagged here; the wire serializer (libraryDocFromStore) reconciles it live
	// from isSparse at serve time, and InProgressGate refuses the load.
	m.storeMediaDoc(doc)
}

// markBroken flags a finished movie/episode doc whose file holds no video where it
// should (brokenReason): "broken" carries the reason to the library clients, which
// mark the title and say why it cannot play instead of failing silently (user:
// "flag broken downloads in the library"). Judged when the file is imported and
// whenever it changes, never on a still-downloading file (holes are expected there).
// A sparse file is one: a torrent fetching pieces out of order is not tracked as an
// in-progress stream (FrontierFor declines it), so the caller can reach here with a
// download whose unwritten holes read back as zeros. The served doc is re-judged live by
// BrokenNow, so the flag also clears once the file is whole.
func markBroken(doc store.Doc, path string) {
	if isSparse(path) {
		return
	}
	if r := brokenReason(path); r != "" {
		doc["broken"] = r
		log.Infof(libraryLog, "broken download (%s): %s", r, path)
	}
}

// onFileRemoved drops the entry of a file that is gone, or that the library does not take any more.
// The devices hear of it even when the store fails, as they cannot play it either way.
func (m *MediaLibrary) onFileRemoved(path string) {
	m.readiness.Untrack(path)
	if err := m.lib.RemoveByPath(path); err != nil {
		log.Errorf(libraryLog, "the entry of %s stays, though the file is gone: %v", path, err)
	}
	m.mediaRemoved.tell(path)
	m.tellDevices(store.ChangeTypeDeleted, path)
}

// --- in-progress streaming (issue #43) --------------------------------------

// FrontierFor returns the live safe contiguous prefix for a possibly
// in-progress file (0 when not one) - the serving cap both the HTTP
// basename route and the cast direct source apply.
func (m *MediaLibrary) FrontierFor(path string) (int64, bool) {
	fr, ok := m.scanner.FrontierFor(path)
	if !ok {
		return 0, false
	}
	return fr.Prefix, true
}

// Readiness returns the live in-progress streaming state for a path (fed by
// the readiness poller; ok=false when the path is not a tracked in-progress
// item).
func (m *MediaLibrary) Readiness(path string) (Readiness, bool) {
	return m.readiness.Snapshot(path)
}

// InProgressGate is the server-side LoadMedia gate: inProgress=true when the
// path is a tracked in-progress item, streamable=true when it may start now.
// Load is refused until the readiness gate fires (2 consecutive samples).
func (m *MediaLibrary) InProgressGate(path string) (inProgress, streamable bool) {
	rs, ok := m.readiness.Snapshot(path)
	if ok {
		return rs.InProgress, rs.Streamable
	}
	// Not tracked as a streamable (sequential) download - but a sparse file is an
	// INCOMPLETE download that cannot be played safely: its not-yet-downloaded regions
	// read back as zeros and crash the decoder mid-file. Refuse it (inProgress, !streamable)
	// so loadMedia returns "still-downloading" instead of serving holes. This is a live
	// per-load stat, so it also catches a download the scan never flagged as streamable.
	if FileIncomplete(path) {
		return true, false
	}
	return false, true
}

// onDirRemoved passes on that a folder is gone; onFileRemoved has had the files in it.
func (m *MediaLibrary) onDirRemoved(path string) {
	m.folderRemoved.tell(path)
	m.tellDevices(store.ChangeTypeDeletedDirectory, path)
}

// onFileMoved is the FILE_MOVED handler (issue #38): the same file was
// renamed/moved. The doc is re-keyed to the new path with freshly scraped
// fields while hidden + dateAdded survive, resume progress follows the new
// path, and the journal receives one MOVED entry (never a DELETED+CREATED
// pair). When the old doc is already gone the file is simply re-added.
func (m *MediaLibrary) onFileMoved(oldPath, newPath string) {
	doc := BuildMediaDoc(newPath)
	if doc == nil {
		// The new name is no longer importable (e.g. a "sample" rename): the
		// file leaves the library entirely.
		m.onFileRemoved(oldPath)
		return
	}
	t := doc.GetString("type")
	if t == docTypeSubtitle {
		// Subtitle docs are keyed by path only; re-key and drop the old one.
		if err := errors.Join(m.lib.RemoveByPath(oldPath), m.lib.AddSubtitle(doc)); err != nil {
			log.Errorf(libraryLog, "moving the entry of %s to %s: %v", oldPath, newPath, err)
		}
		return
	}
	if t != docTypeMovie && t != docTypeShow {
		// Audio docs are scanned but not stored; a video renamed into
		// "audio" (extension change) simply leaves.
		m.onFileRemoved(oldPath)
		return
	}
	if !m.scanner.PassesDurationFilter(newPath) {
		m.onFileRemoved(oldPath)
		return
	}
	// issue 34 × issue 38: a file that moves onto a durable-hide signature
	// (the basename+size still matches a hidden entry, or the new path is on
	// the list) must NEVER be re-imported - hiding survives the move. Drop any
	// live doc still at the old path (a visible file renamed onto a hidden
	// signature) so the move leaves no orphan; a durably-hidden source already
	// has no live doc, so this only journals the removal that hiding recorded.
	if m.isHiddenPath(newPath) {
		m.onFileRemoved(oldPath)
		return
	}
	if m.MoveProgress != nil {
		m.MoveProgress(oldPath, newPath)
	}
	moved, ok, err := m.lib.MoveByPath(oldPath, newPath, doc)
	if err != nil || !ok {
		// The old doc was already gone (e.g. its directory was removed in
		// the same tick): fall back to a plain add.
		m.storeMediaDoc(doc)
		return
	}
	m.mediaRemoved.tell(oldPath)
	m.mediaAdded.tell(moved)
	m.tellDevices(store.ChangeTypeMoved, movedDocOf(moved, oldPath, newPath))
}

// movedDocOf builds the MOVED journal document: the two paths plus the
// re-scraped fields of the moved doc (the client re-keys its tile and
// refreshes the display in place - the server already did the re-scrape).
func movedDocOf(moved store.Doc, oldPath, newPath string) store.MovedDoc {
	mv := store.MovedDoc{OldPath: oldPath, NewPath: newPath}
	if moved == nil {
		return mv
	}
	mv.Type = moved.GetString("type")
	mv.Series = moved.GetString("series")
	mv.Season = moved.GetString("season")
	mv.AirDate = moved.GetString("airDate")
	mv.Part = moved.GetString("part")
	mv.Title = moved.GetString("title")
	mv.Subtitle = moved.GetString("subtitle")
	mv.Year = moved.GetString("year")
	mv.DateAdded = moved.GetInt64("dateAdded")
	mv.DateModified = moved.GetInt64("dateModified")
	if eps, ok := moved["episodes"].([]interface{}); ok {
		for _, e := range eps {
			if s, ok := e.(string); ok {
				mv.Episodes = append(mv.Episodes, s)
			}
		}
	}
	return mv
}

// onFileModified is the FILE_MODIFIED handler (issue #38): a tracked file's
// content changed (re-encode in place, download overwriting a settled file).
// The doc is re-scraped and updated in place - hidden/dateAdded survive -
// and the journal receives a MODIFIED entry carrying the full updated doc.
// A file that no longer imports (duration filter, sample rename) is dropped.
func (m *MediaLibrary) onFileModified(path string) {
	doc := m.buildDoc(path) // with what is resolved for it: a finished download is a modified file
	t := ""
	if doc != nil {
		t = doc.GetString("type")
	}
	if doc == nil || (t != docTypeMovie && t != docTypeShow) {
		m.onFileRemoved(path)
		return
	}
	if !m.scanner.PassesDurationFilter(path) {
		m.onFileRemoved(path)
		return
	}
	markBroken(doc, path) // re-judged on every change: a re-download that fills the file clears it
	if err := m.lib.UpdateByPath(path, doc); err != nil {
		log.Errorf(libraryLog, "updateByPath failed for %s: %v", path, err)
		return
	}
	m.tellDevices(store.ChangeTypeModified, doc)
}

// --- library queries --------------------------------------------------------

// GetLibraryList returns all movie + episode docs.
func (m *MediaLibrary) GetLibraryList() ([]store.Doc, error) {
	docs, err := m.lib.GetLibraryList()
	if err != nil {
		return docs, err
	}
	// Overlay a LIVE (but throttled) buffered-% onto in-progress downloads so the
	// downloading tiles show progress: the stored doc's readiness is the
	// discovery-time 0, and tileReadiness recomputes it at most every
	// readinessTileTTL. Each doc is a fresh copy from the store, so this
	// mutation does not touch the persisted record.
	for _, d := range docs {
		if d.GetBool("inProgress") {
			d["readiness"] = m.tileReadiness(d.GetString("path"))
		}
	}
	return docs, nil
}

// GetRecentDownloads returns the 5 most recently modified docs.
func (m *MediaLibrary) GetRecentDownloads() ([]store.Doc, error) {
	return m.lib.GetRecentDownloads()
}

// FileIncomplete reports whether path is a still-downloading file (sparse: it has
// unwritten holes). A completed file - INCLUDING one still seeding, which keeps a torrent
// frontier - is not sparse. Serving code uses this to drop a stale in-progress flag that a
// prior run persisted in the library store, so a finished title never shows as
// "downloading" even before a rescan rewrites the doc.
func FileIncomplete(path string) bool { return isSparse(path) }

// DedupeLibraryByPath removes duplicate library docs a prior churn left behind - the same
// file listed several times - keeping one doc per path.
// storeMediaDoc is now idempotent so no new duplicates form; this is a one-time boot clean
// of what is already persisted. Returns how many extra docs were dropped.
func (m *MediaLibrary) DedupeLibraryByPath() int {
	docs, err := m.lib.GetLibraryList()
	if err != nil {
		return 0
	}
	byPath := map[string][]store.Doc{}
	order := []string{}
	for _, d := range docs {
		p := d.GetString("path")
		if p == "" {
			continue
		}
		if _, ok := byPath[p]; !ok {
			order = append(order, p)
		}
		byPath[p] = append(byPath[p], d)
	}
	removed := 0
	for _, p := range order {
		ds := byPath[p]
		if len(ds) <= 1 {
			continue
		}
		if err := m.lib.RemoveByPath(p); err != nil {
			continue
		}
		switch ds[0].GetString("type") {
		case docTypeMovie:
			_ = m.lib.AddMovie(ds[0])
		case docTypeShow:
			_ = m.lib.AddShow(ds[0])
		}
		removed += len(ds) - 1
	}
	if removed > 0 {
		log.Infof(libraryLog, "deduped %d duplicate library doc(s) by path", removed)
	}
	return removed
}

// HideByPath hides a file durably (issue 34): the hide list is upserted, the live library doc is removed, a
// DELETED entry goes into the change journal (so already-synced remote
// devices drop the clip on their next incremental sync) and MEDIA_REMOVED
// fires. Subtitles are not touched.
func (m *MediaLibrary) HideByPath(path string) error {
	size := int64(0)
	if info, err := os.Stat(path); err == nil {
		size = info.Size()
	}
	if err := m.lib.Hide(path, size); err != nil {
		return err
	}
	m.mediaRemoved.tell(path)
	m.tellDevices(store.ChangeTypeDeleted, path)
	return nil
}

// UnhideByPath reverses HideByPath: the hide-list entry is cleared, and if
// the file still exists and still passes the minimum-duration filter it is
// re-imported (with a CREATED journal entry so remote devices see it
// return). A file that no longer exists simply leaves the hide list.
func (m *MediaLibrary) UnhideByPath(path string) error {
	if err := m.lib.Unhide(path); err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		return nil // file gone; nothing to re-import
	}
	doc := BuildMediaDoc(path)
	if doc == nil {
		return nil
	}
	t := doc.GetString("type")
	if t != docTypeMovie && t != docTypeShow {
		return nil // subtitles are never in the hide list (issue 34 scope)
	}
	if !m.scanner.PassesDurationFilter(path) {
		return nil // still below the root's minimum → stays out (#18 interaction)
	}
	m.storeMediaDoc(doc)
	return nil
}

// ListHidden returns the durable hide-list entries (newest first).
func (m *MediaLibrary) ListHidden() ([]store.HiddenEntry, error) {
	return m.lib.ListHidden()
}

// isHiddenPath reports whether the file at path is on the durable hide list
// (exact path, or the basename+size signature after a move/rename). The
// file is stat'd for the signature; a stat failure still matches by path.
func (m *MediaLibrary) isHiddenPath(path string) bool {
	size := int64(0)
	if info, err := os.Stat(path); err == nil {
		size = info.Size()
	}
	return m.lib.IsHidden(path, size)
}

// GetNextEpisodeByPath returns the next episode after the given one.
func (m *MediaLibrary) GetNextEpisodeByPath(path string) (store.Doc, bool, error) {
	return m.lib.GetNextEpisodeByPath(path)
}

// GetNextEpisodeByPathWithinSeason returns the next same-series episode that
// stays within the given episode's season (found=false at the season
// boundary) - the season-scoped Watch All advance.
func (m *MediaLibrary) GetNextEpisodeByPathWithinSeason(path string) (store.Doc, bool, error) {
	return m.lib.GetNextEpisodeByPathWithinSeason(path)
}

// GetFirstUnwatchedEpisode returns the series' first not-yet-finished episode
// (ordered by season then episode, over the FULL progress store) - the
// authoritative "Watch All" start path.
func (m *MediaLibrary) GetFirstUnwatchedEpisode(probe store.WatchedProber, normalizedName, season string) (store.Doc, bool, error) {
	return m.lib.GetFirstUnwatchedEpisode(probe, normalizedName, season)
}

// GetSubtitlesByFilename finds subtitle paths by filename stem.
func (m *MediaLibrary) GetSubtitlesByFilename(filename string) ([]string, error) {
	return m.lib.GetSubtitlesByFilename(filename)
}

// GetSubtitlesInFolder finds subtitle paths in a folder, not in those inside it.
func (m *MediaLibrary) GetSubtitlesInFolder(dir string) ([]string, error) {
	return m.lib.GetSubtitlesInFolder(dir)
}

// --- scanner delegation ------------------------------------------------------

// AddDirectory watches a directory. What is in it follows in the background.
func (m *MediaLibrary) AddDirectory(dir string) error { return m.scanner.WatchDirectory(dir, -1) }

// AddDirectoryWithMinDuration watches a directory with an explicit per-root
// minimum video duration in seconds (0 = no minimum).
func (m *MediaLibrary) AddDirectoryWithMinDuration(dir string, minDurationSec int) error {
	return m.scanner.WatchDirectory(dir, max(minDurationSec, 0))
}

// RemoveDirectory unwatches a directory.
func (m *MediaLibrary) RemoveDirectory(dir string) error { return m.scanner.RemoveDirectory(dir) }

// SetMinDuration updates the minimum video duration (seconds) for the watched
// root at dir and re-filters that root's already-imported videos so the change
// takes effect without a remove/re-add: videos now shorter than the minimum are
// dropped, and previously-excluded videos that now qualify are imported.
func (m *MediaLibrary) SetMinDuration(dir string, minDurationSec int) error {
	if _, err := m.scanner.SetMinDuration(dir, minDurationSec); err != nil {
		return err
	}
	m.refilterRoot(dir)
	return nil
}

// GetWatchedDirectories lists the watched roots.
func (m *MediaLibrary) GetWatchedDirectories() ([]string, error) {
	return m.scanner.GetWatchedDirectories()
}

// WatchedDirectoryInfos lists the watched roots with their minimum video
// duration (seconds).
func (m *MediaLibrary) WatchedDirectoryInfos() ([]WatchedDir, error) {
	return m.scanner.WatchedDirectoryInfos()
}

// refilterRoot re-applies the minimum-duration filter to every tracked video
// under dir against the current setting, without touching unaffected docs: it
// drops imported videos that no longer qualify and imports newly-qualifying
// ones (both directions of a minDuration change). It reuses the cached probed
// durations, so unchanged files are not re-probed.
func (m *MediaLibrary) refilterRoot(dir string) {
	files, err := m.scanner.TrackedMediaFilesUnder(dir)
	if err != nil {
		return
	}
	imported := map[string]bool{}
	if docs, err := m.lib.GetLibraryList(); err == nil {
		for _, d := range docs {
			imported[d.GetString("path")] = true
		}
	}
	for _, path := range files {
		doc := m.buildDoc(path)
		if doc == nil {
			continue
		}
		t := doc.GetString("type")
		if t != docTypeMovie && t != docTypeShow {
			continue // only videos are gated
		}
		if m.isHiddenPath(path) {
			continue // a min-duration change must never resurrect a hidden clip
		}
		pass := m.scanner.PassesDurationFilter(path)
		switch {
		case pass && !imported[path]:
			m.storeMediaDoc(doc)
		case !pass && imported[path]:
			m.onFileRemoved(path)
		}
	}
}

// storeMediaDoc inserts a movie/show doc and emits MEDIA_ADDED + the CREATED
// journal entry (the storing half of onFileAdded, shared with refilterRoot).
// With a title provider installed, show docs additionally get an async
// episode-title enrichment (issue #35) that never blocks the scan.
func (m *MediaLibrary) storeMediaDoc(doc store.Doc) {
	// Idempotent by path: drop any existing doc(s) for this file BEFORE inserting, so a
	// re-import (rescan, watcher re-fire, churn) REPLACES rather than ACCUMULATES. AddShow/
	// AddMovie are plain Inserts, so without this the same episode stacks up as duplicates
	// in the library. RemoveByPath keys on the video path,
	// so it never touches a sidecar subtitle doc (that carries the .srt path).
	path := doc.GetString("path")
	add := m.lib.AddMovie
	switch doc.GetString("type") {
	case docTypeMovie:
	case docTypeShow:
		add = m.lib.AddShow
	default:
		return
	}
	if err := m.lib.RemoveByPath(path); err != nil {
		log.Errorf(libraryLog, "no new entry for %s, as the one there is cannot be removed: %v", path, err)
		return
	}
	if err := add(doc); err != nil {
		log.Errorf(libraryLog, "no entry for %s: %v", path, err)
		return
	}
	m.mediaAdded.tell(doc)
	m.tellDevices(store.ChangeTypeCreated, doc)
	m.enrichTitle(doc)
}

// enrichTitle resolves the real episode title for a freshly stored show doc
// (issue #35) when a provider is configured. Async and fire-and-forget: a
// failure (network, rate limit, unknown series) leaves the sanitized doc
// untouched and the UI falls back to a clean "Episode NN". On a hit the
// stored doc's title is updated and the change journal receives the enriched
// doc, so sync clients see the real title on their next sync (the PWA picks
// it up on its next full /library pull).
func (m *MediaLibrary) enrichTitle(doc store.Doc) {
	m.mu.Lock()
	p := m.titleProvider
	m.mu.Unlock()
	if p == nil || doc.GetString("type") != docTypeShow {
		return
	}
	season, episode, ok := docSeasonEpisode(doc)
	if !ok {
		return
	}
	series := doc.GetString("series")
	if series == "" || doc.GetString("title") != "" {
		return // nothing to resolve (already titled)
	}
	path := doc.GetString("path")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), enrichmentTimeout)
		defer cancel()
		title, ok := p.Resolve(ctx, series, season, episode)
		if !ok || title == "" {
			return
		}
		updated, err := m.lib.UpdateTitlesByPath(path, title, doc.GetString("subtitle"))
		if err != nil || !updated {
			return
		}
		up := make(store.Doc, len(doc)+1)
		for k, v := range doc {
			up[k] = v
		}
		up["title"] = title
		m.mediaAdded.tell(up)
		m.tellDevices(store.ChangeTypeCreated, up)
	}()
}

// reSanitizeStoredTitles re-checks every persisted movie/show doc against
// sanitizeEpisodeTitle and updates docs whose stored title is junk (imported
// before the sanitizer existed). Store-only: no journal entries, no events -
// clients see the corrected titles on their next sync.
func (m *MediaLibrary) reSanitizeStoredTitles() {
	docs, err := m.lib.GetLibraryList()
	if err != nil {
		return
	}
	for _, d := range docs {
		path := d.GetString("path")
		t := d.GetString("type")
		if path == "" || (t != docTypeMovie && t != docTypeShow) {
			continue
		}
		if d.GetString("source") == "provider" {
			continue // a looked-up title is not a parse artifact
		}
		// The sanitizer only strips, never adds: docs with an empty title
		// (and movies' absent subtitle) cannot change.
		if d.GetString("title") == "" && d.GetString("subtitle") == "" {
			continue
		}
		rebuilt := BuildMediaDoc(path)
		if rebuilt == nil {
			continue // file gone / reclassified; leave the stored doc alone
		}
		newTitle, newSub := rebuilt.GetString("title"), rebuilt.GetString("subtitle")
		if newTitle == d.GetString("title") && newSub == d.GetString("subtitle") {
			continue
		}
		_, _ = m.lib.UpdateTitlesByPath(path, newTitle, newSub)
	}
}

// enrichmentTimeout bounds one episode-title resolution (including retries).
const enrichmentTimeout = 30 * time.Second

// docSeasonEpisode extracts the (season, episode) numbers from a show doc,
// using the first episode of multi-episode files. The scraper stores padded
// strings ("01".."12"); false when either value is missing or non-numeric.
func docSeasonEpisode(doc store.Doc) (season, episode int, ok bool) {
	season, err := strconv.Atoi(strings.TrimSpace(doc.GetString("season")))
	if err != nil {
		return 0, 0, false
	}
	eps, ok := doc["episodes"].([]interface{})
	if !ok || len(eps) == 0 {
		return 0, 0, false
	}
	epStr, _ := eps[0].(string)
	episode, err = strconv.Atoi(strings.TrimSpace(epStr))
	if err != nil {
		return 0, 0, false
	}
	return season, episode, true
}

// ScanByPriority scans watched directories at or above the priority.
func (m *MediaLibrary) ScanByPriority(prio Priority) error { return m.scanner.ScanByPriority(prio) }
func (m *MediaLibrary) WatcherStats() WatcherStats         { return m.scanner.WatcherStats() }

// ScanDirectory scans one directory tree.
func (m *MediaLibrary) ScanDirectory(dir string) error { return m.scanner.ScanDirectory(dir) }

// IsBusy reports whether a scan is running.
func (m *MediaLibrary) IsBusy() bool { return m.scanner.IsBusy() }

// LastScanTime returns the last full scan time.
func (m *MediaLibrary) LastScanTime() int64 { return m.scanner.LastScanTime() }

// ScanProgress returns scan counters.
func (m *MediaLibrary) ScanProgress() map[string]interface{} { return m.scanner.ScanProgress() }

// --- events ------------------------------------------------------------------

// OnMediaAdded: there is a new entry, or one that has changed.
func (m *MediaLibrary) OnMediaAdded(fn func(doc store.Doc)) { m.mediaAdded.add(fn) }

// OnMediaRemoved: an entry is gone.
func (m *MediaLibrary) OnMediaRemoved(fn func(path string)) { m.mediaRemoved.add(fn) }

// OnDirectoryRemoved: a folder is gone, after OnMediaRemoved for what was in it.
func (m *MediaLibrary) OnDirectoryRemoved(fn func(path string)) { m.folderRemoved.add(fn) }

// The scanner's own events go straight to it, until Close.

// OnWatchedDirectoriesUpdated: see FileScanner.
func (m *MediaLibrary) OnWatchedDirectoriesUpdated(fn func(dirs []string)) {
	m.untilClose(m.scanner.OnWatchedDirectoriesUpdated(fn))
}

// OnBusy: see FileScanner.
func (m *MediaLibrary) OnBusy(fn func()) { m.untilClose(m.scanner.OnBusy(fn)) }

// OnReady: see FileScanner.
func (m *MediaLibrary) OnReady(fn func()) { m.untilClose(m.scanner.OnReady(fn)) }

func (m *MediaLibrary) untilClose(end func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unsubs = append(m.unsubs, end)
}

// ResolveByBasename finds a library file whose basename matches (the mobile
// app's cast LOAD URLs are http://<desktop>:5557/<basename>). Returns the
// full path and true on a match.
func (m *MediaLibrary) ResolveByBasename(basename string) (string, bool) {
	docs, err := m.GetLibraryList()
	if err != nil {
		return "", false
	}
	for _, d := range docs {
		p := d.GetString("path")
		if p == "" {
			continue
		}
		if filepath.Base(p) == basename {
			return p, true
		}
	}
	return "", false
}
