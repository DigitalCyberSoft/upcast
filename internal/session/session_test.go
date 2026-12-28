package session_test

// session_test.go exercises the DesktopSession RPC surface over the real
// protocol server with a raw websocket client speaking the app protocol
// (rpc / rpc-callback / message), plus the HTTP media routes.

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/server"
	"github.com/DigitalCyberSoft/upcast/internal/session"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// testEnv is one running server instance for the tests.
type testEnv struct {
	t     *testing.T
	port  int
	mgr   *session.Manager
	store *store.Store
	app   *server.App
	srv   *http.Server
	done  chan struct{}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	// Bind the listener first so the media URLs (built with cfg.Port and
	// the LAN IP) are immediately reachable - the loader picks a LAN IP,
	// so the listener must be on all interfaces.
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		st.Close()
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	cfg := config.Config{
		Version:      "test",
		Port:         port,
		CompatPort:   freePort(t),
		DataDir:      dir,
		FFmpegPath:   "ffmpeg",
		FFprobePath:  "ffprobe",
		CastReceiver: "CC1AD845",
	}
	// noopReg suppresses the keystone first-boot cloud registration (a real
	// network POST that otherwise stalls ~8s per test on an offline CI box).
	mgr, err := session.NewManager(cfg, st, noopReg{})
	if err != nil {
		st.Close()
		t.Fatalf("session.NewManager: %v", err)
	}
	app := server.NewApp(mgr.ResolveMedia, nil)
	// Wire the library-backed hooks: the mobile app's cast LOAD basename
	// routes (/<basename>), the /client-caps handshake (refs #47), and the
	// in-progress serving cap (issue #43) all go through these.
	app.ResolveFile = mgr.ResolveFile
	app.FrontierFor = mgr.FrontierFor
	mux := app.MainHandler(mgr.Keystone().RegisterRoutes)
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	done := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			close(done)
		}
		mgr.Close()
		st.Close()
	})
	return &testEnv{t: t, port: port, mgr: mgr, store: st, app: app, srv: srv, done: done}
}

// --- raw websocket client (the app protocol) --------------------------------

// --- tests -------------------------------------------------------------------

// TestStatusReportsBootVersion: the boot config's Version must reach the
// keystone /status payload through the manager wiring (issue #29 close-out -
// the build-stamped version the server reports on /status).
func TestStatusReportsBootVersion(t *testing.T) {
	env := newTestEnv(t) // boot cfg.Version is "test"
	url := fmt.Sprintf("http://127.0.0.1:%d/status?keystoneId=dev-1&keystoneVersion=2", env.port)
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET /status: %v", err)
	}
	defer resp.Body.Close()
	var body map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode /status: %v", err)
	}
	if body["success"] != true {
		t.Fatalf("status success = %v, want true (full body: %v)", body["success"], body)
	}
	if body["version"] != "test" {
		t.Errorf(`status version = %v, want "test" (the boot config.Version)`, body["version"])
	}
}

// --- helpers -----------------------------------------------------------------

func num(v interface{}) float64 {
	switch n := v.(type) {
	case json.Number:
		f, _ := n.Float64()
		return f
	case float64:
		return n
	}
	return -1
}

func execLookPath(name string) (string, error) {
	for _, d := range strings.Split(os.Getenv("PATH"), ":") {
		if d == "" {
			continue
		}
		if fi, err := os.Stat(filepath.Join(d, name)); err == nil && !fi.IsDir() {
			return name, nil
		}
	}
	return "", fmt.Errorf("not found")
}

// --- in-progress streaming end-to-end (issue #43) ----------------------------
// (getJSON is shared with features_test.go)

// e2eMkvBytes is a 30-second MKV generated once per test run (ffmpeg): the
// fixture needs a long runtime D so the readiness flip (2 consecutive 5 s
// samples) can confirm before the file fills up.
var e2eMkvOnce sync.Once
var e2eMkvBytes []byte
var e2eMkvErr error

func longMkvBytes() ([]byte, error) {
	e2eMkvOnce.Do(func() {
		dir, err := os.MkdirTemp("", "upcast-e2e-mkv-")
		if err != nil {
			e2eMkvErr = err
			return
		}
		defer os.RemoveAll(dir)
		out := filepath.Join(dir, "long.mkv")
		e2eMkvErr = runFFmpeg(
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
			"-t", "30",
			"-map", "0:v", "-map", "1:a",
			"-c:v", "libx264", "-preset", "ultrafast", "-profile:v", "high", "-pix_fmt", "yuv420p",
			"-c:a", "aac", "-b:a", "64k", "-ar:a", "48000", "-ac:a", "2",
			"-shortest", out,
		)
		if e2eMkvErr != nil {
			return
		}
		e2eMkvBytes, e2eMkvErr = os.ReadFile(out)
	})
	return e2eMkvBytes, e2eMkvErr
}

// newInProgressFixture builds a watched folder containing a sparse,
// in-progress-looking MKV: a real playable header prefix written at the front
// and a hole to total. Returns the folder root, the media path and the
// basename (for the /<basename> serving route).
//
// Numbers: total = 320 MiB, runtime D ≈ 30 s ⇒ playback byte-rate B ≈ 11 MB/s.
// A writer below B stays buffering; above B flips the gate to ready.
func newInProgressFixture(t *testing.T) (root, media, basename string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// The scanner excludes /tmp roots, so the fixture lives under $HOME.
	root = filepath.Join(home, ".upcast-e2e-"+fmt.Sprintf("%d", time.Now().UnixNano()))
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })

	mkv, err := longMkvBytes()
	if err != nil {
		t.Fatalf("generate 30s mkv: %v", err)
	}
	basename = "Nightfall 2025 1080p.mkv"
	media = filepath.Join(root, basename)
	f, err := os.Create(media)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(mkv); err != nil {
		t.Fatal(err)
	}
	written := int64(6 * 1048576)
	if len(mkv) > int(written) {
		written = int64(len(mkv))
	}
	if _, err := f.Write(make([]byte, written-int64(len(mkv)))); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(320 * 1048576); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return root, media, basename
}

// runFFmpeg executes ffmpeg with the given args (the test harness's
// mediatest uses the same binary).
func runFFmpeg(args ...string) error {
	cmd := exec.Command("ffmpeg", args...)
	return cmd.Run()
}

// frontierWriter grows the written region of an in-progress sparse file at a
// controllable rate (the engine-free download rate R the readiness poller
// measures). rate is a *int64 (bytes/s) so the test can change it live.
func startFrontierWriter(t *testing.T, media string, rate *int64) *int64 {
	t.Helper()
	stop := make(chan struct{})
	go func() {
		f, err := os.OpenFile(media, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		defer f.Close()
		buf := make([]byte, 1<<20)
		var pos int64 = 6 * 1048576 // the initial written prefix (fixture minimum)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				n := int64(atomic.LoadInt64(rate)) / 20 // per 50 ms tick
				if n <= 0 {
					continue
				}
				if n > int64(len(buf)) {
					n = int64(len(buf))
				}
				if _, err := f.WriteAt(buf[:n], pos); err != nil {
					return
				}
				pos += n
			}
		}
	}()
	t.Cleanup(func() { close(stop) })
	return rate
}

// TestInProgressStreamingBufferingGate: with the feature enabled, an
// in-progress sequential download surfaces as an in-progress item whose
// readiness gate refuses /load-media while the download rate is below
// playback, and whose /<basename> serving is capped to the safe prefix.
func TestInProgressStreamingBufferingGate(t *testing.T) {
	if _, err := execLookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if _, err := execLookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}
	env := newTestEnv(t)
	if err := env.store.Settings().Set(store.KeyStreamInProgressEnabled, true); err != nil {
		t.Fatal(err)
	}
	root, media, basename := newInProgressFixture(t)

	// Watch the folder (minDuration 0 = no minimum import filter).
	j := getJSON(t, env.port, "/directories/add?path="+url.QueryEscape(root)+"&minDuration=0")
	if !j["success"].(bool) {
		t.Fatalf("add directory: %v", j)
	}

	// A download rate well below the ~11 MB/s playback rate (320 MiB / 30 s):
	// the gate must stay closed.
	rate := int64(4 * 1048576)
	startFrontierWriter(t, media, &rate)

	// Wait for the item to be surfaced and tracked (inProgressStream appears).
	mediaID := url.QueryEscape(media)
	deadline := time.Now().Add(30 * time.Second)
	for {
		st := getJSON(t, env.port, "/status?keystoneId=dev-e2e&keystoneVersion=2&mediaId="+mediaID)
		if rs, ok := st["inProgressStream"].(map[string]interface{}); ok && rs["inProgress"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("in-progress item never surfaced in /status")
		}
		time.Sleep(200 * time.Millisecond)
	}

	// The readiness snapshot is live: not streamable, buffering % < 100.
	st := getJSON(t, env.port, "/status?keystoneId=dev-e2e&keystoneVersion=2&mediaId="+mediaID)
	rs := st["inProgressStream"].(map[string]interface{})
	if rs["streamable"] != false {
		t.Fatalf("streamable = %v, want false while buffering", rs["streamable"])
	}
	if num(rs["readiness"]) >= 100 {
		t.Fatalf("readiness = %v, want < 100 while buffering", rs["readiness"])
	}
	if rs["sequential"] != true {
		t.Fatalf("sequential = %v, want true (agnostic path)", rs["sequential"])
	}

	// The server-side gate refuses the load while not ready.
	j = getJSON(t, env.port, "/load-media?mediaId="+mediaID+"&keystoneId=dev-e2e&keystoneVersion=2&startTime=0")
	if j["success"] == true {
		t.Fatal("load-media succeeded while the item is not streamable")
	}
	if reason, _ := j["reason"].(string); reason != "still-downloading" {
		t.Fatalf("load-media reason = %q, want %q", reason, "still-downloading")
	}

	// Serving is capped to the safe prefix: the /<basename> route reports a
	// resource smaller than the 48 MiB apparent size and never serves more
	// than it advertises.
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/%s", env.port, basename))
	if err != nil {
		t.Fatalf("basename GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("basename status = %d, want 200", resp.StatusCode)
	}
	cl := int64(0)
	if h := resp.Header.Get("Content-Length"); h != "" {
		cl, _ = strconv.ParseInt(h, 10, 64)
	}
	if cl >= 320*1048576 || cl <= 0 {
		t.Fatalf("Content-Length = %d, want 0 < len < %d (frontier-capped)", cl, 320*1048576)
	}
	if int64(len(body)) != cl {
		t.Fatalf("body = %d bytes, Content-Length = %d (must not serve past written bytes)", len(body), cl)
	}
}

// TestInProgressStreamingFlipsReady: when the download rate outruns playback
// (R > B), the readiness gate flips to Streamable (2-sample confirmed) and
// /load-media starts succeeding.
func TestInProgressStreamingFlipsReady(t *testing.T) {
	if _, err := execLookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if _, err := execLookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}
	env := newTestEnv(t)
	if err := env.store.Settings().Set(store.KeyStreamInProgressEnabled, true); err != nil {
		t.Fatal(err)
	}
	root, media, _ := newInProgressFixture(t)

	j := getJSON(t, env.port, "/directories/add?path="+url.QueryEscape(root)+"&minDuration=0")
	if !j["success"].(bool) {
		t.Fatalf("add directory: %v", j)
	}
	// Download rate well ABOVE the ~11 MB/s playback rate: playable at any %.
	rate := int64(14 * 1048576)
	startFrontierWriter(t, media, &rate)

	mediaID := url.QueryEscape(media)
	deadline := time.Now().Add(60 * time.Second)
	for {
		st := getJSON(t, env.port, "/status?keystoneId=dev-e2e&keystoneVersion=2&mediaId="+mediaID)
		rs, ok := st["inProgressStream"].(map[string]interface{})
		if ok && rs["streamable"] == true {
			if num(rs["readiness"]) != 100 {
				t.Fatalf("readiness = %v, want 100 when ready", rs["readiness"])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("readiness gate never flipped to streamable")
		}
		time.Sleep(300 * time.Millisecond)
	}

	// With the gate open, /load-media succeeds (the full load flow runs).
	j = getJSON(t, env.port, "/load-media?mediaId="+mediaID+"&keystoneId=dev-e2e&keystoneVersion=2&startTime=0")
	if j["success"] != true {
		t.Fatalf("load-media = %v after the flip, want success", j)
	}
}

// --- issue 34: durable hide over the real HTTP stack -------------------------
// (getJSON is shared with features_test.go)

// TestLibraryHideEndToEnd drives the issue-34 hide flow over the real server
// (real store + real MediaLibrary + real keystone routes): hide removes the
// clip from the full library sync, emits a DELETED journal entry for the
// incremental sync, /library/hidden lists it, and unhide clears the entry.
func TestLibraryHideEndToEnd(t *testing.T) {
	env := newTestEnv(t)
	const devID = "e2e-device"
	const path = "/media/clips/Clip.One.mkv"

	// Seed the library directly (a scan is not needed for the contract).
	movie := store.Doc{"type": "movie", "path": path, "title": "Clip One", "dateModified": 1700000000000}
	if err := env.store.Library().AddMovie(movie); err != nil {
		t.Fatal(err)
	}

	// Pair the device (auto-approved headless), then full-sync: the clip is there.
	if j := getJSON(t, env.port, "/pair?name="+url.QueryEscape("e2e")+"&keystoneId="+devID+"&keystoneVersion=2"); j["success"] != true {
		t.Fatalf("pair: %v", j)
	}
	j := getJSON(t, env.port, "/library?keystoneId="+devID+"&keystoneVersion=2&forceFullSync=1")
	changes, _ := j["changes"].([]interface{})
	if len(changes) != 1 {
		t.Fatalf("full sync before hide: %d changes (%v)", len(changes), j)
	}

	// Hide over HTTP → success.
	if j := getJSON(t, env.port, "/library/hide?path="+url.QueryEscape(path)+"&keystoneId="+devID+"&keystoneVersion=2"); j["success"] != true {
		t.Fatalf("hide: %v", j)
	}
	// The live doc is gone: full sync now has zero changes.
	j = getJSON(t, env.port, "/library?keystoneId="+devID+"&keystoneVersion=2&forceFullSync=1")
	if changes, _ := j["changes"].([]interface{}); len(changes) != 0 {
		t.Fatalf("full sync after hide: %d changes (%v)", len(changes), j)
	}
	// The hide list shows it.
	j = getJSON(t, env.port, "/library/hidden?keystoneId="+devID+"&keystoneVersion=2")
	hidden, _ := j["hidden"].([]interface{})
	if len(hidden) != 1 {
		t.Fatalf("hidden after hide: %v", j)
	}
	if e := hidden[0].(map[string]interface{}); e["path"] != path {
		t.Fatalf("hidden entry: %v", e)
	}
	// A paired device with needsRefresh=false gets the DELETED entry on its
	// next incremental sync (already-synced mobile devices drop the tile).
	if err := env.store.Devices().SetDeviceNeedsRefresh(devID, false); err != nil {
		t.Fatal(err)
	}
	j = getJSON(t, env.port, "/library?keystoneId="+devID+"&keystoneVersion=2")
	if resync, _ := j["resync"].(bool); resync {
		t.Fatalf("expected an incremental sync, got resync: %v", j)
	}
	incs, _ := j["changes"].([]interface{})
	if len(incs) != 1 {
		t.Fatalf("incremental changes: %v", j)
	}
	if c := incs[0].(map[string]interface{}); c["changeType"] != "DELETED" || c["path"] != path {
		t.Fatalf("incremental change: %v", c)
	}

	// Unhide clears the hide entry (the file does not exist on disk, so
	// nothing is re-imported - it returns on the next scan after a re-add).
	if j := getJSON(t, env.port, "/library/unhide?path="+url.QueryEscape(path)+"&keystoneId="+devID+"&keystoneVersion=2"); j["success"] != true {
		t.Fatalf("unhide: %v", j)
	}
	j = getJSON(t, env.port, "/library/hidden?keystoneId="+devID+"&keystoneVersion=2")
	if hidden, _ := j["hidden"].([]interface{}); len(hidden) != 0 {
		t.Fatalf("hidden after unhide: %v", j)
	}
}

// httpGetJSON fetches a URL and decodes the JSON body.
func httpGetJSON(t *testing.T, u string) map[string]interface{} {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("GET %s decode: %v", u, err)
	}
	return out
}
