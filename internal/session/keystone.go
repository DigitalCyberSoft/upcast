package session

// keystone.go wires the keystone mobile API (internal/keystone) over the
// store/library packages and implements the keystone.DesktopSession interface
// with the protocol session (desktopInstance; the pairing flow uses the pairWithDevice server->client RPC the UI's pair dialog answers).

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// --- keystone.Settings --------------------------------------------------------

type ksSettings struct{ s *store.Settings }

func (k *ksSettings) Get(key string) (string, error) {
	v, err := k.s.Get(key)
	if err != nil {
		return "", err
	}
	switch t := v.(type) {
	case string:
		return t, nil
	case nil:
		return "", nil
	default:
		// Object-valued settings (SUBTITLE_DEFAULT_STYLES is a {size,
		// position, color} map) reach the string surface JSON-encoded, so
		// keystone callers can parse them back (issue #30).
		b, err := json.Marshal(t)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

func (k *ksSettings) Set(key string, value interface{}) error { return k.s.Set(key, value) }

func (k *ksSettings) IsValidKey(key string) bool { return k.s.IsValidKey(key) }

// GetBool reads a boolean-typed setting (the store's typed Get returns the
// JSON-decoded value; anything that is not a bool reports false).
func (k *ksSettings) GetBool(key string) (bool, error) {
	v, err := k.s.Get(key)
	if err != nil {
		return false, err
	}
	b, ok := v.(bool)
	if !ok {
		return false, nil
	}
	return b, nil
}

// --- rtc.SettingsStore ---------------------------------------------------------

// rtcSettings adapts the store settings to the RTC surface's SettingsStore
// (identity + authorized-pubkey allow-list persistence).
type rtcSettings struct{ s *store.Settings }

func (r *rtcSettings) Get(key string) (string, error) {
	v, err := r.s.Get(key)
	if err != nil {
		return "", err
	}
	str, _ := v.(string)
	return str, nil
}

func (r *rtcSettings) Set(key, value string) error { return r.s.Set(key, value) }

// --- keystone.DeviceStore -----------------------------------------------------

type ksDevices struct{ d *store.Devices }

func (k *ksDevices) AddDevice(keystoneID string) error { return k.d.AddDevice(keystoneID) }

func (k *ksDevices) RemoveDevice(keystoneID string) error { return k.d.RemoveDevice(keystoneID) }

func (k *ksDevices) GetDevice(keystoneID string) (*keystone.Device, error) {
	dev, found, err := k.d.GetDevice(keystoneID)
	if err != nil || !found {
		return nil, err
	}
	return &keystone.Device{
		KeystoneID:       dev.KeystoneID,
		TotalChangeCount: dev.TotalChangeCount,
		NeedsRefresh:     dev.NeedsRefresh,
		DateAdded:        dev.DateAdded,
	}, nil
}

func (k *ksDevices) GetDeviceChangeCount(keystoneID string) (int64, error) {
	n, err := k.d.GetDeviceChangeCount(keystoneID)
	return int64(n), err
}

func (k *ksDevices) GetDeviceChanges(keystoneID string) ([]*keystone.Change, error) {
	changes, err := k.d.GetDeviceChanges(keystoneID)
	if err != nil {
		return nil, err
	}
	out := make([]*keystone.Change, 0, len(changes))
	for _, c := range changes {
		doc := c.Document
		// The store round-trips documents as JSON maps; the keystone sync
		// expects typed docs: *keystone.LibraryDoc for CREATED/MODIFIED,
		// *keystone.MovedDoc for MOVED (issue #38).
		if m, ok := doc.(map[string]interface{}); ok {
			b, merr := json.Marshal(m)
			if merr != nil {
				continue
			}
			switch c.ChangeType {
			case string(store.ChangeTypeMoved):
				var md keystone.MovedDoc
				if merr := json.Unmarshal(b, &md); merr == nil {
					doc = &md
				}
			default:
				var ld keystone.LibraryDoc
				if merr := json.Unmarshal(b, &ld); merr == nil {
					doc = &ld
				}
			}
		}
		out = append(out, &keystone.Change{
			ID:          strconv.FormatInt(c.ID, 10),
			ChangeType:  c.ChangeType,
			DateChanged: c.DateChanged,
			Document:    doc,
		})
	}
	return out, nil
}

func (k *ksDevices) ClearChanges(changes []*keystone.Change) error {
	ids := make([]int64, 0, len(changes))
	for _, c := range changes {
		if n, err := strconv.ParseInt(c.ID, 10, 64); err == nil {
			ids = append(ids, n)
		}
	}
	return k.d.ClearChanges(ids)
}

func (k *ksDevices) SetDeviceNeedsRefresh(keystoneID string, needsRefresh bool) error {
	return k.d.SetDeviceNeedsRefresh(keystoneID, needsRefresh)
}

func (k *ksDevices) SetDeviceTotalChangeCount(keystoneID string, count int64) error {
	return k.d.SetDeviceTotalChangeCount(keystoneID, count)
}

func (k *ksDevices) SubscribeChanges(keystoneID string) (<-chan struct{}, func()) {
	return k.d.SubscribeChanges(keystoneID)
}

// --- keystone.AuthStore (issue #39) -------------------------------------------

// ksAuth adapts the store's authorization-key DB to the keystone interface
// (the tier gate's key check + the /keys* management endpoints).
type ksAuth struct{ a *store.AuthKeys }

func (k *ksAuth) Issue(label, keystoneID, platform, deviceID string, scopes []string, ttl time.Duration) (string, keystone.AuthKey, error) {
	plaintext, key, err := k.a.Issue(label, keystoneID, platform, deviceID, scopes, ttl)
	return plaintext, mapAuthKey(key), err
}

func (k *ksAuth) List() ([]keystone.AuthKey, error) {
	keys, err := k.a.List()
	if err != nil {
		return nil, err
	}
	out := make([]keystone.AuthKey, 0, len(keys))
	for _, kk := range keys {
		out = append(out, mapAuthKey(kk))
	}
	return out, nil
}

func (k *ksAuth) LookupByToken(plaintext string) (*keystone.AuthKey, error) {
	kk, err := k.a.LookupByToken(plaintext)
	if err != nil || kk == nil {
		return nil, err
	}
	m := mapAuthKey(*kk)
	return &m, nil
}

func (k *ksAuth) GetByID(keyID string) (*keystone.AuthKey, error) {
	kk, err := k.a.GetByID(keyID)
	if err != nil || kk == nil {
		return nil, err
	}
	m := mapAuthKey(*kk)
	return &m, nil
}

func (k *ksAuth) Revoke(keyID string) error { return k.a.Revoke(keyID) }

func (k *ksAuth) Rotate(keyID string) (string, error) { return k.a.Rotate(keyID) }

func (k *ksAuth) Touch(keyID string) error { return k.a.Touch(keyID) }

func (k *ksAuth) ByKeystoneID(keystoneID string) ([]keystone.AuthKey, error) {
	keys, err := k.a.ByKeystoneID(keystoneID)
	if err != nil {
		return nil, err
	}
	out := make([]keystone.AuthKey, 0, len(keys))
	for _, kk := range keys {
		out = append(out, mapAuthKey(kk))
	}
	return out, nil
}

// mapAuthKey converts a store record to the keystone API shape (metadata
// only - the token hash is never exposed).
func mapAuthKey(k store.AuthKey) keystone.AuthKey {
	return keystone.AuthKey{
		KeyID:       k.KeyID,
		Label:       k.Label,
		KeystoneID:  k.KeystoneID,
		Platform:    k.Platform,
		DeviceID:    k.DeviceID,
		Scopes:      k.Scopes,
		DateAdded:   k.DateAdded,
		DateExpires: k.DateExpires,
		LastUsed:    k.LastUsed,
		Revoked:     k.Revoked,
	}
}

// --- keystone.Library ---------------------------------------------------------

type ksLibrary struct{ l *library.MediaLibrary }

func (k *ksLibrary) IsScanning() bool { return k.l.IsBusy() }

func (k *ksLibrary) GetWatchedDirectories() ([]string, error) {
	return k.l.GetWatchedDirectories()
}

func (k *ksLibrary) GetWatchedDirectoryInfos() ([]keystone.WatchedDir, error) {
	infos, err := k.l.WatchedDirectoryInfos()
	if err != nil {
		return nil, err
	}
	out := make([]keystone.WatchedDir, 0, len(infos))
	for _, in := range infos {
		out = append(out, keystone.WatchedDir{Path: in.Path, MinDuration: in.MinDuration})
	}
	return out, nil
}

// AddDirectory watches dir. minDurationSec < 0 leaves the store default in
// effect; >= 0 stores it explicitly (0 = no minimum).
func (k *ksLibrary) AddDirectory(dir string, minDurationSec int) error {
	if minDurationSec < 0 {
		return k.l.AddDirectory(dir)
	}
	return k.l.AddDirectoryWithMinDuration(dir, minDurationSec)
}

func (k *ksLibrary) SetMinDuration(dir string, minDurationSec int) error {
	return k.l.SetMinDuration(dir, minDurationSec)
}

func (k *ksLibrary) RemoveDirectory(dir string) error { return k.l.RemoveDirectory(dir) }

// HideByPath/UnhideByPath/ListHidden adapt the durable hide list (issue 34)
// to the keystone Library interface (/library/hide, /library/unhide,
// /library/hidden). The MediaLibrary owns the journal entries (DELETED on
// hide, CREATED on unhide) so remote devices stay in sync.
func (k *ksLibrary) HideByPath(path string) error { return k.l.HideByPath(path) }

func (k *ksLibrary) UnhideByPath(path string) error { return k.l.UnhideByPath(path) }

func (k *ksLibrary) ListHidden() ([]keystone.HiddenEntry, error) {
	entries, err := k.l.ListHidden()
	if err != nil {
		return nil, err
	}
	out := make([]keystone.HiddenEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, keystone.HiddenEntry{
			Path:       e.Path,
			Basename:   e.Basename,
			Size:       e.Size,
			DateHidden: e.DateHidden,
		})
	}
	return out, nil
}

func (k *ksLibrary) ScanProgress() keystone.ScanProgress {
	// The scanner reports int64 counters; tolerate float64 too.
	toInt := func(v interface{}) int64 {
		switch n := v.(type) {
		case int64:
			return n
		case int:
			return int64(n)
		case float64:
			return int64(n)
		case json.Number:
			i, _ := n.Int64()
			return i
		}
		return 0
	}
	m := k.l.ScanProgress()
	return keystone.ScanProgress{
		TotalMediaFiles:  toInt(m["totalMediaFiles"]),
		TotalFiles:       toInt(m["totalFiles"]),
		TotalDirectories: toInt(m["totalDirectories"]),
		ScanTime:         toInt(m["scanTime"]),
	}
}

func (k *ksLibrary) LastSyncDate() int64 { return k.l.LastScanTime() }

func (k *ksLibrary) ScanByPriority() { _ = k.l.ScanByPriority(library.PriorityUnlikely) }
func (k *ksLibrary) WatcherStats() keystone.WatcherStats {
	s := k.l.WatcherStats()
	return keystone.WatcherStats{Watched: s.Watched, Cap: s.Cap, CapHit: s.CapHit, OSLimitHit: s.OSLimitHit}
}

func (k *ksLibrary) GetLibraryList() ([]*keystone.LibraryDoc, error) {
	docs, err := k.l.GetLibraryList()
	if err != nil {
		return nil, err
	}
	out := make([]*keystone.LibraryDoc, 0, len(docs))
	for _, d := range docs {
		out = append(out, libraryDocFromStore(d))
	}
	return out, nil
}

// Readiness implements keystone.Library (issue #43): the live in-progress
// streaming snapshot for one item.
func (k *ksLibrary) Readiness(path string) (keystone.InProgressStream, bool) {
	rs, ok := k.l.Readiness(path)
	if !ok {
		return keystone.InProgressStream{}, false
	}
	return keystone.InProgressStream{
		InProgress:    rs.InProgress,
		Streamable:    rs.Streamable,
		Sequential:    rs.Sequential,
		Readiness:     rs.ReadinessPct,
		EtaSeconds:    rs.EtaSeconds,
		FrontierBytes: rs.FrontierBytes,
		Size:          rs.Size,
		RateBps:       rs.RateBps,
	}, true
}

// incompleteRecheckWindowMs bounds the serve-time incomplete-download stat to
// docs written recently: an active download keeps its dateModified fresh (the
// scanner re-diffs a downloading folder every few minutes), so a week is ample
// headroom while an established library of old complete titles is never stat'd.
const incompleteRecheckWindowMs = int64(7 * 24 * 60 * 60 * 1000)

// libraryDocFromStore converts a store library doc to the keystone wire
// shape (the /library docs the PWA renders).
func libraryDocFromStore(d store.Doc) *keystone.LibraryDoc {
	doc := &keystone.LibraryDoc{
		Type:           d.GetString("type"),
		Path:           d.GetString("path"),
		Series:         d.GetString("series"),
		NormalizedName: d.GetString("normalizedName"),
		Season:         d.GetString("season"),
		Episodes:       stringSlice(d["episodes"]),
		AirDate:        d.GetString("airDate"),
		Part:           d.GetString("part"),
		Title:          d.GetString("title"),
		Subtitle:       d.GetString("subtitle"),
		Year:           d.GetString("year"),
		DateAdded:      d.GetInt64("dateAdded"),
		DateModified:   d.GetInt64("dateModified"),
		EpisodeTitle:   d.GetString("episodeTitle"),
		Confidence:     d.GetString("confidence"),
		Description:    d.GetString("description"),
		IMDbID:         imdbFromDoc(d),
		// Issue #43: carry the in-progress streaming fields verbatim
		// (discovery-time snapshot; live values come from /status).
		InProgress:    d.GetBool("inProgress"),
		Streamable:    d.GetBool("streamable"),
		Sequential:    d.GetBool("sequential"),
		Readiness:     d.GetFloat("readiness"),
		EtaSeconds:    d.GetInt64("etaSeconds"),
		FrontierBytes: d.GetInt64("frontierBytes"),
		Broken:        d.GetString("broken"),
	}
	// Reconcile the stored in-progress flag with the file's LIVE completeness - one cheap
	// stat (isSparse) settles a doc that is stale in EITHER direction:
	//   - flagged downloading but the file finished (the completion watcher missed it, or a
	//     completed torrent still seeds a frontier): DROP the flag, so a finished title
	//     never shows as downloading.
	//   - NOT flagged but the file is an incomplete download: SET it (not streamable). A
	//     non-sequential torrent lands its pieces out of order, so FrontierFor declines it
	//     and nothing marked it downloading - yet the file looks complete and playing it
	//     reads the not-yet-downloaded holes back as zeros, crashing the decoder mid-file
	//     ("crashing at 8% for no reason"). Surfacing it downloading shows the badge +
	//     Downloading tab and refuses play instead.
	// Only in-progress docs and RECENTLY-written movie/show docs are stat'd, so an
	// established library of complete titles pays nothing.
	switch {
	case doc.InProgress && !library.FileIncomplete(doc.Path):
		doc.InProgress, doc.Streamable, doc.Sequential = false, false, false
		doc.Readiness, doc.EtaSeconds, doc.FrontierBytes = 0, 0, 0
	case !doc.InProgress && (doc.Type == "movie" || doc.Type == "show") &&
		time.Now().UnixMilli()-doc.DateModified < incompleteRecheckWindowMs &&
		library.FileIncomplete(doc.Path):
		doc.InProgress, doc.Streamable = true, false
	}
	// A stored "broken" flag is re-judged live (cached per size+mtime): a download that
	// was still landing when it was judged, or one that has since finished, is not damaged.
	if doc.Broken != "" {
		if doc.InProgress {
			doc.Broken = ""
		} else {
			doc.Broken = library.BrokenNow(doc.Path)
		}
	}
	return doc
}

// imdbFromDoc pulls the resolved IMDb id (ttNNNN) out of a store doc's "ids"
// map (the provider writes it under the "cinemeta" key). Handles both the
// map[string]string and map[string]interface{} shapes. "" when unresolved.
func imdbFromDoc(d store.Doc) string {
	raw, ok := d["ids"]
	if !ok {
		return ""
	}
	pick := func(m map[string]string) string {
		for _, k := range []string{"cinemeta", "imdb", "imdb_id"} {
			if v := m[k]; strings.HasPrefix(v, "tt") {
				return v
			}
		}
		for _, v := range m {
			if strings.HasPrefix(v, "tt") {
				return v
			}
		}
		return ""
	}
	switch m := raw.(type) {
	case map[string]string:
		return pick(m)
	case map[string]interface{}:
		mm := make(map[string]string, len(m))
		for k, v := range m {
			if s, ok2 := v.(string); ok2 {
				mm[k] = s
			}
		}
		return pick(mm)
	}
	return ""
}

// GetFirstUnwatchedEpisode resolves the "Watch All" start path through the
// MediaLibrary's store resolver (series order + FULL progress store).
func (k *ksLibrary) GetFirstUnwatchedEpisode(probe keystone.WatchedProber, normalizedName, season string) (*keystone.LibraryDoc, bool, error) {
	doc, found, err := k.l.GetFirstUnwatchedEpisode(probe, normalizedName, season)
	if err != nil || !found {
		return nil, found, err
	}
	return libraryDocFromStore(doc), true, nil
}

func stringSlice(v interface{}) []string {
	arr, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// --- keystone.ProgressStore ----------------------------------------------------

// ksProgress adapts the store's progress DB to the keystone
// interface (the /progress and /set-progress endpoints - cross-device
// watched/resume).
type ksProgress struct{ p *store.Progress }

func (k *ksProgress) GetFileProgress(path string) (progress, duration float64, err error) {
	return k.p.GetFileProgress(path)
}

// GetFileRecord hands the store's full record (with lastWatched) to Watch All's watched.Expand.
func (k *ksProgress) GetFileRecord(path string) (progress, duration float64, lastWatched int64, found bool, err error) {
	return k.p.GetFileRecord(path)
}

func (k *ksProgress) SetFileProgress(path string, progress, duration float64) error {
	return k.p.SetFileProgress(path, progress, duration)
}

// recentShareLimit is how many recently-watched records the PWA pulls so its
// "Continue watching" list and cross-device tile-progress map reflect the
// shared server store rather than per-device localStorage. The desktop /ui and
// the diagnostics page keep their 5-item view; the store holds every
// record, so this only bounds the /progress?recent=1 query the PWA reads.
const recentShareLimit = 60

func (k *ksProgress) GetRecentlyWatched() ([]keystone.ProgressDoc, error) {
	docs, err := k.p.GetRecentlyWatched(recentShareLimit)
	if err != nil {
		return nil, err
	}
	out := make([]keystone.ProgressDoc, 0, len(docs))
	for _, d := range docs {
		out = append(out, keystone.ProgressDoc{
			Path:        d.Path,
			Progress:    d.Progress,
			Duration:    d.Duration,
			LastWatched: d.LastWatched,
		})
	}
	return out, nil
}

// allWatchedLimit bounds the "all watched" batch so a pathological store cannot
// return an unbounded payload; well above any realistic watched-title count.
const allWatchedLimit = 5000

func (k *ksProgress) GetAllWatched() ([]keystone.ProgressDoc, error) {
	docs, err := k.p.GetRecentlyWatched(allWatchedLimit)
	if err != nil {
		return nil, err
	}
	out := make([]keystone.ProgressDoc, 0, len(docs))
	for _, d := range docs {
		out = append(out, keystone.ProgressDoc{
			Path:        d.Path,
			Progress:    d.Progress,
			Duration:    d.Duration,
			LastWatched: d.LastWatched,
		})
	}
	return out, nil
}

// --- keystone.DesktopSession ---------------------

// SessionID returns the id of the connected cast session, or "".
func (ds *DesktopSession) SessionID() string {
	if !ds.cast.HasSession() {
		return ""
	}
	cl := ds.cast.clientLocked()
	if cl == nil {
		return ""
	}
	id := cl.Status().TransportID
	if id == "" {
		id = cl.Device().UUID
	}
	return id
}

// IsPlaying reports whether media is playing on the cast session.
func (ds *DesktopSession) IsPlaying() bool {
	cl := ds.cast.clientLocked()
	if cl == nil {
		return false
	}
	return cl.Status().PlayerState == "PLAYING"
}

// PairWithDevice asks the desktop UI to approve a mobile device (the pairWithDevice RPC the pair dialog answers with (err, accepted)).
// Headless: when the desktop wire is unusable (no UI session, dead socket,
// unresponsive peer), the server IS the desktop and auto-approves - otherwise
// pairing would time out forever on a server without a browser open.
func (ds *DesktopSession) PairWithDevice(keystoneID, name string) error {
	ch, err := ds.s.SendRPC("pairWithDevice", keystoneID, name)
	if err != nil {
		log.Infof(ns, "pairWithDevice: no usable desktop session (%v) - auto-approving %q", err, name)
		return nil
	}
	select {
	case <-ds.s.Done():
		log.Infof(ns, "pairWithDevice: desktop session ended - auto-approving %q", name)
		return nil
	case res, ok := <-ch:
		if !ok {
			log.Infof(ns, "pairWithDevice: no desktop response - auto-approving %q", name)
			return nil
		}
		// res = [err, accepted]; an explicit decline is an error.
		if len(res) >= 2 {
			if b, ok := res[1].(bool); ok && !b {
				return errors.New("pair-cancelled")
			}
		}
		return nil
	case <-time.After(30 * time.Second):
		log.Infof(ns, "pairWithDevice: 30s timeout - auto-approving %q", name)
		return nil
	}
}

// CancelPairRequest hides the pair dialog on the desktop.
func (ds *DesktopSession) CancelPairRequest(keystoneID string) {
	_ = ds.s.SendEventRaw("cancelPairRequest", keystoneID)
}

// JoinSession opens a cast session. sessionID is the mobile client's own
// session id (the server owns the cast connection, so it is not meaningful beyond the contract). deviceName optionally names a specific
// receiver (the PWA's device picker); empty keeps the configured default.
func (ds *DesktopSession) JoinSession(sessionID, deviceName string) error {
	if err := ds.cast.openSession(deviceName); err != nil {
		return err
	}
	go ds.cast.castIntroForPatch() // connect-only: inject the patch via a startup clip
	return nil
}

// DiscoverDevices lists the LAN cast receivers (the PWA's TV picker).
func (ds *DesktopSession) DiscoverDevices() ([]keystone.CastDevice, error) {
	devs, err := ds.cast.DiscoverDevices()
	if err != nil {
		return nil, err
	}
	out := make([]keystone.CastDevice, 0, len(devs))
	for _, d := range devs {
		out = append(out, keystone.CastDevice{
			Name: d.Name,
			// JoinHostPort brackets an IPv6 host ([::1]:8009) - a plain
			// "%s:%d" would emit an unparseable "::1:8009". Matches the
			// sibling formatting in cast/discovery.go (dialString).
			Address: net.JoinHostPort(d.Addr, strconv.Itoa(d.Port)),
			Model:   d.DeviceType,
		})
	}
	return out, nil
}

// LoadMedia loads media by path with a startTime, at the quality preset
// identified by quality, optionally scoping auto-advance to one season
// (loadMedia; the mobile app passes the media path as mediaId).
// quality is an identifier from /status.qualityPresets ("" = Original / no
// preset - current behavior); the identifier is allowlisted via the preset
// table so a hostile caller can only ever pick a fixed preset - it is never
// interpolated into ffmpeg args. advanceSeason optionally scopes the playback
// chain to one season ("" = unbounded): a season-scoped "Watch All Season N"
// then auto-advances only within that season.
func (ds *DesktopSession) LoadMedia(mediaID string, startTime int, advanceSeason string, quality string) error {
	return ds.LoadMediaWithSpecs(mediaID, startTime, advanceSeason, quality, keystone.DeviceSpecs{})
}

// LoadMediaWithSpecs is LoadMedia plus the client's device specs (refs #47
// requirement comment): the specs are recorded for /status (deviceSpecs)
// before the load runs; the transcode decision lands on /status (transcode)
// from loadMedia itself. advanceSeason scopes the playback chain to one
// season exactly like LoadMedia; quality is the applied preset identifier
// (see LoadMedia - allowlisted via the preset table, never interpolated into
// ffmpeg args).
func (ds *DesktopSession) LoadMediaWithSpecs(mediaID string, startTime int, advanceSeason string, quality string, specs keystone.DeviceSpecs) error {
	if quality != "" && source.PresetByID(quality) == nil {
		return errors.New("unknown quality preset: " + quality)
	}
	ds.mu.Lock()
	if specsEmpty(specs) {
		ds.deviceSpecs = nil
	} else {
		s := specs
		ds.deviceSpecs = &s
	}
	ds.mu.Unlock()
	res := ds.loadMedia(mediaID, float64(startTime), quality, advanceSeason)
	if len(res) > 0 {
		if err, ok := res[0].(string); ok && err != "" && err != "null" {
			return errors.New(err)
		}
	}
	return nil
}

// CurrentQuality reports the identifier of the quality preset currently applied
// to the loaded media, or "" when none (Original). Contract /status quality.
func (ds *DesktopSession) CurrentQuality() string {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.selectedPreset >= 0 && ds.selectedPreset < len(ds.qualityPresets) {
		return ds.qualityPresets[ds.selectedPreset].Identifier
	}
	return ""
}

// QualityPresets reports the quality presets that fit the loaded media, marked
// recommended/selected (the loader's PresetsFor output, snapshot at load
// time). Contract /status qualityPresets; empty when nothing is loaded.
func (ds *DesktopSession) QualityPresets() []keystone.QualityPresetInfo {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	out := make([]keystone.QualityPresetInfo, 0, len(ds.qualityPresets))
	for _, p := range ds.qualityPresets {
		out = append(out, keystone.QualityPresetInfo{
			Identifier:      p.Identifier,
			LocalizableName: p.LocalizableName,
			Original:        p.Original,
			Recommended:     p.Recommended,
			Selected:        p.Selected,
		})
	}
	return out
}

// specsEmpty reports whether no device specs were actually carried.
func specsEmpty(s keystone.DeviceSpecs) bool {
	return s.Resolution == "" && s.DPR == "" && s.NetType == "" &&
		s.EffectiveType == "" && !s.SaveData && s.MaxBitrate == 0 && s.QualityPref == ""
}

// DeviceSpecs returns the specs carried on the last /load-media (nil when
// none - /status omits the field then).
func (ds *DesktopSession) DeviceSpecs() *keystone.DeviceSpecs {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	return ds.deviceSpecs
}

// TranscodeStatus returns the transcode state of the loaded media (nil when
// nothing is loaded - /status omits the field then).
func (ds *DesktopSession) TranscodeStatus() *keystone.TranscodeStatus {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	return ds.transcode
}

// Play/Pause/SeekTo/SetVolume/Stop are the keystone transport endpoints
// . They expose the server's cast client commands,
// which act on the same receiver media session any client sees; the rebuilt
// web/mobile client uses these instead of a GMS dependency.
func (ds *DesktopSession) Play() error  { return ds.cast.PlayResuming() }
func (ds *DesktopSession) Pause() error { return ds.cast.Pause() }
func (ds *DesktopSession) SeekTo(seconds float64) error {
	// Seek through the playback controller (restart the transcode at the
	// offset) rather than a raw receiver SEEK. The cast delivers a live HLS
	// transcode the receiver cannot seek within, so a receiver-side SEEK does
	// nothing (the timeline reads as an endless live stream). This mirrors the
	// desktop /ui path (handleSeekSeconds), which already seeks via the
	// controller; -copyts keeps the restarted stream's timestamps absolute so
	// the reported position stays correct after the seek. For a direct
	// (non-transcoded) cast the controller seeks the source the same way /ui
	// does. pc.SeekSeconds does not report an error, so success is implied.
	ds.pc.SeekSeconds(seconds, nil)
	return nil
}
func (ds *DesktopSession) SetVolume(level float64) error {
	return ds.cast.SetVolume(level, false)
}

// SetVideoScale applies an aspect-ratio / zoom preset to the cast receiver
// ("normal", "zoom", "stretch"). Custom-receiver only; a no-op on the default
// receiver (which has no equivalent lever). The preset is remembered and
// re-applied after each LOAD.
func (ds *DesktopSession) SetVideoScale(mode string) error { return ds.cast.SetVideoScale(mode) }

// VideoScaleMode is the receiver's current aspect-ratio / zoom preset
// ("normal" when unset), surfaced on /status so the PWA can reflect it.
func (ds *DesktopSession) VideoScaleMode() string { return ds.cast.VideoScaleMode() }

// CastToast shows a transient message on the TV (custom receiver only).
func (ds *DesktopSession) CastToast(title, body string) { ds.cast.toast(title, body) }

// SetAudioBoost sets the cast transcode audio loudness multiplier (clamped to
// 1..2). It always records the preference (so the NEXT load inherits it via the
// loader) and, when a transcode is live, restarts it to apply the gain now.
// Returns ErrNoBoost from the controller when the live source is direct or
// passthrough (nothing to filter); with nothing playing it just stores the
// preference and returns nil.
func (ds *DesktopSession) SetAudioBoost(gain float64) error {
	if gain < 1 {
		gain = 1
	}
	if gain > 2 {
		gain = 2
	}
	ds.mu.Lock()
	ds.audioBoostGain = gain
	ds.mu.Unlock()
	ds.loader.AudioBoostGain = gain // future loads (auto-advance, quality change) inherit it
	if ds.pc.Source() == nil {
		return nil // nothing playing: preference stored, applies on next load
	}
	done := make(chan error, 1)
	ds.pc.SetAudioBoost(gain, func(err error) { done <- err })
	return <-done
}

// CastDevice returns the friendly name of the receiver the active session is
// casting to (empty when there is no session), so a client that opens onto a
// live cast can adopt the device and fully join it.
func (ds *DesktopSession) CastDevice() string {
	if ds.SessionID() == "" {
		return ""
	}
	return ds.cast.Device().FriendlyName()
}

// AudioBoostLevel returns the current cast audio boost multiplier (1 = off).
func (ds *DesktopSession) AudioBoostLevel() float64 {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.audioBoostGain < 1 {
		return 1
	}
	return ds.audioBoostGain
}
func (ds *DesktopSession) Stop() error {
	// Full unload, not a bare receiver STOP: UnloadMedia stops the receiver AND
	// tears down the transcode (src.Stop), so the ffmpeg processes are cleaned
	// up when playback stops. A bare ds.cast.Stop() left the transcode ffmpeg
	// running (a leak per stop) and forced the NEXT load to unload a still-live
	// transcode. Mirrors the desktop /ui stop (handleStopMedia).
	ds.pc.UnloadMedia(nil)
	return nil
}

// GetDuration / GetCurrentTime / VolumeLevel / MediaTitle feed the /status
// playback snapshot.
func (ds *DesktopSession) GetDuration() (float64, error) { return ds.cast.GetDuration() }
func (ds *DesktopSession) GetCurrentTime() (float64, error) {
	// Absolute position on the media timeline: the transcode reports 0-based
	// (relative to its -ss restart), so the offset is added back. Without this
	// the /status position resets toward 0 after a seek or a resume-at-offset.
	return ds.pc.CurrentTimeAbsolute(), nil
}
func (ds *DesktopSession) VolumeLevel() float64 { return ds.cast.VolumeLevel() }
func (ds *DesktopSession) MediaTitle() string   { return ds.cast.MediaTitle() }

// SetSubtitles / SubtitlesActive expose the live subtitle toggle (the PWA's
// CC button → /tracks; SetSubtitles is a compat shim over
// SelectSubtitleTrack).
func (ds *DesktopSession) SetSubtitles(on bool) error { return ds.cast.SetSubtitles(on) }
func (ds *DesktopSession) SubtitlesActive() bool      { return ds.cast.SubtitlesActive() }

// SetSubtitleStyle writes the shared subtitle style setting (keystone
// /subtitle-style): any subset of the three axes, empty = unchanged. Storing
// SUBTITLE_DEFAULT_STYLES fires settingsUpdated and the session's own
// subscription, which restyles the live cast session (issue #30). Invalid
// values are rejected (the UI's radio groups can only produce valid ones).
func (ds *DesktopSession) SetSubtitleStyle(size, color, position string) error {
	if size == "" && color == "" && position == "" {
		return nil // no-op (nothing to change)
	}
	style := ds.subtitleStyle()
	style.Update(size, position, color)
	if !style.Valid() {
		return fmt.Errorf("invalid subtitle style: %s/%s/%s", size, position, color)
	}
	return ds.st.Settings().Set(store.KeySubtitleDefaultStyles, style.Map())
}

// TrackList returns the loaded media's subtitle and audio tracks for the
// keystone /track-list endpoint. Subtitle tracks come from the TracksManager
// (internal + external/remote - the same tracks the cast LOAD builds from);
// audio tracks come from the media source, with the active one marked
// selected. Nil slices when no media is loaded.
func (ds *DesktopSession) TrackList() (subtitle, audio []keystone.TrackInfo, err error) {
	src := ds.pc.Source()
	if src == nil {
		return nil, nil, nil
	}
	sel := ds.tracks.SelectedTrack()
	for i, t := range ds.tracks.Tracks() {
		subtitle = append(subtitle, keystone.TrackInfo{
			Index:      i,
			Identifier: t.Identifier,
			Language:   t.Language,
			Codec:      t.Format,
			Title:      t.Description,
			Supported:  t.Supported,
			Selected:   sel != nil && sel.Identifier == t.Identifier,
		})
	}
	current := src.AudioTrack()
	codecs := audioCodecs(src)
	for i, t := range src.AudioTracks() {
		audio = append(audio, keystone.TrackInfo{
			Index:      i,
			Identifier: t.Identifier,
			Language:   t.Language,
			Codec:      codecs[t.Identifier],
			Supported:  t.Supported && audioSwitchable(src),
			Selected:   current != nil && current.Identifier == t.Identifier,
		})
	}
	return subtitle, audio, nil
}

// audioCodecs maps audio-track identifiers to their codec names from the
// source's codec block (the MediaInfo AudioTrack entries carry no codec; the
// Source.AudioTracks block does, keyed by the same identifiers).
func audioCodecs(src source.MediaSource) map[string]string {
	out := map[string]string{}
	info := src.Metadata()
	if info == nil {
		return out
	}
	for _, t := range info.Source.AudioTracks {
		out[t.Identifier] = t.Codec
	}
	return out
}

// audioSwitchable reports whether the source can change audio tracks
// mid-playback: only transcoding (HLS) sources re-map the audio stream; a
// direct source would need a forced transcode (issue-2 plan follow-up), so
// its rows are listed with supported:false rather than offered.
func audioSwitchable(src source.MediaSource) bool {
	_, ok := src.(*source.TranscodeMediaSource)
	return ok
}

// SelectSubtitleTrack selects a subtitle track by identifier (keystone
// /select-subtitle; "" or "off" disables).
func (ds *DesktopSession) SelectSubtitleTrack(identifier string) error {
	return ds.cast.SelectSubtitleTrack(identifier)
}

// SelectAudioTrack switches the loaded media's audio track (keystone
// /select-audio). Blocks until the switch (transcode restart + cast re-LOAD)
// completes or fails; direct sources answer ErrAudioTrackSwitch.
func (ds *DesktopSession) SelectAudioTrack(identifier string) error {
	done := make(chan error, 1)
	ds.pc.SelectAudioTrack(identifier, func(err error) { done <- err })
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		return errors.New("timeout")
	}
}

// EditLibraryDirectories opens the library-directories editor on the desktop.
func (ds *DesktopSession) EditLibraryDirectories() {
	_ = ds.s.SendEvent("editLibraryDirectories")
}

// HasDesktopUI reports whether a live desktop UI is attached that can
// receive the editor/desktop-only events. The headless (server-as-desktop)
// session and a session whose UI disconnected both report false - the
// cast/keystone state survives a disconnect (mobile API keeps working), but
// no UI is left to open dialogs. Keystone publishes this on /status so the
// PWA hides desktop-only affordances (the "edit folders on the server"
// button) when nothing can receive them.
func (ds *DesktopSession) HasDesktopUI() bool {
	if _, ok := ds.s.(headlessSession); ok {
		return false
	}
	ds.mu.Lock()
	defer ds.mu.Unlock()
	// A UI disconnect retires the session via CloseUI (uiClosed) while the
	// cast/keystone survive for the mobile API; full teardown sets closed.
	// Either means no UI is left to receive desktop-only events.
	return !ds.closed && !ds.uiClosed
}

// --- next episode (server-authoritative auto-play) ----------------------------

// MediaID returns the path of the currently loaded media, or "" when none -
// the authoritative "currently playing" path keystone clients key resume /
// progress / next-episode off of (contract /status mediaId).
func (ds *DesktopSession) MediaID() string {
	if src := ds.pc.Source(); src != nil {
		return src.Path()
	}
	return ""
}

// NextEpisode returns the pending series auto-advance episode for /status, or
// nil when none is armed. Art is read from the image cache only (never
// generated on this hot path - "" on a miss).
func (ds *DesktopSession) NextEpisode() *keystone.NextEpisode {
	path, title, ok := ds.pendingNextInfo()
	if !ok {
		return nil
	}
	return &keystone.NextEpisode{
		Path:  path,
		Title: title,
		Art:   ds.cachedThumbnail(path, "doc-screenshot:"),
	}
}

// NextEpisodeIn returns whole seconds remaining until the headless auto-advance
// fires, or 0 when no countdown is active (contract /status nextEpisodeIn).
func (ds *DesktopSession) NextEpisodeIn() int {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.pendingNext == nil || ds.nextEpDeadline.IsZero() {
		return 0
	}
	remaining := time.Until(ds.nextEpDeadline)
	if remaining <= 0 {
		return 0
	}
	// Ceil to whole seconds so a fresh 10s countdown reports 10, not 9.
	return int((remaining + time.Second - time.Nanosecond) / time.Second)
}

// PlayNext loads the pending next episode immediately (contract /play-next).
func (ds *DesktopSession) PlayNext() { ds.confirmNextEpisode() }

// PlayNextNow advances to the next episode immediately (the receiver-patch
// "Next episode" affordance + remote key, contract /next-now): it confirms a
// pending auto-advance if one is queued, otherwise computes the next episode
// from the CURRENT media path and loads it, so the control also works
// mid-episode. Best-effort: a no-op when there is no next episode.
func (ds *DesktopSession) PlayNextNow() {
	ds.mu.Lock()
	pending := ds.pendingNext
	ds.mu.Unlock()
	if pending != nil {
		ds.confirmNextEpisode()
		return
	}
	cur := ds.MediaID()
	if cur == "" {
		return
	}
	ep, found, err := ds.lib.GetNextEpisodeByPath(cur)
	if err != nil || !found {
		return
	}
	ds.loadMedia(ep.GetString("path"), 0, "", "")
}

// CancelNextEpisode stops the pending auto-advance countdown, keeping
// nextEpisode for a manual play (contract /cancel-next-episode).
func (ds *DesktopSession) CancelNextEpisode() { ds.cancelNextEpisode() }

// CastDiagnostic surfaces the reachability watchdog's verdict on /status: a
// non-empty (message, helpURL) when the TV accepted the cast LOAD but never
// fetched the media (inbound firewall / macOS Local Network block), else
// ("", "").
func (ds *DesktopSession) CastDiagnostic() (string, string) { return ds.reach.diagnostic() }

// --- playlist (server-owned, - shared by every client) -----------
// The HTTP transport over the SAME PlaylistController the socket RPCs drive:
// one server-owned model, two transports. The endpoints answer a disabled
// response (error "playlists-disabled") while the PLAYLIST_ENABLED setting is
// explicitly false - the gate desktop.js applies to its own playlist view,
// without the old UI's premium requirement (license flow excluded).

func (ds *DesktopSession) playlistsEnabled() bool {
	v, err := ds.st.Settings().Get(store.KeyPlaylistEnabled)
	if err != nil || v == nil {
		return true // unset = enabled (the setting is not in the defaults map)
	}
	enabled, _ := v.(bool)
	return enabled
}

func errPlaylistsDisabled() error { return errors.New("playlists-disabled") }

// PlaylistList returns [{id, name}] from the store, sorted by dateCreated.
func (ds *DesktopSession) PlaylistList() ([]keystone.PlaylistSummary, error) {
	if !ds.playlistsEnabled() {
		return nil, errPlaylistsDisabled()
	}
	docs, err := ds.st.Playlists().GetPlaylistList()
	if err != nil {
		return nil, err
	}
	out := make([]keystone.PlaylistSummary, 0, len(docs))
	for _, d := range docs {
		out = append(out, keystone.PlaylistSummary{ID: d.GetID(), Name: d.GetString("name")})
	}
	return out, nil
}

// PlaylistDetails returns the full playlist + the controller's selection and
// repeat mode. `exists` is stamped fresh on every read (os.Stat on the server
// - item paths are server paths).
func (ds *DesktopSession) PlaylistDetails(id int64) (*keystone.PlaylistDoc, error) {
	if !ds.playlistsEnabled() {
		return nil, errPlaylistsDisabled()
	}
	pl, found, err := ds.st.Playlists().GetPlaylistDetails(id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("playlist-not-found")
	}
	doc := &keystone.PlaylistDoc{
		ID:         pl.ID,
		Name:       pl.Name,
		Items:      storePlaylistItemsToKS(pl.Items),
		RepeatMode: ds.currentRepeatMode(),
	}
	// The selection belongs to the CURRENT playlist; other playlists report ""
	// (nothing selected in them).
	current, sel, _ := ds.pl.Current()
	if current != nil && current.ID == id {
		doc.SelectedID = sel
	}
	return doc, nil
}

// CreatePlaylist creates a playlist and makes it current.
func (ds *DesktopSession) CreatePlaylist(name string) (*keystone.PlaylistDoc, error) {
	if !ds.playlistsEnabled() {
		return nil, errPlaylistsDisabled()
	}
	pl, err := ds.pl.CreatePlaylist(name)
	if err != nil {
		return nil, err
	}
	return &keystone.PlaylistDoc{ID: pl.ID, Name: pl.Name, Items: []keystone.PlaylistItem{}, RepeatMode: ds.currentRepeatMode()}, nil
}

// UpdatePlaylist replaces a playlist's name/items (whole-document commit,
// last-writer-wins - the socket updatePlaylist behaves identically). Absent
// name/items keep the stored values so a rename does not have to resend the
// item list.
func (ds *DesktopSession) UpdatePlaylist(id int64, name string, items []keystone.PlaylistItem) error {
	if !ds.playlistsEnabled() {
		return errPlaylistsDisabled()
	}
	existing, found, err := ds.st.Playlists().GetPlaylistDetails(id)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("playlist-not-found")
	}
	pl := &store.Playlist{ID: id, DateCreated: existing.DateCreated}
	if name != "" {
		pl.Name = name
	} else {
		pl.Name = existing.Name
	}
	if items != nil {
		pl.Items = ksPlaylistItemsToStore(items)
	} else {
		pl.Items = existing.Items
	}
	return ds.pl.UpdatePlaylist(pl)
}

// RemovePlaylist removes by id (a fresh "Playlist #1" is auto-created when the
// last playlist is removed).
func (ds *DesktopSession) RemovePlaylist(id int64) error {
	if !ds.playlistsEnabled() {
		return errPlaylistsDisabled()
	}
	return ds.pl.RemovePlaylist(id)
}

// SelectPlaylist loads a playlist as the current one. Errors when the id does
// not exist (the socket handler silently falls back to the last playlist; the
// HTTP contract is explicit so clients don't think their choice landed).
func (ds *DesktopSession) SelectPlaylist(id int64) error {
	if !ds.playlistsEnabled() {
		return errPlaylistsDisabled()
	}
	_, found, err := ds.st.Playlists().GetPlaylistDetails(id)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("playlist-not-found")
	}
	return ds.pl.ChangePlaylist(id)
}

// SelectPlaylistItem sets the selected item within the current playlist (the
// "play from here" anchor for next/prev). "" clears the selection. Validated
// against the current playlist so the selection can never point at a row that
// is not there.
func (ds *DesktopSession) SelectPlaylistItem(itemID string) error {
	if !ds.playlistsEnabled() {
		return errPlaylistsDisabled()
	}
	current, _, _ := ds.pl.Current()
	if current == nil {
		return errors.New("no-playlist")
	}
	if itemID != "" {
		found := false
		for _, it := range current.Items {
			if it.GetString("id") == itemID {
				found = true
				break
			}
		}
		if !found {
			return errors.New("item-not-found")
		}
	}
	ds.pl.SetSelected(itemID)
	return nil
}

// SetPlaylistRepeatMode persists + applies the repeat mode
// ; mode is one of "off" | "on" | "one".
func (ds *DesktopSession) SetPlaylistRepeatMode(mode string) error {
	if !ds.playlistsEnabled() {
		return errPlaylistsDisabled()
	}
	switch mode {
	case "off", "on", "one":
	default:
		return errors.New("invalid-mode")
	}
	return ds.pl.ChangeRepeatMode(mode)
}

// PlaylistStatus returns the active-playlist snapshot for /status, or nil when
// the controller has no current playlist yet (contract /status playlist -
// omitted when nil).
func (ds *DesktopSession) PlaylistStatus() *keystone.PlaylistStatus {
	if !ds.playlistsEnabled() {
		return nil
	}
	pl, sel, mode := ds.pl.Current()
	if pl == nil {
		return nil
	}
	return &keystone.PlaylistStatus{ID: pl.ID, Name: pl.Name, SelectedID: sel, RepeatMode: mode}
}

func (ds *DesktopSession) currentRepeatMode() string {
	_, _, mode := ds.pl.Current()
	return mode
}

// storePlaylistItemsToKS converts stored item docs to the keystone shape,
// carrying the server-stamped exists flag.
func storePlaylistItemsToKS(items []store.Doc) []keystone.PlaylistItem {
	out := make([]keystone.PlaylistItem, 0, len(items))
	for _, it := range items {
		pi := keystone.PlaylistItem{
			ID:    it.GetString("id"),
			Path:  it.GetString("path"),
			Title: it.GetString("title"),
		}
		if v, ok := it["exists"]; ok {
			pi.Exists = v == true
		} else {
			// Stamp fresh: exists is computed on the server at read time.
			pi.Exists = pi.Path != "" && localFileExists(pi.Path)
		}
		out = append(out, pi)
	}
	return out
}

// ksPlaylistItemsToStore converts client items back to stored docs. Client
// exists flags are carried but re-stamped on the next read regardless.
func ksPlaylistItemsToStore(items []keystone.PlaylistItem) []store.Doc {
	out := make([]store.Doc, 0, len(items))
	for _, it := range items {
		d := store.Doc{"id": it.ID, "path": it.Path, "title": it.Title}
		if it.Path != "" {
			d["exists"] = localFileExists(it.Path)
		} else {
			d["exists"] = false
		}
		out = append(out, d)
	}
	return out
}

func localFileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
