package migrations

import (
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestForwardAuthHostCanonicalMigrationPostgres(t *testing.T) {
	ctx, conn := loginAppearanceSchema(t)
	if err := goose.UpTo(conn, ".", 58); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO oidc_client (client_id, display_name, redirect_uris, forward_auth_enabled, forward_auth_host) VALUES
		  ('upper', 'U', ARRAY['https://Grafana.Example.com/.prohibitorum-forward-auth/callback'], true, 'Grafana.Example.com'),
		  ('dotted', 'D', ARRAY['https://wiki.example.com./.prohibitorum-forward-auth/callback'], true, 'wiki.example.com.'),
		  ('ported', 'P', ARRAY['https://ci.example.com:443/.prohibitorum-forward-auth/callback'], true, 'ci.example.com:443'),
		  ('other-port', 'X', ARRAY['https://ci.example.com:8443/.prohibitorum-forward-auth/callback'], true, 'ci.example.com:8443'),
		  ('underscore', 'Y', ARRAY['https://my_app.example.com/.prohibitorum-forward-auth/callback'], true, 'my_app.example.com'),
		  ('plain', 'C', ARRAY['https://docs.example.com/.prohibitorum-forward-auth/callback'], true, 'docs.example.com'),
		  ('oidc', 'O', ARRAY['https://RP.example.com/cb'], false, NULL)`); err != nil {
		t.Fatal(err)
	}
	injected := "x.example.com`) || Host(`y.example.com"
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO oidc_client (client_id, display_name, redirect_uris, forward_auth_enabled, forward_auth_host)
		VALUES ('injected', 'Z', ARRAY['https://x/.prohibitorum-forward-auth/callback'], true, $1)`, injected); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(conn, ".", 59); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"upper":  "grafana.example.com",
		"dotted": "wiki.example.com",
		"ported": "ci.example.com",
		"plain":  "docs.example.com",
	} {
		var host, uris string
		if err := conn.QueryRowContext(ctx,
			`SELECT forward_auth_host, array_to_string(redirect_uris, ' ') FROM oidc_client WHERE client_id = $1`, id).Scan(&host, &uris); err != nil {
			t.Fatal(err)
		}
		if host != want || uris != "https://"+want+"/.prohibitorum-forward-auth/callback" {
			t.Fatalf("%s: host %q redirect_uris %q, want %q and its callback", id, host, uris, want)
		}
	}
	// A host with no canonical form is kept as it was, and its application is
	// switched off for the operator to correct.
	for id, want := range map[string]string{
		"other-port": "ci.example.com:8443",
		"underscore": "my_app.example.com",
		"injected":   injected,
	} {
		var host string
		var disabled bool
		if err := conn.QueryRowContext(ctx, `SELECT forward_auth_host, disabled FROM oidc_client WHERE client_id = $1`, id).Scan(&host, &disabled); err != nil {
			t.Fatal(err)
		}
		if host != want || !disabled {
			t.Fatalf("%s: host %q disabled %v, want %q kept and disabled", id, host, disabled, want)
		}
	}
	for _, id := range []string{"upper", "dotted", "ported", "plain"} {
		var disabled bool
		if err := conn.QueryRowContext(ctx, `SELECT disabled FROM oidc_client WHERE client_id = $1`, id).Scan(&disabled); err != nil || disabled {
			t.Fatalf("%s: disabled=%v err=%v, want it left enabled", id, disabled, err)
		}
	}
	var uris string
	if err := conn.QueryRowContext(ctx, `SELECT array_to_string(redirect_uris, ' ') FROM oidc_client WHERE client_id = 'oidc'`).Scan(&uris); err != nil {
		t.Fatal(err)
	}
	if uris != "https://RP.example.com/cb" {
		t.Fatalf("an ordinary OIDC client changed: %q", uris)
	}
}

func TestForwardAuthHostCanonicalMigrationStopsOnClashPostgres(t *testing.T) {
	ctx, conn := loginAppearanceSchema(t)
	if err := goose.UpTo(conn, ".", 58); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO oidc_client (client_id, display_name, redirect_uris, forward_auth_enabled, forward_auth_host) VALUES
		  ('strict', 'S', ARRAY['https://b.example.com/.prohibitorum-forward-auth/callback'], true, 'b.example.com'),
		  ('weak', 'W', ARRAY['https://B.EXAMPLE.COM/.prohibitorum-forward-auth/callback'], true, 'B.EXAMPLE.COM')`); err != nil {
		t.Fatal(err)
	}
	err := goose.UpTo(conn, ".", 59)
	if err == nil || !strings.Contains(err.Error(), "strict (b.example.com), weak (B.EXAMPLE.COM)") {
		t.Fatalf("migration over a clash: %v, want it to stop and name both applications", err)
	}
	var host string
	if err := conn.QueryRowContext(ctx, `SELECT forward_auth_host FROM oidc_client WHERE client_id = 'weak'`).Scan(&host); err != nil {
		t.Fatal(err)
	}
	if host != "B.EXAMPLE.COM" {
		t.Fatalf("the stopped migration rewrote a row: %q", host)
	}
}
