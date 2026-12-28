package localhls

import "testing"

// A quality names a 16:9 box, not a height: a scope film shrinks by its width.
func TestFitBox(t *testing.T) {
	for _, c := range []struct{ w, h, label, ww, wh int }{
		{1920, 800, 720, 1280, 534},  // 2.4:1 film: width-bound, not 1728x720
		{1920, 1080, 720, 1280, 720}, // 16:9
		{1920, 800, 240, 426, 178},
		{1440, 1080, 720, 960, 720},  // 4:3: height-bound
		{1280, 720, 1080, 1280, 720}, // never upscales
	} {
		if w, h := fitBox(c.w, c.h, c.label); w != c.ww || h != c.wh {
			t.Errorf("fitBox(%dx%d, %dp) = %dx%d, want %dx%d", c.w, c.h, c.label, w, h, c.ww, c.wh)
		}
	}
	if !FitsBox(1920, 800, 1080) || FitsBox(1920, 800, 720) {
		t.Error("FitsBox: a 1920x800 frame fits the 1080p box and not the 720p one")
	}
}

// Every rung is a real downscale and a real saving: at most 80% of the level
// above it, or a lower quality is not worth choosing.
func TestLadderStepsDown(t *testing.T) {
	cases := []struct {
		name       string
		w, h       int
		fps        float64
		kbps       int
		src, out   string
		top        int
		wantLabels []int
	}{
		// An x265 film (1920x800, ~1950 kbps): 1080p already fits.
		{"hevc scope film", 1920, 800, 23.976, 1950, "hevc", "hevc", 2118, []int{720, 480, 360, 240}},
		{"h264 1080p", 1920, 1080, 24, 7300, "h264", "h264", 7500, []int{720, 480, 360, 240}},
		// A 720p source gets no 720p rung (not a downscale).
		{"h264 720p", 1280, 720, 23.976, 2500, "h264", "h264", 2600, []int{480, 360, 240}},
		{"hevc 4k", 3840, 2160, 23.976, 15000, "hevc", "hevc", 15200, []int{1080, 720, 480, 360, 240}},
	}
	for _, c := range cases {
		lad := Ladder(c.w, c.h, c.fps, c.kbps, c.src, c.out, c.top)
		if len(lad) != len(c.wantLabels) {
			t.Errorf("%s: %d rungs %+v, want labels %v", c.name, len(lad), lad, c.wantLabels)
			continue
		}
		prev := float64(c.top)
		for i, r := range lad {
			if r.Label != c.wantLabels[i] {
				t.Errorf("%s: rung %d label %d, want %d", c.name, i, r.Label, c.wantLabels[i])
			}
			total := float64(r.VideoKbps + r.AudioKbps)
			if total > 0.8*prev {
				t.Errorf("%s: %dp costs %.0f kbps, more than 80%% of the %.0f above it", c.name, r.Label, total, prev)
			}
			if r.MaxKbps <= r.VideoKbps || r.BufKbps <= r.MaxKbps {
				t.Errorf("%s: %dp rate control %+v: want target < peak < buffer", c.name, r.Label, r)
			}
			if r.Width%2 != 0 || r.Height%2 != 0 {
				t.Errorf("%s: %dp frame %dx%d must be even", c.name, r.Label, r.Width, r.Height)
			}
			prev = total
		}
	}
}

// An HEVC rung needs fewer bits than an H.264 one of the same frame.
func TestRenditionCodecCost(t *testing.T) {
	h := renditionFor(480, 1920, 1080, 24, 0, "h264", "h264")
	x := renditionFor(480, 1920, 1080, 24, 0, "h264", "hevc")
	if x.VideoKbps >= h.VideoKbps {
		t.Errorf("hevc 480p %d kbps should undercut h264 %d kbps", x.VideoKbps, h.VideoKbps)
	}
	// A full-resolution re-encode keeps the (even) source frame.
	if r := renditionFor(0, 1919, 799, 24, 3000, "hevc", "h264"); r.Width != 1920 || r.Height != 800 {
		t.Errorf("full-resolution rendition frame %dx%d, want 1920x800", r.Width, r.Height)
	}
}
