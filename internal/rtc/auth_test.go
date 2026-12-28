package rtc

import (
	"encoding/json"
	"testing"
)

func TestAuthorizerAllowList(t *testing.T) {
	st := newStubSettings()
	a := NewAuthorizer(st)

	np := "npub1phone"
	if a.IsAuthorized(np) {
		t.Fatal("unknown npub authorized")
	}
	if a.IsAuthorized("") {
		t.Fatal("empty npub authorized")
	}

	if err := a.Authorize(np, "my phone"); err != nil {
		t.Fatalf("authorize: %v", err)
	}
	if !a.IsAuthorized(np) {
		t.Fatal("authorized npub rejected")
	}

	// Revocation is sticky: the entry stays (marked revoked), access is gone.
	if err := a.Revoke(np); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if a.IsAuthorized(np) {
		t.Fatal("revoked npub still authorized")
	}
	entries := a.List()
	if len(entries) != 1 || entries[0].Npub != np || !entries[0].Revoked {
		t.Fatalf("revoke not sticky: %+v", entries)
	}

	// Re-authorize flips it back (no duplicate entry).
	if err := a.Authorize(np, ""); err != nil {
		t.Fatalf("re-authorize: %v", err)
	}
	if !a.IsAuthorized(np) {
		t.Fatal("re-authorized npub rejected")
	}
	entries = a.List()
	if len(entries) != 1 || entries[0].Revoked {
		t.Fatalf("re-authorize duplicated or stale: %+v", entries)
	}
}

func TestAuthorizerPersists(t *testing.T) {
	st := newStubSettings()
	if err := NewAuthorizer(st).Authorize("npub1a", "a"); err != nil {
		t.Fatalf("authorize: %v", err)
	}
	if err := NewAuthorizer(st).Authorize("npub1b", "b"); err != nil {
		t.Fatalf("authorize: %v", err)
	}
	if err := NewAuthorizer(st).Revoke("npub1a"); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	// A fresh Authorizer over the same store sees the persisted list.
	re := NewAuthorizer(st)
	if re.IsAuthorized("npub1a") || !re.IsAuthorized("npub1b") {
		t.Fatalf("persistence lost: %+v", re.List())
	}
	// The wire format is a JSON array of AuthEntry (documented shape).
	var docs []AuthEntry
	if err := json.Unmarshal([]byte(st.data[keyAuthorizedPubkey]), &docs); err != nil {
		t.Fatalf("stored allow-list not JSON: %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("stored allow-list has %d entries, want 2", len(docs))
	}
}

func TestAuthorizerIgnoresCorruptStore(t *testing.T) {
	st := newStubSettings()
	st.data[keyAuthorizedPubkey] = "{{{not json"
	a := NewAuthorizer(st)
	if a.IsAuthorized("npub1x") {
		t.Fatal("corrupt store authorized a caller")
	}
	if len(a.List()) != 0 {
		t.Fatalf("corrupt store listed entries")
	}
}
