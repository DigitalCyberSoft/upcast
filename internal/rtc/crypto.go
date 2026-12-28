package rtc

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
)

// The shared-key signaling channel (adopted from both references - eduke32
// nn_crypto.hpp:160-225 and tasktank sync.js:103-125 - NOT NIP-04/44): every
// signaling event's content is AES-256-GCM encrypted under the channel key
// derived from the pairing secret (#50 seam, see Server.ChannelKey). Wire
// format is base64(iv || ciphertext || tag) with a 12-byte IV, byte-
// compatible with the browser WebCrypto implementations, so a Go server and
// a browser PWA interoperate on one format (as the references proved cross-
// language).

const sharedKeySize = 32 // AES-256

var (
	errSharedKeyLen = fmt.Errorf("rtc: shared key must be %d bytes", sharedKeySize)
	// errSharedDecrypt wraps every decrypt failure (tamper, wrong key,
	// malformed wire) so callers can treat it as one rejection class.
	errSharedDecrypt = errors.New("rtc: shared-key decrypt failed")
)

// EncryptShared encrypts plaintext under the 32-byte shared key and returns
// base64(iv || ciphertext || tag). A fresh random 12-byte IV per message.
func EncryptShared(key []byte, plaintext []byte) (string, error) {
	if len(key) != sharedKeySize {
		return "", errSharedKeyLen
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	iv := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	// GCM.Seal appends the 16-byte tag to the ciphertext: wire = iv || ct || tag.
	sealed := gcm.Seal(nil, iv, plaintext, nil)
	out := make([]byte, 0, len(iv)+len(sealed))
	out = append(out, iv...)
	out = append(out, sealed...)
	return base64.StdEncoding.EncodeToString(out), nil
}

// DecryptShared inverts EncryptShared. Returns errSharedDecrypt for a
// tampered payload, a wrong key, or malformed wire data.
func DecryptShared(key []byte, wire string) ([]byte, error) {
	if len(key) != sharedKeySize {
		return nil, errSharedKeyLen
	}
	raw, err := base64.StdEncoding.DecodeString(wire)
	if err != nil {
		return nil, errSharedDecrypt
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errSharedDecrypt
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errSharedDecrypt
	}
	if len(raw) < gcm.NonceSize() {
		return nil, errSharedDecrypt
	}
	iv, sealed := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	pt, err := gcm.Open(nil, iv, sealed, nil)
	if err != nil {
		return nil, errSharedDecrypt
	}
	return pt, nil
}
