package opensubtitles

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
)

// xmlrpcResilienceServer answers LogIn and drives SearchSubtitles through the
// supplied handler so tests can simulate transient failures.
func xmlrpcLoginOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/xml")
	io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct>`+ //nolint:errcheck
		`<member><name>token</name><value><string>TOK</string></value></member>`+
		`<member><name>status</name><value><string>200 OK</string></value></member>`+
		`</struct></value></param></params></methodResponse>`)
}

func xmlrpcSearchOneHash(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/xml")
	io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct>`+ //nolint:errcheck
		`<member><name>status</name><value><string>200 OK</string></value></member>`+
		`<member><name>data</name><value><array><data><value><struct>`+
		`<member><name>MatchedBy</name><value><string>moviehash</string></value></member>`+
		`<member><name>IDSubtitleFile</name><value><string>5</string></value></member>`+
		`<member><name>ZipDownloadLink</name><value><string>http://x/5</string></value></member>`+
		`</struct></value></data></array></value></member>`+
		`</struct></value></param></params></methodResponse>`)
}

// TestXMLRPCRetryThenSucceed - a transient 429 on SearchSubtitles is retried
// and then returns results.
func TestXMLRPCRetryThenSucceed(t *testing.T) {
	var searchN int32
	mux := http.NewServeMux()
	mux.HandleFunc("/xml-rpc", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "<methodName>LogIn</methodName>") {
			xmlrpcLoginOK(w)
			return
		}
		if atomic.AddInt32(&searchN, 1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		xmlrpcSearchOneHash(w)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := New(Config{Enabled: true, Endpoint: srv.URL + "/xml-rpc"})
	be := p.backend.(*xmlrpcBackend)
	be.sleep = func(time.Duration) {}
	be.limiter.sleep = func(time.Duration) {}

	res, err := p.Search(context.Background(), SearchRequest{MovieHash: 0x1, MovieByteSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) == 0 {
		t.Fatal("no results after the retried 429")
	}
	if got := atomic.LoadInt32(&searchN); got != 2 {
		t.Fatalf("search calls = %d, want 2 (429 then 200)", got)
	}
}

// TestXMLRPCLoginBackoff - a failing LogIn suppresses further login attempts
// within the backoff window (skip gracefully, do not hammer the endpoint).
func TestXMLRPCLoginBackoff(t *testing.T) {
	var loginN int32
	mux := http.NewServeMux()
	mux.HandleFunc("/xml-rpc", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "<methodName>LogIn</methodName>") {
			atomic.AddInt32(&loginN, 1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		xmlrpcSearchOneHash(w)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := New(Config{Enabled: true, Endpoint: srv.URL + "/xml-rpc"})
	be := p.backend.(*xmlrpcBackend)
	be.sleep = func(time.Duration) {}
	be.limiter.sleep = func(time.Duration) {}

	_, _ = p.Search(context.Background(), SearchRequest{Query: "a.mkv"})
	first := atomic.LoadInt32(&loginN)
	if first == 0 {
		t.Fatal("login was not attempted")
	}
	// Second search within the backoff window: login must be skipped entirely.
	_, _ = p.Search(context.Background(), SearchRequest{Query: "b.mkv"})
	if got := atomic.LoadInt32(&loginN); got != first {
		t.Fatalf("login retried during backoff: %d then %d", first, got)
	}
}

const realSRT = "1\n00:00:01,000 --> 00:00:04,000\nHello from OpenSubtitles.\n\n" +
	"2\n00:00:05,000 --> 00:00:08,000\nThis is a real cue.\n"

// makeSubZip builds a subtitle zip like OpenSubtitles serves: a .nfo entry
// (skipped) followed by the real .srt.
func makeSubZip(t *testing.T, srt string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	nfo, _ := zw.Create("movie.info.nfo")
	nfo.Write([]byte("release info, not a subtitle")) //nolint:errcheck
	sub, _ := zw.Create("Movie.2024.srt")
	sub.Write([]byte(srt)) //nolint:errcheck
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// mockXMLRPC is an httptest server that answers LogIn + SearchSubtitles and
// serves the result zip - the exact wire shape verified against the live
// api.opensubtitles.org endpoint.
func mockXMLRPC(t *testing.T, srt string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var base string
	mux.HandleFunc("/xml-rpc", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		w.Header().Set("Content-Type", "text/xml")
		switch {
		case strings.Contains(s, "<methodName>LogIn</methodName>"):
			io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct>`+
				`<member><name>token</name><value><string>TESTTOKEN</string></value></member>`+
				`<member><name>status</name><value><string>200 OK</string></value></member>`+
				`</struct></value></param></params></methodResponse>`) //nolint:errcheck
		case strings.Contains(s, "<methodName>SearchSubtitles</methodName>"):
			if !strings.Contains(s, "TESTTOKEN") {
				t.Errorf("SearchSubtitles missing token; body=%s", s)
			}
			io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct>`+
				`<member><name>status</name><value><string>200 OK</string></value></member>`+
				`<member><name>data</name><value><array><data>`+
				`<value><struct>`+
				`<member><name>MatchedBy</name><value><string>moviehash</string></value></member>`+
				`<member><name>IDSubtitleFile</name><value><string>555</string></value></member>`+
				`<member><name>SubFileName</name><value><string>Movie.2024.srt</string></value></member>`+
				`<member><name>SubFormat</name><value><string>srt</string></value></member>`+
				`<member><name>ISO639</name><value><string>en</string></value></member>`+
				`<member><name>MovieName</name><value><string>The Test Movie</string></value></member>`+
				`<member><name>MovieKind</name><value><string>movie</string></value></member>`+
				`<member><name>SeriesSeason</name><value><string>0</string></value></member>`+
				`<member><name>SeriesEpisode</name><value><string>0</string></value></member>`+
				`<member><name>SubDownloadsCnt</name><value><string>4212</string></value></member>`+
				`<member><name>SubRating</name><value><string>9.1</string></value></member>`+
				`<member><name>SubFromTrusted</name><value><string>1</string></value></member>`+
				`<member><name>ZipDownloadLink</name><value><string>`+base+`/download/555</string></value></member>`+
				`</struct></value>`+
				`</data></array></value></member>`+
				`</struct></value></param></params></methodResponse>`) //nolint:errcheck
		default:
			http.Error(w, "unknown method", http.StatusBadRequest)
		}
	})
	mux.HandleFunc("/download/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		w.Write(makeSubZip(t, srt)) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	base = srv.URL
	return srv
}

// TestXMLRPCSearchAndDownload exercises the full anonymous flow against the
// mock: LogIn → SearchSubtitles(moviehash) → download+unzip → real SRT →
// WebVTT. This is the keyless path the original app used.
func TestXMLRPCSearchAndDownload(t *testing.T) {
	srv := mockXMLRPC(t, realSRT)
	defer srv.Close()

	p := New(Config{Enabled: true, Languages: []string{"en"}})
	be := p.backend.(*xmlrpcBackend)
	be.endpoint = srv.URL + "/xml-rpc"

	results, err := p.Search(context.Background(), SearchRequest{
		MovieHash:     0x8e245d9679d31e12,
		MovieByteSize: 12909756,
		Query:         "Movie.2024.mkv",
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	r := results[0]
	if r.MatchedBy != "moviehash" || !r.HashMatch {
		t.Errorf("MatchedBy=%q HashMatch=%v, want moviehash/true", r.MatchedBy, r.HashMatch)
	}
	if r.Language != "en" || r.Format != "srt" {
		t.Errorf("Language=%q Format=%q", r.Language, r.Format)
	}
	if r.Downloads != 4212 || r.Rating != 9.1 || !r.Trusted {
		t.Errorf("Downloads=%d Rating=%v Trusted=%v", r.Downloads, r.Rating, r.Trusted)
	}
	wantPrefix := opaqueID("555", "")
	if r.ID != wantPrefix {
		t.Errorf("opaque id=%q, want %q", r.ID, wantPrefix)
	}

	data, format, err := p.Download(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if format != "srt" {
		t.Errorf("format=%q, want srt", format)
	}
	if string(data) != realSRT {
		t.Errorf("downloaded SRT mismatch:\n%s", data)
	}

	// Convert to WebVTT through the shared pipeline (what the server serves).
	vtt, err := subtitles.Convert(string(data), subtitles.Format(format), nil, subtitles.DefaultFPS)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if !strings.HasPrefix(string(vtt), "WEBVTT") {
		t.Errorf("WebVTT missing header: %q", vtt[:min(20, len(vtt))])
	}
	if !strings.Contains(string(vtt), "Hello from OpenSubtitles.") {
		t.Errorf("WebVTT missing cue text:\n%s", vtt)
	}
	if !strings.Contains(string(vtt), "00:00:01.000 --> 00:00:04.000") {
		t.Errorf("WebVTT missing converted timing:\n%s", vtt)
	}
}

// TestXMLRPCSearchExtractsIMDb - an episode hash match exposes the series and
// title IMDb ids (SeriesIMDBParent / IDMovieImdb), which drive keyless metadata
// resolution.
func TestXMLRPCSearchExtractsIMDb(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/xml-rpc", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/xml")
		if strings.Contains(string(body), "<methodName>LogIn</methodName>") {
			io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct>`+
				`<member><name>token</name><value><string>TOK</string></value></member>`+
				`<member><name>status</name><value><string>200 OK</string></value></member>`+
				`</struct></value></param></params></methodResponse>`) //nolint:errcheck
			return
		}
		io.WriteString(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct>`+
			`<member><name>status</name><value><string>200 OK</string></value></member>`+
			`<member><name>data</name><value><array><data>`+
			`<value><struct>`+
			`<member><name>MatchedBy</name><value><string>moviehash</string></value></member>`+
			`<member><name>IDSubtitleFile</name><value><string>9</string></value></member>`+
			`<member><name>ZipDownloadLink</name><value><string>http://x/9</string></value></member>`+
			`<member><name>MovieKind</name><value><string>episode</string></value></member>`+
			`<member><name>IDMovieImdb</name><value><string>10758214</string></value></member>`+
			`<member><name>SeriesIMDBParent</name><value><string>10062652</string></value></member>`+
			`</struct></value>`+
			`</data></array></value></member>`+
			`</struct></value></param></params></methodResponse>`) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := New(Config{Enabled: true})
	p.backend.(*xmlrpcBackend).endpoint = srv.URL + "/xml-rpc"
	results, err := p.Search(context.Background(), SearchRequest{MovieHash: 0x1, MovieByteSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	if results[0].SeriesIMDBParent != "10062652" || results[0].IMDBID != "10758214" {
		t.Fatalf("imdb fields = %q / %q", results[0].SeriesIMDBParent, results[0].IMDBID)
	}
}

// TestXMLRPCDownloadSkipsNfo verifies the .nfo entry is skipped and the first
// real subtitle entry is returned.
func TestXMLRPCDownloadSkipsNfo(t *testing.T) {
	name, data, err := firstSubtitleInZip(makeSubZip(t, realSRT))
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(strings.ToLower(name), ".nfo") {
		t.Errorf("returned the .nfo entry: %q", name)
	}
	if string(data) != realSRT {
		t.Errorf("wrong entry content")
	}
}

// TestXMLRPCParseFidelity checks the generic decoder against a response shaped
// like the live api.opensubtitles.org SearchSubtitles reply (nested
// struct/array/string, XML entities).
func TestXMLRPCParseFidelity(t *testing.T) {
	raw := []byte(`<?xml version="1.0" encoding="utf-8"?><methodResponse><params><param><value><struct>` +
		`<member><name>status</name><value><string>200 OK</string></value></member>` +
		`<member><name>data</name><value><array><data>` +
		`<value><struct>` +
		`<member><name>MovieName</name><value><string>&#34;Vikings&#34; Brother's War</string></value></member>` +
		`<member><name>SubDownloadsCnt</name><value><string>321208</string></value></member>` +
		`</struct></value>` +
		`</data></array></value></member>` +
		`<member><name>seconds</name><value><double>0.031</double></value></member>` +
		`</struct></value></param></params></methodResponse>`)
	v, err := parseXMLRPCResponse(raw)
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]interface{})
	if asString(m["status"]) != "200 OK" {
		t.Errorf("status=%q", asString(m["status"]))
	}
	data := m["data"].([]interface{})
	row := data[0].(map[string]interface{})
	if got := asString(row["MovieName"]); got != `"Vikings" Brother's War` {
		t.Errorf("MovieName=%q (entity decode failed)", got)
	}
	if asString(row["SubDownloadsCnt"]) != "321208" {
		t.Errorf("SubDownloadsCnt=%q", asString(row["SubDownloadsCnt"]))
	}
	if f, ok := m["seconds"].(float64); !ok || f != 0.031 {
		t.Errorf("seconds=%v", m["seconds"])
	}
}

// TestXMLRPCFault surfaces a <fault> response as an error.
func TestXMLRPCFault(t *testing.T) {
	raw := []byte(`<?xml version="1.0"?><methodResponse><fault><value><struct>` +
		`<member><name>faultCode</name><value><int>401</int></value></member>` +
		`<member><name>faultString</name><value><string>Unauthorized</string></value></member>` +
		`</struct></value></fault></methodResponse>`)
	_, err := parseXMLRPCResponse(raw)
	if err == nil || !strings.Contains(err.Error(), "Unauthorized") {
		t.Errorf("fault not surfaced: %v", err)
	}
}
