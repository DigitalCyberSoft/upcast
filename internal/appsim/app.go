package appsim

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
)

// PlaybackState is the App's derived transport state from the latest /status.
type PlaybackState string

const (
	// StateStopped: nothing loaded (mediaId == "").
	StateStopped PlaybackState = "stopped"
	// StatePlaying: media loaded and isPlaying true.
	StatePlaying PlaybackState = "playing"
	// StatePaused: media loaded but isPlaying false.
	StatePaused PlaybackState = "paused"
)

// App models the real client's state machine over a Client: it joins a session,
// loads media, and polls /status, tracking playback state, position/duration,
// volume, subtitle state and the server-authoritative next-episode contract
// (nextEpisode + nextEpisodeIn). The server owns auto-advance; the App only
// reflects it and confirms/vetoes.
//
// All wait helpers are context-driven and poll on a bounded ticker - no
// unbounded sleeps. Set PollInterval small in tests for speed.
type App struct {
	Client       *Client
	PollInterval time.Duration

	mu   sync.Mutex
	snap StatusResponse
	have bool
}

// NewApp builds an App over c with a 1s default poll interval.
func NewApp(c *Client) *App {
	return &App{Client: c, PollInterval: time.Second}
}

// Refresh fetches /status once and updates the cached snapshot.
func (a *App) Refresh(ctx context.Context) (StatusResponse, error) {
	st, err := a.Client.Status(ctx)
	if err != nil {
		return st, err
	}
	a.mu.Lock()
	a.snap = st
	a.have = true
	a.mu.Unlock()
	return st, nil
}

// Snapshot returns the most recent /status the App has seen.
func (a *App) Snapshot() StatusResponse {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snap
}

// State derives the transport state from the latest snapshot.
func (a *App) State() PlaybackState {
	a.mu.Lock()
	defer a.mu.Unlock()
	return stateOf(a.snap)
}

func stateOf(s StatusResponse) PlaybackState {
	if s.MediaID == "" {
		return StateStopped
	}
	if s.IsPlaying {
		return StatePlaying
	}
	return StatePaused
}

// Position returns the last-seen playback position in whole seconds (0 when
// unknown).
func (a *App) Position() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.snap.CurrentTime != nil {
		return int(*a.snap.CurrentTime)
	}
	return 0
}

// Duration returns the last-seen media duration in whole seconds (0 when
// unknown).
func (a *App) Duration() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.snap.Duration != nil {
		return int(*a.snap.Duration)
	}
	return 0
}

// Volume returns the last-seen receiver volume as a 0..100 level (-1 when the
// server did not report one).
func (a *App) Volume() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.snap.Volume == nil {
		return -1
	}
	return int(*a.snap.Volume*100 + 0.5)
}

// SubtitlesActive reports whether the loaded media's subtitle track is on.
func (a *App) SubtitlesActive() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snap.Subtitles != nil && *a.snap.Subtitles
}

// MediaID returns the current playing path ("" when nothing is loaded).
func (a *App) MediaID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snap.MediaID
}

// NextEpisode returns the pending auto-advance episode, or nil when none is
// armed.
func (a *App) NextEpisode() *keystone.NextEpisode {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snap.NextEpisode
}

// NextEpisodeIn returns whole seconds until the server auto-advances (0 when not
// counting down).
func (a *App) NextEpisodeIn() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snap.NextEpisodeIn
}

// pollInterval returns the effective poll interval (1s default).
func (a *App) pollInterval() time.Duration {
	if a.PollInterval > 0 {
		return a.PollInterval
	}
	return time.Second
}

// poll refreshes /status until pred is satisfied, or ctx expires. It checks
// immediately, then on each tick. The wait is a bounded select (ctx.Done vs a
// timer) - never an unbounded sleep.
func (a *App) poll(ctx context.Context, pred func(StatusResponse) bool) (StatusResponse, error) {
	iv := a.pollInterval()
	for {
		st, err := a.Refresh(ctx)
		if err != nil {
			return st, err
		}
		if pred(st) {
			return st, nil
		}
		t := time.NewTimer(iv)
		select {
		case <-ctx.Done():
			t.Stop()
			return st, ctx.Err()
		case <-t.C:
		}
	}
}

// ---------------------------------------------------------------------------
// Actions
// ---------------------------------------------------------------------------

// JoinSession joins the cast session on the named receiver. Returns an error
// when the server reports failure.
func (a *App) JoinSession(ctx context.Context, device string) error {
	r, err := a.Client.JoinSession(ctx, device)
	if err != nil {
		return err
	}
	if !r.Success {
		return fmt.Errorf("appsim: join-session(%q) failed%s", device, reason(r))
	}
	return nil
}

// LoadMedia loads a media path at positionSec on the joined session.
func (a *App) LoadMedia(ctx context.Context, path string, positionSec int) error {
	r, err := a.Client.LoadMedia(ctx, path, positionSec, "")
	if err != nil {
		return err
	}
	if !r.Success {
		return fmt.Errorf("appsim: load-media(%q) failed%s", path, reason(r))
	}
	return nil
}

// ConfirmNext confirms the pending auto-advance (loads the next episode now).
func (a *App) ConfirmNext(ctx context.Context) error {
	r, err := a.Client.PlayNext(ctx)
	if err != nil {
		return err
	}
	if !r.Success {
		return fmt.Errorf("appsim: play-next failed%s", reason(r))
	}
	return nil
}

// VetoNext vetoes the pending auto-advance (the server will not auto-load; the
// next episode stays available for a manual ConfirmNext).
func (a *App) VetoNext(ctx context.Context) error {
	r, err := a.Client.CancelNextEpisode(ctx)
	if err != nil {
		return err
	}
	if !r.Success {
		return fmt.Errorf("appsim: cancel-next-episode failed%s", reason(r))
	}
	return nil
}

// ---------------------------------------------------------------------------
// Scenario helpers
// ---------------------------------------------------------------------------

// CastAndWait loads path (assuming a session is already joined) and waits until
// playback reaches Playing. Join a receiver first with JoinSession for a real
// cast.
func (a *App) CastAndWait(ctx context.Context, path string) error {
	if err := a.LoadMedia(ctx, path, 0); err != nil {
		return err
	}
	_, err := a.WaitForState(ctx, StatePlaying)
	return err
}

// WaitForState polls until the derived transport state equals state.
func (a *App) WaitForState(ctx context.Context, state PlaybackState) (StatusResponse, error) {
	return a.poll(ctx, func(s StatusResponse) bool { return stateOf(s) == state })
}

// WaitForNextEpisodePrompt polls until the server arms a next episode
// (nextEpisode present) and returns it.
func (a *App) WaitForNextEpisodePrompt(ctx context.Context) (keystone.NextEpisode, error) {
	st, err := a.poll(ctx, func(s StatusResponse) bool { return s.NextEpisode != nil })
	if err != nil {
		return keystone.NextEpisode{}, err
	}
	return *st.NextEpisode, nil
}

// AutoAdvanceSeries drives a series from the currently-loaded episode to its
// end, confirming each server-armed next episode and asserting the advance is
// the numerically-next episode (E1→E2→…→E10→E11, never the lexical E1→E10).
// It returns the ordered list of episode paths that played (including the
// starting one). The server is authoritative on which episode is next; this
// asserts that authority produced numeric order.
func (a *App) AutoAdvanceSeries(ctx context.Context) ([]string, error) {
	st, err := a.Refresh(ctx)
	if err != nil {
		return nil, err
	}
	current := st.MediaID
	if current == "" {
		return nil, fmt.Errorf("appsim: no media loaded to advance from")
	}
	played := []string{current}

	for {
		// Read the settled next-episode state for the current episode. The
		// server arms the next synchronously on load, so once we observe the
		// current path, nextEpisode is either populated (more to play) or nil
		// (this is the last episode).
		cur := current
		st, err = a.poll(ctx, func(s StatusResponse) bool { return s.MediaID == cur })
		if err != nil {
			return played, err
		}
		if st.NextEpisode == nil {
			// No successor: the series has ended.
			return played, nil
		}
		next := st.NextEpisode.Path
		if !isNumericNext(current, next) {
			return played, fmt.Errorf(
				"appsim: out-of-order auto-advance from %q to %q (expected the numerically-next episode, not a lexical jump)",
				current, next)
		}
		if err := a.ConfirmNext(ctx); err != nil {
			return played, err
		}
		// Wait for the advance to take effect.
		want := next
		if _, err := a.poll(ctx, func(s StatusResponse) bool { return s.MediaID == want }); err != nil {
			return played, err
		}
		played = append(played, next)
		current = next
	}
}

// reason renders a trailing " (reason: X)" for a failed BasicResponse, or "".
func reason(r BasicResponse) string {
	if r.Reason == "" {
		return ""
	}
	return " (reason: " + r.Reason + ")"
}

// seasonEpRe matches a SxxEyy tag anywhere in a path, case-insensitive, with
// any digit width so non-zero-padded numbers (E1..E11) parse numerically.
var seasonEpRe = regexp.MustCompile(`(?i)s(\d+)[ ._-]?e(\d+)`)

// parseSeasonEp extracts (season, episode) as integers from a path's SxxEyy
// tag. ok is false when no tag is present.
func parseSeasonEp(path string) (season, episode int, ok bool) {
	m := seasonEpRe.FindStringSubmatch(path)
	if m == nil {
		return 0, 0, false
	}
	s, err1 := strconv.Atoi(m[1])
	e, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return s, e, true
}

// isNumericNext reports whether next is the immediate numeric successor of
// current: the next episode in the same season, or the first episode of the
// next season on a rollover. Parsed as integers, so it rejects a lexical jump
// (E1→E10) that a string sort would produce.
func isNumericNext(current, next string) bool {
	cs, ce, ok1 := parseSeasonEp(current)
	ns, ne, ok2 := parseSeasonEp(next)
	if !ok1 || !ok2 {
		return false
	}
	if ns == cs {
		return ne == ce+1
	}
	if ns == cs+1 {
		return ne == 1
	}
	return false
}
