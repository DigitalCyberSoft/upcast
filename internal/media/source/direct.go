package source

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// DirectMediaSource plays a file as it is: the device loads it over HTTP and asks for the parts it
// needs.
type DirectMediaSource struct {
	sourceBase
	file     *os.File // open from Start to Stop
	decision Decision
	// FrontierFor (issue #43) returns the live safe contiguous prefix of an
	// in-progress download for a path (0 when the file is not one). When
	// set, every response - ranged or full - is capped to that prefix,
	// recomputed per request so the servable region grows as the download
	// proceeds: the cast device can never pull past written bytes. Wired by
	// the media factory (loader.FrontierFor, set by the session manager).
	FrontierFor func(path string) (int64, bool)
}

// Decision says why the file is played this way.
func (s *DirectMediaSource) Decision() Decision { return s.decision }

// AudioTrack is the track a device plays of itself, the first one; nil when there is no sound.
func (s *DirectMediaSource) AudioTrack() *AudioTrack {
	if len(s.info.AudioTracks) == 0 {
		return nil
	}
	return &s.info.AudioTracks[0]
}

// Start opens the file. The device goes to startTime by itself.
func (s *DirectMediaSource) Start(_ float64, cb func(err error, mediaID string)) {
	f, err := os.Open(s.Path())
	id := ""
	if err == nil {
		s.file, id = f, s.ID()
	}
	if cb != nil {
		cb(err, id)
	}
}

// Stop closes the file.
func (s *DirectMediaSource) Stop(cb func()) {
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
	if cb != nil {
		cb()
	}
}

// SeekSeconds has nothing to do: the device asks for another part of the file.
func (s *DirectMediaSource) SeekSeconds(_ float64, cb func()) {
	if cb != nil {
		cb()
	}
}

// HandleMediaRequest serves the file or a part of it.
//
// A file that is still being downloaded is served as if it ended where the download is, and longer
// with each request (issue #43). A part beyond that gets 416 with the length there is so far, which
// tells a device that seeks too far to wait, where zeros would look to it like a broken film.
func (s *DirectMediaSource) HandleMediaRequest(w http.ResponseWriter, r *http.Request) {
	f := s.file
	if f == nil {
		http.Error(w, "not playing", http.StatusInternalServerError)
		return
	}
	fi, err := f.Stat()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	size := fi.Size()
	there := size
	if s.FrontierFor != nil {
		if n, ok := s.FrontierFor(s.Path()); ok && n > 0 {
			there = min(there, n)
		}
	}
	h := w.Header()
	h.Set("Content-Type", contentTypeByPath(s.Path()))
	h.Set("Accept-Ranges", "bytes")

	start, end, status := int64(0), there-1, http.StatusOK
	if asked := r.Header.Get("Range"); asked != "" {
		start, end, err = parseRange(asked, size)
		if err != nil || start > end || start >= size {
			h.Set("Content-Length", strconv.FormatInt(size, 10)) // and not 416, see TestDirectServingInvalidRange
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if start >= there {
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", there))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		end, status = min(end, there-1), http.StatusPartialContent
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, there))
	}
	h.Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.WriteHeader(status)
	// Read by position: devices load several parts at once, and seeking the one open file for each
	// would mix them up. An error is the device hanging up, as it does whenever it seeks.
	io.Copy(w, io.NewSectionReader(f, start, end-start+1))
}

// parseRange reads "bytes=100-200", or "bytes=100-" for all from there on. The end is not checked
// against the size.
func parseRange(header string, size int64) (start, end int64, err error) {
	spec, isBytes := strings.CutPrefix(header, "bytes=")
	from, to, isRange := strings.Cut(spec, "-")
	if !isBytes || !isRange {
		return 0, 0, errors.New("not a range of bytes")
	}
	if start, err = strconv.ParseInt(strings.TrimSpace(from), 10, 64); err != nil {
		return 0, 0, err
	}
	if to = strings.TrimSpace(to); to == "" {
		return start, size - 1, nil
	}
	end, err = strconv.ParseInt(to, 10, 64)
	return start, end, err
}

// GetFontCSS has no fonts: they are only taken out of a file that is transcoded.
func (s *DirectMediaSource) GetFontCSS() (string, []FontFace) { return "", nil }

// HandleFontRequest has none to serve either.
func (s *DirectMediaSource) HandleFontRequest(_ string, w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotFound)
}

// contentTypeByPath is the MIME type of a file by its extension.
func contentTypeByPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v", ".mov", ".qt", ".3gp", ".3g2":
		return "video/mp4"
	case ".mkv", ".mk3d", ".mka", ".mks":
		return "video/x-matroska"
	case ".webm":
		return "video/webm"
	case ".avi":
		return "video/x-msvideo"
	case ".ts", ".m2t", ".mts", ".m2s":
		return "video/mp2t"
	case ".ogv", ".ogm", ".ogg":
		return "video/ogg"
	case ".wmv":
		return "video/x-ms-wmv"
	case ".flv":
		return "video/x-flv"
	case ".mp3", ".mp2":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".aac", ".a52", ".m2a", ".mpa":
		return "audio/aac"
	case ".flac":
		return "audio/flac"
	case ".wav":
		return "audio/wav"
	case ".wma":
		return "audio/x-ms-wma"
	case ".oga", ".opus":
		return "audio/ogg"
	case ".jpeg", ".jpg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	}
	return "video/mp4"
}
