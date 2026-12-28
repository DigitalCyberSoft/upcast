// Package fs looks at the computer for the folder picker and the admin page: what is in a folder,
// when that changes, and which drives there are. It also keeps the computer awake during a cast and
// opens its firewall for one.
package fs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Entry is a file or folder as the clients get it.
type Entry struct {
	Name           string `json:"name"` // with a separator at the end for a folder
	IsDirectory    bool   `json:"isDirectory"`
	IsSymbolicLink bool   `json:"isSymbolicLink"` // then the rest is about the link, not its target
	IsHidden       bool   `json:"isHidden"`
	Size           int64  `json:"size"`     // -1 when it is empty or not known
	Created        int64  `json:"created"`  // when its inode last changed, in ms; as Modified on Windows
	Modified       int64  `json:"modified"` // in ms
	Ext            string `json:"ext"`      // as written, without the dot; "" for a folder
	Type           string `json:"type"`
}

const (
	EntryTypeDirectory = "directory"
	EntryTypeVideo     = "video"
	EntryTypeAudio     = "audio"
	EntryTypeOther     = "other"
)

// The extensions of files that a folder list marks as video and audio, in lower case.
var (
	VideoExtensions = extensions("3gp avi divx flv m2ts m4v mkv mov mp4 mpeg mpg mts ogm ogv ts vob webm wmv")
	AudioExtensions = extensions("aac ac3 aiff flac m4a m4b mp3 oga ogg opus wav wma")
)

func extensions(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
}

// ReadDir lists a folder, or the home folder for "" and ".": folders first, both by name. It also
// returns the folder's full path and the separator in it.
func ReadDir(path string) (string, []Entry, string, error) {
	const sep = string(os.PathSeparator)
	if path == "" || path == "." {
		home, err := os.UserHomeDir()
		if err != nil {
			return path, []Entry{}, sep, err
		}
		path = home
	}
	path = filepath.Clean(path)
	files, err := os.ReadDir(path) // sorted by name
	if err != nil {
		return path, []Entry{}, sep, err
	}
	folders, others := []Entry{}, []Entry{}
	for _, f := range files {
		info, err := f.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue // removed since the folder was read
		}
		// Another error leaves an entry with a name only, like a network drive that is mounted but
		// away: it is there, and opening it tells what is wrong.
		e := Entry{Name: f.Name(), IsHidden: strings.HasPrefix(f.Name(), "."), IsSymbolicLink: f.Type()&os.ModeSymlink != 0, Size: -1}
		if err == nil {
			e.Created, e.Modified = ctimeMs(info), info.ModTime().UnixMilli()
			if info.Size() != 0 {
				e.Size = info.Size()
			}
		}
		if f.IsDir() {
			e.Name, e.IsDirectory, e.Type = e.Name+sep, true, EntryTypeDirectory
			folders = append(folders, e)
			continue
		}
		e.Ext = strings.TrimPrefix(filepath.Ext(strings.TrimPrefix(f.Name(), ".")), ".")
		e.Type = kindOf(e.Ext)
		others = append(others, e)
	}
	return path, append(folders, others...), sep, nil
}

func kindOf(ext string) string {
	ext = strings.ToLower(ext)
	switch {
	case VideoExtensions[ext]:
		return EntryTypeVideo
	case AudioExtensions[ext]:
		return EntryTypeAudio
	}
	return EntryTypeOther
}
