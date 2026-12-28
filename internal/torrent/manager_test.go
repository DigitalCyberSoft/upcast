//go:build torrent

package torrent

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/DigitalCyberSoft/upcast/internal/config"
)

// testCfg returns a fully-offline engine config: no DHT/PEX/LSD/UTP (and no
// trackers in the fixture metainfo), an ephemeral listen port, and a temp
// downloads dir. Nothing here touches the network.
func testCfg(t *testing.T, extra func(*config.Config)) config.Config {
	t.Helper()
	cfg := config.Config{
		TorrentEnabled:          true,
		TorrentDownloadsDir:     t.TempDir(),
		TorrentListenPort:       0,
		TorrentDHT:              false,
		TorrentPEX:              false,
		TorrentUTP:              false,
		TorrentSafetyFactor:     1.3,
		TorrentStartupBufferSec: 30,
		TorrentReadinessStreak:  2,
		TorrentReadaheadBytes:   4 << 20,
	}
	if extra != nil {
		extra(&cfg)
	}
	return cfg
}

// fixtureTorrent builds a real metainfo (v1 info dict with SHA-1 piece
// hashes) for a deterministic temp data file, and returns the .torrent
// bytes plus the data path.
func fixtureTorrent(t *testing.T, name string, size int) (torrentBytes []byte, dataPath string) {
	t.Helper()
	dataPath = filepath.Join(t.TempDir(), name)
	// Deterministic pseudo-random bytes (no real RNG: reproducible).
	buf := bytes.NewBuffer(nil)
	seed := byte(0)
	for buf.Len() < size {
		seed = seed*31 + 7
		buf.WriteByte(seed)
	}
	if err := os.WriteFile(dataPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	var info metainfo.Info
	info.PieceLength = 64 << 10 // 64 KiB pieces (5+ pieces for a 512 KiB file)
	if err := info.BuildFromFilePath(dataPath); err != nil {
		t.Fatalf("build metainfo: %v", err)
	}
	if info.NumPieces() == 0 {
		t.Fatalf("metainfo generated no pieces")
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatalf("bencode info: %v", err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}
	var buf2 bytes.Buffer
	if err := mi.Write(&buf2); err != nil {
		t.Fatalf("write metainfo: %v", err)
	}
	return buf2.Bytes(), dataPath
}

// fixtureMagnet renders a magnet URI for the fixture metainfo.
func fixtureMagnet(t *testing.T, torrentBytes []byte) string {
	t.Helper()
	var mi metainfo.MetaInfo
	if err := bencode.Unmarshal(torrentBytes, &mi); err != nil {
		t.Fatal(err)
	}
	infoHash := mi.HashInfoBytes()
	m := mi.Magnet(&infoHash, nil)
	return m.String()
}

func TestNewDisabledReturnsNil(t *testing.T) {
	m, err := New(config.Config{TorrentEnabled: false})
	if err != nil {
		t.Fatalf("disabled New: err = %v, want nil", err)
	}
	if m != nil {
		t.Fatalf("disabled New: manager = %v, want nil", m)
	}
}

func TestAddTorrentFileOffline(t *testing.T) {
	torrentBytes, dataPath := fixtureTorrent(t, "f.bin", 512<<10)
	mgr, err := New(testCfg(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	it, err := mgr.AddTorrentFile("f.torrent", torrentBytes)
	if err != nil {
		t.Fatal(err)
	}
	if it.Name != "f.bin" {
		t.Fatalf("name = %q, want %q", it.Name, "f.bin")
	}
	st, _ := os.Stat(dataPath)
	if it.SizeBytes != st.Size() {
		t.Fatalf("size = %d, want %d", it.SizeBytes, st.Size())
	}
	if it.ID == "" || it.ID != it.InfoHash {
		t.Fatalf("id/infoHash = %q/%q, want equal non-empty", it.ID, it.InfoHash)
	}

	// Nothing downloaded (no peers): queued, 0 progress, gate closed.
	items := mgr.List()
	if len(items) != 1 {
		t.Fatalf("List() = %d items, want 1", len(items))
	}
	item := items[0]
	if item.State != "queued" {
		t.Fatalf("state = %q, want queued", item.State)
	}
	if item.ProgressPct != 0 {
		t.Fatalf("progress = %.1f, want 0", item.ProgressPct)
	}
	if item.Streamable {
		t.Fatalf("streamable = true with no data, want false")
	}
	if item.RateBps != 0 || item.ETASeconds != 0 {
		t.Fatalf("rate/eta = %.0f/%.0f, want 0/0", item.RateBps, item.ETASeconds)
	}
}

func TestAddMagnetOfflineQueued(t *testing.T) {
	torrentBytes, _ := fixtureTorrent(t, "m.bin", 256<<10)
	mgr, err := New(testCfg(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	it, err := mgr.AddMagnet(fixtureMagnet(t, torrentBytes))
	if err != nil {
		t.Fatal(err)
	}
	// No peers => the metainfo cannot resolve; the item stays queued with
	// no size rather than erroring (the background finalizer will mark it
	// after infoTimeout - not waited for here).
	if it.State != "queued" || it.SizeBytes != 0 {
		t.Fatalf("magnet item = %+v, want queued with size 0", it)
	}
	if len(mgr.List()) != 1 {
		t.Fatalf("List() = %d items, want 1", len(mgr.List()))
	}
}

func TestAddErrors(t *testing.T) {
	mgr, err := New(testCfg(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	if _, err := mgr.AddMagnet("http://example.com/x.torrent"); err == nil {
		t.Fatalf("non-magnet URI accepted, want error")
	}
	if _, err := mgr.AddTorrentFile("empty.torrent", nil); err == nil {
		t.Fatalf("empty .torrent accepted, want error")
	}
	if _, err := mgr.AddTorrentFile("junk.torrent", []byte("not bencode")); err == nil {
		t.Fatalf("garbage .torrent accepted, want error")
	}
	// A bencoded-but-invalid metainfo (list instead of dict) is rejected.
	if _, err := mgr.AddTorrentFile("bad.torrent", []byte("le0:e")); err == nil {
		t.Fatalf("list-valued .torrent accepted, want error")
	}
}

func TestRemove(t *testing.T) {
	torrentBytes, dataPath := fixtureTorrent(t, "r.bin", 128<<10)
	mgr, err := New(testCfg(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	it, err := mgr.AddTorrentFile("r.torrent", torrentBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Remove(it.ID, false); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if len(mgr.List()) != 0 {
		t.Fatalf("List() after Remove = %d items, want 0", len(mgr.List()))
	}
	// deleteData=false keeps the data file.
	if _, err := os.Stat(dataPath); err != nil {
		t.Fatalf("data file gone after Remove(deleteData=false): %v", err)
	}
	if err := mgr.Remove(it.ID, false); err == nil {
		t.Fatalf("double Remove succeeded, want error")
	}
}

func TestRemoveDeletesData(t *testing.T) {
	torrentBytes, _ := fixtureTorrent(t, "d.bin", 128<<10)
	mgr, err := New(testCfg(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	it, err := mgr.AddTorrentFile("d.torrent", torrentBytes)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate downloaded data: the engine writes into the managed
	// downloads dir under the torrent name (offline, nothing downloaded,
	// so the file is planted manually).
	managed := filepath.Join(mgr.(*manager).cfg.TorrentDownloadsDir, "d.bin")
	if err := os.WriteFile(managed, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Remove(it.ID, true); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(managed); err == nil {
		t.Fatalf("managed data file still present after Remove(deleteData=true)")
	}
	// deleteData=false leaves it alone.
	managed2 := filepath.Join(mgr.(*manager).cfg.TorrentDownloadsDir, "d2.bin")
	if err := os.WriteFile(managed2, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	it2, err := mgr.AddTorrentFile("d2.torrent", torrentBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Remove(it2.ID, false); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(managed2); err != nil {
		t.Fatalf("managed data file gone after Remove(deleteData=false): %v", err)
	}
}

func TestMaxActiveCap(t *testing.T) {
	torrentBytesA, _ := fixtureTorrent(t, "a.bin", 64<<10)
	torrentBytesB, _ := fixtureTorrent(t, "b.bin", 64<<10)
	mgr, err := New(testCfg(t, func(c *config.Config) { c.TorrentMaxActive = 1 }))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	if _, err := mgr.AddTorrentFile("a.torrent", torrentBytesA); err != nil {
		t.Fatalf("first add: %v", err)
	}
	if _, err := mgr.AddTorrentFile("b.torrent", torrentBytesB); err == nil {
		t.Fatalf("second add beyond cap succeeded, want error")
	}
}

// ServeMedia offline boundaries: with no data the safe frontier is 0, so a
// range request is 416 (the prefix_serve.go proof) and a whole GET is an
// empty 200. The unknown-id case 404s.
func TestServeMediaOfflineBoundaries(t *testing.T) {
	torrentBytes, _ := fixtureTorrent(t, "s.bin", 256<<10)
	mgr, err := New(testCfg(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	it, err := mgr.AddTorrentFile("s.torrent", torrentBytes)
	if err != nil {
		t.Fatal(err)
	}

	// Range request: nothing available -> 416 with the frontier in
	// Content-Range (same shape as prefix_serve.go).
	req := httptest.NewRequest(http.MethodGet, "/torrents/media?id="+it.ID, nil)
	req.Header.Set("Range", "bytes=0-99")
	rec := httptest.NewRecorder()
	mgr.ServeMedia(rec, req, it.ID)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("range past frontier: status = %d, want 416", rec.Code)
	}
	if got := rec.Header().Get("Content-Range"); got != "bytes */0" {
		t.Fatalf("Content-Range = %q, want %q", got, "bytes */0")
	}

	// Whole GET: 200 with Content-Length 0 (the capped resource is empty).
	req = httptest.NewRequest(http.MethodGet, "/torrents/media?id="+it.ID, nil)
	rec = httptest.NewRecorder()
	mgr.ServeMedia(rec, req, it.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("whole GET: status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Length"); got != "0" {
		t.Fatalf("Content-Length = %q, want 0", got)
	}
	if got := rec.Header().Get("X-Safe-Prefix"); got != "0" {
		t.Fatalf("X-Safe-Prefix = %q, want 0", got)
	}

	// Unknown id -> 404.
	req = httptest.NewRequest(http.MethodGet, "/torrents/media?id=nope", nil)
	rec = httptest.NewRecorder()
	mgr.ServeMedia(rec, req, "nope")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id: status = %d, want 404", rec.Code)
	}
}

// TestStreamFromLocalSeeder is the offline integration proof of the
// milestone's core promise: a real local seeder + a real engine torrent,
// added via the manager, downloads over loopback, flips to streamable per
// the deterministic gate, and the piece-blocking Reader then serves a Range
// from the file. No trackers, no DHT, no internet.
func TestStreamFromLocalSeeder(t *testing.T) {
	const fileSize = 512 << 10 // 512 KiB - 8 pieces of 64 KiB
	torrentBytes, dataPath := fixtureTorrent(t, "movie.bin", fileSize)

	// The seeder: its own client whose DataDir holds the data file.
	seedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(seedDir, "movie.bin"), func() []byte {
		b, _ := os.ReadFile(dataPath)
		return b
	}(), 0o644); err != nil {
		t.Fatal(err)
	}
	sc := torrent.NewDefaultClientConfig()
	sc.DataDir = seedDir
	sc.ListenPort = 0
	sc.NoDHT, sc.DisablePEX, sc.DisableUTP = true, true, true
	sc.DisableIPv6 = true
	sc.Seed = true // the seeder must be willing to upload (anacrolix recipe)
	seeder, err := torrent.NewClient(sc)
	if err != nil {
		t.Fatal(err)
	}
	defer seeder.Close()

	var mi metainfo.MetaInfo
	if err := bencode.Unmarshal(torrentBytes, &mi); err != nil {
		t.Fatal(err)
	}
	st, err := seeder.AddTorrent(&mi)
	if err != nil {
		t.Fatal(err)
	}
	<-st.GotInfo()
	if err := st.VerifyData(); err != nil {
		t.Fatalf("seeder verify: %v", err)
	}

	// The manager downloads from the seeder, with a deterministic runtime
	// (no ffprobe on random bytes).
	mgr, err := New(testCfg(t, func(c *config.Config) {
		c.TorrentStartupBufferSec = 1 // 1s of buffer: ~300 bytes at B
		c.TorrentReadinessStreak = 1  // no anti-blip delay for the test
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	oldProbe := runtimeProbe
	runtimeProbe = func(string) float64 { return 600 } // D = 10 min
	defer func() { runtimeProbe = oldProbe }()

	it, err := mgr.AddTorrentFile("movie.torrent", torrentBytes)
	if err != nil {
		t.Fatal(err)
	}
	// Deterministic peer: the seeder's IPv4 listener (it binds 0.0.0.0,
	// reachable over loopback).
	var peerAddr string
	for _, a := range seeder.ListenAddrs() {
		if h, p, err := net.SplitHostPort(a.String()); err == nil && h != "" && !strings.Contains(h, ":") {
			peerAddr = net.JoinHostPort("127.0.0.1", p)
			break
		}
	}
	if peerAddr == "" {
		t.Fatalf("seeder has no IPv4 listener: %v", seeder.ListenAddrs())
	}
	if err := mgr.(*manager).addPeer(it.ID, peerAddr); err != nil {
		t.Fatal(err)
	}

	// Poll until the gate flips (rate sample + complete download). The
	// download over loopback is near-instant; the interesting assertions
	// are the end state and the served Range.
	deadline := time.Now().Add(60 * time.Second)
	var item Item
	for {
		items := mgr.List()
		if len(items) != 1 {
			t.Fatalf("List() = %d items, want 1", len(items))
		}
		item = items[0]
		if item.Streamable && item.ProgressPct == 100 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gate never flipped: last item = %+v", item)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if item.State != "complete" {
		t.Fatalf("state = %q, want complete", item.State)
	}

	// The Reader now serves the whole file: a Range from the middle works
	// and returns the exact bytes on disk.
	req := httptest.NewRequest(http.MethodGet, "/torrents/media?id="+it.ID, nil)
	req.Header.Set("Range", "bytes=100000-100099")
	rec := httptest.NewRecorder()
	mgr.ServeMedia(rec, req, it.ID)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("range after completion: status = %d, want 206", rec.Code)
	}
	if got := rec.Header().Get("Content-Length"); got != "100" {
		t.Fatalf("Content-Length = %q, want 100", got)
	}
	wantBytes, _ := os.ReadFile(dataPath)
	got, err := io.ReadAll(rec.Body)
	if err != nil || !bytes.Equal(got, wantBytes[100000:100100]) {
		t.Fatalf("served bytes mismatch (err=%v, len=%d)", err, len(got))
	}
	// The apparent size header reflects the full file now.
	if got := rec.Header().Get("X-Apparent-Size"); got != fmt.Sprintf("%d", fileSize) {
		t.Fatalf("X-Apparent-Size = %q, want %d", got, fileSize)
	}
}
