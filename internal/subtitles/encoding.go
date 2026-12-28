package subtitles

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

// DefaultEncoding is what a file is taken to be in when it is not Unicode and no setting says more.
const DefaultEncoding = "windows-1252"

// Decode reads the bytes of a subtitle file. A file in Unicode shows that itself, by the mark at its
// start or by being valid UTF-8, which text in another encoding with an accent in it is not. Only
// for the rest does encodingName count, a name as web pages use them.
func Decode(data []byte, encodingName string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(encodingName))
	if utf8.Valid(data) && !strings.HasPrefix(name, "utf-16") {
		return strings.TrimPrefix(string(data), "\ufeff"), nil
	}
	enc, err := htmlindex.Get(name)
	if err != nil {
		return "", fmt.Errorf("subtitles: encoding %q: %w", encodingName, err)
	}
	text, _, err := transform.Bytes(unicode.BOMOverride(enc.NewDecoder()), data)
	if err != nil {
		return "", fmt.Errorf("subtitles: decode %q: %w", encodingName, err)
	}
	return string(text), nil
}
