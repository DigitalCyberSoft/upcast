package transcode

import (
	"encoding/binary"
	"slices"
)

// The settings an HEVC decoder needs (VPS, SPS, PPS) go into the init segment, where ffmpeg writes
// those it asked the encoder for. A GPU driver may use others and write them into the stream: Mesa
// 26.3 does, and with ffmpeg's in the header every picture was broken. So an HEVC encode is tagged
// hev1, which makes the muxer leave the ones of the stream where they are, before every keyframe, and
// the init segment gets those and the tag that players expect, hvc1.

const (
	hevcVPS = 32
	hevcPPS = 34
)

// hevcInit returns init with the settings that are in sample, the start of the first one of the video
// track. It is returned as it is when that track is not tagged hev1.
func hevcInit(init, sample []byte) []byte {
	sets := hevcParameterSets(sample)
	return editBox(init, []string{"moov", "trak", "mdia", "minf", "stbl", "stsd", "hev1"}, func(entry []byte) []byte {
		copy(entry[4:8], "hvc1")
		if len(sets) == 0 {
			return entry
		}
		return editBox(entry, []string{"hvc1", "hvcC"}, func(box []byte) []byte { return hvcCWith(box, sets) })
	})
}

// hevcParameterSets are the VPS, SPS and PPS before the first slice of a sample, whose units each
// have their length in the four bytes before them. The sample may be cut short.
func hevcParameterSets(sample []byte) [][]byte {
	var sets [][]byte
	for len(sample) > 5 {
		n := int(binary.BigEndian.Uint32(sample))
		if n < 2 || n > len(sample)-4 {
			break
		}
		unit := sample[4 : 4+n]
		if t := unit[0] >> 1 & 0x3F; t < hevcVPS {
			break // the picture itself
		} else if t <= hevcPPS {
			sets = append(sets, unit)
		}
		sample = sample[4+n:]
	}
	return sets
}

// hvcCWith is a hvcC box with other parameter sets.
func hvcCWith(box []byte, sets [][]byte) []byte {
	const fixed = 8 + 22 // the header of the box, and what comes before the number of arrays
	if len(box) < fixed+1 {
		return box
	}
	out := append(slices.Clone(box[:fixed]), 0)
	for t := byte(hevcVPS); t <= hevcPPS; t++ {
		var units []byte
		n := 0
		for _, s := range sets {
			if s[0]>>1&0x3F == t {
				units = append(binary.BigEndian.AppendUint16(units, uint16(len(s))), s...)
				n++
			}
		}
		if n == 0 {
			return box // not a whole set of them: what the encoder was asked for is the better guess
		}
		out[fixed]++
		out = append(out, 0x80|t) // all of this kind are here
		out = append(binary.BigEndian.AppendUint16(out, uint16(n)), units...)
	}
	return out
}

// editBox replaces the boxes at path, and corrects the sizes of those they are in.
func editBox(b []byte, path []string, edit func(box []byte) []byte) []byte {
	var out []byte
	for len(b) >= 8 {
		n := int(binary.BigEndian.Uint32(b))
		if n < 8 || n > len(b) {
			break // to its end, or one with a long size: neither is in an init segment
		}
		box := b[:n]
		b = b[n:]
		if string(box[4:8]) == path[0] {
			if len(path) == 1 {
				box = edit(slices.Clone(box))
			} else if inner := 8 + fieldsBefore(path[0]); inner <= len(box) {
				box = append(slices.Clone(box[:inner]), editBox(box[inner:], path[1:], edit)...)
			}
			binary.BigEndian.PutUint32(box, uint32(len(box)))
		}
		out = append(out, box...)
	}
	return append(out, b...)
}

// fieldsBefore is how much a box has before the boxes in it.
func fieldsBefore(typ string) int {
	switch typ {
	case "stsd":
		return 8
	case "hev1", "hvc1":
		return 78
	}
	return 0
}
