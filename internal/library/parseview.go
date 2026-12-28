package library

// parseview.go is an exported, immutable view of the file name reader's
// internal parsedMedia so other packages (the metadata-resolution layer,
// issue #37) can read its results.

// ParsedMedia is the exported view of a filename/folder scrape result. The
// field names match the internal parsedMedia; Season/Part/Volume are
// rendered to their display strings (unpadded numbers, as stored).
type ParsedMedia struct {
	MediaType  string
	Series     string
	Title      string
	Year       string
	AirDate    string
	Season     string
	Episodes   []string
	Part       string
	Disc       string
	Volume     string
	Source     string // source-media token (e.g. "BluRay"), when the scraper classified one
	Codec      string // video codec token (e.g. "x264")
	Extension  string
	Confidence string
}

// ParseMediaView runs the full scrape pipeline (ParseMedia) and returns the
// exported view.
func ParseMediaView(path string) ParsedMedia {
	return ViewParsedMedia(ParseMedia(path))
}

// ViewParsedMedia converts an internal parse result to the exported view.
func ViewParsedMedia(p *parsedMedia) ParsedMedia {
	if p == nil {
		return ParsedMedia{}
	}
	return ParsedMedia{
		MediaType:  p.MediaType,
		Series:     p.Series,
		Title:      p.Title,
		Year:       p.Year,
		AirDate:    p.AirDate,
		Season:     interfaceString(p.Season),
		Episodes:   append([]string{}, p.Episodes...),
		Part:       interfaceString(p.Part),
		Disc:       interfaceString(p.Disc),
		Volume:     interfaceString(p.Volume),
		Source:     p.SourceMedia,
		Codec:      p.VideoCodec,
		Extension:  p.Extension,
		Confidence: p.Confidence,
	}
}
