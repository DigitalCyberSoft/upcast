package rtc

import (
	"encoding/json"
	"time"
)

// AuthEntry is one authorized WebRTC caller (#39-model allow-list): a
// per-device npub, optionally revoked. Revocation is sticky - a revoked
// npub stays listed with Revoked=true so it cannot be silently re-authorized
// by a stale settings snapshot.
type AuthEntry struct {
	Npub    string `json:"npub"`
	Name    string `json:"name,omitempty"`
	AddedAt int64  `json:"addedAt"`
	Revoked bool   `json:"revoked,omitempty"`
}

// Authorizer is the authorized-pubkey allow-list, persisted as a JSON array
// in the settings store (WEBRTC_AUTHORIZED_PUBKEYS). It is the ONLY gate for
// remote WebRTC peers: #32's localhost-default does not gate P2P media, and
// every caller is checked here before a PeerConnection is allocated.
type Authorizer struct {
	st SettingsStore
}

// NewAuthorizer loads (or starts) the allow-list from the settings store.
func NewAuthorizer(st SettingsStore) *Authorizer {
	return &Authorizer{st: st}
}

// List returns the current entries (revoked ones included).
func (a *Authorizer) List() []AuthEntry {
	raw, _ := a.st.Get(keyAuthorizedPubkey)
	if raw == "" {
		return nil
	}
	var out []AuthEntry
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// IsAuthorized reports whether npub is on the allow-list and not revoked.
func (a *Authorizer) IsAuthorized(npub string) bool {
	if npub == "" {
		return false
	}
	for _, e := range a.List() {
		if e.Npub == npub {
			return !e.Revoked
		}
	}
	return false
}

func (a *Authorizer) persist(entries []AuthEntry) error {
	b, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	return a.st.Set(keyAuthorizedPubkey, string(b))
}

// Authorize adds npub to the allow-list (re-activating a revoked entry).
func (a *Authorizer) Authorize(npub, name string) error {
	entries := a.List()
	for i := range entries {
		if entries[i].Npub == npub {
			entries[i].Revoked = false
			if name != "" {
				entries[i].Name = name
			}
			return a.persist(entries)
		}
	}
	entries = append(entries, AuthEntry{
		Npub:    npub,
		Name:    name,
		AddedAt: time.Now().UnixMilli(),
	})
	return a.persist(entries)
}

// Revoke removes npub's access (sticky: the entry stays, marked revoked).
func (a *Authorizer) Revoke(npub string) error {
	entries := a.List()
	for i := range entries {
		if entries[i].Npub == npub {
			entries[i].Revoked = true
			return a.persist(entries)
		}
	}
	return nil // unknown npub: nothing to revoke
}
