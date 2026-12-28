// Package metadata is the resolution layer for library metadata (issue #37):
// it takes what the file name reader made of a name and produces clean,
// rich display fields - token-stripped names, provider-resolved episode
// titles, confidence-ranked, cached by path + mtime + size.
package metadata

import (
	"regexp"
	"strings"

	"github.com/DigitalCyberSoft/upcast/internal/library"
)

// Token lists, issue #37 design: a thorough dictionary of release/source/
// group/edition tokens stripped AFTER the name is read. The reader's own rules
// (library/nameread.go) leave modern streaming tags alone, so things like
// ATVP / DDP5.1 / -EDITH otherwise leak into Series/Title. Every token is
// matched word-boundary-anchored and case-insensitively so real title words
// are never eaten (there are no single-letter tokens at all). Longer tokens are
// listed first so e.g. "HDR10+" strips before "HDR".
var (
	// stripSource: streaming-service and release-source tags.
	stripSource = []string{
		"WEB-DL", "WEBRip", "WEB-DLRip", "WEBRipRip", "WEBRip",
		"AMZN", "ATVP", "PMTP", "DSNP", "HULU", "STAN", "HMAX", "MAX", "iP", "NF",
		"WEB", "BluRay", "Blu-Ray", "HDTV", "DVB",
	}
	// stripAudio: modern audio tags (the scraper only knows AC3/DTS-era).
	stripAudio = []string{
		"DDP5.1", "DDP5 1", "DD5.1", "DD5 1", "TrueHD", "Atmos", "DTS-HD",
		"AAC", "AC3", "DTS", "FLAC", "Opus",
	}
	// stripCodec: video codecs (x264/x265/H264/H265 are already parsed by
	// the scraper, but stripped again for defense when they leak via the
	// path).
	stripCodec = []string{
		"x264", "x265", "H264", "H265", "H.264", "H.265", "HEVC", "AVC",
		"HEV1", "HDR10+", "HDR10", "DV",
	}
	// stripQuality: resolution/quality tags.
	stripQuality = []string{
		"2160p", "1080p", "720p", "480p", "576p", "540p", "360p", "4K", "HDR",
		"10bit", "8bit", "REMUX", "PROPER", "REPACK", "RERIP", "UHD",
	}
	// stripGroup: release groups and tracker/site tags. The leading
	// delimiters are part of the filename (e.g. "-EDITH", "[TGx]"); the
	// bare names are stripped and the leftover delimiters cleaned by
	// cleanDelimiters.
	stripGroup = []string{
		"SuccessfulCrab", "GalaxyRG", "GalaxyTV", "EDITH", "HUZZAH", "BONE",
		"TGx", "EZTVx.to", "eztv", "RARBG", "YTS", "YIFY", "ETRG",
	}
	// stripEdition: edition/language tags.
	stripEdition = []string{
		"Directors Cut", "Director's Cut", "Extended", "MULTI", "DUAL",
		"SUBBED", "UNCUT", "UNRATED", "INTERNAL",
	}
)

// stripTokenRe compiles the full dictionary once (word-boundary anchored,
// case-insensitive; literal dots/dashes escaped via regexp.QuoteMeta).
var stripTokenRe = compileTokenRe(
	stripSource, stripAudio, stripCodec, stripQuality, stripGroup, stripEdition,
)

func compileTokenRe(lists ...[]string) *regexp.Regexp {
	parts := make([]string, 0, 64)
	for _, list := range lists {
		for _, t := range list {
			parts = append(parts, `\b`+regexp.QuoteMeta(t)+`\b`)
		}
	}
	return regexp.MustCompile(`(?i)(?:` + strings.Join(parts, `|`) + `)`)
}

// Cleaned is the token-stripped display result for one parsed file.
type Cleaned struct {
	// Series is the clean series/collection name ("" for plain videos).
	Series string
	// Title is the clean episode/movie title token ("" when the parse had
	// none, or when its only tokens were release tags).
	Title string
}

// Clean strips the release/source/group/edition dictionary from the parsed
// Series and Title fields, then collapses leftover delimiters. It is a pure
// display cleanup applied AFTER the scraper; the scraper output itself is
// untouched. The result is the clean display key the resolver matches
// providers against, and the names that may surface in the UI - tokens like
// ATVP / AMZN / DDP5.1 / -EDITH never survive.
func Clean(parsed library.ParsedMedia) Cleaned {
	return Cleaned{
		Series: cleanDelimiters(stripTokenRe.ReplaceAllString(parsed.Series, " ")),
		Title:  cleanDelimiters(stripTokenRe.ReplaceAllString(parsed.Title, " ")),
	}
}

// cleanDelimiters collapses runs of separator characters (the scraper's
// delimiter class: . _ - ( [ { } and whitespace) into single spaces and
// trims the ends, so "-EDITH" → "" and "The..ATVP.Story" → "The Story".
// It iterates to a fixpoint because token stripping interleaves spaces with
// separator runs (each replacement pass can expose the next one).
func cleanDelimiters(s string) string {
	for {
		prev := s
		s = separatorRe.ReplaceAllString(s, " ")
		if s == prev {
			break
		}
	}
	return strings.TrimSpace(s)
}

// separatorRe matches one or more delimiters plus surrounding whitespace
// (or a pure whitespace run). The colon is deliberately excluded so titles
// like "12:00 A.M." survive.
var separatorRe = regexp.MustCompile(`\s*[._\-\(\[\{\]\}]+\s*|[\s]+`)
