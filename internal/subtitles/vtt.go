package subtitles

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// cue is one subtitle: the line that says when, and where, and what is shown.
type cue struct{ timing, text string }

// vtt writes cues as a WebVTT file.
func vtt(cues []cue) []byte {
	var b strings.Builder
	b.WriteString(noSubtitles)
	for _, c := range cues {
		b.WriteString("\n" + c.timing + "\n" + c.text + "\n")
	}
	return []byte(b.String())
}

// span is the timing line of a cue shown from one millisecond to another.
func span(from, to int) string { return clock(from) + " --> " + clock(to) }

func clock(ms int) string {
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

// clockRE is a time in a timing line; WebVTT may leave out the hours.
var clockRE = regexp.MustCompile(`(?:(\d+):)?(\d+):(\d+)[.,](\d+)`)

// Offset shows every cue of a WebVTT file ms later, or earlier when it is negative, but none before
// the start.
func Offset(text string, ms int) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if !strings.Contains(line, "-->") {
			continue
		}
		lines[i] = clockRE.ReplaceAllStringFunc(line, func(at string) string {
			return clock(max(0, millis(clockRE.FindStringSubmatch(at)[1:])+ms))
		})
	}
	return strings.Join(lines, "\n")
}

// millis adds up hours, minutes, seconds and a decimal fraction of any length. The expressions that
// find them let only digits through, or nothing for the hours.
func millis(part []string) int {
	n := make([]int, 4)
	for i, s := range []string{part[0], part[1], part[2], (part[3] + "00")[:3]} {
		n[i], _ = strconv.Atoi(s)
	}
	return n[0]*3600000 + n[1]*60000 + n[2]*1000 + n[3]
}
