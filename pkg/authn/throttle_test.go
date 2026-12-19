package authn_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/authn/authntest"
)

// recordingAudit captures audit emissions for assertion.
type recordingAudit struct {
	mu      sync.Mutex
	records []audit.Record
}

func (r *recordingAudit) Record(_ context.Context, rec audit.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, rec)
	return nil
}

func (r *recordingAudit) snapshot() []audit.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]audit.Record(nil), r.records...)
}

// clock is a movable time shared by the throttle and the store, standing in
// for Postgres now().
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var ladder = []time.Duration{0, 0, time.Second, time.Minute}

func newThrottle(t *testing.T, w audit.Writer) (*authn.Throttle, *authntest.ThrottleStore, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	store := authntest.NewThrottleStore()
	store.SetClock(c.now)
	th := authn.NewThrottle(store, ladder, w)
	authn.SetThrottleClockForTest(th, c.now)
	return th, store, c
}

func lockedFor(t *testing.T, err error) time.Duration {
	t.Helper()
	ae := authn.AsAuthError(err)
	if ae == nil || ae.Code != "factor_locked" {
		t.Fatalf("err = %v, want factor_locked", err)
	}
	return ae.RetryAfter
}

// failures charges n attempts and reports each as failed.
func failures(t *testing.T, th *authn.Throttle, ctx context.Context, n int) {
	t.Helper()
	for i := range n {
		a, err := th.Begin(ctx, 1, "password")
		if err != nil {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
		a.Failed(ctx)
	}
}

// TestThrottle_FollowsTheSchedule: two free attempts, then each failure locks
// the next attempt for the schedule's step; a locked bucket refuses before
// any credential is checked and says how long to wait.
func TestThrottle_FollowsTheSchedule(t *testing.T) {
	th, _, c := newThrottle(t, nil)
	ctx := context.Background()
	failures(t, th, ctx, 3)
	if wait := lockedFor(t, func() error { _, err := th.Begin(ctx, 1, "password"); return err }()); wait != time.Second {
		t.Fatalf("wait after 3 failures = %v, want 1s", wait)
	}
	c.advance(time.Second)
	failures(t, th, ctx, 1)
	c.advance(59 * time.Second)
	if _, err := th.Begin(ctx, 1, "password"); err == nil {
		t.Fatal("4th failure's minute lock did not hold")
	}
	c.advance(time.Second)
	a, err := th.Begin(ctx, 1, "password")
	if err != nil {
		t.Fatalf("after the lock: %v", err)
	}
	a.Succeeded(ctx)
	failures(t, th, ctx, 2) // a success starts the count over
}

// TestThrottle_ConcurrentBurstGetsOnlyTheFreeAttempts: a burst arriving at
// once is charged one by one, so only the schedule's free attempts plus the
// one that sets the first lock reach the credential check (PHB-201).
func TestThrottle_ConcurrentBurstGetsOnlyTheFreeAttempts(t *testing.T) {
	th, _, _ := newThrottle(t, nil)
	ctx := context.Background()
	var checked atomic.Int32
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := th.Begin(ctx, 1, "totp")
			if err != nil {
				return
			}
			checked.Add(1)
			a.Failed(ctx)
		}()
	}
	wg.Wait()
	if got := checked.Load(); got != 3 {
		t.Fatalf("credential checks in the burst = %d, want 3", got)
	}
}

// TestThrottle_NotCheckedGivesTheChargeBack: an attempt whose credential was
// never checked does not count toward the schedule.
func TestThrottle_NotCheckedGivesTheChargeBack(t *testing.T) {
	th, store, _ := newThrottle(t, nil)
	ctx := context.Background()
	for range 5 {
		a, err := th.Begin(ctx, 1, "password")
		if err != nil {
			t.Fatal(err)
		}
		a.NotChecked(ctx)
	}
	if row, _ := store.Row(1, "password"); row.FailedAttempts != 0 {
		t.Fatalf("count after unchecked attempts = %d, want 0", row.FailedAttempts)
	}
}

// TestThrottle_QuietPeriodStartsOver: a count that saw no attempt for the
// quiet period starts over at the free attempts.
func TestThrottle_QuietPeriodStartsOver(t *testing.T) {
	th, store, c := newThrottle(t, nil)
	th.WithQuietPeriod(time.Hour)
	ctx := context.Background()
	failures(t, th, ctx, 3)
	c.advance(time.Hour + time.Second)
	failures(t, th, ctx, 1)
	if row, _ := store.Row(1, "password"); row.FailedAttempts != 1 || row.LockedUntil.Valid {
		t.Fatalf("after the quiet period: %+v, want a fresh count of 1", row)
	}
}

// TestThrottle_SignedInBrowserKeepsItsOwnCount: failures from browsers that
// never signed in to the account lock only them; a browser the account signed
// in on still gets its attempts, and its own failures lock only itself
// (PHB-245).
func TestThrottle_SignedInBrowserKeepsItsOwnCount(t *testing.T) {
	th, store, _ := newThrottle(t, nil)
	store.Trust(1, "owner-browser")
	stranger := authn.WithBrowserKey(context.Background(), "stranger-browser")
	owner := authn.WithBrowserKey(context.Background(), "owner-browser")

	failures(t, th, stranger, 3)
	if _, err := th.Begin(context.Background(), 1, "password"); err == nil {
		t.Fatal("a browser without the cookie escaped the shared lock")
	}
	a, err := th.Begin(owner, 1, "password")
	if err != nil {
		t.Fatalf("the owner's browser is locked out by others' failures: %v", err)
	}
	a.Succeeded(owner)
	if _, ok := store.Row(1, "password"); !ok {
		t.Fatal("the owner's success cleared the shared count")
	}

	failures(t, th, owner, 3)
	if _, err := th.Begin(owner, 1, "password"); err == nil {
		t.Fatal("the owner's browser has no limit of its own")
	}
	if _, ok := store.BucketRow(1, "password", "owner-browser"); !ok {
		t.Fatal("the owner's failures were not counted on its own bucket")
	}
}

// TestThrottle_FailedRecordsTheLock: the failure that leaves the bucket locked
// records factor_locked once; failures inside the free attempts record none.
func TestThrottle_FailedRecordsTheLock(t *testing.T) {
	rec := &recordingAudit{}
	th, _, c := newThrottle(t, rec)
	ctx := context.Background()
	failures(t, th, ctx, 2)
	if n := len(rec.snapshot()); n != 0 {
		t.Fatalf("events inside the free attempts = %d", n)
	}
	failures(t, th, ctx, 1)
	c.advance(time.Second)
	failures(t, th, ctx, 1)
	got := rec.snapshot()
	if len(got) != 2 || got[0].Event != audit.EventFactorLocked || got[0].Factor != audit.FactorPassword {
		t.Fatalf("events = %+v, want two factor_locked", got)
	}
	if got[0].Detail["failed_attempts"] != int32(3) || got[0].Detail["trusted_browser"] != false {
		t.Fatalf("detail = %+v", got[0].Detail)
	}
}

// TestThrottle_NotCheckedLeavesNoLockBehind: an unchecked attempt that would
// have set a lock (a correct credential refused for another reason, or no
// hash slot) leaves the bucket as it was, so the owner is not locked out by
// it.
func TestThrottle_NotCheckedLeavesNoLockBehind(t *testing.T) {
	th, store, _ := newThrottle(t, nil)
	ctx := context.Background()
	failures(t, th, ctx, 2)
	a, err := th.Begin(ctx, 1, "password")
	if err != nil {
		t.Fatal(err)
	}
	if row, _ := store.Row(1, "password"); !row.LockedUntil.Valid {
		t.Fatal("the third charge set no lock; the test needs one")
	}
	a.NotChecked(ctx)
	row, _ := store.Row(1, "password")
	if row.FailedAttempts != 2 || row.LockedUntil.Valid {
		t.Fatalf("after giving the charge back: %+v, want 2 attempts and no lock", row)
	}
	if _, err := th.Begin(ctx, 1, "password"); err != nil {
		t.Fatalf("locked by an unchecked attempt: %v", err)
	}
}
