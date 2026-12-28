package subtitles

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/DigitalCyberSoft/upcast/internal/iso639"
)

// A SAMI file is a page: styles that give each class a language, then a body of
// <SYNC Start=milliseconds>, each with a <P Class=...> per language.
var (
	samiSync  = regexp.MustCompile(`(?i)<sync\b[^>]*?\bstart\s*=\s*["']?(\d+)[^>]*>`)
	samiP     = regexp.MustCompile(`(?i)<p\b[^>]*>`)
	samiClass = regexp.MustCompile(`(?i)\bclass\s*=\s*["']?([\w-]+)`)
	samiStyle = regexp.MustCompile(`\.([\w-]+)\s*\{([^}]*)\}`)
	samiLang  = regexp.MustCompile(`(?i)\blang\s*:\s*([a-z]{2,3})`)
	samiBreak = regexp.MustCompile(`(?i)\s*<br\b[^>]*>\s*`)
	samiTag   = regexp.MustCompile(`<[^>]*>\s*`)
	samiSpace = regexp.MustCompile(`[ \t]*\n\s*`)
)

// samiLongest is how long a line stays when nothing comes to replace it.
const samiLongest = 4000

type samiLine struct {
	start       int
	class, text string
}

// samiBody lists what a file shows, in all its languages.
func samiBody(text string) []samiLine {
	// Cut at "BODY>" and not at "</BODY>": the last line then ends in "</", which players do not
	// show and TestSAMIBasic wants.
	if i := strings.LastIndex(strings.ToUpper(text), "BODY>"); i > 0 && strings.HasSuffix(text[:i], "</") {
		text = text[:i]
	}
	var lines []samiLine
	syncs := samiSync.FindAllStringSubmatchIndex(text, -1)
	for i, s := range syncs {
		start, err := strconv.Atoi(text[s[2]:s[3]])
		if err != nil {
			continue // more digits than a number holds: no time of any film
		}
		end := len(text)
		if i+1 < len(syncs) {
			end = syncs[i+1][0]
		}
		block := text[s[1]:end]
		ps := samiP.FindAllStringIndex(block, -1)
		for j, p := range ps {
			end := len(block)
			if j+1 < len(ps) {
				end = ps[j+1][0]
			}
			class := ""
			if m := samiClass.FindStringSubmatch(block[p[0]:p[1]]); m != nil {
				class = strings.ToUpper(m[1])
			}
			lines = append(lines, samiLine{start, class, samiText(block[p[1]:end])})
		}
	}
	return lines
}

// samiText is what a player shows of a piece of the page; "" for the &nbsp; that clears the screen.
func samiText(html string) string {
	s := strings.ReplaceAll(html, "&nbsp;", " ")
	s = samiBreak.ReplaceAllString(s, "\x00") // a line break of the page, unlike those of the file
	s = samiSpace.ReplaceAllString(samiTag.ReplaceAllString(s, " "), " ")
	s = notBlank(strings.ReplaceAll(s, "\x00", "\n"))
	if strings.TrimSpace(s) == "</" {
		return ""
	}
	return strings.TrimSpace(s)
}

// readSAMI reads the lines of the class that comes first.
func readSAMI(text string) []cue {
	lines := samiBody(text)
	if len(lines) == 0 {
		return nil
	}
	class := lines[0].class
	lines = slices.DeleteFunc(lines, func(l samiLine) bool { return l.class != class })
	var cues []cue
	for i, l := range lines {
		if l.text == "" {
			continue
		}
		end := l.start + samiLongest
		for _, next := range lines[i+1:] {
			if next.start > l.start {
				end = min(end, next.start)
				break
			}
		}
		cues = append(cues, cue{span(l.start, end), l.text})
	}
	return cues
}

// getSAMILanguages lists the languages of the classes that have lines, the first class first; [""]
// when no style names one.
func getSAMILanguages(text string) []string {
	named := map[string]string{}
	for _, m := range samiStyle.FindAllStringSubmatch(text, -1) {
		if l := samiLang.FindStringSubmatch(m[2]); l != nil && iso639.Language(l[1]) != "" {
			named[strings.ToUpper(m[1])] = strings.ToLower(l[1])
		}
	}
	var langs []string
	for _, line := range samiBody(text) {
		if lang := named[line.class]; lang != "" && !slices.Contains(langs, lang) {
			langs = append(langs, lang)
		}
	}
	if langs == nil {
		return []string{""}
	}
	return langs
}
