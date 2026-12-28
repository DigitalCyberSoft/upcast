package store

import (
	"encoding/json"
	"fmt"
	"runtime"
	"time"
)

// The settings. The names are what the database holds and what the clients send, so they stay as
// they are.
const (
	// Playing
	KeyVideoEncodingSpeed     = "VIDEO_ENCODING_SPEED"
	KeyAudioSurroundPolicy    = "AUDIO_SURROUND_POLICY"
	KeyPreferredAudioLanguage = "PREFERRED_AUDIO_LANGUAGE"
	KeyPlaylistEnabled        = "PLAYLIST_ENABLED"
	KeyPlaylistRepeatMode     = "PLAYLIST_REPEAT_MODE"

	// Subtitles
	KeySubtitleDefaultStyles       = "SUBTITLE_DEFAULT_STYLES"
	KeySubtitleEncoding            = "SUBTITLE_ENCODING"
	KeyPreferredSubtitleLanguage   = "PREFERRED_SUBTITLE_LANGUAGE"
	KeyAutoLoadingSubtitlesEnabled = "AUTO_LOADING_SUBTITLES_ENABLED"
	KeyOpenSubtitlesEnabled        = "OPEN_SUBTITLES_ENABLED"
	KeyOpenSubtitlesToken          = "OPEN_SUBTITLES_TOKEN"
	// KeyOpenSubtitlesOnlineEnabled is the user-facing opt-in that turns on
	// fetching subtitles from OpenSubtitles online (issue #113 - the PWA
	// Settings toggle writes it). Default false keeps the no-phone-home stance:
	// the provider stays silent until the user opts in. It is an independent
	// enable path that ORs with the legacy METADATA_OFFLINE=false gate, so
	// turning it on permits OpenSubtitles calls WITHOUT flipping the broader
	// offline switch (which also gates TMDB/TVDB metadata).
	KeyOpenSubtitlesOnlineEnabled = "OPEN_SUBTITLES_ONLINE_ENABLED"
	// KeyOpenSubtitlesAPIKey is the user-supplied modern REST Api-Key (issue
	// #100). Empty (default) selects the zero-config anonymous XML-RPC backend;
	// setting it switches the provider to api.opensubtitles.com/api/v1 with the
	// anti-abuse stack (5 rps, Retry-After, quota). Username/Password are the
	// optional account that unlocks real downloads on either backend.
	KeyOpenSubtitlesAPIKey   = "OPEN_SUBTITLES_API_KEY"
	KeyOpenSubtitlesUsername = "OPEN_SUBTITLES_USERNAME"
	KeyOpenSubtitlesPassword = "OPEN_SUBTITLES_PASSWORD"

	// The library
	KeyTMDBAPIKey              = "TMDB_API_KEY"
	KeyTVDBAPIKey              = "TVDB_API_KEY"
	KeyMetadataProvider        = "METADATA_PROVIDER"
	KeyMetadataOffline         = "METADATA_OFFLINE"
	KeyLastFileSystemScanTimes = "LAST_FILE_SYSTEM_SCAN_TIMES"
	KeyDownloadsFolderAdded    = "DOWNLOADS_FOLDER_ADDED"
	// KeyDownloadsTCCDenied records a macOS TCC permission denial for
	// ~/Downloads during the first-run default watch (issue #7): set when the
	// server could not enumerate Downloads because the user (or macOS) denied
	// Files and Folders access. Unlike KeyDownloadsFolderAdded it is NOT a
	// one-shot migration flag - it is cleared again once the watch succeeds.
	KeyDownloadsTCCDenied = "DOWNLOADS_TCC_DENIED"
	// KeyStreamInProgressEnabled gates the in-progress streaming feature
	// (issue #43): when on, sequential in-progress downloads with a usable
	// contiguous prefix are surfaced as playable library items instead of
	// being excluded until they complete. Default off - current behavior
	// stays exactly as-is until a user (or future settings UI) opts in.
	KeyStreamInProgressEnabled = "STREAM_IN_PROGRESS_ENABLED"
	// KeyDelugeStateDir points at Deluge's state directory
	// (~/.config/deluge/state) so the server can read the client's persisted
	// piece bitmap + sequential flag (fastresume + .torrent files). Read-only
	// file access, no engine and no RPC. Empty (default) = agnostic
	// SEEK_HOLE-only mode.
	KeyDelugeStateDir = "DELUGE_STATE_DIR"

	// The server
	KeyComputerName = "COMPUTER_NAME"
	KeyKeystoneID   = "KEYSTONE_ID"
	KeyUPnPEnabled  = "UPNP_ENABLED"
	// KeyWebRTCNsec is the server's Nostr identity secret (64-hex), generated
	// once and persisted so the server's npub is stable (issue #49; the npub
	// feeds the #50 QR payload). Empty until the first RTC server boot.
	KeyWebRTCNsec = "WEBRTC_NSEC"
	// KeyWebRTCAuthorized is the authorized-pubkey allow-list for WebRTC
	// callers (issue #49 / #39 model): a JSON array of rtc.AuthEntry records.
	// Empty means no caller may open a peer (the allow-list is the only gate
	// for remote WebRTC - #32's localhost-default does not apply to P2P).
	KeyWebRTCAuthorized = "WEBRTC_AUTHORIZED_PUBKEYS"

	// What a client shows
	KeyContinueWatchingEnabled     = "CONTINUE_WATCHING_ENABLED"
	KeySplashImagesEnabled         = "SPLASH_IMAGES_ENABLED"
	KeyScreenshotBackgroundEnabled = "SCREENSHOT_BACKGROUND_ENABLED"
)

// defaults has every setting there is, with its value until somebody sets it. That is JSON, as the
// database holds a value, so that Get reads both alike. null is no value.
var defaults = map[string]string{
	KeyVideoEncodingSpeed:     `"veryfast"`,
	KeyAudioSurroundPolicy:    `"ac3"`, // media/loader.go and media/source/profile.go have the same
	KeyPreferredAudioLanguage: `null`,
	KeyPlaylistEnabled:        `null`,
	KeyPlaylistRepeatMode:     `"` + repeatOff + `"`,

	KeySubtitleDefaultStyles:       `{"size": "small", "position": "bottom", "color": "1"}`,
	KeySubtitleEncoding:            `"windows-1252"`,
	KeyPreferredSubtitleLanguage:   `null`,
	KeyAutoLoadingSubtitlesEnabled: `false`,
	KeyOpenSubtitlesEnabled:        `true`,
	KeyOpenSubtitlesToken:          `null`,
	KeyOpenSubtitlesOnlineEnabled:  `false`,
	KeyOpenSubtitlesAPIKey:         `null`,
	KeyOpenSubtitlesUsername:       `null`,
	KeyOpenSubtitlesPassword:       `null`,

	KeyTMDBAPIKey: `null`,
	KeyTVDBAPIKey: `null`,
	// The default metadata provider is the keyless Cinemeta + metahub
	// provider (refs #99): posters/backdrops and episode titles work out of
	// the box with no API key, unlike tmdb/tvdb which need one. Exact
	// identity comes from the anonymous OpenSubtitles moviehash; the Cinemeta
	// name search is the fallback.
	KeyMetadataProvider: `"cinemeta"`,
	// METADATA_OFFLINE defaults to false so the keyless provider resolves
	// metadata out of the box. This is a deliberate phone-home-by-default
	// change from the earlier no-phone-home stance (#22/#32/#37): the server
	// now makes outbound requests to Cinemeta/metahub and (for exact
	// identity) anonymous OpenSubtitles. Setting METADATA_OFFLINE=true
	// restores the fully-offline clean-parse-only baseline. NOTE: this flag
	// also gates OpenSubtitles online (OpenSubtitlesOnlineEnabled = online ||
	// !offline), so defaulting it false enables OpenSubtitles SEARCH too -
	// which the moviehash identity step relies on; anonymous downloads stay
	// blacklisted as VIP placeholders.
	KeyMetadataOffline:         `false`,
	KeyLastFileSystemScanTimes: `{"VERY_LIKELY": 0, "LIKELY": 0, "PROBABLE": 0, "UNLIKELY": 0}`,
	KeyDownloadsFolderAdded:    `false`,
	KeyDownloadsTCCDenied:      `false`,
	KeyStreamInProgressEnabled: `false`,
	KeyDelugeStateDir:          `""`,

	KeyComputerName: `"` + computerName() + `"`,
	KeyKeystoneID:   `null`,
	// UPnP port forwarding is strictly opt-in: the UI toggle persists
	// here so it survives restart, and defaults off.
	KeyUPnPEnabled:      `false`,
	KeyWebRTCNsec:       `null`,
	KeyWebRTCAuthorized: `null`,

	KeyContinueWatchingEnabled:     `true`,
	KeySplashImagesEnabled:         `true`,
	KeyScreenshotBackgroundEnabled: `true`,
}

// SettingsKeys has the name of every setting, by that name.
var SettingsKeys = func() map[string]string {
	keys := map[string]string{}
	for key := range defaults {
		keys[key] = key
	}
	return keys
}()

// computerName is what the server calls itself until it gets a name.
func computerName() string {
	systems := map[string]string{"linux": "Linux", "darwin": "Mac", "windows": "Windows"}
	system := systems[runtime.GOOS]
	if system == "" {
		system = "PC"
	}
	return "Upcast on " + system
}

// Settings holds the settings: a document for each that was ever set, with its value as JSON text
// and, for one that does not last, the moment it expires in ms since 1970.
type Settings struct {
	c         *Collection
	listeners listeners
}

func NewSettings(c *Collection) *Settings { return &Settings{c: c} }

// IsValidKey tells whether there is a setting of that name.
func (s *Settings) IsValidKey(key string) bool {
	_, ok := defaults[key]
	return ok
}

func unknownSetting(key string) error { return fmt.Errorf("there is no setting %q", key) }

// Get returns the value of a setting: what was set, unless that has expired, or else the default.
// It has the types JSON gives it, so a number is a float64.
func (s *Settings) Get(key string) (interface{}, error) {
	text, ok := defaults[key]
	if !ok {
		return nil, unknownSetting(key)
	}
	doc, err := s.c.FindOne(Query{"key": key})
	if err != nil {
		return nil, err
	}
	if expiry := doc.GetInt64("expiry"); expiry != 0 && expiry < time.Now().UnixMilli() {
		if _, err := s.c.Remove(Query{"key": key}); err != nil {
			return nil, err
		}
	} else if doc != nil {
		text = doc.GetString("value")
	}
	var v interface{}
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		return nil, fmt.Errorf("the stored value of %s: %w", key, err)
	}
	return v, nil
}

// Set sets a setting for good.
func (s *Settings) Set(key string, value interface{}) error { return s.set(key, value, 0) }

// SetExpires sets a setting for so many ms.
func (s *Settings) SetExpires(key string, value interface{}, ttlMS int64) error {
	return s.set(key, value, time.Now().UnixMilli()+ttlMS)
}

func (s *Settings) set(key string, value interface{}, expiry int64) error {
	if !s.IsValidKey(key) {
		return unknownSetting(key)
	}
	text, err := json.Marshal(value)
	if err != nil {
		return err
	}
	// The expiry goes in as 0 too: an Upsert leaves fields it is not given as they are, and the one
	// of an earlier SetExpires would end a value that was set for good.
	doc := Doc{"key": key, "value": string(text), "expiry": expiry}
	if _, err := s.c.Upsert(Query{"key": key}, doc); err != nil {
		return err
	}
	s.listeners.tell(key, value)
	return nil
}

// Del puts a setting back to its default. Subscribers get nil.
func (s *Settings) Del(key string) error {
	if !s.IsValidKey(key) {
		return unknownSetting(key)
	}
	if _, err := s.c.Remove(Query{"key": key}); err != nil {
		return err
	}
	s.listeners.tell(key, nil)
	return nil
}

// Subscribe calls fn with each new value of a setting, until the function it returns is called. It
// panics for a name that is none, as it would never be called: ask IsValidKey about names from
// outside.
func (s *Settings) Subscribe(key string, fn func(value interface{})) func() {
	if !s.IsValidKey(key) {
		panic(unknownSetting(key))
	}
	return s.listeners.add(key, fn)
}
