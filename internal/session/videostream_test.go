package session

// videostream_test.go covers the Videostream custom receiver (0A11BFA7) LOAD
// customData builder - the fields VideostreamMedia reads, and the premium
// (no free-tier throttle) posture.

import (
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media"
)

// TestVideostreamCustomDataEscapesTitle: the custom receiver renders title +
// subtitle via innerHTML (VideoView/AudioView), and both come from file +
// scraped metadata (untrusted), so they MUST be HTML-escaped before they enter
// customData or an <img onerror>/<svg onload> in a title executes on the
// receiver page. Escaping both neutralizes the markup and renders the literal
// characters correctly in an innerHTML text context.
func TestVideostreamCustomDataEscapesTitle(t *testing.T) {
	cs := newCastSessionForTracks(t)
	cs.ds.id = "sess-xyz"
	md := &media.MediaMetadata{
		Type:     "video",
		Title:    `<img src=x onerror=alert(1)>`,
		Subtitle: `Ep "1" & <b>bold</b>`,
		Duration: 10,
	}
	cd := cs.videostreamCustomData(md, "video/mp4", 0)
	title, _ := cd["title"].(string)
	// The angle brackets that would open a tag must be gone; the inert text
	// inside (onerror=alert...) is harmless once it can no longer form markup.
	if strings.ContainsAny(title, "<>") {
		t.Errorf("title reached customData with live angle brackets (XSS on the receiver): %q", title)
	}
	if !strings.Contains(title, "&lt;img") {
		t.Errorf("title should be HTML-escaped, got %q", title)
	}
	if sub, _ := cd["subtitle"].(string); strings.Contains(sub, "<b>") {
		t.Errorf("subtitle reached customData unescaped: %q", sub)
	}
}

// TestVideostreamCustomDataFields: the customData the custom receiver requires
// and reads. playerId + type are mandatory (VideostreamMedia.isSupported); the
// rest drive its loading / now-playing screens. hasSuperHLS must be ABSENT so
// the receiver stays on the full bitrate ladder (premium; it reads the field as
// `|| false`).
func TestVideostreamCustomDataFields(t *testing.T) {
	cs := newCastSessionForTracks(t)
	cs.ds.id = "sess-xyz"

	md := cs.ds.pc.Metadata() // stub: type=video, title="Stub", duration=60
	cd := cs.videostreamCustomData(md, "video/mp4", 42.5)

	if cd["playerId"] != "sess-xyz" {
		t.Errorf("playerId = %v, want the session id", cd["playerId"])
	}
	if cd["type"] != "video" {
		t.Errorf("type = %v, want video", cd["type"])
	}
	if cd["title"] != "Stub" {
		t.Errorf("title = %v, want Stub", cd["title"])
	}
	if cd["duration"] != float64(60) {
		t.Errorf("duration = %v, want 60", cd["duration"])
	}
	if cd["startPosition"] != 42.5 {
		t.Errorf("startPosition = %v, want 42.5", cd["startPosition"])
	}
	if _, ok := cd["hasSuperHLS"]; ok {
		t.Errorf("customData must NOT carry hasSuperHLS (premium): got %v", cd["hasSuperHLS"])
	}

	// playerId falls back to a fixed non-empty string when the session has no
	// id - isSupported() still passes.
	cs.ds.id = ""
	if got := cs.videostreamCustomData(md, "video/mp4", 0)["playerId"]; got == "" {
		t.Error("playerId must never be empty (isSupported requires it)")
	}
}

// TestVideostreamMediaType: the source's own media type wins when it is one of
// the receiver's accepted kinds; otherwise it is derived from the LOAD content
// type.
func TestVideostreamMediaType(t *testing.T) {
	cases := []struct {
		name        string
		meta        *media.MediaMetadata
		contentType string
		want        string
	}{
		{"metadata-audio-wins", &media.MediaMetadata{Type: "audio"}, "video/mp4", "audio"},
		{"metadata-image-wins", &media.MediaMetadata{Type: "image"}, "video/mp4", "image"},
		{"derive-audio", nil, "audio/mpeg", "audio"},
		{"derive-image", &media.MediaMetadata{Type: ""}, "image/jpeg", "image"},
		{"derive-video-default", nil, "video/mp4", "video"},
		{"unknown-defaults-video", nil, "application/octet-stream", "video"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := videostreamMediaType(tc.meta, tc.contentType); got != tc.want {
				t.Errorf("videostreamMediaType(%+v, %q) = %q, want %q", tc.meta, tc.contentType, got, tc.want)
			}
		})
	}
}
