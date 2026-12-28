package library

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

// scanplaces.go has the rules for what the scanner reads: which files, which folders, and how often.

// partialExt are the extensions that programs give a file while they download it, and take off when
// it is done: Firefox and Transmission, Internet Explorer and the first Edge, Chrome, Opera,
// uTorrent (two), qBittorrent, BitComet.
var partialExt = set("part partial crdownload opdownload !ut utpart !qb bc!")

// extOf is the extension of a file in lower case, without the dot.
func extOf(name string) string { return strings.ToLower(strings.TrimPrefix(filepath.Ext(name), ".")) }

func isPartialExt(ext string) bool { return partialExt[strings.ToLower(strings.TrimPrefix(ext, "."))] }

// scans reports whether the scanner looks at a file with this name.
func scans(name string) bool {
	ext := extOf(name)
	return !strings.HasPrefix(name, ".") && (videoExt[ext] || audioExt[ext] || subExt[ext] || partialExt[ext])
}

// Folders of the system, which nobody keeps videos in and which can hold a great many files. They
// are written with slashes and without a drive letter; ~ is the home folder.
//
// A folder is left out when it is one of these, not when it is inside one: somebody who adds
// /srv/media wants to see what is in it. /run is not among them, as disks that are plugged in are at
// /run/media.
var (
	// The Filesystem Hierarchy Standard, and where snapd puts its packages.
	excludedLinux = []string{
		"/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/libx32", "/opt", "/proc",
		"/root", "/sbin", "/srv", "/sys", "/tmp", "/usr", "/var", "/snap",
	}
	excludedDarwin = []string{"/Applications", "/Library", "/System", "~/Applications", "~/Library"}
	// In lower case, as Windows does not tell the cases apart.
	excludedWindows = []string{
		"/windows", "/windows.old", "/$windows.~bt", "/$winreagent", "/program files",
		"/program files (x86)", "/programdata", "/perflogs", "/recovery", "/boot", "/$recycle.bin",
		"/system volume information", "/users/default", "/users/all users", "~/application data",
		"~/local settings",
	}
	// Left out wherever they are: what npm installs, and what fsck found.
	excludedAnywhere = set("node_modules lost+found")
)

// skipFolder reports whether a scan passes by a folder: a hidden one or one of the system.
func skipFolder(dir string) bool {
	name := filepath.Base(dir)
	if strings.HasPrefix(name, ".") || excludedAnywhere[name] {
		return true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "" // no home folder, so nothing is in it
	}
	switch runtime.GOOS {
	case "windows":
		if drive := filepath.VolumeName(dir); len(drive) != 2 {
			return false // on another computer
		}
		return strings.EqualFold(name, "AppData") || systemFolder(excludedWindows, slashed(home), slashed(dir))
	case "darwin":
		return systemFolder(excludedDarwin, home, dir)
	}
	return systemFolder(excludedLinux, home, dir)
}

// slashed is a Windows folder the way excludedWindows has them.
func slashed(dir string) string {
	return strings.ToLower(filepath.ToSlash(dir[len(filepath.VolumeName(dir)):]))
}

func systemFolder(list []string, home, dir string) bool {
	if rest, ok := strings.CutPrefix(dir, home+"/"); ok && home != "" && slices.Contains(list, "~/"+rest) {
		return true
	}
	return slices.Contains(list, dir)
}

// Priority is how likely new files are in a folder, which decides how often it is read. The names
// are in the settings, with the time of the last scan, and their values in the folder records.
type Priority string

const (
	PriorityVeryLikely Priority = "VERY_LIKELY"
	PriorityLikely     Priority = "LIKELY"
	PriorityProbable   Priority = "PROBABLE"
	PriorityUnlikely   Priority = "UNLIKELY"
)

var priorityValues = map[Priority]float64{
	PriorityVeryLikely: 3,
	PriorityLikely:     2,
	PriorityProbable:   1,
	PriorityUnlikely:   0,
}

const day = 24 * time.Hour

// rhythms says how often a folder is read by how long ago something changed in it. The live watch
// (rootwatcher.go) sees most changes at once; this is for what it misses: folders past its limit,
// network drives, whose changes the system does not report, and events that were lost.
var rhythms = []struct {
	class   Priority
	changed time.Duration // up to this long ago
	every   time.Duration
}{
	{PriorityVeryLikely, day, 5 * time.Minute},
	{PriorityLikely, 30 * day, time.Hour},
	{PriorityProbable, 365 * day, day},
	{PriorityUnlikely, 0, 7 * day}, // all others
}

// collecting are words in the names of folders that things keep being added to, so that the age of
// what is in them says nothing: what the systems and download programs call them, and how the
// manuals of media servers divide a library. They count as whole words: the HDTV in the name of a
// recording does not make its folder one for TV.
var (
	collecting = set("download downloads torrent torrents incomplete video videos movies films tv shows tvshows anime music media")
	nameWord   = regexp.MustCompile(`[a-z]+`)
)

func isCollecting(dir string) bool {
	words := nameWord.FindAllString(strings.ToLower(filepath.Base(dir)), -1)
	return slices.ContainsFunc(words, func(w string) bool { return collecting[w] })
}

// collectingMax is how many files such a folder may have. Reading it takes a question per file,
// which is a trip over the network when it is on another computer.
const collectingMax = 1000

// priorityOf decides how often a folder is read. ok is false when there is nothing in it yet, or it
// cannot be read: then it is not recorded, and looked at again whenever its parent is read.
func priorityOf(dir string) (class Priority, ok bool) {
	info, err := os.Stat(dir)
	if err != nil {
		return "", false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	changed := info.ModTime()
	files, folders := 0, 0
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue // removed in the meantime
		}
		if info.ModTime().After(changed) {
			changed = info.ModTime()
		}
		if e.IsDir() {
			folders++
		} else if scans(e.Name()) {
			files++
		}
	}
	if files <= collectingMax && isCollecting(dir) {
		return PriorityVeryLikely, true
	}
	if files+folders == 0 {
		return "", false
	}
	for _, r := range rhythms {
		if time.Since(changed) < r.changed {
			return r.class, true
		}
	}
	return PriorityUnlikely, true
}

// nextScan says which folders are to be read next, and when. The class that is read most often sets
// the pace, and a scan takes along every class that is due by then: scanned has the time of the last
// scan of each, in milliseconds.
func nextScan(scanned map[Priority]int64, now time.Time) (Priority, time.Duration) {
	due := func(i int) time.Duration {
		wait := rhythms[i].every - now.Sub(time.UnixMilli(scanned[rhythms[i].class]))
		return min(max(wait, 0), rhythms[i].every) // more when the clock was set back
	}
	wait := due(0)
	for i := len(rhythms) - 1; i > 0; i-- {
		if due(i) <= wait {
			return rhythms[i].class, wait
		}
	}
	return rhythms[0].class, wait
}
