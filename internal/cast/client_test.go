package cast

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vishen/go-chromecast/cast"
	pb "github.com/vishen/go-chromecast/cast/proto"
)

// --- fake connection ------------------------------------------------------

type sendCall struct {
	reqID    int
	payload  string
	typ      string
	sourceID string
	destID   string
	ns       string
}

// fakeConn implements the conn interface and behaves like a scripted cast
// device: it auto-responds to GET_STATUS (receiver + media namespaces),
// LAUNCH and LOAD with canned RECEIVER_STATUS / MEDIA_STATUS responses
// carrying the requestId (exactly like a real receiver).
type fakeConn struct {
	mu             sync.Mutex
	ch             chan *pb.CastMessage
	closed         bool
	calls          []sendCall
	appID          string
	mediaSessionID int
	// silent mimics go-chromecast's real behaviour on a network drop: the
	// message channel stays OPEN (never closed) but traffic stops arriving.
	silent bool
	// sendErr makes Send fail, like a broken pipe after a drop.
	sendErr error
	// pollStatus, when set, is the reply for media-namespace GET_STATUS
	// polls (to simulate a device answering with a stale snapshot).
	pollStatus string
	// loadPushNoRequestID answers LOAD with a requestId-less push (the
	// Videostream custom-receiver behavior).
	loadPushNoRequestID bool
}

func newFakeConn(appID string, mediaSessionID int) *fakeConn {
	return &fakeConn{
		ch:             make(chan *pb.CastMessage, 16),
		appID:          appID,
		mediaSessionID: mediaSessionID,
	}
}

func (f *fakeConn) Start(addr string, port int) error { return nil }

func (f *fakeConn) MsgChan() chan *pb.CastMessage { return f.ch }

func (f *fakeConn) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	close(f.ch)
	return nil
}

func (f *fakeConn) Send(requestID int, payload cast.Payload, sourceID, destinationID, namespace string) error {
	f.mu.Lock()
	if f.sendErr != nil {
		err := f.sendErr
		f.mu.Unlock()
		return err
	}
	silent := f.silent
	f.mu.Unlock()
	if silent {
		return nil // accept the write, never respond (like a wedged link)
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var hdr struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(b, &hdr)
	f.mu.Lock()
	f.calls = append(f.calls, sendCall{
		reqID: requestID, payload: string(b), typ: hdr.Type,
		sourceID: sourceID, destID: destinationID, ns: namespace,
	})
	f.mu.Unlock()

	switch {
	case hdr.Type == "GET_STATUS" && namespace == nsMedia:
		if f.pollStatus != "" {
			// a real device echoes the requestId; the override payload is a
			// format string taking it (%d).
			f.pushMessage(nsMedia, fmt.Sprintf(f.pollStatus, requestID))
		} else {
			f.pushMediaStatus(requestID)
		}
	case (hdr.Type == "GET_STATUS" || hdr.Type == "LAUNCH") && namespace == nsReceiver:
		f.pushReceiverStatus(requestID)
	case hdr.Type == "LOAD":
		if f.loadPushNoRequestID {
			// Some receivers (Videostream's custom 0A11BFA7) answer a LOAD
			// with a requestId-less MEDIA_STATUS push - the requestId wait
			// would time out even though the load landed.
			f.pushMessage(nsMedia, mediaStatusPush(7, "PLAYING", 0, 90))
		} else {
			f.pushMediaStatus(requestID)
		}
	case hdr.Type == "PING" && namespace == nsHeartbeat:
		f.pushPong(requestID)
	}
	return nil
}

// pushPong replies to a sender heartbeat PING exactly like a real receiver.
func (f *fakeConn) pushPong(requestID int) {
	f.pushMessage(nsHeartbeat, fmt.Sprintf(`{"type":"PONG","requestId":%d}`, requestID))
}

func (f *fakeConn) callsOf() []sendCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sendCall(nil), f.calls...)
}

func (f *fakeConn) lastCall() (sendCall, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return sendCall{}, false
	}
	return f.calls[len(f.calls)-1], true
}

func (f *fakeConn) pushMessage(ns, payload string) {
	f.ch <- &pb.CastMessage{
		Namespace:     &ns,
		PayloadUtf8:   &payload,
		SourceId:      strPtr("receiver-0"),
		DestinationId: strPtr("sender-0"),
	}
}

func (f *fakeConn) pushReceiverStatus(reqID int) {
	f.mu.Lock()
	appID := f.appID
	f.mu.Unlock()
	f.pushMessage(nsReceiver, fmt.Sprintf(
		`{"type":"RECEIVER_STATUS","requestId":%d,"status":{"applications":[`+
			`{"appId":%q,"displayName":"Default Media Receiver","isIdleScreen":false,`+
			`"sessionId":"session-1","transportId":"transport-1"}],`+
			`"volume":{"level":0.5,"muted":false}}}`, reqID, appID))
}

func (f *fakeConn) pushMediaStatus(reqID int) {
	f.mu.Lock()
	sid := f.mediaSessionID
	f.mu.Unlock()
	f.pushMessage(nsMedia, fmt.Sprintf(
		`{"type":"MEDIA_STATUS","requestId":%d,"status":[{"mediaSessionId":%d,"playerState":"PLAYING",`+
			`"currentTime":1.5,"idleReason":"",`+
			`"media":{"contentId":"http://10.0.0.5:5557/clip.mp4","contentType":"video/mp4",`+
			`"duration":100,"metadata":{"metadataType":0,"title":"Clip"}}}]}`, reqID, sid))
}

func strPtr(s string) *string { return &s }

func castMsg(ns, src, dst, payload string) *pb.CastMessage {
	return &pb.CastMessage{
		Namespace:     &ns,
		SourceId:      &src,
		DestinationId: &dst,
		PayloadUtf8:   &payload,
	}
}

func mediaStatusPush(sessionID int, playerState string, cur, dur float64) string {
	return fmt.Sprintf(
		`{"type":"MEDIA_STATUS","status":[{"mediaSessionId":%d,"playerState":%q,"currentTime":%v,`+
			`"idleReason":"","media":{"contentId":"http://10.0.0.5:5557/clip.mp4","contentType":"video/mp4",`+
			`"duration":%v,"metadata":{"metadataType":0,"title":"Clip"}}}]}`, sessionID, playerState, cur, dur)
}

func receiverStatusPush(volLevel float64, muted bool) string {
	return fmt.Sprintf(
		`{"type":"RECEIVER_STATUS","status":{"applications":[{"appId":"CC1AD845",`+
			`"displayName":"Default Media Receiver","isIdleScreen":false,"sessionId":"session-1",`+
			`"transportId":"transport-1"}],"volume":{"level":%v,"muted":%v}}}`, volLevel, muted)
}

// attachForTest wires a fake connection and a live session state into the
// client without dialing.
func attachForTest(c *Client, f *fakeConn) {
	c.mu.Lock()
	c.conn = f
	c.msgCh = f.MsgChan()
	c.state.connected = true
	c.state.transportID = "transport-1"
	c.state.appID = "CC1AD845"
	c.state.mediaSessionID = 7
	c.mu.Unlock()
}

// wantEvent waits for and type-asserts the next event on the client.
func wantEvent[T Event](t *testing.T, c *Client) T {
	t.Helper()
	select {
	case ev := <-c.Events():
		got, ok := ev.(T)
		if !ok {
			t.Fatalf("expected %T, got %T (%+v)", *new(T), ev, ev)
		}
		return got
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %T", *new(T))
	}
	panic("unreachable")
}

func newTestClient(t *testing.T, opts ...Option) (*Client, *[]*fakeConn) {
	t.Helper()
	var fakes []*fakeConn
	opts = append([]Option{
		withConnFactory(func() conn {
			f := newFakeConn(DefaultReceiverAppID, 7)
			fakes = append(fakes, f)
			return f
		}),
		WithStatusPollInterval(time.Hour), // keep polls out of event streams in tests
	}, opts...)
	c := NewClient(opts...)
	t.Cleanup(func() {
		_ = c.Close()
		c.Wait()
	})
	return c, &fakes
}

// --- heartbeat ------------------------------------------------------------

// TestHeartbeatResponder feeds a PING through a fake message channel and
// checks the PONG that comes back: same namespace, destination = PING
// source, source = our sender id.
func TestHeartbeatResponder(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(DefaultReceiverAppID, 7)
	c.mu.Lock()
	c.conn = f
	c.mu.Unlock()

	c.dispatch(castMsg(nsHeartbeat, "receiver-0", "sender-0", `{"type":"PING"}`))

	var pong *sendCall
	for _, call := range f.callsOf() {
		if call.ns == nsHeartbeat && call.typ == "PONG" {
			pong = &call
			break
		}
	}
	if pong == nil {
		t.Fatalf("no PONG sent; calls: %+v", f.callsOf())
	}
	if pong.destID != "receiver-0" {
		t.Errorf("PONG destination = %q, want %q (the PING source)", pong.destID, "receiver-0")
	}
	if pong.sourceID != senderID {
		t.Errorf("PONG source = %q, want %q", pong.sourceID, senderID)
	}
	var body struct {
		Type      string `json:"type"`
		RequestID int    `json:"requestId"`
	}
	if err := json.Unmarshal([]byte(pong.payload), &body); err != nil {
		t.Fatalf("PONG payload %q: %v", pong.payload, err)
	}
	if body.Type != "PONG" || body.RequestID == 0 {
		t.Errorf("PONG payload = %+v", body)
	}
}

// --- media status events --------------------------------------------------

func TestMediaStatusEvents(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(DefaultReceiverAppID, 7)
	attachForTest(c, f)

	// PLAYING -> state change + progress
	c.dispatch(castMsg(nsMedia, "receiver-0", "sender-0", mediaStatusPush(7, "PLAYING", 1.5, 100)))
	sc := wantEvent[MediaStateChange](t, c)
	if sc.PlayerState != "PLAYING" || sc.MediaSessionID != 7 {
		t.Errorf("MediaStateChange = %+v", sc)
	}
	if sc.Media.ContentID != "http://10.0.0.5:5557/clip.mp4" || sc.Media.ContentType != "video/mp4" {
		t.Errorf("MediaStateChange.Media = %+v", sc.Media)
	}
	pg := wantEvent[Progress](t, c)
	if pg.CurrentTime != 1.5 || pg.Duration != 100 {
		t.Errorf("Progress = %+v", pg)
	}

	// PAUSED -> state change only
	c.dispatch(castMsg(nsMedia, "receiver-0", "sender-0", mediaStatusPush(7, "PAUSED", 1.5, 100)))
	sc = wantEvent[MediaStateChange](t, c)
	if sc.PlayerState != "PAUSED" {
		t.Errorf("MediaStateChange = %+v", sc)
	}

	// PAUSED -> PLAYING: state change (after the throttle window)
	time.Sleep(progressThrottle + 50*time.Millisecond)
	c.dispatch(castMsg(nsMedia, "receiver-0", "sender-0", mediaStatusPush(7, "PLAYING", 2.5, 100)))
	sc = wantEvent[MediaStateChange](t, c)
	if sc.PlayerState != "PLAYING" {
		t.Errorf("MediaStateChange = %+v", sc)
	}
	pg = wantEvent[Progress](t, c)
	if pg.CurrentTime != 2.5 || pg.Duration != 100 {
		t.Errorf("Progress = %+v", pg)
	}

	// empty status -> session cleared, IDLE state change
	c.dispatch(castMsg(nsMedia, "receiver-0", "sender-0", `{"type":"MEDIA_STATUS","status":[]}`))
	sc = wantEvent[MediaStateChange](t, c)
	if sc.PlayerState != "IDLE" {
		t.Errorf("MediaStateChange = %+v", sc)
	}

	st := c.Status()
	if st.PlayerState != "IDLE" || st.MediaSessionID != 0 || st.CurrentTime != 0 {
		t.Errorf("Status after clear = %+v", st)
	}
}

// TestPolledProgressAdvancesPosition pins the issue #106/#14 fix: a GET_STATUS
// poll RESPONSE folds its position into the cache (position-only), so
// Status().CurrentTime - and thus /status and the mobile seek bar - keep
// advancing during steady playback, when the receiver pushes no unsolicited
// MEDIA_STATUS. A poll for a different media session id is ignored, and the
// player STATE is never taken from a poll (the T3 guard).
func TestPolledProgressAdvancesPosition(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(DefaultReceiverAppID, 7)
	attachForTest(c, f)

	// Establish the session at 1.5s via a pushed MEDIA_STATUS.
	c.dispatch(castMsg(nsMedia, "receiver-0", "sender-0", mediaStatusPush(7, "PLAYING", 1.5, 100)))
	_ = wantEvent[MediaStateChange](t, c)
	_ = wantEvent[Progress](t, c)
	if got := c.Status().CurrentTime; got != 1.5 {
		t.Fatalf("currentTime after push = %v, want 1.5", got)
	}

	// A poll response for the SAME session advances the cached position and
	// emits a Progress (this is what a frozen seek bar was missing).
	time.Sleep(progressThrottle + 50*time.Millisecond)
	c.applyPolledProgress(castMsg(nsMedia, "receiver-0", "sender-0", mediaStatusPush(7, "PLAYING", 5, 100)))
	if got := c.Status().CurrentTime; got != 5 {
		t.Errorf("currentTime after poll = %v, want 5 (poll must advance the cache)", got)
	}
	if pg := wantEvent[Progress](t, c); pg.CurrentTime != 5 {
		t.Errorf("poll Progress = %+v, want CurrentTime 5", pg)
	}

	// A poll for a DIFFERENT session id is not our media - ignored.
	c.applyPolledProgress(castMsg(nsMedia, "receiver-0", "sender-0", mediaStatusPush(999, "PLAYING", 77, 100)))
	if got := c.Status().CurrentTime; got != 5 {
		t.Errorf("currentTime after foreign-session poll = %v, want unchanged 5", got)
	}

	// A poll must never change the player STATE: a stale PAUSED poll must not
	// flip the cached PLAYING (T3), but its position still folds in.
	c.applyPolledProgress(castMsg(nsMedia, "receiver-0", "sender-0", mediaStatusPush(7, "PAUSED", 6, 100)))
	if got := c.Status().PlayerState; got != "PLAYING" {
		t.Errorf("playerState after PAUSED poll = %q, want PLAYING (poll must not change state)", got)
	}
	if got := c.Status().CurrentTime; got != 6 {
		t.Errorf("currentTime after poll = %v, want 6", got)
	}
}

// --- receiver volume ------------------------------------------------------

func TestReceiverVolumeEvent(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(DefaultReceiverAppID, 7)
	attachForTest(c, f)

	// initial RECEIVER_STATUS push with volume -> Volume event + cache
	c.dispatch(castMsg(nsReceiver, "receiver-0", "sender-0", receiverStatusPush(0.4, true)))
	v := wantEvent[Volume](t, c)
	if v.Level != 0.4 || !v.Muted {
		t.Errorf("Volume = %+v", v)
	}
	st := c.Status()
	if st.VolumeLevel != 0.4 || !st.Muted {
		t.Errorf("Status volume = %+v", st)
	}

	// a RECEIVER_STATUS without a volume section must not clobber the cache
	c.dispatch(castMsg(nsReceiver, "receiver-0", "sender-0",
		`{"type":"RECEIVER_STATUS","status":{"applications":[]}}`))
	if st := c.Status(); st.VolumeLevel != 0.4 || !st.Muted {
		t.Errorf("volume clobbered by app-only status: %+v", st)
	}
}

// --- full lifecycle -------------------------------------------------------

func TestSessionLifecycle(t *testing.T) {
	c, fakes := newTestClient(t)
	ctx := context.Background()

	dev, err := DeviceFromAddr("10.0.0.5:8009")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(ctx, dev); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	// the LAUNCH response carries the receiver volume -> initial Volume event
	v0 := wantEvent[Volume](t, c)
	if v0.Level != 0.5 || v0.Muted {
		t.Errorf("initial Volume = %+v", v0)
	}
	sc := wantEvent[SessionConnected](t, c)
	if sc.TransportID != "transport-1" || sc.Reconnected {
		t.Errorf("SessionConnected = %+v", sc)
	}
	if sc.FriendlyName != "10.0.0.5" || sc.AppID != DefaultReceiverAppID {
		t.Errorf("SessionConnected = %+v", sc)
	}
	if !c.IsConnected() {
		t.Error("IsConnected() = false after Connect")
	}

	sid, err := c.LoadMedia(ctx, LoadMediaRequest{
		URL:            "http://10.0.0.5:5557/clip.mp4",
		ContentType:    "video/mp4",
		StartTime:      0,
		Autoplay:       true,
		Title:          "Clip",
		Tracks:         []Track{{TrackID: 1, Type: "TEXT", TrackContentID: "http://10.0.0.5:5557/subs.vtt", TrackContentType: "text/vtt", Subtype: "SUBTITLES", Name: "English", Language: "en-US"}},
		ActiveTrackIDs: []int{1},
	})
	if err != nil {
		t.Fatalf("LoadMedia: %v", err)
	}
	if sid != 7 {
		t.Errorf("LoadMedia session id = %d, want 7", sid)
	}

	// the LOAD response applied to the cache and emitted state events
	wantEvent[MediaStateChange](t, c)
	wantEvent[Progress](t, c)

	// the LOAD payload the device saw carries the tracks
	var loadCall *sendCall
	for _, call := range (*fakes)[0].callsOf() {
		if call.typ == "LOAD" {
			loadCall = &call
		}
	}
	if loadCall == nil {
		t.Fatal("no LOAD call recorded")
	}
	for _, want := range []string{`"activeTrackIds":[1]`, `"trackContentId":"http://10.0.0.5:5557/subs.vtt"`, `"subtype":"SUBTITLES"`} {
		if !strings.Contains(loadCall.payload, want) {
			t.Errorf("LOAD payload missing %s: %s", want, loadCall.payload)
		}
	}

	// LOAD response + pushed status updated the cache
	st := c.Status()
	if st.PlayerState != "PLAYING" || st.MediaSessionID != 7 {
		t.Errorf("Status = %+v", st)
	}
	if st.ContentID != "http://10.0.0.5:5557/clip.mp4" || st.ContentType != "video/mp4" {
		t.Errorf("Status media = %+v", st)
	}

	// media commands flow to the app transport
	if err := c.Play(); err != nil {
		t.Errorf("Play: %v", err)
	}
	if call, ok := (*fakes)[0].lastCall(); !ok || call.typ != "PLAY" || call.ns != nsMedia || call.destID != "transport-1" {
		t.Errorf("Play call = %+v", call)
	}
	if err := c.Pause(); err != nil {
		t.Errorf("Pause: %v", err)
	}
	if err := c.SetVolume(0.8); err != nil {
		t.Errorf("SetVolume: %v", err)
	}
	if call, ok := (*fakes)[0].lastCall(); !ok || call.typ != "SET_VOLUME" || call.ns != nsReceiver || call.destID != receiverID {
		t.Errorf("SetVolume call = %+v", call)
	}
	if err := c.SetMuted(true); err != nil {
		t.Errorf("SetMuted: %v", err)
	}

	// close: CLOSE messages, socket closed, disconnect event
	if err := c.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	sd := wantEvent[SessionDisconnected](t, c)
	if sd.Reason != "closed" {
		t.Errorf("SessionDisconnected = %+v", sd)
	}
	if !(*fakes)[0].closed {
		t.Error("fake connection not closed")
	}
	c.Wait()
}

// TestSetActiveTracksToggleRestoresSameTrack: the subtitle toggle's off→on
// round-trip must re-activate the SAME track id the LOAD attached (the
// CastSession keeps the load-time firstTrackID and re-sends it after an off
// - this pins the EDIT_TRACKS_INFO payloads at the wire level).
func TestSetActiveTracksToggleRestoresSameTrack(t *testing.T) {
	c, fakes := newTestClient(t)
	ctx := context.Background()

	dev, err := DeviceFromAddr("10.0.0.5:8009")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(ctx, dev); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	// the LAUNCH response carries the receiver volume -> initial Volume event
	wantEvent[Volume](t, c)
	wantEvent[SessionConnected](t, c)
	if _, err := c.LoadMedia(ctx, LoadMediaRequest{
		URL:            "http://10.0.0.5:5557/clip.mp4",
		ContentType:    "video/mp4",
		Autoplay:       true,
		Tracks:         []Track{{TrackID: 1, Type: "TEXT", TrackContentID: "http://10.0.0.5:5557/subs.vtt", TrackContentType: "text/vtt", Subtype: "SUBTITLES", Name: "English", Language: "en-US"}},
		ActiveTrackIDs: []int{1},
	}); err != nil {
		t.Fatalf("LoadMedia: %v", err)
	}
	wantEvent[MediaStateChange](t, c)
	wantEvent[Progress](t, c)

	// off: the active track set is emptied.
	if err := c.SetActiveTracks([]int{}); err != nil {
		t.Fatalf("SetActiveTracks off: %v", err)
	}
	if call, ok := (*fakes)[0].lastCall(); !ok || call.typ != "EDIT_TRACKS_INFO" ||
		!strings.Contains(call.payload, `"activeTrackIds":[]`) {
		t.Errorf("off call = %+v", call)
	}

	// on: the same track id is re-activated.
	if err := c.SetActiveTracks([]int{1}); err != nil {
		t.Fatalf("SetActiveTracks on: %v", err)
	}
	if call, ok := (*fakes)[0].lastCall(); !ok || call.typ != "EDIT_TRACKS_INFO" ||
		!strings.Contains(call.payload, `"activeTrackIds":[1]`) {
		t.Errorf("on call = %+v", call)
	}
}

func TestGetStatus(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(DefaultReceiverAppID, 7)
	attachForTest(c, f)

	st, err := c.GetStatus(context.Background())
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if st.PlayerState != "PLAYING" || st.MediaSessionID != 7 || st.CurrentTime != 1.5 {
		t.Errorf("GetStatus = %+v", st)
	}
	call, ok := f.lastCall()
	if !ok || call.typ != "GET_STATUS" || call.ns != nsMedia {
		t.Errorf("GetStatus call = %+v", call)
	}
}

// --- reconnection ---------------------------------------------------------

func TestReconnect(t *testing.T) {
	c, fakes := newTestClient(t,
		WithReconnect(5, 5*time.Millisecond, 50*time.Millisecond),
		WithLaunchTimeout(2*time.Second),
	)

	if err := c.Connect(context.Background(), mustDevice(t, "10.0.0.5:8009")); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	wantEvent[Volume](t, c) // initial volume from the LAUNCH response
	wantEvent[SessionConnected](t, c)

	// kill the connection: the run loop sees the channel close
	if err := (*fakes)[0].Close(); err != nil {
		t.Fatal(err)
	}

	sd := wantEvent[SessionDisconnected](t, c)
	if sd.Reason != "connection lost" {
		t.Errorf("SessionDisconnected = %+v", sd)
	}

	sc := wantEvent[SessionConnected](t, c)
	if !sc.Reconnected {
		t.Errorf("expected Reconnected=true, got %+v", sc)
	}
	if len(*fakes) < 2 {
		t.Fatalf("expected a second connection after reconnect, have %d", len(*fakes))
	}

	// the reconnect path attached to the still-running app (GET_STATUS on
	// the receiver namespace before any LAUNCH)
	var sawAttach, sawLaunch bool
	for _, call := range (*fakes)[1].callsOf() {
		if call.ns == nsReceiver && call.typ == "GET_STATUS" {
			sawAttach = true
		}
		if call.typ == "LAUNCH" {
			sawLaunch = true
		}
	}
	if !sawAttach {
		t.Errorf("reconnect did not check for a running app; calls: %+v", (*fakes)[1].callsOf())
	}
	if sawLaunch {
		t.Errorf("reconnect relaunched the app instead of attaching; calls: %+v", (*fakes)[1].callsOf())
	}
	if !c.IsConnected() {
		t.Error("IsConnected() = false after reconnect")
	}

	if err := c.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	c.Wait()
}

// --- poll -----------------------------------------------------------------

func TestPollStatus(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(DefaultReceiverAppID, 7)
	attachForTest(c, f)
	// simulate an in-flight position change
	f.pushMediaStatus(0)

	time.Sleep(100 * time.Millisecond) // let the pushed status be applied
	c.pollStatus()

	st := c.Status()
	if st.PlayerState != "PLAYING" || st.MediaSessionID != 7 {
		t.Errorf("Status after poll = %+v", st)
	}
	call, ok := f.lastCall()
	if !ok || call.typ != "GET_STATUS" || call.ns != nsMedia || call.destID != "transport-1" {
		t.Errorf("poll call = %+v", call)
	}
}

// TestPollResponseDoesNotClobberPushedState is the T3 regression: the
// Streamer answered a GET_STATUS poll with a snapshot generated BEFORE a
// Play/Stop command was processed, and applying it reverted the cache to
// the pre-command state after the push. Pushed MEDIA_STATUS is
// authoritative; poll responses must not be applied.
func TestPollResponseDoesNotClobberPushedState(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(DefaultReceiverAppID, 7)
	attachForTest(c, f)

	// the device pushes the fresh state...
	f.pushMediaStatus(0) // PLAYING, mediaSessionId 7
	// Wait for the async push to be applied - a fixed 100ms is flaky on slower
	// CI runners (Windows); poll until it lands instead.
	for deadline := time.Now().Add(3 * time.Second); c.Status().PlayerState != "PLAYING" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if st := c.Status(); st.PlayerState != "PLAYING" {
		t.Fatalf("pushed state not applied: %+v", st)
	}

	// ...then answers our poll with a stale pre-command snapshot (a real
	// device echoes the poll's requestId; the payload is the state from
	// before the command was processed).
	f.pollStatus = `{"type":"MEDIA_STATUS","requestId":%d,"status":[{"mediaSessionId":7,` +
		`"playerState":"PAUSED","currentTime":1.5,"idleReason":"",` +
		`"media":{"contentId":"http://10.0.0.5:5557/clip.mp4","contentType":"video/mp4",` +
		`"duration":100,"metadata":{"metadataType":0,"title":"Clip"}}}]}`
	c.pollStatus()

	if st := c.Status(); st.PlayerState != "PLAYING" {
		t.Errorf("poll response clobbered pushed state: got %+v", st)
	}
}

// TestStaleVolumeResponseDropped is the T3 regression for the muted case: a
// late RECEIVER_STATUS response to an OLDER volume command (the Streamer
// answered in 2-13s) arrived after the newer command's response and
// re-muted the cache. Responses to superseded volume commands must be
// dropped; the latest command's response and unsolicited pushes apply.
func TestStaleVolumeResponseDropped(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(DefaultReceiverAppID, 7)
	attachForTest(c, f)

	if err := c.SetVolume(0.3); err != nil {
		t.Fatalf("SetVolume: %v", err)
	}
	firstID := int(atomic.LoadInt32(&c.nextID)) // id of the SetVolume command
	if err := c.SetMuted(true); err != nil {
		t.Fatalf("SetMuted: %v", err)
	}
	lastID := int(atomic.LoadInt32(&c.nextID)) // id of the SetMuted command

	// stale response to the OLDER command (generated before SetMuted was
	// processed, arriving late): must be dropped
	f.pushMessage(nsReceiver, `{"type":"RECEIVER_STATUS","requestId":`+fmt.Sprint(firstID)+
		`,"status":{"volume":{"level":0.1,"muted":true}}}`)
	time.Sleep(100 * time.Millisecond)
	if st := c.Status(); st.Muted {
		t.Fatalf("stale response applied: %+v", st)
	}

	// the actual response to the latest command: applies
	f.pushMessage(nsReceiver, `{"type":"RECEIVER_STATUS","requestId":`+fmt.Sprint(lastID)+
		`,"status":{"volume":{"level":0.3,"muted":true}}}`)
	time.Sleep(100 * time.Millisecond)
	if st := c.Status(); !st.Muted || st.VolumeLevel != 0.3 {
		t.Errorf("latest command response not applied: %+v", st)
	}

	// unsolicited push (no requestId): always fresh, applies
	f.pushMessage(nsReceiver, `{"type":"RECEIVER_STATUS","status":{"volume":{"level":0.5,"muted":false}}}`)
	time.Sleep(100 * time.Millisecond)
	if st := c.Status(); st.Muted || st.VolumeLevel != 0.5 {
		t.Errorf("unsolicited push not applied: %+v", st)
	}
}

// --- errors and guards ----------------------------------------------------

func TestErrorsWithoutSession(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()

	if _, err := c.LoadMedia(ctx, LoadMediaRequest{URL: "http://x/clip.mp4"}); err != ErrNoSession {
		t.Errorf("LoadMedia err = %v, want ErrNoSession", err)
	}
	if err := c.Play(); err != ErrNoSession {
		t.Errorf("Play err = %v, want ErrNoSession", err)
	}
	if err := c.Seek(10); err != ErrNoSession {
		t.Errorf("Seek err = %v, want ErrNoSession", err)
	}
	if err := c.SetVolume(0.5); err != ErrNoSession {
		t.Errorf("SetVolume err = %v, want ErrNoSession", err)
	}
	if err := c.SetVolume(1.5); err != ErrVolumeOutOfRange {
		t.Errorf("SetVolume(1.5) err = %v, want ErrVolumeOutOfRange", err)
	}
	if _, err := c.LoadMedia(ctx, LoadMediaRequest{}); err == nil {
		t.Error("LoadMedia with empty URL should fail")
	}
	if _, err := c.GetStatus(ctx); err != ErrNoSession {
		t.Errorf("GetStatus err = %v, want ErrNoSession", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if err := c.Connect(ctx, mustDevice(t, "10.0.0.5:8009")); err != ErrClosed {
		t.Errorf("Connect after Close err = %v, want ErrClosed", err)
	}
}

func TestSeekWithoutMedia(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(DefaultReceiverAppID, 7)
	attachForTest(c, f)
	c.mu.Lock()
	c.state.mediaSessionID = 0
	c.mu.Unlock()
	if err := c.Seek(30); err != ErrNoMedia {
		t.Errorf("Seek err = %v, want ErrNoMedia", err)
	}
}

func TestSeekResumeState(t *testing.T) {
	c, _ := newTestClient(t)
	f := newFakeConn(DefaultReceiverAppID, 7)
	attachForTest(c, f)

	c.mu.Lock()
	c.state.playerState = "PAUSED"
	c.mu.Unlock()
	if err := c.Seek(30); err != nil {
		t.Fatal(err)
	}
	if call, ok := f.lastCall(); !ok || !strings.Contains(call.payload, `"resumeState":"PLAYBACK_PAUSE"`) {
		t.Errorf("paused seek payload = %s", call.payload)
	}

	c.mu.Lock()
	c.state.playerState = "PLAYING"
	c.mu.Unlock()
	if err := c.Seek(30); err != nil {
		t.Fatal(err)
	}
	if call, ok := f.lastCall(); !ok || !strings.Contains(call.payload, `"resumeState":"PLAYBACK_START"`) {
		t.Errorf("playing seek payload = %s", call.payload)
	}
}

func mustDevice(t *testing.T, addr string) Device {
	t.Helper()
	d, err := DeviceFromAddr(addr)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// --- liveness / drop detection (T3 regression) ----------------------------

// TestLivenessTimeoutDetectsSilentDrop is the T3 regression: go-chromecast's
// connection never closes its message channel on a read error, so a dropped
// link is invisible to MsgChan. The liveness monitor must declare the
// connection lost when inbound traffic stops, and the reconnect flow must
// take over.
func TestLivenessTimeoutDetectsSilentDrop(t *testing.T) {
	c, fakes := newTestClient(t,
		WithReconnect(5, 5*time.Millisecond, 50*time.Millisecond),
		WithLaunchTimeout(2*time.Second),
		WithLivenessTimeout(300*time.Millisecond),
		WithLivenessInterval(50*time.Millisecond),
	)

	if err := c.Connect(context.Background(), mustDevice(t, "10.0.0.5:8009")); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	wantEvent[Volume](t, c) // initial volume from the LAUNCH response
	wantEvent[SessionConnected](t, c)

	// simulate the network drop: channel stays OPEN, traffic stops.
	f := (*fakes)[0]
	f.mu.Lock()
	f.silent = true
	f.mu.Unlock()

	sd := wantEvent[SessionDisconnected](t, c)
	if sd.Reason != "connection lost" {
		t.Errorf("SessionDisconnected = %+v, want connection lost", sd)
	}
	sc := wantEvent[SessionConnected](t, c)
	if !sc.Reconnected {
		t.Errorf("expected Reconnected=true, got %+v", sc)
	}
	if len(*fakes) < 2 {
		t.Fatalf("expected a reconnection, have %d conns", len(*fakes))
	}
}

// TestSendErrorTriggersReconnect: a failed write (broken pipe) must also
// declare the connection lost immediately, not wait for the liveness
// timeout.
func TestSendErrorTriggersReconnect(t *testing.T) {
	c, fakes := newTestClient(t,
		WithReconnect(5, 5*time.Millisecond, 50*time.Millisecond),
		WithLaunchTimeout(2*time.Second),
		WithLivenessTimeout(10*time.Second), // keep the monitor out of it
	)

	if err := c.Connect(context.Background(), mustDevice(t, "10.0.0.5:8009")); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	wantEvent[Volume](t, c) // initial volume from the LAUNCH response
	wantEvent[SessionConnected](t, c)

	f := (*fakes)[0]
	f.mu.Lock()
	f.sendErr = errors.New("broken pipe")
	f.mu.Unlock()

	if _, err := c.GetStatus(context.Background()); err == nil {
		t.Fatal("GetStatus should fail after the connection died")
	}

	sd := wantEvent[SessionDisconnected](t, c)
	if sd.Reason != "connection lost" {
		t.Errorf("SessionDisconnected = %+v, want connection lost", sd)
	}
	sc := wantEvent[SessionConnected](t, c)
	if !sc.Reconnected {
		t.Errorf("expected Reconnected=true, got %+v", sc)
	}
}

// TestHeartbeatKeepsIdleSessionAlive is the T3 real-TV regression: a Google
// TV Streamer does NOT ping an idle sender (measured live: zero inbound
// frames for 100s on a connected idle session), so an up-but-idle session
// would trip the liveness monitor and be declared lost. The client must
// send sender-side PINGs; the device's PONGs feed the liveness monitor.
func TestHeartbeatKeepsIdleSessionAlive(t *testing.T) {
	c, fakes := newTestClient(t,
		WithLaunchTimeout(2*time.Second),
		WithLivenessTimeout(300*time.Millisecond),
		WithLivenessInterval(50*time.Millisecond),
		WithHeartbeatInterval(100*time.Millisecond),
	)
	if err := c.Connect(context.Background(), mustDevice(t, "10.0.0.5:8009")); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	wantEvent[Volume](t, c) // initial volume from the LAUNCH response
	wantEvent[SessionConnected](t, c)

	// Idle: no media session -> no GET_STATUS polling -> the ONLY inbound
	// traffic is heartbeat PONGs. Survive several liveness windows.
	for i := 0; i < 10; i++ {
		time.Sleep(50 * time.Millisecond)
		select {
		case ev := <-c.Events():
			if _, is := ev.(SessionDisconnected); is {
				t.Fatalf("idle session disconnected (heartbeat failed): %+v", ev)
			}
		default:
		}
	}

	// And the client must actually have sent heartbeat PINGs.
	pings := 0
	for _, call := range (*fakes)[0].callsOf() {
		if call.typ == "PING" && call.ns == nsHeartbeat {
			pings++
		}
	}
	if pings < 2 {
		t.Errorf("expected heartbeat PINGs on the idle session, got %d", pings)
	}
}

// TestLoadMediaPushResponse is the custom-receiver regression: Videostream's
// receiver 0A11BFA7 answers a LOAD with a requestId-less MEDIA_STATUS push
// instead of echoing the requestId - the requestId wait would time out even
// though the load landed. The client must treat the pushed media session as
// the load result.
func TestLoadMediaPushResponse(t *testing.T) {
	c, fakes := newTestClient(t,
		WithLaunchTimeout(2*time.Second),
		WithLivenessTimeout(10*time.Second),
	)
	if err := c.Connect(context.Background(), mustDevice(t, "10.0.0.5:8009")); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	wantEvent[Volume](t, c)
	wantEvent[SessionConnected](t, c)

	f := (*fakes)[0]
	f.mu.Lock()
	f.loadPushNoRequestID = true
	f.mu.Unlock()

	sid, err := c.LoadMedia(context.Background(), LoadMediaRequest{
		URL:         "http://10.0.0.5:5557/clip.mp4",
		ContentType: "video/mp4",
		Autoplay:    true,
	})
	if err != nil {
		t.Fatalf("LoadMedia with push-only response: %v", err)
	}
	if sid != 7 {
		t.Errorf("LoadMedia session id = %d, want 7 (from the pushed status)", sid)
	}
	if st := c.Status(); st.PlayerState != "PLAYING" || st.MediaSessionID != 7 {
		t.Errorf("Status after push-response load = %+v", st)
	}
}
