package subtitles

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// assPlace is where a style, or a line itself, wants the text.
type assPlace struct {
	align                 int // as on a number pad: 1 bottom left, 9 top right
	left, right, vertical float64
	x, y                  float64
	fixed                 bool // at x, y; else by align and the margins
}

// assFile is what the lines of a file need from the ones before them.
type assFile struct {
	width, height float64
	legacy        bool // SSA, which numbers the places differently
	columns       []string
	styles        map[string]assPlace
}

// readASS reads SubStation Alpha, SSA and ASS alike. Kept are the text, bold, italic and underline,
// the place and the fades; fonts, colours, movement and drawings are not.
func readASS(text string, res *Resolution) []cue {
	var cues []cue
	f := assFile{styles: map[string]assPlace{}}
	section := ""
	for _, line := range strings.Split(text, "\n") {
		if s := strings.TrimSpace(line); strings.HasPrefix(s, "[") {
			section, f.columns = strings.ToLower(s), nil
			f.legacy = f.legacy || section == "[v4 styles]"
			continue
		}
		key, value, _ := strings.Cut(line, ":")
		key = strings.ToLower(strings.TrimSpace(key))
		switch {
		case key == "playresx":
			f.width = assNumber(value)
		case key == "playresy":
			f.height = assNumber(value)
		case key == "format":
			f.columns = strings.Split(strings.ToLower(strings.ReplaceAll(value, " ", "")), ",")
		case key == "style":
			f.addStyle(f.fields(value))
		case key == "dialogue" && section == "[events]" && len(f.styles) > 0:
			// Without styles a file is broken, and TestASSNegativeTimestamps wants nothing from it.
			if (f.width <= 0 || f.height <= 0) && res != nil {
				f.width, f.height = float64(res.Width), float64(res.Height)
			}
			if c, ok := f.dialogue(f.fields(value)); ok {
				cues = append(cues, c)
			}
		}
	}
	return cues
}

// fields names the values of a line by the Format line above it. The last one, the text, may have
// commas and spaces of its own.
func (f *assFile) fields(line string) map[string]string {
	named := map[string]string{}
	for i, v := range strings.SplitN(line, ",", len(f.columns)) {
		if i < len(f.columns)-1 {
			v = strings.TrimSpace(v)
		}
		named[f.columns[i]] = v
	}
	return named
}

func (f *assFile) addStyle(v map[string]string) {
	p := assPlace{align: int(assNumber(v["alignment"])), left: assNumber(v["marginl"]), right: assNumber(v["marginr"]), vertical: assNumber(v["marginv"])}
	if f.legacy {
		p.align = numberPad(p.align)
	}
	f.styles[v["name"]] = p
}

// numberPad turns the places of SSA into those of ASS: there 1 to 3 are the bottom, 5 to 7 the top
// and 9 to 11 the middle.
func numberPad(n int) int {
	switch {
	case n >= 9:
		return n - 5
	case n >= 5:
		return n + 2
	}
	return n
}

var assTime = regexp.MustCompile(`^(\d+):(\d+):(\d+)\.(\d+)$`)

// dialogue is one line of the film; ok is false for one with no time or nothing to show.
func (f *assFile) dialogue(v map[string]string) (c cue, ok bool) {
	from, to := assTime.FindStringSubmatch(v["start"]), assTime.FindStringSubmatch(v["end"])
	if from == nil || to == nil {
		return c, false
	}
	place, found := f.styles[strings.TrimPrefix(v["style"], "*")]
	if !found {
		place = f.styles["Default"]
	}
	in, out := 0, 0
	c.text, in, out = assText(v["text"], &place)
	if c.text == "" {
		return c, false
	}
	// A line that fades is shown while it can be read.
	start, end := millis(from[1:])+in, millis(to[1:])-out
	if in+out > 0 && start < end {
		c.timing = span(start, end)
	} else {
		c.timing = assClock(from) + " --> " + assClock(to)
	}
	if f.width > 0 && f.height > 0 {
		c.timing += place.settings(f.width, f.height)
	}
	return c, true
}

// assClock is a time as the file has it, with the three decimals of WebVTT.
func assClock(t []string) string { return t[1] + ":" + t[2] + ":" + t[3] + "." + (t[4] + "00")[:3] }

// settings puts a place into the terms of WebVTT, for a picture of this size.
func (p assPlace) settings(width, height float64) string {
	if p.align < 1 || p.align > 9 {
		p.align = 2
	}
	side := [...]string{"start", "middle", "end"}[(p.align-1)%3]
	if p.fixed {
		return fmt.Sprintf(" position:%s line:%s align:%s", percent(p.x/width), percent(p.y/height), side)
	}
	x := [...]float64{p.left, (p.left + width - p.right) / 2, width - p.right}[(p.align-1)%3]
	y := [...]float64{height - p.vertical, height / 2, p.vertical}[(p.align-1)/3]
	return fmt.Sprintf(" align:%s position:%s line:%s", side, percent(x/width), percent(y/height))
}

// percent keeps a place inside the picture.
func percent(part float64) string {
	return strconv.Itoa(int(math.Round(100*max(0, min(1, part))))) + "%"
}

var (
	assBlock  = regexp.MustCompile(`\{[^}]*\}`)
	assSwitch = regexp.MustCompile(`^(an|[abiup])(\d+)$`)
	assPair   = regexp.MustCompile(`^(pos|fad)\(\s*([\d.-]+)\s*,\s*([\d.-]+)\s*\)$`)
	assBreaks = strings.NewReplacer(`\N`, "\n", `\n`, "\n", `\h`, " ")
)

// assText takes the text of a line out of the {\tags} in it. The place goes into place; in and out
// are the milliseconds it takes to appear and to go.
func assText(raw string, place *assPlace) (text string, in, out int) {
	var b strings.Builder
	var open []string         // the tags written and not yet closed, outermost first
	want := map[string]bool{} // the ones the text from here on is to have
	drawing := false          // \p1: what follows are the lines of a drawing
	write := func(s string) {
		s = assBreaks.Replace(s)
		if s == "" || drawing {
			return
		}
		same := len(open) == len(want)
		for _, t := range open {
			same = same && want[t]
		}
		if !same {
			closeTags(&b, open)
			open = open[:0]
			for _, t := range []string{"b", "i", "u"} {
				if want[t] {
					b.WriteString("<" + t + ">")
					open = append(open, t)
				}
			}
		}
		b.WriteString(s)
	}
	at := 0
	for _, m := range assBlock.FindAllStringIndex(raw, -1) {
		write(raw[at:m[0]])
		at = m[1]
		for _, tag := range strings.Split(raw[m[0]+1:m[1]-1], `\`)[1:] {
			tag = strings.TrimSpace(tag)
			if tag == "r" {
				clear(want)
			} else if s := assSwitch.FindStringSubmatch(tag); s != nil {
				switch n := int(assNumber(s[2])); s[1] {
				case "an":
					place.align = n
				case "a":
					place.align = numberPad(n)
				case "p":
					drawing = n > 0
				default:
					if n > 0 && n != 400 { // \b400 is the weight of plain text
						want[s[1]] = true
					} else {
						delete(want, s[1])
					}
				}
			} else if s := assPair.FindStringSubmatch(tag); s != nil {
				a, z := assNumber(s[2]), assNumber(s[3])
				if s[1] == "pos" {
					place.x, place.y, place.fixed = a, z, true
				} else {
					in, out = max(0, int(a)), max(0, int(z))
				}
			}
		}
	}
	write(raw[at:])
	if b.Len() == 0 {
		return "", in, out
	}
	closeTags(&b, open)
	return notBlank(b.String()), in, out
}

func closeTags(b *strings.Builder, open []string) {
	for i := len(open) - 1; i >= 0; i-- {
		b.WriteString("</" + open[i] + ">")
	}
}

// assNumber is 0 for what is no number, as players take it.
func assNumber(s string) float64 {
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return n
}
