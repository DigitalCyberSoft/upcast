package localhls

import (
	"os"
	"path/filepath"
)

// minWorkFree is the free space a filesystem needs to take a new session's
// segments. A copy session keeps about a minute ahead and half a minute behind
// (tens of MB), so this is ample headroom, not an estimate.
const minWorkFree = 1 << 30

// workParents lists where a plan may make its work root, best first: the temp
// dir (tmpfs here: fast, no disk wear), then a directory in the user's cache on
// disk. /dev/shm is not offered: it draws on the same memory as a tmpfs /tmp.
func workParents() []string {
	out := []string{os.TempDir()}
	if c, err := userCacheDir(); err == nil {
		out = append(out, filepath.Join(c, "upcast", "localhls"))
	}
	return out
}

// pickWorkParent returns the first workParents entry with minWorkFree free.
// Another program filling /tmp stopped a cast mid-episode: ffmpeg could not
// write the next segment, so every retry failed the same way. When none has room, it returns the temp dir.
func pickWorkParent() string {
	ps := workParents()
	for _, p := range ps {
		if err := os.MkdirAll(p, 0o700); err != nil {
			continue
		}
		if free, ok := freeSpace(p); !ok || free >= minWorkFree {
			return p
		}
	}
	return ps[0]
}

// lowSpace reports whether dir's filesystem has less than minWorkFree free.
func lowSpace(dir string) bool {
	free, ok := freeSpace(dir)
	return ok && free < minWorkFree
}

// userCacheDir is os.UserCacheDir, swappable so a test can point the cache
// root at a temp dir on every OS (XDG_CACHE_HOME is ignored on macOS and
// Windows).
var userCacheDir = os.UserCacheDir

// freeSpace is freeBytes, swappable so a test can fill a filesystem.
var freeSpace = freeBytes
