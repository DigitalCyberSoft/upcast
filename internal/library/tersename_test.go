package library

import "testing"

// A terse scene name is read as the episode it is; a name that only resembles one is
// read as before.
func TestTerseReleaseNames(t *testing.T) {
	for name, want := range map[string][3]string{
		"afo-harrypotter-0102-720-web[EZTVx.to].mkv": {"Harrypotter", "01", "02"},
		"afo-maxtonhall-0305-720-web.mkv":            {"Maxtonhall", "03", "05"},
		"grp-the.show-1012-1080p-hdtv.mkv":           {"The Show", "10", "12"},
	} {
		p := ParseMediaView("/tv/" + name)
		if p.MediaType != MediaTypeTVSeries || p.Series != want[0] || p.Season != want[1] || len(p.Episodes) != 1 || p.Episodes[0] != want[2] {
			t.Errorf("%s: type=%s series=%q season=%q episodes=%v, want %v", name, p.MediaType, p.Series, p.Season, p.Episodes, want)
		}
	}
	for _, name := range []string{
		"afo-somefilm-2012-1080-web.mkv", // a year
		"afo-somefilm-0012-1080-web.mkv", // no season 0
		"afo-harrypotter-0102.mkv",       // no resolution and source
		"Harry.Potter.S01E01.1080p.WEB.mkv",
		"Emily in Paris S06E01.mkv",
	} {
		if got := expandTerseName(name); got != name {
			t.Errorf("%s was rewritten to %s", name, got)
		}
	}
}
