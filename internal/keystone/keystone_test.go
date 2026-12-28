package keystone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/upnp"
	"github.com/google/uuid"

	"github.com/DigitalCyberSoft/upcast/internal/server"
)

// ---------------------------------------------------------------------------
// Stubs
// ---------------------------------------------------------------------------

type stubSettings struct {
	mu       sync.Mutex
	data     map[string]string
	setKeys  []string
	setVals  []string
	setCount int
}

func newStubSettings() *stubSettings {
	return &stubSettings{data: map[string]string{}}
}

func (s *stubSettings) Get(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data[key], nil
}

func (s *stubSettings) Set(key string, value interface{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Only the string form is exercised by the keystone paths today (the
	// keystoneId); bool values (UPNP_ENABLED via /set-settings) are recorded
	// by their JSON form.
	str, _ := value.(string)
	s.data[key] = str
	s.setKeys = append(s.setKeys, key)
	s.setVals = append(s.setVals, str)
	s.setCount++
	return nil
}

func (s *stubSettings) IsValidKey(key string) bool {
	return key == KeyKeystoneID || key == KeyComputerName || key == "UPNP_ENABLED"
}

// GetBool implements keystone.Settings for the stub: the stored raw value is
// "true" when a boolean setting was set (the store-backed implementation
// decodes a JSON bool; the stub keeps plain strings).
func (s *stubSettings) GetBool(key string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data[key] == "true", nil
}

type stubDeviceStore struct {
	mu            sync.Mutex
	devices       map[string]*Device
	changes       map[string][]*Change
	needsRefresh  []string
	totalCountSet map[string]int64
	cleared       [][]*Change
	removed       []string
	added         []string
	// changeCountByDevice overrides GetDeviceChangeCount per device.
	changeCountByDevice map[string]int64
}

func newStubDeviceStore() *stubDeviceStore {
	return &stubDeviceStore{
		devices:             map[string]*Device{},
		changes:             map[string][]*Change{},
		totalCountSet:       map[string]int64{},
		changeCountByDevice: map[string]int64{},
	}
}

func (d *stubDeviceStore) AddDevice(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.added = append(d.added, id)
	d.devices[id] = &Device{KeystoneID: id, NeedsRefresh: true, DateAdded: time.Now().UnixMilli()}
	return nil
}

func (d *stubDeviceStore) RemoveDevice(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.removed = append(d.removed, id)
	delete(d.devices, id)
	delete(d.changes, id)
	return nil
}

func (d *stubDeviceStore) GetDevice(id string) (*Device, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	dev, ok := d.devices[id]
	if !ok {
		return nil, nil
	}
	copyDev := *dev
	return &copyDev, nil
}

func (d *stubDeviceStore) GetDeviceChangeCount(id string) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n, ok := d.changeCountByDevice[id]; ok {
		return n, nil
	}
	return int64(len(d.changes[id])), nil
}

func (d *stubDeviceStore) GetDeviceChanges(id string) ([]*Change, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*Change, len(d.changes[id]))
	copy(out, d.changes[id])
	return out, nil
}

func (d *stubDeviceStore) ClearChanges(changes []*Change) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cleared = append(d.cleared, changes)
	ids := map[string]bool{}
	for _, c := range changes {
		ids[c.ID] = true
	}
	for _, id := range d.changes {
		kept := id[:0]
		for _, c := range id {
			if !ids[c.ID] {
				kept = append(kept, c)
			}
		}
	}
	return nil
}

func (d *stubDeviceStore) SetDeviceNeedsRefresh(id string, v bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.needsRefresh = append(d.needsRefresh, id)
	if dev, ok := d.devices[id]; ok {
		dev.NeedsRefresh = v
	}
	return nil
}

func (d *stubDeviceStore) SetDeviceTotalChangeCount(id string, n int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.totalCountSet[id] = n
	if dev, ok := d.devices[id]; ok {
		dev.TotalChangeCount = n
	}
	return nil
}

func (d *stubDeviceStore) SubscribeChanges(id string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	return ch, func() {}
}

type stubLibrary struct {
	mu           sync.Mutex
	scanning     bool
	progress     ScanProgress
	lastSyncDate int64
	scanned      bool
	docs         []*LibraryDoc
	infos        []WatchedDir
	// readiness holds injected per-path in-progress snapshots (issue #43).
	readiness map[string]InProgressStream
	// recorded calls (import-filter endpoints)
	addedPath  string
	addedMin   int
	setMinPath string
	setMinVal  int
	// issue-34 hide list (hide/unhide/hidden endpoints)
	hidePath    string
	unhidePath  string
	hiddenDocs  []HiddenEntry
	hideCalls   int
	unhideCalls int
	// /watch-all resolution stub: the canned doc returned (nil = not found)
	// and the args the resolver was called with.
	watchAllDoc    *LibraryDoc
	watchAllSeries string
	watchAllSeason string
	watchAllProbe  WatchedProber
	watchAllErr    error
}

func (l *stubLibrary) GetFirstUnwatchedEpisode(probe WatchedProber, normalizedName, season string) (*LibraryDoc, bool, error) {
	l.watchAllSeries = normalizedName
	l.watchAllSeason = season
	l.watchAllProbe = probe
	if l.watchAllErr != nil {
		return nil, false, l.watchAllErr
	}
	if l.watchAllDoc == nil {
		return nil, false, nil
	}
	return l.watchAllDoc, true, nil
}

func (l *stubLibrary) IsScanning() bool           { return l.scanning }
func (l *stubLibrary) ScanProgress() ScanProgress { return l.progress }
func (l *stubLibrary) Readiness(path string) (InProgressStream, bool) {
	// Stub: the live in-progress readiness snapshot, injected by tests via
	// readiness (issue #43).
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.readiness == nil {
		return InProgressStream{}, false
	}
	if rs, ok := l.readiness[path]; ok {
		return rs, true
	}
	return InProgressStream{}, false
}
func (l *stubLibrary) LastSyncDate() int64        { return l.lastSyncDate }
func (l *stubLibrary) ScanByPriority()            { l.scanned = true }
func (l *stubLibrary) WatcherStats() WatcherStats { return WatcherStats{} }
func (l *stubLibrary) GetLibraryList() ([]*LibraryDoc, error) {
	out := make([]*LibraryDoc, len(l.docs))
	copy(out, l.docs)
	return out, nil
}

func (l *stubLibrary) GetWatchedDirectories() ([]string, error) { return nil, nil }
func (l *stubLibrary) GetWatchedDirectoryInfos() ([]WatchedDir, error) {
	return l.infos, nil
}
func (l *stubLibrary) AddDirectory(dir string, minDurationSec int) error {
	l.addedPath, l.addedMin = dir, minDurationSec
	return nil
}
func (l *stubLibrary) SetMinDuration(dir string, minDurationSec int) error {
	l.setMinPath, l.setMinVal = dir, minDurationSec
	return nil
}
func (l *stubLibrary) RemoveDirectory(dir string) error { return nil }

func (l *stubLibrary) HideByPath(path string) error {
	l.hidePath, l.hideCalls = path, l.hideCalls+1
	return nil
}
func (l *stubLibrary) UnhideByPath(path string) error {
	l.unhidePath, l.unhideCalls = path, l.unhideCalls+1
	return nil
}
func (l *stubLibrary) ListHidden() ([]HiddenEntry, error) {
	out := make([]HiddenEntry, len(l.hiddenDocs))
	copy(out, l.hiddenDocs)
	return out, nil
}

type stubSession struct {
	mu             sync.Mutex
	sessionID      string
	playing        bool
	pairErr        error
	joinErr        error
	loadErr        error
	pairCalls      [][2]string
	cancelCalls    []string
	joinCalls      []string
	loadCalls      [][4]interface{} // {mediaID, startTime, advanceSeason, quality}
	editCalls      int
	playCalls      int
	pauseCalls     int
	stopCalls      int
	seekCalls      []float64
	volumeCalls    []float64
	playErr        error
	pauseErr       error
	stopErr        error
	seekErr        error
	volumeErr      error
	subsCalls      []bool
	subsOn         bool
	desktopName    string
	desktopResult  bool
	volumeLevel    float64
	mediaID        string
	nextEp         *NextEpisode
	nextEpIn       int
	playNextCalls  int
	cancelNextEps  int
	castDiag       string
	castDiagURL    string
	quality        string
	qualityPresets []QualityPresetInfo
	lastSpecs      *DeviceSpecs
	transcode      *TranscodeStatus
	styleCalls     []styleCall
	videoScale     string
	nextNowCalls   int
	headless       bool // true = no desktop UI attached (headless session)
	trackSubtitle  []TrackInfo
	trackAudio     []TrackInfo
	trackListErr   error
	subtitleCalls  []string
	subtitleErr    error
	audioCalls     []string
	audioErr       error

	// playlist surface (module 71/72 over HTTP)
	playlistList    []PlaylistSummary
	playlistDoc     *PlaylistDoc
	playlistErr     error
	playlistStatus  *PlaylistStatus
	createCalls     []string
	updateCalls     [][2]interface{} // {id, items} recorded on update
	updateErr       error
	removeCalls     []int64
	selectCalls     []int64
	selectItemCalls []string
	modeCalls       []string
	modeErr         error
}

// styleCall records one SetSubtitleStyle invocation (the /subtitle-style
// endpoint's delegated call).
type styleCall struct{ size, color, position string }

func (s *stubSession) SessionID() string { return s.sessionID }
func (s *stubSession) IsPlaying() bool   { return s.playing }

func (s *stubSession) PairWithDevice(keystoneID, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pairCalls = append(s.pairCalls, [2]string{keystoneID, name})
	return s.pairErr
}

func (s *stubSession) CancelPairRequest(keystoneID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelCalls = append(s.cancelCalls, keystoneID)
}

func (s *stubSession) JoinSession(sessionID, deviceName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.joinCalls = append(s.joinCalls, sessionID+"|"+deviceName)
	return s.joinErr
}

func (s *stubSession) DiscoverDevices() ([]CastDevice, error) {
	return []CastDevice{{Name: "Living Room TV", Address: "192.168.1.179:8009", Model: "Google TV Streamer"}}, nil
}

func (s *stubSession) LoadMedia(mediaID string, startTime int, advanceSeason string, quality string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadCalls = append(s.loadCalls, [4]interface{}{mediaID, startTime, advanceSeason, quality})
	return s.loadErr
}

func (s *stubSession) LoadMediaWithSpecs(mediaID string, startTime int, advanceSeason string, quality string, specs DeviceSpecs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadCalls = append(s.loadCalls, [4]interface{}{mediaID, startTime, advanceSeason, quality})
	s.lastSpecs = &specs
	return s.loadErr
}

func (s *stubSession) CurrentQuality() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.quality
}

func (s *stubSession) QualityPresets() []QualityPresetInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.qualityPresets
}

func (s *stubSession) DeviceSpecs() *DeviceSpecs {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastSpecs != nil {
		return s.lastSpecs
	}
	return nil
}

func (s *stubSession) TranscodeStatus() *TranscodeStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transcode
}

func (s *stubSession) EditLibraryDirectories() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.editCalls++
}

// HasDesktopUI reports whether the stub models a connected desktop UI.
// Defaults to true (the stub stands in for a paired desktop); the headless
// (no UI) case sets headless.
func (s *stubSession) HasDesktopUI() bool { return !s.headless }

func (s *stubSession) Play() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.playCalls++
	return s.playErr
}

func (s *stubSession) Pause() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pauseCalls++
	return s.pauseErr
}

func (s *stubSession) SeekTo(seconds float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seekCalls = append(s.seekCalls, seconds)
	return s.seekErr
}

func (s *stubSession) SetVolume(level float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.volumeCalls = append(s.volumeCalls, level)
	return s.volumeErr
}

func (s *stubSession) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopCalls++
	return s.stopErr
}

func (s *stubSession) GetDuration() (float64, error)    { return 90, nil }
func (s *stubSession) GetCurrentTime() (float64, error) { return 42, nil }
func (s *stubSession) VolumeLevel() float64             { return s.volumeLevel }
func (s *stubSession) SetAudioBoost(gain float64) error { return nil }
func (s *stubSession) AudioBoostLevel() float64         { return 1 }
func (s *stubSession) CastDevice() string               { return "" }
func (s *stubSession) MediaTitle() string               { return "test-clip" }
func (s *stubSession) SetSubtitles(on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subsCalls = append(s.subsCalls, on)
	return nil
}
func (s *stubSession) SubtitlesActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subsOn
}
func (s *stubSession) TrackList() ([]TrackInfo, []TrackInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trackSubtitle, s.trackAudio, s.trackListErr
}
func (s *stubSession) SelectSubtitleTrack(identifier string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subtitleCalls = append(s.subtitleCalls, identifier)
	return s.subtitleErr
}
func (s *stubSession) SelectAudioTrack(identifier string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audioCalls = append(s.audioCalls, identifier)
	return s.audioErr
}
func (s *stubSession) MediaID() string           { return s.mediaID }
func (s *stubSession) NextEpisode() *NextEpisode { return s.nextEp }
func (s *stubSession) NextEpisodeIn() int        { return s.nextEpIn }
func (s *stubSession) PlayNext() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.playNextCalls++
}
func (s *stubSession) CancelNextEpisode() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelNextEps++
}
func (s *stubSession) CastDiagnostic() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.castDiag, s.castDiagURL
}
func (s *stubSession) SetSubtitleStyle(size, color, position string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.styleCalls = append(s.styleCalls, styleCall{size, color, position})
	return nil
}

func (s *stubSession) SetVideoScale(mode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.videoScale = mode
	return nil
}

func (s *stubSession) VideoScaleMode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.videoScale == "" {
		return "normal"
	}
	return s.videoScale
}

func (s *stubSession) PlayNextNow() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextNowCalls++
}

func (s *stubSession) PlaylistList() ([]PlaylistSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.playlistList, s.playlistErr
}

func (s *stubSession) PlaylistDetails(id int64) (*PlaylistDoc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.playlistDoc, s.playlistErr
}

func (s *stubSession) CreatePlaylist(name string) (*PlaylistDoc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.createCalls = append(s.createCalls, name)
	if s.playlistErr != nil {
		return nil, s.playlistErr
	}
	return &PlaylistDoc{ID: 7, Name: name, Items: []PlaylistItem{}, RepeatMode: "off"}, nil
}

func (s *stubSession) UpdatePlaylist(id int64, name string, items []PlaylistItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updateCalls = append(s.updateCalls, [2]interface{}{id, items})
	return s.updateErr
}

func (s *stubSession) RemovePlaylist(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeCalls = append(s.removeCalls, id)
	return s.playlistErr
}

func (s *stubSession) SelectPlaylist(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.selectCalls = append(s.selectCalls, id)
	return s.playlistErr
}

func (s *stubSession) SelectPlaylistItem(itemID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.selectItemCalls = append(s.selectItemCalls, itemID)
	return s.playlistErr
}

func (s *stubSession) SetPlaylistRepeatMode(mode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modeCalls = append(s.modeCalls, mode)
	return s.modeErr
}

func (s *stubSession) PlaylistStatus() *PlaylistStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.playlistStatus
}

type stubReg struct {
	mu     sync.Mutex
	calls  [][]string
	err    error
	delays []time.Duration // set by the server via RetryDelay for observation
}

func (r *stubReg) Register(ips []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string(nil), ips...))
	return r.err
}

func (r *stubReg) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *stubReg) last() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) == 0 {
		return nil
	}
	return r.calls[len(r.calls)-1]
}

func (r *stubReg) setErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

// ---------------------------------------------------------------------------
// Test harness
// ---------------------------------------------------------------------------

type harness struct {
	ks       *KeystoneServer
	settings *stubSettings
	devices  *stubDeviceStore
	library  *stubLibrary
	session  *stubSession
	reg      *stubReg
	srv      *httptest.Server
}

// newHarness builds a server with stubs. ipOverride controls the IP set used
// for the first-boot registration ("" = real machine interfaces).
func newHarness(t *testing.T, ipOverride []string) *harness {
	t.Helper()
	h := &harness{
		settings: newStubSettings(),
		devices:  newStubDeviceStore(),
		library:  &stubLibrary{},
		session:  &stubSession{volumeLevel: 0.5},
		reg:      &stubReg{},
	}
	opts := Options{AutoPair: false} // queue-path tests exercise the original flow
	h.ks = NewWithOptions(h.settings, h.devices, h.library, h.reg, opts)
	if ipOverride != nil {
		h.ks.IPs = func() []string { return ipOverride }
	}
	h.srv = httptest.NewServer(h.ks.Handler())
	t.Cleanup(func() {
		h.srv.Close()
		h.ks.Close()
	})
	return h
}

func (h *harness) get(t *testing.T, path string) map[string]interface{} {
	t.Helper()
	resp, err := http.Get(h.srv.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("GET %s: Content-Type = %q, want application/json", path, ct)
	}
	var out map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("GET %s: decode: %v", path, err)
	}
	return out
}

// getFrom serves path through the harness handler with a synthetic RemoteAddr
// - the loopback gate (/browse T2) keys on nothing else - returning the status
// code and the decoded JSON body.
func (h *harness) getFrom(t *testing.T, path, remoteAddr string) (int, map[string]interface{}) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	h.srv.Config.Handler.ServeHTTP(rec, req)
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("GET %s: Content-Type = %q, want application/json", path, ct)
	}
	var out map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("GET %s: decode: %v", path, err)
	}
	return rec.Code, out
}

func boolPtr(b bool) *bool    { return &b }
func int64Ptr(n int64) *int64 { return &n }

// pendingCount returns the number of queued requests (lock-protected read
// for tests).
func (ks *KeystoneServer) pendingCount() int {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	return len(ks.pending)
}

// waitFor polls until cond is true or the timeout elapses.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ---------------------------------------------------------------------------
// /status
// ---------------------------------------------------------------------------

func TestStatusValid(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.settings.data["COMPUTER_NAME"] = "My Mac"
	h.session.sessionID = "cast-session-1"
	h.session.playing = true
	h.library.scanning = true
	h.library.progress = ScanProgress{TotalMediaFiles: 10, TotalFiles: 20, TotalDirectories: 3, ScanTime: 42}
	h.library.lastSyncDate = 123456789
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", TotalChangeCount: 7, NeedsRefresh: true}

	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2&subscriptionId=sub&purchaseToken=tok")

	want := map[string]interface{}{
		"success":         true,
		"keystoneId":      h.ks.KeystoneID(),
		"keystoneVersion": float64(2),
		"name":            "My Mac",
		"isScanning":      true,
		"sessionId":       "cast-session-1",
		"isPlaying":       true,
		"lastSyncDate":    float64(123456789),
		"isPremium":       false,
		"hasChanges":      true,
		"changeCount":     float64(7),
		// finishedWindow is the "basically finished" window the PWA reads -
		// the single constant the session writer zeroes against (pinned by
		// session/progress_window_test.go), so the wire value is the contract.
		"finishedWindow": float64(FinishedWindowSeconds),
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("status field %q = %v (%T), want %v", k, body[k], body[k], v)
		}
	}
	sp, ok := body["scanProgress"].(map[string]interface{})
	if !ok {
		t.Fatalf("scanProgress missing or wrong type: %v", body["scanProgress"])
	}
	for k, v := range map[string]interface{}{
		"totalMediaFiles":  float64(10),
		"totalFiles":       float64(20),
		"totalDirectories": float64(3),
		"scanTime":         float64(42),
	} {
		if sp[k] != v {
			t.Errorf("scanProgress.%s = %v, want %v", k, sp[k], v)
		}
	}
	// subscriptionId/purchaseToken must not leak into the response.
	if _, ok := body["subscriptionId"]; ok {
		t.Error("subscriptionId leaked into response")
	}
}

// TestStatusCarriesCastPosition pins issue #106/#14: with a live cast session
// /status must expose the receiver's position (currentTime) and duration, so
// the PWA can advance the seek bar DURING a cast (not just for local <video>).
// The stub reports 42/90. The server-side fix that keeps those values
// advancing (folding the GET_STATUS poll position into the cache) lives in
// internal/cast - see TestPolledProgressAdvancesPosition.
func TestStatusCarriesCastPosition(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.sessionID = "cast-session-1"
	h.session.playing = true

	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")

	if body["currentTime"] != float64(42) {
		t.Errorf("currentTime = %v (%T), want 42 - /status must carry the live cast position", body["currentTime"], body["currentTime"])
	}
	if body["duration"] != float64(90) {
		t.Errorf("duration = %v (%T), want 90", body["duration"], body["duration"])
	}
	if body["sessionId"] != "cast-session-1" {
		t.Errorf("sessionId = %v, want cast-session-1", body["sessionId"])
	}
	if body["isPlaying"] != true {
		t.Errorf("isPlaying = %v, want true", body["isPlaying"])
	}
}

// TestVideoZoomRoute: GET /video-zoom?mode= sets the receiver aspect/zoom preset
// on the live session, and /status reflects it (absent = normal/Fit).
func TestVideoZoomRoute(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.sessionID = "cast-1"
	h.session.playing = true

	// Default preset (normal) is omitted from /status.
	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if v, ok := body["videoScale"]; ok {
		t.Errorf("videoScale = %v, want omitted while normal", v)
	}

	// Apply zoom via the route.
	body = h.get(t, "/video-zoom?keystoneId=dev-1&keystoneVersion=2&mode=zoom")
	if body["success"] != true {
		t.Fatalf("/video-zoom success = %v, want true", body["success"])
	}
	if h.session.videoScale != "zoom" {
		t.Errorf("SetVideoScale recorded %q, want zoom", h.session.videoScale)
	}

	// /status now surfaces the active preset.
	body = h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if body["videoScale"] != "zoom" {
		t.Errorf("videoScale = %v, want zoom", body["videoScale"])
	}
}

// TestStatusDownloadsTCCDenied - the first-run ~/Downloads TCC denial is
// surfaced on /status (issue #7): a macOS permission denial must be visible
// to clients (PWA, desktop) so they can nudge the user to grant access,
// instead of silently not watching Downloads.
func TestStatusDownloadsTCCDenied(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)

	// No denial recorded: the field is omitted entirely (omitempty bool).
	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if v, ok := body["downloadsTccDenied"]; ok {
		t.Errorf("downloadsTccDenied = %v, want omitted when no denial is recorded", v)
	}

	// Denial recorded: the field is present and true.
	h.settings.data[KeyDownloadsTCCDenied] = "true"
	body = h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if v, ok := body["downloadsTccDenied"]; !ok || v != true {
		t.Errorf("downloadsTccDenied = %v (present=%v), want true after a denial", v, ok)
	}
}

// desktopConnected reports whether a desktop UI session is attached that
// can receive /edit-folders (the PWA hides the button when false).
func TestStatusDesktopConnected(t *testing.T) {
	h := newHarness(t, nil)
	// No session at all (fresh harness, AutoPair off): no desktop UI.
	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if body["desktopConnected"] != false {
		t.Errorf("no session: desktopConnected = %v, want false", body["desktopConnected"])
	}
	// Stub models a connected desktop UI.
	h.ks.SetDesktopSession(h.session)
	body = h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if body["desktopConnected"] != true {
		t.Errorf("desktop session: desktopConnected = %v, want true", body["desktopConnected"])
	}
	// Headless session (standalone server, no UI attached): false - the
	// /edit-folders button must not advertise a desktop that cannot receive
	// the editor.
	h.session.headless = true
	body = h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if body["desktopConnected"] != false {
		t.Errorf("headless session: desktopConnected = %v, want false", body["desktopConnected"])
	}
}

// TestPWAFlowNeedsNoDesktopUI pins the phone-only premise: with AutoPair on
// and NO desktop session attached, the PWA flow's calls all succeed - the
// pair and /edit-folders paths answer immediately through autoPairSession
// instead of queueing, and /status reports desktopConnected:false so the
// PWA knows the desktop editor affordance is dead.
func TestPWAFlowNeedsNoDesktopUI(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.AutoPair = true
	h.ks.QueueTimeout = 50 * time.Millisecond

	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("status without desktop session: %v", body)
	}
	if body["desktopConnected"] != false {
		t.Errorf("status without desktop session: desktopConnected = %v, want false", body["desktopConnected"])
	}

	// /edit-folders must not queue for 10s against a non-existent desktop -
	// AutoPair answers immediately through autoPairSession (no-op).
	start := time.Now()
	body = h.get(t, "/edit-folders?keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("edit-folders without desktop session (AutoPair): %v", body)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Errorf("edit-folders without desktop session took %v, want immediate AutoPair answer", elapsed)
	}
	if h.session.editCalls != 0 {
		t.Error("autoPairSession must not reach the stub desktop session")
	}
}

func TestStatusVersionField(t *testing.T) {
	// Issue #29 close-out: /status reports the build-stamped release version
	// when the server carries one, and omits the field entirely when it does
	// not (module-29 clients that don't know the field are unaffected).
	h := newHarness(t, nil)
	h.ks.Version = "v0.2.0-test"
	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if body["version"] != "v0.2.0-test" {
		t.Errorf(`status version = %v (%T), want "v0.2.0-test"`, body["version"], body["version"])
	}

	h2 := newHarness(t, nil) // zero-value Version: field must be absent
	body = h2.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if _, ok := body["version"]; ok {
		t.Errorf("version must be omitted when unset, got %v", body["version"])
	}
}

func TestStatusMissingParams(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/status")
	if body["success"] != false || body["reason"] != "invalid-params" {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(body) != 2 {
		t.Errorf("invalid-params response must contain exactly success+reason, got %d keys: %v", len(body), body)
	}
}

// TestStatusRemoteAccess covers the issue-48 /status surface: with an upnp
// manager wired, the remoteAccess* fields appear on the polled status (the
// PWA's Settings row reads them); without one they are omitted, so the
// default-off state is byte-identical to older builds.
func TestStatusRemoteAccess(t *testing.T) {
	h := newHarness(t, nil)
	// No hook → fields omitted.
	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	for _, k := range []string{"remoteAccessState", "publicUrl", "remoteAccessReason"} {
		if _, ok := body[k]; ok {
			t.Errorf("%s must be omitted when UPnP is not enabled", k)
		}
	}

	// Hook wired (UPnP on, mapped) → fields present.
	h.ks.RemoteAccess = func() upnp.RemoteAccessStatus {
		return upnp.RemoteAccessStatus{State: "mapped", PublicURL: "http://8.8.8.8:5557", ExternalIP: "8.8.8.8", ExternalPort: 5557}
	}
	body = h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if body["remoteAccessState"] != "mapped" {
		t.Errorf("remoteAccessState = %v, want mapped", body["remoteAccessState"])
	}
	if body["publicUrl"] != "http://8.8.8.8:5557" {
		t.Errorf("publicUrl = %v", body["publicUrl"])
	}
	if _, ok := body["remoteAccessReason"]; ok {
		t.Error("remoteAccessReason must be omitted when the map is healthy")
	}

	// A failure state carries the reason.
	h.ks.RemoteAccess = func() upnp.RemoteAccessStatus {
		return upnp.RemoteAccessStatus{State: "no-igd", Reason: "no UPnP-capable router found"}
	}
	body = h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if body["remoteAccessState"] != "no-igd" || body["remoteAccessReason"] != "no UPnP-capable router found" {
		t.Errorf("no-igd surface = %v / %v", body["remoteAccessState"], body["remoteAccessReason"])
	}
	if _, ok := body["publicUrl"]; ok {
		t.Error("publicUrl must be omitted for no-igd (the map is not reachable)")
	}
}

// TestRemoteAccessRoute covers the dedicated read-only /remote-access route
// for callers without keystone params (the /status invalid-params answer
// stays exactly two keys, so the desktop UI reads this instead).
func TestRemoteAccessRoute(t *testing.T) {
	h := newHarness(t, nil)
	// No hook → disabled answer.
	body := h.get(t, "/remote-access")
	if body["success"] != false || body["reason"] != "disabled" {
		t.Fatalf("no-hook answer = %v, want {success:false, reason:disabled}", body)
	}

	h.ks.RemoteAccess = func() upnp.RemoteAccessStatus {
		return upnp.RemoteAccessStatus{State: "cgnat", PublicURL: "http://100.64.0.1:5557", ExternalIP: "100.64.0.1", Reason: "carrier-grade NAT - use Tailscale"}
	}
	body = h.get(t, "/remote-access")
	if body["success"] != true {
		t.Fatalf("answer = %v, want success:true", body)
	}
	if body["remoteAccessState"] != "cgnat" || body["publicUrl"] != "http://100.64.0.1:5557" || body["remoteAccessReason"] != "carrier-grade NAT - use Tailscale" {
		t.Errorf("route surface = %v", body)
	}
}

// TestSetSettings covers the /set-settings write path the PWA's remote-access
// toggle uses: registry-validated keys only, JSON values, invalid input
// rejected (invalid-params).
func TestSetSettings(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/set-settings?key=UPNP_ENABLED&value=true")
	if body["success"] != true {
		t.Fatalf("set UPNP_ENABLED: %v", body)
	}
	found := false
	for _, k := range h.settings.setKeys {
		if k == "UPNP_ENABLED" {
			found = true
		}
	}
	if !found {
		t.Fatalf("settings.Set not called for UPNP_ENABLED (keys: %v)", h.settings.setKeys)
	}

	// Unknown key → invalid-params, nothing written.
	before := h.settings.setCount
	body = h.get(t, "/set-settings?key=NOT_A_REAL_KEY&value=true")
	if body["success"] != false || body["reason"] != "invalid-params" {
		t.Fatalf("unknown key answer = %v", body)
	}
	if h.settings.setCount != before {
		t.Error("unknown key must not reach the settings store")
	}

	// Malformed JSON value → invalid-params.
	body = h.get(t, "/set-settings?key=UPNP_ENABLED&value=not-json")
	if body["success"] != false || body["reason"] != "invalid-params" {
		t.Fatalf("bad value answer = %v", body)
	}
}

func TestStatusDeviceNotFound(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/status?keystoneId=unknown&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if _, ok := body["hasChanges"]; ok {
		t.Error("hasChanges must be omitted when the device is not paired")
	}
	if _, ok := body["changeCount"]; ok {
		t.Error("changeCount must be omitted when the device is not paired")
	}
}

func TestStatusChangesFromJournal(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", TotalChangeCount: 7, NeedsRefresh: false}
	h.devices.changes["dev-1"] = []*Change{
		{ID: "c1", ChangeType: ChangeTypeCreated},
		{ID: "c2", ChangeType: ChangeTypeCreated},
		{ID: "c3", ChangeType: ChangeTypeCreated},
	}
	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if body["hasChanges"] != true {
		t.Errorf("hasChanges = %v, want true (journal non-empty)", body["hasChanges"])
	}
	if body["changeCount"] != float64(7) {
		t.Errorf("changeCount = %v, want 7 (device totalChangeCount)", body["changeCount"])
	}
}

func TestStatusNoChanges(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", TotalChangeCount: 0, NeedsRefresh: false}
	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if body["hasChanges"] != false {
		t.Errorf("hasChanges = %v, want false", body["hasChanges"])
	}
	if body["changeCount"] != float64(0) {
		t.Errorf("changeCount = %v, want 0", body["changeCount"])
	}
}

// ---------------------------------------------------------------------------
// /pair
// ---------------------------------------------------------------------------

func TestPairWithSession(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/pair?keystoneId=phone-1&keystoneVersion=2&name=My+Phone")
	if body["success"] != true || body["keystoneId"] != h.ks.KeystoneID() || body["keystoneVersion"] != float64(2) {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.pairCalls) != 1 || h.session.pairCalls[0] != [2]string{"phone-1", "My Phone"} {
		t.Errorf("pairWithDevice calls = %v, want [[phone-1 My Phone]]", h.session.pairCalls)
	}
	if len(h.devices.added) != 1 || h.devices.added[0] != "phone-1" {
		t.Errorf("addDevice calls = %v, want [phone-1]", h.devices.added)
	}
	dev, _ := h.devices.GetDevice("phone-1")
	if dev == nil || !dev.NeedsRefresh {
		t.Error("new device must start with needsRefresh=true")
	}
}

// TestPairKnownDeviceSkipsDesktopPrompt covers the fix for the "Pair a phone"
// dialog popping on every PWA boot: the PWA re-announces itself with a /pair on
// each load, and with a desktop session connected that used to re-prompt every
// time. A keystoneId already in the paired registry is now approved silently;
// only a genuinely new device still prompts the desktop once.
func TestPairKnownDeviceSkipsDesktopPrompt(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session) // a desktop UI is connected (the prompt path)

	// A device the server already knows must be approved without asking the
	// desktop, but AddDevice must still run so needsRefresh flips back to true
	// and /library answers the reconnect with a full sync. (The regression: a
	// known device that skipped AddDevice kept needsRefresh=false and a freshly
	// loaded client got an empty incremental sync.)
	h.devices.devices["dev-known"] = &Device{KeystoneID: "dev-known", NeedsRefresh: false}
	body := h.get(t, "/pair?keystoneId=dev-known&keystoneVersion=2&name=Upcast+Web")
	if body["success"] != true {
		t.Fatalf("known-device pair = %v, want success", body)
	}
	if len(h.session.pairCalls) != 0 {
		t.Errorf("known device prompted the desktop: %v, want no prompt", h.session.pairCalls)
	}
	if len(h.devices.added) != 1 || h.devices.added[0] != "dev-known" {
		t.Errorf("known-device AddDevice = %v, want [dev-known]", h.devices.added)
	}
	if dev, _ := h.devices.GetDevice("dev-known"); dev == nil || !dev.NeedsRefresh {
		t.Error("known-device re-pair must reset needsRefresh=true for a full library sync")
	}

	// A brand-new device still gets the one-time desktop approval + AddDevice.
	body = h.get(t, "/pair?keystoneId=dev-new&keystoneVersion=2&name=Upcast+Web")
	if body["success"] != true {
		t.Fatalf("new-device pair = %v, want success", body)
	}
	if len(h.session.pairCalls) != 1 || h.session.pairCalls[0] != [2]string{"dev-new", "Upcast Web"} {
		t.Errorf("new device desktop prompt = %v, want one call for dev-new", h.session.pairCalls)
	}
	if len(h.devices.added) != 2 || h.devices.added[1] != "dev-new" {
		t.Errorf("addDevice sequence = %v, want [dev-known dev-new]", h.devices.added)
	}
}

func TestPairDeclined(t *testing.T) {
	h := newHarness(t, nil)
	h.session.pairErr = fmt.Errorf("user declined")
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/pair?keystoneId=phone-1&keystoneVersion=2&name=Nope")
	if body["success"] != false {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.devices.added) != 0 {
		t.Error("declined pair must not add a device")
	}
}

func TestPairQueuedThenSessionArrives(t *testing.T) {
	h := newHarness(t, nil)
	launched := make(chan struct{}, 10)
	h.ks.OnLaunchDesktop = func() { launched <- struct{}{} }

	type result struct {
		body map[string]interface{}
	}
	resCh := make(chan result, 1)
	go func() {
		resCh <- result{h.get(t, "/pair?keystoneId=phone-1&keystoneVersion=2&name=Phone")}
	}()
	select {
	case <-launched:
	case <-time.After(2 * time.Second):
		t.Fatal("OnLaunchDesktop not invoked after queueing")
	}
	select {
	case r := <-resCh:
		t.Fatalf("response arrived before a session was set: %v", r.body)
	case <-time.After(50 * time.Millisecond):
	}

	h.ks.SetDesktopSession(h.session)
	select {
	case r := <-resCh:
		if r.body["success"] != true {
			t.Fatalf("queued pair response: %v", r.body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued pair never answered after session set")
	}
	if len(h.session.pairCalls) != 1 {
		t.Errorf("pairWithDevice calls = %v, want 1", h.session.pairCalls)
	}
	if len(h.devices.added) != 1 {
		t.Errorf("addDevice calls = %v, want 1", h.devices.added)
	}
}

func TestPairQueueTimeout(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.QueueTimeout = 50 * time.Millisecond
	body := h.get(t, "/pair?keystoneId=phone-1&keystoneVersion=2&name=Phone")
	if body["success"] != false {
		t.Fatalf("unexpected response: %v", body)
	}
	if body["keystoneId"] != h.ks.KeystoneID() || body["keystoneVersion"] != float64(2) {
		t.Errorf("timeout response must carry keystoneId/keystoneVersion: %v", body)
	}
	if len(h.devices.added) != 0 {
		t.Error("timed-out pair must not add a device")
	}
	if h.ks.pendingCount() != 0 {
		t.Error("timed-out op must be removed from the queue")
	}
}

func TestPairMultipleQueuedFlushed(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.QueueTimeout = 2 * time.Second
	var wg sync.WaitGroup
	results := make([]map[string]interface{}, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = h.get(t, fmt.Sprintf("/pair?keystoneId=phone-%d&keystoneVersion=2&name=P", i))
		}(i)
	}
	waitFor(t, time.Second, "3 queued pairs", func() bool { return h.ks.pendingCount() == 3 })
	h.ks.SetDesktopSession(h.session)
	wg.Wait()
	for i, r := range results {
		if r["success"] != true {
			t.Errorf("queued pair %d = %v, want success", i, r)
		}
	}
}

// ---------------------------------------------------------------------------
// /cancel-pair and /unpair
// ---------------------------------------------------------------------------

func TestCancelPair(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/cancel-pair?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(body) != 1 {
		t.Errorf("cancel-pair must answer only {success:true}, got %v", body)
	}
	if len(h.session.cancelCalls) != 1 || h.session.cancelCalls[0] != "phone-1" {
		t.Errorf("cancelPairRequest calls = %v, want [phone-1]", h.session.cancelCalls)
	}
}

func TestCancelPairWithoutSession(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/cancel-pair?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
}

func TestUnpair(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["phone-1"] = &Device{KeystoneID: "phone-1", NeedsRefresh: false}
	body := h.get(t, "/unpair?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.devices.removed) != 1 || h.devices.removed[0] != "phone-1" {
		t.Errorf("removeDevice calls = %v, want [phone-1]", h.devices.removed)
	}
	if dev, _ := h.devices.GetDevice("phone-1"); dev != nil {
		t.Error("device still present after unpair")
	}
}

func TestUnpairMissingParams(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/unpair")
	if body["success"] != false || body["reason"] != "invalid-params" {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(body) != 2 {
		t.Errorf("invalid-params must contain exactly success+reason, got %v", body)
	}
}

// ---------------------------------------------------------------------------
// /join-session
// ---------------------------------------------------------------------------

func TestJoinSessionWithSession(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/join-session?keystoneId=phone-1&keystoneVersion=2&sessionId=sess-9")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.joinCalls) != 1 || h.session.joinCalls[0] != "sess-9|" {
		t.Errorf("joinSession calls = %v, want [sess-9|]", h.session.joinCalls)
	}
}

func TestJoinSessionWithDevice(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/join-session?keystoneId=phone-1&keystoneVersion=2&sessionId=sess-9&device=Living%20Room%20TV")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.joinCalls) != 1 || h.session.joinCalls[0] != "sess-9|Living Room TV" {
		t.Errorf("joinSession calls = %v, want [sess-9|Living Room TV]", h.session.joinCalls)
	}
}

func TestDevicesEndpoint(t *testing.T) {
	h := newHarness(t, nil)
	// No session: success:false.
	if body := h.get(t, "/devices?keystoneId=phone-1&keystoneVersion=2"); body["success"] != false {
		t.Fatalf("no session: unexpected response: %v", body)
	}
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/devices?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	devs, ok := body["devices"].([]interface{})
	if !ok || len(devs) != 1 {
		t.Fatalf("devices = %v, want 1 entry", body["devices"])
	}
	d := devs[0].(map[string]interface{})
	if d["name"] != "Living Room TV" || d["address"] != "192.168.1.179:8009" || d["model"] != "Google TV Streamer" {
		t.Errorf("device = %v, want Living Room TV / 192.168.1.179:8009", d)
	}
}

func TestDirectoriesEndpoints(t *testing.T) {
	h := newHarness(t, nil)
	// Needs no session - library-level.
	body := h.get(t, "/directories?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	dirs, ok := body["directories"].([]interface{})
	if !ok || len(dirs) != 0 {
		t.Fatalf("directories = %v, want empty list", body["directories"])
	}
	// add / remove round-trip via the stubbed library (no-ops, success).
	for _, ep := range []string{"/directories/add?path=%2Fmedia%2Fshows", "/directories/remove?path=%2Fmedia%2Fshows"} {
		body = h.get(t, ep+"&keystoneId=phone-1&keystoneVersion=2")
		if body["success"] != true {
			t.Fatalf("%s: unexpected response: %v", ep, body)
		}
	}
	// Missing path → failure with the keystone identity.
	for _, ep := range []string{"/directories/add", "/directories/remove"} {
		body = h.get(t, ep+"?keystoneId=phone-1&keystoneVersion=2")
		if body["success"] != false {
			t.Fatalf("%s without path: unexpected response: %v", ep, body)
		}
	}
}

func TestDirectoriesMinDuration(t *testing.T) {
	h := newHarness(t, nil)
	h.library.infos = []WatchedDir{{Path: "/media/shows", MinDuration: 900}}

	// /directories carries per-folder minDuration in the folders array.
	body := h.get(t, "/directories?keystoneId=phone-1&keystoneVersion=2")
	folders, ok := body["folders"].([]interface{})
	if !ok || len(folders) != 1 {
		t.Fatalf("folders = %v", body["folders"])
	}
	f0 := folders[0].(map[string]interface{})
	if f0["path"] != "/media/shows" || f0["minDuration"].(float64) != 900 {
		t.Fatalf("folder[0] = %v", f0)
	}

	// add with minDuration persists the seconds value.
	h.get(t, "/directories/add?path=%2Fmedia%2Ffilms&minDuration=900&keystoneId=phone-1&keystoneVersion=2")
	if h.library.addedPath != "/media/films" || h.library.addedMin != 900 {
		t.Fatalf("add: path=%q min=%d, want /media/films 900", h.library.addedPath, h.library.addedMin)
	}
	// add with an explicit 0 means "no minimum".
	h.get(t, "/directories/add?path=%2Fmedia%2Fclips&minDuration=0&keystoneId=phone-1&keystoneVersion=2")
	if h.library.addedMin != 0 {
		t.Fatalf("add minDuration=0: got %d", h.library.addedMin)
	}
	// add without minDuration leaves the store default (sentinel -1).
	h.get(t, "/directories/add?path=%2Fmedia%2Fmisc&keystoneId=phone-1&keystoneVersion=2")
	if h.library.addedMin != -1 {
		t.Fatalf("add without minDuration: got %d, want -1 (default)", h.library.addedMin)
	}

	// set-min-duration updates a watched root without a remove/re-add.
	body = h.get(t, "/directories/set-min-duration?path=%2Fmedia%2Fshows&minDuration=600&keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("set-min-duration: %v", body)
	}
	if h.library.setMinPath != "/media/shows" || h.library.setMinVal != 600 {
		t.Fatalf("set-min-duration: path=%q val=%d", h.library.setMinPath, h.library.setMinVal)
	}
	// blank minDuration means no minimum (0).
	h.get(t, "/directories/set-min-duration?path=%2Fmedia%2Fshows&keystoneId=phone-1&keystoneVersion=2")
	if h.library.setMinVal != 0 {
		t.Fatalf("set-min-duration blank: got %d, want 0", h.library.setMinVal)
	}
	// missing path → failure.
	body = h.get(t, "/directories/set-min-duration?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != false {
		t.Fatalf("set-min-duration without path: %v", body)
	}
}

// TestLibraryHideEndpoints covers the issue-34 hide routes at the HTTP
// level: /library/hide and /library/unhide delegate to the library facade
// with the path, /library/hidden returns the list shape ([] when empty), and
// a missing path fails on both mutating routes. The full-stack behavior
// (doc removed, journal DELETED/CREATED) is asserted in the library scanner
// tests and the session end-to-end test.
func TestLibraryHideEndpoints(t *testing.T) {
	h := newHarness(t, nil)
	// Empty list → "hidden":[] (never null).
	body := h.get(t, "/library/hidden?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("hidden: unexpected response: %v", body)
	}
	if list, ok := body["hidden"].([]interface{}); !ok || len(list) != 0 {
		t.Fatalf("hidden = %v, want empty list", body["hidden"])
	}
	// Non-empty list round-trips the entries.
	h.library.hiddenDocs = []HiddenEntry{
		{Path: "/media/clips/clip1.mkv", Basename: "clip1.mkv", Size: 1234, DateHidden: 1700000000000},
	}
	body = h.get(t, "/library/hidden?keystoneId=phone-1&keystoneVersion=2")
	list := body["hidden"].([]interface{})
	e := list[0].(map[string]interface{})
	if e["path"] != "/media/clips/clip1.mkv" || e["basename"] != "clip1.mkv" ||
		e["size"].(float64) != 1234 || e["dateHidden"].(float64) != 1700000000000 {
		t.Fatalf("hidden entry = %v", e)
	}
	// hide / unhide delegate with the decoded path.
	body = h.get(t, "/library/hide?path=%2Fmedia%2Fclips%2Fclip1.mkv&keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true || h.library.hidePath != "/media/clips/clip1.mkv" || h.library.hideCalls != 1 {
		t.Fatalf("hide: %v (path=%q calls=%d)", body, h.library.hidePath, h.library.hideCalls)
	}
	body = h.get(t, "/library/unhide?path=%2Fmedia%2Fclips%2Fclip1.mkv&keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true || h.library.unhidePath != "/media/clips/clip1.mkv" || h.library.unhideCalls != 1 {
		t.Fatalf("unhide: %v (path=%q calls=%d)", body, h.library.unhidePath, h.library.unhideCalls)
	}
	// Missing path → failure on both mutating routes.
	for _, ep := range []string{"/library/hide", "/library/unhide"} {
		body = h.get(t, ep+"?keystoneId=phone-1&keystoneVersion=2")
		if body["success"] != false {
			t.Fatalf("%s without path: unexpected response: %v", ep, body)
		}
	}
}

func TestBrowse(t *testing.T) {
	h := newHarness(t, nil)
	sep := string(os.PathSeparator)

	// Temp tree: alpha/ with a nested beta/, a hidden dir, and a media file
	// that must NOT appear (dirs-only picker).
	tmp := t.TempDir()
	alpha := filepath.Join(tmp, "alpha")
	beta := filepath.Join(alpha, "beta")
	if err := os.MkdirAll(beta, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(alpha, ".hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(alpha, "video.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Listing a real dir: only directories, dirs-first, trailing separator,
	// plus the navigation context (parent / home / sep / drives).
	body := h.get(t, "/browse?path="+url.QueryEscape(alpha)+"&keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("browse alpha: %v", body)
	}
	if body["path"] != alpha || body["parent"] != tmp {
		t.Fatalf("browse alpha: path=%v parent=%v, want %s / %s", body["path"], body["parent"], alpha, tmp)
	}
	if body["sep"] != sep {
		t.Fatalf("sep = %v, want %q", body["sep"], sep)
	}
	if home, _ := os.UserHomeDir(); body["home"] != home {
		t.Fatalf("home = %v, want %q", body["home"], home)
	}
	if _, ok := body["drives"].([]interface{}); !ok {
		t.Fatalf("drives = %v, want array", body["drives"])
	}
	entries, ok := body["entries"].([]interface{})
	if !ok || len(entries) != 2 {
		t.Fatalf("entries = %v, want the 2 subdirs only (no video.mp4)", body["entries"])
	}
	names := map[string]bool{}
	for _, e := range entries {
		em := e.(map[string]interface{})
		if em["isDirectory"] != true {
			t.Fatalf("entry %v: want isDirectory only", em)
		}
		names[em["name"].(string)] = true
	}
	if !names["beta"+sep] || !names[".hidden"+sep] {
		t.Fatalf("entry names = %v, want %q and %q", names, "beta"+sep, ".hidden"+sep)
	}

	// Empty path → the user's home directory (ReadDir's default).
	body = h.get(t, "/browse?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("browse home: %v", body)
	}
	if home, _ := os.UserHomeDir(); body["path"] != home {
		t.Fatalf("browse without path: path=%v, want home %q", body["path"], home)
	}

	// Missing path → not a hard failure: success with empty entries + Error
	// (the picker shows "can't read this folder" inline, desktop readErr
	// parity) so the breadcrumb stays navigable.
	body = h.get(t, "/browse?path="+url.QueryEscape(filepath.Join(tmp, "nope"))+"&keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("browse missing path: %v", body)
	}
	if es, ok := body["entries"].([]interface{}); !ok || len(es) != 0 {
		t.Fatalf("browse missing path: entries = %v, want empty", body["entries"])
	}
	if err, _ := body["error"].(string); err == "" {
		t.Fatalf("browse missing path: want a non-empty error, got %v", body["error"])
	}

	// Unreadable dir → same inline-error shape. denyDirRead is per-OS (mode
	// bits on Unix, a DACL deny ACE on Windows, where chmod cannot deny a
	// directory listing) and reports false when the denial is bypassed
	// (root), in which case the check is skipped rather than vacuous.
	locked := filepath.Join(tmp, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if !denyDirRead(t, locked) {
		t.Log("skipping unreadable-dir check: directory still listable (running with permission override, e.g. root)")
	} else {
		body = h.get(t, "/browse?path="+url.QueryEscape(locked)+"&keystoneId=phone-1&keystoneVersion=2")
		if body["success"] != true {
			t.Fatalf("browse locked: %v", body)
		}
		if es, ok := body["entries"].([]interface{}); !ok || len(es) != 0 {
			t.Fatalf("browse locked: entries = %v, want empty", body["entries"])
		}
		if err, _ := body["error"].(string); err == "" {
			t.Fatalf("browse locked: want a non-empty error, got %v", body["error"])
		}
	}
}

// TestBrowseLoopbackGate pins the T2 tier boundary (refs #36): /browse is
// loopback-only until #39's key exchange exists - a LAN caller must get
// 403/{success:false}, never the directory tree. The gate trusts only
// RemoteAddr, so X-Forwarded-For cannot bypass it.
func TestBrowseLoopbackGate(t *testing.T) {
	h := newHarness(t, nil)
	alpha := filepath.Join(t.TempDir(), "alpha")
	if err := os.MkdirAll(alpha, 0o755); err != nil {
		t.Fatal(err)
	}

	// Loopback callers (IPv4 and IPv6 forms) pass.
	for _, addr := range []string{"127.0.0.1:5557", "[::1]:5557"} {
		code, body := h.getFrom(t, "/browse?path="+url.QueryEscape(alpha), addr)
		if code != http.StatusOK || body["success"] != true {
			t.Fatalf("loopback %s: code=%d body=%v, want 200/{success:true}", addr, code, body)
		}
		if es, ok := body["entries"].([]interface{}); !ok || len(es) != 0 {
			t.Fatalf("loopback %s: entries = %v, want empty alpha", addr, body["entries"])
		}
	}

	// A LAN caller is rejected outright - before any path is touched.
	code, body := h.getFrom(t, "/browse?path="+url.QueryEscape(alpha), "192.168.1.50:41234")
	if code != http.StatusForbidden || body["success"] != false {
		t.Fatalf("remote: code=%d body=%v, want 403/{success:false}", code, body)
	}
	// Spoofed forwarding headers don't loosen the gate (RemoteAddr only).
	req := httptest.NewRequest(http.MethodGet, "/browse?path="+url.QueryEscape(alpha), nil)
	req.RemoteAddr = "192.168.1.50:41234"
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	rec := httptest.NewRecorder()
	h.srv.Config.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("spoofed X-Forwarded-For: code=%d, want 403", rec.Code)
	}

	// The media file next to alpha must stay out of every response (dirs only).
	if err := os.WriteFile(filepath.Join(alpha, "clip.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, body = h.getFrom(t, "/browse?path="+url.QueryEscape(alpha), "127.0.0.1:5557")
	if code != http.StatusOK {
		t.Fatalf("loopback after file: code=%d, want 200", code)
	}
	if es, ok := body["entries"].([]interface{}); !ok || len(es) != 0 {
		t.Fatalf("entries after file = %v, want only dirs", body["entries"])
	}
}

func TestJoinSessionMissingSessionID(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/join-session?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != false {
		t.Fatalf("unexpected response: %v", body)
	}
	if body["keystoneId"] != h.ks.KeystoneID() {
		t.Errorf("missing sessionId must carry keystoneId: %v", body)
	}
	if len(h.session.joinCalls) != 0 {
		t.Error("joinSession must not be called without sessionId")
	}
}

func TestJoinSessionError(t *testing.T) {
	h := newHarness(t, nil)
	h.session.joinErr = fmt.Errorf("no active session")
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/join-session?keystoneId=phone-1&keystoneVersion=2&sessionId=sess-9")
	if body["success"] != false || body["keystoneId"] != h.ks.KeystoneID() {
		t.Fatalf("unexpected response: %v", body)
	}
}

func TestJoinSessionQueuedTimeout(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.QueueTimeout = 50 * time.Millisecond
	body := h.get(t, "/join-session?keystoneId=phone-1&keystoneVersion=2&sessionId=sess-9")
	if body["success"] != false {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(body) != 1 {
		t.Errorf("join-session timeout must answer only {success:false}, got %v", body)
	}
}

// ---------------------------------------------------------------------------
// /load-media
// ---------------------------------------------------------------------------

func TestLoadMedia(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/load-media?keystoneId=phone-1&keystoneVersion=2&mediaId=movie.m3u8&startTime=60")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.loadCalls) != 1 || h.session.loadCalls[0] != [4]interface{}{"movie.m3u8", 60, "", ""} {
		t.Errorf("loadMedia calls = %v, want [[movie.m3u8 60 \"\" \"\"]]", h.session.loadCalls)
	}
}

// TestLoadMediaQualityForwards: an absent quality must default to "" (Original
// - unchanged behavior), and a preset identifier must be forwarded verbatim so
// the loader can apply it.
func TestLoadMediaQualityForwards(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/load-media?keystoneId=phone-1&keystoneVersion=2&mediaId=movie.m3u8&startTime=60&quality=360p")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.loadCalls) != 1 || h.session.loadCalls[0] != [4]interface{}{"movie.m3u8", 60, "", "360p"} {
		t.Errorf("loadMedia calls = %v, want [[movie.m3u8 60 \"\" 360p]]", h.session.loadCalls)
	}
}

func TestLoadMediaDefaultStartTime(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/load-media?keystoneId=phone-1&keystoneVersion=2&mediaId=movie.m3u8")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.loadCalls) != 1 || h.session.loadCalls[0][1] != 0 {
		t.Errorf("startTime must default to 0, got %v", h.session.loadCalls)
	}
	if h.session.loadCalls[0][3] != "" {
		t.Errorf("quality must default to \"\" (Original), got %v", h.session.loadCalls)
	}
}

func TestLoadMediaBadStartTime(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/load-media?keystoneId=phone-1&keystoneVersion=2&mediaId=movie.m3u8&startTime=abc")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.loadCalls) != 1 || h.session.loadCalls[0][1] != 0 {
		t.Errorf("unparseable startTime must fall back to 0, got %v", h.session.loadCalls)
	}
}

// TestLoadMediaDeviceSpecs: the client device specs (refs #47 requirement
// comment) are parsed from /load-media and forwarded to the session.
func TestLoadMediaDeviceSpecs(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/load-media?keystoneId=phone-1&keystoneVersion=2&mediaId=movie.m3u8&startTime=5&screenW=1280&screenH=720&dpr=2&netType=wifi&effectiveType=4g&saveData=1&maxBitrate=2500&qualityPref=720p")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	specs := h.session.lastSpecs
	if specs == nil {
		t.Fatal("session received no specs")
	}
	want := DeviceSpecs{Resolution: "1280x720", DPR: "2", NetType: "wifi",
		EffectiveType: "4g", SaveData: true, MaxBitrate: 2500, QualityPref: "720p"}
	if *specs != want {
		t.Errorf("specs = %+v, want %+v", *specs, want)
	}
}

// TestLoadMediaDeviceSpecsPartial: malformed/absent spec params are ignored,
// not fatal (a bare load keeps working).
func TestLoadMediaDeviceSpecsPartial(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/load-media?keystoneId=phone-1&keystoneVersion=2&mediaId=movie.m3u8&netType=cellular&maxBitrate=abc")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	specs := h.session.lastSpecs
	if specs == nil || specs.NetType != "cellular" || specs.MaxBitrate != 0 {
		t.Errorf("specs = %+v, want netType=cellular and no maxBitrate", specs)
	}
}

// TestStatusTranscodeAndDeviceSpecs: the /status passthrough of the transcode
// block + the echoed device specs (additive, refs #47).
func TestStatusTranscodeAndDeviceSpecs(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.transcode = &TranscodeStatus{
		Direct: false, HLS: true, TranscodeVideo: true, HLSRequiredTypes: []string{"hls-vo"},
		SourceCodec: "hevc", Encoder: "libx264", EncoderTier: "software", TranscodeAvailable: true,
		Message: "Transcoding - H.265→H.264 (libx264)",
	}
	specs := DeviceSpecs{Resolution: "1080x1920", NetType: "cellular", SaveData: true}
	h.session.lastSpecs = &specs

	body := h.get(t, "/status?keystoneId=phone-1&keystoneVersion=2")
	tr, ok := body["transcode"].(map[string]interface{})
	if !ok {
		t.Fatalf("status missing transcode: %v", body)
	}
	if tr["transcodeVideo"] != true || tr["sourceCodec"] != "hevc" || tr["message"] != "Transcoding - H.265→H.264 (libx264)" {
		t.Errorf("transcode = %v", tr)
	}
	ds, ok := body["deviceSpecs"].(map[string]interface{})
	if !ok {
		t.Fatalf("status missing deviceSpecs: %v", body)
	}
	if ds["resolution"] != "1080x1920" || ds["netType"] != "cellular" || ds["saveData"] != true {
		t.Errorf("deviceSpecs = %v", ds)
	}
}

func TestLoadMediaNoSessionOrMediaID(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/load-media?keystoneId=phone-1&keystoneVersion=2&mediaId=movie.m3u8")
	if body["success"] != false || body["keystoneId"] != h.ks.KeystoneID() {
		t.Fatalf("no session: unexpected response: %v", body)
	}
	h.ks.SetDesktopSession(h.session)
	body = h.get(t, "/load-media?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != false {
		t.Fatalf("no mediaId: unexpected response: %v", body)
	}
	if len(h.session.loadCalls) != 0 {
		t.Error("loadMedia must not be called")
	}
}

// TestLoadMediaSeason: the optional season query param scopes the playback
// chain - the session must receive it so the auto-advance can stop at the
// season boundary ("Watch All Season N").
func TestLoadMediaSeason(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/load-media?keystoneId=phone-1&keystoneVersion=2&mediaId=Show.S02E01.mkv&season=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.loadCalls) != 1 || h.session.loadCalls[0] != [4]interface{}{"Show.S02E01.mkv", 0, "2", ""} {
		t.Errorf("loadMedia calls = %v, want [Show.S02E01.mkv 0 season=2 quality=\"\"]", h.session.loadCalls)
	}
}

// TestWatchAll: /watch-all resolves the authoritative "Watch All" start path
// server-side (series + optional season) and needs NO desktop session - it is
// read-tier like /library.
func TestWatchAll(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ProgressDB = &stubProgress{}
	h.library.watchAllDoc = &LibraryDoc{Path: "/lib/Show/Show.S02E03.mkv", Title: "Show S02E03", Season: "2"}

	body := h.get(t, "/watch-all?series=show&season=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if body["path"] != "/lib/Show/Show.S02E03.mkv" || body["title"] != "Show S02E03" {
		t.Errorf("watch-all = %v, want the resolved start path+title", body)
	}
	// The resolver must receive the requested series key and season scope.
	if h.library.watchAllSeries != "show" || h.library.watchAllSeason != "2" {
		t.Errorf("resolver args = %q/%q, want show/2", h.library.watchAllSeries, h.library.watchAllSeason)
	}
	// The probe must be the full progress store (all rows), never the 5-row
	// recent list - assert the handler passed the ProgressDB through.
	if h.library.watchAllProbe == nil {
		t.Error("resolver probe must be wired (the full progress store)")
	}
}

func TestWatchAllWholeSeries(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ProgressDB = &stubProgress{}
	h.library.watchAllDoc = &LibraryDoc{Path: "/lib/Show/Show.S01E01.mkv"}

	body := h.get(t, "/watch-all?series=show")
	if body["success"] != true || body["path"] != "/lib/Show/Show.S01E01.mkv" {
		t.Fatalf("whole-series watch-all = %v", body)
	}
	if h.library.watchAllSeason != "" {
		t.Errorf("whole-series resolver season = %q, want \"\" (no scope)", h.library.watchAllSeason)
	}
}

func TestWatchAllNotFound(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ProgressDB = &stubProgress{}
	body := h.get(t, "/watch-all?series=missing-show")
	if body["success"] != false {
		t.Fatalf("unknown series must fail: %v", body)
	}
}

func TestWatchAllNoProgressDB(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/watch-all?series=show")
	if body["success"] != false {
		t.Fatalf("missing progress DB must fail: %v", body)
	}
}

func TestWatchAllNoSeries(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ProgressDB = &stubProgress{}
	body := h.get(t, "/watch-all")
	if body["success"] != false {
		t.Fatalf("missing series must fail: %v", body)
	}
}

func TestWatchAllLibraryError(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ProgressDB = &stubProgress{}
	h.library.watchAllErr = fmt.Errorf("library error")
	body := h.get(t, "/watch-all?series=show")
	if body["success"] != false {
		t.Fatalf("resolver error must fail: %v", body)
	}
}

// --- /play, /pause, /stop, /seek, /volume (transport API) ----------------------

func TestTransportCommands(t *testing.T) {
	h := newHarness(t, nil)
	// No session: every transport command answers success:false and is not
	// dispatched.
	for _, p := range []string{"/play", "/pause", "/stop", "/seek?seconds=30", "/volume?level=0.5"} {
		body := h.get(t, p+"?keystoneId=phone-1&keystoneVersion=2")
		if body["success"] != false {
			t.Errorf("%s without session: success = %v, want false", p, body["success"])
		}
	}
	if h.session.playCalls+h.session.pauseCalls+h.session.stopCalls != 0 ||
		len(h.session.seekCalls) != 0 || len(h.session.volumeCalls) != 0 {
		t.Error("transport commands must not be dispatched without a session")
	}

	h.ks.SetDesktopSession(h.session)
	h.session.playErr = errors.New("no-media")
	if body := h.get(t, "/play?keystoneId=phone-1&keystoneVersion=2"); body["success"] != false {
		t.Errorf("play with error: success = %v, want false", body["success"])
	}
	if h.session.playCalls != 1 {
		t.Errorf("play calls = %d, want 1", h.session.playCalls)
	}

	if body := h.get(t, "/pause?keystoneId=phone-1&keystoneVersion=2"); body["success"] != true {
		t.Errorf("pause: %v", body)
	}
	if body := h.get(t, "/stop?keystoneId=phone-1&keystoneVersion=2"); body["success"] != true {
		t.Errorf("stop: %v", body)
	}
	if h.session.pauseCalls != 1 || h.session.stopCalls != 1 {
		t.Errorf("pause/stop calls = %d/%d, want 1/1", h.session.pauseCalls, h.session.stopCalls)
	}
}

func TestSeek(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	if body := h.get(t, "/seek?seconds=42.5&keystoneId=phone-1&keystoneVersion=2"); body["success"] != true {
		t.Fatalf("seek: %v", body)
	}
	if len(h.session.seekCalls) != 1 || h.session.seekCalls[0] != 42.5 {
		t.Errorf("seek calls = %v, want [42.5]", h.session.seekCalls)
	}
	// Missing/unparseable seconds defaults to 0.
	if body := h.get(t, "/seek?keystoneId=phone-1&keystoneVersion=2"); body["success"] != true {
		t.Fatalf("seek default: %v", body)
	}
	if len(h.session.seekCalls) != 2 || h.session.seekCalls[1] != 0 {
		t.Errorf("seek default seconds = %v, want [42.5 0]", h.session.seekCalls)
	}
}

func TestVolume(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	if body := h.get(t, "/volume?level=0.33&keystoneId=phone-1&keystoneVersion=2"); body["success"] != true {
		t.Fatalf("volume: %v", body)
	}
	if len(h.session.volumeCalls) != 1 || h.session.volumeCalls[0] != 0.33 {
		t.Errorf("volume calls = %v, want [0.33]", h.session.volumeCalls)
	}
}

func TestStatusPlaybackSnapshot(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.sessionID = "cast-1"
	h.session.playing = true
	h.session.subsOn = true
	body := h.get(t, "/status?keystoneId=phone-1&keystoneVersion=2")
	if body["sessionId"] != "cast-1" || body["isPlaying"] != true {
		t.Fatalf("session state: %v", body)
	}
	if body["mediaTitle"] != "test-clip" {
		t.Errorf("mediaTitle = %v, want test-clip", body["mediaTitle"])
	}
	if body["subtitles"] != true {
		t.Errorf("subtitles = %v, want true", body["subtitles"])
	}
	if body["duration"] != 90.0 || body["currentTime"] != 42.0 || body["volume"] != 0.5 {
		t.Errorf("playback snapshot: duration=%v currentTime=%v volume=%v, want 90/42/0.5",
			body["duration"], body["currentTime"], body["volume"])
	}
}

// TestStatusQualityEchoes: /status must surface the applied quality preset and
// the selectable list (with selected/recommended markers) so a client can
// render its picker from the server's data instead of a hardcoded menu.
func TestStatusQualityEchoes(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.sessionID = "cast-1"
	h.session.quality = "360p"
	h.session.qualityPresets = []QualityPresetInfo{
		{Identifier: "Original", LocalizableName: "quality_preset_original", Original: true, Selected: false},
		{Identifier: "720p", LocalizableName: "quality_preset_720p", Recommended: true},
		{Identifier: "576p", LocalizableName: "quality_preset_576p"},
		{Identifier: "480p", LocalizableName: "quality_preset_480p"},
		{Identifier: "360p", LocalizableName: "quality_preset_360p", Selected: true},
		{Identifier: "240p", LocalizableName: "quality_preset_240p"},
	}
	body := h.get(t, "/status?keystoneId=phone-1&keystoneVersion=2")
	if body["quality"] != "360p" {
		t.Errorf("quality = %v, want 360p", body["quality"])
	}
	list, ok := body["qualityPresets"].([]interface{})
	if !ok || len(list) != 6 {
		t.Fatalf("qualityPresets = %v, want 6 entries", body["qualityPresets"])
	}
	first, _ := list[0].(map[string]interface{})
	if first["id"] != "Original" || first["original"] != true {
		t.Errorf("first preset = %v, want Original/original:true", first)
	}
	p360, _ := list[4].(map[string]interface{})
	if p360["id"] != "360p" || p360["selected"] != true {
		t.Errorf("360p preset = %v, want selected:true", p360)
	}
	// No media loaded → both fields omitted entirely.
	h.session.quality = ""
	h.session.qualityPresets = nil
	body = h.get(t, "/status?keystoneId=phone-1&keystoneVersion=2")
	if _, present := body["quality"]; present {
		t.Errorf("quality present with no media: %v", body["quality"])
	}
	if _, present := body["qualityPresets"]; present {
		t.Errorf("qualityPresets present with no media: %v", body["qualityPresets"])
	}
}

// TestStatusCastDiagnostic: when the session reports a cast-reachability
// diagnostic (TV accepted the LOAD but never fetched the media - inbound
// firewall / Local Network block), /status must round-trip both
// castDiagnostic and castDiagnosticUrl so clients (PWA banner, appsim) can
// surface them.
func TestStatusCastDiagnostic(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.sessionID = "cast-1"
	h.session.castDiag = "The TV couldn't reach this computer to load the video."
	h.session.castDiagURL = "https://github.com/DigitalCyberSoft/upcast/issues"

	body := h.get(t, "/status?keystoneId=phone-1&keystoneVersion=2")
	if body["castDiagnostic"] != h.session.castDiag {
		t.Errorf("castDiagnostic = %v, want %q", body["castDiagnostic"], h.session.castDiag)
	}
	if body["castDiagnosticUrl"] != h.session.castDiagURL {
		t.Errorf("castDiagnosticUrl = %v, want %q", body["castDiagnosticUrl"], h.session.castDiagURL)
	}
}

// TestStatusNoCastDiagnostic: a healthy session (stub defaults: empty
// diagnostic) must OMIT both fields entirely (omitempty), not send "" - the
// PWA banner keys on presence.
func TestStatusNoCastDiagnostic(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session) // stub defaults: castDiag/castDiagURL ""
	body := h.get(t, "/status?keystoneId=phone-1&keystoneVersion=2")
	if _, ok := body["castDiagnostic"]; ok {
		t.Errorf("castDiagnostic must be omitted when healthy, got %v", body["castDiagnostic"])
	}
	if _, ok := body["castDiagnosticUrl"]; ok {
		t.Errorf("castDiagnosticUrl must be omitted when healthy, got %v", body["castDiagnosticUrl"])
	}
}

// --- next episode / auto-play --------------------------------------------------

func TestStatusNextEpisode(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.mediaID = "/lib/Show/Show.S01E01.mkv"
	h.session.nextEp = &NextEpisode{Path: "/lib/Show/Show.S01E02.mkv", Title: "Show S01E02", Art: "QUJD"}
	h.session.nextEpIn = 7
	h.session.volumeLevel = 0 // B5: volume must still report at 0

	body := h.get(t, "/status?keystoneId=phone-1&keystoneVersion=2")

	if body["mediaId"] != "/lib/Show/Show.S01E01.mkv" {
		t.Errorf("mediaId = %v, want the current playing path", body["mediaId"])
	}
	ne, ok := body["nextEpisode"].(map[string]interface{})
	if !ok {
		t.Fatalf("nextEpisode missing or wrong type: %v", body["nextEpisode"])
	}
	if ne["path"] != "/lib/Show/Show.S01E02.mkv" || ne["title"] != "Show S01E02" || ne["art"] != "QUJD" {
		t.Errorf("nextEpisode = %v, want {path,title,art} of episode 2", ne)
	}
	if body["nextEpisodeIn"] != float64(7) {
		t.Errorf("nextEpisodeIn = %v, want 7", body["nextEpisodeIn"])
	}
	// B5: volume is present even when 0.
	v, ok := body["volume"]
	if !ok {
		t.Fatal("volume must always be reported, including 0 (B5)")
	}
	if v != float64(0) {
		t.Errorf("volume = %v, want 0", v)
	}
}

func TestStatusNoNextEpisode(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session) // stub defaults: no next episode, mediaID ""
	body := h.get(t, "/status?keystoneId=phone-1&keystoneVersion=2")
	if _, ok := body["nextEpisode"]; ok {
		t.Errorf("nextEpisode must be omitted when none is pending, got %v", body["nextEpisode"])
	}
	if body["nextEpisodeIn"] != float64(0) {
		t.Errorf("nextEpisodeIn = %v, want 0 when idle", body["nextEpisodeIn"])
	}
	if _, ok := body["mediaId"]; !ok {
		t.Error("mediaId must always be present (empty when nothing is loaded)")
	}
}

func TestNextEpisodeEndpoints(t *testing.T) {
	h := newHarness(t, nil)
	// Without a session both endpoints still answer {success:true} (no-op).
	if body := h.get(t, "/play-next?keystoneId=phone-1&keystoneVersion=2"); body["success"] != true {
		t.Fatalf("/play-next without session: %v", body)
	}
	if body := h.get(t, "/cancel-next-episode?keystoneId=phone-1&keystoneVersion=2"); body["success"] != true {
		t.Fatalf("/cancel-next-episode without session: %v", body)
	}
	if h.session.playNextCalls != 0 || h.session.cancelNextEps != 0 {
		t.Error("no session: the session must not be invoked")
	}

	h.ks.SetDesktopSession(h.session)
	if body := h.get(t, "/play-next?keystoneId=phone-1&keystoneVersion=2"); body["success"] != true || body["keystoneId"] != h.ks.KeystoneID() {
		t.Fatalf("/play-next: %v", body)
	}
	if body := h.get(t, "/cancel-next-episode?keystoneId=phone-1&keystoneVersion=2"); body["success"] != true || body["keystoneId"] != h.ks.KeystoneID() {
		t.Fatalf("/cancel-next-episode: %v", body)
	}
	if h.session.playNextCalls != 1 {
		t.Errorf("PlayNext calls = %d, want 1", h.session.playNextCalls)
	}
	if h.session.cancelNextEps != 1 {
		t.Errorf("CancelNextEpisode calls = %d, want 1", h.session.cancelNextEps)
	}
}

// --- /tracks, /track-list, /select-subtitle, /select-audio, /progress -------

// errAudioTrackSwitchTest is the media package's unsupported-switch sentinel
// as surfaced by the session (a direct source cannot change audio).
var errAudioTrackSwitchTest = errors.New("audio-track-switch-unsupported")

func TestTracksEndpoint(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	if body := h.get(t, "/tracks?on=0&keystoneId=phone-1&keystoneVersion=2"); body["success"] != true {
		t.Fatalf("tracks off: %v", body)
	}
	if body := h.get(t, "/tracks?on=1&keystoneId=phone-1&keystoneVersion=2"); body["success"] != true {
		t.Fatalf("tracks on: %v", body)
	}
	if len(h.session.subsCalls) != 2 || h.session.subsCalls[0] != false || h.session.subsCalls[1] != true {
		t.Errorf("SetSubtitles calls = %v, want [false true]", h.session.subsCalls)
	}
}

// TestSubtitleStyleEndpoint covers the /subtitle-style round trip: the
// endpoint delegates the three axes to SetSubtitleStyle and requires a
// session (transportCommand semantics - same as /tracks).
func TestSubtitleStyleEndpoint(t *testing.T) {
	h := newHarness(t, nil)
	// Without a session the request fails (transportCommand).
	if body := h.get(t, "/subtitle-style?size=large&keystoneId=phone-1&keystoneVersion=2"); body["success"] != false {
		t.Fatalf("no session: %v", body)
	}
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/subtitle-style?size=large&color=5&position=top&keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("subtitle-style: %v", body)
	}
	if len(h.session.styleCalls) != 1 {
		t.Fatalf("SetSubtitleStyle calls = %d, want 1", len(h.session.styleCalls))
	}
	got := h.session.styleCalls[0]
	if got.size != "large" || got.color != "5" || got.position != "top" {
		t.Fatalf("SetSubtitleStyle args = %+v, want {large 5 top}", got)
	}
	// A subset write passes only the given axes through.
	body = h.get(t, "/subtitle-style?color=3&keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("subset subtitle-style: %v", body)
	}
	got = h.session.styleCalls[1]
	if got.size != "" || got.color != "3" || got.position != "" {
		t.Fatalf("subset SetSubtitleStyle args = %+v, want { 3 }", got)
	}
}

// TestStatusSubtitleStyle covers the /status subtitleStyle surface: it
// echoes the stored setting (store default when unset), so every client
// converges on the shared subtitle style.
func TestStatusSubtitleStyle(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/status?keystoneId=phone-1&keystoneVersion=2")
	ss, ok := body["subtitleStyle"].(map[string]interface{})
	if !ok {
		t.Fatalf("status subtitleStyle missing: %v", body)
	}
	if ss["size"] != "small" || ss["position"] != "bottom" || ss["color"] != "1" {
		t.Fatalf("status subtitleStyle (default) = %v", ss)
	}
	// Stored style (JSON string - the ksSettings surface serializes the map).
	h.settings.data[KeySubtitleDefaultStyles] = `{"size":"humongous","position":"top-overscan","color":"5"}`
	body = h.get(t, "/status?keystoneId=phone-1&keystoneVersion=2")
	ss, ok = body["subtitleStyle"].(map[string]interface{})
	if !ok {
		t.Fatalf("status subtitleStyle missing after set: %v", body)
	}
	if ss["size"] != "humongous" || ss["position"] != "top-overscan" || ss["color"] != "5" {
		t.Fatalf("status subtitleStyle (stored) = %v", ss)
	}
}

// TestTrackListEndpoint: /track-list mirrors the session's subtitle + audio
// tracks with per-track index/identifier/language/codec/title/supported/
// selected fields.
func TestTrackListEndpoint(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.trackSubtitle = []TrackInfo{
		{Index: 0, Identifier: "sub-eng", Language: "eng", Codec: "subrip", Title: "English", Supported: true, Selected: true},
		{Index: 1, Identifier: "sub-fre", Language: "fre", Codec: "subrip", Title: "", Supported: true, Selected: false},
	}
	h.session.trackAudio = []TrackInfo{
		{Index: 0, Identifier: "aud-eng", Language: "eng", Codec: "aac", Supported: true, Selected: true},
		{Index: 1, Identifier: "aud-fre", Language: "fre", Codec: "ac3", Supported: true, Selected: false},
	}

	body := h.get(t, "/track-list?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("track-list: %v", body)
	}
	subs, ok := body["subtitle"].([]interface{})
	if !ok || len(subs) != 2 {
		t.Fatalf("track-list subtitle = %v", body["subtitle"])
	}
	first := subs[0].(map[string]interface{})
	for k, want := range map[string]interface{}{
		"index": float64(0), "identifier": "sub-eng", "language": "eng",
		"codec": "subrip", "title": "English", "supported": true, "selected": true,
	} {
		if first[k] != want {
			t.Errorf("subtitle[0].%s = %v, want %v", k, first[k], want)
		}
	}
	audio, ok := body["audio"].([]interface{})
	if !ok || len(audio) != 2 {
		t.Fatalf("track-list audio = %v", body["audio"])
	}
	second := audio[1].(map[string]interface{})
	if second["identifier"] != "aud-fre" || second["selected"] != false {
		t.Errorf("audio[1] = %v", second)
	}
	// A selected audio row carries no title - the field must be omitted.
	if _, hasTitle := second["title"]; hasTitle {
		t.Errorf("audio[1].title present, want omitted")
	}
}

// TestTrackListNoSession: /track-list answers success:false without a
// desktop session (read-only endpoint, no queuing).
func TestTrackListNoSession(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/track-list?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != false {
		t.Fatalf("track-list without session: %v", body)
	}
	if _, has := body["subtitle"]; has {
		t.Errorf("track-list without session carries subtitle: %v", body)
	}
}

// TestSelectSubtitleEndpoint: identifier, "off" and the ?index= alias all
// reach SelectSubtitleTrack (the index resolves through the session's own
// /track-list data).
func TestSelectSubtitleEndpoint(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.trackSubtitle = []TrackInfo{
		{Index: 0, Identifier: "sub-eng", Selected: true},
		{Index: 1, Identifier: "sub-fre"},
	}

	for _, tc := range []struct{ path, want string }{
		{"/select-subtitle?identifier=sub-fre&keystoneId=phone-1&keystoneVersion=2", "sub-fre"},
		{"/select-subtitle?identifier=off&keystoneId=phone-1&keystoneVersion=2", "off"},
		{"/select-subtitle?index=1&keystoneId=phone-1&keystoneVersion=2", "sub-fre"},
		{"/select-subtitle?index=9&keystoneId=phone-1&keystoneVersion=2", ""}, // unresolvable index → off
	} {
		if body := h.get(t, tc.path); body["success"] != true {
			t.Fatalf("%s: %v", tc.path, body)
		}
	}
	want := []string{"sub-fre", "off", "sub-fre", ""}
	if len(h.session.subtitleCalls) != len(want) {
		t.Fatalf("SelectSubtitleTrack calls = %v, want %v", h.session.subtitleCalls, want)
	}
	for i, w := range want {
		if h.session.subtitleCalls[i] != w {
			t.Errorf("SelectSubtitleTrack[%d] = %q, want %q", i, h.session.subtitleCalls[i], w)
		}
	}
}

// TestSelectAudioEndpoint: identifier and index both reach SelectAudioTrack;
// a session error (e.g. the direct-source sentinel) surfaces as
// success:false with the reason.
func TestSelectAudioEndpoint(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.trackAudio = []TrackInfo{
		{Index: 0, Identifier: "aud-eng", Selected: true},
		{Index: 1, Identifier: "aud-fre"},
	}

	for _, path := range []string{
		"/select-audio?identifier=aud-fre&keystoneId=phone-1&keystoneVersion=2",
		"/select-audio?index=1&keystoneId=phone-1&keystoneVersion=2",
	} {
		if body := h.get(t, path); body["success"] != true {
			t.Fatalf("%s: %v", path, body)
		}
	}
	if len(h.session.audioCalls) != 2 || h.session.audioCalls[0] != "aud-fre" || h.session.audioCalls[1] != "aud-fre" {
		t.Fatalf("SelectAudioTrack calls = %v", h.session.audioCalls)
	}

	// The direct-source sentinel: success:false + reason.
	h.session.audioErr = errAudioTrackSwitchTest
	if body := h.get(t, "/select-audio?identifier=aud-eng&keystoneId=phone-1&keystoneVersion=2"); body["success"] != false {
		t.Fatalf("select-audio failure: %v", body)
	}
}

// TestSelectTracksNoSession: the mutating select endpoints fail immediately
// without a desktop session (transport tier).
func TestSelectTracksNoSession(t *testing.T) {
	h := newHarness(t, nil)
	for _, path := range []string{
		"/select-subtitle?identifier=x&keystoneId=phone-1&keystoneVersion=2",
		"/select-audio?identifier=x&keystoneId=phone-1&keystoneVersion=2",
	} {
		if body := h.get(t, path); body["success"] != false {
			t.Fatalf("%s without session: %v", path, body)
		}
	}
}

func TestProgressEndpoints(t *testing.T) {
	h := newHarness(t, nil)
	// No progress store: success:false.
	if body := h.get(t, "/progress?mediaId=movie.mp4&keystoneId=phone-1&keystoneVersion=2"); body["success"] != false {
		t.Fatalf("no store: %v", body)
	}
	h.ks.ProgressDB = &stubProgress{}

	body := h.get(t, "/set-progress?mediaId=movie.mp4&seconds=12.5&duration=90&keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("set-progress: %v", body)
	}
	body = h.get(t, "/progress?mediaId=movie.mp4&keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true || body["progress"] != 12.5 || body["duration"] != 90.0 {
		t.Fatalf("progress: %v", body)
	}
	body = h.get(t, "/progress?recent=1&keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("recent: %v", body)
	}
	recent, ok := body["recent"].([]interface{})
	if !ok || len(recent) != 1 {
		t.Fatalf("recent = %v, want 1 entry", body["recent"])
	}
}

// TestProgressRecentExcludesHidden: a durably-hidden clip must not linger in
// Continue watching. The client also filters, but a remote device cannot read
// the manage-gated /library/hidden list, so /progress?recent=1 excludes it.
func TestProgressRecentExcludesHidden(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ProgressDB = &stubProgress{}
	// Baseline: the one recent entry (movie.mp4) passes through.
	body := h.get(t, "/progress?recent=1&keystoneId=phone-1&keystoneVersion=2")
	if r, _ := body["recent"].([]interface{}); len(r) != 1 {
		t.Fatalf("baseline recent = %v, want 1", body["recent"])
	}
	// Hiding that path drops it from the recent list.
	h.library.hiddenDocs = []HiddenEntry{{Path: "movie.mp4"}}
	body = h.get(t, "/progress?recent=1&keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("recent success = %v", body["success"])
	}
	if r, _ := body["recent"].([]interface{}); len(r) != 0 {
		t.Errorf("hidden clip still in recent: %v, want 0 entries", body["recent"])
	}
}

// stubProgress is a minimal in-memory ProgressStore for the endpoint tests.
type stubProgress struct{}

var stubDocs = map[string][2]float64{}

func (sp *stubProgress) GetFileProgress(path string) (float64, float64, error) {
	d := stubDocs[path]
	return d[0], d[1], nil
}

func (sp *stubProgress) SetFileProgress(path string, progress, duration float64) error {
	stubDocs[path] = [2]float64{progress, duration}
	return nil
}

func (sp *stubProgress) GetRecentlyWatched() ([]ProgressDoc, error) {
	return []ProgressDoc{{Path: "movie.mp4", Progress: 12.5, Duration: 90, LastWatched: 1}}, nil
}

func (sp *stubProgress) GetAllWatched() ([]ProgressDoc, error) {
	return []ProgressDoc{{Path: "movie.mp4", Progress: 12.5, Duration: 90, LastWatched: 1}}, nil
}

func TestLoadMediaError(t *testing.T) {
	h := newHarness(t, nil)
	h.session.loadErr = fmt.Errorf("load failed")
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/load-media?keystoneId=phone-1&keystoneVersion=2&mediaId=movie.m3u8")
	if body["success"] != false {
		t.Fatalf("unexpected response: %v", body)
	}
}

// ---------------------------------------------------------------------------
// /rescan and /edit-folders
// ---------------------------------------------------------------------------

func TestRescan(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/rescan?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true || body["keystoneId"] != h.ks.KeystoneID() {
		t.Fatalf("unexpected response: %v", body)
	}
	if !h.library.scanned {
		t.Error("scanByPriority not called")
	}
}

func TestEditFoldersWithSession(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/edit-folders?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(body) != 1 {
		t.Errorf("edit-folders must answer only {success:true}, got %v", body)
	}
	if h.session.editCalls != 1 {
		t.Errorf("editLibraryDirectories calls = %d, want 1", h.session.editCalls)
	}
}

func TestEditFoldersQueuedThenSession(t *testing.T) {
	h := newHarness(t, nil)
	type result struct {
		body map[string]interface{}
	}
	resCh := make(chan result, 1)
	go func() {
		resCh <- result{h.get(t, "/edit-folders?keystoneId=phone-1&keystoneVersion=2")}
	}()
	h.ks.SetDesktopSession(h.session)
	select {
	case r := <-resCh:
		if r.body["success"] != true {
			t.Fatalf("queued edit-folders: %v", r.body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued edit-folders never answered")
	}
	if h.session.editCalls != 1 {
		t.Errorf("editLibraryDirectories calls = %d, want 1", h.session.editCalls)
	}
}

func TestEditFoldersQueueTimeout(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.QueueTimeout = 50 * time.Millisecond
	body := h.get(t, "/edit-folders?keystoneId=phone-1&keystoneVersion=2")
	if body["success"] != false {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(body) != 1 {
		t.Errorf("edit-folders timeout must answer only {success:false}, got %v", body)
	}
	if h.session.editCalls != 0 {
		t.Error("editLibraryDirectories must not be called on timeout")
	}
}

// ---------------------------------------------------------------------------
// /library
// ---------------------------------------------------------------------------

func TestLibraryFullSync(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: true}
	h.library.docs = []*LibraryDoc{
		{Type: "movie", Path: "/movies/Matrix.mkv", Title: "The Matrix", Year: "1999", DateAdded: 111, DateModified: 222},
		{Type: "show", Path: "/shows/Breaking Bad", Series: "Breaking Bad", Season: "1", Episodes: []string{"01", "02"}, DateAdded: 333, DateModified: 444},
	}
	body := h.get(t, "/library?keystoneId=dev-1&keystoneVersion=2")

	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if body["resync"] != true {
		t.Errorf("resync = %v, want true", body["resync"])
	}
	changes, ok := body["changes"].([]interface{})
	if !ok || len(changes) != 2 {
		t.Fatalf("changes = %v, want 2 entries", body["changes"])
	}
	c0 := changes[0].(map[string]interface{})
	if c0["shortPath"] != "/movies/Matrix.mkv" || c0["path"] != "/movies/Matrix.mkv" {
		t.Errorf("full-sync doc must carry shortPath == path: %v", c0)
	}
	if c0["title"] != "The Matrix" || c0["year"] != "1999" {
		t.Errorf("full-sync doc fields wrong: %v", c0)
	}
	if ep := changes[1].(map[string]interface{})["episodes"].([]interface{}); len(ep) != 2 || ep[0] != "01" {
		t.Errorf("episodes passthrough wrong: %v", changes[1])
	}
	if len(h.devices.needsRefresh) != 1 || h.devices.needsRefresh[0] != "dev-1" {
		t.Errorf("setDeviceNeedsRefresh calls = %v", h.devices.needsRefresh)
	}
	if h.devices.totalCountSet["dev-1"] != 2 {
		t.Errorf("totalChangeCount = %v, want 2", h.devices.totalCountSet["dev-1"])
	}
	dev, _ := h.devices.GetDevice("dev-1")
	if dev.NeedsRefresh {
		t.Error("device needsRefresh must be false after full sync")
	}
}

func TestLibraryForceFullSync(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: false}
	h.library.docs = []*LibraryDoc{{Type: "movie", Path: "/movies/A.mkv", Title: "A"}}
	body := h.get(t, "/library?keystoneId=dev-1&keystoneVersion=2&forceFullSync=true")
	if body["success"] != true || body["resync"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(body["changes"].([]interface{})) != 1 {
		t.Fatal("expected full library in changes")
	}
}

func TestLibraryIncremental(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: false}
	h.devices.changes["dev-1"] = []*Change{
		{ID: "c1", ChangeType: ChangeTypeCreated, DateChanged: 100, Document: &LibraryDoc{
			Type: "show", Path: "/shows/Breaking Bad/S01E01.mkv", Series: "Breaking Bad",
			Season: "1", Episodes: []string{"01"}, AirDate: "2008-01-20", Title: "Pilot",
			Year: "2008", DateAdded: 111, DateModified: 222,
		}},
		{ID: "c2", ChangeType: ChangeTypeDeleted, DateChanged: 200, Document: "/movies/Gone.mkv"},
		{ID: "c3", ChangeType: ChangeTypeDeletedDirectory, DateChanged: 300, Document: "/shows/Old Show"},
	}
	body := h.get(t, "/library?keystoneId=dev-1&keystoneVersion=2")

	if body["success"] != true || body["resync"] != false {
		t.Fatalf("unexpected response: %v", body)
	}
	changes := body["changes"].([]interface{})
	if len(changes) != 3 {
		t.Fatalf("changes = %v, want 3 entries", changes)
	}
	created := changes[0].(map[string]interface{})
	want := map[string]interface{}{
		"changeType":   "CREATED",
		"documentType": "show",
		"path":         "/shows/Breaking Bad/S01E01.mkv",
		"series":       "Breaking Bad",
		"season":       "1",
		"airDate":      "2008-01-20",
		"title":        "Pilot",
		"year":         "2008",
		"dateAdded":    float64(111),
		"dateModified": float64(222),
		"shortPath":    "/shows/Breaking Bad/S01E01.mkv",
	}
	for k, v := range want {
		if created[k] != v {
			t.Errorf("CREATED change field %q = %v, want %v", k, created[k], v)
		}
	}
	if eps := created["episodes"].([]interface{}); len(eps) != 1 || eps[0] != "01" {
		t.Errorf("CREATED episodes = %v", created["episodes"])
	}
	deleted := changes[1].(map[string]interface{})
	if len(deleted) != 2 || deleted["changeType"] != "DELETED" || deleted["path"] != "/movies/Gone.mkv" {
		t.Errorf("DELETED change = %v, want {changeType,path} only", deleted)
	}
	deletedDir := changes[2].(map[string]interface{})
	if len(deletedDir) != 2 || deletedDir["changeType"] != "DELETED_DIRECTORY" || deletedDir["path"] != "/shows/Old Show" {
		t.Errorf("DELETED_DIRECTORY change = %v", deletedDir)
	}
	if len(h.devices.cleared) != 1 || len(h.devices.cleared[0]) != 3 {
		t.Errorf("clearChanges calls = %v, want one call with 3 changes", h.devices.cleared)
	}
	if len(h.devices.needsRefresh) != 1 || h.devices.needsRefresh[0] != "dev-1" {
		t.Errorf("setDeviceNeedsRefresh calls = %v", h.devices.needsRefresh)
	}
}

func TestLibraryIncrementalDateFallback(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: false}
	h.devices.changes["dev-1"] = []*Change{
		{ID: "c1", ChangeType: ChangeTypeCreated, Document: &LibraryDoc{Type: "movie", Path: "/movies/A.mkv"}},
	}
	body := h.get(t, "/library?keystoneId=dev-1&keystoneVersion=2")
	created := body["changes"].([]interface{})[0].(map[string]interface{})
	da, ok := created["dateAdded"].(float64)
	if !ok || da <= 0 {
		t.Errorf("dateAdded must fall back to now when unset, got %v", created["dateAdded"])
	}
	dm, ok := created["dateModified"].(float64)
	if !ok || dm <= 0 {
		t.Errorf("dateModified must fall back to now when unset, got %v", created["dateModified"])
	}
}

func TestLibraryMissingParams(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/library?keystoneVersion=2")
	if body["success"] != false || body["reason"] != "invalid-params" {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(body) != 2 {
		t.Errorf("invalid-params must contain exactly success+reason, got %v", body)
	}
}

func TestLibraryDeviceNotFound(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/library?keystoneId=unknown&keystoneVersion=2")
	if body["success"] != false {
		t.Fatalf("unexpected response: %v", body)
	}
	if body["keystoneId"] != h.ks.KeystoneID() {
		t.Errorf("device-not-found must carry the server keystoneId: %v", body)
	}
	if _, ok := body["changes"]; ok {
		t.Error("changes must be omitted on failure")
	}
}

func TestLibraryGetLibraryListError(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: true}
	h.ks.library = &errorLibrary{}
	body := h.get(t, "/library?keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != false {
		t.Fatalf("unexpected response: %v", body)
	}
	if _, ok := body["changes"]; ok {
		t.Error("changes must be omitted when the library lookup fails")
	}
}

type errorLibrary struct{}

func (l *errorLibrary) Readiness(path string) (InProgressStream, bool) {
	return InProgressStream{}, false
}

func (l *errorLibrary) IsScanning() bool           { return false }
func (l *errorLibrary) WatcherStats() WatcherStats { return WatcherStats{} }
func (l *errorLibrary) ScanProgress() ScanProgress { return ScanProgress{} }
func (l *errorLibrary) LastSyncDate() int64        { return 0 }
func (l *errorLibrary) ScanByPriority()            {}
func (l *errorLibrary) GetLibraryList() ([]*LibraryDoc, error) {
	return nil, fmt.Errorf("scan error")
}

func (l *errorLibrary) GetWatchedDirectories() ([]string, error) {
	return nil, fmt.Errorf("dir error")
}

func (l *errorLibrary) GetWatchedDirectoryInfos() ([]WatchedDir, error) {
	return nil, fmt.Errorf("dir error")
}

func (l *errorLibrary) AddDirectory(dir string, minDurationSec int) error   { return nil }
func (l *errorLibrary) SetMinDuration(dir string, minDurationSec int) error { return nil }
func (l *errorLibrary) RemoveDirectory(dir string) error                    { return nil }
func (l *errorLibrary) HideByPath(path string) error                        { return nil }
func (l *errorLibrary) UnhideByPath(path string) error                      { return nil }
func (l *errorLibrary) ListHidden() ([]HiddenEntry, error)                  { return nil, nil }
func (l *errorLibrary) GetFirstUnwatchedEpisode(probe WatchedProber, normalizedName, season string) (*LibraryDoc, bool, error) {
	return nil, false, fmt.Errorf("library error")
}

// ---------------------------------------------------------------------------
// /library art embedding + /art (issue #16 close-out)
// ---------------------------------------------------------------------------
//
// The full-sync docs embed the tile art (screenshotBase64) from the
// Screenshot hook; incremental syncs must NOT re-embed it. With ArtCap > 0
// (config UPCAST_ART_CAP) only the first ArtCap docs embed inline art, the
// response advertises artOnDemand, and the /art endpoint serves the rest.

func TestLibraryFullSyncEmbedsArt(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: true}
	h.library.docs = []*LibraryDoc{
		{Type: "movie", Path: "/movies/Matrix.mkv", Title: "The Matrix"},
		{Type: "show", Path: "/shows/Breaking Bad/S01E01.mkv", Series: "Breaking Bad", Season: "1", Episodes: []string{"01"}},
	}
	calls := 0
	h.ks.Screenshot = func(path string) string {
		calls++
		return "art-" + path
	}

	body := h.get(t, "/library?keystoneId=dev-1&keystoneVersion=2") // needsRefresh → full sync
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	changes := body["changes"].([]interface{})
	if len(changes) != 2 {
		t.Fatalf("changes = %v, want 2 entries", changes)
	}
	for i, want := range []string{"/movies/Matrix.mkv", "/shows/Breaking Bad/S01E01.mkv"} {
		c := changes[i].(map[string]interface{})
		if c["screenshotBase64"] != "art-"+want {
			t.Errorf("changes[%d].screenshotBase64 = %v, want %q", i, c["screenshotBase64"], "art-"+want)
		}
	}
	if calls != 2 {
		t.Errorf("Screenshot hook calls = %d, want 2 (one per doc)", calls)
	}
	// Default (ArtCap 0): no artOnDemand advertisement - payload shape unchanged.
	if _, ok := body["artOnDemand"]; ok {
		t.Error("artOnDemand must be omitted when ArtCap is 0")
	}
}

func TestLibraryFullSyncNoHookOmitsArt(t *testing.T) {
	h := newHarness(t, nil) // Screenshot is nil by default
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: true}
	h.library.docs = []*LibraryDoc{{Type: "movie", Path: "/movies/A.mkv", Title: "A"}}
	body := h.get(t, "/library?keystoneId=dev-1&keystoneVersion=2")
	c := body["changes"].([]interface{})[0].(map[string]interface{})
	if _, ok := c["screenshotBase64"]; ok {
		t.Errorf("without a Screenshot hook the doc must carry no art, got %v", c)
	}
}

func TestLibraryIncrementalOmitsArt(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: false}
	h.devices.changes["dev-1"] = []*Change{
		{ID: "c1", ChangeType: ChangeTypeCreated, DateChanged: 100, Document: &LibraryDoc{
			Type: "movie", Path: "/movies/New.mkv", Title: "New", DateAdded: 111, DateModified: 222,
		}},
	}
	calls := 0
	h.ks.Screenshot = func(path string) string {
		calls++
		return "art-" + path
	}

	body := h.get(t, "/library?keystoneId=dev-1&keystoneVersion=2") // incremental
	if body["success"] != true || body["resync"] != false {
		t.Fatalf("unexpected response: %v", body)
	}
	created := body["changes"].([]interface{})[0].(map[string]interface{})
	if _, ok := created["screenshotBase64"]; ok {
		t.Errorf("incremental CREATED doc must not embed art, got %v", created)
	}
	if calls != 0 {
		t.Errorf("Screenshot hook must not run on an incremental sync, got %d calls", calls)
	}
}

func TestLibraryArtCapEmbedsFirstNDocs(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ArtCap = 2
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: true}
	for i := 0; i < 5; i++ {
		h.library.docs = append(h.library.docs, &LibraryDoc{Type: "movie", Path: fmt.Sprintf("/movies/M%d.mkv", i), Title: "M"})
	}
	h.ks.Screenshot = func(path string) string { return "art-" + path }

	body := h.get(t, "/library?keystoneId=dev-1&keystoneVersion=2")
	if body["artOnDemand"] != true {
		t.Errorf("artOnDemand = %v, want true with ArtCap > 0", body["artOnDemand"])
	}
	changes := body["changes"].([]interface{})
	for i := 0; i < 5; i++ {
		c := changes[i].(map[string]interface{})
		want := fmt.Sprintf("/movies/M%d.mkv", i)
		if i < 2 {
			if c["screenshotBase64"] != "art-"+want {
				t.Errorf("changes[%d].screenshotBase64 = %v, want %q (within cap)", i, c["screenshotBase64"], "art-"+want)
			}
		} else if _, ok := c["screenshotBase64"]; ok {
			t.Errorf("changes[%d] past the cap must carry no inline art, got %v", i, c)
		}
	}
}

func TestArtEndpointDisabledByDefault(t *testing.T) {
	h := newHarness(t, nil) // ArtCap 0
	h.ks.Screenshot = func(path string) string { return "art" }
	body := h.get(t, "/art?path=%2Fmovies%2FA.mkv&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != false || body["reason"] != "not-enabled" {
		t.Fatalf("default /art must be inert: %v", body)
	}
}

func TestArtEndpointInvalidParams(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ArtCap = 1
	for _, path := range []string{
		"/art?path=%2Fmovies%2FA.mkv",                  // no keystoneId
		"/art?path=%2Fmovies%2FA.mkv&keystoneId=dev-1", // no version
		"/art?keystoneId=dev-1&keystoneVersion=2",      // no path
	} {
		body := h.get(t, path)
		if body["success"] != false || body["reason"] != "invalid-params" {
			t.Errorf("GET %s: %v, want invalid-params", path, body)
		}
		if len(body) != 2 {
			t.Errorf("GET %s: invalid-params must contain exactly success+reason, got %v", path, body)
		}
	}
}

func TestArtEndpointServesLibraryDoc(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ArtCap = 1
	h.library.docs = []*LibraryDoc{{Type: "movie", Path: "/movies/Matrix.mkv", Title: "The Matrix"}}
	calls := 0
	h.ks.Screenshot = func(path string) string {
		calls++
		return "art-" + path
	}

	body := h.get(t, "/art?path=%2Fmovies%2FMatrix.mkv&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true || body["art"] != "art-/movies/Matrix.mkv" {
		t.Fatalf("/art for a library doc: %v", body)
	}
	if calls != 1 {
		t.Errorf("Screenshot hook calls = %d, want 1", calls)
	}
}

func TestArtEndpointRejectsNonLibraryPath(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ArtCap = 1
	h.library.docs = []*LibraryDoc{{Type: "movie", Path: "/movies/Matrix.mkv", Title: "The Matrix"}}
	calls := 0
	h.ks.Screenshot = func(path string) string {
		calls++
		return "art-" + path
	}

	// A path outside the library set must be refused WITHOUT calling the
	// thumbnail hook - the endpoint can never thumbnail arbitrary files.
	body := h.get(t, "/art?path=%2Fetc%2Fpasswd&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != false || body["reason"] != "not-in-library" {
		t.Fatalf("/art for a non-library path: %v", body)
	}
	if calls != 0 {
		t.Errorf("Screenshot hook must not run for a non-library path, got %d calls", calls)
	}
}

func TestArtEndpointNoArtFallsBack(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ArtCap = 1
	h.library.docs = []*LibraryDoc{{Type: "movie", Path: "/movies/Broken.mkv", Title: "Broken"}}
	h.ks.Screenshot = func(path string) string { return "" } // thumbnail() error path

	body := h.get(t, "/art?path=%2Fmovies%2FBroken.mkv&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != false || body["reason"] != "no-art" {
		t.Fatalf("/art when the hook yields nothing: %v", body)
	}
}

// Issue #105: /art prefers a real cached poster over the ffmpeg thumbnail, and
// falls back to the thumbnail when no poster is cached.

func TestArtEndpointPrefersPoster(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ArtCap = 1
	h.library.docs = []*LibraryDoc{{Type: "movie", Path: "/movies/Matrix.mkv", Title: "The Matrix"}}
	shots := 0
	h.ks.Screenshot = func(path string) string { shots++; return "thumb-" + path }
	h.ks.Poster = func(path string) string { return "poster-" + path }

	body := h.get(t, "/art?path=%2Fmovies%2FMatrix.mkv&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true || body["art"] != "poster-/movies/Matrix.mkv" {
		t.Fatalf("/art must serve the cached poster: %v", body)
	}
	// The thumbnail hook must not run when a poster is available (no wasted
	// ffmpeg work).
	if shots != 0 {
		t.Errorf("Screenshot hook calls = %d, want 0 (poster took precedence)", shots)
	}
}

func TestArtEndpointPosterMissFallsBackToThumbnail(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ArtCap = 1
	h.library.docs = []*LibraryDoc{{Type: "movie", Path: "/movies/Matrix.mkv", Title: "The Matrix"}}
	h.ks.Screenshot = func(path string) string { return "thumb-" + path }
	// No poster cached yet → the hook returns "".
	h.ks.Poster = func(path string) string { return "" }

	body := h.get(t, "/art?path=%2Fmovies%2FMatrix.mkv&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true || body["art"] != "thumb-/movies/Matrix.mkv" {
		t.Fatalf("/art must fall back to the thumbnail on a poster miss: %v", body)
	}
}

func TestArtEndpointPosterWithoutScreenshot(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.ArtCap = 1
	h.library.docs = []*LibraryDoc{{Type: "movie", Path: "/movies/Matrix.mkv", Title: "The Matrix"}}
	// Screenshot hook absent, but a poster is cached - art must still serve.
	h.ks.Poster = func(path string) string { return "poster-only" }

	body := h.get(t, "/art?path=%2Fmovies%2FMatrix.mkv&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true || body["art"] != "poster-only" {
		t.Fatalf("/art must serve the poster even without a Screenshot hook: %v", body)
	}
}

// ---------------------------------------------------------------------------
// keystone identity
// ---------------------------------------------------------------------------

func TestKeystoneIDGeneratedAndPersisted(t *testing.T) {
	settings := newStubSettings()
	devices := newStubDeviceStore()
	reg := &stubReg{}
	ks := New(settings, devices, &stubLibrary{}, reg)
	ks.Close()

	if settings.setCount != 1 || settings.setKeys[0] != KeyKeystoneID {
		t.Fatalf("settings.Set calls = %v, want one call for %s", settings.setKeys, KeyKeystoneID)
	}
	id := settings.setVals[0]
	parts := strings.Split(id, ":")
	if len(parts) != 2 {
		t.Fatalf("keystoneId %q must be uuid:uuid", id)
	}
	for _, p := range parts {
		if _, err := uuid.Parse(p); err != nil {
			t.Errorf("part %q is not a uuid: %v", p, err)
		}
	}
	if ks.KeystoneID() != id {
		t.Errorf("KeystoneID() = %q, want %q", ks.KeystoneID(), id)
	}

	// A second boot with the persisted id must reuse it without re-setting.
	settings2 := newStubSettings()
	settings2.data[KeyKeystoneID] = id
	ks2 := New(settings2, newStubDeviceStore(), &stubLibrary{}, &stubReg{})
	defer ks2.Close()
	if ks2.KeystoneID() != id {
		t.Errorf("second boot KeystoneID = %q, want %q", ks2.KeystoneID(), id)
	}
	if settings2.setCount != 0 {
		t.Errorf("persisted id must not be re-set, got %d Set calls", settings2.setCount)
	}
}

// ---------------------------------------------------------------------------
// Cloud registration
// ---------------------------------------------------------------------------

func TestRegistrationOnBoot(t *testing.T) {
	reg := &stubReg{}
	settings := newStubSettings()
	ks := New(settings, newStubDeviceStore(), &stubLibrary{}, reg)
	defer ks.Close()
	// Boot registration is driven by Start() (not the constructor). The IP
	// set is configured BEFORE Start() so the async boot goroutine never
	// races a later mutation (the reverted `go ks.CheckIPs()` boot raced
	// exactly this).
	ks.IPs = func() []string { return []string{"192.168.1.5", "10.0.0.2"} }
	ks.Start()
	waitFor(t, 2*time.Second, "boot registration", func() bool { return reg.count() >= 1 })
	last := reg.last()
	if len(last) != 2 || last[0] != "10.0.0.2" || last[1] != "192.168.1.5" {
		t.Errorf("registration IPs = %v, want sorted [10.0.0.2 192.168.1.5]", last)
	}
}

func TestRegistrationOnlyOnChange(t *testing.T) {
	reg := &stubReg{}
	settings := newStubSettings()
	ks := New(settings, newStubDeviceStore(), &stubLibrary{}, reg)
	defer ks.Close()
	ks.Start()
	// Await the async boot registration deterministically (no fixed sleeps).
	waitFor(t, 2*time.Second, "boot registration", func() bool { return reg.count() >= 1 })
	before := reg.count()
	// No IP change: the periodic check must not re-register.
	ks.CheckIPs()
	if reg.count() != before {
		t.Errorf("registration re-fired without IP change: %d -> %d", before, reg.count())
	}
	// IP set changes: re-register.
	ks.IPs = func() []string { return []string{"10.0.0.9"} }
	ks.CheckIPs()
	if reg.count() != before+1 {
		t.Errorf("registration not fired on IP change: %d -> %d", before, reg.count())
	}
	if got := reg.last(); len(got) != 1 || got[0] != "10.0.0.9" {
		t.Errorf("re-registration IPs = %v", got)
	}
}

func TestRegistrationRetryWithBackoff(t *testing.T) {
	reg := &stubReg{err: fmt.Errorf("network down")}
	settings := newStubSettings()
	// Construct directly so IPs/RetryDelay are in place before the boot
	// registration; CheckIPs() is called synchronously here (Start() would
	// run it in a goroutine), keeping the backoff assertions deterministic.
	ks := &KeystoneServer{
		settings:         settings,
		devices:          newStubDeviceStore(),
		library:          &stubLibrary{},
		reg:              reg,
		QueueTimeout:     10 * time.Second,
		IPCheckInterval:  60 * time.Second,
		RegisterInterval: 12 * time.Hour,
		RetryDelay:       func(attempt int) time.Duration { return 5 * time.Millisecond },
		IPs:              func() []string { return []string{"10.0.0.2"} },
		stopCh:           make(chan struct{}),
	}
	ks.loadKeystoneID()
	ks.CheckIPs() // boot registration fails -> backoff retries
	defer ks.Close()

	// Boot registration failed -> retries scheduled with backoff until success.
	waitFor(t, 2*time.Second, "registration retries", func() bool { return reg.count() >= 3 })

	// Once the registry accepts, the retry loop must stop.
	reg.setErr(nil)
	before := reg.count()
	waitFor(t, 2*time.Second, "successful re-registration", func() bool { return reg.count() > before })
	time.Sleep(20 * time.Millisecond)
	if reg.count() != before+1 {
		t.Errorf("retries must stop after success, got %d calls after %d", reg.count(), before)
	}
}

// TestConstructDoesNotRegister pins the boot split (refs #1): construction
// performs no network I/O and no registration - Start() owns the first-boot
// POST, so the ~10s registry timeout can never delay the listeners.
func TestConstructDoesNotRegister(t *testing.T) {
	reg := &stubReg{}
	ks := New(newStubSettings(), newStubDeviceStore(), &stubLibrary{}, reg)
	defer ks.Close()
	if got := reg.count(); got != 0 {
		t.Fatalf("construction triggered %d registration(s), want 0 (registration is deferred to Start)", got)
	}
}

// TestCloseWithoutStart: Close() before Start() must not hang or panic (the
// loops are only added to the WaitGroup inside Start).
func TestCloseWithoutStart(t *testing.T) {
	ks := New(newStubSettings(), newStubDeviceStore(), &stubLibrary{}, &stubReg{})
	done := make(chan struct{})
	go func() {
		ks.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() hung when Start() was never called")
	}
}

// blockingReg delays every registration, simulating an unreachable discovery
// registry (the default client's POST blocks up to its 10s timeout).
type blockingReg struct {
	delay   time.Duration
	started atomic.Bool // set when Register is entered
	done    atomic.Bool // set when the (delayed) Register has returned
}

func (r *blockingReg) Register(ips []string) error {
	r.started.Store(true)
	time.Sleep(r.delay)
	r.done.Store(true)
	return nil
}

// TestStartNotBlockedByRegistration is the acceptance guard for "listens <1s
// offline": construction and Start() must return while the registry is
// unreachable (RED against the pre-split code, where the boot POST blocked
// New for the full registration delay; GREEN after).
func TestStartNotBlockedByRegistration(t *testing.T) {
	reg := &blockingReg{delay: 2 * time.Second}
	start := time.Now()
	ks := New(newStubSettings(), newStubDeviceStore(), &stubLibrary{}, reg)
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("New() blocked %v behind the boot registration, want < 100ms", elapsed)
	}
	start = time.Now()
	ks.Start()
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("Start() blocked %v behind the boot registration, want < 100ms", elapsed)
	}
	// The boot registration still fires - asynchronously, off the hot path.
	waitFor(t, 5*time.Second, "async boot registration", func() bool { return reg.done.Load() })
	ks.Close()
}

// TestStartAfterCloseIsNoOp: Start() after Close() must not spawn goroutines
// or register - nothing may outlive shutdown.
func TestStartAfterCloseIsNoOp(t *testing.T) {
	reg := &stubReg{}
	ks := New(newStubSettings(), newStubDeviceStore(), &stubLibrary{}, reg)
	ks.Close()
	ks.Start()
	time.Sleep(20 * time.Millisecond)
	if got := reg.count(); got != 0 {
		t.Fatalf("Start() after Close() triggered %d registration(s), want 0", got)
	}
}

// TestStartIdempotent: a second Start() is a no-op (no duplicate boot
// registration, no duplicate loops).
func TestStartIdempotent(t *testing.T) {
	reg := &stubReg{}
	ks := New(newStubSettings(), newStubDeviceStore(), &stubLibrary{}, reg)
	defer ks.Close()
	ks.Start()
	ks.Start()
	waitFor(t, 2*time.Second, "boot registration", func() bool { return reg.count() >= 1 })
	before := reg.count()
	time.Sleep(20 * time.Millisecond)
	if reg.count() != before {
		t.Errorf("double Start() must not duplicate boot registration: %d -> %d", before, reg.count())
	}
}

// ---------------------------------------------------------------------------
// Remote access (issue #22: tailnet reachability)
// ---------------------------------------------------------------------------

// TestMobileClientClientListIncludesExtraIPs locks in the ExtraIPs ->
// clientList merge. The mobile app filters clientList against its PAIRED
// desktop IPs, so a pairing that happened through an odd base (the emulator
// host alias 10.0.2.2, or a manually-specified tailnet IP) still matches:
// UPCAST_EXTRA_IPS appends those candidates to the machine's local set.
func TestMobileClientClientListIncludesExtraIPs(t *testing.T) {
	h := newHarness(t, []string{"192.168.1.41", "100.64.0.15"})
	h.ks.ExtraIPs = []string{"100.64.1.2", "192.168.1.41"} // new alias + duplicate of a local IP
	body := h.get(t, "/mobile-client")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	list, ok := body["clientList"].([]interface{})
	if !ok {
		t.Fatalf("clientList = %T %v, want a JSON array", body["clientList"], body["clientList"])
	}
	got := map[string]bool{}
	for _, ip := range list {
		s, ok := ip.(string)
		if !ok {
			t.Fatalf("clientList entry %v is %T, want string", ip, ip)
		}
		got[s] = true
	}
	for _, want := range []string{"192.168.1.41", "100.64.0.15", "100.64.1.2"} {
		if !got[want] {
			t.Errorf("clientList missing %q; have %v", want, list)
		}
	}
	if len(list) != 3 {
		t.Errorf("clientList = %v, want exactly 3 entries (ExtraIPs duplicate of a local IP must be de-duplicated)", list)
	}
}

// TestLocalIPsRetainsTailnetAddress guards the tailnet-reachability path: a
// Tailscale CGNAT (100.64.0.0/10) address is a first-class local address and
// must survive localIPs() - it feeds both /mobile-client and the cloud
// discovery registration. Anyone adding interface/subnet filtering to
// getIPSet or localIPs is forced to keep tailnet addresses.
func TestLocalIPsRetainsTailnetAddress(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.IPs = func() []string { return []string{"192.168.1.41", "100.64.0.15"} }
	got := h.ks.localIPs()
	want := []string{"100.64.0.15", "192.168.1.41"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("localIPs() = %v, want %v (tailnet CGNAT address must be retained)", got, want)
	}
}

// TestGetIPSetKeepsAllNonLoopbackIPv4 guards getIPSet itself: every
// non-loopback IPv4 the OS enumerates - including the Tailscale CGNAT
// address - must survive into the local IP set. A future "LAN-subnet-only"
// filter here would silently drop tailnet reachability (issue #22).
func TestGetIPSetKeepsAllNonLoopbackIPv4(t *testing.T) {
	want := map[string]bool{}
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("net.Interfaces: %v", err)
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip4 := ip.To4(); ip4 != nil && !ip4.IsLoopback() {
				want[ip4.String()] = true
			}
		}
	}
	got := map[string]bool{}
	for _, ip := range getIPSet() {
		got[ip] = true
	}
	for ip := range want {
		if !got[ip] {
			t.Errorf("getIPSet() dropped address %s (tailnet 100.64.0.0/10 addresses must be kept)", ip)
		}
	}
}

// ---------------------------------------------------------------------------
// Session detach
// ---------------------------------------------------------------------------

func TestSetDesktopSessionNilClearsSession(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/join-session?keystoneId=phone-1&keystoneVersion=2&sessionId=sess-9")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	h.ks.SetDesktopSession(nil)
	body = h.get(t, "/load-media?keystoneId=phone-1&keystoneVersion=2&mediaId=x")
	if body["success"] != false {
		t.Fatalf("expected failure without a session, got %v", body)
	}
}

// TestStatusInProgressStream: /status?mediaId=<path> returns the live
// in-progress readiness snapshot for a tracked item (issue #43), and omits
// it for normal items.
func TestStatusInProgressStream(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.library.readiness = map[string]InProgressStream{
		"/dl/mutiny.mkv": {
			InProgress:    true,
			Streamable:    false,
			Sequential:    true,
			Readiness:     6.6,
			EtaSeconds:    25680,
			FrontierBytes: 79691776,
			Size:          1497815950,
			RateBps:       45056,
		},
	}
	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2&mediaId="+url.QueryEscape("/dl/mutiny.mkv"))
	rs, ok := body["inProgressStream"].(map[string]interface{})
	if !ok {
		t.Fatalf("inProgressStream missing: %v", body)
	}
	want := map[string]interface{}{
		"inProgress":    true,
		"streamable":    false,
		"sequential":    true,
		"readiness":     6.6,
		"etaSeconds":    float64(25680),
		"frontierBytes": float64(79691776),
		"size":          float64(1497815950),
		"rateBps":       float64(45056),
	}
	for k, v := range want {
		if rs[k] != v {
			t.Errorf("inProgressStream.%s = %v, want %v", k, rs[k], v)
		}
	}

	// Untracked item: no field at all.
	body = h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2&mediaId="+url.QueryEscape("/dl/complete.mkv"))
	if _, ok := body["inProgressStream"]; ok {
		t.Errorf("inProgressStream present for a normal item")
	}
}

// TestStatusInProgressStreamFallback: without a mediaId parameter, the
// snapshot follows the currently-loaded session media when it is an
// in-progress item.
func TestStatusInProgressStreamFallback(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.sessionID = "s1"
	h.session.mediaID = "/dl/mutiny.mkv"
	h.library.readiness = map[string]InProgressStream{
		"/dl/mutiny.mkv": {InProgress: true, Streamable: true, Readiness: 100},
	}
	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	rs, ok := body["inProgressStream"].(map[string]interface{})
	if !ok {
		t.Fatalf("inProgressStream missing: %v", body)
	}
	if rs["streamable"] != true {
		t.Errorf("streamable = %v, want true", rs["streamable"])
	}
}

// --- issue #38 live-delta tests ------------------------------------------------

func TestLibraryIncrementalMoveModify(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: false}
	h.devices.changes["dev-1"] = []*Change{
		{ID: "c1", ChangeType: ChangeTypeMoved, DateChanged: 100, Document: &MovedDoc{
			OldPath: "/movies/A.mkv", NewPath: "/movies/A Remux.mkv",
		}},
		{ID: "c2", ChangeType: ChangeTypeModified, DateChanged: 200, Document: &LibraryDoc{
			Type: "movie", Path: "/movies/A Remux.mkv", Title: "A", Year: "2024",
			DateAdded: 111, DateModified: 222,
		}},
	}
	body := h.get(t, "/library?keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true || body["resync"] != false {
		t.Fatalf("unexpected response: %v", body)
	}
	changes := body["changes"].([]interface{})
	if len(changes) != 2 {
		t.Fatalf("changes = %v, want 2", changes)
	}
	moved := changes[0].(map[string]interface{})
	if moved["changeType"] != "MOVED" || moved["path"] != "/movies/A Remux.mkv" || moved["oldPath"] != "/movies/A.mkv" {
		t.Fatalf("MOVED change = %v (want path=new, oldPath=old)", moved)
	}
	modified := changes[1].(map[string]interface{})
	if modified["changeType"] != "MODIFIED" || modified["documentType"] != "movie" ||
		modified["path"] != "/movies/A Remux.mkv" || modified["title"] != "A" {
		t.Fatalf("MODIFIED change = %v (wants the full doc)", modified)
	}
}

func TestLibraryJournalOverCapForcesFullSync(t *testing.T) {
	h := newHarness(t, nil)
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: false}
	// Beyond maxIncrementalChanges pending entries → resync instead of a
	// streaming delta (issue #38 resync-cap policy).
	h.devices.changeCountByDevice["dev-1"] = int64(maxIncrementalChanges) + 1
	h.library.docs = []*LibraryDoc{{Type: "movie", Path: "/movies/A.mkv", Title: "A"}}
	body := h.get(t, "/library?keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true || body["resync"] != true {
		t.Fatalf("over-cap journal must answer a full resync, got %v", body)
	}
	if changes, _ := body["changes"].([]interface{}); len(changes) != 1 {
		t.Fatalf("full-sync changes = %v", changes)
	}
}

func TestEventsStream(t *testing.T) {
	h := newHarness(t, nil)

	// Unpaired: JSON failure, never a stream.
	body := h.get(t, "/events?keystoneId=nobody&keystoneVersion=2")
	if body["success"] != false {
		t.Fatalf("unpaired /events = %v, want success:false", body)
	}
	if body["keystoneId"] != h.ks.KeystoneID() {
		t.Fatalf("unpaired /events missing keystoneId: %v", body)
	}

	// Paired: text/event-stream with an immediate library-changed ping.
	// Read through a real HTTP client (a ResponseRecorder written from
	// another goroutine would race the reader).
	h.devices.devices["dev-1"] = &Device{KeystoneID: "dev-1", NeedsRefresh: false}
	req, err := http.NewRequest("GET", h.srv.URL+"/events?keystoneId=dev-1&keystoneVersion=2", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	req = req.WithContext(ctx)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	buf := make([]byte, 4096)
	n, err := resp.Body.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatalf("read stream: %v", err)
	}
	if !strings.Contains(string(buf[:n]), "library-changed") {
		t.Fatalf("no connected ping in stream: %q", string(buf[:n]))
	}
	cancel()
}

func TestEventsMissingParams(t *testing.T) {
	h := newHarness(t, nil)
	body := h.get(t, "/events")
	if body["success"] != false || body["reason"] != "invalid-params" {
		t.Fatalf("/events missing params = %v", body)
	}
}

// ---------------------------------------------------------------------------
// WebRTC routes (issue #49 milestone 1)
// ---------------------------------------------------------------------------

// stubRTC is a minimal keystone.RTC for route-level tests.
type stubRTC struct {
	cfg          RTCConfigResponse
	offerErr     error
	offerResp    *RTCOfferResponse
	offerReq     *RTCOfferRequest
	candidateErr error
	authorized   []RTCAuthorizedDevice
	lastAuth     string
	lastRevoke   string
}

func (s *stubRTC) RTCConfig() RTCConfigResponse { return s.cfg }

func (s *stubRTC) RTCOffer(req *RTCOfferRequest) (*RTCOfferResponse, error) {
	s.offerReq = req
	if s.offerErr != nil {
		return nil, s.offerErr
	}
	return s.offerResp, nil
}

func (s *stubRTC) RTCCandidate(peerID string, gen uint32, candidate string) error {
	return s.candidateErr
}

func (s *stubRTC) Authorize(pubkey, name string) error {
	s.lastAuth = pubkey
	s.authorized = append(s.authorized, RTCAuthorizedDevice{Pubkey: pubkey, Name: name})
	return nil
}

func (s *stubRTC) Revoke(pubkey string) error {
	s.lastRevoke = pubkey
	return nil
}

func (s *stubRTC) AuthorizedDevices() []RTCAuthorizedDevice { return s.authorized }

func TestRTCRoutesDisabled(t *testing.T) {
	// Default: ks.RTC is nil - the surface answers 404 and is invisible.
	h := newHarness(t, nil)
	for _, path := range []string{"/rtc/config", "/rtc/offer", "/rtc/candidate"} {
		resp, err := http.Get(h.srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", path, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestRTCConfigRoute(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.RTC = &stubRTC{cfg: RTCConfigResponse{
		Enabled:  true,
		ICE:      []ICEServer{{URLs: []string{"stun:stun.l.google.com:19302"}}},
		Exposure: "stun",
		Npub:     "npub1server",
	}}
	body := h.get(t, "/rtc/config")
	if body["enabled"] != true {
		t.Fatalf("config response: %v", body)
	}
	if body["exposure"] != "stun" || body["npub"] != "npub1server" {
		t.Fatalf("config response: %v", body)
	}
}

func TestRTCOfferRouteStatusMapping(t *testing.T) {
	cases := []struct {
		name     string
		rtc      *stubRTC
		body     string
		wantCode int
	}{
		{"ok", &stubRTC{offerResp: &RTCOfferResponse{SDP: "v=0", Gen: 1, Ufrag: "u"}}, `{"sdp":"v=0","npub":"npub1phone","gen":1}`, 200},
		{"unauthorized", &stubRTC{offerErr: ErrUnauthorized}, `{"sdp":"v=0","npub":"npub1stranger"}`, 403},
		{"invalid offer", &stubRTC{offerErr: ErrInvalidOffer}, `{"sdp":"garbage","npub":"npub1phone"}`, 400},
		{"bad json", &stubRTC{}, `{not json`, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.ks.RTC = tc.rtc
			resp, err := http.Post(h.srv.URL+"/rtc/offer", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatalf("POST /rtc/offer: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantCode)
			}
		})
	}

	// The request is passed through to the RTC surface intact.
	h := newHarness(t, nil)
	rtc := &stubRTC{offerResp: &RTCOfferResponse{SDP: "v=0", Gen: 3, Ufrag: "u"}}
	h.ks.RTC = rtc
	resp, err := http.Post(h.srv.URL+"/rtc/offer", "application/json",
		strings.NewReader(`{"sdp":"v=0","npub":"npub1phone","deviceId":"phone-1","gen":3,"ufrag":"xyz"}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	resp.Body.Close()
	if rtc.offerReq == nil || rtc.offerReq.Npub != "npub1phone" || rtc.offerReq.Gen != 3 || rtc.offerReq.Ufrag != "xyz" {
		t.Fatalf("request not passed through: %+v", rtc.offerReq)
	}
}

func TestRTCCandidateRoute(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.RTC = &stubRTC{}
	resp, err := http.Post(h.srv.URL+"/rtc/candidate", "application/json",
		strings.NewReader(`{"peerId":"phone-1","gen":3,"candidate":"candidate:1 1 UDP 1 127.0.0.1 9 typ host"}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// /playlists* (module 71/72 over HTTP)
// ---------------------------------------------------------------------------

func TestPlaylistsNoSessionFails(t *testing.T) {
	h := newHarness(t, nil)
	// Like /load-media: fail immediately with the keystone fields, no queue.
	for _, path := range []string{
		"/playlists?keystoneId=dev-1&keystoneVersion=2",
		"/playlists/get?id=1&keystoneId=dev-1&keystoneVersion=2",
		"/playlists/create?name=X&keystoneId=dev-1&keystoneVersion=2",
		"/playlists/update?id=1&name=X&keystoneId=dev-1&keystoneVersion=2",
		"/playlists/remove?id=1&keystoneId=dev-1&keystoneVersion=2",
		"/playlists/select?id=1&keystoneId=dev-1&keystoneVersion=2",
		"/playlists/select-item?id=x&keystoneId=dev-1&keystoneVersion=2",
		"/playlists/repeat-mode?mode=on&keystoneId=dev-1&keystoneVersion=2",
	} {
		body := h.get(t, path)
		if body["success"] != false {
			t.Errorf("%s: success = %v, want false", path, body["success"])
		}
		if body["keystoneId"] != h.ks.KeystoneID() || body["keystoneVersion"] != float64(2) {
			t.Errorf("%s: missing keystone fields: %v", path, body)
		}
	}
	if h.ks.pendingCount() != 0 {
		t.Errorf("playlist endpoints must fail immediately, %d ops queued", h.ks.pendingCount())
	}
}

func TestPlaylistsList(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.playlistList = []PlaylistSummary{{ID: 1, Name: "Playlist #1"}, {ID: 2, Name: "Roadtrip"}}
	body := h.get(t, "/playlists?keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	list, ok := body["playlists"].([]interface{})
	if !ok || len(list) != 2 {
		t.Fatalf("playlists = %v, want 2 rows", body["playlists"])
	}
	first, _ := list[0].(map[string]interface{})
	if first["id"] != float64(1) || first["name"] != "Playlist #1" {
		t.Errorf("first row = %v", first)
	}
}

func TestPlaylistsListEmptyIsArray(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/playlists?keystoneId=dev-1&keystoneVersion=2")
	list, ok := body["playlists"].([]interface{})
	if !ok {
		t.Fatalf("playlists = %v (%T), want [] (not null)", body["playlists"], body["playlists"])
	}
	if len(list) != 0 {
		t.Errorf("playlists = %v, want empty", list)
	}
}

func TestPlaylistsDisabledReason(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.playlistErr = errors.New("playlists-disabled")
	body := h.get(t, "/playlists?keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != false || body["reason"] != "playlists-disabled" {
		t.Fatalf("unexpected response: %v", body)
	}
}

func TestPlaylistGetValidatesID(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	for _, path := range []string{
		"/playlists/get?keystoneId=dev-1&keystoneVersion=2", // missing
		"/playlists/get?id=abc&keystoneId=dev-1&keystoneVersion=2",
		"/playlists/get?id=0&keystoneId=dev-1&keystoneVersion=2",
		"/playlists/get?id=-3&keystoneId=dev-1&keystoneVersion=2",
	} {
		body := h.get(t, path)
		if body["success"] != false || body["reason"] != "invalid-params" {
			t.Errorf("%s: unexpected response: %v", path, body)
		}
	}
}

func TestPlaylistGet(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.playlistDoc = &PlaylistDoc{
		ID:         5,
		Name:       "Favs",
		Items:      []PlaylistItem{{ID: "i1", Path: "/mnt/media/A.mkv", Title: "A", Exists: true}},
		SelectedID: "i1",
		RepeatMode: "off",
	}
	body := h.get(t, "/playlists/get?id=5&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	pl, ok := body["playlist"].(map[string]interface{})
	if !ok {
		t.Fatalf("playlist missing: %v", body)
	}
	if pl["id"] != float64(5) || pl["name"] != "Favs" || pl["selectedId"] != "i1" || pl["repeatMode"] != "off" {
		t.Errorf("playlist = %v", pl)
	}
	items, _ := pl["items"].([]interface{})
	if len(items) != 1 {
		t.Fatalf("items = %v", pl["items"])
	}
	it, _ := items[0].(map[string]interface{})
	if it["id"] != "i1" || it["path"] != "/mnt/media/A.mkv" || it["title"] != "A" || it["exists"] != true {
		t.Errorf("item = %v", it)
	}
}

func TestPlaylistGetNotFound(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.playlistErr = errors.New("playlist-not-found")
	body := h.get(t, "/playlists/get?id=99&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != false || body["reason"] != "playlist-not-found" {
		t.Fatalf("unexpected response: %v", body)
	}
}

func TestPlaylistCreate(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/playlists/create?name="+url.QueryEscape("Roadtrip 2026")+"&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	pl, _ := body["playlist"].(map[string]interface{})
	if pl == nil || pl["name"] != "Roadtrip 2026" {
		t.Errorf("playlist = %v", body["playlist"])
	}
	if len(h.session.createCalls) != 1 || h.session.createCalls[0] != "Roadtrip 2026" {
		t.Errorf("createCalls = %v", h.session.createCalls)
	}
}

func TestPlaylistCreateRequiresName(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/playlists/create?keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != false || body["reason"] != "invalid-params" {
		t.Fatalf("unexpected response: %v", body)
	}
}

func TestPlaylistUpdateItemsRoundTrip(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	// Paths with spaces, Windows backslashes and unicode titles must survive
	// the URL-encoded JSON items param (the desktop client URL-escapes the
	// whole JSON blob - QueryEscape round-trip is the contract).
	items, _ := json.Marshal([]PlaylistItem{
		{ID: "i1", Path: "/mnt/media/My Clip 01.mkv", Title: "Clip 01"},
		{ID: "i2", Path: `C:\Videos\Résumé final.mp4`, Title: "Résumé - final"},
		{ID: "i3", Path: "/srv/媒体/测试.mkv", Title: "测试"},
	})
	body := h.get(t, "/playlists/update?id=5&name="+url.QueryEscape("Renamed")+
		"&items="+url.QueryEscape(string(items))+"&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.updateCalls) != 1 {
		t.Fatalf("updateCalls = %v", h.session.updateCalls)
	}
	id, _ := h.session.updateCalls[0][0].(int64)
	if id != 5 {
		t.Errorf("update id = %v, want 5", id)
	}
	gotItems, _ := h.session.updateCalls[0][1].([]PlaylistItem)
	if len(gotItems) != 3 {
		t.Fatalf("items = %v", gotItems)
	}
	if gotItems[1].Path != `C:\Videos\Résumé final.mp4` || gotItems[2].Title != "测试" {
		t.Errorf("items round-trip corrupted: %+v", gotItems)
	}
}

func TestPlaylistUpdateParamValidation(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	// No id, or neither name nor items.
	for _, path := range []string{
		"/playlists/update?name=X&keystoneId=dev-1&keystoneVersion=2",
		"/playlists/update?id=5&keystoneId=dev-1&keystoneVersion=2",
	} {
		body := h.get(t, path)
		if body["success"] != false || body["reason"] != "invalid-params" {
			t.Errorf("%s: unexpected response: %v", path, body)
		}
	}
	// Malformed items JSON.
	body := h.get(t, "/playlists/update?id=5&items="+url.QueryEscape("{not-json")+"&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != false || body["reason"] != "invalid-params" {
		t.Errorf("bad items json: unexpected response: %v", body)
	}
}

func TestPlaylistUpdateRenameOnlyKeepsItemsNil(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/playlists/update?id=9&name=OnlyName&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.updateCalls) != 1 {
		t.Fatalf("updateCalls = %v", h.session.updateCalls)
	}
	if items, _ := h.session.updateCalls[0][1].([]PlaylistItem); items != nil {
		t.Errorf("items must stay nil when the param is absent (server keeps stored items), got %v", items)
	}
}

func TestPlaylistRemove(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/playlists/remove?id=4&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.removeCalls) != 1 || h.session.removeCalls[0] != 4 {
		t.Errorf("removeCalls = %v", h.session.removeCalls)
	}
}

func TestPlaylistSelect(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/playlists/select?id=2&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.selectCalls) != 1 || h.session.selectCalls[0] != 2 {
		t.Errorf("selectCalls = %v", h.session.selectCalls)
	}
}

func TestPlaylistSelectItem(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/playlists/select-item?id="+url.QueryEscape("i1")+"&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.selectItemCalls) != 1 || h.session.selectItemCalls[0] != "i1" {
		t.Errorf("selectItemCalls = %v", h.session.selectItemCalls)
	}
	// Empty id clears the selection.
	body = h.get(t, "/playlists/select-item?keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("clear response: %v", body)
	}
	if len(h.session.selectItemCalls) != 2 || h.session.selectItemCalls[1] != "" {
		t.Errorf("selectItemCalls = %v, want trailing clear", h.session.selectItemCalls)
	}
}

func TestPlaylistRepeatMode(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/playlists/repeat-mode?mode=on&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != true {
		t.Fatalf("unexpected response: %v", body)
	}
	if len(h.session.modeCalls) != 1 || h.session.modeCalls[0] != "on" {
		t.Errorf("modeCalls = %v", h.session.modeCalls)
	}
	// Missing mode → invalid-params; session errors surface the reason.
	body = h.get(t, "/playlists/repeat-mode?keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != false || body["reason"] != "invalid-params" {
		t.Errorf("missing mode: %v", body)
	}
	h.session.modeErr = errors.New("invalid-mode")
	body = h.get(t, "/playlists/repeat-mode?mode=loop&keystoneId=dev-1&keystoneVersion=2")
	if body["success"] != false || body["reason"] != "invalid-mode" {
		t.Errorf("bad mode: %v", body)
	}
}

func TestStatusCarriesPlaylistBlock(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	h.session.playlistStatus = &PlaylistStatus{ID: 3, Name: "Favs", SelectedID: "i2", RepeatMode: "one"}
	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	pl, ok := body["playlist"].(map[string]interface{})
	if !ok {
		t.Fatalf("playlist block missing: %v", body)
	}
	if pl["id"] != float64(3) || pl["name"] != "Favs" || pl["selectedId"] != "i2" || pl["repeatMode"] != "one" {
		t.Errorf("playlist = %v", pl)
	}
}

func TestStatusOmitsPlaylistBlockWhenNil(t *testing.T) {
	h := newHarness(t, nil)
	h.ks.SetDesktopSession(h.session)
	body := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	if _, ok := body["playlist"]; ok {
		t.Errorf("playlist must be omitted when the session has no current playlist: %v", body)
	}
}

// ---------------------------------------------------------------------------
// Access gate (issue #32)
// ---------------------------------------------------------------------------

// TestAccessGateRemoteDirectories drives the real /directories handlers
// through the server package's access gate: a non-loopback caller is denied
// with the generic 403 and the library is untouched; a loopback caller keeps
// today's behavior (mutations apply). The keystone handlers are deliberately
// ungated - the gate wraps the whole main-port mux in the integration layer
// (server.MainHandler), so this test exercises the exact production wiring.
func TestAccessGateRemoteDirectories(t *testing.T) {
	h := newHarness(t, nil)
	app := server.NewApp(nil, nil)
	gate := app.MainHandler(h.ks.RegisterRoutes)

	do := func(remote, path string) (*httptest.ResponseRecorder, map[string]interface{}) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://upcast.test"+path, nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		gate.ServeHTTP(rec, req)
		var body map[string]interface{}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("GET %s from %s: decode %q: %v", path, remote, rec.Body.String(), err)
		}
		return rec, body
	}

	// Non-loopback caller: every manage route is denied; the library never
	// sees the call.
	remote := "192.168.1.50:40000"
	for _, ep := range []string{
		"/directories/add?path=%2Fmedia%2Fshows",
		"/directories/remove?path=%2Fmedia%2Fshows",
		"/directories/set-min-duration?path=%2Fmedia%2Fshows&minDuration=600",
	} {
		rec, body := do(remote, ep+"&keystoneId=phone-1&keystoneVersion=2")
		if rec.Code != http.StatusForbidden || body["success"] != false || body["error"] != "access denied" {
			t.Fatalf("%s from %s: got %d %v, want 403 denied", ep, remote, rec.Code, body)
		}
	}
	if h.library.addedPath != "" || h.library.setMinPath != "" {
		t.Fatalf("library must be unchanged by remote callers: %+v", h.library)
	}

	// Loopback caller: current behavior preserved - the mutation applies.
	rec, body := do("127.0.0.1:12345", "/directories/add?path=%2Fmedia%2Fshows&keystoneId=phone-1&keystoneVersion=2")
	if rec.Code != http.StatusOK || body["success"] != true {
		t.Fatalf("loopback add: got %d %v, want success", rec.Code, body)
	}
	if h.library.addedPath != "/media/shows" {
		t.Fatalf("loopback add must apply: addedPath = %q", h.library.addedPath)
	}
}
