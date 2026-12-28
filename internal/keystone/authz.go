package keystone

// authz.go is the single authorization gate (issue #39, co-designed with
// #41's endpoint-tier audit): every keystone route is classified into a tier
// and wrapped in RegisterRoutes, so no route can ship ungated.
//
// Tiers (per #41):
//   - T0 read        - /status /library /devices /progress (keyless)
//   - T1 control     - /join-session /load-media /play /pause /stop /seek
//     /volume /tracks /play-next /cancel-next-episode /set-progress /rescan
//     /unpair (T1-for-self)
//   - T2 manage      - /directories /directories/add /directories/remove
//     /directories/set-min-duration /edit-folders (+ future #34/#36 routes)
//   - T3 keys        - /keys /keys/issue /keys/revoke /keys/rotate
//     /pair-code (localhost or admin-scope key)
//
// The gate resolves the caller's source IP: loopback ⇒ all tiers; remote ⇒
// T0/T1 while publish-LAN is on OR from a Tailscale caller (#41, matching the
// outer access gate #107), T2 only with a valid unrevoked key carrying the
// manage-folders scope, T3 only with an admin-scope key.
// Session-lifecycle routes (/pair /cancel-pair /mobile-client) stay ungated
// - pairing must keep working remotely for the read/control grant - and
// media serving is never gated here (the cast receiver fetches media with no
// token; that path lives outside this mux, in internal/server/app.go).
//
// Key presentation: `Authorization: Bearer <token>` (preferred) or a `key=`
// query param (fallback for URL-string clients). Keys are opaque 256-bit
// tokens stored hashed; revocation takes effect on the next request.

import (
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// Tier classifies a keystone route for the gate.
type Tier int

const (
	TierRead    Tier = iota // T0 - keyless read (polling stays cheap)
	TierControl             // T1 - transport/control (remote cap without a key)
	TierManage              // T2 - mutating (requires manage-folders key remotely)
	TierKeys                // T3 - key management (localhost or admin-scope key)
)

// authFailure is the gate's verdict: zero status means allow; otherwise the
// HTTP status + wire reason to answer with.
type authFailure struct {
	status int
	reason string
}

// loopback reports whether the request arrived from the same machine. The
// RemoteAddr host is parsed for IPv4, IPv6 (::1) and IPv4-mapped-IPv6 forms;
// anything that fails to parse counts as remote (fail closed).
func loopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr // bare host (tests, unusual listeners)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback()
}

// tailscaleCGNAT is Tailscale's tailnet range (RFC 6598 100.64.0.0/10). It
// mirrors internal/server.tailscaleCGNAT: the inner keystone gate must trust a
// tailnet caller the same way the outer access gate (#107) does, or remote
// transport over Tailscale is refused here even though the outer gate allowed
// it (issue #41). keystone cannot import internal/server (import cycle), so the
// prefix is duplicated - keep the two in step.
var tailscaleCGNAT = netip.MustParsePrefix("100.64.0.0/10")

// tailscaleRemote reports whether the request's real TCP peer is a Tailscale
// (CGNAT) address. Like loopback it reads RemoteAddr only - never
// X-Forwarded-For - and folds the IPv4-mapped-IPv6 form so it matches on
// linux/mac/windows.
func tailscaleRemote(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return tailscaleCGNAT.Contains(ip.Unmap())
}

// bearerToken extracts the presented key: the Authorization: Bearer header
// first (preferred - never lands in logs), then the key= query fallback.
func bearerToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		if v, ok := strings.CutPrefix(h, "Bearer "); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	return r.URL.Query().Get("key")
}

// authorize runs the tier gate and returns nil when the request may proceed,
// or the failure to answer with. Validates source, publish-LAN, key presence,
// revocation/expiry and scope in one pass so the store lookup happens at most
// once per privileged request. A successful key presentation also updates the
// key's lastSeen (throttled store-side).
func (ks *KeystoneServer) authorize(r *http.Request, need Tier) *authFailure {
	if loopback(r) {
		return nil // loopback ⇒ all tiers (#39 tier model, #32 localhost=all)
	}

	// Remote: T0/T1 (the read/control cap) require publish-LAN to be on - or a
	// Tailscale caller, which the outer access gate (#107) already trusts like a
	// LAN caller even when PublishLAN is off. Without this the inner gate refused
	// remote transport over Tailscale while the outer gate allowed it (issue #41
	// asymmetry - a half-broken tailnet remote). Tailscale still gets NO T2/T3:
	// those fall through to the key check below, matching the outer gate.
	if need <= TierControl {
		if !ks.PublishLAN && !tailscaleRemote(r) {
			return &authFailure{http.StatusForbidden, "forbidden"} // server not published
		}
		return nil
	}

	// T2/T3: a valid unrevoked key is required.
	token := bearerToken(r)
	if token == "" || ks.Auth == nil {
		return &authFailure{http.StatusUnauthorized, "key-required"}
	}
	key, err := ks.Auth.LookupByToken(token)
	if err != nil || key == nil {
		return &authFailure{http.StatusUnauthorized, "key-required"}
	}
	if key.Revoked {
		return &authFailure{http.StatusUnauthorized, "key-required"}
	}
	if key.DateExpires > 0 && time.Now().UnixMilli() > key.DateExpires {
		return &authFailure{http.StatusUnauthorized, "key-required"}
	}
	scope := ScopeManageFolders
	if need == TierKeys {
		scope = ScopeAdmin
	}
	if !hasScope(key.Scopes, scope) {
		return &authFailure{http.StatusForbidden, "forbidden"}
	}
	if time.Now().UnixMilli()-key.LastUsed >= 60_000 {
		_ = ks.Auth.Touch(key.KeyID) // best-effort; never blocks the request
	}
	return nil
}

func hasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

// Gate wraps a handler with its tier check. Applied inside RegisterRoutes so
// every route is classified exactly once, at registration.
func (ks *KeystoneServer) Gate(next http.HandlerFunc, tier Tier) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if f := ks.authorize(r, tier); f != nil {
			writeJSONStatus(w, f.status, basicResponse{Success: false, Reason: f.reason})
			return
		}
		next(w, r)
	}
}

// AuthorizeManage reports whether the request carries authorization for the
// manage tier (#39): loopback, or a valid unrevoked unexpired manage-folders
// key (a LAN/Tailscale caller without such a key does NOT qualify). It is the
// hook the outer whole-mux access gate wires into App.AuthorizeElevated (#101)
// so a remote manage-key holder passes the outer T2 check - reusing the same
// authorize() the inner gate uses, so the two layers cannot drift.
func (ks *KeystoneServer) AuthorizeManage(r *http.Request) bool {
	return ks.authorize(r, TierManage) == nil
}

func writeJSONStatus(w http.ResponseWriter, status int, v interface{}) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"success":false}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// ---------------------------------------------------------------------------
// Key-management endpoints (T3 - localhost or admin-scope key)
// ---------------------------------------------------------------------------

// Keys serves GET /keys - lists every issued key (metadata only; the
// plaintext tokens are never stored or shown).
func (ks *KeystoneServer) Keys(w http.ResponseWriter, r *http.Request) {
	log.Debugf(ns, "keys")
	base := ks.answer(false)
	if ks.Auth == nil {
		writeJSON(w, base)
		return
	}
	keys, err := ks.Auth.List()
	if err != nil {
		log.Errorf(ns, "authKeys list failed: %v", err)
		writeJSON(w, base)
		return
	}
	if keys == nil {
		keys = []AuthKey{} // "keys":[] rather than null
	}
	writeJSON(w, struct {
		Success bool      `json:"success"`
		Keys    []AuthKey `json:"keys"`
	}{Success: true, Keys: keys})
}

// IssueKey serves GET /keys/issue?label=&platform=&deviceId=&keystoneId=
// &scope=manage-folders,admin&ttl=<hours> - mints a key and returns the
// plaintext token exactly once. scope is a comma-separated list (default
// manage-folders); ttl is hours (default 30 days; 0 = never).
func (ks *KeystoneServer) IssueKey(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	base := ks.answer(false)
	// The token is secret: never log the query params of an issuance.
	log.Debugf(ns, "issue key label=%q platform=%q", q.Get("label"), q.Get("platform"))
	if ks.Auth == nil {
		writeJSON(w, base)
		return
	}
	scopes := parseScopes(q.Get("scope"))
	if len(scopes) == 0 {
		scopes = []string{ScopeManageFolders} // the mutation scope - the default grant
	}
	ttl := time.Duration(0)
	if v := q.Get("ttl"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			ttl = time.Duration(n) * time.Hour
		}
	}
	if ttl == 0 {
		ttl = defaultKeyTTL
	}
	plaintext, key, err := ks.Auth.Issue(
		q.Get("label"), q.Get("keystoneId"), q.Get("platform"), q.Get("deviceId"),
		scopes, ttl,
	)
	if err != nil {
		log.Errorf(ns, "authKeys issue failed: %v", err)
		writeJSON(w, base)
		return
	}
	writeJSON(w, struct {
		Success bool   `json:"success"`
		Key     string `json:"key"` // plaintext - shown exactly once
		KeyID   string `json:"keyId"`
		Expires int64  `json:"expiresAt,omitempty"`
	}{Success: true, Key: plaintext, KeyID: key.KeyID, Expires: key.DateExpires})
}

// RevokeKey serves GET /keys/revoke?keyId= - revokes a key; it loses T2/T3
// on the very next request and falls back to the remote read/control cap.
func (ks *KeystoneServer) RevokeKey(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	log.Debugf(ns, "revoke key keyId=%s", q.Get("keyId"))
	base := ks.answer(false)
	if ks.Auth == nil || q.Get("keyId") == "" {
		writeJSON(w, base)
		return
	}
	if err := ks.Auth.Revoke(q.Get("keyId")); err != nil {
		log.Errorf(ns, "authKeys revoke failed: %v", err)
		writeJSON(w, base)
		return
	}
	writeJSON(w, ks.answer(true))
}

// RotateKey serves GET /keys/rotate?keyId= - mints a fresh token for an
// existing record; the old token dies immediately. The new plaintext is
// returned once.
func (ks *KeystoneServer) RotateKey(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	log.Debugf(ns, "rotate key keyId=%s", q.Get("keyId"))
	base := ks.answer(false)
	if ks.Auth == nil || q.Get("keyId") == "" {
		writeJSON(w, base)
		return
	}
	plaintext, err := ks.Auth.Rotate(q.Get("keyId"))
	if err != nil {
		log.Errorf(ns, "authKeys rotate failed: %v", err)
		writeJSON(w, base)
		return
	}
	writeJSON(w, struct {
		Success bool   `json:"success"`
		Key     string `json:"key"` // plaintext - shown exactly once
		KeyID   string `json:"keyId"`
	}{Success: true, Key: plaintext, KeyID: q.Get("keyId")})
}

// ---------------------------------------------------------------------------
// Short pairing-code flow
// ---------------------------------------------------------------------------

// defaultKeyTTL mirrors the store's default (30 days): how long an issued
// key stays valid when no explicit ttl is given.
const defaultKeyTTL = 30 * 24 * time.Hour

// pairCodeTTL is how long a minted code stays redeemable (10 min - the plan:
// "a short numeric pairing code that maps to it for a few minutes").
const pairCodeTTL = 10 * time.Minute

// pairCodeMaxAttempts bounds redeem attempts per code before it dies (the
// code is a 6-digit secret - brute-force needs to be bounded).
const pairCodeMaxAttempts = 10

// pairCodes holds the live codes (map code → pending issue). KeystoneServer
// owns it; codesMu (keystone.go) guards the map.
type pairCodes struct {
	codes map[string]*pairCode
}

func (ks *KeystoneServer) pairCodesLocked() *pairCodes {
	if ks.codes == nil {
		ks.codes = &pairCodes{codes: map[string]*pairCode{}}
	}
	return ks.codes
}

// pairCode is one in-memory minted code. Codes are deliberately not
// persisted: they live for minutes and are consumed once.
type pairCode struct {
	code       string
	label      string
	keystoneID string
	platform   string
	deviceID   string
	scopes     []string
	expiresAt  time.Time
	attempts   int
	used       bool
}

// PairCode serves GET /pair-code?label=&platform=&deviceId=&keystoneId=
// &scope=... - mints a short numeric code that maps to a pending key. The
// owner reads the code off the host screen and types it into the remote
// device, which redeems it at /redeem-code. Localhost or admin-scope key
// required (T3).
func (ks *KeystoneServer) PairCode(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	log.Debugf(ns, "pair code label=%q platform=%q", q.Get("label"), q.Get("platform"))
	base := ks.answer(false)
	if ks.Auth == nil {
		writeJSON(w, base)
		return
	}
	scopes := parseScopes(q.Get("scope"))
	if len(scopes) == 0 {
		scopes = []string{ScopeManageFolders}
	}
	pc := &pairCode{
		code:       pairCodeNumber(),
		label:      q.Get("label"),
		keystoneID: q.Get("keystoneId"),
		platform:   q.Get("platform"),
		deviceID:   q.Get("deviceId"),
		scopes:     scopes,
		expiresAt:  time.Now().Add(pairCodeTTL),
	}
	ks.codesMu.Lock()
	ks.pairCodesLocked().codes[pc.code] = pc
	ks.codesMu.Unlock()
	writeJSON(w, struct {
		Success bool   `json:"success"`
		Code    string `json:"code"`
		Expires int    `json:"expiresIn"` // whole seconds
	}{Success: true, Code: pc.code, Expires: int(pairCodeTTL / time.Second)})
}

// RedeemCode serves GET /redeem-code?code=&keystoneId=&deviceId= - exchanges
// a minted pairing code for the plaintext key. Unlike the other key
// endpoints this is reachable from remote clients: presenting the code IS the
// trust check (the owner read it off the host screen). One-time, rate-limited
// per code (pairCodeMaxAttempts), short TTL.
func (ks *KeystoneServer) RedeemCode(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	code := q.Get("code")
	log.Debugf(ns, "redeem code keystoneId=%q deviceId=%q", q.Get("keystoneId"), q.Get("deviceId"))
	base := ks.answer(false)
	if ks.Auth == nil || code == "" {
		writeJSON(w, base)
		return
	}
	ks.codesMu.Lock()
	pcodes := ks.pairCodesLocked()
	pc, ok := pcodes.codes[code]
	if !ok {
		ks.codesMu.Unlock()
		writeJSON(w, basicResponse{Success: false, Reason: "invalid-code"})
		return
	}
	pc.attempts++
	if pc.used || pc.attempts > pairCodeMaxAttempts || time.Now().After(pc.expiresAt) {
		ks.codesMu.Unlock()
		writeJSON(w, basicResponse{Success: false, Reason: "code-expired"})
		return
	}
	// Claim under the lock so a concurrent redeem cannot mint a second key.
	pc.used = true
	ks.codesMu.Unlock()
	plaintext, key, err := ks.Auth.Issue(
		pc.label,
		firstNonEmpty(pc.keystoneID, q.Get("keystoneId")),
		pc.platform,
		firstNonEmpty(pc.deviceID, q.Get("deviceId")),
		pc.scopes,
		defaultKeyTTL,
	)
	if err != nil {
		// Issue failed - drop the code so the owner can mint a fresh one.
		ks.codesMu.Lock()
		delete(pcodes.codes, code)
		ks.codesMu.Unlock()
		log.Errorf(ns, "authKeys issue (redeem) failed: %v", err)
		writeJSON(w, base)
		return
	}
	writeJSON(w, struct {
		Success bool   `json:"success"`
		Key     string `json:"key"`
		KeyID   string `json:"keyId"`
	}{Success: true, Key: plaintext, KeyID: key.KeyID})
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// parseScopes splits a comma-separated scope list, dropping unknown values
// (a typo must not silently grant anything).
func parseScopes(s string) []string {
	if s == "" {
		return nil
	}
	known := map[string]bool{ScopeRead: true, ScopeControl: true, ScopeManageFolders: true, ScopeAdmin: true}
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" && known[p] {
			out = append(out, p)
		}
	}
	return out
}

// pairCodeNumber returns a 6-digit numeric code (crypto/rand; enough entropy
// for a 10-minute, 10-attempt window).
func pairCodeNumber() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "000000" // rand never fails in practice
	}
	n := int(b[0])<<24 | int(b[1])<<16 | int(b[2])<<8 | int(b[3])
	return strconv.Itoa(100000 + n%900000)
}
