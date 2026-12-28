package opensubtitles

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
)

// xmlrpc.go is the legacy anonymous OpenSubtitles XML-RPC client, on top of
// the moviehash primitive. It needs no API key: anonymous LogIn (empty
// user/pass + a UA token) yields a 1-hour session token, SearchSubtitles takes
// the moviehash+size / tag / query structs, and the result's ZipDownloadLink is
// fetched and unzipped (skip .nfo, first entry is the subtitle).

// xmlrpcEndpoint is the legacy API host (still answering LogIn +
// SearchSubtitles in 2026; the modern REST host is a different service).
const xmlrpcEndpoint = "https://api.opensubtitles.org/xml-rpc"

// tokenTTL is how long a token is used before a new login.
const tokenTTL = time.Hour

const (
	// xmlrpcRPS throttles the anonymous XML-RPC API. It is deliberately low: the
	// anonymous endpoint is strict and flaky (LogIn can return no token under
	// load), so we stay well under any limit.
	xmlrpcRPS = 2

	// xmlrpcMaxRetries is the number of RETRIES on a transient failure (network
	// error, HTTP 429/5xx); attempts = this + 1.
	xmlrpcMaxRetries = 2

	// xmlrpcBackoffBase is the first retry backoff; it doubles per retry with
	// jitter, unless a Retry-After header dictates the wait.
	xmlrpcBackoffBase = 500 * time.Millisecond

	// xmlrpcLoginBackoff is how long a LogIn failure suppresses further login
	// attempts, so a flaky anonymous endpoint is not hammered: callers skip
	// gracefully to the next identity source until it elapses.
	xmlrpcLoginBackoff = 60 * time.Second
)

type xmlrpcBackend struct {
	cfg      Config
	http     *http.Client
	endpoint string
	limiter  *fixedWindowLimiter
	// sleep performs the retry backoff wait (injectable so tests do not block).
	sleep func(time.Duration)

	mu               sync.Mutex
	token            string
	tokenAt          time.Time
	loginFailedUntil time.Time
}

func newXMLRPCBackend(cfg Config, client *http.Client) *xmlrpcBackend {
	endpoint := xmlrpcEndpoint
	if cfg.Endpoint != "" {
		endpoint = cfg.Endpoint
	}
	return &xmlrpcBackend{
		cfg:      cfg,
		http:     client,
		endpoint: endpoint,
		limiter:  newFixedWindowLimiter(xmlrpcRPS),
		sleep:    time.Sleep,
	}
}

// login returns a valid session token, reusing the cached one until it expires. Anonymous by default; Config.Username /
// Password authenticate a real account (whose downloads are not the anonymous
// VIP placeholder).
func (b *xmlrpcBackend) login(ctx context.Context) (string, error) {
	b.mu.Lock()
	if b.token != "" && time.Since(b.tokenAt) < tokenTTL {
		tok := b.token
		b.mu.Unlock()
		return tok, nil
	}
	if !b.loginFailedUntil.IsZero() && time.Now().Before(b.loginFailedUntil) {
		b.mu.Unlock()
		// Recent LogIn failure: skip gracefully rather than hammering the
		// flaky anonymous endpoint (the caller falls back to the next source).
		return "", fmt.Errorf("opensubtitles: LogIn backing off after a recent failure")
	}
	b.mu.Unlock()

	body := xmlrpcLoginBody(b.cfg.Username, b.cfg.Password, "en", b.cfg.UserAgent)
	resp, err := b.call(ctx, "LogIn", body)
	if err != nil {
		return "", b.noteLoginFailure(err)
	}
	m, ok := resp.(map[string]interface{})
	if !ok {
		return "", b.noteLoginFailure(fmt.Errorf("opensubtitles: unexpected LogIn response"))
	}
	if err := xmlrpcStatusErr(m); err != nil {
		return "", b.noteLoginFailure(err)
	}
	tok := asString(m["token"])
	if tok == "" {
		return "", b.noteLoginFailure(fmt.Errorf("opensubtitles: LogIn returned no token"))
	}
	b.mu.Lock()
	b.token = tok
	b.tokenAt = time.Now()
	b.loginFailedUntil = time.Time{}
	b.mu.Unlock()
	return tok, nil
}

// noteLoginFailure records a LogIn failure so further attempts back off for
// xmlrpcLoginBackoff; it returns err unchanged for the caller to skip on.
func (b *xmlrpcBackend) noteLoginFailure(err error) error {
	b.mu.Lock()
	b.loginFailedUntil = time.Now().Add(xmlrpcLoginBackoff)
	b.mu.Unlock()
	return err
}

func (b *xmlrpcBackend) search(ctx context.Context, req SearchRequest, langs []string) ([]Result, error) {
	token, err := b.login(ctx)
	if err != nil {
		return nil, err
	}
	subLang := subLanguageID(langs)

	// Three queries: moviehash+size
	// first (it finds the very same file), then the
	// filename tag, then a free-text query.
	var queries []string
	if req.MovieHash != 0 && req.MovieByteSize > 0 {
		queries = append(queries, xmlrpcStruct(
			member("moviehash", vstr(fmt.Sprintf("%016x", req.MovieHash))),
			member("moviebytesize", vdouble(float64(req.MovieByteSize))),
			member("sublanguageid", vstr(subLang)),
		))
	}
	if tag := searchTag(req.Query); tag != "" {
		queries = append(queries, xmlrpcStruct(
			member("tag", vstr(tag)),
			member("sublanguageid", vstr(subLang)),
		))
	}
	if q := searchQuery(req.Query); q != "" {
		members := []string{
			member("query", vstr(q)),
			member("sublanguageid", vstr(subLang)),
		}
		if req.Season > 0 {
			members = append(members, member("season", vstr(strconv.Itoa(req.Season))))
		}
		if req.Episode > 0 {
			members = append(members, member("episode", vstr(strconv.Itoa(req.Episode))))
		}
		queries = append(queries, xmlrpcStruct(members...))
	}
	if len(queries) == 0 {
		return nil, nil
	}

	body := xmlrpcSearchBody(token, queries)
	resp, err := b.call(ctx, "SearchSubtitles", body)
	if err != nil {
		return nil, err
	}
	m, ok := resp.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("opensubtitles: unexpected SearchSubtitles response")
	}
	if err := xmlrpcStatusErr(m); err != nil {
		return nil, err
	}
	// data is "false" (a bool) when there are no matches.
	data, ok := m["data"].([]interface{})
	if !ok {
		return nil, nil
	}
	out := make([]Result, 0, len(data))
	for _, row := range data {
		rm, ok := row.(map[string]interface{})
		if !ok {
			continue
		}
		matchedBy := asString(rm["MatchedBy"])
		format := strings.ToLower(asString(rm["SubFormat"]))
		if format == "" {
			format = "srt"
		}
		out = append(out, Result{
			fileID:    asString(rm["IDSubtitleFile"]),
			zipLink:   asString(rm["ZipDownloadLink"]),
			Filename:  asString(rm["SubFileName"]),
			Format:    format,
			Language:  strings.ToLower(asString(rm["ISO639"])),
			VideoName: asString(rm["MovieName"]),
			VideoType: asString(rm["MovieKind"]),
			Season:    asString(rm["SeriesSeason"]),
			Episode:   asString(rm["SeriesEpisode"]),
			MatchedBy: matchedBy,
			Downloads: atoiSafe(asString(rm["SubDownloadsCnt"])),
			Rating:    atofSafe(asString(rm["SubRating"])),
			Trusted:   asString(rm["SubFromTrusted"]) == "1",
			HashMatch: matchedBy == "moviehash",
			// IMDb ids for keyless metadata resolution: the episode's own id and
			// its parent series' id (bare digits, as OpenSubtitles reports them).
			IMDBID:           asString(rm["IDMovieImdb"]),
			SeriesIMDBParent: asString(rm["SeriesIMDBParent"]),
		})
	}
	return out, nil
}

// download fetches the result's ZipDownloadLink and returns the first non-.nfo
// entry's bytes. The zip link embeds the
// session id from LogIn, so no auth header is needed.
func (b *xmlrpcBackend) download(ctx context.Context, r Result) ([]byte, string, error) {
	if r.zipLink == "" {
		return nil, "", fmt.Errorf("opensubtitles: result has no download link")
	}
	reqHTTP, err := http.NewRequestWithContext(ctx, http.MethodGet, r.zipLink, nil)
	if err != nil {
		return nil, "", err
	}
	reqHTTP.Header.Set("User-Agent", b.cfg.UserAgent)
	resp, err := b.http.Do(reqHTTP)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("opensubtitles: download HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20)) // 8 MiB guard
	if err != nil {
		return nil, "", err
	}
	name, data, err := firstSubtitleInZip(raw)
	if err != nil {
		return nil, "", err
	}
	format := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	if format == "" {
		format = r.Format
	}
	if format == "" {
		format = "srt"
	}
	return data, format, nil
}

// firstSubtitleInZip returns the first non-.nfo entry of a subtitle zip.
func firstSubtitleInZip(raw []byte) (name string, data []byte, err error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", nil, fmt.Errorf("opensubtitles: unzip: %w", err)
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if strings.EqualFold(filepath.Ext(f.Name), ".nfo") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return "", nil, err
		}
		b, err := io.ReadAll(io.LimitReader(rc, 8<<20))
		rc.Close()
		if err != nil {
			return "", nil, err
		}
		return f.Name, b, nil
	}
	return "", nil, fmt.Errorf("opensubtitles: zip had no subtitle entry")
}

// --- request encoding --------------------------------------------------------

func xmlrpcLoginBody(user, pass, lang, ua string) string {
	return `<?xml version="1.0"?><methodCall><methodName>LogIn</methodName><params>` +
		param(vstr(user)) + param(vstr(pass)) + param(vstr(lang)) + param(vstr(ua)) +
		`</params></methodCall>`
}

func xmlrpcSearchBody(token string, queries []string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><methodCall><methodName>SearchSubtitles</methodName><params>`)
	b.WriteString(param(vstr(token)))
	b.WriteString(`<param><value><array><data>`)
	for _, q := range queries {
		b.WriteString(q)
	}
	b.WriteString(`</data></array></value></param></params></methodCall>`)
	return b.String()
}

func param(valueXML string) string { return "<param>" + valueXML + "</param>" }
func member(name, valueXML string) string {
	return "<member><name>" + name + "</name>" + valueXML + "</member>"
}
func xmlrpcStruct(members ...string) string {
	return "<value><struct>" + strings.Join(members, "") + "</struct></value>"
}
func vstr(s string) string { return "<value><string>" + xesc(s) + "</string></value>" }
func vdouble(f float64) string {
	return "<value><double>" + strconv.FormatFloat(f, 'f', -1, 64) + "</double></value>"
}

func xesc(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// call POSTs an XML-RPC body through the rate limiter with bounded retries on
// transient failures (network error, HTTP 429/5xx), honoring Retry-After, and
// parses the methodResponse.
func (b *xmlrpcBackend) call(ctx context.Context, method, body string) (interface{}, error) {
	var lastErr error
	for attempt := 0; ; attempt++ {
		b.limiter.wait()
		v, retryable, retryAfter, err := b.tryCall(ctx, method, body)
		if err == nil {
			return v, nil
		}
		lastErr = err
		if !retryable || attempt >= xmlrpcMaxRetries {
			return nil, lastErr
		}
		b.sleep(xmlrpcBackoff(attempt, retryAfter))
	}
}

// tryCall performs one XML-RPC POST. retryable reports whether a failure is
// transient (network error / 429 / 5xx).
func (b *xmlrpcBackend) tryCall(ctx context.Context, method, body string) (v interface{}, retryable bool, retryAfter time.Duration, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.endpoint, strings.NewReader(body))
	if err != nil {
		return nil, false, 0, err
	}
	req.Header.Set("Content-Type", "text/xml")
	req.Header.Set("User-Agent", b.cfg.UserAgent)
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, true, 0, fmt.Errorf("opensubtitles: %s: %w", method, err) // network / timeout: transient
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if rerr != nil {
			return nil, true, 0, rerr
		}
		parsed, perr := parseXMLRPCResponse(raw)
		return parsed, false, 0, perr
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return nil, true, xmlrpcRetryAfter(resp.Header.Get("Retry-After")), fmt.Errorf("opensubtitles: %s: HTTP %d", method, resp.StatusCode)
	default:
		return nil, false, 0, fmt.Errorf("opensubtitles: %s: HTTP %d", method, resp.StatusCode)
	}
}

// xmlrpcBackoff is the retry wait: Retry-After when the server sent one, else an
// exponential backoff (base, 2x, ...) with up to base/2 added jitter.
func xmlrpcBackoff(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return retryAfter
	}
	d := xmlrpcBackoffBase << uint(attempt)
	return d + time.Duration(rand.Int63n(int64(xmlrpcBackoffBase/2)+1))
}

// xmlrpcRetryAfter parses a Retry-After delta-seconds header, or 0 when absent
// (so the exponential backoff applies instead).
func xmlrpcRetryAfter(h string) time.Duration {
	h = strings.TrimSpace(h)
	if n, err := strconv.Atoi(h); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return 0
}

// xmlrpcStatusErr returns an error when the response's status member is not a
// 2xx "NNN OK" string (OpenSubtitles reports 401/407/429 in-band).
func xmlrpcStatusErr(m map[string]interface{}) error {
	status := asString(m["status"])
	if status == "" {
		return nil // some methods omit status on success
	}
	if strings.HasPrefix(status, "200") {
		return nil
	}
	return fmt.Errorf("opensubtitles: status %q", status)
}

// searchTag is the filename tag struct value (basename, '&' stripped, which its search does not take).
func searchTag(query string) string {
	base := filepath.Base(strings.TrimSpace(query))
	base = strings.ReplaceAll(base, "&", "")
	return strings.TrimSpace(base)
}

// searchQuery is the free-text query: the basename without extension.
func searchQuery(query string) string {
	base := filepath.Base(strings.TrimSpace(query))
	if ext := filepath.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	return strings.TrimSpace(base)
}

// subLanguageID maps ISO language codes to the comma-joined OpenSubtitles
// 3-letter codes, reusing the shared table. Empty/unknown → "all".
func subLanguageID(langs []string) string {
	var codes []string
	for _, l := range langs {
		c := subtitles.OpenSubtitlesLanguageCode(strings.ToLower(strings.TrimSpace(l)))
		if c != "" && c != "all" {
			codes = append(codes, c)
		}
	}
	if len(codes) == 0 {
		return "all"
	}
	return strings.Join(codes, ",")
}

// --- generic XML-RPC value decoding -----------------------------------------

// parseXMLRPCResponse parses a methodResponse body into a generic value:
// map[string]interface{} (struct), []interface{} (array), string, int,
// float64, bool, or []byte (base64). A <fault> is surfaced as an error.
func parseXMLRPCResponse(raw []byte) (interface{}, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	fault := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil, fmt.Errorf("opensubtitles: empty XML-RPC response")
		}
		if err != nil {
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "fault":
			fault = true
		case "value":
			v, err := parseValue(dec)
			if err != nil {
				return nil, err
			}
			if fault {
				return nil, faultError(v)
			}
			return v, nil
		}
	}
}

// parseValue reads a <value>…</value> whose start element has already been
// consumed, returning the typed Go value.
func parseValue(dec *xml.Decoder) (interface{}, error) {
	var text strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.CharData:
			text.Write(t)
		case xml.StartElement:
			switch t.Name.Local {
			case "string":
				return readText(dec, "string")
			case "int", "i4":
				s, err := readText(dec, t.Name.Local)
				if err != nil {
					return nil, err
				}
				n, _ := strconv.Atoi(strings.TrimSpace(s.(string)))
				return n, nil
			case "double":
				s, err := readText(dec, "double")
				if err != nil {
					return nil, err
				}
				f, _ := strconv.ParseFloat(strings.TrimSpace(s.(string)), 64)
				return f, nil
			case "boolean":
				s, err := readText(dec, "boolean")
				if err != nil {
					return nil, err
				}
				return strings.TrimSpace(s.(string)) == "1", nil
			case "base64":
				s, err := readText(dec, "base64")
				if err != nil {
					return nil, err
				}
				b, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(s.(string)))
				return b, nil
			case "dateTime.iso8601", "nil":
				s, _ := readText(dec, t.Name.Local)
				return s, nil
			case "array":
				return parseArray(dec)
			case "struct":
				return parseStruct(dec)
			default:
				// Unknown typed element: skip it.
				if err := dec.Skip(); err != nil {
					return nil, err
				}
			}
		case xml.EndElement:
			if t.Name.Local == "value" {
				// Untyped <value>text</value> is a string.
				return text.String(), nil
			}
		}
	}
}

// readText accumulates chardata until the end element named name, returning it
// as a string (typed as interface{} for the callers above).
func readText(dec *xml.Decoder, name string) (interface{}, error) {
	var b strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.CharData:
			b.Write(t)
		case xml.EndElement:
			if t.Name.Local == name {
				return b.String(), nil
			}
		}
	}
}

func parseArray(dec *xml.Decoder) (interface{}, error) {
	var out []interface{}
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "value" {
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
		case xml.EndElement:
			if t.Name.Local == "array" {
				return out, nil
			}
		}
	}
}

func parseStruct(dec *xml.Decoder) (interface{}, error) {
	out := map[string]interface{}{}
	var name string
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "name":
				s, err := readText(dec, "name")
				if err != nil {
					return nil, err
				}
				name = s.(string)
			case "value":
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				out[name] = v
			}
		case xml.EndElement:
			if t.Name.Local == "struct" {
				return out, nil
			}
		}
	}
}

func faultError(v interface{}) error {
	if m, ok := v.(map[string]interface{}); ok {
		return fmt.Errorf("opensubtitles: fault %v: %v", m["faultCode"], asString(m["faultString"]))
	}
	return fmt.Errorf("opensubtitles: fault %v", v)
}

// asString coerces a decoded value to a string (numbers/bools included).
func asString(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case int:
		return strconv.Itoa(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		if t {
			return "1"
		}
		return "0"
	case []byte:
		return string(t)
	}
	return ""
}
