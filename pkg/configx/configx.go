package configx

import (
	"encoding/base64"
	"errors"
	"fmt"
	netmail "net/mail"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"

	"prohibitorum/pkg/logx"
)

// Config is parsed from env vars (PROHIBITORUM_* prefix) and an optional
// config.yaml in the working directory.
type Config struct {
	DatabaseURL string `mapstructure:"database_url"`
	// Host is the interface the HTTP server binds to. Empty (the default) binds
	// all interfaces (":<port>"); set e.g. "127.0.0.1" to listen loopback-only
	// behind a reverse proxy.
	Host string `mapstructure:"host"`
	Port int    `mapstructure:"port"`

	PublicOrigins []string      `mapstructure:"public_origin"`
	SessionTTL    time.Duration `mapstructure:"session_ttl"`
	// SessionRememberTTL is the sliding lifetime for sessions issued with
	// "keep me signed in"; SessionTTL applies otherwise. Both slide on
	// activity with no absolute cap.
	SessionRememberTTL time.Duration `mapstructure:"session_remember_ttl"`
	// SessionMaxAccounts caps how many accounts one browser can be signed in
	// to at once. Both session cookies together stay under the 4 KB cookie
	// limit up to the maximum of 20.
	SessionMaxAccounts int `mapstructure:"session_max_accounts"`

	// ServerTiming adds a Server-Timing header (total, database, KV) to every
	// response, for profiling. Off by default: the breakdown tells any client
	// how much work a request did, such as whether a sign-in found an account.
	ServerTiming bool `mapstructure:"server_timing"`

	KV                 KVConfig           `mapstructure:"kv"`
	OIDC               OIDCConfig         `mapstructure:"oidc"`
	WebAuthn           WebAuthnConfig     `mapstructure:"webauthn"`
	Federation         FederationConfig   `mapstructure:"federation"`
	TOTP               TOTPConfig         `mapstructure:"totp"`
	SAML               SAMLConfig         `mapstructure:"saml"`
	PasswordHashParams PasswordHashParams `mapstructure:"password_hash"`
	Auth               AuthConfig         `mapstructure:"auth"`
	Branding           BrandingConfig     `mapstructure:"branding"`
	ForwardAuth        ForwardAuthConfig  `mapstructure:"forward_auth"`
	SMTP               SMTPConfig         `mapstructure:"smtp"`

	// PasswordHashMaxConcurrent caps the argon2id computations running at once
	// (password, recovery-code and OIDC client-secret checks alike), so memory
	// peaks near this × password_hash.memory_kib. 0 picks min(4, GOMAXPROCS).
	// It stays out of PasswordHashParams, which is compared with the
	// parameters of each stored hash to decide on a rehash.
	PasswordHashMaxConcurrent int `mapstructure:"password_hash_max_concurrent"`

	// DataEncryptionKeys is the versioned AES-256 key set used to encrypt
	// sensitive credential material (TOTP secrets today, additional fields
	// in later versions). Loaded from PROHIBITORUM_DATA_ENCRYPTION_KEY_V<n>
	// env vars and keyed by version. New writes use the highest version;
	// older versions remain available for decryption.
	DataEncryptionKeys map[int][]byte `mapstructure:"-"`
}

// WebAuthnConfig holds relying-party display metadata for the WebAuthn
// ceremonies. RPID and RPOrigins are typically derived from PublicOrigins,
// but can be overridden explicitly when the RP ID differs from the origin
// hostname (e.g. shared subdomain deployments).
type WebAuthnConfig struct {
	RPID          string   `mapstructure:"rp_id"`
	RPDisplayName string   `mapstructure:"rp_display_name"`
	RPOrigins     []string `mapstructure:"rp_origins"`
}

// BrandingConfig holds the deploy-time instance identity. These are DEFAULTS;
// an admin can override the name + icon at runtime (instance_settings table).
// The effective instance name is also what authenticators show: it is the
// WebAuthn RP display name and the TOTP issuer unless webauthn.rp_display_name
// or totp.issuer is set. It never changes the OIDC Issuer.
type BrandingConfig struct {
	InstanceName string `mapstructure:"instance_name"`
	// IconPath is an optional path to a PNG/JPEG/WebP the operator drops at
	// deploy. Empty = no config icon (fall back to the built-in default).
	IconPath string `mapstructure:"icon_path"`
}

type KVConfig struct {
	Driver   string `mapstructure:"driver"`
	RedisURL string `mapstructure:"redis_url"`
	// Redis AUTH + TLS. The KV store holds session lookups, single-use auth
	// codes / federation state, PKCE verifiers, and enrollment tokens, so in any
	// non-loopback deployment the Redis backend MUST be reached over an
	// authenticated, encrypted channel (audit follow-up N9). Defaults are
	// empty / false to preserve the local-dev "redis on localhost" experience.
	RedisUsername string `mapstructure:"redis_username"`
	RedisPassword string `mapstructure:"redis_password"`
	RedisTLS      bool   `mapstructure:"redis_tls"`
}

// OIDCConfig governs token lifetimes + the issuer string. The issuer
// should be the public-facing origin (e.g. https://auth.example.com)
// and is embedded in every signed token + the discovery doc.
type OIDCConfig struct {
	Issuer                    string        `mapstructure:"issuer"`
	AccessTokenTTL            time.Duration `mapstructure:"access_token_ttl"`
	IDTokenTTL                time.Duration `mapstructure:"id_token_ttl"`
	RefreshTokenTTL           time.Duration `mapstructure:"refresh_token_ttl"`
	RefreshTokenInactivityTTL time.Duration `mapstructure:"refresh_token_inactivity_ttl"`
	RefreshTokenAbsoluteTTL   time.Duration `mapstructure:"refresh_token_absolute_ttl"`
	AuthorizationCodeTTL      time.Duration `mapstructure:"authorization_code_ttl"`
	// JWKSCacheMaxAge sets the Cache-Control max-age on the JWKS
	// (/oauth/jwks) and discovery responses — the hint RPs use to decide how
	// long to cache the signing keys. Kept short so a signing-key rotation
	// propagates quickly; default 5m.
	JWKSCacheMaxAge time.Duration `mapstructure:"jwks_cache_max_age"`
}

// FederationConfig governs upstream-IdP federation flows.
type FederationConfig struct {
	StateTTL time.Duration `mapstructure:"state_ttl"`
	// DefaultScopes is the scope set requested from an upstream OIDC IdP when an
	// admin registers/updates one without specifying scopes (per-IdP scopes
	// override this). Per-IdP allow_private_network is stored in the
	// upstream_idp table (migration 030), not in global config.
	DefaultScopes []string `mapstructure:"default_scopes"`
}

// TOTPConfig holds RFC 6238 enrollment defaults + the drift window used
// during verification. Issuer is the label embedded in the otpauth:// URI
// the authenticator displays alongside the account; when blank, the
// effective instance name is used.
type TOTPConfig struct {
	DefaultPeriod     int    `mapstructure:"default_period"`
	DefaultDigits     int    `mapstructure:"default_digits"`
	DefaultAlgorithm  string `mapstructure:"default_algorithm"`
	DriftSteps        int    `mapstructure:"drift_steps"`
	RecoveryCodeCount int    `mapstructure:"recovery_code_count"`
	Issuer            string `mapstructure:"issuer"`
}

// AuthConfig holds cross-factor authentication tuning: the per-failure
// throttle schedule, the sudo grant window, and the partial-session token
// TTL used by the multi-step (password → TOTP) login flow.
type AuthConfig struct {
	// ThrottleSchedule is indexed by (failed_attempts - 1) and clamped to the
	// last entry once the attempt count exceeds the schedule length. A zero
	// duration means "no lockout for this attempt".
	ThrottleSchedule []time.Duration `mapstructure:"throttle_schedule"`
	// ThrottleQuietPeriod is how long a failure count must see no attempt
	// before it starts over.
	ThrottleQuietPeriod time.Duration `mapstructure:"throttle_quiet_period"`
	// SudoTTL is the recent-auth window: how long after a full authentication
	// (or an explicit step-up) sensitive endpoints accept the session without a
	// fresh step-up.
	SudoTTL time.Duration `mapstructure:"sudo_ttl"`
	// PartialSessionTTL bounds how long a password-only session may sit
	// before it must complete the TOTP step.
	PartialSessionTTL time.Duration `mapstructure:"partial_session_ttl"`
}

// SAMLConfig holds IdP identity + the per-deployment defaults that apply
// to all registered SPs (SPs may override per-row).
type SAMLConfig struct {
	// EntityID is the IdP's SAML EntityID — the stable identifier SPs key trust
	// on. Empty (the default) derives it from PublicOrigins[0]. SAML treats the
	// EntityID as an identifier, not a location: it need not be reachable (a URN
	// is valid) and SHOULD be chosen to never change, since changing it breaks
	// every registered SP. Endpoint URLs always come from PublicOrigins[0], so an
	// operator can pin a stable EntityID independent of the HTTP origin.
	EntityID string `mapstructure:"entity_id"`
	// DefaultNameIDFormat is the NameID Format advertised in IdP metadata and
	// used as the default for newly-created SPs that don't specify one.
	DefaultNameIDFormat string `mapstructure:"default_nameid_format"`
	// SessionLifetime is the default AuthnStatement SessionNotOnOrAfter horizon
	// for SPs without a per-row session_lifetime override.
	SessionLifetime       time.Duration `mapstructure:"session_lifetime"`
	MetadataRotationGrace time.Duration `mapstructure:"metadata_rotation_grace"`
	MetadataValidity      time.Duration `mapstructure:"metadata_validity"`
}

// ForwardAuthConfig configures the native Traefik ForwardAuth provider.
// SessionTTL is the sliding server lifetime of a per-domain forward-auth session.
type ForwardAuthConfig struct {
	SessionTTL time.Duration `mapstructure:"session_ttl"`
}

// SMTPConfig configures outbound mail for address-verification codes (and
// the admin test mail). Host empty disables delivery entirely — the server
// then rejects code sends with email_delivery_unavailable instead of
// pretending to send. Security selects the transport: "starttls" (implicit
// upgrade on a plain port), "tls" (implicit TLS from the first byte), or
// "none" (only for a trusted internal relay).
type SMTPConfig struct {
	Host     string        `mapstructure:"host"`
	Port     int           `mapstructure:"port"`
	Security string        `mapstructure:"security"`
	Username string        `mapstructure:"username"`
	Password string        `mapstructure:"password"`
	From     string        `mapstructure:"from"`
	Timeout  time.Duration `mapstructure:"timeout"`
}

// PasswordHashParams parameterises argon2id. The cryptographic invariants
// (memory ≥ 64 MiB, parallelism ≥ 1, etc.) are enforced at use time.
type PasswordHashParams struct {
	MemoryKiB   uint32 `mapstructure:"memory_kib"`
	Iterations  uint32 `mapstructure:"iterations"`
	Parallelism uint8  `mapstructure:"parallelism"`
}

func Parse() (*Config, error) {
	viper.SetEnvPrefix("PROHIBITORUM")
	viper.AutomaticEnv()

	var config Config
	viper.SetConfigName("config")
	viper.SetConfigType("yaml")
	viper.AddConfigPath(".")
	if err := viper.ReadInConfig(); err != nil {
		var fileLookupError viper.ConfigFileNotFoundError
		if !errors.As(err, &fileLookupError) {
			return nil, err
		}
	}

	viper.SetDefault("port", 8080)
	viper.SetDefault("server_timing", false)
	viper.SetDefault("kv.driver", "memory")
	viper.SetDefault("kv.redis_url", "localhost:6379")
	viper.SetDefault("kv.redis_username", "")
	viper.SetDefault("kv.redis_password", "")
	viper.SetDefault("kv.redis_tls", false)
	viper.SetDefault("public_origin", "http://localhost:8080")
	viper.SetDefault("session_ttl", 8*time.Hour)
	// "Keep me signed in" sessions slide for 14 days by default; the
	// session_ttl above is the not-remembered lifetime.
	viper.SetDefault("session_remember_ttl", 14*24*time.Hour)
	viper.SetDefault("session_max_accounts", 10)

	// OIDC defaults — short access tokens, longer refresh tokens, very
	// short authorization codes (single-use anyway).
	viper.SetDefault("oidc.issuer", "")
	viper.SetDefault("oidc.access_token_ttl", 10*time.Minute)
	viper.SetDefault("oidc.id_token_ttl", 10*time.Minute)
	viper.SetDefault("oidc.refresh_token_ttl", 720*time.Hour) // 30d
	// Inactivity (sliding) and absolute (hard) lifetime caps for refresh-token
	// families. Inactivity slides forward on each rotation but never past the
	// absolute deadline; absolute is fixed at issue time and never extended.
	// Defaults: 30d inactivity / 90d absolute (OAuth 2.0 Security BCP §4.12.2).
	viper.SetDefault("oidc.refresh_token_inactivity_ttl", 720*time.Hour) // 30d
	viper.SetDefault("oidc.refresh_token_absolute_ttl", 2160*time.Hour)  // 90d
	// 5m matches the historical hardcoded JWKS Cache-Control; kept short so a
	// signing-key rotation reaches RPs quickly.
	viper.SetDefault("oidc.jwks_cache_max_age", 5*time.Minute)

	// Federation defaults.
	viper.SetDefault("federation.state_ttl", 10*time.Minute)
	viper.SetDefault("federation.default_scopes", []string{"openid", "profile", "email"})
	// Per-IdP allow_private_network lives in the database (migration 030) —
	// there is no global config bypass for the SSRF dial screen.

	// TOTP defaults — RFC 6238 §5.2 baseline, ±1 step drift window,
	// 10 recovery codes per account. Issuer defaults to empty, which means
	// the instance name.
	viper.SetDefault("totp.default_period", 30)
	viper.SetDefault("totp.default_digits", 6)
	viper.SetDefault("totp.default_algorithm", "SHA1")
	viper.SetDefault("totp.drift_steps", 1)
	viper.SetDefault("totp.recovery_code_count", 10)
	viper.SetDefault("totp.issuer", "")

	// Cross-factor auth defaults. Schedule is the canonical OWASP-style
	// exponential ladder: two free attempts, then 1s, 2s, 4s, 8s, 16s, 32s,
	// 1m, 2m, 4m, 8m, 15m — the last entry clamps for all further failures.
	// PartialSessionTTL is five minutes: short enough to bound post-compromise
	// blast radius, long enough that the user can complete a follow-up step
	// without re-authenticating. SudoTTL (the recent-auth / step-up window) is
	// longer — 15m — because it is now granted at login and is multi-use, so a
	// 5m window would re-prompt a user still actively managing settings.
	viper.SetDefault("auth.throttle_schedule", []time.Duration{
		0, 0,
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 32 * time.Second,
		time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		15 * time.Minute,
	})
	viper.SetDefault("auth.throttle_quiet_period", 24*time.Hour)
	viper.SetDefault("auth.sudo_ttl", 30*time.Minute)
	viper.SetDefault("auth.partial_session_ttl", 5*time.Minute)

	// SAML defaults — persistent NameID per OASIS SAML 2.0 Core §8.3.7,
	// 7d metadata rotation grace.
	viper.SetDefault("saml.entity_id", "")
	viper.SetDefault("saml.default_nameid_format", "urn:oasis:names:tc:SAML:1.1:nameid-format:persistent")
	viper.SetDefault("saml.session_lifetime", 8*time.Hour)
	viper.SetDefault("saml.metadata_rotation_grace", 7*24*time.Hour)
	viper.SetDefault("saml.metadata_validity", 24*time.Hour)

	// Password hashing defaults — 64 MiB / 3 iterations / 1 lane. The
	// memory and time costs follow OWASP's 2024 argon2id guidance for
	// interactive auth; parallelism dropped to 1 per the 2026 update, which
	// notes that single-lane runs simplify reasoning about wall-clock cost
	// on small VPS deployments without losing meaningful brute-force
	// resistance at these memory/iteration counts.
	viper.SetDefault("password_hash.memory_kib", 65536)
	viper.SetDefault("password_hash.iterations", 3)
	viper.SetDefault("password_hash.parallelism", 1)
	viper.SetDefault("password_hash_max_concurrent", 0)

	// WebAuthn substruct defaults — RPDisplayName is empty so each registration
	// can use the instance name, which an admin may change at runtime; RPID and
	// RPOrigins are derived from PublicOrigins when not set explicitly.
	viper.SetDefault("webauthn.rp_display_name", "")
	viper.SetDefault("webauthn.rp_id", "")

	// Branding defaults — InstanceName falls back to the built-in product name;
	// IconPath is empty (operator drops a file if desired).
	viper.SetDefault("branding.instance_name", "")
	viper.SetDefault("branding.icon_path", "")

	// SMTP defaults — STARTTLS on the submission port, 15s dial+dialog cap.
	// From is required when host is set; validated below.
	viper.SetDefault("smtp.port", 587)
	viper.SetDefault("smtp.security", "starttls")
	viper.SetDefault("smtp.timeout", 15*time.Second)

	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	bindEnvs(Config{})
	_ = viper.Unmarshal(&config)

	// Refresh-token lifetime validation: inactivity and absolute must both be
	// positive, and the absolute cap must be at least as long as the inactivity
	// window (otherwise every family would be dead-on-arrival).
	if err := validateRefreshTTLs(config.OIDC); err != nil {
		return nil, err
	}

	if viper.IsSet("trust_proxy") {
		logx.New().Warn("config: 'trust_proxy' is removed — configure client IP handling in Admin → Settings → Client IP; the direct connection IP is used until then")
	}

	if raw := viper.GetString("public_origin"); raw != "" {
		config.PublicOrigins = nil
		for _, s := range strings.Split(raw, ",") {
			s = strings.TrimSpace(s)
			if s != "" {
				config.PublicOrigins = append(config.PublicOrigins, s)
			}
		}
	}
	for _, origin := range config.PublicOrigins {
		if err := validatePublicOrigin(origin); err != nil {
			return nil, err
		}
	}
	if config.WebAuthn.RPID == "" && len(config.PublicOrigins) > 0 {
		if u, err := url.Parse(config.PublicOrigins[0]); err == nil && u.Hostname() != "" {
			config.WebAuthn.RPID = u.Hostname()
		}
	}
	if len(config.WebAuthn.RPOrigins) == 0 {
		config.WebAuthn.RPOrigins = config.PublicOrigins
	}

	if config.OIDC.Issuer == "" && len(config.PublicOrigins) > 0 {
		config.OIDC.Issuer = config.PublicOrigins[0]
	}

	if config.Branding.InstanceName == "" {
		config.Branding.InstanceName = "Prohibitorum"
	}

	if config.ForwardAuth.SessionTTL <= 0 {
		config.ForwardAuth.SessionTTL = time.Hour
	}

	if err := validateSMTP(config.SMTP); err != nil {
		return nil, err
	}

	if config.SessionRememberTTL <= 0 {
		config.SessionRememberTTL = 14 * 24 * time.Hour
	}
	if config.SessionMaxAccounts < 1 || config.SessionMaxAccounts > 20 {
		return nil, fmt.Errorf("config: session_max_accounts must be 1-20, got %d", config.SessionMaxAccounts)
	}

	keys, err := loadDataEncryptionKeys(os.Environ())
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, errors.New("no data encryption keys configured: set at least one PROHIBITORUM_DATA_ENCRYPTION_KEY_V<n>")
	}
	config.DataEncryptionKeys = keys

	return &config, nil
}

// dataEncryptionKeyPattern scopes the key-version env var to a positive
// integer suffix. Each decoded key must be a 32-byte (256-bit) AES DEK; a
// malformed length is rejected here at Parse startup rather than at first
// use, and the error names both the version and the actual byte length so
// an operator can identify the offending env var.
var dataEncryptionKeyPattern = regexp.MustCompile(`^PROHIBITORUM_DATA_ENCRYPTION_KEY_V(\d+)=(.+)$`)

const dataEncryptionKeyLen = 32 // AES-256 DEK length.

func loadDataEncryptionKeys(env []string) (map[int][]byte, error) {
	out := map[int][]byte{}
	for _, kv := range env {
		m := dataEncryptionKeyPattern.FindStringSubmatch(kv)
		if m == nil {
			continue
		}
		version, err := strconv.Atoi(m[1])
		if err != nil {
			return nil, fmt.Errorf("parse data encryption key version: %w", err)
		}
		raw, err := base64.StdEncoding.DecodeString(m[2])
		if err != nil {
			return nil, fmt.Errorf("decode data encryption key v%d: %w", version, err)
		}
		if len(raw) != dataEncryptionKeyLen {
			return nil, fmt.Errorf("data encryption key v%d: must be %d bytes, got %d", version, dataEncryptionKeyLen, len(raw))
		}
		out[version] = raw
	}
	return out, nil
}

func bindEnvs(iface interface{}, parts ...string) {
	ifv := reflect.ValueOf(iface)
	ift := reflect.TypeOf(iface)
	for i := 0; i < ift.NumField(); i++ {
		v := ifv.Field(i)
		t := ift.Field(i)
		tv, ok := t.Tag.Lookup("mapstructure")
		if !ok {
			continue
		}
		switch v.Kind() {
		case reflect.Struct:
			bindEnvs(v.Interface(), append(parts, tv)...)
		default:
			_ = viper.BindEnv(strings.Join(append(parts, tv), "."))
		}
	}
}

// validatePublicOrigin checks that a public_origin entry is a bare origin,
// the form browsers send in the Origin header and the cross-origin protection
// accepts. A malformed entry is reported here, naming the setting, rather than
// as a panic while the router is built.
func validatePublicOrigin(origin string) error {
	u, err := url.Parse(origin)
	switch {
	case err != nil, u.Scheme != "http" && u.Scheme != "https", u.Host == "", u.User != nil, u.Opaque != "", strings.HasSuffix(u.Host, ":"):
		return fmt.Errorf("public_origin (PROHIBITORUM_PUBLIC_ORIGIN) entry %q must be scheme://host[:port], for example https://id.example.com", origin)
	// An empty query or fragment ("https://x?", "https://x#") leaves no trace
	// in the parsed fields, so look for the delimiters themselves.
	case strings.ContainsAny(origin, "?#"), u.Path != "" && u.Path != "/", u.RawPath != "":
		return fmt.Errorf("public_origin (PROHIBITORUM_PUBLIC_ORIGIN) entry %q must be scheme://host[:port], with no path, query or fragment", origin)
	case u.Path == "/":
		return fmt.Errorf("public_origin (PROHIBITORUM_PUBLIC_ORIGIN) entry %q must not end with \"/\"; use %q", origin, strings.TrimSuffix(origin, "/"))
	}
	return nil
}

// validateRefreshTTLs checks the refresh-token inactivity and absolute lifetime
// caps. Both must be positive, and the absolute cap must be at least as long as
// the inactivity window — otherwise every family would hit the absolute deadline
// before its inactivity window could ever slide.
func validateRefreshTTLs(oidc OIDCConfig) error {
	if oidc.RefreshTokenInactivityTTL <= 0 {
		return errors.New("oidc.refresh_token_inactivity_ttl must be positive")
	}
	if oidc.RefreshTokenAbsoluteTTL <= 0 {
		return errors.New("oidc.refresh_token_absolute_ttl must be positive")
	}
	if oidc.RefreshTokenAbsoluteTTL < oidc.RefreshTokenInactivityTTL {
		return fmt.Errorf("oidc.refresh_token_absolute_ttl (%v) must be >= oidc.refresh_token_inactivity_ttl (%v)",
			oidc.RefreshTokenAbsoluteTTL, oidc.RefreshTokenInactivityTTL)
	}
	return nil
}

// validateSMTP rejects an SMTP section that names a host but cannot send:
// the From address must parse as a bare RFC 5322 address, security must be
// one of the three transports, and the timeout must be positive. An empty
// host (mail disabled) passes untouched.
func validateSMTP(smtp SMTPConfig) error {
	if smtp.Host == "" {
		return nil
	}
	if smtp.From == "" {
		return errors.New("config: smtp.from is required when smtp.host is set")
	}
	if addr, err := netmail.ParseAddress(smtp.From); err != nil || addr.Name != "" {
		return fmt.Errorf("config: smtp.from must be a bare email address, got %q", smtp.From)
	}
	switch smtp.Security {
	case "starttls", "tls", "none":
	default:
		return fmt.Errorf("config: smtp.security must be starttls, tls, or none, got %q", smtp.Security)
	}
	if smtp.Port <= 0 || smtp.Port > 65535 {
		return fmt.Errorf("config: smtp.port must be 1-65535, got %d", smtp.Port)
	}
	if smtp.Timeout <= 0 {
		return fmt.Errorf("config: smtp.timeout must be positive, got %s", smtp.Timeout)
	}
	return nil
}
