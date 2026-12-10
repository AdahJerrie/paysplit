// Package secret encrypts single fields (beneficiary account numbers, BVN/NIN)
// before they are stored, with AES-256-GCM. It uses only the standard library
// and knows nothing about the database.
//
// Every value is bound to a context string such as "beneficiary.account:<id>".
// The context is authenticated but not stored, so a ciphertext copied into
// another row or another column fails to decrypt instead of showing up as
// someone else's data.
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

// KeyEnv is the environment variable that holds the key.
const KeyEnv = "FIELD_ENCRYPTION_KEY"

const (
	version   = "v1"
	keyLength = 32 // AES-256
)

var (
	// ErrBadKey never contains the key or any part of it.
	ErrBadKey = errors.New("secret: key must be 32 bytes, base64 encoded")
	// ErrDecrypt is the only answer for a wrong key, wrong context, damaged or
	// unknown-format value, so callers cannot learn which one it was.
	ErrDecrypt = errors.New("secret: cannot decrypt value")
)

// Cipher encrypts and decrypts fields with one key. It is safe for concurrent use.
type Cipher struct{ aead cipher.AEAD }

// New builds a Cipher from a raw 32-byte key.
func New(key []byte) (*Cipher, error) {
	if len(key) != keyLength {
		return nil, ErrBadKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrBadKey
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("secret: %w", err)
	}
	return &Cipher{aead: aead}, nil
}

// ParseKey reads a base64 key (standard or URL alphabet, padded or not). Spaces,
// tabs and \r\n around the value are removed first: values pasted into
// dashboards or .env files on Windows often carry them.
func ParseKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, ErrBadKey
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == keyLength {
			return b, nil
		}
	}
	return nil, ErrBadKey
}

// FromEnv builds a Cipher from the FIELD_ENCRYPTION_KEY variable. getenv is
// os.Getenv in production.
func FromEnv(getenv func(string) string) (*Cipher, error) {
	key, err := ParseKey(getenv(KeyEnv))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", KeyEnv, err)
	}
	return New(key)
}

// Encrypt returns "v1:" followed by base64url(nonce || ciphertext || tag). A
// fresh random nonce is used every time, so the same plaintext encrypts
// differently each time. An empty context is refused: it would bind nothing.
func (c *Cipher) Encrypt(plaintext, context string) (string, error) {
	if context == "" {
		return "", errors.New("secret: context is required")
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("secret: random: %w", err)
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plaintext), []byte(context))
	return version + ":" + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Decrypt reverses Encrypt. The context must be the one used to encrypt.
func (c *Cipher) Decrypt(value, context string) (string, error) {
	rest, ok := strings.CutPrefix(value, version+":")
	if !ok || context == "" {
		return "", ErrDecrypt
	}
	raw, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil || len(raw) < c.aead.NonceSize()+c.aead.Overhead() {
		return "", ErrDecrypt
	}
	n := c.aead.NonceSize()
	plain, err := c.aead.Open(nil, raw[:n], raw[n:], []byte(context))
	if err != nil {
		return "", ErrDecrypt
	}
	return string(plain), nil
}

// Last4 returns the last four characters, for masked display and support
// ("******1234"). It returns the whole value if it is shorter than four, and
// callers store the result next to the ciphertext.
func Last4(s string) string {
	if len(s) <= 4 {
		return s
	}
	return s[len(s)-4:]
}

// Mask formats a stored last4 for API responses.
func Mask(last4 string) string { return "******" + last4 }
