package store

// EpisodeTitles is the resolved-episode-title cache (issue #35): one doc per
// (normalized series, season, episode) key, so a series is looked up once and
// titles survive restarts without re-hitting the metadata provider. The cache
// is only ever written by the opt-in enrichment path, which is off by default
// (no provider configured).
type EpisodeTitles struct {
	c *Collection
}

// NewEpisodeTitles wraps the episode-titles collection.
func NewEpisodeTitles(c *Collection) *EpisodeTitles {
	return &EpisodeTitles{c: c}
}

// Get returns the cached title for the key, if any.
func (e *EpisodeTitles) Get(series string, season, episode int) (string, bool) {
	doc, err := e.c.FindOne(Query{"series": series, "season": season, "episode": episode})
	if err != nil || doc == nil {
		return "", false
	}
	t := doc.GetString("title")
	return t, t != ""
}

// Set caches the title for the key (upsert: later rescans reuse it).
func (e *EpisodeTitles) Set(series string, season, episode int, title string) {
	if title == "" {
		return
	}
	_, _ = e.c.Upsert(Query{"series": series, "season": season, "episode": episode}, Doc{
		"series":  series,
		"season":  season,
		"episode": episode,
		"title":   title,
	})
}
