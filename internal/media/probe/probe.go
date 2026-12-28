// Package probe asks ffprobe what is in a media file.
package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// FFprobePath is the ffprobe that is run. The server sets it from its configuration (config.FFprobePath).
var FFprobePath = resolveFFprobePath()

// resolveFFprobePath locates ffprobe. The UPCAST_FFPROBE env override wins
// (matching config's FFprobePath), then exec.LookPath - which searches PATH
// and appends ".exe" on Windows - else the bare "ffprobe" so a not-yet-
// installed binary still yields the original value. On Linux with no override
// LookPath resolves the same PATH binary, so behavior is unchanged.
func resolveFFprobePath() string {
	if v := os.Getenv("UPCAST_FFPROBE"); v != "" {
		return v
	}
	if p, err := exec.LookPath("ffprobe"); err == nil {
		return p
	}
	return "ffprobe"
}

// DefaultProbeTimeout is how long ffprobe may take. On a disk that hangs it never comes back.
const DefaultProbeTimeout = 30 * time.Second

// ErrProbeTimeout is in the error when it took longer. The file may be fine then.
var ErrProbeTimeout = errors.New("ProbeTimeout")

// Disposition is what a stream is for, 1 for yes.
type Disposition struct {
	Default         int `json:"default"`
	Dub             int `json:"dub"`
	Original        int `json:"original"`
	Comment         int `json:"comment"`
	Lyrics          int `json:"lyrics"`
	Karaoke         int `json:"karaoke"`
	Forced          int `json:"forced"`
	HearingImpaired int `json:"hearing_impaired"`
	VisualImpaired  int `json:"visual_impaired"`
	CleanEffects    int `json:"clean_effects"`
	AttachedPic     int `json:"attached_pic"`
	TimedThumbnails int `json:"timed_thumbnails"`
}

// Stream is a single probed stream. Numeric fields that ffprobe emits as
// strings (sample_rate, bit_rate, duration, ...) are kept as strings with
// typed accessors.
type Stream struct {
	Index              int               `json:"index"`
	CodecType          string            `json:"codec_type"`
	CodecName          string            `json:"codec_name"`
	CodecLongName      string            `json:"codec_long_name"`
	CodecTagString     string            `json:"codec_tag_string"`
	CodecTag           string            `json:"codec_tag"`
	Profile            string            `json:"profile"`
	Level              int               `json:"level"`
	Refs               int               `json:"refs"`
	PixFmt             string            `json:"pix_fmt"`
	Width              int               `json:"width"`
	Height             int               `json:"height"`
	RFrameRate         string            `json:"r_frame_rate"`
	AvgFrameRate       string            `json:"avg_frame_rate"`
	SampleRate         string            `json:"sample_rate"`
	Channels           int               `json:"channels"`
	ChannelLayout      string            `json:"channel_layout"`
	SampleFmt          string            `json:"sample_fmt"`
	BitRate            string            `json:"bit_rate"`
	Duration           string            `json:"duration"`
	NbFrames           string            `json:"nb_frames"`
	Format             string            `json:"format"`
	DisplayAspectRatio string            `json:"display_aspect_ratio"`
	Disposition        Disposition       `json:"disposition"`
	Tags               map[string]string `json:"tags"`
}

// SampleRateInt parses the sample rate as an integer (0 when there is none).
func (s *Stream) SampleRateInt() int {
	n, _ := strconv.Atoi(s.SampleRate)
	return n
}

// MissingAudio is how many seconds of sound an audio stream lacks: its duration by
// its timestamps less the sound its blocks hold. An MP4 can step its timestamps
// over a stretch it has no audio for. 0 when it cannot be told: the container does
// not count its blocks (Matroska), or the codec's block length varies.
func (s *Stream) MissingAudio() float64 {
	blocks, _ := strconv.ParseInt(s.NbFrames, 10, 64)
	rate, total := s.SampleRateInt(), s.DurationFloat()
	samples := 0
	switch s.CodecName {
	case "aac":
		samples = 1024
		if strings.HasPrefix(s.Profile, "HE-AAC") {
			samples = 2048 // its rate is the doubled one it plays at
		}
	case "ac3":
		samples = 1536
	case "mp3":
		samples = 1152
	}
	if blocks <= 0 || rate <= 0 || total <= 0 || samples == 0 {
		return 0
	}
	missing := total - float64(blocks)*float64(samples)/float64(rate)
	if missing < 0 || missing > total/4 {
		return 0 // no file lacks a quarter of its sound: the block length is not what we took it for
	}
	return missing
}

// BitRateInt parses the stream bit rate (may be 0).
func (s *Stream) BitRateInt() int64 {
	n, _ := strconv.ParseInt(s.BitRate, 10, 64)
	return n
}

// DurationFloat parses the stream duration (may be 0).
func (s *Stream) DurationFloat() float64 {
	n, _ := strconv.ParseFloat(s.Duration, 64)
	return n
}

// IsAttachedPicture reports whether this stream is a cover art attachment.
func (s *Stream) IsAttachedPicture() bool {
	return s.Disposition.AttachedPic != 0
}

// FrameRate is how many frames a second has, 0 when the file does not say.
func (s *Stream) FrameRate() float64 {
	if s.RFrameRate == "" {
		return Ratio(s.AvgFrameRate)
	}
	return Ratio(s.RFrameRate)
}

// AspectRatio reads the shape of a picture, "16:9". It is 0 for what is none.
func AspectRatio(s string) float64 { return quotient(s, ":") }

// Ratio reads a fraction, "24000/1001". It is 0 for what is none.
func Ratio(s string) float64 { return quotient(s, "/") }

func quotient(s, sign string) float64 {
	above, below, _ := strings.Cut(s, sign)
	a, err := strconv.ParseFloat(above, 64)
	b, err2 := strconv.ParseFloat(below, 64)
	if err != nil || err2 != nil || b == 0 {
		return 0
	}
	return a / b
}

// Format is the file as a whole.
type Format struct {
	FormatName     string            `json:"format_name"`
	FormatLongName string            `json:"format_long_name"`
	Duration       string            `json:"duration"`
	BitRate        string            `json:"bit_rate"`
	Size           string            `json:"size"`
	ProbeScore     int               `json:"probe_score"`
	Tags           map[string]string `json:"tags"`
}

// DurationFloat parses the container duration (may be 0).
func (f *Format) DurationFloat() float64 {
	n, _ := strconv.ParseFloat(f.Duration, 64)
	return n
}

// BitRateInt parses the container bit rate (may be 0).
func (f *Format) BitRateInt() int64 {
	n, _ := strconv.ParseInt(f.BitRate, 10, 64)
	return n
}

// SizeInt parses the container size in bytes (may be 0).
func (f *Format) SizeInt() int64 {
	n, _ := strconv.ParseInt(f.Size, 10, 64)
	return n
}

// Result is the parsed -show_format -show_streams -show_chapters output.
type Result struct {
	Streams  []Stream          `json:"streams"`
	Format   Format            `json:"format"`
	Chapters []json.RawMessage `json:"chapters"`
}

// Packet is where in the file a piece of a stream is.
type Packet struct {
	Pos         int64 `json:"pos,string"`
	StreamIndex int   `json:"stream_index"`
}

// Packets is a list of them, in the order of the file.
type Packets struct {
	Packets []Packet `json:"packets"`
}

// ProbeMedia lists the streams of a file. verbose has ffprobe say more in its errors.
func ProbeMedia(path string, verbose bool) (*Result, error) {
	args := []string{"-show_format", "-show_streams", "-show_chapters"}
	if verbose {
		args = append(args, "-v", "verbose")
	}
	res := &Result{}
	if err := ask(path, DefaultProbeTimeout, res, args...); err != nil {
		return nil, err
	}
	return res, nil
}

// ProbeInterlacedMedia lists the packets between two times, in seconds.
func ProbeInterlacedMedia(path string, from, to int) (*Packets, error) {
	res := &Packets{}
	err := ask(path, DefaultProbeTimeout, res, "-show_entries", "packet=pos,stream_index", "-read_intervals", fmt.Sprintf("%d%%%d", from, to))
	if err != nil {
		return nil, err
	}
	return res, nil
}

// GetDurationSync is how many seconds a file lasts, 0 when ffprobe cannot tell within two seconds.
func GetDurationSync(path string) float64 {
	var res Result
	if err := ask(path, 2*time.Second, &res, "-show_entries", "format=duration"); err != nil {
		return 0
	}
	return res.Format.DurationFloat()
}

// CodecTagInt reads a codec tag as ffprobe writes it, "0x31637661". It is 0 for none.
func CodecTagInt(tag string) int64 {
	n, err := strconv.ParseInt(tag, 0, 64)
	if err != nil {
		return 0
	}
	return n
}

// ask runs ffprobe on a file and reads its answer into to.
func ask(path string, timeout time.Duration, to any, args ...string) error {
	out, err := run(FFprobePath, append(args, "-print_format", "json=compact=1", path), timeout)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(out, to); err != nil {
		return fmt.Errorf("probe: ffprobe's answer: %w", err)
	}
	return nil
}

func run(bin string, args []string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %s timed out after %s", ErrProbeTimeout, bin, timeout)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("probe: %s: %s", bin, msg)
	}
	return stdout.Bytes(), nil
}
