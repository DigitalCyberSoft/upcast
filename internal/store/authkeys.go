package store

// authkeys.go is the authorization-key store (issue #39): opaque revocable
// tokens that authorize a trusted remote client to make mutating changes.
// The server stores only the SHA-256 hash of each token plus metadata; the
// plaintext is shown to the owner once at issuance. Records follow the
// paired-devices registry shape from the #50/#39 requirement comment:
// {deviceName, platform, deviceId, keyId, pairedAt, lastSeen, revoked}.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"time"

	"github.com/google/uuid"
)

// DefaultKeyTTL is how long an issued key stays valid when no explicit ttl
// is given (30 days; a revoked key dies on the next request regardless).
const DefaultKeyTTL = 30 * 24 * time.Hour

// tokenBytes is the entropy of a generated token (256 bits).
const tokenBytes = 32

// AuthKey is one authorization key record. TokenHash is the SHA-256 of the
// plaintext token - the plaintext itself is never stored.
type AuthKey struct {
	ID          int64    `json:"_id"`
	KeyID       string   `json:"keyId"`
	Label       string   `json:"label"` // device name the owner gave the key
	KeystoneID  string   `json:"keystoneId,omitempty"`
	Platform    string   `json:"platform,omitempty"`
	DeviceID    string   `json:"deviceId,omitempty"`
	TokenHash   string   `json:"tokenHash"`
	Scopes      []string `json:"scopes"`
	DateAdded   int64    `json:"pairedAt"`              // unix-ms (paired-devices registry)
	DateExpires int64    `json:"dateExpires,omitempty"` // unix-ms, 0 = never
	LastUsed    int64    `json:"lastSeen,omitempty"`    // unix-ms (paired-devices registry)
	Revoked     bool     `json:"revoked"`
}

// AuthKeys is the keystone authorization-key store (issue #39). Backed by one bbolt
// collection (CollAuthKeys).
type AuthKeys struct {
	c *Collection
}

// NewAuthKeys wraps the auth-keys collection.
func NewAuthKeys(c *Collection) *AuthKeys {
	return &AuthKeys{c: c}
}

// Issue generates a fresh opaque token, stores only its SHA-256 hash plus the
// given metadata, and returns the plaintext token - shown to the caller once.
// ttl <= 0 means the key never expires.
func (a *AuthKeys) Issue(label, keystoneID, platform, deviceID string, scopes []string, ttl time.Duration) (plaintext string, key AuthKey, err error) {
	token := newToken()
	now := time.Now().UnixMilli()
	key = AuthKey{
		KeyID:      uuid.NewString(),
		Label:      label,
		KeystoneID: keystoneID,
		Platform:   platform,
		DeviceID:   deviceID,
		TokenHash:  hashToken(token),
		Scopes:     append([]string(nil), scopes...),
		DateAdded:  now,
	}
	if ttl > 0 {
		key.DateExpires = now + ttl.Milliseconds()
	}
	_, err = a.c.Insert(keyDoc(key))
	if err != nil {
		return "", AuthKey{}, err
	}
	return token, key, nil
}

// List returns every key record (labels + usage, never the plaintext).
func (a *AuthKeys) List() ([]AuthKey, error) {
	docs, err := a.c.Find(Query{})
	if err != nil {
		return nil, err
	}
	out := make([]AuthKey, 0, len(docs))
	for _, d := range docs {
		var k AuthKey
		if err := fromDoc(d, &k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

// ByKeystoneID returns the keys bound to a paired device identity (the
// list/revoke surface groups by device).
func (a *AuthKeys) ByKeystoneID(keystoneID string) ([]AuthKey, error) {
	docs, err := a.c.Find(Query{"keystoneId": keystoneID})
	if err != nil {
		return nil, err
	}
	out := make([]AuthKey, 0, len(docs))
	for _, d := range docs {
		var k AuthKey
		if err := fromDoc(d, &k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

// LookupByToken resolves a presented plaintext token to its record, or nil
// when no key matches. The record still carries Revoked/DateExpires - the
// gate checks those (revocation takes effect on the very next request).
func (a *AuthKeys) LookupByToken(plaintext string) (*AuthKey, error) {
	h := hashToken(plaintext)
	docs, err := a.c.Find(Query{"tokenHash": h})
	if err != nil || len(docs) == 0 {
		return nil, err
	}
	var k AuthKey
	if err := fromDoc(docs[0], &k); err != nil {
		return nil, err
	}
	return &k, nil
}

// GetByID returns a key record by its keyId (the management surface's
// handle), or nil when unknown.
func (a *AuthKeys) GetByID(keyID string) (*AuthKey, error) {
	doc, err := a.c.FindOne(Query{"keyId": keyID})
	if err != nil || doc == nil {
		return nil, err
	}
	var k AuthKey
	if err := fromDoc(doc, &k); err != nil {
		return nil, err
	}
	return &k, nil
}

// Revoke marks a key revoked - it loses its privilege on the next request.
func (a *AuthKeys) Revoke(keyID string) error {
	_, err := a.c.Update(Query{"keyId": keyID}, Doc{"revoked": true})
	return err
}

// Rotate mints a fresh token for an existing key record (the plaintext is
// returned once; the old token dies immediately). Unknown keyID yields nil.
func (a *AuthKeys) Rotate(keyID string) (plaintext string, err error) {
	cur, err := a.GetByID(keyID)
	if err != nil || cur == nil {
		return "", err
	}
	token := newToken()
	_, err = a.c.Update(Query{"keyId": keyID}, Doc{"tokenHash": hashToken(token)})
	if err != nil {
		return "", err
	}
	return token, nil
}

// Touch records a successful presentation. The write is throttled to once a
// minute per key so the privileged path (rare anyway) never becomes a hot
// store write.
func (a *AuthKeys) Touch(keyID string) error {
	cur, err := a.GetByID(keyID)
	if err != nil || cur == nil {
		return err
	}
	if time.Now().UnixMilli()-cur.LastUsed < 60_000 {
		return nil
	}
	_, err = a.c.Update(Query{"keyId": keyID}, Doc{"lastSeen": time.Now().UnixMilli()})
	return err
}

// keyDoc flattens an AuthKey into a store document (ID is assigned by the
// collection; TokenHash is deliberately part of the stored record).
func keyDoc(k AuthKey) Doc {
	return Doc{
		"keyId":       k.KeyID,
		"label":       k.Label,
		"keystoneId":  k.KeystoneID,
		"platform":    k.Platform,
		"deviceId":    k.DeviceID,
		"tokenHash":   k.TokenHash,
		"scopes":      k.Scopes,
		"pairedAt":    k.DateAdded,
		"dateExpires": k.DateExpires,
		"lastSeen":    k.LastUsed,
		"revoked":     k.Revoked,
	}
}

// newToken returns a fresh 256-bit random token, base64url-encoded (opaque,
// no structure - see the issue's open question; no JWT/signing machinery).
func newToken() string {
	var b [tokenBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("store: crypto/rand failed: " + err.Error()) // rand never fails in practice
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// hashToken returns the hex SHA-256 of a token - the only form the server
// ever stores or looks up.
func hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}
