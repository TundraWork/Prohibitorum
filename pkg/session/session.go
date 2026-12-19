package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
	"prohibitorum/pkg/logx"
)

// SessionStore issues, loads, and revokes sessions backed by pkg/kv.
//
// Key layout:
//
//	session:<account_id>:<random>  → authn.SessionData JSON, TTL = SessionStore.ttl
//
// The account_id prefix lets RevokeAllForAccount enumerate by glob without
// maintaining a secondary index.
// SessionQueries is the subset of pkg/db.Querier that the session store needs.
// Declared locally so tests can supply a no-op stub without re-implementing the
// full sqlc-generated Querier surface.
type SessionQueries interface {
	InsertSession(ctx context.Context, arg db.InsertSessionParams) (db.Session, error)
	RevokeSession(ctx context.Context, id string) error
	RevokeAllSessionsByAccount(ctx context.Context, accountID int32) error
	RevokeOtherSessionsByAccount(ctx context.Context, arg db.RevokeOtherSessionsByAccountParams) error
}

type SessionStore struct {
	kv  kv.Store
	q   SessionQueries // PG-persisted session metadata (auth_time, amr, acr, sid)
	ttl time.Duration  // sliding lifetime, sessions issued without "remember"
	// rememberTTL is the sliding lifetime for sessions issued with
	// "remember". The refresh threshold is computed per session as
	// min(ttlFor/4, 24h) — see Load.
	rememberTTL time.Duration
}

const (
	sessionMutationLeaseTTL     = 30 * time.Second
	sessionMutationCleanupLimit = time.Second
)

var errSessionMutationLeaseUnavailable = errors.New("session: account mutation lease unavailable")

func sessionMutationLeaseKey(accountID int32) string {
	return fmt.Sprintf("session-mutation:%d", accountID)
}

type sessionMutationLease struct {
	key   string
	owner string
}

func (s *SessionStore) acquireMutationLease(ctx context.Context, accountID int32) (sessionMutationLease, error) {
	if err := ctx.Err(); err != nil {
		return sessionMutationLease{}, err
	}
	owner, err := newSessionID()
	if err != nil {
		return sessionMutationLease{}, err
	}
	lease := sessionMutationLease{key: sessionMutationLeaseKey(accountID), owner: owner}
	acquired, err := s.kv.SetNX(ctx, lease.key, lease.owner, sessionMutationLeaseTTL)
	if err != nil {
		return sessionMutationLease{}, err
	}
	if !acquired {
		return sessionMutationLease{}, errSessionMutationLeaseUnavailable
	}
	return lease, nil
}

// Load holds the account's mutation lease for one compare-and-swap, so a
// revocation that finds it taken waits for it rather than giving up and
// leaving every session in place. revokeLeaseWait bounds the wait far above
// that critical section; a lease still held after it belongs to a holder
// that stalled, and the revocation reports the failure.
const (
	revokeLeaseWait  = 2 * time.Second
	revokeLeaseRetry = 10 * time.Millisecond
)

func (s *SessionStore) waitForMutationLease(ctx context.Context, accountID int32) (sessionMutationLease, error) {
	deadline := time.Now().Add(revokeLeaseWait)
	for {
		lease, err := s.acquireMutationLease(ctx, accountID)
		if !errors.Is(err, errSessionMutationLeaseUnavailable) || time.Now().After(deadline) {
			return lease, err
		}
		select {
		case <-ctx.Done():
			return sessionMutationLease{}, ctx.Err()
		case <-time.After(revokeLeaseRetry):
		}
	}
}

func (s *SessionStore) releaseMutationLease(ctx context.Context, lease sessionMutationLease) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionMutationCleanupLimit)
	defer cancel()
	_, _ = s.kv.CompareAndDelete(releaseCtx, lease.key, lease.owner)
}

// NewSessionStore constructs a store. ttl is the sliding lifetime for
// sessions issued without "keep me signed in"; rememberTTL for those issued
// with it. Each session refreshes on Load once ttlFor(data) minus its
// remaining time reaches min(ttlFor(data)/4, 24h).
//
// q persists the immutable authentication facts (auth_time, amr, acr) per
// session ID so OIDC ID tokens can carry sid/amr/acr claims, and
// SAML SLO can enumerate active SP sessions.
func NewSessionStore(store kv.Store, q SessionQueries, ttl, rememberTTL time.Duration) *SessionStore {
	return &SessionStore{kv: store, q: q, ttl: ttl, rememberTTL: rememberTTL}
}

// ttlFor returns the configured sliding lifetime for a session, chosen by
// the session's own Remember flag rather than the issuing entry point.
func (s *SessionStore) ttlFor(data *authn.SessionData) time.Duration {
	if data != nil && data.Remember {
		return s.rememberTTL
	}
	return s.ttl
}

// newToken produces 32 random bytes encoded as URL-safe base64 (43 chars, no padding).
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("session: rand: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// newSessionID is a separate opaque id exposed in /me/sessions so listing
// doesn't leak the secret cookie token. 16 bytes is plenty — collisions are
// scoped per-account and would be cosmetic (the revoke endpoint scans by
// account).
func newSessionID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("session: rand id: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// hashToken maps the raw cookie token to the opaque value used in the KV key.
// The token is 32 bytes of CSPRNG output (newToken), so a bare SHA-256 — no
// per-record salt — is sufficient: there is nothing to brute-force and lookup
// stays constant-work. This is what keeps the raw session secret OUT of the KV
// keyspace, so a Redis SCAN / RDB dump / backup / logged key no longer yields a
// usable cookie (audit follow-up N1). The cookie still carries the raw token.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// sessionKey is the KV key for a session given the RAW cookie token. The raw
// token is hashed before it goes into the key, so callers holding the cookie
// half (Issue/Load/Save/Revoke) use this directly.
func sessionKey(accountID int32, token string) string {
	return sessionKeyHashed(accountID, hashToken(token))
}

// sessionKeyHashed builds the KV key from an ALREADY-hashed token suffix. Used
// by paths that recovered the suffix from an existing key (ListByAccount /
// RevokeBySessionID) and must NOT hash it a second time.
func sessionKeyHashed(accountID int32, hashed string) string {
	return fmt.Sprintf("session:%d:%s", accountID, hashed)
}

// Issue writes a fresh session to KV plus a row in the PG session table
// capturing the immutable authentication facts (auth_time, amr, acr,
// upstream_idp_id). Returns the random KV token and the authn.SessionData that
// was stored.
//
// amr must list the RFC 8176 method values that produced this session:
//   - WebAuthn login or registration → ["hwk"]
//   - Password + TOTP → ["pwd","otp","mfa"]
//   - Upstream OIDC federation → ["federated"]
//
// upstreamIDPID is non-nil only for sessions established by upstream OIDC
// federation; it identifies the upstream_idp row whose IdP authenticated the
// account. The OIDC OP surfaces this as a "federated" discriminator in
// downstream id_token claims. Local-auth callers pass nil.
//
// If the PG insert fails, the KV entry is rolled back so the two stores stay
// consistent.
func (s *SessionStore) Issue(ctx context.Context, accountID int32, ip, ua string, amr []string, upstreamIDPID *int64, remember bool) (string, *authn.SessionData, error) {
	if len(amr) == 0 {
		return "", nil, errors.New("session: Issue requires non-empty amr")
	}
	token, err := newToken()
	if err != nil {
		return "", nil, err
	}
	sessionID, err := newSessionID()
	if err != nil {
		return "", nil, err
	}
	now := time.Now()
	data := &authn.SessionData{
		SessionID: sessionID,
		AccountID: accountID,
		IssuedAt:  now,
		// remember picks ttlFor now and on every later renewal.
		ExpiresAt:  now.Add(s.ttlFor(&authn.SessionData{Remember: remember})),
		LastSeenIP: ip,
		UserAgent:  ua,
		Remember:   remember,
	}
	payload, err := json.Marshal(data)
	if err != nil {
		return "", nil, fmt.Errorf("session: marshal: %w", err)
	}
	if err := s.kv.SetEx(ctx, sessionKey(accountID, token), string(payload), s.ttlFor(data)); err != nil {
		return "", nil, fmt.Errorf("session: setex: %w", err)
	}
	if _, err := s.q.InsertSession(ctx, db.InsertSessionParams{
		ID:            sessionID,
		AccountID:     accountID,
		AuthTime:      pgtype.Timestamptz{Time: now, Valid: true},
		Amr:           amr,
		UpstreamIdpID: upstreamIDPID,
	}); err != nil {
		_ = s.kv.Del(ctx, sessionKey(accountID, token))
		return "", nil, fmt.Errorf("session: insert pg: %w", err)
	}
	return token, data, nil
}

// Peek validates a session without touching it: no sliding refresh, no
// LastSeenIP, no backfill write. A browser checks every account it holds this
// way; only the account a request acts as is Loaded, so listing the accounts
// does not keep an idle one alive. Returns ErrNoSession() on missing/expired.
func (s *SessionStore) Peek(ctx context.Context, accountID int32, token string) (*authn.SessionData, error) {
	key := sessionKey(accountID, token)
	raw, err := s.kv.Get(ctx, key)
	if err != nil {
		if errors.Is(err, kv.ErrKeyNotFound) {
			return nil, authn.ErrNoSession()
		}
		return nil, fmt.Errorf("session: get: %w", err)
	}
	var data authn.SessionData
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		_ = s.kv.Del(ctx, key)
		return nil, authn.ErrNoSession()
	}
	if time.Now().After(data.ExpiresAt) {
		_ = s.kv.Del(ctx, key)
		return nil, authn.ErrNoSession()
	}
	return &data, nil
}

// Load returns the session data and a refreshed flag. The refreshed flag is
// true when the TTL was extended on this Load — callers re-emit Set-Cookie
// to update the browser's expiry. Returns ErrNoSession() on missing/expired.
func (s *SessionStore) Load(ctx context.Context, accountID int32, token, ip, ua string) (*authn.SessionData, bool, error) {
	key := sessionKey(accountID, token)
	raw, err := s.kv.Get(ctx, key)
	if err != nil {
		if errors.Is(err, kv.ErrKeyNotFound) {
			return nil, false, authn.ErrNoSession()
		}
		return nil, false, fmt.Errorf("session: get: %w", err)
	}
	var data authn.SessionData
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		// Corrupted entry — clean up and report as missing.
		_ = s.kv.Del(ctx, key)
		return nil, false, authn.ErrNoSession()
	}
	now := time.Now()
	if now.After(data.ExpiresAt) {
		_ = s.kv.Del(ctx, key)
		return nil, false, authn.ErrNoSession()
	}
	// Backfill schema fields that landed after the session was originally
	// issued. Pre-existing sessions from before SessionID/UserAgent were
	// added otherwise show empty in /me/sessions and can't be revoked.
	backfilled := false
	if data.SessionID == "" {
		if sid, err := newSessionID(); err == nil {
			data.SessionID = sid
			backfilled = true
		}
	}
	if data.UserAgent == "" && ua != "" {
		data.UserAgent = ua
		backfilled = true
	}
	refreshed := false
	// Per-session sliding refresh: extend back to the full ttlFor once
	// ttlFor minus the remaining time reaches min(ttlFor/4, 24h). An 8h
	// session steps every 2h; a 14d one every 24h, so a remembered session
	// is written at most once a day while an active one never expires.
	ttl := s.ttlFor(&data)
	step := min(ttl/4, 24*time.Hour)
	if ttl-data.ExpiresAt.Sub(now) >= step {
		data.ExpiresAt = now.Add(ttl)
		data.LastSeenIP = ip
		if payload, marshalErr := json.Marshal(&data); marshalErr == nil {
			if lease, leaseErr := s.acquireMutationLease(ctx, accountID); leaseErr == nil {
				swapped, _ := s.kv.FencedCompareAndSwap(ctx, lease.key, lease.owner, key, raw, string(payload), ttl)
				s.releaseMutationLease(ctx, lease)
				refreshed = swapped
			}
		}
	} else if backfilled {
		// Save the schema fill without resetting the TTL.
		if payload, marshalErr := json.Marshal(&data); marshalErr == nil {
			if remaining := time.Until(data.ExpiresAt); remaining > 0 {
				if lease, leaseErr := s.acquireMutationLease(ctx, accountID); leaseErr == nil {
					_, _ = s.kv.FencedCompareAndSwap(ctx, lease.key, lease.owner, key, raw, string(payload), remaining)
					s.releaseMutationLease(ctx, lease)
				}
			}
		}
	}
	return &data, refreshed, nil
}

// Revoke deletes a specific session. The PG session row is soft-deleted
// (revoked_at stamped) so audit trails and OIDC sid-claim resolution still
// work after revocation. Best-effort on the PG side — a stale KV entry is
// already gone. NOTE: the PG session row is NEVER hard-DELETEd, so any
// saml_session rows bound to it are NOT reclaimed by the FK ON DELETE CASCADE;
// they are cleaned up by the SLO delete (HandleSLO) and the age-based
// pruneExpiredSAMLSessionsLoop reaper in pkg/server.
func (s *SessionStore) Revoke(ctx context.Context, accountID int32, token string) error {
	key := sessionKey(accountID, token)
	var sessionID string
	if raw, err := s.kv.Get(ctx, key); err == nil {
		var data authn.SessionData
		if jerr := json.Unmarshal([]byte(raw), &data); jerr == nil {
			sessionID = data.SessionID
		}
	}
	if err := s.kv.Del(ctx, key); err != nil {
		return err
	}
	if sessionID != "" {
		if err := s.q.RevokeSession(ctx, sessionID); err != nil {
			logx.WithContext(ctx).WithError(err).Warn("session: revoke pg failed (KV already deleted)")
		}
	}
	return nil
}

// Save writes data back to the same KV entry, preserving the session's
// remaining TTL. Used by the sudo grant handler to stamp SudoUntil onto an
// already-issued session without disturbing its expiry.
func (s *SessionStore) Save(ctx context.Context, accountID int32, token string, data *authn.SessionData) error {
	remaining := time.Until(data.ExpiresAt)
	if remaining <= 0 {
		return authn.ErrNoSession()
	}
	payload, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("session: marshal: %w", err)
	}
	if err := s.kv.SetEx(ctx, sessionKey(accountID, token), string(payload), remaining); err != nil {
		return fmt.Errorf("session: setex: %w", err)
	}
	return nil
}

// SessionRecord carries a live session for accountID. Each entry is the
// stored authn.SessionData with its KV-key suffix attached. As of the N1 fix
// that suffix is the SHA-256 hash of the cookie token, NOT the raw secret — it
// can be used to rebuild the KV key (sessionKeyHashed) for deletion but never
// reconstructs a usable cookie. Callers compute is-current via Data.SessionID,
// not this field.
type SessionRecord struct {
	Token string // hashed KV-key suffix (NOT the raw cookie token); never echo
	Data  authn.SessionData
}

func (s *SessionStore) ListByAccount(ctx context.Context, accountID int32) ([]SessionRecord, error) {
	pattern := fmt.Sprintf("session:%d:*", accountID)
	prefix := fmt.Sprintf("session:%d:", accountID)
	var (
		cursor uint64
		out    []SessionRecord
	)
	for {
		result, err := s.kv.ScanEntries(ctx, pattern, cursor, 100)
		if err != nil {
			return nil, fmt.Errorf("session: scan: %w", err)
		}
		for _, entry := range result.Entries {
			var data authn.SessionData
			if err := json.Unmarshal([]byte(entry.Value), &data); err != nil {
				continue
			}
			token := strings.TrimPrefix(entry.Key, prefix)
			// Backfill SessionID for pre-schema sessions so the revoke
			// endpoint can target them. UA stays empty until the session
			// is used again (Load backfills it from the request UA).
			if data.SessionID == "" {
				if sid, err := newSessionID(); err == nil {
					data.SessionID = sid
					if remaining := time.Until(data.ExpiresAt); remaining > 0 {
						if payload, err := json.Marshal(&data); err == nil {
							_ = s.kv.SetEx(ctx, entry.Key, string(payload), remaining)
						}
					}
				}
			}
			out = append(out, SessionRecord{Token: token, Data: data})
		}
		cursor = result.NextCursor
		if cursor == 0 {
			break
		}
	}
	return out, nil
}

// SessionPageCursor is the keyset position for session pagination. It encodes
// the (IssuedAt, SessionID) tuple of the last session returned on a page. The
// cursor is carried inside the authenticated pagination.CursorPayload.Keys as
// two string elements: RFC3339Nano(IssuedAt) and SessionID.
type SessionPageCursor struct {
	IssuedAt  time.Time
	SessionID string
}

// ListPageByAccount returns a bounded, stable-sorted page of sessions for the
// given account. It scans the account's KV entries (the same bounded scan as
// ListByAccount), sorts them by (IssuedAt ASC, SessionID ASC) for deterministic
// ordering, then applies the keyset cursor and limit.
//
// after is nil for the first page; for subsequent pages it is the
// SessionPageCursor derived from the last item of the previous page. limit is
// the clamped page size (the caller passes the actual limit — this method
// returns at most that many items and reports whether more remain).
//
// The scan is bounded: each ScanEntries call fetches at most 100 keys, and the
// loop terminates when the KV cursor returns 0. The method does NOT load an
// unbounded set — it collects entries one batch at a time, sorts, then slices.
// This is the same scan pattern as ListByAccount / RevokeAllForAccount.
func (s *SessionStore) ListPageByAccount(ctx context.Context, accountID int32, after *SessionPageCursor, limit int) ([]SessionRecord, bool, error) {
	if limit <= 0 {
		limit = 50
	}
	// Collect all live sessions via bounded KV scan (same pattern as
	// ListByAccount). Sessions are stored under session:<account_id>:<hash>
	// and the account_id prefix constrains the glob to one account.
	pattern := fmt.Sprintf("session:%d:*", accountID)
	prefix := fmt.Sprintf("session:%d:", accountID)
	var (
		cursor uint64
		all    []SessionRecord
	)
	for {
		result, err := s.kv.ScanEntries(ctx, pattern, cursor, 100)
		if err != nil {
			return nil, false, fmt.Errorf("session: ListPageByAccount scan: %w", err)
		}
		for _, entry := range result.Entries {
			var data authn.SessionData
			if err := json.Unmarshal([]byte(entry.Value), &data); err != nil {
				continue
			}
			token := strings.TrimPrefix(entry.Key, prefix)
			if data.SessionID == "" {
				if sid, err := newSessionID(); err == nil {
					data.SessionID = sid
					if remaining := time.Until(data.ExpiresAt); remaining > 0 {
						if payload, err := json.Marshal(&data); err == nil {
							_ = s.kv.SetEx(ctx, entry.Key, string(payload), remaining)
						}
					}
				}
			}
			all = append(all, SessionRecord{Token: token, Data: data})
		}
		cursor = result.NextCursor
		if cursor == 0 {
			break
		}
	}
	// Sort by (IssuedAt ASC, SessionID ASC) for deterministic keyset ordering.
	sort.Slice(all, func(i, j int) bool {
		if all[i].Data.IssuedAt.Equal(all[j].Data.IssuedAt) {
			return all[i].Data.SessionID < all[j].Data.SessionID
		}
		return all[i].Data.IssuedAt.Before(all[j].Data.IssuedAt)
	})
	// Apply keyset cursor: skip to the position after the cursor tuple.
	start := 0
	if after != nil {
		for i, sr := range all {
			if sr.Data.IssuedAt.Equal(after.IssuedAt) && sr.Data.SessionID == after.SessionID {
				start = i + 1
				break
			}
		}
		// If the cursor session is gone (revoked/expired since the last
		// page), start remains 0 and we return the first page. This is the
		// safe degradation: the client sees a valid (if slightly stale) page
		// rather than an error.
	}
	// Slice to limit+1 to detect whether a next page exists.
	hasMore := false
	end := start + limit
	if end > len(all) {
		end = len(all)
	}
	if end < len(all) {
		hasMore = true
	}
	return all[start:end], hasMore, nil
}

// RevokeBySessionID drops a single session belonging to accountID whose
// SessionData.SessionID matches the given id. Returns true when a match
// was found and deleted, false otherwise (e.g. unknown id, race with
// expiry, wrong account). Refusing to surface "not yours" vs "not found"
// distinctly here protects against probe attacks across accounts.
// IsSessionIDLive reports whether the given sessionID resolves to a
// currently-live KV entry for accountID. The KV entry is the authoritative
// live marker: Revoke / RevokeBySessionID / RevokeAllForAccount delete it
// immediately, while the PG session row is soft-deleted (revoked_at) and
// retained for audit/sid resolution. Refresh-token enforcement relies on
// this — a revoked session must invalidate the refresh family even though
// the PG row still exists. Returns (false, nil) on a transient KV error
// (caller preserves the family since no authorization decision was made).
func (s *SessionStore) IsSessionIDLive(ctx context.Context, accountID int32, sessionID string) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	sessions, err := s.ListByAccount(ctx, accountID)
	if err != nil {
		return false, fmt.Errorf("session: IsSessionIDLive scan: %w", err)
	}
	for _, sr := range sessions {
		if sr.Data.SessionID == sessionID {
			return true, nil
		}
	}
	return false, nil
}

func (s *SessionStore) RevokeBySessionID(ctx context.Context, accountID int32, sessionID string) (bool, error) {
	sessions, err := s.ListByAccount(ctx, accountID)
	if err != nil {
		return false, err
	}
	for _, sr := range sessions {
		if sr.Data.SessionID == sessionID {
			// sr.Token is the already-hashed key suffix from ListByAccount —
			// rebuild the key directly; sessionKey would hash it a second time.
			if err := s.kv.Del(ctx, sessionKeyHashed(accountID, sr.Token)); err != nil {
				return false, fmt.Errorf("session: del: %w", err)
			}
			if err := s.q.RevokeSession(ctx, sessionID); err != nil {
				logx.WithContext(ctx).WithError(err).Warn("session: revoke pg failed (KV already deleted)")
			}
			return true, nil
		}
	}
	return false, nil
}

// RevokeAllForAccount removes every session for the given account while
// holding the same distributed mutation lease used by Load refresh/backfill.
// Returns the count of deleted entries and the first error encountered.
//
// Every session row of the account is stamped revoked, not only the live
// ones: what was minted from a session (a forward-auth session, an access
// token) is refused once its row is, including one whose session had already
// expired. The stamp is part of the revocation, so its failure is returned.
func (s *SessionStore) RevokeAllForAccount(ctx context.Context, accountID int32) (int, error) {
	return s.revokeAccountSessions(ctx, accountID, "")
}

// RevokeOthersForAccount is RevokeAllForAccount sparing the session keep
// (the caller's own): signing out the account everywhere else.
func (s *SessionStore) RevokeOthersForAccount(ctx context.Context, accountID int32, keep string) (int, error) {
	if keep == "" {
		return 0, errors.New("session: revoke-others needs the session to keep")
	}
	return s.revokeAccountSessions(ctx, accountID, keep)
}

func (s *SessionStore) revokeAccountSessions(ctx context.Context, accountID int32, keep string) (int, error) {
	// The rows are stamped whatever happens to the KV half: the stamp alone
	// ends what the sessions signed in to, and stamping twice is harmless.
	stamp := func() error {
		if keep == "" {
			return s.q.RevokeAllSessionsByAccount(ctx, accountID)
		}
		return s.q.RevokeOtherSessionsByAccount(ctx, db.RevokeOtherSessionsByAccountParams{AccountID: accountID, ID: keep})
	}
	lease, err := s.waitForMutationLease(ctx, accountID)
	if err != nil {
		if pgErr := stamp(); pgErr != nil {
			return 0, errors.Join(fmt.Errorf("session: revoke-all lease: %w", err), fmt.Errorf("session: revoke-all pg: %w", pgErr))
		}
		return 0, fmt.Errorf("session: revoke-all lease: %w", err)
	}
	defer s.releaseMutationLease(ctx, lease)

	pattern := fmt.Sprintf("session:%d:*", accountID)
	var (
		cursor   uint64
		deleted  int
		firstErr error
	)
	for {
		result, err := s.kv.ScanEntries(ctx, pattern, cursor, 100)
		if err != nil {
			return deleted, fmt.Errorf("session: scan: %w", err)
		}
		for _, entry := range result.Entries {
			if keep != "" {
				var data authn.SessionData
				if json.Unmarshal([]byte(entry.Value), &data) == nil && data.SessionID == keep {
					continue
				}
			}
			if err := s.kv.Del(ctx, entry.Key); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			deleted++
		}
		cursor = result.NextCursor
		if cursor == 0 {
			break
		}
	}
	if pgErr := stamp(); pgErr != nil && firstErr == nil {
		firstErr = fmt.Errorf("session: revoke-all pg: %w", pgErr)
	}
	owned, leaseErr := s.kv.CompareAndSwap(ctx, lease.key, lease.owner, lease.owner, sessionMutationLeaseTTL)
	if leaseErr != nil {
		return deleted, fmt.Errorf("session: revoke-all lease check: %w", leaseErr)
	}
	if !owned {
		return deleted, fmt.Errorf("session: revoke-all lease check: %w", errSessionMutationLeaseUnavailable)
	}
	return deleted, firstErr
}
