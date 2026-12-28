package library

import (
	"os"
	"path/filepath"
	"testing"
)

// BuildMediaDoc regression fixtures (issue #35): real ~/Downloads-style
// release names whose parsed "title" is a junk source/release token must
// produce a doc with NO title (the UI then renders a clean "Episode NN"),
// while genuine episode titles must be kept. The scraper oracle tests pin
// the parse layer unchanged; this test pins the sanitizer's effect on the
// resulting library doc.
func TestBuildMediaDocStripsJunkTitles(t *testing.T) {
	dir := t.TempDir()
	// Show docs: parsed episode title (junk stripped → empty, real → kept).
	shows := map[string]string{
		// The ATVP case from the issue: the tag sits right after SxxEyy and
		// the frozen scraper reclassifies it as the episode title.
		"Severance.S02E01.ATVP.WEB-DL.1080p.mkv":      "",
		"Ted.Lasso.S01E02.ATVP.WEB-DL.1080p.x264.mkv": "",
		// Codec/group junk in other shapes.
		"south.park.s27e04.1080p.web.h264-successfulcrab.mkv": "",
		"Rick.and.Morty.S28E02.1080p.WEB.h264-EDITH.mkv":      "",
		"Show.S01E03.EZTVx.to.mkv":                            "",
		// Genuine episode titles must survive.
		"Show.S01E04.Pilot.1080p.WEB-DL.mkv":               "Pilot",
		"Breaking.Bad.S05E16.Felina.1080p.BluRay.x264.mkv": "Felina",
	}
	// Movies: doc "title" is the series; the parsed title lands in "subtitle"
	// and must be stripped when it is a junk tag.
	movies := []string{
		"Some.Movie.2024.2160p.WEB-DL.DV.HEVC.mkv",
	}
	for name := range shows {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("stub"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range movies {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("stub"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, wantTitle := range shows {
		doc := BuildMediaDoc(filepath.Join(dir, name))
		if doc == nil {
			t.Fatalf("BuildMediaDoc(%s): nil doc", name)
		}
		if got := doc.GetString("title"); got != wantTitle {
			t.Errorf("BuildMediaDoc(%s): title = %q, want %q", name, got, wantTitle)
		}
	}
	for _, name := range movies {
		doc := BuildMediaDoc(filepath.Join(dir, name))
		if doc == nil {
			t.Fatalf("BuildMediaDoc(%s): nil doc", name)
		}
		if got := doc.GetString("subtitle"); got != "" {
			t.Errorf("BuildMediaDoc(%s): movie subtitle = %q, want empty (junk stripped)", name, got)
		}
	}
}
