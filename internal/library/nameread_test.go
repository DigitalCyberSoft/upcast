package library

import (
	"fmt"
	"testing"
)

// Names the first reader got wrong, from real libraries.
func TestReadsNames(t *testing.T) {
	const d = "/v/Downloads/"
	for _, c := range []struct{ path, want string }{
		{d + "The Pretender/Season 1/The Pretender - S01E10 - The Better Part of Valor.mkv", "The Pretender | S01 [10] | The Better Part of Valor"},
		{d + "All Censored - Volume 1 (1929-1944)/Angel Puss (1944) (1080p BluRay x265).mkv", "Angel Puss | 1944"},
		{d + "Half Man (2026) - S01E01 - Episode 1 (1080p BluRay x265).mkv", "Half Man | S01 [01]"},
		{d + "The.Italian.Job.1969.ITALIAN.1080p.mkv", "The Italian Job | 1969"},
		{d + "French Kiss (1995).mkv", "French Kiss | 1995"},
		{d + "Show.S01E02v2.720p.mkv", "Show | S01 [02]"},
		{d + "Panorama.S2020E05.mkv", "Panorama | S2020 [05]"},
		{d + "Show.1x02-1x03.mkv", "Show | S01 [02 03]"},
		{d + "Show-Name-2019-05-06-Guest.mkv", "Show Name | 2019-05-06 | Guest"},
		{d + "300.mkv", "300"},
		{d + "Dune.Part.Two.2024.2160p.WEB-DL.mkv", "Dune | 2024"},
		{d + "Show.S01E02.Part.Two.720p.mkv", "Show | S01 [02] | Part Two"},
		{d + "Mr Robot/Season 01/Mr Robot 02.mkv", "Mr Robot | S01 [02]"},
		{d + "Mr Robot/Season 01/02.mkv", "Mr Robot | S01 [02]"},
		{d + "Mr Robot/Season 01/102 - Ones.mkv", "Mr Robot | S01 [02] | Ones"},
		{d + "Show Season 1/Show 1.02 Title.mkv", "Show | S01 [02] | Title"},
		{d + "Show.S01-S03.1080p/Show.S02E05.mkv", "Show | S02 [05]"},
		{d + "Inception.2010.1080p.BluRay.x264-GRP/video.mkv", "Inception | 2010 | Video"},
	} {
		p := ParseMedia(fromSlash(c.path))
		got := p.Series
		if p.MediaType == MediaTypeTVSeries {
			got += " | "
			if p.AirDate != "" {
				got += p.AirDate
			} else {
				got += fmt.Sprintf("S%v %v", p.Season, p.Episodes)
			}
		} else if p.Year != "" {
			got += " | " + p.Year
		}
		if p.Title != "" {
			got += " | " + p.Title
		}
		if got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.path, got, c.want)
		}
	}
}

// Stored libraries, hidden lists and watch progress hold these keys.
func TestNormalizeNameKeepsItsKeys(t *testing.T) {
	for name, want := range map[string]string{"The Movie": "movie", "Movie, The": "movie", "A & B": "aandb", "Mr. Robot": "mrrobot", "Amélie 2": "amélie2", "Theory": "ory"} {
		if got := normalizeName(name); got != want {
			t.Errorf("normalizeName(%q) = %q, want %q", name, got, want)
		}
	}
}
