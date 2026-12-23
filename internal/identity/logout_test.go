package identity

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// TestEvaluateLogoutReplayContractFixtures_ADR0018 executes the published
// contract fixtures docs/contract/fixtures/identity/logout-replay-cases-v1.json
// and logout-replay-record-v1.json against the pure narrow-replay decision
// function, proving the implementation and the contract artifact cannot
// drift apart.
func TestEvaluateLogoutReplayContractFixtures_ADR0018(t *testing.T) {
	t.Parallel()
	directory := filepath.Join("..", "..", "docs", "contract", "fixtures", "identity")
	recordData, err := os.ReadFile(filepath.Join(directory, "logout-replay-record-v1.json"))
	if err != nil {
		t.Fatalf("read record fixture: %v", err)
	}
	var recordFixture struct {
		SchemaVersion    int    `json:"schemaVersion"`
		Kind             string `json:"kind"`
		Operation        string `json:"operation"`
		SessionKeyID     string `json:"sessionKeyId"`
		SessionIDHash    string `json:"sessionIdHash"`
		RevocationReason string `json:"revocationReason"`
		IdempotencyKey   string `json:"idempotencyKey"`
		PayloadHash      string `json:"payloadHash"`
		CSRFTokenHash    string `json:"csrfTokenHash"`
		OriginalStatus   int    `json:"originalStatus"`
		CompletedAt      string `json:"completedAt"`
		ExpiresAt        string `json:"expiresAt"`
	}
	if err := json.Unmarshal(recordData, &recordFixture); err != nil {
		t.Fatalf("decode record fixture: %v", err)
	}
	if recordFixture.Kind != "logout-replay-record" || recordFixture.Operation != "localLogout" {
		t.Fatalf("record fixture identity = (%q, %q)", recordFixture.Kind, recordFixture.Operation)
	}

	casesData, err := os.ReadFile(filepath.Join(directory, "logout-replay-cases-v1.json"))
	if err != nil {
		t.Fatalf("read cases fixture: %v", err)
	}
	var casesFixture struct {
		SchemaVersion    int    `json:"schemaVersion"`
		Kind             string `json:"kind"`
		RetentionSeconds int64  `json:"retentionSeconds"`
		Proof            struct {
			SessionID      string `json:"sessionId"`
			CSRFToken      string `json:"csrfToken"`
			IdempotencyKey string `json:"idempotencyKey"`
			PayloadHash    string `json:"payloadHash"`
		} `json:"proof"`
		Cases []struct {
			Name             string `json:"name"`
			SessionID        string `json:"sessionId"`
			CSRFToken        string `json:"csrfToken"`
			PayloadHash      string `json:"payloadHash"`
			RevocationReason string `json:"revocationReason"`
			NowOffsetMs      int64  `json:"nowOffsetMs"`
			Expected         struct {
				Decision string         `json:"decision"`
				Status   int            `json:"status"`
				Code     string         `json:"code"`
				Replayed bool           `json:"replayed"`
				Summary  map[string]any `json:"summary"`
			} `json:"expected"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(casesData, &casesFixture); err != nil {
		t.Fatalf("decode cases fixture: %v", err)
	}
	if casesFixture.Kind != "logout-replay-contract-cases" {
		t.Fatalf("cases fixture kind = %q", casesFixture.Kind)
	}
	retention := time.Duration(casesFixture.RetentionSeconds) * time.Second
	key, err := idempotency.ParseULID(recordFixture.IdempotencyKey)
	if err != nil {
		t.Fatalf("parse fixture idempotency key: %v", err)
	}
	// The fixture time base is the ULID timestamp (verified: it equals the
	// record's completedAt, and the expiry case lands exactly on expiresAt).
	baseNow := key.Timestamp()

	for _, testCase := range casesFixture.Cases {
		t.Run(testCase.Name, func(t *testing.T) {
			reason := recordFixture.RevocationReason
			if testCase.RevocationReason != "" {
				reason = testCase.RevocationReason
			}
			record := &idempotency.Record{
				Scope: idempotency.Scope{
					Subject:          "user:fixture",
					Operation:        recordFixture.Operation,
					ApplicationScope: "instance",
				},
				KeyText:        recordFixture.IdempotencyKey,
				PayloadHash:    recordFixture.PayloadHash,
				State:          idempotency.StateCompleted,
				OriginalStatus: recordFixture.OriginalStatus,
			}
			proof := &LogoutReplayProof{
				SessionKeyID:     recordFixture.SessionKeyID,
				SessionIDHash:    recordFixture.SessionIDHash,
				RevocationReason: RevocationReason(reason),
				CSRFTokenHash:    recordFixture.CSRFTokenHash,
				OriginalStatus:   recordFixture.OriginalStatus,
			}
			sessionID := casesFixture.Proof.SessionID
			if testCase.SessionID != "" {
				sessionID = testCase.SessionID
			}
			csrfToken := casesFixture.Proof.CSRFToken
			if testCase.CSRFToken != "" {
				csrfToken = testCase.CSRFToken
			}
			payloadHash := casesFixture.Proof.PayloadHash
			if testCase.PayloadHash != "" {
				payloadHash = testCase.PayloadHash
			}
			input := LogoutReplayInput{
				SessionIDHash:           hashToken(sessionID),
				CSRFTokenHash:           hashToken(csrfToken),
				PayloadHash:             payloadHash,
				Now:                     baseNow.Add(time.Duration(testCase.NowOffsetMs) * time.Millisecond),
				SessionState:            StateRevoked,
				SessionRevocationReason: RevocationReason(reason),
			}
			decision := EvaluateLogoutReplay(key, retention, record, proof, input)

			switch testCase.Expected.Decision {
			case "replay":
				if decision != LogoutReplayAllow {
					t.Fatalf("decision = %v, want LogoutReplayAllow", decision)
				}
				// The replayed summary is the closed non-secret session
				// summary from the fixture.
				summary, err := logoutSummary(recordFixture.SessionKeyID)
				if err != nil {
					t.Fatalf("logoutSummary: %v", err)
				}
				var got map[string]any
				if err := json.Unmarshal(summary, &got); err != nil {
					t.Fatalf("decode summary: %v", err)
				}
				for key, want := range testCase.Expected.Summary {
					if got[key] != want {
						t.Errorf("summary[%q] = %v, want %v", key, got[key], want)
					}
				}
				if _, present := got["secret"]; present {
					t.Error("replay summary must never contain a secret")
				}
			case "error":
				wantDecision := map[int]LogoutReplayDecision{
					401: LogoutReplayNoRecord,
					403: LogoutReplayIneligible,
					410: LogoutReplayExpired,
				}[testCase.Expected.Status]
				if testCase.Expected.Status == 409 {
					switch testCase.Expected.Code {
					case "idempotency_payload_mismatch":
						wantDecision = LogoutReplayPayloadMismatch
					case "resource_conflict":
						if strings.Contains(testCase.Name, "csrf") {
							wantDecision = LogoutReplayCSRFMismatch
						} else {
							wantDecision = LogoutReplaySessionMismatch
						}
					}
				}
				if decision != wantDecision {
					t.Errorf("decision = %v, want %v (status %d code %s)", decision, wantDecision, testCase.Expected.Status, testCase.Expected.Code)
				}
			default:
				t.Fatalf("unknown fixture decision %q", testCase.Expected.Decision)
			}
		})
	}
}

// logoutFixture bundles the full P2-001 logout stack over one leg database.
type logoutFixture struct {
	service *Service
	idem    *idempotency.Service
	handler *LogoutHandler
	routes  http.Handler
	clock   *testutil.ManualClock
	ulids   *testutil.DeterministicULIDGenerator
	events  *[]AuditEvent
}

// newLogoutFixture builds the identity service, the shared idempotency
// primitive, and the logout handler over the leg database with the manual
// clock, exactly as the composition root wires them.
func newLogoutFixture(t *testing.T, db DB, backend contract.Backend) *logoutFixture {
	t.Helper()
	clock := newManualClock()
	hasher := newTestHasher(t)
	events := &[]AuditEvent{}
	recorder := AuditRecorderFunc(func(_ context.Context, event AuditEvent) {
		*events = append(*events, event)
	})
	service, err := NewService(db, backend, hasher, fastSessionConfig(),
		WithServiceClock(clock.Now), WithAuditRecorder(recorder))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	idem, err := idempotency.NewService(db, backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock.Now), idempotency.WithServiceSleep(clock.Sleep))
	if err != nil {
		t.Fatalf("NewIdempotencyService: %v", err)
	}
	policy, err := NewTransportPolicy(ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	handler, err := NewLogoutHandler(db, backend, service, policy, idem,
		WithLogoutHandlerClock(clock.Now), WithLogoutAuditRecorder(recorder))
	if err != nil {
		t.Fatalf("NewLogoutHandler: %v", err)
	}
	return &logoutFixture{
		service: service,
		idem:    idem,
		handler: handler,
		routes:  handler.Routes(),
		clock:   clock,
		ulids:   testutil.NewDeterministicULIDGenerator(clock, 7),
		events:  events,
	}
}

// createSessionUser registers a user and opens a session with a CSRF token.
func (f *logoutFixture) createSessionUser(t *testing.T, email string) (user User, rawSessionID, csrfToken string) {
	t.Helper()
	ctx := context.Background()
	hash, err := f.service.Hasher().Hash("correct-horse-42")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	user, err = f.service.Users().Create(ctx, email, "Logout User", hash)
	if err != nil {
		t.Fatalf("Create user: %v", err)
	}
	_, rawSessionID, err = f.service.Sessions().Create(ctx, user.ID)
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	issue, err := f.service.IssueCSRFToken(ctx, rawSessionID)
	if err != nil {
		t.Fatalf("IssueCSRFToken: %v", err)
	}
	return user, rawSessionID, issue.Token
}

// nextKey returns the next deterministic idempotency key.
func (f *logoutFixture) nextKey(t *testing.T) string {
	t.Helper()
	key, err := f.ulids.NewULIDString()
	if err != nil {
		t.Fatalf("NewULIDString: %v", err)
	}
	return key
}

// doLogout performs one POST /v1/auth/logout request.
func (f *logoutFixture) doLogout(t *testing.T, rawSessionID, csrfToken, key string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://example.test"+LogoutRoute, nil)
	request.RemoteAddr = "203.0.113.10:12345"
	if rawSessionID != "" {
		request.AddCookie(&http.Cookie{Name: SessionCookieNameLoopback, Value: rawSessionID})
	}
	if csrfToken != "" {
		request.Header.Set(CSRFHeader, csrfToken)
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	f.routes.ServeHTTP(recorder, request)
	return recorder
}

// decodeLogoutError decodes the structured error envelope.
func decodeLogoutError(t *testing.T, recorder *httptest.ResponseRecorder) (status int, code string) {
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

// TestLocalLogoutActivationAndReplay_ADR0018 proves the activated route's
// happy path on both backends: first execution revokes the session with
// self_logout and returns the mutation-result envelope with
// Idempotency-Replayed: false; the same-key retry after self-revocation
// replays the original status and closed non-secret summary with
// Idempotency-Replayed: true, no cookie, no secret, and no resurrection.
func TestLocalLogoutActivationAndReplay_ADR0018(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		fixture := newLogoutFixture(t, db, backend)
		ctx := context.Background()
		user, rawSessionID, csrfToken := fixture.createSessionUser(t, "logout@example.test")
		key := fixture.nextKey(t)

		first := fixture.doLogout(t, rawSessionID, csrfToken, key, nil)
		if first.Code != http.StatusOK {
			t.Fatalf("first logout status = %d, body=%s", first.Code, first.Body.String())
		}
		if got := first.Header().Get("Idempotency-Replayed"); got != "false" {
			t.Errorf("Idempotency-Replayed = %q, want false", got)
		}
		var firstEnvelope struct {
			Kind        string         `json:"kind"`
			Operation   string         `json:"operation"`
			Result      map[string]any `json:"result"`
			Idempotency struct {
				Replayed bool `json:"replayed"`
			} `json:"idempotency"`
			ResultExpired bool `json:"resultExpired"`
		}
		if err := json.Unmarshal(first.Body.Bytes(), &firstEnvelope); err != nil {
			t.Fatalf("decode first envelope: %v", err)
		}
		if firstEnvelope.Kind != "mutation-result" || firstEnvelope.Operation != LogoutOperationID {
			t.Errorf("first envelope identity = (%q, %q)", firstEnvelope.Kind, firstEnvelope.Operation)
		}
		if firstEnvelope.Idempotency.Replayed {
			t.Error("first execution must not be marked replayed")
		}
		if firstEnvelope.Result["resourceType"] != "session" || firstEnvelope.Result["state"] != "revoked" {
			t.Errorf("first result = %v", firstEnvelope.Result)
		}
		// The browser cookie is cleared (a clearing cookie, not a credential).
		cookies := first.Result().Cookies()
		if len(cookies) != 1 || cookies[0].MaxAge >= 0 || cookies[0].Value != "" {
			t.Errorf("first response cookies = %v, want one clearing cookie", cookies)
		}
		// The session is durably revoked with the self_logout reason.
		if _, err := fixture.service.ValidateSession(ctx, rawSessionID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("ValidateSession after logout = %v, want ErrSessionRevoked", err)
		}
		// The identity.session.revoked contract event fired exactly once.
		if len(*fixture.events) != 1 || (*fixture.events)[0].Action != ActionSessionRevoked {
			t.Errorf("audit events = %+v, want one identity.session.revoked", *fixture.events)
		}

		// Narrow replay: same revoked sid, same ULID, same payload, same
		// original CSRF token.
		replay := fixture.doLogout(t, rawSessionID, csrfToken, key, nil)
		if replay.Code != http.StatusOK {
			t.Fatalf("replay status = %d, body=%s", replay.Code, replay.Body.String())
		}
		if got := replay.Header().Get("Idempotency-Replayed"); got != "true" {
			t.Errorf("replay Idempotency-Replayed = %q, want true", got)
		}
		if got := replay.Header().Get("Idempotency-Payload-Hash"); !strings.HasPrefix(got, "sha256:") {
			t.Errorf("replay Idempotency-Payload-Hash = %q", got)
		}
		var replayEnvelope struct {
			Kind           string         `json:"kind"`
			OriginalStatus int            `json:"originalStatus"`
			Summary        map[string]any `json:"summary"`
			ResultExpired  bool           `json:"resultExpired"`
		}
		if err := json.Unmarshal(replay.Body.Bytes(), &replayEnvelope); err != nil {
			t.Fatalf("decode replay envelope: %v", err)
		}
		if replayEnvelope.Kind != "idempotent-replay" || replayEnvelope.OriginalStatus != http.StatusOK {
			t.Errorf("replay envelope = %+v", replayEnvelope)
		}
		if replayEnvelope.Summary["resourceType"] != "session" ||
			replayEnvelope.Summary["state"] != "revoked" ||
			replayEnvelope.Summary["secretRedacted"] != true {
			t.Errorf("replay summary = %v, want closed non-secret session summary", replayEnvelope.Summary)
		}
		if _, present := replayEnvelope.Summary["secret"]; present {
			t.Error("replay summary contains a secret")
		}
		// No replay returns a new cookie, token, or session resurrection.
		if cookies := replay.Result().Cookies(); len(cookies) != 0 {
			t.Errorf("replay issued cookies: %v", cookies)
		}
		if _, err := fixture.service.ValidateSession(ctx, rawSessionID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("session resurrected by replay: %v", err)
		}
		// The audit event is not re-emitted on replay.
		if len(*fixture.events) != 1 {
			t.Errorf("audit events after replay = %d, want 1", len(*fixture.events))
		}
		_ = user
	})
}

// TestLocalLogoutReplayRejectedAfterAdminRevocation_ADR0018 proves an
// ineligible revocation reason returns 403 permission_denied.
func TestLocalLogoutReplayRejectedAfterAdminRevocation_ADR0018(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		fixture := newLogoutFixture(t, db, backend)
		ctx := context.Background()
		_, rawSessionID, csrfToken := fixture.createSessionUser(t, "admin-revoked@example.test")
		// Revoke the session with an ineligible reason (administrative
		// disable), not through the logout endpoint.
		if err := fixture.service.RevokeSession(ctx, rawSessionID, ReasonAdminDisable); err != nil {
			t.Fatalf("RevokeSession: %v", err)
		}
		recorder := fixture.doLogout(t, rawSessionID, csrfToken, fixture.nextKey(t), nil)
		status, code := decodeLogoutError(t, recorder)
		if status != http.StatusForbidden || code != "permission_denied" {
			t.Errorf("admin-revoked replay = %d %s, want 403 permission_denied", status, code)
		}
	})
}

// TestLocalLogoutReplayMismatches_ADR0018 proves sid and CSRF-token hash
// mismatches return 409 resource_conflict and a payload mismatch returns 409
// idempotency_payload_mismatch.
func TestLocalLogoutReplayMismatches_ADR0018(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		fixture := newLogoutFixture(t, db, backend)
		ctx := context.Background()
		user, rawSessionID, csrfToken := fixture.createSessionUser(t, "mismatch@example.test")
		key := fixture.nextKey(t)
		if first := fixture.doLogout(t, rawSessionID, csrfToken, key, nil); first.Code != http.StatusOK {
			t.Fatalf("first logout: %d %s", first.Code, first.Body.String())
		}

		// Different revoked sid of the SAME user (same subject scope), same
		// ULID: the proof binds the original sid, so this is a 409.
		_, secondSessionID, err := fixture.service.Sessions().Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("create second session: %v", err)
		}
		if err := fixture.service.RevokeSession(ctx, secondSessionID, ReasonSelfLogout); err != nil {
			t.Fatalf("revoke second session: %v", err)
		}
		differentSid := fixture.doLogout(t, secondSessionID, csrfToken, key, nil)
		if status, code := decodeLogoutError(t, differentSid); status != http.StatusConflict || code != "resource_conflict" {
			t.Errorf("different sid = %d %s, want 409 resource_conflict", status, code)
		}

		// Same sid and ULID but a different CSRF token: 409 resource_conflict.
		differentCSRF := fixture.doLogout(t, rawSessionID, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", key, nil)
		if status, code := decodeLogoutError(t, differentCSRF); status != http.StatusConflict || code != "resource_conflict" {
			t.Errorf("different csrf = %d %s, want 409 resource_conflict", status, code)
		}

		// Same sid and ULID but a different canonical payload (query filter
		// changes the envelope hash): 409 idempotency_payload_mismatch.
		request := httptest.NewRequest(http.MethodPost, "http://example.test"+LogoutRoute+"?filter=other", nil)
		request.AddCookie(&http.Cookie{Name: SessionCookieNameLoopback, Value: rawSessionID})
		request.Header.Set(CSRFHeader, csrfToken)
		request.Header.Set("Idempotency-Key", key)
		recorder := httptest.NewRecorder()
		fixture.routes.ServeHTTP(recorder, request)
		if status, code := decodeLogoutError(t, recorder); status != http.StatusConflict || code != "idempotency_payload_mismatch" {
			t.Errorf("different payload = %d %s, want 409 idempotency_payload_mismatch", status, code)
		}
	})
}

// TestLocalLogoutReplayExpired_ADR0018 proves an expired associated ULID
// returns 410 idempotency_key_expired without re-execution or resurrection.
func TestLocalLogoutReplayExpired_ADR0018(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		fixture := newLogoutFixture(t, db, backend)
		ctx := context.Background()
		_, rawSessionID, csrfToken := fixture.createSessionUser(t, "expiry@example.test")
		key := fixture.nextKey(t)
		if first := fixture.doLogout(t, rawSessionID, csrfToken, key, nil); first.Code != http.StatusOK {
			t.Fatalf("first logout: %d", first.Code)
		}
		// Advance past the 400-day retention boundary.
		fixture.clock.Set(fixture.clock.Now().Add(400*24*time.Hour + time.Second))
		recorder := fixture.doLogout(t, rawSessionID, csrfToken, key, nil)
		status, code := decodeLogoutError(t, recorder)
		if status != http.StatusGone || code != "idempotency_key_expired" {
			t.Errorf("expired replay = %d %s, want 410 idempotency_key_expired", status, code)
		}
		if _, err := fixture.service.ValidateSession(ctx, rawSessionID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("session state changed by expired replay: %v", err)
		}
	})
}

// TestLocalLogoutFirstExecutionGuards_ADR0018 proves the first-execution
// guards: missing key, malformed key, missing cookie, missing/invalid CSRF,
// and cross-origin requests are all rejected before any revocation.
func TestLocalLogoutFirstExecutionGuards_ADR0018(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		fixture := newLogoutFixture(t, db, backend)
		ctx := context.Background()
		_, rawSessionID, csrfToken := fixture.createSessionUser(t, "guards@example.test")

		// Missing Idempotency-Key: 400.
		recorder := fixture.doLogout(t, rawSessionID, csrfToken, "", nil)
		if status, _ := decodeLogoutError(t, recorder); status != http.StatusBadRequest {
			t.Errorf("missing key status = %d, want 400", status)
		}
		// Malformed key: 400 invalid_idempotency_key.
		recorder = fixture.doLogout(t, rawSessionID, csrfToken, "not-a-ulid", nil)
		if status, code := decodeLogoutError(t, recorder); status != http.StatusBadRequest || code != "invalid_idempotency_key" {
			t.Errorf("malformed key = %d %s, want 400 invalid_idempotency_key", status, code)
		}
		// Missing session cookie: 401.
		recorder = fixture.doLogout(t, "", csrfToken, fixture.nextKey(t), nil)
		if status, _ := decodeLogoutError(t, recorder); status != http.StatusUnauthorized {
			t.Errorf("missing cookie status = %d, want 401", status)
		}
		// Missing CSRF token: 403.
		recorder = fixture.doLogout(t, rawSessionID, "", fixture.nextKey(t), nil)
		if status, code := decodeLogoutError(t, recorder); status != http.StatusForbidden || code != "permission_denied" {
			t.Errorf("missing csrf = %d %s, want 403 permission_denied", status, code)
		}
		// Wrong CSRF token: 403.
		recorder = fixture.doLogout(t, rawSessionID, "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", fixture.nextKey(t), nil)
		if status, code := decodeLogoutError(t, recorder); status != http.StatusForbidden || code != "permission_denied" {
			t.Errorf("wrong csrf = %d %s, want 403 permission_denied", status, code)
		}
		// Cross-origin request: 403.
		recorder = fixture.doLogout(t, rawSessionID, csrfToken, fixture.nextKey(t), map[string]string{"Origin": "https://evil.example"})
		if status, code := decodeLogoutError(t, recorder); status != http.StatusForbidden || code != "permission_denied" {
			t.Errorf("cross-origin = %d %s, want 403 permission_denied", status, code)
		}
		// None of the rejected attempts revoked the session.
		if _, err := fixture.service.ValidateSession(ctx, rawSessionID); err != nil {
			t.Errorf("session revoked by a rejected attempt: %v", err)
		}
	})
}

// TestLocalLogoutPhase1Absence_ADR0018 proves the P1-003 identity routes
// still expose no public logout handler: the activation mounts ONLY through
// LogoutHandler, so Phase-1 route-absence evidence remains valid.
func TestLocalLogoutPhase1Absence_ADR0018(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		fixture := newLogoutFixture(t, db, backend)
		policy, err := NewTransportPolicy(ModeLoopbackHTTP)
		if err != nil {
			t.Fatalf("NewTransportPolicy: %v", err)
		}
		limiter, err := NewLoginRateLimiter(LoginRateLimitConfig{
			PerIPPerMinute: 6000, PerIPBurst: 1000, PerAccountPerMinute: 6000, PerAccountBurst: 1000,
		}, fixture.clock.Now)
		if err != nil {
			t.Fatalf("NewLoginRateLimiter: %v", err)
		}
		phase1Handler, err := NewHandler(fixture.service, policy, limiter, WithHandlerClock(fixture.clock.Now))
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		request := httptest.NewRequest(http.MethodPost, "http://example.test"+LogoutRoute, nil)
		recorder := httptest.NewRecorder()
		phase1Handler.Routes().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("Phase-1 routes POST %s status = %d, want 404 (logout mounts only through LogoutHandler)", LogoutRoute, recorder.Code)
		}
	})
}

// TestLocalLogoutConcurrentSameKey_API008 proves two concurrent same-key
// logout requests single-flight: exactly one revocation, one first-execution
// response, and one replayed response.
func TestLocalLogoutConcurrentSameKey_API008(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		fixture := newLogoutFixture(t, db, backend)
		_, rawSessionID, csrfToken := fixture.createSessionUser(t, "concurrent@example.test")
		key := fixture.nextKey(t)

		results := make(chan *httptest.ResponseRecorder, 2)
		for i := 0; i < 2; i++ {
			go func() {
				results <- fixture.doLogout(t, rawSessionID, csrfToken, key, nil)
			}()
		}
		first := <-results
		second := <-results
		if first.Code != http.StatusOK || second.Code != http.StatusOK {
			t.Fatalf("concurrent logout statuses = %d, %d", first.Code, second.Code)
		}
		replayed := 0
		for _, recorder := range []*httptest.ResponseRecorder{first, second} {
			if recorder.Header().Get("Idempotency-Replayed") == "true" {
				replayed++
			}
		}
		if replayed != 1 {
			t.Errorf("replayed responses = %d, want exactly 1 (single-flight)", replayed)
		}
		// Exactly one revocation audit event.
		count := 0
		for _, event := range *fixture.events {
			if event.Action == ActionSessionRevoked {
				count++
			}
		}
		if count != 1 {
			t.Errorf("session.revoked events = %d, want 1", count)
		}
	})
}

// TestLocalLogoutMajorsOneResidualRace_MAJOR1 proves the P2-001 round-2
// MAJOR-1 fix deterministically. The round-1 F5 fix computed joinFlight from
// the record read at the top of handleLogout; if that read happened BEFORE
// the concurrent leader's InsertRunning committed (record=nil →
// joinFlight=false), the follower entered the first-execution authn pipeline
// and the leader could commit its revocation before the follower's
// ValidateSession — returning ErrSessionRevoked and wrongly 401ing the
// follower instead of entitling it to the ADR-0018 §7 replay.
//
// The test uses the WithLogoutStallBeforeValidateSession hook to simulate
// the leader committing (revoking the session + completing the idempotency
// record + inserting the proof row) in the exact window between the
// handler's record read and its ValidateSession call. The MAJOR-1 fix
// re-reads the record on ErrSessionRevoked, finds it completed with a
// matching payload hash, and falls through to serveReplay — which still runs
// the full ADR-0018 §7 proof evaluation.
func TestLocalLogoutMajorsOneResidualRace_MAJOR1(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()

		// Build the fixture manually so we can install the stall hook.
		clock := newManualClock()
		hasher := newTestHasher(t)
		events := &[]AuditEvent{}
		recorder := AuditRecorderFunc(func(_ context.Context, event AuditEvent) {
			*events = append(*events, event)
		})
		service, err := NewService(db, backend, hasher, fastSessionConfig(),
			WithServiceClock(clock.Now), WithAuditRecorder(recorder))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		idem, err := idempotency.NewService(db, backend, idempotency.DefaultPolicy(),
			idempotency.WithServiceClock(clock.Now), idempotency.WithServiceSleep(clock.Sleep))
		if err != nil {
			t.Fatalf("NewIdempotencyService: %v", err)
		}
		policy, err := NewTransportPolicy(ModeLoopbackHTTP)
		if err != nil {
			t.Fatalf("NewTransportPolicy: %v", err)
		}

		// Create the user and session BEFORE installing the hook so the
		// handler's initial loadSessionByHash sees an ACTIVE session.
		hash, err := hasher.Hash("correct-horse-42")
		if err != nil {
			t.Fatalf("Hash: %v", err)
		}
		user, err := service.Users().Create(ctx, "major1@example.test", "Major1 User", hash)
		if err != nil {
			t.Fatalf("Create user: %v", err)
		}
		_, rawSessionID, err := service.Sessions().Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create session: %v", err)
		}
		issue, err := service.IssueCSRFToken(ctx, rawSessionID)
		if err != nil {
			t.Fatalf("IssueCSRFToken: %v", err)
		}
		csrfToken := issue.Token

		ulids := testutil.NewDeterministicULIDGenerator(clock, 7)
		key, err := ulids.NewULIDString()
		if err != nil {
			t.Fatalf("NewULIDString: %v", err)
		}

		// Compute the exact payload hash and scope the handler will use.
		payloadHash, err := idempotency.HashNoBodyEnvelope(
			LogoutOperationID, LogoutApplicationScope, http.MethodPost, LogoutRoute, nil, map[string][]string{})
		if err != nil {
			t.Fatalf("HashNoBodyEnvelope: %v", err)
		}
		scope := idempotency.Scope{
			Subject:          "user:" + user.ID,
			Operation:        LogoutOperationID,
			ApplicationScope: LogoutApplicationScope,
		}
		keyULID, err := idempotency.ParseULID(key)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		expiry := idem.Policy().ExpiryAt(keyULID)

		// The stall hook simulates the concurrent leader committing in the
		// race window: revoke the session with self_logout, complete the
		// idempotency record, and insert the ADR-0018 proof row.
		stallHook := func() {
			// 1. Revoke the session (the leader's DoTx domain mutation).
			if err := service.RevokeSession(ctx, rawSessionID, ReasonSelfLogout); err != nil {
				t.Errorf("stall hook RevokeSession: %v", err)
				return
			}
			// 2. Complete the idempotency record (the leader's DoTx record).
			summary, err := logoutSummary("family-major1")
			if err != nil {
				t.Errorf("stall hook logoutSummary: %v", err)
				return
			}
			won, err := idem.Store().InsertRunning(ctx, &idempotency.Record{
				Scope:       scope,
				KeyText:     key,
				PayloadHash: payloadHash,
				State:       idempotency.StateRunning,
				CreatedAt:   clock.Now(),
				ExpiresAt:   expiry,
			})
			if err != nil || !won {
				t.Errorf("stall hook InsertRunning: won=%v err=%v", won, err)
				return
			}
			if err := idem.Store().Complete(ctx, scope, key, idempotency.Outcome{
				Status:         http.StatusOK,
				Summary:        summary,
				SecretRedacted: true,
			}, clock.Now()); err != nil {
				t.Errorf("stall hook Complete: %v", err)
				return
			}
			// 3. Insert the ADR-0018 proof row.
			proofInsert := backend.Rebind(`INSERT INTO logout_replay_records
				(subject, operation, application_scope, idempotency_key, session_key_id, session_id_hash,
				 revocation_reason, csrf_token_hash, original_status, completed_at, expires_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
			_, err = db.ExecContext(ctx, proofInsert,
				scope.Subject, scope.Operation, scope.ApplicationScope, key,
				"family-major1", hashToken(rawSessionID), string(ReasonSelfLogout),
				hashToken(csrfToken), http.StatusOK,
				formatTimestamp(clock.Now()), formatTimestamp(expiry))
			if err != nil {
				t.Errorf("stall hook proof insert: %v", err)
			}
		}

		handler, err := NewLogoutHandler(db, backend, service, policy, idem,
			WithLogoutHandlerClock(clock.Now), WithLogoutAuditRecorder(recorder),
			WithLogoutStallBeforeValidateSession(stallHook))
		if err != nil {
			t.Fatalf("NewLogoutHandler: %v", err)
		}

		// Make the logout request. The handler flow:
		//   loadSessionByHash → ACTIVE session (before stall)
		//   record Get → nil (record doesn't exist yet)
		//   joinFlight = false → first-execution path
		//   session.State == StateActive → passes
		//   stall hook → revokes session + completes record + inserts proof
		//   ValidateSession → ErrSessionRevoked (session now revoked)
		//   MAJOR-1 fix: re-read record → completed + matching hash
		//   → serveReplay → 200 Idempotency-Replayed: true
		request := httptest.NewRequest(http.MethodPost, "http://example.test"+LogoutRoute, nil)
		request.RemoteAddr = "203.0.113.10:12345"
		request.AddCookie(&http.Cookie{Name: SessionCookieNameLoopback, Value: rawSessionID})
		request.Header.Set(CSRFHeader, csrfToken)
		request.Header.Set("Idempotency-Key", key)
		recorder2 := httptest.NewRecorder()
		handler.Routes().ServeHTTP(recorder2, request)

		if recorder2.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (replay, not 401); body=%s",
				recorder2.Code, recorder2.Body.String())
		}
		if got := recorder2.Header().Get("Idempotency-Replayed"); got != "true" {
			t.Errorf("Idempotency-Replayed = %q, want true", got)
		}
		// The replay returns only the closed non-secret summary.
		var envelope struct {
			Kind           string         `json:"kind"`
			OriginalStatus int            `json:"originalStatus"`
			Summary        map[string]any `json:"summary"`
		}
		if err := json.Unmarshal(recorder2.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode envelope: %v", err)
		}
		if envelope.Kind != "idempotent-replay" || envelope.OriginalStatus != http.StatusOK {
			t.Errorf("envelope = %+v, want idempotent-replay with originalStatus 200", envelope)
		}
		if envelope.Summary["resourceType"] != "session" || envelope.Summary["state"] != "revoked" {
			t.Errorf("summary = %v, want closed session summary", envelope.Summary)
		}
		// No cookie, no session resurrection.
		if cookies := recorder2.Result().Cookies(); len(cookies) != 0 {
			t.Errorf("replay issued cookies: %v", cookies)
		}
		if _, err := service.ValidateSession(ctx, rawSessionID); !errors.Is(err, ErrSessionRevoked) {
			t.Errorf("session resurrected: %v", err)
		}
	})
}

// TestWriteIdempotencyErrorNoRawDriverText_R2 proves the P2-001 round-1 F1
// fix: writeIdempotencyError never sends raw error text (which can embed
// driver/SQL details like constraint names and statements) to the client.
// The client receives only the static per-code message; the wrapped cause is
// logged server-side.
func TestWriteIdempotencyErrorNoRawDriverText_R2(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		fixture := newLogoutFixture(t, db, backend)

		// Simulate a recovery_required error whose wrapped cause contains
		// raw driver/SQL text — the exact leak the F1 fix prevents.
		rawDriverText := "pq: duplicate key value violates unique constraint \"idempotency_records_pkey\"\nDETAIL: Key (subject, operation)=(user:u1, localLogout) already exists."
		err := &idempotency.Error{
			Status: 503,
			Code:   "idempotency_recovery_required",
			Err:    errors.New(rawDriverText),
		}

		recorder := httptest.NewRecorder()
		fixture.handler.writeIdempotencyError(recorder, err)

		if recorder.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", recorder.Code)
		}
		body := recorder.Body.String()
		// The raw driver text must NOT appear anywhere in the response.
		if strings.Contains(body, "pq:") || strings.Contains(body, "duplicate key") ||
			strings.Contains(body, "idempotency_records_pkey") || strings.Contains(body, "DETAIL:") {
			t.Errorf("response body leaks raw driver text: %s", body)
		}
		// The static message IS present.
		if !strings.Contains(body, "idempotency_recovery_required") {
			t.Errorf("response body missing error code: %s", body)
		}
	})
}

// TestStaticIdempotencyMessage_R2 proves every idempotency error code maps to
// a non-empty static message and that the retryable flag matches the normative
// registry (P2-001 round-2 coherence minor 1; round-3 R3-7: the retryable
// assertion now loads the registry and checks against its values rather than
// re-asserting the same hardcoded expression — the round-2 test was
// tautological).
func TestStaticIdempotencyMessage_R2(t *testing.T) {
	t.Parallel()
	registry := loadErrorRegistry(t)
	codes := []string{
		"invalid_idempotency_key",
		"invalid_idempotency_subject",
		"invalid_idempotency_scope",
		"invalid_idempotency_payload",
		"idempotency_clock_skew",
		"idempotency_key_expired",
		"idempotency_payload_mismatch",
		"idempotency_wait_timeout",
		"idempotency_recovery_required",
	}
	for _, code := range codes {
		msg := staticIdempotencyMessage(code)
		if msg == "" {
			t.Errorf("staticIdempotencyMessage(%q) = empty", code)
		}
		// The message must not contain format verbs or raw error patterns.
		if strings.Contains(msg, "%") || strings.Contains(msg, "pq:") || strings.Contains(msg, "SQL") {
			t.Errorf("staticIdempotencyMessage(%q) = %q contains unsafe content", code, msg)
		}
		// R3-7: assert retryable against the REGISTRY value, not a
		// re-statement of the implementation's hardcoded expression.
		entry, ok := registry[code]
		if !ok {
			t.Errorf("code %q not in error-codes-v1.json registry", code)
			continue
		}
		if got := staticIdempotencyRetryable(code); got != entry.retryable {
			t.Errorf("staticIdempotencyRetryable(%q) = %v, want registry %v", code, got, entry.retryable)
		}
	}
	// Unknown codes get a safe generic message.
	if msg := staticIdempotencyMessage("unknown_code"); msg == "" {
		t.Error("staticIdempotencyMessage(unknown) = empty")
	}
}

// TestCleanupExpiredLogoutProofsVariableWidth_R2 guards the variable-width
// RFC3339Nano TEXT hazard for the logout_replay_records cleanup under the
// current-policy basis (coordinator ruling R-L, recorded in ADR-0053):
// deletability is decided on the ULID timestamp plus the CURRENT retention —
// integer milliseconds, no fractional-TEXT hazard — and the stored expires_at
// TEXT is only a superset pre-filter. A proof whose stored TEXT sorts BEFORE
// now ("...05.5Z" < "...05Z" because '.' < 'Z') but whose current-policy
// expiry is in the future must SURVIVE cleanup; the boundary is then
// exercised at the true current-policy expiry.
func TestCleanupExpiredLogoutProofsVariableWidth_R2(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		fixture := newLogoutFixture(t, db, backend)
		ctx := context.Background()

		now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
		// The stored expires_at carries a fractional component and sorts
		// BEFORE now's TEXT lexicographically, while chronologically it is
		// 500ms in the future — the hazard shape.
		storedExpiresAt := now.Add(500 * time.Millisecond)
		if !(formatTimestamp(storedExpiresAt) < formatTimestamp(now)) {
			t.Fatalf("test setup invalid: %q should sort before %q lexicographically",
				formatTimestamp(storedExpiresAt), formatTimestamp(now))
		}
		// The key's current-policy expiry (ULID timestamp + the 400-day
		// default retention) is one hour in the FUTURE: the proof is not
		// deletable at now under the current policy, even though its stored
		// TEXT sorts before now.
		keyULID, err := idempotency.NewULID(now.Add(-400*24*time.Hour+time.Hour).UnixMilli(), [10]byte{0xA1})
		if err != nil {
			t.Fatalf("NewULID: %v", err)
		}
		key := keyULID.String()
		policyExpiry := fixture.idem.Policy().ExpiryAt(keyULID)
		if !policyExpiry.After(now) {
			t.Fatalf("test setup invalid: policy expiry %s not after now %s", policyExpiry, now)
		}

		insert := backend.Rebind(`INSERT INTO logout_replay_records
			(subject, operation, application_scope, idempotency_key, session_key_id, session_id_hash,
			 revocation_reason, csrf_token_hash, original_status, completed_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		_, err = db.ExecContext(ctx, insert,
			"user:u1", LogoutOperationID, LogoutApplicationScope, key,
			"family-1", hashToken("sid-1"), string(ReasonSelfLogout),
			hashToken("csrf-1"), http.StatusOK,
			formatTimestamp(now.Add(-time.Hour)), formatTimestamp(storedExpiresAt))
		if err != nil {
			t.Fatalf("insert proof: %v", err)
		}

		// Cleanup at now must NOT remove the proof: its current-policy
		// expiry is one hour in the future. A SQL lexicographic delete on
		// the stored TEXT would have removed it ("...05.5Z" < "...05Z").
		removed, err := fixture.handler.CleanupExpiredLogoutProofs(ctx, now)
		if err != nil {
			t.Fatalf("CleanupExpiredLogoutProofs: %v", err)
		}
		if removed != 0 {
			t.Errorf("removed = %d, want 0 (current-policy expiry is one hour in the future)", removed)
		}

		// At the true current-policy expiry the proof is deleted.
		removed, err = fixture.handler.CleanupExpiredLogoutProofs(ctx, policyExpiry)
		if err != nil {
			t.Fatalf("CleanupExpiredLogoutProofs at policy expiry: %v", err)
		}
		if removed != 1 {
			t.Errorf("removed at policy expiry = %d, want 1", removed)
		}
	})
}

// TestCleanupExpiredLogoutProofsRetentionIncrease_RL proves the ruling R-L
// fix end to end on both backends (recorded in ADR-0053): after an ALLOWED
// retention increase (400→500 days; the addendum permits lengthening only),
// logout-proof cleanup must decide on the same current-policy basis as replay
// expiry — a still-valid proof SURVIVES cleanup and the retry REPLAYS (200),
// not 403. Under the former stored-expires_at basis the proof was deleted
// past the old 400-day expiry and the retry was rejected 403
// permission_denied (proof missing → LogoutReplayIneligible). The boundary
// is exercised immediately-before / at the current-policy expiry with the
// controllable clock.
func TestCleanupExpiredLogoutProofsRetentionIncrease_RL(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		fixture := newLogoutFixture(t, db, backend) // 400-day default policy
		ctx := context.Background()
		_, rawSessionID, csrfToken := fixture.createSessionUser(t, "rl@example.test")
		key := fixture.nextKey(t)

		// First execution at the 400-day policy: revocation, proof row, and
		// completed record commit in one transaction. The proof's stored
		// expires_at is written under the 400-day policy.
		first := fixture.doLogout(t, rawSessionID, csrfToken, key, nil)
		if first.Code != http.StatusOK {
			t.Fatalf("first logout status = %d, body=%s", first.Code, first.Body.String())
		}
		keyULID, err := idempotency.ParseULID(key)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		expiry400 := fixture.idem.Policy().ExpiryAt(keyULID)

		// The allowed retention increase: a NEW idempotency service and
		// logout handler over the SAME database with the 500-day policy
		// (configuration change + restart). The stored expires_at remains
		// T0+400d — exactly the ruling R-L hazard.
		policy500 := idempotency.DefaultPolicy()
		policy500.IdempotencyRetention = 500 * 24 * time.Hour
		idem500, err := idempotency.NewService(db, backend, policy500,
			idempotency.WithServiceClock(fixture.clock.Now),
			idempotency.WithServiceSleep(fixture.clock.Sleep))
		if err != nil {
			t.Fatalf("NewService(500d): %v", err)
		}
		transportPolicy, err := NewTransportPolicy(ModeLoopbackHTTP)
		if err != nil {
			t.Fatalf("NewTransportPolicy: %v", err)
		}
		handler500, err := NewLogoutHandler(db, backend, fixture.service, transportPolicy, idem500,
			WithLogoutHandlerClock(fixture.clock.Now))
		if err != nil {
			t.Fatalf("NewLogoutHandler(500d): %v", err)
		}
		routes500 := handler500.Routes()
		expiry500 := idem500.Policy().ExpiryAt(keyULID)
		if !expiry500.After(expiry400) {
			t.Fatalf("test setup invalid: 500d expiry %s not after 400d expiry %s", expiry500, expiry400)
		}

		doRetry := func() *httptest.ResponseRecorder {
			t.Helper()
			request := httptest.NewRequest(http.MethodPost, "http://example.test"+LogoutRoute, nil)
			request.RemoteAddr = "203.0.113.10:12345"
			request.AddCookie(&http.Cookie{Name: SessionCookieNameLoopback, Value: rawSessionID})
			request.Header.Set(CSRFHeader, csrfToken)
			request.Header.Set("Idempotency-Key", key)
			recorder := httptest.NewRecorder()
			routes500.ServeHTTP(recorder, request)
			return recorder
		}

		// Advance PAST the stored (400-day) expiry but BEFORE the current
		// (500-day) expiry, then run cleanup under the current policy: the
		// still-valid proof must SURVIVE.
		fixture.clock.Set(expiry400.Add(time.Hour))
		removed, err := handler500.CleanupExpiredLogoutProofs(ctx, fixture.clock.Now())
		if err != nil {
			t.Fatalf("CleanupExpiredLogoutProofs: %v", err)
		}
		if removed != 0 {
			t.Errorf("cleanup past the stored expiry removed %d proofs, want 0 (proof still valid under the current 500-day policy)", removed)
		}

		// The retry must REPLAY the original result — not 403 (proof
		// missing) and not a re-execution.
		retry := doRetry()
		if retry.Code != http.StatusOK {
			t.Fatalf("retry status = %d, body=%s — want 200 replay (the proof must have survived cleanup)", retry.Code, retry.Body.String())
		}
		if got := retry.Header().Get("Idempotency-Replayed"); got != "true" {
			t.Errorf("retry Idempotency-Replayed = %q, want true", got)
		}

		// Immediately before the current-policy expiry: cleanup keeps the
		// proof and the retry still replays.
		fixture.clock.Set(expiry500.Add(-time.Millisecond))
		removed, err = handler500.CleanupExpiredLogoutProofs(ctx, fixture.clock.Now())
		if err != nil {
			t.Fatalf("CleanupExpiredLogoutProofs(before): %v", err)
		}
		if removed != 0 {
			t.Errorf("cleanup immediately before current expiry removed %d, want 0", removed)
		}
		if retry := doRetry(); retry.Code != http.StatusOK {
			t.Errorf("retry immediately before expiry status = %d, want 200 replay", retry.Code)
		}

		// At the current-policy expiry (inclusive): cleanup deletes the
		// proof and the key returns 410 from the ULID timestamp.
		fixture.clock.Set(expiry500)
		removed, err = handler500.CleanupExpiredLogoutProofs(ctx, fixture.clock.Now())
		if err != nil {
			t.Fatalf("CleanupExpiredLogoutProofs(at): %v", err)
		}
		if removed != 1 {
			t.Errorf("cleanup at current expiry removed %d, want 1", removed)
		}
		retry = doRetry()
		if retry.Code != http.StatusGone {
			t.Errorf("retry at current expiry status = %d, want 410 idempotency_key_expired", retry.Code)
		} else if _, code := decodeLogoutError(t, retry); code != "idempotency_key_expired" {
			t.Errorf("retry at current expiry code = %q, want idempotency_key_expired", code)
		}
	})
}

// TestUserStoreIsInstanceAdministrator_R2 covers the lightweight marker read
// (P2-001 round-2 MINOR-1, perf m5): it returns only the boolean without
// fetching the full user row, returns (false, nil) for unknown users, and
// works on both backends.
func TestUserStoreIsInstanceAdministrator_R2(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		hasher := newTestHasher(t)
		service, err := NewService(db, backend, hasher, fastSessionConfig(), WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		hash, err := hasher.Hash("correct-horse-42")
		if err != nil {
			t.Fatalf("Hash: %v", err)
		}
		user, err := service.Users().Create(ctx, "marker@example.test", "Marker User", hash)
		if err != nil {
			t.Fatalf("Create user: %v", err)
		}

		// New user is not an instance administrator.
		marker, err := service.Users().IsInstanceAdministrator(ctx, user.ID)
		if err != nil {
			t.Fatalf("IsInstanceAdministrator: %v", err)
		}
		if marker {
			t.Error("new user should not be an instance administrator")
		}

		// Unknown user returns (false, nil) — fail-closed, not an error.
		marker, err = service.Users().IsInstanceAdministrator(ctx, "nonexistent-user-id")
		if err != nil {
			t.Fatalf("IsInstanceAdministrator(unknown): %v", err)
		}
		if marker {
			t.Error("unknown user should return false")
		}
	})
}

// TestServeReplayMissingCSRFDeterministic403_R3 proves the P2-001 round-2
// MINOR-2 fix branch (round-3 R3-4): a completed-record replay with NO CSRF
// token answers 403 permission_denied deterministically — the same code the
// first-execution path produces — not a race-dependent 409 (hash mismatch)
// or 401. This exercises the csrfToken == "" guard at the top of serveReplay.
func TestServeReplayMissingCSRFDeterministic403_R3(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		fixture := newLogoutFixture(t, db, backend)
		_, rawSessionID, csrfToken := fixture.createSessionUser(t, "noccsrf@example.test")
		key := fixture.nextKey(t)

		// First execution: full logout with valid CSRF → 200, record completed.
		first := fixture.doLogout(t, rawSessionID, csrfToken, key, nil)
		if first.Code != http.StatusOK {
			t.Fatalf("first logout = %d, want 200; body=%s", first.Code, first.Body.String())
		}

		// Replay with the same key and sid but NO CSRF token → deterministic
		// 403 permission_denied (the serveReplay missing-CSRF guard), not 409
		// (hash mismatch) and not 401.
		replay := fixture.doLogout(t, rawSessionID, "", key, nil)
		if replay.Code != http.StatusForbidden {
			t.Errorf("replay without CSRF = %d, want 403; body=%s", replay.Code, replay.Body.String())
		}
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(replay.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode error envelope: %v", err)
		}
		if body.Error.Code != "permission_denied" {
			t.Errorf("error code = %q, want permission_denied", body.Error.Code)
		}
		// No cookie, no session resurrection.
		if cookies := replay.Result().Cookies(); len(cookies) != 0 {
			t.Errorf("replay issued cookies: %v", cookies)
		}
	})
}

// TestServeReplayPayloadMismatchInRereadWindow_R3 proves the P2-001 round-3
// R3-1 fix: when the MAJOR-1 re-read finds a completed record with a
// DIFFERENT payload hash, the response is 409 idempotency_payload_mismatch
// (from EvaluateLogoutReplay step 4) — not a fall-through 401. The re-read
// deliberately does not gate on payload-hash equality; serveReplay and the
// proof evaluation produce the correct 409.
func TestServeReplayPayloadMismatchInRereadWindow_R3(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, db DB, backend contract.Backend) {
		ctx := context.Background()
		clock := newManualClock()
		hasher := newTestHasher(t)
		service, err := NewService(db, backend, hasher, fastSessionConfig(), WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		idem, err := idempotency.NewService(db, backend, idempotency.DefaultPolicy(),
			idempotency.WithServiceClock(clock.Now), idempotency.WithServiceSleep(clock.Sleep))
		if err != nil {
			t.Fatalf("NewIdempotencyService: %v", err)
		}
		policy, err := NewTransportPolicy(ModeLoopbackHTTP)
		if err != nil {
			t.Fatalf("NewTransportPolicy: %v", err)
		}

		hash, err := hasher.Hash("correct-horse-42")
		if err != nil {
			t.Fatalf("Hash: %v", err)
		}
		user, err := service.Users().Create(ctx, "paymis@example.test", "PayMis User", hash)
		if err != nil {
			t.Fatalf("Create user: %v", err)
		}
		_, rawSessionID, err := service.Sessions().Create(ctx, user.ID)
		if err != nil {
			t.Fatalf("Create session: %v", err)
		}
		issue, err := service.IssueCSRFToken(ctx, rawSessionID)
		if err != nil {
			t.Fatalf("IssueCSRFToken: %v", err)
		}
		csrfToken := issue.Token

		ulids := testutil.NewDeterministicULIDGenerator(clock, 7)
		key, err := ulids.NewULIDString()
		if err != nil {
			t.Fatalf("NewULIDString: %v", err)
		}

		// The handler computes the payload hash from the request target. A
		// request with ?filter=other produces a DIFFERENT hash than the one
		// we store — simulating a completed record from a different payload.
		storedPayloadHash, err := idempotency.HashNoBodyEnvelope(
			LogoutOperationID, LogoutApplicationScope, http.MethodPost, LogoutRoute, nil,
			map[string][]string{"filter": {"original"}})
		if err != nil {
			t.Fatalf("HashNoBodyEnvelope (stored): %v", err)
		}
		scope := idempotency.Scope{
			Subject:          "user:" + user.ID,
			Operation:        LogoutOperationID,
			ApplicationScope: LogoutApplicationScope,
		}
		keyULID, err := idempotency.ParseULID(key)
		if err != nil {
			t.Fatalf("ParseULID: %v", err)
		}
		expiry := idem.Policy().ExpiryAt(keyULID)

		// The stall hook simulates the leader committing a completed record
		// with a DIFFERENT payload hash (e.g., the leader's request had
		// ?filter=original while the follower's has ?filter=other).
		stallHook := func() {
			if err := service.RevokeSession(ctx, rawSessionID, ReasonSelfLogout); err != nil {
				t.Errorf("stall RevokeSession: %v", err)
				return
			}
			summary, err := logoutSummary("family-paymis")
			if err != nil {
				t.Errorf("stall logoutSummary: %v", err)
				return
			}
			won, err := idem.Store().InsertRunning(ctx, &idempotency.Record{
				Scope:       scope,
				KeyText:     key,
				PayloadHash: storedPayloadHash, // DIFFERENT from the follower's
				State:       idempotency.StateRunning,
				CreatedAt:   clock.Now(),
				ExpiresAt:   expiry,
			})
			if err != nil || !won {
				t.Errorf("stall InsertRunning: won=%v err=%v", won, err)
				return
			}
			if err := idem.Store().Complete(ctx, scope, key, idempotency.Outcome{
				Status:         http.StatusOK,
				Summary:        summary,
				SecretRedacted: true,
			}, clock.Now()); err != nil {
				t.Errorf("stall Complete: %v", err)
			}
		}

		handler, err := NewLogoutHandler(db, backend, service, policy, idem,
			WithLogoutHandlerClock(clock.Now),
			WithLogoutStallBeforeValidateSession(stallHook))
		if err != nil {
			t.Fatalf("NewLogoutHandler: %v", err)
		}

		// The follower's request has ?filter=other → different payload hash
		// from the stored record. The MAJOR-1 re-read finds the completed
		// record; serveReplay → EvaluateLogoutReplay step 4 → 409.
		request := httptest.NewRequest(http.MethodPost,
			"http://example.test"+LogoutRoute+"?filter=other", nil)
		request.RemoteAddr = "203.0.113.10:12345"
		request.AddCookie(&http.Cookie{Name: SessionCookieNameLoopback, Value: rawSessionID})
		request.Header.Set(CSRFHeader, csrfToken)
		request.Header.Set("Idempotency-Key", key)
		recorder := httptest.NewRecorder()
		handler.Routes().ServeHTTP(recorder, request)

		if recorder.Code != http.StatusConflict {
			t.Errorf("status = %d, want 409 (payload mismatch in re-read window); body=%s",
				recorder.Code, recorder.Body.String())
		}
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode error envelope: %v", err)
		}
		if body.Error.Code != "idempotency_payload_mismatch" {
			t.Errorf("error code = %q, want idempotency_payload_mismatch", body.Error.Code)
		}
	})
}
