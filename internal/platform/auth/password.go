// Package auth holds the password hashing adapter.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// KDF is argon2.IDKey's signature. It is injected so the encoding and
// comparison logic here can be tested without the x/crypto module.
type KDF func(password, salt []byte, time, memoryKiB uint32, threads uint8, keyLen uint32) []byte

// Argon2id hashes passwords as PHC strings:
//
//	$argon2id$v=19$m=19456,t=2,p=1$<salt>$<hash>
//
// The defaults are OWASP's minimum argon2id setting (19 MiB, 2 passes, 1 lane),
// chosen so several sign-ins at once fit on a small free-tier server.
type Argon2id struct {
	KDF       KDF
	Time      uint32
	MemoryKiB uint32
	Threads   uint8
	KeyLen    uint32
	SaltLen   int
	Rand      io.Reader // crypto/rand when nil
}

const argonVersion = 19

// Limits on what a stored hash may ask of us. A tampered row must not be able
// to make a sign-in allocate gigabytes.
const (
	maxMemoryKiB = 256 * 1024
	maxTime      = 10
	maxThreads   = 16
	maxKeyLen    = 64
	minSaltLen   = 8
	maxSaltLen   = 64
)

var errFormat = errors.New("auth: not an argon2id hash")

func (a Argon2id) params() (t, m uint32, p uint8, k uint32, s int) {
	t, m, p, k, s = a.Time, a.MemoryKiB, a.Threads, a.KeyLen, a.SaltLen
	if t == 0 {
		t = 2
	}
	if m == 0 {
		m = 19456
	}
	if p == 0 {
		p = 1
	}
	if k == 0 {
		k = 32
	}
	if s == 0 {
		s = 16
	}
	return
}

func (a Argon2id) Hash(password string) (string, error) {
	t, m, p, k, s := a.params()
	r := a.Rand
	if r == nil {
		r = rand.Reader
	}
	salt := make([]byte, s)
	if _, err := io.ReadFull(r, salt); err != nil {
		return "", fmt.Errorf("auth: salt: %w", err)
	}
	key := a.KDF([]byte(password), salt, t, m, p, k)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argonVersion, m, t, p, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// Verify checks a password against a stored hash in constant time. needsRehash
// is true when the password matched but the stored parameters differ from the
// current ones. A string that is not a valid argon2id hash is an error, never
// a match.
func (a Argon2id) Verify(password, encoded string) (ok, needsRehash bool, err error) {
	h, err := parse(encoded)
	if err != nil {
		return false, false, err
	}
	key := a.KDF([]byte(password), h.salt, h.time, h.memory, h.threads, uint32(len(h.hash)))
	ok = subtle.ConstantTimeCompare(key, h.hash) == 1
	t, m, p, k, s := a.params()
	needsRehash = ok && (h.time != t || h.memory != m || h.threads != p || uint32(len(h.hash)) != k || len(h.salt) != s)
	return ok, needsRehash, nil
}

type parsed struct {
	time, memory uint32
	threads      uint8
	salt, hash   []byte
}

func parse(encoded string) (*parsed, error) {
	// "", "argon2id", "v=19", "m=..,t=..,p=..", salt, hash
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v="+strconv.Itoa(argonVersion) {
		return nil, errFormat
	}
	fields := strings.Split(parts[3], ",")
	if len(fields) != 3 {
		return nil, errFormat
	}
	var v [3]uint64
	for i, prefix := range []string{"m=", "t=", "p="} {
		if !strings.HasPrefix(fields[i], prefix) {
			return nil, errFormat
		}
		n, err := strconv.ParseUint(strings.TrimPrefix(fields[i], prefix), 10, 32)
		if err != nil {
			return nil, errFormat
		}
		v[i] = n
	}
	m, t, p := v[0], v[1], v[2]
	if m == 0 || m > maxMemoryKiB || t == 0 || t > maxTime || p == 0 || p > maxThreads {
		return nil, errFormat
	}
	enc := base64.RawStdEncoding.Strict()
	salt, err1 := enc.DecodeString(parts[4])
	hash, err2 := enc.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(salt) < minSaltLen || len(salt) > maxSaltLen || len(hash) == 0 || len(hash) > maxKeyLen {
		return nil, errFormat
	}
	return &parsed{time: uint32(t), memory: uint32(m), threads: uint8(p), salt: salt, hash: hash}, nil
}
