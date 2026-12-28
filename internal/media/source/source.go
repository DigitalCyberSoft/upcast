package source

import (
	"net/http"
	"path/filepath"
	"strings"
)

// What a file is.
const (
	MediaTypeVideo = "video"
	MediaTypeAudio = "audio"
	MediaTypeImage = "image"
)

// Scale is a scaleX/scaleY pair.
type Scale struct {
	ScaleX float64 `json:"scaleX"`
	ScaleY float64 `json:"scaleY"`
}

// VideoTrack is a video track entry of MediaInfo.
type VideoTrack struct {
	Identifier string `json:"identifier"`
	Track      int    `json:"track"`
}

// AudioTrack is an audio track entry of MediaInfo.
type AudioTrack struct {
	Identifier string `json:"identifier"`
	Track      int    `json:"track"`
	Language   string `json:"language"`
	Transcoded bool   `json:"transcoded"`
	Supported  bool   `json:"supported"`
}

// SubtitleTrack is a subtitle track entry of MediaInfo.
type SubtitleTrack struct {
	Identifier string `json:"identifier"`
	Track      int    `json:"track"`
	Language   string `json:"language"`
	Format     string `json:"format"`
	Supported  bool   `json:"supported"`
}

// PictureTrack is a cover-art picture track entry.
type PictureTrack struct {
	Identifier string `json:"identifier"`
	Track      int    `json:"track"`
}

// SourceVideoTrack is a video track as it is in the file.
type SourceVideoTrack struct {
	Identifier  string `json:"identifier"`
	Codec       string `json:"codec"`
	FourCC      string `json:"fourCC"`
	PixelFormat string `json:"pixelFormat"`
	Profile     string `json:"profile"`
	Level       int    `json:"level"`
	ReFrames    int    `json:"reFrames"`
}

// SourceAudioTrack is an audio track as it is in the file.
type SourceAudioTrack struct {
	Identifier string `json:"identifier"`
	Language   string `json:"language"`
	Codec      string `json:"codec"`
}

// SourceInfo is the file before anything is done with it.
type SourceInfo struct {
	VideoTracks []SourceVideoTrack `json:"videoTracks"`
	AudioTracks []SourceAudioTrack `json:"audioTracks"`
	FormatName  string             `json:"formatName"`
	Bitrate     int                `json:"bitrate"`
}

// MediaInfo is what is known of a file and what is done with it.
type MediaInfo struct {
	ID                 string          `json:"id"`
	Path               string          `json:"path"`
	Filename           string          `json:"filename"`
	MimeType           string          `json:"mimeType"`
	Duration           float64         `json:"duration"`
	Size               int64           `json:"size"`
	SourceWidth        int             `json:"sourceWidth"`
	SourceHeight       int             `json:"sourceHeight"`
	TargetWidth        int             `json:"targetWidth"`
	TargetHeight       int             `json:"targetHeight"`
	SourceFPS          float64         `json:"sourceFPS"`
	TargetFPS          float64         `json:"targetFPS"`
	VideoTracks        []VideoTrack    `json:"videoTracks"`
	AudioTracks        []AudioTrack    `json:"audioTracks"`
	SubtitleTracks     []SubtitleTrack `json:"subtitleTracks"`
	PictureTracks      []PictureTrack  `json:"pictureTracks"`
	IsTranscodingVideo bool            `json:"isTranscodingVideo"`
	IsTranscodingAudio bool            `json:"isTranscodingAudio"`
	IsRemuxing         bool            `json:"isRemuxing"`
	MediaType          string          `json:"mediaType"`
	ScaleStretch       Scale           `json:"scaleStretch"`
	PrettyProbeData    string          `json:"prettyProbeData"`
	Source             SourceInfo      `json:"source"`
	Title              string          `json:"title"`

	missingAudio float64 // see Decision.MissingAudio
}

// FormatTitle is the title a file has in its tags, with the album and the artist of a song.
func FormatTitle(tags map[string]string) string {
	tag := func(name string) string {
		if v := tags[name]; v != "" {
			return v
		}
		return tags[strings.ToUpper(name)]
	}
	title := tag("title")
	if title == "" {
		return ""
	}
	if album := tag("album"); album != "" {
		title += " <i>on</i> " + album
	}
	if artist := tag("artist"); artist != "" {
		title += " <i>by</i> " + artist
	}
	return title
}

// MediaSource is a file being played, as it is or as HLS.
type MediaSource interface {
	ID() string
	Path() string
	Filename() string
	Title() string
	Subtitle() string
	Duration() float64
	MediaType() string
	SourceResolution() (int, int)
	TargetResolution() (int, int)
	SourceFPS() float64
	ScaleStretch() Scale
	SubtitleTracks() []SubtitleTrack
	AudioTracks() []AudioTrack
	AudioTrack() *AudioTrack
	Metadata() *MediaInfo

	// Start gets the file ready to play from startTime. cb gets the ID to load
	// it by once there is something to serve; that of HLS ends in ".m3u8".
	Start(startTime float64, cb func(err error, mediaID string))

	// Stop ends it: the file is closed, ffmpeg stopped.
	Stop(cb func())

	// SeekSeconds goes to another place in the file.
	SeekSeconds(startTime float64, cb func())

	// HandleMediaRequest serves the file, or the playlists and segments of HLS.
	HandleMediaRequest(w http.ResponseWriter, r *http.Request)

	// GetFontCSS is a style sheet with the fonts in the file, for its subtitles.
	GetFontCSS() (css string, fonts []FontFace)

	// HandleFontRequest serves one of them.
	HandleFontRequest(name string, w http.ResponseWriter)
}

// sourceBase answers what every source answers the same.
type sourceBase struct {
	info *MediaInfo
}

func (b *sourceBase) ID() string        { return b.info.ID }
func (b *sourceBase) Path() string      { return b.info.Path }
func (b *sourceBase) Filename() string  { return filepath.Base(b.info.Path) }
func (b *sourceBase) Duration() float64 { return b.info.Duration }
func (b *sourceBase) MediaType() string { return b.info.MediaType }
func (b *sourceBase) SourceResolution() (int, int) {
	return b.info.SourceWidth, b.info.SourceHeight
}
func (b *sourceBase) TargetResolution() (int, int) {
	return b.info.TargetWidth, b.info.TargetHeight
}
func (b *sourceBase) SourceFPS() float64  { return b.info.SourceFPS }
func (b *sourceBase) ScaleStretch() Scale { return b.info.ScaleStretch }
func (b *sourceBase) SubtitleTracks() []SubtitleTrack {
	return b.info.SubtitleTracks
}
func (b *sourceBase) AudioTracks() []AudioTrack {
	return b.info.AudioTracks
}
func (b *sourceBase) Metadata() *MediaInfo { return b.info }

// Title is the title in the file itself; most have none, and the library knows better.
func (b *sourceBase) Title() string { return b.info.Title }

// Subtitle is a second line under the title; a file has none.
func (b *sourceBase) Subtitle() string { return "" }

// What Run says when a file cannot be played. Clients know these words.
const (
	ErrorIncompatible = "Incompatible"
	ErrorFileNotFound = "FileNotFound"
)
