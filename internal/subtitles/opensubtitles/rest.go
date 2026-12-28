package opensubtitles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// rest.go is the modern OpenSubtitles REST client (api.opensubtitles.com/api/v1),
// used when Config.APIKey is set. It copies the Jellyfin plugin's anti-abuse
// stack the issue validated against so Upcast is a good API citizen:
//
//   - Api-Key header on every request + optional user login for a Bearer JWT
//     (reused until expiry, one re-login retry on 401 during download); a
//     login 400/401 sets credentialsInvalid to stop hammering.
//   - a 5 req/s client-side fixed-window throttle fronting every call.
//   - Retry-After honoring (also retrying 502) up to 5 attempts.
//   - daily-quota gating from /infos/user (remaining==0 → ErrQuotaExceeded,
//     surfaced to callers as a 429).
//
// Upcast ships no community Api-Key (registering one is a user action), so this
// backend is the opt-in upgrade over the keyless XML-RPC default and is
// exercised in tests against a mock server.

const (
	restDefaultBase = "https://api.opensubtitles.com/api/v1"
	restMaxRetries  = 5
	restRPS         = 5
	jwtTTL          = 23 * time.Hour
)

// ErrQuotaExceeded is returned when the account's daily download quota is spent.
var ErrQuotaExceeded = errors.New("opensubtitles: daily download quota exceeded")

type restBackend struct {
	cfg     Config
	http    *http.Client
	base    string
	limiter *fixedWindowLimiter

	mu                 sync.Mutex
	token              string // Bearer JWT (empty when not logged in)
	tokenAt            time.Time
	credentialsInvalid bool
	remaining          int // last-seen daily quota remaining (-1 = unknown)
}

func newRESTBackend(cfg Config, client *http.Client) *restBackend {
	base := restDefaultBase
	if cfg.Endpoint != "" {
		base = strings.TrimRight(cfg.Endpoint, "/")
	}
	return &restBackend{
		cfg:       cfg,
		http:      client,
		base:      base,
		limiter:   newFixedWindowLimiter(restRPS),
		remaining: -1,
	}
}

func (b *restBackend) search(ctx context.Context, req SearchRequest, langs []string) ([]Result, error) {
	if err := b.ensureLogin(ctx); err != nil {
		// Login is optional for search when a key is present; only a hard
		// credentials failure with a configured account aborts.
		if b.cfg.Username != "" {
			return nil, err
		}
	}
	q := url.Values{}
	if req.MovieHash != 0 {
		q.Set("moviehash", fmt.Sprintf("%016x", req.MovieHash))
		if req.RequirePerfectMatch {
			q.Set("moviehash_match", "only")
		}
	}
	if id := imdbDigits(req.IMDBID); id != "" {
		q.Set("imdb_id", id)
	}
	if qq := searchQuery(req.Query); qq != "" && req.IMDBID == "" {
		q.Set("query", qq)
		if req.Season > 0 {
			q.Set("season_number", strconv.Itoa(req.Season))
		}
		if req.Episode > 0 {
			q.Set("episode_number", strconv.Itoa(req.Episode))
		}
	}
	if l := restLanguages(langs); l != "" {
		q.Set("languages", l)
	}

	var sr restSearchResp
	if err := b.doJSON(ctx, http.MethodGet, "/subtitles?"+q.Encode(), nil, &sr); err != nil {
		return nil, err
	}
	out := make([]Result, 0, len(sr.Data))
	for _, d := range sr.Data {
		a := d.Attributes
		if len(a.Files) == 0 || a.Files[0].FileID == 0 {
			continue // drop results with no usable file id (design: skip these)
		}
		file := a.Files[0]
		name := file.FileName
		if name == "" {
			name = a.Release
		}
		out = append(out, Result{
			fileID:    strconv.Itoa(file.FileID),
			Filename:  name,
			Format:    strings.ToLower(defaultStr(a.Format, "srt")),
			Language:  strings.ToLower(a.Language),
			VideoName: a.FeatureDetails.Title,
			VideoType: a.FeatureDetails.FeatureType,
			Season:    intStr(a.FeatureDetails.SeasonNumber),
			Episode:   intStr(a.FeatureDetails.EpisodeNumber),
			MatchedBy: matchedByLabel(a.MovieHashMatch),
			Downloads: a.DownloadCount,
			Rating:    a.Ratings,
			Trusted:   a.FromTrusted,
			HashMatch: a.MovieHashMatch,
		})
	}
	return out, nil
}

func (b *restBackend) download(ctx context.Context, r Result) ([]byte, string, error) {
	if r.fileID == "" {
		return nil, "", fmt.Errorf("opensubtitles: result has no file id")
	}
	// Quota gate (design: gate downloads at 0, surface as 429).
	if rem, err := b.quotaRemaining(ctx); err == nil && rem == 0 {
		return nil, "", ErrQuotaExceeded
	}
	format := r.Format
	if format == "" {
		format = "srt"
	}
	body, _ := json.Marshal(map[string]interface{}{"file_id": atoiSafe(r.fileID), "sub_format": format})

	var dr restDownloadResp
	err := b.doJSON(ctx, http.MethodPost, "/download", body, &dr)
	if err != nil {
		return nil, "", err
	}
	if dr.Link == "" {
		return nil, "", fmt.Errorf("opensubtitles: download returned no link (%s)", dr.Message)
	}
	b.mu.Lock()
	b.remaining = dr.Remaining
	b.mu.Unlock()

	// Follow the link (a plain CDN GET; no Api-Key needed on the file host).
	data, err := b.getLink(ctx, dr.Link)
	if err != nil {
		return nil, "", err
	}
	return data, format, nil
}

func (b *restBackend) getLink(ctx context.Context, link string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", b.cfg.UserAgent)
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("opensubtitles: link HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

// quotaRemaining returns the account's remaining daily downloads, caching the
// last value; -1 means unknown (no user account / not reported).
func (b *restBackend) quotaRemaining(ctx context.Context) (int, error) {
	b.mu.Lock()
	cached := b.remaining
	b.mu.Unlock()
	if cached >= 0 {
		return cached, nil
	}
	var ur restUserResp
	if err := b.doJSON(ctx, http.MethodGet, "/infos/user", nil, &ur); err != nil {
		return -1, err
	}
	b.mu.Lock()
	b.remaining = ur.Data.RemainingDownloads
	b.mu.Unlock()
	return ur.Data.RemainingDownloads, nil
}

// ensureLogin obtains a Bearer JWT when a user account is configured, reusing
// it until expiry. No-op (nil) without credentials - the Api-Key alone gates
// search. A 400/401 sets credentialsInvalid so we stop retrying login.
func (b *restBackend) ensureLogin(ctx context.Context) error {
	if b.cfg.Username == "" || b.cfg.Password == "" {
		return nil
	}
	b.mu.Lock()
	if b.credentialsInvalid {
		b.mu.Unlock()
		return fmt.Errorf("opensubtitles: credentials marked invalid")
	}
	if b.token != "" && time.Since(b.tokenAt) < jwtTTL {
		b.mu.Unlock()
		return nil
	}
	b.mu.Unlock()

	body, _ := json.Marshal(map[string]string{"username": b.cfg.Username, "password": b.cfg.Password})
	var lr restLoginResp
	status, err := b.doRaw(ctx, http.MethodPost, "/login", body, &lr)
	if err != nil {
		if status == http.StatusBadRequest || status == http.StatusUnauthorized {
			b.mu.Lock()
			b.credentialsInvalid = true
			b.mu.Unlock()
		}
		return err
	}
	if lr.BaseURL != "" {
		b.mu.Lock()
		b.base = normalizeBase(lr.BaseURL)
		b.mu.Unlock()
	}
	b.mu.Lock()
	b.token = lr.Token
	b.tokenAt = time.Now()
	b.mu.Unlock()
	return nil
}

// doJSON is doRaw discarding the status code (kept for the common callers).
func (b *restBackend) doJSON(ctx context.Context, method, path string, body []byte, out interface{}) error {
	_, err := b.doRaw(ctx, method, path, body, out)
	return err
}

// doRaw performs one API call through the rate limiter with Retry-After
// honoring, decoding a 2xx JSON body into out. It retries 429/502 up to
// restMaxRetries, and does one re-login retry on a 401 when logged in.
func (b *restBackend) doRaw(ctx context.Context, method, path string, body []byte, out interface{}) (int, error) {
	var lastStatus int
	reloginTried := false
	for attempt := 0; attempt < restMaxRetries; attempt++ {
		b.limiter.wait()

		b.mu.Lock()
		base, token := b.base, b.token
		b.mu.Unlock()

		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, base+path, rdr)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Api-Key", b.cfg.APIKey)
		req.Header.Set("User-Agent", b.cfg.UserAgent)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		resp, err := b.http.Do(req)
		if err != nil {
			return 0, err
		}
		lastStatus = resp.StatusCode

		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			defer resp.Body.Close()
			if out == nil {
				io.Copy(io.Discard, resp.Body) //nolint:errcheck
				return lastStatus, nil
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			if err != nil {
				return lastStatus, err
			}
			if err := json.Unmarshal(raw, out); err != nil {
				return lastStatus, fmt.Errorf("opensubtitles: decode %s: %w", path, err)
			}
			return lastStatus, nil

		case resp.StatusCode == http.StatusUnauthorized && token != "" && !reloginTried && path != "/login":
			// One re-login retry (design: OpenSubtitleDownloader.cs:278-285).
			resp.Body.Close()
			reloginTried = true
			b.mu.Lock()
			b.token, b.tokenAt = "", time.Time{}
			b.mu.Unlock()
			if err := b.ensureLogin(ctx); err != nil {
				return lastStatus, err
			}
			continue

		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusBadGateway:
			wait := parseRetryAfter(resp.Header.Get("Retry-After"))
			resp.Body.Close()
			if attempt == restMaxRetries-1 {
				return lastStatus, fmt.Errorf("opensubtitles: %s: HTTP %d after %d attempts", path, resp.StatusCode, restMaxRetries)
			}
			b.limiter.sleep(wait)
			continue

		default:
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			return lastStatus, fmt.Errorf("opensubtitles: %s: HTTP %d %s", path, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
	}
	return lastStatus, fmt.Errorf("opensubtitles: %s: exhausted %d attempts", path, restMaxRetries)
}

// --- REST response shapes ----------------------------------------------------

type restSearchResp struct {
	Data []struct {
		ID         string `json:"id"`
		Attributes struct {
			SubtitleID     string  `json:"subtitle_id"`
			Language       string  `json:"language"`
			DownloadCount  int     `json:"download_count"`
			Ratings        float64 `json:"ratings"`
			FromTrusted    bool    `json:"from_trusted"`
			MovieHashMatch bool    `json:"moviehash_match"`
			Release        string  `json:"release"`
			Format         string  `json:"format"`
			FeatureDetails struct {
				FeatureType   string `json:"feature_type"`
				Title         string `json:"title"`
				SeasonNumber  int    `json:"season_number"`
				EpisodeNumber int    `json:"episode_number"`
				ImdbID        int    `json:"imdb_id"`
			} `json:"feature_details"`
			Files []struct {
				FileID   int    `json:"file_id"`
				FileName string `json:"file_name"`
			} `json:"files"`
		} `json:"attributes"`
	} `json:"data"`
}

type restDownloadResp struct {
	Link      string `json:"link"`
	FileName  string `json:"file_name"`
	Requests  int    `json:"requests"`
	Remaining int    `json:"remaining"`
	Message   string `json:"message"`
	ResetTime string `json:"reset_time"`
}

type restUserResp struct {
	Data struct {
		AllowedDownloads   int `json:"allowed_downloads"`
		RemainingDownloads int `json:"remaining_downloads"`
	} `json:"data"`
}

type restLoginResp struct {
	Token   string `json:"token"`
	BaseURL string `json:"base_url"`
	Status  int    `json:"status"`
}

// --- small helpers -----------------------------------------------------------

// parseRetryAfter reads a Retry-After header (delta-seconds only, as the API
// sends), defaulting to 1s when absent/unparseable so a retry still backs off.
func parseRetryAfter(h string) time.Duration {
	if h == "" {
		return time.Second
	}
	if n, err := strconv.Atoi(strings.TrimSpace(h)); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return time.Second
}

func restLanguages(langs []string) string {
	var out []string
	for _, l := range langs {
		l = strings.ToLower(strings.TrimSpace(l))
		if l != "" && l != "all" {
			out = append(out, l)
		}
	}
	return strings.Join(out, ",")
}

func imdbDigits(id string) string {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(strings.ToLower(id), "tt")
	if id == "" {
		return ""
	}
	for _, c := range id {
		if c < '0' || c > '9' {
			return ""
		}
	}
	return strings.TrimLeft(id, "0")
}

func matchedByLabel(hash bool) string {
	if hash {
		return "moviehash"
	}
	return "fulltext"
}

func normalizeBase(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return restDefaultBase
	}
	if !strings.HasPrefix(base, "http") {
		base = "https://" + base
	}
	if !strings.Contains(base, "/api/") {
		base += "/api/v1"
	}
	return base
}

func defaultStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func intStr(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}
