package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/reqscope"
)

// TestBypassCSRF pins the CSRF-bypass decision (P2-014 round-1 MAJOR-6 M2 +
// Quality m3). The invariant: ONLY a confirmed API-key (machine) identity bound
// by the reqscope Authenticator bypasses the browser CSRF flow; user
// (session-cookie) identities and absent/malformed identities do NOT (fail
// closed). A mutant that removes the API-key bypass — or that widens it to any
// request carrying an Authorization header regardless of the authenticated
// identity — fails here.
func TestBypassCSRF(t *testing.T) {
	apiKey := reqscope.Identity{
		Subject:             authz.Subject{Kind: authz.SubjectAPIKey, ID: "key-1"},
		APIKeyApplicationID: "app-1",
	}
	user := reqscope.Identity{Subject: authz.Subject{Kind: authz.SubjectUser, ID: "user-1"}}

	cases := []struct {
		name     string
		identity reqscope.Identity
		ok       bool
		want     bool
	}{
		{name: "confirmed api-key identity bypasses", identity: apiKey, ok: true, want: true},
		{name: "user session identity does not bypass", identity: user, ok: true, want: false},
		{name: "absent identity does not bypass (fail closed)", identity: reqscope.Identity{}, ok: false, want: false},
		{name: "malformed identity does not bypass even if api-key shaped", identity: apiKey, ok: false, want: false},
		{name: "zero identity with ok does not bypass", identity: reqscope.Identity{}, ok: true, want: false},
	}
	for _, tc := range cases {
		if got := bypassCSRF(tc.identity, tc.ok); got != tc.want {
			t.Errorf("%s: bypassCSRF() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestCSRFMiddleware pins the CSRF wiring (P2-014 round-1 MAJOR-6 M2): safe
// methods skip the CSRF check entirely, and a mutation WITHOUT a confirmed
// API-key identity in the request context fails closed into the CSRF check
// rather than reaching the protected handler. The API-key bypass decision
// itself is pinned by TestBypassCSRF; the reqscope Authenticator (which binds
// the identity this middleware reads) is pinned by the reqscope package tests.
func TestCSRFMiddleware(t *testing.T) {
	var nextCalled, csrfCalled bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { nextCalled = true })
	csrfCheck := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { csrfCalled = true })
	handler := csrfMiddleware(csrfCheck, next)

	reset := func() { nextCalled, csrfCalled = false, false }

	// Safe methods reach the protected handler with no CSRF check.
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		reset()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/v1/applications", nil))
		if !nextCalled || csrfCalled {
			t.Errorf("%s: next=%v csrf=%v, want next only (safe method skips CSRF)", method, nextCalled, csrfCalled)
		}
	}

	// Mutations with NO confirmed API-key identity in the context fail closed
	// into the CSRF check (the protected handler is NOT reached directly).
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		reset()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/v1/applications", nil))
		if nextCalled || !csrfCalled {
			t.Errorf("%s without api-key identity: next=%v csrf=%v, want csrf only (fail closed)", method, nextCalled, csrfCalled)
		}
	}
}

// TestCSRFForCookieMutationsNilGuard pins that a nil identity handler leaves
// the wrapped handler unchanged (the composition root only wraps CSRF when the
// identity stack provides a handler).
func TestCSRFForCookieMutationsNilGuard(t *testing.T) {
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true })
	handler := csrfForCookieMutations(nil, next)
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/applications", nil))
	if !called {
		t.Error("csrfForCookieMutations(nil, next) did not delegate to next")
	}
}
