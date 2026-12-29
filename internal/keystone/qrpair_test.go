package keystone

// Handler tests for the QR-pairing endpoints (issue #50): the loopback gate
// on the mint + management routes, the simulated-remote claim→confirm flow
// (device added, replay + wrong pick + timeout refused), the rate limit, and
// the PNG renderer.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// remoteRequest builds a request as if it came from a phone on the LAN
// (non-loopback RemoteAddr) so the loopback gate can be exercised against the
// real handler.
func remoteRequest(t *testing.T, method, path string, body interface{}) *http.Request {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	r := httptest.NewRequest(method, path, rd)
	r.RemoteAddr = "192.168.1.77:54321"
	return r
}

func TestPairQRJSONLoopbackGate(t *testing.T) {
	h := newHarness(t, nil)
	defer h.srv.Close()

	// Loopback may mint (httptest.NewRequest defaults to a non-loopback
	// RemoteAddr, so pin one).
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/pair/qr.json", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	h.ks.PairQRJSON(rec, r)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"success":true`) {
		t.Fatalf("loopback mint refused: %d %s", rec.Code, rec.Body.String())
	}
	var p PairPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if p.Code == "" || !strings.Contains(p.Payload, "/app#pair?") {
		t.Errorf("payload envelope incomplete: %+v", p)
	}

	// A LAN client must be refused.
	rec = httptest.NewRecorder()
	h.ks.PairQRJSON(rec, remoteRequest(t, http.MethodGet, "/pair/qr.json", nil))
	if strings.Contains(rec.Body.String(), `"success":true`) {
		t.Errorf("non-loopback mint succeeded: %s", rec.Body.String())
	}
}

func TestPairQRPNGDecodable(t *testing.T) {
	h := newHarness(t, nil)
	defer h.srv.Close()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/pair/qr.png", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	h.ks.PairQRPNG(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("png endpoint status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("Content-Type = %q, want image/png", ct)
	}
	img, err := png.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("response is not a decodable PNG: %v", err)
	}
	if img.Bounds().Dx() != 256 || img.Bounds().Dy() != 256 {
		t.Errorf("QR size = %dx%d, want 256x256", img.Bounds().Dx(), img.Bounds().Dy())
	}
	// A new QR must be minted per request (single-use tokens: the previous
	// image's secret is burned once the new one exists? no - mints are
	// independent; assert the images differ).
	rec2 := httptest.NewRecorder()
	r2 := httptest.NewRequest(http.MethodGet, "/pair/qr.png", nil)
	r2.RemoteAddr = "127.0.0.1:1234"
	h.ks.PairQRPNG(rec2, r2)
	if bytes.Equal(rec.Body.Bytes(), rec2.Body.Bytes()) {
		t.Error("two QR renders are byte-identical (same secret reused?)")
	}
}

// TestPairQRPNGRefusedOffLoopback exercises the gate on the PNG route.
func TestPairQRPNGRefusedOffLoopback(t *testing.T) {
	h := newHarness(t, nil)
	defer h.srv.Close()
	rec := httptest.NewRecorder()
	h.ks.PairQRPNG(rec, remoteRequest(t, http.MethodGet, "/pair/qr.png", nil))
	if strings.Contains(rec.Body.String(), `"success":true`) {
		t.Errorf("non-loopback QR render succeeded: %s", rec.Body.String())
	}
}

// claimAs posts /pair/claim from a simulated remote client.
func claimAs(t *testing.T, h *harness, token, keystoneID string) (int, map[string]interface{}) {
	t.Helper()
	rec := httptest.NewRecorder()
	body := map[string]interface{}{
		"token":      token,
		"keystoneId": keystoneID,
		"name":       "Sam's iPhone",
		"platform":   "iOS",
	}
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "/pair/claim", bytes.NewReader(b))
	r.RemoteAddr = "192.168.1.77:54321"
	h.ks.PairClaim(rec, r)
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// confirmAs posts /pair/confirm from the same simulated remote.
func confirmAs(t *testing.T, h *harness, token, code, keystoneID string) (int, map[string]interface{}) {
	t.Helper()
	rec := httptest.NewRecorder()
	body := map[string]interface{}{"token": token, "code": code, "keystoneId": keystoneID}
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "/pair/confirm", bytes.NewReader(b))
	r.RemoteAddr = "192.168.1.77:54321"
	h.ks.PairConfirm(rec, r)
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// TestQRFullloopbackMintToRemotePair is the simulated-remote integration
// regression: mint over loopback, claim + confirm from a LAN phone, device
// added + registry entry; replay, wrong pick and timeout all refused.
func TestQRFullloopbackMintToRemotePair(t *testing.T) {
	h := newHarness(t, nil)
	defer h.srv.Close()
	// This scenario makes many claim/confirm attempts from one IP; the rate
	// limiter is exercised in its own test, so widen the burst here.
	h.ks.rl.burst = 100

	// 1. Mint over loopback.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/pair/qr.json", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	h.ks.PairQRJSON(rec, req)
	var p PairPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode mint: %v", err)
	}
	secret := extractPairToken(t, p.Payload)
	serverID := extractPairID(t, p.Payload)

	// 2. A phone claims it (remote address) with its device identity.
	clientID := "client-uuid:client-uuid"
	code, out := claimAs(t, h, secret, clientID)
	if code != http.StatusOK || out["success"] != true {
		t.Fatalf("claim refused: %d %v", code, out)
	}
	candsRaw, _ := out["candidates"].([]interface{})
	cands := make([]string, 0, len(candsRaw))
	for _, c := range candsRaw {
		cands = append(cands, c.(string))
	}
	if len(cands) != pairCandidateCount {
		t.Fatalf("candidate count = %d, want %d", len(cands), pairCandidateCount)
	}

	// 3. Wrong pick: refused, and the secret is burned.
	found := false
	for _, c := range cands {
		if c == p.Code {
			found = true
		}
	}
	if !found {
		t.Fatalf("the server-screen code %q is not among the candidates %v", p.Code, cands)
	}
	wrong := "0000"
	if p.Code == wrong {
		wrong = "1111"
	}
	code, out = confirmAs(t, h, secret, wrong, clientID)
	if code != http.StatusOK || out["success"] == true {
		t.Fatalf("wrong pick accepted: %d %v", code, out)
	}
	// Re-claim must now fail - the wrong pick burned the secret.
	if _, out := claimAs(t, h, secret, clientID); out["success"] == true {
		t.Error("secret claimable after a burned confirm")
	}

	// 4. Mint again; claim; correct pick completes the pairing.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/pair/qr.json", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	h.ks.PairQRJSON(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode second mint: %v", err)
	}
	secret = extractPairToken(t, p.Payload)
	if _, out := claimAs(t, h, secret, clientID); out["success"] != true {
		t.Fatalf("second claim refused: %v", out)
	}
	code, out = confirmAs(t, h, secret, p.Code, clientID)
	if code != http.StatusOK || out["success"] != true {
		t.Fatalf("correct confirm refused: %d %v", code, out)
	}
	if out["keystoneId"] != serverID {
		t.Errorf("confirm keystoneId = %v, want the server's %s", out["keystoneId"], serverID)
	}
	if k, _ := out["key"].(string); k != "" {
		t.Errorf("key = %q, want \"\" (the #39 seam returns empty until durable keys land)", k)
	}
	// The device is paired (DeviceStore)…
	if dev, _ := h.devices.GetDevice(clientID); dev == nil {
		t.Error("device not registered in the DeviceStore after confirm")
	}
	// …and recorded in the paired-devices registry with its identity.
	devs := h.ks.registry.list()
	if len(devs) != 1 || devs[0].DeviceID != clientID || devs[0].Name != "Sam's iPhone" || devs[0].Platform != "iOS" {
		t.Errorf("registry = %+v, want the claimed identity", devs)
	}

	// 5. Replay: the confirmed secret must not claim again.
	if _, out := claimAs(t, h, secret, clientID); out["success"] == true {
		t.Error("confirmed secret claimable again")
	}

	// 6. Timeout: an expired minted secret refuses confirm (burned).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/pair/qr.json", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	h.ks.PairQRJSON(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode third mint: %v", err)
	}
	secret = extractPairToken(t, p.Payload)
	if _, out := claimAs(t, h, secret, clientID); out["success"] != true {
		t.Fatalf("third claim refused: %v", out)
	}
	h.ks.pairing.now = func() time.Time { return time.Now().Add(h.ks.pairing.ttl + time.Second) } // later
	if _, out := confirmAs(t, h, secret, p.Code, clientID); out["success"] == true {
		t.Error("confirm of an expired secret succeeded")
	}
}

// TestPairClaimRateLimit trips the per-IP limiter under a burst.
func TestPairClaimRateLimit(t *testing.T) {
	h := newHarness(t, nil)
	defer h.srv.Close()
	h.ks.rl.burst = 2
	h.ks.rl.refill = time.Hour
	// Mint a token per attempt (each claim consumes one secret; the limiter
	// must trip regardless of secret validity).
	for i := 0; i < 2; i++ {
		if code, _ := claimAs(t, h, "fake-token-"+fmt.Sprint(i), "c:d"); code != http.StatusOK {
			t.Fatalf("claim %d was not rate-limited but rejected with %d", i, code)
		}
	}
	code, _ := claimAs(t, h, "fake-token-over", "c:d")
	if code != http.StatusTooManyRequests {
		t.Errorf("over-burst claim status = %d, want 429", code)
	}
}

// TestPairedDevicesGate ensures the management endpoints are loopback-only.
func TestPairedDevicesGate(t *testing.T) {
	h := newHarness(t, nil)
	defer h.srv.Close()
	h.ks.registry.add(PairedDevice{Name: "Pixel", DeviceID: "c:d"})

	rec := httptest.NewRecorder()
	h.ks.PairedDevices(rec, remoteRequest(t, http.MethodGet, "/paired-devices", nil))
	if strings.Contains(rec.Body.String(), `"success":true`) {
		t.Errorf("non-loopback device list succeeded: %s", rec.Body.String())
	}

	// Loopback can list + revoke.
	rec = httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/paired-devices", nil)
	req2.RemoteAddr = "127.0.0.1:1234"
	h.ks.PairedDevices(rec, req2)
	var out struct {
		Success bool           `json:"success"`
		Devices []PairedDevice `json:"devices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if !out.Success || len(out.Devices) != 1 {
		t.Fatalf("loopback list = %+v", out)
	}

	b, _ := json.Marshal(map[string]string{"deviceId": "c:d"})
	rec = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/paired-devices/revoke", bytes.NewReader(b))
	r.RemoteAddr = "127.0.0.1:1234"
	h.ks.PairRevoke(rec, r)
	var rev struct {
		Success bool `json:"success"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &rev)
	if !rev.Success {
		t.Errorf("loopback revoke failed: %s", rec.Body.String())
	}
	if !h.ks.registry.revoked("c:d") {
		t.Error("device not revoked in the registry")
	}
}

// TestRevokedDeviceCannotRepair: a revoked device's claim is refused.
func TestRevokedDeviceCannotRepair(t *testing.T) {
	h := newHarness(t, nil)
	defer h.srv.Close()
	h.ks.registry.add(PairedDevice{Name: "Pixel", DeviceID: "c:d", Revoked: true})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/pair/qr.json", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	h.ks.PairQRJSON(rec, req)
	var p PairPayload
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if _, out := claimAs(t, h, extractPairToken(t, p.Payload), "c:d"); out["success"] == true {
		t.Error("revoked device re-paired through the QR path")
	}
}

// --- payload extraction helpers (the tests above decode the minted URL) ------

func extractPairToken(t *testing.T, payload string) string {
	t.Helper()
	i := strings.Index(payload, "#pair?")
	if i < 0 {
		t.Fatalf("payload %q has no #pair fragment", payload)
	}
	q := payload[i+len("#pair?"):]
	for _, kv := range strings.Split(q, "&") {
		parts := strings.SplitN(kv, "=", 2)
		if parts[0] == "t" && len(parts) == 2 {
			return parts[1]
		}
	}
	t.Fatalf("payload %q has no t param", payload)
	return ""
}

func extractPairID(t *testing.T, payload string) string {
	t.Helper()
	i := strings.Index(payload, "#pair?")
	if i < 0 {
		t.Fatalf("payload %q has no #pair fragment", payload)
	}
	q := payload[i+len("#pair?"):]
	for _, kv := range strings.Split(q, "&") {
		parts := strings.SplitN(kv, "=", 2)
		if parts[0] == "id" && len(parts) == 2 {
			return parts[1]
		}
	}
	t.Fatalf("payload %q has no id param", payload)
	return ""
}
