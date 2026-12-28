package source

// segmap.go is the fixed segment timeline of the seekable cast pipeline: the
// whole media, 0..duration, divided into segments whose boundaries sit on
// source keyframes (or a fixed grid when there is no video). The map is built
// ONCE per load and never changes, so the receiver gets a complete VOD
// playlist up front (fetched once) and every ffmpeg (re)start reproduces the
// exact same segment files: segment i always holds [Start(i), End(i)).

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
)

// segTargetDuration is the minimum segment length: a boundary is placed on the
// first keyframe at least this far past the previous boundary. Real segment
// lengths range from this up to the source's largest keyframe gap.
const segTargetDuration = 4.0

// SegMap is the immutable segment timeline for one load.
type SegMap struct {
	starts []float64 // starts[i] = first PTS of segment i; starts[0] == 0
	leads  []float64 // leads[i] = starts[i]'s keyframe lead (probe.Keyframe); nil = all 0
	total  float64   // media duration; end of the last segment
}

// BuildSegMap walks the keyframe list into a boundary map. Returns nil when
// the inputs cannot produce a sane map (unknown duration, no keyframes).
func BuildSegMap(keyframes []float64, duration float64) *SegMap {
	kfs := make([]probe.Keyframe, len(keyframes))
	for i, k := range keyframes {
		kfs[i].PTS = k
	}
	return BuildSegMapKeyframes(kfs, duration)
}

// BuildSegMapKeyframes is BuildSegMap keeping each boundary keyframe's lead, so
// the map also knows when each segment's first picture is presented
// (DisplayStart) and which segments open on an open-GOP keyframe (Open).
func BuildSegMapKeyframes(keyframes []probe.Keyframe, duration float64) *SegMap {
	if duration <= 0 || len(keyframes) == 0 {
		return nil
	}
	kf := append([]probe.Keyframe(nil), keyframes...)
	sort.SliceStable(kf, func(a, b int) bool { return kf[a].PTS < kf[b].PTS })
	starts := []float64{0}
	leads := []float64{0}
	anyLead := false
	next := segTargetDuration
	for _, k := range kf {
		if k.PTS >= duration {
			break
		}
		if k.PTS >= next {
			// Don't open a boundary so close to the end that the tail segment
			// would be degenerate.
			if duration-k.PTS < segTargetDuration/2 {
				break
			}
			// A lead stays well inside the previous segment (a corrupt timestamp must
			// not reorder the display starts).
			lead := math.Max(0, math.Min(k.Lead, (k.PTS-starts[len(starts)-1])/2))
			starts = append(starts, k.PTS)
			leads = append(leads, lead)
			anyLead = anyLead || lead > 0
			next = k.PTS + segTargetDuration
		}
	}
	m := &SegMap{starts: starts, total: duration}
	if anyLead {
		m.leads = leads
	}
	return m
}

// GridSegMap is the fixed-interval map for media without video keyframes
// (audio-only): plain segTargetDuration steps.
func GridSegMap(duration float64) *SegMap {
	if duration <= 0 {
		return nil
	}
	starts := []float64{0}
	for t := segTargetDuration; t < duration-segTargetDuration/2; t += segTargetDuration {
		starts = append(starts, t)
	}
	return &SegMap{starts: starts, total: duration}
}

// Count is the number of segments.
func (m *SegMap) Count() int { return len(m.starts) }

// Start returns segment i's first timestamp.
func (m *SegMap) Start(i int) float64 {
	if i < 0 {
		return 0
	}
	if i >= len(m.starts) {
		return m.total
	}
	return m.starts[i]
}

// End returns segment i's end timestamp (the next segment's start; the media
// duration for the last segment).
func (m *SegMap) End(i int) float64 {
	if i < 0 {
		return 0
	}
	if i+1 < len(m.starts) {
		return m.starts[i+1]
	}
	return m.total
}

// Dur returns segment i's duration.
func (m *SegMap) Dur(i int) float64 { return m.End(i) - m.Start(i) }

// DisplayStart returns when segment i's first picture is presented: its opening
// keyframe's time less the keyframe's lead (Start for a closed keyframe, and for
// segment 0). A segment cut on the keyframe holds its leading pictures, which
// are presented before the keyframe, so a copy's segment i shows pictures over
// [DisplayStart(i), DisplayStart(i+1)); the last one runs to the duration.
func (m *SegMap) DisplayStart(i int) float64 {
	if i >= 0 && i < len(m.leads) {
		return m.Start(i) - m.leads[i]
	}
	return m.Start(i)
}

// DisplayDur is segment i's span on the display timeline.
func (m *SegMap) DisplayDur(i int) float64 {
	end := m.total
	if i+1 < len(m.starts) {
		end = m.DisplayStart(i + 1)
	}
	return end - m.DisplayStart(i)
}

// Open reports whether segment i opens on an open-GOP keyframe: its leading
// pictures are predicted from the previous segment, so a player switching into
// this segment from another rendition cannot decode them.
func (m *SegMap) Open(i int) bool { return i >= 0 && i < len(m.leads) && m.leads[i] > 0 }

// MaxDur returns the longest segment duration (the playlist TARGETDURATION).
func (m *SegMap) MaxDur() float64 {
	max := 0.0
	for i := range m.starts {
		if d := m.Dur(i); d > max {
			max = d
		}
	}
	return max
}

// Duration is the total media duration the map covers.
func (m *SegMap) Duration() float64 { return m.total }

// IndexFor returns the segment containing t (clamped to [0, Count-1]).
func (m *SegMap) IndexFor(t float64) int {
	if t <= 0 {
		return 0
	}
	// First start > t, minus one.
	i := sort.SearchFloat64s(m.starts, t)
	if i < len(m.starts) && m.starts[i] == t {
		return i
	}
	i--
	if i < 0 {
		i = 0
	}
	if i >= len(m.starts) {
		i = len(m.starts) - 1
	}
	return i
}

// SegName is the on-disk / playlist file name of segment i (the historical
// ssegment shape, so URLs and tooling stay identical).
func SegName(i int) string { return fmt.Sprintf("c%010d.ts", i) }

// SegIndex parses a SegName back to its index; -1 when the name is not a
// segment file name.
func SegIndex(name string) int {
	if !strings.HasPrefix(name, "c") || !strings.HasSuffix(name, ".ts") {
		return -1
	}
	digits := name[1 : len(name)-3]
	if len(digits) != 10 {
		return -1
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// WritePlaylist renders the complete VOD media playlist for this map: every
// segment 0..Count-1 with exact durations, ENDLIST terminated. The receiver
// fetches it once and gains the full seekable timeline (the fix for "the TV
// remote cannot seek and the on-screen clock starts at 0").
func (m *SegMap) WritePlaylist(b *strings.Builder, urlFor func(i int) string) {
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	b.WriteString("#EXT-X-TARGETDURATION:" + strconv.Itoa(int(math.Ceil(m.MaxDur()))) + "\n")
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	for i := 0; i < m.Count(); i++ {
		b.WriteString("#EXTINF:" + strconv.FormatFloat(m.Dur(i), 'f', 10, 64) + ",\n")
		b.WriteString(urlFor(i) + "\n")
	}
	b.WriteString("#EXT-X-ENDLIST\n")
}
