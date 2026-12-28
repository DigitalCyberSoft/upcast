// Package keystonetest provides the stub implementations of the keystone
// server's dependency interfaces (Settings, DeviceStore, Library,
// RegistrationClient, ProgressStore, DesktopSession) for suites that boot a
// real KeystoneServer from outside the keystone package - the issue #41
// transport audit (internal/server) and the appsim mode-matrix regression
// (internal/appsim). The package-internal stubs in keystone_test.go remain
// the keystone suite's own; these are the ones other packages reuse. No
// network: registration is a no-op, so booting cannot stall or POST
// anything.
package keystonetest

import (
	"fmt"
	"sync"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
)

// Settings is a map-backed keystone.Settings stub.
type Settings struct {
	mu   sync.Mutex
	data map[string]string
}

// NewSettings creates an empty Settings stub.
func NewSettings() *Settings {
	return &Settings{data: map[string]string{}}
}

// Get implements keystone.Settings.
func (s *Settings) Get(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data[key], nil
}

// Set implements keystone.Settings (typed value: bool for toggles, string for
// names - stored as its %v form so GetBool round-trips).
func (s *Settings) Set(key string, value interface{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = fmt.Sprintf("%v", value)
	return nil
}

// GetBool implements keystone.Settings (a stored "true" is the only true).
func (s *Settings) GetBool(key string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data[key] == "true", nil
}

// IsValidKey implements keystone.Settings (the stub accepts any key).
func (s *Settings) IsValidKey(key string) bool { return true }

// DeviceStore is a map-backed keystone.DeviceStore stub recording pairing
// and journal operations.
type DeviceStore struct {
	mu      sync.Mutex
	devices map[string]*keystone.Device
	changes map[string][]*keystone.Change
	removed []string
}

// NewDeviceStore creates an empty DeviceStore stub.
func NewDeviceStore() *DeviceStore {
	return &DeviceStore{devices: map[string]*keystone.Device{}, changes: map[string][]*keystone.Change{}}
}

// AddDevice implements keystone.DeviceStore.
func (d *DeviceStore) AddDevice(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.devices[id] = &keystone.Device{KeystoneID: id, NeedsRefresh: true}
	return nil
}

// RemoveDevice implements keystone.DeviceStore.
func (d *DeviceStore) RemoveDevice(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.removed = append(d.removed, id)
	delete(d.devices, id)
	delete(d.changes, id)
	return nil
}

// GetDevice implements keystone.DeviceStore.
func (d *DeviceStore) GetDevice(id string) (*keystone.Device, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	dev, ok := d.devices[id]
	if !ok {
		return nil, nil
	}
	cp := *dev
	return &cp, nil
}

// GetDeviceChangeCount implements keystone.DeviceStore.
func (d *DeviceStore) GetDeviceChangeCount(id string) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return int64(len(d.changes[id])), nil
}

// GetDeviceChanges implements keystone.DeviceStore.
func (d *DeviceStore) GetDeviceChanges(id string) ([]*keystone.Change, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*keystone.Change, len(d.changes[id]))
	copy(out, d.changes[id])
	return out, nil
}

// ClearChanges implements keystone.DeviceStore.
func (d *DeviceStore) ClearChanges(changes []*keystone.Change) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	ids := map[string]bool{}
	for _, c := range changes {
		ids[c.ID] = true
	}
	for id, list := range d.changes {
		kept := list[:0]
		for _, c := range list {
			if !ids[c.ID] {
				kept = append(kept, c)
			}
		}
		d.changes[id] = kept
	}
	return nil
}

// SetDeviceNeedsRefresh implements keystone.DeviceStore.
func (d *DeviceStore) SetDeviceNeedsRefresh(id string, needsRefresh bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if dev, ok := d.devices[id]; ok {
		dev.NeedsRefresh = needsRefresh
	}
	return nil
}

// SetDeviceTotalChangeCount implements keystone.DeviceStore.
func (d *DeviceStore) SetDeviceTotalChangeCount(id string, count int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if dev, ok := d.devices[id]; ok {
		dev.TotalChangeCount = count
	}
	return nil
}

// SubscribeChanges implements keystone.DeviceStore (issue #38's /events push
// source). The stub never pushes: a fresh never-firing channel plus a no-op
// unsubscribe is enough for suites that don't drive the SSE stream.
func (d *DeviceStore) SubscribeChanges(keystoneID string) (<-chan struct{}, func()) {
	return make(chan struct{}), func() {}
}

// Library is a keystone.Library stub over a fixed document set; the
// directory-mutation methods record their calls so tests can assert a
// refused (or accepted) mutation reached the library or not.
type Library struct {
	mu      sync.Mutex
	Docs    []*keystone.LibraryDoc
	Infos   []keystone.WatchedDir
	Scanned bool

	AddCalls    [][2]interface{} // {dir, minDurationSec}
	SetMinCalls [][2]interface{}
	RemoveCalls []string
}

// NewLibrary creates an empty Library stub.
func NewLibrary() *Library { return &Library{} }

// IsScanning implements keystone.Library.
func (l *Library) IsScanning() bool { return false }

// ScanProgress implements keystone.Library.
func (l *Library) ScanProgress() keystone.ScanProgress { return keystone.ScanProgress{} }

// LastSyncDate implements keystone.Library.
func (l *Library) LastSyncDate() int64 { return 0 }

// ScanByPriority implements keystone.Library.
func (l *Library) WatcherStats() keystone.WatcherStats { return keystone.WatcherStats{} }

func (l *Library) ScanByPriority() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.Scanned = true
}

// GetLibraryList implements keystone.Library.
func (l *Library) GetLibraryList() ([]*keystone.LibraryDoc, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]*keystone.LibraryDoc, len(l.Docs))
	copy(out, l.Docs)
	return out, nil
}

// GetWatchedDirectories implements keystone.Library.
func (l *Library) GetWatchedDirectories() ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.Infos))
	for _, in := range l.Infos {
		out = append(out, in.Path)
	}
	return out, nil
}

// GetWatchedDirectoryInfos implements keystone.Library.
func (l *Library) GetWatchedDirectoryInfos() ([]keystone.WatchedDir, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]keystone.WatchedDir, len(l.Infos))
	copy(out, l.Infos)
	return out, nil
}

// AddDirectory implements keystone.Library (records the call).
func (l *Library) AddDirectory(dir string, minDurationSec int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.AddCalls = append(l.AddCalls, [2]interface{}{dir, minDurationSec})
	return nil
}

// SetMinDuration implements keystone.Library (records the call).
func (l *Library) SetMinDuration(dir string, minDurationSec int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.SetMinCalls = append(l.SetMinCalls, [2]interface{}{dir, minDurationSec})
	return nil
}

// RemoveDirectory implements keystone.Library (records the call).
func (l *Library) RemoveDirectory(dir string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.RemoveCalls = append(l.RemoveCalls, dir)
	return nil
}

// Readiness implements keystone.Library (issue #43): the stub's docs are not
// in-progress downloads, so nothing is ever a tracked streaming item.
func (l *Library) Readiness(path string) (keystone.InProgressStream, bool) {
	return keystone.InProgressStream{}, false
}

// HideByPath implements keystone.Library (issue #34) - no-op in the stub.
func (l *Library) HideByPath(path string) error { return nil }

// UnhideByPath implements keystone.Library (issue #34) - no-op in the stub.
func (l *Library) UnhideByPath(path string) error { return nil }

// ListHidden implements keystone.Library (issue #34) - the stub hides nothing.
func (l *Library) ListHidden() ([]keystone.HiddenEntry, error) { return nil, nil }

// GetFirstUnwatchedEpisode implements keystone.Library (Watch All resolver) -
// the stub has no series data, so it reports "none found".
func (l *Library) GetFirstUnwatchedEpisode(probe keystone.WatchedProber, normalizedName, season string) (*keystone.LibraryDoc, bool, error) {
	return nil, false, nil
}

// noopReg is the keystone.RegistrationClient no-op: booting a keystone
// server must never POST to the discovery registry in tests.
type noopReg struct{}

// Register implements keystone.RegistrationClient (no-op).
func (noopReg) Register(localIPs []string) error { return nil }

// ProgressStore is a map-backed keystone.ProgressStore stub.
type ProgressStore struct {
	mu   sync.Mutex
	docs map[string]keystone.ProgressDoc
}

// NewProgressStore creates an empty ProgressStore stub.
func NewProgressStore() *ProgressStore {
	return &ProgressStore{docs: map[string]keystone.ProgressDoc{}}
}

// GetFileProgress implements keystone.ProgressStore.
func (p *ProgressStore) GetFileProgress(path string) (progress, duration float64, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	doc, ok := p.docs[path]
	if !ok {
		return 0, 0, nil
	}
	return doc.Progress, doc.Duration, nil
}

// SetFileProgress implements keystone.ProgressStore.
func (p *ProgressStore) SetFileProgress(path string, progress, duration float64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.docs[path] = keystone.ProgressDoc{Path: path, Progress: progress, Duration: duration}
	return nil
}

// GetRecentlyWatched implements keystone.ProgressStore.
func (p *ProgressStore) GetRecentlyWatched() ([]keystone.ProgressDoc, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]keystone.ProgressDoc, 0, len(p.docs))
	for _, d := range p.docs {
		out = append(out, d)
	}
	return out, nil
}

// GetAllWatched implements keystone.ProgressStore (the stub holds every record, so it
// returns the same set as GetRecentlyWatched).
func (p *ProgressStore) GetAllWatched() ([]keystone.ProgressDoc, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]keystone.ProgressDoc, 0, len(p.docs))
	for _, d := range p.docs {
		out = append(out, d)
	}
	return out, nil
}

// Session is a stateful keystone.DesktopSession stub modelling a cast
// session: it records every command call and derives /status state (mediaId,
// isPlaying, position, duration, volume, subtitles) from the model, so a
// real client (appsim.App) can drive a real transport sequence over it
// without a receiver on the network.
type Session struct {
	mu        sync.Mutex
	sessionID string
	mediaID   string
	playing   bool
	position  float64
	duration  float64
	volume    float64
	subs      bool
	next      *keystone.NextEpisode
	nextIn    int

	PairCalls       int
	JoinCalls       int
	LoadCalls       [][2]interface{} // {mediaID, startTime}
	PlayCalls       int
	PauseCalls      int
	StopCalls       int
	SeekCalls       []float64
	VolumeCalls     []float64
	TracksCalls     []bool
	NextCalls       int
	CancelNextCalls int
	EditCalls       int
}

// NewSession creates a Session stub with a session id and 0.5 volume.
func NewSession() *Session {
	return &Session{sessionID: "cast-session-1", volume: 0.5}
}

// SetSessionID replaces the connected cast session id ("" detaches).
func (s *Session) SetSessionID(id string) { s.mu.Lock(); s.sessionID = id; s.mu.Unlock() }

// SetNextEpisode arms the pending auto-advance contract.
func (s *Session) SetNextEpisode(next *keystone.NextEpisode, in int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next, s.nextIn = next, in
}

// SessionID implements keystone.DesktopSession.
func (s *Session) SessionID() string { s.mu.Lock(); defer s.mu.Unlock(); return s.sessionID }

// IsPlaying implements keystone.DesktopSession.
func (s *Session) IsPlaying() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.playing }

// PairWithDevice implements keystone.DesktopSession.
func (s *Session) PairWithDevice(keystoneID, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PairCalls++
	return nil
}

// CancelPairRequest implements keystone.DesktopSession.
func (s *Session) CancelPairRequest(keystoneID string) {}

// JoinSession implements keystone.DesktopSession.
func (s *Session) JoinSession(sessionID, deviceName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.JoinCalls++
	return nil
}

// DiscoverDevices implements keystone.DesktopSession.
func (s *Session) DiscoverDevices() ([]keystone.CastDevice, error) {
	return []keystone.CastDevice{{Name: "Living Room TV", Address: "192.168.1.179:8009", Model: "Google TV Streamer"}}, nil
}

// LoadMedia implements keystone.DesktopSession: loads and starts playing. The
// advanceSeason / quality args are recorded via LoadCalls' first two fields
// only (mediaID, startTime) - the audit asserts the dispatched path.
func (s *Session) LoadMedia(mediaID string, startTime int, advanceSeason string, quality string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LoadCalls = append(s.LoadCalls, [2]interface{}{mediaID, startTime})
	s.mediaID, s.position = mediaID, float64(startTime)
	s.playing = true
	return nil
}

// LoadMediaWithSpecs implements keystone.DesktopSession (refs #47): same as
// LoadMedia, ignoring the client device specs.
func (s *Session) LoadMediaWithSpecs(mediaID string, startTime int, advanceSeason string, quality string, specs keystone.DeviceSpecs) error {
	return s.LoadMedia(mediaID, startTime, advanceSeason, quality)
}

// DeviceSpecs implements keystone.DesktopSession - the stub records none.
func (s *Session) DeviceSpecs() *keystone.DeviceSpecs { return nil }

// TranscodeStatus implements keystone.DesktopSession - the stub never transcodes.
func (s *Session) TranscodeStatus() *keystone.TranscodeStatus { return nil }

// CurrentQuality implements keystone.DesktopSession - the stub plays Original.
func (s *Session) CurrentQuality() string { return "" }

// QualityPresets implements keystone.DesktopSession - the stub offers none.
func (s *Session) QualityPresets() []keystone.QualityPresetInfo { return nil }

// TrackList implements keystone.DesktopSession - the stub exposes no tracks.
func (s *Session) TrackList() (subtitle, audio []keystone.TrackInfo, err error) {
	return nil, nil, nil
}

// SelectSubtitleTrack implements keystone.DesktopSession - no-op in the stub.
func (s *Session) SelectSubtitleTrack(identifier string) error { return nil }

// SelectAudioTrack implements keystone.DesktopSession - no-op in the stub.
func (s *Session) SelectAudioTrack(identifier string) error { return nil }

// SetSubtitleStyle implements keystone.DesktopSession - no-op in the stub.
func (s *Session) SetSubtitleStyle(size, color, position string) error { return nil }

// SetVideoScale implements keystone.DesktopSession - no-op in the stub.
func (s *Session) SetVideoScale(mode string) error { return nil }

// VideoScaleMode implements keystone.DesktopSession - "normal" in the stub.
func (s *Session) VideoScaleMode() string { return "normal" }

// PlayNextNow implements keystone.DesktopSession - no-op in the stub.
func (s *Session) PlayNextNow() {}

// HasDesktopUI implements keystone.DesktopSession: the stub models an attached
// desktop UI so /edit-folders dispatches (the audit asserts EditCalls).
func (s *Session) HasDesktopUI() bool { return true }

// PlaylistList implements keystone.DesktopSession - the stub owns no playlists.
func (s *Session) PlaylistList() ([]keystone.PlaylistSummary, error) { return nil, nil }

// PlaylistDetails implements keystone.DesktopSession - the stub owns no playlists.
func (s *Session) PlaylistDetails(id int64) (*keystone.PlaylistDoc, error) { return nil, nil }

// CreatePlaylist implements keystone.DesktopSession - no-op in the stub.
func (s *Session) CreatePlaylist(name string) (*keystone.PlaylistDoc, error) { return nil, nil }

// UpdatePlaylist implements keystone.DesktopSession - no-op in the stub.
func (s *Session) UpdatePlaylist(id int64, name string, items []keystone.PlaylistItem) error {
	return nil
}

// RemovePlaylist implements keystone.DesktopSession - no-op in the stub.
func (s *Session) RemovePlaylist(id int64) error { return nil }

// SelectPlaylist implements keystone.DesktopSession - no-op in the stub.
func (s *Session) SelectPlaylist(id int64) error { return nil }

// SelectPlaylistItem implements keystone.DesktopSession - no-op in the stub.
func (s *Session) SelectPlaylistItem(itemID string) error { return nil }

// SetPlaylistRepeatMode implements keystone.DesktopSession - no-op in the stub.
func (s *Session) SetPlaylistRepeatMode(mode string) error { return nil }

// PlaylistStatus implements keystone.DesktopSession - the stub has no current playlist.
func (s *Session) PlaylistStatus() *keystone.PlaylistStatus { return nil }

// Play implements keystone.DesktopSession.
func (s *Session) Play() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PlayCalls++
	s.playing = true
	return nil
}

// Pause implements keystone.DesktopSession.
func (s *Session) Pause() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PauseCalls++
	s.playing = false
	return nil
}

// Stop implements keystone.DesktopSession.
func (s *Session) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.StopCalls++
	s.playing = false
	return nil
}

// SeekTo implements keystone.DesktopSession.
func (s *Session) SeekTo(seconds float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.SeekCalls = append(s.SeekCalls, seconds)
	s.position = seconds
	return nil
}

// SetVolume implements keystone.DesktopSession.
func (s *Session) SetVolume(level float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.VolumeCalls = append(s.VolumeCalls, level)
	s.volume = level
	return nil
}

// GetDuration implements keystone.DesktopSession.
func (s *Session) GetDuration() (float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.duration, nil
}

// GetCurrentTime implements keystone.DesktopSession.
func (s *Session) GetCurrentTime() (float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.position, nil
}

// VolumeLevel implements keystone.DesktopSession.
func (s *Session) VolumeLevel() float64             { s.mu.Lock(); defer s.mu.Unlock(); return s.volume }
func (s *Session) SetAudioBoost(gain float64) error { return nil }
func (s *Session) AudioBoostLevel() float64         { return 1 }
func (s *Session) CastDevice() string               { return "" }

// MediaTitle implements keystone.DesktopSession.
func (s *Session) MediaTitle() string { return "" }

// SetSubtitles implements keystone.DesktopSession.
func (s *Session) SetSubtitles(on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.TracksCalls = append(s.TracksCalls, on)
	s.subs = on
	return nil
}

// SubtitlesActive implements keystone.DesktopSession.
func (s *Session) SubtitlesActive() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.subs }

// EditLibraryDirectories implements keystone.DesktopSession.
func (s *Session) EditLibraryDirectories() { s.mu.Lock(); defer s.mu.Unlock(); s.EditCalls++ }

// MediaID implements keystone.DesktopSession.
func (s *Session) MediaID() string { s.mu.Lock(); defer s.mu.Unlock(); return s.mediaID }

// NextEpisode implements keystone.DesktopSession.
func (s *Session) NextEpisode() *keystone.NextEpisode {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next
}

// NextEpisodeIn implements keystone.DesktopSession.
func (s *Session) NextEpisodeIn() int { s.mu.Lock(); defer s.mu.Unlock(); return s.nextIn }

// PlayNext implements keystone.DesktopSession.
func (s *Session) PlayNext() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.NextCalls++
	if s.next != nil {
		s.mediaID, s.position, s.playing = s.next.Path, 0, true
	}
}

// CancelNextEpisode implements keystone.DesktopSession.
func (s *Session) CancelNextEpisode() { s.mu.Lock(); defer s.mu.Unlock(); s.CancelNextCalls++ }

// CastDiagnostic implements keystone.DesktopSession.
func (s *Session) CastDiagnostic() (message, helpURL string) { return "", "" }

// Fixture bundles a booted KeystoneServer with its stubs, so callers can
// set state (library docs, watched dirs, session) and assert side effects
// (recorded mutations, transport calls).
type Fixture struct {
	Server   *keystone.KeystoneServer
	Settings *Settings
	Devices  *DeviceStore
	Library  *Library
	Session  *Session
	Progress *ProgressStore
}

// NewServer boots a KeystoneServer over stub dependencies (noop
// registration - booting never touches the network) and installs the stub
// desktop session so transport commands dispatch immediately. The caller
// owns the lifecycle; the server's background loops stop on Close (tied to
// the test via t.Cleanup).
func NewServer(t testing.TB) *Fixture {
	t.Helper()
	f := &Fixture{
		Settings: NewSettings(),
		Devices:  NewDeviceStore(),
		Library:  NewLibrary(),
		Session:  NewSession(),
		Progress: NewProgressStore(),
	}
	f.Server = keystone.NewWithOptions(f.Settings, f.Devices, f.Library, noopReg{}, keystone.Options{AutoPair: true})
	// ProgressDB is a KeystoneServer field the manager wires in production;
	// the fixture wires the stub so /set-progress and /progress dispatch.
	f.Server.ProgressDB = f.Progress
	f.Server.SetDesktopSession(f.Session)
	t.Cleanup(func() { f.Server.Close() })
	return f
}
