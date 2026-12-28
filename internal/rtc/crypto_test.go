package rtc

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestEncryptSharedRoundtrip(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	pt := []byte(`{"type":"offer","gen":3,"sdp":"v=0 ..."}`)

	wire, err := EncryptShared(key, pt)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	got, err := DecryptShared(key, wire)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if string(got) != string(pt) {
		t.Fatalf("roundtrip mismatch: %q != %q", got, pt)
	}

	// Wire layout: base64(iv(12) || ct || tag) - the browser-WebCrypto
	// compatible layout of both references (tasktank sync.js:103-125).
	raw, err := base64.StdEncoding.DecodeString(wire)
	if err != nil {
		t.Fatalf("wire not base64: %v", err)
	}
	if len(raw) != 12+len(pt)+16 {
		t.Fatalf("wire length = %d, want %d", len(raw), 12+len(pt)+16)
	}

	// Every message gets a fresh IV (no reuse under the same key).
	wire2, _ := EncryptShared(key, pt)
	if wire == wire2 {
		t.Fatal("IV reused across messages")
	}
}

func TestDecryptSharedRejectsTampering(t *testing.T) {
	key := make([]byte, 32)
	wire, err := EncryptShared(key, []byte("secret payload"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	// Flip one bit in the ciphertext region (not the IV - the tag then fails).
	raw, _ := base64.StdEncoding.DecodeString(wire)
	raw[len(raw)-1] ^= 0x01
	tampered := base64.StdEncoding.EncodeToString(raw)
	if _, err := DecryptShared(key, tampered); err == nil {
		t.Fatal("tampered payload decrypted")
	}
}

func TestDecryptSharedRejectsWrongKey(t *testing.T) {
	key := make([]byte, 32)
	other := make([]byte, 32)
	other[0] = 1
	wire, err := EncryptShared(key, []byte("secret payload"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if _, err := DecryptShared(other, wire); err == nil {
		t.Fatal("wrong key decrypted")
	}
}

func TestDecryptSharedRejectsGarbage(t *testing.T) {
	key := make([]byte, 32)
	for _, bad := range []string{"", "not-base64!!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := DecryptShared(key, bad); err == nil {
			t.Fatalf("garbage %q decrypted", bad)
		}
	}
}

func TestSharedKeySizeEnforced(t *testing.T) {
	short := make([]byte, 16)
	if _, err := EncryptShared(short, []byte("x")); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := DecryptShared(short, "AAAA"); err == nil {
		t.Fatal("short key accepted")
	}
}

func TestEncryptSignalRoundtrip(t *testing.T) {
	key := DeriveChannelKey([]byte("pairing-secret"))
	sig := &Signal{Type: MsgOffer, Gen: 7, Ufrag: "abcdef", SDP: "v=0 ...", Npub: "npub1test", Time: 123}
	wire, err := EncryptSignal(key[:], sig)
	if err != nil {
		t.Fatalf("encrypt signal: %v", err)
	}
	got, err := DecryptSignal(key[:], wire)
	if err != nil {
		t.Fatalf("decrypt signal: %v", err)
	}
	if *got != *sig {
		t.Fatalf("signal roundtrip mismatch: %+v != %+v", got, sig)
	}
	// A malformed payload inside a valid envelope is still a decrypt error.
	if _, err := DecryptSignal(key[:], strings.Repeat("A", 100)); err == nil {
		t.Fatal("garbage signal wire decrypted")
	}
}
