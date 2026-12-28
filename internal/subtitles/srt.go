package subtitles

import (
	"regexp"
	"strings"
)

var (
	srtTiming = regexp.MustCompile(`\d+:\d+:\d+,\d+\s-->\s\d+:\d+:\d+,\d+`)
	srtNumber = regexp.MustCompile(`^\s*\d+\s*$`)
)

// readSRT reads SubRip: a number, the timing, the text, a blank line, and again. A timing begins a cue
// and ends the one before it, together with the number above it. A number anywhere else is text, as in
// a film where somebody says "007", and so are blank lines.
func readSRT(text string) []cue {
	var cues []cue
	timing := ""
	var shown []string
	end := func() {
		if timing != "" {
			cues = append(cues, cue{timing, strings.Join(shown, "\n")})
		}
	}
	for _, line := range strings.Split(text, "\n") {
		next := srtTiming.FindString(line)
		if next == "" {
			shown = append(shown, line)
			continue
		}
		if n := len(shown); n > 0 && srtNumber.MatchString(shown[n-1]) {
			shown = shown[:n-1]
		}
		end()
		timing, shown = strings.ReplaceAll(next, ",", "."), nil
	}
	end()
	return cues
}
