package oidc

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// patStillGrants re-checks, at token exchange and at refresh, that the token a
// grant was issued to is still live, still belongs to accountID, and still
// reaches clientID. reason names the refusal when ok is false; a non-nil err
// means no decision could be made.
func (p *Provider) patStillGrants(ctx context.Context, patID int32, accountID int32, clientID string) (ok bool, reason string, err error) {
	token, err := p.queries.GetLivePATByID(ctx, patID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "pat_revoked", nil
	}
	if err != nil {
		return false, "", err
	}
	if token.AccountID != accountID {
		return false, "pat_revoked", nil
	}
	granted, err := p.patGrantsClient(ctx, token, clientID)
	if err != nil {
		return false, "", err
	}
	if !granted {
		return false, "pat_app_not_granted", nil
	}
	return true, "", nil
}
