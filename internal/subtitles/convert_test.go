package subtitles

import (
	"os"
	"path/filepath"
	"testing"
)

// The expected outputs below were captured by running the ORIGINAL converter
// modules (mods.json 60-69) in node against these exact inputs (see the
// reference harness). SRT/MicroDVD/SAMI/VTT outputs are byte-identical to the
// original (native mode = no CSS preset); ASS outputs drop only the original's
// receiver-CSS <c.> spans (the original's text, timing and position math are
// reproduced exactly).

func mustConvert(t *testing.T, text string, format Format) string {
	t.Helper()
	out, err := Convert(text, format, nil, 0)
	if err != nil {
		t.Fatalf("Convert(%s): %v", format, err)
	}
	return string(out)
}

func TestSRTBasic(t *testing.T) {
	in := "1\r\n00:00:01,000 --> 00:00:03,000\r\nHello world\r\n\r\n2\r\n00:00:04,500 --> 00:00:06,250\r\nSecond line\r\n"
	// The final cue is kept (the original app dropped it).
	want := "WEBVTT\n\n\n00:00:01.000 --> 00:00:03.000\nHello world\n\n\n00:00:04.500 --> 00:00:06.250\nSecond line\n\n"
	if got := mustConvert(t, in, FormatSRT); got != want {
		t.Errorf("srt_basic:\n got %q\nwant %q", got, want)
	}
}

func TestSRTOverlappingCues(t *testing.T) {
	in := "1\n00:00:01,000 --> 00:00:03,000\nFirst\n\n2\n00:00:02,000 --> 00:00:05,000\nOverlapping cue\n"
	want := "WEBVTT\n\n\n00:00:01.000 --> 00:00:03.000\nFirst\n\n\n00:00:02.000 --> 00:00:05.000\nOverlapping cue\n\n"
	if got := mustConvert(t, in, FormatSRT); got != want {
		t.Errorf("srt_overlap:\n got %q\nwant %q", got, want)
	}
}

func TestSRTTimingVariants(t *testing.T) {
	// Multi-space arrows and missing spaces around "-->" do NOT match the
	// original timing regex (single \s each side).
	in := "1\n00:00:01,000  -->  00:00:03,000\nSpaced arrow\n\n2\n00:00:03,000-->00:00:04,000\nNo spaces\n"
	want := "WEBVTT\n\n"
	if got := mustConvert(t, in, FormatSRT); got != want {
		t.Errorf("srt_weird_spaces:\n got %q\nwant %q", got, want)
	}
	// Dotted timings are NOT accepted (commas only).
	in = "1\n00:00:01.000 --> 00:00:03.000\nDotted timing (should NOT match)\n"
	want = "WEBVTT\n\n"
	if got := mustConvert(t, in, FormatSRT); got != want {
		t.Errorf("srt_dot_timing:\n got %q\nwant %q", got, want)
	}
}

func TestSRTLongHours(t *testing.T) {
	in := "1\n01:02:03,456 --> 01:02:05,000\nLong hours\n\n2\n00:00:00,100 --> 00:00:01,000\nsub 100ms\n"
	want := "WEBVTT\n\n\n01:02:03.456 --> 01:02:05.000\nLong hours\n\n\n00:00:00.100 --> 00:00:01.000\nsub 100ms\n\n"
	if got := mustConvert(t, in, FormatSRT); got != want {
		t.Errorf("srt_long_hours:\n got %q\nwant %q", got, want)
	}
}

func TestSRTNumericLineInsideCue(t *testing.T) {
	// A numeric-only text line is text (the original app ended the cue there).
	in := "1\n00:00:01,000 --> 00:00:03,000\nLine with 42 inside\n42\n\n2\n00:00:03,000 --> 00:00:04,000\nAfter\n"
	want := "WEBVTT\n\n\n00:00:01.000 --> 00:00:03.000\nLine with 42 inside\n42\n\n\n00:00:03.000 --> 00:00:04.000\nAfter\n\n"
	if got := mustConvert(t, in, FormatSRT); got != want {
		t.Errorf("srt_index_in_text:\n got %q\nwant %q", got, want)
	}
}

func TestSRTWithBOM(t *testing.T) {
	in := "\ufeff1\r\n00:00:01,000 --> 00:00:03,000\r\nBOM text\r\n\r\n2\r\n00:00:03,000 --> 00:00:04,000\r\nBOM text two\r\n"
	want := "WEBVTT\n\n\n00:00:01.000 --> 00:00:03.000\nBOM text\n\n\n00:00:03.000 --> 00:00:04.000\nBOM text two\n\n"
	if got := mustConvert(t, in, FormatSRT); got != want {
		t.Errorf("srt_bom:\n got %q\nwant %q", got, want)
	}
}

const assBasic = "[Script Info]\nPlayResX: 1280\nPlayResY: 720\n\n" +
	"[V4+ Styles]\n" +
	"Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n" +
	"Style: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,2,2,10,10,10,1\n\n" +
	"[Events]\n" +
	"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
	"Dialogue: 0,0:00:01.50,0:00:03.20,Default,,0,0,0,,Hello \\Nworld\n" +
	"Dialogue: 0,0:00:04.00,0:00:05.00,Default,,0,0,0,,Second\\hcue\n"

func TestASSBasic(t *testing.T) {
	// Reference minus the receiver-CSS <c.> spans.
	want := "WEBVTT\n\n\n0:00:01.500 --> 0:00:03.200 align:middle position:50% line:99%\nHello \nworld\n\n" +
		"0:00:04.000 --> 0:00:05.000 align:middle position:50% line:99%\nSecond cue\n\n"
	if got := mustConvert(t, assBasic, FormatASS); got != want {
		t.Errorf("ass_basic:\n got %q\nwant %q", got, want)
	}
}

func TestASSInlineOverrides(t *testing.T) {
	in := "[Script Info]\nPlayResX: 640\nPlayResY: 480\n\n" +
		"[V4+ Styles]\n" +
		"Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n" +
		"Style: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,2,5,10,10,10,1\n\n" +
		"[Events]\n" +
		"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,{\\b1}bold{\\b0} {\\i1}italic{\\i0} normal\n" +
		"Dialogue: 0,0:00:02.00,0:00:03.00,Default,,0,0,0,,{\\pos(320,400)}positioned\n" +
		"Dialogue: 0,0:00:03.00,0:00:04.00,Default,,0,0,0,,{\\1c&H0000FF&}colored\n" +
		"Dialogue: 0,0:00:04.00,0:00:05.00,Default,,0,0,0,,{unclosed tag text\n"
	want := "WEBVTT\n\n\n" +
		"0:00:01.000 --> 0:00:02.000 align:middle position:50% line:50%\n<b>bold</b> <i>italic</i> normal\n\n" +
		"0:00:02.000 --> 0:00:03.000 position:50% line:83% align:middle\npositioned\n\n" +
		"0:00:03.000 --> 0:00:04.000 align:middle position:50% line:50%\ncolored\n\n" +
		"0:00:04.000 --> 0:00:05.000 align:middle position:50% line:50%\n{unclosed tag text\n\n"
	if got := mustConvert(t, in, FormatASS); got != want {
		t.Errorf("ass_inline:\n got %q\nwant %q", got, want)
	}
}

func TestASSNegativeTimestamps(t *testing.T) {
	in := "[Script Info]\n\n[Events]\n" +
		"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: 0,-0:00:01.00,0:00:02.00,Default,,0,0,0,,negative start dropped\n" +
		"Dialogue: 0,0:00:01.00,-0:00:02.00,Default,,0,0,0,,negative end dropped\n" +
		"Dialogue: 0,0:00:05.00,0:00:06.00,Default,,0,0,0,,kept\n"
	// No [V4 Styles] section -> the state machine never reaches [Events] ->
	// nothing is emitted (original behavior).
	want := "WEBVTT\n\n\n"
	if got := mustConvert(t, in, FormatASS); got != want {
		t.Errorf("ass_negative:\n got %q\nwant %q", got, want)
	}
}

func TestASSWithStylesSection(t *testing.T) {
	in := "[Script Info]\n\n[V4 Styles]\n" +
		"Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, TertiaryColour, BackColour, Bold, Italic, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, AlphaLevel, Encoding\n" +
		"Style: Default,Arial,20,16777215,16777215,16777215,0,0,0,1,2,2,2,10,10,10,0,1\n\n" +
		"[Events]\n" +
		"Format: Marked, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: Marked=0,0:00:01.00,0:00:02.00,Default,,0,0,0,,SSA colon style\n"
	want := "WEBVTT\n\n\n0:00:01.000 --> 0:00:02.000 align:middle position:50% line:98%\nSSA colon style\n\n"
	out, err := Convert(in, FormatSSA, &Resolution{Width: 640, Height: 480}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); got != want {
		t.Errorf("ass_ssa_colon:\n got %q\nwant %q", got, want)
	}
}

func TestASSFade(t *testing.T) {
	in := "[Script Info]\nPlayResX: 640\nPlayResY: 480\n\n[V4+ Styles]\n" +
		"Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n" +
		"Style: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,2,2,10,10,10,1\n\n" +
		"[Events]\n" +
		"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: 0,0:00:01.00,0:00:05.00,Default,,0,0,0,,{\\fad(500,1000)}faded\n"
	// fade in 500/10=50cs shifts start +0.50cs; fade out 1000/10=100cs shifts
	// end -1.00cs (centisecond math, 2-digit cs output).
	want := "WEBVTT\n\n\n00:00:01.500 --> 00:00:04.000 align:middle position:50% line:98%\nfaded\n\n"
	if got := mustConvert(t, in, FormatASS); got != want {
		t.Errorf("ass_fade:\n got %q\nwant %q", got, want)
	}
}

func TestASSNoPlayRes(t *testing.T) {
	// Without PlayResX/Y the original emits "position:NaN% line:NaN%"; the
	// native port emits the timing line without position settings.
	in := "[Script Info]\n\n[V4+ Styles]\n" +
		"Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n" +
		"Style: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,2,2,10,10,10,1\n\n" +
		"[Events]\n" +
		"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,no resolution\n"
	want := "WEBVTT\n\n\n0:00:01.000 --> 0:00:02.000\nno resolution\n\n"
	if got := mustConvert(t, in, FormatASS); got != want {
		t.Errorf("ass_no_playres:\n got %q\nwant %q", got, want)
	}
}

const samiBasic = "<SAMI>\n<HEAD>\n<STYLE TYPE=\"text/css\">\n<!--\n" +
	"P.cc { name: ENCC; lang: en-US; sami_type: CC; font-size: 20pt; }\n" +
	"P.fr { name: FRCC; lang: fr-FR; sami_type: CC; font-size: 20pt; }\n" +
	"-->\n</STYLE>\n</HEAD>\n<BODY>\n" +
	"<SYNC Start=1000><P Class=ENCC>English line one</P></SYNC>\n" +
	"<SYNC Start=5000><P Class=FRCC>French line</P></SYNC>\n" +
	"<SYNC Start=9000><P Class=ENCC>English line two</P></SYNC>\n" +
	"</BODY>\n</SAMI>\n"

func TestSAMIBasic(t *testing.T) {
	// Only the ENCC class cues are emitted (the first body class wins when the
	// language does not prefix-match); the "</BODY>" split artifact keeps a
	// trailing "</" on the last cue (original behavior).
	want := "WEBVTT\n\n\n00:00:01.000 --> 00:00:05.000\nEnglish line one\n\n" +
		"00:00:09.000 --> 00:00:13.000\nEnglish line two  </\n"
	if got := mustConvert(t, samiBasic, FormatSMI); got != want {
		t.Errorf("sami_basic:\n got %q\nwant %q", got, want)
	}
}

func TestSAMITagsAndNbsp(t *testing.T) {
	in := "<SAMI>\n<HEAD><STYLE TYPE=\"text/css\">\n" +
		"P.s1 { name: S1CC; lang: en-US; sami_type: CC; }\n" +
		"</STYLE></HEAD>\n<BODY>\n" +
		"<SYNC Start=1000><P Class=S1CC><i>Italic &amp;nbsp; stuff</i>\nSecond line</P></SYNC>\n" +
		"<SYNC Start=3000><P Class=S1CC>End</P></SYNC>\n" +
		"</BODY>\n</SAMI>\n"
	want := "WEBVTT\n\n\n00:00:01.000 --> 00:00:03.000\nItalic &amp;nbsp; stuff Second line\n\n" +
		"00:00:03.000 --> 00:00:07.000\nEnd  </\n"
	if got := mustConvert(t, in, FormatSMI); got != want {
		t.Errorf("sami_tags:\n got %q\nwant %q", got, want)
	}
}

func TestSAMIGap(t *testing.T) {
	in := "<SAMI>\n<HEAD><STYLE TYPE=\"text/css\">\n" +
		"P.s1 { name: S1CC; lang: en-US; sami_type: CC; }\n" +
		"</STYLE></HEAD>\n<BODY>\n" +
		"<SYNC Start=1000><P Class=S1CC>One</P></SYNC>\n" +
		"<SYNC Start=10000><P Class=S1CC>Two (gap > 4s)</P></SYNC>\n" +
		"</BODY>\n</SAMI>\n"
	// Gaps larger than 4000ms cap the cue at start+4000ms.
	want := "WEBVTT\n\n\n00:00:01.000 --> 00:00:05.000\nOne\n\n" +
		"00:00:10.000 --> 00:00:14.000\nTwo (gap > 4s)  </\n"
	if got := mustConvert(t, in, FormatSMI); got != want {
		t.Errorf("sami_gap:\n got %q\nwant %q", got, want)
	}
}

func TestSAMILanguages(t *testing.T) {
	// Well-formed SAMI: style keys match body classes -> used languages.
	in := "<SAMI>\n<HEAD><STYLE TYPE=\"text/css\">\n" +
		"P.ENCC { name: ENCC; lang: en-US; sami_type: CC; }\n" +
		"P.FRCC { name: FRCC; lang: fr-FR; sami_type: CC; }\n" +
		"</STYLE></HEAD>\n<BODY>\n" +
		"<SYNC Start=1000><P Class=ENCC>English</P></SYNC>\n" +
		"<SYNC Start=5000><P Class=FRCC>French</P></SYNC>\n" +
		"</BODY>\n</SAMI>\n"
	got := getSAMILanguages(in)
	if len(got) != 2 || got[0] != "en" || got[1] != "fr" {
		t.Errorf("sami languages: got %v, want [en fr]", got)
	}
	// Style keys that do not match body classes -> [""] (original).
	got = getSAMILanguages(samiBasic)
	if len(got) != 1 || got[0] != "" {
		t.Errorf("sami mismatched languages: got %v, want [\"\"]", got)
	}
}

func TestMicroDVDBasic(t *testing.T) {
	in := "{100}{250}Hello|World\n{300}{400}{y:b,i:1}Styled\nnot a cue\n"
	want := "WEBVTT\n\n\n00:00:04.171 --> 00:00:10.427\nHello\nWorld\n\n" +
		"00:00:12.512 --> 00:00:16.683\nStyled\n"
	if got := mustConvert(t, in, FormatSub); got != want {
		t.Errorf("microdvd_basic:\n got %q\nwant %q", got, want)
	}
}

func TestMicroDVDCustomFPS(t *testing.T) {
	in := "{100}{200}Custom fps\n"
	want := "WEBVTT\n\n\n00:00:04.000 --> 00:00:08.000\nCustom fps\n"
	out, err := Convert(in, FormatSub, nil, 25)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != want {
		t.Errorf("microdvd_custom_fps:\n got %q\nwant %q", out, want)
	}
}

func TestVTTPassthrough(t *testing.T) {
	in := "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nPassed through\n"
	want := in
	if got := mustConvert(t, in, FormatVTT); got != want {
		t.Errorf("vtt_passthrough:\n got %q\nwant %q", got, want)
	}
}

func TestOffset(t *testing.T) {
	in := "WEBVTT\n\n00:00:02,500 --> 00:00:05,000\nX\n"
	// -1000ms; the original regex matches both "," and "." separators and
	// rewrites them as ".".
	want := "WEBVTT\n\n00:00:01.500 --> 00:00:04.000\nX\n"
	if got := Offset(in, -1000); got != want {
		t.Errorf("offset:\n got %q\nwant %q", got, want)
	}
	// Even with offset 0 the separator is normalized (the original regex
	// matches "," via "." and emits ".").
	if got := Offset(in, 0); got != "WEBVTT\n\n00:00:02.500 --> 00:00:05.000\nX\n" {
		t.Errorf("offset 0: got %q", got)
	}
}

func TestGetFormatByFilename(t *testing.T) {
	cases := map[string]Format{
		"movie.srt":    FormatSRT,
		"movie.SRT":    FormatSRT,
		"movie.subrip": FormatSubRip,
		"movie.ass":    FormatASS,
		"movie.ssa":    FormatSSA,
		"movie.smi":    FormatSMI,
		"movie.sami":   FormatSAMI,
		"movie.sub":    FormatSub,
		"movie.vtt":    FormatVTT,
		"movie.webvtt": FormatWebVTT,
		"movie.mp4":    "",
		"movie":        "",
	}
	for path, want := range cases {
		if got := GetFormatByFilename(path); got != want {
			t.Errorf("GetFormatByFilename(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestLanguageDetection(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/tmp/movie.en.srt", "en"},
		{"/tmp/movie.English.srt", "und"}, // "English" is not a code
		{"/tmp/movie.en.forced.srt", "en"},
		{"/tmp/movie.ENG.srt", "eng"},
		{"/tmp/movie.srt", "und"},
		{"/tmp/movie.de.ass", "de"},
		{"/tmp/(fr) movie.srt", "fr"},
		{"/tmp/movie.smi", "und"}, // sami handled by content
	}
	for _, c := range cases {
		if got := detectLanguageFromFilename(c.path); got != c.want {
			t.Errorf("language(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}

func TestStripLanguageFromBasename(t *testing.T) {
	cases := map[string]string{
		"movie.en.srt":        "movie",
		"movie.en.forced.srt": "movie",
		"(en) movie.srt":      " movie",
		"movie.de.ass":        "movie",
	}
	for in, want := range cases {
		if got := stripLanguageFromBasename(in); got != want {
			t.Errorf("strip(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestConvertFileWindows1252 writes a windows-1252 encoded SRT with non-ASCII
// text and checks the full ConvertFile path (decode -> convert -> language).
func TestConvertFileWindows1252(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "movie.fr.srt")
	raw, err := encodeFixture("windows-1252", "1\n00:00:01,000 --> 00:00:03,000\nBonjour l'été\n\n2\n00:00:03,000 --> 00:00:05,000\nAu revoir\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	out, lang, err := ConvertFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if lang != "fr" {
		t.Errorf("language = %q, want fr", lang)
	}
	want := "WEBVTT\n\n\n00:00:01.000 --> 00:00:03.000\nBonjour l'\u00e9t\u00e9\n\n\n00:00:03.000 --> 00:00:05.000\nAu revoir\n\n"
	if string(out) != want {
		t.Errorf("convert:\n got %q\nwant %q", out, want)
	}
}

// TestConvertFileUTF8BOM checks BOM stripping and language detection through
// the file path.
func TestConvertFileUTF8BOM(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "movie.de.srt")
	raw := append([]byte("\xef\xbb\xbf"), []byte("1\n00:00:01,000 --> 00:00:03,000\nHallo\n\n2\n00:00:03,000 --> 00:00:05,000\nTschüss\n")...)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	out, lang, err := ConvertFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if lang != "de" {
		t.Errorf("language = %q, want de", lang)
	}
	want := "WEBVTT\n\n\n00:00:01.000 --> 00:00:03.000\nHallo\n\n\n00:00:03.000 --> 00:00:05.000\nTsch\u00fcss\n\n"
	if string(out) != want {
		t.Errorf("convert:\n got %q\nwant %q", out, want)
	}
}

// TestConvertFileSAMI checks SAMI language detection from content.
func TestConvertFileSAMI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "movie.smi")
	in := "<SAMI>\n<HEAD><STYLE TYPE=\"text/css\">\n" +
		"P.ENCC { name: ENCC; lang: en-US; sami_type: CC; }\n" +
		"</STYLE></HEAD>\n<BODY>\n" +
		"<SYNC Start=1000><P Class=ENCC>English</P></SYNC>\n" +
		"</BODY>\n</SAMI>\n"
	if err := os.WriteFile(path, []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	_, lang, err := ConvertFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if lang != "en" {
		t.Errorf("language = %q, want en", lang)
	}
}

// TestOpenSubtitlesLanguageCode covers the ISO -> OpenSubtitles 3-letter code
// mapping the real provider (internal/subtitles/opensubtitles, issue #100) reuses
// for its sublanguageid. The dead XML-RPC stub that used to live here was
// replaced by that provider.
func TestOpenSubtitlesLanguageCode(t *testing.T) {
	if got := OpenSubtitlesLanguageCode("en"); got != "eng" {
		t.Errorf("OS code en = %q, want eng", got)
	}
	if got := OpenSubtitlesLanguageCode("xx"); got != "all" {
		t.Errorf("OS code xx = %q, want all", got)
	}
}
