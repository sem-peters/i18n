package reqscope

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
)

// This file is the WHITE-BOX test suite (package reqscope) for the P2-005
// middleware: shared port doubles and helpers plus the Authenticator tests.
// White-box tests use the unexported withIdentity seam to build
// authenticated requests directly — the seam is deliberately NOT exported
// (round-1 ux minor 2), so no other package can forge an identity. The
// black-box suite in reqscope_test.go exercises the gates through the full
// Authenticator chain from an external package's perspective. The gate
// matrix lives in enforcer_internal_test.go.

// --- Port doubles ---

type fakeSessionValidator struct {
	sessions map[string]identity.Session
	err      error
	calls    int
}

func (f *fakeSessionValidator) ValidateSession(_ context.Context, rawID string) (identity.Session, error) {
	f.calls++
	if f.err != nil {
		return identity.Session{}, f.err
	}
	session, ok := f.sessions[rawID]
	if !ok {
		return identity.Session{}, identity.ErrSessionNotFound
	}
	return session, nil
}

type fakeAPIKeyAuthenticator struct {
	keys  map[string]domain.APIKey
	err   error
	calls int
}

func (f *fakeAPIKeyAuthenticator) Authenticate(_ context.Context, rawSecret string) (domain.APIKey, error) {
	f.calls++
	if f.err != nil {
		return domain.APIKey{}, f.err
	}
	key, ok := f.keys[rawSecret]
	if !ok {
		return domain.APIKey{}, domain.ErrAPIKeyNotFound
	}
	return key, nil
}

// fakeGrantReader counts ListGrantScopes calls so tests can pin the O(1)
// reads-per-gate guarantee (round-1 F4).
type fakeGrantReader struct {
	scopes map[string][]string
	err    error
	calls  int
}

func grantKey(applicationID string, subject authz.Subject) string {
	return applicationID + "|" + subject.String()
}

func (f *fakeGrantReader) ListGrantScopes(_ context.Context, applicationID string, subject authz.Subject) ([]string, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.scopes[grantKey(applicationID, subject)], nil
}

type fakeMarkerReader struct {
	markers map[string]bool
	err     error
	calls   int
}

func (f *fakeMarkerReader) IsInstanceAdministrator(_ context.Context, userID string) (bool, error) {
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	return f.markers[userID], nil
}

type fakeApplicationResolver struct {
	apps map[string]domain.Application
	err  error
}

func (f *fakeApplicationResolver) BySlug(_ context.Context, slug string) (domain.Application, error) {
	if f.err != nil {
		return domain.Application{}, f.err
	}
	application, ok := f.apps[slug]
	if !ok {
		return domain.Application{}, domain.ErrApplicationNotFound
	}
	return application, nil
}

// --- Helpers ---

type decodedError struct {
	Status    int    `json:"status"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"requestId"`
}

func decodeEnvelope(t *testing.T, recorder *httptest.ResponseRecorder) decodedError {
	t.Helper()
	var envelope struct {
		SchemaVersion int          `json:"schemaVersion"`
		Kind          string       `json:"kind"`
		Error         decodedError `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope %q: %v", recorder.Body.String(), err)
	}
	if envelope.SchemaVersion != 1 || envelope.Kind != "error" {
		t.Fatalf("envelope schemaVersion/kind = %d/%q, want 1/error", envelope.SchemaVersion, envelope.Kind)
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/vnd.i18n.error+json; schema=1" {
		t.Fatalf("Content-Type = %q, want the contract error media type", contentType)
	}
	return envelope.Error
}

func requireError(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) decodedError {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status = %d, want %d (body %s)", recorder.Code, status, recorder.Body.String())
	}
	envelope := decodeEnvelope(t, recorder)
	if envelope.Status != status || envelope.Code != code {
		t.Fatalf("envelope = %+v, want status %d code %q", envelope, status, code)
	}
	return envelope
}

// decodeULIDMs extracts the 48-bit millisecond timestamp from a canonical
// ULID: the first 10 Crockford-base32 characters carry 50 bits — two leading
// zero bits followed by the 48 timestamp bits — so the decoded value IS the
// timestamp (leading zeros contribute nothing).
func decodeULIDMs(t *testing.T, id string) int64 {
	t.Helper()
	if len(id) != 26 {
		t.Fatalf("requestId %q is not a 26-character ULID", id)
	}
	var value int64
	for i := 0; i < 10; i++ {
		index := strings.IndexByte(ulidAlphabet, id[i])
		if index < 0 {
			t.Fatalf("requestId %q has non-Crockford character %q", id, id[i])
		}
		value = value<<5 | int64(index)
	}
	return value
}

const (
	testAPIKeySecret = "i18n_k_abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG"
	testSessionID    = "session-raw-id-0001"
	testAppID        = "app-0001"
	testAppSlug      = "acme"
)

// testingTB is satisfied by both *testing.T and *testing.B so helpers serve
// tests and benchmarks.
type testingTB interface {
	Helper()
	Fatalf(format string, args ...any)
}

func newTestAuthenticator(t testingTB, sessions *fakeSessionValidator, apiKeys *fakeAPIKeyAuthenticator, mode identity.TransportMode, options ...AuthenticatorOption) *Authenticator {
	t.Helper()
	policy, err := identity.NewTransportPolicy(mode)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	authenticator, err := NewAuthenticator(sessions, apiKeys, policy, options...)
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	return authenticator
}

type okHandler struct {
	called  bool
	subject authz.Subject
	appID   string
}

func (h *okHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.called = true
	principal, ok := IdentityFromContext(r.Context())
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	h.subject = principal.Subject
	h.appID = principal.APIKeyApplicationID
	w.WriteHeader(http.StatusOK)
}

func newTestEnforcer(t testingTB, grants *fakeGrantReader, markers *fakeMarkerReader, applications *fakeApplicationResolver, options ...EnforcerOption) *Enforcer {
	t.Helper()
	engine := authz.NewEngine(grants, markers)
	enforcer, err := NewEnforcer(engine, applications, options...)
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	return enforcer
}

func authenticatedRequest(principal Identity) *http.Request {
	return withIdentity(httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil), principal)
}

func userIdentity(userID string) Identity {
	return Identity{Subject: authz.Subject{Kind: authz.SubjectUser, ID: userID}}
}

func apiKeyIdentity(keyID, applicationID string) Identity {
	return Identity{
		Subject:             authz.Subject{Kind: authz.SubjectAPIKey, ID: keyID},
		APIKeyApplicationID: applicationID,
	}
}

// --- Authenticator tests ---

func TestAuthenticatorRequiresCredential(t *testing.T) {
	sessions := &fakeSessionValidator{sessions: map[string]identity.Session{}}
	apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{}}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeLoopbackHTTP)
	next := &okHandler{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
	authenticator.Middleware(next).ServeHTTP(recorder, request)
	requireError(t, recorder, http.StatusUnauthorized, CodeAuthenticationRequired)
	if next.called {
		t.Fatal("handler ran without an authenticated identity")
	}
	if sessions.calls != 0 || apiKeys.calls != 0 {
		t.Fatal("a port was called although no credential was presented")
	}
}

func TestAuthenticatorRejectsMalformedAuthorization(t *testing.T) {
	sessions := &fakeSessionValidator{sessions: map[string]identity.Session{}}
	apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{}}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeLoopbackHTTP)
	for _, header := range []string{"Bearer", "Basic dXNlcjpwYXNz", "Bearer ", "bearer"} {
		next := &okHandler{}
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
		request.Header.Set("Authorization", header)
		authenticator.Middleware(next).ServeHTTP(recorder, request)
		requireError(t, recorder, http.StatusUnauthorized, CodeAuthenticationFailed)
		if next.called {
			t.Fatalf("handler ran for malformed Authorization %q", header)
		}
	}
	if apiKeys.calls != 0 {
		t.Fatal("API-key port called for a malformed or non-bearer header")
	}
}

func TestAuthenticatorRejectsUnknownBearerScheme(t *testing.T) {
	sessions := &fakeSessionValidator{sessions: map[string]identity.Session{}}
	apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{}}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeLoopbackHTTP)
	next := &okHandler{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
	request.Header.Set("Authorization", "Bearer eyJhbGciOiJSUzI1NiJ9.payload.signature")
	authenticator.Middleware(next).ServeHTTP(recorder, request)
	requireError(t, recorder, http.StatusUnauthorized, CodeAuthenticationFailed)
	if next.called {
		t.Fatal("handler ran for an unrecognized bearer credential")
	}
	if apiKeys.calls != 0 {
		t.Fatal("API-key port called for a non-API-key bearer token")
	}
}

func TestAuthenticatorAPIKeySubjectConstruction(t *testing.T) {
	sessions := &fakeSessionValidator{sessions: map[string]identity.Session{}}
	apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{
		testAPIKeySecret: {ID: "key-0001", ApplicationID: testAppID, State: domain.APIKeyStateActive},
	}}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeHTTPS)
	next := &okHandler{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
	request.Header.Set("Authorization", "Bearer "+testAPIKeySecret)
	authenticator.Middleware(next).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !next.called {
		t.Fatalf("status = %d, called = %t; want 200 true", recorder.Code, next.called)
	}
	if next.subject != (authz.Subject{Kind: authz.SubjectAPIKey, ID: "key-0001"}) {
		t.Fatalf("subject = %+v, want api-key:key-0001", next.subject)
	}
	if next.appID != testAppID {
		t.Fatalf("APIKeyApplicationID = %q, want %q", next.appID, testAppID)
	}
	if sessions.calls != 0 {
		t.Fatal("session port called although a bearer credential was presented")
	}
}

func TestAuthenticatorAPIKeyFailuresIndistinguishable(t *testing.T) {
	failures := map[string]error{
		"unknown":  domain.ErrAPIKeyNotFound,
		"revoked":  domain.ErrAPIKeyRevoked,
		"disabled": domain.ErrAPIKeyDisabled,
		"expired":  domain.ErrAPIKeyExpired,
	}
	envelopes := make(map[string]decodedError, len(failures))
	for name, failure := range failures {
		sessions := &fakeSessionValidator{sessions: map[string]identity.Session{}}
		apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{}, err: failure}
		authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeHTTPS)
		next := &okHandler{}
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
		request.Header.Set("Authorization", "Bearer "+testAPIKeySecret)
		authenticator.Middleware(next).ServeHTTP(recorder, request)
		envelopes[name] = requireError(t, recorder, http.StatusUnauthorized, CodeAuthenticationFailed)
		if next.called {
			t.Fatalf("%s: handler ran for a failed credential", name)
		}
	}
	reference := envelopes["unknown"]
	for name, envelope := range envelopes {
		if envelope.Message != reference.Message {
			t.Fatalf("%s: message %q differs from the unknown-secret message %q; responses must be indistinguishable", name, envelope.Message, reference.Message)
		}
	}
}

func TestAuthenticatorAPIKeyStorageFailureIs503(t *testing.T) {
	sessions := &fakeSessionValidator{sessions: map[string]identity.Session{}}
	apiKeys := &fakeAPIKeyAuthenticator{err: fmt.Errorf("read key: %w", domain.ErrStorageUnavailable)}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeHTTPS)
	next := &okHandler{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
	request.Header.Set("Authorization", "Bearer "+testAPIKeySecret)
	authenticator.Middleware(next).ServeHTTP(recorder, request)
	requireError(t, recorder, http.StatusServiceUnavailable, CodeDatabaseUnavailable)
	if retryAfter := recorder.Header().Get("Retry-After"); retryAfter == "" {
		t.Fatal("503 response carries no Retry-After header")
	}
	if next.called {
		t.Fatal("handler ran on a storage failure")
	}
}

func TestAuthenticatorAPIKeyUnexpectedFailureIs500(t *testing.T) {
	// Round-1 tests minor 2: the 500-default branch of writeAPIKeyError.
	sessions := &fakeSessionValidator{sessions: map[string]identity.Session{}}
	apiKeys := &fakeAPIKeyAuthenticator{err: errors.New("totally unexpected")}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeHTTPS)
	next := &okHandler{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
	request.Header.Set("Authorization", "Bearer "+testAPIKeySecret)
	authenticator.Middleware(next).ServeHTTP(recorder, request)
	requireError(t, recorder, http.StatusInternalServerError, CodeInternalError)
	if next.called {
		t.Fatal("handler ran on an unexpected failure")
	}
}

func TestAuthenticatorSessionSubjectConstruction(t *testing.T) {
	sessions := &fakeSessionValidator{sessions: map[string]identity.Session{
		testSessionID: {UserID: "user-0001", State: identity.StateActive},
	}}
	apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{}}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeLoopbackHTTP)
	next := &okHandler{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: testSessionID})
	authenticator.Middleware(next).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !next.called {
		t.Fatalf("status = %d, called = %t; want 200 true", recorder.Code, next.called)
	}
	if next.subject != (authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}) {
		t.Fatalf("subject = %+v, want user:user-0001", next.subject)
	}
	if next.appID != "" {
		t.Fatalf("APIKeyApplicationID = %q, want empty for a user subject", next.appID)
	}
}

func TestAuthenticatorSessionSubjectConstructionHTTPS(t *testing.T) {
	// Round-1 tests minor 3 / spec minor 1: the SEC-003 HTTPS+cookie cell —
	// the __Host- cookie name resolves in HTTPS mode.
	sessions := &fakeSessionValidator{sessions: map[string]identity.Session{
		testSessionID: {UserID: "user-0001", State: identity.StateActive},
	}}
	apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{}}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeHTTPS)
	next := &okHandler{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameHTTPS, Value: testSessionID})
	authenticator.Middleware(next).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !next.called {
		t.Fatalf("HTTPS cookie status = %d, called = %t; want 200 true (body %s)", recorder.Code, next.called, recorder.Body.String())
	}
	if next.subject != (authz.Subject{Kind: authz.SubjectUser, ID: "user-0001"}) {
		t.Fatalf("subject = %+v, want user:user-0001", next.subject)
	}
}

func TestAuthenticatorSessionFailuresIndistinguishable(t *testing.T) {
	failures := map[string]error{
		"unknown":  identity.ErrSessionNotFound,
		"expired":  identity.ErrSessionExpired,
		"revoked":  identity.ErrSessionRevoked,
		"inactive": identity.ErrSessionNotActive,
		"disabled": identity.ErrUserDisabled,
	}
	envelopes := make(map[string]decodedError, len(failures))
	for name, failure := range failures {
		sessions := &fakeSessionValidator{err: failure}
		apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{}}
		authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeLoopbackHTTP)
		next := &okHandler{}
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
		request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: testSessionID})
		authenticator.Middleware(next).ServeHTTP(recorder, request)
		envelopes[name] = requireError(t, recorder, http.StatusUnauthorized, CodeAuthenticationFailed)
		if next.called {
			t.Fatalf("%s: handler ran for a failed session", name)
		}
	}
	reference := envelopes["unknown"]
	for name, envelope := range envelopes {
		if envelope.Message != reference.Message {
			t.Fatalf("%s: message %q differs from the unknown-session message %q", name, envelope.Message, reference.Message)
		}
	}
}

func TestAuthenticatorSessionStorageFailureIs503(t *testing.T) {
	sessions := &fakeSessionValidator{err: fmt.Errorf("load session: %w", identity.ErrStorageUnavailable)}
	apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{}}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeLoopbackHTTP)
	next := &okHandler{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: testSessionID})
	authenticator.Middleware(next).ServeHTTP(recorder, request)
	requireError(t, recorder, http.StatusServiceUnavailable, CodeDatabaseUnavailable)
	if next.called {
		t.Fatal("handler ran on a storage failure")
	}
}

func TestAuthenticatorSessionUnexpectedFailureIs500(t *testing.T) {
	// Round-1 tests minor 2: the 500-default branch of writeSessionError.
	sessions := &fakeSessionValidator{err: errors.New("totally unexpected")}
	apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{}}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeLoopbackHTTP)
	next := &okHandler{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: testSessionID})
	authenticator.Middleware(next).ServeHTTP(recorder, request)
	requireError(t, recorder, http.StatusInternalServerError, CodeInternalError)
	if next.called {
		t.Fatal("handler ran on an unexpected failure")
	}
}

func TestAuthenticatorBearerTakesPrecedenceOverCookie(t *testing.T) {
	sessions := &fakeSessionValidator{sessions: map[string]identity.Session{
		testSessionID: {UserID: "user-0001", State: identity.StateActive},
	}}
	apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{
		testAPIKeySecret: {ID: "key-0001", ApplicationID: testAppID, State: domain.APIKeyStateActive},
	}}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeLoopbackHTTP)
	next := &okHandler{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
	request.Header.Set("Authorization", "Bearer "+testAPIKeySecret)
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: testSessionID})
	authenticator.Middleware(next).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if next.subject.Kind != authz.SubjectAPIKey {
		t.Fatalf("subject kind = %q, want api-key (the explicit header credential wins)", next.subject.Kind)
	}
	if sessions.calls != 0 {
		t.Fatal("session port called although the bearer credential takes precedence")
	}
}

func TestAuthenticatorInvalidBearerDoesNotFallBackToCookie(t *testing.T) {
	// Round-1 tests minor 4: the precedence failure direction is pinned — an
	// INVALID bearer credential is refused without falling back to a valid
	// session cookie; the request is judged by the credential it presented.
	sessions := &fakeSessionValidator{sessions: map[string]identity.Session{
		testSessionID: {UserID: "user-0001", State: identity.StateActive},
	}}
	apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{}}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeLoopbackHTTP)
	next := &okHandler{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
	request.Header.Set("Authorization", "Bearer "+testAPIKeySecret) // unknown secret
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: testSessionID})
	authenticator.Middleware(next).ServeHTTP(recorder, request)
	requireError(t, recorder, http.StatusUnauthorized, CodeAuthenticationFailed)
	if next.called {
		t.Fatal("handler ran although the presented bearer credential was invalid")
	}
	if sessions.calls != 0 {
		t.Fatal("session port called: an invalid bearer must not fall back to the cookie")
	}
}

func TestAuthenticatorNonLoopbackModeMatrix(t *testing.T) {
	newStack := func(options ...AuthenticatorOption) (*Authenticator, *okHandler) {
		sessions := &fakeSessionValidator{sessions: map[string]identity.Session{
			testSessionID: {UserID: "user-0001", State: identity.StateActive},
		}}
		apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{
			testAPIKeySecret: {ID: "key-0001", ApplicationID: testAppID, State: domain.APIKeyStateActive},
		}}
		authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeNonLoopbackHTTP, options...)
		return authenticator, &okHandler{}
	}

	t.Run("cookie presented into forbidden flow is 403", func(t *testing.T) {
		authenticator, next := newStack()
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
		request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: testSessionID})
		authenticator.Middleware(next).ServeHTTP(recorder, request)
		requireError(t, recorder, http.StatusForbidden, CodeInsecureTransport)
		if next.called {
			t.Fatal("handler ran for cookie auth in non-loopback mode")
		}
	})
	t.Run("anonymous request is 401 in every mode (no mode leak)", func(t *testing.T) {
		// Round-1 quality minor 4 / perf minor 5: credential presence is
		// determined before the mode check, so an anonymous request gets the
		// same 401 as in any other mode and leaks no deployment configuration.
		authenticator, next := newStack()
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
		authenticator.Middleware(next).ServeHTTP(recorder, request)
		requireError(t, recorder, http.StatusUnauthorized, CodeAuthenticationRequired)
		if next.called {
			t.Fatal("handler ran for an anonymous request")
		}
	})
	t.Run("api key requires opt-in", func(t *testing.T) {
		authenticator, next := newStack()
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
		request.Header.Set("Authorization", "Bearer "+testAPIKeySecret)
		authenticator.Middleware(next).ServeHTTP(recorder, request)
		requireError(t, recorder, http.StatusForbidden, CodeInsecureTransport)
		if next.called {
			t.Fatal("handler ran for API-key auth without the explicit opt-in")
		}
	})
	t.Run("api key with opt-in", func(t *testing.T) {
		authenticator, next := newStack(WithAPIKeyNonLoopbackOptIn())
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
		request.Header.Set("Authorization", "Bearer "+testAPIKeySecret)
		authenticator.Middleware(next).ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK || !next.called {
			t.Fatalf("status = %d, called = %t; want 200 true with the explicit opt-in", recorder.Code, next.called)
		}
		if next.subject.Kind != authz.SubjectAPIKey {
			t.Fatalf("subject kind = %q, want api-key", next.subject.Kind)
		}
	})
	t.Run("malformed bearer is 401 even in non-loopback mode (shape precedes mode policy)", func(t *testing.T) {
		// Round-1 spec minor 3: the refused-mode response splits by token
		// shape deliberately — malformed input never probes mode configuration.
		authenticator, next := newStack()
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/v1/applications/acme", nil)
		request.Header.Set("Authorization", "Bearer not-an-api-key")
		authenticator.Middleware(next).ServeHTTP(recorder, request)
		requireError(t, recorder, http.StatusUnauthorized, CodeAuthenticationFailed)
		if next.called {
			t.Fatal("handler ran for a malformed bearer")
		}
	})
}

func TestAuthenticatorConstructorValidation(t *testing.T) {
	policy, err := identity.NewTransportPolicy(identity.ModeHTTPS)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	sessions := &fakeSessionValidator{}
	apiKeys := &fakeAPIKeyAuthenticator{}
	if _, err := NewAuthenticator(nil, apiKeys, policy); err == nil {
		t.Fatal("nil session validator accepted")
	}
	if _, err := NewAuthenticator(sessions, nil, policy); err == nil {
		t.Fatal("nil API-key authenticator accepted")
	}
}

// TestClockOptionsAffectRequestIDs pins round-1 F3: the clock options were
// dead because the default request-ID closure captured the constructor
// parameter. The generator must read the clock FIELD at call time.
func TestClockOptionsAffectRequestIDs(t *testing.T) {
	current := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return current }

	// Authenticator writer.
	sessions := &fakeSessionValidator{sessions: map[string]identity.Session{}}
	apiKeys := &fakeAPIKeyAuthenticator{keys: map[string]domain.APIKey{}}
	authenticator := newTestAuthenticator(t, sessions, apiKeys, identity.ModeLoopbackHTTP,
		WithAuthenticatorClock(clock))
	request := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	first := httptest.NewRecorder()
	authenticator.Middleware(&okHandler{}).ServeHTTP(first, request)
	firstID := requireError(t, first, http.StatusUnauthorized, CodeAuthenticationRequired).RequestID
	if got := decodeULIDMs(t, firstID); got != current.UnixMilli() {
		t.Fatalf("authenticator requestId timestamp = %d, want injected clock %d", got, current.UnixMilli())
	}
	current = time.Date(2021, time.March, 2, 3, 4, 5, 0, time.UTC)
	second := httptest.NewRecorder()
	authenticator.Middleware(&okHandler{}).ServeHTTP(second, request)
	secondID := requireError(t, second, http.StatusUnauthorized, CodeAuthenticationRequired).RequestID
	if got := decodeULIDMs(t, secondID); got != current.UnixMilli() {
		t.Fatalf("after clock change, requestId timestamp = %d, want %d", got, current.UnixMilli())
	}
	if firstID == secondID {
		t.Fatal("requestIds did not change when the injected clock advanced")
	}

	// Enforcer writer.
	enforcer := newTestEnforcer(t, &fakeGrantReader{}, &fakeMarkerReader{}, &fakeApplicationResolver{},
		WithEnforcerClock(clock))
	recorder := httptest.NewRecorder()
	enforcer.AuthorizeSingle(recorder, authenticatedRequest(userIdentity("user-0001")),
		authz.ActionContentRead, testAppID, "env1", "ns1")
	envelope := requireError(t, recorder, http.StatusForbidden, CodePermissionDenied)
	if got := decodeULIDMs(t, envelope.RequestID); got != current.UnixMilli() {
		t.Fatalf("enforcer requestId timestamp = %d, want injected clock %d", got, current.UnixMilli())
	}
}
