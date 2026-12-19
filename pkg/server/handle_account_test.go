package server

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/credential/pat"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
	sessstore "prohibitorum/pkg/session"
	"prohibitorum/pkg/weberr"
)

// accountUpdateTestTx records the small query surface used by handleUpdateAccount.
// It deliberately models a single transaction so tests can prove the account
// update and last-admin guard remain atomic.
type accountUpdateTestTx struct {
	current     db.Account
	updateCalls []db.UpdateAccountParams
	order       []string
	committed   bool
	rolledBack  bool
}

func (q *accountUpdateTestTx) Queries() accountUpdateQueries { return q }

func (q *accountUpdateTestTx) Commit(context.Context) error {
	q.committed = true
	q.order = append(q.order, "commit")
	return nil
}

func (q *accountUpdateTestTx) Rollback(context.Context) error {
	if !q.committed {
		q.rolledBack = true
		q.order = append(q.order, "rollback")
	}
	return nil
}

func (q *accountUpdateTestTx) GetAccountByIDForUpdate(context.Context, int32) (db.Account, error) {
	q.order = append(q.order, "lock")
	return q.current, nil
}

func (q *accountUpdateTestTx) CountActiveAdminsForUpdate(context.Context) (int64, error) {
	q.order = append(q.order, "count_active_admins")
	return 2, nil
}

func (q *accountUpdateTestTx) UpdateAccount(_ context.Context, arg db.UpdateAccountParams) (db.Account, error) {
	q.order = append(q.order, "update")
	q.updateCalls = append(q.updateCalls, arg)
	updated := q.current
	updated.ID = arg.ID
	updated.DisplayName = arg.DisplayName
	updated.Role = arg.Role
	updated.Attributes = arg.Attributes
	updated.Disabled = arg.Disabled
	return updated, nil
}

func (q *accountUpdateTestTx) SetAccountDisabled(_ context.Context, arg db.SetAccountDisabledParams) (db.Account, error) {
	q.order = append(q.order, "set_disabled")
	updated := q.current
	updated.Disabled = arg.Disabled
	return updated, nil
}

func (q *accountUpdateTestTx) ConsumeResetEnrollmentsForAccount(context.Context, int32) error {
	q.order = append(q.order, "retire_reset_links")
	return nil
}

func (q *accountUpdateTestTx) RevokeAllPATsForAccount(context.Context, int32) (int64, error) {
	q.order = append(q.order, "revoke_pats")
	return 0, nil
}

type accountUpdateTestRunner struct{ tx *accountUpdateTestTx }

func (r accountUpdateTestRunner) BeginAccountUpdateTx(context.Context) (accountUpdateTx, error) {
	r.tx.order = append(r.tx.order, "begin")
	return r.tx, nil
}

func newAccountUpdateTestServer(tx *accountUpdateTestTx) *Server {
	return &Server{
		config:                        &configx.Config{PublicOrigins: []string{"https://id.example.test"}},
		accountUpdateTxRunnerOverride: accountUpdateTestRunner{tx: tx},
	}
}

func updateAccountInput(role string) *updateAccountIn {
	in := &updateAccountIn{ID: 7}
	in.Body.DisplayName = "Managed Account"
	in.Body.Role = role
	return in
}

// accountUpdateContext is an admin browser session without a sudo grant.
func accountUpdateContext() context.Context {
	return authn.WithSession(context.Background(), &authn.Session{
		Account: &db.Account{ID: 1, Role: "admin"},
		Data:    &authn.SessionData{},
	})
}

// accountUpdateSudoContext is an admin browser session inside its sudo window.
func accountUpdateSudoContext() context.Context {
	return authn.WithSession(context.Background(), &authn.Session{
		Account: &db.Account{ID: 1, Role: "admin"},
		Data:    &authn.SessionData{SudoUntil: time.Now().Add(time.Minute)},
	})
}

// accountUpdatePATContext mirrors what registerOp puts in the context for a
// request authenticated by an access token.
func accountUpdatePATContext(access pat.Access) context.Context {
	return authn.WithSession(context.Background(), &authn.Session{
		Account: &db.Account{ID: 1, Role: "admin"},
		PAT:     &authn.PATPrincipal{ID: 3, Access: access},
	})
}

func assertSudoRequired(t *testing.T, err error) {
	t.Helper()
	publicErr := weberr.AsPublic(err)
	if publicErr == nil || publicErr.Code != "sudo_required" {
		t.Fatalf("handleUpdateAccount error = %v, want sudo_required", err)
	}
	if publicErr.GetStatus() != http.StatusUnauthorized {
		t.Fatalf("sudo_required status = %d, want 401", publicErr.GetStatus())
	}
}

func TestHandleUpdateAccountRejectsRemovedAppManagerRole(t *testing.T) {
	tx := &accountUpdateTestTx{current: db.Account{ID: 7, Role: "user"}}
	s := newAccountUpdateTestServer(tx)

	_, err := s.handleUpdateAccount(accountUpdateContext(), updateAccountInput("app_manager"))
	if publicErr := weberr.AsPublic(err); publicErr == nil || publicErr.Code != "invalid_role" {
		t.Fatalf("handleUpdateAccount error = %v, want invalid_role", err)
	}
	if len(tx.updateCalls) != 0 || len(tx.order) != 0 {
		t.Fatalf("invalid role reached transaction: calls=%#v order=%#v", tx.updateCalls, tx.order)
	}
}

func TestHandleUpdateAccountPreservesAssignmentsAcrossRoleChanges(t *testing.T) {
	tx := &accountUpdateTestTx{current: db.Account{ID: 7, Role: "admin"}}
	s := newAccountUpdateTestServer(tx)

	if _, err := s.handleUpdateAccount(accountUpdateSudoContext(), updateAccountInput("user")); err != nil {
		t.Fatalf("handleUpdateAccount: %v", err)
	}
	wantOrder := []string{"begin", "lock", "count_active_admins", "update", "commit"}
	if len(tx.order) != len(wantOrder) {
		t.Fatalf("transaction order = %#v, want %#v", tx.order, wantOrder)
	}
	for i := range wantOrder {
		if tx.order[i] != wantOrder[i] {
			t.Fatalf("transaction order = %#v, want %#v", tx.order, wantOrder)
		}
	}
}

func TestHandleUpdateAccountProfileEditNeedsNoSudo(t *testing.T) {
	tx := &accountUpdateTestTx{current: db.Account{ID: 7, Role: "user", DisplayName: "Old Name"}}
	s := newAccountUpdateTestServer(tx)

	out, err := s.handleUpdateAccount(accountUpdateContext(), updateAccountInput("user"))
	if err != nil {
		t.Fatalf("handleUpdateAccount: %v", err)
	}
	if len(tx.updateCalls) != 1 || tx.updateCalls[0].DisplayName != "Managed Account" || !tx.committed {
		t.Fatalf("profile edit not stored: calls=%#v committed=%v", tx.updateCalls, tx.committed)
	}
	if out.Body.DisplayName != "Managed Account" {
		t.Fatalf("response displayName = %q, want Managed Account", out.Body.DisplayName)
	}
}

func TestHandleUpdateAccountRoleChangeWithoutSudoChangesNothing(t *testing.T) {
	tx := &accountUpdateTestTx{current: db.Account{ID: 7, Role: "user", DisplayName: "Old Name"}}
	s := newAccountUpdateTestServer(tx)

	_, err := s.handleUpdateAccount(accountUpdateContext(), updateAccountInput("admin"))
	assertSudoRequired(t, err)
	if len(tx.updateCalls) != 0 || tx.committed || !tx.rolledBack {
		t.Fatalf("denied role change touched the account: calls=%#v committed=%v rolledBack=%v", tx.updateCalls, tx.committed, tx.rolledBack)
	}
	wantOrder := []string{"begin", "lock", "rollback"}
	if len(tx.order) != len(wantOrder) {
		t.Fatalf("transaction order = %#v, want %#v", tx.order, wantOrder)
	}
	for i := range wantOrder {
		if tx.order[i] != wantOrder[i] {
			t.Fatalf("transaction order = %#v, want %#v", tx.order, wantOrder)
		}
	}
}

func TestHandleUpdateAccountRoleChangeWithSudo(t *testing.T) {
	tx := &accountUpdateTestTx{current: db.Account{ID: 7, Role: "user"}}
	s := newAccountUpdateTestServer(tx)

	if _, err := s.handleUpdateAccount(accountUpdateSudoContext(), updateAccountInput("admin")); err != nil {
		t.Fatalf("handleUpdateAccount: %v", err)
	}
	if len(tx.updateCalls) != 1 || tx.updateCalls[0].Role != "admin" || !tx.committed {
		t.Fatalf("role change not stored: calls=%#v committed=%v", tx.updateCalls, tx.committed)
	}
}

func TestHandleUpdateAccountRoleChangeByAccessToken(t *testing.T) {
	t.Run("full", func(t *testing.T) {
		tx := &accountUpdateTestTx{current: db.Account{ID: 7, Role: "user"}}
		s := newAccountUpdateTestServer(tx)
		_, err := s.handleUpdateAccount(accountUpdatePATContext(pat.AccessFull), updateAccountInput("admin"))
		assertSudoRequired(t, err)
		if len(tx.updateCalls) != 0 || tx.committed {
			t.Fatalf("full token changed the role: calls=%#v committed=%v", tx.updateCalls, tx.committed)
		}
	})
	t.Run("sudo", func(t *testing.T) {
		tx := &accountUpdateTestTx{current: db.Account{ID: 7, Role: "user"}}
		s := newAccountUpdateTestServer(tx)
		if _, err := s.handleUpdateAccount(accountUpdatePATContext(pat.AccessSudo), updateAccountInput("admin")); err != nil {
			t.Fatalf("handleUpdateAccount: %v", err)
		}
		if len(tx.updateCalls) != 1 || tx.updateCalls[0].Role != "admin" || !tx.committed {
			t.Fatalf("sudo token role change not stored: calls=%#v committed=%v", tx.updateCalls, tx.committed)
		}
	})
	t.Run("full profile edit", func(t *testing.T) {
		tx := &accountUpdateTestTx{current: db.Account{ID: 7, Role: "user"}}
		s := newAccountUpdateTestServer(tx)
		if _, err := s.handleUpdateAccount(accountUpdatePATContext(pat.AccessFull), updateAccountInput("user")); err != nil {
			t.Fatalf("handleUpdateAccount: %v", err)
		}
		if len(tx.updateCalls) != 1 || !tx.committed {
			t.Fatalf("full token profile edit not stored: calls=%#v committed=%v", tx.updateCalls, tx.committed)
		}
	})
}

// TestHandleUpdateAccountDisablingRetiresResetLinks: disabling an account
// through the profile update retires its reset links in the same transaction,
// so re-enabling it does not bring a leaked link back (PHB-206); other edits
// leave them alone.
func TestHandleUpdateAccountDisablingRetiresResetLinks(t *testing.T) {
	tx := &accountUpdateTestTx{current: db.Account{ID: 7, Role: "user"}}
	s := newAccountUpdateTestServer(tx)
	s.sessionStore = sessstore.NewSessionStore(kv.NewMemoryStore(), newFakeAuthQueries(), time.Hour, time.Hour)
	in := updateAccountInput("user")
	in.Body.Disabled = true
	if _, err := s.handleUpdateAccount(accountUpdateContext(), in); err != nil {
		t.Fatalf("handleUpdateAccount: %v", err)
	}
	want := []string{"begin", "lock", "update", "retire_reset_links", "revoke_pats", "commit"}
	if fmt.Sprint(tx.order) != fmt.Sprint(want) {
		t.Fatalf("order = %v, want %v", tx.order, want)
	}

	tx = &accountUpdateTestTx{current: db.Account{ID: 7, Role: "user"}}
	s = newAccountUpdateTestServer(tx)
	if _, err := s.handleUpdateAccount(accountUpdateContext(), updateAccountInput("user")); err != nil {
		t.Fatalf("handleUpdateAccount: %v", err)
	}
	for _, step := range tx.order {
		if step == "retire_reset_links" {
			t.Fatalf("a profile edit retired reset links: %v", tx.order)
		}
	}
}
