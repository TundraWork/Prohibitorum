package pat

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"prohibitorum/pkg/db"
)

// Lookup is what Resolve needs from the database.
type Lookup interface {
	GetPATByTokenHash(ctx context.Context, tokenHash []byte) (db.PersonalAccessToken, error)
	GetAccountByID(ctx context.Context, id int32) (db.Account, error)
}

// Failure names why a well-formed token was refused; "" means it resolved.
type Failure string

const (
	FailUnknown         Failure = "pat_unknown"      // no live token with this hash (unknown, revoked or expired)
	FailAccountMissing  Failure = "account_missing"  // the owner row is gone
	FailAccountDisabled Failure = "account_disabled" // the owner is disabled
)

// Resolve maps a raw token to its live row and its owner.
//
// A refusal comes back as a non-empty Failure with a nil error, with the token
// row filled for the two owner failures so callers can audit the account. A
// non-nil error means a lookup itself failed and nothing was judged.
func Resolve(ctx context.Context, q Lookup, raw string) (db.PersonalAccessToken, db.Account, Failure, error) {
	row, err := q.GetPATByTokenHash(ctx, HashToken(raw))
	if errors.Is(err, pgx.ErrNoRows) {
		return db.PersonalAccessToken{}, db.Account{}, FailUnknown, nil
	}
	if err != nil {
		return db.PersonalAccessToken{}, db.Account{}, "", fmt.Errorf("pat: token lookup: %w", err)
	}
	acct, err := q.GetAccountByID(ctx, row.AccountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, db.Account{}, FailAccountMissing, nil
	}
	if err != nil {
		return row, db.Account{}, "", fmt.Errorf("pat: owner lookup: %w", err)
	}
	if acct.Disabled {
		return row, acct, FailAccountDisabled, nil
	}
	return row, acct, "", nil
}
