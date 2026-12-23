package identity

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// Public localLogout activation (implementation plan P2-001; ADR-0018
// section 7). The route mounts ONLY through LogoutHandler; the P1-003
// Handler.Routes() deliberately remain logout-free so Phase-1 route-absence
// evidence stays valid.
//
// First execution requires the interactive transport mode, same-origin, a
// valid session cookie, the session-bound X-I18N-CSRF token, and an
// instance-scope Idempotency-Key ULID. The revocation (reason self_logout),
// the ADR-0018 logout_replay_records proof row, and the completed API-008
// record commit in ONE transaction through idempotency.Service.DoTx.
//
// Because a completed logout revokes the caller's session, the normal rule
// that current authentication precedes replay would make the result
// unreachable. ADR-0018 section 7 permits exactly one narrow exception: replay
// when the record's revocationReason is exactly self_logout and the caller
// proves the same revoked sid, the same idempotency ULID, the same canonical
// payload hash, and the same original CSRF-token hash within configured
// retention. The proof authorizes only the localLogout replay lookup — no
// other endpoint, no session restoration, no new cookie/token/CSRF, never a
// reusable secret. evaluateLogoutReplay is the pure decision function; the
// package tests pin it against
// docs/contract/fixtures/identity/logout-replay-cases-v1.json.

// Logout operation contract constants.
const (
	// LogoutOperationID is the OpenAPI operationId (ADR-0010).
	LogoutOperationID = "localLogout"
	// LogoutRoute is the matched route template hashed into the envelope.
	LogoutRoute = "/v1/auth/logout"
	// LogoutApplicationScope is the instance literal (ADR-0011 section 1).
	LogoutApplicationScope = "instance"
	// DefaultIdempotencyJanitorInterval is the fixed interval between
	// expired-record cleanups for idempotency_records and
	// logout_replay_records (P2-001 review round 1, F3). It matches the OIDC
	// flow-state janitor interval: hygiene runs often enough to bound table
	// growth without meaningful overhead.
	DefaultIdempotencyJanitorInterval = 5 * time.Minute
)

// LogoutReplayProof is one stored logout_replay_records row (migration 0009;
// logout-replay-record-v1.schema.json). It binds the non-secret session key
// ID, the revoked session-ID hash, the revocation reason, and the original
// CSRF-token hash. Raw session IDs, CSRF tokens, cookies, and recovery links
// are never stored.
type LogoutReplayProof struct {
	Subject          string
	Operation        string
	ApplicationScope string
	IdempotencyKey   string
	SessionKeyID     string
	SessionIDHash    string
	RevocationReason RevocationReason
	CSRFTokenHash    string
	OriginalStatus   int
	CompletedAt      time.Time
	ExpiresAt        time.Time
}

// LogoutReplayInput is the presented proof material for one replay attempt.
type LogoutReplayInput struct {
	// SessionIDHash is the SHA-256 hash of the presented session ID.
	SessionIDHash string
	// CSRFTokenHash is the SHA-256 hash of the presented CSRF token.
	CSRFTokenHash string
	// PayloadHash is the canonical payload hash computed for this request.
	PayloadHash string
	// Now is the evaluation instant (wall clock).
	Now time.Time
	// SessionState and SessionRevocationReason are the CURRENT stored session
	// row values, so a resurrected or re-purposed session fails closed.
	SessionState            SessionState
	SessionRevocationReason RevocationReason
}

// LogoutReplayDecision is the pure ADR-0018 section 7 replay verdict. The
// zero value is a DENY verdict (LogoutReplayIneligible), never an allow:
// an unset decision must fail closed for a security enum (P2-001 review
// round 1, F9).
type LogoutReplayDecision int

const (
	// LogoutReplayIneligible maps to 403 permission_denied. It is the zero
	// value so an unset decision denies by default.
	LogoutReplayIneligible LogoutReplayDecision = iota
	// LogoutReplayAllow replays the original status and closed non-secret summary.
	LogoutReplayAllow
	// LogoutReplayNoRecord maps to 401 authentication_failed.
	LogoutReplayNoRecord
	// LogoutReplayExpired maps to 410 idempotency_key_expired.
	LogoutReplayExpired
	// LogoutReplayPayloadMismatch maps to 409 idempotency_payload_mismatch.
	LogoutReplayPayloadMismatch
	// LogoutReplaySessionMismatch maps to 409 resource_conflict.
	LogoutReplaySessionMismatch
	// LogoutReplayCSRFMismatch maps to 409 resource_conflict.
	LogoutReplayCSRFMismatch
)

// EvaluateLogoutReplay is the pure narrow-replay decision function (ADR-0018
// section 7). The check order is normative: expiry from the ULID timestamp
// first (410 precedence per ADR-0011 section 3), then session-level
// eligibility (an ineligible revocation reason is 403), then the completed
// record lookup, payload hash, proof presence and reason, and finally the
// sid and CSRF-token hash bindings (409 on mismatch).
func EvaluateLogoutReplay(
	key idempotency.ULID,
	retention time.Duration,
	record *idempotency.Record,
	proof *LogoutReplayProof,
	input LogoutReplayInput,
) LogoutReplayDecision {
	// 1. Expiry derives from the ULID timestamp and precedes every lookup;
	// cleanup never makes an expired key executable again.
	expiry := key.Timestamp().Add(retention)
	if !input.Now.Before(expiry) {
		return LogoutReplayExpired
	}
	// 2. Session-level eligibility: only a currently revoked session whose
	// revocation reason is exactly self_logout may prove a logout replay.
	// Administrative disable, security revocation, rotation-family reuse,
	// and every other reason are ineligible (403). A session that is not
	// revoked at all has no post-revocation replay to prove.
	if input.SessionState != StateRevoked || input.SessionRevocationReason != ReasonSelfLogout {
		return LogoutReplayIneligible
	}
	// 3. The completed idempotency record must exist for the scoped key.
	if record == nil {
		return LogoutReplayNoRecord
	}
	// 4. The canonical payload hash must match the completed record.
	if record.PayloadHash != input.PayloadHash {
		return LogoutReplayPayloadMismatch
	}
	// 5. Only a completed record replays; running/recovery_required/aborted
	// records have no replayable logout outcome.
	if record.State != idempotency.StateCompleted {
		return LogoutReplayIneligible
	}
	// 6. The proof row must exist and carry the self_logout reason.
	if proof == nil || proof.RevocationReason != ReasonSelfLogout {
		return LogoutReplayIneligible
	}
	// 7. The presented sid must be the same revoked session (hash compare).
	if subtle.ConstantTimeCompare([]byte(proof.SessionIDHash), []byte(input.SessionIDHash)) != 1 {
		return LogoutReplaySessionMismatch
	}
	// 8. The presented CSRF token must be the original one (hash compare).
	if subtle.ConstantTimeCompare([]byte(proof.CSRFTokenHash), []byte(input.CSRFTokenHash)) != 1 {
		return LogoutReplayCSRFMismatch
	}
	return LogoutReplayAllow
}

// LogoutHandler is the P2-001 public logout HTTP layer. The zero value is
// not usable; construct one with NewLogoutHandler.
type LogoutHandler struct {
	db           DB
	backend      contract.Backend
	service      *Service
	policy       TransportPolicy
	idem         *idempotency.Service
	audit        AuditRecorder
	now          func() time.Time
	newRequestID func() (string, error)
	// stallBeforeValidateSession is a test-only hook (nil in production) that
	// runs immediately before the first-execution ValidateSession call. It
	// lets deterministic regression tests simulate a concurrent leader
	// committing between the handler's record read and the session
	// re-validation — the MAJOR-1 race window (P2-001 review round 2).
	stallBeforeValidateSession func()
}

// LogoutHandlerOption customizes a LogoutHandler.
type LogoutHandlerOption func(*LogoutHandler)

// WithLogoutHandlerClock overrides the time source (tests).
func WithLogoutHandlerClock(now func() time.Time) LogoutHandlerOption {
	return func(h *LogoutHandler) {
		if now != nil {
			h.now = now
		}
	}
}

// WithLogoutRequestIDGenerator overrides the error-envelope request ID
// generator (tests).
func WithLogoutRequestIDGenerator(newID func() (string, error)) LogoutHandlerOption {
	return func(h *LogoutHandler) {
		if newID != nil {
			h.newRequestID = newID
		}
	}
}

// WithLogoutAuditRecorder wires the identity audit recorder so a completed
// self-logout emits the identity.session.revoked contract event (ADR-0018
// section 6) after the commit, exactly like the service's other revocation
// paths. Nil keeps the no-op recorder. Replays never re-emit. Operation-level
// mutation auditing beyond the identity contract belongs to the respective
// feature tasks (translation writes: P2-012, ADR-0037; application
// lifecycle: P2-013/P2-014).
func WithLogoutAuditRecorder(recorder AuditRecorder) LogoutHandlerOption {
	return func(h *LogoutHandler) {
		if recorder != nil {
			h.audit = recorder
		}
	}
}

// WithLogoutStallBeforeValidateSession installs a test-only hook that runs
// immediately before the first-execution ValidateSession call. It exists so
// deterministic regression tests can simulate a concurrent leader committing
// between the handler's idempotency-record read and the session re-validation
// (the P2-001 round-2 MAJOR-1 race window). Nil in production.
func WithLogoutStallBeforeValidateSession(hook func()) LogoutHandlerOption {
	return func(h *LogoutHandler) {
		h.stallBeforeValidateSession = hook
	}
}

// NewLogoutHandler builds the logout handler. idem is the shared API-008
// primitive (P2-001 activates localLogout only after it exists).
func NewLogoutHandler(db DB, backend contract.Backend, service *Service, policy TransportPolicy, idem *idempotency.Service, options ...LogoutHandlerOption) (*LogoutHandler, error) {
	if db == nil || service == nil || idem == nil {
		return nil, fmt.Errorf("identity: logout handler requires db, service, and idempotency service")
	}
	h := &LogoutHandler{db: db, backend: backend, service: service, policy: policy, idem: idem, audit: NoopAuditRecorder, now: realClock}
	h.newRequestID = func() (string, error) { return newULID(h.now()) }
	for _, option := range options {
		option(h)
	}
	return h, nil
}

// Routes returns a handler carrying exactly the P2-001 public logout route,
// wrapped in the same restrictive same-origin CORS policy as the identity
// routes:
//
//	POST /v1/auth/logout  (operationId localLogout)
func (h *LogoutHandler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+LogoutRoute, h.handleLogout)
	return h.sameOriginCORS(mux)
}

// logoutSessionRow is the session proof view the logout flow loads by hash,
// whatever the session state.
type logoutSessionRow struct {
	IDHash           string
	UserID           string
	FamilyID         string
	State            SessionState
	RevocationReason RevocationReason
}

// loadSessionByHash reads the session row for a stored ID hash.
func (h *LogoutHandler) loadSessionByHash(ctx context.Context, idHash string) (logoutSessionRow, error) {
	query := h.backend.Rebind(
		"SELECT id_hash, user_id, family_id, state, revocation_reason FROM sessions WHERE id_hash = ?")
	var (
		row    logoutSessionRow
		state  string
		reason sql.NullString
	)
	err := h.db.QueryRowContext(ctx, query, idHash).Scan(&row.IDHash, &row.UserID, &row.FamilyID, &state, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return logoutSessionRow{}, ErrSessionNotFound
	}
	if err != nil {
		return logoutSessionRow{}, storageError("load session for logout", err)
	}
	row.State = SessionState(state)
	row.RevocationReason = RevocationReason(reason.String)
	return row, nil
}

// insertLogoutProofTx writes the ADR-0018 proof row inside tx.
func (h *LogoutHandler) insertLogoutProofTx(ctx context.Context, tx *sql.Tx, proof LogoutReplayProof) error {
	insert := h.backend.Rebind(`INSERT INTO logout_replay_records
		(subject, operation, application_scope, idempotency_key, session_key_id, session_id_hash,
		 revocation_reason, csrf_token_hash, original_status, completed_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err := tx.ExecContext(ctx, insert,
		proof.Subject, proof.Operation, proof.ApplicationScope, proof.IdempotencyKey,
		proof.SessionKeyID, proof.SessionIDHash, string(proof.RevocationReason),
		proof.CSRFTokenHash, proof.OriginalStatus,
		formatTimestamp(proof.CompletedAt), formatTimestamp(proof.ExpiresAt))
	return err
}

// loadLogoutProof reads the proof row for one scoped key; (nil, nil) when
// absent.
func (h *LogoutHandler) loadLogoutProof(ctx context.Context, scope idempotency.Scope, keyText string) (*LogoutReplayProof, error) {
	query := h.backend.Rebind(`SELECT subject, operation, application_scope, idempotency_key,
		session_key_id, session_id_hash, revocation_reason, csrf_token_hash, original_status,
		completed_at, expires_at
		FROM logout_replay_records
		WHERE subject = ? AND operation = ? AND application_scope = ? AND idempotency_key = ?`)
	var (
		proof                LogoutReplayProof
		reason               string
		completedAt, expires string
	)
	err := h.db.QueryRowContext(ctx, query, scope.Subject, scope.Operation, scope.ApplicationScope, keyText).
		Scan(&proof.Subject, &proof.Operation, &proof.ApplicationScope, &proof.IdempotencyKey,
			&proof.SessionKeyID, &proof.SessionIDHash, &reason, &proof.CSRFTokenHash,
			&proof.OriginalStatus, &completedAt, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, storageError("load logout proof", err)
	}
	proof.RevocationReason = RevocationReason(reason)
	if proof.CompletedAt, err = parseTimestamp(completedAt); err != nil {
		return nil, storageError("parse logout proof completed_at", err)
	}
	if proof.ExpiresAt, err = parseTimestamp(expires); err != nil {
		return nil, storageError("parse logout proof expires_at", err)
	}
	return &proof, nil
}

// CleanupExpiredLogoutProofs deletes logout_replay_records rows whose key is
// expired under the CURRENT configured retention policy and returns the
// number removed. Expiry decisions never depend on the row being present:
// they derive from the ULID timestamp, so cleanup never makes an expired key
// replayable again.
//
// Deletability is decided on the SAME basis as replay expiry (coordinator
// ruling R-L, recorded in ADR-0053): EvaluateLogoutReplay computes expiry
// from the ULID timestamp plus the current IdempotencyRetention, so cleanup
// must not delete by the row's STORED expires_at alone (written under the
// retention in effect at insert). After an allowed retention increase
// (400→500 days; the addendum permits lengthening only), a stored-expiry
// delete could remove a proof the current policy still considers valid — the
// retry would then find no proof and be rejected 403 instead of replaying
// (violating ADR-0018 section 7). A row is therefore deleted only when
// now >= ULID timestamp + the current IdempotencyRetention, so it NEVER
// deletes a proof still valid under the current configured policy, even when
// the stored expires_at has passed.
//
// Expiry is compared in Go, never in SQL — the same variable-width RFC3339Nano
// lexicographic hazard documented in idempotency.Store.CleanupExpired. The
// SQL pre-filter uses a bound one second in the future (a guaranteed
// superset: a deletable row's stored expires_at = ULID timestamp + the
// retention in effect at insert, retention may only lengthen, so its stored
// expires_at <= now and falls in an earlier second than the bound; rows
// written outside that invariant can only be missed CONSERVATIVELY — kept
// longer, never deleted early). The exact comparison runs on the parsed ULID
// timestamp (integer milliseconds, no fractional-TEXT hazard) and deletes go
// by primary key.
func (h *LogoutHandler) CleanupExpiredLogoutProofs(ctx context.Context, now time.Time) (int64, error) {
	retention := h.idem.Policy().IdempotencyRetention
	rows, err := h.db.QueryContext(ctx, h.backend.Rebind(
		"SELECT subject, operation, application_scope, idempotency_key, expires_at FROM logout_replay_records WHERE expires_at <= ?"),
		formatTimestamp(now.Add(time.Second)))
	if err != nil {
		return 0, storageError("select expired logout proofs", err)
	}
	defer rows.Close()
	type proofKey struct {
		subject          string
		operation        string
		applicationScope string
		keyText          string
	}
	var expired []proofKey
	for rows.Next() {
		var key proofKey
		var expiresAt string
		if err := rows.Scan(&key.subject, &key.operation, &key.applicationScope, &key.keyText, &expiresAt); err != nil {
			return 0, storageError("scan expired logout proof", err)
		}
		if _, err := parseTimestamp(expiresAt); err != nil {
			return 0, storageError("parse logout proof expires_at", err)
		}
		keyULID, err := idempotency.ParseULID(key.keyText)
		if err != nil {
			// A corrupt key text fails closed: surface it as a storage
			// failure rather than silently deleting or keeping the row.
			return 0, storageError("parse logout proof idempotency key", err)
		}
		// Decide on the CURRENT policy basis, exactly like the replay path.
		// A proof still valid under the current configured policy is never
		// deleted, even when its stored expires_at (written under an older,
		// shorter retention) has already passed.
		if now.Before(keyULID.Timestamp().Add(retention)) {
			continue
		}
		expired = append(expired, key)
	}
	if err := rows.Err(); err != nil {
		return 0, storageError("read expired logout proofs", err)
	}
	if len(expired) == 0 {
		return 0, nil
	}
	var deleted int64
	err = contract.WithTx(ctx, h.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		delete := h.backend.Rebind(`DELETE FROM logout_replay_records
			WHERE subject = ? AND operation = ? AND application_scope = ? AND idempotency_key = ?`)
		for _, key := range expired {
			result, err := tx.ExecContext(txCtx, delete, key.subject, key.operation, key.applicationScope, key.keyText)
			if err != nil {
				return err
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return err
			}
			deleted += affected
		}
		return nil
	})
	if err != nil {
		return 0, storageError("delete expired logout proofs", err)
	}
	return deleted, nil
}

// logoutSummary builds the closed non-secret session summary shared by the
// first-execution result and every replay (ADR-0018 section 7:
// resourceType "session", non-secret session key ID, state "revoked",
// secretRedacted true because the session cookie capability was present).
func logoutSummary(sessionKeyID string) ([]byte, error) {
	return canonical.Marshal(map[string]any{
		"resourceType":   "session",
		"resourceId":     sessionKeyID,
		"state":          "revoked",
		"secretRedacted": true,
	})
}

// handleLogout implements POST /v1/auth/logout (operationId localLogout).
func (h *LogoutHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !h.policy.InteractiveAuthEnabled() {
		h.writeError(w, http.StatusForbidden, "insecure_transport",
			"interactive authentication is disabled in this deployment mode", false, 0)
		return
	}
	// localLogout is NOT API-008 exempt: the Idempotency-Key is required.
	// Missing and malformed keys share the invalid_idempotency_key code — both
	// mean "the Idempotency-Key header is wrong" (P2-001 review round 1,
	// UX minor 9).
	keyText := r.Header.Get("Idempotency-Key")
	if keyText == "" {
		h.writeError(w, http.StatusBadRequest, "invalid_idempotency_key",
			"Idempotency-Key is required for this operation", false, 0)
		return
	}
	key, err := idempotency.ParseULID(keyText)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_idempotency_key",
			"Idempotency-Key is not a canonical uppercase ULID", false, 0)
		return
	}
	// The operation carries no request body; the canonical envelope uses
	// mediaType "none" (ADR-0011 section 2). ContentLength is -1 for chunked
	// transfer encoding, so an explicit chunked check closes the bypass where
	// a chunked body would otherwise slip past the ContentLength > 0 guard
	// (P2-001 review round 1, F8).
	if r.ContentLength > 0 || isChunked(r) {
		h.writeError(w, http.StatusBadRequest, "validation_failed",
			"localLogout accepts no request body", false, 0)
		return
	}
	// Target and filters are hashed even when the body is empty (ADR-0011
	// section 2), so the request's query values join the envelope.
	payloadHash, err := idempotency.HashNoBodyEnvelope(
		LogoutOperationID, LogoutApplicationScope, http.MethodPost, LogoutRoute, nil, map[string][]string(r.URL.Query()))
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_idempotency_payload",
			"the request target is not valid for this operation", false, 0)
		return
	}
	cookie, err := r.Cookie(h.policy.CookieName())
	if err != nil || cookie.Value == "" {
		h.writeError(w, http.StatusUnauthorized, "authentication_required",
			"a session cookie is required", false, 0)
		return
	}
	rawSessionID := cookie.Value
	csrfToken := r.Header.Get(CSRFHeader)
	now := h.now()

	// Expiry derives from the ULID timestamp and precedes every lookup
	// (ADR-0011 step 3; 410 precedence).
	expiry := h.idem.Policy().ExpiryAt(key)
	if !now.Before(expiry) {
		h.writeError(w, http.StatusGone, "idempotency_key_expired",
			"the idempotency key has expired", false, 0)
		return
	}

	session, err := h.loadSessionByHash(ctx, hashToken(rawSessionID))
	if errors.Is(err, ErrSessionNotFound) {
		h.writeError(w, http.StatusUnauthorized, "authentication_failed",
			"session is not valid", false, 0)
		return
	}
	if err != nil {
		h.writeLogoutStorageError(w, err)
		return
	}
	scope := idempotency.Scope{
		Subject:          "user:" + session.UserID,
		Operation:        LogoutOperationID,
		ApplicationScope: LogoutApplicationScope,
	}

	// Session-level eligibility gate (ADR-0018 section 7): a revoked session
	// whose revocation reason is not exactly self_logout is never eligible
	// for logout replay — administrative disable, security revocation,
	// rotation-family reuse, and every other reason return 403. Rotated and
	// expired sessions have no post-revocation replay to prove (401);
	// rotated-ID reuse detection stays on the standard authentication path.
	if session.State == StateRevoked && session.RevocationReason != ReasonSelfLogout {
		h.writeError(w, http.StatusForbidden, "permission_denied",
			"this session is not eligible for logout replay", false, 0)
		return
	}
	if session.State != StateActive && session.State != StateRevoked {
		h.writeError(w, http.StatusUnauthorized, "authentication_failed",
			"session is not valid", false, 0)
		return
	}

	record, err := h.idem.Store().Get(ctx, scope, keyText)
	if err != nil {
		h.writeLogoutStorageError(w, err)
		return
	}
	if record != nil && record.State == idempotency.StateCompleted {
		// Completed-record path: the narrow proof evaluation decides. The
		// proof binds the original sid and CSRF-token hash, so only the same
		// revoked session that executed the logout can replay it — a retry
		// presenting a still-active or differently-revoked session is rejected
		// by EvaluateLogoutReplay's session-eligibility step (403). This path
		// is reached when the record was already completed at first read; the
		// MAJOR-1 re-read path below covers the case where the leader commits
		// between our record read and ValidateSession.
		h.serveReplay(w, r, key, scope, keyText, record, rawSessionID, csrfToken, payloadHash, now)
		return
	}
	if record != nil && record.State == idempotency.StateRecoveryRequired {
		h.writeError(w, http.StatusServiceUnavailable, "idempotency_recovery_required",
			"the original logout outcome is uncertain; reconcile before retrying", false, 0)
		return
	}
	if record != nil && record.PayloadHash != payloadHash {
		h.writeError(w, http.StatusConflict, "idempotency_payload_mismatch",
			"the idempotency key was already used with a different payload", false, 0)
		return
	}

	// A running record with a matching payload hash routes straight to DoTx
	// to join the single-flight (P2-001 review round 1, F5). Re-running the
	// authn pipeline here would race the concurrent leader's revocation
	// commit: the leader can commit between our session load above and a
	// ValidateSession re-check, returning ErrSessionRevoked and wrongly 401ing
	// the loser instead of letting it join the flight and replay the leader's
	// result. DoTx's execute loop re-reads the record, joins the in-flight
	// wait when a local owner exists, and follows the completed record to
	// replay once the leader commits; serveReplay then runs the full ADR-0018
	// section 7 proof evaluation (including the CSRF-token hash binding), so
	// skipping the first-execution CSRF check here loses no validation. A
	// durable running record with no local owner still returns 503
	// idempotency_recovery_required from DoTx, exactly as before.
	joinFlight := record != nil && record.State == idempotency.StateRunning

	if !joinFlight {
		if session.State != StateActive {
			// A revoked self_logout session with no completed record and no
			// running record has no replayable logout outcome.
			h.writeError(w, http.StatusUnauthorized, "authentication_failed",
				"session is not valid", false, 0)
			return
		}

		// First-execution path: the session must currently authenticate, and
		// the session-bound CSRF token must validate (ADR-0018 sections 3.2
		// and 7).
		if h.stallBeforeValidateSession != nil {
			h.stallBeforeValidateSession()
		}
		if _, err := h.service.ValidateSession(ctx, rawSessionID); err != nil {
			// P2-001 review round 2, MAJOR-1: the joinFlight flag was computed
			// from the record read above. If that read happened BEFORE the
			// concurrent leader's InsertRunning committed (record=nil →
			// joinFlight=false), this follower entered the first-execution
			// pipeline — and the leader can commit its revocation between that
			// read and this ValidateSession, returning a revoked/inactive
			// sentinel and wrongly 401ing the follower instead of entitling it
			// to the replay. On a revoked-or-inactive session sentinel, re-read
			// the record: if the leader has since committed a completed record,
			// fall through to serveReplay (which still runs the full ADR-0018
			// §7 proof evaluation — same sid, same ULID, same payload hash,
			// same CSRF hash — so security is not weakened). The payload-hash
			// comparison is deliberately NOT gated here: a completed record
			// with a DIFFERENT payload hash must produce 409
			// idempotency_payload_mismatch from EvaluateLogoutReplay step 4,
			// not fall through to 401 (P2-001 review round 3, R3-1). A storage
			// error on the re-read maps to 503 database_unavailable via
			// writeLogoutStorageError, never masked as 401 (R3-1). The trigger
			// covers both ErrSessionRevoked and ErrSessionNotActive: the
			// SessionStore.Validate throttle-skip path returns the latter when
			// the leader's commit lands between its initial load and its
			// state re-check (P2-001 review round 3, R3-2). If the record is
			// not completed, the revocation came from a different cause and
			// 401 is correct.
			if errors.Is(err, ErrSessionRevoked) || errors.Is(err, ErrSessionNotActive) {
				refreshed, rerr := h.idem.Store().Get(ctx, scope, keyText)
				if rerr != nil {
					h.writeLogoutStorageError(w, rerr)
					return
				}
				if refreshed != nil && refreshed.State == idempotency.StateCompleted {
					h.serveReplay(w, r, key, scope, keyText, refreshed, rawSessionID, csrfToken, payloadHash, now)
					return
				}
			}
			h.writeLogoutSessionError(w, err, http.StatusUnauthorized, "authentication_failed",
				"session is not valid")
			return
		}
		if csrfToken == "" {
			h.writeError(w, http.StatusForbidden, "permission_denied",
				"a CSRF token is required", false, 0)
			return
		}
		if err := h.service.ValidateCSRFToken(ctx, rawSessionID, csrfToken); err != nil {
			switch {
			case errors.Is(err, ErrCSRFExpired):
				h.writeError(w, http.StatusUnauthorized, "token_expired",
					"the CSRF token has expired", false, 0)
			default:
				h.writeLogoutSessionError(w, err, http.StatusForbidden, "permission_denied",
					"the CSRF token is not valid for this session")
			}
			return
		}
	}

	// P2-001 review round 3, R3-3: a missing CSRF token is a deterministic
	// 403 on EVERY path — including the joinFlight path, which skips the
	// first-execution CSRF checks above. Without this guard, a joinFlight
	// request with no CSRF token would reach DoTx and could return 503
	// (orphaned running record) or 409 (serveReplay hash mismatch) depending
	// on race timing, contradicting the ADR-0028 §7 determinism guarantee.
	// The first-execution path already returned 403 inside the block above;
	// this check is redundant there but harmless, and essential for joinFlight.
	if csrfToken == "" {
		h.writeError(w, http.StatusForbidden, "permission_denied",
			"a CSRF token is required", false, 0)
		return
	}

	request, err := idempotency.NewRequest(scope, keyText, payloadHash)
	if err != nil {
		h.writeIdempotencyError(w, err)
		return
	}
	csrfTokenHash := hashToken(csrfToken)
	sessionIDHash := hashToken(rawSessionID)
	result, err := h.idem.DoTx(ctx, request, func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		// Re-read the session inside the transaction (locked on PostgreSQL)
		// so a concurrent revocation or rotation fails closed instead of
		// revoking twice.
		query := "SELECT id_hash, user_id, family_id, state, revocation_reason FROM sessions WHERE id_hash = ?"
		if h.backend == contract.BackendPostgreSQL {
			query += " FOR UPDATE"
		}
		var (
			row    logoutSessionRow
			state  string
			reason sql.NullString
		)
		if err := tx.QueryRowContext(txCtx, h.backend.Rebind(query), sessionIDHash).
			Scan(&row.IDHash, &row.UserID, &row.FamilyID, &state, &reason); err != nil {
			return idempotency.Outcome{}, err
		}
		if SessionState(state) != StateActive {
			return idempotency.Outcome{}, ErrSessionNotActive
		}
		revokedAt := h.now()
		update := h.backend.Rebind(
			"UPDATE sessions SET state = ?, revocation_reason = ?, revoked_at = ? WHERE id_hash = ? AND state = ?")
		updated, err := tx.ExecContext(txCtx, update, string(StateRevoked), string(ReasonSelfLogout),
			formatTimestamp(revokedAt), sessionIDHash, string(StateActive))
		if err != nil {
			return idempotency.Outcome{}, err
		}
		affected, err := updated.RowsAffected()
		if err != nil {
			return idempotency.Outcome{}, err
		}
		if affected != 1 {
			return idempotency.Outcome{}, ErrSessionNotActive
		}
		summary, err := logoutSummary(row.FamilyID)
		if err != nil {
			return idempotency.Outcome{}, err
		}
		// The proof row commits in the same transaction as the revocation
		// and the completed idempotency record.
		if err := h.insertLogoutProofTx(txCtx, tx, LogoutReplayProof{
			Subject:          scope.Subject,
			Operation:        LogoutOperationID,
			ApplicationScope: LogoutApplicationScope,
			IdempotencyKey:   keyText,
			SessionKeyID:     row.FamilyID,
			SessionIDHash:    sessionIDHash,
			RevocationReason: ReasonSelfLogout,
			CSRFTokenHash:    csrfTokenHash,
			OriginalStatus:   http.StatusOK,
			CompletedAt:      revokedAt,
			ExpiresAt:        expiry,
		}); err != nil {
			return idempotency.Outcome{}, err
		}
		return idempotency.Outcome{
			Status:         http.StatusOK,
			Summary:        summary,
			SecretRedacted: true,
		}, nil
	})
	if err != nil {
		h.writeIdempotencyError(w, err)
		return
	}
	if result.Replayed {
		// A concurrent same-key execution won the race; answer through the
		// same narrow proof evaluation so every replay path is identical.
		h.serveReplay(w, r, key, scope, keyText, &result.Record, rawSessionID, csrfToken, payloadHash, now)
		return
	}
	// First execution succeeded: emit the identity.session.revoked contract
	// event (after the commit, like the service's other revocation paths;
	// replays never re-emit), clear the already-revoked browser cookie, and
	// answer with the mutation-result envelope.
	h.audit.RecordAudit(ctx, AuditEvent{
		Action:        ActionSessionRevoked,
		ActorUserID:   session.UserID,
		SessionFamily: session.FamilyID,
		Metadata:      map[string]string{"reason": string(ReasonSelfLogout), "scope": "single"},
	})
	http.SetCookie(w, h.clearSessionCookie())
	h.writeMutationResult(w, key, keyText, payloadHash, result)
}

// serveReplay answers one completed-record logout request through the
// ADR-0018 section 7 narrow proof evaluation. It returns no cookie, no token,
// and no secret, and never resurrects the session. The session row is
// re-loaded here (never taken from the caller) so a concurrent first
// execution that committed between the caller's read and this evaluation is
// observed in its true current state.
//
// P2-001 review round 2, MINOR-2: a MISSING CSRF token is a deterministic
// 403 permission_denied on every path (first-execution and join/replay), not
// a race-timing-dependent 403/409/401. The proof evaluation's CSRF-hash
// mismatch (409 resource_conflict) applies only when a token IS presented
// but does not match the original — the same distinction the first-execution
// path makes between "a CSRF token is required" (403) and "the CSRF token is
// not valid for this session" (403 via ValidateCSRFToken).
func (h *LogoutHandler) serveReplay(w http.ResponseWriter, r *http.Request, key idempotency.ULID, scope idempotency.Scope, keyText string, record *idempotency.Record, rawSessionID, csrfToken, payloadHash string, now time.Time) {
	ctx := r.Context()
	if csrfToken == "" {
		h.writeError(w, http.StatusForbidden, "permission_denied",
			"a CSRF token is required", false, 0)
		return
	}
	session, err := h.loadSessionByHash(ctx, hashToken(rawSessionID))
	if errors.Is(err, ErrSessionNotFound) {
		h.writeError(w, http.StatusUnauthorized, "authentication_failed",
			"session is not valid", false, 0)
		return
	}
	if err != nil {
		h.writeLogoutStorageError(w, err)
		return
	}
	proof, err := h.loadLogoutProof(ctx, scope, keyText)
	if err != nil {
		h.writeLogoutStorageError(w, err)
		return
	}
	decision := EvaluateLogoutReplay(key, h.idem.Policy().IdempotencyRetention, record, proof, LogoutReplayInput{
		SessionIDHash:           hashToken(rawSessionID),
		CSRFTokenHash:           hashToken(csrfToken),
		PayloadHash:             payloadHash,
		Now:                     now,
		SessionState:            session.State,
		SessionRevocationReason: session.RevocationReason,
	})
	switch decision {
	case LogoutReplayAllow:
		h.writeReplayResult(w, keyText, record, proof)
	case LogoutReplayExpired:
		h.writeError(w, http.StatusGone, "idempotency_key_expired",
			"the idempotency key has expired", false, 0)
	case LogoutReplayPayloadMismatch:
		h.writeError(w, http.StatusConflict, "idempotency_payload_mismatch",
			"the idempotency key was already used with a different payload", false, 0)
	case LogoutReplaySessionMismatch, LogoutReplayCSRFMismatch:
		h.writeError(w, http.StatusConflict, "resource_conflict",
			"the logout replay proof does not match this session", false, 0)
	case LogoutReplayNoRecord:
		h.writeError(w, http.StatusUnauthorized, "authentication_failed",
			"session is not valid", false, 0)
	case LogoutReplayIneligible:
		// Every non-self_logout revocation reason and every missing proof is
		// rejected. This is also the zero value, so an unset decision denies.
		h.writeError(w, http.StatusForbidden, "permission_denied",
			"this session is not eligible for logout replay", false, 0)
	default:
		// Unknown decision values fail closed.
		h.writeError(w, http.StatusForbidden, "permission_denied",
			"this session is not eligible for logout replay", false, 0)
	}
}

// mutationResultEnvelope is the mutation-result-v1 first-execution contract.
type mutationResultEnvelope struct {
	SchemaVersion int             `json:"schemaVersion"`
	Kind          string          `json:"kind"`
	Operation     string          `json:"operation"`
	Result        any             `json:"result"`
	Idempotency   idempotencyMeta `json:"idempotency"`
	ResultExpired bool            `json:"resultExpired"`
}

// idempotencyMeta is the idempotency metadata block of the mutation-result
// and idempotent-replay envelopes.
type idempotencyMeta struct {
	IdempotencyKey string `json:"idempotencyKey"`
	PayloadHash    string `json:"payloadHash"`
	Replayed       bool   `json:"replayed"`
	CompletedAt    string `json:"completedAt"`
	ExpiresAt      string `json:"expiresAt"`
}

// replayEnvelope is the idempotent-replay-v1 contract.
type replayEnvelope struct {
	SchemaVersion  int              `json:"schemaVersion"`
	Kind           string           `json:"kind"`
	Operation      string           `json:"operation"`
	OriginalStatus int              `json:"originalStatus"`
	Summary        any              `json:"summary"`
	Record         replayRecordMeta `json:"record"`
	ResultExpired  bool             `json:"resultExpired"`
}

// replayRecordMeta is the record block of the idempotent-replay envelope.
type replayRecordMeta struct {
	IdempotencyKey string `json:"idempotencyKey"`
	PayloadHash    string `json:"payloadHash"`
	CompletedAt    string `json:"completedAt"`
	ExpiresAt      string `json:"expiresAt"`
}

// writeMutationResult emits the first-execution mutation-result envelope with
// Idempotency-Replayed: false. The key is the ULID already parsed and
// validated in handleLogout — never re-parsed here (a parse panic in the
// request path is a crash, not a contract error; P2-001 review round 1).
func (h *LogoutHandler) writeMutationResult(w http.ResponseWriter, key idempotency.ULID, keyText, payloadHash string, result idempotency.Result) {
	completedAt := h.now()
	expiresAt := h.idem.Policy().ExpiryAt(key)
	if result.Record.CompletedAt != nil {
		completedAt = *result.Record.CompletedAt
	}
	if !result.Record.ExpiresAt.IsZero() {
		expiresAt = result.Record.ExpiresAt
	}
	resultValue, err := canonical.Parse(result.Summary)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "internal_error",
			"could not encode response", false, 0)
		return
	}
	w.Header().Set("Idempotency-Replayed", "false")
	w.Header().Set("Idempotency-Payload-Hash", payloadHash)
	h.writeCanonicalJSON(w, result.Status, mutationResultEnvelope{
		SchemaVersion: 1,
		Kind:          "mutation-result",
		Operation:     LogoutOperationID,
		Result:        resultValue,
		Idempotency: idempotencyMeta{
			IdempotencyKey: keyText,
			PayloadHash:    payloadHash,
			Replayed:       false,
			CompletedAt:    formatAPITimestamp(completedAt),
			ExpiresAt:      formatAPITimestamp(expiresAt),
		},
		ResultExpired: false,
	})
}

// writeReplayResult emits the idempotent-replay envelope with
// Idempotency-Replayed: true and only the closed non-secret summary.
func (h *LogoutHandler) writeReplayResult(w http.ResponseWriter, keyText string, record *idempotency.Record, proof *LogoutReplayProof) {
	completedAt := proof.CompletedAt
	expiresAt := proof.ExpiresAt
	if record.CompletedAt != nil {
		completedAt = *record.CompletedAt
	}
	if !record.ExpiresAt.IsZero() {
		expiresAt = record.ExpiresAt
	}
	status := record.OriginalStatus
	if status == 0 {
		status = proof.OriginalStatus
	}
	summaryValue, err := canonical.Parse([]byte(record.Summary))
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "internal_error",
			"could not encode response", false, 0)
		return
	}
	w.Header().Set("Idempotency-Replayed", "true")
	w.Header().Set("Idempotency-Payload-Hash", record.PayloadHash)
	h.writeCanonicalJSON(w, status, replayEnvelope{
		SchemaVersion:  1,
		Kind:           "idempotent-replay",
		Operation:      LogoutOperationID,
		OriginalStatus: status,
		Summary:        summaryValue,
		Record: replayRecordMeta{
			IdempotencyKey: keyText,
			PayloadHash:    record.PayloadHash,
			CompletedAt:    formatAPITimestamp(completedAt),
			ExpiresAt:      formatAPITimestamp(expiresAt),
		},
		ResultExpired: false,
	})
}

// isChunked reports whether the request uses chunked transfer encoding, where
// ContentLength is -1 and a body can be present despite the absent
// Content-Length header (P2-001 review round 1, F8).
func isChunked(r *http.Request) bool {
	for _, te := range r.TransferEncoding {
		if strings.EqualFold(te, "chunked") {
			return true
		}
	}
	return false
}

// writeIdempotencyError maps an idempotency contract error to its registered
// status/code with a STATIC per-code client message; non-contract errors map
// to 503 database_unavailable when they are storage failures and 500
// internal_error otherwise (ADR-0026 D2). The wrapped cause is logged
// server-side only — it can carry raw driver/SQL text (constraint names,
// statements) that must never reach the client (P2-001 review round 1, F1).
func (h *LogoutHandler) writeIdempotencyError(w http.ResponseWriter, err error) {
	var contractErr *idempotency.Error
	switch {
	case errors.As(err, &contractErr):
		// Log the full wrapped cause server-side; the client gets only the
		// static message for the code.
		slog.Warn("idempotency contract error", "code", contractErr.Code, "status", contractErr.Status, "cause", contractErr.Err)
		h.writeError(w, contractErr.Status, contractErr.Code,
			staticIdempotencyMessage(contractErr.Code),
			staticIdempotencyRetryable(contractErr.Code),
			contractErr.RetryAfterSeconds)
	case errors.Is(err, idempotency.ErrStorageUnavailable), errors.Is(err, ErrStorageUnavailable):
		h.writeError(w, http.StatusServiceUnavailable, "database_unavailable",
			"the database is temporarily unavailable; retry shortly", true, databaseUnavailableRetryAfterSeconds)
	default:
		h.writeError(w, http.StatusInternalServerError, "internal_error",
			"the request could not be completed", false, 0)
	}
}

// staticIdempotencyMessage returns the fixed client-facing message for one
// idempotency error code. Raw error text (which can embed driver/SQL details)
// is never sent to the client (P2-001 review round 1, F1).
func staticIdempotencyMessage(code string) string {
	switch code {
	case "invalid_idempotency_key":
		return "Idempotency-Key is not a canonical uppercase ULID"
	case "invalid_idempotency_subject":
		return "the idempotency subject is not valid for this operation"
	case "invalid_idempotency_scope":
		return "the idempotency scope is not valid for this operation"
	case "invalid_idempotency_payload":
		return "the request target is not valid for this operation"
	case "idempotency_clock_skew":
		return "the idempotency key timestamp is outside the accepted clock skew"
	case "idempotency_key_expired":
		return "the idempotency key has expired"
	case "idempotency_payload_mismatch":
		return "the idempotency key was already used with a different payload"
	case "idempotency_wait_timeout":
		return "the original operation is still running; retry shortly"
	case "idempotency_recovery_required":
		return "the original operation outcome is uncertain; reconcile before retrying"
	default:
		return "the request could not be completed"
	}
}

// staticIdempotencyRetryable returns the registry-defined retryable flag for
// one idempotency error code (docs/contract/error-codes-v1.json). Only
// idempotency_wait_timeout is retryable (503 with Retry-After); every other
// idempotency code is a permanent rejection. Deriving the flag per code keeps
// the envelope consistent with the normative registry (P2-001 review round 2,
// coherence minor 1).
func staticIdempotencyRetryable(code string) bool {
	return code == "idempotency_wait_timeout"
}

// writeLogoutStorageError maps a storage failure to 503 database_unavailable.
func (h *LogoutHandler) writeLogoutStorageError(w http.ResponseWriter, err error) {
	h.writeError(w, http.StatusServiceUnavailable, "database_unavailable",
		"the database is temporarily unavailable; retry shortly", true, databaseUnavailableRetryAfterSeconds)
}

// sameOriginCORS applies the identity package's restrictive same-origin CORS
// policy to the logout route (SEC-001): cross-origin requests, including
// OPTIONS preflights, are rejected with 403 permission_denied.
func (h *LogoutHandler) sameOriginCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && !originMatchesHost(origin, r.Host, h.policy.Scheme()) {
			h.writeError(w, http.StatusForbidden, "permission_denied",
				"cross-origin requests are not allowed", false, 0)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeError emits the structured error envelope with a fresh request ID.
// It uses the shared errorEnvelope/errorBody types from http.go — the
// duplicate logoutErrorEnvelope/logoutErrorBody types were removed (P2-001
// review round 1, quality minor 4).
func (h *LogoutHandler) writeError(w http.ResponseWriter, status int, code, message string, retryable bool, retryAfterSeconds int) {
	requestID, err := h.newRequestID()
	if err != nil {
		requestID = "00000000000000000000000000"
	}
	if retryAfterSeconds > 0 {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSeconds))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/vnd.i18n.error+json; schema=1")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorEnvelope{
		SchemaVersion: 1,
		Kind:          "error",
		Error: errorBody{
			Status:            status,
			Code:              code,
			Message:           message,
			RequestID:         requestID,
			Retryable:         retryable,
			RetryAfterSeconds: retryAfterSeconds,
			Details:           []string{},
		},
	})
}

// writeCanonicalJSON emits a response in the canonical JSON media type using
// the shared canonical marshaler.
func (h *LogoutHandler) writeCanonicalJSON(w http.ResponseWriter, status int, payload any) {
	raw, err := canonical.Marshal(canonicalLogoutValue(payload))
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "internal_error",
			"could not encode response", false, 0)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", canonical.JSONMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
	_, _ = w.Write([]byte("\n"))
}

// canonicalLogoutValue converts a response struct into the map form the
// canonical marshaler accepts, preserving the contract field names.
func canonicalLogoutValue(payload any) any {
	switch value := payload.(type) {
	case mutationResultEnvelope:
		return map[string]any{
			"schemaVersion": value.SchemaVersion,
			"kind":          value.Kind,
			"operation":     value.Operation,
			"result":        value.Result,
			"idempotency": map[string]any{
				"idempotencyKey": value.Idempotency.IdempotencyKey,
				"payloadHash":    value.Idempotency.PayloadHash,
				"replayed":       value.Idempotency.Replayed,
				"completedAt":    value.Idempotency.CompletedAt,
				"expiresAt":      value.Idempotency.ExpiresAt,
			},
			"resultExpired": value.ResultExpired,
		}
	case replayEnvelope:
		return map[string]any{
			"schemaVersion":  value.SchemaVersion,
			"kind":           value.Kind,
			"operation":      value.Operation,
			"originalStatus": value.OriginalStatus,
			"summary":        value.Summary,
			"record": map[string]any{
				"idempotencyKey": value.Record.IdempotencyKey,
				"payloadHash":    value.Record.PayloadHash,
				"completedAt":    value.Record.CompletedAt,
				"expiresAt":      value.Record.ExpiresAt,
			},
			"resultExpired": value.ResultExpired,
		}
	default:
		return payload
	}
}

// clearSessionCookie returns the cookie that removes the SPA session cookie.
// It carries no credential; it only instructs the browser to drop the
// already-revoked session ID.
func (h *LogoutHandler) clearSessionCookie() *http.Cookie {
	return &http.Cookie{
		Name:     h.policy.CookieName(),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   h.policy.CookieSecure(),
		SameSite: http.SameSiteLaxMode,
	}
}

// writeLogoutSessionError maps a session/CSRF pipeline error to its contract
// response (ADR-0026 D2): auth sentinels take the caller's authentication
// mapping; storage failures map to 503 database_unavailable (retryable);
// anything else is 500 internal_error.
func (h *LogoutHandler) writeLogoutSessionError(w http.ResponseWriter, err error, sentinelStatus int, sentinelCode, sentinelMessage string) {
	switch {
	case isAuthSentinel(err):
		h.writeError(w, sentinelStatus, sentinelCode, sentinelMessage, false, 0)
	case errors.Is(err, ErrStorageUnavailable):
		h.writeError(w, http.StatusServiceUnavailable, "database_unavailable",
			"the database is temporarily unavailable; retry shortly", true, databaseUnavailableRetryAfterSeconds)
	default:
		h.writeError(w, http.StatusInternalServerError, "internal_error",
			"the request could not be completed", false, 0)
	}
}
