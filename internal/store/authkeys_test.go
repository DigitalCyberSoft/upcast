package store

import (
	"strings"
	"testing"
	"time"
)

// newTestAuthKeys wraps a fresh collection for one test.
func newTestAuthKeys(t *testing.T) *AuthKeys {
	t.Helper()
	return NewAuthKeys(testDB(t).Collection("auth_keys"))
}

func TestAuthKeysIssueAndLookup(t *testing.T) {
	a := newTestAuthKeys(t)
	token, key, err := a.Issue("Pixel phone", "phone-1", "android", "dev-42",
		[]string{"manage-folders"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if token == "" {
		t.Fatal("issue returned an empty token")
	}
	if key.KeyID == "" || key.Label != "Pixel phone" || key.KeystoneID != "phone-1" {
		t.Fatalf("issued key metadata wrong: %+v", key)
	}
	// Only the hash is stored - the plaintext must never appear in the DB.
	if strings.Contains(token, key.TokenHash) || key.TokenHash == token {
		t.Fatalf("token hash looks like the plaintext")
	}
	if len(key.TokenHash) != 64 { // sha256 hex
		t.Fatalf("tokenHash length = %d, want 64", len(key.TokenHash))
	}

	got, err := a.LookupByToken(token)
	if err != nil || got == nil {
		t.Fatalf("lookup by token: %v %v", got, err)
	}
	if got.KeyID != key.KeyID || got.Revoked {
		t.Fatalf("lookup record wrong: %+v", got)
	}
	// Wrong token → nil, no error.
	miss, err := a.LookupByToken("nope")
	if err != nil || miss != nil {
		t.Fatalf("lookup miss: %v %v, want nil,nil", miss, err)
	}
}

func TestAuthKeysListAndByKeystoneID(t *testing.T) {
	a := newTestAuthKeys(t)
	for i, id := range []string{"phone-1", "phone-2", "phone-1"} {
		_, _, err := a.Issue("dev-"+string(rune('a'+i)), id, "", "", []string{"manage-folders"}, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	keys, err := a.List()
	if err != nil || len(keys) != 3 {
		t.Fatalf("list = %d keys (%v), want 3", len(keys), err)
	}
	byDev, err := a.ByKeystoneID("phone-1")
	if err != nil || len(byDev) != 2 {
		t.Fatalf("byKeystoneID = %d keys (%v), want 2", len(byDev), err)
	}
}

func TestAuthKeysExpiryAndRevoke(t *testing.T) {
	a := newTestAuthKeys(t)
	token, key, err := a.Issue("short-lived", "", "", "", []string{"manage-folders"}, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	got, _ := a.LookupByToken(token)
	if got == nil {
		t.Fatal("key should still resolve after expiry - the GATE checks expiry")
	}
	if got.DateExpires == 0 || time.Now().UnixMilli() <= got.DateExpires {
		t.Fatalf("expiry not recorded: expires=%d now=%d", got.DateExpires, time.Now().UnixMilli())
	}

	// Revoke: the record flips; the gate rejects it on the next request.
	if err := a.Revoke(key.KeyID); err != nil {
		t.Fatal(err)
	}
	got, _ = a.LookupByToken(token)
	if got == nil || !got.Revoked {
		t.Fatalf("revoked record: %+v", got)
	}
}

func TestAuthKeysRotate(t *testing.T) {
	a := newTestAuthKeys(t)
	old, key, err := a.Issue("rotated", "", "", "", []string{"manage-folders"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Two rotations from the same keyId - each yields a fresh token.
	rot1, err := a.Rotate(key.KeyID)
	if err != nil || rot1 == "" || rot1 == old {
		t.Fatalf("rotate 1: %q err=%v", rot1, err)
	}
	rot2, err := a.Rotate(key.KeyID)
	if err != nil || rot2 == "" || rot2 == rot1 {
		t.Fatalf("rotate 2: %q err=%v", rot2, err)
	}
	// The old token is dead; the new one resolves to the same keyId.
	if got, _ := a.LookupByToken(old); got != nil {
		t.Fatalf("old token still resolves after rotate")
	}
	got, err := a.LookupByToken(rot2)
	if err != nil || got == nil || got.KeyID != key.KeyID {
		t.Fatalf("rotated token: %+v %v", got, err)
	}
	// Unknown keyId → no token, no error.
	miss, err := a.Rotate("does-not-exist")
	if err != nil || miss != "" {
		t.Fatalf("rotate unknown: %q %v, want empty,nil", miss, err)
	}
}

func TestAuthKeysTouchThrottle(t *testing.T) {
	a := newTestAuthKeys(t)
	_, key, err := a.Issue("touched", "", "", "", []string{"manage-folders"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// First touch records lastSeen.
	if err := a.Touch(key.KeyID); err != nil {
		t.Fatal(err)
	}
	k, _ := a.GetByID(key.KeyID)
	if k == nil || k.LastUsed == 0 {
		t.Fatalf("touch did not record lastSeen: %+v", k)
	}
	first := k.LastUsed
	// Immediate second touch is throttled (write skipped within the minute
	// window), so lastSeen is unchanged.
	if err := a.Touch(key.KeyID); err != nil {
		t.Fatal(err)
	}
	k2, _ := a.GetByID(key.KeyID)
	if k2.LastUsed != first {
		t.Fatalf("touch wrote twice within the throttle window: %d → %d", first, k2.LastUsed)
	}
}
