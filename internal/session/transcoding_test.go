package session_test

// transcoding_test.go: the refs #47 integration surface over the real server
// stack (testEnv): the /client-caps browser handshake, the device specs on
// /load-media, and the transcode block on /status.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
)

func capsBody(video []string, formats []string) []byte {
	b, _ := json.Marshal(map[string]interface{}{
		"codecs":  map[string]interface{}{"video": video, "audio": []string{"aac", "opus", "mp3", "flac"}},
		"formats": formats,
		"screen":  map[string]interface{}{"width": 1280, "height": 720, "dpr": 1},
		"net":     map[string]interface{}{"type": "wifi", "effectiveType": "4g", "saveData": false},
	})
	return b
}

func postCaps(t *testing.T, port int, name string, body []byte) map[string]interface{} {
	t.Helper()
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/client-caps?name=%s", port, url.QueryEscape(name)),
		"application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /client-caps: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /client-caps status = %d", resp.StatusCode)
	}
	var out map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("POST /client-caps decode: %v", err)
	}
	return out
}

// TestClientCapsHandshake: the browser capability handshake (refs #47). A
// browser that canPlayType's h264 but NOT hevc must get "transcode needed"
// for an HEVC file and "direct" for an H.264 one - the decision the local
// player acts on before pointing <video> at a file.
func TestClientCapsHandshake(t *testing.T) {
	if _, err := execLookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	env := newTestEnv(t)
	fx := mediatest.Ensure(t)
	// Point the library-scoped resolver at the fixture dir (the testEnv
	// library has no watched folders).
	env.app.ResolveFile = func(name string) (string, bool) {
		p := filepath.Join(fx.Dir, name)
		if _, err := os.Stat(p); err != nil {
			return "", false
		}
		return p, true
	}

	// Chrome-on-Linux-like matrix: h264/vp9/av1 video, no hevc.
	chrome := capsBody([]string{"h264", "vp9", "av1"}, []string{"mp4", "webm", "ogg", "matroska,webm", "mov,mp4,m4a,3gp,3g2,mj2", "mp3", "flac"})

	if fx.HEVC != "" {
		plan := postCaps(t, env.port, filepath.Base(fx.HEVC), chrome)
		if plan["success"] != true {
			t.Fatalf("client-caps hevc: %v", plan)
		}
		if plan["transcodeNeeded"] != true || plan["transcodeVideo"] != true {
			t.Errorf("hevc plan = %v, want transcodeVideo", plan)
		}
		if plan["sourceCodec"] != "hevc" {
			t.Errorf("sourceCodec = %v, want hevc", plan["sourceCodec"])
		}
		if plan["direct"] != false {
			t.Errorf("hevc plan must not be direct: %v", plan)
		}
		// Honest message for the local player.
		msg, _ := plan["message"].(string)
		if msg == "" {
			t.Errorf("hevc plan missing message: %v", plan)
		}
	}

	// The same browser direct-plays the H.264 mp4.
	plan := postCaps(t, env.port, filepath.Base(fx.MP4), chrome)
	if plan["success"] != true {
		t.Fatalf("client-caps mp4: %v", plan)
	}
	if plan["direct"] != true || plan["transcodeNeeded"] != false {
		t.Errorf("mp4 plan = %v, want direct", plan)
	}

	// A TV-class matrix WITH hevc (Google TV) direct-plays the HEVC file.
	if fx.HEVC != "" {
		tv := capsBody([]string{"h264", "hevc", "vp9", "av1"}, []string{"mp4", "webm", "ogg", "matroska,webm", "mov,mp4,m4a,3gp,3g2,mj2", "mp3", "flac"})
		plan := postCaps(t, env.port, filepath.Base(fx.HEVC), tv)
		if plan["success"] != true {
			t.Fatalf("client-caps hevc+tv: %v", plan)
		}
		if plan["direct"] != true || plan["transcodeNeeded"] != false {
			t.Errorf("hevc+tv plan = %v, want direct", plan)
		}
	}
}

// TestClientCapsSecurity: /client-caps resolves names through ResolveFile
// only - path traversal and unknown names must 404, exactly like
// serveLibraryFile.
func TestClientCapsSecurity(t *testing.T) {
	env := newTestEnv(t)
	for _, name := range []string{"../etc/passwd", "a/b", "missing.mkv"} {
		resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/client-caps?name=%s", env.port, url.QueryEscape(name)),
			"application/json", bytes.NewReader(capsBody([]string{"h264"}, []string{"mp4"})))
		if err != nil {
			t.Fatalf("POST %s: %v", name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("client-caps name=%q status = %d, want 404", name, resp.StatusCode)
		}
	}
}

// TestLoadMediaDeviceSpecsAndStatus: the device specs carried on /load-media
// (refs #47 requirement comment) are echoed on /status, and the transcode
// block appears once media is loaded (the webm's vp9 forces an hls-vo
// transcode under the default receiver profile).
func TestLoadMediaDeviceSpecsAndStatus(t *testing.T) {
	if _, err := execLookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	env := newTestEnv(t)
	fx := mediatest.Ensure(t)

	// Load the mp4 with client device specs (cellular + data-saver).
	loadURL := fmt.Sprintf("http://127.0.0.1:%d/load-media?keystoneId=k&keystoneVersion=2&mediaId=%s&startTime=0&screenW=1280&screenH=720&dpr=2&netType=cellular&effectiveType=3g&saveData=1&maxBitrate=1500",
		env.port, url.QueryEscape(fx.MP4))
	resp, err := http.Get(loadURL)
	if err != nil {
		t.Fatalf("load-media: %v", err)
	}
	defer resp.Body.Close()
	var load map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&load); err != nil {
		t.Fatalf("load-media decode: %v", err)
	}
	if load["success"] != true {
		t.Fatalf("load-media success = %v (%v)", load["success"], load)
	}

	// /status echoes the specs and the transcode state.
	statusURL := fmt.Sprintf("http://127.0.0.1:%d/status?keystoneId=k&keystoneVersion=2", env.port)
	st := httpGetJSON(t, statusURL)
	if st["success"] != true {
		t.Fatalf("status = %v", st)
	}
	specs, ok := st["deviceSpecs"].(map[string]interface{})
	if !ok {
		t.Fatalf("status missing deviceSpecs: %v", st)
	}
	if specs["resolution"] != "1280x720" || specs["netType"] != "cellular" ||
		specs["effectiveType"] != "3g" || specs["saveData"] != true ||
		specs["dpr"] != "2" || fmt.Sprint(specs["maxBitrate"]) != "1500" {
		t.Errorf("deviceSpecs = %v", specs)
	}

	// The mp4 (h264+aac) direct-plays: the transcode block says direct.
	tr, ok := st["transcode"].(map[string]interface{})
	if !ok {
		t.Fatalf("status missing transcode block: %v", st)
	}
	if tr["direct"] != true || tr["hls"] != false {
		t.Errorf("mp4 transcode = %v, want direct", tr)
	}
	// Host capability record surfaces.
	if tr["transcodeAvailable"] != true {
		t.Errorf("transcodeAvailable = %v (ffmpeg should be present)", tr["transcodeAvailable"])
	}
	if tr["encoder"] == nil || tr["encoder"] == "" {
		t.Errorf("encoder missing: %v", tr)
	}

	// The media URL serves bytes (the load really happened).
	if mid, _ := st["mediaId"].(string); mid == "" {
		t.Errorf("mediaId missing after load: %v", st)
	}

	// The HEVC file (the #47 scenario) forces a real transcode decision:
	// hls-vo, with the honest badge message.
	if fx.HEVC != "" {
		loadURL := fmt.Sprintf("http://127.0.0.1:%d/load-media?keystoneId=k&keystoneVersion=2&mediaId=%s&startTime=0",
			env.port, url.QueryEscape(fx.HEVC))
		resp, err := http.Get(loadURL)
		if err != nil {
			t.Fatalf("load-media hevc: %v", err)
		}
		var load map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&load); err != nil {
			t.Fatalf("load-media hevc decode: %v", err)
		}
		resp.Body.Close()
		if load["success"] != true {
			t.Fatalf("load-media hevc success = %v (%v)", load["success"], load)
		}
		st := httpGetJSON(t, statusURL)
		tr, ok := st["transcode"].(map[string]interface{})
		if !ok {
			t.Fatalf("status missing transcode block: %v", st)
		}
		if tr["direct"] != false || tr["hls"] != true || tr["transcodeVideo"] != true {
			t.Errorf("hevc transcode = %v, want hls video transcode", tr)
		}
		if tr["sourceCodec"] != "hevc" {
			t.Errorf("sourceCodec = %v, want hevc", tr["sourceCodec"])
		}
		msg, _ := tr["message"].(string)
		if !strings.Contains(msg, "Transcoding") {
			t.Errorf("hevc message = %q, want the Transcoding badge line", msg)
		}
	}
	// Host capability record surfaces.
	if tr["transcodeAvailable"] != true {
		t.Errorf("transcodeAvailable = %v (ffmpeg should be present)", tr["transcodeAvailable"])
	}
	if tr["encoder"] == nil || tr["encoder"] == "" {
		t.Errorf("encoder missing: %v", tr)
	}

	// The media URL serves bytes (the load really happened).
	if mid, _ := st["mediaId"].(string); mid == "" {
		t.Errorf("mediaId missing after load: %v", st)
	}
}

// TestLoadMediaWithoutSpecsOmitsField: no specs on /load-media → /status has
// no deviceSpecs key (additive contract).
func TestLoadMediaWithoutSpecsOmitsField(t *testing.T) {
	if _, err := execLookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	env := newTestEnv(t)
	fx := mediatest.Ensure(t)

	loadURL := fmt.Sprintf("http://127.0.0.1:%d/load-media?keystoneId=k&keystoneVersion=2&mediaId=%s&startTime=0",
		env.port, url.QueryEscape(fx.MP4))
	resp, err := http.Get(loadURL)
	if err != nil {
		t.Fatalf("load-media: %v", err)
	}
	resp.Body.Close()

	st := httpGetJSON(t, fmt.Sprintf("http://127.0.0.1:%d/status?keystoneId=k&keystoneVersion=2", env.port))
	if _, ok := st["deviceSpecs"]; ok {
		t.Errorf("deviceSpecs must be omitted without specs: %v", st)
	}
	if _, ok := st["transcode"]; !ok {
		t.Errorf("transcode must be present after a load: %v", st)
	}
}
