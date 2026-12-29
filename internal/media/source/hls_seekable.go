package source

// hls_seekable.go is the seekable cast delivery mode of TranscodeMediaSource
// (refs #47): instead of a LIVE sliding-window playlist (whose receiver-side
// timeline starts at 0 and cannot be seeked - the on-TV clock read 0:00 and
// the TV remote's seek was a no-op), the receiver gets a COMPLETE VOD playlist
// over the whole media, built from a fixed keyframe-aligned segment map.
// Segments are transcoded on demand by per-rendition segStores, so the
// receiver (and the TV remote, and the phone) can seek anywhere: the target
// segment is produced by restarting ffmpeg AT that segment.
//
// The element timeline then equals the real media timeline: the on-TV clock
// and duration are right natively, MEDIA_STATUS positions are absolute, and a
// sender seek is just a receiver SEEK (no transcode restart + re-LOAD).
//
// Falls back to the legacy live pipeline when no segment map can be built
// (no duration, keyframe probe failure) or when disabled via
// UPCAST_CAST_SEEKABLE=0.

import (
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
	"github.com/DigitalCyberSoft/upcast/internal/media/transcode"
)

// SeekableEnabled turns the seekable VOD cast delivery on (config
// UPCAST_CAST_SEEKABLE, default on). Off = the historical live pipeline.
var SeekableEnabled = true

// seekVariant is one ABR fallback rendition in seekable mode.
type seekVariant struct {
	store *segStore
	group HLSGroup
	dir   string
	azmq  string
}

// AbsoluteTimeline reports whether the receiver's element timeline equals the
// real media timeline (seekable mode). The live pipeline's timeline is
// 0-based relative to the transcode restart, and callers compensate with the
// -ss offset.
func (s *TranscodeMediaSource) AbsoluteTimeline() bool { return s.seekable }

// trySeekableStart attempts the seekable pipeline; false = fall back to live.
func (s *TranscodeMediaSource) trySeekableStart(startTime float64, cb func(err error, mediaID string)) bool {
	m := s.buildSegMap()
	if m == nil {
		return false
	}
	s.seekable = true
	s.segMap = m
	startIdx := m.IndexFor(startTime)
	hlsDebugf("seekable: %d segments (max %.1fs) over %.0fs; starting at #%d (t=%.1f)",
		m.Count(), m.MaxDur(), m.Duration(), startIdx, m.Start(startIdx))
	s.pstore = newSegStore("primary", s.chunksDir, s.attachmentsDir, FFmpegPath, m, true,
		func(from float64) []string { return s.buildStreamArgs(from, false) },
		func(from float64) []string { return s.buildStreamArgs(from, true) })
	s.pstore.start(startIdx)
	s.startSeekableVariants(startTime)
	go func() {
		// Ready once a small startup buffer exists (the live pipeline's
		// readyChunks semantics), so the receiver's first fetches are instant.
		need := 3
		if rem := m.Count() - startIdx; rem < need {
			need = rem
		}
		for j := 0; j < need; j++ {
			if _, err := s.pstore.ensure(startIdx+j, 30*time.Second); err != nil {
				hlsDebugf("seekable: startup buffer failed: %v", err)
				if cb != nil {
					cb(err, "")
				}
				return
			}
		}
		if cb != nil {
			cb(nil, s.info.ID)
		}
	}()
	return true
}

// buildSegMap builds the fixed segment timeline: keyframe-aligned for video,
// a fixed grid for audio-only. nil = no sane map (fall back to live).
func (s *TranscodeMediaSource) buildSegMap() *SegMap {
	dur := s.info.Duration
	if dur <= 0 || s.config.HLS == nil || len(s.config.HLS.Groups) == 0 {
		return nil
	}
	vStream := -1
	for _, t := range s.config.HLS.Groups[0].Streams {
		if t.Type == "video" {
			vStream = t.Stream
			break
		}
	}
	if vStream < 0 {
		return GridSegMap(dur)
	}
	kf, err := probe.KeyframePTS(s.Path(), vStream, 10*time.Second)
	if err != nil || len(kf) == 0 {
		hlsDebugf("seekable: keyframe probe failed (%v, %d keyframes) - live fallback", err, len(kf))
		return nil
	}
	return BuildSegMap(kf, dur)
}

// buildVariantStreamArgs is buildVariantArgs' seekable twin. The rendition's
// keyframes are FORCED onto the source's (-force_key_frames source), so every
// rendition cuts on the same map boundaries (verified: forced keyframes land
// within ~2ms of the source's).
func (s *TranscodeMediaSource) buildVariantStreamArgs(g HLSGroup, dir string, from float64) []string {
	args := s.inputArgs(from, false)
	for _, t := range g.Streams {
		switch t.Type {
		case "video":
			maxrate := t.Bitrate + t.Bitrate/10
			args = append(args,
				"-map", "0:"+strconv.Itoa(t.Stream),
				"-vcodec", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-profile:v", "high",
				"-vf", "scale="+strconv.Itoa(t.TargetWidth)+":"+strconv.Itoa(t.TargetHeight),
				"-b:v", strconv.Itoa(t.Bitrate), "-maxrate", strconv.Itoa(maxrate), "-bufsize", strconv.Itoa(maxrate*2),
				"-force_key_frames", "source", "-g", "999", "-sc_threshold", "0",
			)
		case "audio":
			args = append(args,
				"-map", "0:"+strconv.Itoa(t.Stream),
				"-acodec", "aac", "-ac", strconv.Itoa(t.Channels), "-ar", strconv.Itoa(t.SampleRate),
				"-b:a", strconv.Itoa(t.Bitrate/1000)+"k",
			)
			if af := s.audioFilterFor(azmqSockAddr(dir)); af != "" {
				args = append(args, "-af", af)
			}
		}
	}
	args = append(args,
		"-flags", "+cgop-global_header", "-muxdelay", "0", "-muxpreload", "0",
		"-f", "mpegts", "pipe:1",
	)
	return args
}

// startSeekableVariants launches the ABR fallback stores (same map, own dirs).
func (s *TranscodeMediaSource) startSeekableVariants(startTime float64) {
	if !ABREnabled {
		return
	}
	startIdx := s.segMap.IndexFor(startTime)
	for _, g := range s.buildLowerGroups() {
		dir := scratchDir("chunks")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			hlsDebugf("seekable variant %s mkdir: %v", g.Resolution, err)
			continue
		}
		gg := g
		d := dir
		store := newSegStore(g.Resolution, dir, s.attachmentsDir, FFmpegPath, s.segMap, false,
			func(from float64) []string { return s.buildVariantStreamArgs(gg, d, from) },
			func(from float64) []string { return s.buildVariantStreamArgs(gg, d, from) })
		store.start(startIdx)
		s.lmu.Lock()
		s.vstores = append(s.vstores, &seekVariant{store: store, group: g, dir: dir, azmq: azmqSockAddr(dir)})
		s.lmu.Unlock()
	}
}

// seekStoreForDir maps the request's dir param to a rendition's store.
func (s *TranscodeMediaSource) seekStoreForDir(dir string) *segStore {
	if dir == s.chunksDir {
		return s.pstore
	}
	s.lmu.Lock()
	defer s.lmu.Unlock()
	for _, v := range s.vstores {
		if v.dir == dir {
			return v.store
		}
	}
	return nil
}

// handleSeekableRequest serves the master playlist, the per-rendition VOD
// media playlists, and on-demand segments.
func (s *TranscodeMediaSource) handleSeekableRequest(w http.ResponseWriter, r *http.Request, file, dir string) {
	if file == "" {
		s.lmu.Lock()
		qualities := []quality{{s.config.HLS.Groups[0], s.chunksDir}}
		for _, v := range s.vstores {
			qualities = append(qualities, quality{v.group, v.dir})
		}
		s.lmu.Unlock()
		s.writeMaster(w, qualities)
		return
	}
	store := s.seekStoreForDir(dir)
	if store == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if file == "playlist" {
		w.Header().Set("Content-Type", playlistType)
		var b strings.Builder
		s.segMap.WritePlaylist(&b, func(i int) string {
			return s.segmentURL(dir, SegName(i))
		})
		io.WriteString(w, b.String())
		return
	}
	idx := SegIndex(file)
	if idx < 0 || idx >= s.segMap.Count() {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	path, err := store.ensure(idx, segEnsureWait)
	if err != nil {
		hlsDebugf("seekable: segment #%d (%s) unavailable: %v", idx, dir, err)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		// Pruned between produce and open (rare): one retry regenerates it.
		if path, err = store.ensure(idx, segEnsureWait); err == nil {
			f, err = os.Open(path)
		}
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	defer f.Close()
	w.Header().Set("Content-Type", "video/MP2T")
	io.Copy(w, f)
}

// reconfigureSeekable applies changed encode parameters (audio track / gain):
// every rendition's produced segments are stale, so wipe + restart at the
// current position. The caller re-LOADs the receiver, whose fresh fetches
// regenerate with the new parameters. The map (and so the playlist) is
// unchanged.
func (s *TranscodeMediaSource) reconfigureSeekable(startTime float64, cb func()) {
	if s.pstore != nil {
		s.pstore.invalidate(startTime)
	}
	s.lmu.Lock()
	vs := append([]*seekVariant(nil), s.vstores...)
	s.lmu.Unlock()
	for _, v := range vs {
		v.store.invalidate(startTime)
	}
	if cb != nil {
		cb()
	}
}

// stopSeekable tears down the seekable pipeline and its scratch dirs.
func (s *TranscodeMediaSource) stopSeekable(cb func()) {
	if s.pstore != nil {
		s.pstore.stop()
	}
	s.lmu.Lock()
	vs := s.vstores
	s.vstores = nil
	s.lmu.Unlock()
	dirs := []string{s.chunksDir, s.attachmentsDir}
	for _, v := range vs {
		v.store.stop()
		dirs = append(dirs, v.dir)
	}
	transcode.RemoveDir(dirs...)
	if cb != nil {
		cb()
	}
}
