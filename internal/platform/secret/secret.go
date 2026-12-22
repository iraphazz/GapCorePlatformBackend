// Package secret encrypts the credentials the platform keeps for its
// customers (Google tokens, WhatsApp and Meta keys, webhook signing secrets)
// before they reach the database, with AES-256-GCM and the server's
// SECRET_KEY. A database dump or backup alone then reveals none of them.
//
// Sealed values are text: "enc:v1:" + base64(nonce ‖ ciphertext). Values
// without the prefix are older plain text, read as they are and sealed the
// next time the API starts. A nil *Box (no key, development only) stores
// everything as plain text.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const prefix = "enc:v1:"

// ErrUndecryptable: the value was sealed with another key (or is corrupt).
var ErrUndecryptable = errors.New("secret: cannot decrypt (wrong SECRET_KEY?)")

type Box struct{ aead cipher.AEAD }

// ParseKey reads a SECRET_KEY: 32 random bytes in base64
// (`openssl rand -base64 32`).
func ParseKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	k, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		k, err = base64.RawStdEncoding.DecodeString(s)
	}
	if err != nil || len(k) != 32 {
		return nil, fmt.Errorf("SECRET_KEY must be 32 bytes in base64 (openssl rand -base64 32)")
	}
	return k, nil
}

// New builds a Box from a 32-byte key; an empty key gives nil (no encryption).
func New(key []byte) (*Box, error) {
	if len(key) == 0 {
		return nil, nil
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("secret: key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// IsSealed tells whether v is already encrypted.
func IsSealed(v string) bool { return strings.HasPrefix(v, prefix) }

// Seal encrypts v. Empty and already sealed values are returned as they are.
func (b *Box) Seal(v string) string {
	if b == nil || v == "" || IsSealed(v) {
		return v
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic("secret: no randomness: " + err.Error())
	}
	return prefix + base64.RawStdEncoding.EncodeToString(b.aead.Seal(nonce, nonce, []byte(v), nil))
}

// Open decrypts v. Plain text (no prefix) is returned as it is.
func (b *Box) Open(v string) (string, error) {
	if !IsSealed(v) {
		return v, nil
	}
	if b == nil {
		return "", ErrUndecryptable
	}
	raw, err := base64.RawStdEncoding.DecodeString(v[len(prefix):])
	n := b.aead.NonceSize()
	if err != nil || len(raw) < n {
		return "", ErrUndecryptable
	}
	out, err := b.aead.Open(nil, raw[:n], raw[n:], nil)
	if err != nil {
		return "", ErrUndecryptable
	}
	return string(out), nil
}
