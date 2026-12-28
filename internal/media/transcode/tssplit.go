package transcode

// tssplit.go cuts a CONTINUOUS MPEG-TS stream (a StreamRun's stdout) into the
// exact segments of a fixed map. ffmpeg's own segmenters cut relative to each
// run's start and land input seeks on container cue points, so restarted runs
// can never reproduce a fixed segment map; this splitter makes the cuts
// deterministic instead: a segment boundary is the first keyframe PES of the
// cut stream whose PTS reaches the map boundary, regardless of where the run
// started. Extra pre-roll from a cue-early seek is dropped before the first
// boundary, so segment i always begins at the map's Start(i).
//
// Each segment file is written as "<name>.part" and renamed into place when
// its end boundary is cut (OnSeg fires then). The tail segment open at EOF
// stays ".part": the caller finalizes it only when the run exited cleanly
// (a killed run leaves a truncated tail that must not be cached).

import (
	"bufio"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
)

const tsPacketSize = 188

// SplitSpec configures one split run.
type SplitSpec struct {
	Dir      string              // segment files land here
	Name     func(i int) string  // file name of segment i (e.g. c%010d.ts)
	FirstIdx int                 // index of the first segment this run emits
	StartAt  float64             // drop stream data until a cut-point with PTS >= StartAt-Tol
	EndAt    func(i int) float64 // absolute end of segment i; +Inf = ends only at EOF
	LastIdx  int                 // stop after cutting this segment's end; -1 = run to EOF
	Tol      float64             // boundary tolerance in seconds (0 = default 0.05)
	Pace     func(next int) bool // called before opening segment `next`; false aborts
	OnSeg    func(i int)         // segment i completed and renamed into place
	// AlignAudio (fMP4 only) cuts the audio where each segment starts showing
	// pictures instead of where the muxer flushed it (see fmp4split.go).
	AlignAudio bool
}

// SplitTS consumes r until EOF (or abort) cutting segments per spec.
// Returns the index of the segment left open as ".part" at EOF (-1 if none)
// and the first write/read error (io.EOF is not an error).
func SplitTS(r io.Reader, spec SplitSpec) (tailIdx int, err error) {
	if spec.Tol <= 0 {
		spec.Tol = 0.05
	}
	s := &tsSplit{spec: spec, br: bufio.NewReaderSize(r, 64*1024), pmtPID: -1, cutPID: -1}
	return s.run()
}

// FinalizeSegment renames a tail ".part" into its final segment name (the
// clean-exit path for the last segment of a run).
func FinalizeSegment(dir, name string) error {
	return os.Rename(filepath.Join(dir, name+".part"), filepath.Join(dir, name))
}

type tsSplit struct {
	spec SplitSpec
	br   *bufio.Reader

	patPkt  []byte // latest PAT packet (raw 188 bytes)
	pmtPkt  []byte // latest PMT packet
	pmtPID  int
	cutPID  int  // stream the boundaries are decided on (video, else audio)
	needKey bool // cut only at keyframe (RAI) packets (video)

	psiCC map[int]byte // continuity counters for rewritten PSI pids

	cur      *os.File
	curIdx   int
	writing  bool
	dropping bool
}

func (s *tsSplit) run() (int, error) {
	s.dropping = true
	s.curIdx = s.spec.FirstIdx
	s.psiCC = map[int]byte{}
	var pkt [tsPacketSize]byte
	for {
		if err := s.readPacket(pkt[:]); err != nil {
			return s.finishEOF(err)
		}
		pid := int(pkt[1]&0x1F)<<8 | int(pkt[2])
		pusi := pkt[1]&0x40 != 0

		// Track the latest PSI so every segment can start self-describing.
		switch {
		case pid == 0 && pusi:
			s.patPkt = append(s.patPkt[:0], pkt[:]...)
			s.parsePAT(pkt[:])
		case pid == s.pmtPID && pusi:
			s.pmtPkt = append(s.pmtPkt[:0], pkt[:]...)
			s.parsePMT(pkt[:])
		}

		if s.cutPID >= 0 && pid == s.cutPID && pusi {
			if pts, keyed, ok := s.pesPTS(pkt[:]); ok && (!s.needKey || keyed) {
				if s.dropping {
					if pts >= s.spec.StartAt-s.spec.Tol {
						if !s.openSegment(s.spec.FirstIdx) {
							return -1, nil // aborted by Pace
						}
						s.dropping = false
					}
				} else if pts >= s.endOf(s.curIdx)-s.spec.Tol {
					done, aborted := s.cutAt()
					if done || aborted {
						return -1, nil
					}
				}
			}
		}

		if s.writing {
			if err := s.writePacket(pkt[:], pid); err != nil {
				s.closeCur(false)
				return s.curIdx, err
			}
		}
	}
}

// readPacket reads one aligned TS packet, resyncing on a lost 0x47.
func (s *tsSplit) readPacket(pkt []byte) error {
	if _, err := io.ReadFull(s.br, pkt); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return io.EOF
		}
		return err
	}
	for pkt[0] != 0x47 {
		// Slide until the sync byte (defensive; ffmpeg output is aligned).
		i := 1
		for ; i < tsPacketSize; i++ {
			if pkt[i] == 0x47 {
				break
			}
		}
		if i == tsPacketSize {
			if _, err := io.ReadFull(s.br, pkt); err != nil {
				return io.EOF
			}
			continue
		}
		copy(pkt, pkt[i:])
		if _, err := io.ReadFull(s.br, pkt[tsPacketSize-i:]); err != nil {
			return io.EOF
		}
	}
	return nil
}

func (s *tsSplit) endOf(i int) float64 {
	if s.spec.EndAt == nil {
		return math.Inf(1)
	}
	return s.spec.EndAt(i)
}

// cutAt closes the current segment at a boundary packet and opens the next.
// Returns (doneAll, aborted).
func (s *tsSplit) cutAt() (bool, bool) {
	s.closeCur(true)
	if s.spec.LastIdx >= 0 && s.curIdx >= s.spec.LastIdx {
		return true, false
	}
	if !s.openSegment(s.curIdx + 1) {
		return false, true
	}
	return false, false
}

// openSegment starts writing segment i (PSI first). Returns false when Pace
// aborts the run (a superseded/stopped store).
func (s *tsSplit) openSegment(i int) bool {
	if s.spec.Pace != nil && !s.spec.Pace(i) {
		return false
	}
	name := s.spec.Name(i)
	f, err := os.Create(filepath.Join(s.spec.Dir, name+".part"))
	if err != nil {
		return false
	}
	s.cur = f
	s.curIdx = i
	s.writing = true
	// Self-describing head: the latest PAT+PMT (with our continuity counters).
	if s.patPkt != nil {
		s.injectPSI(s.patPkt)
	}
	if s.pmtPkt != nil {
		s.injectPSI(s.pmtPkt)
	}
	return true
}

func (s *tsSplit) injectPSI(src []byte) {
	var cp [tsPacketSize]byte
	copy(cp[:], src)
	pid := int(cp[1]&0x1F)<<8 | int(cp[2])
	cc := s.psiCC[pid]
	cp[3] = (cp[3] & 0xF0) | cc
	s.psiCC[pid] = (cc + 1) & 0x0F
	s.cur.Write(cp[:])
}

// writePacket forwards a stream packet into the current segment. PSI pids get
// their continuity counters rewritten to stay monotonic around our injected
// copies; media pids pass through untouched.
func (s *tsSplit) writePacket(pkt []byte, pid int) error {
	if pid == 0 || (s.pmtPID >= 0 && pid == s.pmtPID) {
		if pkt[3]&0x10 != 0 { // has payload: counter advances
			var cp [tsPacketSize]byte
			copy(cp[:], pkt)
			cc := s.psiCC[pid]
			cp[3] = (cp[3] & 0xF0) | cc
			s.psiCC[pid] = (cc + 1) & 0x0F
			_, err := s.cur.Write(cp[:])
			return err
		}
	}
	_, err := s.cur.Write(pkt)
	return err
}

// closeCur closes the open segment file; final renames it into place and
// reports it produced.
func (s *tsSplit) closeCur(final bool) {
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
// caller to finalize (clean exit) or discard (killed run).
func (s *tsSplit) finishEOF(err error) (int, error) {
	tail := -1
	if s.cur != nil {
		tail = s.curIdx
		s.closeCur(false)
	}
	if errors.Is(err, io.EOF) {
		return tail, nil
	}
	return tail, err
}

// --- PSI parsing ---------------------------------------------------------------

func (s *tsSplit) sectionStart(pkt []byte) int {
	off := 4
	if pkt[3]&0x20 != 0 { // adaptation field present
		off = 5 + int(pkt[4])
	}
	if off >= tsPacketSize {
		return -1
	}
	off += 1 + int(pkt[off]) // pointer_field
	if off >= tsPacketSize {
		return -1
	}
	return off
}

func (s *tsSplit) parsePAT(pkt []byte) {
	sec := s.sectionStart(pkt)
	if sec < 0 || pkt[sec] != 0x00 || sec+8 >= tsPacketSize {
		return
	}
	length := int(pkt[sec+1]&0x0F)<<8 | int(pkt[sec+2])
	end := sec + 3 + length - 4 // strip CRC
	for p := sec + 8; p+3 < end && p+3 < tsPacketSize; p += 4 {
		prog := int(pkt[p])<<8 | int(pkt[p+1])
		if prog == 0 {
			continue // network PID
		}
		s.pmtPID = int(pkt[p+2]&0x1F)<<8 | int(pkt[p+3])
		return
	}
}

func (s *tsSplit) parsePMT(pkt []byte) {
	sec := s.sectionStart(pkt)
	if sec < 0 || pkt[sec] != 0x02 || sec+12 >= tsPacketSize {
		return
	}
	length := int(pkt[sec+1]&0x0F)<<8 | int(pkt[sec+2])
	end := sec + 3 + length - 4
	if end > tsPacketSize {
		end = tsPacketSize
	}
	pil := int(pkt[sec+10]&0x0F)<<8 | int(pkt[sec+11])
	p := sec + 12 + pil
	videoPID, audioPID := -1, -1
	for p+4 < end {
		st := pkt[p]
		esPID := int(pkt[p+1]&0x1F)<<8 | int(pkt[p+2])
		esLen := int(pkt[p+3]&0x0F)<<8 | int(pkt[p+4])
		switch st {
		case 0x1B, 0x24, 0x01, 0x02, 0x10: // H.264, HEVC, MPEG video
			if videoPID < 0 {
				videoPID = esPID
			}
		case 0x0F, 0x11, 0x03, 0x04, 0x81, 0x06: // AAC, MP3, AC-3 flavors
			if audioPID < 0 {
				audioPID = esPID
			}
		}
		p += 5 + esLen
	}
	if videoPID >= 0 {
		s.cutPID = videoPID
		s.needKey = true
	} else if audioPID >= 0 {
		s.cutPID = audioPID
		s.needKey = false
	}
}

// pesPTS extracts (pts seconds, keyframe, ok) from a payload-start packet of
// the cut stream. keyframe is the adaptation field's random-access indicator
// (set by ffmpeg's muxer on key packets).
func (s *tsSplit) pesPTS(pkt []byte) (float64, bool, bool) {
	off := 4
	keyed := false
	if pkt[3]&0x20 != 0 {
		afLen := int(pkt[4])
		if afLen > 0 && 5 < tsPacketSize {
			keyed = pkt[5]&0x40 != 0
		}
		off = 5 + afLen
	}
	if off+13 >= tsPacketSize {
		return 0, keyed, false
	}
	p := pkt[off:]
	if p[0] != 0 || p[1] != 0 || p[2] != 1 {
		return 0, keyed, false
	}
	if p[7]&0x80 == 0 { // no PTS
		return 0, keyed, false
	}
	pts := (int64(p[9]>>1&0x07) << 30) |
		(int64(p[10]) << 22) |
		(int64(p[11]>>1) << 15) |
		(int64(p[12]) << 7) |
		int64(p[13]>>1)
	return float64(pts) / 90000.0, keyed, true
}
