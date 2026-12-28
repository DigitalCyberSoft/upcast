package server

// opensubtitles_test.go drives the issue #100 server integration through the
// real /local-tracks, /opensubtitles/search and /opensubtitles/subtitle HTTP
// handlers, with the provider pointed at a mock OpenSubtitles XML-RPC server
// (Config.Endpoint). It proves: the local player advertises the remote source
// only when a file has no subtitle of its own and the provider is enabled; a
// search returns ranked candidates as JSON; and selecting one downloads and
// serves REAL WebVTT cues. No cast session exists (a.Media is nil).

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/subtitles/opensubtitles"
)

// osTestSRT has three cues: the shared SubRip converter deliberately drops the
// final cue of a file with no trailing index line (a documented fidelity quirk
// ported from the original app), so the two cues the test asserts survive.
const osTestSRT = "1\n00:00:01,000 --> 00:00:04,000\nHello from OpenSubtitles.\n\n" +
	"2\n00:00:05,000 --> 00:00:08,000\nThe remote source works.\n\n" +
	"3\n00:00:09,000 --> 00:00:12,000\nTrailing cue.\n"

// mockOpenSubtitlesXMLRPC answers LogIn + SearchSubtitles and serves the result
// zip - the wire shape verified live against api.opensubtitles.org.
func mockOpenSubtitlesXMLRPC(t *testing.T, srt string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var base string
	mux.HandleFunc("/xml-rpc", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/xml")
		switch s := string(body); {
		case strings.Contains(s, "LogIn"):
			io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct>`+
				`<member><name>token</name><value><string>TOK</string></value></member>`+
				`<member><name>status</name><value><string>200 OK</string></value></member>`+
				`</struct></value></param></params></methodResponse>`) //nolint:errcheck
		case strings.Contains(s, "SearchSubtitles"):
			io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct>`+
				`<member><name>status</name><value><string>200 OK</string></value></member>`+
				`<member><name>data</name><value><array><data><value><struct>`+
				`<member><name>MatchedBy</name><value><string>moviehash</string></value></member>`+
				`<member><name>IDSubtitleFile</name><value><string>777</string></value></member>`+
				`<member><name>SubFileName</name><value><string>Sample.2024.srt</string></value></member>`+
				`<member><name>SubFormat</name><value><string>srt</string></value></member>`+
				`<member><name>ISO639</name><value><string>en</string></value></member>`+
				`<member><name>MovieName</name><value><string>Sample Movie</string></value></member>`+
				`<member><name>MovieKind</name><value><string>movie</string></value></member>`+
				`<member><name>SubDownloadsCnt</name><value><string>9999</string></value></member>`+
				`<member><name>SubRating</name><value><string>8.0</string></value></member>`+
				`<member><name>ZipDownloadLink</name><value><string>`+base+`/dl</string></value></member>`+
				`</struct></value></data></array></value></member>`+
				`</struct></value></param></params></methodResponse>`) //nolint:errcheck
		default:
			http.Error(w, "bad", http.StatusBadRequest)
		}
	})
	mux.HandleFunc("/dl", func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		nfo, _ := zw.Create("info.nfo")
		nfo.Write([]byte("skip me")) //nolint:errcheck
		sub, _ := zw.Create("Sample.2024.srt")
		sub.Write([]byte(srt)) //nolint:errcheck
		zw.Close()             //nolint:errcheck
		w.Header().Set("Content-Type", "application/zip")
		w.Write(buf.Bytes()) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	base = srv.URL
	return srv
}

// osTestApp builds a bare App resolving one temp media file (no sidecar, no
// embedded subs) with the OpenSubtitles provider pointed at the mock.
func osTestApp(t *testing.T, mockURL string, enabled bool) (*App, string) {
	t.Helper()
	dir := t.TempDir()
	name := "movie.mkv"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("not a real video, no subtitles here"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &App{ResolveFile: func(n string) (string, bool) {
		if n == name {
			return path, true
		}
		return "", false
	}}
	a.OpenSubtitles = opensubtitles.New(opensubtitles.Config{
		Enabled: enabled, Endpoint: mockURL + "/xml-rpc", Languages: []string{"en"},
	})
	return a, name
}

func TestLocalTracksAdvertisesRemote(t *testing.T) {
	srv := mockOpenSubtitlesXMLRPC(t, osTestSRT)
	defer srv.Close()
	a, name := osTestApp(t, srv.URL, true)

	rec := httptest.NewRecorder()
	a.handleLocalTracks(rec, httptest.NewRequest(http.MethodGet, "/local-tracks?name="+name, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var body struct {
		Subtitle []interface{} `json:"subtitle"`
		Remote   struct {
			Available bool   `json:"available"`
			Provider  string `json:"provider"`
		} `json:"remote"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Subtitle) != 0 {
		t.Errorf("expected no local subtitle rows, got %d", len(body.Subtitle))
	}
	if !body.Remote.Available || body.Remote.Provider != "OpenSubtitles" {
		t.Errorf("remote not advertised: %+v", body.Remote)
	}
}

func TestLocalTracksNoRemoteWhenDisabled(t *testing.T) {
	a, name := osTestApp(t, "http://127.0.0.1:1", false) // disabled: endpoint never hit
	rec := httptest.NewRecorder()
	a.handleLocalTracks(rec, httptest.NewRequest(http.MethodGet, "/local-tracks?name="+name, nil))
	if strings.Contains(rec.Body.String(), "\"remote\"") {
		t.Errorf("disabled provider must not advertise remote: %s", rec.Body.String())
	}
}

// TestOpenSubtitlesSearchAndDownloadHTTP is the end-to-end server proof: a
// search over the handler returns the candidate, and downloading it serves real
// WebVTT cues.
func TestOpenSubtitlesSearchAndDownloadHTTP(t *testing.T) {
	srv := mockOpenSubtitlesXMLRPC(t, osTestSRT)
	defer srv.Close()
	a, name := osTestApp(t, srv.URL, true)

	// Search.
	rec := httptest.NewRecorder()
	a.handleOpenSubtitlesSearch(rec, httptest.NewRequest(http.MethodGet, "/opensubtitles/search?name="+name+"&lang=en", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("search status %d: %s", rec.Code, rec.Body.String())
	}
	var sr struct {
		Success bool   `json:"success"`
		Backend string `json:"backend"`
		Results []struct {
			ID        string `json:"id"`
			Title     string `json:"title"`
			Language  string `json:"language"`
			MatchedBy string `json:"matchedBy"`
			HashMatch bool   `json:"hashMatch"`
			Downloads int    `json:"downloads"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sr); err != nil {
		t.Fatal(err)
	}
	if sr.Backend != "xmlrpc" {
		t.Errorf("backend=%q, want xmlrpc", sr.Backend)
	}
	if len(sr.Results) != 1 {
		t.Fatalf("got %d results, want 1", len(sr.Results))
	}
	r0 := sr.Results[0]
	if r0.Title != "Sample Movie" || r0.Language != "en" || !r0.HashMatch || r0.Downloads != 9999 {
		t.Errorf("result fields off: %+v", r0)
	}

	// Download → WebVTT.
	rec2 := httptest.NewRecorder()
	a.handleOpenSubtitlesSubtitle(rec2, httptest.NewRequest(http.MethodGet, "/opensubtitles/subtitle?id="+r0.ID, nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("subtitle status %d: %s", rec2.Code, rec2.Body.String())
	}
	if ct := rec2.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/vtt") {
		t.Errorf("content-type=%q", ct)
	}
	vtt := rec2.Body.String()
	if !strings.HasPrefix(vtt, "WEBVTT") {
		t.Errorf("missing WEBVTT header:\n%s", vtt)
	}
	if !strings.Contains(vtt, "Hello from OpenSubtitles.") || !strings.Contains(vtt, "The remote source works.") {
		t.Errorf("missing real cue text:\n%s", vtt)
	}
	if !strings.Contains(vtt, "00:00:01.000 --> 00:00:04.000") {
		t.Errorf("SRT timing not converted to WebVTT:\n%s", vtt)
	}
}

func TestOpenSubtitlesSearchDisabled404(t *testing.T) {
	a, name := osTestApp(t, "http://127.0.0.1:1", false)
	rec := httptest.NewRecorder()
	a.handleOpenSubtitlesSearch(rec, httptest.NewRequest(http.MethodGet, "/opensubtitles/search?name="+name, nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("disabled search status %d, want 404", rec.Code)
	}
	rec2 := httptest.NewRecorder()
	a.handleOpenSubtitlesSubtitle(rec2, httptest.NewRequest(http.MethodGet, "/opensubtitles/subtitle?id=x", nil))
	if rec2.Code != http.StatusNotFound {
		t.Errorf("disabled subtitle status %d, want 404", rec2.Code)
	}
}
