//go:build torrent

package torrent

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/time/rate"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/httprange"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
	"github.com/DigitalCyberSoft/upcast/internal/readiness"
)

const ns = "upcast:torrent"

// runtimeProbe is the ffprobe duration lookup for partial files (the D of
// the readiness model, measured exactly like #43: ffprobe on the front
// metadata of the incomplete file). A package var so the offline tests can
// inject a deterministic runtime instead of running ffprobe on random
// fixture bytes; production wiring stays probe.GetDurationSync (which
// honors config's UPCAST_FFPROBE).
var runtimeProbe = probe.GetDurationSync

// infoTimeout bounds how long a magnet item may sit without its metainfo
// before it is marked failed (a magnet with no peers can never resolve).
const infoTimeout = 30 * time.Second

// maxMetaBytes caps uploaded .torrent payloads (an abuse guard until the
// #41 endpoint tiers land).
const maxMetaBytes = 8 << 20

// manager wraps an anacrolix/torrent client and the set of managed items.
type manager struct {
	cfg config.Config
	cl  *torrent.Client
	// persist is the cross-restart store (issue #42 milestone 2); nil when
	// persistence is disabled (the manager then behaves like milestone 1).
	persist *Store

	mu   sync.Mutex
	ents map[string]*entry
}

// entry is the per-torrent bookkeeping: the engine torrent plus the rate
// sampler and streak-gate state that /status polls drive.
type entry struct {
	t       *torrent.Torrent
	addedAt time.Time

	lastBytes int64
	lastAt    time.Time

	gate *readiness.StreakGate

	// duration is the cached ffprobe runtime D of the partial file (front
	// metadata), probed once the leading pieces exist; 0 until probed.
	duration float64
	// err is a non-fatal per-item message (e.g. metainfo never resolved).
	err string
	// rec is the canonical persisted record for this item (issue #42
	// milestone 2): the source the engine re-adds from on boot. finalize
	// backfills its Name/MetainfoB64 once the metainfo resolves.
	rec Record
}

// New constructs the manager under the torrent build tag: the real engine
// when config.TorrentEnabled, nil otherwise (the default build's New in
// stub.go never reaches here).
//
// The optional persist store (issue #42 milestone 2) is the cross-restart
// persistence: when supplied, New re-adds every previously-added torrent
// (boot-reload) so downloads survive a restart, and the Add/Remove paths keep
// the store in sync. It is variadic so milestone-1 callers/tests using New(cfg)
// keep compiling; only persist[0] is honored.
func New(cfg config.Config, persist ...*Store) (Manager, error) {
	if !cfg.TorrentEnabled {
		return nil, nil
	}
	cc := torrent.NewDefaultClientConfig()
	cc.DataDir = cfg.TorrentDownloadsDir
	cc.ListenPort = cfg.TorrentListenPort
	cc.NoDHT = !cfg.TorrentDHT
	cc.DisablePEX = !cfg.TorrentPEX
	cc.DisableUTP = !cfg.TorrentUTP
	// LSD has no client toggle in anacrolix v1.61 (it is tied to the
	// listener); the config knob is therefore not offered - noted in #42.
	cc.DisableIPv6 = true
	cc.Seed = cfg.TorrentSeed
	cc.NoUpload = cfg.TorrentNoUpload
	if cfg.TorrentUpRateLimit > 0 {
		cc.UploadRateLimiter = rate.NewLimiter(rate.Limit(cfg.TorrentUpRateLimit), int(cfg.TorrentUpRateLimit))
	}
	if cfg.TorrentDownRateLimit > 0 {
		cc.DownloadRateLimiter = rate.NewLimiter(rate.Limit(cfg.TorrentDownRateLimit), int(cfg.TorrentDownRateLimit))
	}
	cl, err := torrent.NewClient(cc)
	if err != nil {
		return nil, fmt.Errorf("torrent: new client: %w", err)
	}
	m := &manager{cfg: cfg, cl: cl, ents: map[string]*entry{}}
	if len(persist) > 0 {
		m.persist = persist[0]
	}
	log.Infof(ns, "torrent engine up (downloads dir %s, listen port %d)", cfg.TorrentDownloadsDir, cfg.TorrentListenPort)
	// Boot-reload (issue #42 milestone 2): re-add every persisted torrent so
	// in-flight downloads survive a restart. anacrolix re-hashes the data
	// already in the managed downloads dir on add, resuming where it left off.
	m.reload()
	return m, nil
}

// reload re-adds every persisted torrent at boot (issue #42 milestone 2). It
// runs once from New before the manager is returned; each re-add is attached
// synchronously (so List() reflects it immediately) and its metainfo/priority
// finalize runs in the background. A per-record failure is logged and skipped,
// never fatal - one bad record must not sink the whole engine.
func (m *manager) reload() {
	if m.persist == nil {
		return
	}
	recs, err := m.persist.All()
	if err != nil {
		log.Errorf(ns, "reload persisted torrents: %v", err)
		return
	}
	n := 0
	for _, rec := range recs {
		if err := m.readd(rec); err != nil {
			log.Errorf(ns, "reload torrent %s: %v", rec.InfoHash, err)
			continue
		}
		n++
	}
	if n > 0 {
		log.Infof(ns, "reloaded %d persisted torrent(s) for fast-resume", n)
	}
}

// readd re-adds one persisted record without re-persisting it (it is already
// stored). It prefers the bencoded metainfo (immediate resume - no peers
// needed to re-fetch metadata) and falls back to the magnet URI (metadata
// re-resolves via peers/DHT). The finalize goroutine applies the piece
// priorities and backfills any newly-resolved metainfo.
func (m *manager) readd(rec Record) error {
	var (
		t   *torrent.Torrent
		err error
	)
	switch {
	case rec.MetainfoB64 != "":
		data, derr := base64.StdEncoding.DecodeString(rec.MetainfoB64)
		if derr != nil {
			return fmt.Errorf("decode stored metainfo: %w", derr)
		}
		var mi metainfo.MetaInfo
		if err = bencode.Unmarshal(data, &mi); err != nil {
			return fmt.Errorf("parse stored metainfo: %w", err)
		}
		t, err = m.cl.AddTorrent(&mi)
	case rec.Magnet != "":
		t, err = m.cl.AddMagnet(rec.Magnet)
	default:
		return errors.New("record has neither metainfo nor magnet")
	}
	if err != nil {
		return err
	}
	m.attach(t, rec)
	go m.finalize(t)
	return nil
}

// save persists a record (best-effort: a write error is logged, never
// surfaced to the caller - persistence failing must not fail an add). A nil
// persist store is a no-op.
func (m *manager) save(rec Record) {
	if m.persist == nil {
		return
	}
	if err := m.persist.Save(rec); err != nil {
		log.Errorf(ns, "persist torrent %s: %v", rec.InfoHash, err)
	}
}

// AddMagnet adds a magnet URI. The item is returned immediately (state
// queued until the metainfo resolves via peers); a background finalizer
// applies the piece-priority policy and name/size once the info dict lands.
func (m *manager) AddMagnet(magnet string) (Item, error) {
	if !strings.HasPrefix(magnet, "magnet:?") {
		return Item{}, errors.New("not a magnet URI (want magnet:?...)")
	}
	if err := m.checkCap(); err != nil {
		return Item{}, err
	}
	t, err := m.cl.AddMagnet(magnet)
	if err != nil {
		return Item{}, fmt.Errorf("torrent: add magnet: %w", err)
	}
	// Persist the magnet immediately so a restart before the metainfo
	// resolves still re-adds it (issue #42 milestone 2); finalize backfills
	// the resolved metainfo/name once peers supply the info dict.
	rec := Record{InfoHash: t.InfoHash().HexString(), Magnet: magnet, Name: t.Name(), AddedAtMS: time.Now().UnixMilli()}
	m.attach(t, rec)
	m.save(rec)
	go m.finalize(t)
	return m.snapshot(t), nil
}

// AddTorrentFile parses an uploaded .torrent (bencoded metainfo) and adds
// it; the metainfo is present immediately, so finalize runs inline.
func (m *manager) AddTorrentFile(fileName string, data []byte) (Item, error) {
	if len(data) == 0 {
		return Item{}, errors.New("empty .torrent file")
	}
	if len(data) > maxMetaBytes {
		return Item{}, fmt.Errorf(".torrent file too large (max %d bytes)", maxMetaBytes)
	}
	var mi metainfo.MetaInfo
	if err := bencode.Unmarshal(data, &mi); err != nil {
		return Item{}, fmt.Errorf("torrent: parse %q: %w", fileName, err)
	}
	info, ierr := mi.UnmarshalInfo()
	if ierr != nil {
		return Item{}, fmt.Errorf("torrent: %q has no valid info dict: %w", fileName, ierr)
	}
	if err := m.checkCap(); err != nil {
		return Item{}, err
	}
	t, err := m.cl.AddTorrent(&mi)
	if err != nil {
		return Item{}, fmt.Errorf("torrent: add %q: %w", fileName, err)
	}
	// The metainfo is fully known for a .torrent add, so persist the complete
	// record now (issue #42 milestone 2): a restart re-adds and resumes it
	// without needing any peer to re-fetch metadata.
	rec := Record{
		InfoHash:    t.InfoHash().HexString(),
		MetainfoB64: base64.StdEncoding.EncodeToString(data),
		Name:        info.BestName(),
		AddedAtMS:   time.Now().UnixMilli(),
	}
	m.attach(t, rec)
	m.save(rec)
	m.finalize(t)
	return m.snapshot(t), nil
}

// checkCap enforces config.TorrentMaxActive (the pre-#41 abuse guard).
func (m *manager) checkCap() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.TorrentMaxActive > 0 && len(m.ents) >= m.cfg.TorrentMaxActive {
		return fmt.Errorf("max active torrents reached (%d)", m.cfg.TorrentMaxActive)
	}
	return nil
}

// attach registers an engine torrent under its infohash (idempotent: a
// re-add of the same infohash returns the existing item). rec is the canonical
// persisted record the boot-reload re-adds from; finalize backfills it.
func (m *manager) attach(t *torrent.Torrent, rec Record) {
	id := t.InfoHash().HexString()
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.ents[id]; ok {
		return
	}
	m.ents[id] = &entry{
		t:       t,
		addedAt: time.Now(),
		gate:    readiness.NewStreakGate(m.cfg.TorrentReadinessStreak),
		rec:     rec,
	}
}

// finalize waits for the metainfo (instant for .torrent adds, peer-supplied
// for magnets) and applies the piece-priority policy: first and last pieces
// first - the container header and the MP4 moov / MKV cues - so the reader
// can start as early as the readiness gate allows.
func (m *manager) finalize(t *torrent.Torrent) {
	id := t.InfoHash().HexString()
	select {
	case <-t.GotInfo():
		info := t.Info()
		if info == nil {
			return
		}
		// Mark the whole file for download (an added torrent otherwise only
		// fetches explicitly prioritized pieces), then raise the first and
		// last pieces above the rest - the container header and the MP4
		// moov / MKV cues - so the reader can start as early as the
		// readiness gate allows.
		t.DownloadAll()
		n := info.NumPieces()
		if n > 0 {
			t.Piece(0).SetPriority(torrent.PiecePriorityHigh)
			if n > 1 {
				t.Piece(n - 1).SetPriority(torrent.PiecePriorityHigh)
			}
		}
		log.Infof(ns, "torrent %s resolved: %s (%d bytes)", id, info.BestName(), t.Length())
		// Backfill the persisted record (issue #42 milestone 2): capture the
		// resolved display name and the now-known metainfo so a restart resumes
		// a magnet-added item without needing peers to re-fetch its metadata.
		m.backfill(id, t, info)
	case <-time.After(infoTimeout):
		// A magnet that never found peers cannot resolve; leave the item
		// queued with a visible reason.
		m.mu.Lock()
		if e := m.ents[id]; e != nil {
			e.err = "metainfo not resolved within " + infoTimeout.String() + " (no peers?)"
		}
		m.mu.Unlock()
	}
}

// backfill updates the persisted record with the resolved name and metainfo
// once the info dict lands (issue #42 milestone 2), then re-saves it. For a
// magnet add this is what makes a restart resume without re-fetching metadata;
// for a .torrent add the metainfo was already stored, so only the name (from
// BestName) can change. No-op when persistence is off or the entry is gone.
func (m *manager) backfill(id string, t *torrent.Torrent, info *metainfo.Info) {
	if m.persist == nil {
		return
	}
	var b64 string
	var buf bytes.Buffer
	mi := t.Metainfo()
	if err := mi.Write(&buf); err == nil && buf.Len() > 0 {
		b64 = base64.StdEncoding.EncodeToString(buf.Bytes())
	}
	m.mu.Lock()
	e := m.ents[id]
	if e == nil {
		m.mu.Unlock()
		return
	}
	e.rec.InfoHash = id
	e.rec.Name = info.BestName()
	if b64 != "" {
		e.rec.MetainfoB64 = b64
	}
	rec := e.rec
	m.mu.Unlock()
	m.save(rec)
}

// List snapshots every managed item. Each call is one rate/gate sample: the
// app's /status poll drives the rate sampler and the streak gate.
func (m *manager) List() []Item {
	m.mu.Lock()
	ts := make([]*torrent.Torrent, 0, len(m.ents))
	for _, e := range m.ents {
		ts = append(ts, e.t)
	}
	m.mu.Unlock()
	items := make([]Item, 0, len(ts))
	for _, t := range ts {
		items = append(items, m.snapshot(t))
	}
	return items
}

// Remove drops an item; deleteData additionally removes its data files from
// the managed downloads dir.
func (m *manager) Remove(id string, deleteData bool) error {
	m.mu.Lock()
	e, ok := m.ents[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("torrent: no such item %q", id)
	}
	delete(m.ents, id)
	m.mu.Unlock()

	name := e.t.Name()
	e.t.Drop()
	// Drop the persisted record too (issue #42 milestone 2) so a removed item
	// is not re-added on the next boot. Best-effort: a store error is logged.
	if m.persist != nil {
		if err := m.persist.Delete(id); err != nil {
			log.Errorf(ns, "delete persisted torrent %s: %v", id, err)
		}
	}
	log.Infof(ns, "torrent %s removed (%s)", id, name)

	if deleteData {
		m.removeData(id, name)
	}
	return nil
}

// removeData deletes the managed files of a removed item, confined to the
// downloads dir (no traversal: the cleaned name never contains separators).
func (m *manager) removeData(id, name string) {
	dir := m.cfg.TorrentDownloadsDir
	cleaned := filepath.Base(filepath.FromSlash(strings.ReplaceAll(name, "\\", "/")))
	path := filepath.Join(dir, cleaned)
	if !strings.HasPrefix(path, filepath.Clean(dir)+string(os.PathSeparator)) {
		return
	}
	if err := os.RemoveAll(path); err != nil {
		log.Errorf(ns, "remove data for %s (%s): %v", id, path, err)
		return
	}
	log.Infof(ns, "torrent %s data removed: %s", id, path)
}

// snapshot computes the per-item state: raw metrics from the engine, the
// readiness gate (raw model + safety/startup-buffer/tail policy), and the
// streak anti-blip on top.
func (m *manager) snapshot(t *torrent.Torrent) Item {
	now := time.Now()
	id := t.InfoHash().HexString()

	m.mu.Lock()
	e, ok := m.ents[id]
	if !ok {
		// attach() normally runs first; re-add the entry defensively.
		e = &entry{
			t:       t,
			addedAt: now,
			gate:    readiness.NewStreakGate(m.cfg.TorrentReadinessStreak),
		}
		m.ents[id] = e
	}
	m.mu.Unlock()

	it := Item{ID: id, InfoHash: id, Error: e.err}
	info := t.Info()
	if info == nil {
		it.State = readiness.StateQueued
		return it
	}

	it.Name = info.BestName()
	it.SizeBytes = t.Length()
	done := t.BytesCompleted()
	if done < 0 {
		done = 0
	}
	if it.SizeBytes > 0 {
		it.ProgressPct = 100 * float64(done) / float64(it.SizeBytes)
	}

	it.RateBps = m.sampleRate(e, done, now)
	it.ETACompleteSeconds = 0
	if it.RateBps > 0 && it.SizeBytes > done {
		it.ETACompleteSeconds = float64(it.SizeBytes-done) / it.RateBps
	}

	prefix := contiguousPrefix(t, info)
	duration := m.runtimeOf(e, t, info)

	raw := readiness.Evaluate(readiness.Inputs{
		TotalSizeBytes:  it.SizeBytes,
		RuntimeSeconds:  duration,
		RateBps:         it.RateBps,
		ContiguousBytes: prefix,
	})
	it.ETASeconds = raw.ETASeconds
	it.ReadinessPct = raw.ReadinessPct

	// The #42 policy on top of the raw model (plan decision 5): streamable
	// requires the header+startup buffer AND the tail index piece, AND
	// (R >= safety*B with the buffer) OR the raw model's ETA condition.
	tail := tailPresent(t, info)
	policyOK := computeGate(it.SizeBytes, prefix, it.RateBps, duration, tail,
		m.cfg.TorrentSafetyFactor, m.cfg.TorrentStartupBufferSec)
	it.Streamable = e.gate.Sample(policyOK)

	// Final lifecycle state (the raw model's state lacks the streak).
	switch {
	case it.SizeBytes > 0 && done >= it.SizeBytes:
		it.State = readiness.StateComplete
	case it.Streamable:
		it.State = readiness.StateReady
	case done > 0:
		it.State = readiness.StateDownloading
	default:
		it.State = readiness.StateQueued
	}
	return it
}

// sampleRate computes the sustained rate R from the delta between API-read
// samples (delta sampling between /status polls is conservative and
// deterministic - the client's own throughput stat includes cold-start
// noise that #43 showed causes false ready flips).
func (m *manager) sampleRate(e *entry, done int64, now time.Time) float64 {
	if e.lastAt.IsZero() {
		e.lastAt, e.lastBytes = now, done
		return 0
	}
	dt := now.Sub(e.lastAt).Seconds()
	dr := float64(done - e.lastBytes)
	e.lastAt, e.lastBytes = now, done
	if dt <= 0 || dr < 0 {
		return 0
	}
	return dr / dt
}

// runtimeOf returns the cached ffprobe runtime D of the partial file
// (front metadata, exactly how #43 measured it), probing once the leading
// pieces exist. 0 until then keeps the gate deterministically closed.
func (m *manager) runtimeOf(e *entry, t *torrent.Torrent, info *metainfo.Info) float64 {
	if e.duration > 0 {
		return e.duration
	}
	if !info.IsDir() && e.t.BytesCompleted() > 0 {
		if d := runtimeProbe(filepath.Join(m.cfg.TorrentDownloadsDir, info.BestName())); d > 0 {
			e.duration = d
		}
	}
	return e.duration
}

// contiguousPrefix returns the leading run of whole, fully-present pieces
// in bytes - the safe frontier, mirroring prefix_serve.go's
// lseek(SEEK_HOLE) floored to a piece boundary. Pieces being written
// (Partial, not yet Complete) never count.
func contiguousPrefix(t *torrent.Torrent, info *metainfo.Info) int64 {
	var pieces int64
	for _, run := range t.PieceStateRuns() {
		if !run.Complete {
			break
		}
		pieces += int64(run.Length)
	}
	return pieces * int64(info.PieceLength)
}

// tailPresent reports whether the last piece is fully present - required by
// the gate for non-faststart MP4 (moov at the tail) and MKV cues.
func tailPresent(t *torrent.Torrent, info *metainfo.Info) bool {
	n := info.NumPieces()
	if n == 0 {
		return false
	}
	return t.Piece(n - 1).State().Complete
}

// ServeMedia serves an item's data through the piece-blocking Reader:
// reads wait for pieces instead of failing, and while the item is not yet
// streamable the servable frontier is capped to the contiguous prefix
// (advertised as Content-Length; ranges past it answer 416), exactly like
// the #43 prefix_serve.go proof. Once streamable the whole file is served -
// the rate gate guarantees the frontier stays ahead of the reader.
//
// The route is intentionally NOT loopback-gated: the cast device pulls via
// Range over the LAN (the mutating routes are the ones #41 tiers protect).
func (m *manager) ServeMedia(w http.ResponseWriter, r *http.Request, id string) {
	m.mu.Lock()
	e, ok := m.ents[id]
	m.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	t := e.t
	info := t.Info()
	if info == nil {
		http.NotFound(w, r)
		return
	}

	snap := m.snapshot(t)
	frontier := snap.SizeBytes
	if !snap.Streamable {
		frontier = contiguousPrefix(t, info)
	}

	w.Header().Set("Accept-Ranges", "bytes")
	// Parity headers with prefix_serve.go (/info): the safe frontier and
	// the full size, so clients can see the capped resource.
	w.Header().Set("X-Safe-Prefix", fmt.Sprintf("%d", frontier))
	w.Header().Set("X-Apparent-Size", fmt.Sprintf("%d", snap.SizeBytes))

	rd := t.NewReader()
	defer rd.Close()
	rd.SetContext(r.Context())
	rd.SetReadahead(m.cfg.TorrentReadaheadBytes)

	rangeHdr := r.Header.Get("Range")
	if rangeHdr == "" {
		// Whole (capped) resource.
		w.Header().Set("Content-Length", fmt.Sprintf("%d", frontier))
		if r.Method == http.MethodHead || frontier == 0 {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		io.CopyN(w, rd, frontier)
		return
	}

	start, end, ok := httprange.Parse(rangeHdr, frontier)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", frontier))
		http.Error(w, "requested range not satisfiable (past safe prefix)", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	// Steer piece priorities to the requested offset: the read head's
	// neighborhood (plus the first/last pieces already set on finalize).
	m.steer(t, info, start)
	length := end - start + 1
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, frontier))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", length))
	w.WriteHeader(http.StatusPartialContent)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := rd.Seek(start, io.SeekStart); err != nil {
		return
	}
	io.CopyN(w, rd, length)
}

// steer prioritizes the pieces covering [offset, offset+readahead] - the
// sequential-from-read-head strategy re-steered on every seek, per plan
// decision 3.
func (m *manager) steer(t *torrent.Torrent, info *metainfo.Info, offset int64) {
	plen := int64(info.PieceLength)
	if plen <= 0 {
		return
	}
	first := offset / plen
	last := (offset + m.cfg.TorrentReadaheadBytes) / plen
	if last >= int64(info.NumPieces()) {
		last = int64(info.NumPieces()) - 1
	}
	for i := first; i <= last; i++ {
		t.Piece(int(i)).SetPriority(torrent.PiecePriorityHigh)
	}
}

// addPeer injects a deterministic peer address for an item - the seam the
// offline integration test (and the future appsim rig) uses instead of
// trackers/DHT: with discovery off, the manager reaches a local seeder by
// its loopback address.
func (m *manager) addPeer(id, addr string) error {
	m.mu.Lock()
	e, ok := m.ents[id]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("torrent: no such item %q", id)
	}
	e.t.AddPeers([]torrent.PeerInfo{{Addr: peerAddr(addr)}})
	return nil
}

// peerAddr adapts "host:port" strings to anacrolix's PeerRemoteAddr
// interface (which only requires String()).
type peerAddr string

func (a peerAddr) String() string { return string(a) }

// Close shuts the engine down.
func (m *manager) Close() error {
	errs := m.cl.Close()
	if len(errs) > 0 {
		return fmt.Errorf("torrent: close: %v", errs)
	}
	return nil
}
