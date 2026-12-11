package pat

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"prohibitorum/pkg/db"
)

type fakeLookup struct {
	token    db.PersonalAccessToken
	tokenErr error
	acct     db.Account
	acctErr  error
}

func (f fakeLookup) GetPATByTokenHash(context.Context, []byte) (db.PersonalAccessToken, error) {
	return f.token, f.tokenErr
}

func (f fakeLookup) GetAccountByID(context.Context, int32) (db.Account, error) {
	return f.acct, f.acctErr
}

func TestResolve(t *testing.T) {
	boom := errors.New("db down")
	tok := db.PersonalAccessToken{ID: 7, AccountID: 42}
	tests := map[string]struct {
		q        fakeLookup
		want     Failure
		wantErr  bool
		wantTok  bool
		wantAcct bool
	}{
		"resolves":         {q: fakeLookup{token: tok, acct: db.Account{ID: 42}}, wantTok: true, wantAcct: true},
		"unknown":          {q: fakeLookup{tokenErr: pgx.ErrNoRows}, want: FailUnknown},
		"token lookup err": {q: fakeLookup{tokenErr: boom}, wantErr: true},
		"owner missing":    {q: fakeLookup{token: tok, acctErr: pgx.ErrNoRows}, want: FailAccountMissing, wantTok: true},
		"owner lookup err": {q: fakeLookup{token: tok, acctErr: boom}, wantErr: true},
		"owner disabled":   {q: fakeLookup{token: tok, acct: db.Account{ID: 42, Disabled: true}}, want: FailAccountDisabled, wantTok: true, wantAcct: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			row, acct, f, err := Resolve(context.Background(), tc.q, "prohibitorum_pat_x")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if f != tc.want {
				t.Errorf("failure = %q, want %q", f, tc.want)
			}
			if tc.wantErr && !errors.Is(err, boom) {
				t.Errorf("err %v does not wrap the lookup error", err)
			}
			if tc.wantTok && row.ID != tok.ID {
				t.Errorf("token row not filled: %+v", row)
			}
			if tc.wantAcct && acct.ID != 42 {
				t.Errorf("account not filled: %+v", acct)
			}
		})
	}
}
