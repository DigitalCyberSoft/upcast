// Package keystone implements the mobile remote API: a set of plain HTTP GET
// endpoints that remote controls use to discover, pair with, and control
// the desktop server, plus cloud registration of the server's local IPs for
// mobile discovery.
//
// The license flow (identity premium APIs) is intentionally excluded by
// directive: /status always reports isPremium:false and the subscriptionId /
// purchaseToken query parameters are accepted but ignored.
package keystone

import (
	"errors"
	"net/http"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/watched"
)

// KeystoneVersion is the API version the server answers with.
const KeystoneVersion = 2

// Settings keys read from the settings store.
const (
	// KeyKeystoneID holds the server's keystone identity
	// ("<uuid>:<uuid>"), generated once on first boot.
	KeyKeystoneID = "KEYSTONE_ID"
	// KeyComputerName holds the user-facing computer name shown in /status.
	KeyComputerName = "COMPUTER_NAME"
	// KeySubtitleDefaultStyles is the shared subtitle size/color/position
	// setting ({size, position, color}) every client converges on (issue
	// #30). Written by /subtitle-style, surfaced in /status as subtitleStyle.
	KeySubtitleDefaultStyles = "SUBTITLE_DEFAULT_STYLES"
	// KeyDownloadsTCCDenied mirrors store.KeyDownloadsTCCDenied (same value
	// string): set when the first-run ~/Downloads watch was denied by macOS
	// TCC, so /status can surface the silent-denial failure mode (issue #7).
	KeyDownloadsTCCDenied = "DOWNLOADS_TCC_DENIED"
)

// Change types in the change journal. MOVED and
// MODIFIED are the issue #38 live-delta additions.
const (
	ChangeTypeCreated          = "CREATED"
	ChangeTypeDeleted          = "DELETED"
	ChangeTypeDeletedDirectory = "DELETED_DIRECTORY"
	ChangeTypeMoved            = "MOVED"
	ChangeTypeModified         = "MODIFIED"
)

// MovedDoc is the journal document for MOVED changes (issue #38): the two
// paths of a rename/move plus the re-scraped doc fields for the new path.
// Clients re-key their doc from OldPath to NewPath and refresh the display
// fields in place.
type MovedDoc struct {
	OldPath      string   `json:"oldPath"`
	NewPath      string   `json:"newPath"`
	Type         string   `json:"type,omitempty"`
	Series       string   `json:"series,omitempty"`
	Season       string   `json:"season,omitempty"`
	Episodes     []string `json:"episodes,omitempty"`
	AirDate      string   `json:"airDate,omitempty"`
	Part         string   `json:"part,omitempty"`
	Title        string   `json:"title,omitempty"`
	Subtitle     string   `json:"subtitle,omitempty"`
	Year         string   `json:"year,omitempty"`
	DateAdded    int64    `json:"dateAdded,omitempty"`
	DateModified int64    `json:"dateModified,omitempty"`
}

// Settings is the minimal settings-store interface the keystone server needs.
// The integration agent (internal/store) wires its implementation; it backs
// the KEYS above with persisted storage.
type Settings interface {
	Get(key string) (string, error)
	// Set stores key=value with a typed value (bool for toggles like
	// UPNP_ENABLED, string for names) - the same contract as the desktop's
	// settingsSet RPC. Invalid keys are rejected by the implementation.
	Set(key string, value interface{}) error
	// IsValidKey reports whether key is in the settings registry (the
	// /set-settings route's write gate - only registry keys are writable).
	IsValidKey(key string) bool
	// GetBool reads a boolean-typed setting (JSON bool). Unknown or
	// non-bool values report false, like the store's typed Get.
	GetBool(key string) (bool, error)
}

// Device is a paired mobile device record in the DeviceDatabase.
type Device struct {
	// KeystoneID of the paired mobile device (unique).
	KeystoneID string
	// TotalChangeCount of library changes waiting for this device.
	TotalChangeCount int64
	// NeedsRefresh requests a full library sync from the device.
	NeedsRefresh bool
	// DateAdded is the unix-ms timestamp of pairing.
	DateAdded int64
}

// Change is a change-journal entry. It is produced when the
// library adds or removes media:
//   - CREATED: Document is a *LibraryDoc (the full library document)
//   - DELETED / DELETED_DIRECTORY: Document is the string path that was removed
type Change struct {
	// ID is the journal record identifier, needed by ClearChanges.
	ID string
	// ChangeType is one of ChangeTypeCreated / ChangeTypeDeleted /
	// ChangeTypeDeletedDirectory.
	ChangeType string
	// DateChanged is the unix-ms timestamp of the change.
	DateChanged int64
	// Document is the *LibraryDoc (CREATED) or string path
	// (DELETED / DELETED_DIRECTORY).
	Document interface{}
}

// LibraryDoc is a library document (movie / show / season / episode / subtitle record). Only the fields the mobile API exposes are
// carried; the integration agent maps its internal documents into this shape.
type LibraryDoc struct {
	Type   string `json:"type,omitempty"`
	Path   string `json:"path,omitempty"`
	Series string `json:"series,omitempty"`
	// NormalizedName is the series key the server resolves next-episode and
	// Watch All against.
	NormalizedName string   `json:"normalizedName,omitempty"`
	Season         string   `json:"season,omitempty"`
	Episodes       []string `json:"episodes,omitempty"`
	AirDate        string   `json:"airDate,omitempty"`
	Part           string   `json:"part,omitempty"`
	Title          string   `json:"title,omitempty"`
	Subtitle       string   `json:"subtitle,omitempty"`
	Year           string   `json:"year,omitempty"`
	DateAdded      int64    `json:"dateAdded,omitempty"`
	DateModified   int64    `json:"dateModified,omitempty"`
	// ShortPath is set on full-sync payloads (== Path).
	ShortPath string `json:"shortPath,omitempty"`
	// ScreenshotBase64 is the media thumbnail as base64 JPEG (the app's
	// library tiles render it).
	ScreenshotBase64 string `json:"screenshotBase64,omitempty"`
	// InProgress/Streamable/Sequential/Readiness/EtaSeconds/FrontierBytes
	// describe an in-progress download surfaced as a streamable item
	// (issue #43). Omitted entirely for normal items, so existing clients
	// are unaffected. The live values (the readiness gate flips over time)
	// are served over /status?mediaId=...; the doc fields are the
	// discovery-time snapshot.
	InProgress    bool    `json:"inProgress,omitempty"`
	Streamable    bool    `json:"streamable,omitempty"`
	Sequential    bool    `json:"sequential,omitempty"`
	Readiness     float64 `json:"readiness,omitempty"`
	EtaSeconds    int64   `json:"etaSeconds,omitempty"`
	FrontierBytes int64   `json:"frontierBytes,omitempty"`
	// EpisodeTitle is the provider-resolved human episode title for show
	// docs (issue #37; absent/"" when unknown - clients fall back to the
	// parsed title or "Episode NN").
	EpisodeTitle string `json:"episodeTitle,omitempty"`
	// Confidence ranks how the doc's title fields were produced
	// (HIGH/MEDIUM/LOW, issue #37; absent on pre-enrichment docs).
	Confidence string `json:"confidence,omitempty"`
	// Description is the provider plot overview/synopsis (issue #99; absent/""
	// for the offline parse - the detail view renders nothing when empty).
	Description string `json:"description,omitempty"`
	// IMDbID is the resolved IMDb id (ttNNNNN) from the provider ids map
	// (Cinemeta path), surfaced so clients can key an external rating/cert
	// lookup. Absent/"" when unresolved.
	IMDbID string `json:"imdbId,omitempty"`
	// Broken is set when the file holds no video where it should: "empty" (it
	// starts with zeros, nothing can open it) or "incomplete" (a run of zeros
	// part way: the download was never finished). Absent for a healthy file.
	Broken string `json:"broken,omitempty"`
	// Size is the file's size in bytes. The TV app merges the libraries of every
	// Upcast server it finds, and a title is the same file on two servers when its
	// basename and size both match. Filled by /mock-receiver/library only.
	Size int64 `json:"size,omitempty"`
}

// InProgressStream is the live in-progress streaming snapshot for one item
// (issue #43), served from /status?mediaId=<path>: the PWA polls it to drive
// the readiness UI (buffered %, download rate, ETA, gated Play) without
// spamming the change journal as the frontier grows.
type InProgressStream struct {
	InProgress    bool    `json:"inProgress"`
	Streamable    bool    `json:"streamable"`
	Sequential    bool    `json:"sequential"`
	Readiness     float64 `json:"readiness"`
	EtaSeconds    int64   `json:"etaSeconds"`
	FrontierBytes int64   `json:"frontierBytes"`
	Size          int64   `json:"size"`
	RateBps       float64 `json:"rateBps"`
}

// ScanProgress mirrors the library scanner's scanProgress object.
type ScanProgress struct {
	TotalMediaFiles  int64 `json:"totalMediaFiles"`
	TotalFiles       int64 `json:"totalFiles"`
	TotalDirectories int64 `json:"totalDirectories"`
	ScanTime         int64 `json:"scanTime"` // ms since the current scan started
}

// DeviceStore is the paired-devices interface the keystone API needs;
// internal/store implements it.
type DeviceStore interface {
	// AddDevice inserts a new paired device; the new record
	// starts with totalChangeCount 0, needsRefresh true and dateAdded now.
	AddDevice(keystoneID string) error
	// RemoveDevice removes the device and all its journal entries.
	RemoveDevice(keystoneID string) error
	// GetDevice returns the device or nil (no error) when not paired.
	GetDevice(keystoneID string) (*Device, error)
	// GetDeviceChangeCount counts the device's journal entries.
	GetDeviceChangeCount(keystoneID string) (int64, error)
	// GetDeviceChanges lists the device's journal entries in
	// dateChanged-ascending order.
	GetDeviceChanges(keystoneID string) ([]*Change, error)
	// ClearChanges removes the given journal entries after an incremental sync.
	ClearChanges(changes []*Change) error
	// SetDeviceNeedsRefresh updates the device's needsRefresh flag.
	SetDeviceNeedsRefresh(keystoneID string, needsRefresh bool) error
	// SetDeviceTotalChangeCount updates the device's totalChangeCount.
	SetDeviceTotalChangeCount(keystoneID string, count int64) error
	// SubscribeChanges returns a channel notified whenever the device's
	// journal gains entries, plus an unsubscribe func (issue #38: the
	// /events SSE stream's push source).
	SubscribeChanges(keystoneID string) (<-chan struct{}, func())
}

// Library is the media-library interface the keystone API needs. internal/library implements it.
type Library interface {
	// IsScanning reports whether a scan is in progress (library BUSY state).
	IsScanning() bool
	// ScanProgress returns the scanner progress counters.
	ScanProgress() ScanProgress
	// LastSyncDate is the unix-ms timestamp of the last completed sync.
	LastSyncDate() int64
	// ScanByPriority triggers a library scan.
	ScanByPriority()
	// WatcherStats reports live folder-watch health (watched count, cap, and whether
	// the cap or the OS inotify limit was hit) - surfaced in the receiver Settings.
	WatcherStats() WatcherStats
	// GetLibraryList returns the full library document list.
	GetLibraryList() ([]*LibraryDoc, error)
	// Readiness returns the live in-progress streaming snapshot for a path
	// (issue #43), ok=false when the path is not a tracked in-progress item.
	Readiness(path string) (InProgressStream, bool)
	// GetWatchedDirectories lists the watched library roots (the desktop
	// UI's Settings → Library screen).
	GetWatchedDirectories() ([]string, error)
	// GetWatchedDirectoryInfos lists the watched roots with their per-root
	// minimum video duration (seconds) - the folder list the clients render
	// with an editable "minimum length".
	GetWatchedDirectoryInfos() ([]WatchedDir, error)
	// AddDirectory watches a directory (the desktop UI's folder picker).
	// minDurationSec is the per-root minimum video duration in seconds
	// (0 = no minimum); a negative value means "unspecified", leaving the
	// store default (15 min) in effect.
	AddDirectory(dir string, minDurationSec int) error
	// SetMinDuration updates a watched root's minimum video duration (seconds,
	// 0 = no minimum) without a remove/re-add.
	SetMinDuration(dir string, minDurationSec int) error
	// RemoveDirectory unwatches a directory.
	RemoveDirectory(dir string) error
	// HideByPath durably hides a file (issue 34): the hide list is upserted,
	// the live library doc is removed, and a DELETED journal entry is emitted
	// so already-synced devices drop it on their next incremental sync.
	HideByPath(path string) error
	// UnhideByPath clears the hide entry and re-imports the file when it still
	// exists and still passes the import filter (CREATED journal entry).
	UnhideByPath(path string) error
	// ListHidden returns the durable hide-list entries (newest first) - the
	// Hidden-items view's data.
	ListHidden() ([]HiddenEntry, error)
	// GetFirstUnwatchedEpisode returns the first episode of the series
	// (matched by normalizedName) that is not "basically finished", in series
	// order (season then episode number, numeric); season optionally scopes to
	// one season. All watched (or none watched) restarts from the first
	// episode. The probe must be the FULL progress store - the 5-row
	// recent-watched list is never a valid substitute (Watch All would
	// silently restart at episode 1 for any series longer than that window).
	GetFirstUnwatchedEpisode(probe WatchedProber, normalizedName, season string) (*LibraryDoc, bool, error)
}

// WatchedProber reports the persisted playback position for one media path.
// The progress database implements it; the shape is shared with
// the store's Watch All resolver.
type WatchedProber interface {
	GetFileProgress(path string) (progress, duration float64, err error)
}

// WatchedDir is a watched library root with its minimum video duration
// (seconds) - the shape the folder list is rendered from.
type WatchedDir struct {
	Path        string `json:"path"`
	MinDuration int    `json:"minDuration"`
}

// WatcherStats is the live folder-watch health shown in the receiver Settings: how many
// folders are watched, the cap, and whether the cap or the OS inotify limit was hit
// (either means new downloads in unwatched folders are not seen in real time).
type WatcherStats struct {
	Watched    int  `json:"watched"`
	Cap        int  `json:"cap"`
	CapHit     bool `json:"capHit"`
	OSLimitHit bool `json:"osLimitHit"`
}

// DeviceSpecs is the client-reported device+network capability snapshot
// (the requirement comment on refs #47): screen size + pixel density,
// network type/effectiveType/saveData, and optional explicit
// max-bitrate/quality preferences. It is carried on /load-media and echoed
// on /status. Milestone 1 transports and surfaces it; the resolution/
// bitrate ladder policy that consumes it (down-res on cellular, ABR) is
// tracked separately (#48/#49) - never worse than today.
type DeviceSpecs struct {
	// Resolution is the screen size as "WxH" ("" when unreported).
	Resolution string `json:"resolution,omitempty"`
	// DPR is window.devicePixelRatio as a string ("" when unreported).
	DPR string `json:"dpr,omitempty"`
	// NetType is navigator.connection.type ("wifi", "cellular", ...).
	NetType string `json:"netType,omitempty"`
	// EffectiveType is navigator.connection.effectiveType ("4g", ...).
	EffectiveType string `json:"effectiveType,omitempty"`
	// SaveData is navigator.connection.saveData (user data-saver mode).
	SaveData bool `json:"saveData,omitempty"`
	// MaxBitrate is an explicit kbps cap the client asked for (0 = none).
	MaxBitrate int `json:"maxBitrate,omitempty"`
	// QualityPref is an optional quality-preset identifier ("" = auto).
	QualityPref string `json:"qualityPref,omitempty"`
}

// TranscodeStatus is the server's transcode state for the loaded media
// (refs #47): the factory Decision plus the host's encoder capability,
// surfaced additively on /status as "transcode". Direct=false with
// HLSRequiredTypes set means the pipeline transcodes or remuxes for the
// current target.
type TranscodeStatus struct {
	Direct           bool     `json:"direct"`
	HLS              bool     `json:"hls"`
	TranscodeVideo   bool     `json:"transcodeVideo"`
	TranscodeAudio   bool     `json:"transcodeAudio"`
	Remux            bool     `json:"remux"`
	HLSRequiredTypes []string `json:"hlsRequiredTypes,omitempty"`
	SourceCodec      string   `json:"sourceCodec,omitempty"`
	SourceContainer  string   `json:"sourceContainer,omitempty"`
	// Encoder is what the pipeline actually emits today (libx264 - the
	// hardware-encode args are a deferred milestone). EncoderTier is the
	// tier of that encoder. HardwareEncoder/HardwareTier record what the
	// host CAN do (the capability record) when it differs from Encoder.
	Encoder            string `json:"encoder,omitempty"`
	EncoderTier        string `json:"encoderTier,omitempty"`
	HardwareEncoder    string `json:"hardwareEncoder,omitempty"`
	HardwareTier       string `json:"hardwareTier,omitempty"`
	TranscodeAvailable bool   `json:"transcodeAvailable"`
	// Message is a human string for the UI badge, e.g.
	// "Transcoding - H.265→H.264 (libx264)".
	Message string `json:"message,omitempty"`
}

// HiddenEntry is one durable hide-list record (issue 34): the absolute path
// (primary key) plus a lightweight basename+size signature so a
// moved/renamed identical file stays hidden without a full content hash.
type HiddenEntry struct {
	Path       string `json:"path"`
	Basename   string `json:"basename,omitempty"`
	Size       int64  `json:"size,omitempty"`
	DateHidden int64  `json:"dateHidden,omitempty"`
}

// CastDevice describes one discoverable cast receiver (the PWA's TV picker).
type CastDevice struct {
	Name    string `json:"name"`
	Address string `json:"address"` // "ip:port"
	Model   string `json:"model,omitempty"`
}

// TrackInfo is one entry of the /track-list payload - a subtitle or audio
// track of the loaded media with its selection and switchability state.
// Index is the entry's position within its /track-list array (clients may
// pass it as ?index= instead of the identifier). Codec is the track's
// container format/codec ("subrip", "aac", ...); Title is a human label
// (subtitle descriptions; empty for audio tracks, which are labelled by
// language/codec).
type TrackInfo struct {
	Index      int    `json:"index"`
	Identifier string `json:"identifier"`
	Language   string `json:"language,omitempty"`
	Codec      string `json:"codec,omitempty"`
	Title      string `json:"title,omitempty"`
	Supported  bool   `json:"supported"`
	Selected   bool   `json:"selected"`
}

// NextEpisode is the pending series auto-advance episode reflected in /status
// (the client shows its art + title with a live countdown and a play/veto
// choice). Art is a base64 JPEG (same shape as library screenshotBase64), or
// "" when none is cached.
type NextEpisode struct {
	Path  string `json:"path"`
	Title string `json:"title"`
	Art   string `json:"art"`
}

// QualityPresetInfo is one selectable playback quality advertised on /status
// (contract qualityPresets): the identifier the client echoes back to
// /load-media?quality=<id>, the display name, and the marker fields. Only
// presets that fit the loaded media's source dimensions are listed (the
// loader's PresetsFor output), so a client never offers an impossible quality
// - there is no "1080p" because the preset table tops out at 720p.
type QualityPresetInfo struct {
	Identifier      string `json:"id"`
	LocalizableName string `json:"localizableName"`
	Original        bool   `json:"original,omitempty"`
	Recommended     bool   `json:"recommended,omitempty"`
	Selected        bool   `json:"selected,omitempty"`
}

// PlaylistSummary is one row of the /playlists list: [{id, name}]. The
// playlists are a server-owned model shared by every client over
// the socket RPC and these HTTP endpoints - one controller, two transports.
type PlaylistSummary struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// PlaylistItem is one entry in a playlist's items array (items are {id, path, title}; `exists` is stamped by the server via os.Stat on the item path). Clients must treat exists:false items as unplayable (grey them
// out) rather than casting a dead path.
type PlaylistItem struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Title  string `json:"title"`
	Exists bool   `json:"exists"`
}

// PlaylistDoc is the full /playlists/get payload: the playlist document plus
// the controller's selection + repeat mode. SelectedID is always
// present - "" when nothing is selected (e.g. the selected item was removed),
// so clients never try to play a gone item.
type PlaylistDoc struct {
	ID         int64          `json:"id"`
	Name       string         `json:"name"`
	Items      []PlaylistItem `json:"items"`
	SelectedID string         `json:"selectedId"`
	RepeatMode string         `json:"repeatMode"`
}

// PlaylistStatus is the lightweight playlist block /status carries (active
// playlist id + name, selected item id, repeat mode) so the 2s status poll
// surfaces cross-client playlist changes without a websocket or extra
// requests; the full list/detail is fetched on demand via /playlists*.
type PlaylistStatus struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	SelectedID string `json:"selectedId"`
	RepeatMode string `json:"repeatMode"`
}

// DesktopSession is the desktop session the keystone API drives. The integration agent
// (internal/session) implements it. Command methods are synchronous: they must
// block until the operation completes (or fail fast) and return an error on
// failure.
type DesktopSession interface {
	// SessionID returns the id of the currently connected cast session, or ""
	// when none.
	SessionID() string
	// IsPlaying reports whether media is playing on the cast session.
	IsPlaying() bool
	// PairWithDevice asks the desktop user to approve pairing with the mobile
	// device; returns an error
	// when the user declines or the request fails.
	PairWithDevice(keystoneID, name string) error
	// CancelPairRequest cancels a pending pair request for the device.
	CancelPairRequest(keystoneID string)
	// JoinSession joins the active cast session with the given id. deviceName
	// optionally names a specific receiver (the device picker); empty keeps
	// the configured default.
	JoinSession(sessionID, deviceName string) error
	// DiscoverDevices lists the cast receivers found on the LAN (the device
	// picker).
	DiscoverDevices() ([]CastDevice, error)
	// seconds, at the quality preset identified by quality ("" = no preset /
	// Original - current behavior), optionally scoping auto-advance to one
	// season via advanceSeason ("" = unbounded). quality is an identifier from
	// /status.qualityPresets; the server owns the preset table and rejects
	// unknown identifiers.
	LoadMedia(mediaID string, startTime int, advanceSeason string, quality string) error
	// LoadMediaWithSpecs is LoadMedia plus the client's device specs carried
	// on /load-media (refs #47: screen resolution/DPR, network type,
	// saveData, max-bitrate/quality preference). The server records them
	// (DeviceSpecs) and the transcode decision (TranscodeStatus). advanceSeason
	// scopes the playback chain to one season exactly like LoadMedia; quality
	// is the applied preset identifier (see LoadMedia).
	LoadMediaWithSpecs(mediaID string, startTime int, advanceSeason string, quality string, specs DeviceSpecs) error
	// DeviceSpecs returns the specs carried on the last /load-media, or nil
	// when none were sent (additive on /status as "deviceSpecs").
	DeviceSpecs() *DeviceSpecs
	// TranscodeStatus returns the transcode state of the loaded media, or
	// nil when nothing is loaded (additive on /status as "transcode").
	TranscodeStatus() *TranscodeStatus
	// Play resumes playback of the current media.
	Play() error
	// Pause pauses playback of the current media.
	Pause() error
	// SeekTo seeks the current media to seconds.
	SeekTo(seconds float64) error
	// SetVolume sets the receiver volume level in [0.0, 1.0].
	SetVolume(level float64) error

	// SetAudioBoost sets the cast transcode's audio loudness multiplier (1..2,
	// 1 = off) and applies it to the live cast by restarting the transcode.
	// Returns an error when the current source cannot apply gain (a direct or
	// passthrough cast); the preference is still remembered for the next load.
	SetAudioBoost(gain float64) error

	// AudioBoostLevel returns the current audio boost multiplier (1 = off).
	AudioBoostLevel() float64

	// CastDevice returns the friendly name of the receiver the active session is
	// casting to, or "" when there is no session. Lets a freshly opened client
	// adopt the device and fully join the live cast.
	CastDevice() string
	// Stop stops the current media (the receiver app stays running).
	Stop() error
	// GetDuration returns the loaded media's duration in seconds (0 when no
	// media is loaded).
	GetDuration() (float64, error)
	// GetCurrentTime returns the current playback position in seconds.
	GetCurrentTime() (float64, error)
	// VolumeLevel returns the receiver volume level in [0.0, 1.0].
	VolumeLevel() float64
	// MediaTitle returns the loaded media's title ("" when none).
	MediaTitle() string
	// SetSubtitles toggles the subtitle track on the live media session
	// (EDIT_TRACKS_INFO - the PWA's CC button; compat shim over
	// SelectSubtitleTrack).
	SetSubtitles(on bool) error
	// TrackList returns the loaded media's subtitle and audio tracks for the
	// keystone /track-list endpoint (nil slices when no media is loaded).
	TrackList() (subtitle, audio []TrackInfo, err error)
	// SelectSubtitleTrack selects a subtitle track by identifier ("" or
	// "off" disables; contract /select-subtitle).
	SelectSubtitleTrack(identifier string) error
	// SelectAudioTrack switches the loaded media's audio track by identifier
	// (contract /select-audio). Direct (non-transcoding) sources answer
	// ErrAudioTrackSwitch - never a silent no-op.
	SelectAudioTrack(identifier string) error
	// SubtitlesActive reports whether the loaded media's subtitle track is
	// active.
	SubtitlesActive() bool
	// EditLibraryDirectories opens the library-directories editor on the
	// desktop.
	EditLibraryDirectories()
	// HasDesktopUI reports whether a live desktop UI session is attached
	// that can receive desktop-only commands - false for the headless
	// (server-as-desktop) session the standalone server installs at boot and
	// for a session whose UI disconnected (the cast/keystone state survives
	// the disconnect, but no UI is left to open dialogs). The server
	// publishes this on /status so the PWA can hide desktop-only
	// affordances (the "edit folders on the server" button → /edit-folders).
	HasDesktopUI() bool
	// MediaID returns the path/id of the currently playing media, or "" when
	// none - the authoritative current path clients key resume/progress/next
	// off of (contract /status mediaId).
	MediaID() string
	// NextEpisode returns the pending series auto-advance episode, or nil when
	// none is armed (contract /status nextEpisode).
	NextEpisode() *NextEpisode
	// NextEpisodeIn returns whole seconds remaining until the server
	// auto-advances, or 0 when not counting down (contract /status
	// nextEpisodeIn).
	NextEpisodeIn() int
	// CurrentQuality returns the identifier of the quality preset currently
	// applied to the loaded media, or "" when none (Original) - contract
	// /status quality.
	CurrentQuality() string
	// QualityPresets returns the quality presets that fit the loaded media,
	// marked recommended/selected (contract /status qualityPresets); empty
	// when nothing is loaded.
	QualityPresets() []QualityPresetInfo
	// PlayNext loads the pending next episode immediately (contract
	// /play-next).
	PlayNext()
	// CancelNextEpisode stops the pending auto-advance countdown, keeping
	// nextEpisode populated for a manual play (contract /cancel-next-episode).
	CancelNextEpisode()
	// CastDiagnostic returns a non-empty (message, helpURL) when the last cast
	// LOAD could not be reached by the TV - the reachability watchdog fired,
	// almost always an inbound firewall / macOS Local Network block; ("", "")
	// when healthy. Surfaced additively on /status as castDiagnostic /
	// castDiagnosticUrl.
	CastDiagnostic() (message, helpURL string)
	// SetSubtitleStyle writes the shared subtitle default style (contract
	// /subtitle-style): any subset of size/color/position, empty = unchanged.
	// Persists SUBTITLE_DEFAULT_STYLES - the same key the settings-sync
	// channel broadcasts - so every client and the live cast session
	// converge on the new style (issue #30).
	SetSubtitleStyle(size, color, position string) error
	// SetVideoScale sets the cast receiver's aspect-ratio / zoom preset
	// ("normal"/"zoom"/"stretch") on the live session (contract /video-zoom).
	// Custom-receiver only; a no-op on the default receiver. The preset is
	// remembered and re-applied after each LOAD.
	SetVideoScale(mode string) error
	// VideoScaleMode is the receiver's current aspect-ratio / zoom preset
	// ("normal" when unset), surfaced on /status as videoScale so clients
	// reflect it without drift.
	VideoScaleMode() string
	// PlayNextNow advances to the next episode immediately (contract
	// /next-now): confirms a pending auto-advance, else computes the next
	// episode from the current path and loads it. The receiver-patch next
	// control calls this.
	PlayNextNow()
	// PlaylistList returns the server's playlists as [{id, name}] - the
	// server-owned playlist model every client shares. These
	// methods are the HTTP transport over the SAME controller the socket RPCs
	// (createPlaylist / updatePlaylist / …) drive, so both transports mutate
	// one model.
	PlaylistList() ([]PlaylistSummary, error)
	// PlaylistDetails returns the full playlist document (items with
	// server-stamped `exists`) plus the current selection + repeat mode, or an
	// error when the playlist does not exist.
	PlaylistDetails(id int64) (*PlaylistDoc, error)
	// CreatePlaylist creates a playlist with the given name and makes it the
	// current one.
	CreatePlaylist(name string) (*PlaylistDoc, error)
	// UpdatePlaylist replaces a playlist's name and/or items (rename + add +
	// remove-item + reorder in one - the store has no separate reorder
	// primitive; the client owns item order). Whole-document $set behind the
	// scenes: last-writer-wins, matching the socket behavior.
	UpdatePlaylist(id int64, name string, items []PlaylistItem) error
	// RemovePlaylist removes a playlist by id (a fresh "Playlist #1" is
	// auto-created when none remain).
	RemovePlaylist(id int64) error
	// SelectPlaylist loads a playlist as the current one. Errors when the id does not exist.
	SelectPlaylist(id int64) error
	// SelectPlaylistItem sets the selected item id within the current playlist
	// - the "play from here" anchor: the client /load-media's the item, then
	// next/prev walk the server-owned selection. "" clears the selection.
	SelectPlaylistItem(itemID string) error
	// SetPlaylistRepeatMode sets the repeat mode ("off" | "on" | "one").
	SetPlaylistRepeatMode(mode string) error
	// PlaylistStatus returns the active-playlist snapshot for /status, or nil
	// when the controller has no current playlist (contract /status playlist,
	// omitted when nil).
	PlaylistStatus() *PlaylistStatus
}

// FinishedWindowSeconds is the "basically finished" window: any saved
// position inside the last 30s of a title is treated as finished. The
// session writer zeroes those positions (so a near-finished title doesn't
// resume at the tail) and the PWA's Continue-watching / resume logic
// applies the same rule - it reads this constant from /status.finishedWindow
// rather than re-hardcoding it, so client and server can never drift apart
// (issue #12 close-out).
const FinishedWindowSeconds = watched.TailSeconds

// FinishedFraction is the other half of the shared watched rule (watched.Finished): a title this
// far in counts as watched, its credits. /status.finishedFraction carries it to the clients.
const FinishedFraction = watched.Fraction

// ProgressDoc is a playback-progress record: how far a media
// path was watched, when.
type ProgressDoc struct {
	Path        string  `json:"path"`
	Progress    float64 `json:"progress"`
	Duration    float64 `json:"duration"`
	LastWatched int64   `json:"lastWatched"`
}

// ProgressStore is the playback-progress database the mobile
// API reads and writes - the cross-device watched/resume store: the PWA
// saves positions here (not just localStorage) so resume follows the user
// across devices. The integration agent (internal/store) implements it.
type ProgressStore interface {
	// GetFileProgress returns (progress, duration); both 0 on a miss.
	GetFileProgress(path string) (progress, duration float64, err error)
	// SetFileProgress upserts {path, progress, duration, lastWatched: now}.
	SetFileProgress(path string, progress, duration float64) error
	// GetRecentlyWatched returns the most recently watched records (the
	// PWA's "Continue watching" section).
	GetRecentlyWatched() ([]ProgressDoc, error)
	// GetAllWatched returns ALL watched records (not just the recent cap), so a
	// client can stamp finished/progress ticks across the whole library grid in ONE
	// request instead of a per-tile /progress storm. Bounded to a sane maximum.
	GetAllWatched() ([]ProgressDoc, error)
}

// Authorization-key scopes (issue #39). Keys are opaque tokens stored
// hashed server-side; each carries the scopes below. The tier gate (authz.go)
// requires manage-folders for mutating routes and admin for key management.
// read/control are the cap remote callers have WITHOUT a key - a key only
// ever elevates (the plan keeps the remote cap at read/control).
const (
	ScopeRead          = "read"
	ScopeControl       = "control"
	ScopeManageFolders = "manage-folders"
	ScopeAdmin         = "admin"
)

// AuthKey is one authorization key as the keystone API sees it (issue #39).
// The plaintext token is never stored or exposed here - TokenHash is the
// SHA-256 of the token, and the management surface only ever returns the
// metadata.
type AuthKey struct {
	KeyID       string   `json:"keyId"`
	Label       string   `json:"label"`
	KeystoneID  string   `json:"keystoneId,omitempty"`
	Platform    string   `json:"platform,omitempty"`
	DeviceID    string   `json:"deviceId,omitempty"`
	Scopes      []string `json:"scopes"`
	DateAdded   int64    `json:"pairedAt"`              // unix-ms
	DateExpires int64    `json:"dateExpires,omitempty"` // unix-ms, 0 = never
	LastUsed    int64    `json:"lastSeen,omitempty"`    // unix-ms
	Revoked     bool     `json:"revoked"`
}

// AuthStore is the authorization-key store the keystone gate needs
// (issue #39). The integration agent (internal/store) implements it.
type AuthStore interface {
	// Issue generates a fresh opaque token, stores only its hash, and returns
	// the plaintext token - shown to the caller exactly once - plus the new
	// record's metadata. ttl <= 0 means no expiry.
	Issue(label, keystoneID, platform, deviceID string, scopes []string, ttl time.Duration) (plaintext string, key AuthKey, err error)
	// List returns every key record (metadata only, never the plaintext).
	List() ([]AuthKey, error)
	// LookupByToken resolves a presented plaintext token to its record, or
	// nil when no key matches. Revocation/expiry are checked by the gate.
	LookupByToken(plaintext string) (*AuthKey, error)
	// GetByID returns the record for a keyId (the management handle), or nil.
	GetByID(keyID string) (*AuthKey, error)
	// Revoke marks a key revoked - it loses its privilege on the next
	// request (the gate's acceptance criterion).
	Revoke(keyID string) error
	// Rotate mints a fresh token for an existing record; the plaintext is
	// returned once.
	Rotate(keyID string) (plaintext string, err error)
	// Touch records a successful presentation (throttled store-side).
	Touch(keyID string) error
	// ByKeystoneID lists the keys bound to one paired device identity.
	ByKeystoneID(keystoneID string) ([]AuthKey, error)
}

// RegistrationClient posts the server's local IPs to the discovery registry.
// The default, noRegistry, reports to nobody.
type RegistrationClient interface {
	Register(localIPs []string) error
}

// --- WebRTC (issue #49 milestone 1) ------------------------------------------

// WebRTC route errors, mapped to HTTP statuses by the handlers.
var (
	// ErrRTCNotEnabled is returned by the /rtc/* handlers when WebRTC is
	// disabled (the default) - mapped to 404 so the surface is invisible.
	ErrRTCNotEnabled = errors.New("web rtc is not enabled")
	// ErrUnauthorized is returned when the caller's pubkey is not on the
	// authorized allow-list - mapped to 403 BEFORE any PeerConnection is
	// allocated (the DoS gate).
	ErrUnauthorized = errors.New("caller not authorized")
	// ErrInvalidOffer is returned for a malformed offer - mapped to 400.
	ErrInvalidOffer = errors.New("invalid offer")
)

// RTC is the WebRTC peer surface behind the /rtc/* keystone routes. It is
// nil when WebRTC is disabled (default): the routes then answer 404.
// Implemented by internal/rtc.Server; classified as a T1 stream/control
// capability in the #41 tier table (the #39 elevated-key check for remote
// callers lands with the tier middleware).
type RTC interface {
	// RTCConfig returns the ICE/TURN/relay config clients negotiate with.
	RTCConfig() RTCConfigResponse
	// RTCOffer verifies the caller (authorized-pubkey allow-list) BEFORE any
	// PeerConnection is allocated, then answers the offer. ErrUnauthorized
	// means the caller is not on the allow-list; ErrRTCNotEnabled means the
	// surface is off.
	RTCOffer(req *RTCOfferRequest) (*RTCOfferResponse, error)
	// RTCCandidate applies a trickled ICE candidate to the pending peer.
	// Non-trickle clients (see internal/rtc) send none; the route
	// exists for the HTTP path's fallback.
	RTCCandidate(peerID string, gen uint32, candidate string) error
	// Authorize adds a device pubkey/token to the WebRTC allow-list - the sole
	// gate for remote peers. It is the production caller the allow-list needs
	// (issue #49 milestone 1 shipped Authorize/Revoke with no caller). Revoke
	// removes a device (sticky). AuthorizedDevices lists the current entries.
	// These back the manage-gated /rtc/authorize endpoint.
	Authorize(pubkey, name string) error
	Revoke(pubkey string) error
	AuthorizedDevices() []RTCAuthorizedDevice
}

// RTCAuthorizedDevice is one entry of the WebRTC allow-list surfaced to the
// management UI (the pubkey/token, an optional label, when it was added, and
// whether it has been revoked).
type RTCAuthorizedDevice struct {
	Pubkey  string `json:"pubkey"`
	Name    string `json:"name,omitempty"`
	AddedAt int64  `json:"addedAt"`
	Revoked bool   `json:"revoked,omitempty"`
}

// RTCConfigResponse is the /rtc/config payload: the ICE server list clients
// pass to RTCPeerConnection plus the exposure/relay state (the "ICE policy
// as the exposure dial" - empty iceServers means LAN-only).
type RTCConfigResponse struct {
	Enabled  bool        `json:"enabled"`
	ICE      []ICEServer `json:"iceServers"`
	Relays   []string    `json:"relays"`
	Exposure string      `json:"exposure"` // "lan-only" | "stun" | "turn"
	Npub     string      `json:"npub"`     // server identity (the #50 QR payload's npub)
	// LocalClient is set per-request by the /rtc/config handler: true when the
	// caller is on the same network as the server (loopback / private LAN /
	// Tailscale), where direct LAN streaming already works, so the PWA hides the
	// "Stream to this phone (remote)" WebRTC option. A public (remote) caller
	// gets false and keeps the option.
	LocalClient bool `json:"localClient"`
}

// ICEServer is a pion/webrtc RTCIceServer shape (URLs + optional TURN creds).
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// RTCOfferRequest is the POST /rtc/offer payload. The phone is always the
// initiator (deterministic-initiator rule fixed by role: phone offers,
// server answers - eduke32 peer.ts:236). Gen+Ufrag are the stale-offer guard:
// an answer is only accepted when it pairs the offer's ICE ufrag (relays
// redeliver stale signaling for minutes).
type RTCOfferRequest struct {
	SDP      string `json:"sdp"`
	Npub     string `json:"npub"`     // caller's authorized pubkey (bech32)
	DeviceID string `json:"deviceId"` // caller's signaling address
	Gen      uint32 `json:"gen"`      // caller's offer generation
	Ufrag    string `json:"ufrag"`    // caller's ICE ufrag (from the offer SDP)
	// MediaID names the library file to stream (issue #49 milestone 2): when it
	// resolves to a streamable path the answer carries H.264 video + Opus audio
	// tracks; empty (or unresolvable) ⇒ a control-only peer (M1 behavior).
	MediaID string `json:"mediaId"`
	// StartTime is the initial playback position in seconds (resume point); the
	// ffmpeg encode starts there (-ss). Further repositioning rides the control
	// data channel as a "seek" message.
	StartTime float64 `json:"startTime"`
}

// RTCOfferResponse is the answer SDP plus the answer's gen/ufrag so the
// caller can pair it to its own offer generation.
type RTCOfferResponse struct {
	SDP   string `json:"sdp"`
	Gen   uint32 `json:"gen"`
	Ufrag string `json:"ufrag"`
}

// queueTimeout returns the pending-request timeout.
func (ks *KeystoneServer) queueTimeout() time.Duration {
	if ks.QueueTimeout <= 0 {
		return 10 * time.Second
	}
	return ks.QueueTimeout
}

// TorrentController is the download-manager surface the /torrents API needs
// (issue #42, epic milestone 1). The integration agent (internal/session)
// wires the build-tagged torrent engine (internal/torrent) or leaves the
// KeystoneServer field nil when the feature is disabled - nil unmounts the
// routes, so the default build exposes nothing.
type TorrentController interface {
	// AddMagnet adds a "magnet:?..." URI.
	AddMagnet(magnet string) (TorrentDoc, error)
	// AddTorrentFile adds an uploaded .torrent (bencoded metainfo).
	AddTorrentFile(fileName string, data []byte) (TorrentDoc, error)
	// List snapshots the managed items (state/progress/rate/eta/streamable).
	List() []TorrentDoc
	// Remove drops an item; deleteData also removes its data files.
	Remove(id string, deleteData bool) error
	// ServeMedia serves an item's data with Range support, blocking on
	// pieces and capped to the safe frontier while not streamable. The
	// media route is deliberately not loopback-gated (the cast device
	// pulls over the LAN); only the mutating routes are.
	ServeMedia(w http.ResponseWriter, r *http.Request, id string)
}

// TorrentDoc is one managed torrent's per-item state. Exposed additively in
// /status (torrents[]) and in /torrents; every field is omitempty except
// state/progress/streamable so existing clients are unaffected - the same
// additive discipline as the castDiagnostic fields.
type TorrentDoc struct {
	ID         string  `json:"id"`
	InfoHash   string  `json:"infoHash,omitempty"`
	Name       string  `json:"name,omitempty"`
	State      string  `json:"state"` // queued | downloading | ready | complete
	SizeBytes  int64   `json:"sizeBytes,omitempty"`
	Progress   float64 `json:"progress"` // 0-100
	RateBps    float64 `json:"rateBps,omitempty"`
	ETASeconds float64 `json:"etaSeconds,omitempty"`
	// ETACompleteSeconds is the time to finish the whole download.
	ETACompleteSeconds float64 `json:"etaCompleteSeconds,omitempty"`
	Readiness          float64 `json:"readiness,omitempty"` // 0-100 toward streamable
	Streamable         bool    `json:"streamable"`
	Error              string  `json:"error,omitempty"`
}
