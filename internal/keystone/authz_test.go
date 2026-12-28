package keystone

// authz_test.go - the issue #39 gate matrix: source-IP classification,
// publish-LAN gating, key presence/scope/revocation/expiry, and the key-
// management endpoints. Requests are served through the real RegisterRoutes
// mux with a crafted RemoteAddr (no listener needed - the gate reads only
// the source host).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// stubAuth is an in-memory AuthStore for the gate tests. Tokens are tracked
// both ways (token → keyId, keyId → token) so Rotate can retire the old one,
// mirroring the real store's hash replacement.
type stubAuth struct {
	keys    map[string]*AuthKey // by keyId
	tokens  map[string]string   // token → keyId
	byID    map[string]string   // keyId → current token
	touched map[string]int
}

func newStubAuth() *stubAuth {
	return &stubAuth{
		keys:    map[string]*AuthKey{},
		tokens:  map[string]string{},
		byID:    map[string]string{},
		touched: map[string]int{},
	}
}

func (s *stubAuth) Issue(label, keystoneID, platform, deviceID string, scopes []string, ttl time.Duration) (string, AuthKey, error) {
	k := AuthKey{
		KeyID:      "key-" + label,
		Label:      label,
		KeystoneID: keystoneID,
		Platform:   platform,
		DeviceID:   deviceID,
		Scopes:     scopes,
	}
	if ttl > 0 {
		k.DateExpires = time.Now().Add(ttl).UnixMilli()
	}
	s.keys[k.KeyID] = &k
	token := "tok-" + label
	s.tokens[token] = k.KeyID
	s.byID[k.KeyID] = token
	return token, k, nil
}

func (s *stubAuth) List() ([]AuthKey, error) {
	var out []AuthKey
	for _, k := range s.keys {
		out = append(out, *k)
	}
	return out, nil
}

func (s *stubAuth) LookupByToken(plaintext string) (*AuthKey, error) {
	id, ok := s.tokens[plaintext]
	if !ok {
		return nil, nil
	}
	return s.keys[id], nil
}

func (s *stubAuth) GetByID(keyID string) (*AuthKey, error) {
	return s.keys[keyID], nil
}

func (s *stubAuth) Revoke(keyID string) error {
	if k, ok := s.keys[keyID]; ok {
		k.Revoked = true
	}
	return nil
}

func (s *stubAuth) Rotate(keyID string) (string, error) {
	if _, ok := s.keys[keyID]; !ok {
		return "", nil
	}
	if old, ok := s.byID[keyID]; ok {
		delete(s.tokens, old) // the old token dies immediately
	}
	token := "rot-" + keyID
	s.tokens[token] = keyID
	s.byID[keyID] = token
	return token, nil
}

func (s *stubAuth) Touch(keyID string) error {
	s.touched[keyID]++
	return nil
}

func (s *stubAuth) ByKeystoneID(keystoneID string) ([]AuthKey, error) {
	var out []AuthKey
	for _, k := range s.keys {
		if k.KeystoneID == keystoneID {
			out = append(out, *k)
		}
	}
	return out, nil
}

// serve routes one request through the real mux with the given RemoteAddr
// and returns status + decoded body. Callers append query params with "&"
// after a bare endpoint ("/status&keystoneId=x"); the helper inserts the
// "?" so the mux matches the real route.
func (h *harness) serve(t *testing.T, remoteAddr, path string, headers map[string]string) (int, map[string]interface{}) {
	t.Helper()
	if !strings.Contains(path, "?") {
		if i := strings.IndexByte(path, '&'); i >= 0 {
			path = path[:i] + "?" + path[i+1:]
		}
	}
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = remoteAddr
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ks.Handler().ServeHTTP(rec, req)
	var out map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: decode %q: %v", path, rec.Body.String(), err)
	}
	return rec.Code, out
}

// authHarness wires the stub auth store; PublishLAN defaults on.
func authHarness(t *testing.T) (*harness, *stubAuth) {
	t.Helper()
	h := newHarness(t, nil)
	h.ks.Auth = newStubAuth()
	return h, h.ks.Auth.(*stubAuth)
}

const remoteAddr = "192.168.1.50:54321"

// ---------------------------------------------------------------------------
// loopback() matrix
// ---------------------------------------------------------------------------

func TestLoopbackDetection(t *testing.T) {
	cases := []struct {
		remote string
		want   bool
	}{
		{"127.0.0.1:5557", true},          // IPv4
		{"127.0.0.2:1234", true},          // whole 127/8
		{"[::1]:5557", true},              // IPv6 loopback
		{"::1", true},                     // bare host
		{"127.0.0.1", true},               // bare host, no port
		{"[::ffff:127.0.0.1]:5557", true}, // IPv4-mapped-IPv6 loopback
		{"192.168.1.50:54321", false},     // LAN
		{"10.0.2.2:5557", false},          // emulator host alias
		{"[2001:db8::1]:5557", false},     // IPv6 remote
		{"not-an-address", false},         // garbage → fail closed
		{"", false},                       // empty → fail closed
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, "/status", nil)
		req.RemoteAddr = c.remote
		if got := loopback(req); got != c.want {
			t.Errorf("loopback(%q) = %v, want %v", c.remote, got, c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Gate matrix (through the real mux)
// ---------------------------------------------------------------------------

func TestGateLoopbackAllTiers(t *testing.T) {
	h, auth := authHarness(t)
	h.ks.SetDesktopSession(h.session)
	_, _, _ = auth.Issue("adm", "", "", "", []string{ScopeManageFolders, ScopeAdmin}, 0)

	// Loopback reaches every tier without any key.
	for _, path := range []string{
		"/status", "/library", "/devices", "/progress",
		"/play", "/seek", "/rescan",
		"/directories/add?path=%2Fmedia%2Fshows",
		"/keys", "/keys/issue?label=l", "/pair-code",
	} {
		code, body := h.serve(t, "127.0.0.1:5557", path+"&keystoneId=phone-1&keystoneVersion=2", nil)
		if code != http.StatusOK {
			t.Errorf("loopback %s → HTTP %d %v", path, code, body)
		}
	}
}

func TestGateRemoteReadControlKeyless(t *testing.T) {
	h, _ := authHarness(t)
	h.ks.SetDesktopSession(h.session)
	// The remote read/control cap needs NO key while publish-LAN is on.
	for _, path := range []string{
		"/status", "/library", "/devices", "/progress",
		"/play", "/pause", "/seek", "/volume", "/stop", "/tracks",
		"/join-session?sessionId=s1", "/load-media?mediaId=m",
		"/rescan", "/set-progress?mediaId=m&seconds=1", "/unpair",
		"/play-next", "/cancel-next-episode",
	} {
		code, _ := h.serve(t, remoteAddr, path+"&keystoneId=phone-1&keystoneVersion=2", nil)
		if code != http.StatusOK {
			t.Errorf("remote read/control %s → HTTP %d, want 200", path, code)
		}
	}
}

func TestGateRemoteManageRequiresKey(t *testing.T) {
	h, _ := authHarness(t)
	h.ks.SetDesktopSession(h.session)
	for _, path := range []string{
		"/directories/add?path=%2Fmedia%2Fshows",
		"/directories/remove?path=%2Fmedia%2Fshows",
		"/directories/set-min-duration?path=%2Fmedia%2Fshows&minDuration=600",
		"/directories", "/edit-folders",
	} {
		code, body := h.serve(t, remoteAddr, path+"&keystoneId=phone-1&keystoneVersion=2", nil)
		if code != http.StatusUnauthorized {
			t.Errorf("%s without key → HTTP %d %v, want 401", path, code, body)
		}
		if body["reason"] != "key-required" {
			t.Errorf("%s without key → reason %v, want key-required", path, body["reason"])
		}
	}
}

func TestGateRemoteManageWithKey(t *testing.T) {
	h, auth := authHarness(t)
	token, _, err := auth.Issue("phone", "phone-1", "", "", []string{ScopeManageFolders}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Authorization header (preferred).
	code, _ := h.serve(t, remoteAddr, "/directories/add?path=%2Fmedia%2Fshows&keystoneId=phone-1&keystoneVersion=2",
		map[string]string{"Authorization": "Bearer " + token})
	if code != http.StatusOK {
		t.Fatalf("T2 with Bearer key → HTTP %d, want 200", code)
	}
	// key= query fallback.
	code, _ = h.serve(t, remoteAddr, "/directories/remove?path=%2Fmedia%2Fshows&keystoneId=phone-1&keystoneVersion=2&key="+token, nil)
	if code != http.StatusOK {
		t.Fatalf("T2 with key= fallback → HTTP %d, want 200", code)
	}
	// Wrong scope: a control-only key must not mutate.
	tokCtl, _, _ := auth.Issue("ctl", "", "", "", []string{ScopeControl}, 0)
	code, body := h.serve(t, remoteAddr, "/directories/add?path=%2Fmedia%2Fshows&keystoneId=phone-1&keystoneVersion=2",
		map[string]string{"Authorization": "Bearer " + tokCtl})
	if code != http.StatusForbidden || body["reason"] != "forbidden" {
		t.Fatalf("T2 with control-only key → HTTP %d %v, want 403 forbidden", code, body)
	}
}

func TestGateRevokedKeyLosesManageImmediately(t *testing.T) {
	h, auth := authHarness(t)
	token, key, err := auth.Issue("phone", "phone-1", "", "", []string{ScopeManageFolders}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Works before revocation.
	code, _ := h.serve(t, remoteAddr, "/directories/add?path=%2Fmedia%2Fshows&keystoneId=phone-1&keystoneVersion=2",
		map[string]string{"Authorization": "Bearer " + token})
	if code != http.StatusOK {
		t.Fatalf("pre-revoke T2 → HTTP %d, want 200", code)
	}
	// Revoke (localhost call) - the very next remote request is denied.
	if err := auth.Revoke(key.KeyID); err != nil {
		t.Fatal(err)
	}
	code, body := h.serve(t, remoteAddr, "/directories/add?path=%2Fmedia%2Fshows&keystoneId=phone-1&keystoneVersion=2",
		map[string]string{"Authorization": "Bearer " + token})
	if code != http.StatusUnauthorized || body["reason"] != "key-required" {
		t.Fatalf("post-revoke T2 → HTTP %d %v, want 401 key-required", code, body)
	}
	// The revoked key also loses the /keys management surface.
	code, _ = h.serve(t, remoteAddr, "/keys",
		map[string]string{"Authorization": "Bearer " + token})
	if code != http.StatusUnauthorized {
		t.Fatalf("post-revoke /keys → HTTP %d, want 401", code)
	}
}

func TestGateExpiredKeyRejected(t *testing.T) {
	h, auth := authHarness(t)
	token, _, err := auth.Issue("expired", "", "", "", []string{ScopeManageFolders}, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	// Rewrite the expiry into the past.
	key, _ := auth.GetByID("key-expired")
	key.DateExpires = 1
	code, body := h.serve(t, remoteAddr, "/directories/add?path=%2Fmedia%2Fshows&keystoneId=phone-1&keystoneVersion=2",
		map[string]string{"Authorization": "Bearer " + token})
	if code != http.StatusUnauthorized || body["reason"] != "key-required" {
		t.Fatalf("expired key T2 → HTTP %d %v, want 401 key-required", code, body)
	}
}

func TestGateKeysEndpointsRejectRemoteWithoutAdmin(t *testing.T) {
	h, auth := authHarness(t)
	tokManage, _, _ := auth.Issue("manager", "", "", "", []string{ScopeManageFolders}, 0)
	tokAdmin, _, _ := auth.Issue("admin", "", "", "", []string{ScopeAdmin}, 0)

	// /keys* without any key → 401.
	code, _ := h.serve(t, remoteAddr, "/keys?keystoneId=phone-1&keystoneVersion=2", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("/keys without key → HTTP %d, want 401", code)
	}
	// manage-folders scope is not admin → 403.
	code, _ = h.serve(t, remoteAddr, "/keys", map[string]string{"Authorization": "Bearer " + tokManage})
	if code != http.StatusForbidden {
		t.Fatalf("/keys with manage key → HTTP %d, want 403", code)
	}
	// admin scope → 200.
	code, body := h.serve(t, remoteAddr, "/keys", map[string]string{"Authorization": "Bearer " + tokAdmin})
	if code != http.StatusOK {
		t.Fatalf("/keys with admin key → HTTP %d %v, want 200", code, body)
	}
	// /keys/issue and /pair-code follow the same tier.
	code, _ = h.serve(t, remoteAddr, "/keys/issue?label=x", map[string]string{"Authorization": "Bearer " + tokManage})
	if code != http.StatusForbidden {
		t.Fatalf("/keys/issue with manage key → HTTP %d, want 403", code)
	}
	code, _ = h.serve(t, remoteAddr, "/pair-code?label=x", map[string]string{"Authorization": "Bearer " + tokAdmin})
	if code != http.StatusOK {
		t.Fatalf("/pair-code with admin key → HTTP %d, want 200", code)
	}
}

func TestGatePublishLANOffBlocksRemoteReadControl(t *testing.T) {
	h, _ := authHarness(t)
	h.ks.PublishLAN = false // #32's localhost-only mode
	h.ks.SetDesktopSession(h.session)
	for _, path := range []string{"/status", "/play", "/rescan", "/progress"} {
		code, body := h.serve(t, remoteAddr, path+"&keystoneId=phone-1&keystoneVersion=2", nil)
		if code != http.StatusForbidden || body["reason"] != "forbidden" {
			t.Errorf("publish-LAN off: remote %s → HTTP %d %v, want 403 forbidden", path, code, body)
		}
	}
	// Loopback is unaffected.
	code, _ := h.serve(t, "127.0.0.1:5557", "/status?keystoneId=phone-1&keystoneVersion=2", nil)
	if code != http.StatusOK {
		t.Fatalf("publish-LAN off: loopback /status → HTTP %d, want 200", code)
	}
}

// tailscaleAddr is a tailnet CGNAT (100.64.0.0/10) source for the #41 tests.
const tailscaleAddr = "100.100.20.30:41234"

// TestGateTailscaleReachesControlWhenLANoff pins the issue #41 fix: a Tailscale
// caller reaches T0/T1 (read/control) even with PublishLAN off - matching the
// outer access gate (#107) - while a plain-LAN caller is still blocked, and
// Tailscale is NOT granted T2 manage without a key (symmetric to LAN).
func TestGateTailscaleReachesControlWhenLANoff(t *testing.T) {
	h, _ := authHarness(t)
	h.ks.PublishLAN = false // #32 localhost-only: plain LAN is blocked...
	h.ks.SetDesktopSession(h.session)

	// Direct gate checks (no handler side effects): Tailscale reaches read +
	// control with PublishLAN off, but not manage without a key.
	mk := func(remote string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/play", nil)
		req.RemoteAddr = remote
		return req
	}
	for _, tier := range []Tier{TierRead, TierControl} {
		if f := h.ks.authorize(mk(tailscaleAddr), tier); f != nil {
			t.Errorf("authorize(Tailscale, %v) with PublishLAN off → %+v, want allow", tier, f)
		}
		if f := h.ks.authorize(mk(remoteAddr), tier); f == nil {
			t.Errorf("authorize(plain-LAN, %v) with PublishLAN off → allowed, want blocked", tier)
		}
	}
	if f := h.ks.authorize(mk(tailscaleAddr), TierManage); f == nil {
		t.Error("authorize(Tailscale, TierManage) without key → allowed, want blocked")
	}

	// End-to-end through the real mux: a Tailscale caller reads /status (200)
	// with PublishLAN off; the plain-LAN caller is refused.
	if code, body := h.serve(t, tailscaleAddr, "/status?keystoneId=phone-1&keystoneVersion=2", nil); code != http.StatusOK {
		t.Errorf("PublishLAN off: Tailscale /status → HTTP %d %v, want 200", code, body)
	}
	if code, _ := h.serve(t, remoteAddr, "/status?keystoneId=phone-1&keystoneVersion=2", nil); code != http.StatusForbidden {
		t.Errorf("PublishLAN off: plain-LAN /status → HTTP %d, want 403", code)
	}
}

// TestAuthorizeManageHook verifies the #101 hook the outer access gate wires
// into App.AuthorizeElevated: loopback and a valid manage-folders key pass;
// keyless / wrong-scope / revoked / Tailscale-without-key remote do not. This
// is the exact predicate a remote T2 request is judged by at the outer gate.
func TestAuthorizeManageHook(t *testing.T) {
	h, auth := authHarness(t)
	mk := func(remote string, hdr map[string]string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/directories/add?path=%2Fmedia", nil)
		req.RemoteAddr = remote
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		return req
	}
	if !h.ks.AuthorizeManage(mk("127.0.0.1:5557", nil)) {
		t.Error("AuthorizeManage(loopback) → false, want true")
	}
	if h.ks.AuthorizeManage(mk(remoteAddr, nil)) {
		t.Error("AuthorizeManage(remote, no key) → true, want false")
	}
	if h.ks.AuthorizeManage(mk(tailscaleAddr, nil)) {
		t.Error("AuthorizeManage(Tailscale, no key) → true, want false (Tailscale gets no free manage)")
	}
	token, key, _ := auth.Issue("phone", "phone-1", "", "", []string{ScopeManageFolders}, 0)
	if !h.ks.AuthorizeManage(mk(remoteAddr, map[string]string{"Authorization": "Bearer " + token})) {
		t.Error("AuthorizeManage(remote, manage key) → false, want true")
	}
	tokCtl, _, _ := auth.Issue("ctl", "", "", "", []string{ScopeControl}, 0)
	if h.ks.AuthorizeManage(mk(remoteAddr, map[string]string{"Authorization": "Bearer " + tokCtl})) {
		t.Error("AuthorizeManage(remote, control-only key) → true, want false")
	}
	_ = auth.Revoke(key.KeyID)
	if h.ks.AuthorizeManage(mk(remoteAddr, map[string]string{"Authorization": "Bearer " + token})) {
		t.Error("AuthorizeManage(remote, revoked key) → true, want false")
	}
}

// TestGateInnerHardenedRoutesRequireKey pins the #101 defense-in-depth: the
// mutating management routes that used to lean only on the outer gate now also
// reject a remote caller without a manage key at the inner keystone gate, while
// loopback (the desktop UI) still passes and a valid key is accepted.
func TestGateInnerHardenedRoutesRequireKey(t *testing.T) {
	h, auth := authHarness(t)
	h.ks.SetDesktopSession(h.session)
	// Always-mounted T2 routes (torrents mount only when an engine is wired).
	for _, path := range []string{
		"/set-settings?key=UPNP_ENABLED&value=true",
		"/library/hide?path=%2Fmedia%2Fclip.mp4",
		"/library/unhide?path=%2Fmedia%2Fclip.mp4",
		"/library/hidden",
		"/remote-access",
	} {
		code, body := h.serve(t, remoteAddr, path+"&keystoneId=phone-1&keystoneVersion=2", nil)
		if code != http.StatusUnauthorized {
			t.Errorf("remote %s without key → HTTP %d %v, want 401 (inner gate)", path, code, body)
		}
	}
	// A valid manage key clears the inner gate (handler then runs - not 401/403).
	token, _, _ := auth.Issue("phone", "phone-1", "", "", []string{ScopeManageFolders}, 0)
	if code, _ := h.serve(t, remoteAddr, "/library/hide?path=%2Fmedia%2Fclip.mp4&keystoneId=phone-1&keystoneVersion=2",
		map[string]string{"Authorization": "Bearer " + token}); code == http.StatusUnauthorized || code == http.StatusForbidden {
		t.Errorf("remote /library/hide with manage key → HTTP %d, want past the gate", code)
	}
	// Loopback (desktop UI) still passes with no key.
	if code, _ := h.serve(t, "127.0.0.1:5557", "/library/hidden?keystoneId=phone-1&keystoneVersion=2", nil); code == http.StatusUnauthorized || code == http.StatusForbidden {
		t.Errorf("loopback /library/hidden → HTTP %d, want allowed", code)
	}
}

func TestGateKeylessT0StaysCheap(t *testing.T) {
	// T0 polling is keyless: a remote caller hits /status with no key and no
	// auth store even wired - the gate never touches the store on T0.
	h := newHarness(t, nil) // Auth nil
	code, body := h.serve(t, remoteAddr, "/status?keystoneId=phone-1&keystoneVersion=2", nil)
	if code != http.StatusOK {
		t.Fatalf("keyless T0 → HTTP %d %v", code, body)
	}
}

// ---------------------------------------------------------------------------
// Pairing-code flow
// ---------------------------------------------------------------------------

func TestPairCodeRedeemFlow(t *testing.T) {
	h, auth := authHarness(t)
	// Mint on localhost.
	code, body := h.serve(t, "127.0.0.1:5557", "/pair-code?label=Pixel&platform=android&keystoneId=phone-1", nil)
	if code != http.StatusOK {
		t.Fatalf("/pair-code → HTTP %d %v", code, body)
	}
	pairCode := body["code"].(string)
	if len(pairCode) != 6 {
		t.Fatalf("code %q, want 6 digits", pairCode)
	}
	// Redeem remotely (the phone types the code) - one-time key issue.
	code, body = h.serve(t, remoteAddr, "/redeem-code?code="+pairCode+"&keystoneId=phone-1&deviceId=dev-7", nil)
	if code != http.StatusOK || body["success"] != true {
		t.Fatalf("redeem → HTTP %d %v", code, body)
	}
	token := body["key"].(string)
	keyID := body["keyId"].(string)
	if token == "" || keyID == "" {
		t.Fatalf("redeem payload missing key/keyId: %v", body)
	}
	// The redeemed key carries manage-folders (the default scope) and works.
	code, _ = h.serve(t, remoteAddr, "/directories/add?path=%2Fmedia%2Fshows&keystoneId=phone-1&keystoneVersion=2",
		map[string]string{"Authorization": "Bearer " + token})
	if code != http.StatusOK {
		t.Fatalf("T2 with redeemed key → HTTP %d, want 200", code)
	}
	// Second redemption of the same code is refused (one-time).
	code, body = h.serve(t, remoteAddr, "/redeem-code?code="+pairCode+"&keystoneId=phone-1", nil)
	if code != http.StatusOK || body["success"] != false || body["reason"] != "code-expired" {
		t.Fatalf("second redeem → %v %v, want code-expired", code, body)
	}
	// The bound device identity is recorded on the issued key.
	if k, _ := auth.GetByID(keyID); k == nil || k.DeviceID != "dev-7" || k.Label != "Pixel" {
		t.Fatalf("redeemed key record: %+v", k)
	}
}

func TestPairCodeInvalidAndExhausted(t *testing.T) {
	h, _ := authHarness(t)
	_, body := h.serve(t, "127.0.0.1:5557", "/pair-code?label=x", nil)
	pairCode := body["code"].(string)
	// Wrong code → invalid-code.
	_, body = h.serve(t, remoteAddr, "/redeem-code?code=000000", nil)
	if body["reason"] != "invalid-code" {
		t.Fatalf("wrong code → %v, want invalid-code", body["reason"])
	}
	// Exhaust attempts → code-expired.
	for i := 0; i < pairCodeMaxAttempts+1; i++ {
		_, body = h.serve(t, remoteAddr, "/redeem-code?code="+pairCode, nil)
	}
	if body["reason"] != "code-expired" {
		t.Fatalf("exhausted code → %v, want code-expired", body["reason"])
	}
}

// ---------------------------------------------------------------------------
// /keys management endpoints
// ---------------------------------------------------------------------------

func TestIssueRevokeListRotate(t *testing.T) {
	h, auth := authHarness(t)
	// Issue on localhost.
	code, body := h.serve(t, "127.0.0.1:5557",
		"/keys/issue?label=Pixel&platform=android&deviceId=dev-7&keystoneId=phone-1&scope=manage-folders,admin&ttl=1", nil)
	if code != http.StatusOK || body["success"] != true {
		t.Fatalf("issue → HTTP %d %v", code, body)
	}
	token := body["key"].(string)
	keyID := body["keyId"].(string)
	if token == "" || keyID == "" {
		t.Fatalf("issue payload missing key/keyId: %v", body)
	}
	if k, _ := auth.GetByID(keyID); k == nil || len(k.Scopes) != 2 || k.DateExpires == 0 {
		t.Fatalf("issued record: %+v", k)
	}
	// List shows the metadata, never the token.
	code, body = h.serve(t, "127.0.0.1:5557", "/keys", nil)
	if code != http.StatusOK {
		t.Fatalf("list → HTTP %d", code)
	}
	keys := body["keys"].([]interface{})
	if len(keys) != 1 {
		t.Fatalf("list has %d keys, want 1", len(keys))
	}
	k0 := keys[0].(map[string]interface{})
	if k0["label"] != "Pixel" || k0["deviceId"] != "dev-7" || k0["revoked"] != false {
		t.Fatalf("listed key metadata: %v", k0)
	}
	if _, has := k0["tokenHash"]; has {
		t.Fatalf("list leaked tokenHash: %v", k0)
	}
	if _, has := k0["key"]; has {
		t.Fatalf("list leaked plaintext key: %v", k0)
	}
	// Revoke via the API.
	code, body = h.serve(t, "127.0.0.1:5557", "/keys/revoke?keyId="+keyID, nil)
	if code != http.StatusOK || body["success"] != true {
		t.Fatalf("revoke → HTTP %d %v", code, body)
	}
	if k, _ := auth.GetByID(keyID); k == nil || !k.Revoked {
		t.Fatalf("revoked record: %+v", k)
	}
	// Rotate returns a fresh token; the old one is dead.
	code, body = h.serve(t, "127.0.0.1:5557", "/keys/rotate?keyId="+keyID, nil)
	if code != http.StatusOK {
		t.Fatalf("rotate → HTTP %d %v", code, body)
	}
	rot := body["key"].(string)
	if rot == "" || rot == token {
		t.Fatalf("rotate returned %q (old %q)", rot, token)
	}
	if k, _ := auth.LookupByToken(token); k != nil {
		t.Fatalf("old token still resolves after rotate")
	}
}

func TestIssueBadScopeDropped(t *testing.T) {
	h, _ := authHarness(t)
	_, body := h.serve(t, "127.0.0.1:5557", "/keys/issue?label=x&scope=manage-folders,superpowers", nil)
	token := body["key"].(string)
	if token == "" {
		t.Fatalf("issue with junk scope failed: %v", body)
	}
	// The junk scope is dropped, manage-folders kept.
	if k, _ := h.ks.Auth.LookupByToken(token); k == nil || len(k.Scopes) != 1 || k.Scopes[0] != ScopeManageFolders {
		t.Fatalf("scopes after junk filter: %+v", k)
	}
}

func TestGateResponseEnvelope(t *testing.T) {
	h, _ := authHarness(t)
	req := httptest.NewRequest(http.MethodGet, "/directories/add?path=%2Fmedia%2Fshows", nil)
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	h.ks.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
}
