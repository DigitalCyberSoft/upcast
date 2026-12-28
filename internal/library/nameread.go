package library

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// nameread.go reads a file name word by word. Every word, or short run of words, gets one role:
// season and episode, date, year, picture, source, codec, sound, part, or noise that says nothing
// about the title. What gets no role is text. The first run of text is the name of the series or
// film; for an episode, the next one can be its title. namefolders.go adds what the folders say.

// What a file name turned out to describe.
const (
	MediaTypeTVSeries = "TV_SERIES"
	MediaTypeMovie    = "MOVIE"
	MediaTypeVideo    = "VIDEO" // neither could be made out
)

// How sure the reading is.
const (
	ConfidenceHigh   = "HIGH"
	ConfidenceMedium = "MEDIUM"
	ConfidenceLow    = "LOW"
)

// parsedMedia is what could be read from a file name and its folders. Numbers of seasons and
// episodes are kept as text with two digits at least.
type parsedMedia struct {
	MediaType       string
	Confidence      string
	Series          string // the film's name too
	Title           string
	Season          interface{} // a string, nil when unknown
	Episodes        []string
	AirDate         string
	Year            string
	Part            interface{} // a number, or nil
	Disc            interface{}
	Volume          interface{}
	IsExtra         bool // an opening or ending
	SourceMedia     string
	VideoCodec      string
	VideoResolution string
	AudioCodec      string
	AudioChannels   string
	Extension       string
}

type role uint8

const (
	text role = iota
	noise
	episode // a season, episodes, or both
	date
	year
	picture
	source
	codec
	sound
	part
	disc
	volume
	theme  // an opening or ending
	number // 05: an episode, unless something else says which
)

// span is a run of words with one role.
type span struct {
	role     role
	value    string // the text, or the value as written
	season   string
	episodes []string
	number   int64
	channels string
}

const gaps = " ._()[]{}"

// rule recognises one thing at the start of a word. The match has to end where a word can end.
type rule struct {
	re    *regexp.Regexp
	make  func(m []string) span
	group bool // "x264-GROUP": what a hyphen adds is the release group
	film  bool // only before any episode number: after one, "Part Two" is the title
}

func pattern(s string) *regexp.Regexp { return regexp.MustCompile(`^(?i:` + s + `)`) }

func as(r role) func([]string) span {
	return func(m []string) span { return span{role: r, value: m[len(m)-1]} }
}

func counted(r role) func([]string) span {
	return func(m []string) span { return span{role: r, value: m[1], number: count(m[1])} }
}

var (
	numbersIn = regexp.MustCompile(`(?i)\d+[abcdf]?`)
	months    = `(?:jan|feb|mar|march|apr|april|may|jun|june|jul|july|aug|sept?|oct|nov|dec)`
	yearDigit = `(?:18|19|20)\d\d`
	numeral   = `(\d{1,2}|viii|vii|vi|iv|ix|iii|ii|i|v|x)`
)

// dates written with one separator throughout: 2019.05.06, 6.may.2019, 06.05.19.
func dates(sep string) string {
	q := regexp.QuoteMeta(sep)
	return yearDigit + q + `(?:\d{1,2}|` + months + `)` + q + `\d{1,2}|\d{1,2}` + q + months + q + yearDigit + `|[0-3]\d` + q + `[0-3]\d` + q + `(?:` + yearDigit + `|\d\d)`
}

// rules are tried in this order at every word.
var rules = []rule{
	{re: pattern(`(?:www\.)?[a-z0-9-]+\.(?:com|net|org|info)`), make: as(noise)},
	{re: pattern(`\d+(?:\.\d+)?[ .]?[gm]b`), make: as(noise)},

	{re: pattern(`s(\d{1,3}|20\d\d)[ ._x]?((?:[ ._-]?ep?\d{1,3}[abcdf]?)+)(?:v\d)?`), make: func(m []string) span { return episodeSpan(m[1], m[2]) }},
	{re: pattern(`(\d{1,2})x(\d{1,3}[abcdf]?(?:[x-](?:\d{1,2}x)?\d{2}[abcdf]?)*)(?:v\d)?`), make: func(m []string) span {
		return episodeSpan(m[1], againRe.ReplaceAllString(m[2], "-"))
	}},
	{re: pattern(`(?:season|series|saison|sezon|staffel|temporada)[ ._-]*(\d{1,3})`), make: func(m []string) span { return episodeSpan(m[1], "") }},
	{re: pattern(`s(\d{1,3})`), make: func(m []string) span { return episodeSpan(m[1], "") }},
	{re: pattern(`(?:episode|episodio|ep)[ ._-]*(\d{1,3}[abcdf]?(?:-?ep?\d{1,3}[abcdf]?)*)(?:v\d)?`), make: func(m []string) span { return episodeSpan("", m[1]) }},
	{re: pattern(`e(\d{1,3}[abcdf]?(?:-?e\d{1,3}[abcdf]?)*)(?:v\d)?`), make: func(m []string) span { return episodeSpan("", m[1]) }},

	{re: pattern(dates(".") + "|" + dates("-") + "|" + dates("_")), make: func(m []string) span {
		return span{role: date, value: strings.ReplaceAll(m[0], "_", ".")}
	}},
	{re: pattern(yearDigit + ` (?:\d{1,2}|` + months + `) \d{1,2}|\d{1,2} ` + months + ` ` + yearDigit), make: as(date)},
	{re: pattern(yearDigit + `[01]\d[0-3]\d|\d{6}`), make: as(date)},

	{re: pattern(`\d{3,4}x\d{3,4}|(?:360|450|480|540|576|720|864|900|1080)p|(?:720|1080)i?|m?hd`), make: as(picture), group: true},
	{re: pattern(yearDigit), make: as(year)},

	{re: pattern(`(?:blu-?ray|b[dr]rip|hddvd|(?:dvd|hd|hdtv|web|tv|vhs|ppv|vod|dvb|ds|sat)[ .-]?rip|web[ .-]?dl|web|hdtv|[sp]dtv|dvd(?:scr|[59r])?|screener|scr|telesync|telecine|workprint|hdts|hdtc|hdcam|cam|ts|tc|vhs|tv)`), make: as(source), group: true},
	{re: pattern(`[xh]\.?264|hevc|avc|xvid|divx\d?|wmv`), make: as(codec), group: true},
	{re: pattern(`(ac3|aac|dts|flac|vorbis|mp3|dd)(?:[._]?([2-8]\.[01]))?`), make: func(m []string) span { return span{role: sound, value: m[1], channels: m[2]} }, group: true},

	{re: pattern(`(?:part|pt)[ ._-]*` + numeral), make: counted(part)},
	{re: pattern(`(?:part|pt)[ ._-]+(one|two|three|four|five|six)`), film: true, make: func(m []string) span {
		return span{role: part, value: m[1], number: numberWords[strings.ToLower(m[1])]}
	}},
	{re: pattern(`(\d)[ ]?of[ ]?\d`), make: counted(part)},
	{re: pattern(`dis[ck][ .]*(\d{1,2})`), make: counted(disc)},
	{re: pattern(`(?:volume|vol)[ ._]*` + numeral), make: counted(volume)},
	{re: pattern(`(creditless[ ._-]|nc)?(op|ed)(\d?)`), make: themeSpan},
	{re: pattern(`(?:extended|directors|final)[ .]cut`), make: as(noise), group: true},
	{re: pattern(`(?:truefrench|korsub|swesub|chssub|proper|repack|rerip|internal|real|extended|unrated|uncut|uncensored|remastered|limited|multi|dubbed|subbed|dual|subforced|hardsub|fastsub|subs|retail|readnfo|nfofix|cropped|sample|complete series|whole series|3d|hc|ws|md|ld|r5(?:[ .]line)?|cd\d{1,2}|\dcd|torrent)`), make: as(noise), group: true},
}

var numberWords = map[string]int64{"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6}

var againRe = regexp.MustCompile(`[x-]\d{1,2}x`)

// count reads 7 and VII alike.
func count(s string) int64 {
	n := int64(0)
	if s != "" && s[0] >= '0' && s[0] <= '9' {
		for _, c := range s {
			n = n*10 + int64(c-'0')
		}
		return n
	}
	val := map[byte]int64{'i': 1, 'v': 5, 'x': 10}
	s = strings.ToLower(s)
	for i := range len(s) {
		v := val[s[i]]
		if i+1 < len(s) && val[s[i+1]] > v {
			v = -v
		}
		n += v
	}
	return n
}

// twoDigits writes 5 as 05, and drops the zeros in front of a longer number. A letter stays.
func twoDigits(s string) string {
	num := strings.TrimRight(s, "abcdf")
	tail := s[len(num):]
	num = strings.TrimLeft(num, "0")
	for len(num) < 2 {
		num = "0" + num
	}
	return num + tail
}

func episodeSpan(season, eps string) span {
	s := span{role: episode}
	if season != "" {
		s.season = twoDigits(season)
	}
	for _, e := range numbersIn.FindAllString(strings.ToLower(eps), -1) {
		s.episodes = append(s.episodes, twoDigits(e))
	}
	return s
}

func themeSpan(m []string) span {
	s := map[string]string{"op": "Opening", "ed": "Ending"}[strings.ToLower(m[2])]
	if m[1] != "" {
		s = " Creditless " + s // the space in front is part of the title clients have always been sent
	}
	if m[3] != "" {
		s += " " + m[3]
	}
	return span{role: theme, value: s}
}

// ParseFilename reads a file name without looking at its folders.
func ParseFilename(name string) *parsedMedia {
	stem, ext := splitExt(expandTerseName(name))
	p := assemble(readSpans(stem))
	p.Extension = ext
	return p
}

func splitExt(name string) (stem, ext string) {
	if i := strings.LastIndexByte(name, '.'); i >= 0 && !strings.ContainsAny(name[i+1:], gaps+"-") {
		return name[:i], name[i+1:]
	}
	return name, ""
}

// languageAlone: a language that stands alone is the language of the file. In The Italian Job it is
// part of the name.
var languageAlone = set("english french german italian spanish swedish hindi")

// readSpans gives every part of the name its role.
func readSpans(s string) []span {
	parts, spaced := separators(s)
	var out []span
	isTV := false
	say := func(x span) {
		out = append(out, x)
		isTV = isTV || x.role == episode || x.role == date
	}
	var run strings.Builder // text so far
	flush := func() {
		if t := strings.Trim(run.String(), gaps+"-,"); t != "" && !languageAlone[strings.ToLower(t)] {
			say(span{role: text, value: t})
		}
		run.Reset()
	}
	box := 0
	for i := 0; i < len(s); {
		c := s[i]
		if strings.IndexByte(gaps, c) >= 0 || c == '-' {
			switch c {
			case '(', '[', '{':
				flush()
				box++
			case ')', ']', '}':
				box = max(0, box-1)
			}
			if box == 0 {
				if c == '-' && strings.Contains(parts, "-") {
					run.WriteByte(' ')
				} else {
					run.WriteString(keepGap(s, i, spaced))
				}
			}
			i++
			continue
		}
		if x, n := readNumbered(s, i, spaced, len(out) > 0 || strings.TrimSpace(run.String()) != ""); n > 0 {
			flush()
			say(x)
			i += n
			continue
		}
		if x, n := readRule(s[i:], parts, isTV); n > 0 && !(x.role == theme && out == nil && run.Len() == 0) {
			flush()
			say(x)
			i += n
			continue
		}
		w := s[i : i+wordLen(s[i:], parts)]
		for j := range w { // clip-2019-11-06: a date or an episode can follow a hyphen
			if w[j] == '-' {
				if x, n := readRule(w[j+1:], parts, isTV); n > 0 && (x.role == episode || x.role == date) {
					w = w[:j]
					break
				}
			}
		}
		if box > 0 { // a remark: a group, a country, a checksum
			i += len(w)
			continue
		}
		if lead, x, ok := readTail(w); ok {
			run.WriteString(lead)
			flush()
			say(x)
		} else {
			run.WriteString(w)
		}
		i += len(w)
	}
	flush()
	return out
}

// separators tells what parts the words of a name: gaps alone, or hyphens too when there is nothing
// else. spaced is true for a name written with spaces, where a dot belongs to its word.
func separators(s string) (parts string, spaced bool) {
	spaces, dots, box := 0, 0, 0
	for i, c := range s {
		switch c {
		case '(', '[', '{':
			if box++; i > 0 && s[i-1] == ' ' {
				spaces--
			}
		case ')', ']', '}':
			box--
		case ' ':
			if box <= 0 {
				spaces++
			}
		case '.', '_':
			if box <= 0 {
				dots++
			}
		}
	}
	if spaces == 0 && strings.Count(s, "-") > max(dots, 1) {
		return gaps + "-", false
	}
	return gaps, spaces > 0 && spaces >= dots || dots == 0
}

func wordLen(s, parts string) int {
	if i := strings.IndexAny(s, parts); i >= 0 {
		return i
	}
	return len(s)
}

// keepGap is how the gap at i reads inside a title: dots and underscores are spaces, except in
// 2.0 and S.W.A.T, and in a name that has real spaces.
func keepGap(s string, i int, spaced bool) string {
	switch s[i] {
	case '-':
		return "-"
	case '.', '_':
		if spaced {
			return map[byte]string{'.': ".", '_': " "}[s[i]]
		}
		if i > 0 && i+1 < len(s) {
			a, b := s[i-1], s[i+1]
			if isDigit(a) && isDigit(b) || lone(s, i-1) && lone(s, i+1) {
				return "."
			}
		}
	}
	return " "
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// lone: the letter at i is a word of its own.
func lone(s string, i int) bool {
	gap := func(j int) bool { return j < 0 || j >= len(s) || strings.IndexByte(gaps, s[j]) >= 0 }
	return !isDigit(s[i]) && !gap(i) && gap(i-1) && gap(i+1)
}

// readRule applies the rules at the start of a word and returns the length used.
func readRule(s, parts string, isTV bool) (span, int) {
	for _, r := range rules {
		m := r.re.FindStringSubmatch(s)
		if m == nil || r.film && isTV {
			continue
		}
		n := len(m[0])
		if n < len(s) && s[n] != '-' && strings.IndexByte(gaps, s[n]) < 0 {
			continue
		}
		x := r.make(m)
		if r.group && n < len(s) && s[n] == '-' && parts == gaps {
			if _, k := readRule(s[n+1:], parts, isTV); k == 0 { // DTS-HD is two things, x264-GROUP one
				n += wordLen(s[n:], gaps)
			}
		}
		return x, n
	}
	return span{}, 0
}

var tailRe = regexp.MustCompile(`(?i)^(.*?)(?:s(\d{1,2})((?:-?ep?\d{1,3})+)|(\d{1,2})x(\d{2})|(\d{6})|\We(\d{1,3}))$`)

// readTail finds a marker at the end of a word: ShowS01E02. What stands before it is text.
func readTail(w string) (lead string, x span, ok bool) {
	m := tailRe.FindStringSubmatch(w)
	if m == nil || m[1] == "" {
		return "", span{}, false
	}
	switch {
	case m[2] != "":
		return m[1], episodeSpan(m[2], m[3]), true
	case m[4] != "":
		return m[1], episodeSpan(m[4], m[5]), !isDigit(m[1][len(m[1])-1])
	case m[7] != "":
		return w[:strings.LastIndexAny(w, "eE")], episodeSpan("", m[7]), true
	}
	return m[1], span{role: date, value: m[6]}, true
}

var (
	afterDash = regexp.MustCompile(`^(\d{2,3})(?:v\d)?(?:$|[ ._]*[\[({]| - )`)
	inFront   = regexp.MustCompile(`^(\d{2,3})(?:$| - )|^(\d{1,3})(?:$|\. )`)
)

// readNumbered finds episodes that are only a number: "Show - 05", "05 - Title", "05".
func readNumbered(s string, i int, spaced, named bool) (span, int) {
	re := inFront
	if named {
		re = afterDash
		if !strings.HasSuffix(s[:i], "- ") {
			return span{}, 0
		}
	} else if i > 0 {
		return span{}, 0
	}
	m := re.FindStringSubmatch(s[i:])
	if m == nil {
		return span{}, 0
	}
	n := m[1]
	if n == "" {
		n = m[len(m)-1]
	}
	return span{role: number, value: n}, len(n)
}

// assemble turns the spans into a reading: which text is the name, and which the title.
func assemble(spans []span) *parsedMedia {
	p := &parsedMedia{MediaType: MediaTypeMovie, Episodes: []string{}}
	numbers := episode
	for _, x := range spans {
		if x.role == episode || x.role == date {
			numbers = text
		}
	}
	var before []role // roles between the name and the text at hand
	named, titled := false, false
	for _, x := range spans {
		if x.role == number {
			if x.role = numbers; numbers == episode {
				x.episodes = []string{twoDigits(x.value)}
			}
		}
		switch x.role {
		case noise:
			continue
		case text:
			if !named && (len(before) == 0 || len(before) == 1 && before[0] == year) {
				p.Series, named, before = titleCase(dropPrefix(x.value)), true, nil
			} else if !titled && p.mayTitle(before, named) {
				p.Title, titled = titleCase(x.value), true
			}
		case episode:
			if x.season != "" {
				p.Season = x.season
			}
			p.Episodes = append(p.Episodes, x.episodes...)
		case date:
			p.AirDate = x.value
		case year:
			p.Year = x.value
		case picture:
			p.VideoResolution = x.value
		case source:
			p.SourceMedia = x.value
		case codec:
			p.VideoCodec = x.value
		case sound:
			p.AudioCodec, p.AudioChannels = x.value, x.channels
		case part:
			p.Part = x.number
		case disc:
			p.Disc = x.number
		case volume:
			p.Volume = x.number
		case theme:
			p.Title, titled, p.IsExtra = x.value, true, true
		}
		if x.role != text {
			before = append(before, x.role)
		}
	}
	p.Episodes = once(p.Episodes)
	if p.isTV() {
		p.MediaType = MediaTypeTVSeries
	}
	return p
}

func (p *parsedMedia) isTV() bool {
	return p.Season != nil || len(p.Episodes) > 0 || p.AirDate != "" || p.IsExtra
}

// mayTitle: an episode's title follows its number, with at most the picture and the codecs in
// between. A film's subtitle follows the year or the disc directly.
func (p *parsedMedia) mayTitle(before []role, named bool) bool {
	if !p.isTV() {
		return len(before) == 1 && (before[0] == year || before[0] == disc)
	}
	for _, r := range before {
		if r != episode && r != date && r != picture && r != codec && r != sound {
			return false
		}
	}
	return named || len(before) == 1
}

var groupPrefix = regexp.MustCompile(`^[a-z]{3,8}-(\S.*)$`)

// dropPrefix takes a release group off the front: "grp-movie two".
func dropPrefix(s string) string {
	if m := groupPrefix.FindStringSubmatch(s); m != nil && strings.Contains(m[1], " ") || m != nil && strings.ToLower(s) == s {
		return m[1]
	}
	return s
}

func once(in []string) []string {
	out := in[:0]
	seen := map[string]bool{}
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

var smallWords = map[string]bool{"a": true, "an": true, "and": true, "as": true, "at": true, "but": true, "by": true, "for": true, "from": true, "in": true, "into": true, "nor": true, "of": true, "on": true, "or": true, "the": true, "to": true, "with": true}

// titleCase writes a name the way a title is written: Game of Thrones.
func titleCase(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		w = strings.ToLower(w)
		if i == 0 || i == len(words)-1 || !smallWords[w] {
			w = capital(w)
			for j := 1; j < len(w); j++ {
				if w[j-1] == '-' {
					w = w[:j] + capital(w[j:])
				}
			}
		}
		words[i] = w
	}
	return strings.Join(words, " ")
}

// capital raises the first letter, past a quote: 'Til.
func capital(w string) string {
	i := strings.IndexFunc(w, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
	if i < 0 {
		return w
	}
	r, n := utf8.DecodeRuneInString(w[i:])
	return w[:i] + string(unicode.ToUpper(r)) + w[i+n:]
}
