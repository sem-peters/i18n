package reqscope_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/reqscope"
)

// This file is the BLACK-BOX suite (package reqscope_test): it exercises the
// exported surface from an external package's perspective, chaining the real
// Authenticator middleware into the Enforcer gates exactly as a composition
// root (P2-009/P2-014) will. It deliberately cannot forge an identity: the
// context seam is unexported (round-1 ux minor 2), so every authenticated
// request here travels through real credential validation. The fine-grained
// gate matrix lives in the white-box files (authn_internal_test.go,
// enforcer_internal_test.go).

type stubSessions struct {
	valid map[string]string // raw session ID -> user ID
}

func (s stubSessions) ValidateSession(_ context.Context, rawID string) (identity.Session, error) {
	userID, ok := s.valid[rawID]
	if !ok {
		return identity.Session{}, identity.ErrSessionNotFound
	}
	return identity.Session{UserID: userID, State: identity.StateActive}, nil
}

type stubAPIKeys struct {
	valid map[string]domain.APIKey // raw secret -> key
}

func (s stubAPIKeys) Authenticate(_ context.Context, rawSecret string) (domain.APIKey, error) {
	key, ok := s.valid[rawSecret]
	if !ok {
		return domain.APIKey{}, domain.ErrAPIKeyNotFound
	}
	return key, nil
}

type stubGrants struct {
	scopes map[string][]string
}

func (s stubGrants) ListGrantScopes(_ context.Context, applicationID string, subject authz.Subject) ([]string, error) {
	return s.scopes[applicationID+"|"+subject.String()], nil
}

type stubMarkers struct{}

func (stubMarkers) IsInstanceAdministrator(_ context.Context, _ string) (bool, error) {
	return false, nil
}

type stubApplications struct {
	apps map[string]domain.Application
}

func (s stubApplications) BySlug(_ context.Context, slug string) (domain.Application, error) {
	application, ok := s.apps[slug]
	if !ok {
		return domain.Application{}, domain.ErrApplicationNotFound
	}
	return application, nil
}

const (
	chainSessionID = "chain-session-0001"
	chainSecret    = "i18n_k_abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG"
	chainAppID     = "app-0001"
	chainUserID    = "user-0001"
	chainKeyID     = "key-0001"
)

// chain builds the full middleware chain: Authenticator(Middleware) wrapping
// one gate handler, over stub ports and a REAL engine.
func chain(t *testing.T, gate func(e *reqscope.Enforcer) http.HandlerFunc, antiEnumeration bool) http.Handler {
	t.Helper()
	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	authenticator, err := reqscope.NewAuthenticator(
		stubSessions{valid: map[string]string{chainSessionID: chainUserID}},
		stubAPIKeys{valid: map[string]domain.APIKey{
			chainSecret: {ID: chainKeyID, ApplicationID: chainAppID, State: domain.APIKeyStateActive},
		}},
		policy,
	)
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	engine := authz.NewEngine(
		stubGrants{scopes: map[string][]string{
			chainAppID + "|user:" + chainUserID:   {"ns:env1:ns1:content.read"},
			chainAppID + "|api-key:" + chainKeyID: {"ns:env1:ns1:content.read"},
		}},
		stubMarkers{},
	)
	options := []reqscope.EnforcerOption{}
	if antiEnumeration {
		options = append(options, reqscope.WithAntiEnumeration())
	}
	enforcer, err := reqscope.NewEnforcer(engine,
		stubApplications{apps: map[string]domain.Application{
			"acme": {ID: chainAppID, Slug: "acme"},
		}}, options...)
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	return authenticator.Middleware(gate(enforcer))
}

func TestChainSessionCookieReachesGate(t *testing.T) {
	handler := chain(t, func(e *reqscope.Enforcer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			application, ok := e.ResolveApplication(w, r, "acme")
			if !ok {
				return
			}
			if !e.AuthorizeSingle(w, r, authz.ActionContentRead, application.ID, "env1", "ns1") {
				return
			}
			w.WriteHeader(http.StatusOK)
		}
	}, false)

	// Valid session cookie for a user holding ns:env1:ns1:content.read.
	request := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: chainSessionID})
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("chain status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}

	// The same user on an ungranted namespace: 403 through the real chain.
	handler = chain(t, func(e *reqscope.Enforcer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			application, ok := e.ResolveApplication(w, r, "acme")
			if !ok {
				return
			}
			if !e.AuthorizeSingle(w, r, authz.ActionContentRead, application.ID, "env1", "ns9") {
				return
			}
			w.WriteHeader(http.StatusOK)
		}
	}, false)
	request = httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: chainSessionID})
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("ungranted chain status = %d, want 403 (body %s)", recorder.Code, recorder.Body.String())
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if envelope.Error.Code != reqscope.CodePermissionDenied {
		t.Fatalf("code = %q, want %q", envelope.Error.Code, reqscope.CodePermissionDenied)
	}
}

func TestChainAPIKeyReachesGate(t *testing.T) {
	handler := chain(t, func(e *reqscope.Enforcer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			authorized, ok := e.FilterAuthorized(w, r, authz.ActionContentRead, chainAppID, "env1", []string{"ns1", "ns9"})
			if !ok {
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"namespaces": authorized})
		}
	}, false)

	request := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	request.Header.Set("Authorization", "Bearer "+chainSecret)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("api-key chain status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Namespaces []string `json:"namespaces"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(body.Namespaces) != 1 || body.Namespaces[0] != "ns1" {
		t.Fatalf("filtered listing = %v, want [ns1]", body.Namespaces)
	}
}

func TestChainRejectsUnauthenticatedBeforeGate(t *testing.T) {
	gateRan := false
	handler := chain(t, func(e *reqscope.Enforcer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			gateRan = true
			w.WriteHeader(http.StatusOK)
		}
	}, false)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/x", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous chain status = %d, want 401", recorder.Code)
	}
	if gateRan {
		t.Fatal("gate handler ran for an unauthenticated request")
	}
}

func TestChainAntiEnumerationSingleLookup(t *testing.T) {
	// Under the policy, the ungranted single lookup answers the fixed 404
	// through the full chain.
	handler := chain(t, func(e *reqscope.Enforcer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			application, ok := e.ResolveApplication(w, r, "acme")
			if !ok {
				return
			}
			if !e.AuthorizeSingle(w, r, authz.ActionContentRead, application.ID, "env1", "ns9") {
				return
			}
			w.WriteHeader(http.StatusOK)
		}
	}, true)
	request := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: chainSessionID})
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("policy chain status = %d, want 404 (body %s)", recorder.Code, recorder.Body.String())
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if envelope.Error.Code != reqscope.CodeResourceNotFound {
		t.Fatalf("code = %q, want %q", envelope.Error.Code, reqscope.CodeResourceNotFound)
	}
}
