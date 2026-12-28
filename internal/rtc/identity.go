package rtc

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/nbd-wtf/go-nostr"
	"github.com/nbd-wtf/go-nostr/nip19"
)

// SettingsStore is the minimal settings surface the RTC server persists its
// identity and allow-list through (the session layer adapts the store
// settings - same shape as keystone.Settings).
type SettingsStore interface {
	Get(key string) (string, error)
	Set(key, value string) error
}

// Settings keys persisted through SettingsStore.
const (
	keyIdentitySecret   = "WEBRTC_NSEC"
	keyAuthorizedPubkey = "WEBRTC_AUTHORIZED_PUBKEYS"
)

// Identity is the server's Nostr identity: a secp256k1 keypair generated
// once and persisted, so the server's npub is stable and can ride the #50 QR
// payload. The npub is also what the #39-style allow-list authorizes.
type Identity struct {
	PrivateKey string // 64-hex secret
	PublicKey  string // 64-hex pubkey
}

// LoadOrCreateIdentity loads the persisted identity, generating and storing
// one on first use (mirrors keystone's loadKeystoneID pattern).
func LoadOrCreateIdentity(st SettingsStore) (*Identity, error) {
	if sk, err := st.Get(keyIdentitySecret); err == nil && sk != "" {
		pk, err := nostr.GetPublicKey(sk)
		if err != nil {
			return nil, fmt.Errorf("rtc: stored identity invalid: %w", err)
		}
		return &Identity{PrivateKey: sk, PublicKey: pk}, nil
	}
	sk := nostr.GeneratePrivateKey()
	pk, err := nostr.GetPublicKey(sk)
	if err != nil {
		return nil, err
	}
	if err := st.Set(keyIdentitySecret, sk); err != nil {
		return nil, fmt.Errorf("rtc: persist identity: %w", err)
	}
	return &Identity{PrivateKey: sk, PublicKey: pk}, nil
}

// Npub returns the bech32 npub form of the identity's pubkey.
func (id *Identity) Npub() (string, error) {
	return nip19.EncodePublicKey(id.PublicKey)
}

// Nsec returns the bech32 nsec form of the identity's secret.
func (id *Identity) Nsec() (string, error) {
	return nip19.EncodePrivateKey(id.PrivateKey)
}

// DeriveChannelKey returns SHA-256(secret) - the AES-256 channel key derived
// from a shared secret (the #50 pairing secret in the final design; both
// references derive their channel key exactly this way: tasktank
// sync.js:129-134, eduke32 nostr.ts:88-93). Everyone holding the secret
// derives the same key and the same channel identity.
func DeriveChannelKey(secret []byte) [32]byte {
	return sha256.Sum256(secret)
}

// DeriveChannelAuthor derives the secp256k1 keypair that signs the shared
// signaling channel: the scalar is SHA-256(channelKey), so the key alone
// defines who is in the channel - both sides sign as the SAME author and
// subscribe authors:[pubkey]. The pubkey is the x-only (BIP-340) form
// Nostr uses. Returns (privateHex, publicHex).
func DeriveChannelAuthor(channelKey [32]byte) (string, string) {
	scalar := sha256.Sum256(channelKey[:])
	priv := secp256k1.PrivKeyFromBytes(scalar[:])
	return hex.EncodeToString(priv.Serialize()), hex.EncodeToString(priv.PubKey().SerializeCompressed()[1:])
}
