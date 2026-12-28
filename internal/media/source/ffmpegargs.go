package source

import (
	"path/filepath"
	"strconv"
)

// segmentSeconds is how long the segments of a live cast are meant to be. They end at a keyframe, so
// those of a copied picture are as long as its keyframes are apart.
const segmentSeconds = 4

func seconds(s float64) string { return strconv.FormatFloat(s, 'f', -1, 64) }

func mapStream(n int) []string { return []string{"-map", "0:" + strconv.Itoa(n)} }

// inputArgs begins a run of ffmpeg from a place in the file. The times stay those of the file, so
// that runs from different places fit together. fonts writes the fonts in the file, for its
// subtitles, into the folder ffmpeg runs in.
func (s *TranscodeMediaSource) inputArgs(from float64, fonts bool) []string {
	args := []string{"-loglevel", "error", "-hide_banner", "-nostats", "-copyts", "-y"}
	if from > 0 {
		args = append(args, "-ss", seconds(from))
	}
	if fonts {
		args = append(args, "-dump_attachment:t", "")
	}
	return append(args, "-i", s.Path())
}

// firstRun is true once: the fonts have to be written only one time.
func (s *TranscodeMediaSource) firstRun() bool {
	first := !s.dumped
	s.dumped = true
	return first
}

// trackArgs is the picture and the chosen sound of the main quality. forKeyframes is added when the
// picture is encoded.
func (s *TranscodeMediaSource) trackArgs(forKeyframes ...string) []string {
	var args []string
	video := false
	for _, t := range s.config.HLS.Groups[0].Streams {
		switch {
		case t.Type == "video" && !video:
			video = true
			args = append(args, mapStream(t.Stream)...)
			if t.Transcode {
				args = append(append(append(args, "-vcodec", t.Codec), t.Parameters...), forKeyframes...)
			} else {
				args = append(args, "-vcodec", "copy", "-bsf:v", "h264_mp4toannexb") // the form MPEG-TS has it in
			}
		case t.Type == "audio" && s.audioTrack != nil && s.audioTrack.Track == t.Stream:
			args = append(append(args, mapStream(t.Stream)...), s.soundArgs(t)...)
		}
	}
	return args
}

func (s *TranscodeMediaSource) soundArgs(t HLSTrack) []string {
	if !t.Transcode {
		return []string{"-acodec", "copy"} // nothing to filter, so a boost is refused before it gets here
	}
	args := []string{"-acodec", t.Codec, "-ac", strconv.Itoa(t.Channels), "-ar", strconv.Itoa(t.SampleRate), "-ab", strconv.Itoa(t.Bitrate/1000) + "k"}
	args = append(args, t.Parameters...)
	if af := s.audioFilterFor(s.azmqAddr); af != "" {
		args = append(args, "-af", af)
	}
	return args
}

// tsArgs makes MPEG-TS that starts at its first frame and can be cut at any keyframe.
var tsArgs = []string{"-flags", "+cgop-global_header", "-muxdelay", "0", "-muxpreload", "0"}

// segmentArgs has ffmpeg cut the stream itself, into c0000000000.ts and on, and list them in
// chunks.csv as they are done.
func segmentArgs(dir string) []string {
	return append(tsArgs[:len(tsArgs):len(tsArgs)], "-f", "ssegment", "-segment_time", strconv.Itoa(segmentSeconds), "-segment_format", "mpegts",
		"-segment_list", filepath.Join(dir, "chunks.csv"), "-segment_list_type", "csv", "-segment_start_number", "0", "-segment_list_flags", "+live",
		filepath.Join(dir, "c%010d.ts"))
}

// pipeArgs has ffmpeg write the stream out in one piece, for SplitTS to cut.
func pipeArgs() []string { return append(tsArgs[:len(tsArgs):len(tsArgs)], "-f", "mpegts", "pipe:1") }

func (s *TranscodeMediaSource) subtitleFile(stream int) string {
	return filepath.Join(s.chunksDir, "subtitle-track-"+strconv.Itoa(stream)+".sub")
}

// subtitleArgs writes each subtitle track into a file of its own.
func (s *TranscodeMediaSource) subtitleArgs() []string {
	var args []string
	for _, t := range s.config.HLS.Subtitles {
		args = append(append(args, mapStream(t.Stream)...), "-f", t.Format, s.subtitleFile(t.Stream))
	}
	return args
}

// buildFFmpegArgs is the run that makes the main quality of a live cast.
func (s *TranscodeMediaSource) buildFFmpegArgs(from float64) []string {
	args := append(s.inputArgs(from, s.firstRun()), s.trackArgs()...)
	return append(append(args, segmentArgs(s.chunksDir)...), s.subtitleArgs()...)
}

// buildStreamArgs is the run that makes it for a seekable cast. An encoded picture gets its keyframes
// where the file has them, on the boundaries of the segment map, so that every run is cut the same.
//
// probe makes a single segment outside of the main run: encoded the same, so that it fits into the
// player's buffer, but without the fonts and the subtitles. Those go into shared files that the main
// run is writing.
func (s *TranscodeMediaSource) buildStreamArgs(from float64, probe bool) []string {
	args := append(s.inputArgs(from, !probe && s.firstRun()), s.trackArgs("-force_key_frames", "source")...)
	args = append(args, pipeArgs()...)
	if probe {
		return args
	}
	return append(args, s.subtitleArgs()...)
}
