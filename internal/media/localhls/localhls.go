// Package localhls delivers a browser-playable, seekable transcode of a
// library file for the server's local "This device" player (issue #104).
//
// The server serves any library file's bytes at /<basename> so a same-origin
// browser <video> can direct-play browser-native media (H.264/AAC). When the
// requesting browser's declared codecs (the /client-caps handshake, refs
// #47/#96) cannot decode the source's video and/or audio, direct serving drops
// the undecodable track - video-but-no-audio (AC-3/E-AC-3/DTS) or
// audio-but-no-video (HEVC/H.265). This package fills that gap: it re-encodes
// the source to H.264 video + AAC audio and delivers it as a VOD HLS playlist
// with MPEG-TS segments, at the SAME media URL (sub-resources ride query
// params), so the local player can seek across the whole file.
//
// Delivery model: a VOD media playlist (every segment listed, #EXT-X-ENDLIST)
// computed up front from the probed duration, with the MPEG-TS segments cut by
// a single CONTINUOUS ffmpeg transcode per playback session (issue #114). One
// ffmpeg - seeked to the session's first segment, then run forward to EOF with
// ffmpeg's own HLS segmenter (-f hls -hls_time <seg>) - writes sequential
// segment files into a per-session temp dir; the segment handler serves those
// files, waiting briefly for the one it needs. Output timestamps are absolute
// (-output_ts_offset <segStart>, -muxdelay/-muxpreload 0) so segment N carries
// PTS ~N*seg, matching the playlist, and an IDR is forced at every segment
// boundary (-force_key_frames) so each segment is independently decodable.
//
// Copy delivery (the client decodes the source codec and nothing is downscaled)
// stream-copies the video and re-encodes only the audio. Copy cannot force
// keyframes, so segments must fall on the source's own keyframes (a SegMap),
// and ffmpeg's HLS muxer cannot reproduce such a map: it cuts on a grid
// anchored at each run's first packet, which drifts from the map on irregular
// (scene-cut) keyframes and differs after every seek restart. A copy session
// therefore writes ONE continuous stream to stdout with absolute source
// timestamps (-copyts) and transcode.SplitTS / SplitFMP4 cut it exactly on the
// map, as the cast pipeline does. H.264 rides MPEG-TS; HEVC and AV1 ride
// fragmented MP4 with a shared init segment (#EXT-X-MAP), the only container
// MSE plays them from, so the TV gets the original HEVC instead of a re-encode.
//
// Why continuous and not per-segment: independently transcoding each segment
// re-primes the AAC encoder every time, so each segment's audio begins with
// ~one frame of encoder-delay padding and overlaps its neighbour by a frame at
// the cut. hls.js/MSE can decode those bytes (headless Chrome's null audio sink
// happily does), but a REAL browser's audio renderer chokes on the per-segment
// timeline discontinuity at the very first boundary and falls silent for the
// rest of playback - the bug in issue #114 (video plays, audio gone). A single
// continuous encode primes the AAC encoder once and cuts on frame boundaries,
// so consecutive segments' audio is exactly gapless (each segment's first audio
// packet is one frame-duration after the previous segment's last) and the
// renderer plays it. A seek that lands ahead of what the running session has
// produced restarts the encode at the seek point; hls.js flushes and re-anchors
// on a seek anyway, so that one restart boundary is harmless.
//
// Resource use: production is gated by CONSUMPTION, not a wall clock. The encode
// runs at full speed until it is forwardBufferAhead segments past the playhead
// (the highest segment a request has asked for), then SIGSTOPs; it SIGCONTs once
// the playhead advances and the lead falls back to forwardResumeAhead. Finalized
// segments more than pruneKeepBehind BEHIND the playhead are deleted. So one
// session's tmpfs footprint stays at ~a couple minutes of segments whatever the
// file's length, WITHOUT throttling the encode below playback speed - startup,
// read-ahead and forward seeks all get segments at full ffmpeg speed (an earlier
// -readrate pacing bounded the tmpfs but starved the player: a forward skip
// stalled for tens of seconds waiting for the ~1.2x crawl to reach the target).
// A back-seek beyond the retained window restarts the encode there (hls.js
// re-anchors on a seek anyway). The temp dir is removed when the plan is evicted
// from the Transcoder cache (idle) or replaced by a seek restart; the per-segment
// path this replaced used no temp disk but produced the silent-audio stream above.
package localhls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/encoder"
	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
	"github.com/DigitalCyberSoft/upcast/internal/media/transcode"
)

// keyframeProbeTimeout bounds the one-time (per plan) keyframe scan that builds
// the copy-mode segment map. A large mkv demuxes its whole packet index here; on
// timeout or error the plan falls back to the re-encode path (no copy).
const keyframeProbeTimeout = 60 * time.Second

// videoCopyEnabled gates copy-video HLS delivery (default ON). Set
// UPCAST_HLS_COPY=0 to force the re-encode everywhere (the pre-copy behavior)
// without a rebuild. fmp4Enabled (UPCAST_HLS_FMP4=0 turns it off) gates only the
// fragmented-MP4 copy of HEVC/AV1, so that path can be switched back to the
// H.264 re-encode on its own. Tests can override these package vars directly.
var (
	videoCopyEnabled = os.Getenv("UPCAST_HLS_COPY") != "0"
	fmp4Enabled      = os.Getenv("UPCAST_HLS_FMP4") != "0"
)

// FMP4Enabled reports whether fragmented-MP4 copy delivery is switched on.
func FMP4Enabled() bool { return videoCopyEnabled && fmp4Enabled }

// Delivery is how a Plan gets the video to the client.
type Delivery int

const (
	// Reencode transcodes the video to H.264 with an IDR forced on every fixed
	// SegmentSec boundary; ffmpeg's own HLS muxer cuts the MPEG-TS segments.
	Reencode Delivery = iota
	// CopyTS stream-copies H.264 (the codec hls.js demuxes from MPEG-TS) into
	// MPEG-TS segments cut by transcode.SplitTS on the source keyframe map.
	CopyTS
	// CopyFMP4 stream-copies HEVC or AV1 into fragmented-MP4 segments behind a
	// shared init segment: MSE plays those codecs only from fMP4. Cut by
	// transcode.SplitFMP4 on the source keyframe map.
	CopyFMP4
	// EncodeFMP4 re-encodes on the GPU, in the SOURCE's codec family (HEVC for
	// HEVC, H.264 for H.264), into fragmented MP4 cut on the source keyframe map:
	// a lower rung of the adaptive ladder. An IDR is forced on every map boundary
	// and the -copyts timeline is kept, so a rung's segments line up exactly with
	// the fMP4 copy of the original and hls.js can switch at any segment; hls.js
	// switches levels only within one codec family, hence the family match. fMP4,
	// not MPEG-TS, even for H.264: TS packaging measured 30% of a 240p stream
	// (125 of 412 kbps), fMP4 about 2%.
	EncodeFMP4
)

func (d Delivery) String() string {
	switch d {
	case CopyTS:
		return "copy-ts"
	case CopyFMP4:
		return "copy-fmp4"
	case EncodeFMP4:
		return "encode-fmp4"
	}
	return "reencode"
}

// Param is the segment-URI value (&vcopy=<param>) that tells the segment
// handler which plan minted the playlist; "" for the re-encode plan. "1" is
// the historical copy value, kept so an in-flight playlist survives a restart.
func (d Delivery) Param() string {
	switch d {
	case CopyTS:
		return "1"
	case CopyFMP4:
		return "fmp4"
	case EncodeFMP4:
		return "efmp4"
	}
	return ""
}

// DeliveryFromParam maps a &vcopy= value back to its Delivery.
func DeliveryFromParam(v string) Delivery {
	switch v {
	case "1":
		return CopyTS
	case "fmp4":
		return CopyFMP4
	case "efmp4":
		return EncodeFMP4
	}
	return Reencode
}

// split reports whether the delivery runs ONE continuous ffmpeg whose output the
// splitter cuts on the source keyframe map (every copy and every ladder rung),
// rather than ffmpeg's own HLS muxer on a fixed grid (Reencode).
func (d Delivery) split() bool { return d != Reencode }

// fmp4 reports whether the delivery's segments are fragmented MP4 behind an
// EXT-X-MAP init segment.
func (d Delivery) fmp4() bool { return d == CopyFMP4 || d == EncodeFMP4 }

// encodes reports whether a split delivery re-encodes the video (a ladder rung)
// rather than copying it.
func (d Delivery) encodes() bool { return d == EncodeFMP4 }

// HasInit reports whether this plan's playlist carries an init segment (EXT-X-MAP).
func (p *Plan) HasInit() bool { return p.delivery.fmp4() }

const ns = "upcast:media:localhls"

// FFmpegPath is the ffmpeg binary used for the segment transcodes. It resolves
// UPCAST_FFMPEG (the config default, config.FFmpegPath = strEnv("UPCAST_FFMPEG",
// "ffmpeg")) then PATH, mirroring internal/media/encoder and internal/media/
// probe so the same binary is used everywhere without extra startup wiring.
// Exported so a test can pin a fixture binary.
var FFmpegPath = resolveFFmpeg()

func resolveFFmpeg() string {
	if v := os.Getenv("UPCAST_FFMPEG"); v != "" {
		return v
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	return "ffmpeg"
}

// Content types and defaults.
const (
	// PlaylistContentType is the HLS playlist MIME (Safari plays a <video>
	// pointed straight at it; hls.js accepts it in every other browser).
	PlaylistContentType = "application/vnd.apple.mpegurl"
	// SegmentContentType is the MPEG-TS segment MIME.
	SegmentContentType = "video/mp2t"
	// FMP4ContentType is the MIME of a CopyFMP4 plan's init and media segments.
	FMP4ContentType = "video/mp4"
	// copyTimeBase (seconds) is added to every copy-mode output timestamp on top
	// of -copyts' source times. A B-frame stream's first decode time is slightly
	// NEGATIVE at t=0; muxers "fix" that by shifting the whole run (so one run
	// would disagree with every other by the reorder delay), and fMP4's unsigned
	// tfdt cannot carry it at all. A constant positive base keeps every run's
	// timestamps absolute and identical; hls.js anchors on the first fragment it
	// loads, so the base itself never shows.
	copyTimeBase = 10.0
	// initTimeout bounds the one-shot run that produces an fMP4 init segment.
	initTimeout = 30 * time.Second
	// DefaultSegmentSeconds is the target segment length. 4s balances
	// seek granularity against the per-segment ffmpeg spawn cost.
	DefaultSegmentSeconds = 4.0

	// planIdleTTL bounds how long a plan (and the whole transcode it has parked on
	// the tmpfs) is kept after its LAST segment/playlist access - the tmpfs work
	// roots are the scarce resource, so an idle title is reclaimed minutes after
	// playback stops, not hours. During playback PlanFor runs for every segment and
	// touches the entry, so an actively playing plan never idles out. maxPlans is
	// still a hard ceiling.
	planIdleTTL     = 15 * time.Minute
	maxPlans        = 512
	segTimeout      = 5 * time.Minute // bound one subtitle extraction
	targetAudioKbps = 128             // stereo AAC of a copy and of the 720p+ rungs

	// Work-root GC. The tmpfs filled because a restart/kill never runs Close, so
	// each prior incarnation's roots (every one parking a whole transcode) were
	// orphaned and piled up until segment writes began failing with ENOSPC and
	// playback froze with no recovery. gcInterval is the janitor cadence;
	// orphanIdle is how long a non-owned root must have gone unwritten before it
	// is reclaimed, so a still-running sibling's active root is spared.
	gcInterval = 5 * time.Minute
	orphanIdle = 5 * time.Minute

	// sessionIdleTTL: a session that has served no request for this long is stopped
	// (its ffmpeg killed, its segments dropped) while the plan stays cached. Without
	// it a throttle-paused encode sat in memory until the whole plan idled out
	// (planIdleTTL): a hover preview holds ~170 MB plus a GPU context for 15 minutes
	// after focus moves on, and the TV starts several a minute while browsing. A
	// playing client asks for a segment at least every segment length, so only
	// abandoned previews, finished titles and long pauses are reaped; a paused player
	// that resumes restarts its session at the next segment it needs, while its
	// (full) forward buffer covers the restart.
	sessionIdleTTL = 60 * time.Second
	// sessionReapInterval is how often idle sessions are looked for.
	sessionReapInterval = 15 * time.Second

	// Consumption-gated forward buffer + trailing prune (an unthrottled encode raced to
	// EOF and parked the whole transcode on the tmpfs). Rather than pace the encode with
	// a wall clock (-readrate, which bounded the tmpfs but starved the player - a forward
	// skip stalled for tens of seconds waiting for the ~1.2x crawl), the session runs the
	// encode at FULL speed and pauses it (SIGSTOP) once it is forwardBufferAhead ahead of
	// the playhead, resuming (SIGCONT) when the lead falls back to forwardResumeAhead. So
	// startup, read-ahead and forward seeks all get segments instantly, while an idle or
	// far-ahead encode holds only a bounded forward window on disk. pruneKeepBehind deletes
	// finalized segments more than this far behind `served` (the furthest segment REQUESTED,
	// which prune uses as the playhead proxy). It MUST exceed the client's forward read-ahead:
	// hls.js buffers ~120s ahead (maxBufferLength), so `served` runs ~120s past the TRUE
	// playhead - a smaller keepBehind prunes segments the client is still playing, so a re-fetch
	// (stall recovery, resume, quality switch) finds them gone, serves() returns false, and the
	// session RESTARTS at the target: delivery collapses to ~1x ("plays fine, then stalls after
	// a few minutes" once the buffer fills deep). 180s covers the 120s read-ahead + a 30s
	// back-buffer + margin; it caps one session's tmpfs at ~4 min of segments (trivial on the
	// 32GB tmpfs). A back-seek beyond the window restarts the encode there (the seek path).
	forwardBufferAhead = 60 * time.Second
	forwardResumeAhead = 30 * time.Second
	pruneKeepBehind    = 180 * time.Second

	// Session tuning (issue #114 continuous transcode).
	//
	// sessionLead: how many segments ahead of what a running session has
	// finalized a request may still WAIT for (reusing the continuous encode)
	// before it is treated as a seek that restarts the encode at the target.
	// Normal playback requests segments in order (target ≈ finalized+1), so it
	// always reuses; only a real forward jump beyond this window restarts.
	sessionLead = 8
	// pollInterval: how often the session watcher rescans its temp dir for the
	// next finalized segment, and how often a waiting request rechecks.
	pollInterval = 25 * time.Millisecond
	// segmentWait: max time one request waits for its segment to be produced
	// (a running encode should reach the next segment far faster; a genuinely
	// stuck/slow encode surfaces as a truncated segment the player refetches).
	segmentWait = 90 * time.Second
	// retireGrace: delay before a replaced session's temp dir is removed, so an
	// in-flight read (which copies the file into memory in microseconds) is
	// never racing the deletion.
	retireGrace = 30 * time.Second
)

// Plan describes how to serve one file as seekable H.264/AAC VOD HLS. It is a
// pure function of the probed source (independent of the browser's codecs - the
// server decides WHETHER to transcode; the Plan only says HOW).
type Plan struct {
	Path        string
	Duration    float64
	HasVideo    bool
	VideoStream int // ffmpeg input stream index of the video track
	HasAudio    bool
	AudioStream int // ffmpeg input stream index of the selected audio track
	SegmentSec  float64
	// MaxHeight > 0 downscales the video to this height with the cheapest encode
	// (the hover-preview asks for 240p via ?maxh=240): a preview must never be a
	// full source-resolution CRF-20 encode. 0 = source resolution (the "This
	// device" player). Plans are cached per (path, MaxHeight), so the preview's
	// tiny stream and the full-res player never share one ffmpeg.
	MaxHeight int
	// VideoCodec is the source video stream's codec ("h264"/"hevc"/...), which
	// decides the copy container (and its bitstream filter / sample-entry tag).
	VideoCodec string
	// The source video's frame, rate, bitrate and codec profile/level, from the
	// probe: the adaptive ladder and every re-encode's rate control derive from
	// them. SrcVideoKbps is 0 when neither the stream nor the container says.
	SrcWidth, SrcHeight int
	SrcFPS              float64
	SrcVideoKbps        int
	SrcProfile          string
	SrcLevel            int
	// rend is a re-encode's output frame and rate control (Reencode, EncodeFMP4);
	// the zero value for a copy.
	rend Rendition
	// encodeNode is the VAAPI render node a ladder rung (EncodeFMP4) decodes,
	// scales and encodes on.
	encodeNode string
	// format is an fMP4 plan's media-format version (FormatVersion lists them). A
	// playlist mints it into its segment and init URIs, and a segment or init request
	// names the one its playlist was minted in, so a server upgraded mid-stream keeps
	// feeding a playing stream the format its player already holds (the init segment
	// it cached, the segment timeline it planned on) instead of switching under it.
	format int
	// delivery is how the video reaches the client. A copy delivery passes the
	// ORIGINAL video through (HEVC 10-bit survives, and an audio-only boost costs
	// no video re-encode). The server picks it only when its caps decision says
	// the client plays the source codec AND nothing is downscaled (MaxHeight==0);
	// buildPlan falls back to Reencode when the codec does not fit the container
	// or no keyframe map can be built. segMap then carries the keyframe-aligned
	// segment timeline (copy cannot force fixed-length segments, so boundaries
	// fall on source keyframes); when nil the fixed SegmentSec model applies.
	delivery Delivery
	videoBSF string         // CopyTS: mp4->annexb bitstream filter for the copied codec
	videoTag string         // fMP4: sample-entry tag override (hvc1 for an HEVC copy, the HEVC tag MSE expects)
	segMap   *source.SegMap // keyframe-aligned segment timeline (copy mode; nil = fixed)
	// Subs are the file's embedded text-subtitle streams, extractable to
	// WebVTT for the local "This device" player (issue #113). The local player
	// is session-independent - it has no cast TranscodeMediaSource to pull
	// embedded tracks from - so the transcode plan carries them here. Bitmap
	// subtitle codecs (pgssub/dvdsub/dvbsub) are excluded: they cannot be
	// converted to WebVTT.
	Subs []SubStream
	// Audios are the file's audio streams (issue #2 audio-track selection in the
	// web player). AudioStream is the default (first); a request may select
	// another by index via AudioStreamOrDefault. Every audio track is delivered
	// re-encoded to stereo AAC (runArgs) so it is browser-playable regardless
	// of the source codec (issue #114: E-AC-3/AC-3/DTS → AAC).
	Audios []AudioTrack

	// Continuous-transcode session state (issue #114). Each selected audio
	// stream gets at most one running ffmpeg (keyed by audio stream index) that
	// cuts segments into a temp dir under workRoot; sessions and their dirs are
	// created lazily on the first segment request and torn down by Close (plan
	// eviction). The zero value is ready to use.
	segMu    sync.Mutex
	sessions map[sessKey]*segmentSession
	workRoot string
	oldRoots []string       // roots left behind when workRoot's filesystem filled up; removed by Close
	inits    map[int][]byte // CopyFMP4: init segment per audio stream (every run writes the same one)
}

// sessKey identifies a continuous transcode session: the selected audio stream and
// the boost gain (a volume filter applied in the encode). gain 1 = no boost, the
// normal path. A different audio track OR a different gain is a separate ffmpeg.
type sessKey struct {
	audio  int
	gain   float64
	client string // requesting client (IP): a cast and an APK are separate devices, each getting its own ffmpeg for the same title so their positions do not collide
}

// AudioTrack is one audio stream of the source. Stream is the ffprobe/ffmpeg
// input stream index (the -map 0:<n> target).
type AudioTrack struct {
	Stream   int    `json:"stream"`
	Language string `json:"language,omitempty"`
	Title    string `json:"title,omitempty"`
	Codec    string `json:"codec,omitempty"`
	Channels int    `json:"channels,omitempty"`
}

// SubStream is one embedded text-subtitle stream of the source. Stream is the
// ffprobe/ffmpeg input stream index (the -map 0:<n> target); Language and Title
// come from the stream's tags; Codec is the ffprobe codec name.
type SubStream struct {
	Stream   int    `json:"stream"`
	Language string `json:"language,omitempty"`
	Title    string `json:"title,omitempty"`
	Codec    string `json:"codec,omitempty"`
}

// VideoCopy reports whether this plan delivers the video stream-copied (no
// re-encode): a keyframe segment map was built for a codec that fits the
// delivery's container. False means the re-encode path.
func (p *Plan) VideoCopy() bool { return p.delivery != Reencode }

// Delivery reports how this plan delivers the video (after buildPlan's
// fallbacks, so it can differ from the delivery the caller asked for).
func (p *Plan) Delivery() Delivery { return p.delivery }

// SegmentMIME is the Content-Type of this plan's media segments.
func (p *Plan) SegmentMIME() string {
	if p.delivery.fmp4() {
		return FMP4ContentType
	}
	return SegmentContentType
}

// segName is the on-disk name of segment n: ffmpeg's HLS muxer writes the
// re-encode plan's (runArgs' seg_%d.ts pattern), the splitter a copy plan's.
func (p *Plan) segName(n int) string {
	if p.delivery.fmp4() {
		return "seg_" + strconv.Itoa(n) + ".m4s"
	}
	return "seg_" + strconv.Itoa(n) + ".ts"
}

// SegmentCount is the number of VOD segments (at least 1 for a non-empty file).
func (p *Plan) SegmentCount() int {
	if p.segMap != nil {
		return p.segMap.Count()
	}
	if p.Duration <= 0 || p.SegmentSec <= 0 {
		return 0
	}
	return int(math.Ceil(p.Duration / p.SegmentSec))
}

// segmentStart is segment n's start time on the source timeline. In copy mode
// this is a source keyframe PTS (segMap), so the -ss input seek lands exactly on
// a keyframe and ffmpeg's copy cuts reproduce the segMap boundaries.
func (p *Plan) segmentStart(n int) float64 {
	if p.segMap != nil {
		return p.segMap.Start(n)
	}
	return float64(n) * p.SegmentSec
}

// seamless reports a plan in the format whose renditions join without a seam
// (format 3): segments are timed by what they display, a rung starts where the
// copy's segment starts showing pictures, and every rendition's audio is cut at
// the same instant (transcode.SplitSpec.AlignAudio).
func (p *Plan) seamless() bool { return p.delivery.fmp4() && p.format >= 3 && p.segMap != nil }

// cutStart is where this plan's run seeks and cuts segment n. A copy cuts on the
// keyframe itself (its leading pictures, presented before the keyframe, ride in
// the segment). A seamless rung starts at the copy segment's first displayed
// picture instead (SegMap.DisplayStart), with its IDR there, so its segment shows
// exactly what the copy's shows: a switch from the copy leaves no hole of leading
// pictures (x265: 167ms at a 4-picture CRA, the player stalled and skipped 0.9s).
func (p *Plan) cutStart(n int) float64 {
	if p.seamless() && p.delivery.encodes() {
		return p.segMap.DisplayStart(n)
	}
	return p.segmentStart(n)
}

// seekStart is where a run producing segment n first seeks its input: the
// segment's first displayed picture in the seamless format. A copy still cuts on
// the keyframe (cutStart); seeking a little earlier lands its input on the
// keyframe before, so the audio of the leading pictures' span, which belongs to
// segment n, is decoded too (seeking to the keyframe itself left a copy run's
// first segment 125ms of audio short at an open-GOP keyframe).
func (p *Plan) seekStart(n int) float64 {
	if p.seamless() {
		return p.segMap.DisplayStart(n)
	}
	return p.segmentStart(n)
}

// segmentDur is segment n's playlist EXTINF duration (the last segment carries
// only the remainder so the playlist total equals the source duration).
func (p *Plan) segmentDur(n int) float64 {
	if p.seamless() {
		return p.segMap.DisplayDur(n) // what the segment shows, the same span in every rendition
	}
	if p.segMap != nil {
		return p.segMap.Dur(n)
	}
	start := p.segmentStart(n)
	if rem := p.Duration - start; rem < p.SegmentSec {
		if rem < 0 {
			return 0
		}
		return rem
	}
	return p.SegmentSec
}

// MediaPlaylist renders the VOD media playlist. segBase is the escaped media
// URL the client fetched the playlist from (r.URL.EscapedPath(), e.g.
// "/Boat%20Story.mkv"); each segment URI is an absolute-path reference
// "<segBase>?hls=seg&n=<i>", so resolution is unambiguous for every player and
// no new URL param is required of the PWA (the server mints these).
func (p *Plan) MediaPlaylist(segBase string) string { return p.mediaPlaylist(segBase, "") }

// audioSuffix is the segment URI param that selects audioStream, "" for the
// plan's first track or one it does not have.
func (p *Plan) audioSuffix(audioStream int) string {
	if audioStream < 0 || audioStream == p.AudioStream || !p.hasAudioStream(audioStream) {
		return ""
	}
	return "&audio=" + strconv.Itoa(audioStream)
}

// MediaPlaylistAudio renders the playlist for a chosen audio stream (issue #2):
// when audioStream selects a non-default track, each segment URI carries
// "&audio=<n>" so the segment transcode maps that stream. A default/invalid
// choice yields the plain playlist (identical to MediaPlaylist).
func (p *Plan) MediaPlaylistAudio(segBase string, audioStream int, gain float64) string {
	suffix := p.audioSuffix(audioStream)
	// A boost >1 is applied as a volume filter in the segment encode; propagate it into
	// every segment URI so the segments match this playlist (like &maxh / &audio).
	if gain > 1 {
		suffix += "&gain=" + strconv.FormatFloat(gain, 'f', 3, 64)
	}
	return p.mediaPlaylist(segBase, suffix)
}

// PreviewSpan is how much of a title a preview's playlist covers. The TV ends a
// preview after five minutes of playing; this is a little more.
const PreviewSpan = 330.0

// PreviewPlaylist renders the playlist of a menu preview: the PreviewSpan of the
// title that starts at from seconds, or, with from < 0, where a preview of a title
// never played starts: five minutes in, or a fifth of the way for a shorter one.
// A whole film lists well over a thousand segments, which the TV took up to 0.2s
// to parse for a few minutes of picture, and a player given all of them opens at
// second 0 and then seeks: two encodes started, one of them for nothing.
//
// The first segment is titled "preview=<its start in seconds>": the player's own
// clock starts at 0 there.
func (p *Plan) PreviewPlaylist(segBase string, from float64) string {
	return p.PreviewPlaylistAudio(segBase, p.AudioStream, from)
}

// PreviewPlaylistAudio is PreviewPlaylist with the chosen audio track.
func (p *Plan) PreviewPlaylistAudio(segBase string, audioStream int, from float64) string {
	if from < 0 {
		from = math.Min(300, p.Duration*0.2)
	}
	count, first := p.SegmentCount(), 0
	for first+1 < count && p.segmentStart(first+1) <= from {
		first++
	}
	end := first
	for end < count && p.segmentStart(end) < from+PreviewSpan {
		end++
	}
	return p.playlistRange(segBase, p.audioSuffix(audioStream), first, end, "preview="+strconv.FormatFloat(p.segmentStart(first), 'f', 3, 64))
}

func (p *Plan) mediaPlaylist(segBase, segSuffix string) string {
	return p.playlistRange(segBase, segSuffix, 0, p.SegmentCount(), "")
}

// playlistRange renders segments first..end-1. firstTitle, when set, titles the
// first of them.
func (p *Plan) playlistRange(segBase, segSuffix string, first, end int, firstTitle string) string {
	target := int(math.Ceil(p.SegmentSec))
	if p.segMap != nil {
		// Copy-mode segments are keyframe-aligned, so lengths vary; TARGETDURATION
		// must be the longest, not SegmentSec.
		longest := 0.0
		for n := first; n < end; n++ {
			longest = math.Max(longest, p.segmentDur(n))
		}
		target = int(math.Ceil(longest))
	}
	if target < 1 {
		target = 1
	}
	// This plan is height-specific, so its segment URIs must carry the height too
	// (the segment handler re-derives the plan from the query).
	if p.MaxHeight > 0 {
		segSuffix += "&maxh=" + strconv.Itoa(p.MaxHeight)
	}
	// A copy plan is distinct (keyframe segMap, -c:v copy, its own container); the
	// segment handler re-derives the plan from the query, so it must know to
	// rebuild the SAME copy plan (matching keyframe boundaries), not the re-encode one.
	if v := p.delivery.Param(); v != "" {
		segSuffix += "&vcopy=" + v
	}
	if p.delivery.fmp4() && p.format >= 2 {
		segSuffix += "&fmt=" + strconv.Itoa(p.format)
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	if p.delivery.fmp4() {
		b.WriteString("#EXT-X-VERSION:7\n") // fMP4 segments + EXT-X-MAP need version 6+ (7 per Apple's fMP4 guidance)
	} else {
		b.WriteString("#EXT-X-VERSION:3\n")
	}
	b.WriteString("#EXT-X-TARGETDURATION:" + strconv.Itoa(target) + "\n")
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:" + strconv.Itoa(first) + "\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	if p.delivery.fmp4() {
		// The init segment (ftyp+moov) the player fetches once. Its URI carries the
		// segments' selectors: the init depends on the chosen audio track.
		b.WriteString("#EXT-X-MAP:URI=\"" + segBase + "?hls=init" + segSuffix + "\"\n")
	}
	// A seamless copy titles each segment that opens on an open-GOP keyframe
	// "open" (hls.js keeps it as frag.title): its leading pictures are predicted
	// from the segment before, so a player coming from another rendition cannot
	// decode them, and the TV only switches INTO the copy at the other segments.
	markOpen := p.seamless() && !p.delivery.encodes()
	for n := first; n < end; n++ {
		title := ""
		if n == first {
			title = firstTitle
		}
		if markOpen && p.segMap.Open(n) {
			title = "open"
		}
		b.WriteString("#EXTINF:" + strconv.FormatFloat(p.segmentDur(n), 'f', 6, 64) + "," + title + "\n")
		b.WriteString(segBase + "?hls=seg&n=" + strconv.Itoa(n) + segSuffix + "\n")
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// hasAudioStream reports whether stream is one of the plan's audio tracks.
func (p *Plan) hasAudioStream(stream int) bool {
	for _, a := range p.Audios {
		if a.Stream == stream {
			return true
		}
	}
	return false
}

// AudioStreamIn returns the audio track to play for someone who listens in one
// language: the first track that speaks reports to be in it, passing over a commentary
// or audio description while there is another; the first track of the file when none
// is, or when speaks is nil. A file lists its tracks in no order that says which is
// wanted: an Italian release puts its dub first.
func (p *Plan) AudioStreamIn(speaks func(language string) bool) int {
	spare := -1
	for _, a := range p.Audios {
		if speaks == nil || !speaks(a.Language) {
			continue
		}
		if !extraAudioRe.MatchString(a.Title) {
			return a.Stream
		}
		if spare < 0 {
			spare = a.Stream
		}
	}
	if spare >= 0 {
		return spare
	}
	return p.AudioStream
}

var extraAudioRe = regexp.MustCompile(`(?i)comment|descri|isolated|karaoke`)

// AudioStreamOrDefault returns stream if it is one of the plan's audio tracks,
// else the plan's default (first) audio stream - so a bogus ?audio= falls back
// to a working track rather than failing.
func (p *Plan) AudioStreamOrDefault(stream int) int {
	if stream >= 0 && p.hasAudioStream(stream) {
		return stream
	}
	return p.AudioStream
}

// vaapiDecodable reports whether Intel VAAPI reliably hardware-decodes this source
// video codec. Restricted to the codecs that dominate a media library and decode
// across common VAAPI hardware; anything else (av1/vc1/mpeg2/… or unknown) takes the
// software path, so an odd file never fails to play because the GPU decoder rejects it.
func vaapiDecodable(codec string) bool {
	switch strings.ToLower(codec) {
	case "h264", "hevc", "h265":
		return true
	}
	return false
}

// runArgs builds the ffmpeg argument vector for the CONTINUOUS session that
// starts at segment startSeg and runs to EOF, cutting segments into dir with
// ffmpeg's own HLS segmenter. Video is re-encoded to H.264 (yuv420p high - the
// browser-safe baseline) with an IDR forced at every segment boundary so each
// segment opens on a keyframe and is independently decodable/seekable; audio is
// re-encoded to stereo AAC. Output timestamps are made absolute
// (-output_ts_offset + -muxdelay/-muxpreload 0), so segment N carries PTS ~N*seg
// and lines up with the playlist the player fetched.
//
// A copy plan (CopyTS/CopyFMP4) takes copyArgs instead: a stream copy cannot
// force segment-boundary IDRs, so its segments follow the source keyframes and
// the splitter, not ffmpeg's HLS muxer, cuts them.
func (p *Plan) runArgs(startSeg, audioStream int, gain float64, dir string) []string {
	if p.delivery.split() {
		return p.splitArgs(startSeg, audioStream, gain, 0)
	}
	off := strconv.FormatFloat(p.segmentStart(startSeg), 'f', -1, 64)
	seg := strconv.FormatFloat(p.SegmentSec, 'f', -1, 64)
	// Hardware encode (refs #47): offload the re-encode to the detected preferred GPU H.264
	// encoder. Software libx264 pegs ~9 cores on a 1080p HEVC->720p transcode; a full VAAPI
	// pipeline (hwaccel DECODE + scale + encode, frames staying on the GPU) measured ~1 core.
	// Gated to the re-encode path (not -c:v copy) and to source codecs Intel VAAPI decodes
	// reliably (h264/hevc, which dominate a library); anything else, or no validated GPU
	// encoder, takes the libx264 fallback below. UPCAST_HLS_HWACCEL=0 forces software - a
	// safety valve for a file the GPU decoder rejects. VAAPI only for now (nvenc's scale_cuda
	// filter syntax varies by ffmpeg build). A title that crashed there also stays off it.
	vaapiNode := p.vaapiNode()
	useVAAPI := vaapiNode != ""
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	if useVAAPI {
		// Decode into VAAPI surfaces; scale + encode then keep the frame on the GPU.
		args = append(args, "-hwaccel", "vaapi", "-hwaccel_device", vaapiNode, "-hwaccel_output_format", "vaapi")
	}
	if startSeg > 0 {
		// Fast input seek to the session's first segment; the encode then runs
		// forward continuously (and gaplessly) from there.
		args = append(args, "-ss", off)
	}
	// No -readrate: the encode runs at full speed so startup, read-ahead and forward
	// seeks are instant. The forward buffer is bounded instead by consumption-gated
	// SIGSTOP/SIGCONT in the session watcher (see segmentSession.throttle), and the
	// trailing buffer by prune, so the tmpfs stays bounded without starving the player.
	args = append(args, "-i", p.Path)
	if p.HasVideo {
		args = append(args, "-map", "0:"+strconv.Itoa(p.VideoStream))
	}
	if p.HasAudio {
		args = append(args, "-map", "0:"+strconv.Itoa(audioStream))
	}
	if p.HasVideo {
		// The rendition's frame (a 16:9 box fit, never just a height cap) and VBR rate
		// control (see ladder.go): a fixed QP with no ceiling let a "lower quality" cost
		// as much as the original. IDR at each segment boundary on both paths.
		if useVAAPI {
			// GPU encode: the scaler runs on the decoded surfaces.
			args = append(args, "-vf", p.gpuScale(), "-c:v", "h264_vaapi", "-profile:v", "high")
			args = append(args, p.rateArgs(true)...)
			args = append(args, "-force_key_frames", "expr:gte(t,n_forced*"+seg+")")
		} else {
			// A downscaled stream (preview, rung) takes the cheapest preset: on the CPU
			// fallback its cost matters more than its compression, and the VBV cap
			// below bounds its bitrate either way.
			preset := "veryfast"
			if p.MaxHeight > 0 {
				preset = "ultrafast"
			}
			args = append(args, "-c:v", "libx264", "-preset", preset, "-pix_fmt", "yuv420p", "-profile:v", "high")
			args = append(args, p.rateArgs(false)...)
			if p.MaxHeight > 0 {
				// (A media library is never below 240p, so a plain scale is fine and
				// avoids any filtergraph comma-quoting.)
				args = append(args, "-vf", p.swScale())
			}
			// Force an IDR exactly at each segment boundary. Output time is 0-based
			// after the input seek, so n_forced*seg lands on every cut.
			args = append(args, "-force_key_frames", "expr:gte(t,n_forced*"+seg+")")
		}
	}
	if p.HasAudio {
		args = append(args, p.audioArgs(gain, p.rend.AudioKbps)...)
	}
	args = append(args,
		"-output_ts_offset", off,
		"-muxdelay", "0", "-muxpreload", "0",
		"-f", "hls",
		"-hls_time", seg,
		"-hls_playlist_type", "vod",
		"-hls_segment_type", "mpegts",
		// temp_file: a segment file appears (atomically renamed from .tmp) only
		// once finalized, so the watcher can treat existence as completeness.
		// independent_segments: each segment opens on an IDR (forced above).
		"-hls_flags", "temp_file+independent_segments",
		"-hls_list_size", "0",
		"-start_number", strconv.Itoa(startSeg),
		"-hls_segment_filename", filepath.Join(dir, "seg_%d.ts"),
		filepath.Join(dir, "index.m3u8"),
	)
	return args
}

// copyArgs builds a copy session's CONTINUOUS command, cut by the splitter.
// -copyts keeps the SOURCE timestamps (plus copyTimeBase), so the splitter can
// cut on the keyframe map's absolute boundaries whichever keyframe the input
// seek actually landed on (a cue-early landing is pre-roll it drops). The
// video passes through untouched; only the audio is re-encoded. Output is one
// stream on stdout: MPEG-TS for CopyTS, fragmented MP4 for CopyFMP4 - one
// fragment per keyframe with absolute decode times (+frag_discont, no edit
// list, no negative-timestamp shifting), which also makes every run write the
// same init segment. inputLimit > 0 reads only that many seconds of input (the
// init one-shot); with -copyts an OUTPUT -t would compare against the absolute
// timestamps and stop at once, so the limit is an input option.
//
// A ladder rung (EncodeFMP4) runs the same command with the video
// ENCODED instead of copied: decoded and scaled on the GPU, VBR at its rendition,
// with an IDR forced on every keyframe-map boundary. The input seek is accurate
// when transcoding, so the run starts exactly on its first boundary; -copyts keeps
// the source timeline; and the splitter cuts on the same map. So a rung's segments
// start at exactly the copy's times, on the copy's timeline, and every rung of a
// title writes one init segment whatever its start (verified byte-identical from
// two start points). NEVER pass an OUTPUT -t with -copyts: it compares against the
// absolute timestamps, and with an encode ffmpeg 7.1 segfaults on it.
func (p *Plan) splitArgs(startSeg, audioStream int, gain, inputLimit float64) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-copyts"}
	enc := p.delivery.encodes()
	scale := ""
	if enc && gpuCrashedOn(p.Path) {
		// Decoded and scaled on the CPU after a crash, but still encoded on the GPU: the
		// player may already hold this rung's init segment. The same encoder's stream
		// decodes against it (only the pixel shape's rounding and the frame timing noted
		// in the header differ); another encoder's might not.
		args = append(args, "-init_hw_device", "vaapi=up:"+p.encodeNode, "-filter_hw_device", "up")
		scale = p.swScale() + ",format=nv12,hwupload"
	} else if enc {
		args = append(args, "-hwaccel", "vaapi", "-hwaccel_device", p.encodeNode, "-hwaccel_output_format", "vaapi")
		scale = p.gpuScale()
	}
	if startSeg > 0 {
		args = append(args, "-ss", strconv.FormatFloat(p.seekStart(startSeg), 'f', -1, 64))
	}
	if inputLimit > 0 {
		args = append(args, "-t", strconv.FormatFloat(inputLimit, 'f', -1, 64))
	}
	args = append(args, "-i", p.Path, "-map", "0:"+strconv.Itoa(p.VideoStream))
	if p.HasAudio {
		args = append(args, "-map", "0:"+strconv.Itoa(audioStream))
	}
	audioKbps := targetAudioKbps
	if enc {
		codec, profile := "h264_vaapi", "high"
		if RungCodec(p.VideoCodec) == "hevc" {
			codec, profile = "hevc_vaapi", "main"
		}
		args = append(args, "-vf", scale, "-c:v", codec, "-profile:v", profile)
		args = append(args, p.rateArgs(true)...)
		args = append(args, "-force_key_frames", p.boundaryTimes(startSeg))
		audioKbps = p.rend.AudioKbps
	} else {
		args = append(args, "-c:v", "copy")
		if p.videoBSF != "" {
			args = append(args, "-bsf:v", p.videoBSF)
		}
	}
	if p.videoTag != "" {
		args = append(args, "-tag:v", p.videoTag)
	}
	if p.HasAudio {
		args = append(args, p.audioArgs(gain, audioKbps)...)
	}
	args = append(args, "-muxdelay", "0", "-muxpreload", "0",
		"-output_ts_offset", strconv.FormatFloat(copyTimeBase, 'f', -1, 64))
	if p.delivery.fmp4() {
		// One video timescale for EVERY level of a title (copy and rungs). hls.js re-bases
		// its timeline whenever a level's timescale differs from the one it started on,
		// and it re-bases from the fragment's DECODE time, which sits a reorder delay
		// before the frame's display time (83ms on an x264/x265 copy, 42ms on a VAAPI
		// rung). The copy's inherited 16000 against the rungs' 24000 therefore moved the
		// picture by a frame at every switch - a skipped or doubled frame, a flash of the
		// other scene at a cut - and the copy drifted another 83ms per round trip
		// (measured: offsets 9.917, 9.835, 9.752). 90000 holds millisecond (Matroska)
		// timestamps exactly. -map_chapters -1 keeps a chapter text track out of the init.
		args = append(args, "-f", "mp4")
		if p.format >= 2 {
			args = append(args, "-video_track_timescale", "90000", "-map_chapters", "-1")
		}
		args = append(args,
			"-movflags", "+frag_keyframe+empty_moov+default_base_moof+frag_discont+skip_trailer",
			"-use_editlist", "0", "-avoid_negative_ts", "disabled")
	} else {
		args = append(args, "-f", "mpegts")
	}
	return append(args, "pipe:1")
}

// boundaryTimes is a rung's -force_key_frames list: every segment start after
// the run's first (cutStart: the copy segment's first displayed picture in the
// seamless format), 1ms early so the frame AT the boundary (the first one at or
// after each time) is the one made an IDR.
func (p *Plan) boundaryTimes(startSeg int) string {
	var b strings.Builder
	for n := startSeg + 1; n < p.SegmentCount(); n++ {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(p.cutStart(n)-0.001, 'f', 3, 64))
	}
	if b.Len() == 0 {
		return "0" // a one-segment title: nothing to force beyond the first frame
	}
	return b.String()
}

// maxGPUShrink is the most one scale_vaapi step may shrink a frame. AMD's scaler
// (Mesa radeonsi VPE) crashes ffmpeg past 4 times: 1080 to 272 lines worked, 268
// did not, which took every 240p preview and rung of a 1080p title with it.
const maxGPUShrink = 3.9

// gpuScale is the GPU filter that fits the source frame to the rendition: one
// scale_vaapi, or a chain halving down to it when that is too far for one step. No
// size keeps the source frame (a full-resolution re-encode). format=nv12 makes the
// output 8-bit, which the H.264 encoder needs from a 10-bit source.
func (p *Plan) gpuScale() string {
	if p.MaxHeight <= 0 || p.rend.Height <= 0 {
		return "scale_vaapi=format=nv12"
	}
	step := func(k int) string {
		w := "-2"
		if p.rend.Width > 0 {
			w = strconv.Itoa(p.rend.Width * k)
		}
		return "scale_vaapi=w=" + w + ":h=" + strconv.Itoa(p.rend.Height*k) + ":format=nv12"
	}
	chain := step(1)
	for k := 1; float64(p.SrcHeight) > maxGPUShrink*float64(p.rend.Height*k) || float64(p.SrcWidth) > maxGPUShrink*float64(p.rend.Width*k) && p.rend.Width > 0; {
		k *= 2
		chain = step(k) + "," + chain
	}
	return chain
}

// gpuCrashed holds the titles (by path) whose ffmpeg was killed by a crash while
// working on the GPU. They are decoded and scaled on the CPU from then on, until
// the server restarts.
var gpuCrashed sync.Map

func gpuCrashedOn(path string) bool { _, bad := gpuCrashed.Load(path); return bad }

// crashed reports whether a process died of a crash rather than exiting: by a
// signal (ExitCode -1), or on Windows with an exception for an exit code.
func crashed(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	return ee.ExitCode() == -1 || uint32(ee.ExitCode()) >= 0xC0000000
}

// leaveGPU takes the title off the GPU after a crash there, and says so once.
func (p *Plan) leaveGPU(err error, making string) {
	if _, already := gpuCrashed.LoadOrStore(p.Path, true); !already {
		log.Infof(ns, "ffmpeg crashed on the GPU for %s (%s, making %s): %v; decoding and scaling it on the CPU from now on", filepath.Base(p.Path), p.delivery, making, err)
	}
}

// usesGPU reports whether this plan's runs decode or scale on the GPU.
func (p *Plan) usesGPU() bool {
	if gpuCrashedOn(p.Path) {
		return false
	}
	if p.delivery.split() {
		return p.delivery.encodes()
	}
	return p.vaapiNode() != ""
}

// gpuCapability is the host's encoder capability (a variable for the tests).
var gpuCapability = encoder.Cached

// vaapiNode is the render node a Reencode run uses, or "" for a CPU encode.
func (p *Plan) vaapiNode() string {
	if !p.HasVideo || os.Getenv("UPCAST_HLS_HWACCEL") == "0" || !vaapiDecodable(p.VideoCodec) || gpuCrashedOn(p.Path) {
		return ""
	}
	c := gpuCapability()
	if c.Tier != encoder.TierGPU || c.PreferredH264Encoder != "h264_vaapi" {
		return ""
	}
	return c.RenderNode
}

// swScale is the software scale filter for the rendition ("scale=1280:534").
func (p *Plan) swScale() string {
	w := "-2"
	if p.rend.Width > 0 {
		w = strconv.Itoa(p.rend.Width)
	}
	h := p.rend.Height
	if h <= 0 {
		h = p.MaxHeight
	}
	return "scale=" + w + ":" + strconv.Itoa(h)
}

// rateArgs is the rendition's VBR: a target with a peak and a VBV buffer, so the
// stream's bitrate is bounded (and a lower rung really is smaller). The software
// fallback keeps CRF for quality but caps it with the same peak and buffer.
func (p *Plan) rateArgs(vaapi bool) []string {
	k := func(v int) string { return strconv.Itoa(v) + "k" }
	r := p.rend
	if r.VideoKbps <= 0 { // no rendition (should not happen for a re-encode): keep a sane cap
		r = Rendition{VideoKbps: 4000, MaxKbps: 6000, BufKbps: 8000}
	}
	if vaapi {
		return []string{"-rc_mode", "VBR", "-b:v", k(r.VideoKbps), "-maxrate", k(r.MaxKbps), "-bufsize", k(r.BufKbps)}
	}
	return []string{"-crf", "23", "-maxrate", k(r.MaxKbps), "-bufsize", k(r.BufKbps)}
}

// audioArgs is the audio encode every delivery shares: stereo AAC, which every
// browser decodes whatever the source codec (issue #114: E-AC-3/AC-3/DTS), at
// kbps (the rendition's: trimmed on the smallest rungs).
func (p *Plan) audioArgs(gain float64, kbps int) []string {
	if kbps <= 0 {
		kbps = targetAudioKbps
	}
	// Sound the source lacks is filled with silence, once the gaps add up to 30ms. A
	// player plays audio blocks back to back whatever their timestamps, and hls.js
	// fills gaps only in MPEG-TS, so in fMP4 each one moved the sound ahead of the
	// picture for the rest of the film. A track without gaps passes unchanged.
	filter := "aresample=async=1:min_hard_comp=0.03"
	if gain > 1 {
		// Boost: apply the loudness multiplier IN the stream (no client Web Audio,
		// which drifts A/V on TVs), then a brick-wall limiter so a big boost (very
		// quiet old-movie masters need up to +18 dB) lifts dialogue without clipping
		// the loud peaks into distortion. The limiter only engages on peaks near
		// 0 dBFS, so quiet content is lifted cleanly and untouched below the limit.
		filter += ",volume=" + strconv.FormatFloat(gain, 'f', 3, 64) + ",alimiter=level=false:limit=0.98"
	}
	return append([]string{"-af", filter}, "-c:a", "aac", "-ac", "2", "-b:a", strconv.Itoa(kbps)+"k")
}

// WriteSegment produces segment n (with the plan's default audio stream) and
// writes its bytes to w. See WriteSegmentAudio.
func (p *Plan) WriteSegment(ctx context.Context, w io.Writer, n int) error {
	return p.WriteSegmentAudio(ctx, w, n, p.AudioStream, 1, "")
}

// WriteSegmentAudio produces segment n from the CONTINUOUS session for
// audioStream (issue #114) and writes its MPEG-TS bytes to w. It ensures a
// session that reaches n is running - starting or restarting one when a seek
// lands outside the running encode's forward window - waits for that segment to
// be finalized on disk, and copies it out. audioStream is a probe input index
// of one of p.Audios; callers pass AudioStreamOrDefault so a bogus choice is
// clamped.
//
// It returns an error only when the segment cannot be produced (ffmpeg failed
// to start, the encode ended before reaching n, the wait timed out, or the
// request was cancelled). The bytes are buffered whole before writing, so a
// caller that has already committed a 200 status still gets either the complete
// segment or a clean truncation the player refetches.
func (p *Plan) WriteSegmentAudio(ctx context.Context, w io.Writer, n, audioStream int, gain float64, client string) error {
	if n < 0 || n >= p.SegmentCount() {
		return fmt.Errorf("localhls: segment %d out of range (0..%d)", n, p.SegmentCount()-1)
	}
	sess, err := p.sessionFor(audioStream, gain, client, n)
	if err != nil {
		return err
	}
	data, err := sess.await(ctx, n)
	if err != nil && sess.gpu && crashed(err) && ctx.Err() == nil {
		// ffmpeg crashed working on the GPU (a driver fault, which another try there
		// repeats): make the segment again on the CPU, and keep the title off the GPU.
		p.leaveGPU(err, "segment "+strconv.Itoa(n))
		if sess, err = p.sessionFor(audioStream, gain, client, n); err == nil {
			data, err = sess.await(ctx, n)
		}
	}
	if err != nil {
		return fmt.Errorf("localhls: segment %d (audio %d): %w", n, audioStream, err)
	}
	_, err = w.Write(data)
	return err
}

// sessionFor returns a running session for audioStream that will produce
// segment n, starting a fresh one (and retiring the previous) when no running
// session reaches n - the first request, or a seek beyond the running encode's
// forward window. Serialized by p.segMu.
func (p *Plan) sessionFor(audioStream int, gain float64, client string, n int) (*segmentSession, error) {
	p.segMu.Lock()
	defer p.segMu.Unlock()
	if p.sessions == nil {
		p.sessions = map[sessKey]*segmentSession{}
	}
	key := sessKey{audio: audioStream, gain: gain, client: client}
	if s := p.sessions[key]; s != nil {
		if s.serves(n) {
			s.touch() // under segMu, so the idle reaper cannot take a session just handed out
			return s, nil
		}
		s.stop()
		p.retire(s)
	}
	s, err := p.startSessionLocked(audioStream, gain, client, n)
	if err != nil {
		return nil, err
	}
	p.sessions[key] = s
	return s, nil
}

// startSessionLocked launches a continuous ffmpeg from segment startSeg into a
// fresh temp dir. p.segMu is held.
func (p *Plan) startSessionLocked(audioStream int, gain float64, client string, startSeg int) (*segmentSession, error) {
	if p.workRoot != "" && lowSpace(p.workRoot) {
		// The filesystem filled up under a live plan: start new sessions where there is
		// room (a session already running keeps its dir until it is replaced).
		if parent := pickWorkParent(); parent != filepath.Dir(p.workRoot) {
			log.Infof(ns, "work dir %s is nearly full, moving new segments to %s", filepath.Dir(p.workRoot), parent)
			p.oldRoots = append(p.oldRoots, p.workRoot)
			p.workRoot = ""
		}
	}
	if p.workRoot == "" {
		root, err := os.MkdirTemp(pickWorkParent(), ownRootPrefix)
		if err != nil {
			return nil, fmt.Errorf("localhls: session workdir: %w", err)
		}
		p.workRoot = root
	}
	dir, err := os.MkdirTemp(p.workRoot, fmt.Sprintf("a%d-n%d-", audioStream, startSeg))
	if err != nil && os.IsNotExist(err) {
		// The work root vanished under a live plan (a /tmp cleaner, or another server
		// instance's orphan sweep): start a fresh one rather than fail every session.
		if root, rerr := os.MkdirTemp(pickWorkParent(), ownRootPrefix); rerr == nil {
			p.workRoot = root
			dir, err = os.MkdirTemp(p.workRoot, fmt.Sprintf("a%d-n%d-", audioStream, startSeg))
		}
	}
	if err != nil {
		return nil, fmt.Errorf("localhls: session dir: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	gpu := p.usesGPU()
	args := p.runArgs(startSeg, audioStream, gain, dir)
	cmd := exec.CommandContext(ctx, FFmpegPath, args...)
	stderr := &strings.Builder{}
	cmd.Stderr = stderr
	// A copy session streams to stdout for the splitter; a re-encode session's
	// ffmpeg writes its own segment files.
	var stdout io.ReadCloser
	if p.delivery != Reencode {
		if stdout, err = cmd.StdoutPipe(); err != nil {
			cancel()
			os.RemoveAll(dir)
			return nil, fmt.Errorf("localhls: session stdout: %w", err)
		}
	}
	log.Debugf(ns, "session audio %d from seg %d (%s): ffmpeg %s", audioStream, startSeg, p.delivery, strings.Join(args, " "))
	if err := cmd.Start(); err != nil {
		cancel()
		os.RemoveAll(dir)
		return nil, fmt.Errorf("localhls: start session: %w", err)
	}
	keep := segsFor(pruneKeepBehind, p.SegmentSec, 1)
	fwdCap := segsFor(forwardBufferAhead, p.SegmentSec, 2)
	fwdResume := segsFor(forwardResumeAhead, p.SegmentSec, 1)
	if fwdResume >= fwdCap {
		fwdResume = fwdCap - 1
	}
	s := &segmentSession{dir: dir, name: p.segName, startSeg: startSeg, keepBehind: keep, fwdCap: fwdCap, fwdResume: fwdResume, ready: startSeg, served: startSeg, floor: startSeg, lastUse: time.Now(), ctx: ctx, cancel: cancel, proc: cmd.Process, stderr: stderr, gpu: gpu}
	procDone := make(chan error, 1)
	if stdout != nil {
		go p.splitSession(s, cmd, stdout, startSeg, audioStream, procDone)
	} else {
		go func() { procDone <- cmd.Wait() }()
	}
	go s.watch(cmd, procDone)
	return s, nil
}

// splitSession is a copy session's producer: it cuts ffmpeg's continuous stdout
// into the keyframe map's segments, reaps ffmpeg, and finalizes the tail
// segment only when the run ended cleanly (a killed run leaves a truncated tail
// that must never be served). A CopyFMP4 run's init segment is cached on the
// plan as the stream hands it over.
func (p *Plan) splitSession(s *segmentSession, cmd *exec.Cmd, stdout io.Reader, startSeg, audioStream int, done chan<- error) {
	last := p.SegmentCount() - 1
	spec := transcode.SplitSpec{
		Dir:      s.dir,
		Name:     p.segName,
		FirstIdx: startSeg,
		StartAt:  p.cutStart(startSeg) + copyTimeBase,
		LastIdx:  -1,
		EndAt: func(i int) float64 {
			if i >= last {
				return math.Inf(1) // the last segment ends at EOF
			}
			return p.cutStart(i+1) + copyTimeBase
		},
		// Every rendition cuts its audio where the segment starts showing pictures,
		// not where its own keyframe sits in decode order (a reorder delay earlier, a
		// different one in the copy and in a rung): the copy's audio used to end 43ms
		// before a rung's began, a hole the player stalled on and skipped 0.9s.
		AlignAudio: p.seamless() && p.HasAudio,
	}
	if p.delivery.encodes() {
		// A rung's boundary IDR is forced exactly on the boundary frame, but its encoder
		// also places GOP keyframes of its own: a tight tolerance keeps one that falls a
		// frame (~40ms) before a boundary from being taken for the cut.
		spec.Tol = 0.012
	}
	var (
		tail     int
		splitErr error
	)
	if p.delivery.fmp4() {
		tail, splitErr = transcode.SplitFMP4(stdout, spec, func(init []byte) { p.storeInit(audioStream, init) })
	} else {
		tail, splitErr = transcode.SplitTS(stdout, spec)
	}
	if splitErr != nil {
		// The splitter stopped reading (a write or parse failure): kill ffmpeg so it
		// cannot block forever on the full pipe, and drain what it already wrote. The
		// fault is kept first, since the kill makes the exit look like a cancel.
		s.mu.Lock()
		s.fault = splitErr
		s.mu.Unlock()
		s.kill()
		io.Copy(io.Discard, stdout) //nolint:errcheck
	}
	err := cmd.Wait()
	if err == nil && splitErr == nil && tail >= 0 {
		transcode.FinalizeSegment(s.dir, p.segName(tail)) //nolint:errcheck
	} else if tail >= 0 {
		os.Remove(filepath.Join(s.dir, p.segName(tail)+".part"))
	}
	if err == nil {
		err = splitErr
	}
	done <- err
}

// InitSegment returns a CopyFMP4 plan's init segment (ftyp+moov) for the
// sessions of audioStream: the #EXT-X-MAP the player fetches once. Every run
// of the plan writes the same bytes (no edit list; the timing lives in each
// fragment's tfdt), so it is cached from whichever run produced it first. The
// player asks for it BEFORE its first segment, when no session may exist yet,
// so a cache miss is filled by a one-shot run over the first second of input.
func (p *Plan) InitSegment(ctx context.Context, audioStream int) ([]byte, error) {
	if !p.delivery.fmp4() {
		return nil, errors.New("localhls: not an fMP4 plan (no init segment)")
	}
	if b := p.cachedInit(audioStream); b != nil {
		return b, nil
	}
	run, cancel := context.WithTimeout(ctx, initTimeout)
	defer cancel()
	gpu := p.usesGPU()
	args := p.splitArgs(0, audioStream, 1, 1)
	cmd := exec.CommandContext(run, FFmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("localhls: init stdout: %w", err)
	}
	log.Debugf(ns, "init segment audio %d: ffmpeg %s", audioStream, strings.Join(args, " "))
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("localhls: start init run: %w", err)
	}
	init, rerr := transcode.ReadFMP4Init(stdout)
	// The header is all we need: stop the run, then reap it.
	cancel()
	io.Copy(io.Discard, stdout) //nolint:errcheck
	werr := cmd.Wait()
	if rerr != nil && gpu && crashed(werr) && ctx.Err() == nil {
		p.leaveGPU(werr, "the init segment")
		return p.InitSegment(ctx, audioStream)
	}
	if rerr != nil {
		return nil, fmt.Errorf("localhls: init segment: %w (%s)", rerr, strings.TrimSpace(stderr.String()))
	}
	p.storeInit(audioStream, init)
	return p.cachedInit(audioStream), nil
}

// storeInit caches the first init segment seen for audioStream. A later run's
// init must be byte-identical (the player keeps the first one it fetched), so a
// mismatch is logged loudly: it would mean the muxer settings stopped making
// run-independent headers.
func (p *Plan) storeInit(audioStream int, b []byte) {
	p.segMu.Lock()
	defer p.segMu.Unlock()
	if p.inits == nil {
		p.inits = map[int][]byte{}
	}
	if old, ok := p.inits[audioStream]; ok {
		if !bytes.Equal(old, b) {
			log.Infof(ns, "WARNING fmp4 init segment differs between runs for %s (audio %d: %d vs %d bytes); players keep the first", p.Path, audioStream, len(old), len(b))
		}
		return
	}
	p.inits[audioStream] = append([]byte(nil), b...)
}

func (p *Plan) cachedInit(audioStream int) []byte {
	p.segMu.Lock()
	defer p.segMu.Unlock()
	return p.inits[audioStream]
}

// retire removes a replaced session's temp dir after a grace period, so any
// in-flight read (which copies the file into memory in microseconds) finishes
// first. The caller has already stopped the session's ffmpeg.
func (p *Plan) retire(s *segmentSession) {
	dir := s.dir
	time.AfterFunc(retireGrace, func() { os.RemoveAll(dir) })
}

// reapIdle stops this plan's sessions that have served no request for idle (see
// sessionIdleTTL), keeping the plan itself (probe, keyframe map, fMP4 init) cached
// for the next play. Returns how many sessions it stopped.
func (p *Plan) reapIdle(now time.Time, idle time.Duration) int {
	p.segMu.Lock()
	defer p.segMu.Unlock()
	n := 0
	for k, s := range p.sessions {
		if s.idleFor(now) >= idle {
			s.stop()
			p.retire(s)
			delete(p.sessions, k)
			n++
		}
	}
	return n
}

// Close tears down every running session and removes the plan's temp tree. The
// Transcoder calls it when the plan is evicted or on server shutdown; a plan built
// standalone (a test) should defer it. It SIGKILLs each ffmpeg SYNCHRONOUSLY (kill,
// not just a ctx-cancel) so a shutdown's os.Exit cannot race the async signal and
// orphan the encode - which, once the throttle has SIGSTOP'd it, would never exit.
func (p *Plan) Close() {
	p.segMu.Lock()
	killed := p.sessions
	for _, s := range killed {
		s.kill()
	}
	p.sessions = nil
	roots := append(p.oldRoots, p.workRoot)
	p.workRoot, p.oldRoots = "", nil
	p.segMu.Unlock()
	// Wait for the killed runs to be reaped before removing their dirs. Kill
	// is asynchronous, and on Windows a file ffmpeg still holds open cannot be
	// deleted, so an immediate RemoveAll silently left the work root behind.
	deadline := time.Now().Add(closeReapWait)
	for _, s := range killed {
		for !s.exited() && time.Now().Before(deadline) {
			time.Sleep(pollInterval)
		}
	}
	for _, root := range roots {
		if root != "" {
			os.RemoveAll(root)
		}
	}
}

// segmentSession is one continuous ffmpeg run: it produces the sequential
// segment files name(startSeg), name(startSeg+1), … into dir (written by
// ffmpeg's HLS muxer, or by the splitter for a copy run), running forward to
// EOF. ready is the exclusive upper bound of the contiguous finalized-on-disk
// range [startSeg, ready); done is set when the run has exited.
type segmentSession struct {
	dir        string
	name       func(n int) string // on-disk name of segment n (the plan's segName)
	startSeg   int
	keepBehind int // segments to retain behind the playhead before pruning
	fwdCap     int // pause the encode once it is this many segments ahead of the playhead
	fwdResume  int // resume the encode once the lead falls back to this many segments
	ctx        context.Context
	cancel     context.CancelFunc
	proc       *os.Process // the ffmpeg process, for a synchronous SIGKILL on shutdown
	stderr     *strings.Builder
	gpu        bool // decodes or scales on the GPU

	mu       sync.Mutex
	ready    int
	served   int       // highest segment a request has asked for (the playhead)
	floor    int       // lowest segment still on disk; below it the files are pruned
	paused   bool      // whether the encode is currently SIGSTOP'd (forward buffer full)
	lastUse  time.Time // last time a request was handed this session or finished reading it
	inflight int       // requests currently waiting on / reading a segment
	done     bool
	err      error
	fault    error // why the splitter gave up (a write failed: the disk is full), not a cancel
}

// touch records that a request is using the session now (see sessionIdleTTL).
func (s *segmentSession) touch() {
	s.mu.Lock()
	s.lastUse = time.Now()
	s.mu.Unlock()
}

// idleFor is how long the session has gone without a request as of now; zero while
// a request is still waiting on or reading a segment.
func (s *segmentSession) idleFor(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight > 0 {
		return 0
	}
	return now.Sub(s.lastUse)
}

// serves reports whether this session already covers segment n or will reach it
// soon enough to wait for (rather than restart the encode at n). A backward
// target, a target past a finished-short encode, or one more than sessionLead
// beyond the finalized frontier is not served.
func (s *segmentSession) serves(n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case n < s.floor:
		return false
	case n < s.ready:
		return true
	case s.done:
		return false
	default:
		return n <= s.ready+sessionLead
	}
}

// stop cancels the session's ffmpeg (async: os/exec's watcher sends the signal).
// Used for a seek restart, where the server keeps running and reaps it normally.
func (s *segmentSession) stop() { s.cancel() }

// kill terminates the session's ffmpeg SYNCHRONOUSLY with SIGKILL (in addition to
// cancelling the context) for the shutdown path: a plain ctx-cancel relies on os/
// exec's async watcher goroutine to send the signal, which loses the race with the
// server's os.Exit and leaves the ffmpeg orphaned - and a throttle-paused (SIGSTOP'd)
// orphan never reaches EOF to exit, so it would linger indefinitely. A direct Kill()
// is delivered before we return. SIGKILL terminates a stopped process, so the paused
// case needs no SIGCONT first. os.Process.Kill is cross-platform (TerminateProcess on
// Windows), so no build guard is needed.
func (s *segmentSession) kill() {
	s.cancel()
	if s.proc != nil {
		_ = s.proc.Kill()
	}
}

// closeReapWait bounds how long Plan.Close waits for killed runs to exit.
const closeReapWait = 5 * time.Second

// exited reports whether the run has been reaped (watch has called finish).
func (s *segmentSession) exited() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

// await blocks until segment n is finalized on disk (returning its bytes), the
// encode ends without reaching it, the deadline passes, or ctx is done.
func (s *segmentSession) await(ctx context.Context, n int) ([]byte, error) {
	deadline := time.Now().Add(segmentWait)
	s.mu.Lock()
	if n > s.served {
		s.served = n // advance the playhead so prune keeps a window behind it
	}
	s.inflight++
	s.lastUse = time.Now()
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inflight--
		s.lastUse = time.Now()
		s.mu.Unlock()
	}()
	for {
		s.mu.Lock()
		have := n < s.ready
		done := s.done
		serr := s.err
		s.mu.Unlock()
		if have {
			return os.ReadFile(filepath.Join(s.dir, s.name(n)))
		}
		if done {
			// The encode ended (EOF or killed). The final segment is finalized
			// on exit, so try the file once before giving up.
			if b, err := os.ReadFile(filepath.Join(s.dir, s.name(n))); err == nil {
				return b, nil
			}
			if serr != nil {
				return nil, fmt.Errorf("encode ended before segment %d: %w (%s)", n, serr, strings.TrimSpace(s.stderr.String()))
			}
			return nil, fmt.Errorf("encode ended before segment %d", n)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for segment %d", n)
		}
		time.Sleep(pollInterval)
	}
}

// watch advances ready as segments finalize and records the run's exit.
// procDone carries the producer's result once ffmpeg is reaped (and, for a
// copy run, the split tail finalized), so the last scan sees every segment.
func (s *segmentSession) watch(cmd *exec.Cmd, procDone <-chan error) {
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		select {
		case err := <-procDone:
			s.scan()
			s.prune()
			s.finish(err)
			return
		case <-t.C:
			s.scan()
			s.prune()
			s.throttle(cmd)
		}
	}
}

// scan advances ready over every newly finalized segment file (existence ⇒
// finalized, per the temp_file flag).
func (s *segmentSession) scan() {
	s.mu.Lock()
	n := s.ready
	s.mu.Unlock()
	for fileExists(filepath.Join(s.dir, s.name(n))) {
		n++
	}
	s.mu.Lock()
	if n > s.ready {
		s.ready = n
	}
	s.mu.Unlock()
}

// prune deletes finalized segments more than keepBehind behind the last-served
// segment (the playhead), bounding the trailing on-disk buffer. A back-seek below
// the new floor is not served from disk (serves reports false) and restarts the
// encode there, the same path a forward seek beyond the window already takes.
func (s *segmentSession) prune() {
	s.mu.Lock()
	newFloor := s.served - s.keepBehind
	if newFloor < s.startSeg {
		newFloor = s.startSeg
	}
	old := s.floor
	if newFloor > s.floor {
		s.floor = newFloor
	}
	s.mu.Unlock()
	for i := old; i < newFloor; i++ {
		os.Remove(filepath.Join(s.dir, s.name(i)))
	}
}

// throttle pauses or resumes the encode to keep the forward buffer bounded WITHOUT
// throttling below playback speed. The encode runs at full ffmpeg speed until it is
// fwdCap segments ahead of the playhead (the highest segment a request has asked
// for), then SIGSTOPs; it SIGCONTs once the playhead advances and the lead falls
// back to fwdResume. This replaces the old -readrate wall-clock pacing, which bounded
// the tmpfs but starved the player (a forward skip waited tens of seconds for the
// ~1.2x crawl to reach the target). An idle or abandoned session (served stops
// advancing) settles paused holding only ~fwdCap segments; a seek that jumps served
// forward makes the lead negative, so the encode resumes and produces the target at
// full speed. No-op on Windows (Signal(0) / guarded), where the encode is unbounded
// as it was before -readrate; the deployed server is Linux.
func (s *segmentSession) throttle(cmd *exec.Cmd) {
	s.mu.Lock()
	newPaused, changed := throttleDecision(s.paused, s.ready-s.served, s.fwdCap, s.fwdResume)
	if changed {
		s.paused = newPaused
	}
	s.mu.Unlock()
	if !changed || cmd.Process == nil || runtime.GOOS == "windows" {
		return
	}
	if newPaused {
		_ = cmd.Process.Signal(stopSignal)
	} else {
		_ = cmd.Process.Signal(contSignal)
	}
}

// throttleDecision decides whether the encode should flip its pause state given how
// many finalized segments sit ahead of the playhead (lead = ready-served). It pauses
// once the lead reaches fwdCap and resumes once it falls back to fwdResume; the
// hysteresis band (fwdResume < fwdCap) keeps the encode from toggling every poll.
// changed is false when the state is unchanged.
func throttleDecision(paused bool, lead, fwdCap, fwdResume int) (newPaused, changed bool) {
	switch {
	case !paused && lead >= fwdCap:
		return true, true
	case paused && lead <= fwdResume:
		return false, true
	default:
		return paused, false
	}
}

// segsFor converts a duration window into a segment count at the plan's segment
// length, clamped to at least min. Copy-mode segments vary in length, so this is
// approximate; the windows it sizes (forward buffer, trailing prune) tolerate that.
func segsFor(window time.Duration, segmentSec float64, min int) int {
	if segmentSec <= 0 {
		return min
	}
	n := int(math.Ceil(window.Seconds() / segmentSec))
	if n < min {
		n = min
	}
	return n
}

// finish records the encode's exit. A cancel (seek restart / Close) is expected
// and not recorded as an error.
func (s *segmentSession) finish(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	switch {
	case s.fault != nil:
		s.err = s.fault
	case err != nil && s.ctx.Err() == nil:
		s.err = err
	}
	if s.err != nil {
		log.Infof(ns, "session %s (from segment %d) failed at segment %d: %v", filepath.Base(s.dir), s.startSeg, s.ready, s.err)
	}
}

// fileExists reports whether path exists (a finalized segment file).
func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }

// SubtitleVTT extracts embedded subtitle stream `stream` (which must be one of
// p.Subs - the probe input index) and returns it as WebVTT (issue #113). ffmpeg
// converts the source format (subrip/ass/mov_text/…) to WebVTT via -f webvtt.
// A subtitle stream is tiny, so it is buffered whole: the caller gets clean
// success/error semantics (a real HTTP status) rather than a half-written body.
func (p *Plan) SubtitleVTT(ctx context.Context, stream int) ([]byte, error) {
	if !p.hasSub(stream) {
		return nil, fmt.Errorf("localhls: stream %d is not an extractable subtitle track", stream)
	}
	ctx, cancel := context.WithTimeout(ctx, segTimeout)
	defer cancel()
	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin",
		"-i", p.Path,
		"-map", "0:" + strconv.Itoa(stream),
		"-f", "webvtt", "pipe:1",
	}
	var out, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, FFmpegPath, args...)
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	log.Debugf(ns, "subtitle %d: ffmpeg %s", stream, strings.Join(args, " "))
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("localhls: subtitle %d: %w: %s", stream, err, strings.TrimSpace(stderr.String()))
	}
	return out.Bytes(), nil
}

// hasSub reports whether stream is one of the plan's extractable subtitle tracks.
func (p *Plan) hasSub(stream int) bool {
	for _, s := range p.Subs {
		if s.Stream == stream {
			return true
		}
	}
	return false
}

// Transcoder caches Plans by path so the initial playlist request and the
// segment requests that follow share one probe. Media files are immutable, so
// a path key is stable; entries expire and the cache is bounded.
type Transcoder struct {
	mu    sync.Mutex
	cache map[string]planEntry
	seg   float64
}

type planEntry struct {
	plan *Plan
	at   time.Time
}

// localhlsRootPrefix is the common prefix of every localhls work root; a root's
// full name is <prefix>p<pid>-<random>, so the GC can tell THIS server's roots
// (never swept here) from a dead prior incarnation's (the ones that piled up).
const localhlsRootPrefix = "upcast-localhls-"

// ownRootPrefix is this process's work-root prefix (localhlsRootPrefix + p<pid>-).
var ownRootPrefix = fmt.Sprintf("%sp%d-", localhlsRootPrefix, os.Getpid())

// NewTranscoder creates a Transcoder with the default segment length and starts
// the work-root garbage collector. A restart/kill never runs Close, so a prior
// incarnation's roots (each parking a whole transcode on the tmpfs) are orphaned
// - they accumulated until /tmp filled and in-flight segment writes began
// failing with ENOSPC, freezing playback with no recovery. The GC sweeps those
// orphans (on startup and periodically) and evicts idle plans promptly.
func NewTranscoder() *Transcoder {
	t := &Transcoder{cache: map[string]planEntry{}, seg: DefaultSegmentSeconds}
	register(t)
	go func() {
		SweepOrphans() // reclaim roots orphaned by a prior (killed) server
		t.gcLoop()
	}()
	return t
}

// Live Transcoders register here so the server can StopAll on shutdown, mirroring
// internal/media/transcode. A restart SIGTERMs the server, and without this every
// localhls ffmpeg session is reparented (orphaned) - and a throttle-paused (SIGSTOP'd)
// one never reaches EOF to exit, so stopped orphans would pile up across restarts.
var (
	regMu   sync.Mutex
	regLive = map[*Transcoder]struct{}{}
)

func register(t *Transcoder)   { regMu.Lock(); regLive[t] = struct{}{}; regMu.Unlock() }
func deregister(t *Transcoder) { regMu.Lock(); delete(regLive, t); regMu.Unlock() }

// StopAll closes every live Transcoder, synchronously SIGKILLing its ffmpeg sessions
// and removing their work roots. The server calls it on shutdown so a restart never
// orphans a localhls encode (see Plan.Close / segmentSession.kill). Mirrors
// transcode.StopAll, which the shutdown path already calls for the cast pipeline.
func StopAll() {
	regMu.Lock()
	ts := make([]*Transcoder, 0, len(regLive))
	for t := range regLive {
		ts = append(ts, t)
	}
	regMu.Unlock()
	for _, t := range ts {
		t.Close()
	}
}

// Close cancels and SIGKILLs every cached plan's ffmpeg sessions and removes their
// work roots, then deregisters. The Transcoder can still build fresh plans after
// (its cache is reset), but the server calls Close only via StopAll at shutdown.
func (t *Transcoder) Close() {
	t.mu.Lock()
	plans := make([]*Plan, 0, len(t.cache))
	for _, e := range t.cache {
		plans = append(plans, e.plan)
	}
	t.cache = map[string]planEntry{}
	t.mu.Unlock()
	for _, p := range plans {
		p.Close()
	}
	deregister(t)
}

// gcLoop periodically stops idle sessions, evicts idle plans (freeing their work
// roots) and sweeps roots left by dead incarnations. Runs for the process lifetime.
func (t *Transcoder) gcLoop() {
	tick := time.NewTicker(gcInterval)
	reap := time.NewTicker(sessionReapInterval)
	defer tick.Stop()
	defer reap.Stop()
	for {
		select {
		case <-reap.C:
			t.reapIdleSessions(time.Now())
		case <-tick.C:
			t.evictIdle()
			SweepOrphans()
		}
	}
}

// reapIdleSessions stops every cached plan's sessions that have gone
// sessionIdleTTL without a request (abandoned previews, finished titles, long
// pauses), so their ffmpeg processes do not sit parked until the plan idles out.
func (t *Transcoder) reapIdleSessions(now time.Time) {
	t.mu.Lock()
	plans := make([]*Plan, 0, len(t.cache))
	for _, e := range t.cache {
		plans = append(plans, e.plan)
	}
	t.mu.Unlock()
	for _, p := range plans {
		if n := p.reapIdle(now, sessionIdleTTL); n > 0 {
			log.Debugf(ns, "stopped %d idle session(s) of %s (maxh %d, %s)", n, filepath.Base(p.Path), p.MaxHeight, p.delivery)
		}
	}
}

// evictIdle closes and drops every plan whose last access is older than
// planIdleTTL, reclaiming its on-tmpfs transcode minutes after playback stops
// rather than on the next PlanFor (which may never come). During playback
// PlanFor runs for every segment and touches the entry, so an actively playing
// plan never idles out.
func (t *Transcoder) evictIdle() {
	now := time.Now()
	var evicted []*Plan
	t.mu.Lock()
	for k, e := range t.cache {
		if now.Sub(e.at) >= planIdleTTL {
			evicted = append(evicted, e.plan)
			delete(t.cache, k)
		}
	}
	t.mu.Unlock()
	for _, p := range evicted {
		p.Close()
	}
}

// SweepOrphans removes localhls work roots left behind by OTHER server
// incarnations (a restart/kill skips Close). This process's own roots (the pid
// tag) are left to the plan cache's eviction/Close; a foreign root is removed
// only once nothing has written into it for orphanIdle, so a still-running
// sibling's active root (its session dirs' mtimes stay fresh) is never deleted.
func SweepOrphans() {
	for _, parent := range workParents() {
		sweepOrphansIn(parent, ownRootPrefix, orphanIdle, time.Now())
	}
}

func sweepOrphansIn(tmp, ownPrefix string, idle time.Duration, now time.Time) {
	ents, err := os.ReadDir(tmp)
	if err != nil {
		return
	}
	cutoff := now.Add(-idle)
	for _, e := range ents {
		name := e.Name()
		if !e.IsDir() || !strings.HasPrefix(name, localhlsRootPrefix) {
			continue
		}
		if ownPrefix != "" && strings.HasPrefix(name, ownPrefix) {
			continue // this server's own root - managed by the plan cache
		}
		dir := filepath.Join(tmp, name)
		if newestModTime(dir).After(cutoff) {
			continue // a live sibling is still writing here
		}
		if err := os.RemoveAll(dir); err == nil {
			log.Debugf(ns, "gc: swept orphaned localhls work root %s", dir)
		}
	}
}

// newestModTime is the most recent mtime of dir or any of its immediate children
// (the per-session subdirs). A running session renames finalized segments into a
// child dir, bumping that child's mtime, so a fresh result means "still active"
// without walking every segment file.
func newestModTime(dir string) time.Time {
	newest := time.Time{}
	if fi, err := os.Stat(dir); err == nil {
		newest = fi.ModTime()
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return newest
	}
	for _, e := range ents {
		if info, err := e.Info(); err == nil {
			if m := info.ModTime(); m.After(newest) {
				newest = m
			}
		}
	}
	return newest
}

// FormatVersion is the media-format version a playlist mints into its fMP4
// segment and init URIs (&fmt=). 1 (no &fmt): each level keeps its inherited video
// timescale. 2: one video timescale (90000) for every level. 3: seamless switches
// (seamless): segments timed by what they display, rungs starting on the copy
// segment's first picture, audio cut at the same instant in every rendition, and
// open-GOP copy segments titled "open".
const FormatVersion = "3"

// formatNumber parses a request's &fmt= ("" = 1, before the marker existed); an
// unknown value gets the current format.
func formatNumber(format string) int {
	if format == "" {
		return 1
	}
	if n, err := strconv.Atoi(format); err == nil && n >= 1 && n <= currentFormat {
		return n
	}
	return currentFormat
}

var currentFormat, _ = strconv.Atoi(FormatVersion)

// PlanFor returns the (cached) Plan for path in the current media format,
// probing the file on a cache miss to find the duration and the first
// video/audio streams.
func (t *Transcoder) PlanFor(path string, maxHeight int, delivery Delivery) (*Plan, error) {
	return t.PlanForFormat(path, maxHeight, delivery, FormatVersion)
}

// PlanForFormat is PlanFor for a segment or init request, which names the format
// its playlist was minted in (&fmt=, "" before version 2): an fMP4 request from an
// older playlist gets the legacy plan, byte-compatible with the init that player
// already holds, so upgrading the server mid-stream changes nothing under it.
func (t *Transcoder) PlanForFormat(path string, maxHeight int, delivery Delivery, format string) (*Plan, error) {
	fmtN := currentFormat
	if delivery.fmp4() {
		fmtN = formatNumber(format)
	}
	// Cache per (path, maxHeight, delivery): a 240p preview, the full-res
	// re-encode player, and each copy stream are distinct plans with their own
	// ffmpeg sessions (and, for copy, a keyframe segMap), never sharing one.
	key := path
	if maxHeight > 0 {
		key = path + "\x00h" + strconv.Itoa(maxHeight)
	}
	switch delivery {
	case CopyTS:
		key += "\x00c"
	case CopyFMP4:
		key += "\x00f"
	case EncodeFMP4:
		key += "\x00g"
	}
	if fmtN != currentFormat {
		key += "\x00F" + strconv.Itoa(fmtN)
	}
	t.mu.Lock()
	if e, ok := t.cache[key]; ok && time.Since(e.at) < planIdleTTL {
		e.at = time.Now() // touch: keep an in-use plan alive (idle-based TTL)
		t.cache[key] = e
		t.mu.Unlock()
		return e.plan, nil
	}
	t.mu.Unlock()

	plan, err := buildPlan(path, t.seg, maxHeight, delivery)
	if err != nil {
		return nil, err
	}
	plan.format = fmtN
	t.mu.Lock()
	// Another request may have cached key while we probed; use theirs and drop
	// our freshly-built plan (it has started no sessions, so nothing to close).
	if e, ok := t.cache[key]; ok && time.Since(e.at) < planIdleTTL {
		e.at = time.Now() // touch (idle-based TTL)
		t.cache[key] = e
		t.mu.Unlock()
		return e.plan, nil
	}
	var evicted []*Plan
	if old, ok := t.cache[key]; ok { // replacing an expired entry
		evicted = append(evicted, old.plan)
	}
	if len(t.cache) >= maxPlans {
		evicted = append(evicted, t.pruneLocked()...)
	}
	t.cache[key] = planEntry{plan: plan, at: time.Now()}
	t.mu.Unlock()
	// Close evicted plans OUTSIDE the lock - Close cancels their ffmpeg and
	// removes temp dirs (disk I/O), which must not block the cache mutex.
	for _, p := range evicted {
		p.Close()
	}
	return plan, nil
}

// pruneLocked drops expired entries, then - if still at capacity - the oldest,
// returning the evicted plans for the caller to Close after releasing t.mu.
func (t *Transcoder) pruneLocked() []*Plan {
	var evicted []*Plan
	oldestKey, oldest := "", time.Now()
	for k, e := range t.cache {
		if time.Since(e.at) >= planIdleTTL {
			evicted = append(evicted, e.plan)
			delete(t.cache, k)
			continue
		}
		if e.at.Before(oldest) {
			oldest, oldestKey = e.at, k
		}
	}
	if len(t.cache) >= maxPlans && oldestKey != "" {
		evicted = append(evicted, t.cache[oldestKey].plan)
		delete(t.cache, oldestKey)
	}
	return evicted
}

// buildPlan probes path and selects the first video stream (ignoring cover-art
// attachments) and the first audio stream.
func buildPlan(path string, seg float64, maxHeight int, delivery Delivery) (*Plan, error) {
	res, err := probe.ProbeMedia(path, false)
	if err != nil {
		return nil, fmt.Errorf("localhls: probe %s: %w", path, err)
	}
	dur := res.Format.DurationFloat()
	if dur <= 0 {
		return nil, fmt.Errorf("localhls: %s has no usable duration", path)
	}
	if seg <= 0 {
		seg = DefaultSegmentSeconds
	}
	plan := &Plan{Path: path, Duration: dur, SegmentSec: seg, MaxHeight: maxHeight, VideoStream: -1, AudioStream: -1, format: currentFormat}
	var videoBps, audioBps int64
	for i := range res.Streams {
		s := &res.Streams[i]
		switch {
		case s.CodecType == "video" && !s.IsAttachedPicture() && !plan.HasVideo:
			plan.HasVideo = true
			plan.VideoStream = s.Index
			plan.VideoCodec = s.CodecName
			plan.SrcWidth, plan.SrcHeight = s.Width, s.Height
			plan.SrcFPS = s.FrameRate()
			plan.SrcProfile, plan.SrcLevel = s.Profile, s.Level
			videoBps = s.BitRateInt()
		case s.CodecType == "audio":
			audioBps += s.BitRateInt()
			plan.Audios = append(plan.Audios, AudioTrack{
				Stream:   s.Index,
				Language: subTag(s, "language"),
				Title:    subTag(s, "title"),
				Codec:    s.CodecName,
				Channels: s.Channels,
			})
			if !plan.HasAudio {
				plan.HasAudio = true
				plan.AudioStream = s.Index
			}
		case s.CodecType == "subtitle" && subtitleTextConvertible(s.CodecName):
			plan.Subs = append(plan.Subs, SubStream{
				Stream:   s.Index,
				Language: subTag(s, "language"),
				Title:    subTag(s, "title"),
				Codec:    s.CodecName,
			})
		}
	}
	if !plan.HasVideo && !plan.HasAudio {
		return nil, fmt.Errorf("localhls: %s has no audio or video stream", path)
	}
	// The source's video bitrate: the stream's own, else the container's minus its
	// audio (Matroska rarely states a per-stream rate), else size over duration.
	switch {
	case videoBps > 0:
		plan.SrcVideoKbps = int(videoBps / 1000)
	case res.Format.BitRateInt() > audioBps:
		plan.SrcVideoKbps = int((res.Format.BitRateInt() - audioBps) / 1000)
	case res.Format.SizeInt() > 0:
		if v := float64(res.Format.SizeInt())*8/dur - float64(audioBps); v > 0 {
			plan.SrcVideoKbps = int(v / 1000)
		}
	}
	// Split delivery (every copy and every ladder rung): one continuous run cut on
	// the source keyframe map, so the VOD playlist's boundaries are exactly the
	// splitter's cuts. A copy passes the source video through (quality intact, no
	// video re-encode for an audio-only boost) and needs a codec the delivery's
	// container carries and no downscale. A rung encodes on the GPU at a lower
	// rendition and needs a VAAPI encoder for its codec. On any failure (codec, no
	// encoder, keyframe probe timeout, unusable map) the plan re-encodes as before.
	if delivery.split() && plan.HasVideo {
		var bsf, tag string
		ok := false
		switch {
		case delivery.encodes():
			if node := encodeNodeFor(delivery, plan.VideoCodec); node != "" && maxHeight > 0 {
				ok, plan.encodeNode = true, node
				if RungCodec(plan.VideoCodec) == "hevc" {
					tag = "hev1" // becomes hvc1 with the settings the GPU used (transcode.hevcInit)
				}
			}
		case videoCopyEnabled && maxHeight <= 0:
			bsf, tag, ok = copyContainer(delivery, plan.VideoCodec)
		}
		if ok {
			if kf, kerr := probe.Keyframes(path, plan.VideoStream, keyframeProbeTimeout); kerr == nil {
				if m := source.BuildSegMapKeyframes(kf, dur); m != nil {
					plan.delivery = delivery
					plan.videoBSF = bsf
					plan.videoTag = tag
					plan.segMap = m
				}
			} else {
				log.Debugf(ns, "keyframe probe failed for %s, re-encoding on the fixed grid: %v", path, kerr)
			}
		}
		if !plan.delivery.encodes() {
			plan.encodeNode = ""
		}
	}
	// A re-encode's frame and rate control (ladder.go), costed in the codec it is
	// encoded as: a rung in its source's family, the fixed-grid re-encode as H.264.
	if plan.HasVideo && (plan.delivery == Reencode || plan.delivery.encodes()) {
		out := "h264"
		if plan.delivery.encodes() {
			out = RungCodec(plan.VideoCodec)
		}
		plan.rend = renditionFor(maxHeight, plan.SrcWidth, plan.SrcHeight, plan.SrcFPS, plan.SrcVideoKbps, plan.VideoCodec, out)
	}
	return plan, nil
}

// abrEnabled gates the adaptive ladder (UPCAST_HLS_ABR=0 turns it off: players
// get the single-rendition playlists they always did).
var abrEnabled = os.Getenv("UPCAST_HLS_ABR") != "0"

// encodeNodeFor is the VAAPI render node a ladder rung of delivery encodes on, or
// "" when this host or this source cannot: a rung decodes, scales and encodes on
// the GPU in its source's family, so it needs a validated VAAPI encoder for that
// family (H.264, or HEVC for an HEVC source) and a source codec VAAPI decodes.
func encodeNodeFor(delivery Delivery, srcCodec string) string {
	if !abrEnabled || !delivery.encodes() || !vaapiDecodable(srcCodec) || os.Getenv("UPCAST_HLS_HWACCEL") == "0" {
		return ""
	}
	c := encoder.Cached()
	if c.Tier != encoder.TierGPU || c.PreferredH264Encoder != "h264_vaapi" || c.RenderNode == "" {
		return ""
	}
	if RungCodec(srcCodec) == "hevc" && !c.HEVCVAAPI {
		return ""
	}
	return c.RenderNode
}

// RungDelivery is the ladder-rung delivery for a source the client plays as a
// copy (either container): EncodeFMP4 in the source's codec family, and whether
// this host can encode it. AV1 has no GPU encoder here, so no same-family rungs.
func RungDelivery(copy Delivery, srcCodec string) (Delivery, bool) {
	if copy != CopyTS && copy != CopyFMP4 {
		return Reencode, false
	}
	switch strings.ToLower(srcCodec) {
	case "hevc", "h265", "h264", "avc1":
	default:
		return Reencode, false
	}
	return EncodeFMP4, encodeNodeFor(EncodeFMP4, srcCodec) != ""
}

// RungCodec is the codec a ladder rung of a srcCodec source is encoded as: HEVC
// for an HEVC source, H.264 otherwise (the only other family with rungs).
func RungCodec(srcCodec string) string {
	switch strings.ToLower(srcCodec) {
	case "hevc", "h265":
		return "hevc"
	}
	return "h264"
}

// LadderFor lists the rungs a plan's source gets below its top level (whose own
// Variant sets the first step's budget), in rungCodec ("hevc" or "h264").
func LadderFor(top *Plan, rungCodec string) []Rendition {
	v := top.Variant()
	return Ladder(top.SrcWidth, top.SrcHeight, top.SrcFPS, top.SrcVideoKbps, top.VideoCodec, rungCodec, v.AverageBandwidth/1000)
}

// ABREnabled reports whether the adaptive ladder is switched on.
func ABREnabled() bool { return abrEnabled }

// copyContainer reports whether a source video codec can be stream-copied for
// a delivery, with the bitstream filter or sample-entry tag it needs. MPEG-TS
// carries only H.264 here: hls.js demuxes nothing else from TS (HEVC-in-TS
// decodes on the TV's chip yet never plays through MSE). fMP4 carries H.264,
// HEVC and AV1; the server routes only HEVC/AV1 to it, and only for a client
// whose MediaSource accepts them. HEVC is tagged hvc1 (parameter sets in the
// sample entry), the form MSE and Safari expect. The TS bsf is a no-op for an
// already-Annex-B (mkv/ts) source.
func copyContainer(d Delivery, codec string) (bsf, tag string, ok bool) {
	switch d {
	case CopyTS:
		switch codec {
		case "h264", "avc1":
			return "h264_mp4toannexb", "", true
		}
	case CopyFMP4:
		if !fmp4Enabled {
			return "", "", false
		}
		switch codec {
		case "h264", "avc1", "av1":
			return "", "", true
		case "hevc", "h265":
			return "", "hvc1", true
		}
	}
	return "", "", false
}

// subtitleTextConvertible reports whether ffmpeg can transcode a subtitle
// stream of this codec to WebVTT for the browser player. Text formats (subrip,
// ass/ssa, mov_text, webvtt, …) can; bitmap formats (pgssub, dvdsub/dvd_subtitle,
// dvbsub) are image subtitles that WebVTT cannot represent, so they are skipped.
func subtitleTextConvertible(codec string) bool {
	switch codec {
	case "subrip", "srt", "ass", "ssa", "webvtt", "mov_text", "text",
		"subviewer", "subviewer1", "microdvd", "stl", "eia_608":
		return true
	}
	return false
}

// subTag reads a stream tag case-insensitively (ffprobe emits "language" for
// most containers but MKV/others may emit "LANGUAGE"/"TITLE").
func subTag(s *probe.Stream, key string) string {
	if s.Tags == nil {
		return ""
	}
	if v := s.Tags[key]; v != "" {
		return v
	}
	return s.Tags[strings.ToUpper(key)]
}
