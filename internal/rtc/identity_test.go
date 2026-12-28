package rtc

import (
	"strings"
	"sync"
	"testing"

	"github.com/nbd-wtf/go-nostr"
	"github.com/nbd-wtf/go-nostr/nip19"
)

// stubSettings is an in-memory SettingsStore for tests.
type stubSettings struct {
	mu   sync.Mutex
	data map[string]string
}

func newStubSettings() *stubSettings { return &stubSettings{data: map[string]string{}} }

func (s *stubSettings) Get(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data[key], nil
}

func (s *stubSettings) Set(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
	return nil
}

func TestLoadOrCreateIdentityPersists(t *testing.T) {
	st := newStubSettings()
	id1, err := LoadOrCreateIdentity(st)
	if err != nil {
		t.Fatalf("first load: %v", err)
	}
	if id1.PrivateKey == "" || id1.PublicKey == "" {
		t.Fatal("identity not generated")
	}
	if st.data[keyIdentitySecret] == "" {
		t.Fatal("identity not persisted")
	}

	// A second server boot loads the SAME identity (stable npub).
	id2, err := LoadOrCreateIdentity(st)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if id1.PrivateKey != id2.PrivateKey || id1.PublicKey != id2.PublicKey {
		t.Fatal("identity not stable across boots")
	}
}

func TestIdentityNpubEncoding(t *testing.T) {
	id, err := LoadOrCreateIdentity(newStubSettings())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	npub, err := id.Npub()
	if err != nil {
		t.Fatalf("npub: %v", err)
	}
	if !strings.HasPrefix(npub, "npub1") {
		t.Fatalf("npub = %s, want npub1 prefix", npub)
	}
	prefix, val, err := nip19.Decode(npub)
	if err != nil || prefix != "npub" || val != id.PublicKey {
		t.Fatalf("npub decode: prefix=%s val=%v err=%v", prefix, val, err)
	}
	nsec, err := id.Nsec()
	if err != nil {
		t.Fatalf("nsec: %v", err)
	}
	if !strings.HasPrefix(nsec, "nsec1") {
		t.Fatalf("nsec = %s, want nsec1 prefix", nsec)
	}
}

func TestDeriveChannelKey(t *testing.T) {
	k1 := DeriveChannelKey([]byte("shared-secret"))
	k2 := DeriveChannelKey([]byte("shared-secret"))
	k3 := DeriveChannelKey([]byte("other-secret"))
	if k1 != k2 {
		t.Fatal("SHA-256 not deterministic")
	}
	if k1 == k3 {
		t.Fatal("different secrets derived the same key")
	}
	if len(k1) != 32 {
		t.Fatalf("channel key = %d bytes, want 32", len(k1))
	}
}

func TestDeriveChannelAuthor(t *testing.T) {
	key := DeriveChannelKey([]byte("shared-secret"))
	sk1, pk1 := DeriveChannelAuthor(key)
	_, pk2 := DeriveChannelAuthor(key)
	if pk1 != pk2 {
		t.Fatal("channel author not deterministic")
	}
	// The derived secret must be a valid Nostr keypair (same author via
	// go-nostr's own derivation).
	gotPK, err := nostr.GetPublicKey(sk1)
	if err != nil || gotPK != pk1 {
		t.Fatalf("derived secret does not match derived pubkey: %v %v", gotPK, err)
	}
	if !nostr.IsValidPublicKey(pk1) {
		t.Fatalf("derived pubkey invalid: %s", pk1)
	}
}
