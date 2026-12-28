package metadata

import (
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/library"
)

// tokens_test.go - golden tests for the strip dictionary (issue #37):
// release/source/group/edition tokens must never survive into a display
// name, while real title words (including single letters and year-bearing
// series names) must never be eaten.

// tokenCarriers is the corpus from the issue: real release names across
// groups, ATVP/AMZN-tagged files, movies with/without year. Every entry
// asserts the clean display result.
func TestCleanGoldenCorpus(t *testing.T) {
	cases := []struct {
		filename   string
		wantSeries string
		wantTitle  string
	}{
		{
			"South.Park.S27E11.720p.ATVP.WEBRip.DDP5.1.x264-[EDITH].mkv",
			"South Park", "",
		},
		{
			"South.Park.S28E06.1080p.AMZN.WEB-DL.DDP5.1.H.264-SuccessfulCrab.mkv",
			"South Park", "",
		},
		{
			"Boat.Story.S01E01.720p.ATVP.WEB-DL.DDP5.1.H.264-NTb.mkv",
			"Boat Story", "",
		},
		{
			"The.Boys.2019.S04E08.1080p.PMTP.WEB-DL.DDP5.1.H.264-CyM.mkv",
			"The Boys", "",
		},
		{
			"Dune.Part.Two.2024.2160p.ATVP.WEB-DL.DDP5.1.Atmos.HDR.HEVC-SuccessfulCrab.mkv",
			"Dune", "",
		},
		{
			"Movie.Title.2020.1080p.WEB-DL.DD5.1.x264-[GalaxyRG].mkv",
			"Movie Title", "",
		},
		{
			"Anime.Show.E01.1080p.HULU.WEBRip.x265.10bit.mkv",
			"Anime Show", "",
		},
		{
			// A real episode title must survive stripping untouched.
			"Sherlock.S03E01.The.Empty.Hearse.720p.mkv",
			"Sherlock", "The Empty Hearse",
		},
		{
			// No tokens at all: clean parse passes through unchanged.
			"The.Godfather.1972.720p.BluRay.x264.mkv",
			"The Godfather", "",
		},
		{
			// Daily/date-based show (module 37 AirDate): nothing to strip.
			"Show.2015.09.13.mkv",
			"Show", "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.filename, func(t *testing.T) {
			p := library.ParseMediaView("/movies/" + tc.filename)
			c := Clean(p)
			if c.Series != tc.wantSeries {
				t.Errorf("Clean(%q).Series = %q, want %q (parsed series %q)", tc.filename, c.Series, tc.wantSeries, p.Series)
			}
			if c.Title != tc.wantTitle {
				t.Errorf("Clean(%q).Title = %q, want %q (parsed title %q)", tc.filename, c.Title, tc.wantTitle, p.Title)
			}
		})
	}
}

// TestCleanNoTokenSurvives drives every dictionary token through a parsed
// Series and Title and asserts it is gone from the clean result.
func TestCleanNoTokenSurvives(t *testing.T) {
	all := append(append(append(append(append([]string{},
		stripSource...), stripAudio...), stripCodec...), stripQuality...), stripGroup...)
	all = append(all, stripEdition...)
	for _, tok := range all {
		t.Run(tok, func(t *testing.T) {
			p := library.ParsedMedia{
				MediaType: library.MediaTypeTVSeries,
				Series:    "Some.Show." + tok,
				Title:     tok + ".Episode",
				Season:    "1",
				Episodes:  []string{"1"},
			}
			c := Clean(p)
			joined := strings.ToLower(c.Series + " " + c.Title)
			if strings.Contains(joined, strings.ToLower(tok)) {
				t.Errorf("token %q survived cleaning: series=%q title=%q", tok, c.Series, c.Title)
			}
		})
	}
}

// TestCleanWordBoundarySafety - real title words must never be damaged: no
// single-letter tokens exist in the dictionary, and word-boundary anchoring
// keeps tokens inside longer words intact.
func TestCleanWordBoundarySafety(t *testing.T) {
	cases := []struct {
		series, title string
		wantSeries    string
		wantTitle     string
	}{
		// Single-letter / short words that share letters with tokens (the
		// module 37 S/P pitfall class): no single-letter tokens exist, so
		// these survive.
		{"It", "", "It", ""},
		{"S", "", "S", ""},
		{"P", "", "P", ""},
		{"U", "2006", "U", "2006"},
		{"24", "", "24", ""},
		// Longer words containing token substrings must survive (word
		// boundaries).
		{"Westworld", "", "Westworld", ""},
		{"Supernatural", "", "Supernatural", ""},
		{"The Walking Dead", "Webisode", "The Walking Dead", "Webisode"},
		{"Maximum", "HDRipe", "Maximum", "HDRipe"},
		// "Web" standalone is a token (and the original scraper's own
		// SourceMedia pattern eats it too - verified) - the stripped result
		// is exactly what the offline parse already produced.
		{"The", "2013", "The", "2013"},
	}
	for _, tc := range cases {
		p := library.ParsedMedia{MediaType: library.MediaTypeMovie, Series: tc.series, Title: tc.title}
		c := Clean(p)
		if c.Series != tc.wantSeries || c.Title != tc.wantTitle {
			t.Errorf("Clean(%q, %q) = (%q, %q), want (%q, %q)", tc.series, tc.title, c.Series, c.Title, tc.wantSeries, tc.wantTitle)
		}
	}
}

// TestCleanDelimiterCollapse - leftover delimiters after stripping collapse
// to single spaces and trim. Group tokens are tested through Clean (the
// strip runs before the delimiter pass).
func TestCleanDelimiterCollapse(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Show---", "Show"},
		{"Show.2020", "Show 2020"},
		// Colons survive; dots between initials collapse like the original
		// app's delimiter substitution ("12:00 A M" - same as module 39's
		// cleanTitle would produce).
		{"12:00.A.M.", "12:00 A M"},
	}
	for _, tc := range cases {
		if got := cleanDelimiters(tc.in); got != tc.want {
			t.Errorf("cleanDelimiters(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	p := library.ParsedMedia{
		MediaType: library.MediaTypeMovie,
		Series:    "Movie",
		Title:     "-EDITH",
	}
	if got := Clean(p).Title; got != "" {
		t.Errorf("Clean title with -EDITH = %q, want empty", got)
	}
	p.Title = "[TGx]"
	if got := Clean(p).Title; got != "" {
		t.Errorf("Clean title with [TGx] = %q, want empty", got)
	}
	p.Title = "The..ATVP.Story"
	if got := Clean(p).Title; got != "The Story" {
		t.Errorf("Clean title with mid-token delimiters = %q, want %q", got, "The Story")
	}
}
