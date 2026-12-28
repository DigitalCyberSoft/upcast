package store

import (
	"path/filepath"
	"slices"
	"testing"
)

// Names are names, not patterns: "C++" was an error, and "." stood for any character.
func TestSubtitlesOfNamesWithSigns(t *testing.T) {
	l := testLibrary(t)
	cpp, dots, spaces := filepath.FromSlash("/v/C++/C++ (1).srt"), filepath.FromSlash("/v/My.Show/a.srt"), filepath.FromSlash("/v/My Show/a.srt")
	for _, p := range []string{cpp, dots, spaces} {
		if err := l.AddSubtitle(Doc{"type": "subtitle", "path": p}); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := l.GetSubtitlesByFilename("c++ (1).mkv"); err != nil || !slices.Equal(got, []string{cpp}) {
		t.Errorf("by name: %q %v", got, err)
	}
	for _, p := range []string{cpp, dots, spaces} {
		if got, err := l.GetSubtitlesInFolder(filepath.Dir(p)); err != nil || !slices.Equal(got, []string{p}) {
			t.Errorf("in %s: %q %v", filepath.Dir(p), got, err)
		}
	}
}
