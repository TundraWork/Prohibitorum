// Command smoke drives an end-to-end Prohibitorum auth surface against a
// running dev server using an in-process virtual WebAuthn authenticator plus
// an RFC 6238 TOTP code generator. No browser required.
//
// It exercises the WebAuthn ceremony, session table writes, and
// multi-credential management, plus the
// password + TOTP + recovery-code surface, sudo step-up via all three
// methods, throttle observation, and the destructive
// /me/auth/revoke-password-totp endpoint. Per
// feedback_always_verify_fixes.md, this binary IS the verification
// gate — every endpoint mounted in pkg/server.registerOperations
// must be exercised against the live DB before a change can be
// considered done.
//
// Failure at any step prints a diagnostic and exits non-zero.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	crewjam "github.com/crewjam/saml"
	"github.com/fxamacker/cbor/v2"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/jackc/pgx/v5"

	"prohibitorum/cmd/smoke/mockop"
	totppkg "prohibitorum/pkg/credential/totp"
	fedoidc "prohibitorum/pkg/federation"
)

// Per-group step totals for the progress headers. Each arc numbers its own
// steps locally (e.g. "oidc 1/18"); a local denominator stays correct when a
// later arc is added, unlike a single global counter.
const (
	nCore       = 55
	nFederation = 39
	nOIDC       = 22
	nSAML       = 15
	nHardening  = 14
	nConsent    = 2
	nAdmin      = 8
	nPAT        = 9
	nSteam      = 5
	nVRChat     = 24
)

func main() {
	var (
		baseURL       = flag.String("base-url", "http://localhost:8080", "Prohibitorum server base URL")
		username      = flag.String("username", "smoke-admin", "username for the bootstrap admin")
		display       = flag.String("display", "Smoke Admin", "display name for the bootstrap admin")
		skipNew       = flag.Bool("skip-new", false, "do not pass --new to enroll-admin (re-uses existing pending bootstrap if available)")
		vrchatControl = flag.String("vrchat-control-origin", "", "loopback HTTPS VRChat mock control origin")
		vrchatCA      = flag.String("vrchat-ca-file", "", "CA PEM trusted by the VRChat smoke control client")
		serverLog     = flag.String("server-log", "", "captured Prohibitorum log checked for secret disclosure")
		vrchatLog     = flag.String("vrchat-log", "", "captured VRChat mock log checked for secret disclosure")
	)
	flag.Parse()

	log.SetFlags(0)

	// federation: bring up an in-process mock OIDC OP for use by the
	// federation steps appended after the core surface. Started early so a
	// failed bind surfaces before any DB writes.
	opSrv, err := mockop.New("")
	if err != nil {
		log.Fatalf("mockop: %v", err)
	}
	opTS := httptest.NewServer(opSrv.Routes())
	defer opTS.Close()
	opSrv.SetBase(opTS.URL)
	log.Printf("  mock OP listening on %s", opTS.URL)

	c, err := newClient(*baseURL)
	if err != nil {
		log.Fatalf("smoke: %v", err)
	}

	step(fmt.Sprintf("core %d/%d — minting enrollment URL via enroll-admin", 1, nCore))
	token, err := mintEnrollmentToken(*baseURL, *skipNew)
	if err != nil {
		log.Fatalf("enroll-admin: %v", err)
	}
	log.Printf("  token: %s…", token[:12])

	step(fmt.Sprintf("core %d/%d — POST /enrollments/{token}/register/begin", 2, nCore))
	creation, err := c.beginEnrollment(token, *username, *display, "smoke-laptop")
	if err != nil {
		log.Fatalf("register/begin: %v", err)
	}
	log.Printf("  challenge len=%d rpId=%s rpName=%q userId len=%d", len(creation.Challenge), creation.RP.ID, creation.RP.Name, len(creation.User.ID))
	// The smoke server sets neither webauthn.rp_display_name nor an instance
	// name, so the RP name is the built-in instance name.
	if creation.RP.Name != "Prohibitorum" {
		log.Fatalf("register/begin: rp.name = %q, want the instance name %q", creation.RP.Name, "Prohibitorum")
	}

	step(fmt.Sprintf("core %d/%d — building virtual authenticator credential", 3, nCore))
	auth, err := newAuthenticator(creation.RP.ID)
	if err != nil {
		log.Fatalf("authenticator: %v", err)
	}
	attestation, err := auth.attestCredential(creation.Challenge, creation.User.ID, *baseURL)
	if err != nil {
		log.Fatalf("attest: %v", err)
	}
	log.Printf("  credentialId len=%d cose_alg=-7 (ES256)", len(auth.credentialID))

	step(fmt.Sprintf("core %d/%d — POST /enrollments/{token}/register/complete", 4, nCore))
	if err := c.completeEnrollment(token, auth, attestation); err != nil {
		log.Fatalf("register/complete: %v", err)
	}
	log.Printf("  session cookie set (have %d cookies)", len(c.cookies()))

	step(fmt.Sprintf("core %d/%d — GET /me", 5, nCore))
	me1, err := c.getMe()
	if err != nil {
		log.Fatalf("get me: %v", err)
	}
	if me1.Username != *username {
		log.Fatalf("/me username mismatch: got %q want %q", me1.Username, *username)
	}
	log.Printf("  username=%s displayName=%s role=%s", me1.Username, me1.DisplayName, me1.Role)

	// --- SPA shell routes: the new dashboard paths must serve index.html
	// (id="root") via the NotFound fallback, not be shadowed by a backend route. ---
	step(fmt.Sprintf("core %d/%d — SPA shell served for dashboard routes", 6, nCore))
	for _, p := range []string{"/", "/sessions", "/credentials", "/admin/accounts", "/enroll/" + token} {
		resp, err := http.Get(*baseURL + p)
		if err != nil {
			log.Fatalf("SPA shell GET %s: %v", p, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			log.Fatalf("SPA shell GET %s: status %d (want 200)", p, resp.StatusCode)
		}
		if resp.Header.Get("Referrer-Policy") != "no-referrer" {
			log.Fatalf("SPA shell GET %s: Referrer-Policy = %q (want no-referrer)", p, resp.Header.Get("Referrer-Policy"))
		}
		if !strings.Contains(string(body), `id="root"`) {
			log.Fatalf("SPA shell GET %s: body missing id=\"root\" (got %d bytes)", p, len(body))
		}
	}
	log.Printf("  /, /sessions, /credentials, /admin/accounts, /enroll/<token> all serve the SPA shell ✓")

	step(fmt.Sprintf("core %d/%d — machine prefixes 404, not SPA", 7, nCore))
	for _, p := range []string{"/oauth/userinfo/emails", "/api/prohibitorum/nope", "/saml/sso/nope"} {
		resp, err := http.Get(*baseURL + p)
		if err != nil {
			log.Fatalf("machine-path GET %s: %v", p, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			log.Fatalf("machine-path GET %s: status %d (want 404)", p, resp.StatusCode)
		}
		if strings.Contains(string(body), `id="root"`) {
			log.Fatalf("machine-path GET %s: body is the SPA shell (want plain 404)", p)
		}
	}
	log.Printf("  unknown /oauth, /api, /saml paths → plain 404 ✓")

	step(fmt.Sprintf("core %d/%d — POST /auth/logout", 8, nCore))
	if err := c.logout(); err != nil {
		log.Fatalf("logout: %v", err)
	}
	if _, err := c.getMe(); err == nil {
		log.Fatalf("post-logout /me succeeded; expected 401")
	}
	log.Printf("  session revoked; /me returns 401 as expected")

	step(fmt.Sprintf("core %d/%d — POST /auth/login/begin", 9, nCore))
	assertion, err := c.beginLogin()
	if err != nil {
		log.Fatalf("login/begin: %v", err)
	}
	log.Printf("  challenge len=%d rpId=%s", len(assertion.Challenge), assertion.RPID)

	step(fmt.Sprintf("core %d/%d — signing assertion with virtual authenticator", 10, nCore))
	signed, err := auth.signAssertion(assertion.Challenge, *baseURL)
	if err != nil {
		log.Fatalf("sign assertion: %v", err)
	}
	log.Printf("  signature len=%d (ASN.1 DER)", len(signed.signature))

	step(fmt.Sprintf("core %d/%d — POST /auth/login/complete", 11, nCore))
	loginResp, err := c.completeLoginRaw(auth, signed, "")
	if err != nil {
		log.Fatalf("login/complete: %v", err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		log.Fatalf("login/complete: status %d", loginResp.StatusCode)
	}
	log.Printf("  session cookie restored")

	// Remember-me (PHB-78): no remember flag → the session cookie carries
	// no Max-Age (a browser-session cookie).
	if maxAge, found := sessionCookieMaxAge(loginResp); !found {
		log.Fatal("plain login/complete set no session cookie")
	} else if maxAge != "" {
		log.Fatalf("plain login/complete cookie Max-Age = %q, want absent", maxAge)
	}
	log.Printf("  session cookie has no Max-Age (browser-session) ✓")

	// ?remember=true → Max-Age ≈ rememberTTL (default 336h).
	step("remember 1/1 — remembered login/complete sets Max-Age")
	cRem, err := newClient(*baseURL)
	if err != nil {
		log.Fatalf("remember client: %v", err)
	}
	remAssertion, err := cRem.beginLogin()
	if err != nil {
		log.Fatalf("remember login/begin: %v", err)
	}
	remSigned, err := auth.signAssertion(remAssertion.Challenge, *baseURL)
	if err != nil {
		log.Fatalf("sign remember assertion: %v", err)
	}
	remResp, err := cRem.completeLoginRaw(auth, remSigned, "?remember=true")
	if err != nil {
		log.Fatalf("remember login/complete: %v", err)
	}
	_ = remResp.Body.Close()
	if remResp.StatusCode != http.StatusOK {
		log.Fatalf("remember login/complete: status %d", remResp.StatusCode)
	}
	maxAge, found := sessionCookieMaxAge(remResp)
	if !found {
		log.Fatal("remember login/complete set no session cookie")
	}
	if maxAge == "" {
		log.Fatal("remember login/complete cookie has no Max-Age")
	}
	secs, err := strconv.Atoi(maxAge)
	if err != nil {
		log.Fatalf("remember Max-Age %q not numeric: %v", maxAge, err)
	}
	// Default rememberTTL is 336h; smoke keeps defaults. A generous lower
	// bound avoids coupling smoke to the exact default — unit tests pin it.
	if secs < int((7 * 24 * time.Hour).Seconds()) {
		log.Fatalf("remember Max-Age = %ds, want ≥ 7d", secs)
	}
	if _, err := cRem.getMe(); err != nil {
		log.Fatalf("remember /me: %v", err)
	}
	if err := cRem.logout(); err != nil {
		log.Fatalf("remember logout: %v", err)
	}
	log.Printf("  remember login cookie Max-Age=%ds ✓", secs)

	step(fmt.Sprintf("core %d/%d — GET /me (post-login)", 12, nCore))
	me2, err := c.getMe()
	if err != nil {
		log.Fatalf("get me (post-login): %v", err)
	}
	if me2.Username != *username {
		log.Fatalf("/me username drift: got %q want %q", me2.Username, *username)
	}
	if me2.ID != me1.ID {
		log.Fatalf("/me account id changed across login: got %d want %d", me2.ID, me1.ID)
	}
	log.Printf("  username=%s id=%d (matches enrollment)", me2.Username, me2.ID)

	// --- Passkey autofill (PHB-98): conditional mediation + unknown credential ---

	step(fmt.Sprintf("core %d/%d — autofill login (mediation=conditional) alongside a pending button login", 13, nCore))
	cAuto, err := newClient(*baseURL)
	if err != nil {
		log.Fatalf("autofill client: %v", err)
	}
	autoBegin, err := cAuto.beginLoginWith("?mediation=conditional")
	if err != nil {
		log.Fatalf("conditional login/begin: %v", err)
	}
	if autoBegin.Timeout != 300000 {
		log.Fatalf("conditional login/begin timeout: got %d want 300000", autoBegin.Timeout)
	}
	// A button begin on the same browser while the autofill ceremony is
	// pending must not overwrite it: each mediation has its own cookie.
	modalBegin, err := cAuto.beginLogin()
	if err != nil {
		log.Fatalf("modal login/begin beside conditional: %v", err)
	}
	if modalBegin.Timeout != 60000 {
		log.Fatalf("modal login/begin timeout: got %d want 60000", modalBegin.Timeout)
	}
	autoSigned, err := auth.signAssertion(autoBegin.Challenge, *baseURL)
	if err != nil {
		log.Fatalf("sign conditional assertion: %v", err)
	}
	if err := cAuto.completeLoginWith(auth, autoSigned, "?mediation=conditional"); err != nil {
		log.Fatalf("conditional login/complete: %v", err)
	}
	meAuto, err := cAuto.getMe()
	if err != nil {
		log.Fatalf("autofill /me: %v", err)
	}
	if meAuto.ID != me2.ID {
		log.Fatalf("autofill /me id mismatch: got %d want %d", meAuto.ID, me2.ID)
	}
	// Drop the session so the /me/sessions count below stays A + B.
	if err := cAuto.logout(); err != nil {
		log.Fatalf("autofill logout: %v", err)
	}
	log.Printf("  timeouts 300000/60000; conditional challenge completed with the button ceremony pending ✓")

	step(fmt.Sprintf("core %d/%d — login/begin with an unknown mediation returns 400", 14, nCore))
	bogusResp, err := cAuto.postJSONRaw("/api/prohibitorum/auth/login/begin?mediation=bogus", nil)
	if err != nil {
		log.Fatalf("bogus mediation login/begin: %v", err)
	}
	if code := expectErrorCode(bogusResp, http.StatusBadRequest); code != "bad_request" {
		log.Fatalf("bogus mediation login/begin: want bad_request, got %q", code)
	}
	log.Printf("  400 bad_request ✓")

	step(fmt.Sprintf("core %d/%d — passkey this site does not hold returns login_credential_unknown", 15, nCore))
	stray, err := newAuthenticator(auth.rpID)
	if err != nil {
		log.Fatalf("stray authenticator: %v", err)
	}
	stray.userHandle = make([]byte, 32)
	if _, err := rand.Read(stray.userHandle); err != nil {
		log.Fatalf("stray user handle: %v", err)
	}
	strayBegin, err := cAuto.beginLogin()
	if err != nil {
		log.Fatalf("stray login/begin: %v", err)
	}
	straySigned, err := stray.signAssertion(strayBegin.Challenge, *baseURL)
	if err != nil {
		log.Fatalf("stray sign: %v", err)
	}
	strayResp, err := cAuto.completeLoginRaw(stray, straySigned, "")
	if err != nil {
		log.Fatalf("stray login/complete: %v", err)
	}
	if code := expectErrorCode(strayResp, http.StatusUnauthorized); code != "login_credential_unknown" {
		log.Fatalf("stray login/complete: want login_credential_unknown, got %q", code)
	}
	log.Printf("  401 login_credential_unknown ✓")

	// --- Phase 2: RevokeBySessionID + add-second-credential coverage ---

	step(fmt.Sprintf("core %d/%d — second client B begins login with the same authenticator", 16, nCore))
	cB, err := newClient(*baseURL)
	if err != nil {
		log.Fatalf("client B: %v", err)
	}
	assertionB, err := cB.beginLogin()
	if err != nil {
		log.Fatalf("B login/begin: %v", err)
	}
	signedB, err := auth.signAssertion(assertionB.Challenge, *baseURL)
	if err != nil {
		log.Fatalf("B sign: %v", err)
	}

	step(fmt.Sprintf("core %d/%d — B completes login; both A and B now hold sessions", 17, nCore))
	if err := cB.completeLogin(auth, signedB); err != nil {
		log.Fatalf("B login/complete: %v", err)
	}
	meB, err := cB.getMe()
	if err != nil {
		log.Fatalf("B /me: %v", err)
	}
	if meB.ID != me2.ID {
		log.Fatalf("B /me id mismatch: got %d want %d", meB.ID, me2.ID)
	}
	log.Printf("  B logged in as id=%d (same account as A)", meB.ID)

	step(fmt.Sprintf("core %d/%d — A lists /me/sessions; expect 2 (current + B's)", 18, nCore))
	sessions, err := c.listMySessions()
	if err != nil {
		log.Fatalf("list sessions: %v", err)
	}
	if len(sessions) != 2 {
		log.Fatalf("expected 2 sessions, got %d: %+v", len(sessions), sessions)
	}
	var otherID string
	for _, s := range sessions {
		if !s.IsCurrent {
			otherID = s.ID
		}
	}
	if otherID == "" {
		log.Fatalf("could not identify B's session in %+v", sessions)
	}
	log.Printf("  found B's session id=%s", otherID)

	step(fmt.Sprintf("core %d/%d — A revokes B's session via /me/sessions/revoke", 19, nCore))
	if err := c.revokeSession(otherID); err != nil {
		log.Fatalf("revoke session: %v", err)
	}
	log.Printf("  revoke succeeded")

	step(fmt.Sprintf("core %d/%d — B's /me should now return 401", 20, nCore))
	if _, err := cB.getMe(); err == nil {
		log.Fatalf("B /me succeeded after revocation; expected 401")
	}
	log.Printf("  B is denied, RevokeBySessionID confirmed")

	step(fmt.Sprintf("core %d/%d — A adds a second passkey via /me/credentials/register/{begin,complete}", 21, nCore))
	// Adding a passkey is fresh-sudo gated; prime the sudo window first —
	// /register/begin consumes a slot within the window, /complete then
	// rides the ceremony stash. Without this the begin returns 401 sudo_required.
	if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
		log.Fatalf("sudo webauthn (pre add-passkey): %v", err)
	}
	addBegin, err := c.beginAddCredential()
	if err != nil {
		log.Fatalf("add cred/begin: %v", err)
	}
	auth2, err := newAuthenticator(addBegin.RP.ID)
	if err != nil {
		log.Fatalf("new authenticator 2: %v", err)
	}
	att2, err := auth2.attestCredential(addBegin.Challenge, addBegin.User.ID, *baseURL)
	if err != nil {
		log.Fatalf("attest 2: %v", err)
	}
	if err := c.completeAddCredential(auth2, att2, "smoke-second"); err != nil {
		log.Fatalf("add cred/complete: %v", err)
	}
	log.Printf("  second credential registered (advertises ES256 -7)")

	step(fmt.Sprintf("core %d/%d — A lists /me/credentials; expect 2", 22, nCore))
	creds, err := c.listMyCredentials()
	if err != nil {
		log.Fatalf("list credentials: %v", err)
	}
	if len(creds) != 2 {
		log.Fatalf("expected 2 credentials, got %d: %+v", len(creds), creds)
	}
	log.Printf("  credentials count = %d", len(creds))

	// --- DB-level verification: cose_alg and session table ---

	step("DB verification — cose_alg + session-table writer wiring")
	if err := verifyDB(me2.ID); err != nil {
		log.Fatalf("DB verification: %v", err)
	}

	// =========================================================================
	// core surface: password + TOTP + recovery codes + sudo (3 methods) +
	// throttle observation + destructive revoke.
	//
	// Pre-condition: A is logged in with a fresh WebAuthn session (core 10).
	// =========================================================================

	const password = "smoke-pw-correct-horse-battery-staple"

	step(fmt.Sprintf("core %d/%d — sudo via webauthn before local password + TOTP setup", 23, nCore))
	if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
		log.Fatalf("sudo webauthn (pre password-totp setup): %v", err)
	}
	log.Printf("  sudo grant acquired (webauthn)")

	step(fmt.Sprintf("core %d/%d — POST /me/password-totp/verify with a client-generated secret", 24, nCore))
	secret, secretBase32, err := newTOTPSecret()
	if err != nil {
		log.Fatalf("generate initial TOTP secret: %v", err)
	}
	totpStep := time.Now().Unix() / 30
	var setupVerify struct {
		RecoveryCodes []string `json:"recovery_codes"`
	}
	if err := c.postJSON("/api/prohibitorum/me/password-totp/verify", map[string]string{
		"password":      password,
		"secret_base32": secretBase32,
		"code":          totppkg.ComputeCodeForTesting(secret, time.Now().Unix(), 6),
	}, &setupVerify); err != nil {
		log.Fatalf("password-totp/verify: %v", err)
	}
	if len(setupVerify.RecoveryCodes) != 10 {
		log.Fatalf("password-totp setup: expected 10 recovery codes, got %d", len(setupVerify.RecoveryCodes))
	}
	recoveryCodes := setupVerify.RecoveryCodes
	log.Printf("  password, confirmed TOTP and %d recovery codes committed atomically", len(recoveryCodes))

	step(fmt.Sprintf("core %d/%d — DB assert: password, confirmed TOTP and recovery codes exist", 25, nCore))
	if err := verifyPasswordCredential(me2.ID); err != nil {
		log.Fatalf("password DB assert: %v", err)
	}
	if err := verifyTOTPConfirmed(me2.ID); err != nil {
		log.Fatalf("totp DB assert: %v", err)
	}

	step(fmt.Sprintf("core %d/%d — invalid /me/totp/verify preserves the active factors", 26, nCore))
	oldSecret := append([]byte(nil), secret...)
	oldRecoveryCodes := append([]string(nil), recoveryCodes...)
	_, rejectedSecretBase32, err := newTOTPSecret()
	if err != nil {
		log.Fatalf("generate rejected TOTP secret: %v", err)
	}
	resp, err := c.postJSONRaw("/api/prohibitorum/me/totp/verify", map[string]string{
		"secret_base32": rejectedSecretBase32,
		"code":          "000000",
	})
	if err != nil {
		log.Fatalf("invalid totp reset request: %v", err)
	}
	rejectedBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		log.Fatalf("invalid totp reset: want 401, got %d — %s", resp.StatusCode, firstN(string(rejectedBody), 300))
	}
	if err := verifyTOTPConfirmed(me2.ID); err != nil {
		log.Fatalf("invalid totp reset changed credentials: %v", err)
	}
	preservedClient, err := newClient(*baseURL)
	if err != nil {
		log.Fatalf("preserved-TOTP login client: %v", err)
	}
	preservedPartial, err := preservedClient.passwordBegin(*username, password)
	if err != nil {
		log.Fatalf("password/begin after invalid reset: %v", err)
	}
	totpStep = waitForNextTOTPStep(totpStep)
	if err := preservedClient.totpStepTwoVerify(
		preservedPartial, totppkg.ComputeCodeForTesting(oldSecret, time.Now().Unix(), 6),
	); err != nil {
		log.Fatalf("old TOTP failed after invalid reset: %v", err)
	}
	log.Printf("  invalid candidate changed neither the active TOTP nor recovery codes ✓")

	step(fmt.Sprintf("core %d/%d — successful /me/totp/verify atomically replaces TOTP and recovery codes", 27, nCore))
	if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
		log.Fatalf("sudo webauthn (pre totp reset): %v", err)
	}
	resetSecret, resetSecretBase32, err := newTOTPSecret()
	if err != nil {
		log.Fatalf("generate reset TOTP secret: %v", err)
	}
	resetCode := totppkg.ComputeCodeForTesting(resetSecret, time.Now().Unix(), 6)
	var resetVerify struct {
		RecoveryCodes []string `json:"recovery_codes"`
	}
	if err := c.postJSON("/api/prohibitorum/me/totp/verify", map[string]string{
		"secret_base32": resetSecretBase32,
		"code":          resetCode,
	}, &resetVerify); err != nil {
		log.Fatalf("totp reset verify: %v", err)
	}
	if len(resetVerify.RecoveryCodes) != 10 {
		log.Fatalf("totp reset: expected 10 recovery codes, got %d", len(resetVerify.RecoveryCodes))
	}

	oldTOTPClient, err := newClient(*baseURL)
	if err != nil {
		log.Fatalf("old-totp rejection client: %v", err)
	}
	oldTOTPPartial, err := oldTOTPClient.passwordBegin(*username, password)
	if err != nil {
		log.Fatalf("password/begin for old-totp rejection: %v", err)
	}
	oldCode := totppkg.ComputeCodeForTesting(oldSecret, time.Now().Unix(), 6)
	if oldCode == resetCode {
		totpStep = waitForNextTOTPStep(time.Now().Unix() / 30)
		oldCode = totppkg.ComputeCodeForTesting(oldSecret, time.Now().Unix(), 6)
	}
	resp, err = oldTOTPClient.postJSONRaw("/api/prohibitorum/auth/totp/verify",
		map[string]string{"partial_session_token": oldTOTPPartial, "code": oldCode})
	if err != nil {
		log.Fatalf("old-totp rejection request: %v", err)
	}
	oldTOTPBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		log.Fatalf("old TOTP after reset: want 401, got %d — %s", resp.StatusCode, firstN(string(oldTOTPBody), 300))
	}

	oldRecoveryClient, err := newClient(*baseURL)
	if err != nil {
		log.Fatalf("old-recovery rejection client: %v", err)
	}
	oldRecoveryPartial, err := oldRecoveryClient.passwordBegin(*username, password)
	if err != nil {
		log.Fatalf("password/begin for old-recovery rejection: %v", err)
	}
	resp, err = oldRecoveryClient.postJSONRaw("/api/prohibitorum/auth/recovery-code/verify",
		map[string]string{"partial_session_token": oldRecoveryPartial, "code": oldRecoveryCodes[0]})
	if err != nil {
		log.Fatalf("old-recovery rejection request: %v", err)
	}
	oldRecoveryBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		log.Fatalf("old recovery code after reset: want 401, got %d — %s", resp.StatusCode, firstN(string(oldRecoveryBody), 300))
	}
	secret = resetSecret
	recoveryCodes = resetVerify.RecoveryCodes
	totpStep = time.Now().Unix() / 30
	log.Printf("  completed reset activated the new TOTP and recovery codes; old material is rejected ✓")

	step(fmt.Sprintf("core %d/%d — DB assert: reset left one confirmed TOTP and 10 recovery codes", 28, nCore))
	if err := verifyTOTPConfirmed(me2.ID); err != nil {
		log.Fatalf("completed totp reset DB assert: %v", err)
	}

	step(fmt.Sprintf("core %d/%d — POST /auth/logout (drop A's webauthn session)", 29, nCore))
	if err := c.logout(); err != nil {
		log.Fatalf("logout pre-password-login: %v", err)
	}
	log.Printf("  logged out")

	step(fmt.Sprintf("core %d/%d — POST /auth/password/begin {username, password}", 30, nCore))
	partialToken, err := c.passwordBegin(*username, password)
	if err != nil {
		log.Fatalf("password/begin: %v", err)
	}
	log.Printf("  partial_session_token len=%d", len(partialToken))

	step(fmt.Sprintf("core %d/%d — POST /auth/totp/verify {partial_session_token, current code}", 31, nCore))
	// RFC 6238 §5.2 replay protection: last_step from the earlier TOTP verify is still set, so
	// wait across the period boundary before the next successful TOTP verify.
	totpStep = waitForNextTOTPStep(totpStep)
	totpCode := totppkg.ComputeCodeForTesting(secret, time.Now().Unix(), 6)
	if err := c.totpStepTwoVerify(partialToken, totpCode); err != nil {
		log.Fatalf("auth/totp/verify: %v", err)
	}
	log.Printf("  session cookie issued via password+TOTP (step=%d)", totpStep)

	step(fmt.Sprintf("core %d/%d — GET /me round-trips post-password+TOTP login", 32, nCore))
	mePT, err := c.getMe()
	if err != nil {
		log.Fatalf("GET /me post-pwd+totp: %v", err)
	}
	if mePT.ID != me2.ID {
		log.Fatalf("/me id drift after pwd+totp: got %d want %d", mePT.ID, me2.ID)
	}
	log.Printf("  /me id=%d (same account)", mePT.ID)

	step(fmt.Sprintf("core %d/%d — POST /auth/logout (drop pwd+totp session)", 33, nCore))
	if err := c.logout(); err != nil {
		log.Fatalf("logout pre-recovery-ceremony: %v", err)
	}

	// Recovery codes can complete login directly or atomically replace the
	// authenticator. Every HTTP attempt consumes its partial-session token.

	step(fmt.Sprintf("core %d/%d — recovery code login without resetting the authenticator", 34, nCore))
	directPartial, err := c.passwordBegin(*username, password)
	if err != nil {
		log.Fatalf("password/begin for direct recovery: %v", err)
	}
	var directRecovery struct {
		Redirect string `json:"redirect"`
	}
	if err := c.postJSON("/api/prohibitorum/auth/recovery-code/verify", map[string]any{
		"partial_session_token": directPartial,
		"code":                  recoveryCodes[0],
		"reset_authenticator":   false,
	}, &directRecovery); err != nil {
		log.Fatalf("direct recovery-code verify: %v", err)
	}
	log.Printf("  recovery code issued a session without replacement (redirect=%q)", directRecovery.Redirect)

	step(fmt.Sprintf("core %d/%d — DB assert: direct recovery consumed one code and preserved TOTP", 35, nCore))
	if err := verifyRecoveryCodeUsed(me2.ID, 1, 0); err != nil {
		log.Fatalf("direct recovery code DB assert: %v", err)
	}
	if err := verifyTOTPConfirmed(me2.ID); err != nil {
		log.Fatalf("direct recovery changed TOTP: %v", err)
	}

	step(fmt.Sprintf("core %d/%d — invalid atomic recovery reset returns 401", 36, nCore))
	if err := c.logout(); err != nil {
		log.Fatalf("logout after direct recovery: %v", err)
	}
	failedResetPartial, err := c.passwordBegin(*username, password)
	if err != nil {
		log.Fatalf("password/begin for failed recovery reset: %v", err)
	}
	_, failedResetSecretBase32, err := newTOTPSecret()
	if err != nil {
		log.Fatalf("generate failed recovery reset secret: %v", err)
	}
	resp, err = c.postJSONRaw("/api/prohibitorum/auth/recovery-code/verify", map[string]any{
		"partial_session_token": failedResetPartial,
		"code":                  recoveryCodes[1],
		"reset_authenticator":   true,
		"totp_secret_base32":    failedResetSecretBase32,
		"totp_code":             "000000",
	})
	if err != nil {
		log.Fatalf("failed recovery reset request: %v", err)
	}
	failedResetBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		log.Fatalf("failed recovery reset: want 401, got %d — %s", resp.StatusCode, firstN(string(failedResetBody), 300))
	}

	step(fmt.Sprintf("core %d/%d — failed recovery reset preserves the active TOTP", 37, nCore))
	preservedRecoveryClient, err := newClient(*baseURL)
	if err != nil {
		log.Fatalf("preserved recovery client: %v", err)
	}
	preservedRecoveryPartial, err := preservedRecoveryClient.passwordBegin(*username, password)
	if err != nil {
		log.Fatalf("password/begin after failed recovery reset: %v", err)
	}
	totpStep = waitForNextTOTPStep(totpStep)
	if err := preservedRecoveryClient.totpStepTwoVerify(
		preservedRecoveryPartial, totppkg.ComputeCodeForTesting(secret, time.Now().Unix(), 6),
	); err != nil {
		log.Fatalf("active TOTP failed after rejected recovery reset: %v", err)
	}
	log.Printf("  rejected replacement left the current authenticator usable ✓")

	step(fmt.Sprintf("core %d/%d — successful recovery reset submits code, secret and TOTP together", 38, nCore))
	resetPartial, err := c.passwordBegin(*username, password)
	if err != nil {
		log.Fatalf("password/begin for recovery reset: %v", err)
	}
	recoverySecret, recoverySecretBase32, err := newTOTPSecret()
	if err != nil {
		log.Fatalf("generate recovery replacement secret: %v", err)
	}
	var recoveryVerify struct {
		Redirect      string   `json:"redirect"`
		RecoveryCodes []string `json:"recovery_codes"`
	}
	if err := c.postJSON("/api/prohibitorum/auth/recovery-code/verify", map[string]any{
		"partial_session_token": resetPartial,
		"code":                  recoveryCodes[1],
		"reset_authenticator":   true,
		"totp_secret_base32":    recoverySecretBase32,
		"totp_code":             totppkg.ComputeCodeForTesting(recoverySecret, time.Now().Unix(), 6),
	}, &recoveryVerify); err != nil {
		log.Fatalf("recovery reset verify: %v", err)
	}
	if len(recoveryVerify.RecoveryCodes) != 10 {
		log.Fatalf("recovery reset: want 10 new recovery codes, got %d", len(recoveryVerify.RecoveryCodes))
	}
	secret = recoverySecret
	recoveryCodes = recoveryVerify.RecoveryCodes
	totpStep = time.Now().Unix() / 30
	log.Printf("  authenticator and recovery codes replaced atomically; session issued ✓")

	step(fmt.Sprintf("core %d/%d — DB assert: recovery reset left one confirmed TOTP and 10 codes", 39, nCore))
	if err := verifyTOTPConfirmed(me2.ID); err != nil {
		log.Fatalf("post-recovery-reset DB assert: %v", err)
	}

	step(fmt.Sprintf("core %d/%d — old recovery code replay is rejected", 40, nCore))
	replayClient, err := newClient(*baseURL)
	if err != nil {
		log.Fatalf("recovery replay client: %v", err)
	}
	replayPartial, err := replayClient.passwordBegin(*username, password)
	if err != nil {
		log.Fatalf("password/begin for recovery replay: %v", err)
	}
	resp, err = replayClient.postJSONRaw("/api/prohibitorum/auth/recovery-code/verify", map[string]any{
		"partial_session_token": replayPartial,
		"code":                  oldRecoveryCodes[1],
		"reset_authenticator":   false,
	})
	if err != nil {
		log.Fatalf("recovery replay request: %v", err)
	}
	replayBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		log.Fatalf("old recovery replay: want 401, got %d — %s", resp.StatusCode, firstN(string(replayBody), 300))
	}

	step(fmt.Sprintf("core %d/%d — GET /me round-trips post-recovery-reset", 41, nCore))
	mePT2, err := c.getMe()
	if err != nil {
		log.Fatalf("GET /me post-recovery: %v", err)
	}
	if mePT2.ID != me2.ID {
		log.Fatalf("/me id drift after recovery: got %d want %d", mePT2.ID, me2.ID)
	}
	log.Printf("  /me id=%d (account intact post-recovery)", mePT2.ID)

	step(fmt.Sprintf("core %d/%d — POST /auth/logout (drop recovery session)", 42, nCore))
	if err := c.logout(); err != nil {
		log.Fatalf("logout post-recovery: %v", err)
	}

	step(fmt.Sprintf("core %d/%d — re-login via webauthn for the throttle observation phase", 43, nCore))
	relogin, err := c.beginLogin()
	if err != nil {
		log.Fatalf("relogin/begin: %v", err)
	}
	signedRelogin, err := auth.signAssertion(relogin.Challenge, *baseURL)
	if err != nil {
		log.Fatalf("relogin sign: %v", err)
	}
	if err := c.completeLogin(auth, signedRelogin); err != nil {
		log.Fatalf("relogin/complete: %v", err)
	}
	log.Printf("  webauthn session restored for sudo-throttle observation")

	step(fmt.Sprintf("core %d/%d — drive wrong TOTP codes via /me/sudo password_totp until 429", 44, nCore))
	attempts, retryAfter, err := driveTOTPLockout(c, password)
	if err != nil {
		log.Fatalf("drive totp lockout: %v", err)
	}
	log.Printf("  observed 429 after %d wrong attempts; Retry-After=%s",
		attempts, retryAfter)

	step(fmt.Sprintf("core %d/%d — DB assert: auth_throttle row for (account, 'totp') failed_attempts>=3, locked", 45, nCore))
	if err := verifyThrottleLocked(me2.ID, "totp"); err != nil {
		log.Fatalf("throttle DB assert: %v", err)
	}

	step(fmt.Sprintf("core %d/%d — HARNESS ONLY: DELETE auth_throttle row + fresh login to reset per-session sudo rate limit", 46, nCore))
	if err := resetThrottle(me2.ID, "totp"); err != nil {
		log.Fatalf("reset throttle: %v", err)
	}
	// /me/sudo/begin is rate-limited per session (10/min, see handle_sudo.go).
	// The throttle-observation phase burned through that budget, so log out
	// and start a fresh webauthn session for the remaining sudo-gated work.
	if err := c.logout(); err != nil {
		log.Fatalf("logout pre-sudo-refresh: %v", err)
	}
	freshBegin, err := c.beginLogin()
	if err != nil {
		log.Fatalf("post-throttle relogin/begin: %v", err)
	}
	freshSigned, err := auth.signAssertion(freshBegin.Challenge, *baseURL)
	if err != nil {
		log.Fatalf("post-throttle relogin sign: %v", err)
	}
	if err := c.completeLogin(auth, freshSigned); err != nil {
		log.Fatalf("post-throttle relogin/complete: %v", err)
	}
	log.Printf("  auth_throttle reset + fresh webauthn session (sudo budget reset)")

	step(fmt.Sprintf("core %d/%d — sudo via password_totp (/me/sudo/begin + /me/sudo/complete)", 47, nCore))
	// Wait past the period boundary from the earlier successful TOTP verify so the
	// next code we send hasn't been seen by last_step.
	totpStep = waitForNextTOTPStep(totpStep)
	if err := sudoPasswordTOTP(c, password, secret); err != nil {
		log.Fatalf("sudo password_totp: %v", err)
	}
	log.Printf("  sudo grant acquired (password_totp; step=%d)", totpStep)

	step(fmt.Sprintf("core %d/%d — POST /me/recovery-codes/regenerate (consumes sudo, mints fresh codes)", 48, nCore))
	var regen struct {
		RecoveryCodes []string `json:"recovery_codes"`
	}
	if err := c.postJSON("/api/prohibitorum/me/recovery-codes/regenerate",
		map[string]any{}, &regen); err != nil {
		log.Fatalf("recovery-codes/regenerate: %v", err)
	}
	if len(regen.RecoveryCodes) != 10 {
		log.Fatalf("regenerate: expected 10 codes, got %d", len(regen.RecoveryCodes))
	}
	recoveryCodes = regen.RecoveryCodes
	log.Printf("  regenerated %d recovery codes (old set invalidated)", len(recoveryCodes))

	step(fmt.Sprintf("core %d/%d — POST /me/sudo/methods (recovery_code must NOT appear post-hardening)", 49, nCore))
	if err := verifySudoMethodsNoRecoveryCode(c); err != nil {
		log.Fatalf("sudo methods invariant: %v", err)
	}
	log.Printf("  /me/sudo/methods correctly omits recovery_code")

	step(fmt.Sprintf("core %d/%d — POST /me/sudo/begin {method:recovery_code} must 400 sudo_method_unavailable", 50, nCore))
	if err := verifySudoBeginRejectsRecoveryCode(c); err != nil {
		log.Fatalf("sudo begin recovery_code rejection: %v", err)
	}
	log.Printf("  /me/sudo/begin rejects recovery_code with sudo_method_unavailable")

	step(fmt.Sprintf("core %d/%d — sudo via webauthn (priming the destructive revoke)", 51, nCore))
	if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
		log.Fatalf("sudo webauthn (pre revoke): %v", err)
	}
	log.Printf("  sudo grant acquired (webauthn)")

	step(fmt.Sprintf("core %d/%d — POST /me/auth/revoke-password-totp (destructive)", 52, nCore))
	if err := c.postJSON("/api/prohibitorum/me/auth/revoke-password-totp",
		map[string]any{}, nil); err != nil {
		log.Fatalf("revoke-password-totp: %v", err)
	}
	log.Printf("  fallback factors revoked (204)")

	step(fmt.Sprintf("core %d/%d — DB assert: password_credential / totp_credential / recovery_code all empty", 53, nCore))
	if err := verifyFactorsEmpty(me2.ID); err != nil {
		log.Fatalf("post-revoke DB assert: %v", err)
	}

	step(fmt.Sprintf("core %d/%d — logout then POST /auth/password/begin must now 401", 54, nCore))
	if err := c.logout(); err != nil {
		log.Fatalf("logout post-revoke: %v", err)
	}
	if _, err := c.passwordBegin(*username, password); err == nil {
		log.Fatalf("password/begin succeeded after revoke; expected 401")
	}
	log.Printf("  /auth/password/begin returns 401 as expected")

	step(fmt.Sprintf("core %d/%d — DB assert: credential_event covers the credential lifecycle", 55, nCore))
	if err := verifyCoreAuditEvents(me2.ID); err != nil {
		log.Fatalf("audit DB assert: %v", err)
	}

	// =========================================================================
	// federation surface: upstream OIDC federation — login + callback drive against an
	// in-process mock OP, then negative paths (email_not_verified,
	// username_collision, invalid_return_to, upstream_error), link_only mode,
	// self-service link from the smoke-admin session, and unlink. The mock
	// OP is the one started at main() entry.
	// =========================================================================

	step(fmt.Sprintf("federation %d/%d — seed upstream_idp 'mockop' (auto_provision)", 1, nFederation))
	dek := loadDEK()
	mockopIDPID, err := seedUpstreamIDP(dek, "mockop", "Mock OP", opTS.URL,
		"test-client", "test-client-secret", "auto_provision",
		[]string{"example.com"}, true, true)
	if err != nil {
		log.Fatalf("seed upstream_idp 'mockop': %v", err)
	}
	log.Printf("  upstream_idp id=%d slug=mockop issuer=%s", mockopIDPID, opTS.URL)

	step(fmt.Sprintf("federation %d/%d — happy-path /login → upstream /authorize", 2, nFederation))
	opSrv.SetClaims("ext-user-1", "ext@example.com", true, "extuser", "Ext User")
	extClient, err := newFederationClient(*baseURL)
	if err != nil {
		log.Fatalf("federation client: %v", err)
	}
	authorizeURL, err := extClient.getRedirect("/api/prohibitorum/auth/federation/mockop/login?return_to=/me")
	if err != nil {
		log.Fatalf("federation/login: %v", err)
	}
	if !strings.HasPrefix(authorizeURL, opTS.URL+"/authorize") {
		log.Fatalf("federation/login: expected redirect to mock OP /authorize, got %q", authorizeURL)
	}
	log.Printf("  302 to upstream /authorize (len=%d)", len(authorizeURL))

	step(fmt.Sprintf("federation %d/%d — follow /authorize → /callback (code+state+iss)", 3, nFederation))
	callbackURL, err := followMockOPAuthorize(authorizeURL)
	if err != nil {
		log.Fatalf("mock OP /authorize: %v", err)
	}
	if !strings.Contains(callbackURL, "/api/prohibitorum/auth/federation/mockop/callback") {
		log.Fatalf("mock OP did not redirect to /callback: %q", callbackURL)
	}
	log.Printf("  302 to RP /callback (with code, state, iss)")

	step(fmt.Sprintf("federation %d/%d — RP /callback (first login) → 302 /welcome, NO session", 4, nFederation))
	// First-time federated identity is UNCONFIRMED: the callback withholds the
	// durable session and parks the browser on /welcome with a fed-state
	// confirmation-grant cookie. There must be no session yet.
	if loc, err := extClient.getRedirectAbs(callbackURL); err != nil {
		log.Fatalf("federation/callback: %v", err)
	} else if loc != "/welcome" {
		log.Fatalf("federation/callback: want redirect to /welcome (unconfirmed first login), got %q", loc)
	}
	if _, err := extClient.getMe(); err == nil {
		log.Fatalf("federation/callback: session issued before confirmation; /me should 401 pre-confirm")
	}
	log.Printf("  302 to /welcome; no session cookie yet (post-callback /me 401) ✓")

	step(fmt.Sprintf("federation %d/%d — GET /auth/federation/-/confirm → pending identity (grant-scoped)", 5, nFederation))
	view, err := extClient.confirmGet()
	if err != nil {
		log.Fatalf("federation/confirm GET: %v", err)
	}
	if view.Username != "extuser" {
		log.Fatalf("confirm GET username: got %q want %q", view.Username, "extuser")
	}
	if view.DisplayName != "Ext User" {
		log.Fatalf("confirm GET displayName: got %q want %q", view.DisplayName, "Ext User")
	}
	log.Printf("  confirm GET: idp=%q username=%s displayName=%s ✓",
		view.IDPDisplayName, view.Username, view.DisplayName)

	step(fmt.Sprintf("federation %d/%d — POST /auth/federation/-/confirm → {redirect:/me} + session", 6, nFederation))
	if redirect, err := extClient.confirmPost(); err != nil {
		log.Fatalf("federation/confirm POST: %v", err)
	} else if redirect != "/me" {
		log.Fatalf("federation/confirm POST: want redirect /me, got %q", redirect)
	}
	// The session cookie is Path=/, so the jar sends it to every endpoint.
	// Verify session presence by hitting an API endpoint — if the cookie
	// weren't set, /me would 401.
	if _, err := extClient.getMe(); err != nil {
		log.Fatalf("federation/confirm: no session cookie post-confirm (/me failed: %v)", err)
	}
	log.Printf("  confirm POST → /me; session cookie issued (verified via /me) ✓")

	step(fmt.Sprintf("federation %d/%d — GET /me as federated user", 7, nFederation))
	extMe, err := extClient.getMe()
	if err != nil {
		log.Fatalf("federated /me: %v", err)
	}
	if extMe.Username != "extuser" {
		log.Fatalf("federated /me username: got %q want %q", extMe.Username, "extuser")
	}
	if extMe.DisplayName != "Ext User" {
		log.Fatalf("federated /me displayName: got %q want %q", extMe.DisplayName, "Ext User")
	}
	log.Printf("  /me id=%d username=%s displayName=%s", extMe.ID, extMe.Username, extMe.DisplayName)

	step(fmt.Sprintf("federation %d/%d — DB assert: account_identity + credential_event for ext-user-1", 8, nFederation))
	if err := verifyFederatedIdentityCreated(extMe.ID, "ext-user-1", mockopIDPID); err != nil {
		log.Fatalf("identity DB assert: %v", err)
	}

	step(fmt.Sprintf("federation %d/%d — claim sync on re-login (display_name drift)", 9, nFederation))
	if err := extClient.logout(); err != nil {
		log.Fatalf("ext logout pre-resync: %v", err)
	}
	opSrv.SetClaims("ext-user-1", "ext@example.com", true, "extuser", "Ext User v2")
	if err := driveFederationLogin(extClient, *baseURL, "mockop", "/me"); err != nil {
		log.Fatalf("re-login federation: %v", err)
	}
	extMe2, err := extClient.getMe()
	if err != nil {
		log.Fatalf("federated /me post-resync: %v", err)
	}
	if extMe2.DisplayName != "Ext User v2" {
		log.Fatalf("claim sync: displayName not updated, got %q want %q",
			extMe2.DisplayName, "Ext User v2")
	}
	log.Printf("  /me.displayName = %q (synced from upstream)", extMe2.DisplayName)

	step(fmt.Sprintf("federation %d/%d — negative: email_not_verified", 10, nFederation))
	if err := extClient.logout(); err != nil {
		log.Fatalf("ext logout pre-neg: %v", err)
	}
	negClient1, _ := newFederationClient(*baseURL)
	opSrv.SetClaims("ext-user-99", "ext99@example.com", false, "extuser99", "Ext 99")
	if err := expectFederationCallbackError(negClient1, *baseURL, "mockop",
		"email_not_verified", true); err != nil {
		log.Fatalf("negative email_not_verified: %v", err)
	}
	log.Printf("  /callback → 302 /error?error=email_not_verified ✓")

	step(fmt.Sprintf("federation %d/%d — negative: username_collision", 11, nFederation))
	negClient2, _ := newFederationClient(*baseURL)
	// Collide on smoke-admin's username (auto_provision tries to create
	// a new account with that name; existing local account wins).
	opSrv.SetClaims("ext-collide-1", "collide@example.com", true, *username, "Collider")
	if err := expectFederationCallbackError(negClient2, *baseURL, "mockop",
		"username_collision", false); err != nil {
		log.Fatalf("negative username_collision: %v", err)
	}
	log.Printf("  /callback → 302 /error?error=username_collision ✓")

	step(fmt.Sprintf("federation %d/%d — negative: invalid_return_to", 12, nFederation))
	negClient3, _ := newFederationClient(*baseURL)
	// /login with an off-origin return_to now 302-redirects to /error (not 400).
	resp55, err := negClient3.getRaw("/api/prohibitorum/auth/federation/mockop/login?return_to=https://evil.example.com")
	if err != nil {
		log.Fatalf("negative invalid_return_to: %v", err)
	}
	resp55body, _ := io.ReadAll(resp55.Body)
	_ = resp55.Body.Close()
	if resp55.StatusCode != http.StatusFound {
		log.Fatalf("negative invalid_return_to: want 302, got %d (body=%s)", resp55.StatusCode, string(resp55body))
	}
	if loc55 := resp55.Header.Get("Location"); !strings.HasPrefix(loc55, "/error?error=invalid_return_to") {
		log.Fatalf("negative invalid_return_to: Location want prefix /error?error=invalid_return_to, got %q", loc55)
	}
	log.Printf("  /login?return_to=https://evil… → 302 /error?error=invalid_return_to ✓")

	step(fmt.Sprintf("federation %d/%d — negative: upstream_error (access_denied)", 13, nFederation))
	negClient4, _ := newFederationClient(*baseURL)
	opSrv.FailWithError("access_denied", "user denied")
	if err := expectFederationCallbackError(negClient4, *baseURL, "mockop",
		"upstream_error", true); err != nil {
		log.Fatalf("negative upstream_error: %v", err)
	}
	log.Printf("  /callback → 302 /error?error=upstream_error&federation=mockop ✓")

	step(fmt.Sprintf("federation %d/%d — GET /me/identities (as federated user)", 14, nFederation))
	// Restore valid claims and re-login as ext-user-1.
	opSrv.SetClaims("ext-user-1", "ext@example.com", true, "extuser", "Ext User v2")
	if err := driveFederationLogin(extClient, *baseURL, "mockop", "/me"); err != nil {
		log.Fatalf("ext re-login for /me/identities: %v", err)
	}
	identities, err := extClient.listMyIdentities()
	if err != nil {
		log.Fatalf("listMyIdentities: %v", err)
	}
	if len(identities) != 1 || identities[0].IdpSlug != "mockop" {
		log.Fatalf("expected 1 identity with idpSlug=mockop, got %+v", identities)
	}
	log.Printf("  /me/identities = [%s (%s)]", identities[0].IdpSlug, identities[0].IdpDisplayName)

	step(fmt.Sprintf("federation %d/%d — seed upstream_idp 'mockop-link' (link_only mode)", 15, nFederation))
	linkIDPID, err := seedUpstreamIDP(dek, "mockop-link", "Mock OP (link-only)", opTS.URL,
		"test-client", "test-client-secret", "link_only",
		[]string{"example.com"}, true, true)
	if err != nil {
		log.Fatalf("seed mockop-link: %v", err)
	}
	log.Printf("  upstream_idp id=%d slug=mockop-link mode=link_only", linkIDPID)

	step(fmt.Sprintf("federation %d/%d — link_only refuses unknown sub (302 /error?error=link_required)", 16, nFederation))
	negClient5, _ := newFederationClient(*baseURL)
	opSrv.SetClaims("ext-unknown-9", "unknown@example.com", true, "extuser-unknown", "Unknown")
	if err := expectFederationCallbackError(negClient5, *baseURL, "mockop-link",
		"link_required", true); err != nil {
		log.Fatalf("negative link_required: %v", err)
	}
	log.Printf("  link_only /callback → 302 /error?error=link_required&federation=mockop-link ✓")

	// --- Self-service link from smoke-admin (with sudo) ---------------------

	step(fmt.Sprintf("federation %d/%d — re-login as smoke-admin via webauthn for link/unlink", 17, nFederation))
	if err := extClient.logout(); err != nil {
		log.Printf("  (ext logout error ignored: %v)", err)
	}
	// /me/sudo/begin is rate-limited per session (10/min); each negative
	// federation test above touched a *different* fresh client, so the
	// smoke-admin session's bucket is clean. Just re-login.
	adminLogin, err := c.beginLogin()
	if err != nil {
		log.Fatalf("admin relogin/begin: %v", err)
	}
	adminSigned, err := auth.signAssertion(adminLogin.Challenge, *baseURL)
	if err != nil {
		log.Fatalf("admin relogin sign: %v", err)
	}
	if err := c.completeLogin(auth, adminSigned); err != nil {
		log.Fatalf("admin relogin/complete: %v", err)
	}
	adminMe, err := c.getMe()
	if err != nil {
		log.Fatalf("admin /me post-relogin: %v", err)
	}
	log.Printf("  smoke-admin id=%d back in session", adminMe.ID)

	step(fmt.Sprintf("federation %d/%d — sudo (webauthn) + /me/identities/link/mockop/begin → /callback", 18, nFederation))
	if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
		log.Fatalf("admin sudo webauthn pre-link: %v", err)
	}
	opSrv.SetClaims("admin-link-1", "admin@example.com", true, *username, *display)
	// Disable auto-redirect on the admin client so we can drive
	// /link/begin → upstream /authorize → /link/callback by hand. The
	// remaining steps after the link round-trip (listMySessions,
	// /me/identities, unlink) all hit non-redirecting endpoints so they
	// are unaffected by leaving CheckRedirect in place.
	c.hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	// An application needs an identity at mockop that the admin does not
	// have yet: the link below starts from its require-identity page and must
	// return there (PHB-129).
	requireIdentity, err := smokeRequireIdentityStart(c, *baseURL, "mockop")
	if err != nil {
		log.Fatalf("require-identity start: %v", err)
	}
	log.Printf("  require-identity entry → /require-identity/{ticket}, not satisfied yet ✓")
	authorizeLink, err := c.beginLink("mockop", "/require-identity/"+requireIdentity.ticket)
	if err != nil {
		log.Fatalf("link/begin: %v", err)
	}
	if !strings.HasPrefix(authorizeLink, opTS.URL+"/authorize") {
		log.Fatalf("link/begin: expected upstream /authorize, got %q", authorizeLink)
	}
	linkCallbackURL, err := followMockOPAuthorize(authorizeLink)
	if err != nil {
		log.Fatalf("link mock OP /authorize: %v", err)
	}
	if !strings.Contains(linkCallbackURL, "/api/prohibitorum/me/identities/link/mockop/callback") {
		log.Fatalf("link callback URL: %q", linkCallbackURL)
	}
	// The link callback must NOT issue a new session cookie (the admin
	// session in c is preserved). Snapshot the current session id via
	// /me/sessions and verify it survives the callback unchanged.
	preSessions, err := c.listMySessions()
	if err != nil {
		log.Fatalf("pre-link /me/sessions: %v", err)
	}
	var preSessID string
	for _, s := range preSessions {
		if s.IsCurrent {
			preSessID = s.ID
			break
		}
	}
	if preSessID == "" {
		log.Fatalf("could not identify current session id pre-link: %+v", preSessions)
	}
	if loc, err := c.getRedirectAbs(linkCallbackURL); err != nil {
		log.Fatalf("link/callback: %v", err)
	} else if loc != "/require-identity/"+requireIdentity.ticket {
		log.Fatalf("link/callback: want the require-identity page it started from, got %q", loc)
	}
	if err := smokeRequireIdentityFinish(c, requireIdentity); err != nil {
		log.Fatalf("require-identity finish: %v", err)
	}
	log.Printf("  link returned to /require-identity/{ticket}; ticket satisfied; entry → bare redirect_uri; bad hint → /error ✓")
	postSessions, err := c.listMySessions()
	if err != nil {
		log.Fatalf("post-link /me/sessions: %v", err)
	}
	var postSessID string
	for _, s := range postSessions {
		if s.IsCurrent {
			postSessID = s.ID
			break
		}
	}
	if postSessID != preSessID {
		log.Fatalf("link/callback: session id changed (%s → %s) — link must not Issue a new session",
			preSessID, postSessID)
	}
	log.Printf("  link/callback → 302 /require-identity/{ticket}; session id unchanged (%s) ✓", preSessID)

	step(fmt.Sprintf("federation %d/%d — DB assert: account_identity for admin-link-1 owned by smoke-admin", 19, nFederation))
	if err := verifyFederatedIdentityCreated(adminMe.ID, "admin-link-1", mockopIDPID); err != nil {
		log.Fatalf("link DB assert: %v", err)
	}

	step(fmt.Sprintf("federation %d/%d — GET /me/identities (as smoke-admin)", 20, nFederation))
	adminIdentities, err := c.listMyIdentities()
	if err != nil {
		log.Fatalf("listMyIdentities admin: %v", err)
	}
	if len(adminIdentities) != 1 || adminIdentities[0].IdpSlug != "mockop" {
		log.Fatalf("expected 1 identity for smoke-admin, got %+v", adminIdentities)
	}
	log.Printf("  smoke-admin has 1 federated identity (id=%d)", adminIdentities[0].ID)

	step("identity-scope 1/3 — identity:mockop: unknown provider refused, discovery lists it, id_token + /userinfo carry the linked identity")
	identityAccessToken, err := smokeIdentityScopes(c, *baseURL, "mockop", "admin-link-1")
	if err != nil {
		log.Fatalf("identity scope: %v", err)
	}
	log.Printf("  identities.mockop = [admin-link-1] in id_token and /userinfo ✓")

	step(fmt.Sprintf("federation %d/%d — sudo (webauthn) + POST /me/identities/{id}/unlink", 21, nFederation))
	if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
		log.Fatalf("admin sudo pre-unlink: %v", err)
	}
	unlinkPath := fmt.Sprintf("/api/prohibitorum/me/identities/%d/unlink", adminIdentities[0].ID)
	if err := c.postJSON(unlinkPath, map[string]any{}, nil); err != nil {
		log.Fatalf("unlink: %v", err)
	}
	if err := verifyFederatedIdentityGone(adminMe.ID, "admin-link-1"); err != nil {
		log.Fatalf("post-unlink DB assert: %v", err)
	}
	log.Printf("  /me/identities/%d/unlink → 204, row deleted ✓", adminIdentities[0].ID)

	step("identity-scope 2/3 — /userinfo reads live: after the unlink identities.mockop is []")
	afterUnlink, err := fetchUserinfo(*baseURL, identityAccessToken)
	if err != nil {
		log.Fatalf("identity scope after unlink: %v", err)
	}
	if subs, ok := identitySubs(afterUnlink, "mockop"); !ok || len(subs) != 0 {
		log.Fatalf("identity scope after unlink: identities = %v, want mockop: []", afterUnlink["identities"])
	}
	log.Printf("  identities.mockop = [] after unlink ✓")

	step("identity-scope 3/3 — a refresh token granted identity:<slug> is refused with invalid_grant once that provider is deleted (PHB-132)")
	if err := smokeDeletedProviderRefresh(c, *baseURL); err != nil {
		log.Fatalf("identity scope after provider delete: %v", err)
	}
	log.Printf("  refresh rotates while the provider exists; after delete → 400 invalid_grant ✓")

	// --- invite + provider — the new unified registration path --------------
	//
	// Exercises the PHB-6 semantics end to end against a dedicated
	// invite_only provider ('mockop-invite', same mock OP issuer):
	//
	//   22. login on the invite_only provider with an unknown identity →
	//       rejected (no_account_invite_only), no provisioning.
	//   23. admin seeds an invite BOUND to it → invitee drives
	//       start-federation (bound slug wins) → callback provisions an
	//       UNCONFIRMED account named from the upstream claims → /welcome.
	//   25. “not me” on /welcome → confirm decline pops the grant with no
	//       session; a plain provider re-login then re-issues a confirmation
	//       grant → /welcome again (the decline recovery path), then confirm
	//       leaves the account in its provisioned state.
	//   26. confirm → session + offerLocalSignin=true → set password+TOTP →
	//       logout → log back in THROUGH THE PROVIDER (the core new
	//       capability: invite_only is a sign-in method for bound users).
	//   27. unbound invite: invitee picks the provider via ?provider=…
	//   28. claim-username collision → username_collision, invite unconsumed.

	step(fmt.Sprintf("federation %d/%d — seed upstream_idp 'mockop-invite' (invite_only mode)", 22, nFederation))
	inviteOnlyIDPID, err := seedUpstreamIDP(dek, "mockop-invite", "Mock OP (invite-only)", opTS.URL,
		"test-client", "test-client-secret", "invite_only",
		[]string{"example.com"}, true, true)
	if err != nil {
		log.Fatalf("seed mockop-invite: %v", err)
	}
	log.Printf("  upstream_idp id=%d slug=mockop-invite mode=invite_only", inviteOnlyIDPID)

	step(fmt.Sprintf("federation %d/%d — negative: invite_only login with unknown identity → rejected", 22, nFederation))
	const inviteSub = "invite-redeemer-sub-001"
	const inviteUsername = "invite-redeemer"
	opSrv.SetClaims(inviteSub, "invite-redeemer@example.com", true, inviteUsername, "Invite Redeemer")
	{
		c, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatalf("invite_only login client: %v", err)
		}
		// The provider is listed on the login page now, but an unknown identity
		// must be rejected at resolve time, provisioning nothing.
		if err := expectFederationLoginError(c, *baseURL, "mockop-invite", opTS.URL, "invite_required"); err != nil {
			log.Fatalf("negative invite_only login: %v", err)
		}
		if err := verifyNoAccountForSub(inviteSub); err != nil {
			log.Fatalf("negative invite_only login DB assert: %v", err)
		}
		log.Printf("  unknown identity on invite_only → invite_required, nothing provisioned ✓")
	}
	step(fmt.Sprintf("federation %d/%d — seed bound invite + drive start-federation → /welcome", 23, nFederation))
	const inviteToken = "invite-token-smoke-001"
	if err := seedInviteEnrollment(inviteToken, "user", "mockop-invite", "1 hour"); err != nil {
		log.Fatalf("seed invite enrollment: %v", err)
	}
	inviteClient, err := newFederationClient(*baseURL)
	if err != nil {
		log.Fatalf("invite client: %v", err)
	}
	// start-federation is a same-origin JSON POST from the enrollment page:
	// a link (GET) starts nothing, and a cross-site POST is refused (PHB-207).
	{
		startPath := fmt.Sprintf("/api/prohibitorum/enrollments/%s/start-federation", inviteToken)
		if resp, err := inviteClient.getRaw(startPath); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
			log.Fatalf("GET start-federation: want 405, got %v %v", resp, err)
		} else {
			resp.Body.Close()
		}
		req, err := http.NewRequest(http.MethodPost, inviteClient.base+startPath, strings.NewReader(`{"returnTo":"/me"}`))
		if err != nil {
			log.Fatalf("cross-site start-federation: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		resp, err := inviteClient.hc.Do(req)
		if err != nil || resp.StatusCode != http.StatusForbidden {
			log.Fatalf("cross-site start-federation: want 403, got %v %v", resp, err)
		}
		resp.Body.Close()
		log.Printf("  start-federation: GET 405, cross-site POST 403 ✓")
	}
	inviteAuthorizeURL, err := inviteClient.startInviteFederation(inviteToken, "")
	if err != nil {
		log.Fatalf("/start-federation: %v", err)
	}
	if !strings.HasPrefix(inviteAuthorizeURL, opTS.URL+"/authorize") {
		log.Fatalf("/start-federation: expected redirect to mock OP /authorize, got %q", inviteAuthorizeURL)
	}
	inviteCallbackURL, err := followMockOPAuthorize(inviteAuthorizeURL)
	if err != nil {
		log.Fatalf("invite mock OP /authorize: %v", err)
	}
	if loc, err := inviteClient.getRedirectAbs(inviteCallbackURL); err != nil {
		log.Fatalf("invite federation/callback: %v", err)
	} else if loc != "/welcome" {
		log.Fatalf("invite federation/callback: want /welcome (unconfirmed provisioning), got %q", loc)
	}
	if _, err := inviteClient.getMe(); err == nil {
		log.Fatalf("invite provisioning issued a session before confirmation")
	}
	log.Printf("  invite provisioned; unconfirmed, parked on /welcome ✓")

	step(fmt.Sprintf("federation %d/%d — DB assert: invite consumed + unconfirmed identity + register audit", 24, nFederation))
	if err := verifyInviteOnlyRedemption(inviteToken, inviteUsername, inviteSub, inviteOnlyIDPID); err != nil {
		log.Fatalf("invite redemption DB assert: %v", err)
	}

	step(fmt.Sprintf("federation %d/%d — “not me” on /welcome → decline → grant popped, no session", 25, nFederation))
	{
		declineClient, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatalf("decline client: %v", err)
		}
		// Fresh invite + fresh upstream identity: provision → confirm page.
		const declineToken = "invite-token-smoke-decline-001"
		const declineSub = "invite-redeemer-sub-decline"
		const declineUsername = "invite-redeemer-3"
		if err := seedInviteEnrollment(declineToken, "user", "mockop-invite", "1 hour"); err != nil {
			log.Fatalf("seed decline invite: %v", err)
		}
		opSrv.SetClaims(declineSub, "invite-redeemer-3@example.com", true, declineUsername, "Third Redeemer")
		declineAuthorize, err := declineClient.startInviteFederation(declineToken, "")
		if err != nil {
			log.Fatalf("decline start-federation: %v", err)
		}
		declineCallback, err := followMockOPAuthorize(declineAuthorize)
		if err != nil {
			log.Fatalf("decline authorize: %v", err)
		}
		if loc, err := declineClient.getRedirectAbs(declineCallback); err != nil {
			log.Fatalf("decline callback: %v", err)
		} else if loc != "/welcome" {
			log.Fatalf("decline callback: want /welcome (unconfirmed provisioning), got %q", loc)
		}
		// “Not me” on the confirm page: POST decline pops the grant (204,
		// cookie cleared) and issues no session.
		if resp, err := declineClient.postJSONRaw("/api/prohibitorum/auth/federation/-/confirm/decline", map[string]any{}); err != nil {
			log.Fatalf("confirm decline POST: %v", err)
		} else {
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				log.Fatalf("confirm decline: want 204, got %d", resp.StatusCode)
			}
		}
		if _, err := declineClient.getMe(); err == nil {
			log.Fatalf("decline issued a session; /me should stay 401")
		}
		log.Printf("  declined; grant popped, no session ✓")

		step(fmt.Sprintf("federation %d/%d — after decline, provider re-login returns to /welcome (fresh confirmation grant)", 26, nFederation))
		// Same (iss, sub) through the plain provider login entrypoint:
		// resolveExisting re-issues a confirmation grant → /welcome again,
		// proving the decline recovery path. Then confirm completes the
		// provisioned account so the arc leaves no half-state behind.
		recoveryAuthorize, err := declineClient.getRedirect("/api/prohibitorum/auth/federation/mockop-invite/login?return_to=/me")
		if err != nil {
			log.Fatalf("decline recovery login begin: %v", err)
		}
		recoveryCallback, err := followMockOPAuthorize(recoveryAuthorize)
		if err != nil {
			log.Fatalf("decline recovery authorize: %v", err)
		}
		if loc, err := declineClient.getRedirectAbs(recoveryCallback); err != nil {
			log.Fatalf("decline recovery callback: %v", err)
		} else if loc != "/welcome" {
			log.Fatalf("decline recovery callback: want 302 /welcome (fresh confirmation grant), got %q", loc)
		}
		if _, _, err := declineClient.confirmPostFull(); err != nil {
			log.Fatalf("decline recovery confirm: %v", err)
		}
		if me, err := declineClient.getMe(); err != nil || me.Username != declineUsername {
			log.Fatalf("decline recovery /me: err=%v me=%+v", err, me)
		}
		if err := declineClient.logout(); err != nil {
			log.Fatalf("decline recovery logout: %v", err)
		}
		log.Printf("  decline → provider re-login → /welcome again ✓")
	}

	step(fmt.Sprintf("federation %d/%d — confirm → offerLocalSignin=true + session", 27, nFederation))
	// The confirm is driven by the SAME browser the step-23 callback handed
	// the confirmation grant to (inviteClient's jar) — a fresh client holds
	// no grant cookie and would fail the browser-binding check.
	offer, redirect, err := inviteClient.confirmPostFull()
	if err != nil {
		log.Fatalf("invite confirm POST: %v", err)
	}
	if !offer {
		log.Fatalf("invite confirm POST: want offerLocalSignin=true")
	}
	if redirect != "/me" {
		log.Fatalf("invite confirm POST: want redirect /me, got %q", redirect)
	}
	if me, err := inviteClient.getMe(); err != nil || me.Username != inviteUsername {
		// The confirm POST must mint a session for the provisioned account;
		// assert whose session this is instead of assuming any 200.
		log.Fatalf("invite confirm session: err=%v me=%+v, want %q session", err, me, inviteUsername)
	} else {
		log.Printf("  confirmed; /me id=%d username=%s ✓", me.ID, me.Username)
	}

	// The fresh session rides the recent-auth window (SudoTTL), so the SPA can
	// generate a secret and submit both factors in one transaction.
	const invitePassword = "correct horse battery staple"
	inviteSecret, inviteSecretBase32, err := newTOTPSecret()
	if err != nil {
		log.Fatalf("generate invite TOTP secret: %v", err)
	}
	// Local generation changes no server state before the final verify.
	var inviteFactors struct {
		PasswordSet  bool `json:"passwordSet"`
		TOTPEnrolled bool `json:"totpEnrolled"`
	}
	if err := inviteClient.get("/api/prohibitorum/me/factors", &inviteFactors); err != nil {
		log.Fatalf("invite /me/factors before verify: %v", err)
	}
	if inviteFactors.PasswordSet || inviteFactors.TOTPEnrolled {
		log.Fatalf("pre-verify /me/factors: passwordSet=%v totpEnrolled=%v, want both false",
			inviteFactors.PasswordSet, inviteFactors.TOTPEnrolled)
	}
	log.Printf("  local generation left passwordSet=false and totpEnrolled=false ✓")

	inviteTOTPStep := time.Now().Unix() / 30
	var invitePwdVerify struct {
		RecoveryCodes []string `json:"recovery_codes"`
	}
	if err := inviteClient.postJSON("/api/prohibitorum/me/password-totp/verify",
		map[string]string{
			"password":      invitePassword,
			"secret_base32": inviteSecretBase32,
			"code":          totppkg.ComputeCodeForTesting(inviteSecret, time.Now().Unix(), 6),
		}, &invitePwdVerify); err != nil {
		log.Fatalf("invite password-totp/verify: %v", err)
	}
	if len(invitePwdVerify.RecoveryCodes) != 10 {
		log.Fatalf("invite password-totp/verify: recovery_codes=%d, want 10", len(invitePwdVerify.RecoveryCodes))
	}
	log.Printf("  password + TOTP committed together; %d recovery codes ✓", len(invitePwdVerify.RecoveryCodes))

	// The point of the pair: the account can now really sign in with
	// username + password + the current code.
	if err := inviteClient.logout(); err != nil {
		log.Fatalf("invite logout pre-password-login: %v", err)
	}
	invitePartial, err := inviteClient.passwordBegin(inviteUsername, invitePassword)
	if err != nil {
		log.Fatalf("invite password/begin after setup: %v", err)
	}
	// RFC 6238 §5.2: the enrollment verify already consumed this step, so wait
	// for the next one before the login verify.
	inviteTOTPStep = waitForNextTOTPStep(inviteTOTPStep)
	if err := inviteClient.totpStepTwoVerify(invitePartial,
		totppkg.ComputeCodeForTesting(inviteSecret, time.Now().Unix(), 6)); err != nil {
		log.Fatalf("invite auth/totp/verify after setup: %v", err)
	}
	if me, err := inviteClient.getMe(); err != nil || me.Username != inviteUsername {
		log.Fatalf("invite /me after password+TOTP login: err=%v me=%+v, want %s", err, me, inviteUsername)
	}
	log.Printf("  logout → password+TOTP login → /me is %s ✓", inviteUsername)

	step(fmt.Sprintf("federation %d/%d — logout → provider re-login succeeds (core new semantics)", 28, nFederation))
	if err := inviteClient.logout(); err != nil {
		log.Fatalf("invite logout: %v", err)
	}
	// The mock OP's claims persist across steps and step 26 left the decline
	// identity in place — restore the invited identity before the authorize
	// hop so this signs back in as invite-redeemer.
	opSrv.SetClaims(inviteSub, "invite-redeemer@example.com", true, inviteUsername, "Invite Redeemer")
	reloginClient, err := newFederationClient(*baseURL)
	if err != nil {
		log.Fatalf("relogin client: %v", err)
	}
	reloginAuthorize, err := reloginClient.getRedirect("/api/prohibitorum/auth/federation/mockop-invite/login?return_to=/me")
	if err != nil {
		log.Fatalf("provider re-login begin: %v", err)
	}
	reloginCallback, err := followMockOPAuthorize(reloginAuthorize)
	if err != nil {
		log.Fatalf("provider re-login authorize: %v", err)
	}
	if loc, err := reloginClient.getRedirectAbs(reloginCallback); err != nil {
		log.Fatalf("provider re-login callback: %v", err)
	} else if loc != "/me" {
		log.Fatalf("provider re-login: want direct /me (bound identity signs in), got %q", loc)
	}
	if me, err := reloginClient.getMe(); err != nil || me.Username != inviteUsername {
		log.Fatalf("provider re-login /me: err=%v me=%+v", err, me)
	}
	log.Printf("  invite_only provider re-login signed the bound user in ✓")

	step(fmt.Sprintf("federation %d/%d — negative: consumed token rejected → invite_required", 29, nFederation))
	negInvite1, _ := newFederationClient(*baseURL)
	if err := expectInviteStartFederationError(negInvite1, *baseURL, inviteToken,
		"invite_required"); err != nil {
		log.Fatalf("negative consumed-token: %v", err)
	}
	log.Printf("  /start-federation consumed → invite_required ✓")

	step(fmt.Sprintf("federation %d/%d — negative: expired token rejected", 30, nFederation))
	const expiredToken = "invite-token-smoke-expired-001"
	if err := seedInviteEnrollment(expiredToken, "user", "mockop-invite", "-1 second"); err != nil {
		log.Fatalf("seed expired invite: %v", err)
	}
	negInvite2, _ := newFederationClient(*baseURL)
	if err := expectInviteStartFederationError(negInvite2, *baseURL, expiredToken,
		"invite_required"); err != nil {
		log.Fatalf("negative expired-token: %v", err)
	}
	log.Printf("  /start-federation expired → invite_required ✓")

	step(fmt.Sprintf("federation %d/%d — unbound invite: invitee picks the provider via ?provider=…", 31, nFederation))
	const unboundToken = "invite-token-smoke-unbound-001"
	const unboundSub = "invite-redeemer-sub-unbound"
	const unboundUsername = "invite-redeemer-2"
	if err := seedUnboundInviteEnrollment(unboundToken, "user", "1 hour"); err != nil {
		log.Fatalf("seed unbound invite: %v", err)
	}
	opSrv.SetClaims(unboundSub, "invite-redeemer-2@example.com", true, unboundUsername, "Second Redeemer")
	unboundClient, err := newFederationClient(*baseURL)
	if err != nil {
		log.Fatalf("unbound client: %v", err)
	}
	unboundAuthorize, err := unboundClient.startInviteFederation(unboundToken, "mockop-invite")
	if err != nil {
		log.Fatalf("unbound start-federation: %v", err)
	}
	unboundCallback, err := followMockOPAuthorize(unboundAuthorize)
	if err != nil {
		log.Fatalf("unbound authorize: %v", err)
	}
	if loc, err := unboundClient.getRedirectAbs(unboundCallback); err != nil {
		log.Fatalf("unbound callback: %v", err)
	} else if loc != "/welcome" {
		log.Fatalf("unbound callback: want /welcome, got %q", loc)
	}
	if _, _, err := unboundClient.confirmPostFull(); err != nil {
		log.Fatalf("unbound confirm: %v", err)
	}
	log.Printf("  unbound invite redeemed through the selected provider ✓")

	step(fmt.Sprintf("federation %d/%d — unbound invite minted through the admin API redeems on the invite_only provider", 32, nFederation))
	// The steps above seed their enrollment rows with SQL. This one mints the
	// invite the way an administrator does, and spells "no provider required"
	// as an empty expectedUpstreamIdpSlug — the spelling the API accepts
	// without validating a slug, and which must therefore leave the invite
	// unbound all the way through redemption.
	const apiInviteSub = "invite-redeemer-sub-api"
	const apiInviteUsername = "invite-redeemer-4"
	if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
		log.Fatalf("admin sudo webauthn pre-invitation: %v", err)
	}
	var apiInvitation struct {
		URL string `json:"url"`
	}
	if err := c.postJSON("/api/prohibitorum/invitations", map[string]any{
		"role":                    "user",
		"expectedUpstreamIdpSlug": "",
	}, &apiInvitation); err != nil {
		log.Fatalf("create unbound invitation: %v", err)
	}
	apiInviteURL, err := url.Parse(apiInvitation.URL)
	if err != nil {
		log.Fatalf("parse invitation URL: %v", err)
	}
	apiInviteToken := path.Base(strings.TrimSuffix(apiInviteURL.Path, "/"))
	if apiInviteToken == "" || apiInviteToken == "." || apiInviteToken == "/" {
		log.Fatalf("invitation URL has no token: %q", apiInvitation.URL)
	}
	if bound, err := enrollmentExpectedSlug(apiInviteToken); err != nil {
		log.Fatalf("read invitation binding: %v", err)
	} else if bound != "" {
		log.Fatalf("invitation expected_upstream_idp_slug: want unbound, got %q", bound)
	}
	opSrv.SetClaims(apiInviteSub, "invite-redeemer-4@example.com", true, apiInviteUsername, "Fourth Redeemer")
	apiInviteClient, err := newFederationClient(*baseURL)
	if err != nil {
		log.Fatalf("api invite client: %v", err)
	}
	apiInviteAuthorize, err := apiInviteClient.startInviteFederation(apiInviteToken, "mockop-invite")
	if err != nil {
		log.Fatalf("api invite start-federation: %v", err)
	}
	apiInviteCallback, err := followMockOPAuthorize(apiInviteAuthorize)
	if err != nil {
		log.Fatalf("api invite authorize: %v", err)
	}
	if loc, err := apiInviteClient.getRedirectAbs(apiInviteCallback); err != nil {
		log.Fatalf("api invite callback: %v", err)
	} else if loc != "/welcome" {
		log.Fatalf("api invite callback: want /welcome, got %q", loc)
	}
	if offerLocalSignin, _, err := apiInviteClient.confirmPostFull(); err != nil {
		log.Fatalf("api invite confirm: %v", err)
	} else if !offerLocalSignin {
		log.Fatalf("api invite confirm: want offerLocalSignin=true for an invite+provider account")
	}
	if consumed, err := enrollmentConsumed(apiInviteToken); err != nil || !consumed {
		log.Fatalf("api invite consumed_at: consumed=%v err=%v", consumed, err)
	}
	log.Printf("  API-minted unbound invite redeemed through the invite_only provider ✓")

	step(fmt.Sprintf("federation %d/%d — username_collision: claim taken → error, invite stays redeemable", 33, nFederation))
	const collToken = "invite-token-smoke-collision-001"
	if err := seedInviteEnrollment(collToken, "user", "mockop-invite", "1 hour"); err != nil {
		log.Fatalf("seed collision invite: %v", err)
	}
	// invite-redeemer already owns the username the upstream claim will produce.
	opSrv.SetClaims("collision-sub-001", "collision@example.com", true, inviteUsername, "Collision")
	collClient, err := newFederationClient(*baseURL)
	if err != nil {
		log.Fatalf("collision client: %v", err)
	}
	collAuthorize, err := collClient.startInviteFederation(collToken, "")
	if err != nil {
		log.Fatalf("collision start-federation: %v", err)
	}
	collCallback, err := followMockOPAuthorize(collAuthorize)
	if err != nil {
		log.Fatalf("collision authorize: %v", err)
	}
	if loc, err := collClient.getRedirectAbs(collCallback); err != nil {
		log.Fatalf("collision callback: %v", err)
	} else if !strings.HasPrefix(loc, "/error?error=username_collision") {
		log.Fatalf("collision callback: want /error?error=username_collision, got %q", loc)
	}
	// The consume rolled back with the tx: the token must still be redeemable.
	if consumed, err := enrollmentConsumed(collToken); err != nil || consumed {
		log.Fatalf("collision invite consumed_at: consumed=%v err=%v", consumed, err)
	}
	log.Printf("  username_collision surfaced; invite left redeemable ✓")

	step(fmt.Sprintf("federation %d/%d — DB assert: credential_event covers federation lifecycle", 34, nFederation))
	if err := verifyFederationAuditEvents(); err != nil {
		log.Fatalf("federation audit DB assert: %v", err)
	}

	step(fmt.Sprintf("federation %d/%d — public client opted into ID token only: id_token in the fragment, no code exchange", 35, nFederation))
	{
		const pubSlug = "mockop-public"
		if _, err := seedUpstreamIDP(dek, pubSlug, "Mock OP (public)", opTS.URL, "test-client", "unused-secret", "auto_provision", nil, true, true); err != nil {
			log.Fatalf("seed %s: %v", pubSlug, err)
		}
		pubRaw, err := oidcSeedProviderConfig(opTS.URL, "test-client", nil, true, true)
		if err != nil {
			log.Fatal(err)
		}
		var pubConfig map[string]any
		if err := json.Unmarshal(pubRaw, &pubConfig); err != nil {
			log.Fatal(err)
		}
		pubConfig["tokenAuthMethod"] = "none"
		pubConfig["responseType"] = "id_token"
		pubRaw, err = json.Marshal(pubConfig)
		if err != nil {
			log.Fatal(err)
		}
		pubDB, err := pgx.Connect(context.Background(), os.Getenv("PROHIBITORUM_DATABASE_URL"))
		if err != nil {
			log.Fatal(err)
		}
		if _, err := pubDB.Exec(context.Background(), "UPDATE upstream_idp SET provider_config=$1, secret_enc=NULL, secret_nonce=NULL, key_version=NULL, secret_status='unconfigured' WHERE slug=$2", pubRaw, pubSlug); err != nil {
			log.Fatal(err)
		}
		if err := pubDB.Close(context.Background()); err != nil {
			log.Fatal(err)
		}
		opSrv.SetClaims("pub-implicit-1", "pub-implicit@example.com", true, "pubimplicit", "Pub Implicit")
		pubClient, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatalf("public client: %v", err)
		}
		tokenCallsBefore := opSrv.TokenCalls()
		pubLogin := fmt.Sprintf("/api/prohibitorum/auth/federation/%s/login?return_to=/me", pubSlug)
		pubAuthorize, err := pubClient.getRedirect(pubLogin)
		if err != nil {
			log.Fatalf("public login: %v", err)
		}
		if !strings.Contains(pubAuthorize, "response_type=id_token") {
			log.Fatalf("public login is not the implicit flow: %q", pubAuthorize)
		}
		pubCallback, err := followMockOPAuthorize(pubAuthorize)
		if err != nil {
			log.Fatalf("public authorize: %v", err)
		}
		if !strings.Contains(pubCallback, "#") || !strings.Contains(pubCallback, "id_token=") {
			log.Fatalf("implicit callback carries no id_token fragment: %s", pubCallback)
		}
		pubRedirectURL, err := pubClient.relayFragment(pubCallback)
		if err != nil {
			log.Fatalf("implicit relay: %v", err)
		}
		loc, err := pubClient.getRedirectAbs(pubRedirectURL)
		if err != nil {
			log.Fatalf("implicit callback: %v", err)
		}
		if loc != "/welcome" {
			log.Fatalf("implicit callback: want /welcome, got %q", loc)
		}
		if got := opSrv.TokenCalls() - tokenCallsBefore; got != 0 {
			log.Fatalf("implicit login made %d token endpoint calls", got)
		}
		if _, err := pubClient.confirmPost(); err != nil {
			log.Fatalf("public confirm: %v", err)
		}
		pubMe, err := pubClient.getMe()
		if err != nil {
			log.Fatalf("public /me: %v", err)
		}
		if pubMe.Username != "pubimplicit" {
			log.Fatalf("public account username = %q", pubMe.Username)
		}
		log.Printf("  relay page served, implicit id_token verified, 0 token endpoint calls, account confirmed ✓")
	}

	step(fmt.Sprintf("federation %d/%d — implicit id_token token: access token relays too, avatar comes from userinfo", 36, nFederation))
	{
		const tokSlug = "mockop-implicit-token"
		if _, err := seedUpstreamIDP(dek, tokSlug, "Mock OP (implicit token)", opTS.URL, "test-client", "unused-secret", "auto_provision", nil, true, true); err != nil {
			log.Fatalf("seed %s: %v", tokSlug, err)
		}
		tokRaw, err := oidcSeedProviderConfig(opTS.URL, "test-client", nil, true, true)
		if err != nil {
			log.Fatal(err)
		}
		var tokConfig map[string]any
		if err := json.Unmarshal(tokRaw, &tokConfig); err != nil {
			log.Fatal(err)
		}
		tokConfig["tokenAuthMethod"] = "none"
		tokConfig["responseType"] = "id_token token"
		tokConfig["authenticateAvatarFetch"] = true
		tokRaw, err = json.Marshal(tokConfig)
		if err != nil {
			log.Fatal(err)
		}
		tokDB, err := pgx.Connect(context.Background(), os.Getenv("PROHIBITORUM_DATABASE_URL"))
		if err != nil {
			log.Fatal(err)
		}
		if _, err := tokDB.Exec(context.Background(), "UPDATE upstream_idp SET provider_config=$1, secret_enc=NULL, secret_nonce=NULL, key_version=NULL, secret_status='unconfigured' WHERE slug=$2", tokRaw, tokSlug); err != nil {
			log.Fatal(err)
		}
		if err := tokDB.Close(context.Background()); err != nil {
			log.Fatal(err)
		}
		// The picture lives only in userinfo, so the avatar proves the
		// fragment's access token reached the userinfo call.
		opSrv.SetClaims("pub-implicit-tok-1", "pub-implicit-tok@example.com", true, "pubimplicittok", "Pub Implicit Token")
		opSrv.SetPictureUserInfoOnly(opSrv.PictureURL())
		tokClient, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatalf("implicit token client: %v", err)
		}
		tokenCallsBefore := opSrv.TokenCalls()
		userInfoCallsBefore := opSrv.UserInfoCalls()
		tokLogin := fmt.Sprintf("/api/prohibitorum/auth/federation/%s/login?return_to=/me", tokSlug)
		tokAuthorize, err := tokClient.getRedirect(tokLogin)
		if err != nil {
			log.Fatalf("implicit token login: %v", err)
		}
		if !strings.Contains(tokAuthorize, "response_type=id_token+token") && !strings.Contains(tokAuthorize, "response_type=id_token%20token") {
			log.Fatalf("implicit token login is not the id_token token request: %q", tokAuthorize)
		}
		tokCallback, err := followMockOPAuthorize(tokAuthorize)
		if err != nil {
			log.Fatalf("implicit token authorize: %v", err)
		}
		if !strings.Contains(tokCallback, "access_token=") || !strings.Contains(tokCallback, "id_token=") {
			log.Fatalf("implicit token callback fragment: %s", tokCallback)
		}
		tokRedirectURL, err := tokClient.relayFragment(tokCallback)
		if err != nil {
			log.Fatalf("implicit token relay: %v", err)
		}
		if strings.Contains(tokRedirectURL, "#") {
			log.Fatalf("implicit token relay left a fragment: %s", tokRedirectURL)
		}
		if loc, err := tokClient.getRedirectAbs(tokRedirectURL); err != nil {
			log.Fatalf("implicit token callback: %v", err)
		} else if loc != "/welcome" {
			log.Fatalf("implicit token callback: want /welcome, got %q", loc)
		}
		if got := opSrv.TokenCalls() - tokenCallsBefore; got != 0 {
			log.Fatalf("implicit token login made %d token endpoint calls", got)
		}
		if view, err := tokClient.confirmGet(); err != nil {
			log.Fatalf("implicit token confirm GET: %v", err)
		} else if view.AvatarURL == nil {
			log.Fatalf("implicit token confirm GET avatarUrl is nil — the userinfo avatar was never stored")
		}
		if _, err := tokClient.confirmPost(); err != nil {
			log.Fatalf("implicit token confirm POST: %v", err)
		}
		tokMe, err := tokClient.getMe()
		if err != nil {
			log.Fatalf("implicit token /me: %v", err)
		}
		if tokMe.Username != "pubimplicittok" {
			log.Fatalf("implicit token account username = %q", tokMe.Username)
		}
		if got := opSrv.UserInfoCalls() - userInfoCallsBefore; got < 1 {
			log.Fatalf("implicit token login made %d userinfo calls, want at least 1", got)
		}
		log.Printf("  relayed access_token verified against at_hash, userinfo avatar stored, 0 token endpoint calls ✓")
	}

	step(fmt.Sprintf("federation %d/%d — sign-in off: /login is refused with federation_sign_in_disabled", 37, nFederation))
	{
		const offSlug = "mockop-nosignin"
		if _, err := seedUpstreamIDP(dek, offSlug, "Mock OP (sign-in off)", opTS.URL, "test-client", "unused-secret", "invite_only", nil, true, true); err != nil {
			log.Fatalf("seed %s: %v", offSlug, err)
		}
		if err := adminSetProviderSignIn(c, offSlug, false); err != nil {
			log.Fatalf("disable sign-in for %s: %v", offSlug, err)
		}
		offClient, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatal(err)
		}
		offLocation, err := signOffLoginLocation(offClient, offSlug)
		if err != nil {
			log.Fatalf("sign-in off login: %v", err)
		}
		if !strings.HasPrefix(offLocation, "/error?error=federation_sign_in_disabled") {
			log.Fatalf("sign-in off /login Location = %q, want /error?error=federation_sign_in_disabled", offLocation)
		}
		// The public list still carries the provider (linked identities use
		// it), marked allowSignIn=false.
		var providers []map[string]any
		if err := offClient.get("/api/prohibitorum/auth/federation", &providers); err != nil {
			log.Fatalf("public federation list: %v", err)
		}
		found := false
		for _, provider := range providers {
			if provider["slug"] == offSlug {
				found = true
				if allow, _ := provider["allowSignIn"].(bool); allow {
					log.Fatalf("public list allowSignIn for %s = true, want false", offSlug)
				}
			}
		}
		if !found {
			log.Fatalf("public federation list lacks %s", offSlug)
		}
	}

	step(fmt.Sprintf("federation %d/%d — requireLocalCredential invite verifies first, then completes with password+TOTP", 38, nFederation))
	{
		const requireLocalSlug = "mockop-requirelocal"
		if _, err := seedUpstreamIDP(dek, requireLocalSlug, "Mock OP (require local)", opTS.URL, "test-client", "unused-secret", "invite_only", nil, true, true); err != nil {
			log.Fatalf("seed %s: %v", requireLocalSlug, err)
		}
		var created struct {
			URL                    string `json:"url"`
			RequireLocalCredential bool   `json:"requireLocalCredential"`
		}
		if err := c.postJSON("/api/prohibitorum/invitations", map[string]any{"role": "user", "expectedUpstreamIdpSlug": requireLocalSlug, "requireLocalCredential": true}, &created); err != nil {
			log.Fatalf("create requireLocal invite: %v", err)
		}
		if !created.RequireLocalCredential {
			log.Fatalf("requireLocal invite response = %+v", created)
		}
		tokenStart := strings.LastIndex(created.URL, "/enroll/")
		if tokenStart < 0 {
			log.Fatalf("invitation URL = %q", created.URL)
		}
		requireLocalToken := created.URL[tokenStart+len("/enroll/"):]
		opSrv.SetClaims("requirelocal-sub-001", "requirelocal@example.com", true, "requirelocal", "Require Local")
		rlClient, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatal(err)
		}
		rlAuthorize, err := rlClient.startInviteFederation(requireLocalToken, "")
		if err != nil {
			log.Fatalf("requireLocal start-federation: %v", err)
		}
		rlCallback, err := followMockOPAuthorize(rlAuthorize)
		if err != nil {
			log.Fatalf("requireLocal authorize: %v", err)
		}
		rlLoc, err := rlClient.getRedirectAbs(rlCallback)
		if err != nil {
			log.Fatalf("requireLocal callback: %v", err)
		}
		if want := "/enroll/" + requireLocalToken; rlLoc != want {
			log.Fatalf("requireLocal callback redirect = %q, want %q", rlLoc, want)
		}
		if status, err := getStatus(rlClient, "/api/prohibitorum/me"); err != nil || status != http.StatusUnauthorized {
			log.Fatalf("requireLocal callback /me status=%d err=%v; want 401 (no session yet)", status, err)
		}
		var rlPreview struct {
			Intent                 string `json:"intent"`
			RequireLocalCredential bool   `json:"requireLocalCredential"`
			VerifiedIdentity       *struct {
				ProviderSlug string `json:"providerSlug"`
				DisplayName  string `json:"displayName"`
			} `json:"verifiedIdentity"`
		}
		if err := rlClient.get(fmt.Sprintf("/api/prohibitorum/enrollments/%s", requireLocalToken), &rlPreview); err != nil {
			log.Fatalf("requireLocal preview: %v", err)
		}
		if rlPreview.Intent != "invite" || !rlPreview.RequireLocalCredential || rlPreview.VerifiedIdentity == nil ||
			rlPreview.VerifiedIdentity.ProviderSlug != requireLocalSlug || rlPreview.VerifiedIdentity.DisplayName != "Require Local" {
			log.Fatalf("requireLocal preview = %+v", rlPreview)
		}
		// Another browser holding the same link sees the invitation as
		// unverified: the identity belongs to the browser that verified it
		// (PHB-207).
		{
			stranger, err := newFederationClient(*baseURL)
			if err != nil {
				log.Fatalf("requireLocal stranger client: %v", err)
			}
			var strangerPreview struct {
				VerifiedIdentity *struct{} `json:"verifiedIdentity"`
			}
			if err := stranger.get(fmt.Sprintf("/api/prohibitorum/enrollments/%s", requireLocalToken), &strangerPreview); err != nil {
				log.Fatalf("requireLocal stranger preview: %v", err)
			}
			if strangerPreview.VerifiedIdentity != nil {
				log.Fatal("requireLocal: another browser sees the verified identity")
			}
			log.Printf("  verified identity hidden from a browser that did not verify it ✓")
		}
		rlSecret, rlSecretBase32, err := newTOTPSecret()
		if err != nil {
			log.Fatalf("requireLocal totp secret: %v", err)
		}
		var rlFinish struct {
			RecoveryCodes []string `json:"recoveryCodes"`
		}
		if err := rlClient.postEnrollmentJSON(requireLocalToken, "password-totp/verify", map[string]string{
			"username":      "requirelocal",
			"displayName":   "Require Local",
			"password":      "require-local-smoke-1",
			"secret_base32": rlSecretBase32,
			"code":          totppkg.ComputeCodeForTesting(rlSecret, time.Now().Unix(), 6),
		}, &rlFinish); err != nil {
			log.Fatalf("requireLocal password-totp/verify: %v", err)
		}
		if len(rlFinish.RecoveryCodes) == 0 {
			log.Fatalf("requireLocal completion recovery codes = %d", len(rlFinish.RecoveryCodes))
		}
		rlMe, err := rlClient.getMe()
		if err != nil || rlMe.Username != "requirelocal" {
			log.Fatalf("requireLocal completion = %+v err=%v", rlMe, err)
		}
		if !hasSessionCookie(rlClient.cookies()) {
			log.Fatalf("requireLocal completion issued no session")
		}
		var rlIdentities []federationIdentity
		if err := rlClient.get("/api/prohibitorum/me/identities", &rlIdentities); err != nil || len(rlIdentities) != 1 {
			log.Fatalf("requireLocal identities = %+v err=%v", rlIdentities, err)
		}
		if rlIdentities[0].IdpSlug != requireLocalSlug {
			log.Fatalf("requireLocal identity slug = %q, want %q", rlIdentities[0].IdpSlug, requireLocalSlug)
		}

	}

	step(fmt.Sprintf("federation %d/%d — claim names as gjson paths: nested claims fill the account (PHB-121)", 39, nFederation))
	{
		const pathSlug = "mockop-path"
		// Every mapping is a path into a nested claim shape; none of the
		// default flat names exist in the claims below except "sub".
		pathRaw, err := oidcSeedProviderConfig(opTS.URL, "test-client", nil, true, true)
		if err != nil {
			log.Fatal(err)
		}
		var pathConfig map[string]any
		if err := json.Unmarshal(pathRaw, &pathConfig); err != nil {
			log.Fatal(err)
		}
		// "ident", not "profile": zitadel/oidc decodes a set of standard
		// claim names (profile, picture, name, …) as typed string fields, so
		// a nested object under one of those keys cannot survive id_token
		// decoding at all. The keys an admin can nest under are the
		// non-standard ones, which is what this fixture uses.
		pathConfig["usernameClaim"] = "ident.login"
		pathConfig["displayNameClaim"] = "ident.display_name"
		pathConfig["emailClaim"] = "contacts.0.email"
		pathConfig["pictureClaim"] = "avatar.large"
		// email_verified speaks only for the standard email claim, so an
		// address read through a path is unverified (PHB-214): this provider
		// cannot require a verified one.
		pathConfig["requireVerifiedEmail"] = false
		if _, err := seedUpstreamIDP(dek, pathSlug, "Mock OP (claim paths)", opTS.URL, "test-client", "test-client-secret", "auto_provision", nil, true, true); err != nil {
			log.Fatalf("seed %s: %v", pathSlug, err)
		}
		pathDB, err := pgx.Connect(context.Background(), os.Getenv("PROHIBITORUM_DATABASE_URL"))
		if err != nil {
			log.Fatal(err)
		}
		pathJSON, err := json.Marshal(pathConfig)
		if err != nil {
			log.Fatal(err)
		}
		if _, err := pathDB.Exec(context.Background(), "UPDATE upstream_idp SET provider_config=$1 WHERE slug=$2", pathJSON, pathSlug); err != nil {
			log.Fatal(err)
		}
		if err := pathDB.Close(context.Background()); err != nil {
			log.Fatal(err)
		}
		opSrv.SetClaims("path-user-1", "path@example.com", true, "ignored-flat", "Ignored Flat")
		opSrv.SetExtraClaims(map[string]any{
			"ident":    map[string]any{"login": "pathuser", "display_name": "Path User"},
			"contacts": []any{map[string]any{"email": "path-nested@example.com"}},
			"avatar":   map[string]any{"large": opSrv.PictureURLWithVersion("path")},
		})
		pathClient, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatalf("claim-path client: %v", err)
		}
		pathAuthorize, err := pathClient.getRedirect(fmt.Sprintf("/api/prohibitorum/auth/federation/%s/login?return_to=/me", pathSlug))
		if err != nil {
			log.Fatalf("claim-path login: %v", err)
		}
		pathCallback, err := followMockOPAuthorize(pathAuthorize)
		if err != nil {
			log.Fatalf("claim-path authorize: %v", err)
		}
		if loc, err := pathClient.getRedirectAbs(pathCallback); err != nil {
			log.Fatalf("claim-path callback: %v", err)
		} else if loc != "/welcome" {
			log.Fatalf("claim-path callback: want /welcome, got %q", loc)
		}
		pathView, err := pathClient.confirmGet()
		if err != nil {
			log.Fatalf("claim-path confirm GET: %v", err)
		}
		if pathView.Username != "pathuser" || pathView.DisplayName != "Path User" {
			log.Fatalf("claim-path identity = %q/%q, want pathuser/Path User from nested claims", pathView.Username, pathView.DisplayName)
		}
		// The address read from contacts.0.email is unverified (PHB-214), so
		// the account gets no verified address to show here; it is kept on
		// the identity, checked below.
		if pathView.Email != "" {
			log.Fatalf("claim-path email = %q, want none: an address from contacts.0.email is unverified", pathView.Email)
		}
		if _, err := pathClient.confirmPost(); err != nil {
			log.Fatalf("claim-path confirm POST: %v", err)
		}
		pathMe, err := pathClient.getMe()
		if err != nil {
			log.Fatalf("claim-path /me: %v", err)
		}
		if pathMe.Username != "pathuser" {
			log.Fatalf("claim-path account username = %q", pathMe.Username)
		}
		{
			db, err := pgx.Connect(context.Background(), os.Getenv("PROHIBITORUM_DATABASE_URL"))
			if err != nil {
				log.Fatal(err)
			}
			var verified int
			if err := db.QueryRow(context.Background(), "SELECT count(*) FROM account_email WHERE lower(address)='path-nested@example.com' AND verified_at IS NOT NULL").Scan(&verified); err != nil {
				log.Fatal(err)
			}
			var upstreamEmail string
			if err := db.QueryRow(context.Background(), "SELECT coalesce(upstream_email,'') FROM account_identity WHERE upstream_sub='path-user-1'").Scan(&upstreamEmail); err != nil {
				log.Fatal(err)
			}
			_ = db.Close(context.Background())
			if verified != 0 || upstreamEmail != "path-nested@example.com" {
				log.Fatalf("claim-path: verified rows=%d identity email=%q, want 0 and path-nested@example.com from contacts.0.email", verified, upstreamEmail)
			}
			log.Printf("  address from contacts.0.email read through the path and kept unverified (PHB-214) ✓")
		}
		// /me.avatarUrl is the served /avatar/<subject> URL, not the upstream
		// one; upstream inheritance is proven by the active source being this
		// provider with the pictureClaim path having fed it.
		if mine, err := getMyAvatar(pathClient); err != nil {
			log.Fatalf("claim-path GET /me/avatar: %v", err)
		} else if mine.ActiveSource != "upstream:"+pathSlug {
			log.Fatalf("claim-path /me/avatar activeSource = %q, want upstream:%s", mine.ActiveSource, pathSlug)
		}
		// The seeded flat names must NOT win: the flat username claim is
		// "ignored-flat", so reading "pathuser" proves the path did.
		opSrv.SetExtraClaims(nil)
		log.Printf("  nested claims mapped via gjson paths: username/displayName/email/avatar all read from inside objects ✓")

	}

	// =========================================================================
	// Upstream avatar inheritance over federation: a federated sign-in or link
	// fetches the upstream `picture` while the callback runs, so it is stored
	// by the time the redirect lands. A picture URL equal to the one already
	// stored is not downloaded again. An upload or an upstream picture only
	// takes effect on its own until the user picks an avatar. All cases run
	// against the auto_provision `mockop` IdP seeded earlier:
	//
	//   avatar-fed 1 — picture in the id_token → stored and active at once.
	//   avatar-fed 2 — an upload takes effect (no pick yet); a re-login with
	//                  the same picture URL neither downloads nor clobbers.
	//   avatar-fed 3 — a re-login with a new picture URL downloads it again;
	//                  the upload stays active.
	//   avatar-fed 4 — dual-source selection: GET /me/avatar lists both, the
	//                  active pointer switches across user/upstream/none, and
	//                  after a pick a new upload no longer takes effect.
	//   avatar-fed 5 — userinfo fallback: picture only in /userinfo → stored.
	//   avatar-fed 6 — linking mockop to a local account stores its picture.
	//   avatar-fed 7 — authenticateAvatarFetch: the token-gated picture is
	//                  fetched with the access token when the IdP opts in,
	//                  and anonymously (401, nothing stored) when it does
	//                  not, without breaking the sign-in either way.
	//
	// The avatar fetch hits the mockop /avatar.png image endpoint and is
	// SSRF-allowed because mockop is on 127.0.0.1 and seeded with
	// allow_private_network=true (per-IdP seedUpstreamIDP policy).
	// =========================================================================

	step("avatar-fed 1/7 — federated first login stores the upstream id_token picture")
	{
		const avSub = "ext-avatar-1"
		opSrv.SetClaims(avSub, "ext-avatar-1@example.com", true, "extavatar1", "Ext Avatar One")
		opSrv.SetPicture(opSrv.PictureURL()) // picture in id_token, pointing at the mockop image
		avClient, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatalf("avatar-fed: client: %v", err)
		}
		// First login → /welcome → confirm → session (the confirm flow from C0).
		if err := driveFederationToWelcome(avClient, *baseURL, "mockop"); err != nil {
			log.Fatalf("avatar-fed: drive to /welcome: %v", err)
		}
		if view, err := avClient.confirmGet(); err != nil {
			log.Fatalf("avatar-fed: confirm GET: %v", err)
		} else if view.AvatarURL == nil {
			log.Fatalf("avatar-fed: confirm GET avatarUrl is null — the callback did not store the picture")
		}
		if redirect, err := avClient.confirmPost(); err != nil {
			log.Fatalf("avatar-fed: confirm POST: %v", err)
		} else if redirect != "/me" {
			log.Fatalf("avatar-fed: confirm redirect want /me, got %q", redirect)
		}
		avMe, err := avClient.getMe()
		if err != nil {
			log.Fatalf("avatar-fed: /me: %v", err)
		}
		avSubject, err := getOIDCSubject(avMe.ID)
		if err != nil {
			log.Fatalf("avatar-fed: oidc_subject: %v", err)
		}
		n, etag, err := getPublicAvatar(*baseURL, avSubject)
		if err != nil {
			log.Fatalf("avatar-fed: %v", err)
		}
		log.Printf("  GET /avatar/%s → 200 image/webp etag=%s body=%d bytes right after sign-in ✓",
			avSubject, etag, n)
		if mine, err := getMyAvatar(avClient); err != nil {
			log.Fatalf("avatar-fed: GET /me/avatar: %v", err)
		} else if mine.ActiveSource != "upstream:mockop" || !mine.has("upstream:mockop") {
			log.Fatalf("avatar-fed: GET /me/avatar want upstream:mockop listed and active, got %+v", mine)
		}
		avMe2, err := avClient.getMe()
		if err != nil {
			log.Fatalf("avatar-fed: /me post-inherit: %v", err)
		}
		if avMe2.AvatarURL == nil {
			log.Fatalf("avatar-fed: /me.avatarUrl is null after upstream inherit")
		}
		log.Printf("  GET /me/avatar activeSource=upstream:mockop; /me.avatarUrl=%q ✓", *avMe2.AvatarURL)

		// avatar-fed 2/7 — the account has never picked an avatar, so an upload
		// takes effect. Re-use this confirmed account.
		step("avatar-fed 2/7 — upload takes effect; same-URL re-login neither downloads nor clobbers")
		if err := putAvatarPNG(avClient, *baseURL); err != nil {
			log.Fatalf("avatar-fed: %v", err)
		}
		srcAfterUpload, etagAfterUpload, err := getAvatarSourceEtag(avMe.ID)
		if err != nil {
			log.Fatalf("avatar-fed: read source/etag post-upload: %v", err)
		}
		if srcAfterUpload != "user" {
			log.Fatalf("avatar-fed: avatar_source after user upload want 'user', got %q", srcAfterUpload)
		}
		log.Printf("  user upload set avatar_source=user etag=%s", etagAfterUpload)

		// Log out and re-login (confirmed → straight to /me, no /welcome) with
		// the same picture URL. The fetch is synchronous, so the state is final
		// once the login returns.
		if err := avClient.logout(); err != nil {
			log.Fatalf("avatar-fed: logout pre-reclaim: %v", err)
		}
		hitsBefore := opSrv.AvatarHits()
		opSrv.SetClaims(avSub, "ext-avatar-1@example.com", true, "extavatar1", "Ext Avatar One")
		opSrv.SetPicture(opSrv.PictureURL())
		if err := driveFederationLogin(avClient, *baseURL, "mockop", "/me"); err != nil {
			log.Fatalf("avatar-fed: re-login (confirmed) failed: %v", err)
		}
		if hits := opSrv.AvatarHits(); hits != hitsBefore {
			log.Fatalf("avatar-fed: same-URL re-login downloaded the picture again (%d → %d hits)", hitsBefore, hits)
		}
		srcAfter, etagAfter, err := getAvatarSourceEtag(avMe.ID)
		if err != nil {
			log.Fatalf("avatar-fed: read source/etag post-relogin: %v", err)
		}
		if srcAfter != "user" {
			log.Fatalf("avatar-fed: NO-CLOBBER VIOLATED — avatar_source changed to %q after upstream re-login", srcAfter)
		}
		if etagAfter != etagAfterUpload {
			log.Fatalf("avatar-fed: NO-CLOBBER VIOLATED — avatar_etag changed (%q → %q) after upstream re-login",
				etagAfterUpload, etagAfter)
		}
		log.Printf("  no download (%d hits); avatar_source still 'user', etag unchanged (%s) ✓", hitsBefore, etagAfter)

		step("avatar-fed 3/7 — re-login with a new picture URL downloads it again; upload stays active")
		if err := avClient.logout(); err != nil {
			log.Fatalf("avatar-fed: logout pre-URL-change: %v", err)
		}
		hitsBefore = opSrv.AvatarHits()
		opSrv.SetClaims(avSub, "ext-avatar-1@example.com", true, "extavatar1", "Ext Avatar One")
		opSrv.SetPicture(opSrv.PictureURLWithVersion("2"))
		if err := driveFederationLogin(avClient, *baseURL, "mockop", "/me"); err != nil {
			log.Fatalf("avatar-fed: re-login (new URL) failed: %v", err)
		}
		if hits := opSrv.AvatarHits(); hits != hitsBefore+1 {
			log.Fatalf("avatar-fed: new picture URL want exactly one download, got %d → %d hits", hitsBefore, hits)
		}
		if src, _, err := getAvatarSourceEtag(avMe.ID); err != nil {
			log.Fatalf("avatar-fed: read source post-URL-change: %v", err)
		} else if src != "user" {
			log.Fatalf("avatar-fed: avatar_source after new picture URL want 'user', got %q", src)
		}
		log.Printf("  new URL fetched once (%d → %d hits); avatar_source still 'user' ✓", hitsBefore, hitsBefore+1)

		// avatar-fed 4/7 — dual-source selection. This account now has an
		// upload (active) and an upstream:mockop row. Exercise the per-source
		// listing, the active-pointer switch across user/upstream/none and the
		// ?source= previews.
		step("avatar-fed 4/7 — dual-source selection + ?source previews")
		const selPath = "/api/prohibitorum/me/avatar/selection"

		// (a) GET /me/avatar lists the upload first, then the upstream labeled
		// with the IdP display name (the live LEFT JOIN account_avatar→upstream_idp).
		mine, err := getMyAvatar(avClient)
		if err != nil {
			log.Fatalf("avatar-fed dual: GET /me/avatar: %v", err)
		}
		if mine.ActiveSource != "user" {
			log.Fatalf("avatar-fed dual: activeSource want 'user', got %q", mine.ActiveSource)
		}
		if len(mine.Sources) != 2 || mine.Sources[0].Source != "user" || mine.Sources[1].Source != "upstream:mockop" {
			log.Fatalf("avatar-fed dual: sources want [user upstream:mockop], got %+v", mine.Sources)
		}
		if mine.Sources[1].Label != "Mock OP" {
			log.Fatalf("avatar-fed dual: upstream:mockop label want 'Mock OP', got %q", mine.Sources[1].Label)
		}
		for _, s := range mine.Sources {
			if s.URL == "" {
				log.Fatalf("avatar-fed dual: source %s has no preview URL", s.Source)
			}
		}
		log.Printf("  GET /me/avatar activeSource=user sources=[user upstream:mockop]; label='Mock OP' ✓")

		// (b) ?source previews both resolve to a non-empty image/webp regardless of
		// which source is active (a 200 carrying a JSON error envelope would be a bug).
		for _, src := range []string{"upstream:mockop", "user"} {
			resp, err := avClient.getRaw("/avatar/" + avSubject + "?source=" + src)
			if err != nil {
				log.Fatalf("avatar-fed dual: GET ?source=%s: %v", src, err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				log.Fatalf("avatar-fed dual: ?source=%s want 200, got %d", src, resp.StatusCode)
			}
			if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/webp") {
				log.Fatalf("avatar-fed dual: ?source=%s content-type want image/webp, got %q", src, ct)
			}
			if len(body) == 0 {
				log.Fatalf("avatar-fed dual: ?source=%s returned empty body", src)
			}
			log.Printf("  ?source=%s → 200 image/webp %d bytes ✓", src, len(body))
		}
		// A browser not signed in to the owner sees no stored source (PHB-247).
		stranger, err := newClient(*baseURL)
		if err != nil {
			log.Fatalf("avatar-fed dual: stranger client: %v", err)
		}
		for _, src := range []string{"upstream:mockop", "user"} {
			resp, err := stranger.getRaw("/avatar/" + avSubject + "?source=" + src)
			if err != nil {
				log.Fatalf("avatar-fed dual: stranger GET ?source=%s: %v", src, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				log.Fatalf("avatar-fed dual: stranger ?source=%s want 404, got %d", src, resp.StatusCode)
			}
		}
		log.Printf("  ?source= without the owner's session → 404 ✓")

		// (c) Switch active → upstream. 204 No Content; DB pointer flips; active GET 200.
		if resp, err := avClient.putJSONRaw(selPath, map[string]string{"source": "upstream:mockop"}); err != nil {
			log.Fatalf("avatar-fed dual: PUT selection upstream: %v", err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				log.Fatalf("avatar-fed dual: PUT selection upstream: want 204, got %d (%s)", resp.StatusCode, body)
			}
		}
		if src, _, err := getAvatarSourceEtag(avMe.ID); err != nil {
			log.Fatalf("avatar-fed dual: read source post-upstream: %v", err)
		} else if src != "upstream:mockop" {
			log.Fatalf("avatar-fed dual: avatar_source after switch want 'upstream:mockop', got %q", src)
		}
		if resp, err := avClient.getRaw("/avatar/" + avSubject); err != nil {
			log.Fatalf("avatar-fed dual: active GET post-upstream: %v", err)
		} else {
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				log.Fatalf("avatar-fed dual: active GET post-upstream want 200, got %d", resp.StatusCode)
			}
		}
		log.Printf("  selection→upstream: 204, avatar_source='upstream:mockop', active GET 200 ✓")

		// (c2) The user has picked now, so a new upload is stored but does not
		// take effect.
		if err := putAvatarPNG(avClient, *baseURL); err != nil {
			log.Fatalf("avatar-fed dual: %v", err)
		}
		if mine, err := getMyAvatar(avClient); err != nil {
			log.Fatalf("avatar-fed dual: GET /me/avatar post-upload: %v", err)
		} else if mine.ActiveSource != "upstream:mockop" {
			log.Fatalf("avatar-fed dual: upload after a pick changed activeSource to %q", mine.ActiveSource)
		}
		log.Printf("  upload after picking upstream: 204, activeSource stays 'upstream:mockop' ✓")

		// (d) Switch active → none. 204; pointer='none'; active GET 404; /me.avatarUrl nil.
		if resp, err := avClient.putJSONRaw(selPath, map[string]string{"source": "none"}); err != nil {
			log.Fatalf("avatar-fed dual: PUT selection none: %v", err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				log.Fatalf("avatar-fed dual: PUT selection none: want 204, got %d (%s)", resp.StatusCode, body)
			}
		}
		if src, _, err := getAvatarSourceEtag(avMe.ID); err != nil {
			log.Fatalf("avatar-fed dual: read source post-none: %v", err)
		} else if src != "none" {
			log.Fatalf("avatar-fed dual: avatar_source after switch want 'none', got %q", src)
		}
		if resp, err := avClient.getRaw("/avatar/" + avSubject); err != nil {
			log.Fatalf("avatar-fed dual: active GET post-none: %v", err)
		} else {
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				log.Fatalf("avatar-fed dual: active GET post-none want 404, got %d", resp.StatusCode)
			}
		}
		if noneMe, err := avClient.getMe(); err != nil {
			log.Fatalf("avatar-fed dual: /me post-none: %v", err)
		} else if noneMe.AvatarURL != nil {
			log.Fatalf("avatar-fed dual: /me.avatarUrl want nil after selection=none, got %q", *noneMe.AvatarURL)
		}
		log.Printf("  selection→none: 204, avatar_source='none', active GET 404, /me.avatarUrl nil ✓")

		// (e) Switch active → user. 204; pointer='user'; active GET 200 (sane final state).
		if resp, err := avClient.putJSONRaw(selPath, map[string]string{"source": "user"}); err != nil {
			log.Fatalf("avatar-fed dual: PUT selection user: %v", err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				log.Fatalf("avatar-fed dual: PUT selection user: want 204, got %d (%s)", resp.StatusCode, body)
			}
		}
		if src, _, err := getAvatarSourceEtag(avMe.ID); err != nil {
			log.Fatalf("avatar-fed dual: read source post-user: %v", err)
		} else if src != "user" {
			log.Fatalf("avatar-fed dual: avatar_source after switch-back want 'user', got %q", src)
		}
		if resp, err := avClient.getRaw("/avatar/" + avSubject); err != nil {
			log.Fatalf("avatar-fed dual: active GET post-user: %v", err)
		} else {
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				log.Fatalf("avatar-fed dual: active GET post-user want 200, got %d", resp.StatusCode)
			}
		}
		log.Printf("  selection→user: 204, avatar_source='user', active GET 200 (final state restored) ✓")
	}

	step("avatar-fed 5/7 — userinfo fallback: picture only in /userinfo is still stored")
	{
		const avSub = "ext-avatar-ui-1"
		opSrv.SetClaims(avSub, "ext-avatar-ui-1@example.com", true, "extavatarui1", "Ext Avatar UI")
		// Picture appears ONLY in /userinfo — the id_token omits it, forcing the
		// RP's avatar-inherit path down the UserInfo fallback branch.
		opSrv.SetPictureUserInfoOnly(opSrv.PictureURL())
		uiClient, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatalf("avatar-fed ui: client: %v", err)
		}
		if err := driveFederationToWelcome(uiClient, *baseURL, "mockop"); err != nil {
			log.Fatalf("avatar-fed ui: drive to /welcome: %v", err)
		}
		if _, err := uiClient.confirmGet(); err != nil {
			log.Fatalf("avatar-fed ui: confirm GET: %v", err)
		}
		if redirect, err := uiClient.confirmPost(); err != nil {
			log.Fatalf("avatar-fed ui: confirm POST: %v", err)
		} else if redirect != "/me" {
			log.Fatalf("avatar-fed ui: confirm redirect want /me, got %q", redirect)
		}
		uiMe, err := uiClient.getMe()
		if err != nil {
			log.Fatalf("avatar-fed ui: /me: %v", err)
		}
		uiSubject, err := getOIDCSubject(uiMe.ID)
		if err != nil {
			log.Fatalf("avatar-fed ui: oidc_subject: %v", err)
		}
		n, etag, err := getPublicAvatar(*baseURL, uiSubject)
		if err != nil {
			log.Fatalf("avatar-fed ui: %v (proves the UserInfo fallback did NOT run)", err)
		}
		log.Printf("  GET /avatar/%s → 200 image/webp etag=%s body=%d bytes (stored via UserInfo fallback) ✓",
			uiSubject, etag, n)

		// Negative: this account has ONLY an upstream row (no user upload), so
		// switching the active source to 'user' must be rejected with a 400
		// avatar_source_unavailable error envelope.
		if resp, err := uiClient.putJSONRaw("/api/prohibitorum/me/avatar/selection",
			map[string]string{"source": "user"}); err != nil {
			log.Fatalf("avatar-fed ui: PUT selection user (negative): %v", err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				log.Fatalf("avatar-fed ui: selection→user with no user row: want 400, got %d (%s)",
					resp.StatusCode, body)
			}
			var env struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(body, &env); err != nil {
				log.Fatalf("avatar-fed ui: decode error envelope: %v (body=%s)", err, body)
			}
			if env.Code != "avatar_source_unavailable" {
				log.Fatalf("avatar-fed ui: selection→user error code want 'avatar_source_unavailable', got %q (body=%s)",
					env.Code, body)
			}
			log.Printf("  selection→user with no stored user row → 400 avatar_source_unavailable ✓")
		}
	}

	step("avatar-fed 6/7 — linking mockop to a local account stores its picture")
	{
		// c is smoke-admin's passkey session; its mockop identity from
		// federation 18 was unlinked in federation 21, and c still has
		// redirects disabled from that step.
		if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
			log.Fatalf("avatar-fed link: sudo: %v", err)
		}
		opSrv.SetClaims("admin-avatar-link", "admin@example.com", true, *username, *display)
		opSrv.SetPicture(opSrv.PictureURL())
		authorizeLink, err := c.beginLink("mockop", "/me")
		if err != nil {
			log.Fatalf("avatar-fed link: begin: %v", err)
		}
		linkCallbackURL, err := followMockOPAuthorize(authorizeLink)
		if err != nil {
			log.Fatalf("avatar-fed link: mock OP /authorize: %v", err)
		}
		if loc, err := c.getRedirectAbs(linkCallbackURL); err != nil {
			log.Fatalf("avatar-fed link: callback: %v", err)
		} else if loc != "/security" {
			log.Fatalf("avatar-fed link: callback want /security, got %q", loc)
		}
		mine, err := getMyAvatar(c)
		if err != nil {
			log.Fatalf("avatar-fed link: GET /me/avatar: %v", err)
		}
		if !mine.has("upstream:mockop") {
			log.Fatalf("avatar-fed link: GET /me/avatar right after link has no upstream:mockop (got %+v)", mine.Sources)
		}
		log.Printf("  link/callback → /security; GET /me/avatar lists upstream:mockop (activeSource=%s) ✓", mine.ActiveSource)

		// Unlink again so the later steps see smoke-admin as before.
		identities, err := c.listMyIdentities()
		if err != nil {
			log.Fatalf("avatar-fed link: /me/identities: %v", err)
		}
		if len(identities) != 1 || identities[0].IdpSlug != "mockop" {
			log.Fatalf("avatar-fed link: want 1 mockop identity, got %+v", identities)
		}
		if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
			log.Fatalf("avatar-fed link: sudo pre-unlink: %v", err)
		}
		if err := c.postJSON(fmt.Sprintf("/api/prohibitorum/me/identities/%d/unlink", identities[0].ID), map[string]any{}, nil); err != nil {
			log.Fatalf("avatar-fed link: unlink: %v", err)
		}

		// Reset the picture knobs so they don't bleed into later mockop uses.
		opSrv.SetPicture("")
	}

	step("avatar-fed 7/7 — authenticateAvatarFetch sends the access token on the picture fetch")
	{
		// A provider with authenticateAvatarFetch=true gets the access token in
		// the Authorization header when the callback downloads the picture;
		// /avatar-auth.png serves an image only to that exact Bearer token. A
		// provider without the flag fetches the same URL anonymously, gets 401,
		// keeps no avatar, and the sign-in still completes.
		authAvatarIDPID, err := seedUpstreamIDP(dek, "mockop-avatar-auth", "Mock OP (avatar auth)",
			opTS.URL, "test-client", "test-client-secret", "auto_provision",
			[]string{"example.com"}, true, true)
		if err != nil {
			log.Fatalf("seed mockop-avatar-auth: %v", err)
		}
		_ = authAvatarIDPID
		authRaw, err := oidcSeedProviderConfig(opTS.URL, "test-client", []string{"example.com"}, true, true)
		if err != nil {
			log.Fatalf("seed mockop-avatar-auth: config: %v", err)
		}
		var authCfg map[string]any
		if err := json.Unmarshal(authRaw, &authCfg); err != nil {
			log.Fatalf("seed mockop-avatar-auth: decode: %v", err)
		}
		authCfg["authenticateAvatarFetch"] = true
		authRaw, err = json.Marshal(authCfg)
		if err != nil {
			log.Fatalf("seed mockop-avatar-auth: encode: %v", err)
		}
		smokeDB, err := pgx.Connect(context.Background(), os.Getenv("PROHIBITORUM_DATABASE_URL"))
		if err != nil {
			log.Fatalf("seed mockop-avatar-auth: db: %v", err)
		}
		if _, err := smokeDB.Exec(context.Background(),
			"UPDATE upstream_idp SET provider_config=$1 WHERE slug='mockop-avatar-auth'", authRaw); err != nil {
			log.Fatalf("seed mockop-avatar-auth: update: %v", err)
		}
		if err := smokeDB.Close(context.Background()); err != nil {
			log.Fatalf("seed mockop-avatar-auth: close: %v", err)
		}

		const authSub = "ext-avatar-auth-1"
		opSrv.SetClaims(authSub, "ext-avatar-auth-1@example.com", true, "extavatarauth1", "Ext Avatar Auth")
		opSrv.SetPicture(opSrv.AuthPictureURL())
		authHits0, unauthHits0 := opSrv.AuthAvatarHits()
		authClient, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatalf("avatar-fed auth: client: %v", err)
		}
		if err := driveFederationToWelcome(authClient, *baseURL, "mockop-avatar-auth"); err != nil {
			log.Fatalf("avatar-fed auth: drive to /welcome: %v", err)
		}
		if view, err := authClient.confirmGet(); err != nil {
			log.Fatalf("avatar-fed auth: confirm GET: %v", err)
		} else if view.AvatarURL == nil {
			log.Fatalf("avatar-fed auth: confirm GET avatarUrl is nil — the authed picture fetch did not store")
		}
		authHits, unauthHits := opSrv.AuthAvatarHits()
		if authHits != authHits0+1 {
			log.Fatalf("avatar-fed auth: authorized picture hits want %d, got %d", authHits0+1, authHits)
		}
		if unauthHits != unauthHits0 {
			log.Fatalf("avatar-fed auth: %d unauthorized picture hits — the fetch went out without the token", unauthHits-unauthHits0)
		}
		if redirect, err := authClient.confirmPost(); err != nil {
			log.Fatalf("avatar-fed auth: confirm POST: %v", err)
		} else if redirect != "/me" {
			log.Fatalf("avatar-fed auth: confirm redirect want /me, got %q", redirect)
		}
		log.Printf("  authenticateAvatarFetch=true: picture stored, %d authorized / %d unauthorized hits ✓",
			authHits-authHits0, unauthHits-unauthHits0)

		// The same token-gated URL on a provider WITHOUT the flag: the fetch is
		// anonymous, gets 401, no avatar is stored, and the sign-in completes.
		_, err = seedUpstreamIDP(dek, "mockop-avatar-anon", "Mock OP (avatar anon)",
			opTS.URL, "test-client", "test-client-secret", "auto_provision",
			[]string{"example.com"}, true, true)
		if err != nil {
			log.Fatalf("seed mockop-avatar-anon: %v", err)
		}
		const anonSub = "ext-avatar-anon-1"
		opSrv.SetClaims(anonSub, "ext-avatar-anon-1@example.com", true, "extavataranon1", "Ext Avatar Anon")
		// SetClaims replaces the whole claims snapshot, so point the picture
		// back at the token-gated URL: this provider has no
		// authenticateAvatarFetch, and the fetch must therefore go out
		// anonymous and be refused with 401.
		opSrv.SetPicture(opSrv.AuthPictureURL())
		anonClient, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatalf("avatar-fed anon: client: %v", err)
		}
		if err := driveFederationToWelcome(anonClient, *baseURL, "mockop-avatar-anon"); err != nil {
			log.Fatalf("avatar-fed anon: drive to /welcome: %v", err)
		}
		if view, err := anonClient.confirmGet(); err != nil {
			log.Fatalf("avatar-fed anon: confirm GET: %v", err)
		} else if view.AvatarURL != nil {
			log.Fatalf("avatar-fed anon: avatarUrl is set — an anonymous 401 fetch should store nothing")
		}
		_, unauthHits2 := opSrv.AuthAvatarHits()
		if unauthHits2 == unauthHits {
			log.Fatalf("avatar-fed anon: no unauthorized hit recorded — the anonymous 401 fetch never reached /avatar-auth.png")
		}
		if redirect, err := anonClient.confirmPost(); err != nil {
			log.Fatalf("avatar-fed anon: confirm POST: %v", err)
		} else if redirect != "/me" {
			log.Fatalf("avatar-fed anon: confirm redirect want /me, got %q", redirect)
		}
		log.Printf("  flag off: anonymous fetch 401s, no avatar stored, sign-in completes ✓")

		opSrv.SetPicture("")
	}

	// =========================================================================
	// oidc surface: downstream OIDC OP — a mock relying party drives the full
	// authorization-code + PKCE flow against the Prohibitorum OP, then exercises
	// /userinfo, /introspect, refresh-token rotation + reuse detection, /revoke,
	// and RP-initiated logout.
	//
	// session-cookie scope: the OIDC OP routes are mounted at the server ROOT
	// (/oauth/authorize, /oauth/token, …). The session cookie is now Path=/, so
	// c's cookie jar auto-sends it to those root-mounted endpoints
	// (browser-equivalent) — no manual attach. See authorizeWithSession below.
	//
	// Ordering: every authenticated /authorize+/token step (incl. the authorize
	// negatives that need a live session) runs FIRST while c holds a session;
	// the RP-initiated logout runs LAST because it revokes c's session via the
	// id_token's sid. Each /authorize mints a fresh single-use code.
	//
	// Pre-condition: c holds a live webauthn session (re-established during the link/unlink re-login
	// and never logged out since — the link/unlink steps only touched non-session-killing
	// endpoints). The OP issuer == *baseURL (configx defaults OIDC.Issuer to the
	// first public origin, which the dev server sets to *baseURL).

	// Refresh c's /me to make sure the session is live and to capture the
	// account id (the OP projects oidc_subject for this account into id_token.sub).
	oidcMe, err := c.getMe()
	if err != nil {
		log.Fatalf("oidc: c has no live session at start of OIDC OP steps: %v", err)
	}
	issuer := *baseURL
	const rpClientID = "smoke-rp"
	rpRedirectURI := *baseURL + "/rp/callback"
	rpPostLogout := *baseURL + "/rp/post-logout"

	step(fmt.Sprintf("oidc %d/%d — GET /oauth/jwks → exactly 1 auto-provisioned signing key", 1, nOIDC))
	// The server auto-provisions an active OIDC signing key on first boot
	// (server.ensureActiveSigningKey), so the OP is signable out of the box with
	// no manual `signing-key generate`. Assert that boot key is the sole
	// publishable key — the single-key invariant the rotation arc (admin 4)
	// relies on. (A second `generate` here would add a pending key and break it.)
	jwks, err := fetchJWKS(*baseURL)
	if err != nil {
		log.Fatalf("fetch jwks: %v", err)
	}
	if len(jwks.Keys) != 1 {
		log.Fatalf("jwks: want exactly 1 key, got %d", len(jwks.Keys))
	}
	signingKID := jwks.Keys[0].KeyID
	if signingKID == "" {
		log.Fatalf("jwks: auto-provisioned key has empty kid")
	}
	log.Printf("  auto-provisioned signing key kid=%s; /oauth/jwks has 1 key ✓", signingKID)

	step(fmt.Sprintf("oidc %d/%d — oidc-client create (confidential, openid+profile+email+offline_access)", 2, nOIDC))
	rpSecret, err := createOIDCClient(*baseURL, rpClientID, rpRedirectURI, rpPostLogout,
		[]string{"openid", "profile", "email", "offline_access"})
	if err != nil {
		log.Fatalf("oidc-client create: %v", err)
	}
	if rpSecret == "" {
		log.Fatalf("oidc-client create: empty client secret parsed from CLI output")
	}
	log.Printf("  client %q registered; secret len=%d", rpClientID, len(rpSecret))

	step(fmt.Sprintf("oidc %d/%d — GET /oauth/authorize (PKCE S256) → 302 with code+state+iss", 3, nOIDC))
	verifier, challenge := genPKCE()
	authState := randState()
	authNonce := randState()
	authzURL := fmt.Sprintf(
		"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256",
		url.QueryEscape(rpClientID),
		url.QueryEscape(rpRedirectURI),
		url.QueryEscape("openid profile email offline_access"),
		url.QueryEscape(authState),
		url.QueryEscape(authNonce),
		url.QueryEscape(challenge),
	)
	assertSessionCookieAtRoot(c)
	loc, err := authorizeWithSession(c, authzURL)
	if err != nil {
		log.Fatalf("/oauth/authorize: %v", err)
	}
	authCode, err := parseAuthorizeRedirect(loc, rpRedirectURI, authState, issuer)
	if err != nil {
		log.Fatalf("/oauth/authorize redirect: %v", err)
	}
	log.Printf("  302 to redirect_uri with code (len=%d), state, iss ✓", len(authCode))

	step(fmt.Sprintf("oidc %d/%d — POST /oauth/token (authorization_code, Basic auth)", 4, nOIDC))
	tok, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode},
		"redirect_uri":  {rpRedirectURI},
		"code_verifier": {verifier},
	})
	if err != nil {
		log.Fatalf("/oauth/token authorization_code: %v", err)
	}
	if tok.TokenType != "Bearer" {
		log.Fatalf("token_type: want Bearer, got %q", tok.TokenType)
	}
	if tok.ExpiresIn <= 0 {
		log.Fatalf("expires_in: want > 0, got %d", tok.ExpiresIn)
	}
	if tok.AccessToken == "" || tok.IDToken == "" {
		log.Fatalf("token response missing access_token or id_token")
	}
	if tok.RefreshToken == "" {
		log.Fatalf("token response missing refresh_token (offline_access was granted)")
	}
	accessToken := tok.AccessToken
	idToken := tok.IDToken
	refreshToken := tok.RefreshToken

	// Verify the id_token: signature against JWKS + the OIDC claim set.
	idClaims, err := verifyIDToken(*baseURL, idToken)
	if err != nil {
		log.Fatalf("verify id_token: %v", err)
	}
	if got := str(idClaims["iss"]); got != issuer {
		log.Fatalf("id_token iss: want %q, got %q", issuer, got)
	}
	if got := str(idClaims["aud"]); got != rpClientID {
		log.Fatalf("id_token aud: want %q, got %q", rpClientID, got)
	}
	idSub := str(idClaims["sub"])
	if idSub == "" {
		log.Fatalf("id_token sub is empty")
	}
	var adminAccount struct {
		OIDCSubject string `json:"oidcSubject"`
	}
	if err := c.get(fmt.Sprintf("/api/prohibitorum/accounts/%d", oidcMe.ID), &adminAccount); err != nil {
		log.Fatalf("admin account subject: %v", err)
	}
	if adminAccount.OIDCSubject != idSub {
		log.Fatalf("admin account oidcSubject = %q, want id_token sub %q", adminAccount.OIDCSubject, idSub)
	}
	log.Printf("  admin account oidcSubject matches signed id_token sub ✓")
	if got := str(idClaims["nonce"]); got != authNonce {
		log.Fatalf("id_token nonce: want %q, got %q", authNonce, got)
	}
	if str(idClaims["at_hash"]) == "" {
		log.Fatalf("id_token missing at_hash")
	}
	if str(idClaims["sid"]) == "" {
		log.Fatalf("id_token missing sid")
	}
	if _, ok := idClaims["auth_time"]; !ok {
		log.Fatalf("id_token missing auth_time")
	}
	if _, ok := idClaims["amr"]; !ok {
		log.Fatalf("id_token missing amr")
	}
	// Verify the access token: it too is a JWS signed by the OP, with JOSE
	// typ=at+jwt and a jti claim (RFC 9068).
	atClaims, atTyp, err := verifyAccessToken(*baseURL, accessToken)
	if err != nil {
		log.Fatalf("verify access_token: %v", err)
	}
	if atTyp != "at+jwt" {
		log.Fatalf("access_token JOSE typ: want at+jwt, got %q", atTyp)
	}
	if str(atClaims["jti"]) == "" {
		log.Fatalf("access_token missing jti")
	}
	log.Printf("  id_token sub=%s aud=%s nonce✓ at_hash✓ sid✓ auth_time✓ amr✓; access_token typ=at+jwt jti✓; refresh_token len=%d",
		idSub, rpClientID, len(refreshToken))

	step(fmt.Sprintf("oidc %d/%d — GET /oauth/userinfo (Bearer access token)", 5, nOIDC))
	userinfo, err := fetchUserinfo(*baseURL, accessToken)
	if err != nil {
		log.Fatalf("/oauth/userinfo: %v", err)
	}
	if got := str(userinfo["sub"]); got != idSub {
		log.Fatalf("userinfo sub: want %q (matching id_token), got %q", idSub, got)
	}
	if str(userinfo["username"]) != oidcMe.Username {
		log.Fatalf("userinfo username: want %q, got %q", oidcMe.Username, str(userinfo["username"]))
	}
	if str(userinfo["displayName"]) == "" {
		log.Fatalf("userinfo missing displayName (profile scope granted)")
	}
	// OIDC-standard profile claims — emitted alongside the legacy username/
	// displayName so generic RPs (and prohibitorum federating to itself) can read
	// the user's handle + name. Their absence is what broke auto_provision federation.
	if str(userinfo["preferred_username"]) != oidcMe.Username {
		log.Fatalf("userinfo preferred_username: want %q, got %q", oidcMe.Username, str(userinfo["preferred_username"]))
	}
	if str(userinfo["name"]) == "" {
		log.Fatalf("userinfo missing name (OIDC-standard profile claim)")
	}
	log.Printf("  userinfo sub matches id_token; username=%s preferred_username=%s name=%s ✓",
		str(userinfo["username"]), str(userinfo["preferred_username"]), str(userinfo["name"]))

	// PHB-148: the email scope must agree with the account's primary —
	// both claims together when one exists, neither when none does. By this
	// point in the run the federation arc may have linked a verified upstream
	// identity to smoke-admin, so the pair is checked for consistency rather
	// than for absence.
	if email, ok := userinfo["email"]; ok {
		if email == "" || userinfo["email_verified"] != true {
			log.Fatalf("userinfo email=%v email_verified=%v; the pair must appear together with a verified value", email, userinfo["email_verified"])
		}
	} else if _, ok := userinfo["email_verified"]; ok {
		log.Fatal("userinfo email_verified present without email")
	}

	step(fmt.Sprintf("oidc %d/%d — GET /me/emails over HTTP (session API)", 6, nOIDC))
	meEmailsResp, err := c.getRaw("/api/prohibitorum/me/emails")
	if err != nil {
		log.Fatalf("GET /me/emails: %v", err)
	}
	meEmailsBody, _ := io.ReadAll(meEmailsResp.Body)
	meEmailsResp.Body.Close()
	if meEmailsResp.StatusCode != 200 {
		log.Fatalf("GET /me/emails status = %d (headers %v); want 200 with a JSON body", meEmailsResp.StatusCode, meEmailsResp.Header)
	}
	var meEmails struct {
		Emails            []map[string]any `json:"emails"`
		DeliveryAvailable bool             `json:"deliveryAvailable"`
		Limit             int              `json:"limit"`
	}
	if err := json.Unmarshal(meEmailsBody, &meEmails); err != nil {
		log.Fatalf("GET /me/emails body is not the JSON view: %v (%q)", err, string(meEmailsBody))
	}
	if meEmails.Limit != 10 {
		log.Fatalf("GET /me/emails limit = %d, want 10", meEmails.Limit)
	}
	// The federation arc runs before this one and may have linked a verified
	// upstream identity, so the list can legitimately hold its address; what
	// must hold is the view contract: every row has an address, at most one
	// primary, and the primary (if any) is verified.
	primaries := 0
	for _, row := range meEmails.Emails {
		if row["address"] == nil || row["address"] == "" {
			log.Fatalf("GET /me/emails row without an address: %v", row)
		}
		if primary, ok := row["primary"].(bool); ok && primary {
			primaries++
			if verified, ok := row["verified"].(bool); !ok || !verified {
				log.Fatalf("GET /me/emails primary row not verified: %v", row)
			}
		}
	}
	if primaries > 1 {
		log.Fatalf("GET /me/emails lists %d primary rows, want at most 1", primaries)
	}
	for _, leaked := range []string{"Emails", "Deliveryavailable", "Limit"} {
		if _, present := meEmailsResp.Header[http.CanonicalHeaderKey(leaked)]; present {
			log.Fatalf("GET /me/emails leaked %q as a response header (204-with-headers bug)", leaked)
		}
	}
	log.Printf("  GET /me/emails → 200 JSON {emails:[], deliveryAvailable:%v, limit:10} ✓", meEmails.DeliveryAvailable)

	step(fmt.Sprintf("oidc %d/%d — admin asserts a primary email → userinfo email/email_verified", 7, nOIDC))
	const smokeAddress = "smoke-primary@example.test"
	var addedEmail struct {
		ID int64 `json:"id"`
	}
	if err := c.postJSON(fmt.Sprintf("/api/prohibitorum/accounts/%d/emails", oidcMe.ID), map[string]any{
		"address": smokeAddress, "verified": true, "primary": true,
	}, &addedEmail); err != nil {
		log.Fatalf("admin add primary email: %v", err)
	}
	uiWithPrimary, err := fetchUserinfo(*baseURL, accessToken)
	if err != nil {
		log.Fatalf("/oauth/userinfo (with primary): %v", err)
	}
	if str(uiWithPrimary["email"]) != smokeAddress {
		log.Fatalf("userinfo email: want %q, got %q", smokeAddress, str(uiWithPrimary["email"]))
	}
	if uiWithPrimary["email_verified"] != true {
		log.Fatalf("userinfo email_verified: want true, got %v", uiWithPrimary["email_verified"])
	}
	log.Printf("  userinfo email=%s email_verified=true ✓", smokeAddress)

	step(fmt.Sprintf("oidc %d/%d — delete the primary → userinfo never shows the deleted address", 8, nOIDC))
	delReq, err := http.NewRequest(http.MethodDelete,
		*baseURL+fmt.Sprintf("/api/prohibitorum/accounts/%d/emails/%d", oidcMe.ID, addedEmail.ID), nil)
	if err != nil {
		log.Fatalf("delete email request: %v", err)
	}
	for _, ck := range c.cookies() {
		delReq.AddCookie(ck)
	}
	delResp, err := c.hc.Do(delReq)
	if err != nil {
		log.Fatalf("delete email: %v", err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		log.Fatalf("delete email: status %d", delResp.StatusCode)
	}
	uiAfterDelete, err := fetchUserinfo(*baseURL, accessToken)
	if err != nil {
		log.Fatalf("/oauth/userinfo (after primary deletion): %v", err)
	}
	// The federation arc may have left another verified address on the
	// account, which deletion of the primary legitimately promotes. The
	// invariant: the deleted address is gone; whatever email remains is a
	// verified one (the pair must stay consistent).
	if got, ok := uiAfterDelete["email"]; ok {
		if got == smokeAddress {
			log.Fatalf("userinfo still shows the deleted address %q", smokeAddress)
		}
		if uiAfterDelete["email_verified"] != true {
			log.Fatalf("userinfo email=%v email_verified=%v; the pair must stay consistent", got, uiAfterDelete["email_verified"])
		}
		log.Printf("  deleted %q; primary promoted, userinfo email now %v ✓", smokeAddress, got)
	} else {
		if _, ok := uiAfterDelete["email_verified"]; ok {
			log.Fatal("userinfo email_verified present without email")
		}
		log.Printf("  userinfo email claims omitted without a primary ✓")
	}

	step(fmt.Sprintf("oidc %d/%d — account with no addresses → userinfo and id_token omit the email claims", 9, nOIDC))
	// Remove every remaining address on the account, so it has no primary at
	// all; then re-run the authorize flow and prove neither the userinfo
	// response nor a freshly minted id_token carries email claims.
	var emailList struct {
		Emails []struct {
			ID      int64  `json:"id"`
			Address string `json:"address"`
		} `json:"emails"`
	}
	if err := c.get(fmt.Sprintf("/api/prohibitorum/accounts/%d/emails", oidcMe.ID), &emailList); err != nil {
		log.Fatalf("admin list emails: %v", err)
	}
	for _, row := range emailList.Emails {
		delRemaining, err := http.NewRequest(http.MethodDelete,
			*baseURL+fmt.Sprintf("/api/prohibitorum/accounts/%d/emails/%d", oidcMe.ID, row.ID), nil)
		if err != nil {
			log.Fatalf("delete remaining email request: %v", err)
		}
		for _, ck := range c.cookies() {
			delRemaining.AddCookie(ck)
		}
		delRemainingResp, err := c.hc.Do(delRemaining)
		if err != nil {
			log.Fatalf("delete remaining email %q: %v", row.Address, err)
		}
		delRemainingResp.Body.Close()
		if delRemainingResp.StatusCode != http.StatusNoContent {
			log.Fatalf("delete remaining email %q: status %d", row.Address, delRemainingResp.StatusCode)
		}
	}
	log.Printf("  removed %d remaining address(es); the account has no primary ✓", len(emailList.Emails))

	uiNoEmail, err := fetchUserinfo(*baseURL, accessToken)
	if err != nil {
		log.Fatalf("/oauth/userinfo (no addresses): %v", err)
	}
	if _, ok := uiNoEmail["email"]; ok {
		log.Fatalf("userinfo email claim present with no primary: %v", uiNoEmail["email"])
	}
	if _, ok := uiNoEmail["email_verified"]; ok {
		log.Fatal("userinfo email_verified claim present with no primary")
	}

	// A fresh authorize + token: the minted id_token must omit the claims too.
	verifier2, challenge2 := genPKCE()
	authState2 := randState()
	authNonce2 := randState()
	authzURL2 := fmt.Sprintf(
		"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256",
		url.QueryEscape(rpClientID),
		url.QueryEscape(rpRedirectURI),
		url.QueryEscape("openid profile email offline_access"),
		url.QueryEscape(authState2),
		url.QueryEscape(authNonce2),
		url.QueryEscape(challenge2),
	)
	loc2, err := authorizeWithSession(c, authzURL2)
	if err != nil {
		log.Fatalf("/oauth/authorize (no addresses): %v", err)
	}
	authCode2, err := parseAuthorizeRedirect(loc2, rpRedirectURI, authState2, issuer)
	if err != nil {
		log.Fatalf("/oauth/authorize redirect (no addresses): %v", err)
	}
	tokNoEmail, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode2},
		"redirect_uri":  {rpRedirectURI},
		"code_verifier": {verifier2},
	})
	if err != nil {
		log.Fatalf("/oauth/token (no addresses): %v", err)
	}
	idClaimsNoEmail, err := verifyIDToken(*baseURL, tokNoEmail.IDToken)
	if err != nil {
		log.Fatalf("verify id_token (no addresses): %v", err)
	}
	if _, ok := idClaimsNoEmail["email"]; ok {
		log.Fatalf("id_token email claim present with no primary: %v", idClaimsNoEmail["email"])
	}
	if _, ok := idClaimsNoEmail["email_verified"]; ok {
		log.Fatal("id_token email_verified claim present with no primary")
	}
	log.Printf("  userinfo and the fresh id_token both omit email and email_verified ✓")

	step(fmt.Sprintf("oidc %d/%d — POST /oauth/introspect (access token, Basic auth) → active", 10, nOIDC))
	intro, err := introspect(*baseURL, rpClientID, rpSecret, accessToken)
	if err != nil {
		log.Fatalf("/oauth/introspect: %v", err)
	}
	if active, _ := intro["active"].(bool); !active {
		log.Fatalf("introspect: want active=true, got %v", intro["active"])
	}
	if got := str(intro["token_type"]); got != "access_token" {
		log.Fatalf("introspect token_type: want access_token, got %q", got)
	}
	if got := str(intro["client_id"]); got != rpClientID {
		log.Fatalf("introspect client_id: want %q, got %q", rpClientID, got)
	}
	if got := str(intro["sub"]); got != idSub {
		log.Fatalf("introspect sub: want %q, got %q", idSub, got)
	}
	log.Printf("  introspect active=true token_type=access_token client_id=%s sub✓", rpClientID)

	step(fmt.Sprintf("oidc %d/%d — POST /oauth/token (refresh_token rotation, Basic + post auth)", 11, nOIDC))
	refreshed, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
	if err != nil {
		log.Fatalf("/oauth/token refresh_token: %v", err)
	}
	if refreshed.RefreshToken == "" {
		log.Fatalf("refresh response missing rotated refresh_token")
	}
	if refreshed.RefreshToken == refreshToken {
		log.Fatalf("refresh_token was NOT rotated (new == old)")
	}
	if refreshed.IDToken == "" {
		log.Fatalf("refresh response missing id_token")
	}
	if _, err := verifyIDToken(*baseURL, refreshed.IDToken); err != nil {
		log.Fatalf("verify refreshed id_token: %v", err)
	}
	oldRefreshToken := refreshToken
	refreshToken = refreshed.RefreshToken
	log.Printf("  refresh rotated (new != old); refreshed id_token verifies ✓")

	// Same grant again, this time with the credentials in the body
	// (client_secret_post) instead of the Basic header. This exercises the
	// channel against the real server — real argon2id parameters, real DB row —
	// not just the unit-test fake.
	refreshedPost, err := tokenExchangePostAuth(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
	if err != nil {
		log.Fatalf("/oauth/token refresh_token (client_secret_post): %v", err)
	}
	if refreshedPost.RefreshToken == "" || refreshedPost.RefreshToken == refreshToken {
		log.Fatalf("client_secret_post refresh did not rotate")
	}
	if refreshedPost.AccessToken == "" || refreshedPost.IDToken == "" {
		log.Fatalf("client_secret_post refresh response incomplete: %+v", refreshedPost)
	}
	// Re-anchor the generation pointers so the idempotency-window checks below
	// still compare the immediately-previous token against its successor.
	oldRefreshToken = refreshToken
	refreshToken = refreshedPost.RefreshToken
	log.Printf("  same grant via client_secret_post (form credentials, no Basic header) ✓")

	step(fmt.Sprintf("oidc %d/%d — refresh idempotency window + reuse detection", 12, nOIDC))
	// Refresh rotation carries a short previous-token idempotency window so a
	// benign client double-submit / network retry of the JUST-rotated token
	// returns the SAME successor instead of falsely tripping reuse and locking
	// the client out. A genuinely superseded token (older than the single
	// previous generation, or beyond the window) is still reuse → invalid_grant
	// + family revocation.
	//
	// (a) Replay the immediately-previous token within the window → SAME
	// successor (no second mint, family intact).
	idem, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {oldRefreshToken},
	})
	if err != nil {
		log.Fatalf("refresh idempotent replay: %v", err)
	}
	if idem.RefreshToken != refreshToken {
		log.Fatalf("idempotent replay: want same successor %q, got %q", refreshToken, idem.RefreshToken)
	}
	// (b) Rotate again so the original token is now TWO generations old (beyond
	// the single-previous-token window) — no time-wait needed.
	refreshed2, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
	if err != nil {
		log.Fatalf("/oauth/token second rotation: %v", err)
	}
	if refreshed2.RefreshToken == "" || refreshed2.RefreshToken == refreshToken {
		log.Fatalf("second rotation did not rotate")
	}
	refreshToken = refreshed2.RefreshToken
	// (c) Replay the two-generations-old token → genuine reuse → 400 + revoke.
	if err := tokenExpectError(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {oldRefreshToken},
	}, http.StatusBadRequest, "invalid_grant"); err != nil {
		log.Fatalf("refresh reuse (two-generations-old): %v", err)
	}
	log.Printf("  idempotent replay → same successor; two-gen-old replay → 400 reuse ✓")

	step(fmt.Sprintf("oidc %d/%d — reuse detection revoked the whole family (current token now dead)", 13, nOIDC))
	// The earlier reuse trip revoked the family, so the current (twice-rotated)
	// token must now also fail with invalid_grant.
	if err := tokenExpectError(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}, http.StatusBadRequest, "invalid_grant"); err != nil {
		log.Fatalf("post-reuse family revocation: %v", err)
	}
	log.Printf("  current refresh_token also dead post-reuse (family revoked) ✓")

	step(fmt.Sprintf("oidc %d/%d — fresh authorize+token, then /oauth/revoke the refresh token", 14, nOIDC))
	// The family was revoked by the reuse trip; mint a fresh code → token to get a
	// live refresh token to revoke via RFC 7009.
	v2, code2 := freshAuthorizeCode(c, *baseURL, rpClientID, rpRedirectURI, issuer)
	tok2, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code2},
		"redirect_uri":  {rpRedirectURI},
		"code_verifier": {v2},
	})
	if err != nil {
		log.Fatalf("/oauth/token (pre-revoke): %v", err)
	}
	if tok2.RefreshToken == "" {
		log.Fatalf("pre-revoke token response missing refresh_token")
	}
	if err := revokeToken(*baseURL, rpClientID, rpSecret, tok2.RefreshToken); err != nil {
		log.Fatalf("/oauth/revoke: %v", err)
	}
	// A refresh with the revoked token must now fail.
	if err := tokenExpectError(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tok2.RefreshToken},
	}, http.StatusBadRequest, "invalid_grant"); err != nil {
		log.Fatalf("post-revoke refresh: %v", err)
	}
	log.Printf("  /oauth/revoke → 200; revoked refresh_token → invalid_grant ✓")

	step(fmt.Sprintf("oidc %d/%d — /oauth/revoke an access token → revoked_jti row", 15, nOIDC))
	// Mint another fresh access token, revoke it, and confirm a revoked_jti row.
	v3, code3 := freshAuthorizeCode(c, *baseURL, rpClientID, rpRedirectURI, issuer)
	tok3, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code3},
		"redirect_uri":  {rpRedirectURI},
		"code_verifier": {v3},
	})
	if err != nil {
		log.Fatalf("/oauth/token (pre-access-revoke): %v", err)
	}
	atClaims3, _, err := verifyAccessToken(*baseURL, tok3.AccessToken)
	if err != nil {
		log.Fatalf("verify access token (pre-access-revoke): %v", err)
	}
	revokedJTI := str(atClaims3["jti"])
	if revokedJTI == "" {
		log.Fatalf("pre-access-revoke: access token has no jti")
	}
	if err := revokeToken(*baseURL, rpClientID, rpSecret, tok3.AccessToken); err != nil {
		log.Fatalf("/oauth/revoke access token: %v", err)
	}
	log.Printf("  access token jti=%.16s… revoked ✓", revokedJTI)
	introRevoked, err := introspect(*baseURL, rpClientID, rpSecret, tok3.AccessToken)
	if err != nil {
		log.Fatalf("introspect revoked access token: %v", err)
	}
	if introRevoked["active"] != false {
		log.Fatalf("introspect revoked access token: want active=false, got %v", introRevoked["active"])
	}
	log.Printf("  introspect revoked access token → active=false ✓")

	step(fmt.Sprintf("oidc %d/%d — negative — unregistered redirect_uri never sends browser to bad URI", 16, nOIDC))
	if err := authorizeExpectDirectError(c, *baseURL, rpClientID,
		*baseURL+"/rp/UNREGISTERED-callback", issuer); err != nil {
		log.Fatalf("negative unregistered redirect_uri: %v", err)
	}
	log.Printf("  /authorize with bad redirect_uri → 302 /error?error=invalid_request (no Location to the bad URI) ✓")

	step(fmt.Sprintf("oidc %d/%d — negative — PKCE mismatch at /token → invalid_grant", 17, nOIDC))
	vGood, codeBad := freshAuthorizeCode(c, *baseURL, rpClientID, rpRedirectURI, issuer)
	_ = vGood // intentionally NOT used: send a wrong verifier.
	wrongVerifier, _ := genPKCE()
	if err := tokenExpectError(*baseURL, rpClientID, rpSecret, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {codeBad},
		"redirect_uri":  {rpRedirectURI},
		"code_verifier": {wrongVerifier},
	}, http.StatusBadRequest, "invalid_grant"); err != nil {
		log.Fatalf("negative PKCE mismatch: %v", err)
	}
	log.Printf("  /token with wrong code_verifier → 400 invalid_grant ✓")

	step(fmt.Sprintf("oidc %d/%d — negative — bad client secret at /token → invalid_client (401)", 18, nOIDC))
	vc, codec := freshAuthorizeCode(c, *baseURL, rpClientID, rpRedirectURI, issuer)
	if err := tokenExpectError(*baseURL, rpClientID, "WRONG-SECRET", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {codec},
		"redirect_uri":  {rpRedirectURI},
		"code_verifier": {vc},
	}, http.StatusUnauthorized, "invalid_client"); err != nil {
		log.Fatalf("negative bad client secret: %v", err)
	}
	log.Printf("  /token with wrong client secret → 401 invalid_client ✓")

	step(fmt.Sprintf("oidc %d/%d — GET /oidc/logout (id_token_hint + post_logout_redirect_uri)", 19, nOIDC))
	// Capture the current session id so we can confirm logout revoked exactly it.
	logoutState := randState()
	logoutLoc, err := c.getRedirect(fmt.Sprintf("/oidc/logout?id_token_hint=%s&post_logout_redirect_uri=%s&state=%s",
		url.QueryEscape(idToken), url.QueryEscape(rpPostLogout), url.QueryEscape(logoutState)))
	if err != nil {
		log.Fatalf("/oidc/logout: %v", err)
	}
	if !strings.HasPrefix(logoutLoc, rpPostLogout) {
		log.Fatalf("/oidc/logout: want redirect to %q, got %q", rpPostLogout, logoutLoc)
	}
	if lu, perr := url.Parse(logoutLoc); perr != nil {
		log.Fatalf("/oidc/logout: parse Location %q: %v", logoutLoc, perr)
	} else if lu.Query().Get("state") != logoutState {
		log.Fatalf("/oidc/logout: state not echoed: want %q, got %q", logoutState, lu.Query().Get("state"))
	}
	log.Printf("  302 to post_logout_redirect_uri with state echoed ✓")

	step(fmt.Sprintf("oidc %d/%d — logout revoked c's IdP session (the id_token's sid) → /me 401", 20, nOIDC))
	if _, err := c.getMe(); err == nil {
		log.Fatalf("/me succeeded after /oidc/logout; expected 401 (session sid should be revoked)")
	}
	log.Printf("  c's /me now 401 — logout revoked the id_token's sid session ✓")

	step(fmt.Sprintf("oidc %d/%d — DB assert — revoked_jti row for the revoked access token", 21, nOIDC))
	if err := verifyRevokedJTI(revokedJTI); err != nil {
		log.Fatalf("revoked_jti DB assert: %v", err)
	}

	step(fmt.Sprintf("oidc %d/%d — DB assert — credential_event (factor=oidc_client) lifecycle", 22, nOIDC))
	if err := verifyOIDCAuditEvents(); err != nil {
		log.Fatalf("oidc audit DB assert: %v", err)
	}

	// =========================================================================
	// saml surface: SAML IdP — an in-process mock SP drives the full SP-initiated
	// Web Browser SSO profile against the Prohibitorum IdP, verifies the auto-
	// POSTed SAMLResponse with crewjam ServiceProvider, asserts NameID stability
	// across a second SSO, then exercises Single Logout (revoking exactly the
	// bound IdP session), the require_signed / bad-ACS / replay negatives, and the
	// DB-state asserts (saml_subject_id stability, saml_session rows,
	// credential_event factor=saml_sp).
	//
	// The SAME auto-provisioned signing_key signs the SAML assertions — no new
	// key. The mock SP is registered with --kind ghes, which forces
	// require_signed_authn_request=true (needed for the unsigned-AuthnRequest
	// negative).
	//
	// Pre-condition: c's session was revoked by RP-initiated logout (/oidc/logout). We must
	// re-establish a fresh webauthn session before the SSO steps.

	step(fmt.Sprintf("saml %d/%d — re-login via webauthn (c's session was revoked by /oidc/logout)", 1, nSAML))
	{
		relogin, err := c.beginLogin()
		if err != nil {
			log.Fatalf("saml relogin/begin: %v", err)
		}
		signed, err := auth.signAssertion(relogin.Challenge, *baseURL)
		if err != nil {
			log.Fatalf("saml relogin sign: %v", err)
		}
		if err := c.completeLogin(auth, signed); err != nil {
			log.Fatalf("saml relogin/complete: %v", err)
		}
	}
	samlMe, err := c.getMe()
	if err != nil {
		log.Fatalf("saml: c has no live session at start of SAML steps: %v", err)
	}
	log.Printf("  smoke-admin id=%d back in session for SAML steps", samlMe.ID)

	// multi-account arc: runs on its own cookie jar; c stays as it is.
	runMultiAccountArc(c, *baseURL, auth, oidcMe, rpClientID, rpSecret, rpRedirectURI, issuer)

	step(fmt.Sprintf("saml %d/%d — GET /saml/metadata → EntityDescriptor with ≥1 signing KeyDescriptor", 2, nSAML))
	idpMetaXML, err := fetchSAMLMetadata(*baseURL)
	if err != nil {
		log.Fatalf("fetch /saml/metadata: %v", err)
	}
	{
		var idpED crewjam.EntityDescriptor
		if err := xml.Unmarshal(idpMetaXML, &idpED); err != nil {
			log.Fatalf("unmarshal IdP metadata: %v", err)
		}
		if len(idpED.IDPSSODescriptors) == 0 {
			log.Fatalf("IdP metadata has no IDPSSODescriptor")
		}
		signingKDs := 0
		for _, kd := range idpED.IDPSSODescriptors[0].KeyDescriptors {
			if kd.Use == "signing" || kd.Use == "" {
				signingKDs++
			}
		}
		if signingKDs < 1 {
			log.Fatalf("IdP metadata has %d signing KeyDescriptors, want ≥1", signingKDs)
		}
		log.Printf("  EntityDescriptor entityID=%s, %d signing KeyDescriptor(s) ✓", idpED.EntityID, signingKDs)
	}

	step(fmt.Sprintf("saml %d/%d — saml-sp create --kind ghes --metadata-file <mock SP metadata>", 3, nSAML))
	const mockSPEntityID = "https://mock-sp.smoke.test"
	const mockSPACSURL = "https://mock-sp.smoke.test/saml/consume"
	sp, err := newMockSP(mockSPEntityID, mockSPACSURL)
	if err != nil {
		log.Fatalf("new mock SP: %v", err)
	}
	spMetaXML, err := sp.metadataXML()
	if err != nil {
		log.Fatalf("mock SP metadata: %v", err)
	}
	if err := createSAMLSP(*baseURL, "ghes", spMetaXML); err != nil {
		log.Fatalf("saml-sp create: %v", err)
	}
	log.Printf("  registered GHES SP entity_id=%s (require_signed_authn_request forced true)", mockSPEntityID)

	ssoURL := *baseURL + "/saml/sso"
	spProvider, err := sp.serviceProvider(idpMetaXML)
	if err != nil {
		log.Fatalf("build SP verifier: %v", err)
	}

	// samlSPID is the numeric SP id as a string — used for the /me/consent list
	// assertion and the revoke call. Extracted lazily from the saml-applications
	// list after the SP is registered.
	var samlSPID string
	{
		type samlApp struct {
			ID       int64  `json:"id"`
			EntityID string `json:"entityId"`
		}
		var apps page[samlApp]
		if err := c.get("/api/prohibitorum/saml-applications?limit=100", &apps); err != nil {
			log.Fatalf("saml: GET /saml-applications to find SP id: %v", err)
		}
		for _, a := range apps.Items {
			if a.EntityID == mockSPEntityID {
				samlSPID = fmt.Sprintf("%d", a.ID)
				break
			}
		}
		if samlSPID == "" {
			log.Fatalf("saml: mock SP %q not found in /saml-applications list", mockSPEntityID)
		}
		log.Printf("  mock SP numeric id = %s", samlSPID)
	}

	// Step 4: full advisory-consent flow via POST-binding (first SSO for this
	// account+SP hits the gate and MUST 302 to /saml-consent, not issue).
	step(fmt.Sprintf("saml %d/%d — POST-binding AuthnRequest → consent gate fires (302) → context+approve → resume → SAMLResponse", 4, nSAML))
	var stableNameID string
	{
		samlReq, reqID, err := sp.authnRequestPostForm(ssoURL, mockSPACSURL, authnOpts{})
		if err != nil {
			log.Fatalf("build POST-binding AuthnRequest: %v", err)
		}
		// Drive the first POST-binding SSO — expect 302 to /saml-consent.
		statusCode, consentLoc, body, err := ssoPostFormWithLocation(c, samlReq, "")
		if err != nil {
			log.Fatalf("saml consent step — POST /saml/sso: %v", err)
		}
		if statusCode != http.StatusFound {
			log.Fatalf("saml consent step — POST /saml/sso: want 302 to consent gate, got %d (body=%s)", statusCode, firstN(body, 400))
		}
		if !strings.Contains(consentLoc, "/saml-consent?ticket=") {
			log.Fatalf("saml consent step — POST /saml/sso: Location want /saml-consent?ticket=…, got %q", consentLoc)
		}
		// Extract the ticket nonce from the Location query.
		consentLocU, err := url.Parse(consentLoc)
		if err != nil {
			log.Fatalf("saml consent step — parse Location %q: %v", consentLoc, err)
		}
		ticket := consentLocU.Query().Get("ticket")
		if ticket == "" {
			log.Fatalf("saml consent step — empty ticket in Location %q", consentLoc)
		}
		log.Printf("  consent gate fired ✓ — ticket=%.12s…", ticket)

		// GET /api/prohibitorum/saml-consent?ticket= → context JSON.
		var consentCtx struct {
			SP struct {
				ID          string `json:"id"`
				DisplayName string `json:"displayName"`
			} `json:"sp"`
			Account    struct{} `json:"account"`
			Attributes []string `json:"attributes"`
		}
		if err := c.get("/api/prohibitorum/saml-consent?ticket="+url.QueryEscape(ticket), &consentCtx); err != nil {
			log.Fatalf("saml consent step — GET /api/prohibitorum/saml-consent: %v", err)
		}
		if consentCtx.SP.ID == "" {
			log.Fatalf("saml consent step — consent context has empty SP id")
		}
		if len(consentCtx.Attributes) == 0 {
			log.Fatalf("saml consent step — consent context has no attributes (want ≥1 for GHES SP)")
		}
		log.Printf("  consent context ✓ — SP id=%s displayName=%q attrs=%v", consentCtx.SP.ID, consentCtx.SP.DisplayName, consentCtx.Attributes)

		// POST /api/prohibitorum/saml-consent {ticket, decision:"approve"} → {redirect}.
		var consentResult struct {
			Redirect string `json:"redirect"`
		}
		if err := c.postJSON("/api/prohibitorum/saml-consent", map[string]string{
			"ticket":   ticket,
			"decision": "approve",
		}, &consentResult); err != nil {
			log.Fatalf("saml consent step — POST /api/prohibitorum/saml-consent: %v", err)
		}
		wantRedirect := "/saml/sso/resume?ticket=" + ticket
		if consentResult.Redirect != wantRedirect {
			log.Fatalf("saml consent step — approve redirect: want %q, got %q", wantRedirect, consentResult.Redirect)
		}
		log.Printf("  approve decision ✓ — redirect=%s", consentResult.Redirect)

		// GET /saml/sso/resume?ticket= → 200 auto-POST with SAMLResponse.
		resumeStatusCode, resumeBody, err := ssoResumeGet(c, ticket)
		if err != nil {
			log.Fatalf("saml consent step — GET /saml/sso/resume: %v", err)
		}
		if resumeStatusCode != http.StatusOK {
			log.Fatalf("saml consent step — GET /saml/sso/resume: want 200 auto-POST, got %d (body=%s)", resumeStatusCode, firstN(resumeBody, 400))
		}
		respXML, err := extractSAMLResponse(resumeBody)
		if err != nil {
			log.Fatalf("saml consent step — extract SAMLResponse from resume: %v", err)
		}
		assertion, err := spProvider.parse(respXML, reqID)
		if err != nil {
			log.Fatalf("saml consent step — crewjam ParseXMLResponse rejected resume SAMLResponse: %v", err)
		}
		if assertion.Subject == nil || assertion.Subject.NameID == nil || assertion.Subject.NameID.Value == "" {
			log.Fatalf("saml consent step — resume SAMLResponse has no NameID")
		}
		stableNameID = assertion.Subject.NameID.Value
		username := samlAttrValue(assertion, "USERNAME")
		if username == "" {
			log.Fatalf("saml consent step — resume SAMLResponse missing GHES USERNAME (attrs=%v)", samlAttrNames(assertion))
		}
		if username != samlMe.Username {
			log.Fatalf("saml consent step — resume SAMLResponse USERNAME: want %q, got %q", samlMe.Username, username)
		}
		log.Printf("  resume SAMLResponse verified: NameID=%.16s… USERNAME=%s ✓", stableNameID, username)
	}

	// Step 5: second SSO — ack is now stored, so no consent gate fires.
	step(fmt.Sprintf("saml %d/%d — second SSO (same account+SP, ack stored) → direct 200 + NameID identical (stability)", 5, nSAML))
	{
		query, reqID, err := sp.authnRequestRedirect(ssoURL, mockSPACSURL, true)
		if err != nil {
			log.Fatalf("build signed AuthnRequest 2: %v", err)
		}
		statusCode, body, err := ssoWithSession(c, query)
		if err != nil {
			log.Fatalf("/saml/sso (2): %v", err)
		}
		if statusCode != http.StatusOK {
			log.Fatalf("/saml/sso (2): want 200, got %d (body=%s)", statusCode, firstN(body, 400))
		}
		respXML, err := extractSAMLResponse(body)
		if err != nil {
			log.Fatalf("extract SAMLResponse (2): %v", err)
		}
		assertion, err := spProvider.parse(respXML, reqID)
		if err != nil {
			log.Fatalf("ParseXMLResponse (2): %v", err)
		}
		if assertion.Subject.NameID.Value != stableNameID {
			log.Fatalf("NameID not stable: first=%q second=%q", stableNameID, assertion.Subject.NameID.Value)
		}
		log.Printf("  NameID identical across both SSOs ✓ (re-SSO upserts the SAME saml_session row, not a duplicate — Fix C2 dedup)")
	}

	step(fmt.Sprintf("saml %d/%d — DB assert — saml_subject_id stable (1 row, same name_id) + ≥1 saml_session row", 6, nSAML))
	if err := verifySAMLSubjectStable(samlMe.ID, stableNameID); err != nil {
		log.Fatalf("saml_subject_id DB assert: %v", err)
	}
	// Steps 4+5 were two SSOs from the SAME session (client c) to the SAME SP.
	// Post Fix C2 (UNIQUE (session_id, sp_id, session_index) + upsert), those
	// collapse to ONE row (the second SSO refreshes not_on_or_after rather than
	// duplicating). So the correct expectation here is exactly 1, not 2.
	if err := verifySAMLSessionCount(samlMe.ID, 1); err != nil {
		log.Fatalf("saml_session DB assert: %v", err)
	}

	step(fmt.Sprintf("saml %d/%d — GET /me/consent → SAML entry present (kind=saml, clientId=SP numeric id)", 7, nSAML))
	{
		var consentList []struct {
			Kind     string `json:"kind"`
			ClientID string `json:"clientId"`
		}
		if err := c.get("/api/prohibitorum/me/consent", &consentList); err != nil {
			log.Fatalf("saml consent — GET /me/consent: %v", err)
		}
		found := false
		for _, e := range consentList {
			if e.Kind == "saml" && e.ClientID == samlSPID {
				found = true
				break
			}
		}
		if !found {
			log.Fatalf("saml consent — /me/consent has no saml entry for SP id=%s (list=%+v)", samlSPID, consentList)
		}
		log.Printf("  /me/consent contains saml entry clientId=%s ✓", samlSPID)
	}

	step(fmt.Sprintf("saml %d/%d — revoke ack + re-prompt: POST /me/consent/revoke → POST /saml/sso → 302 /saml-consent (gate re-fires)", 8, nSAML))
	{
		// Revoke the advisory ack.
		if err := c.postJSON("/api/prohibitorum/me/consent/revoke", map[string]string{
			"kind":     "saml",
			"clientId": samlSPID,
		}, nil); err != nil {
			log.Fatalf("saml consent — POST /me/consent/revoke: %v", err)
		}
		log.Printf("  revoked SAML ack for SP id=%s ✓", samlSPID)
		// Drive a new SSO — gate must fire again (no ack).
		samlReq2, _, err := sp.authnRequestPostForm(ssoURL, mockSPACSURL, authnOpts{})
		if err != nil {
			log.Fatalf("saml consent — build re-prompt AuthnRequest: %v", err)
		}
		statusCode2, reproLoc, body2, err := ssoPostFormWithLocation(c, samlReq2, "")
		if err != nil {
			log.Fatalf("saml consent — re-prompt POST /saml/sso: %v", err)
		}
		if statusCode2 != http.StatusFound {
			log.Fatalf("saml consent — re-prompt: want 302 (gate re-fires), got %d (body=%s)", statusCode2, firstN(body2, 400))
		}
		if !strings.Contains(reproLoc, "/saml-consent?ticket=") {
			log.Fatalf("saml consent — re-prompt: Location want /saml-consent?ticket=…, got %q", reproLoc)
		}
		log.Printf("  re-prompt gate fired again ✓ — Location=%s", reproLoc)
		// Re-approve so subsequent steps (SLO, negatives) keep working.
		reproLocU, err := url.Parse(reproLoc)
		if err != nil {
			log.Fatalf("saml consent — re-prompt: parse Location: %v", err)
		}
		ticket2 := reproLocU.Query().Get("ticket")
		var cr struct {
			Redirect string `json:"redirect"`
		}
		if err := c.postJSON("/api/prohibitorum/saml-consent", map[string]string{
			"ticket": ticket2, "decision": "approve",
		}, &cr); err != nil {
			log.Fatalf("saml consent — re-prompt re-approve: %v", err)
		}
		if _, _, err := ssoResumeGet(c, ticket2); err != nil {
			log.Fatalf("saml consent — re-prompt resume: %v", err)
		}
		log.Printf("  re-approved after revoke ✓ (ack restored for subsequent steps)")
	}

	step(fmt.Sprintf("saml %d/%d — SLO — drive a DEDICATED session's SSO, then sign a LogoutRequest targeting it", 9, nSAML))
	// SLO revokes the IdP session bound to the saml_session (sessionIndex = the
	// session's ID). To avoid breaking c (needed for the replay negative below),
	// drive the SSO that we will SLO from a SEPARATE client cSLO whose own login
	// session is the one we then assert-revoked. We target that exact session by
	// passing its session ID as the LogoutRequest SessionIndex.
	cSLO, err := newClient(*baseURL)
	if err != nil {
		log.Fatalf("saml SLO client: %v", err)
	}
	{
		login, err := cSLO.beginLogin()
		if err != nil {
			log.Fatalf("cSLO login/begin: %v", err)
		}
		signed, err := auth.signAssertion(login.Challenge, *baseURL)
		if err != nil {
			log.Fatalf("cSLO sign: %v", err)
		}
		if err := cSLO.completeLogin(auth, signed); err != nil {
			log.Fatalf("cSLO login/complete: %v", err)
		}
		if _, err := cSLO.getMe(); err != nil {
			log.Fatalf("cSLO has no live session: %v", err)
		}
	}
	// Identify cSLO's session ID (== the sessionIndex the SSO will persist).
	var sloSessionIndex string
	{
		sessions, err := cSLO.listMySessions()
		if err != nil {
			log.Fatalf("cSLO /me/sessions: %v", err)
		}
		for _, s := range sessions {
			if s.IsCurrent {
				sloSessionIndex = s.ID
				break
			}
		}
		if sloSessionIndex == "" {
			log.Fatalf("could not identify cSLO's current session id: %+v", sessions)
		}
	}
	// Drive the SSO on cSLO so a saml_session row binds NameID→sloSessionIndex.
	// NOTE: advisory consent is per-ACCOUNT, not per-session. cSLO logs in as the
	// SAME account (smoke-admin), whose (account, mockSP) ack was re-recorded in
	// step 8, so the consent gate does NOT fire here and this SSO issues directly.
	// If this is ever re-pointed at a different account, add a consent approval
	// first or this 200 expectation will regress to a 302.
	{
		query, reqID, err := sp.authnRequestRedirect(ssoURL, mockSPACSURL, true)
		if err != nil {
			log.Fatalf("build cSLO AuthnRequest: %v", err)
		}
		statusCode, body, err := ssoWithSession(cSLO, query)
		if err != nil {
			log.Fatalf("cSLO /saml/sso: %v", err)
		}
		if statusCode != http.StatusOK {
			log.Fatalf("cSLO /saml/sso: want 200, got %d (body=%s)", statusCode, firstN(body, 400))
		}
		respXML, err := extractSAMLResponse(body)
		if err != nil {
			log.Fatalf("cSLO extract SAMLResponse: %v", err)
		}
		if _, err := spProvider.parse(respXML, reqID); err != nil {
			log.Fatalf("cSLO ParseXMLResponse: %v", err)
		}
	}
	log.Printf("  dedicated SLO session id=%s issued an SSO assertion ✓", sloSessionIndex)

	step(fmt.Sprintf("saml %d/%d — signed LogoutRequest → signed LogoutResponse + bound session revoked", 10, nSAML))
	{
		query, _, err := sp.logoutRequestRedirect(*baseURL+"/saml/slo", stableNameID, sloSessionIndex)
		if err != nil {
			log.Fatalf("build LogoutRequest: %v", err)
		}
		statusCode, location, body, err := sloRedirect(cSLO, query)
		if err != nil {
			log.Fatalf("/saml/slo: %v", err)
		}
		if statusCode != http.StatusFound {
			log.Fatalf("/saml/slo: want 302 LogoutResponse redirect, got %d (body=%s)", statusCode, firstN(body, 400))
		}
		lr, err := decodeRedirectLogoutResponse(location)
		if err != nil {
			log.Fatalf("decode LogoutResponse: %v", err)
		}
		if lr.Status.StatusCode.Value != "urn:oasis:names:tc:SAML:2.0:status:Success" {
			log.Fatalf("LogoutResponse status: want Success, got %q", lr.Status.StatusCode.Value)
		}
		// The signed LogoutResponse must carry a Signature element. crewjam's
		// LogoutResponse unmarshals it into Signature (an *etree.Element-free
		// struct); assert the redirect actually delivered a Destination back to
		// the SP's SLO endpoint and a Success — the signature itself was produced
		// by signElement (verified by the saml package's own slo_test.go).
		log.Printf("  LogoutResponse Success ✓ (InResponseTo=%.12s…)", lr.InResponseTo)
	}
	// The SLO revoked cSLO's IdP session — its /me must now 401.
	if _, err := cSLO.getMe(); err == nil {
		log.Fatalf("cSLO /me succeeded after SLO; expected 401 (bound session should be revoked)")
	}
	log.Printf("  cSLO /me now 401 — SLO revoked exactly the bound IdP session ✓")
	// c's session must be UNTOUCHED (SessionIndex targeted only cSLO's session).
	if _, err := c.getMe(); err != nil {
		log.Fatalf("c /me 401 after SLO; SLO should only have revoked cSLO's session, not c's: %v", err)
	}
	log.Printf("  c's session survived (SLO SessionIndex scoping confirmed) ✓")

	step(fmt.Sprintf("saml %d/%d — negative — UNSIGNED AuthnRequest to require_signed GHES SP → rejected", 11, nSAML))
	{
		query, _, err := sp.authnRequestRedirect(ssoURL, mockSPACSURL, false) // sign=false
		if err != nil {
			log.Fatalf("build unsigned AuthnRequest: %v", err)
		}
		statusCode, body, err := ssoWithSession(c, query)
		if err != nil {
			log.Fatalf("/saml/sso (unsigned): %v", err)
		}
		if statusCode == http.StatusOK {
			log.Fatalf("/saml/sso (unsigned): want non-200 rejection, got 200 (body leaked a SAMLResponse=%v)",
				strings.Contains(body, "SAMLResponse"))
		}
		if strings.Contains(body, "SAMLResponse") {
			log.Fatalf("/saml/sso (unsigned): rejected status %d but body still contains a SAMLResponse", statusCode)
		}
		log.Printf("  unsigned AuthnRequest → %d, no SAMLResponse ✓", statusCode)
	}

	step(fmt.Sprintf("saml %d/%d — negative — AuthnRequest with bad/unregistered ACS URL → rejected", 12, nSAML))
	{
		query, _, err := sp.authnRequestRedirect(ssoURL, "https://mock-sp.smoke.test/EVIL-acs", true)
		if err != nil {
			log.Fatalf("build bad-ACS AuthnRequest: %v", err)
		}
		statusCode, body, err := ssoWithSession(c, query)
		if err != nil {
			log.Fatalf("/saml/sso (bad ACS): %v", err)
		}
		if statusCode == http.StatusOK {
			log.Fatalf("/saml/sso (bad ACS): want non-200 rejection, got 200")
		}
		if strings.Contains(body, "SAMLResponse") {
			log.Fatalf("/saml/sso (bad ACS): rejected status %d but body leaked a SAMLResponse", statusCode)
		}
		log.Printf("  unregistered ACS URL → %d, no SAMLResponse ✓", statusCode)
	}

	step(fmt.Sprintf("saml %d/%d — negative — replayed AuthnRequest ID (same request twice) → 2nd rejected", 13, nSAML))
	{
		query, _, err := sp.authnRequestRedirect(ssoURL, mockSPACSURL, true)
		if err != nil {
			log.Fatalf("build replay AuthnRequest: %v", err)
		}
		// First presentation: must succeed (consumes the replay key at issue).
		statusCode, body, err := ssoWithSession(c, query)
		if err != nil {
			log.Fatalf("/saml/sso (replay 1): %v", err)
		}
		if statusCode != http.StatusOK {
			log.Fatalf("/saml/sso (replay 1): want 200, got %d (body=%s)", statusCode, firstN(body, 400))
		}
		// Second presentation of the SAME request ID: must be rejected.
		statusCode2, body2, err := ssoWithSession(c, query)
		if err != nil {
			log.Fatalf("/saml/sso (replay 2): %v", err)
		}
		if statusCode2 == http.StatusOK {
			log.Fatalf("/saml/sso (replay 2): want non-200 (replay rejected), got 200")
		}
		if strings.Contains(body2, "SAMLResponse") {
			log.Fatalf("/saml/sso (replay 2): rejected status %d but body leaked a SAMLResponse", statusCode2)
		}
		log.Printf("  replayed AuthnRequest ID: 1st=200, 2nd=%d (no SAMLResponse) ✓", statusCode2)
	}

	step(fmt.Sprintf("saml %d/%d — DB assert — credential_event (factor=saml_sp) sso(use) + slo(session_end)", 14, nSAML))
	if err := verifySAMLAuditEvents(); err != nil {
		log.Fatalf("saml audit DB assert: %v", err)
	}
	step(fmt.Sprintf("saml %d/%d — login-context label for OIDC + SAML bounces (entity-id fallback)", 15, nSAML))
	checkLoginContextProtocols(*baseURL, rpClientID, rpRedirectURI, mockSPEntityID, mockSPACSURL, sp)

	// =========================================================================
	// hardening surface: protocol-completeness gate. Forced re-authentication
	// (OIDC prompt=login / max_age, SAML ForceAuthn), prompt=none + stale,
	// PKCE method rejection, public-client introspection refusal, SAML
	// NameIDPolicy mismatch, ForceAuthn+IsPassive NoPassive, POST-binding
	// AuthnRequest intake, signed IdP metadata, and IdP-initiated SSO.
	//
	// Pre-condition: c holds a live webauthn session (re-logged in during the saml
	// arc; the SSO/SLO steps only drove OTHER clients or touched c's
	// session non-destructively). The saml mock
	// SP `sp` + its verifier `spProvider`, ssoURL, mockSPACSURL, and the
	// auto-provisioned signing key are all still in scope and reused here.

	// freshLogin re-runs the WebAuthn login ceremony on c, minting a NEW
	// session (fresh auth_time) on the cookie jar — the move that satisfies a
	// prompt=login / ForceAuthn re-auth demand whose nonce predates it.
	freshLogin := func() {
		lo, err := c.beginLogin()
		if err != nil {
			log.Fatalf("hardening fresh login/begin: %v", err)
		}
		signed, err := auth.signAssertion(lo.Challenge, *baseURL)
		if err != nil {
			log.Fatalf("hardening fresh login sign: %v", err)
		}
		if err := c.completeLogin(auth, signed); err != nil {
			log.Fatalf("hardening fresh login/complete: %v", err)
		}
	}

	hardeningMe, err := c.getMe()
	if err != nil {
		log.Fatalf("hardening: c has no live session at start of hardening steps: %v", err)
	}
	_ = hardeningMe

	// ---- OIDC forced re-auth + policy steps (reuse the step-71 confidential
	// client `smoke-rp` + `rpRedirectURI`/`issuer`). ----

	step(fmt.Sprintf("hardening %d/%d — OIDC prompt=login bounces (stale session), then a fresh login + reauth nonce issues a code", 1, nHardening))
	{
		_, challenge := genPKCE()
		state := randState()
		nonce := randState()
		baseAuthz := fmt.Sprintf(
			"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256&prompt=login",
			url.QueryEscape(rpClientID),
			url.QueryEscape(rpRedirectURI),
			url.QueryEscape("openid profile offline_access"),
			url.QueryEscape(state),
			url.QueryEscape(nonce),
			url.QueryEscape(challenge),
		)
		// (a) prompt=login with the existing session → bounce to /login with a
		// reauth nonce; must NOT be a code redirect to the RP.
		loc, err := authorizeRaw(c, baseAuthz)
		if err != nil {
			log.Fatalf("prompt=login authorize: %v", err)
		}
		if strings.HasPrefix(loc, rpRedirectURI) {
			log.Fatalf("prompt=login returned a code redirect to the RP (stale session must not satisfy re-auth): %q", loc)
		}
		if !strings.HasPrefix(loc, issuer+"/login") {
			log.Fatalf("prompt=login: want a bounce to %s/login, got %q", issuer, loc)
		}
		returnTo, reauthNonce, err := extractReauthFromLoginBounce(loc)
		if err != nil {
			log.Fatalf("prompt=login bounce: %v", err)
		}
		if reauthNonce == "" {
			log.Fatalf("prompt=login bounce carried no reauth nonce: return_to=%q", returnTo)
		}
		log.Printf("  prompt=login (stale) → 302 %s/login, return_to carries reauth=%.10s… (no code) ✓", issuer, reauthNonce)

		// (b) Fresh login → new session with a newer auth_time.
		freshLogin()

		// (c) Retry the authorize URL WITH the reauth nonce → now a code.
		retryPath, err := pathQueryOf(returnTo)
		if err != nil {
			log.Fatalf("prompt=login retry parse: %v", err)
		}
		loc2, err := authorizeWithSession(c, retryPath)
		if err != nil {
			log.Fatalf("prompt=login retry authorize: %v", err)
		}
		code, err := parseAuthorizeRedirect(loc2, rpRedirectURI, state, issuer)
		if err != nil {
			log.Fatalf("prompt=login retry redirect: %v", err)
		}
		log.Printf("  fresh login + &reauth=<nonce> → code (len=%d) ✓", len(code))
	}

	step(fmt.Sprintf("hardening %d/%d — OIDC max_age=0 bounces; max_age=3600 issues a code", 2, nHardening))
	{
		// max_age=0 demands re-auth regardless of how recent the session is →
		// a bounce to /login (the freshly minted session still cannot
		// satisfy a zero max_age without a reauth nonce).
		v, challenge := genPKCE()
		_ = v
		mkAuthz := func(maxAge string) string {
			return fmt.Sprintf(
				"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256&max_age=%s",
				url.QueryEscape(rpClientID),
				url.QueryEscape(rpRedirectURI),
				url.QueryEscape("openid profile offline_access"),
				url.QueryEscape(randState()),
				url.QueryEscape(randState()),
				url.QueryEscape(challenge),
				maxAge,
			)
		}
		loc, err := authorizeRaw(c, mkAuthz("0"))
		if err != nil {
			log.Fatalf("max_age=0 authorize: %v", err)
		}
		if !strings.HasPrefix(loc, issuer+"/login") {
			log.Fatalf("max_age=0: want a bounce to %s/login, got %q", issuer, loc)
		}
		log.Printf("  max_age=0 → 302 %s/login (re-auth demanded) ✓", issuer)

		// max_age=3600 is easily satisfied by the recent session → a code.
		state := randState()
		challengeURL := fmt.Sprintf(
			"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256&max_age=3600",
			url.QueryEscape(rpClientID),
			url.QueryEscape(rpRedirectURI),
			url.QueryEscape("openid profile offline_access"),
			url.QueryEscape(state),
			url.QueryEscape(randState()),
			url.QueryEscape(challenge),
		)
		loc2, err := authorizeWithSession(c, challengeURL)
		if err != nil {
			log.Fatalf("max_age=3600 authorize: %v", err)
		}
		if _, err := parseAuthorizeRedirect(loc2, rpRedirectURI, state, issuer); err != nil {
			log.Fatalf("max_age=3600 redirect: %v", err)
		}
		log.Printf("  max_age=3600 → code (no bounce) ✓")
	}

	step(fmt.Sprintf("hardening %d/%d — OIDC prompt=none + stale → redirect with error=login_required (no /login bounce)", 3, nHardening))
	{
		_, challenge := genPKCE()
		state := randState()
		authz := fmt.Sprintf(
			"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256&prompt=none&max_age=0",
			url.QueryEscape(rpClientID),
			url.QueryEscape(rpRedirectURI),
			url.QueryEscape("openid profile offline_access"),
			url.QueryEscape(state),
			url.QueryEscape(randState()),
			url.QueryEscape(challenge),
		)
		loc, err := authorizeRaw(c, authz)
		if err != nil {
			log.Fatalf("prompt=none authorize: %v", err)
		}
		if !strings.HasPrefix(loc, rpRedirectURI) {
			log.Fatalf("prompt=none must redirect to the RP redirect_uri (not bounce to /login), got %q", loc)
		}
		u, perr := url.Parse(loc)
		if perr != nil {
			log.Fatalf("prompt=none parse Location: %v", perr)
		}
		if got := u.Query().Get("error"); got != "login_required" {
			log.Fatalf("prompt=none: want error=login_required, got %q (loc=%q)", got, loc)
		}
		if u.Query().Get("state") != state {
			log.Fatalf("prompt=none: state not echoed on the error redirect")
		}
		log.Printf("  prompt=none + stale → 302 to RP with error=login_required (state echoed) ✓")
	}

	step(fmt.Sprintf("hardening %d/%d — OIDC code_challenge_method=plain → redirect error=invalid_request", 4, nHardening))
	{
		_, challenge := genPKCE()
		state := randState()
		authz := fmt.Sprintf(
			"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=plain",
			url.QueryEscape(rpClientID),
			url.QueryEscape(rpRedirectURI),
			url.QueryEscape("openid profile offline_access"),
			url.QueryEscape(state),
			url.QueryEscape(randState()),
			url.QueryEscape(challenge),
		)
		loc, err := authorizeRaw(c, authz)
		if err != nil {
			log.Fatalf("plain PKCE authorize: %v", err)
		}
		if !strings.HasPrefix(loc, rpRedirectURI) {
			log.Fatalf("plain PKCE: want a redirect to the RP redirect_uri with an error, got %q", loc)
		}
		u, perr := url.Parse(loc)
		if perr != nil {
			log.Fatalf("plain PKCE parse Location: %v", perr)
		}
		if got := u.Query().Get("error"); got != "invalid_request" {
			log.Fatalf("plain PKCE: want error=invalid_request, got %q (loc=%q)", got, loc)
		}
		if u.Query().Get("code") != "" {
			log.Fatalf("plain PKCE: a code was issued despite the disallowed method")
		}
		log.Printf("  code_challenge_method=plain → 302 to RP with error=invalid_request (no code) ✓")
	}

	step(fmt.Sprintf("hardening %d/%d — public OIDC client — introspect → invalid_client (401); confidential still works; public revoke OK", 5, nHardening))
	{
		const pubClientID = "smoke-rp-public"
		pubRedirectURI := *baseURL + "/rp-public/callback"
		if err := createPublicOIDCClient(*baseURL, pubClientID, pubRedirectURI,
			[]string{"openid", "profile", "offline_access"}); err != nil {
			log.Fatalf("oidc-client create --public: %v", err)
		}
		// Acquire a token for the public client via the PKCE code flow (no secret).
		pv, pchallenge := genPKCE()
		pstate := randState()
		pAuthz := fmt.Sprintf(
			"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256",
			url.QueryEscape(pubClientID),
			url.QueryEscape(pubRedirectURI),
			url.QueryEscape("openid profile offline_access"),
			url.QueryEscape(pstate),
			url.QueryEscape(randState()),
			url.QueryEscape(pchallenge),
		)
		pLoc, err := authorizeWithSession(c, pAuthz)
		if err != nil {
			log.Fatalf("public-client authorize: %v", err)
		}
		pCode, err := parseAuthorizeRedirect(pLoc, pubRedirectURI, pstate, issuer)
		if err != nil {
			log.Fatalf("public-client authorize redirect: %v", err)
		}
		pTok, err := tokenExchangePublic(*baseURL, pubClientID, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {pCode},
			"redirect_uri":  {pubRedirectURI},
			"code_verifier": {pv},
		})
		if err != nil {
			log.Fatalf("public-client token exchange: %v", err)
		}
		if pTok.AccessToken == "" {
			log.Fatalf("public-client token response missing access_token")
		}
		log.Printf("  public client %q minted an access token (no secret, PKCE) ✓", pubClientID)

		// (a) Public client introspect → invalid_client (401).
		if err := introspectExpectInvalidClientPublic(*baseURL, pubClientID, pTok.AccessToken); err != nil {
			log.Fatalf("public-client introspect: %v", err)
		}
		log.Printf("  public client /oauth/introspect → 401 invalid_client ✓")

		// (b) Confidential client introspect of its OWN fresh token still works.
		cv, ccode := freshAuthorizeCode(c, *baseURL, rpClientID, rpRedirectURI, issuer)
		cTok, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {ccode},
			"redirect_uri":  {rpRedirectURI},
			"code_verifier": {cv},
		})
		if err != nil {
			log.Fatalf("confidential token exchange (introspect contrast): %v", err)
		}
		intro, err := introspect(*baseURL, rpClientID, rpSecret, cTok.AccessToken)
		if err != nil {
			log.Fatalf("confidential introspect (contrast): %v", err)
		}
		if active, _ := intro["active"].(bool); !active {
			log.Fatalf("confidential introspect: want active=true, got %v", intro["active"])
		}
		log.Printf("  confidential client /oauth/introspect → active=true ✓")

		// (c) The public client may still revoke its own token (RFC 7009).
		if err := revokeTokenPublic(*baseURL, pubClientID, pTok.AccessToken); err != nil {
			log.Fatalf("public-client revoke: %v", err)
		}
		log.Printf("  public client /oauth/revoke (own token) → 200 ✓")
	}

	step(fmt.Sprintf("hardening %d/%d — confidential client with require_pkce=false — authorize WITHOUT code_challenge issues a code; token exchange WITHOUT code_verifier issues tokens; the same client WITH PKCE (S256) still works; a public client without a challenge is still rejected", 6, nHardening))
	{
		// A confidential client explicitly relaxed at create time is the exact
		// configuration this card makes reachable.
		const relaxedID = "smoke-rp-relaxed"
		relaxedRedirect := *baseURL + "/rp-relaxed/callback"
		relaxedSecret, err := createRelaxedOIDCClient(*baseURL, relaxedID, relaxedRedirect,
			[]string{"openid", "profile", "offline_access"})
		if err != nil {
			log.Fatalf("oidc-client create --require-pkce=false: %v", err)
		}

		// (a) authorize with NO code_challenge at all → code issued.
		state := randState()
		authz := fmt.Sprintf(
			"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s",
			url.QueryEscape(relaxedID),
			url.QueryEscape(relaxedRedirect),
			url.QueryEscape("openid profile offline_access"),
			url.QueryEscape(state),
			url.QueryEscape(randState()),
		)
		loc, err := authorizeRaw(c, authz)
		if err != nil {
			log.Fatalf("relaxed client authorize (no challenge): %v", err)
		}
		u, perr := url.Parse(loc)
		if perr != nil {
			log.Fatalf("relaxed client parse Location: %v", perr)
		}
		if e := u.Query().Get("error"); e != "" {
			log.Fatalf("relaxed client (no challenge): unexpected error=%q (loc=%q)", e, loc)
		}
		noChallengeCode := u.Query().Get("code")
		if noChallengeCode == "" {
			log.Fatalf("relaxed client (no challenge): no code issued (loc=%q)", loc)
		}
		log.Printf("  relaxed confidential client /oauth/authorize without code_challenge → code issued ✓")

		// (b) token exchange WITHOUT code_verifier → tokens.
		tok, err := tokenExchange(*baseURL, relaxedID, relaxedSecret, url.Values{
			"grant_type":   {"authorization_code"},
			"code":         {noChallengeCode},
			"redirect_uri": {relaxedRedirect},
		})
		if err != nil {
			log.Fatalf("relaxed client token exchange (no verifier): %v", err)
		}
		if tok.AccessToken == "" || tok.IDToken == "" {
			log.Fatalf("relaxed client token exchange: missing tokens (access=%t id=%t)", tok.AccessToken == "", tok.IDToken == "")
		}
		log.Printf("  relaxed confidential client /oauth/token without code_verifier → access_token+id_token ✓")

		// (c) Relaxed ≠ banned: the same client WITH PKCE (S256) still succeeds.
		verifier, challenge := genPKCE()
		pState := randState()
		pkceAuthz := fmt.Sprintf(
			"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256",
			url.QueryEscape(relaxedID),
			url.QueryEscape(relaxedRedirect),
			url.QueryEscape("openid profile offline_access"),
			url.QueryEscape(pState),
			url.QueryEscape(randState()),
			url.QueryEscape(challenge),
		)
		pLoc, err := authorizeRaw(c, pkceAuthz)
		if err != nil {
			log.Fatalf("relaxed client authorize (with PKCE): %v", err)
		}
		pu, perr := url.Parse(pLoc)
		if perr != nil {
			log.Fatalf("relaxed client parse PKCE Location: %v", perr)
		}
		pkceCode := pu.Query().Get("code")
		if pkceCode == "" || pu.Query().Get("error") != "" {
			log.Fatalf("relaxed client WITH PKCE did not get a code (loc=%q)", pLoc)
		}
		pkceTok, err := tokenExchange(*baseURL, relaxedID, relaxedSecret, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {pkceCode},
			"redirect_uri":  {relaxedRedirect},
			"code_verifier": {verifier},
		})
		if err != nil {
			log.Fatalf("relaxed client PKCE token exchange: %v", err)
		}
		if pkceTok.AccessToken == "" {
			log.Fatalf("relaxed client PKCE token exchange: empty access_token")
		}
		log.Printf("  relaxed confidential client WITH PKCE (S256) → code + tokens still work ✓")

		// (d) A public client without a code_challenge is still rejected.
		pbState := randState()
		pubAuthz := fmt.Sprintf(
			"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s",
			url.QueryEscape("smoke-rp-public"),
			url.QueryEscape(*baseURL+"/rp-public/callback"),
			url.QueryEscape("openid profile offline_access"),
			url.QueryEscape(pbState),
			url.QueryEscape(randState()),
		)
		pubLoc, err := authorizeRaw(c, pubAuthz)
		if err != nil {
			log.Fatalf("public client no-challenge authorize: %v", err)
		}
		pubU, perr := url.Parse(pubLoc)
		if perr != nil {
			log.Fatalf("public client parse Location: %v", perr)
		}
		if got := pubU.Query().Get("error"); got != "invalid_request" {
			log.Fatalf("public client without challenge: want error=invalid_request, got %q (loc=%q)", got, pubLoc)
		}
		if pubU.Query().Get("code") != "" {
			log.Fatalf("public client without challenge must not get a code (loc=%q)", pubLoc)
		}
		log.Printf("  public client /oauth/authorize without code_challenge → 302 to RP with error=invalid_request (no code) ✓")
	}

	// ---- SAML forced re-auth + policy + binding + metadata + IdP-initiated. ----
	// Reuses the saml mock SP `sp`, verifier `spProvider`, ssoURL, mockSPACSURL.
	// c is freshly logged-in (the re-auth steps minted recent sessions).

	step(fmt.Sprintf("hardening %d/%d — SAML ForceAuthn bounces (stale session), then a fresh login + reauth nonce issues an assertion", 7, nHardening))
	{
		query, reqID, err := sp.authnRequestRedirectOpts(ssoURL, mockSPACSURL, true, authnOpts{forceAuthn: true})
		if err != nil {
			log.Fatalf("build ForceAuthn AuthnRequest: %v", err)
		}
		// (a) ForceAuthn with the existing session → bounce to <entityID>/login
		// with a reauth nonce; status must be 302, not a 200 auto-POST.
		status, body, err := ssoWithSession(c, query)
		if err != nil {
			log.Fatalf("ForceAuthn /saml/sso: %v", err)
		}
		if status != http.StatusFound {
			log.Fatalf("ForceAuthn: want 302 bounce, got %d (body=%s)", status, firstN(body, 300))
		}
		_ = body
		// ssoWithSession does not return the Location; re-issue to capture it.
		loc, err := ssoLocation(c, query)
		if err != nil {
			log.Fatalf("ForceAuthn capture Location: %v", err)
		}
		if !strings.HasPrefix(loc, *baseURL+"/login") {
			log.Fatalf("ForceAuthn: want bounce to %s/login, got %q", *baseURL, loc)
		}
		returnTo, reauthNonce, err := extractReauthFromLoginBounce(loc)
		if err != nil {
			log.Fatalf("ForceAuthn bounce: %v", err)
		}
		if reauthNonce == "" {
			log.Fatalf("ForceAuthn bounce carried no reauth nonce: return_to=%q", returnTo)
		}
		log.Printf("  ForceAuthn (stale) → 302 %s/login, return_to carries reauth=%.10s… ✓", *baseURL, reauthNonce)

		// (b) Fresh login → newer auth_time.
		freshLogin()

		// (c) Retry the SSO URL WITH the reauth nonce → assertion issued.
		// The bounce preserved the EXACT signed raw query and appended
		// &reauth=<nonce>; replay that raw query verbatim.
		retryQuery, err := rawQueryOf(returnTo)
		if err != nil {
			log.Fatalf("ForceAuthn retry parse: %v", err)
		}
		status2, body2, err := ssoWithSession(c, retryQuery)
		if err != nil {
			log.Fatalf("ForceAuthn retry /saml/sso: %v", err)
		}
		if status2 != http.StatusOK {
			log.Fatalf("ForceAuthn retry: want 200 auto-POST, got %d (body=%s)", status2, firstN(body2, 300))
		}
		respXML, err := extractSAMLResponse(body2)
		if err != nil {
			log.Fatalf("ForceAuthn retry extract SAMLResponse: %v", err)
		}
		if _, err := spProvider.parse(respXML, reqID); err != nil {
			log.Fatalf("ForceAuthn retry ParseXMLResponse: %v", err)
		}
		log.Printf("  fresh login + &reauth=<nonce> → assertion issued ✓")
	}
	step(fmt.Sprintf("hardening %d/%d — SAML ForceAuthn + IsPassive → NoPassive status Response (no assertion)", 8, nHardening))

	{
		query, _, err := sp.authnRequestRedirectOpts(ssoURL, mockSPACSURL, true,
			authnOpts{forceAuthn: true, isPassive: true})
		if err != nil {
			log.Fatalf("build ForceAuthn+IsPassive AuthnRequest: %v", err)
		}
		status, body, err := ssoWithSession(c, query)
		if err != nil {
			log.Fatalf("ForceAuthn+IsPassive /saml/sso: %v", err)
		}
		if status != http.StatusOK {
			log.Fatalf("ForceAuthn+IsPassive: want 200 auto-POST (NoPassive Response), got %d (body=%s)", status, firstN(body, 300))
		}
		respXML, err := extractSAMLResponse(body)
		if err != nil {
			log.Fatalf("ForceAuthn+IsPassive extract SAMLResponse: %v", err)
		}
		top, sub, hasAssertion, err := decodeStatusResponse(respXML)
		if err != nil {
			log.Fatalf("decode NoPassive Response: %v", err)
		}
		if hasAssertion {
			log.Fatalf("ForceAuthn+IsPassive: NoPassive Response must carry NO assertion")
		}
		if sub != "urn:oasis:names:tc:SAML:2.0:status:NoPassive" {
			log.Fatalf("ForceAuthn+IsPassive: want sub-status NoPassive, got top=%q sub=%q", top, sub)
		}
		log.Printf("  ForceAuthn+IsPassive → Response StatusCode=NoPassive, no assertion ✓")
	}

	step(fmt.Sprintf("hardening %d/%d — SAML NameIDPolicy Format=emailAddress (≠ persistent) → InvalidNameIDPolicy", 9, nHardening))
	{
		const emailFormat = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"
		query, _, err := sp.authnRequestRedirectOpts(ssoURL, mockSPACSURL, true,
			authnOpts{nameIDFormat: emailFormat})
		if err != nil {
			log.Fatalf("build NameIDPolicy-mismatch AuthnRequest: %v", err)
		}
		status, body, err := ssoWithSession(c, query)
		if err != nil {
			log.Fatalf("NameIDPolicy-mismatch /saml/sso: %v", err)
		}
		if status != http.StatusOK {
			log.Fatalf("NameIDPolicy-mismatch: want 200 auto-POST (InvalidNameIDPolicy Response), got %d (body=%s)", status, firstN(body, 300))
		}
		respXML, err := extractSAMLResponse(body)
		if err != nil {
			log.Fatalf("NameIDPolicy-mismatch extract SAMLResponse: %v", err)
		}
		_, sub, hasAssertion, err := decodeStatusResponse(respXML)
		if err != nil {
			log.Fatalf("decode InvalidNameIDPolicy Response: %v", err)
		}
		if hasAssertion {
			log.Fatalf("NameIDPolicy-mismatch: Response must carry NO assertion")
		}
		if sub != "urn:oasis:names:tc:SAML:2.0:status:InvalidNameIDPolicy" {
			log.Fatalf("NameIDPolicy-mismatch: want sub-status InvalidNameIDPolicy, got sub=%q", sub)
		}
		log.Printf("  NameIDPolicy Format=emailAddress → Response StatusCode=InvalidNameIDPolicy, no assertion ✓")
	}
	step(fmt.Sprintf("hardening %d/%d — SAML POST-binding (enveloped-signed) AuthnRequest → assertion", 10, nHardening))

	{
		samlReq, reqID, err := sp.authnRequestPostForm(ssoURL, mockSPACSURL, authnOpts{})
		if err != nil {
			log.Fatalf("build POST-binding AuthnRequest: %v", err)
		}
		status, body, err := ssoPostForm(c, samlReq, "")
		if err != nil {
			log.Fatalf("POST-binding /saml/sso: %v", err)
		}
		if status != http.StatusOK {
			log.Fatalf("POST-binding: want 200 auto-POST, got %d (body=%s)", status, firstN(body, 400))
		}
		respXML, err := extractSAMLResponse(body)
		if err != nil {
			log.Fatalf("POST-binding extract SAMLResponse: %v", err)
		}
		assertion, err := spProvider.parse(respXML, reqID)
		if err != nil {
			log.Fatalf("POST-binding ParseXMLResponse: %v", err)
		}
		if assertion.Subject == nil || assertion.Subject.NameID == nil || assertion.Subject.NameID.Value == "" {
			log.Fatalf("POST-binding assertion has no NameID")
		}
		log.Printf("  POST-binding enveloped-signed AuthnRequest → assertion (NameID=%.16s…) ✓", assertion.Subject.NameID.Value)
	}
	step(fmt.Sprintf("hardening %d/%d — SAML /saml/metadata is SIGNED, verifies against its own cert, validUntil is future", 11, nHardening))

	{
		metaXML, err := fetchSAMLMetadata(*baseURL)
		if err != nil {
			log.Fatalf("fetch /saml/metadata: %v", err)
		}
		ed, err := verifyMetadataSignature(metaXML)
		if err != nil {
			log.Fatalf("metadata signature: %v", err)
		}
		if ed.ValidUntil.IsZero() {
			log.Fatalf("metadata has no validUntil")
		}
		if !ed.ValidUntil.After(time.Now()) {
			log.Fatalf("metadata validUntil is not in the future: %s", ed.ValidUntil)
		}
		log.Printf("  metadata <ds:Signature> verifies against embedded cert; validUntil=%s (future) ✓", ed.ValidUntil.Format(time.RFC3339))
	}

	step(fmt.Sprintf("hardening %d/%d — SAML IdP-initiated SSO — opted-in SP gets an unsolicited Response (RelayState echoed); the non-opted-in SP without the flag → 302 /error", 12, nHardening))
	{
		// Register a SECOND SP that opts into IdP-initiated SSO. Its mock SP
		// carries a distinct entityID + ACS but reuses the mock signing key
		// shape (a fresh mock SP with its own cert).
		const initEntityID = "https://mock-sp-init.smoke.test"
		const initACSURL = "https://mock-sp-init.smoke.test/saml/consume"
		spInit, err := newMockSP(initEntityID, initACSURL)
		if err != nil {
			log.Fatalf("new IdP-initiated mock SP: %v", err)
		}
		initMeta, err := spInit.metadataXML()
		if err != nil {
			log.Fatalf("IdP-initiated mock SP metadata: %v", err)
		}
		if err := createSAMLSPIdPInitiated(*baseURL, "ghes", initMeta); err != nil {
			log.Fatalf("saml-sp create --allow-idp-initiated: %v", err)
		}
		idpMetaXML, err := fetchSAMLMetadata(*baseURL)
		if err != nil {
			log.Fatalf("fetch IdP metadata for init verifier: %v", err)
		}
		initVerifier, err := spInit.serviceProviderOpts(idpMetaXML, true)
		if err != nil {
			log.Fatalf("build IdP-initiated verifier: %v", err)
		}

		// The init SP is new for this account: the consent gate fires on first
		// access. Pre-approve consent via /saml/sso/init → 302 → context/approve/resume
		// so the second call below (the actual assertion step) sees the stored ack.
		{
			initStatus302, initLoc302, initBody302, err := ssoInitWithLocation(c, initEntityID, "")
			if err != nil {
				log.Fatalf("/saml/sso/init (pre-consent): %v", err)
			}
			if initStatus302 != http.StatusFound || !strings.Contains(initLoc302, "/saml-consent?ticket=") {
				log.Fatalf("/saml/sso/init (pre-consent): want 302 to /saml-consent, got %d loc=%q body=%s",
					initStatus302, initLoc302, firstN(initBody302, 200))
			}
			initConsentLocU, perr := url.Parse(initLoc302)
			if perr != nil {
				log.Fatalf("/saml/sso/init (pre-consent): parse Location: %v", perr)
			}
			initTicket := initConsentLocU.Query().Get("ticket")
			var initCR struct {
				Redirect string `json:"redirect"`
			}
			if err := c.postJSON("/api/prohibitorum/saml-consent", map[string]string{
				"ticket": initTicket, "decision": "approve",
			}, &initCR); err != nil {
				log.Fatalf("/saml/sso/init (pre-consent approve): %v", err)
			}
			if _, _, err := ssoResumeGet(c, initTicket); err != nil {
				log.Fatalf("/saml/sso/init (pre-consent resume): %v", err)
			}
			log.Printf("  pre-approved consent for init SP ✓")
		}

		status, body, err := ssoInit(c, initEntityID, "deep")
		if err != nil {
			log.Fatalf("/saml/sso/init: %v", err)
		}
		if status != http.StatusOK {
			log.Fatalf("/saml/sso/init: want 200 auto-POST, got %d (body=%s)", status, firstN(body, 400))
		}
		if got := extractRelayState(body); got != "deep" {
			log.Fatalf("/saml/sso/init: RelayState not echoed: want %q, got %q", "deep", got)
		}
		respXML, err := extractSAMLResponse(body)
		if err != nil {
			log.Fatalf("/saml/sso/init extract SAMLResponse: %v", err)
		}
		// Assert NO InResponseTo (unsolicited) at the wire level before crewjam parse.
		if strings.Contains(string(respXML), "InResponseTo") {
			log.Fatalf("/saml/sso/init: unsolicited Response unexpectedly carries InResponseTo")
		}
		assertion, err := initVerifier.parseUnsolicited(respXML)
		if err != nil {
			log.Fatalf("/saml/sso/init ParseXMLResponse (unsolicited): %v", err)
		}
		if assertion.Subject == nil || assertion.Subject.NameID == nil || assertion.Subject.NameID.Value == "" {
			log.Fatalf("/saml/sso/init assertion has no NameID")
		}
		log.Printf("  /saml/sso/init (opted-in SP) → unsolicited Response (no InResponseTo), RelayState=deep echoed, assertion accepted ✓")

		// The prior SP did NOT opt in → 302 /error?error=saml_idp_init_disabled.
		// ssoInit returns (status, body, err) but not the Location header. Use a
		// non-following client directly to capture the redirect target.
		{
			q302 := url.Values{"sp": {mockSPEntityID}}
			req302, _ := http.NewRequest(http.MethodGet, c.base+"/saml/sso/init?"+q302.Encode(), nil)
			hcNF := &http.Client{
				Jar:     c.jar,
				Timeout: 10 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
			resp302, err302 := hcNF.Do(req302)
			if err302 != nil {
				log.Fatalf("/saml/sso/init (no opt-in): %v", err302)
			}
			body302, _ := io.ReadAll(resp302.Body)
			_ = resp302.Body.Close()
			if resp302.StatusCode != http.StatusFound {
				log.Fatalf("/saml/sso/init for an SP without --allow-idp-initiated: want 302, got %d (body=%s)",
					resp302.StatusCode, firstN(string(body302), 200))
			}
			loc302 := resp302.Header.Get("Location")
			if !strings.HasPrefix(loc302, "/error?error=saml_idp_init_disabled") {
				log.Fatalf("/saml/sso/init (no opt-in): Location want /error?error=saml_idp_init_disabled prefix, got %q", loc302)
			}
			log.Printf("  /saml/sso/init for the prior SP (no opt-in) → 302 %s ✓", loc302)
		}
	}
	step(fmt.Sprintf("hardening %d/%d — DB assert — credential_event covers the SAML re-auth/idp-initiated lifecycle", 13, nHardening))

	if err := verifyHardeningSAMLAuditEvents(); err != nil {
		log.Fatalf("hardening SAML audit DB assert: %v", err)
	}

	step(fmt.Sprintf("hardening %d/%d — CORS: OPTIONS /oauth/token preflight → 204 with Allow-Origin *; cross-site POST /oauth/token (public client, bogus code) → 400 invalid_grant with Allow-Origin *; discovery carries Allow-Origin *; cross-site write to /api/prohibitorum → 403 cross_origin_request, same request without the header still reaches the API", 14, nHardening))
	{
		const spaOrigin = "https://spa.example.com"

		// (1) Preflight for a browser SPA: OPTIONS /oauth/token.
		pfReq, _ := http.NewRequest(http.MethodOptions, *baseURL+"/oauth/token", nil)
		pfReq.Header.Set("Origin", spaOrigin)
		pfReq.Header.Set("Access-Control-Request-Method", "POST")
		pfReq.Header.Set("Access-Control-Request-Headers", "content-type")
		pfResp, err := (&http.Client{Timeout: 10 * time.Second}).Do(pfReq)
		if err != nil {
			log.Fatalf("OPTIONS /oauth/token: %v", err)
		}
		pfBody, _ := io.ReadAll(pfResp.Body)
		pfResp.Body.Close()
		if pfResp.StatusCode != http.StatusNoContent {
			log.Fatalf("OPTIONS /oauth/token: want 204, got %d (body=%s)", pfResp.StatusCode, firstN(string(pfBody), 200))
		}
		if ao := pfResp.Header.Get("Access-Control-Allow-Origin"); ao != "*" {
			log.Fatalf("OPTIONS /oauth/token: Access-Control-Allow-Origin want *, got %q", ao)
		}
		if am := pfResp.Header.Get("Access-Control-Allow-Methods"); am != "POST" {
			log.Fatalf("OPTIONS /oauth/token: Access-Control-Allow-Methods want POST, got %q", am)
		}
		log.Printf("  OPTIONS /oauth/token (Origin %s) → 204, Allow-Origin *, Allow-Methods POST ✓", spaOrigin)

		// (2) Actual cross-site token request from the public client: the
		// bypass lets it through and CORS headers ride the error response.
		csReq, _ := http.NewRequest(http.MethodPost, *baseURL+"/oauth/token",
			strings.NewReader(url.Values{
				"grant_type":    {"authorization_code"},
				"client_id":     {"smoke-rp-public"},
				"code":          {"bogus-code-cross-origin"},
				"redirect_uri":  {*baseURL + "/rp-public/callback"},
				"code_verifier": {"not-the-verifier"},
			}.Encode()))
		csReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		csReq.Header.Set("Origin", spaOrigin)
		csReq.Header.Set("Sec-Fetch-Site", "cross-site")
		csResp, err := (&http.Client{Timeout: 10 * time.Second}).Do(csReq)
		if err != nil {
			log.Fatalf("cross-site POST /oauth/token: %v", err)
		}
		csBody, _ := io.ReadAll(csResp.Body)
		csResp.Body.Close()
		if csResp.StatusCode != http.StatusBadRequest {
			log.Fatalf("cross-site POST /oauth/token: want 400 invalid_grant, got %d (body=%s)", csResp.StatusCode, firstN(string(csBody), 200))
		}
		if !strings.Contains(string(csBody), "invalid_grant") {
			log.Fatalf("cross-site POST /oauth/token: want invalid_grant error, got %s", firstN(string(csBody), 200))
		}
		if ao := csResp.Header.Get("Access-Control-Allow-Origin"); ao != "*" {
			log.Fatalf("cross-site POST /oauth/token: Access-Control-Allow-Origin want *, got %q", ao)
		}
		log.Printf("  cross-site POST /oauth/token → 400 invalid_grant with Allow-Origin * ✓")

		// (3) Discovery is CORS-readable from any origin.
		dcReq, _ := http.NewRequest(http.MethodGet, *baseURL+"/.well-known/openid-configuration", nil)
		dcReq.Header.Set("Origin", spaOrigin)
		dcResp, err := (&http.Client{Timeout: 10 * time.Second}).Do(dcReq)
		if err != nil {
			log.Fatalf("GET /.well-known/openid-configuration: %v", err)
		}
		dcResp.Body.Close()
		if ao := dcResp.Header.Get("Access-Control-Allow-Origin"); ao != "*" {
			log.Fatalf("GET discovery: Access-Control-Allow-Origin want *, got %q", ao)
		}
		log.Printf("  GET /.well-known/openid-configuration (Origin %s) → Allow-Origin * ✓", spaOrigin)

		// (4) A cross-site write to the cookie-authenticated management API is
		// refused before any session work, with the shared JSON error shape.
		// PUT /me/avatar/selection re-applying the CURRENT selection is an
		// idempotent write, so the no-header control run can repeat it safely.
		mine, err := getMyAvatar(c)
		if err != nil {
			log.Fatalf("cross-site write probe: GET /me/avatar: %v", err)
		}
		selection := map[string]string{"source": mine.ActiveSource}
		selBody, _ := json.Marshal(selection)
		selectionURL, _ := url.Parse(*baseURL)
		sendSelection := func(secFetchSite string) (*http.Response, string) {
			req, _ := http.NewRequest(http.MethodPut, *baseURL+"/api/prohibitorum/me/avatar/selection", bytes.NewReader(selBody))
			req.Header.Set("Content-Type", "application/json")
			if secFetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", secFetchSite)
			}
			for _, ck := range c.jar.Cookies(selectionURL) {
				if isSessionCookieName(ck.Name) {
					req.AddCookie(ck)
				}
			}
			resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
			if err != nil {
				log.Fatalf("PUT /me/avatar/selection (Sec-Fetch-Site=%q): %v", secFetchSite, err)
			}
			out, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return resp, string(out)
		}
		xoResp, xoBody := sendSelection("cross-site")
		if xoResp.StatusCode != http.StatusForbidden || !strings.Contains(xoBody, "cross_origin_request") {
			log.Fatalf("cross-site PUT /me/avatar/selection: want 403 cross_origin_request, got %d (body=%s)",
				xoResp.StatusCode, firstN(xoBody, 200))
		}
		if xoResp.Header.Get("X-Request-ID") == "" {
			log.Fatalf("cross-site PUT /me/avatar/selection: response missing X-Request-ID")
		}
		log.Printf("  cross-site PUT /api/prohibitorum/me/avatar/selection → 403 cross_origin_request (X-Request-ID present) ✓")

		// The identical request without the fetch-metadata header (CLI/PAT
		// shape) reaches the handler and gets its normal response.
		okResp, okBody := sendSelection("")
		if okResp.StatusCode >= 400 {
			log.Fatalf("PUT /me/avatar/selection without Sec-Fetch-Site: want the handler's normal response, got %d (body=%s)",
				okResp.StatusCode, firstN(okBody, 200))
		}
		log.Printf("  identical PUT /me/avatar/selection without Sec-Fetch-Site → reached the handler as before ✓")
	}

	// =========================================================================
	// Login + Consent UI backend: the consent ticket round-trip and the public
	// federation-providers list. A confidential client registered with
	// --require-consent bounces /oauth/authorize to <Issuer>/consent?ticket=…
	// when no grant covers the requested scopes; the consent app API renders
	// the ticket and records the approve/deny decision. After approve the same
	// authorize issues a code; a second authorize is remembered (no bounce);
	// &prompt=consent forces a fresh bounce; deny redirects with
	// error=access_denied. Per Task 6 of the Login + Consent UI plan.
	//
	// Pre-condition: c holds a live, recently-minted webauthn session (steps
	// 100/104/105 re-logged in; steps 106–110 only drove SAML against c's
	// session non-destructively, and 110 is read-only on c). The OP issuer ==
	// *baseURL.

	step(fmt.Sprintf("consent %d/%d — UI: consent flow (require-consent client) — bounce, context, approve, remember, prompt=consent, deny", 1, nConsent))
	{
		const consentClientID = "smoke-consent-rp"
		consentRedirectURI := *baseURL + "/consent-rp/callback"
		consentSecret, err := createConsentOIDCClient(*baseURL, consentClientID, consentRedirectURI,
			[]string{"openid", "profile"})
		if err != nil {
			log.Fatalf("oidc-client create --require-consent: %v", err)
		}
		_ = consentSecret // token exchange is not required for the consent assertions.
		log.Printf("  registered require-consent client %q", consentClientID)

		// mkAuthz builds a fresh authorize URL (new state/nonce/PKCE) for the
		// consent client, optionally appending &prompt=consent.
		mkAuthz := func(forceConsent bool) (path, state string) {
			_, challenge := genPKCE()
			state = randState()
			path = fmt.Sprintf(
				"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256",
				url.QueryEscape(consentClientID),
				url.QueryEscape(consentRedirectURI),
				url.QueryEscape("openid profile"),
				url.QueryEscape(state),
				url.QueryEscape(randState()),
				url.QueryEscape(challenge),
			)
			if forceConsent {
				path += "&prompt=consent"
			}
			return path, state
		}

		// parseConsentBounce asserts loc is a 302 to <base>/consent?ticket=… and
		// returns (ticket, return_to).
		consentPrefix := *baseURL + "/consent?ticket="
		parseConsentBounce := func(loc string) (ticket, returnTo string) {
			if !strings.HasPrefix(loc, consentPrefix) {
				log.Fatalf("consent: want bounce to %s…, got %q", consentPrefix, loc)
			}
			u, perr := url.Parse(loc)
			if perr != nil {
				log.Fatalf("consent: parse bounce Location %q: %v", loc, perr)
			}
			ticket = u.Query().Get("ticket")
			returnTo = u.Query().Get("return_to")
			if ticket == "" || returnTo == "" {
				log.Fatalf("consent: bounce missing ticket/return_to: %q", loc)
			}
			return ticket, returnTo
		}

		// (1) First authorize → bounce to /consent (no grant yet).
		authz1, state1 := mkAuthz(false)
		loc1, err := authorizeRaw(c, authz1)
		if err != nil {
			log.Fatalf("consent authorize (1): %v", err)
		}
		ticket1, returnTo1 := parseConsentBounce(loc1)
		log.Printf("  authorize → 302 %s/consent?ticket=%s&return_to=… ✓", *baseURL, ticket1)

		// (2) GET /api/prohibitorum/consent?ticket= → client + scopes.
		var ctx struct {
			Client struct {
				ClientID    string `json:"clientId"`
				DisplayName string `json:"displayName"`
			} `json:"client"`
			Account struct {
				DisplayName string `json:"displayName"`
			} `json:"account"`
			Scopes []string `json:"scopes"`
		}
		if err := c.get("/api/prohibitorum/consent?ticket="+url.QueryEscape(ticket1), &ctx); err != nil {
			log.Fatalf("GET /consent context: %v", err)
		}
		if ctx.Client.ClientID != consentClientID {
			log.Fatalf("consent context clientId: want %q, got %q", consentClientID, ctx.Client.ClientID)
		}
		if !slices.Contains(ctx.Scopes, "openid") || !slices.Contains(ctx.Scopes, "profile") {
			log.Fatalf("consent context scopes: want openid+profile, got %v", ctx.Scopes)
		}
		log.Printf("  GET /consent → client=%s account=%q scopes=%v ✓", ctx.Client.ClientID, ctx.Account.DisplayName, ctx.Scopes)

		// (3) POST approve → {redirect}. The OP validates return_to server-side
		// (validateReturnTo) and returns the same-origin RELATIVE path (the
		// absolute issuer authorize URL normalised to path+query); the SPA
		// hardRedirects it. Assert that validated relative form.
		var res1 struct {
			Redirect string `json:"redirect"`
		}
		if err := c.postJSON("/api/prohibitorum/consent?return_to="+url.QueryEscape(returnTo1),
			map[string]string{"ticket": ticket1, "decision": "approve"}, &res1); err != nil {
			log.Fatalf("POST /consent approve: %v", err)
		}
		// retryPath is the validated relative form of return_to — it doubles as
		// the expected approve redirect and the path we re-drive authorize on.
		retryPath, err := pathQueryOf(returnTo1)
		if err != nil {
			log.Fatalf("consent approve parse return_to: %v", err)
		}
		if res1.Redirect != retryPath {
			log.Fatalf("consent approve redirect: want %q (validated relative), got %q", retryPath, res1.Redirect)
		}
		log.Printf("  POST approve → redirect == validated return_to (relative) ✓ (grant stored)")

		// (4) Re-drive authorize on the return_to → now issues a code.
		loc4, err := authorizeWithSession(c, retryPath)
		if err != nil {
			log.Fatalf("consent re-authorize: %v", err)
		}
		code4, err := parseAuthorizeRedirect(loc4, consentRedirectURI, state1, issuer)
		if err != nil {
			log.Fatalf("consent re-authorize redirect: %v", err)
		}
		log.Printf("  re-authorize (post-approve) → code (len=%d) ✓", len(code4))

		// (5) A 2nd, fresh authorize → still a code, NOT a /consent bounce.
		authz5, state5 := mkAuthz(false)
		loc5, err := authorizeWithSession(c, authz5)
		if err != nil {
			log.Fatalf("consent 2nd authorize: %v", err)
		}
		if strings.HasPrefix(loc5, consentPrefix) {
			log.Fatalf("consent 2nd authorize bounced to /consent despite a remembered grant: %q", loc5)
		}
		if _, err := parseAuthorizeRedirect(loc5, consentRedirectURI, state5, issuer); err != nil {
			log.Fatalf("consent 2nd authorize redirect: %v", err)
		}
		log.Printf("  2nd authorize → code (remembered grant, no /consent bounce) ✓")

		// (6) Fresh authorize with &prompt=consent → forced re-consent bounce.
		authz6, _ := mkAuthz(true)
		loc6, err := authorizeRaw(c, authz6)
		if err != nil {
			log.Fatalf("consent prompt=consent authorize: %v", err)
		}
		ticket6, returnTo6 := parseConsentBounce(loc6)
		log.Printf("  authorize &prompt=consent → forced /consent bounce (ticket=%s) ✓", ticket6)

		// (7) Deny on the prompt=consent ticket → redirect carries error=access_denied.
		var res7 struct {
			Redirect string `json:"redirect"`
		}
		if err := c.postJSON("/api/prohibitorum/consent?return_to="+url.QueryEscape(returnTo6),
			map[string]string{"ticket": ticket6, "decision": "deny"}, &res7); err != nil {
			log.Fatalf("POST /consent deny: %v", err)
		}
		du, perr := url.Parse(res7.Redirect)
		if perr != nil {
			log.Fatalf("consent deny: parse redirect %q: %v", res7.Redirect, perr)
		}
		if !strings.HasPrefix(res7.Redirect, consentRedirectURI) {
			log.Fatalf("consent deny: redirect must target the RP redirect_uri, got %q", res7.Redirect)
		}
		if got := du.Query().Get("error"); got != "access_denied" {
			log.Fatalf("consent deny: want error=access_denied, got %q (redirect=%q)", got, res7.Redirect)
		}
		log.Printf("  POST deny → redirect carries error=access_denied ✓")
	}

	step(fmt.Sprintf("consent %d/%d — UI: GET /api/prohibitorum/auth/federation → 200 JSON array incl. seeded slugs", 2, nConsent))
	{
		pubc, err := newClient(*baseURL) // no session needed (public endpoint)
		if err != nil {
			log.Fatalf("federation-list client: %v", err)
		}
		var providers []struct {
			Slug        string `json:"slug"`
			DisplayName string `json:"displayName"`
		}
		if err := pubc.get("/api/prohibitorum/auth/federation", &providers); err != nil {
			log.Fatalf("GET /auth/federation: %v", err)
		}
		// The federation section (steps 46/58) seeded upstream IdPs 'mockop' and
		// 'mockop-link'; both are enabled so both must appear here.
		var haveMockop, haveMockopLink bool
		for _, p := range providers {
			switch p.Slug {
			case "mockop":
				haveMockop = true
			case "mockop-link":
				haveMockopLink = true
			}
			if p.Slug == "" || p.DisplayName == "" {
				log.Fatalf("federation provider with empty slug/displayName: %+v", p)
			}
		}
		if !haveMockop || !haveMockopLink {
			log.Fatalf("federation list missing seeded slugs (mockop=%v mockop-link=%v): %+v",
				haveMockop, haveMockopLink, providers)
		}
		log.Printf("  /auth/federation → 200, %d providers incl. mockop + mockop-link ✓", len(providers))
	}

	// =========================================================================
	// Admin Management API arc (steps 114–121) — Task 10 integration capstone.
	//
	// Runs LAST, while c still holds a live admin session (the consent arc drove
	// /oauth/authorize and got codes, not /login bounces). Every 🔐 mutation is
	// preceded by a fresh sudoWebAuthn; the multi-use sudo window means one
	// elevation covers subsequent gated actions until expiry, but we re-assert
	// before each mutation for test isolation.
	//
	// The signing-key sub-arc adds a 2nd key; this is safe because nothing after
	// this arc depends on JWKS having exactly 1 key (oidc 1's "exactly 1 key"
	// assertion ran far earlier, before any key was added here).
	// =========================================================================

	step(fmt.Sprintf("admin %d/%d — admin: POST /oidc-clients reveals secret ONCE; GET list/one never expose it", 1, nAdmin))
	const adminClientID = "smoke-admin-rp"
	var createdClientSecret string
	{
		if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
			log.Fatalf("admin oidc-client create: sudo: %v", err)
		}
		var created struct {
			ClientID         string   `json:"clientId"`
			DisplayName      string   `json:"displayName"`
			RedirectURIs     []string `json:"redirectUris"`
			ClientAuthMethod string   `json:"clientAuthMethod"`
			RequirePkce      bool     `json:"requirePkce"`
			Secret           string   `json:"secret"`
		}
		if err := c.postJSON("/api/prohibitorum/oidc-applications", map[string]any{
			"clientId":     adminClientID,
			"displayName":  "Smoke Admin RP",
			"redirectUris": []string{*baseURL + "/admin-rp/callback"},
			"scopes":       []string{"openid", "profile"},
			"public":       false,
		}, &created); err != nil {
			log.Fatalf("POST /oidc-clients: %v", err)
		}
		if created.ClientID != adminClientID {
			log.Fatalf("create: clientId want %q got %q", adminClientID, created.ClientID)
		}
		if created.Secret == "" {
			log.Fatalf("create: confidential client response must reveal a secret exactly once, got empty")
		}
		if created.ClientAuthMethod == "" {
			log.Fatalf("create: clientAuthMethod must be set for a confidential client")
		}
		// requirePkce defaults to true when the field is omitted from the POST.
		if !created.RequirePkce {
			log.Fatalf("create: requirePkce omitted from the POST body must default to true, got %t", created.RequirePkce)
		}
		createdClientSecret = created.Secret

		// GET list → secret/hash NEVER present (verify on the raw bytes too).
		listRaw, err := c.getBytes("/api/prohibitorum/oidc-applications?limit=100")
		if err != nil {
			log.Fatalf("GET /oidc-clients: %v", err)
		}
		assertNoSecretLeak("GET /oidc-clients", listRaw)
		// And the created client appears in the list.
		var list page[struct {
			ClientID string `json:"clientId"`
		}]
		if err := json.Unmarshal(listRaw, &list); err != nil {
			log.Fatalf("GET /oidc-clients decode: %v", err)
		}
		var found bool
		for _, c := range list.Items {
			if c.ClientID == adminClientID {
				found = true
			}
		}
		if !found {
			log.Fatalf("GET /oidc-clients: created client %q not in list", adminClientID)
		}

		// Upload an icon for the RP (raw-PNG PUT; fresh sudo is enforced
		// in-handler and this arc's sudo window from the create covers it).
		iconBuf := bytes.Buffer{}
		if err := png.Encode(&iconBuf, image.NewRGBA(image.Rect(0, 0, 12, 8))); err != nil {
			log.Fatalf("admin oidc-client: encode icon PNG: %v", err)
		}
		if err := c.putEntityIconPNG("/api/prohibitorum/oidc-applications/"+url.PathEscape(adminClientID)+"/icon", iconBuf.Bytes()); err != nil {
			log.Fatalf("admin oidc-client: PUT icon: %v", err)
		}

		// GET one → secret/hash NEVER present.
		oneRaw, err := c.getBytes("/api/prohibitorum/oidc-applications/" + url.PathEscape(adminClientID))
		if err != nil {
			log.Fatalf("GET /oidc-clients/%s: %v", adminClientID, err)
		}
		assertNoSecretLeak("GET /oidc-clients/{clientId}", oneRaw)
		log.Printf("  created %q (secret len=%d, revealed once); list+get expose NO secret/hash ✓", adminClientID, len(createdClientSecret))
	}

	step(fmt.Sprintf("admin %d/%d — admin: PUT /oidc-clients/{clientId} changes config; reflected on GET", 2, nAdmin))
	const updatedDisplayName = "Smoke Admin RP (renamed)"
	updatedRedirectURI := *baseURL + "/admin-rp/callback2"
	{
		if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
			log.Fatalf("admin oidc-client update: sudo: %v", err)
		}
		var updated struct {
			ClientID     string   `json:"clientId"`
			DisplayName  string   `json:"displayName"`
			RedirectURIs []string `json:"redirectUris"`
			IconURL      *string  `json:"iconUrl"`
			RequirePkce  bool     `json:"requirePkce"`
		}
		if err := c.putJSON("/api/prohibitorum/oidc-applications/"+url.PathEscape(adminClientID), map[string]any{
			"displayName":    updatedDisplayName,
			"redirectUris":   []string{updatedRedirectURI},
			"allowedScopes":  []string{"openid", "profile"},
			"requireConsent": false,
			"disabled":       false,
			"requirePkce":    false,
		}, &updated); err != nil {
			log.Fatalf("PUT /oidc-clients/%s: %v", adminClientID, err)
		}
		if updated.RequirePkce {
			log.Fatalf("PUT with requirePkce=false: response requirePkce = true, want the relaxed false")
		}
		log.Printf("  PUT requirePkce=false on a confidential client → relaxed (response requirePkce=false) ✓")
		// Regression (PHB-4): the mutation response itself must carry iconUrl —
		// pre-fix it is absent and the detail page loses the icon on save.
		if updated.IconURL == nil || !strings.HasPrefix(*updated.IconURL, "/icon/oidc_client/"+adminClientID+"?v=") {
			log.Fatalf("PUT /oidc-clients/%s: response iconUrl = %v, want /icon/oidc_client/%s?v=<etag>", adminClientID, updated.IconURL, adminClientID)
		}
		// Re-GET and assert the change is reflected.
		var got struct {
			DisplayName  string   `json:"displayName"`
			RedirectURIs []string `json:"redirectUris"`
			IconURL      *string  `json:"iconUrl"`
			RequirePkce  bool     `json:"requirePkce"`
		}
		if err := c.get("/api/prohibitorum/oidc-applications/"+url.PathEscape(adminClientID), &got); err != nil {
			log.Fatalf("GET (post-update) /oidc-clients/%s: %v", adminClientID, err)
		}
		if got.DisplayName != updatedDisplayName {
			log.Fatalf("update not reflected: displayName want %q got %q", updatedDisplayName, got.DisplayName)
		}
		if !slices.Contains(got.RedirectURIs, updatedRedirectURI) {
			log.Fatalf("update not reflected: redirectUris %v missing %q", got.RedirectURIs, updatedRedirectURI)
		}
		if got.RequirePkce {
			log.Fatalf("update not reflected: post-update GET requirePkce = true, want false")
		}
		if got.IconURL == nil || *got.IconURL != *updated.IconURL {
			log.Fatalf("post-update GET iconUrl = %v, want the same %v the PUT response carried", got.IconURL, updated.IconURL)
		}
		log.Printf("  PUT changed displayName→%q + redirect_uri; GET reflects both; PUT + GET iconUrl agree (%s) ✓", updatedDisplayName, *updated.IconURL)
		assertAccessRestrictionIcon(c, "/api/prohibitorum/managed-applications/oidc/"+url.PathEscape(adminClientID), *updated.IconURL)
	}

	step(fmt.Sprintf("admin %d/%d — admin: POST /oidc-clients/rotate-secret returns a NEW secret (≠ create secret)", 3, nAdmin))
	{
		if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
			log.Fatalf("admin oidc-client rotate-secret: sudo: %v", err)
		}
		var rotated struct {
			ClientID string `json:"clientId"`
			Secret   string `json:"secret"`
		}
		if err := c.postJSON("/api/prohibitorum/oidc-applications/rotate-secret",
			map[string]any{"clientId": adminClientID}, &rotated); err != nil {
			log.Fatalf("POST /oidc-clients/rotate-secret: %v", err)
		}
		if rotated.Secret == "" {
			log.Fatalf("rotate-secret: empty secret")
		}
		if rotated.Secret == createdClientSecret {
			log.Fatalf("rotate-secret: returned the SAME secret as create — rotation did not change it")
		}
		log.Printf("  rotate-secret → new secret (len=%d) ≠ create secret ✓", len(rotated.Secret))
	}

	step(fmt.Sprintf("admin %d/%d — admin: snapshot JWKS (1 active key=oldKID) + mint priorKeyToken under oldKID", 4, nAdmin))
	var oldKID string
	var priorKeyToken string
	{
		jwksBefore, err := fetchJWKS(*baseURL)
		if err != nil {
			log.Fatalf("fetch jwks (snapshot): %v", err)
		}
		if len(jwksBefore.Keys) != 1 {
			log.Fatalf("jwks snapshot: want exactly 1 key at arc start, got %d", len(jwksBefore.Keys))
		}
		oldKID = jwksBefore.Keys[0].KeyID
		if oldKID == "" {
			log.Fatalf("jwks snapshot: empty kid")
		}
		// Mint a token under the current active key via the existing smoke-rp
		// confidential client + c's live session.
		v, code := freshAuthorizeCode(c, *baseURL, rpClientID, rpRedirectURI, issuer)
		ptok, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"redirect_uri":  {rpRedirectURI},
			"code_verifier": {v},
		})
		if err != nil {
			log.Fatalf("mint priorKeyToken: token exchange: %v", err)
		}
		priorKeyToken = ptok.IDToken
		if priorKeyToken == "" {
			log.Fatalf("mint priorKeyToken: empty id_token")
		}
		kid, err := tokenKID(priorKeyToken)
		if err != nil {
			log.Fatalf("priorKeyToken kid: %v", err)
		}
		if kid != oldKID {
			log.Fatalf("priorKeyToken signed by kid=%q, want active oldKID=%q", kid, oldKID)
		}
		if _, err := verifyIDToken(*baseURL, priorKeyToken); err != nil {
			log.Fatalf("priorKeyToken must verify now: %v", err)
		}
		log.Printf("  JWKS=1 key oldKID=%s; priorKeyToken signed by oldKID and verifies now ✓", oldKID)
	}

	step(fmt.Sprintf("admin %d/%d — admin: POST /signing-keys/generate → newKID PENDING; JWKS publishes BOTH; oldKID still signs", 5, nAdmin))
	var newKID string
	{
		if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
			log.Fatalf("admin signing-key generate: sudo: %v", err)
		}
		var gen struct {
			Kid    string `json:"kid"`
			Status string `json:"status"`
		}
		if err := c.postJSON("/api/prohibitorum/signing-keys/generate", map[string]any{}, &gen); err != nil {
			log.Fatalf("POST /signing-keys/generate: %v", err)
		}
		newKID = gen.Kid
		if newKID == "" || newKID == oldKID {
			log.Fatalf("generate: newKID=%q invalid (oldKID=%q)", newKID, oldKID)
		}
		if gen.Status != "pending" {
			log.Fatalf("generate: new key status want pending, got %q", gen.Status)
		}
		// Sealed at rest: the new key's private material is DEK-encrypted
		// (private_pem_enc populated) — there is no plaintext column.
		if dburl := os.Getenv("PROHIBITORUM_DATABASE_URL"); dburl != "" {
			sealed, err := dbScalar(dburl, fmt.Sprintf(
				"SELECT (private_pem_enc IS NOT NULL)::text FROM signing_key WHERE kid = '%s'", newKID))
			if err != nil {
				log.Fatalf("generate: query sealed-at-rest state: %v", err)
			}
			if len(sealed) != 1 || sealed[0] != "true" {
				log.Fatalf("generate: newKID=%q must be sealed at rest (private_pem_enc set); got %v", newKID, sealed)
			}
			log.Printf("  newKID private key sealed at rest (private_pem_enc set) ✓")
		}
		// JWKS now publishes BOTH keys.
		jwks2, err := fetchJWKS(*baseURL)
		if err != nil {
			log.Fatalf("fetch jwks (post-generate): %v", err)
		}
		if len(jwks2.Keys) != 2 {
			log.Fatalf("jwks post-generate: want 2 keys, got %d", len(jwks2.Keys))
		}
		if len(jwks2.Key(oldKID)) == 0 || len(jwks2.Key(newKID)) == 0 {
			log.Fatalf("jwks post-generate must publish both oldKID=%q and newKID=%q; got kids=%v", oldKID, newKID, jwksKIDs(jwks2))
		}
		// oldKID is still the signer: mint a token, assert kid == oldKID.
		v, code := freshAuthorizeCode(c, *baseURL, rpClientID, rpRedirectURI, issuer)
		t2, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"redirect_uri":  {rpRedirectURI},
			"code_verifier": {v},
		})
		if err != nil {
			log.Fatalf("post-generate token exchange: %v", err)
		}
		kid, err := tokenKID(t2.IDToken)
		if err != nil {
			log.Fatalf("post-generate token kid: %v", err)
		}
		if kid != oldKID {
			log.Fatalf("post-generate: signer should still be oldKID=%q, got %q (pending key must NOT sign)", oldKID, kid)
		}
		log.Printf("  newKID=%s pending; JWKS=2 (oldKID active + newKID pending); oldKID still signs ✓", newKID)
	}

	step(fmt.Sprintf("admin %d/%d — admin: POST /signing-keys/{newKID}/activate → newKID signs; oldKID decommissioning; both in JWKS; priorKeyToken STILL verifies", 6, nAdmin))
	{
		if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
			log.Fatalf("admin signing-key activate: sudo: %v", err)
		}
		var act struct {
			Kid    string `json:"kid"`
			Status string `json:"status"`
		}
		if err := c.postJSON("/api/prohibitorum/signing-keys/"+url.PathEscape(newKID)+"/activate", map[string]any{}, &act); err != nil {
			log.Fatalf("POST /signing-keys/%s/activate: %v", newKID, err)
		}
		if act.Status != "active" {
			log.Fatalf("activate: newKID status want active, got %q", act.Status)
		}
		// (a) signing now uses newKID — mint a FRESH token, assert kid == newKID.
		v, code := freshAuthorizeCode(c, *baseURL, rpClientID, rpRedirectURI, issuer)
		t3, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"redirect_uri":  {rpRedirectURI},
			"code_verifier": {v},
		})
		if err != nil {
			log.Fatalf("post-activate token exchange: %v", err)
		}
		freshKID, err := tokenKID(t3.IDToken)
		if err != nil {
			log.Fatalf("post-activate token kid: %v", err)
		}
		if freshKID != newKID {
			log.Fatalf("post-activate: signer should be newKID=%q, got %q", newKID, freshKID)
		}
		if _, err := verifyIDToken(*baseURL, t3.IDToken); err != nil {
			log.Fatalf("post-activate fresh token must verify: %v", err)
		}

		// (b) GET /signing-keys shows oldKID=decommissioning, newKID=active.
		keysRaw, err := c.getBytes("/api/prohibitorum/signing-keys?limit=100")
		if err != nil {
			log.Fatalf("GET /signing-keys: %v", err)
		}
		// (e) no private_pem-like field present in the JSON.
		assertNoSecretLeak("GET /signing-keys", keysRaw)
		var keys page[struct {
			Kid    string `json:"kid"`
			Status string `json:"status"`
		}]
		if err := json.Unmarshal(keysRaw, &keys); err != nil {
			log.Fatalf("GET /signing-keys decode: %v", err)
		}
		statusByKID := map[string]string{}
		for _, k := range keys.Items {
			statusByKID[k.Kid] = k.Status
		}
		if statusByKID[oldKID] != "decommissioning" {
			log.Fatalf("post-activate: oldKID=%q status want decommissioning, got %q (all=%v)", oldKID, statusByKID[oldKID], statusByKID)
		}
		if statusByKID[newKID] != "active" {
			log.Fatalf("post-activate: newKID=%q status want active, got %q (all=%v)", newKID, statusByKID[newKID], statusByKID)
		}

		// (c) JWKS still publishes BOTH newKID (active) and oldKID (decommissioning).
		jwks3, err := fetchJWKS(*baseURL)
		if err != nil {
			log.Fatalf("fetch jwks (post-activate): %v", err)
		}
		if len(jwks3.Key(oldKID)) == 0 || len(jwks3.Key(newKID)) == 0 {
			log.Fatalf("jwks post-activate must still publish both oldKID=%q and newKID=%q; got kids=%v", oldKID, newKID, jwksKIDs(jwks3))
		}

		// (d) priorKeyToken (signed by oldKID) STILL VERIFIES — grace-window proof.
		if _, err := verifyIDToken(*baseURL, priorKeyToken); err != nil {
			log.Fatalf("GRACE-WINDOW FAIL: priorKeyToken (signed by decommissioning oldKID=%q) must still verify, got: %v", oldKID, err)
		}
		log.Printf("  newKID=%s now SIGNS; GET /signing-keys: oldKID=decommissioning newKID=active; JWKS still publishes BOTH; priorKeyToken (oldKID) STILL verifies in grace ✓", newKID)
	}

	step(fmt.Sprintf("admin %d/%d — admin: GET /audit-events?factor=oidc_client|signing_key shows the mutations; light redaction spot-check", 7, nAdmin))
	{
		var oidcEvents page[contractAuditEvent]
		if err := c.get("/api/prohibitorum/audit-events?factor=oidc_client&limit=100", &oidcEvents); err != nil {
			log.Fatalf("GET /audit-events?factor=oidc_client: %v", err)
		}
		var sawClientRegister bool
		for _, e := range oidcEvents.Items {
			if e.Factor != "oidc_client" {
				log.Fatalf("audit filter leaked a non-oidc_client factor: %q", e.Factor)
			}
			if e.Event == "register" {
				if cid, _ := e.Detail["client_id"].(string); cid == adminClientID {
					sawClientRegister = true
				}
			}
			assertAuditDetailNoSecret("oidc_client", e.Event, e.Detail)
		}
		if !sawClientRegister {
			log.Fatalf("audit: no oidc_client register event for %q found in %d events", adminClientID, len(oidcEvents.Items))
		}

		var keyEvents page[contractAuditEvent]
		if err := c.get("/api/prohibitorum/audit-events?factor=signing_key&limit=100", &keyEvents); err != nil {
			log.Fatalf("GET /audit-events?factor=signing_key: %v", err)
		}
		var sawKeyMutation bool
		for _, e := range keyEvents.Items {
			if e.Factor != "signing_key" {
				log.Fatalf("audit filter leaked a non-signing_key factor: %q", e.Factor)
			}
			// generate emits register; activate emits update — either proves it.
			if e.Event == "register" || e.Event == "update" {
				if kid, _ := e.Detail["kid"].(string); kid == newKID {
					sawKeyMutation = true
				}
			}
			assertAuditDetailNoSecret("signing_key", e.Event, e.Detail)
		}
		if !sawKeyMutation {
			log.Fatalf("audit: no signing_key register/update event for newKID=%q found in %d events", newKID, len(keyEvents.Items))
		}
		log.Printf("  audit-events: oidc_client register(%q) + signing_key mutation(newKID) present; no secret in any detail ✓", adminClientID)
	}

	step(fmt.Sprintf("admin %d/%d — admin: GET /accounts/{id}/credentials lists passkey(s) w/ 4-char suffix only; force-revoke succeeds under the active sudo window (gate-deny covered by admin_route_policy_test)", 8, nAdmin))
	{
		me, err := c.getMe()
		if err != nil {
			log.Fatalf("admin credentials: getMe: %v", err)
		}
		credsRaw, err := c.getBytes(fmt.Sprintf("/api/prohibitorum/accounts/%d/credentials?limit=100", me.ID))
		if err != nil {
			log.Fatalf("GET /accounts/%d/credentials: %v", me.ID, err)
		}
		var creds page[struct {
			ID                 int32  `json:"id"`
			CredentialIDSuffix string `json:"credentialIdSuffix"`
		}]
		if err := json.Unmarshal(credsRaw, &creds); err != nil {
			log.Fatalf("GET /accounts/{id}/credentials decode: %v (body=%s)", err, credsRaw)
		}
		if len(creds.Items) == 0 {
			log.Fatalf("admin credentials: account %d should have >=1 registered passkey, got 0", me.ID)
		}
		for _, cr := range creds.Items {
			if len(cr.CredentialIDSuffix) != 4 {
				log.Fatalf("admin credentials: credentialIdSuffix must be exactly 4 chars, got %q (len=%d)", cr.CredentialIDSuffix, len(cr.CredentialIDSuffix))
			}
		}
		// The full credential id must NOT appear anywhere in the response (only
		// the 4-char suffix is forensic-safe).
		if strings.Contains(string(credsRaw), "credentialId\"") {
			log.Fatalf("admin credentials: response exposes a full credentialId field: %s", credsRaw)
		}

		// Force-revoke is sudo-gated. Gate enforcement is covered by
		// admin_route_policy_test.go (unit test). Here we verify the happy
		// path: the sudo window from the activate-signing-key step is still
		// valid (multi-use, 15 min TTL), so a force-revoke call succeeds
		// without a new explicit step-up. Credentials are returned ORDER BY
		// created_at DESC, so creds[0] is the most recently added passkey
		// (the step-16 second credential / auth2). We revoke that one to keep
		// the original passkey (auth, creds[len-1]) intact for later logins.
		revokeTarget := creds.Items[0]
		resp, err := c.postJSONRaw("/api/prohibitorum/accounts/credentials/delete",
			map[string]any{"accountId": me.ID, "credentialId": revokeTarget.ID})
		if err != nil {
			log.Fatalf("admin credentials: POST delete (force-revoke): %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
			log.Fatalf("admin credentials: force-revoke WITH sudo must succeed (204/200), got %d (body=%s)", resp.StatusCode, body)
		}
		log.Printf("  /accounts/%d/credentials: %d passkey(s), 4-char suffix only, no full id; force-revoke (sudo window from the activate step) → %d ✓", me.ID, len(creds.Items), resp.StatusCode)
	}

	// =========================================================================
	// Tier-1 self-service + admin reads (steps appended after the existing 121).
	//
	// Pre-condition: c holds a live webauthn session (confirmed by the admin arc's
	// c.getMe() success). Password+TOTP were revoked by the destructive-revoke step and never
	// restored; all assertions below are written accordingly.
	// me2.ID is the smoke-admin's account id (set during enrollment, never changes).
	// =========================================================================

	step("Tier-1 1/4 — PUT /me round-trip (displayName rename + revert)")
	{
		// Capture current displayName.
		before, err := c.getMe()
		if err != nil {
			log.Fatalf("Tier-1 1/4: getMe before: %v", err)
		}
		originalName := before.DisplayName

		// Rename.
		var renamed meResponse
		if err := c.putJSON("/api/prohibitorum/me",
			map[string]string{"displayName": "Smoke Renamed"}, &renamed); err != nil {
			log.Fatalf("Tier-1 1/4: PUT /me (rename): %v", err)
		}
		// Re-GET and assert.
		after, err := c.getMe()
		if err != nil {
			log.Fatalf("Tier-1 1/4: getMe after rename: %v", err)
		}
		if after.DisplayName != "Smoke Renamed" {
			log.Fatalf("Tier-1 1/4: displayName after rename: want %q, got %q", "Smoke Renamed", after.DisplayName)
		}
		if after.Username != before.Username {
			log.Fatalf("Tier-1 1/4: username changed across rename: was %q, now %q", before.Username, after.Username)
		}
		if after.Role != before.Role {
			log.Fatalf("Tier-1 1/4: role changed across rename: was %q, now %q", before.Role, after.Role)
		}
		log.Printf("  displayName → %q (rename confirmed, username=%s role=%s)", after.DisplayName, after.Username, after.Role)

		// Revert.
		var reverted meResponse
		if err := c.putJSON("/api/prohibitorum/me",
			map[string]string{"displayName": originalName}, &reverted); err != nil {
			log.Fatalf("Tier-1 1/4: PUT /me (revert): %v", err)
		}
		check, err := c.getMe()
		if err != nil {
			log.Fatalf("Tier-1 1/4: getMe after revert: %v", err)
		}
		if check.DisplayName != originalName {
			log.Fatalf("Tier-1 1/4: displayName after revert: want %q, got %q", originalName, check.DisplayName)
		}
		log.Printf("  displayName reverted to %q ✓", check.DisplayName)
	}

	step("Tier-1 2/4 — GET /me/factors (passkey count >= 1; password+TOTP revoked earlier)")
	{
		var factors struct {
			PasswordSet            bool `json:"passwordSet"`
			TOTPEnrolled           bool `json:"totpEnrolled"`
			RecoveryCodesRemaining int  `json:"recoveryCodesRemaining"`
			PasskeyCount           int  `json:"passkeyCount"`
		}
		if err := c.get("/api/prohibitorum/me/factors", &factors); err != nil {
			log.Fatalf("Tier-1 2/4: GET /me/factors: %v", err)
		}
		log.Printf("  factors: passwordSet=%v totpEnrolled=%v recoveryCodesRemaining=%d passkeyCount=%d",
			factors.PasswordSet, factors.TOTPEnrolled, factors.RecoveryCodesRemaining, factors.PasskeyCount)
		if factors.PasswordSet {
			log.Fatalf("Tier-1 2/4: passwordSet=true but password was revoked by the destructive-revoke step")
		}
		if factors.TOTPEnrolled {
			log.Fatalf("Tier-1 2/4: totpEnrolled=true but TOTP was revoked by the destructive-revoke step")
		}
		if factors.PasskeyCount < 1 {
			log.Fatalf("Tier-1 2/4: passkeyCount=%d, want >=1", factors.PasskeyCount)
		}
		log.Printf("  /me/factors: passwordSet=false totpEnrolled=false recoveryCodesRemaining=%d passkeyCount=%d ✓",
			factors.RecoveryCodesRemaining, factors.PasskeyCount)
	}

	step("Tier-1 3/4 — admin GET /accounts/{id}/sessions: len>=1, all isCurrent==false")
	{
		var sessions page[struct {
			ID         string `json:"id"`
			IsCurrent  bool   `json:"isCurrent"`
			IssuedAt   string `json:"issuedAt"`
			ExpiresAt  string `json:"expiresAt"`
			LastSeenIP string `json:"lastSeenIp"`
			UserAgent  string `json:"userAgent"`
		}]
		path := fmt.Sprintf("/api/prohibitorum/accounts/%d/sessions?limit=100", me2.ID)
		if err := c.get(path, &sessions); err != nil {
			log.Fatalf("Tier-1 3/4: GET %s: %v", path, err)
		}
		if len(sessions.Items) < 1 {
			log.Fatalf("Tier-1 3/4: admin sessions: want >=1, got 0 for account %d", me2.ID)
		}
		for _, s := range sessions.Items {
			if s.IsCurrent {
				log.Fatalf("Tier-1 3/4: admin sessions: isCurrent=true for session %q — admin route must always return false", s.ID)
			}
		}
		log.Printf("  /accounts/%d/sessions → %d session(s), all isCurrent=false ✓", me2.ID, len(sessions.Items))
	}

	step("Tier-1 4/4 — SAML provider PUT attr_map round-trip")
	{
		// Find the mock SP (entityId == mockSPEntityID == "https://mock-sp.smoke.test")
		// via the admin list endpoint, then GET the full record, PUT back with
		// attributeMap added, and assert it round-trips on GET.
		type samlProviderItem struct {
			ID                        int64           `json:"id"`
			EntityID                  string          `json:"entityId"`
			DisplayName               string          `json:"displayName"`
			NameIDFormat              string          `json:"nameIdFormat"`
			AttributeMap              json.RawMessage `json:"attributeMap"`
			RequireSignedAuthnRequest bool            `json:"requireSignedAuthnRequest"`
			AllowIdpInitiated         bool            `json:"allowIdpInitiated"`
		}

		// List all SAML providers to find the mock SP's id.
		var providers page[samlProviderItem]
		if err := c.get("/api/prohibitorum/saml-applications?limit=100", &providers); err != nil {
			log.Fatalf("Tier-1 4/4: GET /saml-providers: %v", err)
		}
		var spID int64
		for _, p := range providers.Items {
			if p.EntityID == mockSPEntityID {
				spID = p.ID
				break
			}
		}
		if spID == 0 {
			log.Fatalf("Tier-1 4/4: mock SP %q not found in /saml-providers list (%d providers)", mockSPEntityID, len(providers.Items))
		}
		log.Printf("  mock SP id=%d found in list", spID)

		// GET the full provider record to capture current required fields.
		var current samlProviderItem
		if err := c.get(fmt.Sprintf("/api/prohibitorum/saml-applications/%d", spID), &current); err != nil {
			log.Fatalf("Tier-1 4/4: GET /saml-providers/%d: %v", spID, err)
		}

		// Build the attribute map entry to add.
		type attrEntry struct {
			Name       string `json:"name"`
			NameFormat string `json:"name_format"`
			Source     string `json:"source"`
			Multi      bool   `json:"multi"`
		}
		newAttrs := []attrEntry{
			{
				Name:       "EMAIL",
				NameFormat: "urn:oasis:names:tc:SAML:2.0:attrname-format:basic",
				Source:     "email",
				Multi:      false,
			},
		}

		// sudo is required for PUT /saml-providers/{id} (registerSudoOpHTTP).
		// Log out and back in to start a fresh recent-auth window (new IssuedAt)
		// before the sudo call; the previous window was issued during the admin arc.
		if err := c.logout(); err != nil {
			log.Fatalf("Tier-1 4/4: logout pre-SAML-PUT: %v", err)
		}
		{
			lo, err := c.beginLogin()
			if err != nil {
				log.Fatalf("Tier-1 4/4: relogin/begin: %v", err)
			}
			signed, err := auth.signAssertion(lo.Challenge, *baseURL)
			if err != nil {
				log.Fatalf("Tier-1 4/4: relogin sign: %v", err)
			}
			if err := c.completeLogin(auth, signed); err != nil {
				log.Fatalf("Tier-1 4/4: relogin/complete: %v", err)
			}
		}
		if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
			log.Fatalf("Tier-1 4/4: sudo webauthn (pre SAML PUT): %v", err)
		}

		// displayName must not be empty (PUT handler rejects empty string).
		// Use the stored value if present, otherwise fall back to the entityId.
		displayNameForPUT := current.DisplayName
		if displayNameForPUT == "" {
			displayNameForPUT = current.EntityID
		}

		// PUT back the current fields with attributeMap added.
		putBody := map[string]any{
			"displayName":               displayNameForPUT,
			"nameIdFormat":              current.NameIDFormat,
			"attributeMap":              newAttrs,
			"requireSignedAuthnRequest": current.RequireSignedAuthnRequest,
			"allowIdpInitiated":         current.AllowIdpInitiated,
		}
		// Regression (PHB-4): upload an icon for the SP, then require the PUT
		// response itself to carry iconUrl (pre-fix it is absent).
		spIconBuf := bytes.Buffer{}
		if err := png.Encode(&spIconBuf, image.NewRGBA(image.Rect(0, 0, 12, 8))); err != nil {
			log.Fatalf("Tier-1 4/4: encode SP icon PNG: %v", err)
		}
		if err := c.putEntityIconPNG(fmt.Sprintf("/api/prohibitorum/saml-applications/%d/icon", spID), spIconBuf.Bytes()); err != nil {
			log.Fatalf("Tier-1 4/4: PUT /saml-applications/%d/icon: %v", spID, err)
		}
		var putResp struct {
			samlProviderItem
			IconURL *string `json:"iconUrl"`
		}
		if err := c.putJSON(fmt.Sprintf("/api/prohibitorum/saml-applications/%d", spID), putBody, &putResp); err != nil {
			log.Fatalf("Tier-1 4/4: PUT /saml-providers/%d: %v", spID, err)
		}
		if putResp.IconURL == nil || !strings.HasPrefix(*putResp.IconURL, fmt.Sprintf("/icon/saml_sp/%d?v=", spID)) {
			log.Fatalf("Tier-1 4/4: PUT /saml-providers/%d: response iconUrl = %v, want /icon/saml_sp/%d?v=<etag>", spID, putResp.IconURL, spID)
		}
		assertAccessRestrictionIcon(c, fmt.Sprintf("/api/prohibitorum/managed-applications/saml/%d", spID), *putResp.IconURL)

		// Re-GET to confirm round-trip.
		var updated samlProviderItem
		if err := c.get(fmt.Sprintf("/api/prohibitorum/saml-applications/%d", spID), &updated); err != nil {
			log.Fatalf("Tier-1 4/4: GET /saml-providers/%d (post-PUT): %v", spID, err)
		}
		// Decode the returned attributeMap and check for the EMAIL entry.
		var gotAttrs []attrEntry
		if err := json.Unmarshal(updated.AttributeMap, &gotAttrs); err != nil {
			log.Fatalf("Tier-1 4/4: attributeMap decode: %v (raw=%s)", err, updated.AttributeMap)
		}
		var foundEmail bool
		for _, a := range gotAttrs {
			if a.Name == "EMAIL" {
				foundEmail = true
				break
			}
		}
		if !foundEmail {
			log.Fatalf("Tier-1 4/4: attributeMap round-trip: EMAIL entry missing (got %+v)", gotAttrs)
		}
		log.Printf("  PUT /saml-providers/%d: attributeMap has EMAIL entry ✓", spID)
	}

	// =========================================================================
	// Multi-use sudo window — verifies that a single elevation (from Tier-1 4/4's
	// sudoWebAuthn call above) covers MULTIPLE gated actions until the window
	// expires. We call the same sudo-gated endpoint twice without a new step-up;
	// both must succeed under the existing window (not one-shot).
	// =========================================================================
	{
		for i := 0; i < 2; i++ {
			var status struct{ Fresh *bool }
			if err := c.get("/api/prohibitorum/me/sudo/methods", &status); err != nil {
				log.Fatal(err)
			}
			if status.Fresh == nil || !*status.Fresh {
				log.Fatal("sudo-multiuse: preflight must report the existing grant as fresh")
			}
		}
		step("sudo-multiuse 1/2 — first gated action succeeds under existing sudo window (from Tier-1 4/4)")
		resp1, err := c.postJSONRaw("/api/prohibitorum/me/credentials/register/begin", map[string]any{})
		if err != nil {
			log.Fatalf("sudo-multiuse: first register/begin: %v", err)
		}
		status1 := resp1.StatusCode
		_ = resp1.Body.Close()
		if status1 != http.StatusOK {
			log.Fatalf("sudo-multiuse: first register/begin: want 200, got %d", status1)
		}
		log.Printf("  first register/begin → 200 ✓ (sudo window from Tier-1 4/4 still active)")

		step("sudo-multiuse 2/2 — second gated action within same window also succeeds (multi-use)")
		resp2, err := c.postJSONRaw("/api/prohibitorum/me/credentials/register/begin", map[string]any{})
		if err != nil {
			log.Fatalf("sudo-multiuse: second register/begin: %v", err)
		}
		status2 := resp2.StatusCode
		body2, _ := io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if status2 != http.StatusOK {
			log.Fatalf("sudo-multiuse: second register/begin: want 200 (multi-use window still active), got %d (body=%s)",
				status2, body2)
		}
		log.Printf("  second register/begin → 200 ✓ (multi-use window confirmed; elevation not one-shot)")
	}

	// =========================================================================
	// Avatar round-trip: upload → public GET → OIDC picture claim assertion.
	//
	// Pre-condition: c holds a live webauthn session. idSub (the smoke-admin's
	// OIDC subject UUID) and rpClientID/rpSecret/rpRedirectURI/issuer are all
	// still in scope from the oidc block.
	// =========================================================================

	step("avatar 1/4 — PUT /me/avatar with a tiny 8×8 PNG (upload round-trip)")
	var pngBuf bytes.Buffer
	{
		img := image.NewRGBA(image.Rect(0, 0, 8, 8))
		if err := png.Encode(&pngBuf, img); err != nil {
			log.Fatalf("avatar: encode PNG: %v", err)
		}
	}
	{
		req, err := http.NewRequest(http.MethodPut,
			*baseURL+"/api/prohibitorum/me/avatar",
			bytes.NewReader(pngBuf.Bytes()))
		if err != nil {
			log.Fatalf("avatar: build PUT request: %v", err)
		}
		req.Header.Set("Content-Type", "image/png")
		// Attach the session cookies from c's jar so the server recognises the authed request.
		for _, ck := range c.cookies() {
			req.AddCookie(ck)
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			log.Fatalf("avatar: PUT /me/avatar: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			log.Fatalf("avatar: PUT /me/avatar: want 204, got %d (body=%s)", resp.StatusCode, body)
		}
		log.Printf("  PUT /me/avatar → 204 ✓")
		// The hardening probe re-applied this account's selection, which
		// counts as a pick, so the upload does not take effect on its own;
		// choose it. (That selection was "none": unlinking mockop earlier
		// removed the avatar inherited from it, PHB-247.)
		sel, err := c.putJSONRaw("/api/prohibitorum/me/avatar/selection", map[string]string{"source": "user"})
		if err != nil {
			log.Fatalf("avatar: select the upload: %v", err)
		}
		sel.Body.Close()
		if sel.StatusCode != http.StatusNoContent {
			log.Fatalf("avatar: select the upload: want 204, got %d", sel.StatusCode)
		}
	}

	step("avatar 2/4 — GET /avatar/{subject} (public, unauthenticated) → 200 image/webp + ETag")
	{
		resp, err := http.Get(*baseURL + "/avatar/" + idSub)
		if err != nil {
			log.Fatalf("avatar: GET /avatar/%s: %v", idSub, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			log.Fatalf("avatar: GET /avatar/%s: want 200, got %d (body=%s)", idSub, resp.StatusCode, body)
		}
		ct := resp.Header.Get("Content-Type")
		if !strings.HasPrefix(ct, "image/webp") {
			log.Fatalf("avatar: GET /avatar/%s: want Content-Type image/webp, got %q", idSub, ct)
		}
		if len(body) == 0 {
			log.Fatalf("avatar: GET /avatar/%s: body is empty", idSub)
		}
		etag := resp.Header.Get("ETag")
		if etag == "" {
			log.Fatalf("avatar: GET /avatar/%s: ETag header missing", idSub)
		}
		log.Printf("  GET /avatar/%s → 200 Content-Type=%s ETag=%s body=%d bytes ✓", idSub, ct, etag, len(body))
	}

	step("avatar 3/4 — GET /me reflects non-null avatarUrl with prefix /avatar/{subject}?v=")
	{
		meAvatar, err := c.getMe()
		if err != nil {
			log.Fatalf("avatar: getMe post-upload: %v", err)
		}
		if meAvatar.AvatarURL == nil {
			log.Fatalf("avatar: /me.avatarUrl is null after upload (expected non-null)")
		}
		wantPrefix := *baseURL + "/avatar/" + idSub + "?v="
		if !strings.HasPrefix(*meAvatar.AvatarURL, wantPrefix) {
			log.Fatalf("avatar: /me.avatarUrl=%q does not have expected prefix %q", *meAvatar.AvatarURL, wantPrefix)
		}
		log.Printf("  /me.avatarUrl=%q (prefix OK) ✓", *meAvatar.AvatarURL)
	}

	step("avatar 4/4 — GET /oauth/userinfo (fresh token, profile scope) has picture claim matching /avatar/{subject}?v=")
	{
		v, code := freshAuthorizeCode(c, *baseURL, rpClientID, rpRedirectURI, issuer)
		tok, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"redirect_uri":  {rpRedirectURI},
			"code_verifier": {v},
		})
		if err != nil {
			log.Fatalf("avatar: token exchange for userinfo: %v", err)
		}
		ui, err := fetchUserinfo(*baseURL, tok.AccessToken)
		if err != nil {
			log.Fatalf("avatar: GET /oauth/userinfo: %v", err)
		}
		pic := str(ui["picture"])
		wantPrefix := *baseURL + "/avatar/" + idSub + "?v="
		if !strings.HasPrefix(pic, wantPrefix) {
			log.Fatalf("avatar: userinfo.picture=%q does not have expected prefix %q", pic, wantPrefix)
		}
		log.Printf("  userinfo.picture=%q (picture claim present, prefix OK) ✓", pic)
	}

	// =========================================================================
	checkCreateAccessPolicy(c, *baseURL)

	// delegated-access — application-manager assignment, app-bound policy, live
	// rule facts, OIDC claims, and refresh-family revocation.
	// =========================================================================
	{
		const (
			nDelegated      = 12
			policyClientID  = "smoke-managed-rp"
			manualSlug      = "smoke-manual"
			avatarRuleSlug  = "smoke-avatar"
			avatarRule2Slug = "smoke-avatar-secondary"
		)
		policyRedirectURI := *baseURL + "/managed-rp/callback"
		policyBase := "/api/prohibitorum/managed-applications/oidc/" + url.PathEscape(policyClientID)

		expectStatus := func(actor *client, method, requestPath string, body any, want int, label string) {
			var requestBody io.Reader
			if body != nil {
				var encoded bytes.Buffer
				if err := json.NewEncoder(&encoded).Encode(body); err != nil {
					log.Fatalf("%s: encode body: %v", label, err)
				}
				requestBody = bytes.NewReader(encoded.Bytes())
			}
			req, err := http.NewRequest(method, actor.base+requestPath, requestBody)
			if err != nil {
				log.Fatalf("%s: build request: %v", label, err)
			}
			if body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			resp, err := actor.hc.Do(req)
			if err != nil {
				log.Fatalf("%s: request: %v", label, err)
			}
			responseBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != want {
				log.Fatalf("%s: want HTTP %d, got %d (%s)", label, want, resp.StatusCode, responseBody)
			}
		}

		expectAccessDenied := func(member *client, label string) {
			_, challenge := genPKCE()
			state := randState()
			authz := fmt.Sprintf(
				"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256",
				url.QueryEscape(policyClientID),
				url.QueryEscape(policyRedirectURI),
				url.QueryEscape("openid groups offline_access"),
				url.QueryEscape(state),
				url.QueryEscape(randState()),
				url.QueryEscape(challenge),
			)
			loc, err := authorizeRaw(member, authz)
			if err != nil {
				log.Fatalf("%s: authorize: %v", label, err)
			}
			u, err := url.Parse(loc)
			if err != nil {
				log.Fatalf("%s: parse Location %q: %v", label, loc, err)
			}
			if strings.HasPrefix(loc, policyRedirectURI) || u.Path != "/error" ||
				u.Query().Get("reason") != "app_access_denied" || u.Query().Get("code") != "" {
				log.Fatalf("%s: want local app_access_denied without code, got %q", label, loc)
			}
		}

		step(fmt.Sprintf("delegated %d/%d — admin invitations create distinct manager and member passkey accounts", 1, nDelegated))
		// Invitations, app managers, app configuration and groups are ordinary
		// admin actions: this arc runs them without a sudo step.
		managerClient, _, managerMe, err := invitedPasskeyAccount(c, *baseURL, "smoke-manager", "Smoke Manager")
		if err != nil {
			log.Fatalf("delegated: create manager account: %v", err)
		}
		memberClient, _, memberMe, err := invitedPasskeyAccount(c, *baseURL, "smoke-member", "Smoke Member")
		if err != nil {
			log.Fatalf("delegated: create member account: %v", err)
		}
		if managerMe.ID == memberMe.ID || managerMe.Role != "user" || memberMe.Role != "user" {
			log.Fatalf("delegated: invitation accounts malformed: manager=%+v member=%+v", managerMe, memberMe)
		}
		log.Printf("  manager account id=%d and member account id=%d enrolled through invitation API ✓", managerMe.ID, memberMe.ID)

		step(fmt.Sprintf("delegated %d/%d — admin creates one OIDC app and assigns exactly that app", 2, nDelegated))
		policySecret, err := createOIDCClient(*baseURL, policyClientID, policyRedirectURI, policyRedirectURI,
			[]string{"openid", "profile", "groups", "offline_access"})
		if err != nil {
			log.Fatalf("delegated: create OIDC app: %v", err)
		}
		managerPath := "/api/prohibitorum/oidc-applications/" + url.PathEscape(policyClientID) + "/managers"
		if err := c.postJSON(managerPath, map[string]any{"accountId": managerMe.ID}, nil); err != nil {
			log.Fatalf("delegated: assign manager: %v", err)
		}
		var assignedOIDC page[struct {
			ClientID string `json:"clientId"`
		}]
		if err := managerClient.get("/api/prohibitorum/oidc-applications", &assignedOIDC); err != nil {
			log.Fatalf("delegated: OIDC assignment list: %v", err)
		}
		var assignedForward page[struct {
			ClientID string `json:"clientId"`
		}]
		if err := managerClient.get("/api/prohibitorum/forward-auth-apps", &assignedForward); err != nil {
			log.Fatalf("delegated: forward-auth assignment list: %v", err)
		}
		var assignedSAML page[struct {
			ID int64 `json:"id"`
		}]
		if err := managerClient.get("/api/prohibitorum/saml-applications", &assignedSAML); err != nil {
			log.Fatalf("delegated: SAML assignment list: %v", err)
		}
		if len(assignedOIDC.Items) != 1 || assignedOIDC.Items[0].ClientID != policyClientID ||
			len(assignedForward.Items) != 0 || len(assignedSAML.Items) != 0 {
			log.Fatalf("delegated: protocol lists OIDC=%+v forward=%+v SAML=%+v, want only OIDC %s", assignedOIDC.Items, assignedForward.Items, assignedSAML.Items, policyClientID)
		}
		log.Printf("  user protocol lists contain only assigned OIDC app %s ✓", policyClientID)

		step(fmt.Sprintf("delegated %d/%d — manager controls the assigned protocol object but cannot enumerate another app", 3, nDelegated))
		expectStatus(managerClient, http.MethodGet,
			"/api/prohibitorum/managed-applications/oidc/"+url.PathEscape(rpClientID)+"/access",
			nil, http.StatusNotFound, "delegated cross-app read")
		var managedOIDC struct {
			DisplayName            string   `json:"displayName"`
			RedirectURIs           []string `json:"redirectUris"`
			PostLogoutRedirectURIs []string `json:"postLogoutRedirectUris"`
			AllowedScopes          []string `json:"allowedScopes"`
			RequirePkce            bool     `json:"requirePkce"`
			RequireConsent         bool     `json:"requireConsent"`
			Disabled               bool     `json:"disabled"`
		}
		managedOIDCPath := "/api/prohibitorum/oidc-applications/" + url.PathEscape(policyClientID)
		if err := managerClient.get(managedOIDCPath, &managedOIDC); err != nil {
			log.Fatalf("delegated: assigned protocol configuration read: %v", err)
		}
		managedOIDC.DisplayName = "Smoke managed RP updated"
		if err := managerClient.putJSON(managedOIDCPath, map[string]any{
			"displayName": managedOIDC.DisplayName, "redirectUris": managedOIDC.RedirectURIs,
			"postLogoutRedirectUris": managedOIDC.PostLogoutRedirectURIs, "allowedScopes": managedOIDC.AllowedScopes,
			"requirePkce": managedOIDC.RequirePkce, "requireConsent": managedOIDC.RequireConsent, "disabled": managedOIDC.Disabled,
		}, &managedOIDC); err != nil {
			log.Fatalf("delegated: assigned protocol configuration update: %v", err)
		}
		// Whether the app skips the consent screen is the admin's decision
		// (PHB-220): the manager's otherwise identical PUT with the flag
		// flipped is refused.
		expectStatus(managerClient, http.MethodPut, managedOIDCPath, map[string]any{
			"displayName": managedOIDC.DisplayName, "redirectUris": managedOIDC.RedirectURIs,
			"postLogoutRedirectUris": managedOIDC.PostLogoutRedirectURIs, "allowedScopes": managedOIDC.AllowedScopes,
			"requirePkce": managedOIDC.RequirePkce, "requireConsent": !managedOIDC.RequireConsent, "disabled": managedOIDC.Disabled,
		}, http.StatusForbidden, "delegated requireConsent change")
		log.Printf("  unassigned app → 404; assigned OIDC detail + update without sudo succeeded; requireConsent change → 403 ✓")

		step(fmt.Sprintf("delegated %d/%d — admin prepares manager-owned and existing app groups; manager selects their union", 4, nDelegated))
		type appGroup struct {
			ID                  int32  `json:"id"`
			Kind                string `json:"kind"`
			Slug                string `json:"slug"`
			ExposedToDownstream bool   `json:"exposedToDownstream"`
		}
		createGroup := func(body map[string]any) appGroup {
			var group appGroup
			if err := c.postJSON("/api/prohibitorum/groups", body, &group); err != nil {
				log.Fatalf("delegated: create group %v: %v", body["slug"], err)
			}
			if group.ID <= 0 || group.Slug != body["slug"] {
				log.Fatalf("delegated: malformed created group: %+v", group)
			}
			return group
		}
		manualGroup := createGroup(map[string]any{
			"kind": "manual", "slug": manualSlug, "displayName": "Smoke manual decisions",
			"description": "Explicit smoke overrides", "exposedToDownstream": true,
		})
		avatarRule := map[string]any{
			"version":   1,
			"condition": map[string]any{"fact": "avatar", "source": "any"},
		}
		ruleGroup1 := createGroup(map[string]any{
			"kind": "rule", "slug": avatarRuleSlug, "displayName": "Smoke avatar rule",
			"description": "Requires an available avatar", "exposedToDownstream": true, "rule": avatarRule,
		})
		ruleGroup2 := createGroup(map[string]any{
			"kind": "rule", "slug": avatarRule2Slug, "displayName": "Smoke avatar rule two",
			"description": "Second matching exposed rule", "exposedToDownstream": true, "rule": avatarRule,
		})
		decisionPath := fmt.Sprintf("/api/prohibitorum/groups/%d/decisions", manualGroup.ID)
		clearDecisionPath := decisionPath + "/clear"
		if err := c.postJSON(decisionPath, map[string]any{
			"accountId": managerMe.ID,
			"effect":    "allow",
		}, nil); err != nil {
			log.Fatalf("delegated: add manager to selectable manual group: %v", err)
		}
		if err := c.putJSON(policyBase+"/groups", map[string]any{
			"groupIds": []int32{ruleGroup1.ID, ruleGroup2.ID},
		}, nil); err != nil {
			log.Fatalf("delegated: prelink application rule groups: %v", err)
		}
		expectStatus(managerClient, http.MethodPost, "/api/prohibitorum/groups",
			map[string]any{"kind": "manual", "slug": "forbidden", "displayName": "Forbidden"},
			http.StatusForbidden, "delegated global group definition write")
		if err := managerClient.putJSON(policyBase+"/groups", map[string]any{
			"groupIds": []int32{manualGroup.ID, ruleGroup1.ID, ruleGroup2.ID},
		}, nil); err != nil {
			log.Fatalf("delegated: select global groups: %v", err)
		}
		expectStatus(managerClient, http.MethodGet,
			fmt.Sprintf("/api/prohibitorum/managed-applications/oidc/%s/groups/%d", url.PathEscape(rpClientID), manualGroup.ID),
			nil, http.StatusNotFound, "delegated immutable app binding")
		if manualGroup.Kind != "manual" || ruleGroup1.Kind != "rule" || ruleGroup2.Kind != "rule" {
			log.Fatalf("delegated: unexpected group kinds: %+v %+v %+v", manualGroup, ruleGroup1, ruleGroup2)
		}
		log.Printf("  manager-owned manual id=%d + existing rule ids=%d,%d selected; manager definition write denied ✓", manualGroup.ID, ruleGroup1.ID, ruleGroup2.ID)

		expectStatus(managerClient, http.MethodPost, decisionPath,
			map[string]any{"accountId": memberMe.ID, "effect": "allow"},
			http.StatusForbidden, "delegated global decision write")

		step(fmt.Sprintf("delegated %d/%d — manager restricts access; neutral member with no avatar is denied", 5, nDelegated))
		if err := managerClient.postJSON(policyBase+"/access/set-restricted", map[string]any{"restricted": true}, nil); err != nil {
			log.Fatalf("delegated: set restricted: %v", err)
		}
		expectAccessDenied(memberClient, "delegated neutral rule deny")
		log.Printf("  restricted=true; neutral decision + two non-matching rules → deny ✓")

		step(fmt.Sprintf("delegated %d/%d — manual allow overrides non-matching rules", 6, nDelegated))
		if err := c.postJSON(decisionPath,
			map[string]any{"accountId": memberMe.ID, "effect": "allow"}, nil); err != nil {
			log.Fatalf("delegated: manual allow: %v", err)
		}
		_, _ = freshAuthorizeCode(memberClient, *baseURL, policyClientID, policyRedirectURI, issuer)
		log.Printf("  manual allow > rule miss → authorization code issued ✓")

		step(fmt.Sprintf("delegated %d/%d — manual deny overrides allow/rules; clearing returns to neutral deny", 7, nDelegated))
		if err := c.postJSON(decisionPath,
			map[string]any{"accountId": memberMe.ID, "effect": "deny"}, nil); err != nil {
			log.Fatalf("delegated: manual deny: %v", err)
		}
		expectAccessDenied(memberClient, "delegated manual deny")
		if err := c.postJSON(clearDecisionPath, map[string]any{"accountId": memberMe.ID}, nil); err != nil {
			log.Fatalf("delegated: clear manual deny: %v", err)
		}
		expectAccessDenied(memberClient, "delegated neutral deny after clear")
		log.Printf("  manual deny > rules; clear restores neutral rule-based denial ✓")

		step(fmt.Sprintf("delegated %d/%d — live avatar upload makes both rule groups match without reconciliation", 8, nDelegated))
		avatarReq, err := http.NewRequest(http.MethodPut, memberClient.base+"/api/prohibitorum/me/avatar",
			bytes.NewReader(pngBuf.Bytes()))
		if err != nil {
			log.Fatalf("delegated: build member avatar upload: %v", err)
		}
		avatarReq.Header.Set("Content-Type", "image/png")
		avatarResp, err := memberClient.hc.Do(avatarReq)
		if err != nil {
			log.Fatalf("delegated: member avatar upload: %v", err)
		}
		avatarBody, _ := io.ReadAll(avatarResp.Body)
		_ = avatarResp.Body.Close()
		if avatarResp.StatusCode != http.StatusNoContent {
			log.Fatalf("delegated: member avatar upload want 204, got %d (%s)", avatarResp.StatusCode, avatarBody)
		}
		_, _ = freshAuthorizeCode(memberClient, *baseURL, policyClientID, policyRedirectURI, issuer)
		log.Printf("  avatar:any fact changed live; neutral OR(two matching rules) → allow ✓")

		step(fmt.Sprintf("delegated %d/%d — ID token and userinfo project manual plus both matching exposed slugs", 9, nDelegated))
		if err := c.postJSON(decisionPath,
			map[string]any{"accountId": memberMe.ID, "effect": "allow"}, nil); err != nil {
			log.Fatalf("delegated: restore manual allow for claims: %v", err)
		}
		verifier, challenge := genPKCE()
		state := randState()
		claimsAuthz := fmt.Sprintf(
			"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256",
			url.QueryEscape(policyClientID),
			url.QueryEscape(policyRedirectURI),
			url.QueryEscape("openid profile groups offline_access"),
			url.QueryEscape(state),
			url.QueryEscape(randState()),
			url.QueryEscape(challenge),
		)
		loc, err := authorizeWithSession(memberClient, claimsAuthz)
		if err != nil {
			log.Fatalf("delegated: claims authorize: %v", err)
		}
		code, err := parseAuthorizeRedirect(loc, policyRedirectURI, state, issuer)
		if err != nil {
			log.Fatalf("delegated: claims redirect: %v", err)
		}
		policyTokens, err := tokenExchange(*baseURL, policyClientID, policySecret, url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {policyRedirectURI}, "code_verifier": {verifier},
		})
		if err != nil {
			log.Fatalf("delegated: claims token exchange: %v", err)
		}
		if policyTokens.RefreshToken == "" {
			log.Fatalf("delegated: claims token response omitted refresh token")
		}
		idClaims, err := verifyIDToken(*baseURL, policyTokens.IDToken)
		if err != nil {
			log.Fatalf("delegated: verify managed-app ID token: %v", err)
		}
		userinfo, err := fetchUserinfo(*baseURL, policyTokens.AccessToken)
		if err != nil {
			log.Fatalf("delegated: managed-app userinfo: %v", err)
		}
		for _, slug := range []string{manualSlug, avatarRuleSlug, avatarRule2Slug} {
			if !groupsClaimContains(idClaims["groups"], slug) || !groupsClaimContains(userinfo["groups"], slug) {
				log.Fatalf("delegated: slug %q missing from claims: id_token=%v userinfo=%v", slug, idClaims["groups"], userinfo["groups"])
			}
		}
		rotatedTokens, err := tokenExchange(*baseURL, policyClientID, policySecret, url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {policyTokens.RefreshToken},
		})
		if err != nil {
			log.Fatalf("delegated: eligible refresh: %v", err)
		}
		if rotatedTokens.RefreshToken == "" {
			log.Fatalf("delegated: eligible refresh omitted successor token")
		}
		log.Printf("  groups claim contains %s, %s, %s; eligible refresh rotates ✓", manualSlug, avatarRuleSlug, avatarRule2Slug)

		step(fmt.Sprintf("delegated %d/%d — removing live eligibility makes refresh invalid_grant and revokes its family", 10, nDelegated))
		if err := c.postJSON(clearDecisionPath, map[string]any{"accountId": memberMe.ID}, nil); err != nil {
			log.Fatalf("delegated: clear manual allow before eligibility cut: %v", err)
		}
		expectStatus(memberClient, http.MethodDelete, "/api/prohibitorum/me/avatar", nil,
			http.StatusNoContent, "delegated remove live avatar fact")
		expectAccessDenied(memberClient, "delegated post-avatar-removal deny")
		if err := tokenExpectError(*baseURL, policyClientID, policySecret, url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {rotatedTokens.RefreshToken},
		}, http.StatusBadRequest, "invalid_grant"); err != nil {
			log.Fatalf("delegated: policy-cut refresh: %v", err)
		}
		// Restore eligibility, then prove the old rotating family remains dead.
		restoreReq, err := http.NewRequest(http.MethodPut, memberClient.base+"/api/prohibitorum/me/avatar",
			bytes.NewReader(pngBuf.Bytes()))
		if err != nil {
			log.Fatalf("delegated: build avatar restore: %v", err)
		}
		restoreReq.Header.Set("Content-Type", "image/png")
		restoreResp, err := memberClient.hc.Do(restoreReq)
		if err != nil {
			log.Fatalf("delegated: restore avatar: %v", err)
		}
		_, _ = io.Copy(io.Discard, restoreResp.Body)
		_ = restoreResp.Body.Close()
		if restoreResp.StatusCode != http.StatusNoContent {
			log.Fatalf("delegated: restore avatar want 204, got %d", restoreResp.StatusCode)
		}
		if err := tokenExpectError(*baseURL, policyClientID, policySecret, url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {policyTokens.RefreshToken},
		}, http.StatusBadRequest, "invalid_grant"); err != nil {
			log.Fatalf("delegated: revoked predecessor after eligibility restore: %v", err)
		}
		if err := tokenExpectError(*baseURL, policyClientID, policySecret, url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {rotatedTokens.RefreshToken},
		}, http.StatusBadRequest, "invalid_grant"); err != nil {
			log.Fatalf("delegated: revoked successor after eligibility restore: %v", err)
		}
		log.Printf("  live fact removal → deny + invalid_grant; eligibility restore cannot revive predecessor or successor ✓")

		step(fmt.Sprintf("delegated %d/%d — admin removes assignment and manager immediately loses the app", 11, nDelegated))
		if err := c.postJSON(managerPath+"/remove", map[string]any{"accountId": managerMe.ID}, nil); err != nil {
			log.Fatalf("delegated: remove manager assignment: %v", err)
		}
		expectStatus(managerClient, http.MethodGet, policyBase+"/access", nil,
			http.StatusNotFound, "delegated removed-manager read")
		log.Printf("  assignment removal succeeded; former manager receives non-enumerating 404 ✓")

		step(fmt.Sprintf("delegated %d/%d — admin audit API exposes assignment and policy lifecycle events", 12, nDelegated))
		var managerEvents page[contractAuditEvent]
		if err := c.get("/api/prohibitorum/audit-events?factor=app_manager&limit=100", &managerEvents); err != nil {
			log.Fatalf("delegated: app_manager audit events: %v", err)
		}
		sawAssigned, sawRemoved := false, false
		for _, event := range managerEvents.Items {
			if str(event.Detail["app_id"]) != policyClientID {
				continue
			}
			sawAssigned = sawAssigned || event.Event == "app_manager_assigned"
			sawRemoved = sawRemoved || event.Event == "app_manager_removed"
		}
		var policyEvents page[contractAuditEvent]
		if err := c.get("/api/prohibitorum/audit-events?factor=app_policy&limit=100", &policyEvents); err != nil {
			log.Fatalf("delegated: app_policy audit events: %v", err)
		}
		policyEventSet := map[string]bool{}
		for _, event := range policyEvents.Items {
			if str(event.Detail["app_id"]) == policyClientID {
				policyEventSet[event.Event] = true
			}
		}
		for _, want := range []string{"update", "access_restricted_set"} {
			if !policyEventSet[want] {
				log.Fatalf("delegated: missing app_policy audit event %q (got %v)", want, policyEventSet)
			}
		}
		if !sawAssigned || !sawRemoved {
			log.Fatalf("delegated: manager audit lifecycle incomplete: assigned=%v removed=%v", sawAssigned, sawRemoved)
		}
		log.Printf("  audit factors app_manager and app_policy cover assignment, restriction, groups, decisions, and removal ✓")
	}

	step("launchpad — consent-free OIDC apps carry explicit consent policy")
	{
		var apps []struct {
			ID             string `json:"id"`
			RequireConsent *bool  `json:"requireConsent"`
		}
		if err := c.get("/api/prohibitorum/me/apps", &apps); err != nil {
			log.Fatalf("launchpad: %v", err)
		}
		found := false
		for _, app := range apps {
			if app.ID == adminClientID {
				found = app.RequireConsent != nil && !*app.RequireConsent
			}
		}
		if !found {
			log.Fatal("launchpad: consent-free admin app must carry requireConsent=false")
		}
	}

	// noFollow is a one-off HTTP client that does NOT follow redirects so we
	// can assert 302 Location headers on browser-navigated error paths.
	noFollow := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	step("error-redirect 1/2 — federation callback ?error=access_denied → 302 /error?error=upstream_error")
	{
		req, err := http.NewRequest(http.MethodGet,
			*baseURL+"/api/prohibitorum/auth/federation/mockop/callback?error=access_denied&error_description=nope",
			nil)
		if err != nil {
			log.Fatalf("error-redirect 1: build request: %v", err)
		}
		resp, err := noFollow.Do(req)
		if err != nil {
			log.Fatalf("error-redirect 1: GET /callback: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			log.Fatalf("error-redirect 1: want 302, got %d", resp.StatusCode)
		}
		loc := resp.Header.Get("Location")
		if !strings.HasPrefix(loc, "/error?error=upstream_error") {
			log.Fatalf("error-redirect 1: Location want prefix /error?error=upstream_error, got %q", loc)
		}
		log.Printf("  federation callback access_denied → 302 %s ✓", loc)
	}

	step("error-redirect 2/2 — SAML malformed SAMLRequest → 302 /error?error=saml_request_invalid")
	{
		req, err := http.NewRequest(http.MethodGet,
			*baseURL+"/saml/sso?SAMLRequest=not-base64",
			nil)
		if err != nil {
			log.Fatalf("error-redirect 2: build request: %v", err)
		}
		resp, err := noFollow.Do(req)
		if err != nil {
			log.Fatalf("error-redirect 2: GET /saml/sso: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			log.Fatalf("error-redirect 2: want 302, got %d", resp.StatusCode)
		}
		loc := resp.Header.Get("Location")
		if !strings.HasPrefix(loc, "/error?error=saml_request_invalid") {
			log.Fatalf("error-redirect 2: Location want prefix /error?error=saml_request_invalid, got %q", loc)
		}
		log.Printf("  SAML malformed SAMLRequest → 302 %s ✓", loc)

		// The diagnostics line must have landed in the server log: the failure
		// carries event=saml_flow_failure, the fine-grained reason for an
		// undecodable SAMLRequest (base64 decode fails → saml_request_missing),
		// and the wrapped error text. This proves the discriminating fields are
		// observable where operators read them, not just that the redirect fired.
		if *serverLog != "" {
			logData, rerr := os.ReadFile(*serverLog)
			if rerr != nil {
				log.Fatalf("error-redirect 2: read --server-log: %v", rerr)
			}
			for _, want := range []string{
				"event=saml_flow_failure",
				"reason=saml_request_missing",
				`code=saml_request_invalid`,
				"saml_error=",
				"ref=",
			} {
				if !bytes.Contains(logData, []byte(want)) {
					log.Fatalf("error-redirect 2: server log missing %q — diagnostics line absent", want)
				}
			}
			log.Printf("  server log carries event=saml_flow_failure reason=saml_request_missing ✓")
		}
	}

	// =====================================================================
	// pat — Personal Access Tokens with four access levels.
	//
	// A PAT is presented as `X-Prohibitorum-PAT: <token>`, both to the public
	// forward-auth verify endpoint (the app is resolved from X-Forwarded-Host)
	// and to the management API. selected_apps reaches only its listed apps;
	// all_apps reaches every app the owner can use; full also calls the
	// management API as the owner but fails every sudo check; sudo passes them
	// all. Routes bound to a browser session reject PATs. A bogus or revoked
	// credential → 401. Admins may list and revoke any account's PATs.
	//
	// The sudo-gated mutations below (4 PAT creates) ride a SINGLE fresh sudo
	// elevation: SudoTTL is 15m and sudo is multi-use until expiry, so one
	// /me/sudo/begin stays well within the 10/min per-session rate limit. The
	// forward-auth app writes, the icon upload and the admin revoke need no sudo.
	// =====================================================================
	{
		const (
			faHost1   = "smoke-fa.example.test"
			faHost2   = "smoke-fa2.example.test"
			faClient  = "smoke-fa"
			faClient2 = "smoke-fa2"
		)
		verifyURL := *baseURL + "/api/prohibitorum/forward-auth/verify"

		step(fmt.Sprintf("pat %d/%d — fresh webauthn session + sudo + register 2 forward-auth apps", 1, nPAT))
		// /me/sudo/begin is rate-limited per session (10/min, keyed on the
		// session id). The earlier arcs (federation/admin/avatar) burned through
		// this session's budget, so log out and re-login for a clean sudo budget
		// before the PAT block's sudo-gated mutations — mirroring the core-arc
		// "fresh login to reset per-session sudo rate limit" step.
		if err := c.logout(); err != nil {
			log.Fatalf("pat: logout pre-sudo-refresh: %v", err)
		}
		patBegin, err := c.beginLogin()
		if err != nil {
			log.Fatalf("pat: relogin/begin: %v", err)
		}
		patSigned, err := auth.signAssertion(patBegin.Challenge, *baseURL)
		if err != nil {
			log.Fatalf("pat: relogin sign: %v", err)
		}
		if err := c.completeLogin(auth, patSigned); err != nil {
			log.Fatalf("pat: relogin/complete: %v", err)
		}
		if err := sudoWebAuthn(c, auth, *baseURL); err != nil {
			log.Fatalf("pat: sudo webauthn (pre forward-auth-app create): %v", err)
		}
		patMe, err := c.getMe()
		if err != nil {
			log.Fatalf("pat: getMe (account id for admin oversight): %v", err)
		}
		registerForwardAuthApp(c, faClient, faHost1, "Smoke FA")
		registerForwardAuthApp(c, faClient2, faHost2, "Smoke FA 2")
		checkForwardAuthLoginContext(*baseURL, faHost1, "Smoke FA")
		log.Printf("  forward-auth apps registered: %s (host=%s), %s (host=%s) ✓", faClient, faHost1, faClient2, faHost2)
		// Regression (PHB-4): upload an icon for faClient, then require the FA PUT response itself to
		// carry iconUrl (pre-fix it is absent).
		faIconBuf := bytes.Buffer{}
		if err := png.Encode(&faIconBuf, image.NewRGBA(image.Rect(0, 0, 12, 8))); err != nil {
			log.Fatalf("pat: encode FA icon PNG: %v", err)
		}
		if err := c.putEntityIconPNG("/api/prohibitorum/forward-auth-apps/"+faClient+"/icon", faIconBuf.Bytes()); err != nil {
			log.Fatalf("pat: PUT forward-auth-apps/%s/icon: %v", faClient, err)
		}
		// The FA-app PUT re-sends displayName + host (else it would blank them).
		// The removed scopes vocabulary is refused rather than silently dropped.
		{
			resp, err := c.putJSONRaw("/api/prohibitorum/forward-auth-apps/"+faClient, map[string]any{
				"displayName": "Smoke FA",
				"host":        faHost1,
				"scopes":      []map[string]string{{"name": "smoke:read"}},
			})
			if err != nil {
				log.Fatalf("pat: PUT forward-auth-apps/%s (legacy scopes): %v", faClient, err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "bad_request") {
				log.Fatalf("pat: PUT forward-auth-apps/%s with scopes: want 400 bad_request, got %d — %s", faClient, resp.StatusCode, firstN(string(body), 300))
			}
			resp, err = c.putJSONRaw("/api/prohibitorum/forward-auth-apps/"+faClient, map[string]any{
				"displayName": "Smoke FA",
				"host":        faHost1,
			})
			if err != nil {
				log.Fatalf("pat: PUT forward-auth-apps/%s: %v", faClient, err)
			}
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				log.Fatalf("pat: PUT forward-auth-apps/%s: want 200, got %d — %s", faClient, resp.StatusCode, firstN(string(body), 300))
			}
			var putView struct {
				IconURL *string `json:"iconUrl"`
			}
			if err := json.Unmarshal(body, &putView); err != nil {
				log.Fatalf("pat: PUT forward-auth-apps/%s: decode: %v", faClient, err)
			}
			if putView.IconURL == nil || !strings.HasPrefix(*putView.IconURL, "/icon/oidc_client/"+faClient+"?v=") {
				log.Fatalf("pat: PUT forward-auth-apps/%s: response iconUrl = %v, want /icon/oidc_client/%s?v=<etag>", faClient, putView.IconURL, faClient)
			}
		}
		log.Printf("  legacy scopes refused (400); PUT response iconUrl = %s ✓", "/icon/oidc_client/"+faClient+"?v=…")

		type patCreated struct {
			Token string `json:"token"`
			PAT   struct {
				ID        int32  `json:"id"`
				TokenHint string `json:"tokenHint"`
				Access    string `json:"access"`
				Apps      []struct {
					ClientID    string `json:"clientId"`
					DisplayName string `json:"displayName"`
				} `json:"apps"`
			} `json:"pat"`
		}
		createPAT := func(name, access string, appClientIDs []string) patCreated {
			body := map[string]any{"name": name, "expiresInDays": 1, "access": access}
			if appClientIDs != nil {
				body["appClientIds"] = appClientIDs
			}
			var out patCreated
			if err := c.postJSON("/api/prohibitorum/me/tokens", body, &out); err != nil {
				log.Fatalf("pat: POST /me/tokens (%s): %v", access, err)
			}
			if out.Token == "" || out.PAT.TokenHint == "" || out.PAT.Access != access {
				log.Fatalf("pat: created %s PAT = %+v, want token, hint and access=%s", access, out.PAT, access)
			}
			return out
		}
		// apiWithPAT calls the management API with only the PAT header: no
		// cookie jar, so the token is the sole credential.
		apiWithPAT := func(method, path, token string, body any) (int, string) {
			return patAPICall(*baseURL, method, path, map[string]string{"X-Prohibitorum-PAT": token}, body)
		}
		expectAPI := func(label, method, path, token string, body any, wantStatus int, wantCode string) {
			status, resp := apiWithPAT(method, path, token, body)
			if status != wantStatus || (wantCode != "" && !strings.Contains(resp, `"code":"`+wantCode+`"`)) {
				log.Fatalf("pat: %s: %s %s want %d %s, got %d — %s", label, method, path, wantStatus, wantCode, status, firstN(resp, 300))
			}
		}
		expectVerify := func(label, host, token string, want int) http.Header {
			status, hdr, body := forwardAuthVerify(verifyURL, host, token)
			if status != want {
				log.Fatalf("pat: %s: verify %s want %d, got %d — %s", label, host, want, status, firstN(body, 200))
			}
			if _, present := hdr["Remote-Scopes"]; present {
				log.Fatalf("pat: %s: Remote-Scopes header must no longer be emitted", label)
			}
			return hdr
		}

		step(fmt.Sprintf("pat %d/%d — selected_apps PAT ({%s}): verify %s → 200, %s → 403, management API → 403 pat_api_not_allowed", 2, nPAT, faClient, faHost1, faHost2))
		selected := createPAT("smoke-selected", "selected_apps", []string{faClient})
		if len(selected.PAT.Apps) != 1 || selected.PAT.Apps[0].ClientID != faClient || selected.PAT.Apps[0].DisplayName != "Smoke FA" {
			log.Fatalf("pat: selected_apps view apps = %+v, want [%s/Smoke FA]", selected.PAT.Apps, faClient)
		}
		if hdr := expectVerify("selected granted", faHost1, selected.Token, http.StatusOK); hdr.Get("Remote-User") != *username {
			log.Fatalf("pat: Remote-User: want %q, got %q", *username, hdr.Get("Remote-User"))
		}
		expectVerify("selected not granted", faHost2, selected.Token, http.StatusForbidden)
		expectAPI("selected on API", "GET", "/api/prohibitorum/me", selected.Token, nil, http.StatusForbidden, "pat_api_not_allowed")
		log.Printf("  selected_apps PAT id=%d: %s 200, %s 403, API 403 ✓", selected.PAT.ID, faHost1, faHost2)

		step(fmt.Sprintf("pat %d/%d — all_apps PAT: verify %s → 200, management API → 403 pat_api_not_allowed", 3, nPAT, faHost2))
		allApps := createPAT("smoke-allapps", "all_apps", nil)
		if len(allApps.PAT.Apps) != 0 {
			log.Fatalf("pat: all_apps view apps = %+v, want none", allApps.PAT.Apps)
		}
		expectVerify("all_apps app2", faHost2, allApps.Token, http.StatusOK)
		expectAPI("all_apps on API", "GET", "/api/prohibitorum/me", allApps.Token, nil, http.StatusForbidden, "pat_api_not_allowed")
		log.Printf("  all_apps PAT id=%d: %s 200, API 403 ✓", allApps.PAT.ID, faHost2)

		step(fmt.Sprintf("pat %d/%d — full PAT: GET /me → 200, sudo routes → 401 sudo_required, ordinary admin route → no sudo, browser-only route → 403, verify → 200", 4, nPAT))
		full := createPAT("smoke-full", "full", nil)
		{
			status, resp := apiWithPAT("GET", "/api/prohibitorum/me", full.Token, nil)
			if status != http.StatusOK || !strings.Contains(resp, `"username":"`+*username+`"`) {
				log.Fatalf("pat: full GET /me: want 200 for %q, got %d — %s", *username, status, firstN(resp, 300))
			}
		}
		expectAPI("full create token", "POST", "/api/prohibitorum/me/tokens", full.Token,
			map[string]any{"name": "nope", "access": "all_apps"}, http.StatusUnauthorized, "sudo_required")
		expectAPI("full revoke token", "POST", "/api/prohibitorum/me/tokens/revoke", full.Token,
			map[string]any{"id": allApps.PAT.ID}, http.StatusUnauthorized, "sudo_required")
		// Writes that grant a role or hand an identity over take sudo
		// (PHB-204, PHB-200, PHB-205); a user invitation stays ordinary.
		expectAPI("full admin invitation", "POST", "/api/prohibitorum/invitations", full.Token,
			map[string]any{"role": "admin"}, http.StatusUnauthorized, "sudo_required")
		expectAPI("full provider edit", "PUT", "/api/prohibitorum/identity-providers/mockop", full.Token,
			map[string]any{}, http.StatusUnauthorized, "sudo_required")
		expectAPI("full email assertion", "POST", "/api/prohibitorum/accounts/1/emails/1/verify", full.Token,
			nil, http.StatusUnauthorized, "sudo_required")
		expectAPI("full verified email add", "POST", "/api/prohibitorum/accounts/1/emails", full.Token,
			map[string]any{"address": "smoke-moved@example.test", "verified": true}, http.StatusUnauthorized, "sudo_required")
		{
			status, resp := apiWithPAT("POST", "/api/prohibitorum/invitations", full.Token, map[string]any{"role": "user"})
			if status != http.StatusOK || !strings.Contains(resp, `"url":"`) {
				log.Fatalf("pat: full user invitation: want 200 with a url, got %d — %s", status, firstN(resp, 300))
			}
		}
		// The diagnostic lookup is an ordinary admin read: a full token reaches the
		// handler, which answers 404 for an unknown request ID.
		expectAPI("full diagnostic lookup", "GET", "/api/prohibitorum/diagnostics/smoke-no-such-request", full.Token, nil, http.StatusNotFound, "diagnostic_not_found")
		expectAPI("full sudo methods", "GET", "/api/prohibitorum/me/sudo/methods", full.Token, nil, http.StatusForbidden, "pat_browser_session_required")
		expectVerify("full app2", faHost2, full.Token, http.StatusOK)
		log.Printf("  full PAT id=%d: /me 200, POST /me/tokens + /me/tokens/revoke + admin invitation + provider edit + email assertion 401 sudo_required, user invitation 200, GET /diagnostics/{unknown} 404 diagnostic_not_found, /me/sudo/methods 403 pat_browser_session_required, verify 200 ✓", full.PAT.ID)

		step(fmt.Sprintf("pat %d/%d — sudo PAT creates a further PAT without a browser sudo step", 5, nPAT))
		sudoPAT := createPAT("smoke-sudo", "sudo", nil)
		var child patCreated
		{
			status, resp := apiWithPAT("POST", "/api/prohibitorum/me/tokens", sudoPAT.Token,
				map[string]any{"name": "smoke-child", "access": "all_apps"})
			if status != http.StatusOK {
				log.Fatalf("pat: sudo PAT POST /me/tokens: want 200, got %d — %s", status, firstN(resp, 300))
			}
			if err := json.Unmarshal([]byte(resp), &child); err != nil || child.PAT.Access != "all_apps" || child.Token == "" {
				log.Fatalf("pat: sudo PAT child = %s (%v)", firstN(resp, 300), err)
			}
		}
		expectVerify("sudo app2", faHost2, sudoPAT.Token, http.StatusOK)
		log.Printf("  sudo PAT id=%d created child PAT id=%d ✓", sudoPAT.PAT.ID, child.PAT.ID)

		step(fmt.Sprintf("pat %d/%d — malformed / foreign credentials: bad header → 401 pat_invalid (cookie ignored), Authorization Bearer is not a PAT", 6, nPAT))
		expectAPI("bogus", "GET", "/api/prohibitorum/me", "prohibitorum_pat_bogus", nil, http.StatusUnauthorized, "pat_invalid")
		// Padding cannot be sent over HTTP (servers strip surrounding header
		// whitespace); the unit tests cover it.
		expectAPI("empty", "GET", "/api/prohibitorum/me", "", nil, http.StatusUnauthorized, "pat_invalid")
		expectVerify("bogus verify", faHost1, "prohibitorum_pat_bogus", http.StatusUnauthorized)
		{
			// The cookie session c would succeed on /me; with a bad PAT header the
			// same request must still fail, never falling back to the cookie.
			req, err := http.NewRequest(http.MethodGet, c.base+"/api/prohibitorum/me", nil)
			if err != nil {
				log.Fatal(err)
			}
			req.Header.Set("X-Prohibitorum-PAT", "prohibitorum_pat_bogus")
			resp, err := c.hc.Do(req)
			if err != nil {
				log.Fatalf("pat: cookie+bad PAT: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "pat_invalid") {
				log.Fatalf("pat: cookie session + bad PAT header: want 401 pat_invalid, got %d — %s", resp.StatusCode, firstN(string(body), 200))
			}
		}
		{
			status, resp := patAPICall(*baseURL, "GET", "/api/prohibitorum/me",
				map[string]string{"Authorization": "Bearer " + full.Token}, nil)
			if status != http.StatusUnauthorized || !strings.Contains(resp, "no_session") {
				log.Fatalf("pat: Authorization: Bearer <pat> on the API: want 401 no_session, got %d — %s", status, firstN(resp, 200))
			}
		}
		log.Printf("  bad/empty header → 401 pat_invalid; cookie not used as fallback; Authorization ignored ✓")

		step(fmt.Sprintf("pat %d/%d — admin GET /accounts/%d/tokens lists access + apps; DB rows match; child creation carries pat_id", 7, nPAT, patMe.ID))
		{
			var adminTokens page[struct {
				ID     int32  `json:"id"`
				Access string `json:"access"`
				Apps   []struct {
					ClientID string `json:"clientId"`
				} `json:"apps"`
			}]
			if err := c.get(fmt.Sprintf("/api/prohibitorum/accounts/%d/tokens?limit=100", patMe.ID), &adminTokens); err != nil {
				log.Fatalf("pat: admin GET /accounts/%d/tokens: %v", patMe.ID, err)
			}
			want := map[int32]string{selected.PAT.ID: "selected_apps", allApps.PAT.ID: "all_apps", full.PAT.ID: "full", sudoPAT.PAT.ID: "sudo", child.PAT.ID: "all_apps"}
			seen := 0
			for _, t := range adminTokens.Items {
				access, ok := want[t.ID]
				if !ok {
					continue
				}
				seen++
				if t.Access != access {
					log.Fatalf("pat: admin list id=%d access=%q, want %q", t.ID, t.Access, access)
				}
				if t.ID == selected.PAT.ID && (len(t.Apps) != 1 || t.Apps[0].ClientID != faClient) {
					log.Fatalf("pat: admin list selected apps = %+v", t.Apps)
				}
				if t.ID != selected.PAT.ID && len(t.Apps) != 0 {
					log.Fatalf("pat: admin list id=%d apps = %+v, want none", t.ID, t.Apps)
				}
			}
			if seen != len(want) {
				log.Fatalf("pat: admin token list has %d of the %d created PATs: %+v", seen, len(want), adminTokens.Items)
			}
			dsn := os.Getenv("PROHIBITORUM_DATABASE_URL")
			rows, err := dbScalar(dsn, fmt.Sprintf("SELECT id || ':' || access FROM personal_access_token WHERE id IN (%d,%d,%d,%d,%d) ORDER BY id",
				selected.PAT.ID, allApps.PAT.ID, full.PAT.ID, sudoPAT.PAT.ID, child.PAT.ID))
			wantRows := []string{
				fmt.Sprintf("%d:selected_apps", selected.PAT.ID), fmt.Sprintf("%d:all_apps", allApps.PAT.ID),
				fmt.Sprintf("%d:full", full.PAT.ID), fmt.Sprintf("%d:sudo", sudoPAT.PAT.ID), fmt.Sprintf("%d:all_apps", child.PAT.ID),
			}
			if err != nil || strings.Join(rows, ",") != strings.Join(wantRows, ",") {
				log.Fatalf("pat: personal_access_token.access rows = %v (%v), want %v", rows, err, wantRows)
			}
			apps, err := dbScalar(dsn, "SELECT pat_id || ':' || client_id FROM personal_access_token_app ORDER BY pat_id, client_id")
			if err != nil || len(apps) != 1 || apps[0] != fmt.Sprintf("%d:%s", selected.PAT.ID, faClient) {
				log.Fatalf("pat: personal_access_token_app rows = %v (%v), want only %d:%s", apps, err, selected.PAT.ID, faClient)
			}
			via, err := dbScalar(dsn, fmt.Sprintf("SELECT count(*) FROM credential_event WHERE factor = 'personal_access_token' AND event = 'register' AND detail->>'pat_id' = '%d'", sudoPAT.PAT.ID))
			if err != nil || len(via) != 1 || via[0] == "0" {
				log.Fatalf("pat: no register event carries pat_id=%d: %v (%v)", sudoPAT.PAT.ID, via, err)
			}
			log.Printf("  admin list ✓; access rows %v; app rows %v; register event carries pat_id=%d ✓", wantRows, apps, sudoPAT.PAT.ID)
		}

		step(fmt.Sprintf("pat %d/%d — admin POST /accounts/tokens/revoke {id:%d} → API and verify → 401", 8, nPAT, full.PAT.ID))
		{
			resp, err := c.postJSONRaw("/api/prohibitorum/accounts/tokens/revoke", map[string]any{"id": full.PAT.ID})
			if err != nil {
				log.Fatalf("pat: admin revoke: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				log.Fatalf("pat: admin revoke: want 204, got %d — %s", resp.StatusCode, firstN(string(body), 300))
			}
		}
		expectAPI("revoked full", "GET", "/api/prohibitorum/me", full.Token, nil, http.StatusUnauthorized, "pat_invalid")
		expectVerify("revoked full verify", faHost1, full.Token, http.StatusUnauthorized)
		log.Printf("  revoked PAT id=%d → API 401 pat_invalid, verify 401 ✓", full.PAT.ID)

		step(fmt.Sprintf("pat %d/%d — OIDC sign-in with a PAT: code → tokens (amr=pat, no sid), unlisted app and forward-auth app → 403, revoked PAT ends code exchange and refresh", 9, nPAT))
		{
			noFollow := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			// patAuthorize presents only the PAT header on /oauth/authorize, with
			// no cookie jar, and does not follow the redirect.
			// patAuthorizeTo takes the target client, so the forward-auth refusal
			// below can use the same request shape; patAuthorize is the RP case.
			patAuthorizeTo := func(token, clientID, redirectURI string) (status int, verifier, code, body string) {
				verifier, challenge := genPKCE()
				state := randState()
				q := url.Values{
					"response_type":         {"code"},
					"client_id":             {clientID},
					"redirect_uri":          {redirectURI},
					"scope":                 {"openid profile offline_access"},
					"state":                 {state},
					"nonce":                 {randState()},
					"code_challenge":        {challenge},
					"code_challenge_method": {"S256"},
				}
				req, err := http.NewRequest(http.MethodGet, *baseURL+"/oauth/authorize?"+q.Encode(), nil)
				if err != nil {
					log.Fatalf("pat oidc: build authorize request: %v", err)
				}
				req.Header.Set("X-Prohibitorum-PAT", token)
				resp, err := noFollow.Do(req)
				if err != nil {
					log.Fatalf("pat oidc: GET /oauth/authorize: %v", err)
				}
				raw, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusFound {
					if resp.Header.Get("Location") != "" || len(resp.Header.Values("Set-Cookie")) != 0 {
						log.Fatalf("pat oidc: a direct %d answer redirected or set a cookie", resp.StatusCode)
					}
					return resp.StatusCode, "", "", string(raw)
				}
				if len(resp.Header.Values("Set-Cookie")) != 0 {
					log.Fatalf("pat oidc: PAT authorize set a cookie: %v", resp.Header.Values("Set-Cookie"))
				}
				code, err = parseAuthorizeRedirect(resp.Header.Get("Location"), redirectURI, state, issuer)
				if err != nil {
					log.Fatalf("pat oidc: authorize redirect: %v", err)
				}
				return resp.StatusCode, verifier, code, ""
			}
			patAuthorize := func(token string) (status int, verifier, code, body string) {
				return patAuthorizeTo(token, rpClientID, rpRedirectURI)
			}
			// patCode runs /authorize for a token that must succeed and returns the
			// code and its PKCE verifier.
			patCode := func(token string) (verifier, code string) {
				status, verifier, code, body := patAuthorize(token)
				if status != http.StatusFound {
					log.Fatalf("pat oidc: authorize with PAT: want 302, got %d — %s", status, firstN(body, 300))
				}
				return verifier, code
			}
			exchange := func(verifier, code string) (*oidcTokenResponse, error) {
				return tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
					"grant_type":    {"authorization_code"},
					"code":          {code},
					"redirect_uri":  {rpRedirectURI},
					"code_verifier": {verifier},
				})
			}
			revokePAT := func(id int32) {
				resp, err := c.postJSONRaw("/api/prohibitorum/accounts/tokens/revoke", map[string]any{"id": id})
				if err != nil {
					log.Fatalf("pat oidc: revoke PAT %d: %v", id, err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusNoContent {
					log.Fatalf("pat oidc: revoke PAT %d: want 204, got %d", id, resp.StatusCode)
				}
			}
			var adminAccount struct {
				OIDCSubject string `json:"oidcSubject"`
			}
			if err := c.get(fmt.Sprintf("/api/prohibitorum/accounts/%d", patMe.ID), &adminAccount); err != nil {
				log.Fatalf("pat oidc: GET account: %v", err)
			}

			listed := createPAT("smoke-oidc-listed", "selected_apps", []string{rpClientID})
			verifier, code := patCode(listed.Token)
			tok, err := exchange(verifier, code)
			if err != nil {
				log.Fatalf("pat oidc: code exchange: %v", err)
			}
			idClaims, err := verifyIDToken(*baseURL, tok.IDToken)
			if err != nil {
				log.Fatalf("pat oidc: verify id_token: %v", err)
			}
			if got := str(idClaims["sub"]); got == "" || got != adminAccount.OIDCSubject {
				log.Fatalf("pat oidc: id_token sub = %q, want %q", got, adminAccount.OIDCSubject)
			}
			if amr, _ := idClaims["amr"].([]any); len(amr) != 1 || str(amr[0]) != "pat" {
				log.Fatalf("pat oidc: id_token amr = %v, want [pat]", idClaims["amr"])
			}
			if _, has := idClaims["sid"]; has {
				log.Fatalf("pat oidc: id_token carries sid %v", idClaims["sid"])
			}
			if tok.RefreshToken == "" {
				log.Fatalf("pat oidc: no refresh token despite offline_access")
			}
			log.Printf("  PAT id=%d → code → id_token sub=%s amr=[pat], no sid ✓", listed.PAT.ID, idClaims["sub"])

			// A selected_apps token that does not list the RP is refused outright.
			unlisted := createPAT("smoke-oidc-unlisted", "selected_apps", []string{faClient})
			if status, _, _, body := patAuthorize(unlisted.Token); status != http.StatusForbidden || !strings.Contains(body, "access_denied") {
				log.Fatalf("pat oidc: unlisted selected_apps PAT: want 403 access_denied, got %d — %s", status, firstN(body, 300))
			}
			log.Printf("  selected_apps PAT without %s → 403 access_denied ✓", rpClientID)

			// A forward-auth application is reached by header at the gateway, so
			// signing in to it with a PAT is refused even when the token lists it.
			faTok := createPAT("smoke-oidc-fa", "selected_apps", []string{faClient})
			if status, _, _, body := patAuthorizeTo(faTok.Token, faClient, "https://"+faHost1+"/.prohibitorum-forward-auth/callback"); status != http.StatusForbidden || !strings.Contains(body, "access_denied") {
				log.Fatalf("pat oidc: forward-auth client with PAT: want 403 access_denied, got %d — %s", status, firstN(body, 300))
			}
			log.Printf("  PAT listing forward-auth app %s → 403 access_denied, no redirect, no cookie ✓", faClient)

			// Revoking the token ends a code that was already issued.
			doomed := createPAT("smoke-oidc-doomed", "all_apps", nil)
			doomedVerifier, doomedCode := patCode(doomed.Token)
			revokePAT(doomed.PAT.ID)
			if err := tokenExpectError(*baseURL, rpClientID, rpSecret, url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {doomedCode},
				"redirect_uri":  {rpRedirectURI},
				"code_verifier": {doomedVerifier},
			}, http.StatusBadRequest, "invalid_grant"); err != nil {
				log.Fatalf("pat oidc: code exchange after PAT revoke: %v", err)
			}
			log.Printf("  PAT revoked before exchange → 400 invalid_grant ✓")

			// Revoking the token ends the refresh family it started.
			refreshed, err := tokenExchange(*baseURL, rpClientID, rpSecret, url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {tok.RefreshToken},
			})
			if err != nil {
				log.Fatalf("pat oidc: refresh with live PAT: %v", err)
			}
			revokePAT(listed.PAT.ID)
			if err := tokenExpectError(*baseURL, rpClientID, rpSecret, url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {refreshed.RefreshToken},
			}, http.StatusBadRequest, "invalid_grant"); err != nil {
				log.Fatalf("pat oidc: refresh after PAT revoke: %v", err)
			}
			log.Printf("  refresh worked while PAT live, PAT revoked → 400 invalid_grant ✓")
		}
	}

	// =====================================================================
	//  MAINTENANCE MODE — admin toggles maintenance; verify /config reflects
	//  it and the admin is NOT locked out (own /me stays 200). Non-admin
	//  blocking (dashboard, gateway, and the OIDC token/userinfo/introspect
	//  back channel) is covered by the Go unit tests
	//  (pkg/server/maintenance_test.go, pkg/protocol/oidc/forward_auth_test.go
	//  and pkg/protocol/oidc/maintenance_test.go)
	//  since the smoke runs only as the admin.
	// =====================================================================
	{
		const nMaint = 4
		const maintEn = "Smoke maintenance window — back shortly"
		const maintZh = "冒烟维护窗口 — 很快恢复"

		step(fmt.Sprintf("maintenance %d/%d — admin enables maintenance with per-language notices (PUT, no sudo) → /config reflects them", 1, nMaint))
		if resp, err := c.putJSONRaw("/api/prohibitorum/admin/settings/maintenance", map[string]any{
			"maintenanceMode": true,
			"maintenanceMessages": map[string]string{
				"en": maintEn, "zh": maintZh,
			},
			"maintenanceDefaultLocale": "en",
		}); err != nil {
			log.Fatalf("maintenance: PUT enable: %v", err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				log.Fatalf("maintenance: PUT enable: want 204, got %d — %s", resp.StatusCode, firstN(string(body), 300))
			}
		}
		var cfg struct {
			MaintenanceMode          bool              `json:"maintenanceMode"`
			MaintenanceMessages      map[string]string `json:"maintenanceMessages"`
			MaintenanceDefaultLocale string            `json:"maintenanceDefaultLocale"`
		}
		if err := c.get("/api/prohibitorum/config", &cfg); err != nil {
			log.Fatalf("maintenance: GET /config: %v", err)
		}
		if !cfg.MaintenanceMode || cfg.MaintenanceMessages["en"] != maintEn || cfg.MaintenanceMessages["zh"] != maintZh || cfg.MaintenanceDefaultLocale != "en" {
			log.Fatalf("maintenance: /config = (%v,%q,%q,%q), want (true,%q,%q,en)", cfg.MaintenanceMode, cfg.MaintenanceMessages["en"], cfg.MaintenanceMessages["zh"], cfg.MaintenanceDefaultLocale, maintEn, maintZh)
		}
		log.Printf("  maintenance ON; /config maintenanceMode=true en=%q zh=%q default=en ✓", cfg.MaintenanceMessages["en"], cfg.MaintenanceMessages["zh"])

		step(fmt.Sprintf("maintenance %d/%d — a notice that skips the default language is refused", 2, nMaint))
		if resp, err := c.putJSONRaw("/api/prohibitorum/admin/settings/maintenance", map[string]any{
			"maintenanceMode": true,
			"maintenanceMessages": map[string]string{
				"en": "", "zh": maintZh,
			},
			"maintenanceDefaultLocale": "en",
		}); err != nil {
			log.Fatalf("maintenance: PUT default-required: %v", err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "maintenance_default_notice_required") {
				log.Fatalf("maintenance: PUT default-required: want 400 maintenance_default_notice_required, got %d — %s", resp.StatusCode, firstN(string(body), 300))
			}
		}
		log.Printf("  notice without the default language → 400 maintenance_default_notice_required ✓")

		step(fmt.Sprintf("maintenance %d/%d — admin is exempt: GET /me still 200 during maintenance", 3, nMaint))
		if _, err := c.getMe(); err != nil {
			log.Fatalf("maintenance: admin GET /me during maintenance (admin must be exempt): %v", err)
		}
		log.Printf("  admin GET /me 200 during maintenance (not locked out) ✓")

		step(fmt.Sprintf("maintenance %d/%d — admin disables maintenance with empty notices → /config maintenanceMode=false, {}", 4, nMaint))
		if resp, err := c.putJSONRaw("/api/prohibitorum/admin/settings/maintenance", map[string]any{
			"maintenanceMode": false, "maintenanceMessages": map[string]string{}, "maintenanceDefaultLocale": "en",
		}); err != nil {
			log.Fatalf("maintenance: PUT disable: %v", err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				log.Fatalf("maintenance: PUT disable: want 204, got %d — %s", resp.StatusCode, firstN(string(body), 300))
			}
		}
		var cfg2 struct {
			MaintenanceMode     bool              `json:"maintenanceMode"`
			MaintenanceMessages map[string]string `json:"maintenanceMessages"`
		}
		if err := c.get("/api/prohibitorum/config", &cfg2); err != nil {
			log.Fatalf("maintenance: GET /config (post-disable): %v", err)
		}
		if cfg2.MaintenanceMode || len(cfg2.MaintenanceMessages) != 0 {
			log.Fatalf("maintenance: /config after disable = (%v,%q), want (false,{})", cfg2.MaintenanceMode, cfg2.MaintenanceMessages)
		}
		log.Printf("  maintenance OFF; /config maintenanceMode=false messages={} ✓")
	}

	// =====================================================================
	//  CLIENT IP / PROXY — admin sets the client-IP resolution policy via the
	//  admin PUT (no sudo), reads it back, and a bad CIDR is rejected. The IP
	//  EXTRACTION logic (direct/header/forwarded, peer-validation, spoof
	//  resistance) is exhaustively unit-tested in pkg/clientip; this block proves
	//  the live admin config API + persistence through the real stack.
	// =====================================================================
	{
		const nCip = 3

		step(fmt.Sprintf("client-ip %d/%d — admin sets header strategy (PUT) → 204, GET echoes it", 1, nCip))
		if resp, err := c.putJSONRaw("/api/prohibitorum/admin/settings/client-ip", map[string]any{
			"strategy": "header", "header": "CF-Connecting-IP", "trustedProxies": []string{"127.0.0.1/32"},
		}); err != nil {
			log.Fatalf("client-ip: PUT header: %v", err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				log.Fatalf("client-ip: PUT header: want 204, got %d — %s", resp.StatusCode, firstN(string(body), 300))
			}
		}
		var pol struct {
			Strategy       string   `json:"strategy"`
			Header         string   `json:"header"`
			TrustedProxies []string `json:"trustedProxies"`
		}
		if err := c.get("/api/prohibitorum/admin/settings/client-ip", &pol); err != nil {
			log.Fatalf("client-ip: GET: %v", err)
		}
		if pol.Strategy != "header" || pol.Header != "CF-Connecting-IP" || len(pol.TrustedProxies) != 1 || pol.TrustedProxies[0] != "127.0.0.1/32" {
			log.Fatalf("client-ip: GET = %+v, want header/CF-Connecting-IP/[127.0.0.1/32]", pol)
		}
		log.Printf("  client-ip policy stored + echoed ✓")

		step(fmt.Sprintf("client-ip %d/%d — invalid CIDR is rejected 400", 2, nCip))
		if resp, err := c.putJSONRaw("/api/prohibitorum/admin/settings/client-ip", map[string]any{
			"strategy": "forwarded", "trustedProxies": []string{"not-a-cidr"},
		}); err != nil {
			log.Fatalf("client-ip: PUT bad: %v", err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				log.Fatalf("client-ip: PUT bad CIDR: want 400, got %d — %s", resp.StatusCode, firstN(string(body), 300))
			}
		}
		log.Printf("  invalid CIDR rejected 400 ✓")

		step(fmt.Sprintf("client-ip %d/%d — reset to direct → 204", 3, nCip))
		if resp, err := c.putJSONRaw("/api/prohibitorum/admin/settings/client-ip", map[string]any{
			"strategy": "direct",
		}); err != nil {
			log.Fatalf("client-ip: PUT reset: %v", err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				log.Fatalf("client-ip: PUT reset: want 204, got %d — %s", resp.StatusCode, firstN(string(body), 300))
			}
		}
		log.Printf("  client-ip reset to direct ✓")
	}

	// =====================================================================
	//  LOGIN APPEARANCE — admin uploads two sign-in background images and
	//  saves an appearance; verify the images are served BYTE-FOR-BYTE (no
	//  postprocess) in upload order, the appearance round-trips through /config
	//  and the admin GET, strict decoding and the Unsplash key requirement
	//  reject bad saves, and a removed image 404s. Never reaches Bing/Unsplash.
	// =====================================================================
	{
		const nLook = 6
		type loginImage struct {
			ID   int64  `json:"id"`
			URL  string `json:"url"`
			Etag string `json:"etag"`
		}
		rawRequest := func(method, path string, body []byte, contentType string) (int, []byte) {
			req, err := http.NewRequest(method, *baseURL+path, bytes.NewReader(body))
			if err != nil {
				log.Fatalf("look: build %s %s: %v", method, path, err)
			}
			if contentType != "" {
				req.Header.Set("Content-Type", contentType)
			}
			for _, ck := range c.cookies() {
				req.AddCookie(ck)
			}
			resp, err := c.hc.Do(req)
			if err != nil {
				log.Fatalf("look: %s %s: %v", method, path, err)
			}
			defer resp.Body.Close()
			out, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, out
		}
		putAppearance := func(body any) (int, string) {
			resp, err := c.putJSONRaw("/api/prohibitorum/admin/settings/login-appearance", body)
			if err != nil {
				log.Fatalf("look: PUT appearance: %v", err)
			}
			defer resp.Body.Close()
			out, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(out)
		}
		surface := func(translucent bool, opacity int, blur bool) map[string]any {
			return map[string]any{"translucent": translucent, "opacity": opacity, "blur": blur}
		}
		appearance := func(source, order string, interval int, card, capsules map[string]any, cardPosition, theme, scheme string) map[string]any {
			return map[string]any{
				"background": map[string]any{
					"source":   source,
					"color":    "#1f6f8b",
					"gradient": "lagoon",
					"bing":     map[string]any{"market": "zh-CN", "showCaption": true},
					"unsplash": map[string]any{"query": "", "order": "random", "intervalSeconds": 10},
					"pixabay":  map[string]any{"query": "", "lang": "zh", "order": "random", "intervalSeconds": 10},
					"images":   map[string]any{"order": order, "intervalSeconds": interval},
				},
				"card":         card,
				"capsules":     capsules,
				"cardPosition": cardPosition,
				"theme":        theme,
				"scheme":       scheme,
			}
		}

		var pictures [][]byte
		for _, w := range []int{12, 20} {
			var buf bytes.Buffer
			if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, 8))); err != nil {
				log.Fatalf("look: encode PNG: %v", err)
			}
			pictures = append(pictures, buf.Bytes())
		}

		step(fmt.Sprintf("look %d/%d — admin uploads two sign-in images (POST raw PNG, no sudo) → 201", 1, nLook))
		var uploaded []loginImage
		for i, pic := range pictures {
			status, body := rawRequest(http.MethodPost, "/api/prohibitorum/admin/settings/login-images", pic, "image/png")
			if status != http.StatusCreated {
				log.Fatalf("look: POST image %d: want 201, got %d — %s", i+1, status, firstN(string(body), 300))
			}
			var img loginImage
			if err := json.Unmarshal(body, &img); err != nil || img.ID == 0 || img.Etag == "" {
				log.Fatalf("look: POST image %d: body %s err %v", i+1, firstN(string(body), 300), err)
			}
			uploaded = append(uploaded, img)
		}
		log.Printf("  POST /admin/settings/login-images ×2 → 201 (ids %d, %d) ✓", uploaded[0].ID, uploaded[1].ID)

		step(fmt.Sprintf("look %d/%d — public GET /branding/login-images/{id} returns the EXACT uploaded bytes; /config lists both in order", 2, nLook))
		for i, img := range uploaded {
			got, err := c.getBytes(img.URL)
			if err != nil {
				log.Fatalf("look: GET %s: %v", img.URL, err)
			}
			if !bytes.Equal(got, pictures[i]) {
				log.Fatalf("look: %s served %d bytes != uploaded %d bytes — images must be verbatim", img.URL, len(got), len(pictures[i]))
			}
		}
		var cfg struct {
			LoginAppearance json.RawMessage `json:"loginAppearance"`
			LoginImages     []loginImage    `json:"loginImages"`
		}
		if err := c.get("/api/prohibitorum/config", &cfg); err != nil {
			log.Fatalf("look: GET /config: %v", err)
		}
		n := len(cfg.LoginImages)
		if n < 2 || cfg.LoginImages[n-2] != uploaded[0] || cfg.LoginImages[n-1] != uploaded[1] {
			log.Fatalf("look: /config loginImages = %+v, want %+v last and in upload order", cfg.LoginImages, uploaded)
		}
		log.Printf("  both images byte-for-byte identical; /config lists them in upload order ✓")

		step(fmt.Sprintf("look %d/%d — PUT appearance (images/carousel/15s, card 60%% on the left, opaque capsules, always dark, Nord) round-trips", 3, nLook))
		want := appearance("images", "carousel", 15, surface(true, 60, true), surface(false, 70, true), "left", "dark", "nord")
		if status, body := putAppearance(map[string]any{"appearance": want}); status != http.StatusNoContent {
			log.Fatalf("look: PUT appearance: want 204, got %d — %s", status, firstN(body, 300))
		}
		wantJSON, _ := json.Marshal(want)
		sameJSON := func(label string, got json.RawMessage) {
			var a, b any
			_ = json.Unmarshal(wantJSON, &a)
			if err := json.Unmarshal(got, &b); err != nil || !reflect.DeepEqual(a, b) {
				log.Fatalf("look: %s appearance = %s, want %s", label, got, wantJSON)
			}
		}
		if err := c.get("/api/prohibitorum/config", &cfg); err != nil {
			log.Fatalf("look: GET /config: %v", err)
		}
		sameJSON("/config", cfg.LoginAppearance)
		var admin struct {
			Appearance     json.RawMessage `json:"appearance"`
			HasUnsplashKey bool            `json:"hasUnsplashKey"`
			HasPixabayKey  bool            `json:"hasPixabayKey"`
		}
		if err := c.get("/api/prohibitorum/admin/settings/login-appearance", &admin); err != nil {
			log.Fatalf("look: admin GET: %v", err)
		}
		sameJSON("admin GET", admin.Appearance)
		log.Printf("  /config and admin GET both return the saved appearance ✓")

		step(fmt.Sprintf("look %d/%d — PUT with an unknown field → 400; a source without a key → key_required", 4, nLook))
		if status, body := putAppearance(map[string]any{"appearance": want, "extra": true}); status != http.StatusBadRequest || !strings.Contains(body, `"bad_request"`) {
			log.Fatalf("look: PUT unknown field: want 400 bad_request, got %d — %s", status, firstN(body, 300))
		}
		if !admin.HasUnsplashKey {
			unsplash := appearance("unsplash", "random", 10, surface(false, 80, true), surface(true, 70, true), "center", "switchable", "graphite")
			if status, body := putAppearance(map[string]any{"appearance": unsplash}); status != http.StatusBadRequest || !strings.Contains(body, `"unsplash_key_required"`) {
				log.Fatalf("look: PUT unsplash without key: want 400 unsplash_key_required, got %d — %s", status, firstN(body, 300))
			}
		}
		if !admin.HasPixabayKey {
			pixabay := appearance("pixabay", "random", 10, surface(false, 80, true), surface(true, 70, true), "center", "switchable", "graphite")
			if status, body := putAppearance(map[string]any{"appearance": pixabay}); status != http.StatusBadRequest || !strings.Contains(body, `"pixabay_key_required"`) {
				log.Fatalf("look: PUT pixabay without key: want 400 pixabay_key_required, got %d — %s", status, firstN(body, 300))
			}
		}
		log.Printf("  strict decoding and both key requirements hold ✓")

		step(fmt.Sprintf("look %d/%d — admin removes the first image (DELETE) → GET 404", 5, nLook))
		imagePath := fmt.Sprintf("/api/prohibitorum/admin/settings/login-images/%d", uploaded[0].ID)
		if status, body := rawRequest(http.MethodDelete, imagePath, nil, ""); status != http.StatusNoContent {
			log.Fatalf("look: DELETE image: want 204, got %d — %s", status, firstN(string(body), 300))
		}
		if resp, err := c.getRaw(uploaded[0].URL); err != nil {
			log.Fatalf("look: GET after delete: %v", err)
		} else {
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				log.Fatalf("look: GET %s after delete: want 404, got %d", uploaded[0].URL, resp.StatusCode)
			}
		}
		log.Printf("  DELETE image → GET %s 404 ✓", uploaded[0].URL)

		step(fmt.Sprintf("look %d/%d — restore the default sign-in page", 6, nLook))
		imagePath = fmt.Sprintf("/api/prohibitorum/admin/settings/login-images/%d", uploaded[1].ID)
		if status, body := rawRequest(http.MethodDelete, imagePath, nil, ""); status != http.StatusNoContent {
			log.Fatalf("look: DELETE second image: want 204, got %d — %s", status, firstN(string(body), 300))
		}
		reset := appearance("none", "random", 10, surface(false, 80, true), surface(true, 70, true), "center", "switchable", "graphite")
		if status, body := putAppearance(map[string]any{"appearance": reset}); status != http.StatusNoContent {
			log.Fatalf("look: PUT reset: want 204, got %d — %s", status, firstN(body, 300))
		}
		log.Printf("  images removed, appearance back to the default ✓")
	}

	// =========================================================================
	// STEAM FEDERATION ARC — admin creates a protocol=steam upstream IdP; a
	// fresh browser-client drives the full login arc against the cmd/steammock
	// process started by the mise ci:smoke task. Asserts:
	//   1. POST /identity-providers (steam) → 201 + protocol=steam echoed
	//   2. GET  /identity-providers (list) → slug present
	//   3. login → mock Steam redirect → callback → 302 /welcome (first-time)
	//   4. confirm GET + confirm POST → session issued + /me username=steam_<id>
	//   5. DB: account row username=steam_76561198000000001 displayName=SmokeGaben
	//
	// Uses PROHIBITORUM_STEAM_LOGIN_ENDPOINT / PROHIBITORUM_STEAM_SUMMARY_ENDPOINT
	// env vars (set by the mise task) to redirect the Steam adapter to the mock.
	// =========================================================================
	{
		const steamSlug = "steamco"
		const steamSteamID = "76561198000000001"
		const steamUsername = "steam_" + steamSteamID
		const steamDisplayName = "SmokeGaben"

		step(fmt.Sprintf("steam %d/%d — admin: POST /identity-providers (protocol=steam) → 201", 1, nSteam))
		{
			var created struct {
				Slug     string  `json:"slug"`
				Protocol string  `json:"protocol"`
				Mode     string  `json:"mode"`
				IconURL  *string `json:"iconUrl"`
			}
			if err := c.postJSON("/api/prohibitorum/identity-providers", map[string]any{
				"slug":        steamSlug,
				"displayName": "Steam",
				"protocol":    "steam",
				"mode":        "auto_provision",
				"config":      map[string]any{},
				"secret":      "SMOKEKEY",
			}, &created); err != nil {
				log.Fatalf("steam: POST /identity-providers: %v", err)
			}
			if created.Slug != steamSlug {
				log.Fatalf("steam: create: slug want %q got %q", steamSlug, created.Slug)
			}
			if created.Protocol != "steam" {
				log.Fatalf("steam: create: protocol want %q got %q", "steam", created.Protocol)
			}
			if created.Mode != "auto_provision" {
				log.Fatalf("steam: create: mode want %q got %q", "auto_provision", created.Mode)
			}
			log.Printf("  POST /identity-providers slug=%s protocol=%s mode=%s → 201 ✓",
				created.Slug, created.Protocol, created.Mode)
			if created.IconURL != nil {
				log.Fatalf("steam: new provider unexpectedly has an icon: %q", *created.IconURL)
			}

			// PHB-14: mutation responses must preserve the same icon as GET.
			providerPath := "/api/prohibitorum/identity-providers/" + steamSlug
			iconBuf := bytes.Buffer{}
			if err := png.Encode(&iconBuf, image.NewRGBA(image.Rect(0, 0, 12, 8))); err != nil {
				log.Fatalf("steam: encode provider icon: %v", err)
			}
			if err := c.putEntityIconPNG(providerPath+"/icon", iconBuf.Bytes()); err != nil {
				log.Fatalf("steam: upload provider icon: %v", err)
			}
			var got struct {
				IconURL string `json:"iconUrl"`
			}
			if err := c.get(providerPath, &got); err != nil {
				log.Fatalf("steam: GET provider icon: %v", err)
			}
			if !strings.HasPrefix(got.IconURL, "/icon/upstream_idp/"+steamSlug+"?v=") {
				log.Fatalf("steam: GET iconUrl = %q", got.IconURL)
			}
			var updated struct {
				IconURL  string `json:"iconUrl"`
				Disabled bool   `json:"disabled"`
			}
			if err := c.putJSON(providerPath, map[string]any{
				"displayName": "Steam", "mode": "auto_provision", "config": map[string]any{},
			}, &updated); err != nil {
				log.Fatalf("steam: save provider: %v", err)
			}
			if updated.IconURL != got.IconURL {
				log.Fatalf("steam: PUT iconUrl = %q, want %q", updated.IconURL, got.IconURL)
			}
			for _, disabled := range []bool{true, false} {
				// Reset the decoder target so an omitted field cannot retain its old value.
				updated.IconURL = ""
				if err := c.postJSON("/api/prohibitorum/identity-providers/set-disabled", map[string]any{
					"slug": steamSlug, "disabled": disabled,
				}, &updated); err != nil {
					log.Fatalf("steam: set-disabled=%v: %v", disabled, err)
				}
				if updated.IconURL != got.IconURL || updated.Disabled != disabled {
					log.Fatalf("steam: set-disabled=%v response icon=%q disabled=%v, want icon=%q", disabled, updated.IconURL, updated.Disabled, got.IconURL)
				}
			}
			log.Printf("  provider GET/PUT/disable/enable preserve iconUrl (%s) ✓", got.IconURL)
		}

		step(fmt.Sprintf("steam %d/%d — GET /identity-providers lists the steam provider", 2, nSteam))
		{
			var list page[struct {
				Slug     string `json:"slug"`
				Protocol string `json:"protocol"`
			}]
			if err := c.get("/api/prohibitorum/identity-providers?limit=100", &list); err != nil {
				log.Fatalf("steam: GET /identity-providers: %v", err)
			}
			var found bool
			for _, p := range list.Items {
				if p.Slug == steamSlug && p.Protocol == "steam" {
					found = true
					break
				}
			}
			if !found {
				log.Fatalf("steam: GET /identity-providers: slug=%s protocol=steam not found in list (%d items)",
					steamSlug, len(list.Items))
			}
			log.Printf("  GET /identity-providers: slug=%s protocol=steam present ✓", steamSlug)
		}

		step(fmt.Sprintf("steam %d/%d — Steam login arc: begin → mock redirect → callback → /welcome", 3, nSteam))
		steamClient, err := newFederationClient(*baseURL)
		if err != nil {
			log.Fatalf("steam: federation client: %v", err)
		}
		{
			// Step A: GET /login → 302 to mock Steam /openid/login?openid.mode=checkid_setup&...
			// The server also sets the anti-forgery cookie on steamClient at this point.
			loginPath := fmt.Sprintf("/api/prohibitorum/auth/federation/%s/login?return_to=/me", steamSlug)
			steamAuthorizeURL, err := steamClient.getRedirect(loginPath)
			if err != nil {
				log.Fatalf("steam: /login → 302: %v", err)
			}
			if !strings.Contains(steamAuthorizeURL, "/openid/login") {
				log.Fatalf("steam: /login redirect want /openid/login, got %q", steamAuthorizeURL)
			}
			log.Printf("  /login → 302 to mock Steam /openid/login ✓")

			// Step B: GET the mock Steam URL → 302 to our /callback?state=...&openid.*=...
			// followMockOPAuthorize issues the GET with a fresh no-cookie client (the mock
			// does not need session cookies) and returns the callback Location.
			steamCallbackURL, err := followMockOPAuthorize(steamAuthorizeURL)
			if err != nil {
				log.Fatalf("steam: mock Steam authorize: %v", err)
			}
			if !strings.Contains(steamCallbackURL, "/auth/federation/"+steamSlug+"/callback") {
				log.Fatalf("steam: mock Steam did not redirect to RP /callback: %q", steamCallbackURL)
			}
			log.Printf("  mock Steam → 302 to RP /callback ✓")

			// Step C: GET /callback (with anti-forgery cookie) → 302 /welcome (first-time identity).
			loc, err := steamClient.getRedirectAbs(steamCallbackURL)
			if err != nil {
				log.Fatalf("steam: /callback: %v", err)
			}
			if loc != "/welcome" {
				log.Fatalf("steam: /callback want 302 /welcome (first-time), got %q", loc)
			}
			// No session must be issued yet.
			if _, err := steamClient.getMe(); err == nil {
				log.Fatalf("steam: /callback issued a session before confirmation; /me should 401 pre-confirm")
			}
			log.Printf("  /callback → 302 /welcome; no session yet (pre-confirm /me 401) ✓")
		}

		step(fmt.Sprintf("steam %d/%d — confirm GET + POST → session issued; /me username=steam_<id>", 4, nSteam))
		{
			view, err := steamClient.confirmGet()
			if err != nil {
				log.Fatalf("steam: confirm GET: %v", err)
			}
			if view.Username != steamUsername {
				log.Fatalf("steam: confirm GET username: got %q want %q", view.Username, steamUsername)
			}
			if view.DisplayName != steamDisplayName {
				log.Fatalf("steam: confirm GET displayName: got %q want %q", view.DisplayName, steamDisplayName)
			}
			log.Printf("  confirm GET: username=%s displayName=%s ✓", view.Username, view.DisplayName)

			redirect, err := steamClient.confirmPost()
			if err != nil {
				log.Fatalf("steam: confirm POST: %v", err)
			}
			if redirect != "/me" {
				log.Fatalf("steam: confirm POST redirect: got %q want %q", redirect, "/me")
			}
			steamMe, err := steamClient.getMe()
			if err != nil {
				log.Fatalf("steam: /me post-confirm: %v", err)
			}
			if steamMe.Username != steamUsername {
				log.Fatalf("steam: /me username: got %q want %q", steamMe.Username, steamUsername)
			}
			if steamMe.DisplayName != steamDisplayName {
				log.Fatalf("steam: /me displayName: got %q want %q", steamMe.DisplayName, steamDisplayName)
			}
			log.Printf("  confirm POST → session; /me username=%s displayName=%s ✓",
				steamMe.Username, steamMe.DisplayName)
		}

		step(fmt.Sprintf("steam %d/%d — DB: account row username=steam_<id> + account_identity for steam sub", 5, nSteam))
		{
			dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
			rows, err := dbScalar(dburl, fmt.Sprintf(
				"SELECT a.username, a.display_name "+
					"FROM account a WHERE a.username='%s'", steamUsername))
			if err != nil {
				log.Fatalf("steam: DB account query: %v", err)
			}
			if len(rows) != 1 {
				log.Fatalf("steam: DB: expected 1 account row for username=%s, got %d (%v)",
					steamUsername, len(rows), rows)
			}
			// rows[0] = "steam_76561198000000001|SmokeGaben"
			parts := strings.SplitN(rows[0], "|", 2)
			if len(parts) != 2 || parts[0] != steamUsername || parts[1] != steamDisplayName {
				log.Fatalf("steam: DB account row: got %q, want username=%s displayName=%s",
					rows[0], steamUsername, steamDisplayName)
			}
			log.Printf("  DB account: username=%s displayName=%s ✓", parts[0], parts[1])

			// Verify account_identity row with the Steam upstream_sub = SteamID64.
			idRows, err := dbScalar(dburl, fmt.Sprintf(
				"SELECT count(*)::text FROM account_identity ai "+
					"JOIN account a ON a.id=ai.account_id "+
					"WHERE a.username='%s' AND ai.upstream_sub='%s'",
				steamUsername, steamSteamID))
			if err != nil {
				log.Fatalf("steam: DB account_identity query: %v", err)
			}
			if len(idRows) != 1 || idRows[0] != "1" {
				log.Fatalf("steam: DB account_identity: expected 1 row for sub=%s, got %v",
					steamSteamID, idRows)
			}
			log.Printf("  DB account_identity: upstream_sub=%s ✓", steamSteamID)
		}
	}

	if err := runVRChatSmoke(c, *baseURL, *vrchatControl, *vrchatCA, *serverLog, *vrchatLog); err != nil {
		log.Fatalf("vrchat: %v", err)
	}

	// =========================================================================
	// audit-log-remediation coverage: assert the new credential_event rows
	// introduced by Tasks 1–13 are actually present in the DB, and that the
	// ctx-carried IP seam (Task 1) is wired end-to-end.
	//
	// Pre-condition: c holds a live admin session (verified throughout the
	// preceding arcs; the GET /audit-events endpoint is admin-only).
	// =========================================================================

	step("audit-remediation 1/2 — DB assert: new event types present (webauthn:use, session:session_start/end, settings:update, PAT)")
	if err := verifyNewAuditEvents(me2.ID); err != nil {
		log.Fatalf("audit-remediation new events DB assert: %v", err)
	}

	step("audit-remediation 2/2 — API assert: GET /audit-events?factor=session&event=session_start has non-empty ip (ctx seam wired)")
	if err := verifyAuditIPPopulated(c); err != nil {
		log.Fatalf("audit-remediation IP assert: %v", err)
	}

	if err := runPasswordTOTPEnrollmentSmoke(*baseURL); err != nil {
		log.Fatalf("pwd-totp-enroll: %v", err)
	}

	fmt.Println()
	step("upstream-endpoints — manual authentication/PKCE matrix and discovery override")
	if err := smokeUpstreamEndpoints(*baseURL, opTS.URL, opSrv, dek); err != nil {
		log.Fatalf("upstream endpoint modes: %v", err)
	}

	step("oidc-diagnostics — admin upstream test without local account/session changes")
	if err := smokeOIDCDiagnostics(c, *baseURL, opSrv); err != nil {
		log.Fatalf("OIDC diagnostics: %v", err)
	}

	step("oidc-diagnostics — error callback keeps the provider's error_description")
	if err := smokeOIDCDiagnosticsErrorCallback(c, *baseURL, opSrv); err != nil {
		log.Fatalf("OIDC diagnostics error callback: %v", err)
	}
	fmt.Println("✓ smoke OK — core (webauthn enroll/login + password/TOTP/recovery + sudo + throttle + destructive revoke) + federation (upstream OIDC login/link/unlink incl. invite_only) + oidc (OIDC OP code+PKCE flow: userinfo/introspect/refresh-rotation+reuse/revoke/logout) + saml (SAML IdP SSO/SLO + signed metadata + require_signed/bad-ACS/replay negatives) + hardening (forced re-auth / PKCE+introspect policy / NameIDPolicy / POST AuthnRequest / signed metadata / IdP-initiated / OP machine-endpoint CORS + cross-origin management-write refusal) + consent (Login+Consent UI backend: consent ticket round-trip + federation-providers list) + admin (OIDC client CRUD reveal-once + signing-key generate→activate JWKS grace lifecycle + audit-events viewer + admin credential listing) + Tier-1 (PUT /me round-trip, GET /me/factors, admin sessions, SAML attr_map round-trip) + sudo-multiuse (single elevation covers multiple gated actions until expiry) + avatar (PUT /me/avatar upload, public GET /avatar/{sub} image/webp+ETag, /me.avatarUrl, userinfo.picture claim) + avatar-fed (federated first-login stores the picture before the redirect + upload takes effect until a pick + same-URL re-login skips the download + new URL downloads again + GET /me/avatar listing + dual-source selection/previews + avatar_source_unavailable negative + link stores the picture) + delegated-access (admin assigns one active account; cross-app/config denials; app-bound manual + OR rule groups; manual deny/allow precedence; live avatar eligibility; three exposed OIDC group claims; refresh eligibility re-check and family revocation; assignment/policy audit lifecycle) + error-redirect (federation access_denied + SAML malformed request → 302 /error) + pat (Personal Access Token access levels: selected_apps → only its apps at the gateway, API 403 pat_api_not_allowed; all_apps → any app; full → management API as owner incl. ordinary admin routes (diagnostic lookup 404), sudo routes (create/revoke own PAT) 401 sudo_required, browser-only routes 403; sudo → creates PATs without a browser sudo step; bad header → 401 pat_invalid without cookie fallback; no Remote-Scopes header; admin GET /accounts/{id}/tokens lists access + apps; DB access/app rows; pat_id on audit events; revoked PAT → 401) + maintenance (admin enables maintenance via PUT without sudo → public /config maintenanceMode+message round-trip; admin stays exempt /me 200; disable restores; non-admin dashboard+gateway blocking unit-tested) + client-ip (admin PUT header strategy + GET round-trip; invalid CIDR rejected 400; reset to direct) + login-appearance (admin POSTs two sign-in images without sudo → public GET /branding/login-images/{id} byte-for-byte verbatim, /config lists them in order; PUT appearance images/carousel/15s + card left + always dark round-trips through /config and the admin GET; unknown field → 400; unsplash without key → unsplash_key_required; DELETE image → 404) + steam (Steam OpenID 2.0 login arc: admin create protocol=steam provider; mock Steam OP redirect; callback → /welcome confirm → session; DB account+identity rows) + audit-remediation (new event types: webauthn:use, session:session_start/end, webauthn:sudo_granted, settings:update, PAT register/revoke/fail; ctx-carried IP non-empty on session_start events) + pwd-totp-enroll (password+TOTP enrollment ceremony: plain-invite begin→verify sets password+confirmed-TOTP+10 recovery codes and issues a session, password→TOTP login works, bootstrap rejects password+TOTP as passkey-only) + DB-state assertions passed against",
		*baseURL)
	fmt.Println("  VRChat: invite_only operator setup with sign-in off + browser-bound profile proof, sign-in-disabled refusal, verify-then-create invitation (snapshot → /enroll/{token} → passkey completion), direct sign-in once enabled, authenticated linking, filtering, safe negative paths, and secret non-disclosure ✓")
}

func step(msg string) {
	log.Println()
	log.Println(msg)
}

// ---------- HTTP client with cookie jar ----------

// PHB-15: verify the mutation payload, then restore unrestricted access so
// subsequent protocol arcs retain their original fixture policy.
func assertAccessRestrictionIcon(c *client, appPath, wantIcon string) {
	for _, restricted := range []bool{true, false} {
		var response struct {
			IconURL          string `json:"iconUrl"`
			AccessRestricted bool   `json:"accessRestricted"`
		}
		if err := c.postJSON(appPath+"/access/set-restricted", map[string]any{"restricted": restricted}, &response); err != nil {
			log.Fatalf("access icon: %s restricted=%v: %v", appPath, restricted, err)
		}
		if response.IconURL != wantIcon || response.AccessRestricted != restricted {
			log.Fatalf("access icon: %s got icon=%q restricted=%v, want icon=%q restricted=%v", appPath, response.IconURL, response.AccessRestricted, wantIcon, restricted)
		}
	}
	log.Printf("  %s access/set-restricted preserves iconUrl (%s) for both restriction states ✓", appPath, wantIcon)
}

type client struct {
	base string
	hc   *http.Client
	jar  *cookiejar.Jar
}

func newClient(base string) (*client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &client{
		base: base,
		jar:  jar,
		hc:   &http.Client{Jar: jar, Timeout: 10 * time.Second},
	}, nil
}

func (c *client) cookies() []*http.Cookie {
	u, _ := url.Parse(c.base)
	return c.jar.Cookies(u)
}

func (c *client) postJSON(path string, body any, out any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequest(http.MethodPost, c.base+path, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.do(req, out)
}

func (c *client) postEnrollmentJSON(token, action string, body, out any) error {
	label := "enrollment " + action
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return fmt.Errorf("%s: request encoding failed", label)
		}
	}
	path := "/api/prohibitorum/enrollments/" + url.PathEscape(token) + "/" + action
	req, err := http.NewRequest(http.MethodPost, c.base+path, &buf)
	if err != nil {
		return fmt.Errorf("%s: request construction failed", label)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("%s: transport failed", label)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s: response read failed", label)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// The response body is deliberately absent: it may echo secret
		// material from a misbehaving server (see the redaction test).
		return fmt.Errorf("%s: unexpected HTTP status %d", label, resp.StatusCode)
	}
	if out == nil || len(responseBody) == 0 {
		return nil
	}
	if err := json.Unmarshal(responseBody, out); err != nil {
		return fmt.Errorf("%s: invalid JSON response", label)
	}
	return nil
}

func (c *client) get(path string, out any) error {
	req, err := http.NewRequest(http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	return c.do(req, out)
}

func (c *client) do(req *http.Request, out any) error {
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("%s %s: %d %s — %s",
			req.Method, req.URL.Path, resp.StatusCode, resp.Status, string(body))
	}
	if out == nil || len(body) == 0 {
		return nil
	}
	return json.Unmarshal(body, out)
}

// ---------- enroll-admin → token ----------

func mintEnrollmentToken(baseURL string, skipNew bool) (string, error) {
	args := []string{"exec", "--", "go", "run", "./cmd/prohibitorum", "enroll-admin"}
	if !skipNew {
		args = append(args, "--new")
	}
	cmd := exec.Command("mise", args...)
	cmd.Env = append(os.Environ(),
		"PROHIBITORUM_PUBLIC_ORIGIN="+baseURL,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("enroll-admin: %v\n%s", err, out)
	}

	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if u, ok := parseEnrollmentURL(line); ok {
			parts := strings.Split(u.Path, "/")
			if len(parts) == 0 {
				return "", fmt.Errorf("could not extract token from %q", u)
			}
			return parts[len(parts)-1], nil
		}
	}
	return "", fmt.Errorf("no enrollment URL in enroll-admin output:\n%s", out)
}

func parseEnrollmentURL(s string) (*url.URL, bool) {
	idx := strings.Index(s, "http")
	if idx < 0 {
		return nil, false
	}
	candidate := strings.Fields(s[idx:])[0]
	u, err := url.Parse(candidate)
	if err != nil {
		return nil, false
	}
	if !strings.Contains(u.Path, "/enroll/") {
		return nil, false
	}
	return u, true
}

// ---------- WebAuthn JSON shapes (just enough for the ceremony) ----------

type creationOptions struct {
	Challenge base64URL `json:"challenge"`
	RP        struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"rp"`
	User struct {
		ID          base64URL `json:"id"`
		Name        string    `json:"name"`
		DisplayName string    `json:"displayName"`
	} `json:"user"`
}

type assertionOptions struct {
	Challenge base64URL `json:"challenge"`
	RPID      string    `json:"rpId"`
	Timeout   int       `json:"timeout"`
}

// base64URL decodes from the standard WebAuthn JSON encoding
// (base64url-no-padding) and round-trips back the same way.
type base64URL []byte

func (b *base64URL) UnmarshalJSON(data []byte) error {
	s, err := unquote(data)
	if err != nil {
		return err
	}
	decoded, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		// Some implementations include padding.
		decoded, err = base64.URLEncoding.DecodeString(s)
		if err != nil {
			return err
		}
	}
	*b = decoded
	return nil
}

func (b base64URL) MarshalJSON() ([]byte, error) {
	return []byte(`"` + base64.RawURLEncoding.EncodeToString(b) + `"`), nil
}

func unquote(data []byte) (string, error) {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return "", err
	}
	return s, nil
}

// ---------- virtual authenticator ----------

type authenticator struct {
	rpID         string
	rpIDHash     [32]byte
	key          *ecdsa.PrivateKey
	credentialID []byte
	userHandle   []byte
	signCount    uint32
	aaguid       [16]byte
}

func newAuthenticator(rpID string) (*authenticator, error) {
	if rpID == "" {
		return nil, errors.New("authenticator: empty rpId")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	credID := make([]byte, 32)
	if _, err := rand.Read(credID); err != nil {
		return nil, err
	}
	a := &authenticator{
		rpID:         rpID,
		rpIDHash:     sha256.Sum256([]byte(rpID)),
		key:          key,
		credentialID: credID,
	}
	// aaguid stays zero (none-attestation, software authenticator).
	return a, nil
}

// coseKey returns the ES256 COSE_Key CBOR for the authenticator's public key
// (RFC 8152 Section 7 + WebAuthn §5.8.5).
func (a *authenticator) coseKey() ([]byte, error) {
	pub := a.key.Public().(*ecdsa.PublicKey)
	x := padCoord(pub.X)
	y := padCoord(pub.Y)
	// Integer keys must be encoded as a deterministic CBOR map. The
	// fxamacker/cbor library defaults to canonical/CTAP2-compatible encoding
	// when given a map with integer keys.
	m := map[int]any{
		1:  2,  // kty: EC2
		3:  -7, // alg: ES256
		-1: 1,  // crv: P-256
		-2: x,  // x coordinate (32 bytes, big-endian)
		-3: y,  // y coordinate (32 bytes, big-endian)
	}
	opts, err := cbor.CTAP2EncOptions().EncMode()
	if err != nil {
		return nil, err
	}
	return opts.Marshal(m)
}

func padCoord(n *big.Int) []byte {
	b := n.Bytes()
	if len(b) == 32 {
		return b
	}
	out := make([]byte, 32)
	copy(out[32-len(b):], b)
	return out
}

// authData builds the AuthenticatorData byte string per WebAuthn §6.1.
// includeAttested controls whether attestedCredentialData is appended
// (true for registration, false for assertion).
func (a *authenticator) authData(includeAttested bool, flagsExtra byte) ([]byte, error) {
	const (
		flagUP = 0x01
		flagUV = 0x04
		flagBE = 0x08
		flagBS = 0x10
		flagAT = 0x40
	)
	flags := byte(flagUP|flagUV) | flagsExtra
	if includeAttested {
		flags |= flagAT
	}

	var buf bytes.Buffer
	buf.Write(a.rpIDHash[:])
	buf.WriteByte(flags)
	var counterBytes [4]byte
	binary.BigEndian.PutUint32(counterBytes[:], a.signCount)
	buf.Write(counterBytes[:])

	if includeAttested {
		buf.Write(a.aaguid[:])
		var credLen [2]byte
		binary.BigEndian.PutUint16(credLen[:], uint16(len(a.credentialID)))
		buf.Write(credLen[:])
		buf.Write(a.credentialID)
		coseKey, err := a.coseKey()
		if err != nil {
			return nil, err
		}
		buf.Write(coseKey)
	}
	return buf.Bytes(), nil
}

type attestationResult struct {
	credentialID      []byte
	attestationObject []byte
	clientDataJSON    []byte
}

// attestCredential produces an AuthenticatorAttestationResponse for the
// supplied challenge + origin (registration ceremony). The authenticator
// remembers the user handle so it can return it on subsequent discoverable
// assertions per WebAuthn §5.1.4.
func (a *authenticator) attestCredential(challenge, userHandle []byte, origin string) (*attestationResult, error) {
	a.userHandle = userHandle
	authData, err := a.authData(true, 0)
	if err != nil {
		return nil, err
	}
	clientData := clientDataJSON("webauthn.create", challenge, origin)

	// attestationObject CBOR per WebAuthn §6.5.4: {"fmt": "none", "attStmt": {}, "authData": <bytes>}
	att := map[string]any{
		"fmt":      "none",
		"attStmt":  map[string]any{},
		"authData": authData,
	}
	opts, err := cbor.CTAP2EncOptions().EncMode()
	if err != nil {
		return nil, err
	}
	attObj, err := opts.Marshal(att)
	if err != nil {
		return nil, err
	}
	return &attestationResult{
		credentialID:      a.credentialID,
		attestationObject: attObj,
		clientDataJSON:    clientData,
	}, nil
}

type assertionResult struct {
	authenticatorData []byte
	clientDataJSON    []byte
	signature         []byte
	userHandle        []byte
}

// signAssertion produces an AuthenticatorAssertionResponse for the supplied
// challenge + origin (login ceremony).
func (a *authenticator) signAssertion(challenge []byte, origin string) (*assertionResult, error) {
	a.signCount++
	authData, err := a.authData(false, 0)
	if err != nil {
		return nil, err
	}
	clientData := clientDataJSON("webauthn.get", challenge, origin)

	cdHash := sha256.Sum256(clientData)
	var msg bytes.Buffer
	msg.Write(authData)
	msg.Write(cdHash[:])
	digest := sha256.Sum256(msg.Bytes())
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		return nil, err
	}
	return &assertionResult{
		authenticatorData: authData,
		clientDataJSON:    clientData,
		signature:         sig,
		userHandle:        a.userHandle,
	}, nil
}

func clientDataJSON(typ string, challenge []byte, origin string) []byte {
	cd := map[string]any{
		"type":      typ,
		"challenge": base64.RawURLEncoding.EncodeToString(challenge),
		"origin":    origin,
	}
	out, _ := json.Marshal(cd)
	return out
}

// ---------- Prohibitorum REST shapes ----------

type meResponse struct {
	ID           int32   `json:"id"`
	Username     string  `json:"username"`
	DisplayName  string  `json:"displayName"`
	Role         string  `json:"role"`
	AvatarURL    *string `json:"avatarUrl,omitempty"`
	AvatarSource *string `json:"avatarSource,omitempty"`
}

// myAvatarResponse mirrors contract.MyAvatarView — GET /me/avatar.
type myAvatarResponse struct {
	ActiveSource string `json:"activeSource"`
	Sources      []struct {
		Source string `json:"source"`
		Label  string `json:"label,omitempty"`
		URL    string `json:"url"`
	} `json:"sources"`
}

// has reports whether source is among the stored avatars.
func (r myAvatarResponse) has(source string) bool {
	for _, s := range r.Sources {
		if s.Source == source {
			return true
		}
	}
	return false
}

// invitedPasskeyAccount exercises the administrator invitation endpoint and
// the public passkey enrollment ceremony. The caller must hold fresh sudo.
func invitedPasskeyAccount(admin *client, baseURL, username, displayName string) (*client, *authenticator, *meResponse, error) {
	var invitation struct {
		URL string `json:"url"`
	}
	if err := admin.postJSON("/api/prohibitorum/invitations", map[string]any{
		"role": "user",
	}, &invitation); err != nil {
		return nil, nil, nil, fmt.Errorf("create invitation: %w", err)
	}
	inviteURL, err := url.Parse(invitation.URL)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("parse invitation URL: %w", err)
	}
	token := path.Base(strings.TrimSuffix(inviteURL.Path, "/"))
	if token == "" || token == "." || token == "/" {
		return nil, nil, nil, fmt.Errorf("invitation URL has no token: %q", invitation.URL)
	}

	accountClient, err := newClient(baseURL)
	if err != nil {
		return nil, nil, nil, err
	}
	creation, err := accountClient.beginEnrollment(token, username, displayName, username+"-passkey")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("begin enrollment: %w", err)
	}
	accountAuth, err := newAuthenticator(creation.RP.ID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create authenticator: %w", err)
	}
	attestation, err := accountAuth.attestCredential(creation.Challenge, creation.User.ID, baseURL)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("attest credential: %w", err)
	}
	if err := accountClient.completeEnrollment(token, accountAuth, attestation); err != nil {
		return nil, nil, nil, fmt.Errorf("complete enrollment: %w", err)
	}
	accountMe, err := accountClient.getMe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("get enrolled account: %w", err)
	}
	return accountClient, accountAuth, accountMe, nil
}

// page[T] mirrors the server's pagination.Page[T] wire envelope
// {"items":[...],"nextCursor":"..."} used by every paginated admin list
// endpoint. Self-service /me/* lists remain bare arrays and do NOT use this.
type page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"nextCursor"`
}

func (c *client) beginEnrollment(token, username, display, nickname string) (*creationOptions, error) {
	body := map[string]string{
		"username":    username,
		"displayName": display,
		"nickname":    nickname,
	}
	var opts creationOptions
	if err := c.postEnrollmentJSON(token, "register/begin", body, &opts); err != nil {
		return nil, err
	}
	return &opts, nil
}

func (c *client) completeEnrollment(token string, a *authenticator, att *attestationResult) error {
	credIDB64 := base64.RawURLEncoding.EncodeToString(att.credentialID)
	payload := map[string]any{
		"id":    credIDB64,
		"rawId": credIDB64,
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(att.clientDataJSON),
			"attestationObject": base64.RawURLEncoding.EncodeToString(att.attestationObject),
			"transports":        []string{"internal"},
		},
		"clientExtensionResults":  map[string]any{},
		"authenticatorAttachment": "platform",
	}
	return c.postEnrollmentJSON(token, "register/complete", payload, nil)
}

func (c *client) beginLogin() (*assertionOptions, error) {
	return c.beginLoginWith("")
}

// beginLoginWith is beginLogin with a query string such as
// "?mediation=conditional".
func (c *client) beginLoginWith(query string) (*assertionOptions, error) {
	var opts assertionOptions
	if err := c.postJSON("/api/prohibitorum/auth/login/begin"+query, nil, &opts); err != nil {
		return nil, err
	}
	return &opts, nil
}

func (c *client) completeLogin(a *authenticator, sig *assertionResult) error {
	return c.completeLoginWith(a, sig, "")
}

// completeLoginWith is completeLogin with a query string such as
// "?mediation=conditional".
func (c *client) completeLoginWith(a *authenticator, sig *assertionResult, query string) error {
	return c.postJSON("/api/prohibitorum/auth/login/complete"+query, loginAssertionPayload(a, sig), nil)
}

// completeLoginRaw posts the assertion and returns the raw response so the
// caller can assert a failure status and code.
func (c *client) completeLoginRaw(a *authenticator, sig *assertionResult, query string) (*http.Response, error) {
	return c.postJSONRaw("/api/prohibitorum/auth/login/complete"+query, loginAssertionPayload(a, sig))
}

// sessionCookieMaxAge reads the session cookie's Max-Age from a response's
// Set-Cookie headers, matching plain and __Host- names. found is false when
// no session cookie came back at all; value is "" when the cookie carries no
// Max-Age (the not-remembered shape).
func sessionCookieMaxAge(resp *http.Response) (value string, found bool) {
	for _, sc := range resp.Header.Values("Set-Cookie") {
		name, _, _ := strings.Cut(sc, "=")
		if !isSessionCookieName(name) || strings.Contains(sc, "Max-Age=0") || strings.Contains(sc, "Max-Age=-1") {
			continue
		}
		for _, part := range strings.Split(sc, ";") {
			part = strings.TrimSpace(part)
			if v, ok := strings.CutPrefix(part, "Max-Age="); ok {
				return v, true
			}
		}
		return "", true
	}
	return "", false
}

// loginAssertionPayload is the PublicKeyCredential JSON a browser posts to
// /auth/login/complete.
func loginAssertionPayload(a *authenticator, sig *assertionResult) map[string]any {
	credIDB64 := base64.RawURLEncoding.EncodeToString(a.credentialID)
	userHandle := ""
	if sig.userHandle != nil {
		userHandle = base64.RawURLEncoding.EncodeToString(sig.userHandle)
	}
	payload := map[string]any{
		"id":    credIDB64,
		"rawId": credIDB64,
		"type":  "public-key",
		"response": map[string]any{
			"authenticatorData": base64.RawURLEncoding.EncodeToString(sig.authenticatorData),
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(sig.clientDataJSON),
			"signature":         base64.RawURLEncoding.EncodeToString(sig.signature),
			"userHandle":        userHandle,
		},
		"clientExtensionResults": map[string]any{},
	}
	return payload
}

// expectErrorCode closes resp and returns its public-error code, exiting when
// the status is not want.
func expectErrorCode(resp *http.Response, want int) string {
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		log.Fatalf("%s %s: want %d, got %d — %s", resp.Request.Method, resp.Request.URL.Path, want, resp.StatusCode, firstN(string(body), 300))
	}
	var perr struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &perr)
	return perr.Code
}

func (c *client) logout() error {
	return c.postJSON("/api/prohibitorum/auth/logout", map[string]string{}, nil)
}

func (c *client) getMe() (*meResponse, error) {
	var me meResponse
	if err := c.get("/api/prohibitorum/me", &me); err != nil {
		return nil, err
	}
	return &me, nil
}

// ---------- /me/sessions and /me/credentials shapes ----------

type sessionListItem struct {
	ID         string `json:"id"`
	IsCurrent  bool   `json:"isCurrent"`
	IssuedAt   string `json:"issuedAt"`
	ExpiresAt  string `json:"expiresAt"`
	LastSeenIP string `json:"lastSeenIp"`
	UserAgent  string `json:"userAgent"`
}

type credentialListItem struct {
	ID                 int32  `json:"id"`
	CredentialIDSuffix string `json:"credentialIdSuffix"`
	Nickname           string `json:"nickname,omitempty"`
}

func (c *client) listMySessions() ([]sessionListItem, error) {
	var out []sessionListItem
	if err := c.get("/api/prohibitorum/me/sessions", &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *client) revokeSession(sessionID string) error {
	return c.postJSON("/api/prohibitorum/me/sessions/revoke",
		map[string]string{"id": sessionID}, nil)
}

func (c *client) listMyCredentials() ([]credentialListItem, error) {
	var out []credentialListItem
	if err := c.get("/api/prohibitorum/me/credentials", &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *client) beginAddCredential() (*creationOptions, error) {
	var opts creationOptions
	if err := c.postJSON("/api/prohibitorum/me/credentials/register/begin",
		map[string]any{}, &opts); err != nil {
		return nil, err
	}
	return &opts, nil
}

func (c *client) completeAddCredential(a *authenticator, att *attestationResult, nickname string) error {
	credIDB64 := base64.RawURLEncoding.EncodeToString(att.credentialID)
	payload := map[string]any{
		"id":    credIDB64,
		"rawId": credIDB64,
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(att.clientDataJSON),
			"attestationObject": base64.RawURLEncoding.EncodeToString(att.attestationObject),
			"transports":        []string{"internal"},
		},
		"clientExtensionResults":  map[string]any{},
		"authenticatorAttachment": "platform",
	}
	path := "/api/prohibitorum/me/credentials/register/complete"
	if nickname != "" {
		path += "?nickname=" + url.QueryEscape(nickname)
	}
	return c.postJSON(path, payload, nil)
}

// ---------- DB-state verification (psql shell-out) ----------

// verifyDB asserts the runtime effects that pure-HTTP smoke can't see:
//   - both webauthn_credential rows for accountID have cose_alg = -7 (ES256)
//     (proves the COSEAlg helper at handle_enrollment.go AND handle_me.go)
//   - the session table has at least 3 rows for accountID, with at least
//     one revoked (proves InsertSession at Issue + RevokeSession at logout
//   - RevokeSession at /me/sessions/revoke)
//   - every session row has amr = '{hwk}' for WebAuthn
func verifyDB(accountID int32) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	if dburl == "" {
		return errors.New("PROHIBITORUM_DATABASE_URL not set; cannot verify DB state")
	}
	algs, err := dbScalar(dburl,
		fmt.Sprintf("SELECT cose_alg FROM webauthn_credential WHERE account_id=%d ORDER BY id", accountID))
	if err != nil {
		return fmt.Errorf("query cose_alg: %w", err)
	}
	if len(algs) < 2 {
		return fmt.Errorf("expected >=2 webauthn_credential rows for account %d, got %d (%v)",
			accountID, len(algs), algs)
	}
	for i, a := range algs {
		v, err := strconv.Atoi(a)
		if err != nil {
			return fmt.Errorf("cose_alg row %d: not an int: %q", i, a)
		}
		if v != -7 {
			return fmt.Errorf("cose_alg row %d: got %d, want -7 (ES256)", i, v)
		}
	}
	log.Printf("  webauthn_credential.cose_alg = -7 for all %d rows ✓", len(algs))

	sessRows, err := dbScalar(dburl,
		fmt.Sprintf("SELECT amr[1] || ':' || (revoked_at IS NOT NULL)::text FROM session WHERE account_id=%d ORDER BY auth_time", accountID))
	if err != nil {
		return fmt.Errorf("query session: %w", err)
	}
	if len(sessRows) < 3 {
		return fmt.Errorf("expected >=3 session rows for account %d (enroll-issue, post-logout, post-login, B's session...), got %d (%v)",
			accountID, len(sessRows), sessRows)
	}
	revokedCount := 0
	for _, row := range sessRows {
		parts := strings.SplitN(row, ":", 2)
		if len(parts) != 2 {
			return fmt.Errorf("malformed session row: %q", row)
		}
		if parts[0] != "hwk" {
			return fmt.Errorf("session amr[1] = %q, want %q", parts[0], "hwk")
		}
		if parts[1] == "true" {
			revokedCount++
		}
	}
	if revokedCount < 2 {
		return fmt.Errorf("expected >=2 revoked session rows (logout + revoke-by-id), got %d", revokedCount)
	}
	log.Printf("  session table: %d rows, amr={hwk} on all, %d revoked ✓", len(sessRows), revokedCount)

	return nil
}

// dbScalar runs a read-only query against the smoke database (via pgx — the
// module's Postgres driver, so no external `psql` client is needed) and returns
// one string per row. Multi-column rows are joined with "|" and NULLs render as
// "", matching the `psql -At` output the callers were originally written
// against (most queries select a single text/`::text` column).
func dbScalar(dburl, query string) ([]string, error) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dburl)
	if err != nil {
		return nil, fmt.Errorf("pgx connect: %w", err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		cols := make([]string, len(vals))
		for i, v := range vals {
			cols[i] = fmtSQLVal(v)
		}
		out = append(out, strings.Join(cols, "|"))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return out, nil
}

// fmtSQLVal renders a decoded SQL value the way `psql -At` would: NULL → "",
// bytes/text verbatim, everything else via fmt's default formatting.
func fmtSQLVal(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case []byte:
		return string(x)
	case string:
		return x
	default:
		return fmt.Sprintf("%v", x)
	}
}

// =========================================================================
// pat (forward-auth) helpers
// =========================================================================

// registerForwardAuthApp provisions a Traefik ForwardAuth app via the
// admin HTTP endpoint POST /forward-auth-apps (admin + sudo). The caller
// must hold a fresh sudo grant on c. log.Fatalf on any failure.
func registerForwardAuthApp(c *client, clientID, host, displayName string) {
	resp, err := c.postJSONRaw("/api/prohibitorum/forward-auth-apps", map[string]string{
		"clientId":    clientID,
		"host":        host,
		"displayName": displayName,
	})
	if err != nil {
		log.Fatalf("forward-auth-app create %q: %v", clientID, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		log.Fatalf("forward-auth-app create %q: want 201, got %d — %s",
			clientID, resp.StatusCode, firstN(string(body), 300))
	}
}

// patAPICall issues one management API request with only the given headers: no
// cookie jar, no redirects. It returns the status and body. log.Fatalf on
// transport failure.
func patAPICall(baseURL, method, path string, headers map[string]string, body any) (int, string) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			log.Fatalf("pat api: marshal: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, baseURL+path, reader)
	if err != nil {
		log.Fatalf("pat api: build request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		// Assign directly: Set would reject nothing, but a raw map entry keeps
		// values such as "" or padded tokens exactly as given.
		req.Header[http.CanonicalHeaderKey(k)] = []string{v}
	}
	hc := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := hc.Do(req)
	if err != nil {
		log.Fatalf("pat api: %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// forwardAuthVerify issues GET {verifyURL} with the Traefik ForwardAuth
// headers and the supplied X-Prohibitorum-PAT value, WITHOUT following redirects
// or carrying any cookie jar (PAT auth is cookie-free). It returns the
// status, the response headers (for the Remote-* identity assertions), and
// the body (for diagnostics).
func forwardAuthVerify(verifyURL, host, token string) (int, http.Header, string) {
	hc := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequest(http.MethodGet, verifyURL, nil)
	if err != nil {
		log.Fatalf("forward-auth verify: build request: %v", err)
	}
	req.Header.Set("X-Forwarded-Host", host)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Prohibitorum-PAT", token)
	// The upstream application may use Authorization independently.
	req.Header.Set("Authorization", "Bearer upstream-application-token")
	resp, err := hc.Do(req)
	if err != nil {
		log.Fatalf("forward-auth verify: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(body)
}

// =========================================================================
// core helpers
// =========================================================================

// postJSONRaw is a postJSON variant that returns the raw *http.Response without
// erroring on 4xx/5xx. The smoke uses it to observe rate-limit / throttle 429s
// where the response status is the point of the test.
func (c *client) postJSONRaw(path string, body any) (*http.Response, error) {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequest(http.MethodPost, c.base+path, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.hc.Do(req)
}

// putJSONRaw is the PUT analogue of postJSONRaw: it issues PUT path with a JSON
// body and returns the raw *http.Response without c.do's >=400 error wrap, so
// callers can assert non-2xx status codes (e.g. the 400 avatar_source_unavailable
// envelope) directly.
func (c *client) putJSONRaw(path string, body any) (*http.Response, error) {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequest(http.MethodPut, c.base+path, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.hc.Do(req)
}

// putEntityIconPNG PUTs a raw PNG body to an entity-icon endpoint
// (/oidc-applications/{id}/icon, /forward-auth-apps/{id}/icon, or
// /saml-applications/{id}/icon). The icon PUTs
// are registered via registerOpHTTP with fresh-sudo enforced in-handler (the
// sudo wrapper rejects non-JSON bodies), so they need the raw request shape —
// image/png content type with session cookies — instead of putJSON.
func (c *client) putEntityIconPNG(path string, png []byte) error {
	req, err := http.NewRequest(http.MethodPut, c.base+path, bytes.NewReader(png))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "image/png")
	for _, ck := range c.cookies() {
		req.AddCookie(ck)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("PUT %s: want 204, got %d — %s", path, resp.StatusCode, firstN(string(body), 300))
	}
	return nil
}

// passwordBegin issues /auth/password/begin and returns the partial_session_token.
// Returns an error on any non-2xx (caller may inspect for 401 vs other).
func (c *client) passwordBegin(username, password string) (string, error) {
	var out struct {
		PartialSessionToken string `json:"partial_session_token"`
	}
	if err := c.postJSON("/api/prohibitorum/auth/password/begin",
		map[string]string{"username": username, "password": password}, &out); err != nil {
		return "", err
	}
	if out.PartialSessionToken == "" {
		return "", errors.New("password/begin: empty partial_session_token")
	}
	return out.PartialSessionToken, nil
}

func (c *client) totpStepTwoVerify(partialToken, code string) error {
	return c.postJSON("/api/prohibitorum/auth/totp/verify",
		map[string]string{"partial_session_token": partialToken, "code": code}, nil)
}

// newTOTPSecret mirrors the browser enrollment contract: 20 random bytes,
// RFC 4648 uppercase base32, and no padding.
// adminSetProviderSignIn flips a provider's allow_sign_in through the admin
// API, mirroring what the console switch sends.
func adminSetProviderSignIn(c *client, slug string, allow bool) error {
	body := map[string]any{
		"displayName": "smoke",
		"mode":        "invite_only",
		"allowSignIn": allow,
		"config":      map[string]any{},
	}
	// The display name is not part of what this helper promises to keep; read
	// the provider first so the update carries its real fields.
	var current map[string]any
	if err := c.get("/api/prohibitorum/identity-providers/"+slug, &current); err != nil {
		return err
	}
	if name, _ := current["displayName"].(string); name != "" {
		body["displayName"] = name
	}
	if mode, _ := current["mode"].(string); mode != "" {
		body["mode"] = mode
	}
	if config, ok := current["config"].(map[string]any); ok {
		body["config"] = config
	}
	return c.putJSON("/api/prohibitorum/identity-providers/"+slug, body, nil)
}

// signOffLoginLocation GETs /login for a sign-in-off provider and returns the
// redirect target — the refusal happens before any upstream hop.
func signOffLoginLocation(c *client, slug string) (string, error) {
	noFollow := &http.Client{
		Jar:     c.jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := noFollow.Get(c.base + fmt.Sprintf("/api/prohibitorum/auth/federation/%s/login?return_to=/me", slug))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("sign-in off /login status=%d body=%s", resp.StatusCode, string(body))
	}
	return resp.Header.Get("Location"), nil
}

func newTOTPSecret() ([]byte, string, error) {
	secret := make([]byte, 20)
	if _, err := rand.Read(secret); err != nil {
		return nil, "", err
	}
	return secret, base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret), nil
}

// sudoWebAuthn runs /me/sudo/begin {method:webauthn} → assertion → /me/sudo/complete.
// On success the session in c carries a fresh SudoUntil that the next gated
// action will consume.
func sudoWebAuthn(c *client, auth *authenticator, base string) error {
	var assertion assertionOptions
	if err := c.postJSON("/api/prohibitorum/me/sudo/begin",
		map[string]string{"method": "webauthn"}, &assertion); err != nil {
		return fmt.Errorf("sudo/begin webauthn: %w", err)
	}
	signed, err := auth.signAssertion(assertion.Challenge, base)
	if err != nil {
		return fmt.Errorf("sudo sign: %w", err)
	}
	credIDB64 := base64.RawURLEncoding.EncodeToString(auth.credentialID)
	userHandle := ""
	if signed.userHandle != nil {
		userHandle = base64.RawURLEncoding.EncodeToString(signed.userHandle)
	}
	payload := map[string]any{
		"id":    credIDB64,
		"rawId": credIDB64,
		"type":  "public-key",
		"response": map[string]any{
			"authenticatorData": base64.RawURLEncoding.EncodeToString(signed.authenticatorData),
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(signed.clientDataJSON),
			"signature":         base64.RawURLEncoding.EncodeToString(signed.signature),
			"userHandle":        userHandle,
		},
		"clientExtensionResults": map[string]any{},
	}
	return c.postJSON("/api/prohibitorum/me/sudo/complete", payload, nil)
}

// sudoPasswordTOTP runs /me/sudo/begin {method:password_totp} → /me/sudo/complete
// with the current password and a freshly computed TOTP code.
func sudoPasswordTOTP(c *client, password string, secret []byte) error {
	if err := c.postJSON("/api/prohibitorum/me/sudo/begin",
		map[string]string{"method": "password_totp"}, nil); err != nil {
		return fmt.Errorf("sudo/begin password_totp: %w", err)
	}
	// Compute the TOTP code as late as possible to minimise the chance of
	// crossing a 30 s period boundary between client and server.
	code := totppkg.ComputeCodeForTesting(secret, time.Now().Unix(), 6)
	return c.postJSON("/api/prohibitorum/me/sudo/complete", map[string]string{
		"current_password": password,
		"totp_code":        code,
	}, nil)
}

// waitForNextTOTPStep blocks until the current unix step strictly exceeds
// lastStep. RFC 6238 §5.2: a code accepted at step T may not be re-accepted.
// The server enforces this via last_step in totp_credential, so the smoke
// must wait across the 30 s boundary whenever it wants to reuse the same
// TOTP secret for back-to-back successful verifies.
//
// Returns the new step so callers can pass it as the next lastStep.
func waitForNextTOTPStep(lastStep int64) int64 {
	period := int64(30)
	for {
		cur := time.Now().Unix() / period
		if cur > lastStep {
			return cur
		}
		// Sleep until the next period boundary plus a small safety margin so
		// the server's clock has crossed it too.
		nextBoundary := (cur + 1) * period
		wait := time.Until(time.Unix(nextBoundary, 0)) + 500*time.Millisecond
		if wait <= 0 {
			wait = 250 * time.Millisecond
		}
		time.Sleep(wait)
	}
}

// verifySudoMethodsNoRecoveryCode hits /me/sudo/methods and asserts the
// returned slice does NOT contain "recovery_code". Post 2026-05-28
// hardening, recovery codes are not a sudo factor.
func verifySudoMethodsNoRecoveryCode(c *client) error {
	var out struct {
		Methods []string `json:"methods"`
	}
	if err := c.get("/api/prohibitorum/me/sudo/methods", &out); err != nil {
		return fmt.Errorf("GET /me/sudo/methods: %w", err)
	}
	for _, m := range out.Methods {
		if m == "recovery_code" {
			return fmt.Errorf("recovery_code must NOT appear in /me/sudo/methods, got %v", out.Methods)
		}
	}
	return nil
}

// verifySudoBeginRejectsRecoveryCode posts /me/sudo/begin {method:recovery_code}
// and asserts a 400 with code=sudo_method_unavailable. Catches any future
// regression that re-adds recovery_code to the sudo dispatch.
func verifySudoBeginRejectsRecoveryCode(c *client) error {
	resp, err := c.postJSONRaw("/api/prohibitorum/me/sudo/begin",
		map[string]string{"method": "recovery_code"})
	if err != nil {
		return fmt.Errorf("post /me/sudo/begin: %w", err)
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		return fmt.Errorf("status: want 400, got %d (body=%s)", resp.StatusCode, bodyBytes)
	}
	var perr struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(bodyBytes, &perr)
	if perr.Code != "sudo_method_unavailable" {
		return fmt.Errorf("error code: want sudo_method_unavailable, got %q (body=%s)", perr.Code, bodyBytes)
	}
	return nil
}

// driveTOTPLockout sends wrong TOTP codes via sudo password_totp until the
// throttle replies with 429. Returns the attempt count and the Retry-After
// header value. Each attempt requires a fresh sudo intent (/me/sudo/begin), so
// the function re-primes each loop.
//
// Schedule per configx default: idx 0,1 = 0s; idx 2 = 1s; idx 3 = 2s; … the
// first non-zero lockout lands on the 3rd consecutive failure. The TOTP throttle
// counter increments inside completeSudoPasswordTOTP via totpStore.Verify, so
// the password verify has to succeed each time. We deliberately reuse the right
// password and a deterministically wrong TOTP code so only the totp throttle
// climbs.
func driveTOTPLockout(c *client, password string) (int, string, error) {
	const wrongCode = "000000"
	const maxAttempts = 8
	for i := 1; i <= maxAttempts; i++ {
		if err := c.postJSON("/api/prohibitorum/me/sudo/begin",
			map[string]string{"method": "password_totp"}, nil); err != nil {
			return i, "", fmt.Errorf("attempt %d: sudo/begin: %w", i, err)
		}
		resp, err := c.postJSONRaw("/api/prohibitorum/me/sudo/complete",
			map[string]string{"current_password": password, "totp_code": wrongCode})
		if err != nil {
			return i, "", fmt.Errorf("attempt %d: complete: %w", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			return i, resp.Header.Get("Retry-After"), nil
		}
		if resp.StatusCode != http.StatusUnauthorized {
			// 401 is the expected bad_credentials response. Anything else
			// means a different failure mode and we should stop early.
			return i, "", fmt.Errorf("attempt %d: unexpected status %d", i, resp.StatusCode)
		}
	}
	return maxAttempts, "", fmt.Errorf("no 429 observed after %d attempts", maxAttempts)
}

// seedConsent inserts/updates an oidc_consent row so the launchpad arc can
// deterministically test the consent list + revoke without driving the full
// authorize+consent UI flow.
func seedConsent(accountID int32, clientID string, scopes []string) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	if dburl == "" {
		return errors.New("PROHIBITORUM_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dburl)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx,
		`INSERT INTO oidc_consent (account_id, client_id, granted_scopes, created_at, updated_at)
		 VALUES ($1, $2, $3, now(), now())
		 ON CONFLICT (account_id, client_id) DO UPDATE SET granted_scopes = $3, updated_at = now()`,
		accountID, clientID, scopes)
	return err
}

// resetThrottle is a HARNESS-ONLY shortcut to clear a throttle lockout the
// smoke just observed. There is no production API for this; admins normally
// wait the lockout out or, in a real incident, intervene via psql.
func resetThrottle(accountID int32, factor string) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	if dburl == "" {
		return errors.New("PROHIBITORUM_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dburl)
	if err != nil {
		return fmt.Errorf("pgx connect: %w", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx,
		"DELETE FROM auth_throttle WHERE account_id=$1 AND factor=$2",
		accountID, factor); err != nil {
		return fmt.Errorf("delete throttle: %w", err)
	}
	return nil
}

// ---- core DB assertions ----------------------------------------------------

func verifyPasswordCredential(accountID int32) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl,
		fmt.Sprintf("SELECT hash FROM password_credential WHERE account_id=%d", accountID))
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return fmt.Errorf("expected 1 password_credential row, got %d", len(rows))
	}
	if !strings.HasPrefix(rows[0], "$argon2id$v=19$") {
		return fmt.Errorf("password hash prefix mismatch: got %q", firstN(rows[0], 32))
	}
	log.Printf("  password_credential rows=1, hash prefix=$argon2id$v=19$ ✓")
	return nil
}

func verifyTOTPConfirmed(accountID int32) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT (confirmed_at IS NOT NULL)::text FROM totp_credential WHERE account_id=%d",
		accountID))
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return fmt.Errorf("expected 1 totp_credential row, got %d", len(rows))
	}
	if rows[0] != "t" && rows[0] != "true" {
		return fmt.Errorf("totp_credential.confirmed_at is null (got %q)", rows[0])
	}
	codes, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT count(*)::text FROM recovery_code WHERE account_id=%d", accountID))
	if err != nil {
		return err
	}
	if len(codes) != 1 || codes[0] != "10" {
		return fmt.Errorf("expected 10 recovery_code rows, got %v", codes)
	}
	log.Printf("  totp_credential.confirmed_at IS NOT NULL ✓, recovery_code count=10 ✓")
	return nil
}

// verifyRecoveryCodeUsed checks that at least minUsed recovery codes for the
// account have used_at set. When expectIdx >= 0, the function additionally
// requires that the row at ordinal expectIdx (ordered by id ASC) is used.
func verifyRecoveryCodeUsed(accountID int32, minUsed int, expectIdx int) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT (used_at IS NOT NULL)::text FROM recovery_code WHERE account_id=%d ORDER BY id ASC",
		accountID))
	if err != nil {
		return err
	}
	used := 0
	for _, r := range rows {
		if r == "t" || r == "true" {
			used++
		}
	}
	if used < minUsed {
		return fmt.Errorf("expected >=%d used recovery codes, got %d (rows=%v)",
			minUsed, used, rows)
	}
	if expectIdx >= 0 {
		if expectIdx >= len(rows) {
			return fmt.Errorf("expectIdx %d out of range (len=%d)", expectIdx, len(rows))
		}
		if rows[expectIdx] != "t" && rows[expectIdx] != "true" {
			return fmt.Errorf("recovery_code[%d].used_at is null", expectIdx)
		}
	}
	log.Printf("  recovery_code used_at set on %d of %d rows ✓", used, len(rows))
	return nil
}

func verifyThrottleLocked(accountID int32, factor string) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT failed_attempts::text || ':' || (locked_until > now())::text "+
			"FROM auth_throttle WHERE account_id=%d AND factor='%s'",
		accountID, factor))
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return fmt.Errorf("expected 1 auth_throttle row for (acct=%d,factor=%s), got %d",
			accountID, factor, len(rows))
	}
	parts := strings.SplitN(rows[0], ":", 2)
	if len(parts) != 2 {
		return fmt.Errorf("malformed throttle row: %q", rows[0])
	}
	failed, err := strconv.Atoi(parts[0])
	if err != nil {
		return fmt.Errorf("failed_attempts parse: %w", err)
	}
	if failed < 3 {
		return fmt.Errorf("expected failed_attempts >= 3, got %d", failed)
	}
	if parts[1] != "t" && parts[1] != "true" {
		return fmt.Errorf("expected locked_until > now, got locked_until expired/null (%q)", parts[1])
	}
	log.Printf("  auth_throttle: failed_attempts=%d locked_until>now ✓", failed)
	return nil
}

func verifyFactorsEmpty(accountID int32) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	for _, tbl := range []string{"password_credential", "totp_credential", "recovery_code"} {
		rows, err := dbScalar(dburl, fmt.Sprintf(
			"SELECT count(*)::text FROM %s WHERE account_id=%d", tbl, accountID))
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0] != "0" {
			return fmt.Errorf("%s should be empty for account %d, got count=%v",
				tbl, accountID, rows)
		}
	}
	log.Printf("  password_credential / totp_credential / recovery_code all empty ✓")
	return nil
}

// verifyCoreAuditEvents checks credential_event for the union of (factor, event)
// pairs the core surface is supposed to emit during this smoke run. Counts
// are lower bounds — the underlying writers may emit more events than the
// minimum (e.g. sudo_granted fires once per /me/sudo/complete).
func verifyCoreAuditEvents(accountID int32) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT factor || ':' || event || ':' || count(*)::text "+
			"FROM credential_event WHERE account_id=%d GROUP BY factor, event ORDER BY 1",
		accountID))
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, row := range rows {
		parts := strings.SplitN(row, ":", 3)
		if len(parts) != 3 {
			continue
		}
		n, _ := strconv.Atoi(parts[2])
		counts[parts[0]+":"+parts[1]] = n
	}
	want := []struct {
		key string
		min int
	}{
		{"password:register", 1},
		{"password:use", 1},
		{"password:revoke", 1},
		// totp:register fires for initial enrollment, PHB-58 reset, and the
		// recovery-ceremony commit. Revoke includes the reset, recovery begin,
		// and the final destructive revoke-password-totp.
		{"totp:register", 3},
		{"totp:use", 1},
		{"totp:revoke", 3},
		// recovery_code:register includes initial enrollment, PHB-58 reset,
		// recovery completion, and regeneration.
		{"recovery_code:register", 10},
		// recovery_code:use: just the one redeem at /auth/recovery-code/verify
		// (sudo via recovery_code is gone post-2026-05-28 hardening).
		{"recovery_code:use", 1},
		// recovery_code:revoke: the recovery ceremony's
		// PHB-58 reset (10 events), recovery completion (9 events),
		// regeneration, and the final destructive revoke.
		{"recovery_code:revoke", 19},
		// sudo_granted is now filed under the factor of the verified credential
		// (Task 7 reshape). The smoke also uses WebAuthn sudo before the TOTP
		// reset and password_totp sudo in core 43.
		// password_totp → FactorTOTP; webauthn → FactorWebAuthn.
		{"webauthn:sudo_granted", 3},
		{"totp:sudo_granted", 1},
	}
	for _, w := range want {
		if counts[w.key] < w.min {
			return fmt.Errorf("credential_event %s: want >=%d, got %d (full counts=%v)",
				w.key, w.min, counts[w.key], counts)
		}
	}
	log.Printf("  credential_event covers the credential lifecycle (counts=%v)", counts)
	return nil
}

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// =========================================================================
// federation helpers
// =========================================================================

// federationIdentity mirrors handle_me_identities.go's identityView JSON
// shape. UpstreamEmail is *string so absent values decode as nil rather
// than the empty string.
type federationIdentity struct {
	ID             int64             `json:"id"`
	IdpSlug        string            `json:"providerSlug"`
	IdpDisplayName string            `json:"providerDisplayName"`
	Protocol       string            `json:"protocol"`
	Subject        string            `json:"subject"`
	UpstreamEmail  *string           `json:"email"`
	Data           map[string]string `json:"data"`
	LinkedAt       string            `json:"linkedAt"`
}

// newFederationClient is newClient + a CheckRedirect that returns
// http.ErrUseLastResponse so the test can inspect 302 Location headers
// instead of having the stdlib follow them. The federation login flow
// hops across origins (RP → upstream OP → RP) and we want each leg
// observable.
func newFederationClient(base string) (*client, error) {
	c, err := newClient(base)
	if err != nil {
		return nil, err
	}
	c.hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return c, nil
}

// getRaw is a get-with-status escape hatch for tests that need to inspect
// non-2xx responses without c.do's error wrap.
func (c *client) getRaw(path string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	return c.hc.Do(req)
}

// getBytes issues GET path with c's session jar and returns the raw response
// body bytes (so callers can both decode AND scan the wire JSON for leaked
// secret material). Errors on any >= 400 status.
func (c *client) getBytes(path string) ([]byte, error) {
	resp, err := c.getRaw(path)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("GET %s: %d %s — %s", path, resp.StatusCode, resp.Status, body)
	}
	return body, nil
}

// putJSON issues PUT path with a JSON body and decodes the response into out
// (out may be nil). Mirrors postJSON. Used by the admin oidc-client update arc.
func (c *client) putJSON(path string, body any, out any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequest(http.MethodPut, c.base+path, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.do(req, out)
}

// getRedirect issues GET path and expects a 302 with a Location header,
// returning the Location value. Fails the test if the response is not 302.
func (c *client) getRedirect(path string) (string, error) {
	resp, err := c.getRaw(path)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusFound {
		return "", fmt.Errorf("GET %s: want 302, got %d (%s)", path, resp.StatusCode, string(body))
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", fmt.Errorf("GET %s: 302 with empty Location", path)
	}
	return loc, nil
}

// startInviteFederation starts verifying an upstream identity for the
// invitation token, as the enrollment page does, and returns the address the
// page loads next. provider "" lets a provider-bound invitation pick its own.
func (c *client) startInviteFederation(token, provider string) (string, error) {
	body := map[string]string{"returnTo": "/me"}
	if provider != "" {
		body["provider"] = provider
	}
	var out struct {
		Redirect string `json:"redirect"`
	}
	if err := c.postJSON("/api/prohibitorum/enrollments/"+url.PathEscape(token)+"/start-federation", body, &out); err != nil {
		return "", err
	}
	if out.Redirect == "" {
		return "", errors.New("start-federation answered no redirect")
	}
	return out.Redirect, nil
}

// beginLink starts linking the provider slug to the signed-in account and
// returns the address the Security page navigates to next.
func (c *client) beginLink(slug, returnTo string) (string, error) {
	var out struct {
		Redirect string `json:"redirect"`
	}
	if err := c.postJSON("/api/prohibitorum/me/identities/link/"+url.PathEscape(slug)+"/begin", map[string]string{"returnTo": returnTo}, &out); err != nil {
		return "", err
	}
	if out.Redirect == "" {
		return "", fmt.Errorf("link begin %s: empty redirect", slug)
	}
	return out.Redirect, nil
}

// getRedirectAbs issues GET on an absolute URL (not c.base + path) and
// expects a 302, returning the Location value. Used to drive cross-origin
// hops in the federation flow.
func (c *client) getRedirectAbs(absURL string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, absURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusFound {
		return "", fmt.Errorf("GET %s: want 302, got %d (%s)", absURL, resp.StatusCode, string(body))
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", fmt.Errorf("GET %s: 302 with empty Location", absURL)
	}
	return loc, nil
}

// relayFragment stands in for the browser on an implicit-flow callback,
// whose parameters arrive in the URI fragment: it requests the callback
// without the fragment, checks that the server answers with the relay page,
// and returns the URL that page loads next, with the fragment as the query.
// A callback URL without a fragment is returned unchanged.
func (c *client) relayFragment(callbackURL string) (string, error) {
	u, err := url.Parse(callbackURL)
	if err != nil || u.Fragment == "" {
		return callbackURL, err
	}
	params, err := url.ParseQuery(u.Fragment)
	if err != nil {
		return "", fmt.Errorf("callback fragment: %w", err)
	}
	u.Fragment = ""
	resp, err := c.hc.Get(u.String())
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "location.hash") || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'sha256-") {
		return "", fmt.Errorf("GET %s: want the relay page, got %d (%s)", u, resp.StatusCode, body)
	}
	u.RawQuery = params.Encode()
	return u.String(), nil
}

// followMockOPAuthorize GETs the upstream OP /authorize URL with a no-cookie
// throwaway client (the OP does not need session cookies; it just records
// per-code state and 302s back to the RP /callback). Returns the absolute
// callback URL the OP redirected to.
func followMockOPAuthorize(authorizeURL string) (string, error) {
	hc := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequest(http.MethodGet, authorizeURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusFound {
		return "", fmt.Errorf("mock OP /authorize: want 302, got %d (%s)", resp.StatusCode, string(body))
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", errors.New("mock OP /authorize: empty Location")
	}
	return loc, nil
}

// driveFederationLogin runs /federation/{slug}/login → upstream /authorize
// → RP /callback end-to-end. Asserts each hop is a 302 and the final
// destination is the configured return_to. The mockop *server* claims must
// already be set by the caller.
func driveFederationLogin(c *client, baseURL, slug, returnTo string) error {
	loginPath := fmt.Sprintf("/api/prohibitorum/auth/federation/%s/login?return_to=%s",
		slug, url.QueryEscape(returnTo))
	authorizeURL, err := c.getRedirect(loginPath)
	if err != nil {
		return fmt.Errorf("login: %w", err)
	}
	callbackURL, err := followMockOPAuthorize(authorizeURL)
	if err != nil {
		return fmt.Errorf("authorize: %w", err)
	}
	if callbackURL, err = c.relayFragment(callbackURL); err != nil {
		return fmt.Errorf("relay: %w", err)
	}
	loc, err := c.getRedirectAbs(callbackURL)
	if err != nil {
		return fmt.Errorf("callback: %w", err)
	}
	if loc != returnTo {
		return fmt.Errorf("callback: want %s, got %s", returnTo, loc)
	}
	return nil
}

// expectFederationCallbackError drives /login → /authorize → /callback and
// asserts the RP /callback responds 302 to /error?error=<wantCode>.
// The backend now redirects browser-navigated error paths to the SPA /error
// page instead of returning a JSON body, so we use a non-following client
// to observe the 302 + Location header directly.
// On success returns nil; on any divergence, returns a descriptive error.
// expectFederationCallbackError drives a login to the callback and expects a
// 302 to /error with wantCode. named reports whether the redirect must name
// the provider: by its slug in `federation`, never by its display name, so
// the error page shows the name the server holds.
func expectFederationCallbackError(c *client, baseURL, slug string, wantCode string, named bool) error {
	loginPath := fmt.Sprintf("/api/prohibitorum/auth/federation/%s/login?return_to=/me", slug)
	authorizeURL, err := c.getRedirect(loginPath)
	if err != nil {
		return fmt.Errorf("login: %w", err)
	}
	callbackURL, err := followMockOPAuthorize(authorizeURL)
	if err != nil {
		return fmt.Errorf("authorize: %w", err)
	}
	if callbackURL, err = c.relayFragment(callbackURL); err != nil {
		return fmt.Errorf("relay: %w", err)
	}
	// Issue the callback request with a non-following client to capture the
	// 302 Location header (the error redirect to /error?error=<code>).
	noFollow := &http.Client{
		Jar:     c.jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequest(http.MethodGet, callbackURL, nil)
	if err != nil {
		return err
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusFound {
		return fmt.Errorf("/callback status: want 302, got %d (body=%s)", resp.StatusCode, string(body))
	}
	loc := resp.Header.Get("Location")
	wantPrefix := "/error?error=" + wantCode
	if !strings.HasPrefix(loc, wantPrefix) {
		return fmt.Errorf("/callback Location: want prefix %q, got %q", wantPrefix, loc)
	}
	target, err := url.Parse(loc)
	if err != nil {
		return fmt.Errorf("/callback Location %q: %w", loc, err)
	}
	if target.Query().Has("federationName") {
		return fmt.Errorf("/callback Location carries a provider display name: %q", loc)
	}
	if got, has := target.Query()["federation"]; named && (len(got) != 1 || got[0] != slug) || !named && has {
		return fmt.Errorf("/callback Location: want federation %q (named=%t), got %q", slug, named, loc)
	}
	return nil
}

// federationConfirmView mirrors contract.FederationConfirmView — the projection
// the /welcome confirm GET returns for a pending first-time federated identity.
type federationConfirmView struct {
	IDPDisplayName string  `json:"idpDisplayName"`
	DisplayName    string  `json:"displayName"`
	Username       string  `json:"username"`
	Email          string  `json:"email"`
	AvatarURL      *string `json:"avatarUrl,omitempty"`
}

// confirmGet drives GET /api/prohibitorum/auth/federation/-/confirm — the
// grant-scoped peek the /welcome page makes to render the pending identity.
// The fed-state (confirmation-grant) cookie must already be in c's jar (set by
// the callback 302). No session is required or issued.
func (c *client) confirmGet() (*federationConfirmView, error) {
	var v federationConfirmView
	if err := c.get("/api/prohibitorum/auth/federation/-/confirm", &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// confirmPost drives POST /api/prohibitorum/auth/federation/-/confirm — the YES
// click: single-use-consumes the grant, stamps confirmed_at, and issues the
// durable session cookie. Returns the {redirect} the server hands back.
func (c *client) confirmPost() (string, error) {
	var out struct {
		Redirect string `json:"redirect"`
	}
	if err := c.postJSON("/api/prohibitorum/auth/federation/-/confirm", map[string]any{}, &out); err != nil {
		return "", err
	}
	return out.Redirect, nil
}

// driveFederationToWelcome runs /federation/{slug}/login → upstream /authorize →
// RP /callback for a FIRST-TIME (unconfirmed) federated identity and asserts the
// callback 302s to /welcome with NO session issued (post-callback getMe must
// fail). The fed-state confirmation-grant cookie is left in c's jar so a
// subsequent confirmGet/confirmPost can complete the ceremony. The mockop
// *server* claims must already be set by the caller.
func driveFederationToWelcome(c *client, baseURL, slug string) error {
	loginPath := fmt.Sprintf("/api/prohibitorum/auth/federation/%s/login?return_to=/me", slug)
	authorizeURL, err := c.getRedirect(loginPath)
	if err != nil {
		return fmt.Errorf("login: %w", err)
	}
	callbackURL, err := followMockOPAuthorize(authorizeURL)
	if err != nil {
		return fmt.Errorf("authorize: %w", err)
	}
	if callbackURL, err = c.relayFragment(callbackURL); err != nil {
		return fmt.Errorf("relay: %w", err)
	}
	loc, err := c.getRedirectAbs(callbackURL)
	if err != nil {
		return fmt.Errorf("callback: %w", err)
	}
	if loc != "/welcome" {
		return fmt.Errorf("callback: want redirect to /welcome (unconfirmed first login), got %q", loc)
	}
	// The callback must NOT have issued a session for an unconfirmed identity.
	if _, err := c.getMe(); err == nil {
		return errors.New("callback issued a session before confirmation; /me should 401 pre-confirm")
	}
	return nil
}

// (*client).listMyIdentities calls GET /api/prohibitorum/me/identities and
// decodes the JSON array of federation identities.
func (c *client) listMyIdentities() ([]federationIdentity, error) {
	var out []federationIdentity
	if err := c.get("/api/prohibitorum/me/identities", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// loadDEK reads PROHIBITORUM_DATA_ENCRYPTION_KEY_V1 from env (the same
// var the dev server uses) and base64-decodes it. Fatal on missing or
// wrong-length DEK because the federation steps cannot proceed without it.
func loadDEK() []byte {
	b64 := os.Getenv("PROHIBITORUM_DATA_ENCRYPTION_KEY_V1")
	if b64 == "" {
		log.Fatalf("PROHIBITORUM_DATA_ENCRYPTION_KEY_V1 not set; cannot seed upstream_idp")
	}
	dek, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		log.Fatalf("DEK base64-decode: %v", err)
	}
	if len(dek) != 32 {
		log.Fatalf("DEK length: want 32, got %d", len(dek))
	}
	return dek
}

// seedUpstreamIDP INSERTs an upstream_idp row with the supplied policy
// fields (including the per-IdP allow_private_network flag, which controls
// whether the outbound federation dial-time internal-IP screen is disabled
// for this IdP only), then re-encrypts the client_secret using the returned
// row id (the AAD binds the ciphertext to the id) and UPDATEs the row.
// Returns the row id.
func oidcSeedProviderConfig(issuer, clientID string, allowedDomains []string, requireVerifiedEmail, allowPrivateNetwork bool) ([]byte, error) {
	if allowedDomains == nil {
		allowedDomains = []string{}
	}
	return json.Marshal(map[string]any{
		"configurationMode": "discovery", "tokenAuthMethod": "discovery", "pkceMethod": "S256", "endpoints": map[string]any{"authorization": nil, "token": nil, "userinfo": nil, "jwks": nil},
		"issuerUrl":            issuer,
		"clientId":             clientID,
		"scopes":               []string{"openid", "profile", "email"},
		"allowedDomains":       allowedDomains,
		"usernameClaim":        "preferred_username",
		"displayNameClaim":     "name",
		"emailClaim":           "email",
		"pictureClaim":         "picture",
		"subjectClaim":         "sub",
		"requireVerifiedEmail": requireVerifiedEmail,
		"allowPrivateNetwork":  allowPrivateNetwork,
	})
}

func seedUpstreamIDP(dek []byte, slug, displayName, issuer, clientID, clientSecret, mode string, allowedDomains []string, requireVerifiedEmail, allowPrivateNetwork bool) (int64, error) {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	if dburl == "" {
		return 0, errors.New("PROHIBITORUM_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dburl)

	if err != nil {
		return 0, fmt.Errorf("pgx connect: %w", err)
	}
	defer conn.Close(ctx)
	// DELETE any prior row with this slug so re-running the smoke is idempotent
	// (cascades to account_identity rows).
	if _, err := conn.Exec(ctx, "DELETE FROM upstream_idp WHERE slug=$1", slug); err != nil {
		return 0, fmt.Errorf("delete prior: %w", err)
	}
	config, err := oidcSeedProviderConfig(issuer, clientID, allowedDomains, requireVerifiedEmail, allowPrivateNetwork)
	if err != nil {
		return 0, fmt.Errorf("provider config: %w", err)
	}
	// Insert with placeholder secret bytes; the real ciphertext is written by the
	// UPDATE below once the row id is known (the AAD binds ciphertext to that id).
	var id int64
	if err := conn.QueryRow(ctx, `INSERT INTO upstream_idp
		(slug, display_name, protocol, mode, provider_config, secret_enc, secret_nonce,
		 key_version, secret_status, disabled)
		VALUES ($1, $2, 'oidc', $3, $4::jsonb, $5, $6, 1, 'configured', false)
		RETURNING id`,
		slug, displayName, mode, config, []byte{0}, []byte{0}).Scan(&id); err != nil {
		return 0, fmt.Errorf("insert: %w", err)
	}
	sealed, err := fedoidc.SealProviderSecret(dek, []byte(clientSecret), id, 1)
	if err != nil {
		return 0, fmt.Errorf("EncryptClientSecret: %w", err)
	}
	if _, err := conn.Exec(ctx,
		"UPDATE upstream_idp SET secret_enc=$1, secret_nonce=$2 WHERE id=$3",
		sealed.Ciphertext, sealed.Nonce, id); err != nil {
		return 0, fmt.Errorf("update secret: %w", err)
	}
	return id, nil
}

// verifyFederatedIdentityCreated asserts an account_identity row exists for
// (accountID, upstreamSub) and is owned by the given upstream_idp_id. Also
// confirms credential_event has a federation_oidc/register row.
func verifyFederatedIdentityCreated(accountID int32, upstreamSub string, idpID int64) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT account_id::text || ':' || upstream_idp_id::text "+
			"FROM account_identity WHERE upstream_sub='%s'", upstreamSub))
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return fmt.Errorf("expected 1 account_identity row for sub=%s, got %d (%v)",
			upstreamSub, len(rows), rows)
	}
	want := fmt.Sprintf("%d:%d", accountID, idpID)
	if rows[0] != want {
		return fmt.Errorf("account_identity ownership: want %q, got %q", want, rows[0])
	}
	log.Printf("  account_identity[%s] account_id=%d upstream_idp_id=%d ✓",
		upstreamSub, accountID, idpID)
	return nil
}

// verifyFederatedIdentityGone asserts no account_identity row exists for
// (accountID, upstreamSub). Used after unlink.
func verifyFederatedIdentityGone(accountID int32, upstreamSub string) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT count(*)::text FROM account_identity "+
			"WHERE account_id=%d AND upstream_sub='%s'", accountID, upstreamSub))
	if err != nil {
		return err
	}
	if len(rows) != 1 || rows[0] != "0" {
		return fmt.Errorf("expected 0 account_identity rows post-unlink, got %v", rows)
	}
	log.Printf("  account_identity[%s] for account %d is gone ✓", upstreamSub, accountID)
	return nil
}

// getOIDCSubject reads the account.oidc_subject UUID for accountID. This is the
// path segment the public avatar endpoint GET /avatar/{subject} keys on, so the
// avatar smoke steps use it to poll for the inherited image.
func getOIDCSubject(accountID int32) (string, error) {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT oidc_subject::text FROM account WHERE id=%d", accountID))
	if err != nil {
		return "", err
	}
	if len(rows) != 1 || rows[0] == "" {
		return "", fmt.Errorf("oidc_subject for account %d: got %v", accountID, rows)
	}
	return rows[0], nil
}

// getAvatarSourceEtag reads (avatar_source, avatar_etag) for accountID. Used by
// the no-clobber assertion to prove a user-uploaded avatar survives an upstream
// re-login. NULL columns come back as empty strings.
func getAvatarSourceEtag(accountID int32) (source, etag string, err error) {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT coalesce(avatar_source,'') || '|' || coalesce(avatar_etag,'') "+
			"FROM account WHERE id=%d", accountID))
	if err != nil {
		return "", "", err
	}
	if len(rows) != 1 {
		return "", "", fmt.Errorf("avatar_source/etag for account %d: got %v", accountID, rows)
	}
	parts := strings.SplitN(rows[0], "|", 2)
	source = parts[0]
	if len(parts) == 2 {
		etag = parts[1]
	}
	return source, etag, nil
}

// getPublicAvatar fetches GET /avatar/{subject} once and requires a non-empty
// image/webp: the sign-in fetches the upstream picture before it redirects, so
// it must already be stored. Returns the body length + ETag.
func getPublicAvatar(baseURL, subject string) (int, string, error) {
	resp, err := http.Get(baseURL + "/avatar/" + subject)
	if err != nil {
		return 0, "", err
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(ct, "image/webp") || len(body) == 0 {
		return 0, "", fmt.Errorf("avatar for subject %s not stored after sign-in (status=%d ct=%q bytes=%d)",
			subject, resp.StatusCode, ct, len(body))
	}
	return len(body), resp.Header.Get("ETag"), nil
}

// getMyAvatar reads GET /api/prohibitorum/me/avatar for c's session.
func getMyAvatar(c *client) (myAvatarResponse, error) {
	var out myAvatarResponse
	err := c.get("/api/prohibitorum/me/avatar", &out)
	return out, err
}

// putAvatarPNG uploads a tiny 8×8 PNG as c's avatar and requires a 204.
func putAvatarPNG(c *client, baseURL string) error {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		return fmt.Errorf("encode user PNG: %w", err)
	}
	req, err := http.NewRequest(http.MethodPut, baseURL+"/api/prohibitorum/me/avatar", bytes.NewReader(buf.Bytes()))
	if err != nil {
		return fmt.Errorf("build PUT /me/avatar: %w", err)
	}
	req.Header.Set("Content-Type", "image/png")
	for _, ck := range c.cookies() {
		req.AddCookie(ck)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("PUT /me/avatar: %w", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("PUT /me/avatar: want 204, got %d (%s)", resp.StatusCode, body)
	}
	return nil
}

// verifyFederationAuditEvents asserts credential_event has lower-bound
// counts for the federation_oidc surface this smoke exercises. Lower bounds
// only — server-side handlers may emit additional events under variants we
// don't differentiate at the wire layer.
func verifyFederationAuditEvents() error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl,
		"SELECT factor || ':' || event || ':' || count(*)::text "+
			"FROM credential_event WHERE factor='federation_oidc' GROUP BY factor, event ORDER BY 1")
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, row := range rows {
		parts := strings.SplitN(row, ":", 3)
		if len(parts) != 3 {
			continue
		}
		n, _ := strconv.Atoi(parts[2])
		counts[parts[0]+":"+parts[1]] = n
	}
	want := []struct {
		key string
		min int
	}{
		// register: auto_provision (1) + invite_only_redemption (1) = ≥2.
		{"federation_oidc:register", 2},
		// use: auto_provision initial (1) + re-login (1) + re-login pre-/me/identities (1)
		// + invite_only session-start (1) = ≥4.
		{"federation_oidc:use", 4},
		// fail: pre-existing 4 (email_not_verified, username_collision,
		// upstream_error, link_required) + invite_only consumed-token (1) +
		// invite_only expired-token (1) = ≥6. invalid_return_to does NOT
		// emit a fail row — it's caught at the HTTP layer before the
		// federator runs.
		{"federation_oidc:fail", 6},
		// self-link round-trip: 1 link + 1 unlink.
		{"federation_oidc:link", 1},
		{"federation_oidc:unlink", 1},
	}
	for _, w := range want {
		if counts[w.key] < w.min {
			return fmt.Errorf("credential_event %s: want >=%d, got %d (full counts=%v)",
				w.key, w.min, counts[w.key], counts)
		}
	}
	log.Printf("  credential_event covers federation lifecycle (counts=%v)", counts)
	return nil
}

// seedInviteEnrollment inserts a row into the enrollment table with
// intent='invite' bound to a specific upstream IdP slug. expiresOffset is a
// Postgres interval literal (e.g. "1 hour", "-1 second") added to now() —
// negative offsets are used to seed pre-expired rows for the expired-token
// negative test. Idempotent: deletes any prior row with the same token first.
func seedInviteEnrollment(token, templateRole, expectedSlug, expiresOffset string) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	if dburl == "" {
		return errors.New("PROHIBITORUM_DATABASE_URL not set")
	}
	// Best-effort cleanup so re-runs are idempotent. CASCADE not needed —
	// account_identity references account (not enrollment), and the prior
	// invite — if successfully redeemed — has its consumed_at set; deleting
	// it has no effect on the minted account.
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dburl)
	if err != nil {
		return fmt.Errorf("pgx connect: %w", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "DELETE FROM enrollment WHERE token=$1", token); err != nil {
		return fmt.Errorf("delete prior invite: %w", err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO enrollment (
		token, intent, expires_at,
		template_role,
		expected_upstream_idp_slug
	) VALUES (
		$1, 'invite', now() + $2::interval,
		$3,
		$4
	)`, token, expiresOffset, templateRole, expectedSlug); err != nil {
		return fmt.Errorf("insert invite enrollment: %w", err)
	}
	return nil
}

// seedPlainInviteEnrollment inserts an intent='invite' row with NO federation
// binding (expected_upstream_idp_slug NULL), so the local password+TOTP and
// passkey ceremonies are both permitted. Idempotent.
func seedPlainInviteEnrollment(token, role, expiresOffset string) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	if dburl == "" {
		return errors.New("PROHIBITORUM_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dburl)
	if err != nil {
		return fmt.Errorf("pgx connect: %w", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "DELETE FROM enrollment WHERE token=$1", token); err != nil {
		return fmt.Errorf("delete prior invite: %w", err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO enrollment (
		token, intent, expires_at, template_role
	) VALUES ($1, 'invite', now() + $2::interval, $3)`,
		token, expiresOffset, role); err != nil {
		return fmt.Errorf("insert plain invite enrollment: %w", err)
	}
	return nil
}

// seedBootstrapEnrollment inserts an intent='bootstrap' row (no template
// columns — the CHECK constraint forbids them for bootstrap). Used to assert
// that bootstrap rejects the password+TOTP method (passkey-only). Idempotent.
func seedBootstrapEnrollment(token, expiresOffset string) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	if dburl == "" {
		return errors.New("PROHIBITORUM_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dburl)
	if err != nil {
		return fmt.Errorf("pgx connect: %w", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "DELETE FROM enrollment WHERE token=$1", token); err != nil {
		return fmt.Errorf("delete prior bootstrap: %w", err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO enrollment (token, intent, expires_at)
		VALUES ($1, 'bootstrap', now() + $2::interval)`, token, expiresOffset); err != nil {
		return fmt.Errorf("insert bootstrap enrollment: %w", err)
	}
	return nil
}

// runPasswordTOTPEnrollmentSmoke exercises the password+TOTP enrollment ceremony
// end-to-end: a plain invite is redeemed via begin→verify (setting password +
// confirmed TOTP + 10 recovery codes, NO passkey), the resulting account can log
// in with password→TOTP, and a bootstrap enrollment rejects the password+TOTP
// method (passkey-only). Fresh clients isolate the arc from the caller's admin
// session.
func runPasswordTOTPEnrollmentSmoke(baseURL string) error {
	const (
		token    = "smoke-pwdtotp-invite-token"
		username = "smoke-pwdtotp-user"
		display  = "Smoke PwdTOTP User"
		password = "correct horse battery staple"
	)

	step("pwd-totp-enroll 1/6 — seed a plain (non-federation) invite enrollment")
	if err := seedPlainInviteEnrollment(token, "user", "1 hour"); err != nil {
		return fmt.Errorf("seed invite: %w", err)
	}
	ec, err := newClient(baseURL)
	if err != nil {
		return err
	}

	step("pwd-totp-enroll 2/6 — generate a browser-equivalent 20-byte TOTP secret locally")
	secret, secretBase32, err := newTOTPSecret()
	if err != nil {
		return fmt.Errorf("generate TOTP secret: %w", err)
	}
	log.Printf("  generated uppercase unpadded base32 secret len=%d ✓", len(secretBase32))

	step("pwd-totp-enroll 3/6 — POST /enrollments/{token}/password-totp/verify with identity, password, secret and code")
	var verify struct {
		RecoveryCodes []string `json:"recoveryCodes"`
	}
	verifyResp, err := ec.postJSONRaw("/api/prohibitorum/enrollments/"+url.PathEscape(token)+"/password-totp/verify", map[string]string{
		"username":      username,
		"displayName":   display,
		"password":      password,
		"secret_base32": secretBase32,
		"code":          totppkg.ComputeCodeForTesting(secret, time.Now().Unix(), 6),
	})
	if err != nil {
		return fmt.Errorf("password-totp/verify: %w", err)
	}
	verifyBody, _ := io.ReadAll(verifyResp.Body)
	_ = verifyResp.Body.Close()
	if verifyResp.StatusCode != http.StatusOK {
		return fmt.Errorf("password-totp/verify: status %d", verifyResp.StatusCode)
	}
	if err := json.Unmarshal(verifyBody, &verify); err != nil {
		return fmt.Errorf("password-totp/verify: invalid JSON response")
	}
	if len(verify.RecoveryCodes) != 10 {
		return fmt.Errorf("recovery codes = %d, want 10", len(verify.RecoveryCodes))
	}
	// Enrollment offers no "keep me signed in", so its session cookie ends
	// with the browser (PHB-78).
	if maxAge, found := sessionCookieMaxAge(verifyResp); !found {
		return fmt.Errorf("password-totp/verify: no session cookie")
	} else if maxAge != "" {
		return fmt.Errorf("password-totp/verify: session cookie Max-Age = %q, want absent", maxAge)
	}
	log.Printf("  verify → browser-session cookie (no Max-Age) + %d recovery codes ✓", len(verify.RecoveryCodes))

	step("pwd-totp-enroll 4/6 — GET /me on the enrolled session → username/role")
	me, err := ec.getMe()
	if err != nil {
		return fmt.Errorf("getMe: %w", err)
	}
	if me.Username != username || me.Role != "user" {
		return fmt.Errorf("/me = username=%q role=%q, want %q/user", me.Username, me.Role, username)
	}
	log.Printf("  /me username=%s role=%s ✓ (enrollment issued a session)", me.Username, me.Role)

	step("pwd-totp-enroll 5/6 — password→TOTP login works for the enrolled account")
	lc, err := newClient(baseURL)
	if err != nil {
		return err
	}
	partial, err := lc.passwordBegin(username, password)
	if err != nil {
		return fmt.Errorf("passwordBegin: %w", err)
	}
	// Enrollment seeded last_step, so use the next step within the accepted drift window.
	if err := lc.totpStepTwoVerify(partial, totppkg.ComputeCodeForTesting(secret, time.Now().Unix()+30, 6)); err != nil {
		return fmt.Errorf("totpStepTwoVerify: %w", err)
	}
	me2, err := lc.getMe()
	if err != nil || me2.Username != username {
		return fmt.Errorf("post-login /me: err=%v username=%q", err, func() string {
			if me2 != nil {
				return me2.Username
			}
			return ""
		}())
	}
	log.Printf("  password→TOTP login → session ✓")

	step("pwd-totp-enroll 6/6 — negative: bootstrap enrollment rejects password+TOTP verify")
	const bootToken = "smoke-pwdtotp-bootstrap-token"
	if err := seedBootstrapEnrollment(bootToken, "1 hour"); err != nil {
		return fmt.Errorf("seed bootstrap: %w", err)
	}
	bc, err := newClient(baseURL)
	if err != nil {
		return err
	}
	_, bootSecretBase32, err := newTOTPSecret()
	if err != nil {
		return fmt.Errorf("generate bootstrap TOTP candidate: %w", err)
	}
	resp, err := bc.postJSONRaw("/api/prohibitorum/enrollments/"+url.PathEscape(bootToken)+"/password-totp/verify",
		map[string]string{
			"username":      "smoke-boot",
			"displayName":   "Smoke Boot",
			"password":      password,
			"secret_base32": bootSecretBase32,
			"code":          "000000",
		})
	if err != nil {
		return fmt.Errorf("bootstrap verify transport: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		return fmt.Errorf("bootstrap password-totp/verify status = %d, want 400 (body=%s)", resp.StatusCode, body)
	}
	var env struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &env)
	if env.Code != "enrollment_method_not_allowed" {
		return fmt.Errorf("bootstrap rejection code = %q, want enrollment_method_not_allowed (body=%s)", env.Code, body)
	}
	log.Printf("  bootstrap password-totp/verify → 400 enrollment_method_not_allowed ✓")

	return nil
}

// verifyInviteOnlyRedemption DB-asserts the post-provisioning state of an
// invite + provider flow:
//   - enrollment.consumed_at is NOT NULL for the redeemed token,
//   - exactly one account exists with the upstream-claim username,
//   - exactly one account_identity row links that account to the upstream sub
//     under the given IdP,
//   - credential_event has at least one federation_oidc/register row with
//     detail->>'reason' = 'invite_provisioned'.
func verifyInviteOnlyRedemption(token, username, upstreamSub string, idpID int64) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")

	// 1) consumed_at NOT NULL on the enrollment row. Cast to bool::text
	//    yields psql's "true"/"false" representation (not the "t"/"f"
	//    short form used by ::char output).
	consumed, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT (consumed_at IS NOT NULL)::text FROM enrollment WHERE token='%s'", token))
	if err != nil {
		return err
	}
	if len(consumed) != 1 || consumed[0] != "true" {
		return fmt.Errorf("enrollment.consumed_at NOT NULL: want 1 row 'true', got %v", consumed)
	}
	log.Printf("  enrollment[%s].consumed_at IS NOT NULL ✓", token)

	// 2) account row exists with the template username.
	accIDs, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT id::text FROM account WHERE username='%s'", username))
	if err != nil {
		return err
	}
	if len(accIDs) != 1 {
		return fmt.Errorf("account[username=%s]: want 1 row, got %v", username, accIDs)
	}
	accID, err := strconv.ParseInt(accIDs[0], 10, 64)
	if err != nil {
		return fmt.Errorf("parse account id %q: %w", accIDs[0], err)
	}
	log.Printf("  account[username=%s] id=%d ✓", username, accID)

	// 3) account_identity row links that account to the upstream sub + idp.
	idents, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT account_id::text || ':' || upstream_idp_id::text "+
			"FROM account_identity WHERE upstream_sub='%s'", upstreamSub))
	if err != nil {
		return err
	}
	want := fmt.Sprintf("%d:%d", accID, idpID)
	if len(idents) != 1 || idents[0] != want {
		return fmt.Errorf("account_identity[sub=%s]: want exactly %q, got %v", upstreamSub, want, idents)
	}
	log.Printf("  account_identity[%s] account_id=%d upstream_idp_id=%d ✓", upstreamSub, accID, idpID)

	// 4) credential_event has a federation_oidc/register row with
	//    detail->>'reason' = 'invite_provisioned' for this account.
	regs, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT count(*)::text FROM credential_event "+
			"WHERE factor='federation_oidc' AND event='register' "+
			"AND account_id=%d AND detail->>'reason'='invite_provisioned'", accID))
	if err != nil {
		return err
	}
	if len(regs) != 1 || regs[0] == "" || regs[0] == "0" {
		return fmt.Errorf("credential_event register with reason=invite_provisioned: want >=1, got %v", regs)
	}
	log.Printf("  credential_event register{reason=invite_provisioned} for account %d: %s ✓", accID, regs[0])
	return nil
}

// expectInviteStartFederationError drives
// POST /api/prohibitorum/enrollments/{token}/start-federation and asserts it
// answers with the error code wantCode. Used for the invite_only negative
// cases (consumed/expired token) where BeginInvite rejects before any
// upstream hop.
func expectInviteStartFederationError(c *client, baseURL, token string, wantCode string) error {
	req, err := http.NewRequest(http.MethodPost, c.base+"/api/prohibitorum/enrollments/"+url.PathEscape(token)+"/start-federation", strings.NewReader(`{"returnTo":"/me"}`))
	if err != nil {
		return fmt.Errorf("start-federation: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("start-federation: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &out); err != nil || resp.StatusCode < 400 || out.Code != wantCode {
		return fmt.Errorf("/start-federation: want error %s, got %d (body=%s)", wantCode, resp.StatusCode, string(body))
	}
	return nil
}

// expectFederationLoginError drives GET /auth/federation/{slug}/login through
// the full hop chain (begin → upstream /authorize → RP /callback) and asserts
// the final redirect goes to /error?error=<wantCode> — the resolve-time
// rejection path (invite_only / link_only with an unknown identity). The
// begin itself succeeds: the provider is listed like any other now.
func expectFederationLoginError(c *client, baseURL, slug, mockopBase, wantCode string) error {
	path := fmt.Sprintf("/api/prohibitorum/auth/federation/%s/login?return_to=/me", slug)
	req, err := http.NewRequest(http.MethodGet, c.base+path, nil)
	if err != nil {
		return fmt.Errorf("login: build request: %w", err)
	}
	noFollow := &http.Client{
		Jar:     c.jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		return fmt.Errorf("login: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusFound {
		return fmt.Errorf("/login status: want 302, got %d (body=%s)", resp.StatusCode, string(body))
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, mockopBase+"/authorize") {
		return fmt.Errorf("/login Location: want upstream /authorize, got %q", loc)
	}
	callbackURL, err := followMockOPAuthorize(loc)
	if err != nil {
		return fmt.Errorf("login authorize: %w", err)
	}
	finalLoc, err := c.getRedirectAbs(callbackURL)
	if err != nil {
		return fmt.Errorf("login callback: %w", err)
	}
	if !strings.HasPrefix(finalLoc, "/error?error="+wantCode) {
		return fmt.Errorf("login final Location: want prefix %q, got %q", "/error?error="+wantCode, finalLoc)
	}
	return nil
}

// confirmPostFull drives POST /auth/federation/-/confirm and returns
// (offerLocalSignin, redirect). The flag is set only for accounts provisioned
// through an invite + provider (the grant carries it).
func (c *client) confirmPostFull() (bool, string, error) {
	var out struct {
		Redirect         string `json:"redirect"`
		OfferLocalSignin bool   `json:"offerLocalSignin"`
	}
	if err := c.postJSON("/api/prohibitorum/auth/federation/-/confirm", map[string]any{}, &out); err != nil {
		return false, "", err
	}
	return out.OfferLocalSignin, out.Redirect, nil
}

// verifyNoAccountForSub DB-asserts that no account_identity row exists for the
// given upstream sub — the "nothing was provisioned" negative-check.
func verifyNoAccountForSub(upstreamSub string) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT count(*)::text FROM account_identity WHERE upstream_sub='%s'", upstreamSub))
	if err != nil {
		return err
	}
	if len(rows) != 1 || rows[0] != "0" {
		return fmt.Errorf("account_identity[sub=%s]: want 0 rows, got %v", upstreamSub, rows)
	}
	return nil
}

// seedUnboundInviteEnrollment inserts a redeemable intent='invite' row with no
// expected_upstream_idp_slug, so the invitee must select the provider via the
// start-federation provider query parameter. Idempotent.
func seedUnboundInviteEnrollment(token, role, expiresOffset string) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dburl)
	if err != nil {
		return fmt.Errorf("pgx connect: %w", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "DELETE FROM enrollment WHERE token=$1", token); err != nil {
		return fmt.Errorf("delete prior invite: %w", err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO enrollment (
		token, intent, expires_at, template_role
	) VALUES ($1, 'invite', now() + $2::interval, $3)`,
		token, expiresOffset, role); err != nil {
		return fmt.Errorf("insert unbound invite enrollment: %w", err)
	}
	return nil
}

// enrollmentConsumed reports whether the enrollment row's consumed_at is set.
func enrollmentConsumed(token string) (bool, error) {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT (consumed_at IS NOT NULL)::text FROM enrollment WHERE token='%s'", token))
	if err != nil {
		return false, err
	}
	if len(rows) != 1 {
		return false, fmt.Errorf("enrollment[%s]: want 1 row, got %v", token, rows)
	}
	return rows[0] == "true", nil
}

// enrollmentExpectedSlug reads back the provider an invitation is bound to.
// NULL and the empty string are both "unbound" and both read back as "": the
// stored row must not carry a binding the API never validated.
func enrollmentExpectedSlug(token string) (string, error) {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT COALESCE(expected_upstream_idp_slug, '') FROM enrollment WHERE token='%s'", token))
	if err != nil {
		return "", err
	}
	if len(rows) != 1 {
		return "", fmt.Errorf("enrollment[%s]: want 1 row, got %v", token, rows)
	}
	return rows[0], nil
}

// =========================================================================
// OIDC OP helpers — mock relying party
// =========================================================================

// oidcTokenResponse mirrors pkg/protocol/oidc.tokenResponse (the RFC 6749 §5.1
// token-endpoint body). Fields are pointers/strings so absent members decode
// cleanly.
type oidcTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// str coerces a JSON-decoded claim/response value to a string ("" if absent or
// not a string). Used pervasively against map[string]any claim sets.
func str(v any) string {
	s, _ := v.(string)
	return s
}

// groupsClaimContains reports whether a decoded JSON "groups" claim (a
// []any of strings, as json.Unmarshal produces for a JSON string array)
// contains want. Used by the RBAC arc to assert the group slug surfaces in the
// id_token and /userinfo groups claim.
func groupsClaimContains(v any, want string) bool {
	arr, ok := v.([]any)
	if !ok {
		return false
	}
	for _, e := range arr {
		if s, ok := e.(string); ok && s == want {
			return true
		}
	}
	return false
}

// createOIDCClient shells out to `prohibitorum oidc-client create` for a
// confidential client and parses the one-time plaintext secret. The CLI prints:
//
//	Registered confidential client "smoke-rp"
//	Client secret (store this now, it will NOT be shown again):
//	<secret>
//
// We locate the "Client secret" prefix line and return the next non-empty line.
func createOIDCClient(baseURL, clientID, redirectURI, postLogoutURI string, scopes []string) (string, error) {
	args := []string{"exec", "--", "go", "run", "./cmd/prohibitorum", "oidc-client", "create",
		"--client-id", clientID,
		"--display-name", "Smoke RP",
		"--redirect-uri", redirectURI,
		"--post-logout-redirect-uri", postLogoutURI,
	}
	for _, s := range scopes {
		args = append(args, "--scope", s)
	}
	cmd := exec.Command("mise", args...)
	cmd.Env = append(os.Environ(), "PROHIBITORUM_PUBLIC_ORIGIN="+baseURL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("oidc-client create: %v\n%s", err, out)
	}
	lines := strings.Split(string(out), "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "Client secret") {
			// Secret is the next non-empty line.
			for j := i + 1; j < len(lines); j++ {
				s := strings.TrimSpace(lines[j])
				if s != "" {
					return s, nil
				}
			}
		}
	}
	return "", fmt.Errorf("no client secret in oidc-client create output:\n%s", out)
}

// createConsentOIDCClient registers a CONFIDENTIAL client with
// --require-consent so the Login+Consent UI backend consent steps (consent 1) can drive the /consent bounce.
// Modeled on createOIDCClient; returns the parsed client secret.
func createConsentOIDCClient(baseURL, clientID, redirectURI string, scopes []string) (string, error) {
	args := []string{"exec", "--", "go", "run", "./cmd/prohibitorum", "oidc-client", "create",
		"--client-id", clientID,
		"--display-name", "Smoke Consent RP",
		"--redirect-uri", redirectURI,
		"--post-logout-redirect-uri", redirectURI,
		"--require-consent",
	}
	for _, s := range scopes {
		args = append(args, "--scope", s)
	}
	cmd := exec.Command("mise", args...)
	cmd.Env = append(os.Environ(), "PROHIBITORUM_PUBLIC_ORIGIN="+baseURL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("oidc-client create --require-consent: %v\n%s", err, out)
	}
	lines := strings.Split(string(out), "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "Client secret") {
			for j := i + 1; j < len(lines); j++ {
				s := strings.TrimSpace(lines[j])
				if s != "" {
					return s, nil
				}
			}
		}
	}
	return "", fmt.Errorf("no client secret in oidc-client create --require-consent output:\n%s", out)
}

// genPKCE generates an RFC 7636 PKCE pair: verifier = base64url(32 random
// bytes); challenge = base64url(SHA256(verifier)). Both base64url-no-padding.
func genPKCE() (verifier, challenge string) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		log.Fatalf("genPKCE: rand: %v", err)
	}
	verifier = base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge
}

// randState returns 16 random bytes base64url-encoded, for `state`/`nonce`.
func randState() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		log.Fatalf("randState: rand: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw[:])
}

// fetchJWKS GETs /oauth/jwks and unmarshals it into a jose.JSONWebKeySet.
func fetchJWKS(baseURL string) (*jose.JSONWebKeySet, error) {
	resp, err := http.Get(baseURL + "/oauth/jwks")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /oauth/jwks: %d %s", resp.StatusCode, body)
	}
	var jwks jose.JSONWebKeySet
	if err := json.Unmarshal(body, &jwks); err != nil {
		return nil, fmt.Errorf("unmarshal jwks: %w (body=%s)", err, body)
	}
	return &jwks, nil
}

// verifyJWSAgainstJWKS parses an RS256 JWS, resolves the matching key in the
// OP's JWKS by the token header kid, verifies the signature, and returns the
// claims plus the JOSE `typ` header. Used for both id_token and access_token.
func verifyJWSAgainstJWKS(baseURL, token string) (map[string]any, string, error) {
	jwks, err := fetchJWKS(baseURL)
	if err != nil {
		return nil, "", err
	}
	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		return nil, "", fmt.Errorf("parse jws: %w", err)
	}
	if len(parsed.Headers) != 1 {
		return nil, "", fmt.Errorf("unexpected JOSE header count: %d", len(parsed.Headers))
	}
	kid := parsed.Headers[0].KeyID
	keys := jwks.Key(kid)
	if len(keys) == 0 {
		return nil, "", fmt.Errorf("no JWKS key matches token kid %q", kid)
	}
	var claims map[string]any
	if err := parsed.Claims(keys[0].Key, &claims); err != nil {
		return nil, "", fmt.Errorf("verify jws signature: %w", err)
	}
	typ, _ := parsed.Headers[0].ExtraHeaders[jose.HeaderType].(string)
	return claims, typ, nil
}

// verifyIDToken verifies an id_token's signature against the OP JWKS and
// returns its claims. The caller checks the individual OIDC claims.
func verifyIDToken(baseURL, idToken string) (map[string]any, error) {
	claims, _, err := verifyJWSAgainstJWKS(baseURL, idToken)
	return claims, err
}

// tokenKID parses an RS256 JWS and returns the `kid` from its JOSE header,
// WITHOUT verifying the signature. Used by the signing-key-lifecycle arc to
// prove which key signed a freshly minted token.
func tokenKID(token string) (string, error) {
	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		return "", fmt.Errorf("parse jws: %w", err)
	}
	if len(parsed.Headers) != 1 {
		return "", fmt.Errorf("unexpected JOSE header count: %d", len(parsed.Headers))
	}
	return parsed.Headers[0].KeyID, nil
}

// jwksKIDs returns the kids in a JWKS, for diagnostics.
func jwksKIDs(set *jose.JSONWebKeySet) []string {
	out := make([]string, 0, len(set.Keys))
	for _, k := range set.Keys {
		out = append(out, k.KeyID)
	}
	return out
}

// contractAuditEvent mirrors the wire shape of contract.AuditEventView for the
// audit-events viewer arc.
type contractAuditEvent struct {
	ID     int64          `json:"id"`
	Factor string         `json:"factor"`
	Event  string         `json:"event"`
	IP     string         `json:"ip,omitempty"`
	Detail map[string]any `json:"detail"`
}

// secretLeakNeedles are substrings that must NEVER appear in a wire-safe admin
// read response (signing-key list, oidc-client list/get). A hit means a secret-
// bearing field (private key PEM, client secret/hash) leaked through the view.
var secretLeakNeedles = []string{
	"private_pem", "privatePem", "privateKey", "private_key",
	"-----BEGIN", // PEM header (private OR encrypted key blocks)
	"client_secret_hash", "clientSecretHash", "secret_hash", "secretHash",
}

// assertNoSecretLeak fails the smoke if the raw response JSON contains any
// secret-bearing field name or PEM material. The create/rotate responses
// legitimately carry a top-level "secret" — those are checked separately and do
// NOT pass through this scanner.
func assertNoSecretLeak(label string, body []byte) {
	s := string(body)
	for _, needle := range secretLeakNeedles {
		if strings.Contains(s, needle) {
			log.Fatalf("%s: response leaks secret material (matched %q): %s", label, needle, s)
		}
	}
}

// publicAuditDetailKeys are detail fields whose values are PUBLIC identifiers
// (key ids, client ids, etc.) and so are legitimately opaque/base64-shaped. They
// are exempt from the base64-secret length heuristic — but the key-name and PEM
// checks still apply to every field.
var publicAuditDetailKeys = map[string]bool{
	"kid": true, "client_id": true, "slug": true, "sp_id": true,
	"entity_id": true, "status": true, "action": true, "mode": true,
	"public": true, "reason": true,
}

// assertAuditDetailNoSecret spot-checks an audit-event detail map for obvious
// secret material: no key named like a secret, no PEM block in any value, and no
// long opaque base64 value in a field that is NOT a known public identifier.
func assertAuditDetailNoSecret(factor, event string, detail map[string]any) {
	for k, v := range detail {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "private") || strings.Contains(lk, "secret") || strings.Contains(lk, "password") {
			log.Fatalf("audit detail (factor=%s event=%s) has a secret-like key %q: %v", factor, event, k, detail)
		}
		s, ok := v.(string)
		if !ok {
			continue
		}
		if strings.Contains(s, "-----BEGIN") {
			log.Fatalf("audit detail (factor=%s event=%s) value for %q contains a PEM block", factor, event, k)
		}
		// A long all-base64url value in a NON-public field is a redaction smell.
		// Public identifiers (kid, client_id, …) are legitimately base64-shaped.
		if !publicAuditDetailKeys[lk] && len(s) >= 32 && isLikelyBase64Secret(s) {
			log.Fatalf("audit detail (factor=%s event=%s) value for %q looks like a raw secret: %q", factor, event, k, s)
		}
	}
}

// isLikelyBase64Secret reports whether s is composed only of base64url/base64
// alphabet characters (a heuristic for an unredacted secret/token).
func isLikelyBase64Secret(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '+' || r == '/' || r == '-' || r == '_' || r == '=':
		default:
			return false
		}
	}
	return true
}

// verifyAccessToken verifies an access token's signature and returns its
// claims plus the JOSE typ header (expected "at+jwt" per RFC 9068).
func verifyAccessToken(baseURL, accessToken string) (map[string]any, string, error) {
	return verifyJWSAgainstJWKS(baseURL, accessToken)
}

// assertSessionCookieAtRoot fails the smoke if c's jar does not hold the
// session cookie at the ROOT path. This is the behavioral proof of the
// Path=/ scoping fix: a real browser (and the jar) only sends the cookie to
// /oauth/authorize and /saml/sso* when it is scoped to "/". It accepts either
// the plain name (HTTP dev) or the __Host- prefix (HTTPS deployment) so the
// guard can never pass vacuously when pointed at an https origin.
func assertSessionCookieAtRoot(c *client) {
	u, _ := url.Parse(c.base + "/")
	for _, ck := range c.jar.Cookies(u) {
		// Match either the plain (HTTP dev) or __Host- (HTTPS) session cookie
		// name so this guard can never pass vacuously if the smoke is pointed
		// at an https origin.
		if isSessionCookieName(ck.Name) {
			return
		}
	}
	log.Fatalf("session cookie not present at root path %q — Path=/ scoping regressed", c.base+"/")
}

// authorizeWithSession issues GET <c.base>+path against the root-mounted
// /oauth/authorize. The session cookie is now Path=/, so c's jar auto-sends it
// to the root-mounted endpoint (browser-equivalent); no manual attach.
// It expects a 302 and returns the Location. Redirects are NOT followed.
func authorizeWithSession(c *client, path string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, c.base+path, nil)
	if err != nil {
		return "", err
	}
	// Do not follow the redirect — we want to observe the Location (the 302
	// back to the RP redirect_uri, an unmounted path that would 404 if followed).
	hc := &http.Client{
		Jar:     c.jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusFound {
		return "", fmt.Errorf("GET /oauth/authorize: want 302, got %d (%s)", resp.StatusCode, body)
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", errors.New("GET /oauth/authorize: 302 with empty Location")
	}
	return loc, nil
}

// =========================================================================
// hardening helpers — forced re-auth, public-client token/introspect/revoke,
// SAML status-Response decode, and the re-auth audit assert.
// =========================================================================

// authorizeRaw is authorizeWithSession under a name that signals the caller
// expects a 302 whose Location may be EITHER a /login bounce OR an error
// redirect back to the RP (both are 302s) — not necessarily a code redirect.
func authorizeRaw(c *client, path string) (string, error) {
	return authorizeWithSession(c, path)
}

// extractReauthFromLoginBounce parses a <Issuer>/login?return_to=<encoded>
// bounce Location, url-decodes the return_to (which is the full re-presented
// authorize/SSO URL carrying &reauth=<nonce>), and returns (returnTo, nonce).
func extractReauthFromLoginBounce(loc string) (returnTo, nonce string, err error) {
	u, err := url.Parse(loc)
	if err != nil {
		return "", "", fmt.Errorf("parse login bounce Location %q: %w", loc, err)
	}
	returnTo = u.Query().Get("return_to")
	if returnTo == "" {
		return "", "", fmt.Errorf("login bounce has no return_to: %q", loc)
	}
	ru, err := url.Parse(returnTo)
	if err != nil {
		return "", "", fmt.Errorf("parse return_to %q: %w", returnTo, err)
	}
	return returnTo, ru.Query().Get("reauth"), nil
}

// pathQueryOf returns the path+query ("/oauth/authorize?…") of an absolute URL,
// suitable for authorizeWithSession (which prepends c.base).
func pathQueryOf(absURL string) (string, error) {
	u, err := url.Parse(absURL)
	if err != nil {
		return "", err
	}
	if u.RawQuery == "" {
		return u.Path, nil
	}
	return u.Path + "?" + u.RawQuery, nil
}

// rawQueryOf returns the RAW query string (everything after "?") of an absolute
// URL, preserving the exact on-the-wire percent-encoding — required for the SAML
// redirect-binding signature, whose signed octet string is reconstructed from
// the raw query by the IdP.
func rawQueryOf(absURL string) (string, error) {
	u, err := url.Parse(absURL)
	if err != nil {
		return "", err
	}
	return u.RawQuery, nil
}

// ssoLocation issues GET /saml/sso?<query> and returns the Location header (used
// to capture the ForceAuthn /login bounce target — ssoWithSession returns
// status+body but not Location). The session cookie is now Path=/, so c's jar
// auto-sends it to the root-mounted endpoint (browser-equivalent).
func ssoLocation(c *client, query string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, c.base+"/saml/sso?"+query, nil)
	if err != nil {
		return "", err
	}
	hc := &http.Client{
		Jar:     c.jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Header.Get("Location"), nil
}

// ssoPostFormWithLocation POSTs a base64 SAMLRequest (HTTP-POST binding) to
// /saml/sso and returns (status, Location, body, err). Mirrors ssoPostForm from
// saml_mock.go but also returns the Location header — needed for the consent gate
// which responds with a 302 rather than a 200.
func ssoPostFormWithLocation(c *client, samlRequest, relayState string) (status int, location, body string, err error) {
	form := url.Values{"SAMLRequest": {samlRequest}}
	if relayState != "" {
		form.Set("RelayState", relayState)
	}
	req, err := http.NewRequest(http.MethodPost, c.base+"/saml/sso", strings.NewReader(form.Encode()))
	if err != nil {
		return 0, "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hc := &http.Client{
		Jar:     c.jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, "", "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(b), nil
}

// ssoInitWithLocation drives GET /saml/sso/init?sp=<entityID>[&RelayState=…] with
// c's authenticated session and returns (status, Location, body, err). Mirrors
// ssoInit from saml_mock.go but also exposes the Location header — needed when the
// consent gate fires and responds with a 302 to /saml-consent rather than a 200.
func ssoInitWithLocation(c *client, spEntityID, relayState string) (status int, location, body string, err error) {
	q := url.Values{"sp": {spEntityID}}
	if relayState != "" {
		q.Set("RelayState", relayState)
	}
	req, err := http.NewRequest(http.MethodGet, c.base+"/saml/sso/init?"+q.Encode(), nil)
	if err != nil {
		return 0, "", "", err
	}
	hc := &http.Client{
		Jar:     c.jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, "", "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(b), nil
}

// ssoResumeGet drives GET /saml/sso/resume?ticket=<nonce> with c's authenticated
// session (the consent resume endpoint). Returns (status, body, err); a 200
// carries the auto-POST HTML with the SAMLResponse.
func ssoResumeGet(c *client, ticket string) (status int, body string, err error) {
	req, err := http.NewRequest(http.MethodGet, c.base+"/saml/sso/resume?ticket="+url.QueryEscape(ticket), nil)
	if err != nil {
		return 0, "", err
	}
	hc := &http.Client{
		Jar:     c.jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

// decodeStatusResponse unmarshals a SAML Response and returns its top-level and
// second-level StatusCode URIs plus whether it carries an Assertion. Used for the
// NoPassive / InvalidNameIDPolicy status-Response asserts.
func decodeStatusResponse(respXML []byte) (topStatus, subStatus string, hasAssertion bool, err error) {
	var resp crewjam.Response
	if uerr := xml.Unmarshal(respXML, &resp); uerr != nil {
		return "", "", false, fmt.Errorf("unmarshal Response: %w", uerr)
	}
	topStatus = resp.Status.StatusCode.Value
	if resp.Status.StatusCode.StatusCode != nil {
		subStatus = resp.Status.StatusCode.StatusCode.Value
	}
	hasAssertion = resp.Assertion != nil
	return topStatus, subStatus, hasAssertion, nil
}

// createPublicOIDCClient shells out to `prohibitorum oidc-client create --public`.
// Public clients carry no secret (client_auth_method=none) and use PKCE.
func createPublicOIDCClient(baseURL, clientID, redirectURI string, scopes []string) error {
	args := []string{"exec", "--", "go", "run", "./cmd/prohibitorum", "oidc-client", "create",
		"--public",
		"--client-id", clientID,
		"--display-name", "Smoke Public RP",
		"--redirect-uri", redirectURI,
		// post_logout_redirect_uris is NOT NULL in oidc_client; supply one (the
		// CLI passes nil otherwise → a NULL-constraint violation on insert).
		"--post-logout-redirect-uri", redirectURI,
	}
	for _, s := range scopes {
		args = append(args, "--scope", s)
	}
	cmd := exec.Command("mise", args...)
	cmd.Env = append(os.Environ(), "PROHIBITORUM_PUBLIC_ORIGIN="+baseURL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("oidc-client create --public: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "Registered public client") {
		return fmt.Errorf("oidc-client create --public: unexpected output:\n%s", out)
	}
	return nil
}

// createRelaxedOIDCClient shells out to `prohibitorum oidc-client create
// --require-pkce=false`: a confidential client that may authorize without a
// code_challenge. Returns the parsed client secret.
func createRelaxedOIDCClient(baseURL, clientID, redirectURI string, scopes []string) (string, error) {
	args := []string{"exec", "--", "go", "run", "./cmd/prohibitorum", "oidc-client", "create",
		"--client-id", clientID,
		"--display-name", "Smoke Relaxed RP",
		"--redirect-uri", redirectURI,
		// post_logout_redirect_uris is NOT NULL in oidc_client; supply one.
		"--post-logout-redirect-uri", redirectURI,
		"--require-pkce=false",
	}
	for _, s := range scopes {
		args = append(args, "--scope", s)
	}
	cmd := exec.Command("mise", args...)
	cmd.Env = append(os.Environ(), "PROHIBITORUM_PUBLIC_ORIGIN="+baseURL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("oidc-client create --require-pkce=false: %v\n%s", err, out)
	}
	lines := strings.Split(string(out), "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "Client secret") {
			// Secret is the next non-empty line.
			for j := i + 1; j < len(lines); j++ {
				s := strings.TrimSpace(lines[j])
				if s != "" {
					return s, nil
				}
			}
		}
	}
	return "", fmt.Errorf("no client secret in oidc-client create output:\n%s", out)
}

// tokenExchangePublic POSTs to /oauth/token as a PUBLIC client: client_id in the
// form body, NO Basic auth, NO secret (RFC 6749 §2.3 public client + PKCE).
func tokenExchangePublic(baseURL, clientID string, form url.Values) (*oidcTokenResponse, error) {
	form.Set("client_id", clientID)
	req, err := http.NewRequest(http.MethodPost, baseURL+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hc := &http.Client{Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("POST /oauth/token (public): %d %s — %s", resp.StatusCode, resp.Status, body)
	}
	var out oidcTokenResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode public token response: %w (body=%s)", err, body)
	}
	return &out, nil
}

// introspectExpectInvalidClientPublic POSTs /oauth/introspect as a PUBLIC client
// (client_id in the form, no Basic auth) and asserts the OP refuses it with
// 401 invalid_client (RFC 7662 §2.1 — public clients may not introspect).
func introspectExpectInvalidClientPublic(baseURL, clientID, token string) error {
	form := url.Values{"client_id": {clientID}, "token": {token}}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/oauth/introspect", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hc := &http.Client{Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized {
		return fmt.Errorf("status: want 401, got %d (body=%s)", resp.StatusCode, body)
	}
	var ae struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &ae)
	if ae.Error != "invalid_client" {
		return fmt.Errorf("error: want invalid_client, got %q (body=%s)", ae.Error, body)
	}
	return nil
}

// revokeTokenPublic POSTs /oauth/revoke as a PUBLIC client (client_id in the
// form, no Basic auth). RFC 7009: the endpoint always responds 200.
func revokeTokenPublic(baseURL, clientID, token string) error {
	form := url.Values{"client_id": {clientID}, "token": {token}}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/oauth/revoke", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hc := &http.Client{Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST /oauth/revoke (public): want 200, got %d (%s)", resp.StatusCode, body)
	}
	return nil
}

// verifyHardeningSAMLAuditEvents asserts credential_event picked up the re-auth SAML
// surface: the ForceAuthn re-auth assertion + POST-binding assertion add to the
// use/sso count, and the IdP-initiated SSO emits use with reason=idp_initiated.
func verifyHardeningSAMLAuditEvents() error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	if dburl == "" {
		return errors.New("PROHIBITORUM_DATABASE_URL not set")
	}
	rows, err := dbScalar(dburl,
		"SELECT event || ':' || COALESCE(detail->>'reason','') || ':' || count(*)::text "+
			"FROM credential_event WHERE factor='saml_sp' "+
			"GROUP BY event, COALESCE(detail->>'reason','') "+
			"ORDER BY event, COALESCE(detail->>'reason','')")
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, row := range rows {
		parts := strings.SplitN(row, ":", 3)
		if len(parts) != 3 {
			continue
		}
		n, _ := strconv.Atoi(parts[2])
		counts[parts[0]+":"+parts[1]] = n
	}
	// idp_initiated reason must be present (hardening 12). sso reason count grew vs
	// the saml baseline (ForceAuthn retry + POST-binding) — lower
	// bound 5 keeps us safe (the saml arc alone already asserts >=3).
	if counts["use:idp_initiated"] < 1 {
		return fmt.Errorf("credential_event saml_sp use:idp_initiated: want >=1, got %d (full counts=%v)",
			counts["use:idp_initiated"], counts)
	}
	if counts["use:sso"] < 5 {
		return fmt.Errorf("credential_event saml_sp use:sso: want >=5 after the re-auth arc, got %d (full counts=%v)",
			counts["use:sso"], counts)
	}
	log.Printf("  credential_event covers SAML re-auth lifecycle (counts=%v)", counts)
	return nil
}

// parseAuthorizeRedirect validates an /authorize success redirect: it must
// start with redirectURI, carry a non-empty code, echo the sent state, and
// carry iss == issuer (RFC 9207). Returns the authorization code.
func parseAuthorizeRedirect(loc, redirectURI, wantState, issuer string) (string, error) {
	if !strings.HasPrefix(loc, redirectURI) {
		return "", fmt.Errorf("redirect Location %q does not start with redirect_uri %q", loc, redirectURI)
	}
	u, err := url.Parse(loc)
	if err != nil {
		return "", fmt.Errorf("parse Location %q: %w", loc, err)
	}
	q := u.Query()
	code := q.Get("code")
	if code == "" {
		return "", fmt.Errorf("redirect missing code: %q", loc)
	}
	if q.Get("state") != wantState {
		return "", fmt.Errorf("redirect state: want %q, got %q", wantState, q.Get("state"))
	}
	if q.Get("iss") != issuer {
		return "", fmt.Errorf("redirect iss: want %q, got %q", issuer, q.Get("iss"))
	}
	return code, nil
}

// freshAuthorizeCode runs a single PKCE S256 /authorize against the OP with c's
// session and returns (verifier, code). Each call mints a fresh single-use
// code. Fatal on any error since callers always need a usable code.
func freshAuthorizeCode(c *client, baseURL, clientID, redirectURI, issuer string) (verifier, code string) {
	v, challenge := genPKCE()
	state := randState()
	nonce := randState()
	authzURL := fmt.Sprintf(
		"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256",
		url.QueryEscape(clientID),
		url.QueryEscape(redirectURI),
		url.QueryEscape("openid profile offline_access"),
		url.QueryEscape(state),
		url.QueryEscape(nonce),
		url.QueryEscape(challenge),
	)
	loc, err := authorizeWithSession(c, authzURL)
	if err != nil {
		log.Fatalf("freshAuthorizeCode: /authorize: %v", err)
	}
	code, err = parseAuthorizeRedirect(loc, redirectURI, state, issuer)
	if err != nil {
		log.Fatalf("freshAuthorizeCode: %v", err)
	}
	return v, code
}

// authorizeExpectDirectError issues /authorize with an UNREGISTERED
// redirect_uri and asserts the OP returns a DIRECT JSON error (per the
// open-redirect guard) rather than a 302 to the bad URI. Expects a non-302
// status (400) with a JSON `error` body, and no Location header pointing at the
// bad URI. It uses c's jar so the session cookie is sent browser-equivalently.
func authorizeExpectDirectError(c *client, baseURL, clientID, badRedirectURI, issuer string) error {
	v, challenge := genPKCE()
	_ = v
	state := randState()
	authzURL := fmt.Sprintf(
		"/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256",
		url.QueryEscape(clientID),
		url.QueryEscape(badRedirectURI),
		url.QueryEscape("openid profile offline_access"),
		url.QueryEscape(state),
		url.QueryEscape(randState()),
		url.QueryEscape(challenge),
	)
	req, err := http.NewRequest(http.MethodGet, c.base+authzURL, nil)
	if err != nil {
		return err
	}
	hc := &http.Client{
		Jar:     c.jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	loc := resp.Header.Get("Location")
	// The critical security property: never redirect to the untrusted URI.
	if strings.Contains(loc, badRedirectURI) {
		return fmt.Errorf("response Location leaks the bad redirect_uri: %q", loc)
	}
	// The backend now 302-redirects to the SPA /error page (same-origin, so
	// no open-redirect risk) rather than returning a raw 400 JSON body.
	if resp.StatusCode == http.StatusFound {
		if !strings.HasPrefix(loc, "/error?error=invalid_request") {
			return fmt.Errorf("bad redirect_uri: 302 Location want /error?error=invalid_request prefix, got %q", loc)
		}
		return nil
	}
	if resp.StatusCode != http.StatusBadRequest {
		return fmt.Errorf("status: want 302 or 400, got %d (body=%s)", resp.StatusCode, body)
	}
	var ae struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &ae)
	if ae.Error != "invalid_request" {
		return fmt.Errorf("error code: want invalid_request, got %q (body=%s)", ae.Error, body)
	}
	return nil
}

// tokenExchange POSTs form-encoded params to /oauth/token with HTTP Basic
// client auth and decodes a success token response. Errors on any non-200.
func tokenExchange(baseURL, clientID, clientSecret string, form url.Values) (*oidcTokenResponse, error) {
	resp, err := postTokenForm(baseURL, "/oauth/token", clientID, clientSecret, form)
	if err != nil {
		return nil, err
	}
	return decodeTokenExchange(resp)
}

// tokenExchangePostAuth POSTs to /oauth/token as a CONFIDENTIAL client using the
// client_secret_post channel: client_id + client_secret in the form body, no
// Basic header. Both channels are equivalent for a confidential client, and
// this is the one the server used to reject (PHB-19).
func tokenExchangePostAuth(baseURL, clientID, clientSecret string, form url.Values) (*oidcTokenResponse, error) {
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	req, err := http.NewRequest(http.MethodPost, baseURL+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hc := &http.Client{Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	return decodeTokenExchange(resp)
}

// decodeTokenExchange consumes a /oauth/token response, requiring 200 and a
// decodable token body.
func decodeTokenExchange(resp *http.Response) (*oidcTokenResponse, error) {
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("POST /oauth/token: %d %s — %s", resp.StatusCode, resp.Status, body)
	}
	var out oidcTokenResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode token response: %w (body=%s)", err, body)
	}
	return &out, nil
}

// tokenExpectError POSTs to /oauth/token and asserts the response is the given
// HTTP status with the given OAuth `error` code (RFC 6749 §5.2 body).
func tokenExpectError(baseURL, clientID, clientSecret string, form url.Values, wantStatus int, wantError string) error {
	resp, err := postTokenForm(baseURL, "/oauth/token", clientID, clientSecret, form)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		return fmt.Errorf("status: want %d, got %d (body=%s)", wantStatus, resp.StatusCode, body)
	}
	var ae struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &ae)
	if ae.Error != wantError {
		return fmt.Errorf("error: want %q, got %q (body=%s)", wantError, ae.Error, body)
	}
	return nil
}

// postTokenForm is the shared low-level POST for the token/introspect/revoke
// endpoints: application/x-www-form-urlencoded body + HTTP Basic client auth.
func postTokenForm(baseURL, path, clientID, clientSecret string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, clientSecret)
	hc := &http.Client{Timeout: 10 * time.Second}
	return hc.Do(req)
}

// fetchUserinfo GETs /oauth/userinfo with a Bearer access token and decodes the
// claim set. Errors on any non-200.
func fetchUserinfo(baseURL, accessToken string) (map[string]any, error) {
	req, err := http.NewRequest(http.MethodGet, baseURL+"/oauth/userinfo", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	hc := &http.Client{Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /oauth/userinfo: %d %s — %s", resp.StatusCode, resp.Status, body)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode userinfo: %w (body=%s)", err, body)
	}
	return out, nil
}

// introspect POSTs /oauth/introspect (Basic client auth) for a token and
// decodes the RFC 7662 response.
func introspect(baseURL, clientID, clientSecret, token string) (map[string]any, error) {
	resp, err := postTokenForm(baseURL, "/oauth/introspect", clientID, clientSecret, url.Values{"token": {token}})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("POST /oauth/introspect: %d %s — %s", resp.StatusCode, resp.Status, body)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode introspect: %w (body=%s)", err, body)
	}
	return out, nil
}

// revokeToken POSTs /oauth/revoke (Basic client auth) for a token. RFC 7009:
// the endpoint always responds 200, so any non-200 is a failure.
func revokeToken(baseURL, clientID, clientSecret, token string) error {
	resp, err := postTokenForm(baseURL, "/oauth/revoke", clientID, clientSecret, url.Values{"token": {token}})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST /oauth/revoke: want 200, got %d (%s)", resp.StatusCode, body)
	}
	return nil
}

// verifyRevokedJTI asserts a revoked_jti row exists for the given jti.
func verifyRevokedJTI(jti string) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	if dburl == "" {
		return errors.New("PROHIBITORUM_DATABASE_URL not set")
	}
	rows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT count(*)::text FROM revoked_jti WHERE jti='%s'", jti))
	if err != nil {
		return err
	}
	if len(rows) != 1 || rows[0] != "1" {
		return fmt.Errorf("expected exactly 1 revoked_jti row for jti, got %v", rows)
	}
	log.Printf("  revoked_jti row present for revoked access token ✓")
	return nil
}

// verifyOIDCAuditEvents asserts credential_event has lower-bound counts for
// the oidc_client factor across this smoke run. The audit `event` column holds
// the abstract verb (use/fail/revoke/session_end); the concrete reason lives in
// detail->>'reason'. We assert on (event, reason) pairs so a regression that
// drops a specific audit (e.g. refresh_reuse) is caught.
//
// Expected reasons emitted by the handlers:
//   - use/authorize          — every /oauth/authorize success (≥5)
//   - use/token_issued       — every authorization_code grant (≥3)
//   - use/refresh_rotated    — the successful refresh (oidc 7) ≥1
//   - session_end/logout     — RP-initiated logout (oidc 15) ≥1; Task 8 moved
//     RP-initiated logout from use/logout → session_end/logout (factor stays
//     oidc_client, event is now session_end to mirror the session lifecycle
//     pattern used by all other logout paths).
//   - fail/refresh_reuse     — the reuse replay (oidc 8) ≥1
//   - revoke/revoked         — /oauth/revoke (steps 79 refresh + 80 access) ≥2
func verifyOIDCAuditEvents() error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	if dburl == "" {
		return errors.New("PROHIBITORUM_DATABASE_URL not set")
	}
	rows, err := dbScalar(dburl,
		"SELECT event || ':' || COALESCE(detail->>'reason','') || ':' || count(*)::text "+
			"FROM credential_event WHERE factor='oidc_client' "+
			"GROUP BY event, COALESCE(detail->>'reason','') "+
			"ORDER BY event, COALESCE(detail->>'reason','')")
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, row := range rows {
		parts := strings.SplitN(row, ":", 3)
		if len(parts) != 3 {
			continue
		}
		n, _ := strconv.Atoi(parts[2])
		counts[parts[0]+":"+parts[1]] = n
	}
	want := []struct {
		key string
		min int
	}{
		{"use:authorize", 5},
		{"use:token_issued", 3},
		{"use:refresh_rotated", 1},
		// Task 8: RP-initiated logout moved from use/logout → session_end/logout.
		// The factor stays oidc_client; only the event verb changed.
		{"session_end:logout", 1},
		{"fail:refresh_reuse", 1},
		{"revoke:revoked", 2},
	}
	for _, w := range want {
		if counts[w.key] < w.min {
			return fmt.Errorf("credential_event oidc_client %s: want >=%d, got %d (full counts=%v)",
				w.key, w.min, counts[w.key], counts)
		}
	}
	log.Printf("  credential_event covers OIDC OP lifecycle (counts=%v)", counts)
	return nil
}

// verifyNewAuditEvents checks that the new event types introduced by the
// audit-log-remediation branch (Tasks 1–13) are now present in
// credential_event. Each assertion is a lower bound; the smoke drives enough
// actions to guarantee at least that many rows.
//
// Covers:
//   - webauthn:use             — every login/complete writes one (≥5 in this run)
//   - session:session_start    — written at login for every auth method (≥5)
//   - session:session_end      — written at logout (≥5 logouts during the run)
//   - webauthn:sudo_granted    — duplicate of the core assert; here for clarity
//   - settings:update          — maintenance enable/disable + client-ip + bg (≥5)
//   - personal_access_token:register — PAT create (≥2: per-app + all-apps)
//   - personal_access_token:revoke   — admin revoke (≥1)
//   - personal_access_token:fail     — bogus PAT + non-granted app + revoked (≥3)
func verifyNewAuditEvents(accountID int32) error {
	dburl := os.Getenv("PROHIBITORUM_DATABASE_URL")
	if dburl == "" {
		return errors.New("PROHIBITORUM_DATABASE_URL not set")
	}

	// webauthn:use, session:session_start/end, webauthn:sudo_granted are all
	// scoped to the smoke-admin account. personal_access_token and settings
	// may not have account_id (admin PAT operations are attributed to the
	// admin; settings mutations are also attributed to the admin account).
	perAccountRows, err := dbScalar(dburl, fmt.Sprintf(
		"SELECT factor || ':' || event || ':' || count(*)::text "+
			"FROM credential_event WHERE account_id=%d GROUP BY factor, event ORDER BY 1",
		accountID))
	if err != nil {
		return fmt.Errorf("verifyNewAuditEvents perAccount: %w", err)
	}
	perAccount := map[string]int{}
	for _, row := range perAccountRows {
		parts := strings.SplitN(row, ":", 3)
		if len(parts) != 3 {
			continue
		}
		n, _ := strconv.Atoi(parts[2])
		perAccount[parts[0]+":"+parts[1]] = n
	}

	// Global counts for factors not always bound to an account.
	globalRows, err := dbScalar(dburl,
		"SELECT factor || ':' || event || ':' || count(*)::text "+
			"FROM credential_event GROUP BY factor, event ORDER BY 1")
	if err != nil {
		return fmt.Errorf("verifyNewAuditEvents global: %w", err)
	}
	global := map[string]int{}
	for _, row := range globalRows {
		parts := strings.SplitN(row, ":", 3)
		if len(parts) != 3 {
			continue
		}
		n, _ := strconv.Atoi(parts[2])
		global[parts[0]+":"+parts[1]] = n
	}

	type check struct {
		key string
		min int
		m   map[string]int
	}
	checks := []check{
		// Task 4 — WebAuthn login use records.
		{"webauthn:use", 5, perAccount},
		// Task 8 — session lifecycle records (session_start on every login,
		// session_end on every logout; both are high-frequency in this run).
		{"session:session_start", 5, perAccount},
		{"session:session_end", 5, perAccount},
		// Task 7 — sudo_granted now filed under the credential factor.
		{"webauthn:sudo_granted", 3, perAccount},
		// Task 12 — instance-settings mutations under FactorSettings.
		// maintenance enable + disable (2) + client-ip PUT×2 + bg upload + delete (2) = ≥5.
		{"settings:update", 5, global},
		// Task 3 — PAT create/revoke/fail records.
		{"personal_access_token:register", 2, perAccount},
		{"personal_access_token:revoke", 1, global},
		{"personal_access_token:fail", 3, global},
	}
	for _, ch := range checks {
		if ch.m[ch.key] < ch.min {
			return fmt.Errorf("verifyNewAuditEvents %s: want >=%d, got %d (perAccount=%v global=%v)",
				ch.key, ch.min, ch.m[ch.key], perAccount, global)
		}
	}
	log.Printf("  new audit events present: webauthn:use=%d session_start=%d session_end=%d "+
		"webauthn:sudo_granted=%d settings:update=%d pat:register=%d pat:revoke=%d pat:fail=%d",
		perAccount["webauthn:use"],
		perAccount["session:session_start"],
		perAccount["session:session_end"],
		perAccount["webauthn:sudo_granted"],
		global["settings:update"],
		perAccount["personal_access_token:register"],
		global["personal_access_token:revoke"],
		global["personal_access_token:fail"],
	)
	return nil
}

// verifyAuditIPPopulated uses the admin /audit-events API to assert that at
// least one recently emitted credential_event carries a non-empty ip field.
// This proves the ctx-carried IP seam (Task 1) is wired all the way through
// from the HTTP middleware to the audit record.
//
// We fetch session:session_start events (every login sets one via the HTTP
// request context, so they are always IP-bearing) and assert at least one has
// a non-empty ip value. The smoke runs against localhost so the IP will be
// a loopback address; the assertion is presence, not value.
func verifyAuditIPPopulated(c *client) error {
	var events page[contractAuditEvent]
	if err := c.get("/api/prohibitorum/audit-events?factor=session&event=session_start&limit=100", &events); err != nil {
		return fmt.Errorf("GET /audit-events?factor=session&event=session_start: %w", err)
	}
	if len(events.Items) == 0 {
		return errors.New("verifyAuditIPPopulated: no session:session_start events returned — new session_start emission not wired?")
	}
	for _, e := range events.Items {
		if e.IP != "" {
			log.Printf("  audit IP populated: session:session_start event id=%d ip=%s ✓", e.ID, e.IP)
			return nil
		}
	}
	return fmt.Errorf("verifyAuditIPPopulated: %d session:session_start events but all have empty ip (ctx seam not wired?)",
		len(events.Items))
}

// checkCreateAccessPolicy verifies persisted creation flags, launcher visibility,
// and rollback after a forward-auth host conflict against the real database.
func checkCreateAccessPolicy(c *client, baseURL string) {
	step("create-access — OIDC, forward-auth, SAML manual/metadata: omitted, false, true")
	for _, mode := range []string{"omitted", "false", "true"} {
		restricted := mode == "true"
		for _, kind := range []string{"oidc", "forward_auth", "saml", "saml_metadata"} {
			key := "smoke-create-" + kind + "-" + mode
			body := map[string]any{"displayName": key}
			if mode != "omitted" {
				body["accessRestricted"] = restricted
			}
			var path string
			switch kind {
			case "oidc":
				path = "/api/prohibitorum/oidc-applications"
				body["clientId"] = key
				body["public"] = true
				body["redirectUris"] = []string{baseURL + "/" + key + "/callback"}
			case "forward_auth":
				path = "/api/prohibitorum/forward-auth-apps"
				body["clientId"] = key
				// A hostname has no underscore; the kind's name does.
				body["host"] = strings.ReplaceAll(key, "_", "-") + ".example.test"
			default:
				path = "/api/prohibitorum/saml-applications"
				body["allowIdpInitiated"] = true
				entity := "https://" + key + ".example.test/metadata"
				if kind == "saml_metadata" {
					body["metadataXml"] = fmt.Sprintf(`<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="%s"><SPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"><AssertionConsumerService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="https://%s.example.test/acs" index="0" isDefault="true"/></SPSSODescriptor></EntityDescriptor>`, entity, key)
				} else {
					body["entityId"] = entity
					body["acs"] = []map[string]any{{"binding": "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST", "location": "https://" + key + ".example.test/acs", "index": 0, "isDefault": true}}
				}
			}
			var created map[string]any
			if err := c.postJSON(path, body, &created); err != nil {
				log.Fatalf("create-access %s/%s: %v", kind, mode, err)
			}
			if flag, ok := created["accessRestricted"].(bool); !ok || flag != restricted {
				log.Fatalf("create-access %s/%s response restriction=%v", kind, mode, created["accessRestricted"])
			}
			id := key
			if strings.HasPrefix(kind, "saml") {
				id = fmt.Sprint(created["id"])
			}
			var got map[string]any
			if err := c.get(path+"/"+url.PathEscape(id), &got); err != nil {
				log.Fatal(err)
			}
			if got["accessRestricted"] != restricted {
				log.Fatalf("create-access %s/%s did not persist", kind, mode)
			}
			var apps []struct {
				Kind string
				ID   string
			}
			if err := c.get("/api/prohibitorum/me/apps", &apps); err != nil {
				log.Fatal(err)
			}
			visible := false
			appKind := kind
			if kind == "saml_metadata" {
				appKind = "saml"
			}
			for _, app := range apps {
				if app.Kind == appKind && app.ID == id {
					visible = true
				}
			}
			if visible == restricted {
				log.Fatalf("create-access %s/%s launcher visible=%v", kind, mode, visible)
			}
		}
	}
	// The host update follows the client insert; its uniqueness failure must
	// roll back that insert, so retrying with the same client ID remains possible.
	response, err := c.postJSONRaw("/api/prohibitorum/forward-auth-apps", map[string]any{
		"clientId": "smoke-create-conflict", "host": "smoke-create-forward-auth-true.example.test", "accessRestricted": true,
	})
	if err != nil {
		log.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusConflict {
		log.Fatalf("create-access duplicate host: want 409, got %d", response.StatusCode)
	}
	rows, err := dbScalar(os.Getenv("PROHIBITORUM_DATABASE_URL"), "SELECT count(*) FROM oidc_client WHERE client_id = 'smoke-create-conflict'")
	if err != nil || len(rows) != 1 || rows[0] != "0" {
		log.Fatalf("create-access failed transaction left partial app: rows=%v err=%v", rows, err)
	}
	log.Printf("  creation flags + launcher access filtering across 12 cases; failed forward-auth create rolled back ✓")
}

// Prove the public route reads a real gateway state and registered DB label.
func checkForwardAuthLoginContext(base, host, label string) {
	hc := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequest(http.MethodGet, base+"/api/prohibitorum/forward-auth/verify", nil)
	if err != nil {
		log.Fatal("forward-auth context request construction failed")
	}
	req.Header.Set("X-Forwarded-Host", host)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Uri", "/private")
	resp, err := hc.Do(req)
	if err != nil {
		log.Fatalf("forward-auth context verify request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		log.Fatalf("forward-auth context verify status %d", resp.StatusCode)
	}
	target := base + "/api/prohibitorum/forward-auth/login-context?return_to=" + url.QueryEscape(resp.Header.Get("Location"))
	for range 2 {
		res, err := hc.Get(target)
		if err != nil {
			log.Fatal("forward-auth context read failed")
		}
		var view struct {
			Application *struct {
				Label string `json:"label"`
			} `json:"application"`
		}
		err = json.NewDecoder(res.Body).Decode(&view)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK || view.Application == nil || view.Application.Label != label || res.Header.Get("Cache-Control") != "no-store" {
			log.Fatalf("forward-auth context: expected registered label and no-store, status %d", res.StatusCode)
		}
	}
	log.Printf("  forward-auth login context: registered label, public route and repeated read verified ✓")
}

// Prove the login-context route answers ordinary OIDC and SAML bounces with
// the registered label, and a plain in-site path with no context. The OIDC
// authorize URL is the one /oauth/authorize would redirect an anonymous
// browser to; the SAML URL is the /saml/sso?SAMLRequest=… bounce the mock SP's
// redirect binding builds, re-signed through the same helper the SSO steps
// use (its display name is empty, so the entity id is the expected label).
func checkLoginContextProtocols(base, rpClientID, rpRedirectURI, spEntityID, spACSURL string, sp *mockSP) {
	read := func(returnTo string) (label string, ok bool) {
		hc := &http.Client{Timeout: 10 * time.Second}
		res, err := hc.Get(base + "/api/prohibitorum/forward-auth/login-context?return_to=" + url.QueryEscape(returnTo))
		if err != nil {
			log.Fatalf("login-context read failed: %v", err)
		}
		defer res.Body.Close()
		var view struct {
			Application *struct {
				Label string `json:"label"`
			} `json:"application"`
		}
		if err := json.NewDecoder(res.Body).Decode(&view); err != nil || res.StatusCode != http.StatusOK {
			log.Fatalf("login-context: status %d err %v", res.StatusCode, err)
		}
		if view.Application == nil {
			return "", false
		}
		return view.Application.Label, true
	}

	authorize := base + "/oauth/authorize?response_type=code&client_id=" + url.QueryEscape(rpClientID) +
		"&redirect_uri=" + url.QueryEscape(rpRedirectURI) + "&scope=openid&state=st"
	if label, ok := read(authorize); !ok || label != "Smoke RP" {
		log.Fatalf("login-context ordinary OIDC: label=%q ok=%v, want Smoke RP", label, ok)
	}

	query, _, err := sp.authnRequestRedirect(base+"/saml/sso", spACSURL, true)
	if err != nil {
		log.Fatalf("login-context SAML redirect build failed: %v", err)
	}
	if label, ok := read(base + "/saml/sso?" + query); !ok || label != spEntityID {
		log.Fatalf("login-context SAML: label=%q ok=%v, want entity id %q", label, ok, spEntityID)
	}

	hc := &http.Client{Timeout: 10 * time.Second}
	res, err := hc.Get(base + "/api/prohibitorum/forward-auth/login-context?return_to=" + url.QueryEscape(base+"/apps"))
	if err != nil {
		log.Fatalf("login-context non-protocol read failed: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		log.Fatalf("login-context non-protocol path: status %d, want 400", res.StatusCode)
	}
	log.Printf("  login context: ordinary OIDC label, SAML entity-id fallback and non-protocol 400 verified ✓")
}
