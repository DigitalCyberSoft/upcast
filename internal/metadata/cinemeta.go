package metadata

import (
	"context"
	"encoding/json"
	"html"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// cinemeta.go is the keyless metadata/poster provider (refs #99, the
// metadata-provider epic). It resolves an IMDb id for a media file and turns
// it into poster / backdrop / episode-still art plus canonical title, year and
// episode-title enrichment, using two free public services and NO API key:
//
//   - Stremio Cinemeta (https://v3-cinemeta.strem.io) for name -> IMDb id
//     (both the movie and series catalogs) and for canonical title / year /
//     per-episode titles (meta.videos[]).
//   - The metahub CDN (images.metahub.space / episodes.metahub.space) for the
//     poster, background and per-episode still, addressed purely by IMDb id -
//     no API call, just a URL the existing artcache downloads and caches.
//
// The exact-identity input (a file's OpenSubtitles moviehash -> IMDb id) is
// resolved by the Resolver ahead of the provider and handed in through
// EpisodeQuery/MovieQuery.IMDb; when it is empty the provider falls back to a
// Cinemeta name search. Every lookup degrades gracefully: any network error,
// 404 or empty result yields an empty match (never an error, never a panic),
// so the resolver keeps the clean filename parse and the art layer falls back
// to the film-strip placeholder. Cinemeta JSON calls are rate-limited and
// cached in memory per series/imdb so a full library scan makes roughly one
// lookup per distinct title.

const (
	cinemetaBaseURL = "https://v3-cinemeta.strem.io"

	// metahub is a plain image CDN keyed by IMDb id - no key, no JSON call.
	metahubImagesBase   = "https://images.metahub.space"
	metahubEpisodesBase = "https://episodes.metahub.space"

	// cinemetaUserAgent is the descriptive product token sent on Cinemeta JSON
	// requests (metahub images ride the artcache's own client).
	cinemetaUserAgent = "upcast"

	// cinemetaMinInterval throttles Cinemeta JSON calls to ~2 req/s, well under
	// any published limit and combined with the per-title in-memory cache so a
	// scan barely touches the service.
	cinemetaMinInterval = 500 * time.Millisecond

	// cinemetaTimeout bounds a single Cinemeta JSON request (via a per-call
	// context) so a slow service never ties up a background resolve worker.
	cinemetaTimeout = 10 * time.Second

	// cinemetaMaxRetries is the number of RETRIES (so attempts = this + 1) on a
	// transient failure (timeout, connection reset, HTTP 429/5xx).
	cinemetaMaxRetries = 2

	// cinemetaBackoffBase is the first backoff delay; it doubles each retry with
	// added jitter, unless a Retry-After header dictates the wait.
	cinemetaBackoffBase = 300 * time.Millisecond
)

// Cinemeta is the keyless Cinemeta + metahub provider. It is safe for
// concurrent use.
type Cinemeta struct {
	baseURL string
	client  *http.Client
	ua      string
	limiter *minIntervalLimiter
	// sleep performs the retry backoff wait (injectable so tests do not block).
	sleep func(time.Duration)

	mu sync.Mutex
	// imdbByName caches a name-search result per "<kind>|<normalized name>";
	// "" is a cached negative (searched, no match) so a scan never re-queries a
	// name that did not resolve.
	imdbByName map[string]string
	// metaByIMDB caches a meta fetch per "<kind>|<imdb>"; a nil value is a
	// cached negative (fetched, no meta).
	metaByIMDB map[string]*cinemetaMeta
}

// NewCinemeta builds the provider against the public Cinemeta service.
func NewCinemeta() *Cinemeta { return newCinemeta(cinemetaBaseURL) }

// newCinemeta is the constructor with an overridable base URL (tests point it
// at an httptest server; no live network in CI).
func newCinemeta(baseURL string) *Cinemeta {
	return &Cinemeta{
		baseURL:    strings.TrimSuffix(baseURL, "/"),
		client:     &http.Client{Timeout: cinemetaTimeout},
		ua:         cinemetaUserAgent,
		limiter:    newMinIntervalLimiter(cinemetaMinInterval),
		sleep:      time.Sleep,
		imdbByName: map[string]string{},
		metaByIMDB: map[string]*cinemetaMeta{},
	}
}

// Name implements Provider.
func (c *Cinemeta) Name() string { return "cinemeta" }

// Network implements Provider.
func (c *Cinemeta) Network() bool { return true }

// MovieHash implements Provider: Cinemeta has no file-hash identity lookup (the
// resolver runs the moviehash -> IMDb step and hands the id in).
func (c *Cinemeta) MovieHash(string) (string, error) { return "", ErrNoMatch }

// MatchMovie implements Provider: resolve the movie's IMDb id (the hash-exact
// id when supplied, else a Cinemeta movie-catalog name search), then enrich
// title/year/description from Cinemeta and art from metahub. An unresolved
// title yields an empty match (the resolver keeps the clean parse).
func (c *Cinemeta) MatchMovie(q MovieQuery) (MovieMatch, error) {
	imdb := normalizeIMDb(q.IMDb)
	if imdb == "" {
		imdb = c.searchIMDB("movie", q.Title)
	}
	if imdb == "" {
		return MovieMatch{}, nil
	}
	title, year, desc := q.Title, q.Year, ""
	if meta := c.fetchMeta("movie", imdb); meta != nil {
		if meta.Name != "" {
			title = meta.Name
		}
		if y := yearFrom(meta.Year); y != "" {
			year = y
		}
		desc = stripHTML(meta.Description)
	}
	return MovieMatch{
		Title:       title,
		Year:        year,
		ID:          imdb,
		Description: desc,
		Art: map[string]string{
			"poster":   metahubPoster(imdb),
			"backdrop": metahubBackground(imdb),
		},
	}, nil
}

// MatchEpisode implements Provider: resolve the series' IMDb id (the hash-exact
// parent-series id when supplied, else a Cinemeta series-catalog name search),
// then enrich series title / episode title / description from Cinemeta and art
// from metahub (the series poster plus the per-episode still). An unresolved
// series yields an empty match.
func (c *Cinemeta) MatchEpisode(q EpisodeQuery) (EpisodeMatch, error) {
	imdb := normalizeIMDb(q.IMDb)
	if imdb == "" {
		imdb = c.searchIMDB("series", q.Series)
	}
	if imdb == "" {
		return EpisodeMatch{}, nil
	}
	series, epTitle, desc := q.Series, "", ""
	still, foundEpisode := "", false
	if meta := c.fetchMeta("series", imdb); meta != nil {
		if meta.Name != "" {
			series = meta.Name
		}
		desc = stripHTML(meta.Description)
		if v := meta.findEpisode(q.Season, q.Episode); v != nil {
			foundEpisode = true
			if t := firstNonEmpty(v.Name, v.Title); t != "" {
				epTitle = t
			}
			if o := stripHTML(firstNonEmpty(v.Overview, v.Description)); o != "" {
				desc = o
			}
			still = strings.TrimSpace(v.Thumbnail)
		}
	}
	// The episode tile art (refs #105) is the per-EPISODE still, not the series
	// poster: Cinemeta's video thumbnail when present, else the constructed
	// metahub still URL when Cinemeta had no record for this episode. A video
	// Cinemeta lists WITHOUT a thumbnail is an authoritative "no still" -> fall
	// back to the series poster. The series poster/backdrop stay available (the
	// backdrop and seriesPoster roles) for the series-detail header.
	if still == "" && !foundEpisode {
		still = metahubEpisodeStill(imdb, q.Season, q.Episode)
	}
	seriesPoster := metahubPoster(imdb)
	poster := still
	if poster == "" {
		poster = seriesPoster
	}
	return EpisodeMatch{
		Series:       series,
		Season:       q.Season,
		Episode:      q.Episode,
		EpisodeTitle: epTitle,
		ID:           imdb,
		Description:  desc,
		Art: map[string]string{
			"poster":       poster,
			"backdrop":     metahubBackground(imdb),
			"seriesPoster": seriesPoster,
		},
	}, nil
}

// searchIMDB resolves an IMDb id from a title via the Cinemeta catalog search
// (kind is "movie" or "series"), caching the answer (including a negative "")
// per normalized name so a scan queries each name at most once.
func (c *Cinemeta) searchIMDB(kind, name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	key := kind + "|" + NormalizeKey(name)
	c.mu.Lock()
	if id, seen := c.imdbByName[key]; seen {
		c.mu.Unlock()
		return id
	}
	c.mu.Unlock()

	var out cinemetaCatalog
	path := "/catalog/" + kind + "/top/search=" + url.PathEscape(name) + ".json"
	imdb := ""
	found, transient := c.get(path, &out)
	if found {
		// The result named exactly so, else the first: a search for "harrypotter" lists
		// "Harry Potter: Wizards of Baking" before "Harry Potter".
		for _, m := range out.Metas {
			id := normalizeIMDb(m.IMDBID)
			if id == "" {
				continue
			}
			if NormalizeKey(m.Name) == NormalizeKey(name) {
				imdb = id
				break
			}
			if imdb == "" {
				imdb = id
			}
		}
	}
	// Cache the answer (positive, or a genuine "no match"), but NEVER a transient
	// failure - caching that would poison the entry and stop it ever retrying.
	if !transient {
		c.mu.Lock()
		c.imdbByName[key] = imdb
		c.mu.Unlock()
	}
	return imdb
}

// fetchMeta fetches the Cinemeta meta record for an IMDb id (kind is "movie" or
// "series"), caching the answer (including a negative nil) per imdb.
func (c *Cinemeta) fetchMeta(kind, imdb string) *cinemetaMeta {
	key := kind + "|" + imdb
	c.mu.Lock()
	if m, seen := c.metaByIMDB[key]; seen {
		c.mu.Unlock()
		return m
	}
	c.mu.Unlock()

	var out cinemetaMetaResp
	var meta *cinemetaMeta
	found, transient := c.get("/meta/"+kind+"/"+imdb+".json", &out)
	if found {
		m := out.Meta
		meta = &m
	}
	// Same rule as the name search: never cache a transient failure as a
	// negative, or the imdb would never be retried.
	if !transient {
		c.mu.Lock()
		c.metaByIMDB[key] = meta
		c.mu.Unlock()
	}
	return meta
}

// get performs a rate-limited GET (each attempt bounded by a context timeout)
// with bounded retries on transient failures (network error, HTTP 429/5xx),
// honoring Retry-After. It reports found (a 200 body decoded into out) and
// transient (the failure was retryable and retries were exhausted, so the
// caller must NOT negatively cache the miss). A 404 or other permanent 4xx is
// (false, false): a genuine "no result" the caller may cache.
func (c *Cinemeta) get(path string, out interface{}) (found bool, transient bool) {
	for attempt := 0; ; attempt++ {
		c.limiter.wait()
		ok, retryable, retryAfter := c.tryGet(path, out)
		if ok {
			return true, false
		}
		if !retryable {
			return false, false
		}
		if attempt >= cinemetaMaxRetries {
			return false, true
		}
		c.sleep(backoffDelay(attempt, retryAfter))
	}
}

// tryGet performs one GET attempt. ok=true means a 200 was decoded into out;
// retryable reports whether a failure is transient (network error / 429 / 5xx).
func (c *Cinemeta) tryGet(path string, out interface{}) (ok, retryable bool, retryAfter time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), cinemetaTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return false, false, 0
	}
	req.Header.Set("User-Agent", c.ua)
	resp, err := c.client.Do(req)
	if err != nil {
		return false, true, 0 // network error / timeout: transient
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return false, false, 0 // a 200 with an unreadable body is not retryable
		}
		return true, false, 0
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return false, true, retryAfterHeader(resp.Header.Get("Retry-After"))
	default:
		return false, false, 0 // 404 and other 4xx: permanent no-result
	}
}

// backoffDelay is the retry wait: Retry-After when the server sent one, else an
// exponential backoff (base, 2x, 4x, ...) with up to base/2 added jitter.
func backoffDelay(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return retryAfter
	}
	d := cinemetaBackoffBase << uint(attempt)
	return d + time.Duration(rand.Int63n(int64(cinemetaBackoffBase/2)+1))
}

// retryAfterHeader parses a Retry-After delta-seconds header, or 0 when absent
// or not a plain number.
func retryAfterHeader(h string) time.Duration {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	if n, err := strconv.Atoi(h); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return 0
}

// --- Cinemeta JSON shapes ----------------------------------------------------

// cinemetaCatalog is the search response: only imdb_id is needed.
type cinemetaCatalog struct {
	Metas []struct {
		IMDBID string `json:"imdb_id"`
		Name   string `json:"name"`
	} `json:"metas"`
}

// cinemetaMetaResp wraps the meta record.
type cinemetaMetaResp struct {
	Meta cinemetaMeta `json:"meta"`
}

// cinemetaMeta is the canonical title/year/description plus the per-episode
// list for a series. Year is a raw JSON value because Cinemeta reports it as a
// string that may be a range ("2020", "2020-2023", "2020-").
type cinemetaMeta struct {
	IMDBID      string          `json:"imdb_id"`
	Name        string          `json:"name"`
	Year        json.RawMessage `json:"year"`
	Description string          `json:"description"`
	Videos      []cinemetaVideo `json:"videos"`
}

// cinemetaVideo is one episode entry. Thumbnail is the per-episode still URL
// (a metahub episodes.metahub.space link) Cinemeta serves when the episode has
// one; empty means the episode has no still.
type cinemetaVideo struct {
	Season      int    `json:"season"`
	Episode     int    `json:"episode"`
	Number      int    `json:"number"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Overview    string `json:"overview"`
	Description string `json:"description"`
	Thumbnail   string `json:"thumbnail"`
}

// findEpisode returns the video matching season+episode (accepting either the
// "episode" or the "number" field), or nil.
func (m *cinemetaMeta) findEpisode(season, episode string) *cinemetaVideo {
	s, e := atoiZero(season), atoiZero(episode)
	for i := range m.Videos {
		v := &m.Videos[i]
		ep := v.Episode
		if ep == 0 {
			ep = v.Number
		}
		if v.Season == s && ep == e {
			return v
		}
	}
	return nil
}

// --- metahub URL builders (pure string construction, no network) -------------

func metahubPoster(imdb string) string {
	return metahubImagesBase + "/poster/medium/" + imdb + "/img"
}

func metahubBackground(imdb string) string {
	return metahubImagesBase + "/background/medium/" + imdb + "/img"
}

// metahubEpisodeStill builds the per-episode still URL, or "" when the
// season/episode numbers are missing.
func metahubEpisodeStill(imdb, season, episode string) string {
	s, e := numericStr(season), numericStr(episode)
	if imdb == "" || s == "" || e == "" {
		return ""
	}
	return metahubEpisodesBase + "/" + imdb + "/" + s + "/" + e + "/w780.jpg"
}

// --- small helpers -----------------------------------------------------------

// NormalizeIMDbID canonicalizes an IMDb id to "tt" + zero-padded digits, or ""
// when it carries no digits. Exported for callers that resolve an id upstream
// of the provider (the OpenSubtitles-moviehash identifier).
func NormalizeIMDbID(s string) string { return normalizeIMDb(s) }

// normalizeIMDb canonicalizes an IMDb id to "tt" + at least 7 zero-padded
// digits (OpenSubtitles reports bare digits, sometimes unpadded). "" for input
// that carries no digits.
func normalizeIMDb(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "tt")
	digits := leadingDigits(s)
	if digits == "" {
		return ""
	}
	if len(digits) < 7 {
		digits = strings.Repeat("0", 7-len(digits)) + digits
	}
	if strings.Trim(digits, "0") == "" {
		// OpenSubtitles reports "0" for a missing id (e.g. a movie's absent
		// SeriesIMDBParent); an all-zero id is not real, and returning it would
		// wrongly skip the Cinemeta name-search fallback.
		return ""
	}
	return "tt" + digits
}

// leadingDigits returns the leading run of ASCII digits in s.
func leadingDigits(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return s[:i]
		}
	}
	return s
}

// yearFrom extracts a 4-digit year from Cinemeta's raw year value (a JSON
// string that may be a range, or occasionally a bare number).
func yearFrom(raw json.RawMessage) string {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	var digits strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
			if digits.Len() == 4 {
				break
			}
		} else if digits.Len() > 0 {
			break
		}
	}
	if digits.Len() == 4 {
		return digits.String()
	}
	return ""
}

// numericStr normalizes a possibly zero-padded number string ("01" -> "1") for
// the metahub still path; "" when it is not a number.
func numericStr(s string) string {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return ""
	}
	return strconv.Itoa(n)
}

// atoiZero parses an int, returning 0 on failure.
func atoiZero(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

// stripHTML removes HTML tags and unescapes entities from a summary (Cinemeta
// descriptions are usually plain text, but this is defensive and shared with
// any HTML-bearing summary).
func stripHTML(s string) string {
	if s == "" {
		return ""
	}
	s = htmlTagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	return strings.TrimSpace(s)
}

// minIntervalLimiter is a client-side throttle enforcing a minimum spacing
// between requests. wait() reserves the next slot and sleeps outside the lock,
// so concurrent callers are spaced without deadlocking. now/sleep are
// injectable for tests.
type minIntervalLimiter struct {
	mu    sync.Mutex
	last  time.Time
	min   time.Duration
	now   func() time.Time
	sleep func(time.Duration)
}

func newMinIntervalLimiter(min time.Duration) *minIntervalLimiter {
	return &minIntervalLimiter{min: min, now: time.Now, sleep: time.Sleep}
}

// wait blocks until this caller's spaced slot, reserving it before sleeping.
func (l *minIntervalLimiter) wait() {
	l.mu.Lock()
	now := l.now()
	next := now
	if !l.last.IsZero() && l.last.Add(l.min).After(now) {
		next = l.last.Add(l.min)
	}
	l.last = next
	d := next.Sub(now)
	l.mu.Unlock()
	if d > 0 {
		l.sleep(d)
	}
}
