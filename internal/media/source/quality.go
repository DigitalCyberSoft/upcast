package source

import (
	"math"
	"slices"
	"strconv"
)

// QualityPreset is a choice of the quality menu.
type QualityPreset struct {
	Identifier      string
	LocalizableName string // the key of its name in the translations
	VideoMaxWidth   int
	VideoMaxHeight  int
	VideoBitrate    int
	AudioBitrate    int
	Original        bool
	Recommended     bool
	Selected        bool
}

// qualityPresets are the choices, best first. The first is the file as it is.
var qualityPresets = []QualityPreset{
	{Identifier: original, LocalizableName: "quality_preset_original", Original: true},
	preset("720p", 1280, 720, 6<<20, 224<<10),
	preset("576p", 720, 576, 5<<20, 224<<10),
	preset("480p", 854, 480, 4<<20, 192<<10),
	preset("360p", 640, 360, 2<<20, 128<<10),
	preset("240p", 426, 240, 512<<10, 64<<10),
}

const original = "Original"

func preset(id string, width, height, video, audio int) QualityPreset {
	return QualityPreset{Identifier: id, LocalizableName: "quality_preset_" + id, VideoMaxWidth: width, VideoMaxHeight: height, VideoBitrate: video, AudioBitrate: audio}
}

// PresetByID is the preset of that name, nil when there is none.
func PresetByID(identifier string) *QualityPreset {
	if i := slices.IndexFunc(qualityPresets, func(p QualityPreset) bool { return p.Identifier == identifier }); i >= 0 {
		return &qualityPresets[i]
	}
	return nil
}

// presetsFor lists the choices for a picture this size, none larger than it, with one selected, and
// where that is in the list; -1 when the picture is too small for it.
func presetsFor(width, height int, selected string) ([]QualityPreset, int) {
	list, at := []QualityPreset{}, -1
	for _, p := range qualityPresets {
		if width*height < p.VideoMaxWidth*p.VideoMaxHeight {
			continue
		}
		if p.Identifier == selected {
			p.Recommended, p.Selected = true, true
			at = len(list)
		}
		list = append(list, p)
	}
	return list, at
}

// rung is a quality of a cast that adapts to the network.
type rung struct {
	VideoBitrate   int
	AudioBitrate   int
	VideoMaxHeight int
}

// hlsLadder are the qualities below the main one, best first.
var hlsLadder = []rung{
	{VideoBitrate: 4000000, AudioBitrate: 224000, VideoMaxHeight: 720},
	{VideoBitrate: 2000000, AudioBitrate: 192000, VideoMaxHeight: 480},
	{VideoBitrate: 1000000, AudioBitrate: 128000, VideoMaxHeight: 360},
	{VideoBitrate: 512000, AudioBitrate: 96000, VideoMaxHeight: 240},
}

// AspectString is a size as ffmpeg and playlists write it, "1280x720".
func AspectString(w, h int) string { return strconv.Itoa(w) + "x" + strconv.Itoa(h) }

// resized is the other side of a picture when one side goes from old to size. It is even, as the
// encoder halves the colour.
func resized(side, old, size int) int {
	n := int(math.Round(float64(side) / float64(old) * float64(size)))
	return n - n%2
}

// ScaleToCap makes a picture capHeight high if it is higher, in the same shape.
func ScaleToCap(w, h, capHeight int) (int, int) {
	if h <= capHeight {
		return w, h
	}
	return resized(w, h, capHeight), capHeight
}

// ScaleToFit makes a picture fit into a box if it is larger, in the same shape.
func ScaleToFit(w, h, maxW, maxH int) (int, int) {
	w, h = ScaleToCap(w, h, maxH)
	if w > maxW {
		w, h = maxW, resized(h, w, maxW)
	}
	return w, h
}

// ScaleStretch is how much a picture that fits into a screen has to be stretched, across and down,
// to fill it.
func ScaleStretch(w, h, screenW, screenH int) (float64, float64) {
	fit := math.Min(float64(screenW)/float64(w), float64(screenH)/float64(h))
	return float64(screenW) / math.Round(fit*float64(w)), float64(screenH) / math.Round(fit*float64(h))
}
