package metadata

import "testing"

// normalize_test.go - the resolver match-key rules (issue #37 step 3):
// same base rules as the library's module-32 normalizeName, plus the alias
// table and the Levenshtein fuzzy fallback.

func TestNormalizeKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"South Park", "southpark"},
		{"The South Park", "southpark"},
		{"South Park, The", "southpark"},
		// Leading/trailing "the" is stripped - the module-32 normalizeName
		// rule this key mirrors.
		{"The.Boys", "boys"},
		{"The Boys", "boys"},
		{"Ben & Jerry", "benandjerry"},
		{"24", "24"},
		{"Dune: Part Two", "duneparttwo"},
		{"  Padding spaces  ", "paddingspaces"},
		// Alias table (release shorthand → canonical), applied before the
		// article/punctuation rules.
		{"SP", "southpark"},
		{"sp", "southpark"},
		{"GOT", "gameofthrones"},
		{"LOTR", "lordoftherings"}, // canonical "the lord of the rings" → article-stripped
		{"B99", "brooklynninenine"},
		// Aliases never fire on substring collisions.
		{"Spartacus", "spartacus"},
		{"Spider-Man", "spiderman"},
		{"Suits", "suits"},
	}
	for _, tc := range cases {
		if got := NormalizeKey(tc.in); got != tc.want {
			t.Errorf("NormalizeKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLevenshtein(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"", "", 0},
		{"abc", "", 3},
		{"", "xyz", 3},
		{"kitten", "sitting", 3},
		{"southpark", "southparks", 1},
		{"south park", "southpark", 1},
		{"same", "same", 0},
	}
	for _, tc := range cases {
		if got := Levenshtein(tc.a, tc.b); got != tc.want {
			t.Errorf("Levenshtein(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestFuzzySeriesMatch(t *testing.T) {
	if !fuzzySeriesMatch("South Park", "South Park 2") {
		t.Error("close names should fuzzy-match")
	}
	if !fuzzySeriesMatch("The Office", "Office") {
		t.Error("normalized-equal-with-article names should fuzzy-match")
	}
	if fuzzySeriesMatch("24", "24 Hours") {
		t.Error("short names must never fuzzy-match across titles")
	}
	if fuzzySeriesMatch("South Park", "The Wire") {
		t.Error("unrelated names must not fuzzy-match")
	}
}
