package metadata

import (
	"github.com/DigitalCyberSoft/upcast/internal/metadata/artcache"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// art.go - poster/cover-art resolution for the /art endpoint (issue #105).
//
// The resolver (issue #37) records provider art URLs (poster/backdrop) on the
// resolved-metadata cache; the artcache package downloads and stores the
// images. This file joins the two: given a media path it finds the resolved
// poster URL and returns the cached image bytes. Everything here is read-only
// and network-free, so it is safe to call on the /art request path - a cache
// miss simply returns nothing and the caller falls back to the ffmpeg
// thumbnail.

// posterURL picks the preferred art URL from a resolved ArtURLs map: the
// poster (a movie's cover / a series' key art or episode still) when present,
// otherwise the backdrop. "" when the map carries neither.
func posterURL(art map[string]string) string {
	if art == nil {
		return ""
	}
	if u := art["poster"]; u != "" {
		return u
	}
	return art["backdrop"]
}

// backdropURL picks the wide backdrop art URL from a resolved ArtURLs map, or
// "" when the map carries none. Unlike posterURL it does NOT fall back to the
// poster: a caller that wants the real backdrop (the player/detail splash,
// issue #99) gets nothing here and falls back to the blurred poster itself.
func backdropURL(art map[string]string) string {
	if art == nil {
		return ""
	}
	return art["backdrop"]
}

// ResolvedPosterURL returns the provider poster/cover-art URL recorded for a
// media path in the resolved-metadata cache, or "" when the path has no
// resolved art (unresolved, offline baseline, or a non-movie/show doc). It
// performs no network I/O.
func ResolvedPosterURL(coll *store.Collection, path string) string {
	if coll == nil || path == "" {
		return ""
	}
	rec, ok, err := store.ResolvedMeta(coll, path)
	if err != nil || !ok {
		return ""
	}
	return posterURL(rec.ArtURLs)
}

// ResolvedBackdropURL returns the provider backdrop URL recorded for a media
// path in the resolved-metadata cache, or "" when the path has no resolved
// backdrop (unresolved, offline baseline, a TV episode - which carries only a
// still - or a non-movie/show doc). It performs no network I/O and never falls
// back to the poster, so the caller can distinguish "have a real backdrop" from
// "blur the poster instead" (issue #99).
func ResolvedBackdropURL(coll *store.Collection, path string) string {
	if coll == nil || path == "" {
		return ""
	}
	rec, ok, err := store.ResolvedMeta(coll, path)
	if err != nil || !ok {
		return ""
	}
	return backdropURL(rec.ArtURLs)
}

// seriesPosterURL picks the whole-show poster from a resolved ArtURLs map: the
// explicit series poster when present (a TV episode carries its per-episode
// still under "poster" AND the show cover under "seriesPoster"), otherwise the
// plain poster (a movie has no separate series poster). "" when neither exists.
func seriesPosterURL(art map[string]string) string {
	if art == nil {
		return ""
	}
	if u := art["seriesPoster"]; u != "" {
		return u
	}
	return art["poster"]
}

// ResolvedSeriesPosterURL returns the whole-show poster URL recorded for a media
// path (the series cover, distinct from an episode's per-episode still under
// ResolvedPosterURL), falling back to the plain poster when the record carries
// no separate series poster (a movie). It performs no network I/O.
func ResolvedSeriesPosterURL(coll *store.Collection, path string) string {
	if coll == nil || path == "" {
		return ""
	}
	rec, ok, err := store.ResolvedMeta(coll, path)
	if err != nil || !ok {
		return ""
	}
	return seriesPosterURL(rec.ArtURLs)
}

// CachedPoster returns the on-disk cached poster/cover-art bytes for a media
// path, or nil when the path has no resolved poster URL or its image is not
// cached yet. It never touches the network - it only reads what the enrichment
// pipeline has already downloaded - so a miss (offline, no provider key, not
// fetched yet) returns nil and the caller keeps the existing thumbnail/letter
// fallback.
func CachedPoster(coll *store.Collection, cache *artcache.Cache, path string) []byte {
	if cache == nil {
		return nil
	}
	url := ResolvedPosterURL(coll, path)
	if url == "" {
		return nil
	}
	if b, ok := cache.Read(url); ok {
		return b
	}
	return nil
}
