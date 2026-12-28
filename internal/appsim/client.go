// Package appsim is a Go client that pretends to be the Videostream/Upcast
// mobile app: it speaks the keystone HTTP API (internal/keystone) the same way
// the embedded PWA (internal/server/app/app.js) does. It is both a test rig
// (import Client/App from test suites) and the backend for the manual
// live-testing CLI (cmd/appsim).
//
// Protocol facts mirrored from the server source (authoritative):
//   - Every keystone call carries keystoneId=<id>&keystoneVersion=2 (the PWA's
//     api() helper appends them to every request; do() below does the same).
//   - keystoneId is the CLIENT's own identity (the PWA's deviceId, persisted in
//     localStorage). The server registers it via /pair (AddDevice) and looks it
//     up on /library etc. The server's own keystoneId is a different value,
//     returned in responses - never sent back as the client id.
//   - /pair auto-pairs headlessly (KeystoneServer.AutoPair, default true): no
//     code entry, the server approves immediately. A caller can also inject a
//     known keystoneId (Client.KeystoneID) to skip /pair entirely.
//   - Transport uses absolute values: /seek?seconds=<abs> and
//     /volume?level=<0.0..1.0> (the PWA sends value/100). There is no dedicated
//     ±30s route; the app seeks to an absolute position (SkipBack30/SkipFwd30).
package appsim

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/fs"
	"github.com/DigitalCyberSoft/upcast/internal/keystone"
)

// DefaultServer is the running server's main port (UI + keystone API), config
// default UPCAST_PORT=5557.
const DefaultServer = "http://127.0.0.1:5557"

// Client is a typed keystone client. Zero value is not usable; build one with
// NewClient. KeystoneID is the client's own device identity, sent on every
// request; set it directly to reuse a previously-paired identity (bypassing
// /pair), or let Pair generate one.
//
// Key is the authorization key (issue #39): once set - via RedeemCode (the
// remote phone flow) or a locally-issued key - it is presented on every call
// as the Authorization: Bearer header, so a remote client can make mutating
// (T2) calls. Unset, the client keeps the keyless remote read/control cap.
type Client struct {
	BaseURL    string
	KeystoneID string
	Key        string
	HTTP       *http.Client
	// AuditRemote marks requests as coming from a remote (non-loopback)
	// caller via the X-Upcast-Audit-Remote header - the issue #41 audit
	// seam for the appsim rig (cmd/appsim --as-remote). The server honors it
	// ONLY when an audit harness explicitly installs the override classifier
	// (App.TestRemoteOverride); production never reads any such header, so
	// this cannot spoof the real gate. Never set in production.
	AuditRemote bool
}

// NewClient builds a Client for baseURL with a default HTTP client. An empty
// baseURL falls back to DefaultServer.
func NewClient(baseURL string) *Client {
	if baseURL == "" {
		baseURL = DefaultServer
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		// 30s backstop; a per-call context deadline (shorter) takes precedence.
		// Sized above the server's 10s queue timeout for the pair/edit-folders
		// paths that block until a desktop session attaches.
		HTTP: &http.Client{Timeout: 30 * time.Second},
	}
}

// ---------------------------------------------------------------------------
// Wire response shapes
//
// The server's response envelopes (basicResponse, statusResponse,
// libraryResponse, changeDoc) are UNEXPORTED in package keystone, so they are
// mirrored here faithfully. The nested payload types it exposes (CastDevice,
// NextEpisode, ScanProgress, ProgressDoc, LibraryDoc) are exported and reused
// directly. Optional fields use pointers so "absent" is distinguishable from a
// zero value - notably Volume (*float64), where the server reports 0 for a
// muted receiver but omits the field when no session is active.
// ---------------------------------------------------------------------------

// BasicResponse mirrors keystone.basicResponse: the {success, reason?,
// keystoneId?, keystoneVersion?} envelope shared by /pair, /cancel-pair,
// /unpair, /join-session, /load-media, the transport commands, /tracks,
// /set-progress, /rescan, /play-next, /cancel-next-episode, /edit-folders and
// the directory add/remove routes. keystoneId here is the SERVER's identity.
type BasicResponse struct {
	Success         bool   `json:"success"`
	Reason          string `json:"reason,omitempty"`
	KeystoneID      string `json:"keystoneId,omitempty"`
	KeystoneVersion int    `json:"keystoneVersion,omitempty"`
}

// StatusResponse mirrors keystone.statusResponse - the full /status snapshot.
type StatusResponse struct {
	Success         bool                   `json:"success"`
	Reason          string                 `json:"reason,omitempty"`
	KeystoneID      string                 `json:"keystoneId,omitempty"`
	KeystoneVersion int                    `json:"keystoneVersion,omitempty"`
	Name            *string                `json:"name,omitempty"`
	IsScanning      bool                   `json:"isScanning"`
	ScanProgress    *keystone.ScanProgress `json:"scanProgress,omitempty"`
	SessionID       *string                `json:"sessionId,omitempty"`
	IsPlaying       bool                   `json:"isPlaying"`
	MediaTitle      *string                `json:"mediaTitle,omitempty"`
	Subtitles       *bool                  `json:"subtitles,omitempty"`
	CurrentTime     *float64               `json:"currentTime,omitempty"`
	Duration        *float64               `json:"duration,omitempty"`
	Volume          *float64               `json:"volume,omitempty"`
	LastSyncDate    *int64                 `json:"lastSyncDate,omitempty"`
	IsPremium       bool                   `json:"isPremium"`
	HasChanges      *bool                  `json:"hasChanges,omitempty"`
	ChangeCount     *int64                 `json:"changeCount,omitempty"`
	// DesktopConnected mirrors keystone.statusResponse: true when a live
	// desktop UI session is attached (the PWA hides the /edit-folders
	// button when false).
	DesktopConnected bool `json:"desktopConnected"`
	// MediaID is always present ("" when nothing is loaded). NextEpisode is
	// omitted when no series auto-advance is pending; NextEpisodeIn is whole
	// seconds until the server auto-advances (0 when not counting down).
	MediaID           string                `json:"mediaId"`
	NextEpisode       *keystone.NextEpisode `json:"nextEpisode,omitempty"`
	NextEpisodeIn     int                   `json:"nextEpisodeIn"`
	CastDiagnostic    string                `json:"castDiagnostic,omitempty"`
	CastDiagnosticURL string                `json:"castDiagnosticUrl,omitempty"`
	// SubtitleStyle is the shared subtitle default style (issue #30), always
	// present.
	SubtitleStyle SubtitleStyle `json:"subtitleStyle"`
	// Remote-access (UPnP, issue #48) surface: state is one of
	// disabled|discovering|mapped|cgnat|no-igd|error; publicUrl is the
	// mapped public URL when reachable; remoteAccessReason explains
	// anything other than mapped. All omitted when UPnP is off.
	RemoteAccessState  string `json:"remoteAccessState,omitempty"`
	PublicURL          string `json:"publicUrl,omitempty"`
	RemoteAccessReason string `json:"remoteAccessReason,omitempty"`
	// FinishedWindow is the "basically finished" window in whole seconds
	// (keystone.FinishedWindowSeconds): positions inside the last
	// FinishedWindowSeconds of a title count as finished. Both the resume
	// logic and Continue-watching membership read this single server-owned
	// constant.
	FinishedWindow int `json:"finishedWindow"`
}

// SubtitleStyle mirrors /status subtitleStyle: the size/color/position keys
// of the shared subtitle default style.
type SubtitleStyle struct {
	Size     string `json:"size"`
	Position string `json:"position"`
	Color    string `json:"color"`
}

// TrackListResponse mirrors keystone.trackListResponse: the /track-list
// payload with the loaded media's subtitle and audio track entries. TrackInfo
// is keystone.TrackInfo (exported) - the per-track
// index/identifier/language/codec/title/supported/selected fields.
type TrackListResponse struct {
	Success         bool                 `json:"success"`
	Reason          string               `json:"reason,omitempty"`
	KeystoneID      string               `json:"keystoneId,omitempty"`
	KeystoneVersion int                  `json:"keystoneVersion,omitempty"`
	Subtitle        []keystone.TrackInfo `json:"subtitle,omitempty"`
	Audio           []keystone.TrackInfo `json:"audio,omitempty"`
}

// LibraryResponse mirrors keystone.libraryResponse. Changes carries either the
// full library docs (resync:true - each is a LibraryDoc with shortPath) or the
// incremental journal entries (resync:false - changeType + fields). ChangeDoc
// is a superset covering both.
type LibraryResponse struct {
	Success         bool        `json:"success"`
	Reason          string      `json:"reason,omitempty"`
	KeystoneID      string      `json:"keystoneId,omitempty"`
	KeystoneVersion int         `json:"keystoneVersion,omitempty"`
	Resync          *bool       `json:"resync,omitempty"`
	Changes         []ChangeDoc `json:"changes,omitempty"`
}

// ChangeDoc is a superset of keystone.changeDoc (incremental entries) and the
// full-sync LibraryDoc: full-sync docs carry "type" + shortPath and no
// changeType; incremental CREATED entries carry "documentType" + "changeType";
// DELETED / DELETED_DIRECTORY entries carry only changeType + path.
type ChangeDoc struct {
	ChangeType       string   `json:"changeType,omitempty"`
	DocumentType     string   `json:"documentType,omitempty"`
	Type             string   `json:"type,omitempty"`
	Path             string   `json:"path,omitempty"`
	Series           string   `json:"series,omitempty"`
	Season           string   `json:"season,omitempty"`
	Episodes         []string `json:"episodes,omitempty"`
	AirDate          string   `json:"airDate,omitempty"`
	Part             string   `json:"part,omitempty"`
	Title            string   `json:"title,omitempty"`
	Subtitle         string   `json:"subtitle,omitempty"`
	Year             string   `json:"year,omitempty"`
	DateAdded        int64    `json:"dateAdded,omitempty"`
	DateModified     int64    `json:"dateModified,omitempty"`
	ShortPath        string   `json:"shortPath,omitempty"`
	ScreenshotBase64 string   `json:"screenshotBase64,omitempty"`
}

// DevicesResponse is the /devices payload: the cast receivers discovered on the
// LAN (the PWA's TV picker).
type DevicesResponse struct {
	Success         bool                  `json:"success"`
	KeystoneID      string                `json:"keystoneId,omitempty"`
	KeystoneVersion int                   `json:"keystoneVersion,omitempty"`
	Devices         []keystone.CastDevice `json:"devices"`
}

// Folder is one watched library root with its per-root minimum video duration
// (seconds) - the folders[] entry the server ships alongside the plain
// directories[] array (back-compat).
type Folder struct {
	Path        string `json:"path"`
	MinDuration int    `json:"minDuration"`
}

// DirectoriesResponse is the /directories payload: the watched library roots.
// Directories is the legacy plain-path list; Folders carries each root with its
// minimum video duration (seconds) - the per-folder "Minimum length" the
// clients render and edit.
type DirectoriesResponse struct {
	Success     bool     `json:"success"`
	Directories []string `json:"directories"`
	Folders     []Folder `json:"folders"`
}

// BrowseResponse is the /browse payload (refs #36): the listing context -
// current path, its parent, home, the OS path separator, the mounted drives
// and the directory entries (directories only). Error is set (with empty
// entries) when the path cannot be read, mirroring the PWA picker's inline
// "can't read this folder" state.
type BrowseResponse struct {
	Success bool       `json:"success"`
	Path    string     `json:"path"`
	Parent  string     `json:"parent"`
	Sep     string     `json:"sep"`
	Home    string     `json:"home"`
	Error   string     `json:"error,omitempty"`
	Drives  []fs.Drive `json:"drives"`
	Entries []fs.Entry `json:"entries"`
}

// ProgressResponse covers both /progress modes: a single path
// (success/progress/duration) and recent=1 (success/recent).
type ProgressResponse struct {
	Success  bool                   `json:"success"`
	Progress float64                `json:"progress"`
	Duration float64                `json:"duration"`
	Recent   []keystone.ProgressDoc `json:"recent,omitempty"`
}

// ---------------------------------------------------------------------------
// Request plumbing
// ---------------------------------------------------------------------------

// do issues a GET for path with params, always appending keystoneId +
// keystoneVersion (the PWA's api() contract), and decodes the JSON body into
// out. keystone endpoints are all GET.
func (c *Client) do(ctx context.Context, path string, params url.Values, out interface{}) error {
	if params == nil {
		params = url.Values{}
	}
	// Every keystone call carries the client identity + protocol version.
	params.Set("keystoneId", c.KeystoneID)
	params.Set("keystoneVersion", strconv.Itoa(keystone.KeystoneVersion))

	u := c.BaseURL + path + "?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if c.AuditRemote {
		// The audit harness's classifier keys on this; see AuditRemote.
		req.Header.Set("X-Upcast-Audit-Remote", "1")
	}
	// Issue #39: a stored key is presented as the Bearer header (preferred
	// over the key= query fallback - it never lands in logs).
	if c.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.Key)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("appsim: %s → HTTP %d", path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("appsim: decode %s: %w", path, err)
	}
	return nil
}

// basic issues a GET whose response is the {success,...} envelope.
func (c *Client) basic(ctx context.Context, path string, params url.Values) (BasicResponse, error) {
	var out BasicResponse
	err := c.do(ctx, path, params, &out)
	return out, err
}

// NewKeystoneID returns a fresh client identity in the server's "<uuid>:<uuid>"
// format - the same value Pair generates when KeystoneID is empty. Exported for
// callers (the CLI) that manage and persist their own identity.
func NewKeystoneID() string { return newKeystoneID() }

// newKeystoneID returns a fresh "<uuid>:<uuid>" identity (the server's own
// format; the PWA uses a single UUID, but the server treats keystoneId as an
// opaque string). Generated from crypto/rand - no third-party dependency.
func newKeystoneID() string {
	return uuidV4() + ":" + uuidV4()
}

// uuidV4 formats 16 random bytes as a RFC-4122 v4 UUID string.
func uuidV4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand should never fail; fall back to a time-seeded id so the
		// caller still gets a usable (if lower-entropy) identity.
		return fmt.Sprintf("appsim-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---------------------------------------------------------------------------
// Endpoints (one method per keystone route)
// ---------------------------------------------------------------------------

// Pair performs the pairing handshake (GET /pair?name=<name>). When KeystoneID
// is empty it generates and adopts one first, so after Pair the client has a
// stable identity registered with the server. The returned BasicResponse
// carries the SERVER's keystoneId (not adopted as the client id). Against the
// live headless server this succeeds immediately (AutoPair).
func (c *Client) Pair(ctx context.Context, name string) (BasicResponse, error) {
	if c.KeystoneID == "" {
		c.KeystoneID = newKeystoneID()
	}
	v := url.Values{}
	if name != "" {
		v.Set("name", name)
	}
	return c.basic(ctx, "/pair", v)
}

// Unpair removes this device from the server (GET /unpair).
func (c *Client) Unpair(ctx context.Context) (BasicResponse, error) {
	return c.basic(ctx, "/unpair", nil)
}

// CancelPair cancels a pending pair request (GET /cancel-pair).
func (c *Client) CancelPair(ctx context.Context) (BasicResponse, error) {
	return c.basic(ctx, "/cancel-pair", nil)
}

// Status fetches the playback + library snapshot (GET /status).
func (c *Client) Status(ctx context.Context) (StatusResponse, error) {
	var out StatusResponse
	err := c.do(ctx, "/status", nil, &out)
	return out, err
}

// Library fetches the library (GET /library). forceFullSync requests the whole
// list (resync:true); otherwise an incremental journal sync is returned. A full
// sync requires the device to be paired (registered) server-side.
func (c *Client) Library(ctx context.Context, forceFullSync bool) (LibraryResponse, error) {
	v := url.Values{}
	if forceFullSync {
		v.Set("forceFullSync", "1")
	}
	var out LibraryResponse
	err := c.do(ctx, "/library", v, &out)
	return out, err
}

// Devices lists the cast receivers found on the LAN (GET /devices). Requires an
// active desktop session server-side; without one the server answers
// {success:false}.
func (c *Client) Devices(ctx context.Context) (DevicesResponse, error) {
	var out DevicesResponse
	err := c.do(ctx, "/devices", nil, &out)
	return out, err
}

// JoinSession joins the active cast session and picks a receiver
// (GET /join-session?sessionId=<KeystoneID>&device=<device>). sessionId is set
// to the client's own keystoneId, exactly as the PWA does; device is the
// receiver NAME (from Devices) to target - empty keeps the configured default.
func (c *Client) JoinSession(ctx context.Context, device string) (BasicResponse, error) {
	v := url.Values{}
	v.Set("sessionId", c.KeystoneID)
	if device != "" {
		v.Set("device", device)
	}
	return c.basic(ctx, "/join-session", v)
}

// LoadMedia loads media on the joined session (GET /load-media?mediaId=<path>&
// startTime=<positionSec>). subtitlePath is accepted for forward-compatibility
// and sent as an extra query param when non-empty; the current route does NOT
// consume it (subtitles are toggled via Tracks) - harmless, unknown params are
// ignored.
func (c *Client) LoadMedia(ctx context.Context, path string, positionSec int, subtitlePath string) (BasicResponse, error) {
	v := url.Values{}
	v.Set("mediaId", path)
	v.Set("startTime", strconv.Itoa(positionSec))
	if subtitlePath != "" {
		v.Set("subtitlePath", subtitlePath)
	}
	return c.basic(ctx, "/load-media", v)
}

// Play resumes playback (GET /play).
func (c *Client) Play(ctx context.Context) (BasicResponse, error) { return c.basic(ctx, "/play", nil) }

// Pause pauses playback (GET /pause).
func (c *Client) Pause(ctx context.Context) (BasicResponse, error) {
	return c.basic(ctx, "/pause", nil)
}

// Stop stops the current media (GET /stop). The receiver app stays running.
func (c *Client) Stop(ctx context.Context) (BasicResponse, error) { return c.basic(ctx, "/stop", nil) }

// Seek seeks to an ABSOLUTE position in seconds (GET /seek?seconds=<sec>).
func (c *Client) Seek(ctx context.Context, sec int) (BasicResponse, error) {
	v := url.Values{}
	v.Set("seconds", strconv.Itoa(sec))
	return c.basic(ctx, "/seek", v)
}

// Volume sets the receiver volume from a 0..100 level (GET /volume?level=<f>).
// The server expects a float in [0.0, 1.0], so level is divided by 100 (the
// PWA's `value / 100`). level is clamped to [0, 100].
func (c *Client) Volume(ctx context.Context, level int) (BasicResponse, error) {
	if level < 0 {
		level = 0
	}
	if level > 100 {
		level = 100
	}
	v := url.Values{}
	v.Set("level", strconv.FormatFloat(float64(level)/100, 'g', -1, 64))
	return c.basic(ctx, "/volume", v)
}

// Tracks toggles the subtitle track on the live session (GET /tracks?on=1|0 -
// the PWA's CC button; kept as a compat shim, /select-subtitle is the
// per-track endpoint).
func (c *Client) Tracks(ctx context.Context, on bool) (BasicResponse, error) {
	v := url.Values{}
	if on {
		v.Set("on", "1")
	} else {
		v.Set("on", "0")
	}
	return c.basic(ctx, "/tracks", v)
}

// SetSubtitleStyle writes the shared subtitle style (issue #30): any subset
// of size/color/position, empty = unchanged.
func (c *Client) SetSubtitleStyle(ctx context.Context, size, color, position string) (BasicResponse, error) {
	v := url.Values{}
	if size != "" {
		v.Set("size", size)
	}
	if color != "" {
		v.Set("color", color)
	}
	if position != "" {
		v.Set("position", position)
	}
	return c.basic(ctx, "/subtitle-style", v)
}

// TrackList returns the loaded media's subtitle and audio tracks (GET
// /track-list - the PWA's and desktop's tracks menu). Success is false when
// no session or no media is loaded.
func (c *Client) TrackList(ctx context.Context) (TrackListResponse, error) {
	var out TrackListResponse
	err := c.do(ctx, "/track-list", nil, &out)
	return out, err
}

// SelectSubtitle selects a subtitle track by identifier (GET
// /select-subtitle?identifier=<id>; "" or "off" disables).
func (c *Client) SelectSubtitle(ctx context.Context, identifier string) (BasicResponse, error) {
	v := url.Values{}
	v.Set("identifier", identifier)
	return c.basic(ctx, "/select-subtitle", v)
}

// SelectAudio switches the loaded media's audio track (GET
// /select-audio?identifier=<id>). Only transcoding (HLS) sources support the
// switch; direct sources answer success:false.
func (c *Client) SelectAudio(ctx context.Context, identifier string) (BasicResponse, error) {
	v := url.Values{}
	v.Set("identifier", identifier)
	return c.basic(ctx, "/select-audio", v)
}

// SkipBack30 rewinds 30s. There is no dedicated route; it reads the live
// position from /status and issues an absolute Seek to max(0, pos-30) - exactly
// the PWA's rewind button.
func (c *Client) SkipBack30(ctx context.Context) (BasicResponse, error) {
	st, err := c.Status(ctx)
	if err != nil {
		return BasicResponse{}, err
	}
	pos := 0
	if st.CurrentTime != nil {
		pos = int(*st.CurrentTime)
	}
	target := pos - 30
	if target < 0 {
		target = 0
	}
	return c.Seek(ctx, target)
}

// SkipFwd30 fast-forwards 30s, clamped to the duration when known - the PWA's
// forward button.
func (c *Client) SkipFwd30(ctx context.Context) (BasicResponse, error) {
	st, err := c.Status(ctx)
	if err != nil {
		return BasicResponse{}, err
	}
	pos := 0
	if st.CurrentTime != nil {
		pos = int(*st.CurrentTime)
	}
	target := pos + 30
	if st.Duration != nil && *st.Duration > 0 && float64(target) > *st.Duration {
		target = int(*st.Duration)
	}
	return c.Seek(ctx, target)
}

// PlayNext loads the pending next episode now (GET /play-next - confirm the
// server-armed auto-advance).
func (c *Client) PlayNext(ctx context.Context) (BasicResponse, error) {
	return c.basic(ctx, "/play-next", nil)
}

// CancelNextEpisode vetoes the pending auto-advance (GET /cancel-next-episode).
// The server keeps nextEpisode populated for a manual PlayNext but will not
// auto-load it.
func (c *Client) CancelNextEpisode(ctx context.Context) (BasicResponse, error) {
	return c.basic(ctx, "/cancel-next-episode", nil)
}

// Progress reads the saved position + duration for a media path
// (GET /progress?mediaId=<path>).
func (c *Client) Progress(ctx context.Context, path string) (ProgressResponse, error) {
	v := url.Values{}
	v.Set("mediaId", path)
	var out ProgressResponse
	err := c.do(ctx, "/progress", v, &out)
	return out, err
}

// RecentProgress reads the "Continue watching" list (GET /progress?recent=1).
func (c *Client) RecentProgress(ctx context.Context) (ProgressResponse, error) {
	v := url.Values{}
	v.Set("recent", "1")
	var out ProgressResponse
	err := c.do(ctx, "/progress", v, &out)
	return out, err
}

// SetProgress saves a playback position for a path (GET /set-progress?
// mediaId=<path>&seconds=<pos>). The server also accepts a duration param; it
// is left unset here (the resume store treats it as 0).
func (c *Client) SetProgress(ctx context.Context, path string, pos int) (BasicResponse, error) {
	v := url.Values{}
	v.Set("mediaId", path)
	v.Set("seconds", strconv.Itoa(pos))
	return c.basic(ctx, "/set-progress", v)
}

// Directories lists the watched library roots (GET /directories).
func (c *Client) Directories(ctx context.Context) (DirectoriesResponse, error) {
	var out DirectoriesResponse
	err := c.do(ctx, "/directories", nil, &out)
	return out, err
}

// Browse lists the subdirectories under path (GET /browse?path=...). An empty
// path asks for the user's home directory. The loopback-only gate (T2, refs
// #36) applies server-side; a remote caller gets a 403.
func (c *Client) Browse(ctx context.Context, path string) (BrowseResponse, error) {
	v := url.Values{}
	if path != "" {
		v.Set("path", path)
	}
	var out BrowseResponse
	err := c.do(ctx, "/browse", v, &out)
	return out, err
}

// AddDirectory watches a library directory (GET /directories/add?path=<path>).
// minDurationSec is the per-root minimum video duration filter in seconds
// (0 = no minimum); the server applies its 15-min store default when the
// param is omitted - the client always sends an explicit value.
func (c *Client) AddDirectory(ctx context.Context, path string, minDurationSec int) (BasicResponse, error) {
	v := url.Values{}
	v.Set("path", path)
	v.Set("minDuration", strconv.Itoa(minDurationSec))
	return c.basic(ctx, "/directories/add", v)
}

// SetMinDuration updates a watched library directory's minimum video duration
// (GET /directories/set-min-duration?path=<path>&minDuration=<seconds>) without
// a remove/re-add; 0 clears the minimum. The server re-filters the root in both
// directions: now-short videos drop, newly-qualifying ones are re-imported.
func (c *Client) SetMinDuration(ctx context.Context, path string, minDurationSec int) (BasicResponse, error) {
	v := url.Values{}
	v.Set("path", path)
	v.Set("minDuration", strconv.Itoa(minDurationSec))
	return c.basic(ctx, "/directories/set-min-duration", v)
}

// RemoveDirectory unwatches a library directory (GET /directories/remove?
// path=<path>).
func (c *Client) RemoveDirectory(ctx context.Context, path string) (BasicResponse, error) {
	v := url.Values{}
	v.Set("path", path)
	return c.basic(ctx, "/directories/remove", v)
}

// Rescan triggers a library scan (GET /rescan).
func (c *Client) Rescan(ctx context.Context) (BasicResponse, error) {
	return c.basic(ctx, "/rescan", nil)
}

// Hide durably hides a clip (GET /library/hide?path=<path>): it leaves the
// library now and stays out of every future scan/restart (issue 34).
func (c *Client) Hide(ctx context.Context, path string) (BasicResponse, error) {
	v := url.Values{}
	v.Set("path", path)
	return c.basic(ctx, "/library/hide", v)
}

// Unhide reverses Hide (GET /library/unhide?path=<path>): the clip returns
// on the next scan when it still exists and passes the import filter.
func (c *Client) Unhide(ctx context.Context, path string) (BasicResponse, error) {
	v := url.Values{}
	v.Set("path", path)
	return c.basic(ctx, "/library/unhide", v)
}

// HiddenResponse mirrors the /library/hidden payload (the durable hide
// list, newest first - issue 34).
type HiddenResponse struct {
	Success         bool                   `json:"success"`
	KeystoneID      string                 `json:"keystoneId,omitempty"`
	KeystoneVersion int                    `json:"keystoneVersion,omitempty"`
	Hidden          []keystone.HiddenEntry `json:"hidden"`
}

// Hidden lists the durable hide entries (GET /library/hidden).
func (c *Client) Hidden(ctx context.Context) (HiddenResponse, error) {
	var out HiddenResponse
	err := c.do(ctx, "/library/hidden", nil, &out)
	return out, err
}

// EditFolders opens the desktop library-directories editor (GET /edit-folders).
// Queues up to the server's 10s timeout when no desktop session is attached.
func (c *Client) EditFolders(ctx context.Context) (BasicResponse, error) {
	return c.basic(ctx, "/edit-folders", nil)
}

// ---------------------------------------------------------------------------
// Authorization keys (issue #39)
//
// The key-management routes (/keys* /pair-code) are T3: localhost or an
// admin-scope key. /redeem-code is reachable from remote clients - presenting
// the pairing code IS the credential. The plaintext key is returned exactly
// once; the client stores it and presents it as the Bearer header.
// ---------------------------------------------------------------------------

// KeyResponse is the /keys/issue | /keys/rotate | /redeem-code payload: the
// plaintext key (shown once) plus its keyId.
type KeyResponse struct {
	Success bool   `json:"success"`
	Key     string `json:"key"`
	KeyID   string `json:"keyId"`
}

// KeysResponse is the /keys list payload (metadata only - never tokens).
type KeysResponse struct {
	Success bool               `json:"success"`
	Keys    []keystone.AuthKey `json:"keys"`
}

// PairCodeResponse is the /pair-code payload: the short numeric code plus its
// validity window.
type PairCodeResponse struct {
	Success   bool   `json:"success"`
	Code      string `json:"code"`
	ExpiresIn int    `json:"expiresIn"`
}

// IssueKey mints a key on the host (GET /keys/issue - localhost or admin key
// required). scopes is a comma-separated list; empty defaults to
// manage-folders. The returned plaintext is shown exactly once.
func (c *Client) IssueKey(ctx context.Context, label, platform, deviceID, keystoneID, scopes string, ttlHours int) (KeyResponse, error) {
	v := url.Values{}
	v.Set("label", label)
	if platform != "" {
		v.Set("platform", platform)
	}
	if deviceID != "" {
		v.Set("deviceId", deviceID)
	}
	if keystoneID != "" {
		v.Set("keystoneId", keystoneID)
	}
	if scopes != "" {
		v.Set("scope", scopes)
	}
	if ttlHours > 0 {
		v.Set("ttl", strconv.Itoa(ttlHours))
	}
	var out KeyResponse
	err := c.do(ctx, "/keys/issue", v, &out)
	return out, err
}

// ListKeys lists the issued keys (GET /keys - localhost or admin key).
func (c *Client) ListKeys(ctx context.Context) (KeysResponse, error) {
	var out KeysResponse
	err := c.do(ctx, "/keys", nil, &out)
	return out, err
}

// RevokeKey revokes a key by keyId (GET /keys/revoke - localhost or admin
// key). The key loses its privilege on the very next request.
func (c *Client) RevokeKey(ctx context.Context, keyID string) (BasicResponse, error) {
	v := url.Values{}
	v.Set("keyId", keyID)
	return c.basic(ctx, "/keys/revoke", v)
}

// RotateKey mints a fresh token for an existing keyId (GET /keys/rotate -
// localhost or admin key); the old token dies immediately.
func (c *Client) RotateKey(ctx context.Context, keyID string) (KeyResponse, error) {
	v := url.Values{}
	v.Set("keyId", keyID)
	var out KeyResponse
	err := c.do(ctx, "/keys/rotate", v, &out)
	return out, err
}

// PairCode mints a short numeric pairing code on the host (GET /pair-code -
// localhost or admin key) that maps to a pending key. The owner reads it off
// the host screen and types it into the remote device.
func (c *Client) PairCode(ctx context.Context, label, platform, deviceID, keystoneID, scopes string) (PairCodeResponse, error) {
	v := url.Values{}
	v.Set("label", label)
	if platform != "" {
		v.Set("platform", platform)
	}
	if deviceID != "" {
		v.Set("deviceId", deviceID)
	}
	if keystoneID != "" {
		v.Set("keystoneId", keystoneID)
	}
	if scopes != "" {
		v.Set("scope", scopes)
	}
	var out PairCodeResponse
	err := c.do(ctx, "/pair-code", v, &out)
	return out, err
}

// RedeemCode exchanges a pairing code for the plaintext key (GET
// /redeem-code - the remote phone flow; the code IS the credential, one-time
// and short-lived). On success the key is stored on the client, so subsequent
// calls automatically present it.
func (c *Client) RedeemCode(ctx context.Context, code string) (KeyResponse, error) {
	v := url.Values{}
	v.Set("code", code)
	var out KeyResponse
	err := c.do(ctx, "/redeem-code", v, &out)
	if err == nil && out.Key != "" {
		c.Key = out.Key
	}
	return out, err
}
