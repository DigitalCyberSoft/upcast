package transcode

// fmp4split.go is SplitTS's twin for fragmented MP4, the container MSE needs
// for HEVC and AV1 (hls.js cannot demux those codecs from MPEG-TS). ffmpeg's
// mp4 muxer, run with -movflags +frag_keyframe+empty_moov+default_base_moof,
// writes the init segment (ftyp + moov) and then one movie fragment (moof +
// mdat) per video keyframe as a CONTINUOUS stream on stdout. SplitFMP4 groups
// those fragments into the exact segments of a fixed map: segment i opens at
// the first fragment whose first video sample is a sync sample presented at
// or after the map boundary, regardless of where the run started. Pre-roll
// before StartAt (an input seek that landed on an earlier cue) is dropped, as
// SplitTS drops it.
//
// Fragments carry absolute decode times (tfdt; the muxer runs with
// +frag_discont, use_editlist 0 and avoid_negative_ts disabled so it neither
// zero-bases each run nor hides the start in an edit list), so a segment is
// just its fragments' bytes and every run of the same plan writes a
// byte-identical init segment. default_base_moof makes each fragment's data
// offsets relative to its own moof, so fragments can be concatenated freely.
//
// Segment files are written as "<name>.part" and renamed into place at their
// end boundary (OnSeg fires then); the tail open at EOF stays ".part" for the
// caller to finalize on a clean exit (FinalizeSegment), exactly like SplitTS.
//
// AlignAudio cuts the audio where a segment starts SHOWING pictures. The muxer
// flushes a fragment when the keyframe arrives in decode order, so each fragment's
// audio starts a reorder delay before the keyframe is presented, and a delay that
// differs by rendition: 83ms for an x265 copy, 42ms for a VAAPI rung, 250ms at an
// open-GOP keyframe. Renditions cut that way disagree by up to a quarter second on
// where segment n's audio begins, so a player switching between them met a gap
// (and stalled, then skipped almost a second) or an overlap. With AlignAudio the
// audio samples of a boundary fragment presented before its earliest picture move
// to the end of the previous segment as an audio-only fragment of their own (a run's
// first segment drops them: its previous segment belongs to another run), so every
// rendition's segment n starts its audio at the first audio frame of its picture
// span: identical renditions to within one audio frame, a join the browser plays
// through.

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
)

// maxFMP4MetaBox bounds a buffered metadata box (ftyp/moov/moof). A moof for a
// long GOP is tens of KB; anything this large is a corrupt stream, not media.
const maxFMP4MetaBox = 32 << 20

// SplitFMP4 consumes r until EOF cutting segments per spec. onInit (optional)
// receives the init segment (every box before the first moof) once, before
// the first segment opens. Returns the index of the segment left open as
// ".part" at EOF (-1 if none) and the first read/parse/write error (io.EOF is
// not an error).
func SplitFMP4(r io.Reader, spec SplitSpec, onInit func(init []byte)) (tailIdx int, err error) {
	if spec.Tol <= 0 {
		spec.Tol = 0.05
	}
	s := &fmp4Split{spec: spec, br: bufio.NewReaderSize(r, 256*1024), onInit: onInit, tracks: map[uint32]*fmp4Track{}}
	return s.run()
}

// ReadFMP4Init reads a fragmented-MP4 stream up to its first movie fragment
// and returns the init segment (ftyp + moov): the EXT-X-MAP an HLS client
// fetches once. EOF before any moof returns what was read if it holds a moov.
func ReadFMP4Init(r io.Reader) ([]byte, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	s := &fmp4Split{br: br, tracks: map[uint32]*fmp4Track{}}
	var init []byte
	sawMoov := false
	for {
		typ, hdr, size, err := readFMP4BoxHeader(br)
		if err != nil {
			if errors.Is(err, io.EOF) && sawMoov {
				return init, nil
			}
			return nil, fmt.Errorf("fmp4 init: %w", err)
		}
		if typ == "moof" {
			if !sawMoov {
				return nil, errors.New("fmp4 init: moof before moov")
			}
			body, err := readFMP4Body(br, hdr, size)
			if err != nil {
				return init, nil // the run was stopped here, and what it made before is whole
			}
			return hevcInit(init, s.firstVideo(hdr, body)), nil
		}
		body, err := readFMP4Body(br, hdr, size)
		if err != nil {
			return nil, fmt.Errorf("fmp4 init: %s: %w", typ, err)
		}
		init = append(init, hdr...)
		init = append(init, body...)
		if typ == "moov" {
			sawMoov = true
			s.parseMoov(body)
		}
	}
}

// firstVideo is the start of the first video sample of a fragment, whose mdat has not been read yet.
// Nothing is taken from the reader.
func (s *fmp4Split) firstVideo(moofHdr, moof []byte) (sample []byte) {
	const enough = 4096 // for the parameter sets before the picture
	forEachFMP4Box(moof, func(typ string, traf []byte) {
		if typ != "traf" || sample != nil {
			return
		}
		run, tr, ok := parseFMP4Run(traf, s.tracks)
		if !ok || !tr.video || len(run.samples) == 0 {
			return
		}
		at := run.dataOffset - int64(len(moofHdr)+len(moof))
		end := at + min(int64(run.samples[0].size), enough)
		if at < 0 || end > int64(s.br.Size()) {
			return
		}
		if b, _ := s.br.Peek(int(end)); int64(len(b)) > at { // shorter only at the end of the stream
			sample = b[at:]
		}
	})
	return sample
}

type fmp4Track struct {
	timescale uint32
	video     bool
	audio     bool
	defFlags  uint32 // trex default_sample_flags
	defDur    uint32 // trex default_sample_duration
	defSize   uint32 // trex default_sample_size
}

type fmp4Split struct {
	spec   SplitSpec
	br     *bufio.Reader
	onInit func([]byte)

	init     []byte // every box before the first moof (ftyp + moov)
	initDone bool
	tracks   map[uint32]*fmp4Track
	hasVideo bool

	cur      *os.File
	curIdx   int
	writing  bool
	dropping bool
}

func (s *fmp4Split) run() (int, error) {
	s.dropping = true
	s.curIdx = s.spec.FirstIdx
	for {
		typ, hdr, size, err := readFMP4BoxHeader(s.br)
		if err != nil {
			return s.finishEOF(err)
		}
		switch {
		case typ == "moof":
			body, err := readFMP4Body(s.br, hdr, size)
			if err != nil {
				return s.finishEOF(err)
			}
			if !s.initDone {
				s.initDone = true
				if s.onInit != nil {
					s.onInit(hevcInit(s.init, s.firstVideo(hdr, body)))
				}
			}
			if pts, ok := s.cutPoint(body); ok {
				opening := s.dropping && pts >= s.spec.StartAt-s.spec.Tol
				cutting := !s.dropping && pts >= s.endOf(s.curIdx)-s.spec.Tol
				if (opening || cutting) && s.spec.AlignAudio {
					handled, stop, err := s.alignedBoundary(hdr, body, cutting)
					if err != nil {
						return s.finishEOF(err) // a run cut short mid-fragment ends like any other EOF
					}
					if stop {
						return -1, nil
					}
					if handled {
						continue
					}
				}
				if opening {
					if !s.openSegment(s.spec.FirstIdx) {
						return -1, nil // aborted by Pace
					}
					s.dropping = false
				} else if cutting {
					done, aborted := s.cutAt()
					if done || aborted {
						return -1, nil
					}
				}
			}
			if s.writing {
				if err := s.write(hdr, body); err != nil {
					s.closeCur(false)
					return s.curIdx, err
				}
			}
		case !s.initDone:
			// ftyp, moov (and any free/uuid box) before the first fragment: the
			// init segment. Small, so buffered whole.
			body, err := readFMP4Body(s.br, hdr, size)
			if err != nil {
				return s.finishEOF(err)
			}
			s.init = append(s.init, hdr...)
			s.init = append(s.init, body...)
			if typ == "moov" {
				s.parseMoov(body)
			}
		case typ == "mfra":
			// The random-access trailer indexes the whole file; it belongs to no
			// segment (skip_trailer normally suppresses it).
			if _, err := io.CopyN(io.Discard, s.br, size-int64(len(hdr))); err != nil {
				return s.finishEOF(err)
			}
		default:
			// mdat (or any other box between fragments) streams into the open
			// segment; while dropping pre-roll it is discarded.
			var dst io.Writer = io.Discard
			if s.writing {
				if _, err := s.cur.Write(hdr); err != nil {
					s.closeCur(false)
					return s.curIdx, err
				}
				dst = s.cur
			}
			if _, err := io.CopyN(dst, s.br, size-int64(len(hdr))); err != nil {
				if s.writing && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
					s.closeCur(false)
					return s.curIdx, err
				}
				return s.finishEOF(err)
			}
		}
	}
}

// cutPoint reports whether a fragment may open a segment and, if so, the
// presentation time (seconds) of its first video sample. A fragment is a cut
// point only when that sample is a sync sample. With no video track in the
// stream (audio only), every fragment is a cut point at its first sample.
func (s *fmp4Split) cutPoint(moof []byte) (float64, bool) {
	var (
		found bool
		pts   float64
	)
	forEachFMP4Box(moof, func(typ string, traf []byte) {
		if typ != "traf" || found {
			return
		}
		var (
			trackID                uint32
			tfhdFlags, defFlags    uint32
			haveDefFlags, haveTfdt bool
			tfdt                   uint64
			firstFlags             uint32
			haveFirstFlags         bool
			cto                    int64
			samples                uint32
		)
		forEachFMP4Box(traf, func(typ string, b []byte) {
			switch typ {
			case "tfhd":
				if len(b) < 8 {
					return
				}
				tfhdFlags = binary.BigEndian.Uint32(b[0:4]) & 0xFFFFFF
				trackID = binary.BigEndian.Uint32(b[4:8])
				p := 8
				if tfhdFlags&0x01 != 0 { // base_data_offset
					p += 8
				}
				if tfhdFlags&0x02 != 0 { // sample_description_index
					p += 4
				}
				if tfhdFlags&0x08 != 0 { // default_sample_duration
					p += 4
				}
				if tfhdFlags&0x10 != 0 { // default_sample_size
					p += 4
				}
				if tfhdFlags&0x20 != 0 && p+4 <= len(b) {
					defFlags = binary.BigEndian.Uint32(b[p : p+4])
					haveDefFlags = true
				}
			case "tfdt":
				if len(b) < 8 {
					return
				}
				if b[0] == 1 && len(b) >= 12 {
					tfdt = binary.BigEndian.Uint64(b[4:12])
				} else {
					tfdt = uint64(binary.BigEndian.Uint32(b[4:8]))
				}
				haveTfdt = true
			case "trun":
				if len(b) < 8 {
					return
				}
				version := b[0]
				flags := binary.BigEndian.Uint32(b[0:4]) & 0xFFFFFF
				samples = binary.BigEndian.Uint32(b[4:8])
				p := 8
				if flags&0x01 != 0 { // data_offset
					p += 4
				}
				if flags&0x04 != 0 && p+4 <= len(b) { // first_sample_flags
					firstFlags = binary.BigEndian.Uint32(b[p : p+4])
					haveFirstFlags = true
					p += 4
				}
				// The first sample's own fields, in declaration order.
				if flags&0x100 != 0 { // sample_duration
					p += 4
				}
				if flags&0x200 != 0 { // sample_size
					p += 4
				}
				if flags&0x400 != 0 && p+4 <= len(b) { // sample_flags
					if !haveFirstFlags {
						firstFlags = binary.BigEndian.Uint32(b[p : p+4])
						haveFirstFlags = true
					}
					p += 4
				}
				if flags&0x800 != 0 && p+4 <= len(b) { // sample_composition_time_offset
					if version == 1 {
						cto = int64(int32(binary.BigEndian.Uint32(b[p : p+4])))
					} else {
						cto = int64(binary.BigEndian.Uint32(b[p : p+4]))
					}
				}
			}
		})
		tr := s.tracks[trackID]
		if tr == nil || !haveTfdt || samples == 0 {
			return
		}
		if s.hasVideo && !tr.video {
			return // cuts are decided on the video track only
		}
		sampleFlags := tr.defFlags
		switch {
		case haveFirstFlags:
			sampleFlags = firstFlags
		case haveDefFlags:
			sampleFlags = defFlags
		}
		// sample_is_non_sync_sample is bit 16 of the sample flags.
		if tr.video && sampleFlags&0x10000 != 0 {
			return
		}
		if tr.timescale == 0 {
			return
		}
		pts = float64(int64(tfdt)+cto) / float64(tr.timescale)
		found = true
	})
	return pts, found
}

// parseMoov records each track's timescale, kind and trex default flags - what
// cutPoint needs to turn a fragment's tfdt into seconds and spot keyframes.
func (s *fmp4Split) parseMoov(moov []byte) {
	forEachFMP4Box(moov, func(typ string, b []byte) {
		switch typ {
		case "trak":
			var id, timescale uint32
			var handler string
			forEachFMP4Box(b, func(typ string, b []byte) {
				switch typ {
				case "tkhd":
					if len(b) >= 24 && b[0] == 1 {
						id = binary.BigEndian.Uint32(b[20:24])
					} else if len(b) >= 16 {
						id = binary.BigEndian.Uint32(b[12:16])
					}
				case "mdia":
					forEachFMP4Box(b, func(typ string, b []byte) {
						switch typ {
						case "mdhd":
							if len(b) >= 24 && b[0] == 1 {
								timescale = binary.BigEndian.Uint32(b[20:24])
							} else if len(b) >= 16 {
								timescale = binary.BigEndian.Uint32(b[12:16])
							}
						case "hdlr":
							if len(b) >= 12 {
								handler = string(b[8:12])
							}
						}
					})
				}
			})
			if id == 0 {
				return
			}
			tr := s.tracks[id]
			if tr == nil {
				tr = &fmp4Track{}
				s.tracks[id] = tr
			}
			tr.timescale = timescale
			tr.video = handler == "vide"
			tr.audio = handler == "soun"
			if tr.video {
				s.hasVideo = true
			}
		case "mvex":
			forEachFMP4Box(b, func(typ string, b []byte) {
				if typ != "trex" || len(b) < 24 {
					return
				}
				id := binary.BigEndian.Uint32(b[4:8])
				tr := s.tracks[id]
				if tr == nil {
					tr = &fmp4Track{}
					s.tracks[id] = tr
				}
				tr.defDur = binary.BigEndian.Uint32(b[12:16])
				tr.defSize = binary.BigEndian.Uint32(b[16:20])
				tr.defFlags = binary.BigEndian.Uint32(b[20:24])
			})
		}
	})
}

func (s *fmp4Split) endOf(i int) float64 {
	if s.spec.EndAt == nil {
		return math.Inf(1)
	}
	return s.spec.EndAt(i)
}

// maxAlignedFragment bounds the media box of a boundary fragment AlignAudio
// holds in memory to rewrite (one GOP: a few MB, tens for a high-rate remux).
// A larger one is written as it stands.
const maxAlignedFragment = 256 << 20

// alignedBoundary opens the next segment (cutting) or the run's first segment
// (!cutting) on boundary fragment moof, moving its leading audio as the file
// comment describes. handled=false means nothing was consumed past the moof (no
// mdat follows, too large, or a layout it does not rewrite): the caller cuts as
// usual. stop reports that the run ends here (the last segment, or Pace aborted).
func (s *fmp4Split) alignedBoundary(moofHdr, moof []byte, cutting bool) (handled, stop bool, err error) {
	peek, perr := s.br.Peek(16)
	if perr != nil && len(peek) < 8 || string(peek[4:8]) != "mdat" {
		return false, false, nil
	}
	size := int64(binary.BigEndian.Uint32(peek[0:4]))
	hdrLen := 8
	if size == 1 {
		if len(peek) < 16 {
			return false, false, nil
		}
		size, hdrLen = int64(binary.BigEndian.Uint64(peek[8:16])), 16
	}
	if size < int64(hdrLen) || size-int64(hdrLen) > maxAlignedFragment {
		return false, false, nil
	}
	mdat := make([]byte, size)
	if _, err := io.ReadFull(s.br, mdat); err != nil {
		return true, false, err // cut short mid-fragment: the caller ends the run at EOF
	}
	lead, rest, ok := s.splitLeadingAudio(moofHdr, moof, mdat[:hdrLen], mdat[hdrLen:])
	if !ok {
		lead, rest = nil, append(append(append([]byte(nil), moofHdr...), moof...), mdat...)
	}
	if cutting {
		if lead != nil {
			if _, err := s.cur.Write(lead); err != nil {
				return true, false, err
			}
		}
		if done, aborted := s.cutAt(); done || aborted {
			return true, true, nil
		}
	} else {
		if !s.openSegment(s.spec.FirstIdx) {
			return true, true, nil // aborted by Pace
		}
		s.dropping = false
	}
	_, err = s.cur.Write(rest)
	return true, false, err
}

type fmp4Sample struct{ dur, size, flags, cto uint32 }

// fmp4Run is one traf of the simple shape the muxer writes (tfhd with
// moof-relative data, tfdt, a single trun carrying its data offset), parsed so it
// can be split and written back.
type fmp4Run struct {
	trackID    uint32
	tfhd       []byte // payload, kept verbatim
	tfdt       uint64
	trunVer    byte
	trunFlags  uint32
	dataOffset int64 // from the moof's first byte
	firstFlags uint32
	samples    []fmp4Sample
}

func parseFMP4Run(traf []byte, tracks map[uint32]*fmp4Track) (*fmp4Run, *fmp4Track, bool) {
	r := &fmp4Run{}
	var tr *fmp4Track
	var haveTfhd, haveTfdt, haveTrun, bad bool
	var defDur, defSize, defFlags uint32
	u32 := func(b []byte, p int) (uint32, bool) {
		if p+4 > len(b) {
			bad = true
			return 0, false
		}
		return binary.BigEndian.Uint32(b[p : p+4]), true
	}
	forEachFMP4Box(traf, func(typ string, b []byte) {
		if bad {
			return
		}
		switch typ {
		case "tfhd":
			fl, ok := u32(b, 0)
			id, ok2 := u32(b, 4)
			if haveTfhd || !ok || !ok2 {
				bad = true
				return
			}
			fl &= 0xFFFFFF
			// An explicit base offset, or data not relative to this moof: not rewritable.
			if tr = tracks[id]; tr == nil || fl&0x01 != 0 || fl&0x020000 == 0 {
				bad = true
				return
			}
			haveTfhd, r.trackID = true, id
			defDur, defSize, defFlags = tr.defDur, tr.defSize, tr.defFlags
			p := 8
			if fl&0x02 != 0 {
				p += 4
			}
			if fl&0x08 != 0 {
				defDur, _ = u32(b, p)
				p += 4
			}
			if fl&0x10 != 0 {
				defSize, _ = u32(b, p)
				p += 4
			}
			if fl&0x20 != 0 {
				defFlags, _ = u32(b, p)
			}
			r.tfhd = append([]byte(nil), b...)
		case "tfdt":
			if haveTfdt || len(b) < 8 || b[0] == 1 && len(b) < 12 {
				bad = true
				return
			}
			haveTfdt = true
			if b[0] == 1 {
				r.tfdt = binary.BigEndian.Uint64(b[4:12])
			} else {
				r.tfdt = uint64(binary.BigEndian.Uint32(b[4:8]))
			}
		case "trun":
			fl, ok := u32(b, 0)
			n, ok2 := u32(b, 4)
			if haveTrun || !haveTfhd || !ok || !ok2 || fl&0x01 == 0 {
				bad = true // offsets must be explicit
				return
			}
			haveTrun = true
			r.trunVer, r.trunFlags = b[0], fl&0xFFFFFF
			off, _ := u32(b, 8)
			r.dataOffset = int64(int32(off))
			p := 12
			if r.trunFlags&0x04 != 0 {
				r.firstFlags, _ = u32(b, p)
				p += 4
			}
			entry := 0
			for _, f := range []uint32{0x100, 0x200, 0x400, 0x800} {
				if r.trunFlags&f != 0 {
					entry += 4
				}
			}
			if uint64(p)+uint64(n)*uint64(entry) > uint64(len(b)) {
				bad = true
				return
			}
			r.samples = make([]fmp4Sample, n)
			for i := range r.samples {
				sm := fmp4Sample{dur: defDur, size: defSize, flags: defFlags}
				if r.trunFlags&0x100 != 0 {
					sm.dur, _ = u32(b, p)
					p += 4
				}
				if r.trunFlags&0x200 != 0 {
					sm.size, _ = u32(b, p)
					p += 4
				}
				if r.trunFlags&0x400 != 0 {
					sm.flags, _ = u32(b, p)
					p += 4
				}
				if r.trunFlags&0x800 != 0 {
					sm.cto, _ = u32(b, p)
					p += 4
				}
				r.samples[i] = sm
			}
		default:
			bad = true // sbgp, saio, senc...: tied to sample positions, not rewritten
		}
	})
	return r, tr, !bad && haveTfhd && haveTfdt && haveTrun && tr.timescale > 0
}

// dataLen is the byte length of the run's samples in the mdat.
func (r *fmp4Run) dataLen() int64 {
	var n int64
	for _, sm := range r.samples {
		n += int64(sm.size)
	}
	return n
}

// traf writes the run back as a traf box with its data at dataOffset.
func (r *fmp4Run) traf(dataOffset int64) []byte {
	be := binary.BigEndian
	tfdt := make([]byte, 12)
	tfdt[0] = 1 // 64-bit decode time
	be.PutUint64(tfdt[4:], r.tfdt)
	trun := []byte{r.trunVer, byte(r.trunFlags >> 16), byte(r.trunFlags >> 8), byte(r.trunFlags)}
	trun = be.AppendUint32(trun, uint32(len(r.samples)))
	trun = be.AppendUint32(trun, uint32(int32(dataOffset)))
	if r.trunFlags&0x04 != 0 {
		trun = be.AppendUint32(trun, r.firstFlags)
	}
	for _, sm := range r.samples {
		if r.trunFlags&0x100 != 0 {
			trun = be.AppendUint32(trun, sm.dur)
		}
		if r.trunFlags&0x200 != 0 {
			trun = be.AppendUint32(trun, sm.size)
		}
		if r.trunFlags&0x400 != 0 {
			trun = be.AppendUint32(trun, sm.flags)
		}
		if r.trunFlags&0x800 != 0 {
			trun = be.AppendUint32(trun, sm.cto)
		}
	}
	var body []byte
	body = appendFMP4Box(body, "tfhd", r.tfhd)
	body = appendFMP4Box(body, "tfdt", tfdt)
	body = appendFMP4Box(body, "trun", trun)
	return appendFMP4Box(nil, "traf", body)
}

// appendFMP4Box appends a box (8-byte header) with payload to dst.
func appendFMP4Box(dst []byte, typ string, payload []byte) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(8+len(payload)))
	dst = append(dst, typ...)
	return append(dst, payload...)
}

// splitLeadingAudio splits a boundary fragment (moof + mdat) into lead, an
// audio-only fragment of the audio samples presented before the fragment's
// earliest video picture (nil when there are none), and rest, the fragment
// without them. ok=false leaves the fragment alone: a layout other than one video
// and one audio traf of the muxer's simple shape, or data outside the mdat.
func (s *fmp4Split) splitLeadingAudio(moofHdr, moof, mdatHdr, mdat []byte) (lead, rest []byte, ok bool) {
	if len(moofHdr) != 8 {
		return nil, nil, false
	}
	var mfhd []byte
	var runs []*fmp4Run
	var vid, aud *fmp4Run
	var vTr, aTr *fmp4Track
	bad := false
	forEachFMP4Box(moof, func(typ string, b []byte) {
		switch {
		case bad:
		case typ == "mfhd" && mfhd == nil:
			mfhd = appendFMP4Box(nil, "mfhd", b)
		case typ == "traf":
			r, tr, good := parseFMP4Run(b, s.tracks)
			switch {
			case !good:
				bad = true
			case tr.video && vid == nil:
				vid, vTr = r, tr
			case tr.audio && aud == nil:
				aud, aTr = r, tr
			default:
				bad = true
			}
			runs = append(runs, r)
		default:
			bad = true
		}
	})
	if bad || mfhd == nil || vid == nil || aud == nil || len(vid.samples) == 0 || len(aud.samples) == 0 {
		return nil, nil, false
	}
	oldMoof := int64(8 + len(moof))
	dataStart, dataEnd := oldMoof+int64(len(mdatHdr)), oldMoof+int64(len(mdatHdr))+int64(len(mdat))
	for _, r := range runs {
		if r.dataOffset < dataStart || r.dataOffset+r.dataLen() > dataEnd {
			return nil, nil, false
		}
	}
	// The fragment's earliest picture, and the audio presented before it (1ms of
	// slack for millisecond source timestamps).
	vMin := math.Inf(1)
	dts := int64(vid.tfdt)
	for _, sm := range vid.samples {
		cto := int64(sm.cto)
		if vid.trunVer == 1 {
			cto = int64(int32(sm.cto))
		}
		vMin = math.Min(vMin, float64(dts+cto)/float64(vTr.timescale))
		dts += int64(sm.dur)
	}
	m := 0
	var movedDur uint64
	var movedLen int64
	for _, sm := range aud.samples {
		if float64(int64(aud.tfdt+movedDur)+int64(sm.cto))/float64(aTr.timescale) >= vMin-0.001 {
			break
		}
		m++
		movedDur += uint64(sm.dur)
		movedLen += int64(sm.size)
	}
	if m == 0 {
		return nil, append(append(append(append([]byte(nil), moofHdr...), moof...), mdatHdr...), mdat...), true
	}
	// lead: the moved samples as a fragment of their own.
	cut := aud.dataOffset - dataStart // the moved bytes' place in the mdat payload
	moved := mdat[cut : cut+movedLen]
	head := *aud
	head.samples = aud.samples[:m]
	leadMoofLen := int64(8 + len(mfhd) + len(head.traf(0)))
	leadBody := append(append([]byte(nil), mfhd...), head.traf(leadMoofLen+8)...)
	lead = appendFMP4Box(nil, "moof", leadBody)
	lead = appendFMP4Box(lead, "mdat", moved)
	// rest: the fragment without them; every run's data moves up by the moof's
	// shrink, and a run stored after the moved bytes by their length as well.
	tail := *aud
	tail.samples = aud.samples[m:]
	tail.tfdt = aud.tfdt + movedDur
	tail.trunFlags &^= 0x04 // first_sample_flags described the sample that moved
	tail.dataOffset = aud.dataOffset + movedLen
	var keep []*fmp4Run
	for _, r := range runs {
		switch {
		case r == aud && len(tail.samples) > 0:
			keep = append(keep, &tail)
		case r != aud:
			keep = append(keep, r)
		}
	}
	newMoof := int64(8 + len(mfhd))
	for _, r := range keep {
		newMoof += int64(len(r.traf(0)))
	}
	shift := oldMoof - newMoof
	body := append([]byte(nil), mfhd...)
	for _, r := range keep {
		off := r.dataOffset - shift
		if r.dataOffset >= aud.dataOffset+movedLen {
			off -= movedLen
		}
		body = append(body, r.traf(off)...)
	}
	rest = appendFMP4Box(nil, "moof", body)
	newMdat := make([]byte, 0, int64(len(mdat))-movedLen)
	newMdat = append(append(newMdat, mdat[:cut]...), mdat[cut+movedLen:]...)
	if len(mdatHdr) == 16 {
		h := append([]byte{0, 0, 0, 1}, "mdat"...)
		h = binary.BigEndian.AppendUint64(h, uint64(16+len(newMdat)))
		rest = append(append(rest, h...), newMdat...)
	} else {
		rest = appendFMP4Box(rest, "mdat", newMdat)
	}
	return lead, rest, true
}

// cutAt closes the current segment at a boundary fragment and opens the next.
// Returns (doneAll, aborted).
func (s *fmp4Split) cutAt() (bool, bool) {
	s.closeCur(true)
	if s.spec.LastIdx >= 0 && s.curIdx >= s.spec.LastIdx {
		return true, false
	}
	if !s.openSegment(s.curIdx + 1) {
		return false, true
	}
	return false, false
}

// openSegment starts writing segment i. Returns false when Pace aborts the run
// or the file cannot be created.
func (s *fmp4Split) openSegment(i int) bool {
	if s.spec.Pace != nil && !s.spec.Pace(i) {
		return false
	}
	f, err := os.Create(filepath.Join(s.spec.Dir, s.spec.Name(i)+".part"))
	if err != nil {
		return false
	}
	s.cur = f
	s.curIdx = i
	s.writing = true
	return true
}

func (s *fmp4Split) write(hdr, body []byte) error {
	if _, err := s.cur.Write(hdr); err != nil {
		return err
	}
	_, err := s.cur.Write(body)
	return err
}

// closeCur closes the open segment file; final renames it into place and
// reports it produced.
func (s *fmp4Split) closeCur(final bool) {
	if s.cur == nil {
		return
	}
	s.cur.Close()
	s.cur = nil
	s.writing = false
	if final {
		name := s.spec.Name(s.curIdx)
		if os.Rename(filepath.Join(s.spec.Dir, name+".part"), filepath.Join(s.spec.Dir, name)) == nil {
			if s.spec.OnSeg != nil {
				s.spec.OnSeg(s.curIdx)
			}
		}
	}
}

// finishEOF handles end-of-stream: the open segment stays ".part" for the
// caller to finalize (clean exit) or discard (killed run). A box cut short by
// the end of the stream (a killed run) is EOF too - the tail is then
// truncated, and only the caller knows from the exit status not to keep it.
func (s *fmp4Split) finishEOF(err error) (int, error) {
	tail := -1
	if s.cur != nil {
		tail = s.curIdx
		s.closeCur(false)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return tail, nil
	}
	return tail, err
}

// readFMP4BoxHeader reads one top-level box header, returning its type, the
// raw header bytes (8, or 16 with a 64-bit size) and the box's total size.
func readFMP4BoxHeader(br *bufio.Reader) (typ string, hdr []byte, size int64, err error) {
	var h [16]byte
	if _, err = io.ReadFull(br, h[:8]); err != nil {
		return "", nil, 0, err
	}
	typ = string(h[4:8])
	size = int64(binary.BigEndian.Uint32(h[0:4]))
	n := 8
	switch size {
	case 1:
		if _, err = io.ReadFull(br, h[8:16]); err != nil {
			return "", nil, 0, err
		}
		size = int64(binary.BigEndian.Uint64(h[8:16]))
		n = 16
	case 0:
		return "", nil, 0, fmt.Errorf("fmp4: %q box runs to end of stream (unsupported in a fragmented stream)", typ)
	}
	if size < int64(n) {
		return "", nil, 0, fmt.Errorf("fmp4: %q box size %d is smaller than its header", typ, size)
	}
	return typ, append([]byte(nil), h[:n]...), size, nil
}

// readFMP4Body reads a buffered metadata box's payload.
func readFMP4Body(br *bufio.Reader, hdr []byte, size int64) ([]byte, error) {
	n := size - int64(len(hdr))
	if n > maxFMP4MetaBox {
		return nil, fmt.Errorf("fmp4: %d-byte metadata box exceeds the %d-byte bound", n, maxFMP4MetaBox)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(br, body); err != nil {
		return nil, err
	}
	return body, nil
}

// forEachFMP4Box walks the child boxes of a container payload, calling fn with
// each child's type and payload. A malformed size ends the walk.
func forEachFMP4Box(b []byte, fn func(typ string, payload []byte)) {
	for len(b) >= 8 {
		size := uint64(binary.BigEndian.Uint32(b[0:4]))
		typ := string(b[4:8])
		hdr := uint64(8)
		switch size {
		case 1:
			if len(b) < 16 {
				return
			}
			size = binary.BigEndian.Uint64(b[8:16])
			hdr = 16
		case 0:
			size = uint64(len(b))
		}
		if size < hdr || size > uint64(len(b)) {
			return
		}
		fn(typ, b[hdr:size])
		b = b[size:]
	}
}
