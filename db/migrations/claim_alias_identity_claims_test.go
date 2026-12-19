package migrations

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"
)

// TestClaimAliasIdentityClaimsMigrationPostgres: 062 removes stored aliases
// that replace an identity or authorization claim (PHB-208) and keeps the
// rest of each application's aliases.
func TestClaimAliasIdentityClaimsMigrationPostgres(t *testing.T) {
	baseURL := os.Getenv("PROHIBITORUM_TEST_DATABASE_URL")
	if baseURL == "" {
		t.Skip("PROHIBITORUM_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	schema := "claim_alias_" + hex.EncodeToString(nonce[:])
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE") //nolint:errcheck
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	conn, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetMaxOpenConns(1)
	goose.SetBaseFS(embedMigrations)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(conn, ".", 31); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "SET search_path TO "+quoted+", public"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(conn, ".", 61); err != nil {
		t.Fatal(err)
	}

	rows := []struct{ client, before, after string }{
		{"mixed", `{"email":"name","role":"name","nickname":"name","name":"preferred_username"}`, `{"nickname":"name","name":"preferred_username"}`},
		{"all-identity", `{"preferred_username":"email","groups":"name"}`, `{}`},
		{"clean", `{"handle":"preferred_username"}`, `{"handle":"preferred_username"}`},
		{"empty", `{}`, `{}`},
	}
	for _, row := range rows {
		if _, err := conn.ExecContext(ctx, `INSERT INTO oidc_client (client_id, display_name, redirect_uris, claim_aliases) VALUES ($1, $1, ARRAY['https://rp.test/cb'], $2::jsonb)`, row.client, row.before); err != nil {
			t.Fatal(err)
		}
	}
	if err := goose.UpTo(conn, ".", 62); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		var raw []byte
		if err := conn.QueryRowContext(ctx, `SELECT claim_aliases FROM oidc_client WHERE client_id=$1`, row.client).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var got, want map[string]string
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(row.after), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s aliases = %v, want %v", row.client, got, want)
		}
	}
}
