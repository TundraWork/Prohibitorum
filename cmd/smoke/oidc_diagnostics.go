package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"
	"prohibitorum/cmd/smoke/mockop"
)

func smokeOIDCDiagnostics(admin *client, base string, op *mockop.Server) error {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("PROHIBITORUM_DATABASE_URL"))
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	var accountsBefore, identitiesBefore int64
	if err := conn.QueryRow(ctx, "SELECT (SELECT count(*) FROM account),(SELECT count(*) FROM account_identity)").Scan(&accountsBefore, &identitiesBefore); err != nil {
		return err
	}
	meBefore, err := admin.getMe()
	if err != nil {
		return err
	}
	baseURL, _ := url.Parse(base)
	cookiesBefore := fmt.Sprint(admin.jar.Cookies(baseURL))
	op.SetClaims("diagnostic-only-subject", "diagnostic-only@example.com", true, "diagnostic-only-user", "Diagnostic Only")
	const path = "/api/prohibitorum/identity-providers/mockop"
	effectiveReq, _ := http.NewRequest(http.MethodGet, base+path+"/effective-config", nil)
	var effective struct {
		CallbackURL string
		Fields      map[string]any
	}
	if err := admin.do(effectiveReq, &effective); err != nil {
		return err
	}
	expectedCallback := base + "/api/prohibitorum/auth/federation/mockop/test/callback"
	responseType, _ := effective.Fields["responseType"].(map[string]any)
	if effective.CallbackURL != expectedCallback || len(effective.Fields) != 9 || responseType["value"] != "code" {
		return fmt.Errorf("unexpected effective config")
	}
	var start struct{ ID, AuthorizationURL string }
	if err := admin.postJSON(path+"/tests", nil, &start); err != nil {
		return err
	}
	authorization, err := url.Parse(start.AuthorizationURL)
	if err != nil {
		return err
	}
	if authorization.Query().Get("redirect_uri") != expectedCallback {
		return fmt.Errorf("test reused normal callback")
	}
	callback, err := followMockOPAuthorize(start.AuthorizationURL)
	if err != nil {
		return err
	}
	// Normal login state cannot enter the test callback namespace.
	wrong := base + "/api/prohibitorum/auth/federation/mockop/test/callback?state=normal-flow&code=x"
	response, err := admin.hc.Get(wrong)
	if err != nil {
		return err
	}
	response.Body.Close()
	if response.StatusCode < 400 {
		return fmt.Errorf("test callback accepted ordinary state")
	}

	callbackURL, _ := url.Parse(callback)
	normalCallback := base + "/api/prohibitorum/auth/federation/mockop/callback?" + callbackURL.RawQuery
	normalDestination, normalErr := admin.getRedirectAbs(normalCallback)
	if normalErr != nil || !strings.Contains(normalDestination, "federation_state_invalid") {
		return fmt.Errorf("normal callback accepted test state")
	}
	destination, err := admin.getRedirectAbs(callback)
	if err != nil {
		return err
	}
	u, err := url.Parse(destination)
	if err != nil {
		return err
	}
	if len(u.Query()) != 1 || u.Query().Get("test") != start.ID || strings.Contains(destination, "code=") {
		return fmt.Errorf("callback exposed data")
	}
	type document struct {
		JSON string `json:"json"`
	}
	var result struct {
		Status   string
		Stages   []map[string]any
		Identity *struct {
			Subject struct{ Value any }
		}
		IDToken  *document `json:"idToken"`
		UserInfo *document `json:"userinfo"`
	}
	if err := admin.postJSON(path+"/tests/"+start.ID+"/complete", nil, &result); err != nil {
		return err
	}
	if result.Status != "succeeded" || result.Identity == nil || result.Identity.Subject.Value != "diagnostic-only-subject" || len(result.Stages) != 6 {
		return fmt.Errorf("diagnostic result: status=%s stages=%d", result.Status, len(result.Stages))
	}
	if result.IDToken == nil || !strings.Contains(result.IDToken.JSON, `"sub":"diagnostic-only-subject"`) || result.UserInfo == nil || !strings.Contains(result.UserInfo.JSON, `"sub":"diagnostic-only-subject"`) {
		return fmt.Errorf("diagnostic result lacks the ID token or UserInfo document")
	}
	// The repeat and the read both come from the stored result, which is what
	// the dashboard shows; decode each afresh so a field lost in storage is
	// not masked by the first response.
	result.Identity = nil
	if err := admin.postJSON(path+"/tests/"+start.ID+"/complete", nil, &result); err != nil {
		return err
	}
	if result.Status != "succeeded" || result.Identity == nil || result.Identity.Subject.Value != "diagnostic-only-subject" {
		return fmt.Errorf("repeated complete lost the mapped identity")
	}
	result.Identity = nil
	readReq, _ := http.NewRequest(http.MethodGet, base+path+"/tests/"+start.ID, nil)
	if err := admin.do(readReq, &result); err != nil {
		return err
	}
	if result.Status != "succeeded" || result.Identity == nil || result.Identity.Subject.Value != "diagnostic-only-subject" {
		return fmt.Errorf("result not durable")
	}
	wire, _ := json.Marshal(result)
	for _, forbidden := range []string{"access_token", "refresh_token", "raw_id_token", "client_secret", "code_verifier", "eyJ"} {
		if strings.Contains(string(wire), forbidden) {
			return fmt.Errorf("diagnostic exposed %s", forbidden)
		}
	}
	var accountsAfter, identitiesAfter int64
	if err := conn.QueryRow(ctx, "SELECT (SELECT count(*) FROM account),(SELECT count(*) FROM account_identity)").Scan(&accountsAfter, &identitiesAfter); err != nil {
		return err
	}
	if accountsBefore != accountsAfter || identitiesBefore != identitiesAfter {
		return fmt.Errorf("diagnostic changed accounts or identities")
	}
	meAfter, err := admin.getMe()
	if err != nil {
		return err
	}
	if meBefore.ID != meAfter.ID {
		return fmt.Errorf("diagnostic changed admin session")
	}
	// Only the separate test binding cookie (host-only in this HTTPS
	// deployment) can be added; existing session cookies remain
	// byte-identical.
	for _, cookie := range admin.jar.Cookies(baseURL) {
		if cookie.Name != "__Host-prohibitorum_oidc_test" && !strings.Contains(cookiesBefore, cookie.String()) {
			return fmt.Errorf("diagnostic changed session cookie")
		}
	}
	log.Printf("  effective config + separate callback + exchange + repeat/read: no account/identity writes, admin session unchanged ✓")
	return nil
}

// smokeOIDCDiagnosticsErrorCallback delivers the mock OP's front-channel
// error redirect (error + error_description) to the test callback and checks
// that the stored result quotes the description to the administrator.
func smokeOIDCDiagnosticsErrorCallback(admin *client, base string, op *mockop.Server) error {
	const path = "/api/prohibitorum/identity-providers/mockop"
	var start struct{ ID, AuthorizationURL string }
	if err := admin.postJSON(path+"/tests", nil, &start); err != nil {
		return err
	}
	// The mock OP's single-shot failure hook: the authorize redirect carries
	// error/error_description instead of a code, exactly as Microsoft's
	// AADSTS redirects do.
	op.FailWithError("invalid_request", "AADSTS9002346: Application 'mock-client' is configured for use by Microsoft Account users only.")
	callback, err := followMockOPAuthorize(start.AuthorizationURL)
	if err != nil {
		return err
	}
	destination, err := admin.getRedirectAbs(callback)
	if err != nil {
		return err
	}
	u, err := url.Parse(destination)
	if err != nil {
		return err
	}
	if u.Query().Get("test") != start.ID || strings.Contains(destination, "error_description") {
		return fmt.Errorf("error callback redirect carried more than the test id: %s", destination)
	}
	var result struct {
		Status string
		Stages []struct {
			Name             string
			Status           string
			ErrorDescription string `json:"errorDescription"`
		}
	}
	readReq, _ := http.NewRequest(http.MethodGet, base+path+"/tests/"+start.ID, nil)
	if err := admin.do(readReq, &result); err != nil {
		return err
	}
	if result.Status != "failed" || len(result.Stages) == 0 {
		return fmt.Errorf("error result: status=%s stages=%d", result.Status, len(result.Stages))
	}
	var failedStage *struct {
		Name             string
		Status           string
		ErrorDescription string `json:"errorDescription"`
	}
	for i := range result.Stages {
		if result.Stages[i].Name == "callback" {
			failedStage = &result.Stages[i]
		}
	}
	if failedStage == nil || failedStage.Status != "failed" || !strings.HasPrefix(failedStage.ErrorDescription, "AADSTS9002346:") {
		return fmt.Errorf("callback stage lost the provider's error_description: %+v", failedStage)
	}
	log.Printf("  error callback kept the provider's error_description for the admin ✓")
	return nil
}
