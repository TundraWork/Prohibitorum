// Package server wires the identity HTTP surface together. Prohibitorum exists
// only to host accounts, run passkey ceremonies, manage sessions, and issue
// OIDC tokens.
package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sirupsen/logrus"

	"prohibitorum/db/migrations"
	"prohibitorum/pkg/account/email"
	"prohibitorum/pkg/appaccess"
	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/branding"
	"prohibitorum/pkg/clientip"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/contract"
	"prohibitorum/pkg/credential/pairing"
	"prohibitorum/pkg/credential/password"
	"prohibitorum/pkg/credential/pat"
	"prohibitorum/pkg/credential/totp"
	webauthnauth "prohibitorum/pkg/credential/webauthn"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/diagnostic"
	"prohibitorum/pkg/federation"
	federationoidc "prohibitorum/pkg/federation/providers/oidc"
	federationsteam "prohibitorum/pkg/federation/providers/steam"
	federationvrchat "prohibitorum/pkg/federation/providers/vrchat"
	"prohibitorum/pkg/kv"
	"prohibitorum/pkg/logx"
	"prohibitorum/pkg/mail"
	"prohibitorum/pkg/pagination"
	oidcop "prohibitorum/pkg/protocol/oidc"
	samlidp "prohibitorum/pkg/protocol/saml"
	"prohibitorum/pkg/servertiming"
	sessstore "prohibitorum/pkg/session"
	"prohibitorum/pkg/wallpaper"
	"prohibitorum/pkg/webui"
)

type Server struct {
	queries      *db.Queries
	dbPool       *pgxpool.Pool
	router       *chi.Mux
	api          huma.API
	config       *configx.Config
	webUIHandler http.Handler
	kvStore      kv.Store
	sessionStore *sessstore.SessionStore
	// sessions reads and writes the accounts signed in on each browser.
	sessions *sessstore.Manager
	// accountRefs computes the short account reference `u`.
	accountRefs  *sessstore.AccountRefs
	pairingStore *pairing.PairingStore
	rateLimiter  *authn.RateLimiter
	// mailSender delivers outbound verification and test mail; tests replace
	mailSender mail.Sender
	// emailLimits caps verification-code and test-mail sending. Keys never
	// contain an IP; the store follows the KV driver. Nil in NewHuma.
	emailLimits             *email.SendLimits
	meEmailTxRunnerOverride meEmailTxRunner
	// meEmailsOverride lets the /me/emails HTTP tests inject a read fake;
	// nil in production, where the handlers use s.queries.
	meEmailsOverride meEmailsQueries
	// accountDetailOverride lets the account detail-view tests inject a
	// read fake; nil in production.
	accountDetailOverride  accountDetailQueries
	webauthn               *webauthn.WebAuthn
	oidcOP                 *oidcop.Provider
	samlIdP                *samlidp.IdP
	passwordStore          *password.Store
	totpStore              *totp.Store
	throttle               *authn.Throttle
	federationService      *federation.Service
	federationOIDCAdapter  *federationoidc.Adapter
	federationRegistry     *federation.Registry
	vrchatOperatorService  vrchatOperatorService
	vrchatOperatorOverride vrchatOperatorService
	// Audit records credential lifecycle events.
	Audit audit.Writer
	// sudoFlowOverride lets tests inject a fake sudoFlowQueries for the
	// /me/sudo/methods computation without standing up *db.Queries. Nil in
	// production — handlers fall back to s.queries.
	sudoFlowOverride             sudoFlowQueries
	providerStateQueriesOverride providerStateQueries
	// enrollmentQueriesOverride is the transaction-capable enrollment handler
	// seam used by focused tests. Production handlers use s.queries.
	enrollmentQueriesOverride  db.Querier
	enrollmentWebAuthnOverride enrollmentWebAuthn
	enrollmentTxRunnerOverride enrollmentTxRunner
	enrollmentAvatarRefresh    func(context.Context, int32, federation.Provider, federation.AvatarDelivery)
	vrchatUserAgent            string
	// meTOTPFlowOverride lets tests inject a fake meTOTPFlowQueries for the
	// /me/totp/* conditional-sudo branch (which reads totp_credential.
	// ConfirmedAt directly). Nil in production — handlers fall back to
	// s.queries. Kept narrow so the unit-test surface doesn't drift from
	// production. See handle_me_totp.go for the seam.
	meTOTPFlowOverride meTOTPFlowQueries
	// revokeFlowOverride lets tests inject a fake authn.FlowQueries for the
	// /me/auth/revoke-password-totp handler. Nil in production — falls back
	// to s.queries.
	revokeFlowOverride authn.FlowQueries
	// accountLookup lets tests inject a fake for the post-partial-session
	// disabled re-check in /auth/{totp,recovery-code}/verify (Bundle 1 /
	// Fix 4). Nil in production — falls back to s.queries.
	accountLookup accountLookupQueries
	// sessionRowLookup lets tests inject a fake for the session-row read
	// that pairing approval makes. Nil in production — falls back to
	// s.queries.
	sessionRowLookup sessionRowQueries
	// trustedBrowserOverride lets tests inject a fake for the trusted-browser
	// writes made at sign-in. Nil in production — falls back to s.queries.
	trustedBrowserOverride trustedBrowserQueries
	// listFedOverride lets tests inject a fake for
	// handleListFederationProvidersHTTP without standing up *db.Queries. Nil
	// in production — falls back to s.queries.
	listFedOverride listFedQueries
	// invitationOverride lets tests inject a fake for the invitation handlers
	// (handleCreateInvitation, handleListInvitations) without standing up
	// *db.Queries. Nil in production — falls back to s.queries.
	invitationOverride db.Querier
	// accountUpdateTxRunnerOverride lets focused account-lifecycle tests inject
	// one transaction-bound query surface. Nil in production, where
	// handleUpdateAccount opens a pgx transaction through dbPool.
	accountUpdateTxRunnerOverride accountUpdateTxRunner
	// updateMeOverride lets tests inject a fake updateMeQueries for
	// handleUpdateMe without standing up *db.Queries. Nil in production —
	// falls back to s.queries.
	updateMeOverride updateMeQueries
	// getMyFactorsOverride lets tests inject a fake getMyFactorsQueries for
	// handleGetMyFactors without standing up *db.Queries. Nil in production —
	// falls back to s.queries.
	getMyFactorsOverride getMyFactorsQueries
	// launchpadOverride isolates best-effort icon metadata lookups in focused
	// launchpad tests. Application selection uses appLister.
	launchpadOverride launchpadQueries
	// appLister is the shared live app-policy service in production and a narrow
	// fake in launchpad/PAT tests.
	appLister appaccess.AppLister
	// consentMgmtOverride lets tests inject a fake consentMgmtQueries for
	// handleListMyConsent / handleRevokeMyConsent without standing up *db.Queries.
	// Nil in production — handlers fall back to s.queries.
	consentMgmtOverride consentMgmtQueries
	// avatarQueriesOverride lets tests inject a fake avatarQueries for the
	// avatar handlers without standing up *db.Queries. Nil in production —
	// handlers fall back to s.queries.
	avatarQueriesOverride avatarQueries
	// confirmFedOverride lets tests inject a fake confirmFedQueries for the
	// /welcome federation confirm endpoints without standing up *db.Queries.
	// Nil in production — handlers fall back to s.queries.
	confirmFedOverride confirmFedQueries
	// loginAppOverride lets tests inject a fake loginAppQueries for the
	// application the federation pages name; nil uses s.queries.
	loginAppOverride loginAppQueries
	// samlConsentOverride lets tests inject a fake samlConsentQueries for the
	// /api/prohibitorum/saml-consent handlers without standing up *db.Queries.
	// Nil in production — handlers fall back to s.queries.
	samlConsentOverride samlConsentQueries
	// oidcConsentOverride lets tests inject a fake oidcConsentQueries for the
	// /api/prohibitorum/consent handlers without standing up *db.Queries.
	// Nil in production — handlers fall back to s.queries.
	oidcConsentOverride oidcConsentQueries
	// requireIdentityOverride / requireIdentityTicketsOverride let tests drive
	// GET /api/prohibitorum/require-identity/{ticket} without *db.Queries or
	// a live OIDC provider. Nil in production.
	requireIdentityOverride        requireIdentityQueries
	requireIdentityTicketsOverride requireIdentityTickets
	// forwardAuthSignOutOverride / forwardAuthSignOutPassesOverride let tests
	// drive GET /api/prohibitorum/forward-auth/sso-logout without *db.Queries
	// or a live OIDC provider. Nil in production.
	forwardAuthSignOutOverride       db.Querier
	forwardAuthSignOutPassesOverride forwardAuthSignOutPasses
	// patQueriesOverride lets tests inject a fake patQueries for the
	// /me/tokens handlers without standing up *db.Queries. Nil in production —
	// handlers fall back to s.queries.
	patQueriesOverride patQueries
	// branding resolves the effective instance name and icon with DB-override →
	// config → built-in precedence. Admin mutation handlers call Invalidate()
	// after writes so changes propagate immediately.
	branding *branding.Resolver
	// wallpaper fetches the sign-in page's Bing and Unsplash wallpapers and
	// downloads the pictures services forbid hotlinking (Pixabay). Tests
	// inject a fake; nil in NewHuma.
	wallpaper wallpaperService
	// clientIP resolves the effective client IP under the DB-stored, peer-validated
	// policy. Admin PUT handlers call Invalidate() after writes.
	clientIP *clientip.Resolver
	// diagStore persists and retrieves curated request-diagnostic records.
	// The admin diagnostic lookup handler reads through it; no other path
	// accesses the diagnostic_event table. Nil in NewHuma (openapi subcommand)
	// — the handler is only called at runtime.
	diagStore diagnostic.StoreService
	// cursorCodec seals/opens the opaque admin pagination cursors with the
	// configured DEK set. Nil in NewHuma (openapi subcommand) — paginated
	// handlers are only called at runtime.
	cursorCodec *pagination.Codec
	// nestedQueriesOverride lets tests inject a fake nestedQueries for the
	// retained nested pagination handlers (credentials, sessions, and PATs)
	// without standing up *db.Queries. Nil in production — handlers fall back
	// to s.queries.
	nestedQueriesOverride nestedQueries
	// topLevelQueriesOverride lets tests inject a fake topLevelQueries for
	// the top-level paginated list handlers without standing up *db.Queries.
	// Nil in production — handlers fall back to s.queries.
	topLevelQueriesOverride topLevelQueries
	// managerAssignmentQueriesOverride isolates the application-manager
	// handlers in focused tests. Nil in production, where they use s.queries.
	managerAssignmentQueriesOverride managerAssignmentQueries
	// managerAssignmentTxRunnerOverride lets focused manager-assignment tests
	// prove lock, commit, and rollback ordering without a Postgres pool.
	// Nil in production, where assignments open a pgx transaction through dbPool.
	managerAssignmentTxRunnerOverride managerAssignmentTxRunner
	// appPolicyQueriesOverride and appPolicyService isolate delegated app-policy
	// handlers in focused tests. Production uses the generated query surface and
	// one shared Task 3 evaluator.
	appPolicyQueriesOverride  appPolicyQueries
	appPolicyService          appPolicyService
	appPolicyTxRunnerOverride appPolicyTxRunner
	// appAccess decides which accounts the account chooser offers for an
	// application. accountChooserOverride stands in for s.queries in focused
	// chooser tests.
	appAccess              appAccessEvaluator
	accountChooserOverride accountChooserQueries
}

// accountLookupQueries is the narrow query surface the step-2 handlers
// (handleTOTPVerifyHTTP, handleRecoveryCodeVerifyHTTP) need for the
// disabled-mid-flow re-check. Declared here so tests can stub it without
// constructing a *db.Queries. Production wiring (NewServer) leaves
// accountLookup nil and handlers fall back to s.queries.
type accountLookupQueries interface {
	GetAccountByID(ctx context.Context, id int32) (db.Account, error)
}

// sessionRowQueries reads a session's persisted row (amr, upstream IdP).
type sessionRowQueries interface {
	GetSession(ctx context.Context, id string) (db.Session, error)
}

func (s *Server) sessionRowQ() sessionRowQueries {
	if s.sessionRowLookup != nil {
		return s.sessionRowLookup
	}
	return s.queries
}

func newFederationRegistry(oidcAdapter, steamAdapter, vrchatAdapter federation.Adapter) (*federation.Registry, error) {
	registry := federation.NewRegistry()
	for _, registration := range []struct {
		definition federation.Definition
		adapter    federation.Adapter
	}{
		{definition: federationoidc.Definition{}, adapter: oidcAdapter},
		{definition: federationsteam.Definition{}, adapter: steamAdapter},
		{definition: federationvrchat.Definition{}, adapter: vrchatAdapter},
	} {
		if err := registry.RegisterDefinition(registration.definition); err != nil {
			return nil, fmt.Errorf("federation definition: %w", err)
		}
		if err := registry.RegisterAdapter(registration.adapter); err != nil {
			return nil, fmt.Errorf("federation adapter: %w", err)
		}
	}
	return registry, nil
}

// federatedAvatarDelivery builds the avatar fetch for an account registered
// through an upstream identity. A VRChat icon download needs the VRChat
// client's User-Agent; without it VRChat's firewall answers 403.
func (s *Server) federatedAvatarDelivery(provider federation.Provider, avatarURL string) federation.AvatarDelivery {
	delivery := federation.AvatarDelivery{URL: avatarURL}
	if provider.Protocol == federationvrchat.Protocol {
		delivery.UserAgent = s.vrchatUserAgent
	}
	return delivery
}

// identifyOutbound wires the federation outbound client's User-Agent to the
// same `Prohibitorum/<version> <public origin>` identification the VRChat
// client sends (bgm.tv and similar APIs answer library-default UAs with 403).
func identifyOutbound(publicOrigin string) (*federationvrchat.Client, error) {
	buildVersion := "(devel)"
	if buildInfo, ok := debug.ReadBuildInfo(); ok && buildInfo.Main.Version != "" {
		buildVersion = buildInfo.Main.Version
	}
	vrchatClient, err := federationvrchat.NewClient(buildVersion, publicOrigin)
	if err != nil {
		return nil, err
	}
	federation.SetOutboundUserAgent(vrchatClient.UserAgent())
	return vrchatClient, nil
}

func NewServer(ctx context.Context) (*Server, error) {
	config, err := configx.Parse()
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	publicOrigin := ""
	if len(config.PublicOrigins) > 0 {
		publicOrigin = config.PublicOrigins[0]
	}
	vrchatClient, err := identifyOutbound(publicOrigin)
	if err != nil {
		return nil, fmt.Errorf("vrchat client: %w", err)
	}

	logx.WithContext(ctx).Info("running migrations")
	if _, err := migrations.UpWithResult(config.DatabaseURL); err != nil {
		return nil, fmt.Errorf("migrations: %w", err)
	}

	poolConfig, err := pgxpool.ParseConfig(config.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if config.ServerTiming {
		poolConfig.ConnConfig.Tracer = servertiming.Tracer{}
	}
	conn, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("connect db: %w", err)
	}
	logx.WithContext(ctx).Info("connected to database")

	queries := db.New(conn)

	// First-boot: ensure an active OIDC signing key exists (no-op if one does).
	ensureActiveSigningKey(ctx, conn, queries, config)

	kvStore, err := kv.New(config.KV.Driver,
		kv.WithRedisURL(config.KV.RedisURL),
		kv.WithRedisUsername(config.KV.RedisUsername),
		kv.WithRedisPassword(config.KV.RedisPassword),
		kv.WithRedisTLS(config.KV.RedisTLS),
	)
	if err != nil {
		return nil, fmt.Errorf("kv: %w", err)
	}
	if config.ServerTiming {
		kvStore = servertiming.KV(kvStore)
	}
	sessionStore := sessstore.NewSessionStore(kvStore, queries, config.SessionTTL, config.SessionRememberTTL)
	accountRefs, err := sessstore.LoadAccountRefs(ctx, queries)
	if err != nil {
		return nil, err
	}

	wa, err := webauthnauth.NewWebAuthn(config.WebAuthn)
	if err != nil {
		return nil, fmt.Errorf("webauthn: %w", err)
	}
	logx.WithContext(ctx).WithFields(logrus.Fields{
		"rp_id":   config.WebAuthn.RPID,
		"origins": config.WebAuthn.RPOrigins,
	}).Info("auth ready")

	brandingResolver, berr := branding.New(config.Branding.InstanceName, config.Branding.IconPath, branding.NewPGStore(conn))
	if berr != nil {
		logx.WithContext(ctx).WithError(berr).Warn("branding: config icon_path unusable; using built-in default")
		brandingResolver, _ = branding.New(config.Branding.InstanceName, "", branding.NewPGStore(conn))
	}

	clientIPResolver := clientip.NewResolver(clientip.NewPGStore(conn))
	diagStore := diagnostic.New(queries)

	router := chi.NewMux()
	// Outermost, so the total covers everything the request went through.
	router.Use(servertiming.Middleware(config.ServerTiming))
	// Request ID middleware runs first so every response — including auth
	// rejections, cross-origin 403s, and maintenance-gate 503s — carries a
	// server-generated X-Request-ID. Inbound values are never trusted as the
	// server ID. Cross-origin write protection runs next: a rejected request
	// carries the request ID but never reaches session loading or body
	// processing.
	installRequestGuardChain(router, config.PublicOrigins)
	router.Use(requestBodyLimitMW)
	router.Use(requestMetaMW(clientIPResolver.IP))
	router.Use(browserKeyMW(config))
	router.Use(inviteIdentityMW(config))
	browserSessions := sessstore.NewManager(config, queries, sessionStore, clientIPResolver.IP)
	router.Use(browserSessions.LoadSession())
	router.Use(diagnosticCaptureMW(diagStore))
	// Inside the diagnostic capture so PAT refusals can be looked up by request
	// ID; LoadSession leaves the cookie unread for these requests.
	router.Use(patAuthMW(queries, audit.NewWriter(queries)))
	router.Use(navigationMW(kvStore, config))
	router.Use(maintenanceGateMW(brandingResolver))
	api := humachi.New(router, humaConfig())
	registerSecurityScheme(api, sessstore.SessionCookieNameFor(config))

	auditWriter := audit.NewWriter(queries)
	throttle := authn.NewThrottle(queries, config.Auth.ThrottleSchedule, auditWriter).WithQuietPeriod(config.Auth.ThrottleQuietPeriod)
	password.SetMaxConcurrent(config.PasswordHashMaxConcurrent)
	passwordStore := password.NewStore(queries, config.PasswordHashParams, throttle, auditWriter)
	totpTxRunner := &totp.PoolTxRunner{Pool: conn, Queries: queries}
	totpStore := totp.NewStore(queries, totpTxRunner, config.DataEncryptionKeys, config.TOTP, throttle, auditWriter)

	federationSecrets := federation.NewSecretStore(config.DataEncryptionKeys)
	oidcAdapter := federationoidc.NewAdapter(federationSecrets)
	steamAdapter := federationsteam.NewAdapter(federationSecrets)
	vrchatAdapter, err := federationvrchat.NewAdapter(vrchatClient, federationSecrets, kvStore, queries, publicOrigin, auditWriter)
	if err != nil {
		return nil, fmt.Errorf("vrchat adapter: %w", err)
	}
	federationRegistry, err := newFederationRegistry(oidcAdapter, steamAdapter, vrchatAdapter)
	if err != nil {
		return nil, err
	}
	federationService := federation.NewService(
		federationRegistry,
		federation.NewProviderStore(queries),
		kvStore,
		federation.NewResolver(queries, auditWriter, conn),
		federation.ServiceConfig{StateTTL: config.Federation.StateTTL, PublicOrigin: publicOrigin, Audit: auditWriter},
	)
	avatarManager := federation.NewAvatarManager(queries)
	federationService.SetAvatarManager(avatarManager)

	// Build the admin pagination cursor codec from the configured DEK set.
	// The active version is the highest-numbered key; all versions remain
	// available for decode so cursors issued before a rotation keep working
	// until they expire (24h).
	activeDEKVer := 1
	for v := range config.DataEncryptionKeys {
		if v > activeDEKVer {
			activeDEKVer = v
		}
	}
	cursorCodec := pagination.NewCodec(config.DataEncryptionKeys, activeDEKVer, time.Now)
	vrchatOperator := federationvrchat.NewOperatorService(
		vrchatClient,
		queries,
		kvStore,
		federationSecrets,
		int32(activeDEKVer),
	)

	rateLimiter := authn.NewRateLimiter()
	accessService := appaccess.NewService(queries)
	mailSender := mail.NewSMTPSender(config.SMTP)
	emailLimits, err := email.NewSendLimits(kvStore)
	if err != nil {
		return nil, fmt.Errorf("server: email send limits: %w", err)
	}
	s := &Server{
		queries:               queries,
		dbPool:                conn,
		router:                router,
		api:                   api,
		config:                config,
		webUIHandler:          webui.Handler(brandingResolver.InstanceName),
		kvStore:               kvStore,
		sessionStore:          sessionStore,
		sessions:              browserSessions,
		accountRefs:           accountRefs,
		pairingStore:          pairing.NewPairingStore(kvStore),
		rateLimiter:           rateLimiter,
		mailSender:            mailSender,
		emailLimits:           emailLimits,
		webauthn:              wa,
		oidcOP:                oidcop.New(config, queries, kvStore, sessionStore, auditWriter, rateLimiter, clientIPResolver.IP, accessService),
		samlIdP:               samlidp.NewIdP(config, queries, kvStore, sessionStore, auditWriter, rateLimiter, clientIPResolver.IP, accessService),
		passwordStore:         passwordStore,
		totpStore:             totpStore,
		throttle:              throttle,
		federationService:     federationService,
		federationOIDCAdapter: oidcAdapter,
		federationRegistry:    federationRegistry,
		enrollmentAvatarRefresh: func(ctx context.Context, accountID int32, provider federation.Provider, delivery federation.AvatarDelivery) {
			avatarManager.Refresh(ctx, accountID, provider, delivery, nil)
		},
		vrchatUserAgent:       vrchatClient.UserAgent(),
		vrchatOperatorService: vrchatOperator,
		Audit:                 auditWriter,
		branding:              brandingResolver,
		wallpaper: wallpaper.New(wallpaper.Options{
			Client:      federation.NewOutboundHTTPClient(false, 1<<20),
			ImageClient: federation.NewOutboundHTTPClient(false, 10<<20),
		}),
		clientIP:         clientIPResolver,
		diagStore:        diagStore,
		cursorCodec:      cursorCodec,
		appPolicyService: accessService,
		appLister:        accessService,
		appAccess:        accessService,
	}
	// The forward-auth gateway and the token, userinfo and introspection
	// endpoints name an account without the main session middleware, so the
	// Provider gets the maintenance flag injected here.
	s.oidcOP.SetMaintenanceChecker(func(ctx context.Context) bool {
		on, _ := brandingResolver.Maintenance(ctx)
		return on
	})
	// The SAML SSO endpoints settle which signed-in account a request acts as
	// after the maintenance gate has run, and redirect to console pages that
	// must carry that account's `u`.
	s.samlIdP.SetMaintenanceChecker(func(ctx context.Context) bool {
		on, _ := brandingResolver.Maintenance(ctx)
		return on
	})
	s.samlIdP.SetAccountRefs(s.refs())
	// The login-context endpoint answers every protocol's sign-in bounce, so
	// it needs the SAML IdP's read-only resolver alongside its own OIDC views.
	s.oidcOP.SetSAMLContextResolver(func(ctx context.Context, u *url.URL) (oidcop.SAMLApplication, bool, error) {
		app, ok, err := s.samlIdP.LoginContext(ctx, u)
		return oidcop.SAMLApplication{Label: app.Label, Host: app.Host, SPID: app.SPID}, ok, err
	})
	s.oidcOP.SetAccountRefs(accountRefs)
	s.oidcOP.SetIconURLResolver(func(ctx context.Context, kind, id string) string {
		if u := s.enrichIconURL(ctx, kind, id); u != nil {
			return *u
		}
		return ""
	})
	// A federated sign-in names the application its return_to continues to
	// once, when it begins; the pages after the upstream read it from there.
	s.federationService.SetAppResolver(s.federationAppRef)
	s.registerOperations()
	logx.WithContext(ctx).Info("registered operations")
	return s, nil
}

// newRouteTable builds the shared route-table skeleton: the request guard
// chain (RequestID, then cross-origin write protection), a huma API over a
// fresh chi.Mux, and every registered operation. NewHuma uses it for spec
// emission and the route-wiring test uses it to assert the production
// ordering, so the two cannot drift. NewServer keeps its longer serving
// chain (request metadata, session, PAT, maintenance) but installs the same
// guard prefix via installRequestGuardChain.
func newRouteTable(publicOrigins []string, oidcQueries db.Querier) (*chi.Mux, *Server) {
	router := chi.NewMux()
	installRequestGuardChain(router, publicOrigins)
	s := &Server{
		router:      router,
		api:         humachi.New(router, humaConfig()),
		rateLimiter: authn.NewRateLimiter(),
	}
	if oidcQueries != nil {
		s.oidcOP = oidcop.New(&configx.Config{}, oidcQueries, kv.NewMemoryStore(), nil, nil, s.rateLimiter, func(*http.Request) string { return "" }, nil)
	}
	registerSecurityScheme(s.api, sessstore.SessionCookieName)
	s.registerOperations()
	return router, s
}

// machinePathGuard wraps the SPA fallback so machine-facing path prefixes
// answer a plain 404 instead of the HTML shell. An RP probing a sibling of a
// registered endpoint (Grafana fetches {userinfo}/emails when the userinfo
// response carries no email) otherwise parses index.html as JSON and reports
// a decode error far from the real cause. Only paths no route matched reach
// this handler, so a registered endpoint keeps its own response untouched.
func machinePathGuard(spa http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		for _, prefix := range []string{
			"/oauth/", "/oidc/", "/saml/", "/api/", "/avatar/", "/.well-known/",
			"/branding/", "/icon/", "/verify/",
		} {
			if p == prefix[:len(prefix)-1] || strings.HasPrefix(p, prefix) {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
		}
		spa.ServeHTTP(w, r)
	}
}

// signedOutHome sends a reader without a session from `/`, the launcher,
// straight to the sign-in page, instead of loading the app only for its first
// route to send them there. Signing in comes back to `/` by default, so the
// redirect needs no return address. The answer depends on the cookie, so it
// is not cached.
func signedOutHome(spa http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			if sess := authn.SessionFromContext(r.Context()); sess == nil || sess.Data == nil {
				w.Header().Set("Cache-Control", "no-store")
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
		}
		spa.ServeHTTP(w, r)
	}
}

// NewHuma returns a bare huma.API for the openapi subcommand to emit specs
// without running migrations / connecting to the DB.
func NewHuma() huma.API {
	_, s := newRouteTable(nil, nil)
	return s.api
}

func (s *Server) Serve() error {
	// Periodically reap expired revoked_jti rows. PruneExpiredRevokedJTI has no
	// other caller, so without this the denylist (queried on every /userinfo and
	// /introspect) grows unbounded. Launched only from Serve() so tests and the
	// openapi subcommand never start it.
	go s.pruneRevokedJTILoop()
	// Periodically reap expired saml_session rows. The schema's session_id
	// FK ON DELETE CASCADE never fires (sessions are soft-deleted, never hard
	// DELETEd), so without this reaper the table grows unbounded even after SLO
	// and the dedup upsert. Launched only from Serve() (not tests/openapi).
	go s.pruneExpiredSAMLSessionsLoop()
	// Periodically advance decommissioning signing keys past their retire_after
	// horizon to 'retired', which drops them from JWKS / SAML metadata. This is
	// the only caller of ReconcileRetiredSigningKeys; the operation is
	// idempotent and never touches active/pending keys. Launched only from
	// Serve() (not tests/openapi).
	go s.reconcileSigningKeysLoop()
	// Periodically reap expired diagnostic_event rows. These are the curated
	// request-diagnostic records with a seven-day TTL; expired rows are
	// already invisible to lookups (the GetDiagnosticEvent query filters on
	// expires_at > now()), so this reaper is purely for storage reclamation.
	// Launched only from Serve() (not tests/openapi). A nil diagStore
	// (should not happen in production) makes the loop a safe no-op.
	go s.pruneExpiredDiagnosticsLoop()

	// Bind the configured host interface when set (e.g. 127.0.0.1 to listen
	// loopback-only behind a reverse proxy); an empty host keeps the default
	// all-interfaces bind. net.JoinHostPort handles IPv6 literal bracketing.
	addr := fmt.Sprintf(":%d", s.config.Port)
	if s.config.Host != "" {
		addr = net.JoinHostPort(s.config.Host, strconv.Itoa(s.config.Port))
	}
	logx.WithFields(logrus.Fields{"addr": addr}).Info("serving API")
	return newHTTPServer(addr, s.router).ListenAndServe()
}

// pruneRevokedJTILoop deletes expired entries from the revoked_jti denylist once
// at startup and then hourly. A prune error is logged and retried on the next
// tick — it must never crash the server.
func (s *Server) pruneRevokedJTILoop() {
	ctx := context.Background()
	t := time.NewTicker(1 * time.Hour)
	defer t.Stop()
	for {
		if err := s.queries.PruneExpiredRevokedJTI(ctx); err != nil {
			logx.WithContext(ctx).WithError(err).Warn("prune revoked_jti")
		}
		<-t.C
	}
}

// pruneExpiredSAMLSessionsLoop deletes saml_session rows whose not_on_or_after
// horizon has passed, once at startup and then hourly. These rows are the SLO
// binding state; the FK cascade can't reclaim them (sessions are soft-deleted),
// so this age-based reaper is the only unconditional GC for them. A prune error
// is logged and retried on the next tick — it must never crash the server.
func (s *Server) pruneExpiredSAMLSessionsLoop() {
	ctx := context.Background()
	t := time.NewTicker(1 * time.Hour)
	defer t.Stop()
	for {
		if _, err := s.queries.DeleteExpiredSAMLSessions(ctx); err != nil {
			logx.WithContext(ctx).WithError(err).Warn("prune saml_session")
		}
		<-t.C
	}
}

// reconcileSigningKeysLoop flips decommissioning signing keys whose retire_after
// horizon has passed to 'retired', once at startup and then hourly. Retiring a
// key removes it from the published JWKS / SAML metadata set, so this is what
// finally garbage-collects a rotated-out key once its grace window elapses. The
// query is idempotent and never touches active/pending keys; an error is logged
// and retried on the next tick — it must never crash the server.
func (s *Server) reconcileSigningKeysLoop() {
	ctx := context.Background()
	t := time.NewTicker(1 * time.Hour)
	defer t.Stop()
	for {
		n, err := s.queries.ReconcileRetiredSigningKeys(ctx)
		switch {
		case err != nil:
			logx.WithContext(ctx).WithError(err).Warn("reconcile signing keys")
		case n > 0:
			logx.WithContext(ctx).WithFields(logrus.Fields{"retired": n}).Info("reconciled signing keys")
		}
		<-t.C
	}
}

// pruneExpiredDiagnosticsLoop deletes diagnostic_event rows whose expires_at
// has passed, once at startup and then hourly. These rows are curated request-
// diagnostic records with a seven-day TTL; the expires_at > now() filter in
// GetDiagnosticEvent makes expired rows invisible to lookups before the reaper
// deletes them, so this reaper is purely for storage reclamation. A nil
// diagStore (NewHuma / openapi subcommand) is a safe no-op — the loop returns
// immediately. A prune error is logged and retried on the next tick — it must
// never crash the server.
func (s *Server) pruneExpiredDiagnosticsLoop() {
	if s.diagStore == nil {
		return
	}
	ctx := context.Background()
	t := time.NewTicker(1 * time.Hour)
	defer t.Stop()
	for {
		if err := s.diagStore.PruneExpired(ctx); err != nil {
			logx.WithContext(ctx).WithError(err).Warn("prune diagnostic_event")
		}
		<-t.C
	}
}

func registerSecurityScheme(api huma.API, cookieName string) {
	doc := api.OpenAPI()
	if doc.Components == nil {
		doc.Components = &huma.Components{}
	}
	if doc.Components.SecuritySchemes == nil {
		doc.Components.SecuritySchemes = map[string]*huma.SecurityScheme{}
	}
	doc.Components.SecuritySchemes["prohibitorumSession"] = &huma.SecurityScheme{
		Type: "apiKey",
		In:   "cookie",
		Name: cookieName,
	}
	doc.Components.SecuritySchemes["prohibitorumPAT"] = &huma.SecurityScheme{
		Type: "apiKey",
		In:   "header",
		Name: pat.HeaderName,
	}
}

func (s *Server) registerOperations() {
	mgmt := huma.NewGroup(s.api, "/api/prohibitorum")
	admin := contract.AuthRequirement{Kind: contract.AuthAdmin}
	sessionReq := contract.AuthRequirement{Kind: contract.AuthSession}
	publicReq := contract.AuthRequirement{Kind: contract.AuthPublic}
	// browserReq / adminBrowserReq mark routes bound to the browser session
	// (its cookie token or session id) or that issue browser credentials; a PAT
	// caller gets pat_browser_session_required. Add a route here whenever its
	// handler reads sess.Data or sess.Token without a nil guard.
	browserReq := contract.AuthRequirement{Kind: contract.AuthSession, BrowserOnly: true}
	adminBrowserReq := contract.AuthRequirement{Kind: contract.AuthAdmin, BrowserOnly: true}

	// Auth
	registerOp(mgmt, contract.OperationAuthStatus, s.handleAuthStatus, publicReq)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/login/begin", publicReq, s.handleLoginBeginHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/login/complete", publicReq, s.handleLoginCompleteHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/logout", publicReq, s.handleLogoutHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/logout-all", publicReq, s.handleLogoutAllHTTP)
	registerOp(mgmt, contract.OperationListBrowserAccounts, s.handleListBrowserAccounts, publicReq)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/password/begin", publicReq, s.handlePasswordBeginHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/totp/verify", publicReq, s.handleTOTPVerifyHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/recovery-code/verify", publicReq, s.handleRecoveryCodeVerifyHTTP)

	// Account chooser for protocol requests (OIDC, SAML, require-identity).
	registerOp(mgmt, contract.OperationGetAccountChooser, s.handleGetAccountChooser, publicReq)
	registerOp(mgmt, contract.OperationChooseAccount, s.handleChooseAccount, publicReq)
	registerOpHTTP(s.router, "GET", accountChooserContinuePath, publicReq, s.handleAccountChooserContinueHTTP)
	registerOp(mgmt, contract.OperationSwitchConsentAccount, s.handleSwitchConsentAccount, browserReq)

	// federation: upstream OIDC login + /me/identities management
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/auth/federation", publicReq, s.handleListFederationProvidersHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/auth/federation/{slug}/login", publicReq, s.handleFederationLoginHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/auth/federation/{slug}/callback", publicReq, s.handleFederationCallbackHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/auth/federation/{slug}/test/callback", publicReq, s.handleOIDCTestCallbackHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/auth/federation/-/flows/{flow}", publicReq, s.handleFederationFlowGetHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/federation/-/flows/{flow}/prepare", publicReq, withFederationFlowBodyControls(s.handleFederationFlowPrepareHTTP))
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/federation/-/flows/{flow}/verify", publicReq, withFederationFlowBodyControls(s.handleFederationFlowVerifyHTTP))
	registerOpHTTP(s.router, "GET", "/verify/vrchat/{proof}", publicReq, s.handleVRChatProofHTTP)
	// /welcome confirmation step for first-time (unconfirmed) federated identities.
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/auth/federation/-/confirm", publicReq, s.handleFederationConfirmGet)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/federation/-/confirm", publicReq, s.handleFederationConfirmPost)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/federation/-/confirm/decline", publicReq, s.handleFederationConfirmDecline)

	// Enrollment
	registerOp(mgmt, contract.OperationPreviewEnrollment, s.handlePreviewEnrollment, publicReq)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/enrollments/{token}/register/begin", publicReq, s.handleEnrollmentBeginHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/enrollments/{token}/register/complete", publicReq, s.handleEnrollmentCompleteHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/enrollments/{token}/password-totp/verify", publicReq, s.handleEnrollmentPasswordTOTPVerifyHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/enrollments/{token}/start-federation", publicReq, s.handleEnrollmentStartFederationHTTP)

	// /me
	registerOp(mgmt, contract.OperationGetMe, s.handleGetMe, sessionReq)
	registerOp(mgmt, contract.OperationUpdateMe, s.handleUpdateMe, sessionReq)
	registerOp(mgmt, contract.OperationGetMyPreferences, s.handleGetMyPreferences, sessionReq)
	registerOp(mgmt, contract.OperationUpdateMyPreferences, s.handleUpdateMyPreferences, sessionReq)
	registerOp(mgmt, contract.OperationGetMyFactors, s.handleGetMyFactors, sessionReq)
	registerOp(mgmt, contract.OperationListMyCredentials, s.handleListMyCredentials, sessionReq)
	registerSudoOp(s, mgmt, contract.OperationDeleteMyCredential, s.handleDeleteMyCredential, sessionReq)
	registerOp(mgmt, contract.OperationRenameMyCredential, s.handleRenameMyCredential, sessionReq)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/credentials/register/begin", browserReq, s.handleAddCredentialBeginHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/credentials/register/complete", browserReq, s.handleAddCredentialCompleteHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/password-totp/verify", sessionReq, s.handleMePasswordTOTPVerifyHTTP)
	registerOp(mgmt, contract.OperationListMySessions, s.handleListMySessions, sessionReq)
	registerOp(mgmt, contract.OperationRevokeMySession, s.handleRevokeMySession, sessionReq)
	registerOp(mgmt, contract.OperationRevokeMyOtherSessions, s.handleRevokeMyOtherSessions, sessionReq)
	registerOp(mgmt, contract.OperationListMyTokens, s.handleListMyTokens, sessionReq)
	registerSudoOp(s, mgmt, contract.OperationCreateMyToken, s.handleCreateMyToken, sessionReq)
	registerSudoOp(s, mgmt, contract.OperationRevokeMyToken, s.handleRevokeMyToken, sessionReq)
	registerOp(mgmt, contract.OperationListMyTokenApps, s.handleListMyTokenApps, sessionReq)
	registerOp(mgmt, contract.OperationListMyApps, s.handleListMyApps, sessionReq)
	registerOp(mgmt, contract.OperationLaunchMySAMLApp, s.handleLaunchMySAMLApp, browserReq)
	registerOp(mgmt, contract.OperationListMyConsent, s.handleListMyConsent, sessionReq)
	registerOp(mgmt, contract.OperationRevokeConsent, s.handleRevokeMyConsent, sessionReq)

	// Consent app API (OIDC consent UI context + decision).
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/consent", browserReq, s.handleConsentContextHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/consent", browserReq, s.handleConsentDecisionHTTP)

	// SAML advisory consent (UI context + decision), mirroring the OIDC pair.
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/saml-consent", browserReq, s.handleSAMLConsentContextHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/saml-consent", browserReq, s.handleSAMLConsentDecisionHTTP)

	// Sudo
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/me/sudo/methods", browserReq, s.handleSudoMethodsHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/sudo/begin", browserReq, s.handleSudoBeginHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/sudo/complete", browserReq, s.handleSudoCompleteHTTP)

	// Public branding: SPA boot config + icon image.
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/config", publicReq, s.handleGetPublicConfigHTTP)
	registerOpHTTP(s.router, "GET", "/branding/icon", publicReq, s.handleGetBrandingIconHTTP)
	registerOpHTTP(s.router, "GET", "/branding/login-images/{id}", publicReq, s.handleGetLoginImageHTTP)
	registerOpHTTP(s.router, "GET", "/branding/wallpaper", publicReq, s.handleGetWallpaperHTTP)
	// Pictures the server downloads itself (Pixabay's terms forbid
	// hotlinking); served from this site with the source named in the path.
	registerOpHTTP(s.router, "GET", "/branding/wallpaper/images/{source}/{id}", publicReq, s.handleGetWallpaperImageHTTP)
	registerOpHTTP(s.router, "GET", "/icon/{kind}/{id}", publicReq, s.handleGetEntityIconHTTP)

	// Native Traefik ForwardAuth (see docs/forward-auth.md). The verify endpoint
	// is the middleware target; the callback is routed by the operator on each
	// protected domain to plant the per-domain forward-auth cookie. Both public.
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/forward-auth/verify", publicReq, s.oidcOP.HandleForwardAuthVerify)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/forward-auth/login-context", publicReq, s.oidcOP.HandleForwardAuthLoginContext)
	// An application sends the user here when it needs an identity from one of
	// its listed providers (PHB-129). A browser navigation, not a JSON API.
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/require-identity", publicReq, s.oidcOP.HandleRequireIdentity)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/require-identity/{ticket}", browserReq, s.handleRequireIdentityRequestHTTP)
	s.router.Get(oidcop.ForwardAuthPathPrefix+"/callback", s.oidcOP.HandleForwardAuthCallback)
	// Sign-out: the protected-domain sign_out clears the per-domain cookie + KV
	// session, then bounces to the IdP-domain sso-logout (which terminates the
	// SSO session and redirects back only to a validated forward-auth host).
	s.router.Get(oidcop.ForwardAuthPathPrefix+"/sign_out", s.oidcOP.HandleForwardAuthSignOut)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/forward-auth/sso-logout", publicReq, s.handleForwardAuthSSOLogoutHTTP)

	// Avatar list, upload/delete (self), source selection, and public fetch.
	registerOp(mgmt, contract.OperationGetMyAvatar, s.handleGetMyAvatar, sessionReq)
	registerOpHTTP(s.router, "PUT", "/api/prohibitorum/me/avatar", sessionReq, s.handlePutAvatarHTTP)
	registerOpHTTP(s.router, "PUT", "/api/prohibitorum/me/avatar/selection", sessionReq, s.handlePutAvatarSelectionHTTP)
	registerOpHTTP(s.router, "DELETE", "/api/prohibitorum/me/avatar", sessionReq, s.handleDeleteAvatarHTTP)
	registerOpHTTP(s.router, "GET", "/avatar/{subject}", contract.AuthRequirement{Kind: contract.AuthPublic}, s.handleGetAvatarHTTP)

	// /me sensitive endpoints.
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/password/set", sessionReq, s.handleMePasswordSetHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/totp/verify", sessionReq, s.handleMeTOTPVerifyHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/recovery-codes/regenerate", sessionReq, s.handleMeRegenerateRecoveryCodesHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/auth/revoke-password-totp", sessionReq, s.handleMeRevokePwdTOTPHTTP)

	// /me/identities — upstream OIDC identity linkage. Sudo gating
	// lives inside the handlers, not at the route layer.
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/me/identities", sessionReq, s.handleMeIdentitiesListHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/identities/{id}/unlink", sessionReq, s.handleMeIdentitiesUnlinkHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/identities/link/{slug}/begin", browserReq, s.handleMeIdentitiesLinkBeginHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/me/identities/link/{slug}/callback", browserReq, s.handleMeIdentitiesLinkCallbackHTTP)

	// Device pairing
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/devices/pair/begin", publicReq, s.handlePairBeginHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/auth/devices/pair/status", publicReq, s.handlePairStatusHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/auth/devices/pair/complete", publicReq, s.handlePairCompleteHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/me/devices/pair/lookup", browserReq, s.handlePairLookupHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/devices/pair/cancel", browserReq, s.handlePairCancelHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/me/devices/pair/approve", browserReq, s.handlePairApproveHTTP)

	// /me/emails — local account addresses (PHB-148). None of these require
	// sudo: adding, verifying, and choosing the primary is ordinary
	// self-service, and the code ceremony is session-bound per address.
	registerOp(mgmt, contract.OperationListMyEmails, s.handleListMyEmails, sessionReq)
	registerOp(mgmt, contract.OperationAddMyEmail, s.handleAddMyEmail, sessionReq)
	registerOp(mgmt, contract.OperationSendMyEmailCode, s.handleSendMyEmailCode, sessionReq)
	registerOp(mgmt, contract.OperationVerifyMyEmail, s.handleVerifyMyEmail, sessionReq)
	registerOp(mgmt, contract.OperationSetMyEmailPrimary, s.handleSetMyEmailPrimary, sessionReq)
	registerOp(mgmt, contract.OperationDeleteMyEmail, s.handleDeleteMyEmail, sessionReq)

	// Admin: audit events (read-only, filterable, keyset-paginated)
	registerOp(mgmt, contract.OperationListAuditEvents, s.handleListAuditEvents, admin)

	// Admin: request-diagnostic lookup (exact-ID, read-only, rate-limited,
	// audited). No list/bulk route — enumeration is impossible by design.
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/diagnostics/{requestId}", admin, s.handleAdminDiagnosticLookupHTTP)

	// Admin: accounts + invitations
	registerOp(mgmt, contract.OperationListAccounts, s.handleListAccounts, admin)
	registerOp(mgmt, contract.OperationGetAccount, s.handleGetAccount, admin)
	registerOp(mgmt, contract.OperationListAccountIdentities, s.handleListAccountIdentities, admin)
	// DeleteAccount (irreversible) and reissue-enrollment (mints a link that can
	// add a passkey to the account) are fresh-sudo gated. UpdateAccount asks for
	// sudo inside the handler, only when the role changes. Disabling an account,
	// revoking another account's passkeys, tokens or sessions, and creating or
	// revoking invitations are ordinary admin actions — admin auth only.
	registerOp(mgmt, contract.OperationUpdateAccount, s.handleUpdateAccount, admin)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/accounts/set-disabled", admin, s.handleSetAccountDisabledHTTP)
	registerSudoOp(s, mgmt, contract.OperationDeleteAccount, s.handleDeleteAccount, admin)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/accounts/credentials/delete", admin, s.handleDeleteAccountCredentialHTTP)
	registerOp(mgmt, contract.OperationListAccountCredentials, s.handleListAccountCredentials, admin)
	registerOp(mgmt, contract.OperationListAccountSessions, s.handleListAccountSessions, admin)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/accounts/{id}/sessions/revoke", admin, s.handleRevokeAccountSessionHTTP)
	registerOp(mgmt, contract.OperationListAccountTokens, s.handleListAccountTokens, admin)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/accounts/tokens/revoke", admin, s.handleRevokeAccountTokenHTTP)
	registerOp(mgmt, contract.OperationRevokeAccountSessions, s.handleRevokeAccountSessions, admin)
	registerSudoOp(s, mgmt, contract.OperationReissueEnrollment, s.handleReissueEnrollment, admin)
	// Lifting a lock re-opens guessing against the account, so it takes sudo.
	registerOp(mgmt, contract.OperationListAccountSignInLocks, s.handleListAccountSignInLocks, admin)
	registerSudoOp(s, mgmt, contract.OperationClearAccountSignInLocks, s.handleClearAccountSignInLocks, admin)
	registerOp(mgmt, contract.OperationCreateInvitation, s.handleCreateInvitation, admin)
	registerOp(mgmt, contract.OperationListInvitations, s.handleListInvitations, admin)
	registerOp(mgmt, contract.OperationRevokeInvitation, s.handleRevokeInvitation, admin)

	// Admin: account email addresses (PHB-148) — assertion, primary, removal.
	// A verified address is an identity applications match on, so a write that
	// asserts, promotes or removes one takes sudo (PHB-205): verify and primary
	// always do; add and delete check inside the handler, since adding or
	// removing an unverified address hands nothing over.
	registerOp(mgmt, contract.OperationListAccountEmails, s.handleListAccountEmails, admin)
	registerOp(mgmt, contract.OperationAddAccountEmail, s.handleAddAccountEmail, admin)
	registerSudoOp(s, mgmt, contract.OperationVerifyAccountEmail, s.handleVerifyAccountEmail, admin)
	registerSudoOp(s, mgmt, contract.OperationSetAccountEmailPrimary, s.handleSetAccountEmailPrimary, admin)
	registerOp(mgmt, contract.OperationDeleteAccountEmail, s.handleDeleteAccountEmail, admin)
	// Admin: instance-branding settings (name + icon)
	s.registerAdminBodyOpHTTP(s.router, "PUT", "/api/prohibitorum/admin/settings", admin, s.handlePutInstanceNameHTTP)
	s.registerAdminBodyOpHTTP(s.router, "PUT", "/api/prohibitorum/admin/settings/maintenance", admin, s.handlePutMaintenanceHTTP)

	// Admin: outbound-mail settings (read-only view + test send) (PHB-148).
	registerOp(mgmt, contract.OperationGetMailSettings, s.handleGetMailSettings, admin)
	registerOp(mgmt, contract.OperationSendTestMail, s.handleSendTestMail, admin)
	registerOpHTTP(s.router, "PUT", "/api/prohibitorum/admin/settings/icon", admin, s.handlePutInstanceIconHTTP)
	s.registerAdminBodyOpHTTP(s.router, "DELETE", "/api/prohibitorum/admin/settings/icon", admin, s.handleDeleteInstanceIconHTTP)
	// Admin: sign-in page appearance, picture-service keys, preview wallpaper, background images
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/admin/settings/login-appearance", admin, s.handleGetLoginAppearanceHTTP)
	s.registerAdminBodyOpHTTP(s.router, "PUT", "/api/prohibitorum/admin/settings/login-appearance", admin, s.handlePutLoginAppearanceHTTP)
	s.registerAdminBodyOpHTTP(s.router, "DELETE", "/api/prohibitorum/admin/settings/login-appearance/unsplash-key", admin, s.handleDeleteUnsplashKeyHTTP)
	s.registerAdminBodyOpHTTP(s.router, "DELETE", "/api/prohibitorum/admin/settings/login-appearance/pixabay-key", admin, s.handleDeletePixabayKeyHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/admin/settings/login-appearance/wallpaper", admin, s.handleGetWallpaperPreviewHTTP)
	registerOpHTTP(s.router, "POST", "/api/prohibitorum/admin/settings/login-images", admin, s.handlePostLoginImageHTTP)
	s.registerAdminBodyOpHTTP(s.router, "DELETE", "/api/prohibitorum/admin/settings/login-images/{id}", admin, s.handleDeleteLoginImageHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/admin/settings/client-ip", admin, s.handleGetClientIPHTTP)
	s.registerAdminBodyOpHTTP(s.router, "PUT", "/api/prohibitorum/admin/settings/client-ip", admin, s.handlePutClientIPHTTP)

	// Admin: signing-key lifecycle management
	registerOp(mgmt, contract.OperationListSigningKeys, s.handleListSigningKeys, admin)
	s.registerSudoOpHTTP(s.router, "POST", "/api/prohibitorum/signing-keys/generate", admin, s.handleGenerateSigningKeyHTTP)
	s.registerSudoOpHTTP(s.router, "POST", "/api/prohibitorum/signing-keys/{kid}/activate", admin, s.handleActivateSigningKeyHTTP)
	s.registerSudoOpHTTP(s.router, "POST", "/api/prohibitorum/signing-keys/{kid}/retire", admin, s.handleRetireSigningKeyHTTP)

	// Admin: OIDC application management
	registerOp(mgmt, contract.OperationListOIDCApplications, s.handleListOIDCApplications, sessionReq)
	registerOp(mgmt, contract.OperationGetOIDCApplication, s.handleGetOIDCApplication, sessionReq)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/oidc-applications", admin, s.handleCreateOIDCApplicationHTTP)
	s.registerAdminBodyOpHTTP(s.router, "PUT", "/api/prohibitorum/oidc-applications/{clientId}", sessionReq, s.handleUpdateOIDCApplicationHTTP)
	s.registerAdminBodyOpHTTP(s.router, "PUT", "/api/prohibitorum/oidc-applications/{clientId}/identity-projection", sessionReq, s.handleUpdateOIDCIdentityProjectionHTTP)
	s.registerSudoOpHTTP(s.router, "POST", "/api/prohibitorum/oidc-applications/rotate-secret", sessionReq, s.handleRotateOIDCApplicationSecretHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/oidc-applications/set-disabled", sessionReq, s.handleSetOIDCApplicationDisabledHTTP)
	s.registerSudoOpHTTP(s.router, "POST", "/api/prohibitorum/oidc-applications/delete", sessionReq, s.handleDeleteOIDCApplicationHTTP)
	// Scoped managers are admin-visible and admin-managed.
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/oidc-applications/{clientId}/managers", admin, s.handleListOIDCApplicationManagersHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/oidc-applications/{clientId}/managers", admin, s.handleAssignOIDCApplicationManagerHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/oidc-applications/{clientId}/managers/remove", admin, s.handleRemoveOIDCApplicationManagerHTTP)

	// Admin: forward-auth application management. A forward-auth app is an
	// oidc_client with forward_auth_enabled=true, presented as its own section
	// and excluded from the OIDC-applications list. Policy lives solely in the
	// managed-application workspace.
	registerOp(mgmt, contract.OperationListForwardAuthApps, s.handleListForwardAuthApps, sessionReq)
	registerOp(mgmt, contract.OperationGetForwardAuthApp, s.handleGetForwardAuthApp, sessionReq)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/forward-auth-apps", admin, s.handleCreateForwardAuthAppHTTP)
	s.registerAdminBodyOpHTTP(s.router, "PUT", "/api/prohibitorum/forward-auth-apps/{clientId}", sessionReq, s.handleUpdateForwardAuthAppHTTP)
	s.registerAdminBodyOpHTTP(s.router, "PUT", "/api/prohibitorum/forward-auth-apps/{clientId}/identity-projection", sessionReq, s.handleUpdateForwardAuthIdentityProjectionHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/forward-auth-apps/set-disabled", sessionReq, s.handleSetForwardAuthAppDisabledHTTP)
	s.registerSudoOpHTTP(s.router, "POST", "/api/prohibitorum/forward-auth-apps/delete", sessionReq, s.handleDeleteForwardAuthAppHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/forward-auth-apps/{clientId}/managers", admin, s.handleListForwardAuthAppManagersHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/forward-auth-apps/{clientId}/managers", admin, s.handleAssignForwardAuthAppManagerHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/forward-auth-apps/{clientId}/managers/remove", admin, s.handleRemoveForwardAuthAppManagerHTTP)

	// Admin: identity provider management
	registerOp(mgmt, contract.OperationListIdentityProviders, s.handleListIdentityProviders, admin)
	registerOp(mgmt, contract.OperationGetIdentityProvider, s.handleGetIdentityProvider, admin)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/identity-providers/{slug}/effective-config", admin, s.handleOIDCEffectiveConfigHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/identity-providers/{slug}/tests", adminBrowserReq, s.handleOIDCTestStartHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/identity-providers/{slug}/tests/latest", adminBrowserReq, s.handleOIDCTestLatestHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/identity-providers/{slug}/tests/{id}", adminBrowserReq, s.handleOIDCTestGetHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/identity-providers/{slug}/tests/{id}/complete", adminBrowserReq, s.handleOIDCTestCompleteHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/identity-providers", admin, s.handleCreateIdentityProviderHTTP)
	// A provider's configuration decides which upstream accounts sign in as
	// the local accounts linked to it, so every edit takes sudo (PHB-200).
	s.registerSudoOpHTTP(s.router, "PUT", "/api/prohibitorum/identity-providers/{slug}", admin, s.handleUpdateIdentityProviderHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/identity-providers/rotate-secret", admin, s.handleRotateIdentityProviderSecretHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/identity-providers/set-disabled", admin, s.handleSetIdentityProviderDisabledHTTP)
	s.registerSudoOpHTTP(s.router, "POST", "/api/prohibitorum/identity-providers/delete", admin, s.handleDeleteIdentityProviderHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/identity-providers/{slug}/operator-session/start", adminBrowserReq, s.handleVRChatOperatorStartHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/identity-providers/{slug}/operator-session/verify", adminBrowserReq, s.handleVRChatOperatorVerifyHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/identity-providers/{slug}/operator-session/validate", adminBrowserReq, s.handleVRChatOperatorValidateHTTP)

	// Admin: SAML application management
	registerOp(mgmt, contract.OperationListSAMLApplications, s.handleListSAMLApplications, sessionReq)
	registerOp(mgmt, contract.OperationGetSAMLApplication, s.handleGetSAMLApplication, sessionReq)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/saml-applications", admin, s.handleCreateSAMLApplicationHTTP)
	s.registerAdminBodyOpHTTP(s.router, "PUT", "/api/prohibitorum/saml-applications/{id}", sessionReq, s.handleUpdateSAMLApplicationHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/saml-applications/{id}/reingest-metadata", sessionReq, s.handleReingestSAMLApplicationHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/saml-applications/set-disabled", sessionReq, s.handleSetSAMLApplicationDisabledHTTP)
	s.registerSudoOpHTTP(s.router, "POST", "/api/prohibitorum/saml-applications/delete", sessionReq, s.handleDeleteSAMLApplicationHTTP)
	registerOpHTTP(s.router, "GET", "/api/prohibitorum/saml-applications/{id}/managers", admin, s.handleListSAMLApplicationManagersHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/saml-applications/{id}/managers", admin, s.handleAssignSAMLApplicationManagerHTTP)
	s.registerAdminBodyOpHTTP(s.router, "POST", "/api/prohibitorum/saml-applications/{id}/managers/remove", admin, s.handleRemoveSAMLApplicationManagerHTTP)

	// Admin: per-entity icon upload/remove (app & provider icons). PUT takes a
	// raw image body (the JSON body controls would reject it); DELETE carries
	// the JSON body controls. Neither needs sudo. Mirrors the instance-icon
	// pattern.
	registerOpHTTP(s.router, "PUT", "/api/prohibitorum/oidc-applications/{clientId}/icon", sessionReq, s.handlePutOIDCAppIconHTTP)
	s.registerAdminBodyOpHTTP(s.router, "DELETE", "/api/prohibitorum/oidc-applications/{clientId}/icon", sessionReq, s.handleDeleteOIDCAppIconHTTP)
	registerOpHTTP(s.router, "PUT", "/api/prohibitorum/forward-auth-apps/{clientId}/icon", sessionReq, s.handlePutForwardAuthAppIconHTTP)
	s.registerAdminBodyOpHTTP(s.router, "DELETE", "/api/prohibitorum/forward-auth-apps/{clientId}/icon", sessionReq, s.handleDeleteForwardAuthAppIconHTTP)
	registerOpHTTP(s.router, "PUT", "/api/prohibitorum/saml-applications/{id}/icon", sessionReq, s.handlePutSAMLAppIconHTTP)
	s.registerAdminBodyOpHTTP(s.router, "DELETE", "/api/prohibitorum/saml-applications/{id}/icon", sessionReq, s.handleDeleteSAMLAppIconHTTP)
	registerOpHTTP(s.router, "PUT", "/api/prohibitorum/identity-providers/{slug}/icon", admin, s.handlePutIdentityProviderIconHTTP)
	s.registerAdminBodyOpHTTP(s.router, "DELETE", "/api/prohibitorum/identity-providers/{slug}/icon", admin, s.handleDeleteIdentityProviderIconHTTP)

	// Delegated application policy management is also the global admin's access
	// workspace: the same handlers grant admin authority without retaining a
	// second global group or access API.
	s.registerManagedApplicationRoutes(s.router)
	s.registerGlobalGroupRoutes(s.router)

	// OIDC OP — full surface. Discovery and JWKS are public. Authorize
	// benefits from the global LoadSession middleware (already installed on
	// the router) so that authn.SessionFromContext works inside the handler.
	// Token, userinfo (GET+POST per OIDC spec), introspect, revoke, and
	// logout are public endpoints that perform their own bearer/client auth.
	// The machine endpoints (discovery, JWKS, token, revoke, introspect,
	// userinfo) never read the session cookie — each authenticates via client
	// credentials, PKCE, or a bearer token carried in the request — so they
	// carry permissive CORS headers for browser apps and answer preflights.
	// Authorize, logout, forward-auth and SAML are full-page browser
	// redirects/form posts, not fetch targets, and stay without CORS.
	s.router.Get("/.well-known/openid-configuration", oidcop.CORS(s.oidcOP.HandleDiscovery))
	s.router.Options("/.well-known/openid-configuration", oidcop.Preflight("GET"))
	s.router.Get("/oauth/jwks", oidcop.CORS(s.oidcOP.HandleJWKS))
	s.router.Options("/oauth/jwks", oidcop.Preflight("GET"))
	s.router.Get("/oauth/authorize", s.oidcOP.HandleAuthorize)
	// Where the browser collects a redirect authorize held for it when the
	// dashboard followed the hop itself (navigationMW).
	s.router.Get(handoffPath, s.handleNavigationHandoff)
	s.router.Post("/oauth/token", oidcop.CORS(s.oidcOP.HandleToken))
	s.router.Options("/oauth/token", oidcop.Preflight("POST"))
	s.router.Get("/oauth/userinfo", oidcop.CORS(s.oidcOP.HandleUserinfo))
	s.router.Post("/oauth/userinfo", oidcop.CORS(s.oidcOP.HandleUserinfo))
	s.router.Options("/oauth/userinfo", oidcop.Preflight("GET, POST"))
	s.router.Post("/oauth/introspect", oidcop.CORS(s.oidcOP.HandleIntrospect))
	s.router.Options("/oauth/introspect", oidcop.Preflight("POST"))
	s.router.Post("/oauth/revoke", oidcop.CORS(s.oidcOP.HandleRevoke))
	s.router.Options("/oauth/revoke", oidcop.Preflight("POST"))
	s.router.Get("/oidc/logout", s.oidcOP.HandleLogout)
	s.router.Get("/saml/metadata", s.samlIdP.HandleMetadata)
	// SSO-in accepts both bindings — HandleSSO/parseAuthnRequest dispatches on
	// the request method: GET decodes a HTTP-Redirect AuthnRequest from the
	// query string; POST decodes a HTTP-POST (enveloped-signature) AuthnRequest
	// from the form. Both are advertised in IdP metadata.
	s.router.Get("/saml/sso", s.samlIdP.HandleSSO)
	s.router.Post("/saml/sso", s.samlIdP.HandleSSO)
	// IdP-initiated (unsolicited) SSO app-launcher (spec D11): emits an
	// unsolicited Response to the SP's default ACS, gated by the per-SP
	// allow_idp_initiated opt-in.
	s.router.Get("/saml/sso/init", s.samlIdP.HandleIdPInitiated)
	// Consent resume: completes a login after the advisory consent screen is
	// approved, emitting the assertion from the stashed (gate-validated) issue
	// context — works for every binding, including POST-binding SP-initiated SSO.
	s.router.Get("/saml/sso/resume", s.samlIdP.HandleConsentResume)
	s.router.Get("/saml/slo", s.samlIdP.HandleSLO)
	s.router.Post("/saml/slo", s.samlIdP.HandleSLO)

	// The SPA fallback is the router's NotFound: registered routes above keep
	// their own responses, and machinePathGuard keeps unknown machine-facing
	// paths from answering HTML.
	s.router.NotFound(machinePathGuard(signedOutHome(s.webUIHandler)))
}
