package library

import (
	"regexp"
	"strconv"
)

// terseNameRe is how some release groups name an episode:
//
//	<group>-<show, run together>-<season and episode, 4 digits>-<height>-<source>
//	afo-harrypotter-0102-720-web[EZTVx.to].mkv
//
// Read word by word, that one would be a movie called "Harrypotter 0102".
var terseNameRe = regexp.MustCompile(`^([a-z0-9]{2,10})-([a-z][a-z0-9.]*)-(\d{2})(\d{2})-(480|576|720|1080|2160)p?-([a-z]+)(.*)$`)

// expandTerseName rewrites such a name into the usual one the scraper reads
// (harrypotter.S01E02.720p.web[EZTVx.to].mkv) and returns any other unchanged. Four
// digits that read as a year are left alone: that is a movie's name.
func expandTerseName(name string) string {
	m := terseNameRe.FindStringSubmatch(name)
	if m == nil {
		return name
	}
	if n, _ := strconv.Atoi(m[3] + m[4]); n >= 1900 && n < 2100 || m[3] == "00" || m[4] == "00" {
		return name
	}
	return m[2] + ".S" + m[3] + "E" + m[4] + "." + m[5] + "p." + m[6] + m[7]
}
