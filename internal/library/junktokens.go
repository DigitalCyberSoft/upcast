package library

import (
	"regexp"
	"strings"
)

// This file is the offline junk-title sanitizer (issue #35). The file
// name reader (nameread.go) surfaces release/source/format
// tokens as episode (or movie) "titles" when the tag sits right after the
// SxxEyy part (e.g. "Severance.S02E01.ATVP.WEB-DL.1080p.mkv" parses with
// title "Atvp"). Its results are pinned by the oracle tests, so the junk is
// stripped here, at the point where a parsed title becomes a library document.
//
// The denylist is deliberately conservative: dropping a genuine one-word
// episode title that collides with a tag (e.g. an episode literally titled
// "Max") is accepted - the UI falls back to a clean "Episode NN", and the
// opt-in metadata provider (internal/library/titles) restores the real title
// when configured.

// junkTitleTokens is the denylist, keyed by the normalized form of the title:
// lowercase, every non-alphanumeric run collapsed to "." ("Eztvx To" →
// "eztvx.to", "Ddp 5.1" → "ddp.5.1"). Whole-title match only.
var junkTitleTokens = map[string]bool{
	// Streaming sources (the ATVP/AMZN/... tags lifted out of release names).
	"atvp": true, "amzn": true, "pmtp": true, "dsnp": true, "nf": true,
	"hulu": true, "max": true, "hbo": true, "hbo.max": true, "ip": true,
	"stan": true, "hmax": true, "roku": true, "crav": true,
	"netflix": true, "prime": true, "prime.video": true, "disney": true,
	"disney.plus": true, "paramount": true, "paramount.plus": true,
	"peacock": true, "appletv": true, "appletv.plus": true, "mubi": true,
	"showtime": true, "starz": true, "crunchyroll": true,
	// Formats / containers / codecs / quality tags.
	"web": true, "web.dl": true, "webdl": true, "web.rip": true, "webrip": true,
	"hdtv": true, "hdr": true, "hdr10": true, "dv": true,
	"ddp5.1": true, "ddp.5.1": true, "ddp": true, "dd": true,
	"h264": true, "h265": true, "x264": true, "x265": true, "hevc": true,
	"aac": true, "ac3": true, "dts": true, "truehd": true, "atmos": true,
	"2160p": true, "1080p": true, "720p": true, "480p": true, "4k": true,
	"uhd": true, "remux": true, "bluray": true, "blu.ray": true,
	"bdrip": true, "brrip": true, "dvd": true, "dvdrip": true,
	"cam": true, "proper": true, "repack": true, "imax": true,
	"hq": true, "sdr": true, "hlg": true, "10bit": true, "8bit": true,
	// Famous release groups (beyond the shape heuristic below, which catches
	// ALL-CAPS / camel-cased group tokens but not plain TitleCase ones).
	"edith": true, "successfulcrab": true, "tgx": true, "eztv": true,
	"eztvx": true, "eztvx.to": true, "yify": true, "yts": true,
	"rarbg": true, "rutracker": true, "megusta": true, "internal": true,
	"ctrlhd": true, "d0x": true, "galaxy": true, "cmrg": true, "fgt": true,
	"x0r": true, "sparks": true, "ntb": true, "cimmerian": true,
}

// formatLeadJunk is the subset of codec / resolution / source-format tokens
// that mark a whole title as a release-name fragment when they LEAD it (the
// first dash- or space-delimited component), e.g. "X265-Elite" = [codec]-[group],
// "H264-EDITH", "1080p WEB". A real episode title never begins with a codec or
// resolution token, so the whole thing is dropped (issue #35). Deliberately
// limited to UNAMBIGUOUS tokens: streaming-service words that double as real
// words ("Max", "Prime") and short tags ("HQ", "DD", "DV", "4K", "Web") are
// EXCLUDED so real titles like "HQ Trivia" or "Web of Lies" are never dropped.
// This is what catches "X265-Elite": the reader title-cases the raw
// "x265-ELiTE" to "X265-Elite" before sanitizing, which hides the release-group
// shape from stripTrailingReleaseGroup, so the leading codec token is the tell.
var formatLeadJunk = map[string]bool{
	"h264": true, "h265": true, "x264": true, "x265": true, "hevc": true, "avc": true,
	"2160p": true, "1080p": true, "720p": true, "480p": true,
	"webdl": true, "web.dl": true, "webrip": true, "web.rip": true,
	"hdtv": true, "bdrip": true, "brrip": true, "dvdrip": true,
	"hdr10": true, "ddp5.1": true, "ddp.5.1": true, "10bit": true,
}

// junkBracketRe matches bracketed group tags ("[TGx]", "[EZTVx.to]").
var junkBracketRe = regexp.MustCompile(`\[[^\]]*\]`)

// sanitizeEpisodeTitle returns "" when title is really a release/source/
// format/group token (so the stored doc title is absent and the UI falls back
// to a clean "Episode NN"), and otherwise the title with any trailing
// release-group token stripped. Applied in BuildMediaDoc to the parsed title
// of show AND movie docs.
func sanitizeEpisodeTitle(title string) string {
	t := strings.TrimSpace(title)
	if t == "" {
		return ""
	}
	// Strip bracketed group tags: "Some Title [TGx]" → "Some Title"; a title
	// that is nothing but a bracketed tag ("[TGx]") → "". A dash left dangling
	// by the bracket ("The Real Episode-[TGx]") is trimmed too.
	t = junkBracketRe.ReplaceAllString(t, " ")
	t = strings.TrimRight(strings.TrimSpace(t), "-")
	t = strings.TrimSpace(t)
	if t == "" {
		return ""
	}
	// Whole-title denylist hit on the normalized key ("Atvp", "Ddp 5.1",
	// "2160p", "Eztvx To").
	if junkTitleTokens[junkKey(t)] {
		return ""
	}
	// Leading codec/resolution token → the whole title is a release-name
	// fragment ("X265-Elite", "H264-EDITH", "1080p WEB"): issue #35. Checked
	// before the trailing-group strip so a "H264-Edith" resolves to "" rather
	// than the leftover codec prefix "H264".
	if formatLeadJunk[leadingComponentKey(t)] {
		return ""
	}
	// Trailing release-group token: "The Real Episode-EDITH" → "The Real
	// Episode". A title that is purely a group already fell out above.
	if stripped, ok := stripTrailingReleaseGroup(t); ok {
		return stripped
	}
	return t
}

// leadingComponentKey returns the junkKey of the title's first dash- or
// whitespace-delimited component: "X265-Elite" → "x265", "1080p WEB" → "1080p".
func leadingComponentKey(t string) string {
	idx := strings.IndexAny(t, "- \t")
	first := t
	if idx >= 0 {
		first = t[:idx]
	}
	return junkKey(first)
}

// junkKey normalizes a title to its denylist key: lowercase with every
// non-alphanumeric run collapsed to a single ".".
func junkKey(t string) string {
	var sb strings.Builder
	seenSep := false
	for _, r := range t {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			if seenSep && sb.Len() > 0 {
				sb.WriteByte('.')
			}
			seenSep = false
			sb.WriteRune(r)
			continue
		}
		seenSep = true
	}
	return strings.ToLower(sb.String())
}

// stripTrailingReleaseGroup removes a trailing dash-separated release-group
// token and returns the cleaned prefix with ok=true ("" when nothing was
// stripped): the group counts as junk when it is a known denylist token
// ("-EDITH", "-TGx") or matches the release-group shape - all-caps ("EDITH",
// "WEBRIP") or camel-cased with an internal capital ("SuccessfulCrab", "TGx",
// "EZTVx.to"). Lowercase trailing words ("Cobra-Kai") and pure numbers
// ("Episode-6") are never treated as groups.
func stripTrailingReleaseGroup(t string) (string, bool) {
	i := strings.LastIndex(t, "-")
	if i < 0 {
		return "", false
	}
	group := strings.TrimSpace(t[i+1:])
	if group == "" {
		return "", false
	}
	if !junkTitleTokens[junkKey(group)] && !isReleaseGroupShape(group) {
		return "", false
	}
	return strings.TrimSpace(t[:i]), true
}

// isReleaseGroupShape reports whether token looks like a release-group name:
// a single word (no spaces) that is either ALL-CAPS or camel-cased with an
// uppercase after the first character.
func isReleaseGroupShape(g string) bool {
	if g == "" {
		return false
	}
	for _, r := range g {
		if r == ' ' || r == '\t' {
			return false
		}
	}
	hasLower, hasUpper, upperAfterFirst := false, false, false
	for i, r := range g {
		switch {
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= 'A' && r <= 'Z':
			hasUpper = true
			if i > 0 {
				upperAfterFirst = true
			}
		}
	}
	if hasUpper && !hasLower {
		return true // ALL-CAPS: "EDITH", "WEBRIP", "DDP5.1"
	}
	return hasLower && upperAfterFirst // camel-cased with an internal capital
}
