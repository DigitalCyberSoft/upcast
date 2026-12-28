package session_test

// features_test.go - T2 feature tests over the real server stack (protocol
// server + desktop session + store + keystone + library scanner + media
// sources):
//
//   [1] LAST PLAYBACK POSITION - RPC round-trip, top-5 recently watched,
//       persistence across reopen
//   [2] LIBRARY STATUS - fixture tree, watched-dir events, pairing, keystone
//       full + incremental sync, change journal, unpair
//   [3] playlists - RPC + events + persistence
//   [4] subtitles - /subtitles content type
//   [5] media serving - HLS master/segment, direct range, screenshot
//   [6] settings TTL

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// --- feature client: like testClient but answers server->client RPCs ----------

// --- helpers ------------------------------------------------------------------

// getJSON fetches a keystone endpoint.
func getJSON(t *testing.T, port int, path string) map[string]interface{} {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var m map[string]interface{}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("GET %s: bad json %q: %v", path, body, err)
	}
	return m
}

func strList(v interface{}) []string {
	arr, _ := v.([]interface{})
	var out []string
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// writeFileAtomic puts a media file into a watched directory in one step
// (write a non-media temp name, then rename), as a finished download lands.
// A plain WriteFile lets the scanner record the file mid-write - on Windows
// os.ReadDir reports the lazily-updated directory-entry size/mtime - so a
// later diff emits a spurious MODIFIED for it.
func writeFileAtomic(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp := path + ".writing"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func numOf(v interface{}) int64 {
	if n, ok := v.(json.Number); ok {
		i, _ := n.Int64()
		return i
	}
	return -1
}

// --- [1] LAST PLAYBACK POSITION ------------------------------------------------

// TestProgressPersistenceAcrossReopen: check-off #1c - the value survives a
// full store close + reopen on the same data dir (the server-restart
// scenario).
func TestProgressPersistenceAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := "/mnt/media/Persist Me.mkv"
	if err := st.Progress().SetFileProgress(p, 42.5, 600); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	gotP, gotD, err := st2.Progress().GetFileProgress(p)
	if err != nil || gotP != 42.5 || gotD != 600 {
		t.Fatalf("after reopen = (%v, %v, %v), want (42.5, 600, nil)", gotP, gotD, err)
	}
}

// --- [2] LIBRARY STATUS --------------------------------------------------------

// --- [3] playlists -------------------------------------------------------------

// TestPlaylistPersistenceAcrossReopen: the RPC-created playlist + repeat mode
// survive a store reopen.
func TestPlaylistPersistenceAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	pl, err := st.Playlists().CreatePlaylist("T2 Persist")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Settings().Set(store.KeyPlaylistRepeatMode, "one"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	list, err := st2.Playlists().GetPlaylistList()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range list {
		if d.GetString("name") == "T2 Persist" && d.GetID() == pl.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("playlist not persisted: %v", list)
	}
	if v, err := st2.Settings().Get(store.KeyPlaylistRepeatMode); err != nil || v != "one" {
		t.Fatalf("repeat mode not persisted: %v %v", v, err)
	}
}

// --- [4] subtitles -------------------------------------------------------------

// --- [5] media serving ---------------------------------------------------------

func ffprobeStreamCodec(t *testing.T, file, streamType string) string {
	t.Helper()
	cmd := exec.Command("ffprobe", "-v", "error", "-select_streams", streamType+":0",
		"-show_entries", "stream=codec_name", "-of", "default=noprint_wrappers=1:nokey=1", file)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe %s: %v (%s)", file, err, out)
	}
	return strings.TrimSpace(string(out))
}

// genHLSMKV builds an mkv whose video requires a transcode on the default
// receiver profile (h264 10-bit → hls-vo), so the load flow picks HLS.
func genHLSMKV(t *testing.T, path string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "6", "-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-pix_fmt", "yuv420p10le", "-b:v", "800k",
		"-c:a", "aac", "-b:a", "128k", "-ar", "48000", "-ac", "2",
		"-shortest", path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg hls mkv: %v (%s)", err, out)
	}
}

// --- [6] settings TTL ----------------------------------------------------------
