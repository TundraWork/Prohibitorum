// Package authntest holds in-memory stand-ins for the authn query surfaces,
// for tests in other packages.
package authntest

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/db"
)

// ThrottleKey names one auth_throttle row.
type ThrottleKey struct {
	AccountID int32
	Factor    string
	Bucket    string
}

// ThrottleStore models auth_throttle and trusted_browser in memory with the
// semantics of the production SQL: ReserveAuthAttempt is atomic, refuses a
// locked bucket, restarts a bucket idle for the quiet period, and sets the
// lock from the post-increment count.
type ThrottleStore struct {
	mu      sync.Mutex
	now     func() time.Time
	rows    map[ThrottleKey]db.AuthThrottle
	trusted map[ThrottleKey]bool // Factor unused; Bucket = browser hash
}

// NewThrottleStore returns an empty store on the wall clock.
func NewThrottleStore() *ThrottleStore {
	return &ThrottleStore{now: time.Now, rows: map[ThrottleKey]db.AuthThrottle{}, trusted: map[ThrottleKey]bool{}}
}

// SetClock makes the store read time from now (it must agree with the
// throttle's clock in tests that move time).
func (s *ThrottleStore) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

// Row returns the shared-bucket row for (account, factor).
func (s *ThrottleStore) Row(accountID int32, factor string) (db.AuthThrottle, bool) {
	return s.BucketRow(accountID, factor, "")
}

// BucketRow returns the row of one bucket.
func (s *ThrottleStore) BucketRow(accountID int32, factor, bucket string) (db.AuthThrottle, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[ThrottleKey{accountID, factor, bucket}]
	return row, ok
}

// Set stores the shared-bucket row for (account, factor).
func (s *ThrottleStore) Set(accountID int32, factor string, row db.AuthThrottle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row.AccountID, row.Factor, row.Bucket = accountID, factor, ""
	if !row.LastAttemptAt.Valid {
		row.LastAttemptAt = pgtype.Timestamptz{Time: s.now(), Valid: true}
	}
	s.rows[ThrottleKey{accountID, factor, ""}] = row
}

// Trust marks browserHash as having signed in to accountID.
func (s *ThrottleStore) Trust(accountID int32, browserHash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trusted[ThrottleKey{AccountID: accountID, Bucket: browserHash}] = true
}

// Len is the number of stored rows.
func (s *ThrottleStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows)
}

func (s *ThrottleStore) GetAuthThrottle(_ context.Context, arg db.GetAuthThrottleParams) (db.AuthThrottle, error) {
	row, ok := s.BucketRow(arg.AccountID, arg.Factor, arg.Bucket)
	if !ok {
		return db.AuthThrottle{}, pgx.ErrNoRows
	}
	return row, nil
}

func (s *ThrottleStore) ReserveAuthAttempt(_ context.Context, arg db.ReserveAuthAttemptParams) (db.ReserveAuthAttemptRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	key := ThrottleKey{arg.AccountID, arg.Factor, arg.Bucket}
	cur, ok := s.rows[key]
	if ok && cur.LockedUntil.Valid && cur.LockedUntil.Time.After(now) {
		return db.ReserveAuthAttemptRow{}, pgx.ErrNoRows
	}
	quiet := time.Duration(arg.QuietMicros) * time.Microsecond
	if !ok || (cur.LastAttemptAt.Valid && cur.LastAttemptAt.Time.Before(now.Add(-quiet))) {
		cur = db.AuthThrottle{AccountID: arg.AccountID, Factor: arg.Factor, Bucket: arg.Bucket,
			WindowStart: pgtype.Timestamptz{Time: now, Valid: true}}
	}
	cur.FailedAttempts++
	cur.LastAttemptAt = pgtype.Timestamptz{Time: now, Valid: true}
	cur.LockedUntil = pgtype.Timestamptz{}
	if n := len(arg.ScheduleMicros); n > 0 {
		idx := int(cur.FailedAttempts)
		if idx > n {
			idx = n
		}
		if micros := arg.ScheduleMicros[idx-1]; micros > 0 {
			cur.LockedUntil = pgtype.Timestamptz{Time: now.Add(time.Duration(micros) * time.Microsecond), Valid: true}
		}
	}
	s.rows[key] = cur
	return db.ReserveAuthAttemptRow{FailedAttempts: cur.FailedAttempts, LockedUntil: cur.LockedUntil}, nil
}

func (s *ThrottleStore) ReleaseAuthAttempt(_ context.Context, arg db.ReleaseAuthAttemptParams) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := ThrottleKey{arg.AccountID, arg.Factor, arg.Bucket}
	if cur, ok := s.rows[key]; ok {
		if cur.FailedAttempts == arg.Charged {
			cur.LockedUntil = pgtype.Timestamptz{}
		}
		if cur.FailedAttempts > 0 {
			cur.FailedAttempts--
		}
		s.rows[key] = cur
	}
	return nil
}

func (s *ThrottleStore) ResetAuthThrottle(_ context.Context, arg db.ResetAuthThrottleParams) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, ThrottleKey{arg.AccountID, arg.Factor, arg.Bucket})
	return nil
}

func (s *ThrottleStore) DeleteAuthThrottleForAccount(_ context.Context, accountID int32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.rows {
		if key.AccountID == accountID {
			delete(s.rows, key)
		}
	}
	return nil
}

func (s *ThrottleStore) IsTrustedBrowser(_ context.Context, arg db.IsTrustedBrowserParams) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trusted[ThrottleKey{AccountID: arg.AccountID, Bucket: arg.BrowserHash}], nil
}

func (s *ThrottleStore) TouchTrustedBrowser(_ context.Context, arg db.TouchTrustedBrowserParams) error {
	s.Trust(arg.AccountID, arg.BrowserHash)
	return nil
}

func (s *ThrottleStore) PruneTrustedBrowsers(context.Context, db.PruneTrustedBrowsersParams) error {
	return nil
}
