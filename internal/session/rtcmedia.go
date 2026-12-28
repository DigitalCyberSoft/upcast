package session

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/DigitalCyberSoft/upcast/internal/library"
)

// rtcMediaResolver maps a contract mediaId (a library file path) to an absolute
// on-disk path for the WebRTC media leg (issue #49 milestone 2). It is the
// internal/rtc.MediaResolver the manager wires so the rtc package stays
// decoupled from the library.
//
// Fail-closed by construction: the resolved path must live inside a watched
// library root and point at an existing regular file, or ok is false and the
// offer is answered control-only. This is the only thing standing between an
// authorized remote peer and an arbitrary-file read, so it validates the root
// containment on the cleaned absolute path (defeating "..", symlink-free).
type rtcMediaResolver struct{ lib *library.MediaLibrary }

// ResolveMedia implements rtc.MediaResolver.
func (r rtcMediaResolver) ResolveMedia(mediaID string) (string, bool) {
	if mediaID == "" || r.lib == nil {
		return "", false
	}
	// The HLS source appends ".m3u8" to its id; strip it so a phone that reused
	// a cast mediaId still resolves to the underlying file.
	id := strings.TrimSuffix(mediaID, ".m3u8")
	clean := filepath.Clean(id)
	if !filepath.IsAbs(clean) {
		return "", false
	}
	roots, err := r.lib.GetWatchedDirectories()
	if err != nil {
		return "", false
	}
	for _, root := range roots {
		root = filepath.Clean(root)
		if clean != root && !strings.HasPrefix(clean, root+string(filepath.Separator)) {
			continue
		}
		if fi, err := os.Stat(clean); err == nil && fi.Mode().IsRegular() {
			return clean, true
		}
		return "", false
	}
	return "", false
}
