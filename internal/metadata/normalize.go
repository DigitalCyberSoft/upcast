package metadata

import (
	"strings"

	"github.com/DigitalCyberSoft/upcast/internal/library"
)

// normalize.go builds the stable match key used for provider queries and
// for comparing provider results against the parse (issue #37 step 3). The
// library package's normalizeName makes the stored keys and stays as it is; this is the
// resolver-side extension: same base rules plus an alias table and a
// Levenshtein distance for fuzzy series matching.

// aliasMap maps common release-shorthand series names to their canonical
// long form, applied before NormalizeKey. Kept deliberately small - an
// alias only earns its place when the short form would otherwise never
// match a provider's full title.
var aliasMap = map[string]string{
	"sp":     "south park",
	"got":    "game of thrones",
	"lotr":   "the lord of the rings",
	"tlotr":  "the lord of the rings",
	"bcs":    "better call saul",
	"tbbt":   "the big bang theory",
	"himitm": "how i met your mother",
	"tmnt":   "teenage mutant ninja turtles",
	"twd":    "the walking dead",
	"suits":  "suits",
	"bb":     "breaking bad",
	"b99":    "brooklyn nine nine",
	"aot":    "attack on titan",
	"dc":     "dc comics",
	"marvel": "marvel",
	"disney": "disney",
	"warner": "warner bros",

	// Released under half its name, which matches no full title.
	"maxtonhall":  "maxton hall: the world between us",
	"maxton hall": "maxton hall: the world between us",
}

// NormalizeKey is the resolver's stable match key: lowercase, & → "and",
// leading/trailing "the" dropped, punctuation removed (the same rules as
// library.normalizeName). The alias table is applied first so
// release shorthand still matches provider titles.
func NormalizeKey(s string) string {
	s = canonicalSeries(s)
	s = strings.TrimSpace(s)
	s = strings.ToLower(s)
	if i := strings.Index(s, "&"); i >= 0 {
		s = s[:i] + "and" + s[i+1:]
	}
	s = library.PlainWords(library.WithoutThe(s))
	return s
}

// canonicalSeries applies the alias table (exact, case-insensitive whole
// token; not a substring replace, so "sp" never damages "spartacus").
func canonicalSeries(s string) string {
	key := strings.ToLower(strings.TrimSpace(s))
	if alias, ok := aliasMap[key]; ok {
		return alias
	}
	return s
}

// Levenshtein returns the edit distance between a and b (classic dynamic
// program; used for fuzzy series matching when NormalizeKey equality fails).
func Levenshtein(a, b string) int {
	ar, br := []rune(a), []rune(b)
	la, lb := len(ar), len(br)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	cur := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			cur[j] = min3(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[lb]
}

// fuzzyThreshold is the max edit distance for a MEDIUM-confidence fuzzy
// series match (relative to the longer of the two names).
const fuzzyThreshold = 2

// fuzzySeriesMatch reports whether a (normalized, token-stripped) series
// name matches b closely enough for a MEDIUM-confidence provider match:
// exact normalized equality is handled by the caller (HIGH); here only the
// Levenshtein fallback lives, with a minimum length guard so short names
// (e.g. "24", "3") can never fuzzy-match across titles.
func fuzzySeriesMatch(a, b string) bool {
	na, nb := NormalizeKey(a), NormalizeKey(b)
	longer := len(na)
	if len(nb) > longer {
		longer = len(nb)
	}
	if longer < 6 {
		return false
	}
	return Levenshtein(na, nb) <= fuzzyThreshold
}

func min3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}
