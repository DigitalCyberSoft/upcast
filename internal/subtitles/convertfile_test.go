package subtitles

// convertfile_test.go - T2 feature test: the converter fixtures (SRT, ASS,
// SAMI, MicroDVD) run through ConvertFile (the /subtitles endpoint's render
// path) and produce valid WebVTT: a WEBVTT header plus cue blocks with
// "start --> end" timings.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertWebVTT(t *testing.T, path string, wantCue string) {
	t.Helper()
	out, lang, err := ConvertFile(path)
	if err != nil {
		t.Fatalf("ConvertFile(%s): %v", path, err)
	}
	text := string(out)
	if !strings.HasPrefix(text, "WEBVTT") {
		t.Fatalf("%s: missing WEBVTT header: %q", path, text)
	}
	if !strings.Contains(text, " --> ") {
		t.Fatalf("%s: no cue timings (\"--->\") in %q", path, text)
	}
	if wantCue != "" && !strings.Contains(text, wantCue) {
		t.Fatalf("%s: cue %q missing from %q", path, wantCue, text)
	}
	if lang == "" {
		t.Fatalf("%s: empty language", path)
	}
}

func TestConvertFileSRT(t *testing.T) {
	dir := t.TempDir()
	p := writeFixture(t, dir, "movie.en.srt",
		"1\n00:00:01,000 --> 00:00:03,000\nHello world\n\n2\n00:00:04,000 --> 00:00:06,000\nSecond cue\n")
	assertWebVTT(t, p, "Hello world")
	if !strings.Contains(string(mustFile(t, p, FormatSRT)), "00:00:01.000 --> 00:00:03.000") {
		t.Fatal("srt timing not converted")
	}
}

func TestConvertFileASS(t *testing.T) {
	dir := t.TempDir()
	p := writeFixture(t, dir, "show.en.ass",
		"[Script Info]\nPlayResX: 1280\nPlayResY: 720\n\n"+
			"[V4+ Styles]\n"+
			"Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n"+
			"Style: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,2,2,10,10,10,1\n\n"+
			"[Events]\n"+
			"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n"+
			"Dialogue: 0,0:00:01.50,0:00:03.20,Default,,0,0,0,,Hello \\Nworld\n"+
			"Dialogue: 0,0:00:04.00,0:00:05.00,Default,,0,0,0,,Second cue\n")
	assertWebVTT(t, p, "Hello")
}

func TestConvertFileSAMIFixture(t *testing.T) {
	dir := t.TempDir()
	p := writeFixture(t, dir, "movie.smi",
		"<SAMI>\n<HEAD><STYLE TYPE=\"text/css\">\n"+
			"P.ENCC { name: ENCC; lang: en-US; sami_type: CC; }\n"+
			"</STYLE></HEAD>\n<BODY>\n"+
			"<SYNC Start=1000><P Class=ENCC>English line one</P></SYNC>\n"+
			"<SYNC Start=9000><P Class=ENCC>English line two</P></SYNC>\n"+
			"</BODY>\n</SAMI>\n")
	assertWebVTT(t, p, "English line one")
}

func TestConvertFileMicroDVD(t *testing.T) {
	dir := t.TempDir()
	p := writeFixture(t, dir, "movie.sub",
		"{100}{250}Hello|World\n{300}{400}Styled\n")
	assertWebVTT(t, p, "Hello")
}

// mustFile is a tiny helper to run Convert on the file's text (used above).
func mustFile(t *testing.T, path string, format Format) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Convert(string(raw), format, nil, DefaultFPS)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
