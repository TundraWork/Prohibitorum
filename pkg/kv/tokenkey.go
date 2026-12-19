package kv

import (
	"crypto/sha256"
	"encoding/base64"
)

// TokenKey is the key under which a bearer token's state is stored: prefix
// followed by the base64url SHA-256 of the token. The raw token is never part
// of a key, so anyone who can read the store (a Redis snapshot, a replica, a
// debugging session) learns nothing they could present as the token. The
// session store keys console sessions the same way.
func TokenKey(prefix, token string) string {
	sum := sha256.Sum256([]byte(token))
	return prefix + base64.RawURLEncoding.EncodeToString(sum[:])
}
