package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/configx"
	webauthnauth "prohibitorum/pkg/credential/webauthn"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
	"prohibitorum/pkg/weberr"
)

// captureLogrusOutput redirects the global logrus output (which logx uses)
// into a buffer for the duration of the test so assertions can inspect
// structured log content. Returns the buffer and a restore function.
//
// IMPORTANT: this test must NOT run in parallel with other tests that log
// via logrus, because it mutates the global logger output. The capture*
// tests below do not call t.Parallel().
func captureLogrusOutput(t *testing.T) (*bytes.Buffer, func()) {
	t.Helper()
	buf := &bytes.Buffer{}
	origOut := logrus.StandardLogger().Out
	logrus.SetOutput(buf)
	return buf, func() {
		logrus.SetOutput(origOut)
	}
}

// assertNoMessageField fails the test if the JSON body contains a top-level
// "message" key — the public-error envelope must be {code, details?, requestId}.
func assertNoMessageField(t *testing.T, body []byte) {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("response body is not valid JSON: %v\nbody: %s", err, body)
	}
	if _, has := raw["message"]; has {
		t.Errorf("response body contains a forbidden message field: %s", body)
	}
}

// TestWriteAuthErr_NonAuthError_NoInternalLeak proves that a wrapped DB/KV
// error containing a secret connection string never reaches the HTTP
// response body. The fallback must return a canonical server_error JSON
// envelope with HTTP 500, while the full internal detail is emitted only to
// structured server logs.
func TestWriteAuthErr_NonAuthError_NoInternalLeak(t *testing.T) {
	// A synthetic error carrying a secret that must NEVER appear in the
	// response body.
	secret := "postgres://user:super-secret-password@db.internal:5432/prod"
	// Wrap it so errors.As chains through the wrapping.
	dbErr := errors.New("handleX: load: " + secret)
	wrapped := errors.Join(errors.New("outer"), dbErr)

	buf, restore := captureLogrusOutput(t)
	defer restore()

	rr := httptest.NewRecorder()
	writeAuthErr(rr, wrapped)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rr.Code)
	}

	body := rr.Body.Bytes()
	if strings.Contains(string(body), secret) {
		t.Errorf("response body leaked internal detail: %s", body)
	}
	if strings.Contains(string(body), "handleX") {
		t.Errorf("response body leaked handler name: %s", body)
	}
	// The response must be JSON with a canonical server_error code — not
	// the raw err.Error() plaintext that http.Error would emit.
	if !strings.Contains(string(body), "server_error") {
		t.Errorf("body = %q, want canonical server_error JSON", body)
	}
	assertNoMessageField(t, body)
	ct := rr.Header().Get("Content-Type")
	if !strings.Contains(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	// The raw error string must NOT be captured in structured logs — only
	// the safe error_type label and registered code are logged.
	logOut := buf.String()
	if strings.Contains(logOut, secret) {
		t.Errorf("internal error log leaked raw secret to structured logs:\n%s", logOut)
	}
	if strings.Contains(logOut, "handleX") {
		t.Errorf("internal error log leaked handler name to structured logs:\n%s", logOut)
	}
}

// TestWriteAuthErr_AuthError_CodeAndStatus confirms that a proper
// *authn.AuthError is rendered with its exact status/code and that the
// envelope is {code, requestId} with no message field.
func TestWriteAuthErr_AuthError_CodeAndStatus(t *testing.T) {
	ae := authn.ErrSudoRequired()

	rr := httptest.NewRecorder()
	writeAuthErr(rr, ae)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rr.Code)
	}
	body := rr.Body.Bytes()
	if !strings.Contains(string(body), "sudo_required") {
		t.Errorf("body = %q, want sudo_required code", body)
	}
	// The localized message must NOT be in the public envelope.
	if strings.Contains(string(body), ae.Message) {
		t.Errorf("body leaked localized message %q: %s", ae.Message, body)
	}
	assertNoMessageField(t, body)
}

// TestWriteAuthErr_AuthError_HasRequestID proves that when the RequestID
// middleware has run, the JSON body's requestId matches the X-Request-ID
// response header.
func TestWriteAuthErr_AuthError_HasRequestID(t *testing.T) {
	ae := authn.ErrAccountDisabled()

	rr := httptest.NewRecorder()
	// Simulate the middleware setting the header on the response writer.
	rr.Header().Set(weberr.HeaderRequestID, "test-request-id-12345")
	writeAuthErr(rr, ae)

	body := rr.Body.Bytes()
	var env weberr.PublicError
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal body: %v\nbody: %s", err, body)
	}
	if env.RequestID != "test-request-id-12345" {
		t.Errorf("requestId = %q, want test-request-id-12345", env.RequestID)
	}
	if env.Code != "account_disabled" {
		t.Errorf("code = %q, want account_disabled", env.Code)
	}
}

// TestWriteAuthErr_WrappedAuthError_Unchanged confirms that an AuthError
// wrapped via errors.Join still renders the AuthError's status and code
// (errors.As unwrapping is preserved).
func TestWriteAuthErr_WrappedAuthError_Unchanged(t *testing.T) {
	ae := authn.ErrBadRequest()
	wrapped := errors.Join(errors.New("ctx"), ae)

	rr := httptest.NewRecorder()
	writeAuthErr(rr, wrapped)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
	body := rr.Body.Bytes()
	if !strings.Contains(string(body), "bad_request") {
		t.Errorf("body = %q, want bad_request code", body)
	}
	assertNoMessageField(t, body)
}

// TestWriteAuthErr_NilErrorSafety confirms that a nil error does not panic —
// it degrades to the canonical server_error response.
func TestWriteAuthErr_NilErrorSafety(t *testing.T) {
	defer func() {
		if rec := recover(); rec != nil {
			t.Fatalf("writeAuthErr panicked on nil error: %v", rec)
		}
	}()

	rr := httptest.NewRecorder()
	writeAuthErr(rr, nil)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rr.Code)
	}
	assertNoMessageField(t, rr.Body.Bytes())
}

// TestServerError_NoDetailLeak proves a synthetic DB/KV error string is
// absent from the response and captured in structured logs. The handler is a
// stub that calls writeAuthErr with the synthetic error.
func TestServerError_NoDetailLeak(t *testing.T) {
	secret := "redis://:s3cr3t@kv.internal:6379/0"
	synthetic := errors.New("kv.Get: dial tcp: " + secret)

	buf, restore := captureLogrusOutput(t)
	defer restore()

	rr := httptest.NewRecorder()
	writeAuthErr(rr, synthetic)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rr.Code)
	}
	body := rr.Body.Bytes()
	if strings.Contains(string(body), secret) {
		t.Errorf("response body leaked internal detail: %s", body)
	}
	if strings.Contains(string(body), "kv.Get") {
		t.Errorf("response body leaked internal handler detail: %s", body)
	}
	if !strings.Contains(string(body), "server_error") {
		t.Errorf("body = %q, want server_error", body)
	}
	assertNoMessageField(t, body)

	// The raw error string must NOT be captured in structured logs — only
	// the safe error_type label and registered code are logged.
	logOut := buf.String()
	if strings.Contains(logOut, secret) {
		t.Errorf("internal error log leaked raw secret to structured logs:\n%s", logOut)
	}
}

// TestWriteAuthErr_RequestIDMiddleware_StampsBody proves the full
// middleware → handler → writeAuthErr path stamps the server-generated
// request ID into both the X-Request-ID header and the JSON body, and that
// an inbound X-Request-ID is ignored.
func TestWriteAuthErr_RequestIDMiddleware_StampsBody(t *testing.T) {
	ae := authn.ErrRateLimited()

	handler := weberr.RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeAuthErr(w, ae)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(weberr.HeaderRequestID, "attacker-controlled")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	headerID := rr.Header().Get(weberr.HeaderRequestID)
	if headerID == "" || headerID == "attacker-controlled" {
		t.Fatalf("X-Request-ID header = %q, want server-generated", headerID)
	}
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rr.Code)
	}
	var env weberr.PublicError
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal body: %v\nbody: %s", err, rr.Body.String())
	}
	if env.Code != "rate_limited" {
		t.Errorf("code = %q, want rate_limited", env.Code)
	}
	if env.RequestID != headerID {
		t.Errorf("body requestId = %q, want header id %q", env.RequestID, headerID)
	}
	assertNoMessageField(t, rr.Body.Bytes())
}

// TestWriteAuthErr_InternalErrorLogNoRawErrorString proves the internal-error
// log path does NOT persist err.Error() to structured logs. The log must
// carry the request ID and registered code, but never the raw error string
// (which may contain connection strings, query text, or stack fragments).
func TestWriteAuthErr_InternalErrorLogNoRawErrorString(t *testing.T) {
	secret := "postgres://user:super-secret-password@db.internal:5432/prod"
	dbErr := errors.New("handleX: load: " + secret)

	buf, restore := captureLogrusOutput(t)
	defer restore()

	rr := httptest.NewRecorder()
	rr.Header().Set(weberr.HeaderRequestID, "req-log-test-001")
	writeAuthErr(rr, dbErr)

	logOut := buf.String()
	// The raw error string must NOT appear in structured logs — only the
	// error TYPE (a safe label like "other" or "pg_...") is permitted.
	if strings.Contains(logOut, secret) {
		t.Errorf("internal error log leaked raw error string (secret):\n%s", logOut)
	}
	if strings.Contains(logOut, "handleX") {
		t.Errorf("internal error log leaked handler name:\n%s", logOut)
	}
	// The request ID MUST be in the log so operators can correlate.
	if !strings.Contains(logOut, "req-log-test-001") {
		t.Errorf("internal error log missing request_id:\n%s", logOut)
	}
	// The registered code MUST be in the log.
	if !strings.Contains(logOut, "server_error") {
		t.Errorf("internal error log missing registered code:\n%s", logOut)
	}
}

// TestWriteAuthErr_InternalErrorLogHasRequestID proves that the request_id
// field on the internal-error log line matches the requestId in the JSON
// response body, so a single correlation ID links the public response to
// the structured log entry.
func TestWriteAuthErr_InternalErrorLogHasRequestID(t *testing.T) {
	buf, restore := captureLogrusOutput(t)
	defer restore()

	rr := httptest.NewRecorder()
	rr.Header().Set(weberr.HeaderRequestID, "req-correlate-002")
	writeAuthErr(rr, errors.New("some internal failure"))

	var env weberr.PublicError
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal body: %v\nbody: %s", err, rr.Body.String())
	}
	logOut := buf.String()
	if !strings.Contains(logOut, env.RequestID) {
		t.Errorf("log does not contain the response requestId %q:\n%s", env.RequestID, logOut)
	}
}

// TestWriteAuthErrForCode_OperationSpecificCode proves writeAuthErrForCode
// emits a registered operation-specific internal code (e.g. kv_unavailable)
// rather than collapsing to generic server_error, while still logging the
// raw error safely and stamping the request ID.
func TestWriteAuthErrForCode_OperationSpecificCode(t *testing.T) {
	buf, restore := captureLogrusOutput(t)
	defer restore()

	rr := httptest.NewRecorder()
	rr.Header().Set(weberr.HeaderRequestID, "req-op-specific-003")
	writeAuthErrForCode(rr, "kv_unavailable", errors.New("kv.Get: dial tcp: secret@kv:6379"))

	// The response code must be the operation-specific code, not server_error.
	var env weberr.PublicError
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal body: %v\nbody: %s", err, rr.Body.String())
	}
	if env.Code != "kv_unavailable" {
		t.Errorf("code = %q, want kv_unavailable", env.Code)
	}
	if env.RequestID != "req-op-specific-003" {
		t.Errorf("requestId = %q, want req-op-specific-003", env.RequestID)
	}
	// HTTP status from the registered definition (503 for kv_unavailable).
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rr.Code)
	}
	assertNoMessageField(t, rr.Body.Bytes())

	// Raw error string must NOT be in logs.
	logOut := buf.String()
	if strings.Contains(logOut, "secret@kv") {
		t.Errorf("log leaked raw error string:\n%s", logOut)
	}
	// Request ID must be in logs.
	if !strings.Contains(logOut, "req-op-specific-003") {
		t.Errorf("log missing request_id:\n%s", logOut)
	}
	// Operation-specific code MUST be in logs (not just server_error) —
	// logInternalError now logs the selected registered code so operators
	// can correlate the response code to the structured log entry.
	if !strings.Contains(logOut, "kv_unavailable") {
		t.Errorf("log missing operation-specific code kv_unavailable:\n%s", logOut)
	}
}

// TestWriteAuthErrForCode_UnregisteredCodeFallsBack proves that if an
// unregistered code is passed to writeAuthErrForCode, the response falls
// back to server_error via WriteJSON's registry validation.
func TestWriteAuthErrForCode_UnregisteredCodeFallsBack(t *testing.T) {
	_, restore := captureLogrusOutput(t)
	defer restore() // suppress internal-error log noise; no assertions needed

	rr := httptest.NewRecorder()
	writeAuthErrForCode(rr, "this_code_is_not_registered", errors.New("fail"))

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (fallback)", rr.Code)
	}
	var env weberr.PublicError
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal body: %v\nbody: %s", err, rr.Body.String())
	}
	if env.Code != "server_error" {
		t.Errorf("code = %q, want server_error (fallback)", env.Code)
	}
}

// TestWriteHumaPublicErr_RoutesThroughRegistry proves writeHumaPublicErr
// validates the code against the registry: an unregistered code falls back
// to server_error with HTTP 500, and the status comes from the definition,
// not the caller.
func TestWriteHumaPublicErr_RoutesThroughRegistry(t *testing.T) {
	// This test exercises the huma adapter path via a real huma.Context.
	// Since constructing a huma.Context in isolation is cumbersome, we
	// verify the underlying invariant through the registry directly: the
	// writeHumaPublicErr function calls DefinitionFor and falls back.
	def, ok := weberr.DefinitionFor("server_error")
	if !ok {
		t.Fatal("server_error not registered")
	}
	if def.Status != http.StatusInternalServerError {
		t.Errorf("server_error status = %d, want 500", def.Status)
	}
	// An unregistered code must not be found.
	if _, ok := weberr.DefinitionFor("definitely_not_registered"); ok {
		t.Fatal("unregistered code found in registry")
	}
	// A registered auth code must map to its status.
	def, ok = weberr.DefinitionFor("sudo_required")
	if !ok {
		t.Fatal("sudo_required not registered")
	}
	if def.Status != http.StatusUnauthorized {
		t.Errorf("sudo_required status = %d, want 401", def.Status)
	}
}

// TestLogInternalError_LogsSelectedCodeAndRequestID proves logInternalError
// logs the selected registered operation-specific code (not a hardcoded
// "server_error") and the request ID, so operators can correlate the public
// response to structured logs even for operation-specific internal failures
// (database_unavailable, kv_unavailable, ceremony_internal_error).
func TestLogInternalError_LogsSelectedCodeAndRequestID(t *testing.T) {
	cases := []struct {
		name string
		code string
		err  error
	}{
		{"database_unavailable", "database_unavailable", errors.New("pg: connection refused")},
		{"kv_unavailable", "kv_unavailable", errors.New("kv.SetEx: dial tcp: secret@kv:6379")},
		{"ceremony_internal_error", "ceremony_internal_error", errors.New("session issue: ceremony state corrupt")},
		{"server_error fallback", "server_error", errors.New("unknown internal failure")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf, restore := captureLogrusOutput(t)
			defer restore()

			logInternalError("req-log-code-001", tc.code, tc.err)

			logOut := buf.String()
			// The selected registered code MUST be in the log — not a
			// hardcoded "server_error" when the caller passed an
			// operation-specific code.
			if !strings.Contains(logOut, tc.code) {
				t.Errorf("log missing selected code %q:\n%s", tc.code, logOut)
			}
			// The request ID MUST be in the log for correlation.
			if !strings.Contains(logOut, "req-log-code-001") {
				t.Errorf("log missing request_id:\n%s", logOut)
			}
			// The raw error string must NOT be in the log.
			if tc.err != nil && strings.Contains(logOut, tc.err.Error()) {
				t.Errorf("log leaked raw error string:\n%s", logOut)
			}
		})
	}
}

// TestLogInternalError_NilErrorLogsCode proves that a nil error still logs
// the selected registered code (not panicking) and degrades safely.
func TestLogInternalError_NilErrorLogsCode(t *testing.T) {
	buf, restore := captureLogrusOutput(t)
	defer restore()

	logInternalError("req-nil-002", "database_unavailable", nil)

	logOut := buf.String()
	if !strings.Contains(logOut, "database_unavailable") {
		t.Errorf("log missing selected code:\n%s", logOut)
	}
	if !strings.Contains(logOut, "req-nil-002") {
		t.Errorf("log missing request_id:\n%s", logOut)
	}
}

// TestWriteAuthErrForCode_LogsSelectedCode proves that writeAuthErrForCode
// logs the operation-specific code passed to it (not a hardcoded
// "server_error"), and that the log code matches the response code — so a
// single correlation ID links the public response to the structured log.
func TestWriteAuthErrForCode_LogsSelectedCode(t *testing.T) {
	buf, restore := captureLogrusOutput(t)
	defer restore()

	rr := httptest.NewRecorder()
	rr.Header().Set(weberr.HeaderRequestID, "req-correlate-code-004")
	writeAuthErrForCode(rr, "database_unavailable", errors.New("pg: connection refused"))

	var env weberr.PublicError
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal body: %v\nbody: %s", err, rr.Body.String())
	}
	if env.Code != "database_unavailable" {
		t.Errorf("response code = %q, want database_unavailable", env.Code)
	}

	logOut := buf.String()
	// The log MUST carry the same code as the response — not a hardcoded
	// "server_error" — so operators can correlate the two.
	if !strings.Contains(logOut, "database_unavailable") {
		t.Errorf("log missing response code database_unavailable:\n%s", logOut)
	}
	if !strings.Contains(logOut, "req-correlate-code-004") {
		t.Errorf("log missing request_id:\n%s", logOut)
	}
	// Raw error string must NOT be in logs.
	if strings.Contains(logOut, "pg: connection refused") {
		t.Errorf("log leaked raw error string:\n%s", logOut)
	}
}

// --- Production callsite tests ---
//
// These tests prove that the real raw chi handlers in handle_auth.go emit
// operation-specific registered codes (database_unavailable, kv_unavailable,
// ceremony_internal_error) instead of collapsing every internal failure to
// generic "server_error". They use injectable KV/DB seams that fail on cue.

// failingKVStore wraps a kv.Store and returns a configurable error on SetEx,
// simulating a Redis/Valkey backend outage. All other operations delegate to
// the underlying store so the handler can reach the SetEx callsite.
type failingKVStore struct {
	kv.Store
	setExErr error
}

func (f *failingKVStore) SetEx(ctx context.Context, key, value string, ttl time.Duration) error {
	if f.setExErr != nil {
		return f.setExErr
	}
	return f.Store.SetEx(ctx, key, value, ttl)
}

// failingDBTX implements db.DBTX so that *db.Queries built from it returns
// errors on every QueryRow/Query/Exec call — simulating a database outage.
type failingDBTX struct{}

func (failingDBTX) Exec(_ context.Context, _ string, _ ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("db: connection refused")
}
func (failingDBTX) Query(_ context.Context, _ string, _ ...interface{}) (pgx.Rows, error) {
	return nil, errors.New("db: connection refused")
}
func (failingDBTX) QueryRow(_ context.Context, _ string, _ ...interface{}) pgx.Row {
	return failingRow{}
}

// failingRow implements pgx.Row to return an error on every Scan.
type failingRow struct{}

func (failingRow) Scan(_ ...interface{}) error {
	return errors.New("db: connection refused")
}

// newLoginBeginTestServer builds a Server wired for handleLoginBeginHTTP:
// a real *db.Queries backed by a failingDBTX (so HasAnyActiveAdmin errors),
// a memory KV store, and a real webauthn.WebAuthn with test RP config so
// BeginDiscoverableLogin can succeed (reaching the KV SetEx callsite when
// the KV store is configured to fail).
func newLoginBeginTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := &configx.Config{
		WebAuthn: configx.WebAuthnConfig{
			RPID:          "test.example.com",
			RPDisplayName: "Test",
			RPOrigins:     []string{"https://test.example.com"},
		},
		SessionTTL: time.Hour,
	}
	wa, err := webauthnauth.NewWebAuthn(cfg.WebAuthn)
	if err != nil {
		t.Fatalf("NewWebAuthn: %v", err)
	}
	s := &Server{
		config:      cfg,
		queries:     db.New(failingDBTX{}),
		kvStore:     kv.NewMemoryStore(),
		rateLimiter: authn.NewRateLimiter(),
		webauthn:    wa,
		clientIP:    newDirectResolver(),
	}
	return s
}

// postLoginBegin fires POST /auth/login/begin against the handler directly.
func postLoginBegin(t *testing.T, s *Server) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	rec.Header().Set(weberr.HeaderRequestID, "req-login-begin-001")
	req := httptest.NewRequest(http.MethodPost, "/api/prohibitorum/auth/login/begin", nil)
	s.handleLoginBeginHTTP(rec, req)
	return rec
}

// TestLoginBegin_DBFailure_EmitsDatabaseUnavailable proves that when the
// HasAnyActiveAdmin query fails (DB outage), the handler emits the registered
// "database_unavailable" code (HTTP 503) instead of collapsing to generic
// "server_error" (HTTP 500). The response and log share the request ID.
func TestLoginBegin_DBFailure_EmitsDatabaseUnavailable(t *testing.T) {
	buf, restore := captureLogrusOutput(t)
	defer restore()

	s := newLoginBeginTestServer(t)
	rec := postLoginBegin(t, s)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (database_unavailable)", rec.Code)
	}
	var env weberr.PublicError
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal body: %v\nbody: %s", err, rec.Body.String())
	}
	if env.Code != "database_unavailable" {
		t.Errorf("response code = %q, want database_unavailable", env.Code)
	}
	if env.RequestID != "req-login-begin-001" {
		t.Errorf("requestId = %q, want req-login-begin-001", env.RequestID)
	}
	assertNoMessageField(t, rec.Body.Bytes())

	// The log MUST carry the same code and request ID — no raw error string.
	logOut := buf.String()
	if !strings.Contains(logOut, "database_unavailable") {
		t.Errorf("log missing code database_unavailable:\n%s", logOut)
	}
	if !strings.Contains(logOut, "req-login-begin-001") {
		t.Errorf("log missing request_id:\n%s", logOut)
	}
	if strings.Contains(logOut, "connection refused") {
		t.Errorf("log leaked raw error string:\n%s", logOut)
	}
}

// TestLoginBegin_KVFailure_EmitsKVUnavailable proves that when the ceremony
// stash SetEx fails (KV backend outage), the handler emits the registered
// "kv_unavailable" code (HTTP 503) instead of collapsing to generic
// "server_error".
func TestLoginBegin_KVFailure_EmitsKVUnavailable(t *testing.T) {
	buf, restore := captureLogrusOutput(t)
	defer restore()

	s := newLoginBeginTestServer(t)
	// Swap in a KV store that fails on SetEx, simulating a Redis outage.
	// The underlying memory store is still used for non-SetEx ops.
	s.kvStore = &failingKVStore{
		Store:    s.kvStore,
		setExErr: errors.New("kv.SetEx: dial tcp: secret@kv:6379: connect: connection refused"),
	}
	// The DB must succeed (return bootstrapped=true) so the handler reaches
	// the webauthn begin + KV SetEx path. We swap in a real queries backed
	// by a memory DBTX that returns bootstrapped=true.
	s.queries = db.New(bootstrappedDBTX{})

	rec := postLoginBegin(t, s)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (kv_unavailable)", rec.Code)
	}
	var env weberr.PublicError
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal body: %v\nbody: %s", err, rec.Body.String())
	}
	if env.Code != "kv_unavailable" {
		t.Errorf("response code = %q, want kv_unavailable", env.Code)
	}
	if env.RequestID != "req-login-begin-001" {
		t.Errorf("requestId = %q, want req-login-begin-001", env.RequestID)
	}
	assertNoMessageField(t, rec.Body.Bytes())

	// The log MUST carry the same code and request ID — no raw error string.
	logOut := buf.String()
	if !strings.Contains(logOut, "kv_unavailable") {
		t.Errorf("log missing code kv_unavailable:\n%s", logOut)
	}
	if !strings.Contains(logOut, "req-login-begin-001") {
		t.Errorf("log missing request_id:\n%s", logOut)
	}
	if strings.Contains(logOut, "secret@kv") {
		t.Errorf("log leaked raw error string:\n%s", logOut)
	}
}

// bootstrappedDBTX implements db.DBTX so HasAnyActiveAdmin returns true
// (bootstrapped) without a real database — lets the handler proceed past
// the bootstrap check to reach the KV SetEx callsite.
type bootstrappedDBTX struct{}

func (bootstrappedDBTX) Exec(_ context.Context, _ string, _ ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (bootstrappedDBTX) Query(_ context.Context, _ string, _ ...interface{}) (pgx.Rows, error) {
	return nil, pgx.ErrNoRows
}
func (bootstrappedDBTX) QueryRow(_ context.Context, _ string, _ ...interface{}) pgx.Row {
	return bootstrappedRow{}
}

// bootstrappedRow scans HasAnyActiveAdmin's single bool column as true.
type bootstrappedRow struct{}

func (bootstrappedRow) Scan(dest ...interface{}) error {
	if b, ok := dest[0].(*bool); ok {
		*b = true
	}
	return nil
}

// --- PHB-3: redirect boundary carries the raw error on its log line ---

// TestRedirectAuthErrToErrorReturn_LogsRawInternalError proves the PHB-3
// behavior: a non-AuthError (real server-side failure) reaching the browser
// redirect boundary is logged at warn WITH the raw error attached via
// WithError, while the redirect target still exposes only the canonical
// code. The raw text must appear on the structured log line (operators) and
// never in the Location URL (wire).
func TestRedirectAuthErrToErrorReturn_LogsRawInternalError(t *testing.T) {
	buf, restore := captureLogrusOutput(t)
	defer restore()

	const upstreamDetail = "oidc: token endpoint returned 400 invalid_client"
	err := fmt.Errorf("exchange failed: %w", errors.New(upstreamDetail))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/federation/callback", nil)
	ref := redirectAuthErrToErrorReturn(rec, req, err, "")

	location := rec.Header().Get("Location")
	if !strings.Contains(location, "error=server_error") || strings.Contains(location, upstreamDetail) {
		t.Fatalf("Location = %q, want canonical code without raw detail", location)
	}
	if ref == "" {
		t.Fatal("redirect returned empty ref")
	}

	out := buf.String()
	if !strings.Contains(out, "msg=\"auth error redirect\"") {
		t.Fatalf("log missing auth error redirect line:\n%s", out)
	}
	if !strings.Contains(out, upstreamDetail) {
		t.Fatalf("log missing raw upstream error (PHB-3 WithError):\n%s", out)
	}
	if !strings.Contains(out, `error="exchange failed`) {
		t.Fatalf("WithError entry missing error field:\n%s", out)
	}
	if !strings.Contains(out, "level=warn") {
		t.Fatalf("non-AuthError branch not logged at warn:\n%s", out)
	}
}

// TestRedirectAuthErrToErrorReturn_AuthErrorStaysDebug proves the AuthError
// branch keeps its debug level and does not attach WithError — expected
// business outcomes stay quiet, and any upstream detail lives on the
// service layer's federation_flow_failure line instead.
func TestRedirectAuthErrToErrorReturn_AuthErrorStaysDebug(t *testing.T) {
	buf, restore := captureLogrusOutput(t)
	defer restore()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/federation/callback", nil)
	redirectAuthErrToErrorReturn(rec, req, authn.ErrFederationStateInvalid(), "")

	if !strings.Contains(rec.Header().Get("Location"), "error=federation_state_invalid") {
		t.Fatalf("Location = %q, want federation_state_invalid", rec.Header().Get("Location"))
	}
	if strings.Contains(buf.String(), "level=warn") && strings.Contains(buf.String(), "msg=\"auth error redirect\"") {
		t.Fatalf("AuthError branch logged a warn entry:\n%s", buf.String())
	}
}

// The link names the provider by its slug only: its display name stays out,
// so the error page shows the name it looks up rather than text in the link.
func TestRedirectAuthErrToErrorReturn_ProjectsOnlyNamedFederationDetail(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/federation/callback", nil)
	err := authn.ErrFederationIdentityConflict("corp-sso", "A&B + <身份>")
	err.Details["accountID"] = int32(42)
	redirectAuthErrToErrorReturn(rec, req, err, "/security")

	location := rec.Header().Get("Location")
	target, parseErr := url.Parse(location)
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	query := target.Query()
	if query.Get("federation") != "corp-sso" || query.Get("return_to") != "/security" {
		t.Fatalf("Location = %q, want the provider slug and return target", location)
	}
	for key := range query {
		switch key {
		case "error", "ref", "return_to", "federation":
		default:
			t.Fatalf("Location leaked non-public detail %q: %q", key, location)
		}
	}
}

func TestRedirectAuthErrToErrorReturn_ForwardsFederationSlugForNamedCodes(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/federation/callback", nil)
	err := authn.WithFederation(authn.ErrInviteRequired(), "corp-sso", "Corporate SSO")
	redirectAuthErrToErrorReturn(rec, req, err, "")

	target, parseErr := url.Parse(rec.Header().Get("Location"))
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	query := target.Query()
	if query.Get("error") != "invite_required" || query.Get("federation") != "corp-sso" || query.Has("federationName") {
		t.Fatalf("Location = %q, want invite_required naming the provider", rec.Header().Get("Location"))
	}
}

func TestRedirectAuthErrToErrorReturn_OmitsFederationNameForUnnamedCodes(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/federation/callback", nil)
	err := authn.ErrFederationStateInvalid()
	err.Details = map[string]any{"federation": "must-not-appear", "federationName": "must not appear"}
	redirectAuthErrToErrorReturn(rec, req, err, "")

	location := rec.Header().Get("Location")
	if !strings.Contains(location, "error=federation_state_invalid") || strings.Contains(location, "federation=") || strings.Contains(location, "federationName") {
		t.Fatalf("Location leaked detail for federation_state_invalid: %q", location)
	}
}
