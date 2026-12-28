// Package subtitles turns subtitle files into WebVTT, the one form a browser and a cast TV both
// show, and keeps the list of subtitle tracks a title has.
package subtitles

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/DigitalCyberSoft/upcast/internal/iso639"
)

// Format is the kind of a subtitle file, named by its extension.
type Format string

const (
	FormatSRT    Format = "srt"
	FormatSubRip Format = "subrip"
	FormatSSA    Format = "ssa"
	FormatASS    Format = "ass"
	FormatSMI    Format = "smi"
	FormatSAMI   Format = "sami"
	FormatSub    Format = "sub" // MicroDVD
	FormatVTT    Format = "vtt"
	FormatWebVTT Format = "webvtt"
)

// DefaultFPS is the frame rate a MicroDVD file is taken to count in: that of film on NTSC.
const DefaultFPS = 24000.0 / 1001

// noSubtitles is a WebVTT file without a line in it.
const noSubtitles = "WEBVTT\n\n"

// unknownLanguage is the code ISO 639 has for it.
const unknownLanguage = "und"

// Resolution is the size of a picture.
type Resolution struct {
	Width  int
	Height int
}

// readable reports whether Convert reads the format.
func (f Format) readable() bool {
	switch f {
	case FormatSRT, FormatSubRip, FormatSSA, FormatASS, FormatSMI, FormatSAMI, FormatSub, FormatVTT, FormatWebVTT:
		return true
	}
	return false
}

// GetFormatByFilename is the format a file has by its extension, "" when that is not one of ours.
func GetFormatByFilename(filename string) Format {
	f := Format(strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), ".")))
	if !f.readable() {
		return ""
	}
	return f
}

// Convert turns the text of a subtitle file into WebVTT. res is the size of the picture, for an ASS
// file that does not say what size its places are meant for; nil leaves such lines where the player
// puts them. fps is for MicroDVD, which counts in frames.
func Convert(text string, format Format, res *Resolution, fps float64) ([]byte, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	switch format {
	case FormatSRT, FormatSubRip:
		return vtt(readSRT(text)), nil
	case FormatSSA, FormatASS:
		return append(vtt(readASS(text, res)), '\n'), nil
	case FormatSMI, FormatSAMI:
		return vtt(readSAMI(text)), nil
	case FormatSub:
		return vtt(readMicroDVD(text, fps)), nil
	case FormatVTT, FormatWebVTT:
		return []byte(text), nil
	}
	return nil, fmt.Errorf("subtitles: no converter for format %q", format)
}

// ConvertFile turns a subtitle file into WebVTT and names its language, "und" when nothing tells.
func ConvertFile(path string) ([]byte, string, error) {
	return ConvertFileWithEncoding(path, DefaultEncoding)
}

// ConvertFileWithEncoding is ConvertFile for a file whose bytes do not show their encoding.
func ConvertFileWithEncoding(path string, encoding string) ([]byte, string, error) {
	format := GetFormatByFilename(path)
	if format == "" {
		return nil, unknownLanguage, fmt.Errorf("subtitles: unsupported subtitle format for %q", path)
	}
	text, err := readFile(path, encoding)
	if err != nil {
		return nil, unknownLanguage, err
	}
	out, err := Convert(text, format, nil, DefaultFPS)
	if err != nil {
		return nil, unknownLanguage, err
	}
	return out, languagesOf(path, format, text)[0], nil
}

// RenderTrackFile is a subtitle file as WebVTT, moved by offsetMs. A file of no known format gives
// no subtitles.
func RenderTrackFile(path string, encoding string, offsetMs int) ([]byte, error) {
	format := GetFormatByFilename(path)
	if format == "" {
		return []byte(noSubtitles), nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return render(raw, format, encoding, nil, DefaultFPS, offsetMs)
}

// RenderTrack is a track as WebVTT, moved by offsetMs, from what was read of it.
func RenderTrack(t *Track, raw []byte, encoding string, res *Resolution, fps float64, offsetMs int) ([]byte, error) {
	if t == nil || t.Identifier == "" {
		return []byte(noSubtitles), nil
	}
	return render(raw, Format(t.Format), encoding, res, fps, offsetMs)
}

func render(raw []byte, format Format, encoding string, res *Resolution, fps float64, offsetMs int) ([]byte, error) {
	text, err := Decode(raw, encoding)
	if err != nil {
		return nil, err
	}
	out, err := Convert(text, format, res, fps)
	if err != nil || offsetMs == 0 {
		return out, err
	}
	return []byte(Offset(string(out), offsetMs)), nil
}

func readFile(path, encoding string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return Decode(raw, encoding)
}

// GetLanguages lists the languages of a subtitle file. A SAMI file can hold several and names them
// itself; any other has the one in its name.
func GetLanguages(path string) ([]string, error) {
	format := GetFormatByFilename(path)
	text := ""
	if format == FormatSMI || format == FormatSAMI {
		var err error
		if text, err = readFile(path, DefaultEncoding); err != nil {
			return nil, err
		}
	}
	return languagesOf(path, format, text), nil
}

// languagesOf always names at least one language, if only "und".
func languagesOf(path string, format Format, text string) []string {
	if format == FormatSMI || format == FormatSAMI {
		if langs := getSAMILanguages(text); langs[0] != "" {
			return langs
		}
	}
	return []string{detectLanguageFromFilename(path)}
}

// Where a file name keeps its language: "Film.en.srt", "Film.en.forced.srt", "Film.pt-BR.srt",
// "(en) Film.srt".
var (
	kindAtEnd = regexp.MustCompile(`(?i)\.(?:forced|sdh|cc)$`)
	codeRE    = []*regexp.Regexp{
		regexp.MustCompile(`[.-]([a-zA-Z]{2,3})[-_](?:[A-Z]{2}|br)$`),
		regexp.MustCompile(`[.-]([a-zA-Z]{2,3})$`),
		regexp.MustCompile(`^\(([a-zA-Z]{2,3})\)`),
	}
)

// splitLanguage takes the language out of a file name. Without one, lang is "" and the name whole.
func splitLanguage(filename string) (name, lang string) {
	name = filepath.Base(filename)
	name = strings.TrimSuffix(name, filepath.Ext(name))
	bare := kindAtEnd.ReplaceAllString(name, "")
	for _, re := range codeRE {
		m := re.FindStringSubmatchIndex(bare)
		if m == nil {
			continue
		}
		code := strings.ToLower(bare[m[2]:m[3]])
		if iso639.Language(code) == "" {
			continue // a word: "Film.the.srt"
		}
		if code == "pt" && strings.HasSuffix(strings.ToLower(bare[m[3]:m[1]]), "br") {
			code = "pb"
		}
		return bare[:m[0]] + bare[m[1]:], code
	}
	return name, ""
}

func detectLanguageFromFilename(filename string) string {
	if _, lang := splitLanguage(filename); lang != "" {
		return lang
	}
	return unknownLanguage
}

func stripLanguageFromBasename(filename string) string {
	name, _ := splitLanguage(filename)
	return name
}

// sameLanguage reports whether two codes name one language: a file name says "en", ffprobe "eng".
func sameLanguage(a, b string) bool { return iso639.Same(a, b) }

// OpenSubtitlesLanguageCode is the code OpenSubtitles takes for a language, "all" when it has none.
func OpenSubtitlesLanguageCode(isoCode string) string { return iso639.OpenSubtitles(isoCode) }
