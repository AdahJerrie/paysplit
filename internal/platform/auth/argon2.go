package auth

import "golang.org/x/crypto/argon2"

// NewArgon2id is the production hasher: argon2id from golang.org/x/crypto.
func NewArgon2id() Argon2id { return Argon2id{KDF: argon2.IDKey} }
