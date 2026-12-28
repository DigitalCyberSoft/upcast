package server

// localsubs_test.go covers issue #113 (embedded subtitles) and issue #2 (audio
// selection) for the local "This device" player. E-AC-3/DTS audio forces the
// local HLS transcode (issue #104), so the embedded subrip streams and the
// audio streams are reachable - the bug was that the local path only ever
// looked for sidecar subtitles and had no audio selector. These tests drive the
// real /local-tracks + /local-subtitle routes over committed fixtures, proving
// subtitle tracks are enumerated and extracted to real WebVTT cues (?track=<n>)
// and audio tracks are enumerated. The routes are session-independent - no cast
// session exists in these tests (a.Media is nil) - so they also prove no cast.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/localhls"
	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
)

// getLocalSubtitle issues GET /local-subtitle?<query> against the app.
func getLocalSubtitle(a *App, query string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/local-subtitle?"+query, nil)
	r.RemoteAddr = testClient
	a.handleLocalSubtitle(rec, r)
	return rec
}

// getLocalTracks issues GET /local-tracks?name=<name> against the app.
func getLocalTracks(a *App, name string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/local-tracks?name="+name, nil)
	r.RemoteAddr = testClient
	a.handleLocalTracks(rec, r)
	return rec
}

type localSubList struct {
	Success  bool `json:"success"`
	Subtitle []struct {
		Track    int    `json:"track"`
		Language string `json:"language"`
		Codec    string `json:"codec"`
		Title    string `json:"title"`
		Source   string `json:"source"`
	} `json:"subtitle"`
	Audio []struct {
		Track    int    `json:"track"`
		Language string `json:"language"`
		Codec    string `json:"codec"`
		Channels int    `json:"channels"`
		Default  bool   `json:"default"`
	} `json:"audio"`
}

// TestLocalSubtitleListsEmbeddedTrack: ?list=1 enumerates the fixture's embedded
// English subrip stream (the bug: the local player never saw embedded tracks).
func TestLocalSubtitleListsEmbeddedTrack(t *testing.T) {
	if _, err := exec.LookPath(probe.FFprobePath); err != nil {
		t.Skipf("ffprobe unavailable: %v", err)
	}
	if !fixtureExists(t, "sample-font.mkv") {
		t.Skip("sample-font.mkv fixture missing")
	}
	a := appForFixtures(t)
	res := getLocalTracks(a, "sample-font.mkv").Result()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d, want 200", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	var out localSubList
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("parse list: %v\n%s", err, body)
	}
	if !out.Success {
		t.Fatalf("list success=false: %s", body)
	}
	var found bool
	for _, s := range out.Subtitle {
		if s.Source == "embedded" && s.Codec == "subrip" && s.Language == "eng" {
			found = true
			if s.Track < 0 {
				t.Errorf("embedded track index = %d, want the real subtitle stream index", s.Track)
			}
		}
	}
	if !found {
		t.Fatalf("embedded English subrip track not listed:\n%s", body)
	}
}

// TestLocalSubtitleExtractsEmbeddedWebVTT: ?track=<n> extracts the embedded
// stream to WebVTT with real cue text and timing (the "render" half of #113).
func TestLocalSubtitleExtractsEmbeddedWebVTT(t *testing.T) {
	if _, err := exec.LookPath(localhls.FFmpegPath); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	if !fixtureExists(t, "sample-font.mkv") {
		t.Skip("sample-font.mkv fixture missing")
	}
	a := appForFixtures(t)
	// Discover the embedded track index from the list, then extract exactly it.
	var list localSubList
	lb, _ := io.ReadAll(getLocalTracks(a, "sample-font.mkv").Result().Body)
	if err := json.Unmarshal(lb, &list); err != nil {
		t.Fatalf("parse list: %v\n%s", err, lb)
	}
	track := -1
	for _, s := range list.Subtitle {
		if s.Source == "embedded" {
			track = s.Track
			break
		}
	}
	if track < 0 {
		t.Fatalf("no embedded track to extract:\n%s", lb)
	}
	res := getLocalSubtitle(a, "track="+strconv.Itoa(track)+"&name=sample-font.mkv").Result()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("extract status = %d, want 200", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/vtt") {
		t.Errorf("Content-Type = %q, want text/vtt", ct)
	}
	vtt, _ := io.ReadAll(res.Body)
	if !strings.HasPrefix(strings.TrimSpace(string(vtt)), "WEBVTT") {
		t.Fatalf("extracted body is not WebVTT:\n%s", vtt)
	}
	if !strings.Contains(string(vtt), "-->") {
		t.Errorf("extracted WebVTT has no cue timing:\n%s", vtt)
	}
	if !strings.Contains(string(vtt), "Hello from the upcast tests") {
		t.Errorf("extracted WebVTT missing the fixture's cue text:\n%s", vtt)
	}
}

// TestLocalSubtitleNoEmbeddedForPlainFile: a file with no subtitle streams and
// no sidecar lists nothing (success:true, empty) and 404s a bogus track index -
// the honest "no subtitles" path, and proof an arbitrary -map cannot be injected.
func TestLocalSubtitleNoEmbeddedForPlainFile(t *testing.T) {
	if _, err := exec.LookPath(probe.FFprobePath); err != nil {
		t.Skipf("ffprobe unavailable: %v", err)
	}
	if !fixtureExists(t, "sample.webm") {
		t.Skip("sample.webm fixture missing")
	}
	a := appForFixtures(t)
	var out localSubList
	body, _ := io.ReadAll(getLocalTracks(a, "sample.webm").Result().Body)
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("parse list: %v\n%s", err, body)
	}
	if !out.Success {
		t.Errorf("list success=false for a plain file; want true + empty")
	}
	if len(out.Subtitle) != 0 {
		t.Errorf("plain file listed %d subtitle tracks, want 0: %s", len(out.Subtitle), body)
	}
	bogus := getLocalSubtitle(a, "track=9&name=sample.webm").Result()
	if bogus.StatusCode != http.StatusNotFound {
		t.Errorf("bogus track status = %d, want 404", bogus.StatusCode)
	}
}

// TestLocalTracksListsAudio: /local-tracks enumerates the file's audio
// stream(s) with exactly one marked default (issue #2 - the local player's
// audio selector). sample.mkv carries two audio streams (aac + ac3).
func TestLocalTracksListsAudio(t *testing.T) {
	if _, err := exec.LookPath(probe.FFprobePath); err != nil {
		t.Skipf("ffprobe unavailable: %v", err)
	}
	if !fixtureExists(t, "sample.mkv") {
		t.Skip("sample.mkv fixture missing")
	}
	a := appForFixtures(t)
	var out localSubList
	body, _ := io.ReadAll(getLocalTracks(a, "sample.mkv").Result().Body)
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("parse: %v\n%s", err, body)
	}
	if len(out.Audio) == 0 {
		t.Fatalf("no audio tracks listed for sample.mkv:\n%s", body)
	}
	defaults := 0
	for _, at := range out.Audio {
		if at.Default {
			defaults++
		}
		if at.Codec == "" {
			t.Errorf("audio track missing codec:\n%s", body)
		}
	}
	if defaults != 1 {
		t.Errorf("want exactly 1 default audio track, got %d:\n%s", defaults, body)
	}
}

// TestLocalHLSAudioAlwaysAAC: the served local HLS segment's audio is AAC even
// when the SELECTED source audio is AC-3 (issue #114 - the guarantee that makes
// the audio browser-playable; and issue #2 - selecting a non-default audio
// stream). sample.mkv carries aac (default) + ac3 audio; we transcode the AC-3
// stream via WriteSegmentAudio and probe the served segment.
func TestLocalHLSAudioAlwaysAAC(t *testing.T) {
	if _, err := exec.LookPath(localhls.FFmpegPath); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	if !fixtureExists(t, "sample.mkv") {
		t.Skip("sample.mkv fixture missing")
	}
	a := appForFixtures(t)
	plan, err := a.transcoder().PlanFor(filepath.Join(fixturesDir(t), "sample.mkv"), 0, localhls.Reencode)
	if err != nil {
		t.Fatalf("PlanFor: %v", err)
	}
	// Find the AC-3 (non-default) audio stream to exercise selection + transcode.
	ac3 := -1
	for _, at := range plan.Audios {
		if at.Codec == "ac3" {
			ac3 = at.Stream
		}
	}
	if ac3 < 0 {
		t.Skip("sample.mkv has no ac3 audio stream")
	}
	probeSegAudio := func(audioStream int) string {
		seg := filepath.Join(t.TempDir(), "seg.ts")
		f, err := os.Create(seg)
		if err != nil {
			t.Fatal(err)
		}
		if err := plan.WriteSegmentAudio(context.Background(), f, 0, plan.AudioStreamOrDefault(audioStream), 1, ""); err != nil {
			f.Close()
			t.Fatalf("WriteSegmentAudio(%d): %v", audioStream, err)
		}
		f.Close()
		out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0",
			"-show_entries", "stream=codec_name", "-of", "default=nokey=1:noprint_wrappers=1", seg).Output()
		if err != nil {
			t.Fatalf("ffprobe served segment: %v", err)
		}
		// An MPEG-TS audio PID can be reported once per program; take the first
		// non-empty codec line (they are identical).
		for _, ln := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if ln = strings.TrimSpace(ln); ln != "" {
				return ln
			}
		}
		return ""
	}
	if codec := probeSegAudio(ac3); codec != "aac" {
		t.Errorf("AC-3 audio stream served as %q, want aac (issue #114 makes it browser-playable)", codec)
	}
	if codec := probeSegAudio(-1); codec != "aac" { // default audio stream too
		t.Errorf("default audio stream served as %q, want aac", codec)
	}
}
