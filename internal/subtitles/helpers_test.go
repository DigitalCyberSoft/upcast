package subtitles

import "golang.org/x/text/encoding/htmlindex"

// encodeFixture is text as the bytes of a file in another encoding.
func encodeFixture(name string, text string) ([]byte, error) {
	enc, err := htmlindex.Get(name)
	if err != nil {
		return nil, err
	}
	return enc.NewEncoder().Bytes([]byte(text))
}
