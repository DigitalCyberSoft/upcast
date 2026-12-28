package keystone

// receiverdebug.go backs the Settings tab's "Send debug info" flow. The receiver
// POSTs a JSON bundle of its state to /receiver-debug; the server stores it
// briefly, LOGS it (so it also lands in server.log for support), and returns an
// id. /receiver-debug/qr renders a QR of the phone URL; scanning it opens
// /receiver-debug?id=, a phone page that copies the bundle to the clipboard for
// pasting back. A LAN diagnostic surface, like /receiver-log.

import (
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"html"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// upcastApk is the sideloadable Android TV app: a thin WebView that loads the
// receiver from the LAN server, so the receiver UI updates itself (no reinstall);
// it appears in the Google TV app row (LEANBACK_LAUNCHER). Served at /get.apk.
//
//go:embed upcast-tv.apk
var upcastApk []byte

// ApkVersion is the versionName of the APK this server embeds/serves at /get.apk.
// It MUST match android:versionName in tools/upcast-tv/AndroidManifest.xml (bump
// both together and rebuild the APK). The running app reports its own versionName
// as ?apkv=; the receiver Settings tab compares the two to flag an outdated app.
const ApkVersion = "1.10"

// ApkVersionCode is the app's android:versionCode, kept in sync with
// tools/upcast-tv/AndroidManifest.xml (TestApkVersionMatchesManifest). The TV app
// updates itself from GitHub, or from a server that offers a higher one.
const ApkVersionCode = 11

// GetApk serves the Android TV APK at /get.apk for sideloading.
func (ks *KeystoneServer) GetApk(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/vnd.android.package-archive")
	w.Header().Set("Content-Disposition", `attachment; filename="upcast-tv.apk"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(upcastApk)))
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(upcastApk)
}

type debugEntry struct {
	body []byte
	at   time.Time
	ip   string
}

var (
	debugMu    sync.Mutex
	debugStore = map[string]debugEntry{}
	debugOrder []string
)

const maxDebugEntries = 40

// onePxGif is a 1x1 transparent GIF returned to an image-beacon store request.
var onePxGif = []byte{
	0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 0x01, 0x00, 0x01, 0x00, 0x80, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x21, 0xf9, 0x04, 0x01, 0x00, 0x00, 0x00,
	0x00, 0x2c, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x02, 0x02,
	0x44, 0x01, 0x00, 0x3b,
}

// storeDebug records one debug bundle under id, evicts the oldest past the cap,
// and logs it so the bundle also lands in server.log.
func storeDebug(id string, body []byte, ip string) {
	debugMu.Lock()
	debugStore[id] = debugEntry{body: body, at: time.Now(), ip: ip}
	debugOrder = append(debugOrder, id)
	for len(debugOrder) > maxDebugEntries {
		delete(debugStore, debugOrder[0])
		debugOrder = debugOrder[1:]
	}
	debugMu.Unlock()
	log.Infof(ns, "receiver-debug %s from %s: %s", id, ip, string(body))
}

func newDebugID() string {
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format("150405.000")))
	}
	return hex.EncodeToString(b[:])
}

func reqIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ReceiverDebug: POST stores + logs a debug bundle and returns {id,url}; GET
// ?id= renders a phone page that copies the bundle to the clipboard.
func (ks *KeystoneServer) ReceiverDebug(w http.ResponseWriter, r *http.Request) {
	if allowCrossOriginRead(w, r) { // the patch POSTs cross-origin from the CDN page
		return
	}
	if r.Method == http.MethodPost { // same-origin clients (the mock) can POST a body
		body, _ := io.ReadAll(io.LimitReader(r.Body, 256*1024))
		id := r.URL.Query().Get("id")
		if id == "" {
			id = newDebugID()
		}
		storeDebug(id, body, reqIP(r))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`{"id":"` + id + `","url":"http://` + r.Host + "/receiver-debug?id=" + id + `"}`))
		return
	}
	q := r.URL.Query()
	// GET with data= is the IMAGE-BEACON store path: the real TV cannot POST via
	// fetch (mixed content from the https CDN page), but an image GET works. The
	// client mints the id so it can render the QR for it immediately.
	if data := q.Get("data"); data != "" {
		id := q.Get("id")
		if id == "" {
			id = newDebugID()
		}
		storeDebug(id, []byte(data), reqIP(r))
		w.Header().Set("Content-Type", "image/gif")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(onePxGif)
		return
	}
	id := q.Get("id")
	debugMu.Lock()
	e, ok := debugStore[id]
	debugMu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if !ok {
		_, _ = w.Write([]byte("<!doctype html><meta name=viewport content=\"width=device-width,initial-scale=1\"><title>Upcast debug</title><body style=\"font-family:sans-serif;padding:24px;background:#0b0d12;color:#e8ebf2\">This debug link has expired. On the TV open Settings and choose Send debug info again."))
		return
	}
	_, _ = w.Write([]byte(debugPageHTML(string(e.body))))
}

// ReceiverDebugQR serves a QR PNG encoding the phone URL for a debug id, so the
// TV can display it for a phone to scan.
func (ks *KeystoneServer) ReceiverDebugQR(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	url := "http://" + r.Host + "/receiver-debug?id=" + id
	png, err := qrcode.Encode(url, qrcode.Medium, 360)
	if err != nil {
		http.Error(w, "qr", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	_, _ = w.Write(png)
}

// GetApkQR serves GET /get.apk/qr: a QR of the /get.apk download URL, shown on the
// receiver's Settings tab so a phone can scan it to download + sideload the latest app.
func (ks *KeystoneServer) GetApkQR(w http.ResponseWriter, r *http.Request) {
	png, err := qrcode.Encode("http://"+r.Host+"/get.apk", qrcode.Medium, 360)
	if err != nil {
		http.Error(w, "qr", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	_, _ = w.Write(png)
}

// debugPageHTML is the phone-facing page: it shows the bundle and copies it to
// the clipboard (auto on load, plus a button), for pasting back into support.
func debugPageHTML(jsonBody string) string {
	esc := html.EscapeString(jsonBody)
	return "<!doctype html><meta name=viewport content=\"width=device-width,initial-scale=1\"><title>Upcast debug</title>" +
		"<style>body{font:15px/1.5 -apple-system,BlinkMacSystemFont,sans-serif;margin:0;background:#0b0d12;color:#e8ebf2;padding:18px}" +
		"h3{margin:0 0 12px}button{font-size:17px;padding:13px 20px;border-radius:12px;border:0;background:#ff7a18;color:#160a00;font-weight:800}" +
		"#s{margin-left:10px;color:#8fe6b3;font-weight:700}pre{white-space:pre-wrap;word-break:break-word;background:#151922;padding:14px;border-radius:12px;font:12px/1.45 ui-monospace,monospace;margin-top:14px;max-height:62vh;overflow:auto}</style>" +
		"<h3>Upcast receiver debug</h3><button id=c>Copy debug info</button><span id=s></span>" +
		"<pre id=d>" + esc + "</pre>" +
		"<script>var t=document.getElementById('d').textContent;function cp(){try{navigator.clipboard.writeText(t).then(function(){document.getElementById('s').textContent='Copied to clipboard';},function(){document.getElementById('s').textContent='Long-press the text to copy';});}catch(e){document.getElementById('s').textContent='Long-press the text to copy';}}document.getElementById('c').onclick=cp;setTimeout(cp,300);</script>"
}
