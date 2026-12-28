package subtitles

import (
	"strings"
	"testing"
)

const assHead = "[Script Info]\nPlayResX: 640\nPlayResY: 480\n\n[V4+ Styles]\nFormat: Name, Alignment, MarginL, MarginR, MarginV\nStyle: Default,2,10,10,10\n\n[Events]\nFormat: Start, End, Style, Text\n"

func TestASSText(t *testing.T) {
	for raw, want := range map[string]string{
		`{\b1}{\i1}x`:                "<b><i>x</i></b>",
		`{\i1\b1}a{\i0}b{\b0}c`:      "<b><i>a</i></b><b>b</b>c",
		`{\b700}x{\b0}y`:             "<b>x</b>y",
		`{\b0}x`:                     "x",
		`{\i1}a{\r}b`:                "<i>a</i>b",
		`{\bord2\blur3\alpha&H10&}x`: "x",
		`{\p1}m 0 0 l 1 1{\p0}x`:     "x",
		`one\N\Ntwo\hthree`:          "one\ntwo three",
		`a, b, c`:                    "a, b, c",
		`{\i1}`:                      "",
	} {
		place := assPlace{}
		if got, _, _ := assText(raw, &place); got != want {
			t.Errorf("%s: got %q, want %q", raw, got, want)
		}
	}
}

func TestASSPlaces(t *testing.T) {
	for text, want := range map[string]string{
		`x`:                       "align:middle position:50% line:98%",
		`{\an7}x`:                 "align:start position:2% line:2%",
		`{\a6}x`:                  "align:middle position:50% line:2%",
		`{\a10}x`:                 "align:middle position:50% line:50%",
		`{\pos(160,120)\an9}x`:    "position:25% line:25% align:end",
		`{\pos(-5000,99999)\b1}x`: "position:0% line:100% align:middle",
	} {
		got := mustConvert(t, assHead+"Dialogue: 0:00:01.00,0:00:02.00,Default,"+text+"\n", FormatASS)
		if !strings.Contains(got, " "+want+"\n") {
			t.Errorf("%s: want %q in %q", text, want, got)
		}
	}
	// A line with nothing to show, one outside the events, and a fade longer than its line.
	got := mustConvert(t, assHead+"Dialogue: 0:00:01.00,0:00:02.00,Default,\nDialogue: 0:00:01.00,0:00:02.00,Default,{\\fad(900,900)}y\n[Fonts]\nDialogue: 0:00:03.00,0:00:04.00,Default,z\n", FormatASS)
	if strings.Count(got, "-->") != 1 || !strings.Contains(got, "0:00:01.000 --> 0:00:02.000") {
		t.Errorf("got %q", got)
	}
}

func TestSAMIPages(t *testing.T) {
	const page = `<sami><head><style>.ENCC {Name:E; lang: en-US;} .KRCC {Name:K; lang: ko-KR;}</style></head><body>
<sync start="1000"><p class="encc">One<br>two
three<p class="krcc">k
<sync start="2000"><p class="encc">&nbsp;<p class="krcc">k
<sync start="3000"><p class="encc">&nbsp;
</body></sami>`
	want := "WEBVTT\n\n\n00:00:01.000 --> 00:00:02.000\nOne\ntwo three\n"
	if got := mustConvert(t, page, FormatSAMI); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := getSAMILanguages(page); len(got) != 2 || got[0] != "en" || got[1] != "ko" {
		t.Errorf("languages %q", got)
	}
}

func TestOffsetForms(t *testing.T) {
	for in, want := range map[string]string{
		"00:01.500 --> 01:02.000":                       "00:00:02.500 --> 00:01:03.000",
		"0:00:01.5 --> 0:00:02.25 line:98%":             "00:00:02.500 --> 00:00:03.250 line:98%",
		"at 00:00:05.000 it stays":                      "at 00:00:05.000 it stays",
		"99:59:59.999 --> 100:00:00.000 position:50%\n": "100:00:00.999 --> 100:00:01.000 position:50%\n",
	} {
		if got := Offset(in, 1000); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// TestDecode: what the bytes are counts before what the setting says.
func TestDecode(t *testing.T) {
	const text = "Été, Привет"
	utf16 := []byte{0xff, 0xfe}
	for _, r := range text {
		utf16 = append(utf16, byte(r), byte(r>>8))
	}
	cyrillic, err := encodeFixture("windows-1251", "Привет")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, encoding, want string
		data                 []byte
	}{
		{"UTF-8", DefaultEncoding, text, []byte(text)},
		{"UTF-8 with a mark", DefaultEncoding, text, []byte("\ufeff" + text)},
		{"UTF-16 with a mark", DefaultEncoding, text, utf16},
		{"UTF-16 by the setting", "utf-16le", text, utf16[2:]},
		{"Cyrillic by the setting", "windows-1251", "Привет", cyrillic},
	} {
		if got, err := Decode(c.data, c.encoding); err != nil || got != c.want {
			t.Errorf("%s: got %q, %v", c.name, got, err)
		}
	}
	if _, err := Decode(cyrillic, "nonsense"); err == nil {
		t.Error("an unknown encoding gave no error")
	}
}

func TestLanguageInFileNames(t *testing.T) {
	for name, want := range map[string][2]string{
		"Film.pt-BR.srt":     {"Film", "pb"},
		"Film.pt.srt":        {"Film", "pt"},
		"Film.en-US.srt":     {"Film", "en"},
		"Film.en.sdh.srt":    {"Film", "en"},
		"The-Day-en.srt":     {"The-Day", "en"},
		"Film.the.srt":       {"Film.the", "und"},
		"Film.new.srt":       {"Film.new", "und"},
		"Film.forced.srt":    {"Film.forced", "und"},
		"/a.fr/Film.xyz.srt": {"Film.xyz", "und"},
	} {
		if got := [2]string{stripLanguageFromBasename(name), detectLanguageFromFilename(name)}; got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}
