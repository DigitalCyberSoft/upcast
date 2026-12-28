package localhls

// ladder.go: the adaptive-bitrate ladder (the renditions offered below the
// source) and the rate control of every re-encode.
//
// A lower quality used to be a height-only cap encoded at a fixed QP with no
// bitrate ceiling. On a scope film (1920x800) "720p" was 1728x720, barely smaller
// than the source, and H.264 at QP 28 from an efficient x265 original measured
// 2023 kbps against the original's 2125. Now each rung fits a real 16:9 box
// (720p = 1280x720, so that film gets 1280x534) and runs VBR with a target tied
// to its pixel rate and capped relative to the source, so every step down is a
// real saving. The rungs of one title share its codec family: hls.js only
// switches between levels of one codec set, so an HEVC original gets HEVC rungs
// (which also need ~35% fewer bits than H.264 for the same picture).

import (
	"fmt"
	"math"
	"strings"
)

// Rendition is one rung: the frame a re-encode scales to and its rate control.
type Rendition struct {
	Label     int // nominal quality (720, 480, ...), the ?maxh that selects it; 0 = the source frame
	Width     int
	Height    int
	VideoKbps int // VBR target
	MaxKbps   int // VBR peak (-maxrate), the basis of the playlist's BANDWIDTH
	BufKbps   int // VBV buffer (-bufsize)
	AudioKbps int
}

// ladderLabels are the rungs offered below a source, highest first.
var ladderLabels = []int{1080, 720, 480, 360, 240}

// boxWidth is the 16:9 width of a nominal quality: a rung fits its frame inside
// boxWidth(label) x label, the way streaming services name their renditions.
func boxWidth(label int) int {
	switch label {
	case 2160:
		return 3840
	case 1440:
		return 2560
	case 1080:
		return 1920
	case 720:
		return 1280
	case 540:
		return 960
	case 480:
		return 854
	case 360:
		return 640
	case 240:
		return 426
	}
	return int(math.Round(float64(label) * 16 / 9))
}

// even rounds to the nearest even integer, at least 2: 4:2:0 video needs even
// dimensions.
func even(v float64) int {
	n := int(math.Round(v/2)) * 2
	if n < 2 {
		n = 2
	}
	return n
}

// fitBox scales srcW x srcH to fit inside label's 16:9 box, keeping the aspect
// ratio and never upscaling. Unknown geometry (0) keeps the old height-only cap
// (width 0 = let the scaler derive it).
func fitBox(srcW, srcH, label int) (w, h int) {
	if srcW <= 0 || srcH <= 0 {
		return 0, label
	}
	s := math.Min(float64(boxWidth(label))/float64(srcW), float64(label)/float64(srcH))
	if s > 1 {
		s = 1
	}
	return even(float64(srcW) * s), even(float64(srcH) * s)
}

// FitsBox reports whether a srcW x srcH frame already fits label's box, so a cap
// at that quality downscales nothing (a copy can serve it unchanged).
func FitsBox(srcW, srcH, label int) bool {
	if srcW <= 0 || srcH <= 0 || label <= 0 {
		return false
	}
	return srcW <= boxWidth(label) && srcH <= label
}

// codecCost is the bitrate a codec needs for a given picture quality relative to
// H.264 (the usual rule of thumb: HEVC and VP9 ~35% less, AV1 ~45% less).
func codecCost(codec string) float64 {
	switch strings.ToLower(codec) {
	case "hevc", "h265":
		return 0.65
	case "av1":
		return 0.55
	case "vp9":
		return 0.7
	case "mpeg2video":
		return 2.0
	case "mpeg4", "msmpeg4v3":
		return 1.4
	case "vc1", "wmv3":
		return 1.3
	}
	return 1.0
}

// rungBPP is the H.264 bits per pixel per frame a rung of height h targets:
// smaller frames need a little more per pixel to hold detail.
func rungBPP(h int) float64 {
	switch {
	case h >= 1000:
		return 0.075
	case h >= 700:
		return 0.08
	case h >= 460:
		return 0.09
	case h >= 340:
		return 0.10
	}
	return 0.12
}

// rungFloorKbps is the H.264 bitrate below which a rung of height h falls apart.
func rungFloorKbps(h int) float64 {
	switch {
	case h >= 1000:
		return 1200
	case h >= 700:
		return 600
	case h >= 460:
		return 350
	case h >= 340:
		return 220
	}
	return 140
}

// rungAudioKbps is a rung's stereo AAC bitrate: full at 720p and above, trimmed
// where the audio would otherwise be a big share of a small stream.
func rungAudioKbps(h int) int {
	switch {
	case h >= 700:
		return 128
	case h >= 340:
		return 96
	}
	return 64
}

// renditionFor computes the re-encode of a srcW x srcH source (fps, srcKbps of
// srcCodec video) at label (0 = the source frame, a full-resolution re-encode),
// encoded as outCodec.
func renditionFor(label, srcW, srcH int, fps float64, srcKbps int, srcCodec, outCodec string) Rendition {
	r := Rendition{Label: label}
	if label > 0 {
		r.Width, r.Height = fitBox(srcW, srcH, label)
	} else if srcW > 0 && srcH > 0 {
		r.Width, r.Height = even(float64(srcW)), even(float64(srcH))
	}
	h := r.Height
	if h <= 0 {
		h = label
	}
	if h <= 0 {
		h = 1080
	}
	r.AudioKbps = rungAudioKbps(h)
	cost := codecCost(outCodec)
	f := fps
	if f <= 0 {
		f = 24
	}
	if f > 30 {
		f = 30 * 1.3 // high frame rates need more bits, but not proportionally more
	}
	px := float64(r.Width * r.Height)
	if px <= 0 {
		px = float64(boxWidth(h) * h)
	}
	target := px * f * rungBPP(h) * cost / 1000
	if srcKbps > 0 && srcW > 0 && srcH > 0 {
		// Never spend more than the source carries at this size: its bitrate scaled by
		// the pixel ratio (^0.75: bits do not scale linearly with pixels) and carried
		// into the output codec's efficiency. This keeps every rung a real step down.
		rel := float64(srcKbps) * math.Pow(px/float64(srcW*srcH), 0.75) * cost / codecCost(srcCodec)
		if rel < target {
			target = rel
		}
	}
	if fl := rungFloorKbps(h) * cost; target < fl {
		target = fl
	}
	r.VideoKbps = int(math.Round(target))
	r.MaxKbps = int(math.Round(target * 1.5))
	r.BufKbps = int(math.Round(target * 2))
	return r
}

// Ladder returns the rungs to offer below a source whose top level costs topKbps
// (video + audio), highest first. Each fits a real 16:9 box clearly smaller than
// the source frame and costs at most 80% of the level above it, so every step
// down is a real saving; outCodec is the rungs' codec (the source's family).
func Ladder(srcW, srcH int, fps float64, srcKbps int, srcCodec, outCodec string, topKbps int) []Rendition {
	if srcW <= 0 || srcH <= 0 {
		return nil
	}
	var out []Rendition
	prev := float64(topKbps)
	for _, label := range ladderLabels {
		r := renditionFor(label, srcW, srcH, fps, srcKbps, srcCodec, outCodec)
		if float64(r.Width*r.Height) >= 0.8*float64(srcW*srcH) {
			continue // not a real downscale of this source
		}
		total := float64(r.VideoKbps + r.AudioKbps)
		if prev > 0 && total > 0.8*prev {
			continue
		}
		out = append(out, r)
		prev = total
	}
	return out
}

// Variant describes a plan as one level of a master playlist.
type Variant struct {
	Bandwidth        int // peak bits/s (video + audio + container), the HLS BANDWIDTH
	AverageBandwidth int // bits/s over the title, AVERAGE-BANDWIDTH
	Width, Height    int
	Codecs           string
	FrameRate        float64
}

// Variant reports this plan's master-playlist attributes. A copy delivers the
// source as it is (its average rate is the source's; its peak is estimated, since
// the keyframe probe reads no packet sizes); a re-encode runs its rendition's VBR.
func (p *Plan) Variant() Variant {
	overhead := 1.08 // MPEG-TS packetization
	if p.delivery.fmp4() {
		overhead = 1.02
	}
	v := Variant{FrameRate: p.SrcFPS}
	audio := 0
	if p.HasAudio {
		audio = targetAudioKbps
	}
	switch p.delivery {
	case CopyTS, CopyFMP4:
		v.Width, v.Height = p.SrcWidth, p.SrcHeight
		avg := float64(p.SrcVideoKbps + audio)
		v.AverageBandwidth = int(avg * overhead * 1000)
		v.Bandwidth = int((float64(p.SrcVideoKbps)*1.3 + float64(audio)) * overhead * 1000)
		v.Codecs = p.sourceCodecString()
	default:
		if p.HasAudio {
			audio = p.rend.AudioKbps
		}
		v.Width, v.Height = p.rend.Width, p.rend.Height
		v.AverageBandwidth = int(float64(p.rend.VideoKbps+audio) * overhead * 1000)
		v.Bandwidth = int(float64(p.rend.MaxKbps+audio) * overhead * 1000)
		if p.delivery == EncodeFMP4 && RungCodec(p.VideoCodec) == "hevc" {
			v.Codecs = hevcCodecString(1, 0, levelForHeight(p.rend.Height, true))
		} else {
			v.Codecs = fmt.Sprintf("avc1.6400%02x", levelForHeight(p.rend.Height, false))
		}
	}
	if p.HasAudio {
		if v.Codecs != "" {
			v.Codecs += ","
		}
		v.Codecs += "mp4a.40.2"
	}
	return v
}

// sourceCodecString is the RFC 6381 codec of the copied source video.
func (p *Plan) sourceCodecString() string {
	switch strings.ToLower(p.VideoCodec) {
	case "hevc", "h265":
		prof := 1
		if strings.Contains(p.SrcProfile, "10") {
			prof = 2
		}
		return hevcCodecString(prof, 0, p.SrcLevel)
	case "h264", "avc1":
		pid := 0x64 // High
		switch {
		case strings.HasPrefix(p.SrcProfile, "Constrained Baseline"), strings.HasPrefix(p.SrcProfile, "Baseline"):
			pid = 0x42
		case strings.HasPrefix(p.SrcProfile, "Main"):
			pid = 0x4d
		case strings.HasPrefix(p.SrcProfile, "High 10"):
			pid = 0x6e
		}
		lvl := p.SrcLevel
		if lvl <= 0 {
			lvl = 40
		}
		return fmt.Sprintf("avc1.%02x00%02x", pid, lvl)
	case "av1":
		return "av01.0.08M.08"
	}
	return ""
}

// hevcCodecString renders hvc1.<profile>.<compat>.L<level>.B0. level is the
// level_idc (30 x the level number, as ffprobe reports it); 0 picks 4.0.
func hevcCodecString(profile, _ int, level int) string {
	compat := 6 // Main: compatible with Main and Main10
	if profile == 2 {
		compat = 4
	}
	if level <= 0 {
		level = 120
	}
	return fmt.Sprintf("hvc1.%d.%d.L%d.B0", profile, compat, level)
}

// levelForHeight is a conservative codec level for a rung's frame: the HEVC
// level_idc (30 x level) or the H.264 level_idc (10 x level).
func levelForHeight(h int, hevc bool) int {
	switch {
	case h > 1088:
		if hevc {
			return 153
		}
		return 51
	case h > 720:
		if hevc {
			return 120
		}
		return 40
	case h > 480:
		if hevc {
			return 93
		}
		return 31
	}
	if hevc {
		return 90
	}
	return 30
}
