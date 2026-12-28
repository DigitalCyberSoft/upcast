package media

// resume_test.go - T2 feature test: the resume path. loadMediaByPath carries
// startTime and the PlaybackController must thread it into the cast LOAD
// (currentTime) and into its own session state (Status().CurrentTime), so a
// cast client's LOAD would resume at 42.5s.

import (
	"sync"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
)

// startTimeRecorderCast records the startTime passed to LoadMedia - the value
// the native cast LOAD would carry as currentTime (upcast-probe's
// loadWithTracks.CurrentTime).
type startTimeRecorderCast struct {
	mu      sync.Mutex
	loads   []float64
	played  bool
	stopped bool
}

func (c *startTimeRecorderCast) LoadMedia(url string, metadata *MediaMetadata, startTime float64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loads = append(c.loads, startTime)
	return nil
}
func (c *startTimeRecorderCast) Stop() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
	return nil
}
func (c *startTimeRecorderCast) Play() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.played = true
	return nil
}
func (c *startTimeRecorderCast) Pause() error                           { return nil }
func (c *startTimeRecorderCast) SeekSeconds(t float64) error            { return nil }
func (c *startTimeRecorderCast) SetVolume(l float64, m bool) error      { return nil }
func (c *startTimeRecorderCast) GetDuration() (float64, error)          { return 0, nil }
func (c *startTimeRecorderCast) GetCurrentTime() (float64, error)       { return 0, nil }
func (c *startTimeRecorderCast) TrackAdded(t string, tr interface{})    {}
func (c *startTimeRecorderCast) TrackRemoved(t string, tr interface{})  {}
func (c *startTimeRecorderCast) TrackSelected(t string, tr interface{}) {}

func (c *startTimeRecorderCast) snapshot() (loads []float64, played bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]float64{}, c.loads...), c.played
}

// TestResumeStartTimeThreadedToCast: PlaybackController.LoadMedia with
// startTime=42.5 must hand 42.5 to the cast client (the LOAD currentTime the
// cast device receives) and record it as the session's current time.
func TestResumeStartTimeThreadedToCast(t *testing.T) {
	fx := mediatest.Ensure(t)
	cast := &startTimeRecorderCast{}
	pc := NewPlaybackController(cast, 5557)
	profile := defaultReceiverProfileForTest(t)
	f := source.NewMediaSourceFactory(fx.MP4, profile, source.DefaultPolicies())
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var loadErr error
	pc.LoadMedia("127.0.0.1", "session1", src, 42.5, func(err error, _ string) {
		loadErr = err
		close(done)
	})
	<-done
	if loadErr != nil {
		t.Fatalf("load: %v", loadErr)
	}
	loads, played := cast.snapshot()
	if len(loads) != 1 || loads[0] != 42.5 {
		t.Fatalf("cast LoadMedia startTime = %v, want [42.5]", loads)
	}
	if !played {
		t.Error("cast not told to play after load")
	}
	if got := pc.Status().CurrentTime; got != 42.5 {
		t.Fatalf("PlaybackController current time = %v, want 42.5", got)
	}
}

// TestLoaderThreadsStartTime: the full load flow (Loader.LoadMediaByPath with
// startTime=42.5 - the RPC path loadMediaByPath(path, 42.5) → Loader) must
// thread 42.5 into the controller and the cast LOAD.
func TestLoaderThreadsStartTime(t *testing.T) {
	fx := mediatest.Ensure(t)
	cast := &startTimeRecorderCast{}
	pc := NewPlaybackController(cast, 5557)
	l := NewLoader("session1", pc, 5557)
	profile := defaultReceiverProfileForTest(t)
	l.GetMediaProfile = func() (*source.Profile, error) { p := profile; return &p, nil }
	l.PickIPRoute = func(urls []string) (string, error) { return "127.0.0.1", nil }
	l.GetIPs = func() []string { return []string{"127.0.0.1"} }

	res, err := l.LoadMediaByPath(fx.MP4, 42.5, "")
	if err != nil {
		t.Fatalf("LoadMediaByPath: %v", err)
	}
	if res == nil {
		t.Fatal("nil result")
	}
	if got := pc.Status().CurrentTime; got != 42.5 {
		t.Fatalf("controller current time after loader = %v, want 42.5", got)
	}
	loads, _ := cast.snapshot()
	if len(loads) != 1 || loads[0] != 42.5 {
		t.Fatalf("cast LoadMedia startTime = %v, want [42.5]", loads)
	}
}

// TestResumeStartTimeZero: a plain load (startTime 0) passes 0 to the cast.
func TestResumeStartTimeZero(t *testing.T) {
	fx := mediatest.Ensure(t)
	cast := &startTimeRecorderCast{}
	pc := NewPlaybackController(cast, 5557)
	profile := defaultReceiverProfileForTest(t)
	f := source.NewMediaSourceFactory(fx.MP4, profile, source.DefaultPolicies())
	src, _, _, err := f.Run()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	pc.LoadMedia("127.0.0.1", "session1", src, 0, func(err error, _ string) { close(done) })
	<-done
	loads, _ := cast.snapshot()
	if len(loads) != 1 || loads[0] != 0 {
		t.Fatalf("cast LoadMedia startTime = %v, want [0]", loads)
	}
}
