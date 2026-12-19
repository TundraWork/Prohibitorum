// Package authn — throttle.go
//
// Persistent exponential-backoff lockout around the auth_throttle table, for
// the password, TOTP and recovery-code checks (sign-in and sudo step-up). All
// schedule decisions live in configx; this file walks the schedule and
// persists state.
//
// Semantics:
//
//   - Begin charges one attempt BEFORE the credential is checked, in a single
//     statement (ReserveAuthAttempt) that refuses while the bucket is locked.
//     Concurrent attempts serialize on the row, so a burst gets no more
//     credential checks than the schedule allows (PHB-201). The caller then
//     reports the outcome on the returned Attempt: Succeeded deletes the row,
//     Failed leaves the charge in place, NotChecked gives it back when the
//     credential was never checked (no hash slot, or the request ended).
//   - Counts live per (account, factor, bucket). A browser that has signed in
//     to the account (trusted_browser, keyed by the browser cookie's digest
//     in the request context) has its own bucket; every other browser shares
//     the shared (empty-named) bucket. Failures from elsewhere therefore cannot lock the owner
//     out of a browser they already use, while the shared bucket keeps its
//     strict limit on everyone else (PHB-245).
//   - A bucket whose last attempt is older than the quiet period starts over.
package authn

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/db"
)

// ThrottleQueries is the locally-declared subset of db.Querier the throttle
// needs. Tests supply authntest.ThrottleStore.
type ThrottleQueries interface {
	GetAuthThrottle(ctx context.Context, arg db.GetAuthThrottleParams) (db.AuthThrottle, error)
	ReserveAuthAttempt(ctx context.Context, arg db.ReserveAuthAttemptParams) (db.ReserveAuthAttemptRow, error)
	ReleaseAuthAttempt(ctx context.Context, arg db.ReleaseAuthAttemptParams) error
	ResetAuthThrottle(ctx context.Context, arg db.ResetAuthThrottleParams) error
	IsTrustedBrowser(ctx context.Context, arg db.IsTrustedBrowserParams) (bool, error)
}

// DefaultThrottleQuietPeriod is how long a bucket must see no attempt before
// its count starts over, when the config leaves it unset.
const DefaultThrottleQuietPeriod = 24 * time.Hour

// TrustedBrowserMaxAge is how long a browser stays trusted for an account
// after it last signed in to it; it is also the browser cookie's lifetime.
const TrustedBrowserMaxAge = 400 * 24 * time.Hour

// Throttle drives the per-(account, factor, bucket) lockout state machine.
type Throttle struct {
	q             ThrottleQueries
	schedule      []time.Duration
	scheduleMicro []int64
	quiet         time.Duration
	audit         audit.Writer
	now           func() time.Time
}

// NewThrottle constructs a Throttle with the supplied schedule. The schedule
// is indexed by (attempts - 1) and clamps to its last entry; an empty
// schedule falls back to a tiny conservative ladder so a misconfigured
// deployment still gets some back-off.
//
// The audit.Writer records EventFactorLocked when a failed attempt leaves its
// bucket locked. A nil writer is tolerated for tests and pure-helper use.
func NewThrottle(q ThrottleQueries, schedule []time.Duration, w audit.Writer) *Throttle {
	if len(schedule) == 0 {
		schedule = []time.Duration{0, 0, time.Second, 5 * time.Second, 15 * time.Minute}
	}
	micros := make([]int64, len(schedule))
	for i, d := range schedule {
		if d < 0 {
			d = 0
		}
		micros[i] = int64(d / time.Microsecond)
	}
	return &Throttle{q: q, schedule: schedule, scheduleMicro: micros, quiet: DefaultThrottleQuietPeriod, audit: w, now: time.Now}
}

// WithQuietPeriod sets how long a bucket must see no attempt before its count
// starts over; d <= 0 keeps DefaultThrottleQuietPeriod.
func (t *Throttle) WithQuietPeriod(d time.Duration) *Throttle {
	if d > 0 {
		t.quiet = d
	}
	return t
}

type browserKeyCtxKey struct{}

// WithBrowserKey records the digest of the request's browser cookie, which
// selects the throttle bucket of an account that browser has signed in to.
func WithBrowserKey(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, browserKeyCtxKey{}, key)
}

// BrowserKeyFromContext returns the digest WithBrowserKey recorded, or "".
func BrowserKeyFromContext(ctx context.Context) string {
	key, _ := ctx.Value(browserKeyCtxKey{}).(string)
	return key
}

// bucket names the count this request's attempts for accountID belong to:
// the browser's own when it has signed in to the account, the shared one
// otherwise. A failed lookup falls back to the shared bucket, the strict one.
func (t *Throttle) bucket(ctx context.Context, accountID int32) string {
	key := BrowserKeyFromContext(ctx)
	if key == "" {
		return ""
	}
	trusted, err := t.q.IsTrustedBrowser(ctx, db.IsTrustedBrowserParams{
		AccountID:    accountID,
		BrowserHash:  key,
		MaxAgeMicros: int64(TrustedBrowserMaxAge / time.Microsecond),
	})
	if err != nil || !trusted {
		return ""
	}
	return key
}

// Attempt is one credential check charged against a bucket. Report its
// outcome with exactly one of Succeeded, Failed or NotChecked; an Attempt
// left unreported counts as failed.
type Attempt struct {
	t           *Throttle
	accountID   int32
	factor      string
	bucket      string
	count       int32
	lockedUntil time.Time
}

// Begin charges one attempt at factor for accountID. It returns
// ErrFactorLocked (with the remaining wait) when the request's bucket is
// locked, and then no credential may be checked.
func (t *Throttle) Begin(ctx context.Context, accountID int32, factor string) (*Attempt, error) {
	bucket := t.bucket(ctx, accountID)
	row, err := t.q.ReserveAuthAttempt(ctx, db.ReserveAuthAttemptParams{
		AccountID:      accountID,
		Factor:         factor,
		Bucket:         bucket,
		ScheduleMicros: t.scheduleMicro,
		QuietMicros:    int64(t.quiet / time.Microsecond),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		retry := t.retryAfter(ctx, accountID, factor, bucket)
		return nil, ErrFactorLocked(retry)
	}
	if err != nil {
		return nil, err
	}
	a := &Attempt{t: t, accountID: accountID, factor: factor, bucket: bucket, count: row.FailedAttempts}
	if row.LockedUntil.Valid {
		a.lockedUntil = row.LockedUntil.Time
	}
	return a, nil
}

// retryAfter reads the remaining lock of a bucket Begin found locked. The
// row can change in between; a vanished or expired lock still answers one
// second so the caller never sees a zero wait with a lock error.
func (t *Throttle) retryAfter(ctx context.Context, accountID int32, factor, bucket string) time.Duration {
	row, err := t.q.GetAuthThrottle(ctx, db.GetAuthThrottleParams{AccountID: accountID, Factor: factor, Bucket: bucket})
	if err == nil && row.LockedUntil.Valid {
		if d := row.LockedUntil.Time.Sub(t.now()); d > time.Second {
			return d
		}
	}
	return time.Second
}

// Succeeded clears the bucket: the credential was right.
func (a *Attempt) Succeeded(ctx context.Context) {
	// Settled even if the request has ended: the credential was right.
	_ = a.t.q.ResetAuthThrottle(context.WithoutCancel(ctx), db.ResetAuthThrottleParams{AccountID: a.accountID, Factor: a.factor, Bucket: a.bucket})
}

// Failed keeps the charge. When it leaves the bucket locked it records
// EventFactorLocked: Begin only charges an unlocked bucket, so every such
// failure is a transition from unlocked to locked.
func (a *Attempt) Failed(ctx context.Context) {
	if !a.lockedUntil.After(a.t.now()) {
		return
	}
	accountID := a.accountID
	trusted := a.bucket != ""
	audit.RecordOrLog(ctx, a.t.audit, audit.Record{
		AccountID: &accountID,
		Factor:    audit.Factor(a.factor),
		Event:     audit.EventFactorLocked,
		Detail: map[string]any{
			"failed_attempts": a.count,
			"until":           a.lockedUntil,
			"trusted_browser": trusted,
		},
	})
}

// NotChecked gives the charge back: the credential was never checked, or a
// later step failed after a right one. When no other attempt was charged
// since, the bucket returns to exactly how it was, lock included; otherwise
// only the count is given back and the later charge's lock stands.
func (a *Attempt) NotChecked(ctx context.Context) {
	_ = a.t.q.ReleaseAuthAttempt(context.WithoutCancel(ctx), db.ReleaseAuthAttemptParams{
		AccountID: a.accountID,
		Factor:    a.factor,
		Bucket:    a.bucket,
		Charged:   a.count,
	})
}
