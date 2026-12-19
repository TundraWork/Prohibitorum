package server

import (
	"context"

	"github.com/sirupsen/logrus"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/logx"
)

// signOutOtherSessions ends every session of the caller's account except the
// one making the request, and with them what each one signed in to: their
// forward-auth sessions, access tokens and refresh tokens. A request made
// with a personal access token has no session of its own, so it ends them
// all. Personal access tokens are not touched; their owner manages them on
// the tokens page.
//
// It runs after a change the caller made to how the account signs in
// (PHB-233), once that change is saved: the change stands either way, so a
// failure here is logged rather than answered.
func (s *Server) signOutOtherSessions(ctx context.Context, sess *authn.Session, reason string) (int, error) {
	keep := ""
	if sess.Data != nil {
		keep = sess.Data.SessionID
	}
	return s.signOutAccountSessions(ctx, sess.Account.ID, keep, reason)
}

// signOutAccountSessions ends every session of accountID except keep (none
// when keep is ""), audited under reason.
func (s *Server) signOutAccountSessions(ctx context.Context, accountID int32, keep, reason string) (int, error) {
	var (
		revoked int
		err     error
	)
	if keep != "" {
		revoked, err = s.sessionStore.RevokeOthersForAccount(ctx, accountID, keep)
	} else {
		revoked, err = s.sessionStore.RevokeAllForAccount(ctx, accountID)
	}
	if err != nil {
		logx.WithContext(ctx).WithFields(logrus.Fields{
			"event": "auth.sign_out_others_failed", "account_id": accountID, "reason": reason, "revoked": revoked,
		}).WithError(err).Warn("auth")
		return revoked, err
	}
	audit.RecordOrLog(ctx, s.Audit, audit.Record{
		AccountID: &accountID,
		Factor:    audit.FactorSession,
		Event:     audit.EventSessionEnd,
		Detail:    map[string]any{"reason": reason, "scope": "other_sessions", "revoked": revoked},
	})
	return revoked, nil
}
