package oidc

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"prohibitorum/pkg/kv"
)

// AuthorizationCodeTTL is the DEFAULT lifetime of an authorization code in KV,
// used when oidc.authorization_code_ttl is unset. Codes are exchanged
// immediately at the token endpoint; RFC 6749 §4.1.2 recommends a short
// lifetime (≤10 minutes), and since these are strictly single-use a tight 60s
// window further limits the interception surface. Callers pass the effective
// TTL (p.authCodeTTL()) into mintCode; never read this const directly at a mint
// site.
const AuthorizationCodeTTL = 60 * time.Second

// usedMarkerGrace is how long the replay marker outlives the code's own TTL, so
// a replay arriving just after the code expires is still recognized as a reuse
// attempt rather than an unknown code.
const usedMarkerGrace = 30 * time.Second

// errCodeNotFound is returned when an authorization code is absent from KV —
// either it never existed, it expired, or (single-use) it was already
// consumed. Callers map this to the OAuth invalid_grant error.
var errCodeNotFound = errors.New("oidc: authorization code not found")

// authCode is the state captured at the /authorize step and replayed into the
// token endpoint when the code is exchanged. It is JSON-serialized into KV
// under codeKey and consumed atomically exactly once.
type authCode struct {
	ClientID            string    `json:"client_id"`
	AccountID           int32     `json:"account_id"`
	SessionID           string    `json:"session_id"`
	RedirectURI         string    `json:"redirect_uri"`
	Scope               []string  `json:"scope"`
	Nonce               string    `json:"nonce"`
	CodeChallenge       string    `json:"code_challenge"`
	CodeChallengeMethod string    `json:"code_challenge_method"`
	AuthTime            time.Time `json:"auth_time"`
	AMR                 []string  `json:"amr"`
	ACR                 string    `json:"acr"`
	// PATID is the personal access token that requested the code, 0 for a
	// browser sign-in. The token endpoint ties the grant's lifetime to it.
	PATID int32 `json:"pat_id,omitempty"`
}

// codeKey is the KV key under which a live authorization code is stored: the
// digest of the code (kv.TokenKey), never the code itself.
func codeKey(code string) string { return kv.TokenKey("oidc:code:", code) }

// usedKey is the KV key under which the replay marker (codeUse) is recorded
// once the code is consumed.
func usedKey(code string) string { return kv.TokenKey("oidc:code:used:", code) }

// codeUse is what a consumed code leaves behind so that a replay can revoke
// what the code was exchanged for: the access token's jti (written as soon as
// the code is consumed, before the token is minted) and, once issued, the
// refresh family.
type codeUse struct {
	JTI string `json:"jti"`
	// Exp is the access token's expiry (unix seconds); its revoked_jti row
	// lives as long as the token would.
	Exp      int64  `json:"exp"`
	FamilyID string `json:"family,omitempty"`
}

// mintCode generates a fresh single-use authorization code, JSON-encodes the
// authCode state, and stores it under codeKey with the given ttl (the caller
// passes the effective p.authCodeTTL()). The code is 32 bytes of cryptographic
// randomness, base64url-encoded without padding so it is URL-safe.
func mintCode(ctx context.Context, store kv.Store, ac authCode, ttl time.Duration) (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("oidc: generate authorization code: %w", err)
	}
	code := base64.RawURLEncoding.EncodeToString(buf[:])

	payload, err := json.Marshal(ac)
	if err != nil {
		return "", fmt.Errorf("oidc: marshal authorization code: %w", err)
	}
	if err := store.SetEx(ctx, codeKey(code), string(payload), ttl); err != nil {
		return "", err
	}
	return code, nil
}

// consumeCode atomically retrieves and removes an authorization code,
// returning the decoded authCode. The atomic Pop enforces single-use: a
// second consume of the same code misses and returns errCodeNotFound. A
// malformed stored payload is returned as a wrapped error, distinct from a
// not-found miss, since it signals data corruption rather than reuse.
func consumeCode(ctx context.Context, store kv.Store, code string) (*authCode, error) {
	val, err := store.Pop(ctx, codeKey(code))
	if err != nil {
		if errors.Is(err, kv.ErrKeyNotFound) {
			return nil, errCodeNotFound
		}
		return nil, err
	}
	var ac authCode
	if err := json.Unmarshal([]byte(val), &ac); err != nil {
		return nil, fmt.Errorf("oidc: unmarshal authorization code: %w", err)
	}
	return &ac, nil
}

// markCodeUsed records the replay marker for a consumed code. The marker
// outlives the code (codeTTL + usedMarkerGrace) to catch replays arriving just
// after the code expires; codeTTL is the same effective TTL the code was
// minted with.
func markCodeUsed(ctx context.Context, store kv.Store, code string, use codeUse, codeTTL time.Duration) error {
	payload, err := json.Marshal(use)
	if err != nil {
		return err
	}
	return store.SetEx(ctx, usedKey(code), string(payload), codeTTL+usedMarkerGrace)
}

// codeUseOf reports whether a code has already been consumed and, if so, what
// it was exchanged for. ok is false when no marker exists.
func codeUseOf(ctx context.Context, store kv.Store, code string) (codeUse, bool) {
	val, err := store.Get(ctx, usedKey(code))
	if err != nil {
		return codeUse{}, false
	}
	var use codeUse
	if json.Unmarshal([]byte(val), &use) != nil {
		return codeUse{}, false
	}
	return use, true
}
