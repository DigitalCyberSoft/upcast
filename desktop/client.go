// The keystone HTTP client for the desktop UI — the same API the PWA and
// the mobile apps use. Every call is a plain GET; JSON in, Go structs out.

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type Client struct {
	base string
	id   string       // this client's keystoneId
	hc   *http.Client // fast: polls and quick commands (10s)
	slow *http.Client // slow: join-session / load-media (90s — the TV's
	// 2-13s answer times plus the transcode can exceed 10s)
}

// Status mirrors the /status response (present fields only).
type Status struct {
	Success     bool     `json:"success"`
	KeystoneID  string   `json:"keystoneId"`
	Name        string   `json:"name"`
	IsScanning  bool     `json:"isScanning"`
	SessionID   string   `json:"sessionId"`
	IsPlaying   bool     `json:"isPlaying"`
	MediaTitle  string   `json:"mediaTitle"`
	CurrentTime *float64 `json:"currentTime"`
	Duration    *float64 `json:"duration"`
	Volume      *float64 `json:"volume"`
	Subtitles   *bool    `json:"subtitles"`
	LastSync    int64    `json:"lastSyncDate"`

	// SubtitleStyle is the shared subtitle default style (the server-side
	// SUBTITLE_DEFAULT_STYLES setting — issue #30). The settings dialogs
	// mirror it; local changes are pushed through SetSubtitleStyle.
	SubtitleStyle *SubtitleStyle `json:"subtitleStyle"`

	// Next-episode / auto-play (server-authoritative — see the shared
	// next-episode contract). The server is the sole authority; the client
	// only reflects these and confirms/vetoes via /play-next and
	// /cancel-next-episode.
	MediaID       string       `json:"mediaId"`       // authoritative current path
	NextEpisode   *NextEpisode `json:"nextEpisode"`   // set when a next episode exists
	NextEpisodeIn float64      `json:"nextEpisodeIn"` // seconds until auto-advance (0 = not counting)

	// Quality is the identifier of the currently applied quality preset (nil
	// when none — Original). QualityPresets is the server-provided picker
	// list: only presets that fit the loaded media, marked selected /
	// recommended. The picker renders from this list — no hardcoded menu —
	// and changes quality by re-loading the current media with ?quality=<id>.
	Quality        *string             `json:"quality"`
	QualityPresets []QualityPresetInfo `json:"qualityPresets"`
	// Playlist is the active playlist snapshot (server-owned model — module
	// 71/72 over HTTP); nil when the server has no current playlist or
	// playlists are disabled.
	Playlist *PlaylistStatus `json:"playlist"`
	// DownloadsTCCDenied: macOS denied the first-run ~/Downloads watch (issue
	// #7) — the Settings → Library screen shows a grant nudge instead.
	DownloadsTCCDenied bool `json:"downloadsTccDenied"`
}

// QualityPresetInfo mirrors /status qualityPresets (id + display name +
// marker fields).
type QualityPresetInfo struct {
	ID              string `json:"id"`
	LocalizableName string `json:"localizableName"`
	Original        bool   `json:"original"`
	Recommended     bool   `json:"recommended"`
	Selected        bool   `json:"selected"`
}

// SubtitleStyle mirrors /status subtitleStyle: the size/color/position keys
// of the shared subtitle default style.
type SubtitleStyle struct {
	Size     string `json:"size"`
	Position string `json:"position"`
	Color    string `json:"color"`
}

// NextEpisode is the pending auto-advance target (path + title + base64 art).
type NextEpisode struct {
	Path  string `json:"path"`
	Title string `json:"title"`
	Art   string `json:"art"` // base64 JPEG (same shape as screenshotBase64) or ""
}

// PlaylistSummary is one row of the /playlists list.
type PlaylistSummary struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// PlaylistItem is one row in a playlist document. Exists is stamped by the
// SERVER (os.Stat on the item path — item paths are server paths): items with
// exists:false must be greyed out, never cast.
type PlaylistItem struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Title  string `json:"title"`
	Exists bool   `json:"exists"`
}

// PlaylistDoc is the full /playlists/get payload plus the controller's
// selection + repeat mode.
type PlaylistDoc struct {
	ID         int64          `json:"id"`
	Name       string         `json:"name"`
	Items      []PlaylistItem `json:"items"`
	SelectedID string         `json:"selectedId"`
	RepeatMode string         `json:"repeatMode"`
}

// PlaylistStatus is the /status playlist block (active playlist snapshot).
type PlaylistStatus struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	SelectedID string `json:"selectedId"`
	RepeatMode string `json:"repeatMode"`
}

// Doc mirrors a /library document (any field may be omitted).
type Doc struct {
	Type             string   `json:"type"`
	Path             string   `json:"path"`
	Series           string   `json:"series"`
	Season           string   `json:"season"`
	Episodes         []string `json:"episodes"`
	AirDate          string   `json:"airDate"`
	Part             string   `json:"part"`
	Title            string   `json:"title"`
	Subtitle         string   `json:"subtitle"`
	Year             string   `json:"year"`
	DateAdded        int64    `json:"dateAdded"`
	DateModified     int64    `json:"dateModified"`
	ScreenshotBase64 string   `json:"screenshotBase64"`
}

type Device struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Model   string `json:"model"`
}

type ProgressItem struct {
	Path        string  `json:"path"`
	Progress    float64 `json:"progress"`
	Duration    float64 `json:"duration"`
	LastWatched int64   `json:"lastWatched"`
}

func newClient(base, id string) *Client {
	return &Client{
		base: base,
		id:   id,
		hc:   &http.Client{Timeout: 10 * time.Second},
		slow: &http.Client{Timeout: 90 * time.Second},
	}
}

func newKeystoneID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	f := func(x [16]byte) string {
		s := hex.EncodeToString(x[:])
		return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
	}
	return f(b) + ":" + f(rand16())
}

func rand16() [16]byte {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return b
}

// get fetches a JSON endpoint. keystoneId/keystoneVersion are appended.
func (c *Client) get(path string, out interface{}) error {
	sep := "?"
	if containsAny(path, "?") {
		sep = "&"
	}
	u := c.base + path + sep + "keystoneId=" + url.QueryEscape(c.id) + "&keystoneVersion=2"
	r, err := c.hc.Get(u)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<22))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func containsAny(s, chars string) bool {
	for _, c := range chars {
		for _, d := range s {
			if c == d {
				return true
			}
		}
	}
	return false
}

// SetSubtitleStyle writes the shared subtitle default style (issue #30):
// any subset of size/color/position, empty = unchanged (/subtitle-style).
// The server broadcasts the change, so the cast session and every other
// client converge on the new style.
func (c *Client) SetSubtitleStyle(size, color, position string) error {
	q := url.Values{}
	if size != "" {
		q.Set("size", size)
	}
	if color != "" {
		q.Set("color", color)
	}
	if position != "" {
		q.Set("position", position)
	}
	var j struct {
		Success bool `json:"success"`
	}
	return c.get("/subtitle-style?"+q.Encode(), &j)
}

func (c *Client) Pair() error {
	var j struct {
		Success bool `json:"success"`
	}
	return c.get("/pair?name="+url.QueryEscape("Upcast Desktop"), &j)
}

// ---------------------------------------------------------------------------
// QR pairing (issue #50): the server mints the one-time secret + renders the
// QR (loopback-only endpoints — the desktop always talks to the local
// server). /pair/qr.json carries the payload + the confirm-the-matching-code
// value the screen must show; /pair/qr.png is the QR image itself.
// ---------------------------------------------------------------------------

// QRInfo mirrors the /pair/qr.json envelope.
type QRInfo struct {
	Success   bool     `json:"success"`
	Payload   string   `json:"payload"`
	UpcastURL string   `json:"upcastUrl"`
	Code      string   `json:"code"` // the matching code shown next to the QR
	ExpiresAt int64    `json:"expiresAt"`
	TTL       int      `json:"ttlSeconds"`
	Hosts     []string `json:"hosts"`
	BestHost  string   `json:"bestHost"`
}

// PairQRInfo fetches the QR payload envelope (loopback-only endpoint).
func (c *Client) PairQRInfo() (*QRInfo, error) {
	var q QRInfo
	if err := c.get("/pair/qr.json", &q); err != nil {
		return nil, err
	}
	if !q.Success {
		return nil, fmt.Errorf("pair/qr.json refused")
	}
	return &q, nil
}

// PairQRPNG fetches the rendered QR image (loopback-only endpoint).
func (c *Client) PairQRPNG() ([]byte, error) {
	u := c.base + "/pair/qr.png?keystoneId=" + url.QueryEscape(c.id) + "&keystoneVersion=2"
	r, err := c.hc.Get(u)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pair/qr.png → HTTP %d", r.StatusCode)
	}
	return io.ReadAll(io.LimitReader(r.Body, 1<<20))
}

// PairedDevInfo is one entry of the revocable paired-devices registry.
type PairedDevInfo struct {
	Name     string `json:"name"`
	Platform string `json:"platform,omitempty"`
	DeviceID string `json:"deviceId"`
	KeyID    string `json:"keyId,omitempty"` // #39 seam ("" until durable keys)
	PairedAt string `json:"pairedAt,omitempty"`
	Revoked  bool   `json:"revoked"`
}

// PairedDevices lists the paired-devices registry (loopback-only endpoint).
func (c *Client) PairedDevices() ([]PairedDevInfo, error) {
	var j struct {
		Success bool            `json:"success"`
		Devices []PairedDevInfo `json:"devices"`
	}
	if err := c.get("/paired-devices", &j); err != nil {
		return nil, err
	}
	if !j.Success {
		return nil, fmt.Errorf("paired-devices refused")
	}
	return j.Devices, nil
}

// RevokeDevice marks a paired device revoked (loopback-only endpoint).
func (c *Client) RevokeDevice(deviceID string) error {
	b, err := json.Marshal(map[string]string{"deviceId": deviceID})
	if err != nil {
		return err
	}
	r, err := c.hc.Post(c.base+"/paired-devices/revoke", "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer r.Body.Close()
	var j struct {
		Success bool `json:"success"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&j); err != nil {
		return err
	}
	if !j.Success {
		return fmt.Errorf("revoke refused")
	}
	return nil
}

func (c *Client) Status() (*Status, error) {
	var s Status
	if err := c.get("/status", &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// Diagnostics fetches the server's /diagnostics bundle (issue #108) as plain
// text — the redacted "Report a problem" report the user attaches to a GitHub
// issue. Unlike the JSON endpoints it returns the raw text body (no keystone
// params needed; the endpoint is TierRead and reachable from loopback).
func (c *Client) Diagnostics() (string, error) {
	// The slow client: /diagnostics runs a short LAN cast discovery, so it can
	// take a few seconds — well within the slow timeout, past the 10s fast one.
	r, err := c.slow.Get(c.base + "/diagnostics")
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return "", fmt.Errorf("diagnostics: HTTP %d", r.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<22))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (c *Client) Library() ([]Doc, error) {
	var j struct {
		Success bool  `json:"success"`
		Changes []Doc `json:"changes"`
	}
	if err := c.get("/library?forceFullSync=1", &j); err != nil {
		return nil, err
	}
	if !j.Success {
		return nil, fmt.Errorf("library sync failed")
	}
	return j.Changes, nil
}

func (c *Client) Devices() ([]Device, error) {
	var j struct {
		Success bool     `json:"success"`
		Devices []Device `json:"devices"`
	}
	if err := c.get("/devices", &j); err != nil {
		return nil, err
	}
	if !j.Success {
		return nil, fmt.Errorf("device discovery unavailable")
	}
	return j.Devices, nil
}

// Folder is a watched library root with its per-root minimum video duration
// (import filter). MinDuration is in SECONDS (0 = no minimum); the UI collects
// and shows it in minutes. It decodes the /directories "folders" array.
type Folder struct {
	Path        string `json:"path"`
	MinDuration int    `json:"minDuration"` // seconds; 0 = no minimum
}

// Directories returns the watched roots with their per-root minimum duration.
// It prefers the new "folders" array (path + minDuration in seconds) and falls
// back to the legacy "directories" string list (no minimum) against an older
// server that predates the import-filter feature.
func (c *Client) Directories() ([]Folder, error) {
	var j struct {
		Success     bool     `json:"success"`
		Folders     []Folder `json:"folders"`
		Directories []string `json:"directories"`
	}
	if err := c.get("/directories", &j); err != nil {
		return nil, err
	}
	if !j.Success {
		return nil, fmt.Errorf("directories unavailable")
	}
	if len(j.Folders) > 0 {
		return j.Folders, nil
	}
	// Legacy server: map the plain string list to folders with no minimum.
	out := make([]Folder, 0, len(j.Directories))
	for _, p := range j.Directories {
		out = append(out, Folder{Path: p})
	}
	return out, nil
}

// AddDirectory watches dir with a per-root minimum video duration in SECONDS
// (0 = no minimum). The seconds value is always sent explicitly.
func (c *Client) AddDirectory(dir string, minDurationSec int) error {
	var j struct {
		Success bool `json:"success"`
	}
	return c.get("/directories/add?path="+url.QueryEscape(dir)+
		"&minDuration="+strconv.Itoa(minDurationSec), &j)
}

// SetMinDuration edits a watched root's minimum video duration in SECONDS
// (0 = no minimum) without a remove/re-add.
func (c *Client) SetMinDuration(dir string, minDurationSec int) error {
	var j struct {
		Success bool `json:"success"`
	}
	return c.get("/directories/set-min-duration?path="+url.QueryEscape(dir)+
		"&minDuration="+strconv.Itoa(minDurationSec), &j)
}

func (c *Client) RemoveDirectory(dir string) error {
	var j struct {
		Success bool `json:"success"`
	}
	return c.get("/directories/remove?path="+url.QueryEscape(dir), &j)
}

// HiddenItem is one durable hide-list entry (issue 34) as served by
// /library/hidden.
type HiddenItem struct {
	Path       string `json:"path"`
	Basename   string `json:"basename"`
	Size       int64  `json:"size"`
	DateHidden int64  `json:"dateHidden"`
}

// HiddenFiles lists the durable hide entries (newest first).
func (c *Client) HiddenFiles() ([]HiddenItem, error) {
	var j struct {
		Success bool         `json:"success"`
		Hidden  []HiddenItem `json:"hidden"`
	}
	if err := c.get("/library/hidden", &j); err != nil {
		return nil, err
	}
	if !j.Success {
		return nil, fmt.Errorf("hidden files unavailable")
	}
	return j.Hidden, nil
}

// HideFromLibrary durably hides a clip (issue 34): it leaves the library now
// and stays hidden across rescans/restarts (the server's hide list).
func (c *Client) HideFromLibrary(path string) error {
	var j struct {
		Success bool `json:"success"`
	}
	return c.get("/library/hide?path="+url.QueryEscape(path), &j)
}

// Unhide reverses HideFromLibrary: the clip returns on the next scan when it
// still exists and passes the import filter.
func (c *Client) Unhide(path string) error {
	var j struct {
		Success bool `json:"success"`
	}
	return c.get("/library/unhide?path="+url.QueryEscape(path), &j)
}

func (c *Client) Rescan() error {
	var j struct {
		Success bool `json:"success"`
	}
	return c.get("/rescan", &j)
}

func (c *Client) JoinSession(device string) error {
	var j struct {
		Success bool `json:"success"`
	}
	if err := c.slowGet("/join-session?sessionId="+url.QueryEscape(c.id)+
		"&device="+url.QueryEscape(device), &j); err != nil {
		return err
	}
	if !j.Success {
		return fmt.Errorf("join failed")
	}
	return nil
}

// LoadMedia loads path at startTime. quality is a preset identifier from
// /status.qualityPresets ("" = Original / no preset — current behavior); it is
// appended only when non-empty so old servers and the default path are
// unaffected.
func (c *Client) LoadMedia(path string, startTime float64, quality string) error {
	var j struct {
		Success bool `json:"success"`
	}
	u := "/load-media?mediaId=" + url.QueryEscape(path) +
		"&startTime=" + strconv.Itoa(int(startTime))
	if quality != "" {
		u += "&quality=" + url.QueryEscape(quality)
	}
	return c.slowGet(u, &j)
}

// slowGet fetches a JSON endpoint with the slow (90s) client.
func (c *Client) slowGet(path string, out interface{}) error {
	sep := "?"
	if containsAny(path, "?") {
		sep = "&"
	}
	u := c.base + path + sep + "keystoneId=" + url.QueryEscape(c.id) + "&keystoneVersion=2"
	r, err := c.slow.Get(u)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<22))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// Transport helpers answer {success:...}; a false success or error both fail.
func (c *Client) command(path string) error {
	var j struct {
		Success bool `json:"success"`
	}
	if err := c.get(path, &j); err != nil {
		return err
	}
	if !j.Success {
		return fmt.Errorf("command rejected")
	}
	return nil
}

func (c *Client) Play() error { return c.command("/play") }
func (c *Client) Pause() error {
	return c.command("/pause")
}
func (c *Client) Stop() error { return c.command("/stop") }
func (c *Client) Seek(seconds float64) error {
	return c.command("/seek?seconds=" + strconv.FormatFloat(seconds, 'f', 2, 64))
}
func (c *Client) Volume(level float64) error {
	return c.command("/volume?level=" + strconv.FormatFloat(level, 'f', 2, 64))
}
func (c *Client) Tracks(on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	return c.command("/tracks?on=" + v)
}

// TrackInfo is one /track-list entry — a subtitle or audio track with its
// selection/switchability state (index is the entry's position; clients may
// select via ?index= too).
type TrackInfo struct {
	Index      int    `json:"index"`
	Identifier string `json:"identifier"`
	Language   string `json:"language"`
	Codec      string `json:"codec"`
	Title      string `json:"title"`
	Supported  bool   `json:"supported"`
	Selected   bool   `json:"selected"`
}

// TrackList returns the loaded media's subtitle and audio tracks (the
// language dialog's picker data). Nil slices when nothing is loaded.
func (c *Client) TrackList() (subtitle, audio []TrackInfo, err error) {
	var j struct {
		Success  bool        `json:"success"`
		Subtitle []TrackInfo `json:"subtitle"`
		Audio    []TrackInfo `json:"audio"`
	}
	if err := c.get("/track-list", &j); err != nil {
		return nil, nil, err
	}
	if !j.Success {
		return nil, nil, nil
	}
	return j.Subtitle, j.Audio, nil
}

// SelectSubtitle selects a subtitle track by identifier ("" or "off"
// disables).
func (c *Client) SelectSubtitle(identifier string) error {
	return c.command("/select-subtitle?identifier=" + url.QueryEscape(identifier))
}

// SelectAudio switches the loaded media's audio track (only transcoding
// sources support it; direct sources are rejected server-side).
func (c *Client) SelectAudio(identifier string) error {
	return c.command("/select-audio?identifier=" + url.QueryEscape(identifier))
}

// PlayNext immediately loads the pending next episode (server-driven — the
// server already knows the next path). Part of the next-episode contract.
func (c *Client) PlayNext() error { return c.command("/play-next") }

// CancelNextEpisode cancels the pending auto-advance for this session; the
// server keeps NextEpisode populated so a manual "Play next" is still offered.
func (c *Client) CancelNextEpisode() error { return c.command("/cancel-next-episode") }

// --- playlists -----------------------
// The playlists live on the SERVER — one model shared with the PWA and the
// old browser UI (socket RPCs). These wrappers mutate the same
// PlaylistController the socket RPCs drive; whole-document updates are
// last-writer-wins.

func (c *Client) Playlists() ([]PlaylistSummary, error) {
	var j struct {
		Success   bool              `json:"success"`
		Playlists []PlaylistSummary `json:"playlists"`
	}
	if err := c.get("/playlists", &j); err != nil {
		return nil, err
	}
	if !j.Success {
		return nil, fmt.Errorf("playlists unavailable")
	}
	return j.Playlists, nil
}

func (c *Client) Playlist(id int64) (*PlaylistDoc, error) {
	var j struct {
		Success  bool         `json:"success"`
		Playlist *PlaylistDoc `json:"playlist"`
	}
	if err := c.get("/playlists/get?id="+strconv.FormatInt(id, 10), &j); err != nil {
		return nil, err
	}
	if !j.Success || j.Playlist == nil {
		return nil, fmt.Errorf("playlist unavailable")
	}
	return j.Playlist, nil
}

func (c *Client) CreatePlaylist(name string) (*PlaylistDoc, error) {
	var j struct {
		Success  bool         `json:"success"`
		Playlist *PlaylistDoc `json:"playlist"`
	}
	if err := c.get("/playlists/create?name="+url.QueryEscape(name), &j); err != nil {
		return nil, err
	}
	if !j.Success || j.Playlist == nil {
		return nil, fmt.Errorf("create failed")
	}
	return j.Playlist, nil
}

// UpdatePlaylist replaces a playlist's name and/or items (rename + add +
// remove-item + reorder in one). An empty name keeps the stored name; nil
// items keep the stored items. The whole JSON items blob is URL-escaped
// (paths may contain spaces, backslashes, unicode).
func (c *Client) UpdatePlaylist(id int64, name string, items []PlaylistItem) error {
	path := "/playlists/update?id=" + strconv.FormatInt(id, 10)
	if name != "" {
		path += "&name=" + url.QueryEscape(name)
	}
	if items != nil {
		b, _ := json.Marshal(items)
		path += "&items=" + url.QueryEscape(string(b))
	}
	var j struct {
		Success bool `json:"success"`
	}
	if err := c.get(path, &j); err != nil {
		return err
	}
	if !j.Success {
		return fmt.Errorf("update rejected")
	}
	return nil
}

func (c *Client) RemovePlaylist(id int64) error {
	return c.command("/playlists/remove?id=" + strconv.FormatInt(id, 10))
}

func (c *Client) SelectPlaylist(id int64) error {
	return c.command("/playlists/select?id=" + strconv.FormatInt(id, 10))
}

// SelectPlaylistItem anchors the server-owned selection on the active
// playlist ("play from here") so next/prev walk this playlist.
func (c *Client) SelectPlaylistItem(itemID string) error {
	return c.command("/playlists/select-item?id=" + url.QueryEscape(itemID))
}

func (c *Client) SetPlaylistRepeatMode(mode string) error {
	return c.command("/playlists/repeat-mode?mode=" + mode)
}

func (c *Client) ProgressRecent() ([]ProgressItem, error) {
	var j struct {
		Success bool           `json:"success"`
		Recent  []ProgressItem `json:"recent"`
	}
	if err := c.get("/progress?recent=1", &j); err != nil {
		return nil, err
	}
	if !j.Success {
		return nil, fmt.Errorf("progress unavailable")
	}
	return j.Recent, nil
}

func (c *Client) Progress(path string) (float64, error) {
	var j struct {
		Success  bool    `json:"success"`
		Progress float64 `json:"progress"`
	}
	if err := c.get("/progress?mediaId="+url.QueryEscape(path), &j); err != nil {
		return 0, err
	}
	if !j.Success {
		return 0, nil
	}
	return j.Progress, nil
}

func (c *Client) SetProgress(path string, seconds, duration float64) {
	var j struct {
		Success bool `json:"success"`
	}
	_ = c.get("/set-progress?mediaId="+url.QueryEscape(path)+
		"&seconds="+strconv.FormatFloat(seconds, 'f', 0, 64)+
		"&duration="+strconv.FormatFloat(duration, 'f', 0, 64), &j)
}

// --- authorization keys (issue #39) --------------------------------------------
// The desktop runs on the server host (loopback), so the tier gate gives it
// full access without a key. These endpoints let it manage the keys it hands
// to remote devices (the phone/PWA's "Authorized devices" flow): issue/revoke
// keys and mint short pairing codes the remote device redeems.

// AuthKey mirrors the /keys list entry — metadata only, never the plaintext.
type AuthKey struct {
	KeyID       string   `json:"keyId"`
	Label       string   `json:"label"`
	KeystoneID  string   `json:"keystoneId,omitempty"`
	Platform    string   `json:"platform,omitempty"`
	DeviceID    string   `json:"deviceId,omitempty"`
	Scopes      []string `json:"scopes"`
	DateAdded   int64    `json:"pairedAt"`
	DateExpires int64    `json:"dateExpires,omitempty"`
	LastUsed    int64    `json:"lastSeen,omitempty"`
	Revoked     bool     `json:"revoked"`
}

// Keys lists the issued authorization keys.
func (c *Client) Keys() ([]AuthKey, error) {
	var j struct {
		Success bool      `json:"success"`
		Keys    []AuthKey `json:"keys"`
	}
	if err := c.get("/keys", &j); err != nil {
		return nil, err
	}
	if !j.Success {
		return nil, fmt.Errorf("keys unavailable")
	}
	return j.Keys, nil
}

// IssueKey mints a key for the given device (scopes defaults to
// manage-folders on the server when blank) and returns the plaintext — shown
// to the owner exactly once.
func (c *Client) IssueKey(label, platform, deviceID, keystoneID, scopes string) (key, keyID string, err error) {
	var j struct {
		Success bool   `json:"success"`
		Key     string `json:"key"`
		KeyID   string `json:"keyId"`
	}
	q := "/keys/issue?label=" + url.QueryEscape(label)
	if platform != "" {
		q += "&platform=" + url.QueryEscape(platform)
	}
	if deviceID != "" {
		q += "&deviceId=" + url.QueryEscape(deviceID)
	}
	if keystoneID != "" {
		q += "&keystoneId=" + url.QueryEscape(keystoneID)
	}
	if scopes != "" {
		q += "&scope=" + url.QueryEscape(scopes)
	}
	if err := c.get(q, &j); err != nil {
		return "", "", err
	}
	if !j.Success {
		return "", "", fmt.Errorf("key issue refused")
	}
	return j.Key, j.KeyID, nil
}

// RevokeKey revokes a key by keyId — it loses its privilege on the next
// request and falls back to the remote read/control cap.
func (c *Client) RevokeKey(keyID string) error {
	var j struct {
		Success bool `json:"success"`
	}
	return c.get("/keys/revoke?keyId="+url.QueryEscape(keyID), &j)
}

// PairCode mints a 6-digit pairing code (10-minute TTL, one-time) that a
// remote device redeems at /redeem-code for a manage-folders key.
func (c *Client) PairCode(label, platform, deviceID, keystoneID string) (code string, expiresIn int, err error) {
	var j struct {
		Success   bool   `json:"success"`
		Code      string `json:"code"`
		ExpiresIn int    `json:"expiresIn"`
	}
	q := "/pair-code?label=" + url.QueryEscape(label)
	if platform != "" {
		q += "&platform=" + url.QueryEscape(platform)
	}
	if deviceID != "" {
		q += "&deviceId=" + url.QueryEscape(deviceID)
	}
	if keystoneID != "" {
		q += "&keystoneId=" + url.QueryEscape(keystoneID)
	}
	if err := c.get(q, &j); err != nil {
		return "", 0, err
	}
	if !j.Success {
		return "", 0, fmt.Errorf("pairing code refused")
	}
	return j.Code, j.ExpiresIn, nil
}
