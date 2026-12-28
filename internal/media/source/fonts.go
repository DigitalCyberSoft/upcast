package source

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

// FontFace is a font of the file, by what a style sheet knows it as.
type FontFace struct {
	FontFamily string `json:"fontFamily"`
	FontWeight string `json:"fontWeight"`
	FontStyle  string `json:"fontStyle"`
}

// GetFontCSS is a style sheet with the fonts that came with the file, for its subtitles.
func (s *TranscodeMediaSource) GetFontCSS() (string, []FontFace) {
	files, err := os.ReadDir(s.attachmentsDir)
	if err != nil {
		return "", nil // no run has made it yet, so there are none
	}
	var css strings.Builder
	fonts := []FontFace{}
	for _, file := range files {
		if ext := strings.ToLower(filepath.Ext(file.Name())); ext != ".ttf" && ext != ".otf" {
			continue
		}
		info, err := readFontNameInfo(filepath.Join(s.attachmentsDir, file.Name()))
		if err != nil {
			hlsDebugf("font %s: %v", file.Name(), err)
			continue
		}
		face := FontFace{FontFamily: info.family, FontWeight: "normal", FontStyle: "normal"}
		sub := strings.ToLower(info.subfamily)
		if strings.Contains(sub, "bold") || sub == "black" {
			face.FontWeight = "bold"
		}
		for _, style := range []string{"italic", "oblique"} {
			if strings.Contains(sub, style) {
				face.FontStyle = style
			}
		}
		fonts = append(fonts, face)
		fmt.Fprintf(&css, "@font-face { font-family: \"%s\"; src: url(\"./font?name=%s\"); font-weight: %s; font-style: %s; }\n",
			cssText.Replace(face.FontFamily), url.QueryEscape(file.Name()), face.FontWeight, face.FontStyle)
	}
	return css.String(), fonts
}

// cssText keeps a name out of the file from ending the string it stands in.
var cssText = strings.NewReplacer(`"`, "", `\`, "", "\n", " ", "\r", " ")

// HandleFontRequest serves one of the fonts. The name comes from the network: OpenInRoot does not
// follow one out of the folder.
func (s *TranscodeMediaSource) HandleFontRequest(name string, w http.ResponseWriter) {
	f, err := os.OpenInRoot(s.attachmentsDir, name)
	if err != nil {
		http.Error(w, "no such font", http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "font/sfnt")
	if _, err := io.Copy(w, f); err != nil {
		hlsDebugf("font %s: %v", name, err)
	}
}

// fontNameInfo extracts the font family and subfamily from a TrueType/OpenType
// file's 'name' table.
type fontNameInfo struct {
	family    string
	subfamily string
}

func readFontNameInfo(path string) (fontNameInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return fontNameInfo{}, err
	}
	defer f.Close()
	var head [12]byte
	if _, err := io.ReadFull(f, head[:]); err != nil {
		return fontNameInfo{}, err
	}
	numTables := int(head[4])<<8 | int(head[5])
	// name table record: index 6 of the table directory.
	rec := make([]byte, 16)
	readAt := func(off int64, buf []byte) error {
		_, err := f.ReadAt(buf, off)
		return err
	}
	var family, subfamily string
	for i := 0; i < numTables; i++ {
		if err := readAt(12+int64(i)*16, rec); err != nil {
			return fontNameInfo{}, err
		}
		tag := string(rec[0:4])
		if tag != "name" {
			continue
		}
		off := int64(uint32(rec[8])<<24 | uint32(rec[9])<<16 | uint32(rec[10])<<8 | uint32(rec[11]))
		size := int64(uint32(rec[12])<<24 | uint32(rec[13])<<16 | uint32(rec[14])<<8 | uint32(rec[15]))
		if size < 6 || size > 1<<20 {
			return fontNameInfo{}, fmt.Errorf("name table too large")
		}
		data := make([]byte, size)
		if err := readAt(off, data); err != nil {
			return fontNameInfo{}, err
		}
		count := int(data[2])<<8 | int(data[3])
		strOffset := int64(data[4])<<8 | int64(data[5])
		for n := 0; n < count; n++ {
			recOff := 6 + n*12
			if recOff+12 > len(data) {
				break
			}
			platform := int(data[recOff])
			nameID := int(data[recOff+6])<<8 | int(data[recOff+7])
			length := int(data[recOff+8])<<8 | int(data[recOff+9])
			soff := int(data[recOff+10])<<8 | int(data[recOff+11])
			if nameID != 1 && nameID != 2 {
				continue
			}
			if platform != 3 && platform != 0 && platform != 1 {
				continue
			}
			start := int(strOffset) + soff
			if start+length > len(data) || length <= 0 {
				continue
			}
			raw := data[start : start+length]
			var s string
			if platform == 3 { // windows: UTF-16BE
				if length%2 != 0 {
					continue
				}
				u := make([]uint16, length/2)
				for i := 0; i < len(u); i++ {
					u[i] = uint16(raw[i*2])<<8 | uint16(raw[i*2+1])
				}
				s = strings.ReplaceAll(string(utf16.Decode(u)), "\x00", "")
			} else {
				s = string(raw)
			}
			if s == "" {
				continue
			}
			if nameID == 1 && family == "" {
				family = s
			}
			if nameID == 2 && subfamily == "" {
				subfamily = s
			}
		}
		break
	}
	if family == "" {
		return fontNameInfo{}, fmt.Errorf("no family name")
	}
	return fontNameInfo{family: family, subfamily: subfamily}, nil
}
