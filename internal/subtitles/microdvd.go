package subtitles

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

var (
	microDVDLine  = regexp.MustCompile(`\{(\d+)\}\{(\d+)\}(.*)`)
	microDVDStyle = regexp.MustCompile(`\{[^}]*\}`)
)

// readMicroDVD reads lines such as "{100}{250}Hello|{y:i}World": from frame 100 to 250, two lines,
// the second in italics. The styles are left out.
func readMicroDVD(text string, fps float64) []cue {
	if fps <= 0 {
		fps = DefaultFPS
	}
	at := func(frame string) int {
		n, _ := strconv.ParseFloat(frame, 64) // digits only, by the expression
		return int(math.RoundToEven(n * 1000 / fps))
	}
	var cues []cue
	for _, line := range strings.Split(text, "\n") {
		m := microDVDLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		shown := notBlank(strings.ReplaceAll(microDVDStyle.ReplaceAllString(m[3], ""), "|", "\n"))
		if shown != "" {
			cues = append(cues, cue{span(at(m[1]), at(m[2])), shown})
		}
	}
	return cues
}

// notBlank drops the blank lines of a cue: in WebVTT the first one would end it.
func notBlank(text string) string {
	var keep []string
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) != "" {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n")
}
