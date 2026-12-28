package source

// segmap_test.go covers the fixed segment timeline of the seekable cast
// pipeline: keyframe-aligned boundary walking, index lookup, naming, and the
// VOD playlist rendering.

import (
	"math"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
)

func TestBuildSegMapWalksKeyframes(t *testing.T) {
	kf := []float64{0, 5.048, 8.76, 12.514, 14.641, 17.018, 19.312, 28.446}
	m := BuildSegMap(kf, 30)
	if m == nil {
		t.Fatal("BuildSegMap returned nil for valid inputs")
	}
	// Boundaries: 0, then the first keyframe >= prev+4 each time; 28.446 is
	// rejected (too close to the 30s end to open a segment).
	want := []float64{0, 5.048, 12.514, 17.018}
	if m.Count() != len(want) {
		t.Fatalf("Count = %d, want %d (starts=%v)", m.Count(), len(want), m.starts)
	}
	for i, w := range want {
		if m.Start(i) != w {
			t.Errorf("Start(%d) = %v, want %v", i, m.Start(i), w)
		}
	}
	if m.End(3) != 30 {
		t.Errorf("last End = %v, want the duration 30", m.End(3))
	}
	if m.MaxDur() != 30-17.018 {
		t.Errorf("MaxDur = %v, want %v", m.MaxDur(), 30-17.018)
	}
}

func TestSegMapIndexFor(t *testing.T) {
	m := BuildSegMap([]float64{0, 5, 10, 15, 20, 25}, 30)
	cases := []struct {
		t    float64
		want int
	}{
		{-1, 0}, {0, 0}, {4.9, 0}, {5, 1}, {7, 1}, {14.99, 2},
		{15, 3}, {29.9, 5}, {30, 5}, {99, 5},
	}
	for _, c := range cases {
		if got := m.IndexFor(c.t); got != c.want {
			t.Errorf("IndexFor(%v) = %d, want %d", c.t, got, c.want)
		}
	}
}

func TestGridSegMap(t *testing.T) {
	m := GridSegMap(10)
	if m.Count() != 2 || m.Start(1) != 4 || m.End(1) != 10 {
		t.Fatalf("GridSegMap(10): count=%d starts=%v", m.Count(), m.starts)
	}
	if GridSegMap(0) != nil {
		t.Error("GridSegMap(0) must be nil")
	}
}

func TestSegNameRoundtrip(t *testing.T) {
	if SegName(26) != "c0000000026.ts" {
		t.Fatalf("SegName(26) = %q", SegName(26))
	}
	if SegIndex(SegName(1234)) != 1234 {
		t.Errorf("roundtrip failed: %d", SegIndex(SegName(1234)))
	}
	for _, bad := range []string{"", "playlist", "c123.ts", "x0000000001.ts", "c000000000a.ts", "c0000000001.mp4"} {
		if SegIndex(bad) != -1 {
			t.Errorf("SegIndex(%q) = %d, want -1", bad, SegIndex(bad))
		}
	}
}

func TestWritePlaylistVOD(t *testing.T) {
	m := BuildSegMap([]float64{0, 5, 10}, 14)
	var b strings.Builder
	m.WritePlaylist(&b, func(i int) string { return "seg-" + SegName(i) })
	pl := b.String()
	for _, want := range []string{
		"#EXT-X-PLAYLIST-TYPE:VOD",
		"#EXT-X-ENDLIST",
		"#EXT-X-MEDIA-SEQUENCE:0",
		"#EXT-X-TARGETDURATION:5",
		"seg-c0000000000.ts",
		"seg-c0000000002.ts",
	} {
		if !strings.Contains(pl, want) {
			t.Errorf("playlist missing %q:\n%s", want, pl)
		}
	}
	if n := strings.Count(pl, "#EXTINF:"); n != m.Count() {
		t.Errorf("playlist has %d EXTINF, want %d", n, m.Count())
	}
	// Durations must sum to the media duration (the receiver's timeline).
	sum := 0.0
	for i := 0; i < m.Count(); i++ {
		sum += m.Dur(i)
	}
	if math.Abs(sum-14) > 1e-9 {
		t.Errorf("EXTINF sum = %v, want 14", sum)
	}
}

// A boundary on an open-GOP keyframe keeps its lead: the segment starts showing
// pictures that much before its keyframe, and is marked open. A closed keyframe,
// and a map built from plain timestamps, have neither.
func TestSegMapDisplayStarts(t *testing.T) {
	m := BuildSegMapKeyframes([]probe.Keyframe{{PTS: 0}, {PTS: 4.5, Lead: 0.167}, {PTS: 9}, {PTS: 13.2, Lead: 0.25}}, 20)
	if m.Count() != 4 {
		t.Fatalf("count %d, want 4", m.Count())
	}
	for i, want := range []float64{0, 4.333, 9, 12.95} {
		if got := m.DisplayStart(i); math.Abs(got-want) > 1e-9 {
			t.Errorf("DisplayStart(%d) = %v, want %v", i, got, want)
		}
	}
	if m.Start(1) != 4.5 || !m.Open(1) || m.Open(2) || !m.Open(3) || m.Open(0) {
		t.Errorf("starts/open flags wrong: start1 %v open %v %v %v %v", m.Start(1), m.Open(0), m.Open(1), m.Open(2), m.Open(3))
	}
	total := 0.0
	for i := 0; i < m.Count(); i++ {
		total += m.DisplayDur(i)
	}
	if math.Abs(total-20) > 1e-9 || math.Abs(m.DisplayDur(1)-(9-4.333)) > 1e-9 {
		t.Errorf("display spans sum to %v (want 20), segment 1 spans %v", total, m.DisplayDur(1))
	}
	plain := BuildSegMap([]float64{0, 4.5, 9}, 20)
	if plain.DisplayStart(1) != 4.5 || plain.Open(1) {
		t.Error("a map from plain timestamps has no leads")
	}
}
