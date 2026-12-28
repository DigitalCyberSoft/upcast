package server

// opensubtitles.go wires the remote OpenSubtitles provider (issue #100) into
// the local "This device" player's subtitle selector. It is the session-
// independent counterpart of the /local-subtitle + /local-tracks surfaces
// (#113): /opensubtitles/search returns ranked candidates for a library file
// with no embedded/sidecar subtitle of its own, and /opensubtitles/subtitle
// downloads one and serves it as WebVTT through the same subtitle pipeline the
// local tracks use. Both endpoints answer 404 when the provider is disabled -
// the offline/no-phone-home gate (OPEN_SUBTITLES_ENABLED && !METADATA_OFFLINE).

import (
	"net/http"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/metadata"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles/opensubtitles"
)

// osResultRow is one search hit as the PWA renders it (the same row shape as
// the local subtitle selector: a title + language, plus the opaque id the
// download endpoint takes back).
type osResultRow struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Language  string `json:"language,omitempty"`
	Format    string `json:"format,omitempty"`
	MatchedBy string `json:"matchedBy,omitempty"`
	Downloads int    `json:"downloads,omitempty"`
	HashMatch bool   `json:"hashMatch,omitempty"`
}

// handleOpenSubtitlesSearch answers GET /opensubtitles/search?name=<basename>
// [&lang=<iso>] with ranked remote subtitle candidates for a library file. It
// computes the OpenSubtitles moviehash from the resolved file so hash matches
// rank first (strictly better than a search by size only). 404 when
// the provider is disabled or the file does not resolve.
func (a *App) handleOpenSubtitlesSearch(w http.ResponseWriter, r *http.Request) {
	if !a.OpenSubtitles.Enabled() || a.ResolveFile == nil {
		http.NotFound(w, r)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	mediaPath, ok := a.ResolveFile(name)
	if !ok {
		http.NotFound(w, r)
		return
	}

	req := opensubtitles.SearchRequest{Query: name}
	// moviehash + size (best effort - a read failure just falls back to the
	// filename query, which still works).
	if h, err := metadata.MovieHash(mediaPath); err == nil {
		req.MovieHash = h
		if info, err := os.Stat(mediaPath); err == nil {
			req.MovieByteSize = info.Size()
		}
	}
	if lang := strings.TrimSpace(r.URL.Query().Get("lang")); lang != "" {
		req.Languages = []string{strings.ToLower(lang)}
	}

	results, err := a.OpenSubtitles.Search(r.Context(), req)
	if err != nil {
		// Offline stance: a remote failure is not fatal - report an empty set
		// so the UI silently falls back to "no online subtitles found".
		log.Debugf(ns, "opensubtitles search %q: %v", name, err)
		w.Header().Set("Access-Control-Allow-Origin", "*")
		writeJSON(w, map[string]interface{}{"success": true, "results": []osResultRow{}, "error": "search-failed"})
		return
	}

	rows := make([]osResultRow, 0, len(results))
	for _, res := range results {
		rows = append(rows, osResultRow{
			ID:        res.ID,
			Title:     osTitle(res),
			Language:  res.Language,
			Format:    res.Format,
			MatchedBy: res.MatchedBy,
			Downloads: res.Downloads,
			HashMatch: res.HashMatch,
		})
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, map[string]interface{}{
		"success":  true,
		"provider": "OpenSubtitles",
		"backend":  a.OpenSubtitles.Backend(),
		"results":  rows,
	})
}

// handleOpenSubtitlesSubtitle answers GET /opensubtitles/subtitle?id=<opaque>
// by downloading the chosen result and serving it as WebVTT (the id must come
// from a prior /opensubtitles/search on this server - the provider resolves it
// from its in-memory cache). 404 when disabled; 502 when the download or
// conversion fails.
func (a *App) handleOpenSubtitlesSubtitle(w http.ResponseWriter, r *http.Request) {
	if !a.OpenSubtitles.Enabled() {
		http.NotFound(w, r)
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		http.NotFound(w, r)
		return
	}
	data, format, err := a.OpenSubtitles.Download(r.Context(), id)
	if err != nil {
		log.Debugf(ns, "opensubtitles download %q: %v", id, err)
		http.Error(w, "download failed", http.StatusBadGateway)
		return
	}
	vtt, err := osToVTT(data, format)
	if err != nil {
		log.Debugf(ns, "opensubtitles convert %q: %v", id, err)
		http.Error(w, "convert failed", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Write(ensureVTTHeader(vtt)) //nolint:errcheck
}

// osToVTT decodes downloaded subtitle bytes (UTF-8 when valid, else the
// windows-1252 default the pipeline assumes) and converts them to WebVTT via
// the shared converter.
func osToVTT(data []byte, format string) ([]byte, error) {
	encoding := subtitles.DefaultEncoding
	if utf8.Valid(data) {
		encoding = "utf-8"
	}
	text, err := subtitles.Decode(data, encoding)
	if err != nil {
		return nil, err
	}
	f := subtitles.Format(strings.ToLower(format))
	if f == "" {
		f = subtitles.FormatSRT
	}
	return subtitles.Convert(text, f, nil, subtitles.DefaultFPS)
}

// osTitle is the display label for a result: the movie/episode name (with
// SxxEyy for episodes) when known, else the subtitle filename.
func osTitle(r opensubtitles.Result) string {
	name := strings.TrimSpace(r.VideoName)
	if name == "" {
		return r.Filename
	}
	if strings.EqualFold(r.VideoType, "episode") && r.Season != "" && r.Episode != "" {
		return name + " S" + r.Season + "E" + r.Episode
	}
	return name
}
