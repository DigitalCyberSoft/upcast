package session

// subbackend.go implements the media.SubtitleBackend surface (/subtitles /subtitle-styles /subtitle-fonts routes): the WebVTT rendering
// the cast device fetches for native tracks, the default style CSS and the
// font list. Wave 1 left this interface unimplemented; the integration wires
// it over the TracksManager + the media source's subtitle extraction.

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
	"github.com/DigitalCyberSoft/upcast/internal/store"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
)

// subBackend serves the session's subtitle routes.
type subBackend struct {
	ds *DesktopSession
}

// installSubtitleBackend wires the backend onto the playback controller.
func (ds *DesktopSession) installSubtitleBackend() {
	ds.pc.SetSubtitleBackend(&subBackend{ds: ds})
}

// HandleSubtitleRequest serves WebVTT for a track: ?identifier= names a track of the TracksManager.
func (b *subBackend) HandleSubtitleRequest(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("identifier")
	track := b.ds.tracks.TrackByID(id)
	if track == nil {
		http.NotFound(w, r)
		return
	}
	encoding := b.encoding()
	offset := b.ds.SubtitleOffset()
	switch track.Type {
	case subtitles.TrackTypeExternal:
		data, err := subtitles.RenderTrackFile(track.Track, encoding, offset)
		if err != nil {
			log.Debugf(ns, "subtitles: render %s: %v", track.Track, err)
			http.NotFound(w, r)
			return
		}
		serveVTT(w, data)
	case subtitles.TrackTypeInternal:
		b.serveInternalTrack(w, r, track)
	default:
		// remote tracks need a download; not ported (offline).
		http.NotFound(w, r)
	}
}

// serveInternalTrack streams an embedded subtitle track out of the HLS
// transcode. Direct sources cannot
// extract embedded subs without ffmpeg - 404 (deviation, see report).
func (b *subBackend) serveInternalTrack(w http.ResponseWriter, r *http.Request, track *subtitles.Track) {
	src := b.ds.pc.Source()
	hls, ok := src.(*source.TranscodeMediaSource)
	if !ok {
		http.NotFound(w, r)
		return
	}
	trackID, err := parseTrackID(track.Track)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	lines, stop, err := hls.OpenSubtitleFile(trackID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer stop()
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for line := range lines {
		if _, err := w.Write([]byte(line + "\n")); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// HandleSubtitleStyleRequest serves the default subtitle style CSS (module
// 55 SUBTITLE_STYLES_READY -> uploadSubtitleStyles): the @font-face rules
// for attached fonts plus the SUBTITLE_DEFAULT_STYLES setting mapped to a
// `::cue` rule (issue #30 - the hardcoded literal is gone). The stock
// default receiver does not fetch this route (it uses media.textTrackStyle
// instead), but a future custom receiver gets the same setting here.
func (b *subBackend) HandleSubtitleStyleRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	src := b.ds.pc.Source()
	if src != nil {
		css, _ := src.GetFontCSS()
		w.Write([]byte(css))
	}
	w.Write([]byte(b.ds.subtitleStyle().CueCSS()))
}

// HandleSubtitleFontRequest serves the attached-font list.
func (b *subBackend) HandleSubtitleFontRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	var fonts []source.FontFace
	if src := b.ds.pc.Source(); src != nil {
		_, fonts = src.GetFontCSS()
	}
	json.NewEncoder(w).Encode(fonts) //nolint:errcheck
}

// encoding returns the SUBTITLE_ENCODING setting (default windows-1252).
func (b *subBackend) encoding() string {
	if v, err := b.ds.st.Settings().Get(store.KeySubtitleEncoding); err == nil {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return "windows-1252"
}

func serveVTT(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(data)
}

func parseTrackID(s string) (int, error) {
	return strconv.Atoi(s)
}
