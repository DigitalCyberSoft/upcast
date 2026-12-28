package library

// fastresume.go reads Deluge's persisted libtorrent resume state
// (~/.config/deluge/state/torrents.fastresume + <torrent-id>.torrent) -
// the exact read-only, engine-free, RPC-free path validated in the #43
// feasibility thread (scripts/torrent_prefix_probe.py). It supplies the
// authoritative data the filesystem alone cannot:
//
//   - sequential_download flag (the sequential-only gate: a non-sequential
//     download has no guaranteed contiguous prefix from byte 0, so it must
//     not be offered);
//   - the real piece length (exact frontier alignment instead of the
//     fixed 1 MiB floor);
//   - the verified per-piece bitmap, which survives preallocation (a
//     preallocated file defeats SEEK_HOLE - it reads as all-data).
//
// The bitmap lags the live on-disk head by a few seconds (Deluge rewrites
// fastresume periodically), so the served frontier is always the MINIMUM of
// the bitmap prefix and the SEEK_HOLE prefix: never more than what is
// provably written.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// delugeFrontier is the Deluge fastresume source, gated by a settings key
// pointing at Deluge's state directory (~/.config/deluge/state). An empty
// stateDir disables it entirely (the plain SEEK_HOLE path).
type delugeFrontier struct {
	stateDir string
	mu       sync.Mutex
	// parsed caches the last successfully-parsed resume state so repeated
	// lookups (the readiness poller) do not re-read the files every tick.
	parsed    map[string]*torrentResume // key: absolute torrent file path
	parsedErr error
}

// torrentResume is the parsed fastresume + metainfo for one torrent.
type torrentResume struct {
	name        string
	pieceLength int64
	savePath    string
	sequential  bool
	// files is the torrent's file list (absolute path -> file size), with
	// the byte offset of each file inside the torrent.
	files []resumeFile
	// have is the verified per-piece bitmap (1 byte per piece, bit0 = have).
	have []byte
}

type resumeFile struct {
	absPath string
	size    int64
	offset  int64
}

// clientLookup is the result of a client-state lookup for one on-disk file.
type clientLookup struct {
	sequential   bool
	pieceLen     int64
	bitmapPrefix int64 // leading contiguous whole-piece run mapped to file bytes
}

// Lookup finds the torrent whose largest matching file is path and returns
// its sequential flag, real piece length and verified prefix. ok=false when
// the file is not tracked by any torrent in the state directory (callers
// fall back to the SEEK_HOLE path).
func (d *delugeFrontier) Lookup(path string) (clientLookup, bool) {
	if d == nil || d.stateDir == "" {
		return clientLookup{}, false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return clientLookup{}, false
	}
	resumes := d.loadAll()
	for _, t := range resumes {
		var best *resumeFile
		for i := range t.files {
			f := &t.files[i]
			if samePath(f.absPath, abs) && (best == nil || f.size > best.size) {
				best = f
			}
		}
		if best == nil {
			continue
		}
		// A .part-style on-disk name (file.mkv.part) still matches the
		// torrent's file.mkv: tolerate a partial-marker extension on the
		// on-disk name when the paths otherwise agree.
		if !samePath(best.absPath, abs) {
			if !isPartialExt(filepath.Ext(abs)) || !samePath(best.absPath, trimPartialExt(abs)) {
				continue
			}
		}
		pl := t.pieceLength
		if pl <= 0 {
			pl = DefaultFrontierAlign
		}
		firstPiece := best.offset / pl
		k := int64(0)
		for i := firstPiece; i < int64(len(t.have)) && t.have[i]&1 != 0; i++ {
			k++
		}
		prefix := (firstPiece+k)*pl - best.offset
		if prefix > best.size {
			prefix = best.size
		}
		if prefix < 0 {
			prefix = 0
		}
		return clientLookup{sequential: t.sequential, pieceLen: pl, bitmapPrefix: prefix}, true
	}
	return clientLookup{}, false
}

func samePath(a, b string) bool {
	if a == b {
		return true
	}
	// Torrent file paths use the client's native separator; on-disk paths may
	// use the other one (e.g. a torrent saved on a mounted drive). Compare
	// case-insensitively on the volume-less, separator-normalized forms.
	norm := func(p string) string {
		return strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
	}
	return norm(a) == norm(b)
}

// trimPartialExt strips a partial-download marker extension (.part,
// .crdownload, ...) from a filename, e.g. "file.mkv.part" -> "file.mkv".
func trimPartialExt(path string) string {
	ext := filepath.Ext(path)
	if !isPartialExt(ext) {
		return path
	}
	return path[:len(path)-len(ext)]
}

// loadAll parses torrents.fastresume once (cached) and returns every torrent
// it references, in stable order.
func (d *delugeFrontier) loadAll() []*torrentResume {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.parsedErr == nil && d.parsed != nil {
		out := make([]*torrentResume, 0, len(d.parsed))
		for _, t := range d.parsed {
			out = append(out, t)
		}
		return out
	}
	d.parsed = map[string]*torrentResume{}
	d.parsedErr = d.parseLocked()
	out := make([]*torrentResume, 0, len(d.parsed))
	for _, t := range d.parsed {
		out = append(out, t)
	}
	return out
}

func (d *delugeFrontier) parseLocked() error {
	fast := filepath.Join(d.stateDir, "torrents.fastresume")
	data, err := os.ReadFile(fast)
	if err != nil {
		return fmt.Errorf("fastresume: %w", err)
	}
	outer, err := bdecode(data)
	if err != nil {
		return fmt.Errorf("fastresume bdecode: %w", err)
	}
	dict, ok := outer.(map[string]interface{})
	if !ok {
		return errors.New("fastresume: top-level is not a dict")
	}
	for tid, v := range dict {
		inner, ok := v.(map[string]interface{})
		if !ok {
			continue
		}
		t := &torrentResume{}
		if s, ok := byteStr(inner["save_path"]); ok {
			t.savePath = string(s)
		}
		t.sequential = intValue(inner["sequential_download"]) != 0
		if h, ok := inner["pieces"].([]byte); ok {
			t.have = h
		}
		torrentPath := filepath.Join(d.stateDir, tid+".torrent")
		if err := t.parseMetainfo(torrentPath); err != nil {
			continue // unresolvable torrents are simply not matched
		}
		d.parsed[torrentPath] = t
	}
	return nil
}

// parseMetainfo extracts the file list, piece length and name from a
// .torrent metainfo file (info dict), and resolves each file to an absolute
// path under save_path.
func (t *torrentResume) parseMetainfo(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	v, err := bdecode(data)
	if err != nil {
		return err
	}
	top, ok := v.(map[string]interface{})
	if !ok {
		return errors.New("metainfo: not a dict")
	}
	info, ok := top["info"].(map[string]interface{})
	if !ok {
		return errors.New("metainfo: missing info dict")
	}
	t.pieceLength = intValue(info["piece length"])
	if t.pieceLength <= 0 {
		return errors.New("metainfo: missing piece length")
	}
	if name, ok := byteStr(info["name"]); ok {
		t.name = string(name)
	}
	if fl, ok := info["files"].([]interface{}); ok {
		var offset int64
		for _, fv := range fl {
			fd, ok := fv.(map[string]interface{})
			if !ok {
				continue
			}
			size := intValue(fd["length"])
			rel := torrentRelPath(fd["path"])
			t.files = append(t.files, resumeFile{
				absPath: filepath.Join(t.savePath, rel),
				size:    size,
				offset:  offset,
			})
			offset += size
		}
	} else if size := intValue(info["length"]); size > 0 {
		t.files = append(t.files, resumeFile{
			absPath: filepath.Join(t.savePath, t.name),
			size:    size,
		})
	}
	return nil
}

// torrentRelPath joins a metainfo "files"[].path (list of string segments)
// into a single relative path.
func torrentRelPath(v interface{}) string {
	segs, ok := v.([]interface{})
	if !ok {
		return ""
	}
	parts := make([]string, 0, len(segs))
	for _, s := range segs {
		if b, ok := s.([]byte); ok {
			parts = append(parts, string(b))
		}
	}
	return filepath.Join(parts...)
}

// --- minimal bencode --------------------------------------------------------

// bdecode decodes a bencoded byte string into strings (as []byte), int64,
// []interface{} or map[string]interface{}. Enough for libtorrent resume data
// and .torrent metainfo; no strict validation beyond structure.
func bdecode(data []byte) (interface{}, error) {
	v, rest, err := bparse(data)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("bencode: trailing data")
	}
	return v, nil
}

func bparse(data []byte) (interface{}, []byte, error) {
	if len(data) == 0 {
		return nil, data, errors.New("bencode: empty")
	}
	switch c := data[0]; c {
	case 'i':
		end := bytes.IndexByte(data, 'e')
		if end < 0 {
			return nil, data, errors.New("bencode: unterminated integer")
		}
		n := int64(0)
		if _, err := fmt.Sscanf(string(data[1:end]), "%d", &n); err != nil {
			return nil, data, err
		}
		return n, data[end+1:], nil
	case 'l':
		rest := data[1:]
		var out []interface{}
		for len(rest) > 0 && rest[0] != 'e' {
			v, r, err := bparse(rest)
			if err != nil {
				return nil, data, err
			}
			out = append(out, v)
			rest = r
		}
		if len(rest) == 0 {
			return nil, data, errors.New("bencode: unterminated list")
		}
		return out, rest[1:], nil
	case 'd':
		rest := data[1:]
		out := map[string]interface{}{}
		for len(rest) > 0 && rest[0] != 'e' {
			k, r, err := bparse(rest)
			if err != nil {
				return nil, data, err
			}
			kb, ok := k.([]byte)
			if !ok {
				return nil, data, errors.New("bencode: dict key not a string")
			}
			v, r, err := bparse(r)
			if err != nil {
				return nil, data, err
			}
			out[string(kb)] = v
			rest = r
		}
		if len(rest) == 0 {
			return nil, data, errors.New("bencode: unterminated dict")
		}
		return out, rest[1:], nil
	default:
		if c < '0' || c > '9' {
			return nil, data, fmt.Errorf("bencode: unexpected byte %q", c)
		}
		colon := bytes.IndexByte(data, ':')
		if colon < 0 {
			return nil, data, errors.New("bencode: unterminated string length")
		}
		n := 0
		if _, err := fmt.Sscanf(string(data[:colon]), "%d", &n); err != nil || n < 0 {
			return nil, data, errors.New("bencode: bad string length")
		}
		if colon+1+n > len(data) {
			return nil, data, errors.New("bencode: truncated string")
		}
		return data[colon+1 : colon+1+n], data[colon+1+n:], nil
	}
}

func byteStr(v interface{}) ([]byte, bool) {
	b, ok := v.([]byte)
	return b, ok
}

func intValue(v interface{}) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}
