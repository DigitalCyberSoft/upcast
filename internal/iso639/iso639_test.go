package iso639

import "testing"

func TestSame(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"en", "eng", true}, {"EN", "eng", true}, {"fre", "fra", true}, {"en", "es", false}, {"", "", false}, {"zz", "zz", true}, {"zz", "en", false}, {"pt", "pb", false}, {"no", "nob", true}} {
		if got := Same(c.a, c.b); got != c.want {
			t.Errorf("Same(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestWordsAreNoLanguages(t *testing.T) {
	for _, w := range []string{"new", "war", "day", "the", "sdh", "mkv", ""} {
		if got := Language(w); got != "" {
			t.Errorf("Language(%q) = %q", w, got)
		}
	}
}

func TestOpenSubtitles(t *testing.T) {
	for code, want := range map[string]string{"en": "eng", "fra": "fre", "pb": "pob", "sr": "scc", "el": "ell", "nb": "nor", "xx": "all", "": "all", "zu": "all"} {
		if got := OpenSubtitles(code); got != want {
			t.Errorf("OpenSubtitles(%q) = %q, want %q", code, got, want)
		}
	}
}
