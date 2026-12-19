-- name: GetAuthThrottle :one
SELECT * FROM auth_throttle WHERE account_id = $1 AND factor = $2 AND bucket = $3;

-- name: ReserveAuthAttempt :one
--
-- Charges one attempt to (account, factor, bucket) before the credential is
-- checked, in one statement: it succeeds only while the bucket is not locked,
-- and the count and the lock it sets for the next attempt come from the same
-- row version. Concurrent attempts serialize on the row lock that ON CONFLICT
-- takes, and each sees the lock the one before it set, so a burst gets no more
-- evaluations than the schedule allows (PHB-201). A failed attempt then needs
-- no further write; a successful one deletes the row (ResetAuthThrottle).
--
-- schedule_micros[i] is the lock (in microseconds) applied once the i-th
-- consecutive attempt has been charged (1-indexed; 0 = no lock yet); indexing
-- past the end clamps to the last entry. A bucket whose last attempt is older
-- than quiet_micros starts over at 1. No row is returned while the bucket is
-- locked.
INSERT INTO auth_throttle (account_id, factor, bucket, failed_attempts, window_start, last_attempt_at, locked_until)
VALUES (
    @account_id, @factor, @bucket, 1, now(), now(),
    CASE
        WHEN (@schedule_micros::bigint[])[1] > 0 THEN now() + ((@schedule_micros::bigint[])[1] || ' microseconds')::interval
        ELSE NULL
    END
)
ON CONFLICT (account_id, factor, bucket) DO UPDATE
SET failed_attempts = CASE
        WHEN auth_throttle.last_attempt_at < now() - (@quiet_micros::bigint || ' microseconds')::interval THEN 1
        ELSE auth_throttle.failed_attempts + 1
    END,
    window_start = CASE
        WHEN auth_throttle.last_attempt_at < now() - (@quiet_micros::bigint || ' microseconds')::interval THEN now()
        ELSE auth_throttle.window_start
    END,
    last_attempt_at = now(),
    locked_until = (
        SELECT CASE WHEN micros > 0 THEN now() + (micros || ' microseconds')::interval ELSE NULL END
        FROM (
            SELECT (@schedule_micros::bigint[])[LEAST(
                CASE
                    WHEN auth_throttle.last_attempt_at < now() - (@quiet_micros::bigint || ' microseconds')::interval THEN 1
                    ELSE auth_throttle.failed_attempts + 1
                END,
                array_length(@schedule_micros::bigint[], 1))] AS micros
        ) sub
    )
WHERE auth_throttle.locked_until IS NULL OR auth_throttle.locked_until <= now()
RETURNING failed_attempts, locked_until;

-- name: ReleaseAuthAttempt :exec
-- Gives back a charge whose credential was never checked (no hash slot, the
-- request ended, or a later step failed after a right credential). A charge is
-- only taken while the bucket is unlocked, so when no other charge followed
-- (the count is still the one this charge left, @charged) the lock it set is
-- dropped too, restoring the bucket as it was. When another charge followed,
-- that charge's lock stands and only the count is given back.
UPDATE auth_throttle
SET failed_attempts = GREATEST(failed_attempts - 1, 0),
    locked_until = CASE WHEN failed_attempts = @charged::int THEN NULL ELSE locked_until END
WHERE account_id = @account_id AND factor = @factor AND bucket = @bucket;

-- name: ResetAuthThrottle :exec
DELETE FROM auth_throttle WHERE account_id = $1 AND factor = $2 AND bucket = $3;

-- name: DeleteAuthThrottleForAccount :exec
DELETE FROM auth_throttle WHERE account_id = $1;

-- name: ListAuthThrottleLocks :many
-- The account's active sign-in locks, for the admin view.
SELECT factor, bucket, failed_attempts, locked_until
FROM auth_throttle
WHERE account_id = $1 AND locked_until > now()
ORDER BY locked_until DESC;

-- name: TouchTrustedBrowser :exec
-- Records that the browser signed in to the account.
INSERT INTO trusted_browser (account_id, browser_hash)
VALUES ($1, $2)
ON CONFLICT (account_id, browser_hash) DO UPDATE SET last_seen_at = now();

-- name: PruneTrustedBrowsers :exec
-- Forgets browsers that have not signed in to the account for longer than the
-- browser cookie lives.
DELETE FROM trusted_browser
WHERE account_id = @account_id
  AND last_seen_at < now() - (@max_age_micros::bigint || ' microseconds')::interval;

-- name: IsTrustedBrowser :one
SELECT EXISTS (
    SELECT 1 FROM trusted_browser
    WHERE account_id = @account_id
      AND browser_hash = @browser_hash
      AND last_seen_at >= now() - (@max_age_micros::bigint || ' microseconds')::interval
);

-- name: DeleteTrustedBrowsersForAccount :exec
DELETE FROM trusted_browser WHERE account_id = $1;
