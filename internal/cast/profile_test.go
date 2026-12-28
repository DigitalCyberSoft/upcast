package cast

import (
	"encoding/json"
	"testing"
)

// TestMediaProfileJSON checks the default receiver profile marshals to the
// reference shape: codec names as bare strings vs arrays, the h264 entry's
// extended fields, and the fixed caps from the reference implementation.
func TestMediaProfileJSON(t *testing.T) {
	p := DefaultReceiverMediaProfile()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal profile: %v", err)
	}
	s := string(b)

	for _, want := range []string{
		// hls-ao/hls-fo included so a cast target can transcode an audio-only
		// case (e.g. E-AC3) over HLS instead of failing cannot-start-hls (refs #47).
		`"protocols":{"direct":["http"],"transcode":["hls-av","hls-vo","hls-ao","hls-fo"]}`,
		`"hlsTranscodeAlways":false`,
		`"maxFps":30`,
		`"maxDpbMbs":34816`,
		`"fourCC":[0,828601953]`,
		`"pixelFormats":["yuv420p","yuvj420p"]`,
		`"name":["h264","x264"]`,
		`"name":"vp8"`,
		`"name":"vp9"`,
		`"surround":true`,
		`"maxChannels":2`,
		`"sampleRates":[44100,48000,96000]`,
		`"formats":["matroska,webm","mov,mp4,m4a,3gp,3g2,mj2","mp3","ogg","flac"]`,
		`"maxBitrate":5242880`,
		`"maxTrackInterlacementSpread":983040`,
	} {
		if !jsonContains(s, want) {
			t.Errorf("profile JSON missing %s\nfull: %s", want, s)
		}
	}
}

// TestCodecNameMarshaling pins the bare-string-vs-array behaviour.
func TestCodecNameMarshaling(t *testing.T) {
	one, err := json.Marshal(CodecName{"vp8"})
	if err != nil {
		t.Fatal(err)
	}
	if string(one) != `"vp8"` {
		t.Errorf("single codec name = %s, want \"vp8\"", one)
	}
	many, err := json.Marshal(CodecName{"h264", "x264"})
	if err != nil {
		t.Fatal(err)
	}
	if string(many) != `["h264","x264"]` {
		t.Errorf("multi codec name = %s, want [\"h264\",\"x264\"]", many)
	}
}

// TestSurroundMediaProfileJSON checks the AC3-capable profile (the
// reference's profile "l") marshals with the ac3 audio codec advertised as
// surround + surroundOnly, the extra hls-ao/hls-fo transcode protocols,
// hlsTranscodeAlways, and without the vp9/opus entries of profile "d".
func TestSurroundMediaProfileJSON(t *testing.T) {
	p := SurroundReceiverMediaProfile()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal profile: %v", err)
	}
	s := string(b)

	for _, want := range []string{
		`"transcode":["hls-av","hls-vo","hls-ao","hls-fo"]`,
		`"hlsTranscodeAlways":true`,
		// Single-codec names marshal as bare strings (CodecName rule).
		`"name":"ac3","surround":true,"surroundOnly":true`,
		`"name":"vp8"`,
		`"maxChannels":2`,
	} {
		if !jsonContains(s, want) {
			t.Errorf("profile JSON missing %s\nfull: %s", want, s)
		}
	}
	for _, notWant := range []string{
		`"name":"vp9"`,
		`"name":"opus"`,
	} {
		if jsonContains(s, notWant) {
			t.Errorf("profile JSON should not contain %s\nfull: %s", notWant, s)
		}
	}
	// The default profile stays untouched: no ac3 anywhere.
	d := DefaultReceiverMediaProfile()
	db, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal default profile: %v", err)
	}
	if jsonContains(string(db), `"name":"ac3"`) {
		t.Errorf("default profile must not advertise ac3\nfull: %s", db)
	}
}

func jsonContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
