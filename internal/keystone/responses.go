package keystone

// Wire response shapes for the mobile API. A field that is not known is left out
// of the JSON, not sent as null or zero: clients test for its presence.

// basicResponse covers the simple {success, reason?, keystoneId?,
// keystoneVersion?} payloads of /pair, /cancel-pair, /unpair, /join-session,
// /load-media, /rescan, /edit-folders and the invalid-params answers.
type basicResponse struct {
	Success         bool   `json:"success"`
	Reason          string `json:"reason,omitempty"`
	KeystoneID      string `json:"keystoneId,omitempty"`
	KeystoneVersion int    `json:"keystoneVersion,omitempty"`
}

// statusResponse is the /status payload. IsScanning/IsPlaying/IsPremium are
// real booleans and always present; name, scanProgress, sessionId,
// currentTime, duration, volume, lastSyncDate, hasChanges and changeCount are
// omitted when absent, exactly like JSON.stringify dropping undefined.
// currentTime/duration/volume give a headless client (the rebuilt app, the
// web UI) a full playback snapshot without the socket.io event stream.
type statusResponse struct {
	Success         bool          `json:"success"`
	Reason          string        `json:"reason,omitempty"`
	KeystoneID      string        `json:"keystoneId,omitempty"`
	KeystoneVersion int           `json:"keystoneVersion,omitempty"`
	Name            *string       `json:"name,omitempty"`
	IsScanning      bool          `json:"isScanning"`
	ScanProgress    *ScanProgress `json:"scanProgress,omitempty"`
	SessionID       *string       `json:"sessionId,omitempty"`
	IsPlaying       bool          `json:"isPlaying"`
	MediaTitle      *string       `json:"mediaTitle,omitempty"`
	CastDevice      *string       `json:"castDevice,omitempty"`
	VideoScale      string        `json:"videoScale,omitempty"` // cast aspect/zoom preset; absent = normal/Fit
	Subtitles       *bool         `json:"subtitles,omitempty"`
	CurrentTime     *float64      `json:"currentTime,omitempty"`
	Duration        *float64      `json:"duration,omitempty"`
	Volume          *float64      `json:"volume,omitempty"`
	AudioBoost      *float64      `json:"audioBoost,omitempty"`
	LastSyncDate    *int64        `json:"lastSyncDate,omitempty"`
	IsPremium       bool          `json:"isPremium"`
	HasChanges      *bool         `json:"hasChanges,omitempty"`
	ChangeCount     *int64        `json:"changeCount,omitempty"`
	// DesktopConnected is true when a live desktop UI session is attached
	// that can receive desktop-only commands (the PWA's "edit folders on
	// the server" button → /edit-folders). Always present, like
	// isScanning/isPlaying; additive - older clients ignore it, older
	// servers omit it (the PWA then keeps the button visible as before).
	DesktopConnected bool `json:"desktopConnected"`
	// MediaID is the currently playing media path (contract mediaId): always
	// present, "" when nothing is loaded. NextEpisode is omitted when no series
	// auto-advance is pending; NextEpisodeIn is the whole seconds remaining
	// until the server auto-advances (0 when not counting down), always present.
	MediaID       string       `json:"mediaId"`
	NextEpisode   *NextEpisode `json:"nextEpisode,omitempty"`
	NextEpisodeIn int          `json:"nextEpisodeIn"`
	// CastDiagnostic is a human-readable cast-reachability error, omitted when
	// healthy: set when the TV accepted the cast LOAD but never fetched the
	// media - almost always an inbound firewall / macOS Local Network block.
	// CastDiagnosticURL points at help. Additive/omitempty: older clients that
	// don't know the fields are unaffected.
	CastDiagnostic    string `json:"castDiagnostic,omitempty"`
	CastDiagnosticURL string `json:"castDiagnosticUrl,omitempty"`
	// Quality is the identifier of the quality preset currently applied to the
	// loaded media ("" when none - Original). QualityPresets is the selectable
	// list for the loaded media (only presets that fit its source; see
	// QualityPresetInfo). Both are omitted when nothing is loaded. A client
	// renders its quality picker from this list and re-issues /load-media with
	// ?quality=<id> to change quality (contract quality / qualityPresets).
	Quality        *string             `json:"quality,omitempty"`
	QualityPresets []QualityPresetInfo `json:"qualityPresets,omitempty"`
	// TorrentsEnabled is true when the build-tagged torrent engine is
	// compiled in AND enabled (the controller is non-nil), so the PWA knows
	// to show its Add-torrent UI (issue #42 milestone 2). Distinct from the
	// Torrents array being empty, which happens when enabled but nothing has
	// been added yet. Omitted when disabled - older clients ignore it.
	TorrentsEnabled bool `json:"torrentsEnabled,omitempty"`
	// Torrents lists the managed torrents' per-item state (issue #42),
	// omitted entirely when the feature is disabled (nil controller) or
	// when no torrents are managed. Additive: existing clients ignore it.
	Torrents []TorrentDoc `json:"torrents,omitempty"`
	// Transcode is the loaded media's transcode state (refs #47): the
	// factory decision plus the host encoder capability. Omitted when
	// nothing is loaded or the session does not report it.
	Transcode *TranscodeStatus `json:"transcode,omitempty"`
	// DeviceSpecs echoes the client device/network specs carried on the
	// last /load-media (refs #47 requirement comment). Omitted when none
	// were sent.
	DeviceSpecs *DeviceSpecs `json:"deviceSpecs,omitempty"`
	// InProgressStream is the live readiness snapshot for the item named by
	// the mediaId query parameter (issue #43), omitted when the item is not a
	// tracked in-progress download. The PWA polls /status?mediaId=<path> for
	// each visible in-progress row so the readiness UI stays live without
	// change-journal spam.
	InProgressStream *InProgressStream `json:"inProgressStream,omitempty"`
	// SubtitleStyle is the shared SUBTITLE_DEFAULT_STYLES setting (the store
	// default when unset) - the "every client converges" surface for the
	// subtitle size/color/position settings (issue #30). Clients mirror it
	// locally and write it back through /subtitle-style.
	SubtitleStyle SubtitleStyle `json:"subtitleStyle"`
	// Playlist is the active playlist snapshot (id + name, selected item id,
	// repeat mode) - lets clients surface cross-client playlist changes from
	// the existing /status poll. Omitted when no session, no current playlist,
	// or playlists are disabled.
	Playlist *PlaylistStatus `json:"playlist,omitempty"`
	// Remote-access (UPnP, issue #48) surface, wired from the upnp manager
	// when enabled (nil hook → all omitted, so older builds and the default
	// off state behave exactly as before). RemoteAccessState is one of
	// disabled|discovering|mapped|cgnat|no-igd|error; PublicURL is the
	// mapped public "http://<extIP>:<port>" when mapped (empty for
	// cgnat/no-igd/error - the map is not publicly reachable there);
	// RemoteAccessReason is the plain-language explanation for anything
	// other than mapped. Additive/omitempty like castDiagnostic: clients
	// that don't know the fields are unaffected.
	RemoteAccessState  string `json:"remoteAccessState,omitempty"`
	PublicURL          string `json:"publicUrl,omitempty"`
	RemoteAccessReason string `json:"remoteAccessReason,omitempty"`
	// DownloadsTCCDenied is true when the first-run ~/Downloads watch was
	// denied by macOS TCC (issue #7): the server could not enumerate the
	// folder and the one-shot watch flag was NOT burned. Clients surface a
	// grant nudge instead of silently missing the Downloads watch. Omitted
	// when false, like CastDiagnostic.
	DownloadsTCCDenied bool `json:"downloadsTccDenied,omitempty"`
	// FinishedWindow is the "basically finished" window in whole seconds
	// (FinishedWindowSeconds): a saved position inside the last
	// FinishedWindowSeconds of a title is treated as finished. The session
	// writer zeroes such positions and the PWA's Continue-watching / resume
	// logic skips them - both read this single constant, exposed here so
	// client and server can never drift apart. Always present.
	FinishedWindow int `json:"finishedWindow"`
	// FinishedFraction is the other half of the watched rule (FinishedFraction,
	// watched.Finished): a title this far in counts as watched (its credits).
	// Always present; clients fall back to 0.9 before the first snapshot.
	FinishedFraction float64 `json:"finishedFraction"`
	// OpenSubtitlesEnabled reports whether online OpenSubtitles fetching is
	// currently enabled (issue #113): OPEN_SUBTITLES_ENABLED on AND the user
	// opted in (the OPEN_SUBTITLES_ONLINE_ENABLED toggle, or METADATA_OFFLINE
	// off). The PWA Settings toggle mirrors this flag. Always present; false on
	// builds or servers that do not wire the hook.
	OpenSubtitlesEnabled bool `json:"openSubtitlesEnabled"`
	// InProgressStreamingEnabled reports whether in-progress streaming (issue
	// #43) is currently enabled: the STREAM_IN_PROGRESS_ENABLED setting is on,
	// so sequential in-progress downloads with a usable contiguous prefix are
	// surfaced as playable before they finish. The PWA Settings toggle mirrors
	// this flag. Always present; false on builds or servers that do not wire the
	// hook.
	InProgressStreamingEnabled bool `json:"inProgressStreamingEnabled"`
	// Version is the server's build-stamped release version (issue #29
	// close-out: config.version via ldflags). Additive/omitempty: omitted when
	// unset, so the module-29 payload shape is unchanged for clients that
	// don't know the field.
	Version string `json:"version,omitempty"`
}

// SubtitleStyle is the shared subtitle default style (SUBTITLE_DEFAULT_STYLES):
// size is tiny/small/medium/large/extra-large/humongous, position is
// bottom/bottom-overscan/top-overscan/top, color is "1"…"5".
type SubtitleStyle struct {
	Size     string `json:"size"`
	Position string `json:"position"`
	Color    string `json:"color"`
}

// trackListResponse is the /track-list payload: the loaded media's subtitle
// and audio tracks with per-track selection state. Subtitle/Audio are
// omitted on success:false (no session / no media loaded), mirroring the
// base-response fallback of the other endpoints.
type trackListResponse struct {
	Success         bool        `json:"success"`
	Reason          string      `json:"reason,omitempty"`
	KeystoneID      string      `json:"keystoneId,omitempty"`
	KeystoneVersion int         `json:"keystoneVersion,omitempty"`
	Subtitle        []TrackInfo `json:"subtitle,omitempty"`
	Audio           []TrackInfo `json:"audio,omitempty"`
}

// libraryResponse is the /library payload: success/keystoneId/keystoneVersion
// plus resync and the changes array (full library docs with shortPath, or
// changeDoc entries).
type libraryResponse struct {
	Success         bool   `json:"success"`
	Reason          string `json:"reason,omitempty"`
	KeystoneID      string `json:"keystoneId,omitempty"`
	KeystoneVersion int    `json:"keystoneVersion,omitempty"`
	Resync          *bool  `json:"resync,omitempty"`
	// ArtOnDemand advertises the on-demand /art endpoint (issue #16 close-out):
	// set only when the server caps the inline screenshotBase64 (ArtCap > 0),
	// telling the client to lazy-load the art of docs past the cap from
	// /art?path=. Omitted by default - payload shape unchanged.
	ArtOnDemand bool `json:"artOnDemand,omitempty"`
	// Changes is always present in the library response, even when empty:
	// clients iterate it (a missing key would be undefined there). The
	// success:false paths (unpaired device, DB errors) answer with the
	// base response where Changes stays nil and is omitted - a pointer
	// gives exactly that: nil → omitted, &[] → "changes":[].
	Changes *[]interface{} `json:"changes,omitempty"`
}

// changeDoc is one incremental /library change. CREATED / MODIFIED carry the document fields plus shortPath;
// DELETED / DELETED_DIRECTORY carry only changeType and path; MOVED carries
// path (the new path) plus oldPath (issue #38 - the client re-keys its doc).
type changeDoc struct {
	ChangeType   string   `json:"changeType"`
	DocumentType string   `json:"documentType,omitempty"`
	Path         string   `json:"path"`
	OldPath      string   `json:"oldPath,omitempty"`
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
	ShortPath    string   `json:"shortPath,omitempty"`
	// In-progress streaming fields (issue #43) - see LibraryDoc.
	InProgress    bool    `json:"inProgress,omitempty"`
	Streamable    bool    `json:"streamable,omitempty"`
	Sequential    bool    `json:"sequential,omitempty"`
	Readiness     float64 `json:"readiness,omitempty"`
	EtaSeconds    int64   `json:"etaSeconds,omitempty"`
	FrontierBytes int64   `json:"frontierBytes,omitempty"`
}
