package source

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/transcode"
)

func hlsDebugf(format string, args ...interface{}) {
	log.Debugf("upcast:hls", format, args...)
}

// FFmpegPath is the ffmpeg binary used for transcoding. Wiring (from
// config.FFmpegPath) should override it at startup.
var FFmpegPath = "ffmpeg"

// ABREnabled turns on adaptive-bitrate cast delivery (issue #47): alongside the
// primary rendition the source also transcodes lower-bitrate fallback
// renditions and lists them all in the HLS master playlist, so a Cast receiver
// on a marginal network drops to a lower rendition instead of stalling ("pauses
// after starting") and climbs back when the link clears. False serves a single
// rendition (the historical behavior). Set from config at startup.
var ABREnabled = true

// maxLowerVariants caps how many fallback renditions are produced alongside the
// primary. Each is an extra ffmpeg encode, but the transcode buffer throttle
// (SIGSTOP at maxChunks) bounds their sustained CPU. Two gives a 3-rung ladder
// for an HD source (e.g. 1080p original + 720p + 480p).
const maxLowerVariants = 2

// castVariant is one ABR fallback rendition: its own ffmpeg module writing into
// its own chunk dir, plus the master-playlist group describing it.
type castVariant struct {
	mod       *transcode.Module
	chunksDir string
	group     HLSGroup
	azmqAddr  string // per-variant azmq endpoint for live gain changes
}

// TranscodeMediaSource plays a file as HLS: it runs ffmpeg and serves the playlists and segments it
// makes. Its ID ends in ".m3u8", by which a cast device tells from the address what it gets.
type TranscodeMediaSource struct {
	sourceBase
	config         *TranscodeConfig
	attachmentsDir string
	chunksDir      string
	mod            *transcode.Module
	audioTrack     *AudioTrack
	boostGain      float64 // audio loudness multiplier (1..2); <=1 means no boost filter
	azmqAddr       string  // primary rendition's azmq endpoint (live gain changes)
	dumped         bool
	stopped        bool
	decision       Decision

	lmu    sync.Mutex     // guards lowers
	lowers []*castVariant // ABR fallback renditions (empty when ABR is off/not useful)

	// Seekable cast delivery (hls_seekable.go): a fixed keyframe-aligned
	// segment map served as a complete VOD playlist, segments produced on
	// demand by per-rendition stores. When seekable is false the historical
	// live pipeline above (mod + lowers) runs instead.
	seekable bool
	segMap   *SegMap
	pstore   *segStore
	vstores  []*seekVariant // guarded by lmu
}

// NewTranscodeMediaSource prepares the stream; nothing runs before Start.
func NewTranscodeMediaSource(info *MediaInfo, config *TranscodeConfig) *TranscodeMediaSource {
	info.ID += ".m3u8"
	s := &TranscodeMediaSource{sourceBase: sourceBase{info: info}, config: config, attachmentsDir: scratchDir("fonts"), chunksDir: scratchDir("chunks")}
	s.azmqAddr = azmqSockAddr(s.chunksDir)
	if len(info.AudioTracks) > 0 {
		first := info.AudioTracks[0]
		s.audioTrack = &first
	}
	return s
}

// Decision returns the factory decision that selected this source.
func (s *TranscodeMediaSource) Decision() Decision { return s.decision }

// AudioTrack returns the selected audio track.
func (s *TranscodeMediaSource) AudioTrack() *AudioTrack { return s.audioTrack }

// IsTranscodingVideo reports whether the video stream is re-encoded.
func (s *TranscodeMediaSource) IsTranscodingVideo() bool { return s.info.IsTranscodingVideo }

// IsTranscodingAudio reports whether any audio stream is re-encoded.
func (s *TranscodeMediaSource) IsTranscodingAudio() bool { return s.info.IsTranscodingAudio }

// IsRemuxing reports whether the container is being remuxed.
func (s *TranscodeMediaSource) IsRemuxing() bool { return s.info.IsRemuxing }

// HLSConfig exposes the computed HLS plan (used by tests and the playlist
// writer).
func (s *TranscodeMediaSource) HLSConfig() *HLSConfig { return s.config.HLS }

// AttachmentsDir exposes the attachment extraction directory.
func (s *TranscodeMediaSource) AttachmentsDir() string { return s.attachmentsDir }

// ActiveTranscodeIDs returns the transcode-registry ids of this source's live
// ffmpeg modules (primary + ABR variants). The periodic stray-reaper KEEPs
// these; any other live module in the registry is an orphan to sweep. The
// age guard in transcode.Reap covers the brief window before a just-started
// module's id is reachable here.
func (s *TranscodeMediaSource) ActiveTranscodeIDs() []int64 {
	var ids []int64
	if s.mod != nil {
		ids = append(ids, s.mod.ID())
	}
	s.lmu.Lock()
	for _, v := range s.lowers {
		if v != nil && v.mod != nil {
			ids = append(ids, v.mod.ID())
		}
	}
	for _, v := range s.vstores {
		if v != nil && v.store != nil {
			ids = append(ids, v.store.runIDs()...)
		}
	}
	s.lmu.Unlock()
	if s.pstore != nil {
		ids = append(ids, s.pstore.runIDs()...)
	}
	return ids
}

// Start starts ffmpeg at a place in the file. cb is called once, with the ID when there is something
// to play, or with the error.
func (s *TranscodeMediaSource) Start(startTime float64, cb func(err error, mediaID string)) {
	if cb == nil {
		cb = func(error, string) {}
	}
	if err := s.prepare(); err != nil {
		cb(err, "")
		return
	}
	s.stopped = false

	// Seekable VOD delivery (the TV remote can seek; the on-TV clock is the
	// real position). Falls through to the live pipeline when no segment map
	// can be built.
	if SeekableEnabled && s.trySeekableStart(startTime, cb) {
		return
	}

	args := s.buildFFmpegArgs(startTime)
	hlsDebugf("ffmpeg %s", strings.Join(args, " "))
	m := transcode.New(FFmpegPath, s.attachmentsDir, s.chunksDir, args)
	m.SetPrimary(true) // the primary rendition (ABR variants stay non-primary)
	if err := m.Start(func(err error) {
		if err != nil {
			cb(err, "")
			return
		}
		if s.stopped {
			m.Stop(nil)
			return
		}
		s.mod = m
		cb(nil, s.info.ID)
	}); err != nil {
		cb(err, "")
		return
	}
	// ABR: start the lower-bitrate fallback renditions alongside the primary
	// (best effort; a variant that fails to start is dropped and the primary is
	// unaffected). They produce in parallel so the receiver can switch down.
	s.startLowerVariants(startTime)
}

// prepare checks that the file can be played at all and makes the folders for it.
func (s *TranscodeMediaSource) prepare() error {
	if s.config.HLS == nil {
		return errors.New("cannot-start-hls: the device does not take the kind of HLS this file needs")
	}
	if _, err := os.Stat(s.Path()); err != nil {
		return errors.New("file-not-found")
	}
	for _, dir := range []string{s.chunksDir, s.attachmentsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// startLowerVariants launches an ffmpeg encode per fallback rendition
// (buildLowerGroups), each into its own chunk dir, so the master playlist can
// offer them for the receiver to adapt to. Best effort: a variant that will not
// start is skipped without affecting the primary.
func (s *TranscodeMediaSource) startLowerVariants(startTime float64) {
	s.lmu.Lock()
	s.lowers = nil
	s.lmu.Unlock()
	if !ABREnabled || s.config.HLS == nil || len(s.config.HLS.Groups) == 0 {
		return
	}
	for _, g := range s.buildLowerGroups() {
		dir := scratchDir("chunks")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			hlsDebugf("ABR variant %s mkdir: %v", g.Resolution, err)
			continue
		}
		args := s.buildVariantArgs(g, dir, startTime)
		hlsDebugf("ABR variant %s ffmpeg %s", g.Resolution, strings.Join(args, " "))
		m := transcode.New(FFmpegPath, s.attachmentsDir, dir, args)
		res := g.Resolution
		if err := m.Start(func(err error) {
			if err != nil {
				hlsDebugf("ABR variant %s ffmpeg: %v", res, err)
			}
		}); err != nil {
			hlsDebugf("ABR variant %s start: %v", res, err)
			transcode.RemoveDir(dir)
			continue
		}
		s.lmu.Lock()
		s.lowers = append(s.lowers, &castVariant{mod: m, chunksDir: dir, group: g, azmqAddr: azmqSockAddr(dir)})
		s.lmu.Unlock()
	}
}

// buildLowerGroups derives the fallback renditions from the source resolution
// and the HLS quality ladder: the highest maxLowerVariants ladder rungs strictly
// below both the primary's rendered height and the source height (it never
// upscales). Returns nil when the source is already small or has no video.
func (s *TranscodeMediaSource) buildLowerGroups() []HLSGroup {
	prim := s.config.HLS.Groups[0]
	var vStream, srcW, srcH, primH int
	var fps float64
	haveVideo := false
	for _, t := range prim.Streams {
		if t.Type != "video" {
			continue
		}
		vStream, srcW, srcH, fps = t.Stream, t.SourceWidth, t.SourceHeight, t.SourceFPS
		primH = srcH
		if t.Transcode && t.TargetHeight > 0 {
			primH = t.TargetHeight // the primary is itself scaled (e.g. HEVC to 720p)
		}
		haveVideo = true
		break
	}
	if !haveVideo || srcW <= 0 || srcH <= 0 {
		return nil
	}
	audioStream, haveAudio := 0, false
	if s.audioTrack != nil {
		audioStream, haveAudio = s.audioTrack.Track, true
	}
	// Fallback bandwidths must be genuinely BELOW the primary's, not merely lower
	// resolution: the fixed ladder bitrates can exceed a low-bitrate original
	// (e.g. a 2.4 Mbps 1080p file), so cap each rung to a descending fraction of
	// the primary bandwidth and drop any rung that is not a meaningful step down.
	primBW := prim.Bitrate
	if primBW <= 0 {
		primBW = 1 << 30 // unknown: let the ladder bitrates stand
	}
	var groups []HLSGroup
	included := 0
	for _, tier := range hlsLadder {
		if tier.VideoMaxHeight >= primH || tier.VideoMaxHeight >= srcH {
			continue // only genuinely-lower rungs, never an upscale
		}
		vbr := tier.VideoBitrate
		pct := 60 - 25*included // rung 0 <= 60% primary, rung 1 <= 35%, ...
		if pct < 10 {
			pct = 10
		}
		if ceiling := primBW * pct / 100; vbr > ceiling {
			vbr = ceiling // for a low-bitrate source the fraction caps; for a high one the ladder does
		}
		if vbr < 200000 {
			continue // too low to be worth an encode
		}
		rungBW := vbr + vbr/10 + tier.AudioBitrate // peak video + audio
		if rungBW >= primBW*9/10 {
			continue // not a meaningful step down from the primary
		}
		w, h := ScaleToCap(srcW, srcH, tier.VideoMaxHeight)
		g := HLSGroup{
			Bitrate:    rungBW,
			Codecs:     hlsVideoCodec + "," + hlsAudioCodec,
			Resolution: AspectString(w, h),
			Streams: []HLSTrack{{
				Type: "video", Stream: vStream, Transcode: true, Codec: "libx264",
				SourceWidth: srcW, SourceHeight: srcH, TargetWidth: w, TargetHeight: h,
				SourceFPS: fps, Bitrate: vbr, // average target
			}},
		}
		if haveAudio {
			g.Streams = append(g.Streams, HLSTrack{
				Type: "audio", Stream: audioStream, Transcode: true, Codec: "aac",
				Channels: 2, SampleRate: 48000, Bitrate: tier.AudioBitrate,
			})
		}
		groups = append(groups, g)
		included++
		if included >= maxLowerVariants {
			break
		}
	}
	return groups
}

// buildVariantArgs builds the ffmpeg argument vector for one fallback rendition:
// a scaled, rate-capped H.264 encode plus a stereo AAC encode, cut into the same
// ssegment MPEG-TS shape as the primary. No attachment dump or subtitle outputs
// (those ride the primary).
func (s *TranscodeMediaSource) buildVariantArgs(g HLSGroup, chunksDir string, startTime float64) []string {
	args := s.inputArgs(startTime, false)
	for _, t := range g.Streams {
		switch t.Type {
		case "video":
			fps := t.SourceFPS
			if fps <= 0 {
				fps = 24
			}
			gop := int(math.Round(fps * segmentSeconds))
			if gop < 1 {
				gop = 48
			}
			maxrate := t.Bitrate + t.Bitrate/10 // ~10% headroom over the average
			args = append(args,
				"-map", "0:"+strconv.Itoa(t.Stream),
				"-vcodec", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-profile:v", "high",
				"-vf", "scale="+strconv.Itoa(t.TargetWidth)+":"+strconv.Itoa(t.TargetHeight),
				"-b:v", strconv.Itoa(t.Bitrate), "-maxrate", strconv.Itoa(maxrate), "-bufsize", strconv.Itoa(maxrate*2),
				"-g", strconv.Itoa(gop), "-keyint_min", strconv.Itoa(gop), "-sc_threshold", "0",
			)
		case "audio":
			args = append(args,
				"-map", "0:"+strconv.Itoa(t.Stream),
				"-acodec", "aac", "-ac", strconv.Itoa(t.Channels), "-ar", strconv.Itoa(t.SampleRate),
				"-b:a", strconv.Itoa(t.Bitrate/1000)+"k",
			)
			if af := s.audioFilterFor(azmqSockAddr(chunksDir)); af != "" {
				args = append(args, "-af", af)
			}
		}
	}
	return append(args, segmentArgs(chunksDir)...)
}

// Stop kills the transcode and removes scratch files .
func (s *TranscodeMediaSource) Stop(cb func()) {
	s.stopped = true
	if s.seekable {
		s.stopSeekable(cb)
		return
	}
	s.stopLowers()
	if s.mod != nil {
		mod := s.mod
		s.mod = nil
		mod.Stop(func() {
			transcode.RemoveDir(s.attachmentsDir)
			if cb != nil {
				cb()
			}
		})
		return
	}
	transcode.RemoveDir(s.chunksDir)
	transcode.RemoveDir(s.attachmentsDir)
	if cb != nil {
		cb()
	}
}

// stopLowers stops and removes every ABR fallback rendition (each Module.Stop
// removes its own chunk dir on exit).
func (s *TranscodeMediaSource) stopLowers() {
	s.lmu.Lock()
	lowers := s.lowers
	s.lowers = nil
	s.lmu.Unlock()
	for _, v := range lowers {
		if v.mod != nil {
			v.mod.Stop(nil)
		} else {
			transcode.RemoveDir(v.chunksDir)
		}
	}
}

// SeekSeconds seeks the media source. Seekable mode: nothing restarts here -
// the receiver seeks WITHIN its VOD timeline and requests the target segment
// itself (the store produces it on demand); we only pre-warm the target.
// Live mode: restart the transcode at the new position .
func (s *TranscodeMediaSource) SeekSeconds(startTime float64, cb func()) {
	if s.seekable {
		if s.pstore != nil && s.segMap != nil {
			idx := s.segMap.IndexFor(startTime)
			go s.pstore.ensure(idx, 30*time.Second)
		}
		if cb != nil {
			cb()
		}
		return
	}
	s.restartRuns(startTime, cb)
}

// applyNewEncodeParams re-realizes the transcode after an encode-parameter
// change (audio track, gain): seekable mode wipes + restarts the segment
// stores in place (the map and playlist are unchanged); live mode restarts
// the pipeline at the position.
func (s *TranscodeMediaSource) applyNewEncodeParams(startTime float64, cb func()) {
	if s.seekable {
		s.reconfigureSeekable(startTime, cb)
		return
	}
	s.restartRuns(startTime, cb)
}

// restartRuns starts ffmpeg again at another place, for a cast that is not seekable. The new run has
// a folder of its own, as the old one takes its folder with it when it ends.
func (s *TranscodeMediaSource) restartRuns(startTime float64, cb func()) {
	old := s.mod
	s.lmu.Lock()
	oldLowers := s.lowers
	s.lmu.Unlock()
	if old != nil {
		s.chunksDir = scratchDir("chunks")
		s.azmqAddr = azmqSockAddr(s.chunksDir)
	}
	s.stopped = false
	s.Start(startTime, func(err error, _ string) {
		if old != nil {
			old.Stop(nil)
		}
		for _, v := range oldLowers { // Start already spun up the new fallbacks
			if v.mod != nil {
				v.mod.Stop(nil)
			} else {
				transcode.RemoveDir(v.chunksDir)
			}
		}
		if cb != nil {
			cb()
		}
	})
}

// SetBoostGain sets the audio loudness multiplier (clamped to 1..2) applied on
// the NEXT (re)start of the transcode. It does not restart on its own; the
// loader sets it before Start, and ChangeGain restarts a live transcode.
func (s *TranscodeMediaSource) SetBoostGain(g float64) {
	if g < 1 {
		g = 1
	}
	if g > 2 {
		g = 2
	}
	s.boostGain = g
}

var (
	azmqOnce  sync.Once
	azmqAvail bool
)

// azmqSupported reports whether this ffmpeg has the azmq filter (built with
// --enable-libzmq). When present, filter params (the audio volume) can be
// changed in flight over ZeroMQ - no transcode restart. Detected once.
//
// Never on Windows. The endpoint is an ipc:// (AF_UNIX) socket path, and there
// the path's backslashes are eaten by the filtergraph's two unescape passes
// (C:\Users\... binds as "C:Users..."), and the ipc bind fails on the Windows
// CI ffmpeg (9.0.1, gyan.dev). A failed azmq bind makes ffmpeg exit with
// AVERROR_EXTERNAL before it writes a byte, so every transcoded-audio encode
// died. Gain changes on Windows use the restart fallback (LiveSetGain reports
// false), the same as on an ffmpeg built without libzmq.
func azmqSupported() bool {
	if runtime.GOOS == "windows" {
		return false
	}
	azmqOnce.Do(func() {
		out, err := exec.Command(FFmpegPath, "-hide_banner", "-filters").Output()
		azmqAvail = err == nil && bytes.Contains(out, []byte("azmq"))
	})
	return azmqAvail
}

// azmqSockAddr is a rendition's per-instance azmq endpoint: a unix socket inside
// its own chunk dir, so it is unique across concurrent encodes and is removed
// with the dir on Stop.
func azmqSockAddr(chunksDir string) string {
	return "ipc://" + filepath.Join(chunksDir, "azmq.sock")
}

func clampGain(g float64) float64 {
	if g < 1 {
		return 1
	}
	if g > 2 {
		return 2
	}
	return g
}

// audioFilterFor builds the -af value for a transcoded audio stream: a LABELED
// volume + limiter (so azmq can change them live) plus the azmq command broker
// when this ffmpeg supports it. Returns "" when there is nothing to do (boost
// off AND no live channel worth keeping open). addr is the rendition's endpoint.
// The limiter guards against clipping the higher gain; at unity it is set
// transparent so an off state does not alter the audio.
func (s *TranscodeMediaSource) audioFilterFor(addr string) string {
	live := addr != "" && azmqSupported()
	g := clampGain(s.boostGain)
	if !live && g <= 1 {
		return "" // off and no live control to preserve: no filter at all
	}
	lim := "1.0"
	if g > 1 {
		lim = "0.95"
	}
	f := "volume@vol=" + strconv.FormatFloat(g, 'f', -1, 64) + ",alimiter@lim=limit=" + lim
	if live {
		// Escape the endpoint's colons for the filtergraph. ffmpeg unescapes the
		// -af value TWICE (chain then options), so a literal ':' needs '\\:'
		// (verified: a single backslash is eaten by the chain level).
		f += ",azmq=bind_address=" + strings.ReplaceAll(addr, ":", "\\\\:")
	}
	return f
}

// LiveSetGain changes the audio gain of a RUNNING transcode via azmq - no
// restart - on the primary and every ABR variant, and keeps boostGain in sync so
// a later restart bakes the same value. Returns true if the PRIMARY accepted it;
// the caller falls back to a restart otherwise.
func (s *TranscodeMediaSource) LiveSetGain(g float64) bool {
	if !azmqSupported() || s.azmqAddr == "" {
		return false
	}
	g = clampGain(g)
	s.SetBoostGain(g)
	lim := "1.0"
	if g > 1 {
		lim = "0.95"
	}
	gs := strconv.FormatFloat(g, 'f', -1, 64)
	if transcode.SendFilterCommand(s.azmqAddr, "volume@vol", "volume", gs) != nil {
		hlsDebugf("azmq live gain on primary failed; will restart")
		return false // the transcode is likely gone/restarting: fall back, do not stall on variants
	}
	_ = transcode.SendFilterCommand(s.azmqAddr, "alimiter@lim", "limit", lim)
	s.lmu.Lock()
	lowers := append([]*castVariant(nil), s.lowers...)
	s.lmu.Unlock()
	for _, v := range lowers { // best-effort: the receiver may be on a variant
		if v.azmqAddr == "" {
			continue
		}
		if transcode.SendFilterCommand(v.azmqAddr, "volume@vol", "volume", gs) == nil {
			_ = transcode.SendFilterCommand(v.azmqAddr, "alimiter@lim", "limit", lim)
		}
	}
	return true // the primary accepted the change (variants are best-effort)
}

// ChangeGain restarts the transcode with a new audio boost multiplier (1..2).
// Mirrors ChangeAudioTrack: the gain is a transcode parameter, so the encode
// restarts at the current position and the receiver re-LOADs (a brief rebuffer).
func (s *TranscodeMediaSource) ChangeGain(gain, startTime float64, cb func()) {
	s.SetBoostGain(gain)
	if s.stopped {
		if cb != nil {
			cb()
		}
		return
	}
	s.applyNewEncodeParams(startTime, cb)
}

// ChangeAudioTrack restarts with a different audio stream mapped .
func (s *TranscodeMediaSource) ChangeAudioTrack(identifier string, startTime float64, cb func()) {
	if s.audioTrack != nil && s.audioTrack.Identifier == identifier {
		if cb != nil {
			cb()
		}
		return
	}
	for i := range s.info.AudioTracks {
		if s.info.AudioTracks[i].Identifier == identifier {
			t := s.info.AudioTracks[i]
			s.audioTrack = &t
			if s.stopped {
				if cb != nil {
					cb()
				}
				return
			}
			s.applyNewEncodeParams(startTime, cb)
			return
		}
	}
	if cb != nil {
		cb()
	}
}

// HandleMediaRequest serves what the cast device asks for: without a file the master playlist, with
// file=playlist that of one quality, else a segment. dir says which quality.
func (s *TranscodeMediaSource) HandleMediaRequest(w http.ResponseWriter, r *http.Request) {
	file, dir := r.URL.Query().Get("file"), r.URL.Query().Get("dir")
	if s.seekable {
		s.handleSeekableRequest(w, r, file, dir)
		return
	}
	if s.mod == nil {
		return
	}
	if file == "" {
		s.lmu.Lock()
		lowers := s.lowers
		s.lmu.Unlock()
		qualities := []quality{{s.config.HLS.Groups[0], s.mod.OutputDir()}}
		for _, v := range lowers {
			qualities = append(qualities, quality{v.group, v.chunksDir})
		}
		s.writeMaster(w, qualities)
		return
	}
	mod := s.moduleForDir(dir)
	if mod == nil {
		return
	}
	if file == "playlist" {
		s.writeLivePlaylist(w, mod)
		return
	}
	w.Header().Set("Content-Type", "video/MP2T")
	mod.ConsumeChunk(file, w)
}

const playlistType = "application/x-mpegURL"

// segmentURL is the address of a file of one quality, next to that of the playlist.
func (s *TranscodeMediaSource) segmentURL(dir, file string) string {
	return "media?id=" + s.info.ID + "&dir=" + dir + "&file=" + file
}

// writeLivePlaylist lists the segments there are; the device asks again for more until the list has
// its end.
func (s *TranscodeMediaSource) writeLivePlaylist(w http.ResponseWriter, mod *transcode.Module) {
	w.Header().Set("Content-Type", playlistType)
	chunks, first, complete := mod.GetChunkList()
	if len(chunks) == 0 {
		return
	}
	longest := float64(segmentSeconds)
	var list strings.Builder
	for _, c := range chunks {
		longest = max(longest, c.Duration)
		fmt.Fprintf(&list, "#EXTINF:%.10f,\n%s\n", c.Duration, s.segmentURL(mod.OutputDir(), c.Name))
	}
	if complete {
		list.WriteString("#EXT-X-ENDLIST\n")
	}
	fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:%d\n#EXT-X-VERSION:3\n#EXT-X-MEDIA-SEQUENCE:%d\n%s", int(math.Ceil(longest)), first, list.String())
}

// quality is one entry of the master playlist, and the folder its segments are in.
type quality struct {
	group HLSGroup
	dir   string
}

// writeMaster lists the qualities, the main one first, for the device to choose from by how fast the
// network is (issue #47).
func (s *TranscodeMediaSource) writeMaster(w http.ResponseWriter, qualities []quality) {
	w.Header().Set("Content-Type", playlistType)
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:4\n")
	for _, q := range qualities {
		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=%d,BANDWIDTH=%d", q.group.Bitrate, q.group.Bitrate)
		if q.group.Codecs != "" {
			fmt.Fprintf(&b, ",CODECS=%q", q.group.Codecs)
		}
		if q.group.Resolution != "" {
			b.WriteString(",RESOLUTION=" + q.group.Resolution)
		}
		b.WriteString("\nmedia?id=" + s.info.ID + "&file=playlist&dir=" + q.dir + "\n")
	}
	io.WriteString(w, b.String())
}

// moduleForDir returns the transcode module whose chunk dir matches dir (the
// primary or one of the ABR fallbacks), or nil for an unknown dir.
func (s *TranscodeMediaSource) moduleForDir(dir string) *transcode.Module {
	if s.mod != nil && dir == s.mod.OutputDir() {
		return s.mod
	}
	s.lmu.Lock()
	defer s.lmu.Unlock()
	for _, v := range s.lowers {
		if v.mod != nil && dir == v.mod.OutputDir() {
			return v.mod
		}
	}
	return nil
}

// OpenSubtitleFile exposes the transcoded subtitle stream as appended lines.
func (s *TranscodeMediaSource) OpenSubtitleFile(track int) (<-chan string, func(), error) {
	if !s.seekable && s.mod == nil {
		return nil, nil, errors.New("transcode not started")
	}
	return transcode.TailSubtitleFile(s.subtitleFile(track))
}
