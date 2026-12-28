package library

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// mediadoc.go makes the library entry of a file, and the two lines a player shows for it.

// Titles the clients replace with the file name.
const (
	titleUnknown   = "_UNCATAGORIZED_" // the spelling the clients look for
	titleHomeMovie = "_HOMEMOVIE_"
)

// ParseTitleSubtitle gives the two lines for a playing file: "Show" and "Season 01 - Episode 02:
// Pilot", or "Film (2010)" and its subtitle. A name that cannot be read is shown as it is.
func ParseTitleSubtitle(path string) (title, subtitle string) { return titleLines(path, true) }

// ParseShortTitleSubtitle is the same without the year and the episode's title.
func ParseShortTitleSubtitle(path string) (title, subtitle string) { return titleLines(path, false) }

func titleLines(path string, full bool) (string, string) {
	p := ParseMedia(path)
	if p.Confidence == ConfidenceLow {
		return filepath.Base(path), ""
	}
	var parts []string
	for _, x := range []struct {
		name string
		v    interface{}
	}{{"Part", p.Part}, {"Disc", p.Disc}, {"Volume", p.Volume}} {
		if v := interfaceString(x.v); v != "" && (p.MediaType == MediaTypeMovie || x.name == "Part") {
			parts = append(parts, x.name+" "+v)
		}
	}
	if p.MediaType == MediaTypeMovie {
		if p.Title != "" {
			parts = append(parts, strings.TrimSpace(p.Title))
		}
		name := p.Series
		if full && p.Year != "" {
			name += " (" + p.Year + ")"
		}
		return name, strings.Join(parts, " ")
	}
	var at []string
	if p.Season != nil {
		at = append(at, "Season "+interfaceString(p.Season))
	}
	switch len(p.Episodes) {
	case 0:
	case 1:
		at = append(at, "Episode "+p.Episodes[0])
	default:
		at = append(at, "Episodes "+strings.Join(p.Episodes, ", "))
	}
	if p.AirDate != "" && len(p.Episodes) == 0 {
		at = append(at, p.AirDate)
	}
	line := strings.TrimSpace(strings.Join(append([]string{strings.Join(at, " - ")}, parts...), " "))
	if full && p.Title != "" {
		if line != "" {
			line += ": "
		}
		line += p.Title
	}
	return p.Series, line
}

// GetTVMovieHint is TV_SERIES for a file in a season's folder, and "" when its folder says nothing.
func GetTVMovieHint(path string) string {
	if seasonFolder.MatchString(filepath.Base(filepath.Dir(path))) {
		return MediaTypeTVSeries
	}
	return ""
}

// BuildMediaDoc makes the library entry of a file, or nil for a file that has no place in the
// library.
func BuildMediaDoc(path string) store.Doc {
	switch DetermineType(path) {
	case "SUBTITLE":
		return store.Doc{"type": docTypeSubtitle, "path": path}
	case "AUDIO":
		return store.Doc{"type": docTypeAudio, "path": path, "filename": filepath.Base(path)}
	case "VIDEO":
	default:
		return nil
	}
	doc := store.Doc{"path": path, "hidden": false, "part": nil, "dateAdded": time.Now().UnixMilli(), "dateModified": modifiedMS(path)}
	film := func(title string, subtitle, year interface{}, adult bool) store.Doc {
		doc["type"], doc["title"], doc["subtitle"], doc["year"], doc["isAdult"] = docTypeMovie, title, subtitle, year, adult
		doc["normalizedName"] = normalizeName(title)
		return doc
	}
	var p *parsedMedia
	switch GetVideoSubType(path) {
	case SubTypeSample, SubTypeWarez:
		return nil
	case SubTypeAdult:
		return film(titleUnknown, nil, nil, true)
	case SubTypeDCIM:
		return film(titleHomeMovie, filepath.Base(path), nil, false)
	case SubTypeVOB:
		p = parseVTS(path)
	default:
		p = ParseMedia(path)
	}
	if p.Confidence == ConfidenceLow {
		return film(titleUnknown, nil, nil, false)
	}
	doc["part"] = nilOr(interfaceString(p.Part))
	title := nilOr(sanitizeEpisodeTitle(strings.TrimSpace(p.Title)))
	if p.MediaType == MediaTypeMovie {
		return film(p.Series, title, nilOr(p.Year), false)
	}
	doc["type"], doc["series"], doc["title"], doc["season"] = docTypeShow, p.Series, title, nilOr(interfaceString(p.Season))
	doc["normalizedName"], doc["airDate"] = normalizeName(p.Series), nilOr(p.AirDate)
	eps := make([]interface{}, len(p.Episodes))
	for i, e := range p.Episodes {
		eps[i] = e
	}
	doc["episodes"] = eps
	return doc
}

func nilOr(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func interfaceString(v interface{}) string {
	switch v := v.(type) {
	case string:
		return v
	case int64:
		return strconv.FormatInt(v, 10)
	}
	return ""
}

// normalizeName is the key entries of one series share. Stored libraries, hidden lists and
// watch progress use it, so what it returns for a name must not change.
func normalizeName(name string) string {
	return PlainWords(strings.ReplaceAll(WithoutThe(strings.ToLower(name)), "&", "and"))
}

// WithoutThe takes "the" off the start of a name in lower case, and off the end where lists put it:
// "office, the".
func WithoutThe(s string) string {
	if rest, ok := strings.CutPrefix(s, "the"); ok {
		s = rest
		if s != "" && strings.ContainsRune(" \t\n\f\r", rune(s[0])) {
			s = s[1:]
		}
	}
	if start, ok := strings.CutSuffix(s, "the"); ok {
		if strings.HasSuffix(start, ",") {
			return start[:len(start)-1]
		}
		if n := len(start) - 2; n >= 0 && start[n] == ',' && strings.ContainsRune(" \t\n\f\r", rune(start[n+1])) {
			return start[:n]
		}
	}
	return s
}

// PlainWords keeps the letters and digits of a text in lower case. What is not ASCII counts as a
// letter.
func PlainWords(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 128 && (r < '0' || r > '9') && (r < 'a' || r > 'z') {
			return -1
		}
		return r
	}, s)
}

func modifiedMS(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.ModTime().UnixMilli()
}
