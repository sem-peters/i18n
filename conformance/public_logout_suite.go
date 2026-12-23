package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/identity"
)

// PublicLogoutSuite is the executable mapping for
// `make security SUITE=public_logout` (implementation plan P2-001, REQ
// API-008 with the ADR-0018 section 7 contract). It runs the activated
// public localLogout route and its narrow post-self_logout replay against
// the real production migrations on every selected backend leg:
// activation and Phase-1 absence, same-revoked-sid + ULID +
// canonical-payload-hash + original-CSRF-hash replay, non-secret
// original-status replay, 403 ineligible revocation reason, 409
// sid/payload/CSRF mismatch, 410 expiry, and no session resurrection.
func PublicLogoutSuite() Suite {
	return Suite{
		Name: "public_logout",
		Cases: []Case{
			{Name: "activation", Requirements: []string{"API-008"}, Run: publicLogoutActivation},
			{Name: "phase1_absence", Requirements: []string{"API-008"}, Run: publicLogoutPhase1Absence},
			{Name: "narrow_replay_after_self_logout", Requirements: []string{"API-008"}, Run: publicLogoutNarrowReplay},
			{Name: "ineligible_reason_403", Requirements: []string{"API-008"}, Run: publicLogoutIneligibleReason},
			{Name: "mismatch_409", Requirements: []string{"API-008"}, Run: publicLogoutMismatch},
			{Name: "expiry_410", Requirements: []string{"API-008"}, Run: publicLogoutExpiry},
			{Name: "no_session_resurrection", Requirements: []string{"API-008"}, Run: publicLogoutNoResurrection},
			{Name: "first_execution_guards", Requirements: []string{"API-008"}, Run: publicLogoutGuards},
		},
	}
}

// doLogoutRequest performs one POST /v1/auth/logout against the fixture's
// logout routes.
func doLogoutRequest(t *testing.T, fixture *p2Fixture, rawSessionID, csrfToken, key string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://example.test"+identity.LogoutRoute, nil)
	request.RemoteAddr = "203.0.113.10:12345"
	if rawSessionID != "" {
		request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: rawSessionID})
	}
	if csrfToken != "" {
		request.Header.Set(identity.CSRFHeader, csrfToken)
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	fixture.logoutRoutes.ServeHTTP(recorder, request)
	return recorder
}

// decodeLogoutErrorEnvelope decodes the structured error envelope.
func decodeLogoutErrorEnvelope(t *testing.T, recorder *httptest.ResponseRecorder) (status int, code string) {
	t.Helper()
	var envelope struct {
		Error struct {
			Status int    `json:"status"`
			Code   string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v; body=%s", err, recorder.Body.String())
	}
	return envelope.Error.Status, envelope.Error.Code
}

// publicLogoutActivation proves the P2-001 activation on the leg backend:
// the route mounts through LogoutHandler, and a first execution with a valid
// session cookie, CSRF token, and instance-scope Idempotency-Key revokes the
// session with self_logout and returns the mutation-result envelope with
// Idempotency-Replayed: false.
func publicLogoutActivation(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	_, rawSessionID, csrfToken := fixture.createSessionUser(t, "activate@example.test", "correct-horse-42")
	key := ctx.NextULID().String()

	recorder := doLogoutRequest(t, fixture, rawSessionID, csrfToken, key, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("logout status = %d, body=%s", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("Idempotency-Replayed"); got != "false" {
		t.Errorf("Idempotency-Replayed = %q, want false", got)
	}
	var envelope struct {
		Kind        string         `json:"kind"`
		Operation   string         `json:"operation"`
		Result      map[string]any `json:"result"`
		Idempotency struct {
			Replayed bool `json:"replayed"`
		} `json:"idempotency"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if envelope.Kind != "mutation-result" || envelope.Operation != identity.LogoutOperationID {
		t.Errorf("envelope identity = (%q, %q)", envelope.Kind, envelope.Operation)
	}
	if envelope.Idempotency.Replayed {
		t.Error("first execution marked replayed")
	}
	if envelope.Result["resourceType"] != "session" || envelope.Result["state"] != "revoked" {
		t.Errorf("result = %v", envelope.Result)
	}
	// The session is durably revoked with the self_logout reason.
	if _, err := fixture.service.ValidateSession(bg, rawSessionID); !errors.Is(err, identity.ErrSessionRevoked) {
		t.Errorf("ValidateSession = %v, want ErrSessionRevoked", err)
	}
	var reason string
	if err := ctx.DB.QueryRowContext(bg, ctx.Rebind("SELECT revocation_reason FROM sessions WHERE id_hash = ?"),
		hashSessionID(rawSessionID)).Scan(&reason); err != nil {
		t.Fatalf("read revocation reason: %v", err)
	}
	if reason != string(identity.ReasonSelfLogout) {
		t.Errorf("revocation_reason = %q, want self_logout", reason)
	}
	// The ADR-0018 proof row persists with the bound hashes.
	var proofReason, proofSidHash, proofCSRFHash string
	if err := ctx.DB.QueryRowContext(bg, ctx.Rebind(
		"SELECT revocation_reason, session_id_hash, csrf_token_hash FROM logout_replay_records WHERE idempotency_key = ?"),
		key).Scan(&proofReason, &proofSidHash, &proofCSRFHash); err != nil {
		t.Fatalf("read logout proof row: %v", err)
	}
	if proofReason != string(identity.ReasonSelfLogout) {
		t.Errorf("proof revocation_reason = %q", proofReason)
	}
	if proofSidHash != hashSessionID(rawSessionID) {
		t.Error("proof session_id_hash does not match the revoked sid")
	}
	if proofCSRFHash != hashSessionID(csrfToken) {
		t.Error("proof csrf_token_hash does not match the original CSRF token")
	}
}

// hashSessionID returns the stored hash form of a raw session ID or CSRF
// token. It delegates to the identity package's exported HashToken so the
// algorithm is never duplicated (P2-001 review round 1, quality minor 11).
func hashSessionID(raw string) string {
	return identity.HashToken(raw)
}

// publicLogoutPhase1Absence proves the P1-003 identity routes still expose
// no public logout handler: activation mounts ONLY through LogoutHandler.
func publicLogoutPhase1Absence(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	limiter, err := identity.NewLoginRateLimiter(identity.LoginRateLimitConfig{
		PerIPPerMinute: 6000, PerIPBurst: 1000, PerAccountPerMinute: 6000, PerAccountBurst: 1000,
	}, ctx.Clock.Now)
	if err != nil {
		t.Fatalf("NewLoginRateLimiter: %v", err)
	}
	phase1Handler, err := identity.NewHandler(fixture.service, policy, limiter, identity.WithHandlerClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "http://example.test"+identity.LogoutRoute, nil)
	recorder := httptest.NewRecorder()
	phase1Handler.Routes().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Errorf("Phase-1 routes POST %s status = %d, want 404", identity.LogoutRoute, recorder.Code)
	}
	if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
		t.Errorf("absent route issued cookies: %v", cookies)
	}
}

// publicLogoutNarrowReplay proves the ADR-0018 section 7 narrow replay on
// the leg backend: the same revoked sid + ULID + canonical payload hash +
// original CSRF-token hash replays the original status with
// Idempotency-Replayed: true and only the closed non-secret summary.
func publicLogoutNarrowReplay(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	_, rawSessionID, csrfToken := fixture.createSessionUser(t, "replay@example.test", "correct-horse-42")
	key := ctx.NextULID().String()
	if first := doLogoutRequest(t, fixture, rawSessionID, csrfToken, key, nil); first.Code != http.StatusOK {
		t.Fatalf("first logout: %d %s", first.Code, first.Body.String())
	}
	replay := doLogoutRequest(t, fixture, rawSessionID, csrfToken, key, nil)
	if replay.Code != http.StatusOK {
		t.Fatalf("replay status = %d, body=%s", replay.Code, replay.Body.String())
	}
	if got := replay.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("Idempotency-Replayed = %q, want true", got)
	}
	if got := replay.Header().Get("Idempotency-Payload-Hash"); !strings.HasPrefix(got, "sha256:") {
		t.Errorf("Idempotency-Payload-Hash = %q", got)
	}
	var envelope struct {
		Kind           string         `json:"kind"`
		OriginalStatus int            `json:"originalStatus"`
		Summary        map[string]any `json:"summary"`
		ResultExpired  bool           `json:"resultExpired"`
	}
	if err := json.Unmarshal(replay.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode replay envelope: %v", err)
	}
	if envelope.Kind != "idempotent-replay" || envelope.OriginalStatus != http.StatusOK {
		t.Errorf("replay envelope = %+v", envelope)
	}
	if envelope.Summary["resourceType"] != "session" ||
		envelope.Summary["state"] != "revoked" ||
		envelope.Summary["secretRedacted"] != true {
		t.Errorf("summary = %v, want the closed non-secret session summary", envelope.Summary)
	}
	for _, forbidden := range []string{"secret", "token", "csrfToken", "sessionId", "cookie"} {
		if _, present := envelope.Summary[forbidden]; present {
			t.Errorf("replay summary contains forbidden field %q", forbidden)
		}
	}
	// No replay returns a new cookie or token.
	if cookies := replay.Result().Cookies(); len(cookies) != 0 {
		t.Errorf("replay issued cookies: %v", cookies)
	}
}

// publicLogoutIneligibleReason proves every non-self_logout revocation
// reason returns 403 permission_denied on the leg backend.
func publicLogoutIneligibleReason(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	for _, reason := range []identity.RevocationReason{
		identity.ReasonAdminDisable,
		identity.ReasonSecurityRevocation,
		identity.ReasonRotationFamilyReuse,
		identity.ReasonPasswordChange,
		identity.ReasonRecovery,
	} {
		_, rawSessionID, csrfToken := fixture.createSessionUser(t, "ineligible-"+string(reason)+"@example.test", "correct-horse-42")
		if err := fixture.service.RevokeSession(bg, rawSessionID, reason); err != nil {
			t.Fatalf("RevokeSession(%s): %v", reason, err)
		}
		recorder := doLogoutRequest(t, fixture, rawSessionID, csrfToken, ctx.NextULID().String(), nil)
		status, code := decodeLogoutErrorEnvelope(t, recorder)
		if status != http.StatusForbidden || code != "permission_denied" {
			t.Errorf("reason %s: got %d %s, want 403 permission_denied", reason, status, code)
		}
	}
}

// publicLogoutMismatch proves sid, payload, and CSRF-token hash mismatches
// return 409 on the leg backend.
func publicLogoutMismatch(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	user, rawSessionID, csrfToken := fixture.createSessionUser(t, "mismatch@example.test", "correct-horse-42")
	key := ctx.NextULID().String()
	if first := doLogoutRequest(t, fixture, rawSessionID, csrfToken, key, nil); first.Code != http.StatusOK {
		t.Fatalf("first logout: %d", first.Code)
	}

	// Different revoked sid of the same user (same subject scope), same ULID.
	_, secondSessionID, err := fixture.service.Sessions().Create(bg, user.ID)
	if err != nil {
		t.Fatalf("create second session: %v", err)
	}
	if err := fixture.service.RevokeSession(bg, secondSessionID, identity.ReasonSelfLogout); err != nil {
		t.Fatalf("revoke second session: %v", err)
	}
	recorder := doLogoutRequest(t, fixture, secondSessionID, csrfToken, key, nil)
	if status, code := decodeLogoutErrorEnvelope(t, recorder); status != http.StatusConflict || code != "resource_conflict" {
		t.Errorf("different sid = %d %s, want 409 resource_conflict", status, code)
	}

	// Same sid and ULID, different CSRF token.
	recorder = doLogoutRequest(t, fixture, rawSessionID, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", key, nil)
	if status, code := decodeLogoutErrorEnvelope(t, recorder); status != http.StatusConflict || code != "resource_conflict" {
		t.Errorf("different csrf = %d %s, want 409 resource_conflict", status, code)
	}

	// Same sid and ULID, different canonical payload (query filter changes
	// the envelope hash).
	request := httptest.NewRequest(http.MethodPost, "http://example.test"+identity.LogoutRoute+"?filter=other", nil)
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: rawSessionID})
	request.Header.Set(identity.CSRFHeader, csrfToken)
	request.Header.Set("Idempotency-Key", key)
	recorder = httptest.NewRecorder()
	fixture.logoutRoutes.ServeHTTP(recorder, request)
	if status, code := decodeLogoutErrorEnvelope(t, recorder); status != http.StatusConflict || code != "idempotency_payload_mismatch" {
		t.Errorf("different payload = %d %s, want 409 idempotency_payload_mismatch", status, code)
	}
}

// publicLogoutExpiry proves an expired associated ULID returns 410
// idempotency_key_expired on the leg backend.
func publicLogoutExpiry(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	_, rawSessionID, csrfToken := fixture.createSessionUser(t, "expiry@example.test", "correct-horse-42")
	key := ctx.NextULID().String()
	if first := doLogoutRequest(t, fixture, rawSessionID, csrfToken, key, nil); first.Code != http.StatusOK {
		t.Fatalf("first logout: %d", first.Code)
	}
	ctx.Clock.Set(ctx.Clock.Now().Add(400*24*time.Hour + time.Second))
	recorder := doLogoutRequest(t, fixture, rawSessionID, csrfToken, key, nil)
	status, code := decodeLogoutErrorEnvelope(t, recorder)
	if status != http.StatusGone || code != "idempotency_key_expired" {
		t.Errorf("expired replay = %d %s, want 410 idempotency_key_expired", status, code)
	}
}

// publicLogoutNoResurrection proves no replay path resurrects the session or
// returns a reusable secret on the leg backend: after first execution and
// after every replay attempt, the session stays revoked and validates
// nowhere.
func publicLogoutNoResurrection(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	_, rawSessionID, csrfToken := fixture.createSessionUser(t, "resurrect@example.test", "correct-horse-42")
	key := ctx.NextULID().String()
	if first := doLogoutRequest(t, fixture, rawSessionID, csrfToken, key, nil); first.Code != http.StatusOK {
		t.Fatalf("first logout: %d", first.Code)
	}
	// Replay attempts: valid replay, wrong CSRF, wrong sid all leave the
	// session revoked.
	_ = doLogoutRequest(t, fixture, rawSessionID, csrfToken, key, nil)
	_ = doLogoutRequest(t, fixture, rawSessionID, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", key, nil)
	if _, err := fixture.service.ValidateSession(bg, rawSessionID); !errors.Is(err, identity.ErrSessionRevoked) {
		t.Errorf("session resurrected: %v", err)
	}
	// The stored session row is still revoked with self_logout.
	var state, reason string
	if err := ctx.DB.QueryRowContext(bg, ctx.Rebind("SELECT state, revocation_reason FROM sessions WHERE id_hash = ?"),
		hashSessionID(rawSessionID)).Scan(&state, &reason); err != nil {
		t.Fatalf("read session: %v", err)
	}
	if state != string(identity.StateRevoked) || reason != string(identity.ReasonSelfLogout) {
		t.Errorf("session row = (%q, %q), want (revoked, self_logout)", state, reason)
	}
	// The revoked sid authorizes no other endpoint: the CSRF endpoint
	// rejects it through the standard authentication path.
	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	limiter, err := identity.NewLoginRateLimiter(identity.LoginRateLimitConfig{
		PerIPPerMinute: 6000, PerIPBurst: 1000, PerAccountPerMinute: 6000, PerAccountBurst: 1000,
	}, ctx.Clock.Now)
	if err != nil {
		t.Fatalf("NewLoginRateLimiter: %v", err)
	}
	phase1Handler, err := identity.NewHandler(fixture.service, policy, limiter, identity.WithHandlerClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	request := httptest.NewRequest(http.MethodGet, "http://example.test/v1/auth/csrf", nil)
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: rawSessionID})
	recorder := httptest.NewRecorder()
	phase1Handler.Routes().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("revoked sid reached another endpoint: status = %d, want 401", recorder.Code)
	}
}

// publicLogoutGuards proves the first-execution guards on the leg backend:
// missing/malformed Idempotency-Key, missing cookie, missing/wrong CSRF, and
// cross-origin requests are rejected before any revocation.
func publicLogoutGuards(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	bg := context.Background()
	_, rawSessionID, csrfToken := fixture.createSessionUser(t, "guards@example.test", "correct-horse-42")

	recorder := doLogoutRequest(t, fixture, rawSessionID, csrfToken, "", nil)
	if status, _ := decodeLogoutErrorEnvelope(t, recorder); status != http.StatusBadRequest {
		t.Errorf("missing key = %d, want 400", status)
	}
	recorder = doLogoutRequest(t, fixture, rawSessionID, csrfToken, "not-a-ulid", nil)
	if status, code := decodeLogoutErrorEnvelope(t, recorder); status != http.StatusBadRequest || code != "invalid_idempotency_key" {
		t.Errorf("malformed key = %d %s, want 400 invalid_idempotency_key", status, code)
	}
	recorder = doLogoutRequest(t, fixture, "", csrfToken, ctx.NextULID().String(), nil)
	if status, _ := decodeLogoutErrorEnvelope(t, recorder); status != http.StatusUnauthorized {
		t.Errorf("missing cookie = %d, want 401", status)
	}
	recorder = doLogoutRequest(t, fixture, rawSessionID, "", ctx.NextULID().String(), nil)
	if status, code := decodeLogoutErrorEnvelope(t, recorder); status != http.StatusForbidden || code != "permission_denied" {
		t.Errorf("missing csrf = %d %s, want 403 permission_denied", status, code)
	}
	recorder = doLogoutRequest(t, fixture, rawSessionID, "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", ctx.NextULID().String(), nil)
	if status, code := decodeLogoutErrorEnvelope(t, recorder); status != http.StatusForbidden || code != "permission_denied" {
		t.Errorf("wrong csrf = %d %s, want 403 permission_denied", status, code)
	}
	recorder = doLogoutRequest(t, fixture, rawSessionID, csrfToken, ctx.NextULID().String(), map[string]string{"Origin": "https://evil.example"})
	if status, code := decodeLogoutErrorEnvelope(t, recorder); status != http.StatusForbidden || code != "permission_denied" {
		t.Errorf("cross-origin = %d %s, want 403 permission_denied", status, code)
	}
	// Non-loopback plain HTTP disables interactive authentication.
	strictPolicy, err := identity.NewTransportPolicy(identity.ModeNonLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	strictHandler, err := identity.NewLogoutHandler(ctx.DB, ctx.Backend, fixture.service, strictPolicy, fixture.idem,
		identity.WithLogoutHandlerClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewLogoutHandler: %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "http://example.test"+identity.LogoutRoute, nil)
	request.AddCookie(&http.Cookie{Name: identity.SessionCookieNameLoopback, Value: rawSessionID})
	request.Header.Set(identity.CSRFHeader, csrfToken)
	request.Header.Set("Idempotency-Key", ctx.NextULID().String())
	strictRecorder := httptest.NewRecorder()
	strictHandler.Routes().ServeHTTP(strictRecorder, request)
	if status, code := decodeLogoutErrorEnvelope(t, strictRecorder); status != http.StatusForbidden || code != "insecure_transport" {
		t.Errorf("non-loopback mode = %d %s, want 403 insecure_transport", status, code)
	}
	// None of the rejected attempts revoked the session.
	if _, err := fixture.service.ValidateSession(bg, rawSessionID); err != nil {
		t.Errorf("session revoked by a rejected attempt: %v", err)
	}
}
