package library

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// namefolders.go adds what the folders of a file say to what its name says: the series an
// "S01E02.mkv" belongs to, the season a "05 - Title.mkv" is in, the film behind a "video.mkv".

// ParseMedia reads a path: the file name first, then its folders.
func ParseMedia(path string) *parsedMedia {
	base := filepath.Base(path)
	p := ParseFilename(base)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	in := placeOf(path)

	if n, ok := numbersOnly(stem, in, p); ok {
		p.MediaType, p.Series, p.Year = MediaTypeTVSeries, "", ""
		p.Episodes = []string{n}
	} else if len(stem) > 2 && in.series == "" && bareNumber.MatchString(stem) && !strings.Contains(stem, " ") {
		p.MediaType, p.Series, p.Year, p.Episodes = MediaTypeMovie, stem, "", []string{} // 300, 1984: films
	}
	if m := lastNumber.FindStringSubmatch(p.Series); m != nil && p.MediaType == MediaTypeMovie && p.Year == "" && strings.EqualFold(m[1], in.series) {
		p.MediaType, p.Series, p.Episodes = MediaTypeTVSeries, m[1], []string{m[2]} // Show 05, in Show
	}
	if p.MediaType == MediaTypeMovie && in.season != "" && !(in.volume && p.Year != "") {
		if e := withSeason(stem, in.season); e != nil { // Show 1.05, in Season 1
			lead, title := p.Series, ""
			if e.lead != "" {
				lead = titleCase(e.lead)
			}
			if e.lead == "" {
				lead = ""
			}
			title = titleCase(e.rest)
			p.MediaType, p.Series, p.Title, p.Season, p.Episodes = MediaTypeTVSeries, lead, title, in.season, []string{e.episode}
		} else { // an episode by its place, but which one cannot be told
			p.MediaType, p.Confidence = MediaTypeVideo, ConfidenceLow
			p.Season, p.Title, p.Series = in.season, p.Series, ""
			return p
		}
	}
	if p.MediaType == MediaTypeTVSeries {
		fillEpisode(p, in)
	} else {
		fillMovie(p, in, len(base))
	}
	return p
}

func fillEpisode(p *parsedMedia, in place) {
	if p.Season == nil && in.season != "" && len(p.Episodes) > 0 {
		p.Season = in.season
		for i, e := range p.Episodes { // 105 in season 1 is episode 5
			if len(e) == 3 && strings.TrimLeft(in.season, "0") == e[:1] {
				p.Episodes[i] = e[1:]
			}
		}
	}
	if p.Series == "" {
		p.Series = in.series
	}
	if t := strings.TrimPrefix(p.Title, p.Series+" - "); t != p.Title {
		p.Title = titleCase(t)
	}
	switch {
	case p.Series == "" || len(p.Episodes) == 0 && p.AirDate == "" && !p.IsExtra:
		p.MediaType, p.Confidence = MediaTypeVideo, ConfidenceLow
	case p.Season == nil && len(p.Episodes) > 0:
		p.Confidence = ConfidenceMedium
	default:
		p.Confidence = ConfidenceHigh
	}
}

// muchMore is how many characters a file name has to be longer than the title in it before the
// rest counts as the description of a release.
const muchMore = 18

func fillMovie(p *parsedMedia, in place, nameLen int) {
	switch {
	case p.Series != "" && nameLen-len(p.Series) > muchMore:
		p.Confidence = ConfidenceHigh
	case in.release != nil: // the folder is a release, the file in it is only called video.mkv
		if !strings.EqualFold(p.Series, in.release.Series) {
			p.Title = p.Series
		}
		p.Series, p.Confidence = in.release.Series, ConfidenceHigh
		if p.Year == "" {
			p.Year = in.release.Year
		}
	case p.Series != "":
		p.Confidence = ConfidenceMedium
	default:
		p.MediaType, p.Confidence = MediaTypeVideo, ConfidenceLow
	}
}

// place is what the folders of a file say.
type place struct {
	series  string
	season  string
	volume  bool         // the season is a volume or a book: films come in those too
	release *parsedMedia // the nearest folder, when it is named like a film's release
}

// general folders say nothing about what is in them.
var general = regexp.MustCompile(`(?i)^(?:new ?folder.*|desktop|(?:my )?(?:documents|videos?|pictures|movies|music|downloads?)|tv|tv ?show|(?:tv )?(?:shows|series|episodes)|films|dropbox|torrents?|complete[d]?|incomplete|all|media|)$`)

var (
	seasonFolder = regexp.MustCompile(`(?i)^(.*?)[\s._-]*\b(?:(seasons?|series|saison|sezon|staffel|temporada|ssn|sn|se|s)|(volume|book))[ _-]*(\d{1,3})(?:[ ,_-]+(?:to )?s?(\d{1,3}))?\b(.*)$`)
	moreSeasons  = regexp.MustCompile(`(?i)^[\s._-]*(?:e\d|x\d)`)
)

func placeOf(path string) place {
	var out place
	dir := filepath.Dir(path)
	for depth := 0; depth < 3; depth++ {
		name := filepath.Base(dir)
		if name == "." || name == string(filepath.Separator) || name == filepath.VolumeName(dir) {
			break
		}
		if m := seasonFolder.FindStringSubmatch(name); m != nil && !moreSeasons.MatchString(m[6]) {
			if out.season == "" {
				n := m[4]
				if m[5] != "" && m[5] != n {
					n = "" // several seasons
				}
				if n != "" {
					out.season, out.volume = twoDigits(n), m[3] != ""
				}
			}
			if s := folderName(m[1]); s != "" {
				out.series = s
				break
			}
			dir = filepath.Dir(dir)
			continue
		}
		if general.MatchString(name) {
			break
		}
		if depth == 0 {
			if r := assemble(readSpans(name)); r.MediaType == MediaTypeMovie && r.Series != "" && len(name)-len(r.Series) > muchMore {
				out.release = r
			}
		}
		out.series = folderName(name)
		break
	}
	return out
}

// folderName is the series a folder is named after.
func folderName(s string) string {
	if p := assemble(readSpans(s)); p.Series != "" {
		return p.Series
	}
	return titleCase(strings.Trim(strings.Map(func(r rune) rune {
		if strings.ContainsRune(gaps, r) {
			return ' '
		}
		return r
	}, s), " -"))
}

var bareNumber = regexp.MustCompile(`^(\d{1,4})(?: - .*)?$`)

// numbersOnly reads "05.mkv", "105.mkv" and "105 - Title.mkv" by the folder they are in.
func numbersOnly(stem string, in place, p *parsedMedia) (string, bool) {
	m := bareNumber.FindStringSubmatch(stem)
	if m == nil || p.Series != "" && p.Series != stem {
		return "", false
	}
	n, _ := strconv.Atoi(m[1])
	if in.season == "" && (in.series == "" || len(m[1]) > 3) {
		return "", false
	}
	if len(m[1]) > 2 {
		n %= 100
	}
	return twoDigits(strconv.Itoa(n)), true
}

// lastNumber: a name that ends in two digits. Three could be season and episode, or neither.
var lastNumber = regexp.MustCompile(`^(.*\S) (\d{2})$`)

type numbered struct{ lead, episode, rest string }

var seasonDot = regexp.MustCompile(`^(.*?)(?:^|[ ._]|- )(\d{1,2})[.-](\d{2})(?:$|[ ._-]+(.*)$)`)

// withSeason reads "Show 1.05 Title" when the folder says that this is season 1.
func withSeason(stem, season string) *numbered {
	m := seasonDot.FindStringSubmatch(stem)
	if m == nil || twoDigits(m[2]) != season {
		return nil
	}
	title := ""
	if r := assemble(readSpans(m[4])); m[4] != "" {
		title = r.Series
	}
	return &numbered{lead: strings.Trim(m[1], " ._-"), episode: m[3], rest: title}
}

// parseVTS reads a chapter of a copied DVD: .../Film/VIDEO_TS/VTS_01_2.VOB is part 2 of Film.
func parseVTS(path string) *parsedMedia {
	base := filepath.Base(path)
	m := dvdChapter.FindStringSubmatch(strings.TrimSuffix(base, filepath.Ext(base)))
	if m == nil {
		return &parsedMedia{MediaType: MediaTypeVideo, Confidence: ConfidenceLow, Series: base}
	}
	dir := filepath.Dir(path)
	if strings.EqualFold(filepath.Base(dir), "VIDEO_TS") {
		dir = filepath.Dir(dir)
	}
	p := &parsedMedia{MediaType: MediaTypeMovie, Confidence: ConfidenceHigh, Series: filepath.Base(dir), Part: m[2]}
	if count(m[1]) > 1 {
		p.Title = "Extras"
	}
	return p
}
