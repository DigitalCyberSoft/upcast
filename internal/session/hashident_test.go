package session

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/metadata"
	"github.com/DigitalCyberSoft/upcast/internal/subtitles/opensubtitles"
)

// hashident_test.go proves the OpenSubtitles identity fallback: when a file has
// no moviehash match, the release-name tag / free-text query still yields an
// IMDb id (the fix for titles like Guy Ritchie's The Covenant whose hash is
// unknown and whose name search returns the wrong film).

func TestOSHashIdentifierTagFallback(t *testing.T) {
	var sawReleaseName bool
	mux := http.NewServeMux()
	mux.HandleFunc("/xml-rpc", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		w.Header().Set("Content-Type", "text/xml")
		if strings.Contains(s, "<methodName>LogIn</methodName>") {
			io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct>`+
				`<member><name>token</name><value><string>TOK</string></value></member>`+
				`<member><name>status</name><value><string>200 OK</string></value></member>`+
				`</struct></value></param></params></methodResponse>`) //nolint:errcheck
			return
		}
		// The search must carry the release name (tag / free-text), since the
		// moviehash yields nothing for this title.
		if strings.Contains(s, "Covenant") {
			sawReleaseName = true
		}
		// One tag match with IDMovieImdb and NO moviehash match.
		io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct>`+
			`<member><name>status</name><value><string>200 OK</string></value></member>`+
			`<member><name>data</name><value><array><data>`+
			`<value><struct>`+
			`<member><name>MatchedBy</name><value><string>tag</string></value></member>`+
			`<member><name>IDSubtitleFile</name><value><string>77</string></value></member>`+
			`<member><name>ZipDownloadLink</name><value><string>http://x/77</string></value></member>`+
			`<member><name>MovieKind</name><value><string>movie</string></value></member>`+
			`<member><name>MovieName</name><value><string>The Covenant</string></value></member>`+
			`<member><name>IDMovieImdb</name><value><string>6224714</string></value></member>`+
			`</struct></value>`+
			`</data></array></value></member>`+
			`</struct></value></param></params></methodResponse>`) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "Guy.Ritchies.The.Covenant.2023.720p.AMZN.WEBRip.x264-GalaxyRG.mkv")
	if err := os.WriteFile(path, []byte("some movie bytes for hashing"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := opensubtitles.New(opensubtitles.Config{Enabled: true, Endpoint: srv.URL + "/xml-rpc", UserAgent: "upcast v-test"})
	h := newOSHashIdentifier(prov)
	id, ok := h.IdentifyByHash(path)
	if !ok {
		t.Fatal("identity not resolved from the tag fallback")
	}
	if !sawReleaseName {
		t.Fatal("search did not include the release-name tag/query")
	}
	if id.MovieIMDB != metadata.NormalizeIMDbID("6224714") || id.MovieIMDB != "tt6224714" {
		t.Fatalf("MovieIMDB = %q, want tt6224714", id.MovieIMDB)
	}
}

// TestOSHashIdentifierMajorityVote - one mislabeled moviehash entry (a "Plane"
// subtitle uploaded against this file's hash) is outvoted by the consistent
// majority that identify the film correctly (the real Covenant case).
func TestOSHashIdentifierMajorityVote(t *testing.T) {
	row := func(name, imdb string) string {
		return `<value><struct>` +
			`<member><name>MatchedBy</name><value><string>moviehash</string></value></member>` +
			`<member><name>IDSubtitleFile</name><value><string>` + imdb + `</string></value></member>` +
			`<member><name>ZipDownloadLink</name><value><string>http://x/` + imdb + `</string></value></member>` +
			`<member><name>MovieKind</name><value><string>movie</string></value></member>` +
			`<member><name>MovieName</name><value><string>` + name + `</string></value></member>` +
			`<member><name>IDMovieImdb</name><value><string>` + imdb + `</string></value></member>` +
			`</struct></value>`
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/xml-rpc", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/xml")
		if strings.Contains(string(body), "<methodName>LogIn</methodName>") {
			io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct><member><name>token</name><value><string>T</string></value></member><member><name>status</name><value><string>200 OK</string></value></member></struct></value></param></params></methodResponse>`) //nolint:errcheck
			return
		}
		// One outlier "Plane" first, then three "The Covenant".
		io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct>`+
			`<member><name>status</name><value><string>200 OK</string></value></member>`+
			`<member><name>data</name><value><array><data>`+
			row("Plane", "5884796")+row("The Covenant", "4873118")+row("The Covenant", "4873118")+row("The Covenant", "4873118")+
			`</data></array></value></member>`+
			`</struct></value></param></params></methodResponse>`) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "Guy.Ritchies.The.Covenant.2023.mkv")
	if err := os.WriteFile(path, []byte("movie bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	prov := opensubtitles.New(opensubtitles.Config{Enabled: true, Endpoint: srv.URL + "/xml-rpc", UserAgent: "upcast v-test"})
	id, ok := newOSHashIdentifier(prov).IdentifyByHash(path)
	if !ok || id.MovieIMDB != "tt4873118" {
		t.Fatalf("majority vote = %q ok=%v, want tt4873118 (outvoting the Plane outlier)", id.MovieIMDB, ok)
	}
}
