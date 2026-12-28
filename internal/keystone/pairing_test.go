package keystone

// Tests for the QR-pairing store (issue #50): token lifecycle
// (mint/claim/confirm/TTL/single-use/janitor), the confirm-the-matching-code
// step (wrong pick burns), the per-IP rate limiter, and the payload builder's
// candidate ordering.

import (
	"encoding/base64"
	"net/url"
	"strings"
	"testing"
	"time"
)

// --- pairingTokenStore -----------------------------------------------------

func newTestStore(t *testing.T, ttl time.Duration) *pairingTokenStore {
	t.Helper()
	s := newPairingTokenStore()
	if ttl > 0 {
		s.ttl = ttl
	}
	t.Cleanup(s.Close)
	return s
}

func TestMintClaimHappyPath(t *testing.T) {
	s := newTestStore(t, 0)
	tok := s.mint()
	if tok.secret == "" || len(tok.secret) != 22 {
		t.Fatalf("secret = %q, want a 22-char base64url token", tok.secret)
	}
	if tok.state != pairingPending {
		t.Errorf("fresh token state = %s, want pending", tok.state)
	}
	// The code must not be in the candidates set twice, and the set must
	// contain it exactly once.
	seen := map[string]int{}
	for _, c := range tok.candidates {
		seen[c]++
	}
	if len(tok.candidates) != pairCandidateCount {
		t.Errorf("candidate count = %d, want %d", len(tok.candidates), pairCandidateCount)
	}
	if seen[tok.code] != 1 {
		t.Errorf("code %q appears %d times in candidates %v, want exactly once", tok.code, seen[tok.code], tok.candidates)
	}
	if len(tok.code) != pairCodeLength {
		t.Errorf("code %q length = %d, want %d digits", tok.code, len(tok.code), pairCodeLength)
	}

	cands, ok := s.claim(tok.secret, "a:b", "Sam's iPhone", "iOS")
	if !ok {
		t.Fatal("claim rejected a fresh token")
	}
	if len(cands) != len(tok.candidates) {
		t.Errorf("claim candidates = %v, want the minted set", cands)
	}
	// Claiming twice must fail (single-use).
	if _, ok := s.claim(tok.secret, "a:b", "again", ""); ok {
		t.Error("second claim succeeded - a secret must be single-use")
	}
}

func TestClaimUnknownSecret(t *testing.T) {
	s := newTestStore(t, 0)
	if _, ok := s.claim("nope", "a:b", "x", ""); ok {
		t.Error("claim of an unknown secret succeeded")
	}
}

func TestClaimExpiredSecret(t *testing.T) {
	s := newTestStore(t, 40*time.Millisecond)
	tok := s.mint()
	time.Sleep(60 * time.Millisecond)
	if _, ok := s.claim(tok.secret, "a:b", "x", ""); ok {
		t.Error("claim of an expired secret succeeded")
	}
}

func TestConfirmMatchingCode(t *testing.T) {
	s := newTestStore(t, 0)
	tok := s.mint()
	if _, ok := s.claim(tok.secret, "a:b", "Pixel", "Android"); !ok {
		t.Fatal("claim failed")
	}
	confirmed, ok := s.confirm(tok.secret, tok.code)
	if !ok {
		t.Fatal("confirm with the matching code failed")
	}
	if confirmed.name != "Pixel" || confirmed.platform != "Android" {
		t.Errorf("confirmed identity = %q/%q, want Pixel/Android", confirmed.name, confirmed.platform)
	}
	// The secret is single-use: a confirm of the same secret must fail even
	// with the right code.
	if _, ok := s.confirm(tok.secret, tok.code); ok {
		t.Error("replay of a confirmed secret succeeded")
	}
}

func TestConfirmWrongCodeBurnsSecret(t *testing.T) {
	s := newTestStore(t, 0)
	tok := s.mint()
	if _, ok := s.claim(tok.secret, "a:b", "x", ""); !ok {
		t.Fatal("claim failed")
	}
	wrong := "0000"
	for _, c := range tok.candidates {
		if c != tok.code {
			wrong = c
			break
		}
	}
	if _, ok := s.confirm(tok.secret, wrong); ok {
		t.Fatal("confirm with a wrong code succeeded")
	}
	// The wrong pick burned the secret: even the correct code must fail now.
	if _, ok := s.confirm(tok.secret, tok.code); ok {
		t.Error("secret survived a wrong confirm - it must be burned")
	}
	if _, ok := s.claim(tok.secret, "a:b", "x", ""); ok {
		t.Error("burned secret is still claimable")
	}
}

func TestConfirmTimeoutBurnsSecret(t *testing.T) {
	s := newTestStore(t, 40*time.Millisecond)
	tok := s.mint()
	if _, ok := s.claim(tok.secret, "a:b", "x", ""); !ok {
		t.Fatal("claim failed")
	}
	time.Sleep(60 * time.Millisecond)
	if _, ok := s.confirm(tok.secret, tok.code); ok {
		t.Error("confirm after the TTL succeeded - a timeout must burn the secret")
	}
	if s.count() != 0 {
		t.Errorf("store has %d tokens after timeout, want 0", s.count())
	}
}

func TestJanitorSweepsExpired(t *testing.T) {
	s := newTestStore(t, 30*time.Millisecond)
	_ = s.mint()
	time.Sleep(60 * time.Millisecond)
	s.sweep() // manual sweep: the janitor runs on its own interval
	if s.count() != 0 {
		t.Errorf("sweep left %d tokens, want 0", s.count())
	}
}

func TestMintTokensAreUnique(t *testing.T) {
	s := newTestStore(t, 0)
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		secret := s.mint().secret
		if seen[secret] {
			t.Fatal("duplicate minted secret")
		}
		seen[secret] = true
	}
}

// --- pairRateLimiter ---------------------------------------------------------

func TestRateLimiterBurst(t *testing.T) {
	l := newPairRateLimiter()
	l.burst = 3
	l.refill = time.Hour // no refill within the test
	t.Cleanup(l.Close)
	for i := 0; i < 3; i++ {
		if !l.allow("10.0.0.5") {
			t.Fatalf("allow %d rejected within burst", i+1)
		}
	}
	if l.allow("10.0.0.5") {
		t.Error("burst overage allowed")
	}
	// A different IP is unaffected.
	if !l.allow("10.0.0.6") {
		t.Error("another IP was rate-limited")
	}
}

func TestRateLimiterRefills(t *testing.T) {
	l := newPairRateLimiter()
	l.burst = 1
	l.refill = 20 * time.Millisecond
	t.Cleanup(l.Close)
	if !l.allow("10.0.0.5") {
		t.Fatal("first allow rejected")
	}
	if l.allow("10.0.0.5") {
		t.Fatal("second allow within refill accepted")
	}
	time.Sleep(40 * time.Millisecond)
	if !l.allow("10.0.0.5") {
		t.Error("token did not refill")
	}
}

// --- payload builder ----------------------------------------------------------

func TestPairHostsOrdering(t *testing.T) {
	h := newHarness(t, nil)
	defer h.srv.Close()
	h.ks.IPs = func() []string {
		return []string{"100.101.102.103", "192.168.1.50", "127.0.0.1", "10.10.10.10"}
	}
	h.ks.ExtraIPs = []string{"10.0.2.2"}
	h.ks.MagicDNS = func() string { return "desktop.my-tailnet.ts.net" }
	hosts := h.ks.pairHosts()
	// LAN first (sorted), then Tailscale 100.x, then MagicDNS last.
	want := []string{"10.0.2.2", "10.10.10.10", "192.168.1.50", "100.101.102.103", "desktop.my-tailnet.ts.net"}
	if strings.Join(hosts, ",") != strings.Join(want, ",") {
		t.Errorf("pairHosts = %v, want %v", hosts, want)
	}
	// Loopback never appears.
	for _, hh := range hosts {
		if hh == "127.0.0.1" {
			t.Errorf("loopback leaked into candidates: %v", hosts)
		}
	}
}

func TestPairPayloadShape(t *testing.T) {
	h := newHarness(t, nil)
	defer h.srv.Close()
	h.ks.IPs = func() []string { return []string{"192.168.1.50", "100.101.102.103"} }
	h.ks.MagicDNS = func() string { return "desktop.my-tailnet.ts.net" }
	h.ks.HTTPPort = 5557
	p, tok := h.ks.pairPayload()

	if p.BestHost != "192.168.1.50:5557" {
		t.Errorf("bestHost = %q, want 192.168.1.50:5557", p.BestHost)
	}
	u, err := url.Parse(p.Payload)
	if err != nil {
		t.Fatalf("payload %q is not a URL: %v", p.Payload, err)
	}
	if u.Host != "192.168.1.50:5557" || u.Path != "/app" {
		t.Errorf("payload URL host/path = %q/%q, want 192.168.1.50:5557//app", u.Host, u.Path)
	}
	frag := strings.TrimPrefix(u.Fragment, "pair?")
	q, err := url.ParseQuery(frag)
	if err != nil {
		t.Fatalf("fragment %q not parseable: %v", u.Fragment, err)
	}
	if q.Get("v") != "1" || q.Get("t") != tok.secret || q.Get("id") != h.ks.keystoneID {
		t.Errorf("fragment params v/t/id = %q/%q/%q, want 1/<secret>/<keystoneId>", q.Get("v"), q.Get("t"), q.Get("id"))
	}
	// The secret must live in the fragment, never the query string.
	if u.RawQuery != "" {
		t.Errorf("secret leaked into the query string: %q", u.RawQuery)
	}
	alt, err := base64.RawURLEncoding.DecodeString(q.Get("h"))
	if err != nil {
		t.Fatalf("h param not base64url: %v", err)
	}
	altHosts := strings.Split(string(alt), ",")
	if strings.Join(altHosts, ",") != strings.Join(p.Hosts, ",") {
		t.Errorf("fragment altHosts = %v, want %v", altHosts, p.Hosts)
	}
	// The confirm code must NEVER ride in the payload (it is the
	// human-checked secret shown on the server screen only).
	if strings.Contains(p.Payload, p.Code) || strings.Contains(p.UpcastURL, p.Code) {
		t.Error("the matching code leaked into the QR payload/upcast URL")
	}
	if !strings.HasPrefix(p.UpcastURL, "upcast://pair?") {
		t.Errorf("upcastUrl = %q, want the upcast://pair deep-link form", p.UpcastURL)
	}
	if p.TTL != int(defaultPairTTL.Seconds()) {
		t.Errorf("ttlSeconds = %d, want %d", p.TTL, int(defaultPairTTL.Seconds()))
	}
	if p.ExpiresAt <= time.Now().UnixMilli() {
		t.Errorf("expiresAt %d is not in the future", p.ExpiresAt)
	}
}

func TestPairPayloadNoCandidates(t *testing.T) {
	h := newHarness(t, nil)
	defer h.srv.Close()
	h.ks.IPs = func() []string { return []string{"127.0.0.1", "::1"} }
	h.ks.MagicDNS = func() string { return "" } // the machine may have a real tailnet
	p, _ := h.ks.pairPayload()
	if p.BestHost != "127.0.0.1:5557" {
		t.Errorf("bestHost with no candidates = %q, want the loopback fallback", p.BestHost)
	}
}

// --- registry ----------------------------------------------------------------

func TestPairingRegistryAddListRevoke(t *testing.T) {
	r := newPairingRegistry()
	r.add(PairedDevice{Name: "Sam's iPhone", Platform: "iOS", DeviceID: "a:b"})
	r.add(PairedDevice{Name: "Pixel", DeviceID: "c:d"})
	devs := r.list()
	if len(devs) != 2 {
		t.Fatalf("registry list length = %d, want 2", len(devs))
	}
	if r.revoked("a:b") {
		t.Error("fresh device reported revoked")
	}
	if !r.revoke("a:b") {
		t.Error("revoke of a known device failed")
	}
	if r.revoke("unknown") {
		t.Error("revoke of an unknown device reported success")
	}
	if !r.revoked("a:b") {
		t.Error("revoked device not reported revoked")
	}
	if r.revoked("c:d") {
		t.Error("unrelated device reported revoked")
	}
}
