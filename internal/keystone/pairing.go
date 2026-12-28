package keystone

// pairing.go implements the QR-pairing half of issue #50: a one-time,
// short-TTL pairing secret that the phone exchanges (via /pair/claim +
// /pair/confirm) for a paired-device entry, plus the paired-devices registry
// that records the device identity captured at claim time (revocable, so an
// owner can list/revoke devices from the management endpoints).
//
// Security model (folded from the issue's plan + reference review):
//   - The QR carries a capability TOKEN (single-use, 2-min TTL, server-minted)
//     and address candidates - never a durable secret.
//   - Pairing is NOT complete on a successful scan: /pair/claim returns a set
//     of candidate codes and the phone must pick the one shown on the server
//     screen (/pair/confirm). A wrong pick or a timeout burns the secret, so
//     the QR must be regenerated.
//   - No client clock is trusted; expiry is server-side only.

import (
	"crypto/rand"
	"encoding/base64"
	"math/big"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// defaultPairTTL is how long a minted pairing secret stays claimable (the
// issue's plan: "2-min TTL"). Short enough to make a stolen QR useless within
// a couple of minutes, long enough to scan + confirm.
const defaultPairTTL = 2 * time.Minute

// pairJanitorInterval is how often the janitor sweeps expired pairing tokens
// and stale rate-limiter buckets.
const pairJanitorInterval = 30 * time.Second

// pairCodeLength is the number of digits in the confirm-the-matching-code
// step (the code shown on the server screen, offered among decoys on the
// phone).
const pairCodeLength = 4

// pairCandidateCount is how many codes the phone offers (1 correct + decoys).
const pairCandidateCount = 4

// defaultClaimBurst is the per-IP token-bucket capacity for /pair/claim and
// /pair/confirm (rate limit: small enough to blunt brute force, big enough
// for a user fumbling through the confirm step).
const defaultClaimBurst = 5

// claimRefill is how often one token is refilled per IP (5 / min).
const claimRefill = 12 * time.Second

// pairingState is the lifecycle of one pairing secret:
//
//	pending   - minted, shown in the QR; claimable.
//	claimed   - a phone presented it and got the candidate codes; awaiting
//	            /pair/confirm with the matching code.
//	confirmed - the code matched; the device was paired. (The secret is
//	            deleted - single-use.)
type pairingState string

const (
	pairingPending   pairingState = "pending"
	pairingClaimed   pairingState = "claimed"
	pairingConfirmed pairingState = "confirmed"
)

// pairingToken is one in-flight pairing secret. The phone only ever sees the
// secret + the candidate codes; the matching code itself is shown on the
// server screen (loopback-only /pair/qr.json), never shipped in the QR.
type pairingToken struct {
	secret     string
	createdAt  time.Time
	expiresAt  time.Time
	state      pairingState
	code       string   // the matching code (server screen)
	candidates []string // code + decoys, shuffled (phone)
	// device identity captured at claim (the revocable-registry fields).
	keystoneID string
	name       string
	platform   string
}

// pairingTokenStore is the in-memory one-time-secret store. Thread-safe;
// minted tokens expire via the janitor (or are burned on use / bad confirm).
type pairingTokenStore struct {
	mu     sync.Mutex
	toks   map[string]*pairingToken
	ttl    time.Duration
	now    func() time.Time
	stopCh chan struct{}
	wg     sync.WaitGroup
}

func newPairingTokenStore() *pairingTokenStore {
	s := &pairingTokenStore{
		toks:   map[string]*pairingToken{},
		ttl:    defaultPairTTL,
		now:    time.Now,
		stopCh: make(chan struct{}),
	}
	s.wg.Add(1)
	go s.janitor()
	return s
}

// Close stops the janitor. Nil-safe (a literal store without Close is a
// no-op).
func (s *pairingTokenStore) Close() {
	if s == nil || s.stopCh == nil {
		return
	}
	select {
	case <-s.stopCh:
	default:
		close(s.stopCh)
	}
	s.wg.Wait()
}

// mint creates a fresh one-time secret with the confirm-the-matching-code
// material: a 4-digit code and a shuffled candidate set containing it.
func (s *pairingTokenStore) mint() *pairingToken {
	secret := randToken()
	code := randomCode(pairCodeLength)
	now := s.now()
	tok := &pairingToken{
		secret:     secret,
		createdAt:  now,
		expiresAt:  now.Add(s.ttl),
		state:      pairingPending,
		code:       code,
		candidates: shuffleCandidates(code, pairCandidateCount),
	}
	s.mu.Lock()
	s.toks[secret] = tok
	s.mu.Unlock()
	return tok
}

// claim validates the secret and transitions it to claimed, recording the
// device identity (keystoneID = the client's own per-device id, name,
// platform). Returns the candidate codes on success; ok=false for unknown /
// expired / already-claimed secrets (the caller answers a generic
// {success:false} - nothing here tells the client which failure it was).
func (s *pairingTokenStore) claim(secret, keystoneID, name, platform string) ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tok, ok := s.toks[secret]
	if !ok || tok.state != pairingPending || s.now().After(tok.expiresAt) {
		return nil, false
	}
	tok.state = pairingClaimed
	tok.keystoneID = keystoneID
	tok.name = name
	tok.platform = platform
	return tok.candidates, true
}

// confirm checks the phone's code choice against the server screen's code.
// The matching choice finalizes the pairing and burns the secret (single-use);
// a wrong choice or an expired/unknown secret burns it too, so the QR must be
// regenerated. Returns the claimed device identity on success.
func (s *pairingTokenStore) confirm(secret, chosen string) (pairingToken, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tok, ok := s.toks[secret]
	if !ok || tok.state != pairingClaimed || s.now().After(tok.expiresAt) {
		delete(s.toks, secret) // burn unknown/expired/duplicate attempts too
		return pairingToken{}, false
	}
	if chosen != tok.code {
		delete(s.toks, secret) // wrong pick burns the secret
		return pairingToken{}, false
	}
	tok.state = pairingConfirmed
	confirmed := *tok
	delete(s.toks, secret) // single-use: the secret never confirms twice
	return confirmed, true
}

// expiresAt returns the token's expiry (for the QR response envelope).
func (s *pairingTokenStore) expiresAt(secret string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tok, ok := s.toks[secret]; ok {
		return tok.expiresAt
	}
	return time.Time{}
}

// count returns the number of live tokens (test/observability helper).
func (s *pairingTokenStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.toks)
}

// janitor periodically drops expired tokens (and expired rate-limiter
// buckets, via the limiter's own sweep).
func (s *pairingTokenStore) janitor() {
	defer s.wg.Done()
	t := time.NewTicker(pairJanitorInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.sweep()
		case <-s.stopCh:
			return
		}
	}
}

func (s *pairingTokenStore) sweep() {
	now := s.now()
	s.mu.Lock()
	for secret, tok := range s.toks {
		if now.After(tok.expiresAt) {
			delete(s.toks, secret)
		}
	}
	s.mu.Unlock()
}

// randToken returns 16 random bytes base64url-encoded without padding - a
// compact (22 chars) unguessable capability token for the QR payload.
func randToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		log.Errorf(ns, "pairing: crypto/rand failed: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// randomCode returns a zero-padded n-digit numeric code.
func randomCode(n int) string {
	max := big.NewInt(1)
	for i := 0; i < n; i++ {
		max.Mul(max, big.NewInt(10))
	}
	v, err := rand.Int(rand.Reader, max)
	if err != nil {
		log.Errorf(ns, "pairing: crypto/rand failed: %v", err)
		v = big.NewInt(0)
	}
	s := v.String()
	for len(s) < n {
		s = "0" + s
	}
	return s
}

// shuffleCandidates builds the phone's code list: the correct code plus
// distinct decoys, shuffled so the position of the correct one varies.
func shuffleCandidates(code string, n int) []string {
	out := []string{code}
	for len(out) < n {
		c := randomCode(len(code))
		if c == code {
			continue
		}
		dup := false
		for _, have := range out {
			if have == c {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, c)
		}
	}
	// Fisher-Yates with crypto/rand (uniformity matters here: the position
	// of the correct code must not be predictable).
	for i := len(out) - 1; i > 0; i-- {
		j, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			log.Errorf(ns, "pairing: crypto/rand failed: %v", err)
			j = big.NewInt(0)
		}
		out[i], out[j.Int64()] = out[j.Int64()], out[i]
	}
	return out
}

// ---------------------------------------------------------------------------
// Pair rate limiter (per source IP, token bucket)
// ---------------------------------------------------------------------------

// pairBucket is one source IP's token bucket.
type pairBucket struct {
	tokens   float64
	lastFill time.Time
}

// pairRateLimiter throttles /pair/claim and /pair/confirm per source IP so a
// stolen/broadcast QR cannot be brute-forced by burning secrets blindly.
type pairRateLimiter struct {
	mu     sync.Mutex
	burst  float64
	refill time.Duration
	now    func() time.Time
	hits   map[string]*pairBucket
	stopCh chan struct{}
	wg     sync.WaitGroup
}

func newPairRateLimiter() *pairRateLimiter {
	l := &pairRateLimiter{
		burst:  defaultClaimBurst,
		refill: claimRefill,
		now:    time.Now,
		hits:   map[string]*pairBucket{},
	}
	l.wg.Add(1)
	go l.janitor()
	return l
}

// Close stops the limiter's bucket sweep. Nil-safe.
func (l *pairRateLimiter) Close() {
	if l == nil || l.stopCh == nil {
		return
	}
	select {
	case <-l.stopCh:
	default:
		close(l.stopCh)
	}
	l.wg.Wait()
}

// janitor drops idle buckets periodically (bounded memory).
func (l *pairRateLimiter) janitor() {
	defer l.wg.Done()
	t := time.NewTicker(pairJanitorInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			l.sweep()
		case <-l.stopCh:
			return
		}
	}
}

// allow consumes one token for ip, refilling at the configured rate.
func (l *pairRateLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.hits[ip]
	now := l.now()
	if !ok {
		b = &pairBucket{tokens: l.burst, lastFill: now}
		l.hits[ip] = b
	}
	elapsed := now.Sub(b.lastFill)
	if elapsed > 0 {
		b.tokens += float64(elapsed) / float64(l.refill)
		b.lastFill = now
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// sweep drops buckets that have been idle long enough to have fully refilled.
func (l *pairRateLimiter) sweep() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for ip, b := range l.hits {
		if l.now().Sub(b.lastFill) >= l.refill*time.Duration(l.burst) {
			delete(l.hits, ip)
		}
	}
}

// ---------------------------------------------------------------------------
// Paired-devices registry (revocable)
// ---------------------------------------------------------------------------

// PairedDevice is one entry of the revocable paired-devices registry - the
// device identity captured at /pair/claim (requirement: "Sam's iPhone -
// revoke"). KeyID is the integration seam for #39 (per-device durable keys);
// until #39 mints keys it stays "" and the entry is keyed by the client's
// keystoneId (which IS its stable per-device id).
type PairedDevice struct {
	Name     string    `json:"name"`
	Platform string    `json:"platform,omitempty"`
	DeviceID string    `json:"deviceId"`        // the client's keystoneId
	KeyID    string    `json:"keyId,omitempty"` // #39 seam: durable key id
	PairedAt time.Time `json:"pairedAt"`
	LastSeen time.Time `json:"lastSeen,omitempty"`
	Revoked  bool      `json:"revoked"`
}

// pairingRegistry stores the paired-device records in memory. Persistence of
// the registry is owned by #39 (the durable-key store); this keeps #50's
// surface additive and the seam explicit.
type pairingRegistry struct {
	mu   sync.Mutex
	devs map[string]*PairedDevice // keyed by client keystoneId
}

func newPairingRegistry() *pairingRegistry {
	return &pairingRegistry{devs: map[string]*PairedDevice{}}
}

func (r *pairingRegistry) add(d PairedDevice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d.PairedAt.IsZero() {
		d.PairedAt = time.Now()
	}
	d.LastSeen = d.PairedAt
	r.devs[d.DeviceID] = &d
}

// list returns the registry entries, newest first.
func (r *pairingRegistry) list() []PairedDevice {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]PairedDevice, 0, len(r.devs))
	for _, d := range r.devs {
		out = append(out, *d)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].PairedAt.After(out[j-1].PairedAt); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// revoke marks a device revoked (idempotent). Returns false when the device
// is unknown.
func (r *pairingRegistry) revoke(deviceID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devs[deviceID]
	if !ok {
		return false
	}
	d.Revoked = true
	return true
}

// revoked reports whether a device was revoked (consulted by future pairing
// attempts; the #41 tier gate is the enforcement seam for live requests).
func (r *pairingRegistry) revoked(deviceID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devs[deviceID]
	return ok && d.Revoked
}
