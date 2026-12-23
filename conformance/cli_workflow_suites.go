package conformance

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/sempeters/i18n/api/client"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
)

// CLIWriteIdempotencySuite is the executable mapping for the CLI write
// idempotency verification gate (implementation plan P2-011: `make e2e
// SUITE=cli_write_idempotency`, REQ API-008, CLT-004). It runs the public
// client package (api/client) — the same code cmd/i18nctl drives — against the
// real P2-009 canonical translation HTTP surface over real HTTP with real
// API-key credentials and the real API-008 idempotency primitive, on every
// selected backend leg.
//
// The suite is the idempotency-focused view of the CLI slice: the API-008
// four-case rendering through the client (first-execution success, recorded
// failure, replay, payload-mismatch 409), the retention-expiry 410 boundary
// with no re-execution, and concurrent single-flight coordination — the exact
// behaviors API-008 names in its Verify clause. It complements (and reuses the
// case bodies of) the broader cli_translation_slice suite rather than
// duplicating them.
func CLIWriteIdempotencySuite() Suite {
	return Suite{
		Name: "cli_write_idempotency",
		Cases: []Case{
			{Name: "replay_and_payload_mismatch", Requirements: []string{"API-008", "CLT-004"}, Run: cliWriteIdempotency},
			{Name: "expiry_410_no_reexecution", Requirements: []string{"API-008", "CLT-004"}, Run: cliExpiry410},
			{Name: "concurrent_single_flight", Requirements: []string{"API-008", "CLT-004"}, Run: cliConcurrentSingleFlight},
		},
	}
}

// CLIAuthSuite is the executable mapping for the CLI authentication
// verification gate (implementation plan P2-011: `make security
// SUITE=cli_auth`, REQ CLT-005, CLT-002, CLT-004). It runs the public client
// package against the real P2-009 HTTP surface with real API-key credentials
// on every selected backend leg.
//
// Scope is deliberately the IMPLEMENTABLE subset of the plan's cli_auth case
// list. The done-when text names "local login, OIDC device flow, and token
// expiry/refresh", but the P2-001 server routes for those flows are
// contract-only until the server task that mounts them lands (ADR-0021); they
// are externally blocked, not CLI defects, and are reconciled in ADR-0039
// (round-1 MAJOR-8). The cases here prove what the CLI authentication slice
// can genuinely prove through the public client today: API-key credential
// authentication, credential revocation taking effect (the logout lifecycle),
// and protected secret handling in transit.
func CLIAuthSuite() Suite {
	return Suite{
		Name: "cli_auth",
		Cases: []Case{
			{Name: "api_key", Requirements: []string{"CLT-005", "CLT-002"}, Run: cliNativeIdentity},
			{Name: "credential_revocation", Requirements: []string{"CLT-005"}, Run: cliCredentialRevocation},
			{Name: "protected_storage", Requirements: []string{"CLT-004", "CLT-005"}, Run: cliProtectedStorage},
			{Name: "verify_credential", Requirements: []string{"CLT-005", "CLT-002"}, Run: cliVerifyCredential},
		},
	}
}

// cliConcurrentSingleFlight proves API-008 single-flight coordination through
// the public client: N concurrent mutations carrying one canonical idempotency
// key and one payload execute exactly once, and every other caller replays the
// original result. The outcome is timing-independent — whether the callers
// truly overlap (single-flight: one leader, the rest wait and replay) or arrive
// sequentially (the first records, the rest replay the recorded result) — so
// exactly one first-execution and N-1 replays is deterministic, and the stored
// value reflects a single execution at revision 1.
func cliConcurrentSingleFlight(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	// One canonical caller-supplied key shared by every concurrent caller.
	key, err := client.NewULID(ctx.Clock.Now())
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}

	const callers = 8
	start := make(chan struct{})
	type outcome struct {
		replayed bool
		err      error
	}
	results := make(chan outcome, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, replayed, err := apiClient.PutValue(bg, app, "dev", "app", "flight.key", "en", "once", client.PutValueOptions{IdempotencyKey: key})
			results <- outcome{replayed: replayed, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	executions, replays := 0, 0
	for result := range results {
		if result.err != nil {
			t.Errorf("concurrent PutValue: %v", result.err)
			continue
		}
		if result.replayed {
			replays++
		} else {
			executions++
		}
	}
	if executions != 1 {
		t.Errorf("first-executions = %d, want exactly 1 (single-flight)", executions)
	}
	if replays != callers-1 {
		t.Errorf("replays = %d, want %d", replays, callers-1)
	}

	// No re-execution: the stored value reflects exactly one write.
	resource, err := apiClient.GetValue(bg, app, "dev", "app", "flight.key", "en")
	if err != nil {
		t.Fatalf("GetValue: %v", err)
	}
	if resource.Value == nil || *resource.Value != "once" || resource.ValueRevision != "1" {
		t.Errorf("stored value = %+v, want %q at revision 1 (one execution)", resource.Value, "once")
	}
}

// cliCredentialRevocation proves the CLI credential lifecycle through the
// public client: a valid API key authenticates, and once that key is revoked
// server-side the very next client request is rejected 401 — revocation (the
// logout lifecycle) takes effect immediately rather than lingering on a cached
// decision. This is the implementable through-client evidence for the plan's
// "logout" cli_auth case (CLT-005).
func cliCredentialRevocation(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application := fixture.setupApp(t, "acme")
	keyID, secret := fixture.createAPIKey(t, application.ID, "suite")
	fixture.grantAPIKeyAll(t, application.ID, keyID, domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	apiClient := newCLIClient(t, ctx, handler, secret)
	bg := context.Background()
	app := application.Slug

	// The credential authenticates before revocation (a missing key is 404,
	// not 401 — the credential worked).
	_, err := apiClient.GetKey(bg, app, "dev", "app", "missing")
	var clientErr *client.Error
	if !errors.As(err, &clientErr) || clientErr.Status != 404 {
		t.Fatalf("pre-revocation GetKey err = %v, want 404 (credential accepted)", err)
	}

	// Revoke the key server-side and invalidate the engine decision cache
	// (ADR-0035 section 6 wiring), exactly as a composition root would.
	if err := fixture.apiKeys.Revoke(bg, application.ID, keyID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	fixture.engine.InvalidateAll()

	// The next request with the revoked credential is 401 — revocation took
	// effect; the CLI would now surface exit 3 (unauthenticated).
	_, err = apiClient.GetKey(bg, app, "dev", "app", "missing")
	if !errors.As(err, &clientErr) {
		t.Fatalf("post-revocation err = %v, want *client.Error", err)
	}
	if clientErr.Status != 401 {
		t.Errorf("post-revocation status = %d, want 401", clientErr.Status)
	}
	if got := clientErr.ExitCode(); got != client.ExitUnauthenticated {
		t.Errorf("post-revocation exit code = %d, want %d", got, client.ExitUnauthenticated)
	}
}

// cliVerifyCredential proves the VerifyCredential probe end to end against the
// production handler stack (round-5 FIX-7). A valid API key is reported
// authenticated: the probe path targets the deliberately nonexistent
// "i18nctl-probe" application, so the request passes authentication and the
// resolution layer answers a uniform 404 resource_not_found (anti-enumeration
// makes a missing application and a cross-application bind indistinguishable) —
// which the client reads as "handler reached". An unknown key is definitively
// rejected with a clean 401. This is the through-production-stack evidence for
// the probe-based verification the CLI login relies on, and it exercises the
// 404 error-media-type requirement (round-5 FIX-4) against the real server.
func cliVerifyCredential(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	_, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	bg := context.Background()

	// A valid API-key credential is reported authenticated.
	goodClient := newCLIClient(t, ctx, handler, secret)
	authed, err := goodClient.VerifyCredential(bg)
	if err != nil {
		t.Fatalf("VerifyCredential(valid) error = %v, want nil (authenticated)", err)
	}
	if !authed {
		t.Error("VerifyCredential(valid) = false, want true (credential accepted; probe reached the handler)")
	}

	// An unknown API-key secret is definitively rejected (clean 401 refusal,
	// not an indeterminate error).
	badClient := newCLIClient(t, ctx, handler, "i18n_k_wrongsecretwrongsecretwrongsecret12")
	authed, err = badClient.VerifyCredential(bg)
	if err != nil {
		t.Fatalf("VerifyCredential(invalid) error = %v, want nil (clean 401 rejection)", err)
	}
	if authed {
		t.Error("VerifyCredential(invalid) = true, want false (credential rejected)")
	}
}

// captureTransport records each request's URL and Authorization header before
// delegating, so a case can assert where a credential travels.
type captureTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	urls []string
	auth []string
}

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.urls = append(c.urls, req.URL.String())
	c.auth = append(c.auth, req.Header.Get("Authorization"))
	c.mu.Unlock()
	return c.base.RoundTrip(req)
}

func (c *captureTransport) snapshot() (urls, auth []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.urls...), append([]string(nil), c.auth...)
}

// cliProtectedStorage proves the CLT-004/CLT-005 secret-handling contract
// through the public client: the API-key secret travels only in the
// Authorization bearer header — never in the request URL — and is never echoed
// back in a response body or a structured error message. This is the
// through-client evidence for the plan's "protected_storage" cli_auth case;
// the 0600 on-disk permission half is pinned by the cmd/i18nctl token-store
// unit tests.
func cliProtectedStorage(t *testing.T, ctx *Context) {
	fixture := newP2_009Fixture(t, ctx)
	application, secret := fixture.setupAPIKey(t, "acme", domain.ScopeContentRead, domain.ScopeContentWrite)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	capture := &captureTransport{base: http.DefaultTransport}
	apiClient, err := client.New(server.URL, secret,
		client.WithHTTPClient(&http.Client{Transport: capture}),
		client.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	bg := context.Background()
	app := application.Slug

	// A successful read and a structured error both flow through the capture
	// transport.
	if _, _, err := apiClient.PutValue(bg, app, "dev", "app", "secret.key", "en", "v", client.PutValueOptions{}); err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	_, err = apiClient.GetKey(bg, app, "dev", "app", "absent.key")
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("GetKey absent err = %v, want *client.Error", err)
	}

	urls, auth := capture.snapshot()
	if len(urls) == 0 {
		t.Fatal("capture transport recorded no requests")
	}
	for i, rawURL := range urls {
		if strings.Contains(rawURL, secret) {
			t.Errorf("request %d URL contains the API-key secret: %q", i, rawURL)
		}
		if i < len(auth) && auth[i] != "Bearer "+secret {
			t.Errorf("request %d Authorization = %q, want the bearer credential", i, auth[i])
		}
	}
	// The structured error must not echo the secret in its message or code.
	if strings.Contains(clientErr.Message, secret) || strings.Contains(clientErr.Code, secret) {
		t.Errorf("error envelope echoes the API-key secret: code %q message %q", clientErr.Code, clientErr.Message)
	}
}
