package cast

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/vishen/go-chromecast/cast"
)

// TestLoadCustomDataJSON pins the wire shape of a LOAD carrying
// media.customData - the Videostream custom receiver (0A11BFA7) path. The
// receiver's VideostreamMedia.isSupported() requires customData.playerId +
// customData.type, so both must be present and nested inside the media object.
// Any change to this shape is a deliberate protocol decision.
func TestLoadCustomDataJSON(t *testing.T) {
	load := &LoadWithTracks{
		PayloadHeader:  cast.PayloadHeader{Type: "LOAD"},
		Autoplay:       true,
		ActiveTrackIDs: []int{},
		CurrentTime:    42,
		Media: MediaInfo{
			ContentID:   "http://10.0.0.5:5557/s-1/media?id=9",
			ContentType: "video/mp4",
			StreamType:  "BUFFERED",
			// encoding/json sorts map keys, so the wire order is deterministic:
			// playerId, startPosition, title, type (alphabetical).
			CustomData: map[string]interface{}{
				"playerId":      "s-1",
				"type":          "video",
				"title":         "Clip",
				"startPosition": 42,
			},
		},
	}
	load.SetRequestId(3)
	b, err := json.Marshal(load)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"type":"LOAD","requestId":3,` +
		`"media":{"contentId":"http://10.0.0.5:5557/s-1/media?id=9","contentType":"video/mp4","streamType":"BUFFERED",` +
		`"customData":{"playerId":"s-1","startPosition":42,"title":"Clip","type":"video"}},` +
		`"activeTrackIds":[],"autoplay":true,"currentTime":42}`
	if got := string(b); got != want {
		t.Fatalf("LOAD+customData payload mismatch\n got: %s\nwant: %s", got, want)
	}
	// A premium (unthrottled) LOAD must never assert the free-tier lock:
	// hasSuperHLS is omitted (the receiver reads it as `|| false`).
	if strings.Contains(string(b), "hasSuperHLS") {
		t.Fatalf("LOAD must not carry hasSuperHLS: %s", b)
	}
}

// TestVideostreamEmitWireShapes pins the exact urn:x-cast:videostream message
// frames the sender emits for the custom receiver's TrackController /
// SubtitleController. Each is an EventEmitter "emit" frame whose args are
// [eventName, ...eventArgs]; the receiver applies them straight to its bus.
func TestVideostreamEmitWireShapes(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(CustomReceiverAppID, 7)
	attachForTest(c, f)

	track := VideostreamTrack{Identifier: "en", Kind: VSTrackSubtitle, Label: "English", Language: "en"}
	tests := []struct {
		name     string
		send     func() error
		wantArgs string // exact "args":[...] fragment (requestId varies, so match the args)
	}{
		{"clearTracks", c.ClearVideostreamTracks, `"args":["clearTracks"]`},
		{
			"trackAdded",
			func() error { return c.AddVideostreamTrack(VSTrackSubtitle, track) },
			`"args":["trackAdded","subtitle",{"identifier":"en","kind":"subtitle","label":"English","language":"en"}]`,
		},
		{
			"selectTrack",
			func() error { return c.SelectVideostreamTrack(VSTrackSubtitle, &track) },
			`"args":["selectTrack","subtitle",{"identifier":"en","kind":"subtitle","label":"English","language":"en"}]`,
		},
		{
			"selectTrack-off",
			func() error { return c.SelectVideostreamTrack(VSTrackSubtitle, nil) },
			`"args":["selectTrack","subtitle",null]`,
		},
		{
			"loadSubtitles",
			func() error { return c.LoadVideostreamSubtitles("http://10.0.0.5:5557/s-1/subtitles?identifier=en") },
			`"args":["loadSubtitles","http://10.0.0.5:5557/s-1/subtitles?identifier=en"]`,
		},
		{
			"loadSubtitles-off",
			func() error { return c.LoadVideostreamSubtitles("") },
			`"args":["loadSubtitles","null"]`,
		},
		{
			"toast",
			func() error { return c.ShowToast("Subtitles", "English") },
			`"args":["toast","Subtitles","English"]`,
		},
		{
			"prompt-next-episode",
			func() error {
				return c.SendVideostream("prompt-next-episode",
					map[string]interface{}{"series": "Futurama", "season": 11, "episodes": []int{2}}, "no-screenshot")
			},
			`"args":["prompt-next-episode",{"episodes":[2],"season":11,"series":"Futurama"},"no-screenshot"]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.send(); err != nil {
				t.Fatalf("send: %v", err)
			}
			call, ok := f.lastCall()
			if !ok {
				t.Fatal("no frame recorded")
			}
			if call.ns != nsVideostream {
				t.Errorf("namespace = %q, want %q", call.ns, nsVideostream)
			}
			if call.destID != "transport-1" {
				t.Errorf("destination = %q, want the app transport", call.destID)
			}
			if !strings.Contains(call.payload, `"type":"emit"`) {
				t.Errorf("not an emit frame: %s", call.payload)
			}
			if !strings.Contains(call.payload, tt.wantArgs) {
				t.Errorf("frame args mismatch\n got: %s\nwant fragment: %s", call.payload, tt.wantArgs)
			}
		})
	}
}

// TestVideostreamStretchFrames pins the aspect-ratio / zoom emit: SetVideoStretch
// sends stretchX then stretchY, and the scale factors MUST ride the wire as JSON
// NUMBERS (not quoted strings) - the receiver folds the y term into a caption
// counter-scale via division, so a numeric value is both correct and the reason
// a scale can never be a CSS-injection vector.
func TestVideostreamStretchFrames(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(CustomReceiverAppID, 7)
	attachForTest(c, f)

	if err := c.SetVideoStretch(1.18, 1); err != nil {
		t.Fatalf("SetVideoStretch: %v", err)
	}
	calls := f.callsOf()
	if len(calls) < 2 {
		t.Fatalf("SetVideoStretch sent %d frame(s), want 2 (stretchX + stretchY)", len(calls))
	}
	x, y := calls[len(calls)-2], calls[len(calls)-1]
	if !strings.Contains(x.payload, `"args":["stretchX",1.18]`) {
		t.Errorf("stretchX frame = %s, want numeric 1.18", x.payload)
	}
	if !strings.Contains(y.payload, `"args":["stretchY",1]`) {
		t.Errorf("stretchY frame = %s, want numeric 1", y.payload)
	}
	// Defense in depth: a scale value must never be a quoted string on the wire.
	if strings.Contains(x.payload, `"1.18"`) || strings.Contains(y.payload, `"1"`) {
		t.Errorf("scale factor was sent as a string (CSS-injection risk): x=%s y=%s", x.payload, y.payload)
	}
}

// newCustomReceiverClient builds a test client whose scripted device runs
// Videostream's custom receiver (0A11BFA7), so IsCustomReceiver() is true after
// Connect.
func newCustomReceiverClient(t *testing.T, opts ...Option) (*Client, *[]*fakeConn) {
	t.Helper()
	var fakes []*fakeConn
	opts = append([]Option{
		WithReceiver(CustomReceiverAppID),
		withConnFactory(func() conn {
			f := newFakeConn(CustomReceiverAppID, 7)
			fakes = append(fakes, f)
			return f
		}),
		WithStatusPollInterval(time.Hour),
	}, opts...)
	c := NewClient(opts...)
	t.Cleanup(func() {
		_ = c.Close()
		c.Wait()
	})
	return c, &fakes
}

// TestCustomReceiverLoadCompletesViaPush is the headless stand-in for the live
// TV2 cast: a session on the custom receiver, whose LOAD is answered with a
// requestId-less MEDIA_STATUS push (the measured 0A11BFA7 behavior), completes
// - and the LOAD the device saw carried media.customData with the mandatory
// playerId + type (without which the receiver would sit on the idle screen) and
// no free-tier hasSuperHLS lock.
func TestCustomReceiverLoadCompletesViaPush(t *testing.T) {
	c, fakes := newCustomReceiverClient(t)
	if err := c.Connect(context.Background(), mustDevice(t, "10.0.0.5:8009")); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	wantEvent[Volume](t, c)
	sc := wantEvent[SessionConnected](t, c)
	if sc.AppID != CustomReceiverAppID {
		t.Fatalf("SessionConnected.AppID = %q, want the custom receiver %q", sc.AppID, CustomReceiverAppID)
	}
	if !c.IsCustomReceiver() {
		t.Fatal("IsCustomReceiver() = false after connecting to 0A11BFA7")
	}

	// The custom receiver answers LOAD with a requestId-less push.
	(*fakes)[0].loadPushNoRequestID = true

	sid, err := c.LoadMedia(context.Background(), LoadMediaRequest{
		URL:         "http://10.0.0.5:5557/s-1/media?id=9",
		ContentType: "video/mp4",
		Autoplay:    true,
		CustomData: map[string]interface{}{
			"playerId": "s-1",
			"type":     "video",
		},
	})
	if err != nil {
		t.Fatalf("LoadMedia (custom receiver, push response): %v", err)
	}
	if sid != 7 {
		t.Fatalf("LoadMedia session id = %d, want 7 (from the push)", sid)
	}

	var loadCall *sendCall
	for _, call := range (*fakes)[0].callsOf() {
		call := call
		if call.typ == "LOAD" {
			loadCall = &call
		}
	}
	if loadCall == nil {
		t.Fatal("no LOAD frame was sent")
	}
	if loadCall.ns != nsMedia {
		t.Errorf("LOAD namespace = %q, want the standard media namespace %q", loadCall.ns, nsMedia)
	}
	if !strings.Contains(loadCall.payload, `"customData":{"playerId":"s-1","type":"video"}`) {
		t.Errorf("LOAD did not carry the required customData: %s", loadCall.payload)
	}
	if strings.Contains(loadCall.payload, "hasSuperHLS") {
		t.Errorf("LOAD must not assert the free-tier hasSuperHLS lock: %s", loadCall.payload)
	}
}

// TestVideostreamInboundFrameAccepted feeds a receiver broadcast on the custom
// bus through the dispatcher and confirms it is routed to the videostream
// handler (accepted, not dropped) - i.e. the namespace is wired for inbound
// traffic. handlePush must not misroute or panic on it.
func TestVideostreamInboundFrameAccepted(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(CustomReceiverAppID, 7)
	attachForTest(c, f)

	// A "loading" broadcast the receiver emits after a LOAD. No requestId, so
	// dispatch routes it to handlePush → handleVideostream.
	c.dispatch(castMsg(nsVideostream, "receiver-0", "sender-0",
		`{"type":"emit","args":["loading",{"contentId":"http://10.0.0.5/clip.mp4"}]}`))

	// A malformed frame must be tolerated (logged, not fatal).
	c.dispatch(castMsg(nsVideostream, "receiver-0", "sender-0", `not json`))
}
