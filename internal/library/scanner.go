package library

import (
	"cmp"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// scanner.go compares the watched folders with the records of what was in them the last time, and
// tells the library what is different. Which folders and files, and how often: scanplaces.go. The
// folders themselves: roots.go. Files that are still being downloaded: downloads.go. Files that move:
// moves.go. Changes as they happen: rootwatcher.go.

// scanLog is the name the scanner logs under.
const scanLog = "upcast:scanner"

var (
	// ErrBusy: another scan is going on. Its end starts the next one that is due.
	ErrBusy = errors.New("library: a scan is going on already")
	// ErrInvalidParams: there is no such priority.
	ErrInvalidParams = errors.New("library: unknown scan priority")
)

// FileScanner keeps track of the files in the watched folders.
type FileScanner struct {
	dirs     *store.Collection // {path, parentPath, isRootDirectory, priority, minDuration}
	files    *store.Collection // {path, parentPath, mtimeMS, size, dev, ino} and the probed duration
	settings *store.Settings

	// rootWatcher is the live per-directory fsnotify watcher (issue #38); it
	// drives diffDirectory within the debounce window instead of waiting for
	// the next scheduled scan. Nil when the watcher could not be created.
	rootWatcher *RootWatcher
	done        chan struct{} // closed by Close

	mu       sync.Mutex
	closed   bool
	busy     bool     // see begin
	waiting  []string // folders to read before it is no longer busy
	timer    *time.Timer
	scanned  map[Priority]int64 // when each class was last read, in milliseconds
	progress scanProgress
	// prober returns a media file's duration in seconds (0 on failure). It
	// backs the per-folder minimum-duration import filter; defaulted to
	// probe.GetDurationSync and overridable in tests via SetDurationProber.
	prober func(path string) float64
	// downloads has the files that were not finished when they were last looked at, and whether the
	// library shows them; watching those that watchDownload waits for.
	downloads map[string]bool
	watching  map[string]bool
	// frClient is the optional Deluge fastresume source (issue #43), built
	// lazily from the DELUGE_STATE_DIR setting.
	frClient *delugeFrontier
	// pendingRemovals holds removed files for movePairWindow so a rename that
	// shows up as a removal in one directory and an addition in another (or
	// the same one, a tick later) pairs into a single MOVED instead of a
	// DELETED+CREATED pair.
	pendingRemovals map[string]*pendingRemoval

	rootsChanged  listeners[[]string]
	fileAdded     listeners[string]
	fileRemoved   listeners[string]
	fileMoved     listeners[fileMove]
	fileModified  listeners[string]
	folderRemoved listeners[string]
	scanStarted   listeners[struct{}]
	scanEnded     listeners[struct{}]
}

type fileMove struct{ from, to string }

type scanProgress struct {
	began                 time.Time
	folders, files, media int64
}

// NewFileScanner makes the scanner over its two collections. It reads nothing until Start: files
// that are found before the library listens would be recorded as known without an entry ever being
// made for them, and no later scan would make up for it. That left the library empty after a
// restart.
func NewFileScanner(dirs, files *store.Collection, settings *store.Settings) *FileScanner {
	s := &FileScanner{
		dirs:            dirs,
		files:           files,
		settings:        settings,
		done:            make(chan struct{}),
		scanned:         map[Priority]int64{},
		prober:          func(path string) float64 { return probe.GetDurationSync(path) },
		downloads:       map[string]bool{},
		watching:        map[string]bool{},
		pendingRemovals: map[string]*pendingRemoval{},
	}
	v, err := settings.Get(store.KeyLastFileSystemScanTimes)
	if err != nil {
		log.Errorf(scanLog, "the times of the last scans cannot be read, so all is read now: %v", err)
	}
	if times, ok := v.(map[string]interface{}); ok {
		for class := range priorityValues {
			s.scanned[class] = store.Doc(times).GetInt64(string(class))
		}
	}
	s.rootWatcher = newRootWatcher(s)
	// Watch what is known already: a restart must keep receiving deltas, not just from the folders
	// that are added from now on.
	known, err := dirs.Find(store.Query{})
	if err != nil {
		log.Errorf(scanLog, "the known folders cannot be read, so none is watched live: %v", err)
	}
	for _, d := range known {
		s.rootWatcher.add(d.GetString("path"))
	}
	return s
}

// SetDurationProber overrides the ffprobe-backed duration prober used by the
// minimum-duration import filter. Tests set a deterministic stub so the filter
// does not depend on ffprobe or on real media on disk.
func (s *FileScanner) SetDurationProber(fn func(path string) float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn != nil {
		s.prober = fn
	}
}

// Start begins the regular scans, the first of them now if one is due. Call it when the listeners
// are in place.
func (s *FileScanner) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scheduleLocked(0)
}

// Close ends the regular scans and stops watching.
func (s *FileScanner) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.done)
	if s.timer != nil {
		s.timer.Stop()
	}
	for _, p := range s.pendingRemovals {
		p.timer.Stop()
	}
	s.pendingRemovals = map[string]*pendingRemoval{}
	s.mu.Unlock()
	s.rootWatcher.close()
}

// The On functions return one that ends the subscription.

// OnWatchedDirectoriesUpdated: a root was added or removed. fn gets all of them.
func (s *FileScanner) OnWatchedDirectoriesUpdated(fn func(dirs []string)) func() {
	return s.rootsChanged.add(fn)
}

// OnFileAdded: there is a new file.
func (s *FileScanner) OnFileAdded(fn func(path string)) func() { return s.fileAdded.add(fn) }

// OnFileRemoved: a file is gone.
func (s *FileScanner) OnFileRemoved(fn func(path string)) func() { return s.fileRemoved.add(fn) }

// OnFileMoved: the same file is somewhere else or has another name (issue #38). Neither
// OnFileRemoved nor OnFileAdded hears of it.
func (s *FileScanner) OnFileMoved(fn func(oldPath, newPath string)) func() {
	return s.fileMoved.add(func(m fileMove) { fn(m.from, m.to) })
}

// OnFileModified: a file was written to (issue #38), and has been quiet for modifiedSettleWindow.
func (s *FileScanner) OnFileModified(fn func(path string)) func() { return s.fileModified.add(fn) }

// OnDirectoryRemoved: a folder inside a root is gone, after OnFileRemoved for the files in it.
func (s *FileScanner) OnDirectoryRemoved(fn func(path string)) func() {
	return s.folderRemoved.add(fn)
}

// OnBusy: a scan starts.
func (s *FileScanner) OnBusy(fn func()) func() {
	return s.scanStarted.add(func(struct{}) { fn() })
}

// OnReady: a scan, or the reading of a single folder that changed, has ended.
func (s *FileScanner) OnReady(fn func()) func() {
	return s.scanEnded.add(func(struct{}) { fn() })
}

// IsBusy reports whether a scan is going on.
func (s *FileScanner) IsBusy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy
}

// LastScanTime is when all folders were last read, in milliseconds; 0 for never.
func (s *FileScanner) LastScanTime() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scanned[PriorityUnlikely]
}

// ScanProgress is what the scan that goes on, or the last one, has come across, and how many
// milliseconds ago it began.
func (s *FileScanner) ScanProgress() map[string]interface{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.progress
	ago := int64(0)
	if !p.began.IsZero() {
		ago = time.Since(p.began).Milliseconds()
	}
	return map[string]interface{}{"totalMediaFiles": p.media, "totalFiles": p.files, "totalDirectories": p.folders, "scanTime": ago}
}

// WatcherStats reports the live-watch health (how many folders are watched, the cap, and
// whether the cap or the OS inotify limit was hit) for the Settings page.
func (s *FileScanner) WatcherStats() WatcherStats { return s.rootWatcher.stats() }

// ScanByPriority reads all folders of a priority or a higher one, "" for all there are, and what is
// new in them.
func (s *FileScanner) ScanByPriority(prio Priority) error {
	if prio == "" {
		prio = PriorityUnlikely
	}
	if _, ok := priorityValues[prio]; !ok {
		return ErrInvalidParams
	}
	if !s.begin() {
		return ErrBusy
	}
	s.scanStarted.tell(struct{}{})
	err := s.readClasses(prio)
	s.end(err)
	return err
}

// ScanDirectory reads a folder and what is new in it. Folders in it that are known already are read
// when it is their turn.
func (s *FileScanner) ScanDirectory(dir string) error {
	if !s.begin() {
		return ErrBusy
	}
	s.scanStarted.tell(struct{}{})
	err := s.read([]string{dir})
	s.end(err)
	return err
}

// beginFor claims the scanner to read dir. It says no when a scan is going on, which then reads dir
// before it ends.
func (s *FileScanner) beginFor(dir string) bool {
	s.mu.Lock()
	begin := !s.closed && !s.busy
	switch {
	case begin:
		s.busy = true
	case !s.closed && !slices.Contains(s.waiting, dir):
		s.waiting = append(s.waiting, dir)
	}
	s.mu.Unlock()
	if begin {
		s.scanStarted.tell(struct{}{})
	}
	return begin
}

// scanDirWhenReady is ScanDirectory, but when a scan is going on that one reads the folder.
func (s *FileScanner) scanDirWhenReady(dir string) error {
	if !s.beginFor(dir) {
		return nil
	}
	return s.readAndEnd(dir)
}

// readAndEnd is what follows beginFor.
func (s *FileScanner) readAndEnd(dir string) error {
	err := s.read([]string{dir})
	s.end(err)
	return err
}

// begin claims the scanner. Scans and the reading of a single folder change the same records, so
// they go one at a time.
func (s *FileScanner) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy {
		return false
	}
	s.busy = true
	return true
}

// end reads the folders that came to wait, frees the scanner and sets the timer for the next scan.
// After an error that is not before the shortest time between two scans, as what failed is still
// due and would be tried again at once.
func (s *FileScanner) end(err error) {
	for {
		s.mu.Lock()
		if len(s.waiting) == 0 || s.closed {
			break
		}
		dir := s.waiting[0]
		s.waiting = s.waiting[1:]
		s.mu.Unlock()
		s.scanStarted.tell(struct{}{})
		if failed := s.read([]string{dir}); failed != nil {
			log.Errorf(scanLog, "reading %s: %v", dir, failed) // whoever asked for it is gone
			err = failed
		}
	}
	s.busy = false
	if err != nil {
		s.scheduleLocked(rhythms[0].every)
	} else {
		s.scheduleLocked(0)
	}
	s.mu.Unlock()
	s.scanEnded.tell(struct{}{})
}

// scheduleLocked sets the timer for the next scan that is due, atLeast that much later.
func (s *FileScanner) scheduleLocked(atLeast time.Duration) {
	if s.timer != nil {
		s.timer.Stop()
	}
	if s.closed {
		return
	}
	prio, wait := nextScan(s.scanned, time.Now())
	s.timer = time.AfterFunc(max(wait, atLeast), func() {
		// When it is busy nothing is lost: the end of what goes on sets the timer again.
		if err := s.ScanByPriority(prio); err != nil && err != ErrBusy {
			log.Errorf(scanLog, "the regular scan failed: %v", err)
		}
	})
}

// readClasses reads the folders of a priority and higher ones, and notes the time for all of these.
func (s *FileScanner) readClasses(prio Priority) error {
	least := priorityValues[prio]
	docs, err := s.dirs.Find(store.Query{"priority": store.Doc{"$gte": least}})
	if err != nil {
		return err
	}
	folders := make([]string, len(docs))
	for i, d := range docs {
		folders[i] = d.GetString("path")
	}
	if err := s.read(folders); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	times := store.Doc{}
	s.mu.Lock()
	for class, value := range priorityValues {
		if value >= least {
			s.scanned[class] = now
		}
		times[string(class)] = float64(s.scanned[class])
	}
	s.mu.Unlock()
	return s.settings.Set(store.KeyLastFileSystemScanTimes, times)
}

// read brings the records of these folders up to date, and of the new ones that turn up in them.
func (s *FileScanner) read(folders []string) error {
	s.mu.Lock()
	s.progress = scanProgress{began: time.Now()}
	s.mu.Unlock()
	// All records at once: a query goes through every record there is, so one per folder would take
	// longer and longer as the library grows.
	known, err := s.records(store.Query{})
	if err != nil {
		return err
	}
	// A folder before the ones in it, whose paths are longer: when it is gone they need no look.
	slices.SortFunc(folders, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
	})
	folders = slices.Compact(folders)
	for len(folders) > 0 {
		dir := folders[0]
		folders = folders[1:]
		got, err := s.update(dir, known)
		if err != nil {
			return err
		}
		if got.gone {
			folders = slices.DeleteFunc(folders, func(f string) bool { return within(f, dir) })
		}
		folders = append(folders, got.newFolders...)
		s.mu.Lock()
		s.progress.folders++
		s.progress.files += got.files
		s.progress.media += got.media
		s.mu.Unlock()
	}
	return nil
}

// diffDirectory reads the one folder that the live watch saw a change in. It returns the folders
// that are new in it, whose contents still have to be read, and fresh when a file in it is being
// written, so that the watch comes back later. It does not count as a scan: OnBusy does not hear
// of it.
func (s *FileScanner) diffDirectory(dir string) (added []string, fresh bool, err error) {
	if !s.begin() {
		return nil, false, ErrBusy
	}
	defer func() { s.end(err) }()
	known, err := s.records(store.Query{"parentPath": folderKey(dir)})
	if err != nil {
		return nil, false, err
	}
	got, err := s.update(dir, known)
	return got.newFolders, got.writing, err
}

// records are the known files and folders, by the folder they are in (see folderKey).
type records struct{ files, folders map[string][]record }

type record struct {
	id   int64
	path string
	stat fileStat // of files
}

func (s *FileScanner) records(q store.Query) (records, error) {
	files, err := s.files.Find(q)
	if err != nil {
		return records{}, err
	}
	folders, err := s.dirs.Find(q)
	if err != nil {
		return records{}, err
	}
	byFolder := func(docs []store.Doc) map[string][]record {
		m := map[string][]record{}
		for _, d := range docs {
			in := d.GetString("parentPath")
			m[in] = append(m[in], record{d.GetID(), d.GetString("path"), statFromRecord(d)})
		}
		return m
	}
	return records{byFolder(files), byFolder(folders)}, nil
}

// updated is what reading a folder gave.
type updated struct {
	newFolders   []string
	gone         bool // the folder itself
	writing      bool // a file in it is being written, one that is not in the library yet included
	files, media int64
}

// update compares a folder with its records, corrects these and tells the listeners.
func (s *FileScanner) update(dir string, known records) (got updated, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.DebugfEvery(scanLog, "folder-gone:"+dir, time.Hour, "folder and what was in it dropped, as it cannot be read: %v", err)
		got.gone = true
		return got, s.forget(dir)
	}
	var folders []string
	files := map[string]foundFile{}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if e.IsDir() && !skipFolder(path) {
			folders = append(folders, path)
		}
		if !e.Type().IsRegular() { // links are not followed: they could lead back to here
			continue
		}
		got.files++
		if !scans(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue // removed in the meantime
		}
		shown, writing, finished := s.belongs(path, info)
		got.writing = got.writing || writing
		if shown {
			got.media++
			files[path] = foundFile{info, finished}
		}
	}
	writing, err := s.updateFiles(dir, files, known.files[folderKey(dir)])
	if err != nil {
		return got, err
	}
	got.writing = got.writing || writing
	got.newFolders, err = s.updateFolders(dir, folders, known.folders[folderKey(dir)])
	return got, err
}

type foundFile struct {
	info     os.FileInfo
	finished bool // see belongs
}

// updateFiles does so for the files of a folder. What is gone comes first, so that a file that was
// renamed is recognised when its new name is come across.
func (s *FileScanner) updateFiles(dir string, found map[string]foundFile, records []record) (writing bool, err error) {
	known := map[string]record{}
	for _, r := range records {
		_, twice := known[r.path]
		_, there := found[r.path]
		if !twice {
			known[r.path] = r
		}
		if there && !twice {
			continue
		}
		// A second record for one path, which races between scans have left, listed the file twice.
		if _, err := s.files.Remove(store.Query{"_id": r.id}); err != nil {
			return false, err
		}
		if !twice {
			s.dropDownload(r.path)
			s.stashRemoval(r.path, r.stat)
		}
	}
	for path, f := range found {
		now := statOf(path, f.info)
		before, isKnown := known[path]
		if !isKnown {
			if _, err := s.files.Insert(fileRecord(folderKey(dir), path, now)); err != nil {
				return false, err
			}
			if from := s.takePendingRemoval(now); from != "" && from != path {
				s.fileMoved.tell(fileMove{from, path})
				continue
			}
			// Another file came under the name of one that is still held back as gone: said later,
			// that would take the new one out of the library.
			s.flushPendingRemovalsUnder(path)
			s.fileAdded.tell(path)
			continue
		}
		changed := now.mtimeMS != before.stat.mtimeMS || now.size != before.stat.size
		if changed && !f.finished && time.Since(f.info.ModTime()) < modifiedSettleWindow {
			writing = true // its record stays as it is, so that the next look still sees the change
			continue
		}
		if changed {
			if _, err := s.files.Update(store.Query{"_id": before.id}, fileRecord(folderKey(dir), path, now)); err != nil {
				return false, err
			}
		}
		if f.finished {
			s.fileRemoved.tell(path)
			s.fileAdded.tell(path)
		} else if changed {
			s.fileModified.tell(path)
		}
	}
	return writing, nil
}

// updateFolders does so for the folders in a folder, and returns the new ones.
func (s *FileScanner) updateFolders(dir string, found []string, records []record) (added []string, err error) {
	known := map[string]bool{}
	for _, r := range records {
		known[r.path] = true
		// A folder that was renamed is gone too, and its files are new ones: to follow whole trees
		// around would be guessing.
		if !slices.Contains(found, r.path) {
			if err := s.forget(r.path); err != nil {
				return nil, err
			}
		}
	}
	for _, path := range found {
		if known[path] {
			continue
		}
		prio, ok := priorityOf(path)
		if !ok {
			continue
		}
		if _, err := s.dirs.Insert(store.Doc{"parentPath": folderKey(dir), "path": path, "isRootDirectory": false, "priority": priorityValues[prio]}); err != nil {
			return nil, err
		}
		s.rootWatcher.add(path)
		added = append(added, path)
	}
	return added, nil
}

// forget drops the records of all that was in a folder, and of the folder itself unless it is a
// root: that one stays until somebody removes it.
func (s *FileScanner) forget(dir string) error {
	// Files that wait for their new place to turn up do so no longer, and downloads are let go.
	s.flushPendingRemovalsUnder(dir)
	s.mu.Lock()
	maps.DeleteFunc(s.downloads, func(path string, _ bool) bool { return within(path, dir) })
	s.mu.Unlock()
	files, err := s.files.Find(store.Query{})
	if err != nil {
		return err
	}
	for _, d := range files {
		path := d.GetString("path")
		if !within(path, dir) {
			continue
		}
		if _, err := s.files.Remove(store.Query{"_id": d.GetID()}); err != nil {
			return err
		}
		s.fileRemoved.tell(path)
	}
	folders, err := s.dirs.Find(store.Query{})
	if err != nil {
		return err
	}
	for _, d := range slices.Backward(folders) { // recorded after the folder they are in
		path := d.GetString("path")
		if !within(path, dir) {
			continue
		}
		s.rootWatcher.remove(path)
		if path == dir && d.GetBool("isRootDirectory") {
			continue
		}
		if _, err := s.dirs.Remove(store.Query{"_id": d.GetID()}); err != nil {
			return err
		}
		s.folderRemoved.tell(path)
	}
	return nil
}

// folderKey is how a record names the folder it is in: with a separator at the end.
func folderKey(dir string) string {
	return strings.TrimSuffix(dir, string(filepath.Separator)) + string(filepath.Separator)
}

// within reports whether path is dir or something in it. Nothing is in "": taken for the top of the
// disk, removing a root without a name would drop all others.
func within(path, dir string) bool {
	return dir != "" && (path == dir || strings.HasPrefix(path, folderKey(dir)))
}
