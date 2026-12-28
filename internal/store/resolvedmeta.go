package store

import "path/filepath"

// resolvedmeta.go adds the resolved-metadata cache for the metadata
// resolution pipeline (issue #37): one record per media path holding the
// token-stripped / provider-resolved display fields (clean title, year,
// season/episode, episode title, provider ids, art URLs, confidence, source)
// together with the file's mtime (unix ms) and size (bytes) at resolve time.
// A rescan reuses the cached result only when both mtime and size still
// match, mirroring the FileDurationCache pattern in scanner.go, so rescans
// never re-strip or re-hit providers for unchanged files. Pinned records
// (user corrections, #34) are preserved by the resolver and never
// overwritten by a lower-ranked result.

// ResolvedMetaCache is the persisted shape of one resolved-metadata record.
// Confidence is one of the library package's ConfidenceHigh/Medium/Low
// values; Source is "embedded", "provider" or "parse" (issue #37 design
// rule: the offline clean parse is the baseline, resolution only upgrades).
type ResolvedMetaCache struct {
	// Series and Title are the display fields after token-stripping /
	// provider enrichment (Series for shows and movies, Title for the
	// episode/movie title token).
	Series string
	Title  string
	// EpisodeTitle is the provider-resolved human episode title ("" when
	// unknown - clients fall back to "Episode NN").
	EpisodeTitle string
	Year         string
	Season       string
	Episodes     []string
	// IDs holds provider identifiers (e.g. "tmdb": "603").
	IDs map[string]string
	// ArtURLs holds provider art URLs (e.g. "poster", "backdrop").
	ArtURLs map[string]string
	// Description is the provider plot overview/synopsis ("" for the offline
	// parse - the clean parse carries no synopsis).
	Description string
	// Confidence ranks the result; Source names where it came from.
	Confidence string
	Source     string
	// Provider names the provider that produced a non-parse result ("" for
	// the clean parse).
	Provider string
	// Pinned marks a user correction that the resolver must not overwrite
	// with an automatic result (#34 seam).
	Pinned bool
	// MTimeMS/Size are the file's stat at resolve time; a rescan reuses the
	// record only when both still match.
	MTimeMS int64
	Size    int64
	// MTimeNS is the same time in nanoseconds within its second, as a file can be
	// written twice within a millisecond. Zero for pre-existing records: they go by
	// MTimeMS alone.
	MTimeNS int64
	// ResolvedAtMS is when the record was last written (unix ms). It backs the
	// resolver's negative-cache TTL: a provider miss is retried in the
	// background only once this is old enough, so rescans do not re-query the
	// network for the same unresolved file. Zero for pre-existing records.
	ResolvedAtMS int64
	// Rules is the version of the resolver's matching rules the record was made with
	// (0 for pre-existing records).
	Rules int
}

// ResolvedMeta reads the cached resolved-metadata record for the file at
// path. A file with no cached record yields a zero-value result (OK false).
func ResolvedMeta(coll *Collection, path string) (ResolvedMetaCache, bool, error) {
	doc, err := coll.FindOne(Query{"path": path})
	if err != nil || doc == nil {
		return ResolvedMetaCache{}, false, err
	}
	if _, ok := doc["mtime"]; !ok {
		return ResolvedMetaCache{}, false, nil
	}
	return resolvedMetaFrom(doc), true, nil
}

// ResolvedMetaIn reads the cached records of the files directly in dir, by path.
func ResolvedMetaIn(coll *Collection, dir string) (map[string]ResolvedMetaCache, error) {
	docs, err := coll.Find(Query{})
	if err != nil {
		return nil, err
	}
	out := map[string]ResolvedMetaCache{}
	for _, d := range docs {
		if p := d.GetString("path"); filepath.Dir(p) == dir && d["mtime"] != nil {
			out[p] = resolvedMetaFrom(d)
		}
	}
	return out, nil
}

func resolvedMetaFrom(doc Doc) ResolvedMetaCache {
	return ResolvedMetaCache{
		Series:       doc.GetString("series"),
		Title:        doc.GetString("title"),
		EpisodeTitle: doc.GetString("episodeTitle"),
		Year:         doc.GetString("year"),
		Season:       doc.GetString("season"),
		Episodes:     stringList(doc["episodes"]),
		IDs:          stringMap(doc["ids"]),
		ArtURLs:      stringMap(doc["artURLs"]),
		Description:  doc.GetString("description"),
		Confidence:   doc.GetString("confidence"),
		Source:       doc.GetString("source"),
		Provider:     doc.GetString("provider"),
		Pinned:       doc.GetBool("pinned"),
		MTimeMS:      doc.GetInt64("mtime"),
		MTimeNS:      doc.GetInt64("mtimeNS"),
		Size:         doc.GetInt64("size"),
		ResolvedAtMS: doc.GetInt64("resolvedAt"),
		Rules:        int(doc.GetInt64("rules")),
	}
}

// SetResolvedMeta stores the resolved-metadata record for the file at path
// (upserted by path) with the mtime/size it was resolved at.
func SetResolvedMeta(coll *Collection, path string, r ResolvedMetaCache) error {
	_, err := coll.Upsert(Query{"path": path}, Doc{
		"path":         path,
		"series":       r.Series,
		"title":        r.Title,
		"episodeTitle": r.EpisodeTitle,
		"year":         r.Year,
		"season":       r.Season,
		"episodes":     r.Episodes,
		"ids":          r.IDs,
		"artURLs":      r.ArtURLs,
		"description":  r.Description,
		"confidence":   r.Confidence,
		"source":       r.Source,
		"provider":     r.Provider,
		"pinned":       r.Pinned,
		"mtime":        r.MTimeMS,
		"mtimeNS":      r.MTimeNS,
		"size":         r.Size,
		"resolvedAt":   r.ResolvedAtMS,
		"rules":        r.Rules,
	})
	return err
}

// RemoveResolvedMeta drops the resolved-metadata record for path (called
// when the file is removed from the library).
func RemoveResolvedMeta(coll *Collection, path string) error {
	_, err := coll.Remove(Query{"path": path})
	return err
}

// stringList flattens a stored []interface{} (from JSON) into []string.
func stringList(v interface{}) []string {
	arr, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// stringMap flattens a stored map[string]interface{} (from JSON) into
// map[string]string.
func stringMap(v interface{}) map[string]string {
	m, ok := v.(map[string]interface{})
	if !ok {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, e := range m {
		if s, ok := e.(string); ok {
			out[k] = s
		}
	}
	return out
}
