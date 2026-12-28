package probe

// keyframes.go probes a media file's video keyframe timestamps. The seekable
// cast pipeline builds its HLS segment map from them: segment boundaries sit
// exactly on source keyframes, so a stream-copied rendition can be cut at the
// boundaries without re-encoding (and `-force_key_frames source` makes the
// encoded ABR renditions align with the same map).
//
// Each keyframe also carries its lead: how far before it the earliest picture of
// its group is presented. An open-GOP keyframe (an HEVC CRA, an H.264 recovery
// point; x265 releases make 16-52% of their keyframes so) is followed in decode
// order by leading pictures that are displayed BEFORE it and predicted from the
// group before it. A segment opening on one therefore starts showing pictures
// that much earlier than its keyframe, and cannot be decoded after a switch from
// another level; the adaptive ladder needs both facts (localhls).
//
// The probe is demux-only (packet flags, no decoding), so it is fast: ~0.25s
// for a 45-minute 720p episode. Cost scales with file size (I/O bound): the
// whole file is read, ~2.4s for a 5 GB mkv, which a copy play used to pay on
// every first play (and again after every plan eviction or restart). With
// KeyframeCacheDir set, each file's list is kept on disk instead.

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// KeyframeCacheDir, when set (the server points it into its data dir), keeps
// each file's keyframe list on disk keyed by path, size, mtime and stream, so
// only the first play of a file pays the whole-file demux. A file modified in
// the last keyframeCacheSettle is not cached (a download still growing would
// only leave stale entries behind). Set it with SetKeyframeCacheDir: every
// server (and every test manager) writes it while earlier probes may read it.
var keyframeCacheDirV atomic.Value // string

// SetKeyframeCacheDir points the keyframe cache at dir ("" disables it).
func SetKeyframeCacheDir(dir string) { keyframeCacheDirV.Store(dir) }

// KeyframeCacheDir returns the cache dir set by SetKeyframeCacheDir, or "".
func KeyframeCacheDir() string {
	d, _ := keyframeCacheDirV.Load().(string)
	return d
}

const (
	keyframeCacheMagic  = "UPKF0002" // 0002: (pts, lead) pairs; a 0001 entry (pts only) is re-probed
	keyframeCacheSettle = 2 * time.Minute
)

// Keyframe is one key-flagged packet: its presentation time and its lead (see
// the file comment), 0 for a closed keyframe.
type Keyframe struct {
	PTS  float64
	Lead float64
}

// KeyframePTS returns the presentation timestamps (seconds, ascending) of the
// key-flagged packets of one stream. streamIndex is the ABSOLUTE stream index
// in the container (the same index the transcode maps with `-map 0:N`).
func KeyframePTS(path string, streamIndex int, timeout time.Duration) ([]float64, error) {
	kfs, err := Keyframes(path, streamIndex, timeout)
	if err != nil {
		return nil, err
	}
	pts := make([]float64, len(kfs))
	for i, k := range kfs {
		pts[i] = k.PTS
	}
	return pts, nil
}

// Keyframes returns one stream's keyframes (ascending by PTS) with their leads.
func Keyframes(path string, streamIndex int, timeout time.Duration) ([]Keyframe, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	cacheFile, settled := keyframeCacheFile(path, streamIndex)
	if cacheFile != "" {
		if kf, err := readKeyframeCache(cacheFile); err == nil {
			return kf, nil
		}
	}
	args := []string{
		"-v", "error",
		"-select_streams", strconv.Itoa(streamIndex),
		"-show_entries", "packet=pts_time,flags",
		"-of", "csv=p=0",
		path,
	}
	out, err := run(FFprobePath, args, timeout)
	if err != nil {
		return nil, err
	}
	kfs := parseKeyframes(string(out))
	if cacheFile != "" && settled && len(kfs) > 0 {
		writeKeyframeCache(cacheFile, kfs) // best-effort: a failed write only costs the next probe
	}
	return kfs, nil
}

// parseKeyframes reads ffprobe's packet rows, which come in DECODE order: each
// keyframe row opens a group, and every later row of the group presented before
// the keyframe is one of its leading pictures.
func parseKeyframes(out string) []Keyframe {
	var kfs []Keyframe
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		// Lines look like "104.731000,K__," (pts_time,flags). Keyframes carry K.
		i := strings.IndexByte(line, ',')
		if i <= 0 {
			continue
		}
		v, err := strconv.ParseFloat(line[:i], 64)
		if err != nil || v < 0 {
			continue // N/A or garbled row
		}
		if strings.Contains(line[i:], "K") {
			kfs = append(kfs, Keyframe{PTS: v})
			continue
		}
		if n := len(kfs); n > 0 && v < kfs[n-1].PTS {
			if lead := kfs[n-1].PTS - v; lead > kfs[n-1].Lead {
				kfs[n-1].Lead = lead
			}
		}
	}
	sort.SliceStable(kfs, func(a, b int) bool { return kfs[a].PTS < kfs[b].PTS })
	// Dedupe (some containers emit duplicate flag rows for a packet).
	out2 := kfs[:0]
	last := -1.0
	for _, k := range kfs {
		if k.PTS != last {
			out2 = append(out2, k)
			last = k.PTS
		} else if n := len(out2); n > 0 && k.Lead > out2[n-1].Lead {
			out2[n-1].Lead = k.Lead
		}
	}
	return out2
}

// keyframeCacheFile names the cache entry for (path, stream) at the file's
// current size and mtime, so any change to the file misses the cache. settled
// is false for a file modified within keyframeCacheSettle. "" = no caching.
func keyframeCacheFile(path string, streamIndex int) (file string, settled bool) {
	dir := KeyframeCacheDir()
	if dir == "" {
		return "", false
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d\x00%d", path, st.Size(), st.ModTime().UnixNano(), streamIndex)))
	h := hex.EncodeToString(sum[:])
	return filepath.Join(dir, h[:2], h), time.Since(st.ModTime()) >= keyframeCacheSettle
}

// readKeyframeCache loads a cache entry and refreshes its mtime (the prune age).
func readKeyframeCache(file string) ([]Keyframe, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if len(b) < len(keyframeCacheMagic) || string(b[:len(keyframeCacheMagic)]) != keyframeCacheMagic || (len(b)-len(keyframeCacheMagic))%16 != 0 {
		return nil, errors.New("probe: malformed keyframe cache entry")
	}
	b = b[len(keyframeCacheMagic):]
	kf := make([]Keyframe, len(b)/16)
	for i := range kf {
		kf[i].PTS = math.Float64frombits(binary.LittleEndian.Uint64(b[i*16:]))
		kf[i].Lead = math.Float64frombits(binary.LittleEndian.Uint64(b[i*16+8:]))
	}
	now := time.Now()
	os.Chtimes(file, now, now) //nolint:errcheck
	return kf, nil
}

// writeKeyframeCache stores a keyframe list atomically (temp file + rename).
func writeKeyframeCache(file string, kf []Keyframe) {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return
	}
	b := make([]byte, len(keyframeCacheMagic), len(keyframeCacheMagic)+16*len(kf))
	copy(b, keyframeCacheMagic)
	for _, k := range kf {
		b = binary.LittleEndian.AppendUint64(b, math.Float64bits(k.PTS))
		b = binary.LittleEndian.AppendUint64(b, math.Float64bits(k.Lead))
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".kf-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), file) != nil {
		os.Remove(tmp.Name())
	}
}

// PruneKeyframeCache removes cache entries unused for maxAge (a read refreshes
// an entry's mtime), so lists for deleted or replaced files do not accumulate.
func PruneKeyframeCache(maxAge time.Duration) {
	dir := KeyframeCacheDir()
	if dir == "" {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error { //nolint:errcheck
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil && info.ModTime().Before(cutoff) {
			os.Remove(p)
		}
		return nil
	})
}
