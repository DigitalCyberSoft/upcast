package probe

import (
	"math"
	"testing"
)

func TestMissingAudio(t *testing.T) {
	for _, tc := range []struct {
		name string
		s    Stream
		want float64
	}{
		{"the film that drifted", Stream{CodecName: "aac", Profile: "LC", SampleRate: "48000", Duration: "6112.057000", NbFrames: "286169"}, 7.118},
		{"nothing missing", Stream{CodecName: "aac", Profile: "LC", SampleRate: "48000", Duration: "90.000000", NbFrames: "4220"}, 0},
		{"HE-AAC blocks are twice as long", Stream{CodecName: "aac", Profile: "HE-AAC", SampleRate: "48000", Duration: "100", NbFrames: "2344"}, 0},
		{"no block count (Matroska)", Stream{CodecName: "aac", Profile: "LC", SampleRate: "48000", Duration: "100"}, 0},
		{"a codec whose blocks vary", Stream{CodecName: "opus", SampleRate: "48000", Duration: "100", NbFrames: "10"}, 0},
		{"block length misjudged", Stream{CodecName: "aac", Profile: "LC", SampleRate: "48000", Duration: "100", NbFrames: "2344"}, 0},
	} {
		if got := tc.s.MissingAudio(); math.Abs(got-tc.want) > 0.002 {
			t.Errorf("%s: %.3f, want %.3f", tc.name, got, tc.want)
		}
	}
}
