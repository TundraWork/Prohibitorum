package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	federationoidc "prohibitorum/pkg/federation/providers/oidc"
)

func TestUpstreamCLIDefinition(t *testing.T) {
	t.Parallel()

	for _, protocol := range []string{"oidc", "steam"} {
		definition, err := upstreamCLIDefinition(protocol)
		if err != nil {
			t.Fatalf("upstreamCLIDefinition(%q): %v", protocol, err)
		}
		if definition.Protocol() != protocol {
			t.Fatalf("upstreamCLIDefinition(%q).Protocol() = %q", protocol, definition.Protocol())
		}
	}
	if _, err := upstreamCLIDefinition("vrchat"); err == nil {
		t.Fatal("upstreamCLIDefinition(vrchat) accepted an unsupported CLI protocol")
	}
}

func TestUpstreamCLIConfigUsesAdapterWireShape(t *testing.T) {
	t.Parallel()

	raw, definition, err := upstreamCLIConfig(
		"oidc",
		"https://issuer.example",
		"client-id",
		nil,
		nil,
		"",
		"",
		"",
		"",
		true,
		false,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if definition.Protocol() != "oidc" {
		t.Fatalf("definition.Protocol() = %q, want oidc", definition.Protocol())
	}

	var got federationoidc.Config
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	want := federationoidc.Config{
		ConfigurationMode: "discovery", TokenAuthMethod: "discovery", PKCEMethod: "S256",
		IssuerURL:            "https://issuer.example",
		ClientID:             "client-id",
		Scopes:               []string{"openid", "profile", "email"},
		AllowedDomains:       []string{},
		UsernameClaim:        "preferred_username",
		DisplayNameClaim:     "name",
		EmailClaim:           "email",
		PictureClaim:         "picture",
		SubjectClaim:         "sub",
		RequireVerifiedEmail: true,
		AllowPrivateNetwork:  false,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("config = %#v, want %#v", got, want)
	}
}

func TestUpstreamCLIConfigUsesEmptySteamConfig(t *testing.T) {
	t.Parallel()

	raw, definition, err := upstreamCLIConfig(
		"steam",
		"",
		"",
		nil,
		nil,
		"",
		"",
		"",
		"",
		false,
		false,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if definition.Protocol() != "steam" {
		t.Fatalf("definition.Protocol() = %q, want steam", definition.Protocol())
	}
	if string(raw) != "{}" {
		t.Fatalf("config = %s, want {}", raw)
	}
}

// TestUpstreamIDPFlags guards the flag registrations themselves: `create` and
// `update` must both keep --allow-private-network while carrying the newer
// --authenticate-avatar-fetch, or an invocation that names the older flag
// dies with `unknown flag` long before any config validation runs.
func TestUpstreamIDPFlags(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "prohibitorum"}
	addUpstreamIDPCommands(root)

	for _, verb := range []string{"create", "update"} {
		cmd := findSubcommand(t, root, "upstream-idp", verb)
		for _, flag := range []string{"allow-private-network", "authenticate-avatar-fetch"} {
			if cmd.Flags().Lookup(flag) == nil {
				t.Errorf("upstream-idp %s is missing --%s", verb, flag)
			}
		}
	}
}

func findSubcommand(t *testing.T, root *cobra.Command, path ...string) *cobra.Command {
	t.Helper()
	cmd := root
	for _, name := range path {
		next, _, err := cmd.Find([]string{name})
		if err != nil || next == nil || next == cmd {
			t.Fatalf("command %v not found under %q", path, cmd.Name())
		}
		cmd = next
	}
	return cmd
}

// TestUpstreamUpdateKeepsUnnamedSettings covers PHB-213: `upstream-idp
// update` changes only the flags it is given, so leaving out
// --require-verified-email no longer turns a hardened provider's check off.
func TestUpstreamUpdateKeepsUnnamedSettings(t *testing.T) {
	t.Parallel()

	jwks := "https://issuer.example/keys"
	stored, err := json.Marshal(federationoidc.Config{
		ConfigurationMode: "discovery", TokenAuthMethod: "client_secret_post", PKCEMethod: "S256",
		IssuerURL: "https://issuer.example", ClientID: "old-client",
		Scopes: []string{"openid", "email"}, AllowedDomains: []string{"corp.example"},
		UsernameClaim: "preferred_username", DisplayNameClaim: "name", EmailClaim: "email",
		PictureClaim: "picture", SubjectClaim: "sub", RequireVerifiedEmail: true,
		Endpoints: federationoidc.Endpoints{JWKS: &jwks},
	})
	if err != nil {
		t.Fatal(err)
	}
	changed := func(flag string) bool { return flag == "client-id" }
	raw, err := mergeUpstreamCLIConfig("oidc", stored, changed, upstreamUpdateFlags{ClientID: "new-client"})
	if err != nil {
		t.Fatal(err)
	}
	var got federationoidc.Config
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.ClientID != "new-client" || !got.RequireVerifiedEmail || got.TokenAuthMethod != "client_secret_post" ||
		!reflect.DeepEqual(got.AllowedDomains, []string{"corp.example"}) || got.Endpoints.JWKS == nil || *got.Endpoints.JWKS != jwks {
		t.Fatalf("merged config = %+v", got)
	}

	changed = func(flag string) bool { return flag == "require-verified-email" }
	raw, err = mergeUpstreamCLIConfig("oidc", stored, changed, upstreamUpdateFlags{RequireVerifiedEmail: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.RequireVerifiedEmail || got.ClientID != "old-client" {
		t.Fatalf("explicit change not applied alone: %+v", got)
	}

	if _, err := mergeUpstreamCLIConfig("steam", json.RawMessage(`{}`), func(flag string) bool { return flag == "email-claim" }, upstreamUpdateFlags{}); err == nil {
		t.Fatal("steam accepted an OIDC config flag")
	}
	if raw, err := mergeUpstreamCLIConfig("vrchat", json.RawMessage(`{"x":1}`), func(string) bool { return false }, upstreamUpdateFlags{}); err != nil || string(raw) != `{"x":1}` {
		t.Fatalf("config of a protocol without config flags changed: %s %v", raw, err)
	}
}

// TestUpstreamCreateRequiresVerifiedEmailByDefault covers PHB-213.
func TestUpstreamCreateRequiresVerifiedEmailByDefault(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "prohibitorum"}
	addUpstreamIDPCommands(root)
	for _, verb := range []string{"create", "update"} {
		flag := findSubcommand(t, root, "upstream-idp", verb).Flags().Lookup("require-verified-email")
		if flag == nil || flag.DefValue != "true" {
			t.Fatalf("upstream-idp %s --require-verified-email default = %v", verb, flag)
		}
	}
}

// TestUpstreamSecretNeverOnArgv covers PHB-263: create and rotate-secret take
// the secret from a file or standard input only.
func TestUpstreamSecretNeverOnArgv(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "prohibitorum"}
	addUpstreamIDPCommands(root)
	for _, verb := range []string{"create", "rotate-secret"} {
		cmd := findSubcommand(t, root, "upstream-idp", verb)
		if cmd.Flags().Lookup("client-secret") != nil {
			t.Errorf("upstream-idp %s still takes --client-secret on argv", verb)
		}
		if cmd.Flags().Lookup("client-secret-file") == nil {
			t.Errorf("upstream-idp %s is missing --client-secret-file", verb)
		}
	}
}

func TestReadClientSecret(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	pipe := func(content string) *os.File {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = w.WriteString(content); w.Close() }()
		t.Cleanup(func() { r.Close() })
		return r
	}

	for _, test := range []struct {
		name  string
		path  string
		stdin string
		want  string
	}{
		{"file with newline", write("a", "s3cret\n"), "", "s3cret"},
		{"file with CRLF", write("b", "s3cret\r\n"), "", "s3cret"},
		{"file keeps inner spaces", write("c", " s3 cret "), "", " s3 cret "},
		{"stdin", "-", "from-stdin\n", "from-stdin"},
	} {
		got, err := readClientSecret(test.path, pipe(test.stdin))
		if err != nil || string(got) != test.want {
			t.Errorf("%s: got %q err %v, want %q", test.name, got, err, test.want)
		}
	}
	for name, path := range map[string]string{
		"empty file": write("d", "\n"),
		"missing":    filepath.Join(dir, "missing"),
		"too long":   write("e", strings.Repeat("x", maxClientSecretBytes+1)),
	} {
		if _, err := readClientSecret(path, pipe("")); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
