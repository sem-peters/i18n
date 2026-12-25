package conformance

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/identity"
)

// OverloadProtectionSuite is the executable mapping for `make security
// SUITE=overload_protection` (P8-007, REQ SEC-004, PERF-002). It proves the
// abuse controls pass attack-shaped load while the benchmark defaults keep
// permitting normal operations:
//
//   - expensive-operation limits: export concurrency 503 and write rate
//     limit 429, both with Retry-After (reused from the proven bulk_overload
//     case bodies — each case runs on its own fresh isolated target);
//   - retry headers on 429 and 503;
//   - benchmark-default compatibility: the default controls permit normal
//     operations (PERF-002);
//   - authentication buckets: the login per-IP and per-account buckets shed
//     abuse with 429 rate_limited plus Retry-After.
//
// Honest gap (recorded in ADR-0074): WebSocket connection-concurrency and
// auto-translate job-concurrency limits are NOT yet implemented in
// internal/realtime / internal/autotranslate; those controls remain open
// implementation work for P8-007 and are not claimed here.
func OverloadProtectionSuite() Suite {
	return Suite{
		Name: "overload_protection",
		Cases: []Case{
			{Name: "export_concurrency_limit_503_with_retry_after", Requirements: []string{"SEC-004"}, Run: bulkOverloadExportConcurrency503},
			{Name: "write_rate_limit_429_with_retry_after", Requirements: []string{"SEC-004"}, Run: bulkOverloadWriteRateLimit429},
			{Name: "retry_after_header_on_429_and_503", Requirements: []string{"SEC-004"}, Run: bulkOverloadRetryAfterHeader},
			{Name: "defaults_permit_normal_operations", Requirements: []string{"SEC-004", "PERF-002"}, Run: bulkOverloadDefaultsPermitNormal},
			{Name: "auth_login_per_ip_bucket_429", Requirements: []string{"SEC-004"}, Run: overloadLoginPerIPBucket},
			{Name: "auth_login_per_account_bucket_429", Requirements: []string{"SEC-004"}, Run: overloadLoginPerAccountBucket},
		},
	}
}

// overloadLoginAttempt posts one login with the given remote address and
// returns the recorded response.
func overloadLoginAttempt(t *testing.T, routes http.Handler, remoteAddr, email, password string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/login",
		strings.NewReader(fmt.Sprintf(`{"email":%q,"password":%q}`, email, password)))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remoteAddr
	recorder := httptest.NewRecorder()
	routes.ServeHTTP(recorder, req)
	return recorder
}

// overloadLoginPerIPBucket proves the login per-IP bucket sheds abuse: with
// the documented default (30/min per IP, burst 10) and a frozen clock, the
// eleventh rapid attempt from one address is 429 rate_limited with a
// Retry-After hint, while the first ten reach credential verification
// (401 authentication_failed). Each attempt uses a distinct account email so
// the per-account bucket never fills and the assertion isolates the per-IP
// bucket; a different address with a fresh account is still admitted.
func overloadLoginPerIPBucket(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	handler, _ := deploymentIdentityHandler(t, ctx, fixture, identity.ModeLoopbackHTTP)
	routes := handler.Routes()

	const burst = 10 // DefaultLoginRateLimitConfig PerIPBurst
	for attempt := 1; attempt <= burst; attempt++ {
		email := fmt.Sprintf("user%d@example.com", attempt)
		resp := overloadLoginAttempt(t, routes, "203.0.113.7:5000", email, "wrong-password")
		if resp.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401 (bucket must still admit within burst); body: %s", attempt, resp.Code, resp.Body.String())
		}
	}
	resp := overloadLoginAttempt(t, routes, "203.0.113.7:5000", "user11@example.com", "wrong-password")
	if resp.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt %d status = %d, want 429; body: %s", burst+1, resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "rate_limited") {
		t.Fatalf("over-budget login body missing rate_limited: %s", resp.Body.String())
	}
	if resp.Header().Get("Retry-After") == "" {
		t.Fatal("over-budget login must carry a Retry-After hint")
	}

	// A different address with a fresh account bucket is still admitted.
	other := overloadLoginAttempt(t, routes, "203.0.113.8:5000", "user12@example.com", "wrong-password")
	if other.Code != http.StatusUnauthorized {
		t.Fatalf("different-address attempt status = %d, want 401 (per-IP buckets are independent)", other.Code)
	}
}

// overloadLoginPerAccountBucket proves the login per-account bucket sheds
// credential-stuffing against one account from many addresses: with the
// documented default (10/min per account, burst 5) and a frozen clock, the
// sixth attempt for one account — each from a distinct address with a fresh
// per-IP bucket — is 429 rate_limited with a Retry-After hint.
func overloadLoginPerAccountBucket(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	fixture.createUser(t, "admin@example.com", "correct-horse-battery-staple")
	handler, _ := deploymentIdentityHandler(t, ctx, fixture, identity.ModeLoopbackHTTP)
	routes := handler.Routes()

	const burst = 5 // DefaultLoginRateLimitConfig PerAccountBurst
	for attempt := 1; attempt <= burst; attempt++ {
		resp := overloadLoginAttempt(t, routes, fmt.Sprintf("198.51.100.%d:5000", attempt), "admin@example.com", "wrong-password")
		if resp.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401 (account bucket must still admit within burst); body: %s", attempt, resp.Code, resp.Body.String())
		}
	}
	resp := overloadLoginAttempt(t, routes, "198.51.100.99:5000", "admin@example.com", "wrong-password")
	if resp.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt %d status = %d, want 429; body: %s", burst+1, resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "rate_limited") {
		t.Fatalf("over-budget account login body missing rate_limited: %s", resp.Body.String())
	}
	if resp.Header().Get("Retry-After") == "" {
		t.Fatal("over-budget account login must carry a Retry-After hint")
	}

	// A different account is unaffected by the first account's bucket.
	fixture.createUser(t, "other@example.com", "correct-horse-battery-staple")
	other := overloadLoginAttempt(t, routes, "198.51.100.100:5000", "other@example.com", "wrong-password")
	if other.Code != http.StatusUnauthorized {
		t.Fatalf("different-account attempt status = %d, want 401 (per-account buckets are independent)", other.Code)
	}
}
