package migrations

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"
	federationoidc "prohibitorum/pkg/federation/providers/oidc"
)

// TestUpstreamPKCES256MigrationPostgres: 060 moves pkceMethod plain, and off
// on a provider whose JWKS is none, to S256 (PHB-271); off with a verifiable
// ID token, S256 and other protocols stay as they were.
func TestUpstreamPKCES256MigrationPostgres(t *testing.T) {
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
	schema := "pkce_s256_" + hex.EncodeToString(nonce[:])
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
	if err := goose.UpTo(conn, ".", 59); err != nil {
		t.Fatal(err)
	}

	config := func(pkce, jwks, userinfo string, scopes ...string) string {
		scopeList := `["openid"]`
		if len(scopes) > 0 {
			raw, _ := json.Marshal(scopes)
			scopeList = string(raw)
		}
		endpoints := `{"authorization":null,"token":null,"userinfo":null,"jwks":null}`
		if jwks != "" {
			endpoints = `{"authorization":null,"token":null,"userinfo":"` + userinfo + `","jwks":"` + jwks + `"}`
		}
		return `{"issuerUrl":"https://issuer.example","clientId":"client","scopes":` + scopeList + `,"allowedDomains":[],"usernameClaim":"preferred_username","displayNameClaim":"name","emailClaim":"email","pictureClaim":"picture","subjectClaim":"sub","requireVerifiedEmail":true,"allowPrivateNetwork":false,"configurationMode":"discovery","endpoints":` + endpoints + `,"tokenAuthMethod":"client_secret_basic","pkceMethod":"` + pkce + `"}`
	}
	rows := []struct {
		slug, protocol, config, want string
	}{
		{"plain", "oidc", config("plain", "", ""), "S256"},
		{"off-none", "oidc", config("off", "none", "https://issuer.example/userinfo"), "S256"},
		{"off-jwks", "oidc", config("off", "", ""), "off"},
		{"off-no-openid", "oidc", config("off", "", "", "profile"), "S256"},
		{"s256", "oidc", config("S256", "", ""), "S256"},
		{"steam", "steam", `{}`, ""},
	}
	for _, row := range rows {
		if _, err := conn.ExecContext(ctx, `INSERT INTO upstream_idp (slug,display_name,protocol,mode,provider_config,key_version) VALUES ($1,$1,$2,'link_only',$3::jsonb,NULL)`, row.slug, row.protocol, row.config); err != nil {
			t.Fatal(err)
		}
	}
	if err := goose.UpTo(conn, ".", 60); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		var raw []byte
		if err := conn.QueryRowContext(ctx, `SELECT provider_config FROM upstream_idp WHERE slug=$1`, row.slug).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if row.protocol != "oidc" {
			if string(raw) != row.config {
				t.Fatalf("%s config changed: %s", row.slug, raw)
			}
			continue
		}
		var got struct {
			PKCEMethod string `json:"pkceMethod"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.PKCEMethod != row.want {
			t.Fatalf("%s pkceMethod = %q, want %q", row.slug, got.PKCEMethod, row.want)
		}
		if err := (federationoidc.Definition{}).ValidateConfig(raw); err != nil {
			t.Fatalf("%s migrated config is invalid: %v", row.slug, err)
		}
	}
}
