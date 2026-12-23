package conformance

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/api/translationapi"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/overload"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/reqscope"
	"github.com/sempeters/i18n/internal/storage"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/translations"
	moderncsqlite "modernc.org/sqlite"
)

// DiffReceiptsSuite is the executable mapping for `make conformance
// SUITE=diff_receipts` and `make security SUITE=diff_receipts`
// (implementation plan P4-003, REQ API-008, DFF-004, DOM-011). Both make
// targets run this one registered suite — the conformance adapter emits the
// conformance-kind envelope and the security adapter the security-kind
// envelope, exactly like the sibling dual-listed suites
// (exact_replace_contract, authorization_matrix).
//
// The suite runs the real P4-003 primitives — internal/receipts (opaque
// preview receipts, migration 0017) composed with the shared API-008
// idempotency primitive (internal/idempotency, migration 0009) — against the
// current production migrations on every selected backend leg, plus the
// service-level integration (internal/translations PreviewDiff /
// ValidatePreviewReceipt / CheckPreviewReceipt over the real P2 stack) for
// the authorization boundary, the real domain-edit invalidation cases, the
// idempotent preview issuance semantics, and the one-snapshot binding.
//
// Per the P4-003 verify clause the suite proves, on both backends:
//   - token tampering and forgery attempts are rejected (400 invalid_receipt)
//     and only sha256(token) is ever stored (DFF-004, ADR-0016);
//   - REAL source and target domain edits after issuance invalidate the
//     receipt (409 receipt_stale), and an environment-only reorder — which
//     increments the application structure revision and nothing else
//     (DOM-011) — invalidates it too;
//   - operation binding is EXACT (P4-003 ruling, ADR-0053): cross-flow
//     consumption (a diff-preview receipt presented to a copy or
//     exact-replace apply, and vice versa) is 409 receipt_stale;
//   - replay attacks fail: a consumed receipt presented under a fresh key or
//     subject is 409 receipt_stale, and a completed same-key retry replays
//     without re-execution or re-consumption;
//   - stale-versus-completed-replay ordering (ADR-0011 section 3 step 4): the
//     completed-record lookup precedes every stale receipt/revision check, so
//     an own-commit retry replays the original result even after the receipt's
//     fixed 900-second validity passed — for the apply flow AND for the
//     preview flow's declared revision basis;
//   - preview issuance is API-008 idempotent (P4-003 fix round, finding 1): a
//     same-key retry replays the original status and bounded summary with
//     receiptRedacted:true and NEVER a reusable raw token, a same-key
//     different-payload retry is 409, and an expired key is 410 without
//     re-execution;
//   - the preview receipt binds ONE snapshot (P4-003 fix round, finding 2):
//     under a concurrent writer, every issued receipt's bound target content
//     revision equals the sum of its bound per-namespace revisions (the
//     single-writer invariant), and the repeatable-read snapshot mechanism is
//     proven directly;
//   - concurrent same-key retries are gated by the DURABLE record (P4-003 fix
//     round, finding 7): with INDEPENDENT service instances per caller, exactly
//     one execution consumes the receipt, callers observing the running record
//     WAIT on it with bounded durable-poll timers on the manual clock (R-B
//     wait-then-replay — never a 503) and replay the original status and
//     byte-identical summary once the leader commits;
//   - controllable-clock retention/expiry: the fixed 900-second validity is
//     never extended by the 400-day default record retention, cleanup is
//     exercised immediately-before / at / after the boundary (row survival
//     without cleanup invoked proves nothing), and at idempotency expiry the
//     key is 410 without re-execution, even after cleanup removed the record;
//   - authorization boundaries: preview issuance is fail-closed without
//     content.read on both sides (no receipt row and no idempotency record is
//     written), and a receipt's capability is scope-bound — presenting it
//     against another application or a changed namespace/locale scope is 409
//     receipt_stale (the target/source environment binding halves are proven
//     at unit level in internal/receipts, not by this suite);
//   - the R-O (SEC-004) admission controls on the preview and review routes
//     (fix round D3, ruling D-4): a saturated concurrency semaphore answers
//     503 overloaded with Retry-After, an exhausted per-subject rate bucket
//     answers 429 rate_limited with Retry-After, and a context canceled
//     mid-computation aborts the preview WITHOUT issuing a receipt;
//   - cursor route-family binding (fix round D3, ruling D-3): a receipt-bound
//     cursor presented to a receipt-less P4-002 route is 400, a receipt-less
//     P4-002 cursor presented to a review route is 400, and a receipt-bound
//     cursor with its matching X-I18N-Receipt on a review route is 200;
//   - exact-string limit hashing (fix round D3, ruling m3): ?limit=007 and
//     ?limit=7 produce different payload hashes, a same-key retry across
//     spellings is 409 idempotency_payload_mismatch, and a same-key same-
//     spelling retry replays;
//   - strict-decode schema fidelity (fix round D3, ruling D-2): an explicit
//     "namespaceSlug":"" is 400 validation_failed with zero idempotency and
//     receipt records written, while the absent-field control is 200; an
//     oversized preview body is 413 payload_too_large (ruling m2);
//   - the R-Q cost half (fix round D3, ruling m22): a stale declared revision
//     basis is a recorded 409 that never enters the phase-B content read —
//     proven behaviorally on both backends (the after-snapshot-read hook never
//     fires) and by driver-level statement counting on the SQLite leg (zero
//     translation_keys/translation_values statements).
//
// Eight registered preview_http_* cases drive the full authenticated HTTP
// stack — the reqscope Authenticator, the Enforcer gates, and the mounted
// translationapi handler with the R-O admission controls wired exactly as the
// production composition root wires them (cmd/server/api.go) — so wire-hash
// reproduction, strict-decode rejections, error mappings, replay envelopes,
// review-session receipt enforcement, namespace filtering and order=desc,
// cursor route-family binding, exact-string limit spelling, and the admission
// controls are proven at route level.
// The suite still claims no copy/exact-replace apply execution (P4-006/P4-007
// own those) and no permission revalidation inside an apply transaction beyond
// the receipt binding checks (the apply flows own those).
func DiffReceiptsSuite() Suite {
	return Suite{
		Name: "diff_receipts",
		Cases: []Case{
			{Name: "token_tampering_rejected", Requirements: []string{"DFF-004"}, Run: diffReceiptsTokenTamperingRejected},
			{Name: "forged_token_rejected", Requirements: []string{"DFF-004"}, Run: diffReceiptsForgedTokenRejected},
			{Name: "source_edit_after_issuance_invalidates", Requirements: []string{"DFF-004", "DOM-011"}, Run: diffReceiptsSourceEditInvalidates},
			{Name: "target_edit_after_issuance_invalidates", Requirements: []string{"DFF-004", "DOM-011"}, Run: diffReceiptsTargetEditInvalidates},
			{Name: "environment_only_reorder_invalidates", Requirements: []string{"DFF-004", "DOM-011"}, Run: diffReceiptsEnvironmentOnlyReorderInvalidates},
			{Name: "cross_flow_operation_binding_enforced", Requirements: []string{"DFF-004"}, Run: diffReceiptsCrossFlowOperationBindingEnforced},
			{Name: "replay_attack_consumed_receipt", Requirements: []string{"DFF-004", "API-008"}, Run: diffReceiptsReplayAttackConsumedReceipt},
			{Name: "copy_apply_body_hash_binding_enforced", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsCopyApplyBodyHashBindingEnforced},
			{Name: "stale_vs_completed_replay_ordering", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsStaleVsCompletedReplayOrdering},
			{Name: "concurrent_retries_single_flight", Requirements: []string{"API-008"}, Run: diffReceiptsConcurrentRetriesSingleFlight},
			{Name: "controllable_clock_retention_expiry", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsControllableClockRetentionExpiry},
			{Name: "authorization_boundary_enforced", Requirements: []string{"AUTH-003", "DFF-004"}, Run: diffReceiptsAuthorizationBoundaryEnforced},
			{Name: "receipt_scope_binding_enforced", Requirements: []string{"DFF-004", "DOM-011"}, Run: diffReceiptsScopeBindingEnforced},
			{Name: "preview_replay_redacts_receipt", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsPreviewReplayRedactsReceipt},
			{Name: "declared_revision_basis_ordering", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsDeclaredRevisionBasisOrdering},
			{Name: "torn_read_one_snapshot_binding", Requirements: []string{"DFF-004", "DOM-011"}, Run: diffReceiptsTornReadOneSnapshotBinding},
			{Name: "preview_http_wire_contract", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsPreviewHTTPWireContract},
			{Name: "preview_http_strict_decode_rejections", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsPreviewHTTPStrictDecodeRejections},
			{Name: "preview_http_replay_and_error_mappings", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsPreviewHTTPReplayAndErrorMappings},
			{Name: "preview_http_review_session_receipt_enforced", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsPreviewHTTPReviewSessionReceiptEnforced},
			{Name: "preview_http_namespace_filter_and_order_desc", Requirements: []string{"DFF-004"}, Run: diffReceiptsPreviewHTTPNamespaceFilterAndOrderDesc},
			{Name: "preview_http_admission_controls_enforced", Requirements: []string{"SEC-004", "API-008"}, Run: diffReceiptsPreviewHTTPAdmissionControlsEnforced},
			{Name: "preview_http_cursor_route_family_binding", Requirements: []string{"DFF-004", "API-008"}, Run: diffReceiptsPreviewHTTPCursorRouteFamilyBinding},
			{Name: "preview_http_limit_spelling_payload_hash", Requirements: []string{"API-008"}, Run: diffReceiptsPreviewHTTPLimitSpellingPayloadHash},
			{Name: "declared_revision_basis_skips_content_reads", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsDeclaredRevisionBasisSkipsContentReads},
		},
	}
}

// ---- primitive-level fixture ----

// diffReceiptsFixture bundles the P4-003 primitives over one leg database:
// the receipts service and the shared API-008 idempotency service sharing
// the leg's manual clock and deterministic ULID generator, over the current
// production migrations (0009 idempotency_records, 0017 receipt_records).
type diffReceiptsFixture struct {
	ctx      *Context
	receipts *receipts.Service
	idem     *idempotency.Service
}

// diffReceiptsDeterministicTokens returns a token generator producing the
// given fixed tokens in order (tests know the exact token values). The
// generator is mutex-guarded (coordinator ruling R-K(5), recorded in
// ADR-0053): concurrent issuances through one fixture cannot race the index.
func diffReceiptsDeterministicTokens(tokens ...string) func() (string, error) {
	var mu sync.Mutex
	index := 0
	return func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if index >= len(tokens) {
			return "", errors.New("deterministic token generator exhausted")
		}
		token := tokens[index]
		index++
		return token, nil
	}
}

// diffReceiptsToken builds a syntactically valid token with one repeated
// fill character (exactly 43 base64url chars after the r1_ prefix).
func diffReceiptsToken(fill string) string {
	return receipts.TokenPrefix + strings.Repeat(fill, 43)
}

func newDiffReceiptsFixture(t *testing.T, ctx *Context, tokens ...string) *diffReceiptsFixture {
	t.Helper()
	migrateProduction(t, ctx)
	generator := receipts.GenerateToken
	if len(tokens) > 0 {
		generator = diffReceiptsDeterministicTokens(tokens...)
	}
	receiptService, err := receipts.NewService(ctx.DB, ctx.Backend,
		receipts.WithServiceClock(ctx.Clock.Now),
		receipts.WithServiceTokenGenerator(generator))
	if err != nil {
		t.Fatalf("NewService(receipts): %v", err)
	}
	idemService, err := idempotency.NewService(ctx.DB, ctx.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(ctx.Clock.Now),
		idempotency.WithServiceSleep(ctx.Clock.Sleep))
	if err != nil {
		t.Fatalf("NewService(idempotency): %v", err)
	}
	return &diffReceiptsFixture{ctx: ctx, receipts: receiptService, idem: idemService}
}

// newDiffReceiptsIndependentServices builds a fully INDEPENDENT pair of
// services over the same leg database (P4-003 fix round, finding 7): its own
// idempotency.Service with its own process-local in-flight map and its own
// receipts.Service, so concurrent callers coordinate ONLY through the durable
// database records — never through a shared in-memory map.
func newDiffReceiptsIndependentServices(t *testing.T, ctx *Context) (*idempotency.Service, *receipts.Service) {
	t.Helper()
	idemService, err := idempotency.NewService(ctx.DB, ctx.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(ctx.Clock.Now),
		idempotency.WithServiceSleep(ctx.Clock.Sleep))
	if err != nil {
		t.Fatalf("NewService(idempotency): %v", err)
	}
	receiptService, err := receipts.NewService(ctx.DB, ctx.Backend,
		receipts.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService(receipts): %v", err)
	}
	return idemService, receiptService
}

// diffReceiptsCopyBinding builds the binding a copy preview issuance binds:
// the APPLY operation it authorizes (exact operation binding, P4-003 ruling /
// ADR-0053; ADR-0016 wording), source and target, scope, revisions, and the
// change-set hash.
func diffReceiptsCopyBinding() receipts.Binding {
	return receipts.Binding{
		Operation:                 receipts.OperationApplyPreviousCopy,
		ApplicationSlug:           "acme",
		TargetEnvironment:         "prod",
		SourceEnvironment:         "dev",
		ScopeNamespaces:           []string{"admin", "app"},
		ScopeLocales:              []string{"en", "de"},
		TargetContentRevision:     "42",
		SourceContentRevision:     "7",
		NamespaceContentRevisions: map[string]string{"admin": "3", "app": "42"},
		StructureRevision:         "5",
		ChangeSetHash:             "sha256:" + strings.Repeat("a", 64),
		ChangeCounts:              receipts.ChangeCounts{CreatedKeys: 1, CreatedValues: 2},
	}
}

// diffReceiptsCopyValidation builds the matching current-state validation
// for diffReceiptsCopyBinding. P4-003 fix round (ruling 3): it carries the
// TRUTHFUL change counts — consumption enforces the bound counts, so a
// validation without them is a deterministic 409 receipt_stale.
func diffReceiptsCopyValidation() receipts.Validation {
	return receipts.Validation{
		Operation:                 receipts.OperationApplyPreviousCopy,
		ApplicationSlug:           "acme",
		TargetEnvironment:         "prod",
		SourceEnvironment:         "dev",
		ScopeNamespaces:           []string{"admin", "app"},
		ScopeLocales:              []string{"en", "de"},
		TargetContentRevision:     "42",
		SourceContentRevision:     "7",
		NamespaceContentRevisions: map[string]string{"admin": "3", "app": "42"},
		StructureRevision:         "5",
		ChangeSetHash:             "sha256:" + strings.Repeat("a", 64),
		ChangeCounts:              receipts.ChangeCounts{CreatedKeys: 1, CreatedValues: 2},
	}
}

// diffReceiptsCopyApplyBody builds the canonical copy-apply request body
// representation for the API-008 envelope (coordinator ruling R-M, recorded
// in ADR-0053): copy-apply carries a canonical request body
// (copy-apply-v1.schema.json — schemaVersion/kind/sourceContentRevision/
// targetContentRevision/structureRevision/changeSetHash), so it MUST be
// hashed as a body-bearing flow with the receipt included, never as a
// no-body flow (HashNoBodyEnvelopeWithReceipt rejects apply operations).
// The body values are the ones diffReceiptsCopyBinding binds.
func diffReceiptsCopyApplyBody(t *testing.T) idempotency.Body {
	t.Helper()
	raw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":         1,
		"kind":                  "copy-apply",
		"sourceContentRevision": "7",
		"targetContentRevision": "42",
		"structureRevision":     "5",
		"changeSetHash":         "sha256:" + strings.Repeat("a", 64),
	})
	if err != nil {
		t.Fatalf("marshal copy-apply body: %v", err)
	}
	payloadSHA256, err := idempotency.HashCanonicalJSONBody(raw)
	if err != nil {
		t.Fatalf("HashCanonicalJSONBody: %v", err)
	}
	return idempotency.Body{
		MediaType:     idempotency.MediaTypeCanonicalJSON,
		SchemaVersion: 1,
		PayloadSHA256: payloadSHA256,
	}
}

// diffReceiptsApplyRequest builds the API-008 request for one copy apply
// presenting one receipt token. Per ADR-0011 section 2 the exact receipt
// token is hashed into the canonical envelope under "receipt", so changing
// receipts changes the payload hash. The route template is the REGISTERED
// copy-previous:apply (not the unregistered copy:apply), and the body-bearing
// receipt-aware constructor (HashBodyEnvelopeWithReceipt) hashes the
// canonical copy-apply body WITH the token into the envelope (R-M) — an
// apply flow fails closed without its receipt (R-S).
func diffReceiptsApplyRequest(t *testing.T, subject, key, token string) idempotency.Request {
	t.Helper()
	scope := idemScope(subject, receipts.OperationApplyPreviousCopy, "application:acme")
	hash, err := idempotency.HashBodyEnvelopeWithReceipt(
		scope.Operation,
		scope.ApplicationScope,
		"POST",
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply",
		map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"},
		map[string][]string{},
		diffReceiptsCopyApplyBody(t),
		token,
	)
	if err != nil {
		t.Fatalf("HashBodyEnvelopeWithReceipt: %v", err)
	}
	request, err := idempotency.NewRequest(scope, key, hash)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	return request
}

// requireReceiptError asserts err is a *receipts.Error with the wanted
// status and code.
func requireReceiptError(t *testing.T, err error, wantStatus int, wantCode, context string) {
	t.Helper()
	var receiptErr *receipts.Error
	if !errors.As(err, &receiptErr) {
		t.Fatalf("%s: error = %v (%T), want *receipts.Error %d %s", context, err, err, wantStatus, wantCode)
	}
	if receiptErr.Status != wantStatus || receiptErr.Code != wantCode {
		t.Fatalf("%s: error = %d %s, want %d %s", context, receiptErr.Status, receiptErr.Code, wantStatus, wantCode)
	}
}

// diffReceiptsSeedRevisionCounter creates the fixture table standing in for
// the target environment's content revision — the domain state a copy apply
// revalidates and advances.
func diffReceiptsSeedRevisionCounter(t *testing.T, ctx *Context) {
	t.Helper()
	bg := context.Background()
	if _, err := ctx.DB.ExecContext(bg, "CREATE TABLE diff_receipts_target_revision (id INTEGER PRIMARY KEY, revision TEXT NOT NULL)"); err != nil {
		t.Fatalf("create fixture table: %v", err)
	}
	if _, err := ctx.DB.ExecContext(bg, "INSERT INTO diff_receipts_target_revision (id, revision) VALUES (1, '42')"); err != nil {
		t.Fatalf("seed fixture revision: %v", err)
	}
}

// diffReceiptsMakeApplyHandler builds the simulated first-time copy-apply
// handler: it revalidates the receipt INSIDE the apply transaction against
// the CURRENT fixture revision (so a re-execution after the own commit would
// look stale), advances the revision on success (the own commit), and maps a
// known receipt rejection to a recorded failure outcome (ADR-0011 section
// 4). The execution counter proves how often the handler actually ran. The
// receipts service is parameterized so concurrent callers can use fully
// independent instances (finding 7).
func diffReceiptsMakeApplyHandler(receiptService *receipts.Service, token string, executions *int64) idempotency.TxHandler {
	return func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		if executions != nil {
			atomic.AddInt64(executions, 1)
		}
		var currentRevision string
		if err := tx.QueryRowContext(txCtx, "SELECT revision FROM diff_receipts_target_revision WHERE id = 1").Scan(&currentRevision); err != nil {
			return idempotency.Outcome{}, err
		}
		current := diffReceiptsCopyValidation()
		current.TargetContentRevision = currentRevision
		if _, err := receiptService.Validate(txCtx, tx, token, current); err != nil {
			var receiptErr *receipts.Error
			if errors.As(err, &receiptErr) {
				// Known domain rejection before any domain write: record the
				// failure outcome so a retry replays it (ADR-0011 section 4).
				return idempotency.Outcome{
					Status:  receiptErr.Status,
					Summary: []byte(`{"resourceId":"acme/prod","resourceType":"environment","state":"rejected"}`),
					Failure: &idempotency.Failure{Code: receiptErr.Code},
				}, nil
			}
			return idempotency.Outcome{}, err
		}
		// The own commit: the apply advances the target content revision in
		// the same transaction as the receipt consumption and the completed
		// idempotency record.
		if _, err := tx.ExecContext(txCtx, "UPDATE diff_receipts_target_revision SET revision = '43' WHERE id = 1"); err != nil {
			return idempotency.Outcome{}, err
		}
		return idempotency.Outcome{
			Status:  200,
			Summary: []byte(`{"resourceId":"acme/prod","resourceType":"environment","revisionVector":{"contentRevision":"43"},"state":"replaced"}`),
		}, nil
	}
}

// ---- cases: tampering and forgery (security) ----

// diffReceiptsTokenTamperingRejected proves every single-character tamper of
// a valid issued token is rejected (400 invalid_receipt) while the original
// still validates, and that only sha256(token) is stored — the raw token
// appears in no column of its receipt_records row (DFF-004, ADR-0016). The
// read-only Check path is used throughout: these assertions must not consume
// the receipt (P4-003 fix-round ruling 5).
func diffReceiptsTokenTamperingRejected(t *testing.T, ctx *Context) {
	token := diffReceiptsToken("T")
	fixture := newDiffReceiptsFixture(t, ctx, token)
	bg := context.Background()

	if _, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue: %v", err)
	}
	// The original validates against matching current state (read-only).
	if _, err := fixture.receipts.Check(bg, token, diffReceiptsCopyValidation()); err != nil {
		t.Fatalf("Check(original): %v", err)
	}

	// Every tamper class: flipped character at the start, middle, and end;
	// swapped prefix; truncated; extended; invalid alphabet character.
	tampers := map[string]string{
		"flipped first char":  "r1_" + "U" + token[4:],
		"flipped middle char": token[:20] + "U" + token[21:],
		"flipped last char":   token[:len(token)-1] + "U",
		"swapped prefix":      "r2_" + token[3:],
		"truncated":           token[:len(token)-1],
		"extended":            token + "A",
		"invalid character":   token[:len(token)-1] + "!",
		"empty":               "",
		"prefix only":         receipts.TokenPrefix,
	}
	for name, tampered := range tampers {
		if tampered == token {
			t.Fatalf("tamper %q produced the original token", name)
		}
		_, err := fixture.receipts.Check(bg, tampered, diffReceiptsCopyValidation())
		requireReceiptError(t, err, 400, "invalid_receipt", "tamper "+name)
	}

	// Only the SHA-256 hash is stored: no text column of the row contains
	// the raw token.
	rows, err := ctx.DB.QueryContext(bg, ctx.Rebind("SELECT * FROM receipt_records WHERE token_hash = ?"), receipts.HashToken(token))
	if err != nil {
		t.Fatalf("read receipt row: %v", err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatalf("row columns: %v", err)
	}
	if !rows.Next() {
		t.Fatal("receipt row not found by token hash")
	}
	values := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	if err := rows.Scan(pointers...); err != nil {
		t.Fatalf("scan receipt row: %v", err)
	}
	for i, column := range columns {
		if text, ok := values[i].(string); ok && strings.Contains(text, token) {
			t.Errorf("column %q contains the raw token; only sha256(token) may be stored", column)
		}
	}
}

// diffReceiptsForgedTokenRejected proves forgery attempts fail closed:
// syntactically valid tokens that were never issued (arbitrary 43-char
// base64url bodies) are 400 invalid_receipt, and the registry answers
// without executing — no record lookup by raw token is possible because only
// hashes are stored (DFF-004, ADR-0016).
func diffReceiptsForgedTokenRejected(t *testing.T, ctx *Context) {
	issued := diffReceiptsToken("F")
	fixture := newDiffReceiptsFixture(t, ctx, issued)
	bg := context.Background()
	if _, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue: %v", err)
	}

	// Valid-format forgeries: never issued, so unknown to the registry.
	forgeries := []string{
		diffReceiptsToken("G"),
		diffReceiptsToken("0"),
		diffReceiptsToken("_"),
		diffReceiptsToken("-"),
		"r1_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"r1_zzzzzzzzzzzzzzzzzzzzzzzyzzzzzzzzzzzzzzzzzzz",
	}
	for _, forged := range forgeries {
		if forged == issued {
			continue
		}
		_, err := fixture.receipts.Check(bg, forged, diffReceiptsCopyValidation())
		requireReceiptError(t, err, 400, "invalid_receipt", "forged token "+forged)
		// Lookup likewise answers unknown without yielding anything.
		record, err := fixture.receipts.Lookup(bg, forged)
		if err != nil {
			t.Fatalf("Lookup(forged): %v", err)
		}
		if record != nil {
			t.Errorf("forged token %q resolved to a record", forged)
		}
	}
}

// ---- service-level fixture (real P2 stack + receipts wired) ----

// diffReceiptsServiceFixture bundles the real P2 stack (through
// newCRUDFixture) with a second translations.Service that has the P4-003
// receipts primitive wired in, over the same leg database.
type diffReceiptsServiceFixture struct {
	crud     *crudFixture
	service  *translations.Service
	receipts *receipts.Service
}

func newDiffReceiptsServiceFixture(t *testing.T, ctx *Context) *diffReceiptsServiceFixture {
	t.Helper()
	crud := newCRUDFixture(t, ctx) // applies the production migrations
	receiptService, err := receipts.NewService(ctx.DB, ctx.Backend,
		receipts.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService(receipts): %v", err)
	}
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(crud.newID),
	}
	service, err := translations.NewService(translations.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Applications: crud.applications,
		Languages:    crud.languages,
		Namespaces:   crud.namespaces,
		Environments: crud.environments,
		Engine:       crud.engine,
		Idempotency:  crud.idem,
		Receipts:     receiptService,
		Audit:        crud.audit,
	})
	if err != nil {
		t.Fatalf("NewService(translations): %v", err)
	}
	return &diffReceiptsServiceFixture{crud: crud, service: service, receipts: receiptService}
}

// newDiffReceiptsServiceFixtureWithHook builds the service-level fixture with
// the PreviewAfterSnapshotReadHook wired (coordinator ruling R-K(2),
// recorded in ADR-0053): the hook fires after the preview snapshot read
// transaction commits and before the diff computation, so a test can commit a
// concurrent write inside that window deterministically (barrier-synchronized,
// no wall-clock pacing).
func newDiffReceiptsServiceFixtureWithHook(t *testing.T, ctx *Context, hook func(context.Context)) *diffReceiptsServiceFixture {
	t.Helper()
	fixture := newDiffReceiptsServiceFixture(t, ctx)
	hookService, err := translations.NewService(translations.Config{
		DB:                           ctx.DB,
		Rebind:                       ctx.Backend,
		StoreOptions:                 []domain.StoreOption{domain.WithClock(ctx.Clock.Now), domain.WithIDGenerator(fixture.crud.newID)},
		Applications:                 fixture.crud.applications,
		Languages:                    fixture.crud.languages,
		Namespaces:                   fixture.crud.namespaces,
		Environments:                 fixture.crud.environments,
		Engine:                       fixture.crud.engine,
		Idempotency:                  fixture.crud.idem,
		Receipts:                     fixture.receipts,
		Audit:                        fixture.crud.audit,
		PreviewAfterSnapshotReadHook: hook,
	})
	if err != nil {
		t.Fatalf("NewService(translations with hook): %v", err)
	}
	fixture.service = hookService
	return fixture
}

// diffReceiptsSeedPair seeds one ordered dev→prod pair through the P2-006
// store. Every seed write touches the single "app" namespace, which the
// one-snapshot invariant case relies on.
func diffReceiptsSeedPair(t *testing.T, fixture *diffReceiptsServiceFixture, applicationID string) {
	t.Helper()
	bg := context.Background()
	seed := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := fixture.crud.translations.PutValue(bg, applicationID, env, ns, key, locale, value); err != nil {
			t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}
	seed("dev", "app", "created", "en", "new")
	seed("dev", "app", "shared", "en", "source")
	seed("prod", "app", "shared", "en", "target")
	seed("prod", "app", "deleted", "en", "old")
}

// diffReceiptsPreview issues one preview through the real service with a
// fresh deterministic idempotency key.
func diffReceiptsPreview(t *testing.T, ctx *Context, fixture *diffReceiptsServiceFixture, actor translations.Actor, applicationSlug string) translations.PreviewDiffResult {
	t.Helper()
	result, err := fixture.service.PreviewDiff(context.Background(), actor, translations.PreviewDiffCommand{
		ApplicationSlug:       applicationSlug,
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
		IdempotencyKey:        ctx.NextULID().String(),
	})
	if err != nil {
		t.Fatalf("PreviewDiff: %v", err)
	}
	return result
}

// diffReceiptsCurrentValidation builds the receipts.Validation a
// first-time consumption presents, derived from one fresh service diff read
// plus INDEPENDENT per-namespace revision reads on the pool — the same
// current state an apply would revalidate inside its transaction, derived
// from stored state rather than the in-memory issuance result (finding 7).
// P4-003 fix round (ruling 3): it carries the truthful change counts
// recomputed from the same fresh diff.
func diffReceiptsCurrentValidation(t *testing.T, ctx *Context, fixture *diffReceiptsServiceFixture, applicationID string, diff translations.EnvironmentDiff, operation string) receipts.Validation {
	t.Helper()
	bg := context.Background()
	namespaceRevisions := make(map[string]string, len(diff.Namespaces))
	for _, namespace := range diff.Namespaces {
		revision, err := domain.NamespaceContentRevisionOn(bg, ctx.DB, ctx.Backend, applicationID, diff.TargetEnvironment, namespace)
		if err != nil {
			t.Fatalf("NamespaceContentRevisionOn(%s): %v", namespace, err)
		}
		namespaceRevisions[namespace] = strconv.FormatInt(revision, 10)
	}
	validation := receipts.Validation{
		Operation:                 operation,
		ApplicationSlug:           diff.Application,
		TargetEnvironment:         diff.TargetEnvironment,
		ScopeNamespaces:           append([]string(nil), diff.Namespaces...),
		ScopeLocales:              append([]string(nil), diff.Locales...),
		TargetContentRevision:     diff.TargetVector.ContentRevision,
		NamespaceContentRevisions: namespaceRevisions,
		StructureRevision:         diff.TargetVector.StructureRevision,
		ChangeSetHash:             diff.ChangeSetHash,
		ChangeCounts: receipts.ChangeCounts{
			CreatedKeys:    diff.Result.CreatedKeys,
			ModifiedKeys:   diff.Result.ModifiedKeys,
			DeletedKeys:    diff.Result.DeletedKeys,
			CreatedValues:  diff.Result.CreatedValues,
			ModifiedValues: diff.Result.ModifiedValues,
			DeletedValues:  diff.Result.DeletedValues,
			MissingValues:  diff.Result.MissingValues,
		},
	}
	if operation != receipts.OperationApplyExactReplace {
		validation.SourceEnvironment = diff.SourceEnvironment
		validation.SourceContentRevision = diff.SourceVector.ContentRevision
	}
	return validation
}

// ---- cases: binding invalidation by REAL domain edits (conformance) ----

// diffReceiptsSourceEditInvalidates proves a REAL source-environment domain
// edit after issuance (a PutValue through the real store, changing database
// state — not a mutated caller-supplied struct) invalidates the receipt with
// 409 receipt_stale (DFF-004, DOM-011; P4-003 fix round, finding 7).
func diffReceiptsSourceEditInvalidates(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsServiceFixture(t, ctx)
	bg := context.Background()
	application := fixture.crud.createApplication(t, "acme")
	fixture.crud.buildStructure(t, application.ID)
	user := fixture.crud.createUser(t, "reviewer@example.com")
	fixture.crud.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)
	diffReceiptsSeedPair(t, fixture, application.ID)

	preview := diffReceiptsPreview(t, ctx, fixture, actor, application.Slug)
	token := preview.Receipt.Token
	before := preview.Diff

	// The REAL edit: a PutValue on the source environment through the real
	// domain store.
	if _, err := fixture.crud.translations.PutValue(bg, application.ID, "dev", "app", "shared", "en", "edited-source"); err != nil {
		t.Fatalf("edit source: %v", err)
	}
	after, err := fixture.service.DiffEnvironments(bg, actor, translations.DiffCommand{
		ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("DiffEnvironments(after edit): %v", err)
	}
	// Prove the edit really changed stored state: the source content
	// revision advanced.
	if after.SourceVector.ContentRevision == before.SourceVector.ContentRevision {
		t.Fatal("source edit did not advance the source content revision")
	}

	// The issued receipt is stale against the recomputed current state,
	// derived from independent stored reads.
	current := diffReceiptsCurrentValidation(t, ctx, fixture, application.ID, after, receipts.OperationPreviewDiff)
	_, err = fixture.service.CheckPreviewReceipt(bg, token, current)
	requireServiceError(t, err, 409, "receipt_stale", "receipt after real source edit")
}

// diffReceiptsTargetEditInvalidates proves REAL target-environment domain
// edits after issuance invalidate the receipt with 409 receipt_stale
// (DFF-004, DOM-011; P4-003 fix round, finding 7): a target content edit and
// a per-namespace revision edit (a write in one namespace advances that
// namespace's bound revision).
func diffReceiptsTargetEditInvalidates(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsServiceFixture(t, ctx)
	bg := context.Background()
	application := fixture.crud.createApplication(t, "acme")
	fixture.crud.buildStructure(t, application.ID)
	user := fixture.crud.createUser(t, "reviewer@example.com")
	fixture.crud.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)
	diffReceiptsSeedPair(t, fixture, application.ID)

	preview := diffReceiptsPreview(t, ctx, fixture, actor, application.Slug)
	token := preview.Receipt.Token
	before := preview.Diff

	// REAL edit 1: a new value in the target environment's "app" namespace.
	if _, err := fixture.crud.translations.PutValue(bg, application.ID, "prod", "app", "brand-new", "en", "new-value"); err != nil {
		t.Fatalf("edit target: %v", err)
	}
	after, err := fixture.service.DiffEnvironments(bg, actor, translations.DiffCommand{
		ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("DiffEnvironments(after edit): %v", err)
	}
	if after.TargetVector.ContentRevision == before.TargetVector.ContentRevision {
		t.Fatal("target edit did not advance the target content revision")
	}
	current := diffReceiptsCurrentValidation(t, ctx, fixture, application.ID, after, receipts.OperationPreviewDiff)
	_, err = fixture.service.CheckPreviewReceipt(bg, token, current)
	requireServiceError(t, err, 409, "receipt_stale", "receipt after real target content edit")

	// REAL edit 2: a write in the OTHER namespace advances that namespace's
	// bound content revision (the per-namespace binding).
	if _, err := fixture.crud.translations.PutValue(bg, application.ID, "prod", "admin", "panel", "en", "admin-value"); err != nil {
		t.Fatalf("edit target namespace: %v", err)
	}
	after2, err := fixture.service.DiffEnvironments(bg, actor, translations.DiffCommand{
		ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("DiffEnvironments(after namespace edit): %v", err)
	}
	if after2.TargetVector.ContentRevision == after.TargetVector.ContentRevision {
		t.Fatal("namespace edit did not advance the target content revision")
	}
	current2 := diffReceiptsCurrentValidation(t, ctx, fixture, application.ID, after2, receipts.OperationPreviewDiff)
	if current2.NamespaceContentRevisions["admin"] == current.NamespaceContentRevisions["admin"] {
		t.Fatal("namespace edit did not advance the admin namespace content revision")
	}
	_, err = fixture.service.CheckPreviewReceipt(bg, token, current2)
	requireServiceError(t, err, 409, "receipt_stale", "receipt after real namespace revision edit")
}

// diffReceiptsScopeBindingEnforced proves the receipt capability is
// scope-bound (the authorization boundary of receipt validation): presenting
// it against another application, another scope namespace set, or another
// locale list is 409 receipt_stale — a receipt issued for one application
// never authorizes another (DFF-004, DOM-011). The read-only Check path is
// used: these assertions must not consume the receipt.
func diffReceiptsScopeBindingEnforced(t *testing.T, ctx *Context) {
	token := diffReceiptsToken("C")
	fixture := newDiffReceiptsFixture(t, ctx, token)
	bg := context.Background()
	if _, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue: %v", err)
	}

	cases := map[string]func(*receipts.Validation){
		"foreign application": func(v *receipts.Validation) { v.ApplicationSlug = "other" },
		"scope namespaces changed": func(v *receipts.Validation) {
			v.ScopeNamespaces = []string{"app"}
		},
		"scope locales changed": func(v *receipts.Validation) { v.ScopeLocales = []string{"en"} },
	}
	for name, mutate := range cases {
		current := diffReceiptsCopyValidation()
		mutate(&current)
		_, err := fixture.receipts.Check(bg, token, current)
		requireReceiptError(t, err, 409, "receipt_stale", name)
	}

	// Cross-application isolation in the other direction: a receipt issued
	// for application "other" does not validate against "acme" state either.
	otherToken := diffReceiptsToken("O")
	otherFixture := newDiffReceiptsFixture(t, ctx, otherToken)
	otherBinding := diffReceiptsCopyBinding()
	otherBinding.ApplicationSlug = "other"
	if _, err := otherFixture.receipts.Issue(bg, otherBinding); err != nil {
		t.Fatalf("Issue(other): %v", err)
	}
	_, err := otherFixture.receipts.Check(bg, otherToken, diffReceiptsCopyValidation())
	requireReceiptError(t, err, 409, "receipt_stale", "foreign receipt against acme state")
}

// ---- cases: exact operation binding (security) ----

// diffReceiptsCrossFlowOperationBindingEnforced proves the P4-003 ruling at
// suite level (ADR-0053): operation binding is EXACT — a receipt authorizes
// only the precise operation it was issued for, and every cross-flow
// presentation is 409 receipt_stale (DFF-004, ADR-0016). The read-only Check
// path is used throughout (ruling 5: read-only assertions never consume).
func diffReceiptsCrossFlowOperationBindingEnforced(t *testing.T, ctx *Context) {
	bg := context.Background()

	// A diff-review receipt must never authorize a copy or exact-replace
	// apply, nor a preview request operation.
	diffToken := diffReceiptsToken("D")
	diffFixture := newDiffReceiptsFixture(t, ctx, diffToken)
	diffBinding := diffReceiptsCopyBinding()
	diffBinding.Operation = receipts.OperationPreviewDiff
	if _, err := diffFixture.receipts.Issue(bg, diffBinding); err != nil {
		t.Fatalf("Issue(diff): %v", err)
	}
	diffCurrent := diffReceiptsCopyValidation()
	diffCurrent.Operation = receipts.OperationPreviewDiff
	if _, err := diffFixture.receipts.Check(bg, diffToken, diffCurrent); err != nil {
		t.Fatalf("Check(diff matching): %v", err)
	}
	for _, cross := range []string{receipts.OperationApplyPreviousCopy, receipts.OperationApplyExactReplace, receipts.OperationPreviewPreviousCopy, receipts.OperationPreviewExactReplace} {
		current := diffCurrent
		current.Operation = cross
		_, err := diffFixture.receipts.Check(bg, diffToken, current)
		requireReceiptError(t, err, 409, "receipt_stale", "diff receipt presented to "+cross)
	}

	// A copy receipt must never authorize a diff review or an exact-replace
	// apply.
	copyToken := diffReceiptsToken("P")
	copyFixture := newDiffReceiptsFixture(t, ctx, copyToken)
	if _, err := copyFixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue(copy): %v", err)
	}
	for _, cross := range []string{receipts.OperationPreviewDiff, receipts.OperationApplyExactReplace} {
		current := diffReceiptsCopyValidation()
		current.Operation = cross
		_, err := copyFixture.receipts.Check(bg, copyToken, current)
		requireReceiptError(t, err, 409, "receipt_stale", "copy receipt presented to "+cross)
	}

	// An exact-replace receipt (no source, desired-payload hash bound) must
	// never authorize a copy apply or a diff review; its matching operation
	// validates.
	exactToken := diffReceiptsToken("X")
	exactFixture := newDiffReceiptsFixture(t, ctx, exactToken)
	exactBinding := diffReceiptsCopyBinding()
	exactBinding.Operation = receipts.OperationApplyExactReplace
	exactBinding.SourceEnvironment = ""
	exactBinding.SourceContentRevision = ""
	exactBinding.DesiredPayloadHash = "sha256:" + strings.Repeat("d", 64)
	if _, err := exactFixture.receipts.Issue(bg, exactBinding); err != nil {
		t.Fatalf("Issue(exact): %v", err)
	}
	exactCurrent := diffReceiptsCopyValidation()
	exactCurrent.Operation = receipts.OperationApplyExactReplace
	exactCurrent.SourceEnvironment = ""
	exactCurrent.SourceContentRevision = ""
	exactCurrent.DesiredPayloadHash = "sha256:" + strings.Repeat("d", 64)
	if _, err := exactFixture.receipts.Check(bg, exactToken, exactCurrent); err != nil {
		t.Fatalf("Check(exact matching): %v", err)
	}
	for _, cross := range []string{receipts.OperationApplyPreviousCopy, receipts.OperationPreviewDiff} {
		current := exactCurrent
		current.Operation = cross
		_, err := exactFixture.receipts.Check(bg, exactToken, current)
		requireReceiptError(t, err, 409, "receipt_stale", "exact-replace receipt presented to "+cross)
	}
	// A changed desired-payload hash is a hash mismatch (ruling 2:
	// receipt_hash_mismatch, split from receipt_stale).
	mismatched := exactCurrent
	mismatched.DesiredPayloadHash = "sha256:" + strings.Repeat("e", 64)
	_, err := exactFixture.receipts.Check(bg, exactToken, mismatched)
	requireReceiptError(t, err, 409, "receipt_hash_mismatch", "exact-replace desired-payload hash mismatch")
	if !errors.Is(err, receipts.ErrHashMismatch) {
		t.Errorf("hash mismatch error = %v, want ErrHashMismatch", err)
	}
}

// ---- cases: replay attacks (security) ----

// diffReceiptsReplayAttackConsumedReceipt proves replay attacks fail: a
// receipt consumed by a completed first-time apply is 409 receipt_stale when
// presented again under a FRESH key (and a fresh subject) — while the
// completed same-key retry replays the original result without re-execution
// or re-consumption (DFF-004, API-008, ADR-0011 section 3 step 4).
func diffReceiptsReplayAttackConsumedReceipt(t *testing.T, ctx *Context) {
	token := diffReceiptsToken("R")
	fixture := newDiffReceiptsFixture(t, ctx, token)
	bg := context.Background()
	diffReceiptsSeedRevisionCounter(t, ctx)
	if _, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue: %v", err)
	}

	key := ctx.NextULID().String()
	request := diffReceiptsApplyRequest(t, "user:u1", key, token)
	var executions int64
	handler := diffReceiptsMakeApplyHandler(fixture.receipts, token, &executions)
	first, err := fixture.idem.DoTx(bg, request, handler)
	if err != nil {
		t.Fatalf("first DoTx: %v", err)
	}
	if first.Status != 200 || first.Replayed {
		t.Fatalf("first = %+v, want first-execution 200", first)
	}
	consumedRecord, err := fixture.receipts.Lookup(bg, token)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if consumedRecord == nil || consumedRecord.ConsumedAt == nil {
		t.Fatalf("receipt not consumed after the apply: %+v", consumedRecord)
	}
	consumedAt := *consumedRecord.ConsumedAt

	// Replay under a fresh key: first-time execution, receipt already
	// consumed → 409 receipt_stale, recorded as the known failure outcome.
	freshKey := ctx.NextULID().String()
	freshRequest := diffReceiptsApplyRequest(t, "user:u1", freshKey, token)
	fresh, err := fixture.idem.DoTx(bg, freshRequest, handler)
	if err != nil {
		t.Fatalf("fresh-key DoTx: %v", err)
	}
	if fresh.Status != 409 || fresh.Record.FailureCode != "receipt_stale" {
		t.Errorf("fresh-key replay = %+v, want recorded 409 receipt_stale", fresh)
	}

	// Replay under a fresh key AND a fresh subject: the receipt capability
	// was already consumed; subject scope does not resurrect it.
	otherSubjectKey := ctx.NextULID().String()
	otherSubjectRequest := diffReceiptsApplyRequest(t, "user:u2", otherSubjectKey, token)
	otherSubject, err := fixture.idem.DoTx(bg, otherSubjectRequest, handler)
	if err != nil {
		t.Fatalf("other-subject DoTx: %v", err)
	}
	if otherSubject.Status != 409 || otherSubject.Record.FailureCode != "receipt_stale" {
		t.Errorf("other-subject replay = %+v, want recorded 409 receipt_stale", otherSubject)
	}

	// The completed same-key retry replays the original 200 without
	// re-execution and without re-consumption (consumed_at unchanged).
	retry, err := fixture.idem.DoTx(bg, request, handler)
	if err != nil {
		t.Fatalf("retry DoTx: %v", err)
	}
	if !retry.Replayed || retry.Status != 200 {
		t.Errorf("retry = %+v, want replayed 200", retry)
	}
	if executions != 3 {
		t.Errorf("executions = %d, want 3 (first apply + two fresh-key rejections; the same-key retry must not execute)", executions)
	}
	afterRecord, err := fixture.receipts.Lookup(bg, token)
	if err != nil {
		t.Fatalf("Lookup(after): %v", err)
	}
	if afterRecord == nil || afterRecord.ConsumedAt == nil || !afterRecord.ConsumedAt.Equal(consumedAt) {
		t.Errorf("consumed_at changed across replays: %v vs %v", afterRecord.ConsumedAt, consumedAt)
	}
}

// diffReceiptsCopyApplyBodyHashBindingEnforced proves the R-M/R-S envelope
// rules at suite level (coordinator rulings R-M and R-S, recorded in
// ADR-0053): a copy apply carries a canonical request body
// (copy-apply-v1.schema.json) and MUST be hashed as a body-bearing flow with
// the receipt included — never as a no-body flow. The regression: the same
// receipt with a CHANGED body must produce a DIFFERENT payload hash, so a
// same-key retry presenting the changed body is 409
// idempotency_payload_mismatch instead of collapsing into the original
// hash and silently replaying (the no-body collapse the ruling forbids).
// It also pins the constructor gates: the no-body receipt-aware constructor
// rejects apply operations, and the body-bearing constructor fails closed on
// an empty receipt for apply operations.
func diffReceiptsCopyApplyBodyHashBindingEnforced(t *testing.T, ctx *Context) {
	bg := context.Background()
	token := diffReceiptsToken("B")
	fixture := newDiffReceiptsFixture(t, ctx, token)
	diffReceiptsSeedRevisionCounter(t, ctx)
	if _, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue: %v", err)
	}

	// The constructor gates (R-M/R-S).
	scope := idemScope("user:u1", receipts.OperationApplyPreviousCopy, "application:acme")
	if _, err := idempotency.HashNoBodyEnvelopeWithReceipt(
		scope.Operation, scope.ApplicationScope, "POST",
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply",
		map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"},
		map[string][]string{}, token,
	); !errors.Is(err, idempotency.ErrInvalidRequest) {
		t.Errorf("HashNoBodyEnvelopeWithReceipt(applyPreviousCopy) error = %v, want ErrInvalidRequest (apply flows carry a canonical body)", err)
	}
	if _, err := idempotency.HashBodyEnvelopeWithReceipt(
		scope.Operation, scope.ApplicationScope, "POST",
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply",
		map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"},
		map[string][]string{}, diffReceiptsCopyApplyBody(t), "",
	); !errors.Is(err, idempotency.ErrInvalidRequest) {
		t.Errorf("HashBodyEnvelopeWithReceipt(apply, empty receipt) error = %v, want ErrInvalidRequest (apply fails closed without its receipt, R-S)", err)
	}

	// The same receipt with a changed body must hash DIFFERENTLY.
	key := ctx.NextULID().String()
	requestA := diffReceiptsApplyRequest(t, "user:u1", key, token)
	changedBody := diffReceiptsCopyApplyBody(t)
	changedRaw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":         1,
		"kind":                  "copy-apply",
		"sourceContentRevision": "7",
		"targetContentRevision": "43", // changed body: a different bound revision
		"structureRevision":     "5",
		"changeSetHash":         "sha256:" + strings.Repeat("a", 64),
	})
	if err != nil {
		t.Fatalf("marshal changed copy-apply body: %v", err)
	}
	changedSHA, err := idempotency.HashCanonicalJSONBody(changedRaw)
	if err != nil {
		t.Fatalf("HashCanonicalJSONBody(changed): %v", err)
	}
	changedBody.PayloadSHA256 = changedSHA
	changedHash, err := idempotency.HashBodyEnvelopeWithReceipt(
		scope.Operation, scope.ApplicationScope, "POST",
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply",
		map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"},
		map[string][]string{}, changedBody, token,
	)
	if err != nil {
		t.Fatalf("HashBodyEnvelopeWithReceipt(changed body): %v", err)
	}
	if changedHash == requestA.PayloadHash {
		t.Fatalf("COLLISION: the same receipt with a changed body produced the identical payload hash %s — distinct bodies must never collapse", changedHash)
	}
	changedRequest, err := idempotency.NewRequest(scope, key, changedHash)
	if err != nil {
		t.Fatalf("NewRequest(changed): %v", err)
	}

	// The first execution with body A succeeds…
	var executions int64
	handler := diffReceiptsMakeApplyHandler(fixture.receipts, token, &executions)
	first, err := fixture.idem.DoTx(bg, requestA, handler)
	if err != nil {
		t.Fatalf("first DoTx: %v", err)
	}
	if first.Status != 200 || first.Replayed {
		t.Fatalf("first = %+v, want first-execution 200", first)
	}

	// …and the same key presenting the changed body is 409
	// idempotency_payload_mismatch — never a silent replay, never a
	// re-execution.
	_, err = fixture.idem.DoTx(bg, changedRequest, handler)
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "idempotency_payload_mismatch" {
		t.Fatalf("changed-body same-key error = %v, want 409 idempotency_payload_mismatch", err)
	}
	if executions != 1 {
		t.Errorf("executions = %d, want exactly 1 (the changed-body retry must not re-execute)", executions)
	}
}

// ---- cases: API-008 ordering, concurrency, retention (conformance) ----

// diffReceiptsStaleVsCompletedReplayOrdering proves the ADR-0011 section 3
// step 4 ordering for receipt flows: the completed-record lookup happens
// BEFORE stale receipt/revision checks, so an own-commit retry replays the
// original result even after the receipt's fixed 900-second validity passed
// and its own commit advanced the bound revision — while a fresh ULID
// presenting the same retained-but-expired receipt is 409 receipt_expired.
func diffReceiptsStaleVsCompletedReplayOrdering(t *testing.T, ctx *Context) {
	token := diffReceiptsToken("V")
	fixture := newDiffReceiptsFixture(t, ctx, token)
	bg := context.Background()
	diffReceiptsSeedRevisionCounter(t, ctx)
	if _, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue: %v", err)
	}
	key := ctx.NextULID().String()
	request := diffReceiptsApplyRequest(t, "user:u1", key, token)
	var executions int64
	handler := diffReceiptsMakeApplyHandler(fixture.receipts, token, &executions)

	first, err := fixture.idem.DoTx(bg, request, handler)
	if err != nil {
		t.Fatalf("first DoTx: %v", err)
	}
	if first.Replayed || first.Status != 200 {
		t.Fatalf("first = %+v, want first-execution 200", first)
	}

	// Advance past the receipt's fixed 900-second validity but well within
	// the 400-day idempotency retention. The receipt is now expired AND
	// consumed AND the bound revision 42 was advanced to 43 by the apply's
	// own commit — every stale check would fire on a first-time execution.
	ctx.Clock.Advance(receipts.Validity + time.Minute)

	second, err := fixture.idem.DoTx(bg, request, handler)
	if err != nil {
		t.Fatalf("retry DoTx: %v", err)
	}
	if !second.Replayed || second.Status != 200 {
		t.Errorf("retry = %+v, want replayed 200", second)
	}
	if executions != 1 {
		t.Errorf("executions = %d, want exactly 1 (own-commit retry must not re-execute)", executions)
	}

	// A FRESH ULID presenting the same retained-but-expired receipt is a
	// first-time execution: 409 receipt_expired. Record retention never
	// extends validity.
	freshKey := ctx.NextULID().String()
	freshRequest := diffReceiptsApplyRequest(t, "user:u1", freshKey, token)
	fresh, err := fixture.idem.DoTx(bg, freshRequest, handler)
	if err != nil {
		t.Fatalf("fresh-key DoTx: %v", err)
	}
	if fresh.Status != 409 || fresh.Record.FailureCode != "receipt_expired" {
		t.Errorf("fresh-key result = %+v, want recorded 409 receipt_expired", fresh)
	}
	if executions != 2 {
		t.Errorf("executions = %d, want 2 (the fresh key executed once and was rejected)", executions)
	}
	record, err := fixture.receipts.Lookup(bg, token)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if record == nil {
		t.Error("receipt metadata row was removed; retention should preserve it")
	}
}

// diffReceiptsConcurrentRetriesSingleFlight proves concurrent same-key
// retries are gated by the DURABLE record with cross-instance WAIT-THEN-REPLAY
// (coordinator ruling R-B, recorded in ADR-0053): every caller uses a fully
// INDEPENDENT idempotency.Service and receipts.Service over the same leg
// database, so no process-local in-flight map is shared and the durable
// primary-key election plus completed-record replay are what coordinate the
// callers. The case proves, deterministically (the durable-wait poll timers
// arm on the leg's manual clock — WaitForSleepers — and clock advances wake
// them; no wall-clock polling):
//   - while the leader's execution is in flight (its running record durable),
//     independent callers observe the running record with no local owner and
//     WAIT on the durable record with a bounded poll — never a re-execution
//     and never a 503 (exactly one execution total);
//   - when the leader commits, one clock advance wakes the pollers, whose
//     re-poll observes the completed record and REPLAYS the ORIGINAL status
//     and the BYTE-IDENTICAL result summary;
//   - the receipt is consumed exactly once.
//
// All waits are bounded (channel selects with timeouts) and every worker is
// canceled and joined on timeout paths (coordinator ruling R-K(3)) — no
// unbounded WaitGroup waits and no leaked goroutines.
func diffReceiptsConcurrentRetriesSingleFlight(t *testing.T, ctx *Context) {
	token := diffReceiptsToken("N")
	fixture := newDiffReceiptsFixture(t, ctx, token)
	bg := context.Background()
	diffReceiptsSeedRevisionCounter(t, ctx)
	if _, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue: %v", err)
	}
	key := ctx.NextULID().String()
	request := diffReceiptsApplyRequest(t, "user:u1", key, token)

	const callers = 4
	const waitBound = 30 * time.Second

	// The leader: an independent service pair whose handler blocks after its
	// running record is durable, so every other caller deterministically
	// observes the in-flight state.
	leaderIdem, leaderReceipts := newDiffReceiptsIndependentServices(t, ctx)
	release := make(chan struct{})
	leaderInside := make(chan struct{})
	var executions int64
	leaderApply := diffReceiptsMakeApplyHandler(leaderReceipts, token, nil)
	leaderHandler := func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		atomic.AddInt64(&executions, 1) // the execution has started
		close(leaderInside)             // the durable running record already exists here
		<-release
		return leaderApply(txCtx, tx)
	}
	type outcome struct {
		result idempotency.Result
		err    error
	}
	leaderDone := make(chan outcome, 1)
	go func() {
		result, err := leaderIdem.DoTx(bg, request, leaderHandler)
		leaderDone <- outcome{result: result, err: err}
	}()
	select {
	case <-leaderInside:
	case <-time.After(waitBound):
		t.Fatal("leader did not enter the apply handler within the bound")
	}

	// Phase 1: independent callers while the leader is in flight. Each sees
	// the durable running record with no local owner and must WAIT on it
	// (R-B) — its durable-poll timer arms on the manual clock. The waiters
	// run on a cancelable context so timeout paths cancel and join them
	// (R-K(3)).
	waitCtx, cancelWaiters := context.WithCancel(bg)
	defer cancelWaiters()
	waiterDone := make([]chan outcome, callers)
	for i := 0; i < callers; i++ {
		waiterDone[i] = make(chan outcome, 1)
		// Fix round D3 (m21): construct the independent services on the TEST
		// goroutine BEFORE spawning the waiter. newDiffReceiptsIndependentServices
		// fails via t.Fatalf, and testing.FailNow must never run on a waiter
		// goroutine — an infrastructure failure there would silently kill only
		// that goroutine and surface as a confusing bound timeout instead of
		// the actual construction error.
		idemService, receiptService := newDiffReceiptsIndependentServices(t, ctx)
		go func(index int, idemService *idempotency.Service, receiptService *receipts.Service) {
			result, err := idemService.DoTx(waitCtx, request, diffReceiptsMakeApplyHandler(receiptService, token, &executions))
			waiterDone[index] <- outcome{result: result, err: err}
		}(i, idemService, receiptService)
	}
	// Every waiter must arm its durable-poll timer (proving it is WAITING on
	// the durable record, not erroring and not re-executing).
	armCtx, cancelArm := context.WithTimeout(bg, waitBound)
	defer cancelArm()
	if err := ctx.Clock.WaitForSleepers(armCtx, callers); err != nil {
		cancelWaiters()
		t.Fatalf("waiters did not arm their durable-poll timers within the bound: %v", err)
	}
	// No waiter may have returned yet — waiting, not 503, not re-execution.
	for i := 0; i < callers; i++ {
		select {
		case o := <-waiterDone[i]:
			cancelWaiters()
			t.Fatalf("waiter %d returned during the leader's flight: %+v (want a bounded durable wait)", i, o)
		default:
		}
	}
	if got := atomic.LoadInt64(&executions); got != 1 {
		cancelWaiters()
		t.Fatalf("executions during flight = %d, want exactly 1 (the durable record gated every independent caller)", got)
	}

	// Release the leader: it completes the first execution with 200.
	close(release)
	var leaderOutcome outcome
	select {
	case leaderOutcome = <-leaderDone:
	case <-time.After(waitBound):
		cancelWaiters()
		t.Fatal("leader did not complete within the bound")
	}
	if leaderOutcome.err != nil {
		cancelWaiters()
		t.Fatalf("leader DoTx: %v", leaderOutcome.err)
	}
	if leaderOutcome.result.Status != 200 || leaderOutcome.result.Replayed {
		cancelWaiters()
		t.Fatalf("leader = %+v, want first-execution 200", leaderOutcome.result)
	}
	originalSummary := append([]byte(nil), leaderOutcome.result.Summary...)

	// Phase 2: clock advances wake the durable pollers; each re-poll observes
	// the completed record and replays the ORIGINAL status and the
	// BYTE-IDENTICAL summary (R-B wait-then-replay). The advance loop is
	// bounded; on timeout every waiter is canceled and joined (R-K(3)).
	collected := make([]outcome, callers)
	done := make([]bool, callers)
	remaining := callers
	deadline := time.Now().Add(waitBound)
	for remaining > 0 && time.Now().Before(deadline) {
		ctx.Clock.Advance(500 * time.Millisecond)
		for i := 0; i < callers; i++ {
			if done[i] {
				continue
			}
			select {
			case o := <-waiterDone[i]:
				collected[i] = o
				done[i] = true
				remaining--
			default:
			}
		}
		if remaining > 0 {
			// Yield the scheduler so woken pollers can re-read and re-arm
			// before the next advance; the loop bound keeps this deterministic.
			runtime.Gosched()
		}
	}
	cancelWaiters()
	if remaining > 0 {
		t.Fatalf("%d waiters did not replay within the bound after the leader committed", remaining)
	}
	for i := 0; i < callers; i++ {
		o := collected[i]
		if o.err != nil {
			t.Errorf("waiter %d: error = %v, want wait-then-replay (no error)", i, o.err)
			continue
		}
		if !o.result.Replayed || o.result.Status != 200 {
			t.Errorf("waiter %d = %+v, want replayed 200", i, o.result)
			continue
		}
		if string(o.result.Summary) != string(originalSummary) {
			t.Errorf("waiter %d summary = %s, want the byte-identical original %s", i, o.result.Summary, originalSummary)
		}
	}
	if got := atomic.LoadInt64(&executions); got != 1 {
		t.Errorf("executions = %d, want exactly 1 across the leader and all %d independent waiters", got, callers)
	}
	record, err := fixture.receipts.Lookup(bg, token)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if record == nil || record.ConsumedAt == nil {
		t.Errorf("receipt record = %+v, want consumed exactly once", record)
	}
}

// diffReceiptsControllableClockRetentionExpiry proves the controllable-clock
// retention/expiry matrix on the leg backend (API-008, DFF-004, ADR-0011
// section 5), with cleanup INVOKED at the boundaries (P4-003 fix round,
// finding 7: row survival without cleanup invoked proves nothing):
//   - the fixed 900-second receipt validity is never extended by the 400-day
//     default record retention: cleanup at the retention horizon retains the
//     row, yet a fresh first-time consumption is 409 receipt_expired;
//   - the receipt-row cleanup boundary is exact: immediately before the
//     horizon the row survives, at the horizon it is deleted, and after
//     removal the token is an unknown 400 invalid_receipt;
//   - at idempotency expiry (ULID timestamp + 400 days) the same key is 410
//     idempotency_key_expired without re-execution — one instant before the
//     boundary it still replays, and after cleanup removed the record the
//     expired key still returns 410 from the ULID timestamp.
func diffReceiptsControllableClockRetentionExpiry(t *testing.T, ctx *Context) {
	token := diffReceiptsToken("K")
	fixture := newDiffReceiptsFixture(t, ctx, token)
	bg := context.Background()
	diffReceiptsSeedRevisionCounter(t, ctx)
	issued, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding())
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	// (a) Fixed 900-second validity vs 400-day record retention, with cleanup
	// INVOKED at the retention horizon (now minus the 400-day retention):
	// the row is correctly retained, yet a fresh first-time consumption is
	// 409 receipt_expired.
	ctx.Clock.Advance(400 * 24 * time.Hour)
	removed, err := fixture.receipts.Store().CleanupExpired(bg, ctx.Clock.Now().Add(-400*24*time.Hour))
	if err != nil {
		t.Fatalf("CleanupExpired(retention horizon): %v", err)
	}
	if removed != 0 {
		t.Errorf("cleanup at the retention horizon removed %d rows, want 0 (the row is within retention)", removed)
	}
	record, err := fixture.receipts.Lookup(bg, token)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if record == nil {
		t.Fatal("metadata row was removed; the 400-day retention should preserve it")
	}
	freshKey := ctx.NextULID().String()
	freshRequest := diffReceiptsApplyRequest(t, "user:u1", freshKey, token)
	var freshExecutions int64
	fresh, err := fixture.idem.DoTx(bg, freshRequest, diffReceiptsMakeApplyHandler(fixture.receipts, token, &freshExecutions))
	if err != nil {
		t.Fatalf("fresh-key DoTx: %v", err)
	}
	if fresh.Status != 409 || fresh.Record.FailureCode != "receipt_expired" {
		t.Errorf("retained-but-expired receipt = %+v, want recorded 409 receipt_expired", fresh)
	}

	// (b) The receipt-row cleanup boundary is exact, with cleanup invoked
	// immediately before / at / after the horizon. The issued receipt's
	// expires_at is issuedAt + 900s.
	expiresAt := issued.Record.ExpiresAt
	before, err := fixture.receipts.Store().CleanupExpired(bg, expiresAt.Add(-time.Millisecond))
	if err != nil {
		t.Fatalf("CleanupExpired(before): %v", err)
	}
	if before != 0 {
		t.Errorf("cleanup immediately before the horizon removed %d, want 0", before)
	}
	if record, err := fixture.receipts.Lookup(bg, token); err != nil || record == nil {
		t.Errorf("row survival check immediately before the horizon: record=%v err=%v, want present", record, err)
	}
	at, err := fixture.receipts.Store().CleanupExpired(bg, expiresAt)
	if err != nil {
		t.Fatalf("CleanupExpired(at): %v", err)
	}
	if at != 1 {
		t.Errorf("cleanup at the horizon removed %d, want exactly 1 (the boundary is inclusive)", at)
	}
	if record, err := fixture.receipts.Lookup(bg, token); err != nil || record != nil {
		t.Errorf("row after cleanup at the horizon: record=%v err=%v, want removed", record, err)
	}
	// After removal the token is unknown: a fresh key presenting it is a
	// recorded 400 invalid_receipt — the registry answers without executing
	// the domain write.
	goneKey := ctx.NextULID().String()
	goneRequest := diffReceiptsApplyRequest(t, "user:u1", goneKey, token)
	var goneExecutions int64
	gone, err := fixture.idem.DoTx(bg, goneRequest, diffReceiptsMakeApplyHandler(fixture.receipts, token, &goneExecutions))
	if err != nil {
		t.Fatalf("gone-token DoTx: %v", err)
	}
	if gone.Status != 400 || gone.Record.FailureCode != "invalid_receipt" {
		t.Errorf("removed-token result = %+v, want recorded 400 invalid_receipt", gone)
	}
	// And a row expiring after the horizon is deleted when cleanup runs past
	// it (the after-boundary leg).
	laterToken := diffReceiptsToken("M")
	laterFixture := newDiffReceiptsFixture(t, ctx, laterToken)
	laterIssued, err := laterFixture.receipts.Issue(bg, diffReceiptsCopyBinding())
	if err != nil {
		t.Fatalf("Issue(later): %v", err)
	}
	after, err := laterFixture.receipts.Store().CleanupExpired(bg, laterIssued.Record.ExpiresAt.Add(time.Millisecond))
	if err != nil {
		t.Fatalf("CleanupExpired(after): %v", err)
	}
	if after < 1 {
		t.Errorf("cleanup after the horizon removed %d, want at least 1", after)
	}

	// (c) Idempotency expiry boundary on a fresh, valid receipt. The clock
	// only moves FORWARD from here (the deterministic ULID generator keeps
	// its high-water timestamp, so a backwards reset would mint future-dated
	// keys and trip the 300-second clock-skew rule).
	validToken := diffReceiptsToken("L")
	validFixture := newDiffReceiptsFixture(t, ctx, validToken)
	if _, err := validFixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue(valid): %v", err)
	}
	key := ctx.NextULID().String()
	request := diffReceiptsApplyRequest(t, "user:u1", key, validToken)
	var executions int64
	handler := diffReceiptsMakeApplyHandler(validFixture.receipts, validToken, &executions)
	if _, err := validFixture.idem.DoTx(bg, request, handler); err != nil {
		t.Fatalf("first DoTx: %v", err)
	}
	keyULID, err := idempotency.ParseULID(key)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := validFixture.idem.Policy().ExpiryAt(keyULID)
	// One instant before the boundary still replays.
	ctx.Clock.Set(expiry.Add(-time.Millisecond))
	beforeExpiry, err := validFixture.idem.DoTx(bg, request, handler)
	if err != nil {
		t.Fatalf("just-before-expiry DoTx: %v", err)
	}
	if !beforeExpiry.Replayed {
		t.Errorf("just before expiry = %+v, want replay", beforeExpiry)
	}
	// Exactly at the boundary: 410, no re-execution.
	ctx.Clock.Set(expiry)
	_, err = validFixture.idem.DoTx(bg, request, handler)
	var contractErr *idempotency.Error
	if !errors.As(err, &contractErr) || contractErr.Status != 410 || contractErr.Code != "idempotency_key_expired" {
		t.Fatalf("expiry error = %v, want 410 idempotency_key_expired", err)
	}
	if executions != 1 {
		t.Errorf("executions = %d, want 1 (expiry must not re-execute)", executions)
	}
	// Cleanup removes the record; the expired key still returns 410 from
	// the ULID timestamp and is never silently re-executed. (Earlier cases
	// in this scenario minted keys at the same clock instant, so their
	// records share this expiry instant and are collected too — the
	// assertion pins the TARGET record's removal, not a global count.)
	removedIdem, err := validFixture.idem.Store().CleanupExpired(bg, expiry)
	if err != nil {
		t.Fatalf("CleanupExpired: %v", err)
	}
	if removedIdem < 1 {
		t.Errorf("cleanup removed %d, want at least 1", removedIdem)
	}
	goneRecord, err := validFixture.idem.Store().Get(bg, request.Scope, key)
	if err != nil {
		t.Fatalf("Get after cleanup: %v", err)
	}
	if goneRecord != nil {
		t.Errorf("record still exists after cleanup: %+v", goneRecord)
	}
	_, err = validFixture.idem.DoTx(bg, request, handler)
	if !errors.As(err, &contractErr) || contractErr.Status != 410 {
		t.Errorf("post-cleanup error = %v, want 410", err)
	}
	if executions != 1 {
		t.Errorf("executions = %d after cleanup, want 1 (expired keys never re-execute)", executions)
	}
}

// diffReceiptsEnvironmentOnlyReorderInvalidates proves the DOM-011 reorder
// rule against the REAL stack: an environment-only reorder increments the
// application structure revision and changes nothing else — content
// revisions and the change-set hash are unchanged — yet it invalidates the
// issued receipt (409 receipt_stale on the structure-revision binding).
func diffReceiptsEnvironmentOnlyReorderInvalidates(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsServiceFixture(t, ctx)
	bg := context.Background()
	application := fixture.crud.createApplication(t, "acme")
	fixture.crud.buildStructure(t, application.ID)
	user := fixture.crud.createUser(t, "reviewer@example.com")
	fixture.crud.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)
	diffReceiptsSeedPair(t, fixture, application.ID)

	preview := diffReceiptsPreview(t, ctx, fixture, actor, application.Slug)
	token := preview.Receipt.Token
	before := preview.Diff

	// The environment-only reorder through the real domain store: dev,prod
	// → prod,dev. DOM-011: this increments the application structure
	// revision and changes no content.
	if err := fixture.crud.environments.Reorder(bg, application.ID, []string{"prod", "dev"}); err != nil {
		t.Fatalf("Reorder: %v", err)
	}

	after, err := fixture.service.DiffEnvironments(bg, actor, translations.DiffCommand{
		ApplicationSlug:       application.Slug,
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("DiffEnvironments(after reorder): %v", err)
	}
	// Prove the reorder was structure-only: content revisions and the
	// change-set hash are unchanged; only the structure revision moved.
	if after.TargetVector.ContentRevision != before.TargetVector.ContentRevision ||
		after.SourceVector.ContentRevision != before.SourceVector.ContentRevision {
		t.Fatalf("content revisions changed across an environment-only reorder: %+v vs %+v", before, after)
	}
	if after.ChangeSetHash != before.ChangeSetHash {
		t.Fatalf("change-set hash changed across an environment-only reorder: %q vs %q", before.ChangeSetHash, after.ChangeSetHash)
	}
	if after.TargetVector.StructureRevision == before.TargetVector.StructureRevision {
		t.Fatal("structure revision did not advance across the reorder")
	}

	// The issued receipt is now stale — specifically on the structure
	// revision binding. The read-only Check path is used: the assertion must
	// not consume the receipt (ruling 5).
	current := diffReceiptsCurrentValidation(t, ctx, fixture, application.ID, after, receipts.OperationPreviewDiff)
	_, err = fixture.service.CheckPreviewReceipt(bg, token, current)
	requireServiceError(t, err, 409, "receipt_stale", "receipt after environment-only reorder")
	if !strings.Contains(err.Error(), "structure revision") {
		t.Errorf("error = %v, want the structure-revision mismatch to be reported", err)
	}
}

// diffReceiptsAuthorizationBoundaryEnforced proves the authorization
// boundary of preview receipt issuance against the REAL stack (AUTH-003,
// DFF-004): PreviewDiff requires content.read at whole-environment scope on
// BOTH sides, fail-closed — a caller without grants is denied and NEITHER a
// receipt row NOR an idempotency record is written (authorization precedes
// the idempotency primitive); a caller with grants obtains a receipt whose
// binding matches the diff.
func diffReceiptsAuthorizationBoundaryEnforced(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsServiceFixture(t, ctx)
	bg := context.Background()
	application := fixture.crud.createApplication(t, "acme")
	fixture.crud.buildStructure(t, application.ID)
	diffReceiptsSeedPair(t, fixture, application.ID)

	// A caller without any grant is denied, fail-closed, and no receipt
	// record is written.
	stranger := fixture.crud.createUser(t, "stranger@example.com")
	_, err := fixture.service.PreviewDiff(bg, actorFor(stranger), translations.PreviewDiffCommand{
		ApplicationSlug:       application.Slug,
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
		IdempotencyKey:        ctx.NextULID().String(),
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "preview without grants")
	var count int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&count); err != nil {
		t.Fatalf("count receipt records: %v", err)
	}
	if count != 0 {
		t.Errorf("receipt records = %d, want 0 for a denied preview", count)
	}
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM idempotency_records").Scan(&count); err != nil {
		t.Fatalf("count idempotency records: %v", err)
	}
	if count != 0 {
		t.Errorf("idempotency records = %d, want 0 for a denied preview (authorization precedes the primitive)", count)
	}

	// A caller holding content.read on the application obtains a receipt
	// binding the diff (operation previewDiff by default).
	reviewer := fixture.crud.createUser(t, "reviewer@example.com")
	fixture.crud.grant(t, application.ID, reviewer.ID, "content.read")
	preview := diffReceiptsPreview(t, ctx, fixture, actorFor(reviewer), application.Slug)
	if !receipts.ValidTokenFormat(preview.Receipt.Token) {
		t.Errorf("token %q does not match ^r1_[A-Za-z0-9_-]{43}$", preview.Receipt.Token)
	}
	binding := preview.Receipt.Record.Binding
	if binding.Operation != receipts.OperationPreviewDiff ||
		binding.ApplicationSlug != application.Slug ||
		binding.TargetEnvironment != "prod" ||
		binding.SourceEnvironment != "dev" ||
		binding.ChangeSetHash != preview.Diff.ChangeSetHash {
		t.Errorf("binding = %+v, want the previewDiff binding of the dev→prod diff", binding)
	}
	if preview.Receipt.Record.ExpiresAt.Sub(preview.Receipt.Record.IssuedAt) != receipts.Validity {
		t.Errorf("validity = %s, want %s", preview.Receipt.Record.ExpiresAt.Sub(preview.Receipt.Record.IssuedAt), receipts.Validity)
	}
}

// ---- cases: idempotent preview issuance (P4-003 fix round, finding 1) ----

// diffReceiptsPreviewReplayRedactsReceipt proves the API-008 integration of
// preview issuance against the REAL stack (P4-003 fix round, finding 1): an
// ordinary same-key retry REPLAYS the original status and byte-identical
// bounded summary with receiptRedacted:true and NEVER a reusable raw token
// (no fresh receipt row is minted), while a same-key retry with a different
// payload is 409 idempotency_payload_mismatch.
func diffReceiptsPreviewReplayRedactsReceipt(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsServiceFixture(t, ctx)
	bg := context.Background()
	application := fixture.crud.createApplication(t, "acme")
	fixture.crud.buildStructure(t, application.ID)
	user := fixture.crud.createUser(t, "reviewer@example.com")
	fixture.crud.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)
	diffReceiptsSeedPair(t, fixture, application.ID)

	key := ctx.NextULID().String()
	cmd := translations.PreviewDiffCommand{
		ApplicationSlug:       application.Slug,
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
		IdempotencyKey:        key,
	}
	first, err := fixture.service.PreviewDiff(bg, actor, cmd)
	if err != nil {
		t.Fatalf("PreviewDiff(first): %v", err)
	}
	if first.Replayed || first.Receipt.Token == "" || first.Status != 200 {
		t.Fatalf("first = %+v, want first-execution 200 with the raw token", first)
	}

	// An ordinary retry of the same key and payload replays.
	retry, err := fixture.service.PreviewDiff(bg, actor, cmd)
	if err != nil {
		t.Fatalf("PreviewDiff(retry): %v", err)
	}
	if !retry.Replayed || !retry.ReceiptRedacted {
		t.Fatalf("retry = %+v, want replayed with receiptRedacted", retry)
	}
	if retry.Receipt.Token != "" {
		t.Errorf("replay returned a raw receipt token %q; replays must never return a reusable capability", retry.Receipt.Token)
	}
	if retry.Status != first.Status || string(retry.Summary) != string(first.Summary) {
		t.Errorf("replay status/summary = %d/%s, want the original %d/%s", retry.Status, retry.Summary, first.Status, first.Summary)
	}
	var summary map[string]any
	if err := json.Unmarshal(retry.Summary, &summary); err != nil {
		t.Fatalf("parse replayed summary: %v", err)
	}
	if summary["receiptRedacted"] != true {
		t.Errorf("replayed summary lacks receiptRedacted:true: %s", retry.Summary)
	}
	// No fresh receipt was minted by the retry.
	var count int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&count); err != nil {
		t.Fatalf("count receipt records: %v", err)
	}
	if count != 1 {
		t.Errorf("receipt records = %d, want exactly 1 (the retry must not mint a fresh token)", count)
	}

	// The same key with a different payload is 409
	// idempotency_payload_mismatch, never a silent replay.
	changed := cmd
	changed.Limit = 5
	_, err = fixture.service.PreviewDiff(bg, actor, changed)
	var serviceErr *translations.Error
	if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "idempotency_payload_mismatch" {
		t.Fatalf("changed-payload error = %v, want 409 idempotency_payload_mismatch", err)
	}
}

// diffReceiptsDeclaredRevisionBasisOrdering proves the ADR-0011 section 3
// step 4 ordering for the preview flow's declared review basis (P4-003 fix
// round, finding 1): the completed-record lookup precedes the stale revision
// check, so an own-commit retry replays the original result even after the
// state moved past the declared revisions, while a FRESH key presenting the
// same stale declared basis is a recorded 409 diff_snapshot_changed that its
// own retry replays.
func diffReceiptsDeclaredRevisionBasisOrdering(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsServiceFixture(t, ctx)
	bg := context.Background()
	application := fixture.crud.createApplication(t, "acme")
	fixture.crud.buildStructure(t, application.ID)
	user := fixture.crud.createUser(t, "reviewer@example.com")
	fixture.crud.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)
	diffReceiptsSeedPair(t, fixture, application.ID)

	probe, err := fixture.service.DiffEnvironments(bg, actor, translations.DiffCommand{
		ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("DiffEnvironments: %v", err)
	}
	key := ctx.NextULID().String()
	cmd := translations.PreviewDiffCommand{
		ApplicationSlug:               application.Slug,
		SourceEnvironmentSlug:         "dev",
		TargetEnvironmentSlug:         "prod",
		IdempotencyKey:                key,
		ExpectedSourceContentRevision: probe.SourceVector.ContentRevision,
		ExpectedTargetContentRevision: probe.TargetVector.ContentRevision,
		ExpectedStructureRevision:     probe.TargetVector.StructureRevision,
	}
	first, err := fixture.service.PreviewDiff(bg, actor, cmd)
	if err != nil {
		t.Fatalf("PreviewDiff(first): %v", err)
	}
	if first.Status != 200 {
		t.Fatalf("first status = %d, want 200", first.Status)
	}

	// Move the state past the declared basis with a REAL edit.
	if _, err := fixture.crud.translations.PutValue(bg, application.ID, "prod", "app", "shared", "en", "moved"); err != nil {
		t.Fatalf("edit target: %v", err)
	}

	// The own-commit retry replays the original 200 — the completed record
	// is looked up BEFORE the stale revision check.
	retry, err := fixture.service.PreviewDiff(bg, actor, cmd)
	if err != nil {
		t.Fatalf("PreviewDiff(retry): %v", err)
	}
	if !retry.Replayed || retry.Status != 200 {
		t.Errorf("retry = %+v, want replayed 200 (completed-record lookup precedes stale checks)", retry)
	}

	// A FRESH key presenting the same now-stale declared basis is a recorded
	// 409 diff_snapshot_changed…
	staleCmd := cmd
	staleCmd.IdempotencyKey = ctx.NextULID().String()
	stale, err := fixture.service.PreviewDiff(bg, actor, staleCmd)
	if err != nil {
		t.Fatalf("PreviewDiff(stale basis): %v", err)
	}
	if stale.Status != 409 || stale.Code != translations.CodeDiffSnapshotChanged {
		t.Fatalf("stale basis = %+v, want recorded 409 %s", stale, translations.CodeDiffSnapshotChanged)
	}
	// …and its own retry replays the recorded 409.
	staleRetry, err := fixture.service.PreviewDiff(bg, actor, staleCmd)
	if err != nil {
		t.Fatalf("PreviewDiff(stale retry): %v", err)
	}
	if !staleRetry.Replayed || staleRetry.Status != 409 {
		t.Errorf("stale retry = %+v, want replayed 409", staleRetry)
	}
}

// diffReceiptsTornReadOneSnapshotBinding proves the one-snapshot binding of
// preview issuance on the leg backend, deterministically (coordinator ruling
// R-K(2), recorded in ADR-0053 — barrier-synchronized hooks, NO wall-clock
// pacing; the former 1ms-paced concurrent-writer loop was flaky):
//   - (i) the repeatable-read snapshot mechanism the issuance relies on:
//     inside one repeatable-read transaction, a write that commits
//     CONCURRENTLY from the pool must not change what the transaction reads;
//   - (ii) the R-A flow structure: the preview's snapshot read commits and
//     the diff computation runs OUTSIDE any write lock — a barrier-synchronized
//     hook pauses the preview inside that compute window, a REAL write
//     commits from the test goroutine (proving no write lock is held during
//     the computation), and the preview's revalidating write transaction MUST
//     then detect the advanced bound revision and record 409
//     diff_snapshot_changed WITHOUT inserting a receipt. The test fails
//     deterministically on an implementation that skips revalidation (it
//     would issue a 200 receipt binding the pre-write snapshot).
func diffReceiptsTornReadOneSnapshotBinding(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsServiceFixture(t, ctx)
	bg := context.Background()
	application := fixture.crud.createApplication(t, "acme")
	fixture.crud.buildStructure(t, application.ID)
	diffReceiptsSeedPair(t, fixture, application.ID)

	// (i) Deterministic proof of the snapshot mechanism: a concurrent write
	// that commits while a repeatable-read transaction is open must not
	// change what that transaction reads.
	tx, err := ctx.DB.BeginTx(bg, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		t.Fatalf("begin snapshot tx: %v", err)
	}
	beforeRevision, err := domain.EnvironmentContentRevisionOn(bg, tx, ctx.Backend, application.ID, "prod")
	if err != nil {
		t.Fatalf("read revision inside tx: %v", err)
	}
	if _, err := fixture.crud.translations.PutValue(bg, application.ID, "prod", "app", "iso-probe", "en", "v1"); err != nil {
		t.Fatalf("concurrent write: %v", err)
	}
	insideRevision, err := domain.EnvironmentContentRevisionOn(bg, tx, ctx.Backend, application.ID, "prod")
	if err != nil {
		t.Fatalf("re-read revision inside tx: %v", err)
	}
	if insideRevision != beforeRevision {
		t.Errorf("repeatable-read snapshot moved inside one transaction: %d → %d (a concurrent commit leaked in)", beforeRevision, insideRevision)
	}
	_ = tx.Rollback()
	outsideRevision, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, application.ID, "prod")
	if err != nil {
		t.Fatalf("read revision outside tx: %v", err)
	}
	if outsideRevision != beforeRevision+1 {
		t.Errorf("post-write read outside the snapshot = %d, want %d (the concurrent write must be visible outside)", outsideRevision, beforeRevision+1)
	}

	// (ii) The deterministic revalidation regression (R-K(2) + R-A). A second
	// service whose PreviewAfterSnapshotReadHook pauses the preview after its
	// snapshot read committed and before the diff computation — the compute
	// window in which NO write lock may be held.
	entered := make(chan struct{})
	resume := make(chan struct{})
	var hookOnce sync.Once
	hook := func(context.Context) {
		// The pre-DoT phases run on every call (including replays), so the
		// barrier fires exactly once; later calls pass through once resumed.
		hookOnce.Do(func() { close(entered) })
		<-resume
	}
	hookFixture := newDiffReceiptsServiceFixtureWithHook(t, ctx, hook)
	hookApplication := hookFixture.crud.createApplication(t, "hookapp")
	hookFixture.crud.buildStructure(t, hookApplication.ID)
	hookUser := hookFixture.crud.createUser(t, "hookreviewer@example.com")
	hookFixture.crud.grantReadWrite(t, hookApplication.ID, hookUser.ID)
	hookActor := actorFor(hookUser)
	diffReceiptsSeedPair(t, hookFixture, hookApplication.ID)

	type previewOutcome struct {
		result translations.PreviewDiffResult
		err    error
	}
	previewKey := ctx.NextULID().String()
	previewCmd := translations.PreviewDiffCommand{
		ApplicationSlug:       hookApplication.Slug,
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
		IdempotencyKey:        previewKey,
	}
	previewDone := make(chan previewOutcome, 1)
	go func() {
		result, err := hookFixture.service.PreviewDiff(bg, hookActor, previewCmd)
		previewDone <- previewOutcome{result: result, err: err}
	}()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("preview did not reach the post-snapshot compute window within the bound")
	}

	// The REAL write commits from this goroutine while the preview is paused
	// inside its compute window. On an implementation that held the write lock
	// during the computation (the pre-R-A structure), this write would block
	// behind the preview's transaction; here it must commit immediately —
	// proving the computation runs outside any write lock (R-A).
	writeDone := make(chan error, 1)
	go func() {
		_, err := hookFixture.crud.translations.PutValue(bg, hookApplication.ID, "prod", "app", "conc-write", "en", "v1")
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("concurrent write during the preview compute window: %v (the write lock must not be held during the computation)", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent write blocked during the preview compute window — the write lock is held during the computation (R-A violated)")
	}
	close(resume)

	var outcome previewOutcome
	select {
	case outcome = <-previewDone:
	case <-time.After(30 * time.Second):
		t.Fatal("preview did not complete within the bound")
	}
	if outcome.err != nil {
		t.Fatalf("PreviewDiff: %v (want a recorded 409 outcome, not an error)", outcome.err)
	}
	// The revalidating write transaction detected the write that committed
	// between the snapshot read and itself: a RECORDED 409
	// diff_snapshot_changed, and NO receipt was inserted.
	if outcome.result.Status != 409 || outcome.result.Code != translations.CodeDiffSnapshotChanged {
		t.Fatalf("preview after intervening write = %+v, want recorded 409 %s (revalidation must detect the advanced bound revision)",
			outcome.result, translations.CodeDiffSnapshotChanged)
	}
	if outcome.result.Replayed {
		t.Errorf("first execution must not be a replay")
	}
	var receiptCount int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&receiptCount); err != nil {
		t.Fatalf("count receipt records: %v", err)
	}
	if receiptCount != 0 {
		t.Errorf("receipt records = %d, want 0 (a revision mismatch at revalidation must be recorded BEFORE the receipt insert)", receiptCount)
	}
	// The recorded 409 replays on an own-key retry (ADR-0011 section 4): the
	// completed-record lookup precedes every stale check, so the retry
	// replays the recorded outcome instead of re-executing against the new
	// state.
	retry, err := hookFixture.service.PreviewDiff(bg, hookActor, previewCmd)
	if err != nil {
		t.Fatalf("PreviewDiff(own-key retry): %v", err)
	}
	if !retry.Replayed || retry.Status != 409 || retry.Code != translations.CodeDiffSnapshotChanged {
		t.Errorf("own-key retry = %+v, want replayed recorded 409 %s", retry, translations.CodeDiffSnapshotChanged)
	}
	if retry.Receipt.Token != "" {
		t.Errorf("replay returned a raw receipt token %q", retry.Receipt.Token)
	}
}

// ---- HTTP-transport cases (coordinator ruling R-I, recorded in ADR-0053) ----
//
// These cases exercise the preview route and the receipt-bound review routes
// through the real authenticated HTTP stack — the reqscope Authenticator,
// the Enforcer gates, and the mounted translationapi handler over a
// translations.Service with the receipts primitive wired — because
// service-level cases alone cannot substantiate HTTP claims (wire-hash
// reproduction, strict-decode rejections, schema-valid responses, HTTP error
// mappings, replay envelopes, export-with-receipt behavior, and
// cursor-before-authorization).

// diffReceiptsHTTPFixture bundles the full authenticated HTTP stack with the
// P4-003 receipts primitive wired: the p2_009 fixture's stores, engine, and
// idempotency service, a receipts.Service on the leg clock, a
// translations.Service with Receipts configured, and the mounted
// translationapi handler behind the reqscope Authenticator and Enforcer — the
// same composition the production root wires in cmd/server.
type diffReceiptsHTTPFixture struct {
	base    *p2_009Fixture
	service *translations.Service
	store   *domain.TranslationStore
	handler http.Handler
	// R-O (SEC-004) admission controls (fix round D3, ruling D-4): the exact
	// semaphore and rate-bucket instances the handler was constructed with,
	// exposed so cases can saturate and exhaust them deterministically.
	exportSemaphore *overload.Semaphore
	exportRateLimit *overload.BucketManager
}

func newDiffReceiptsHTTPFixture(t *testing.T, ctx *Context) *diffReceiptsHTTPFixture {
	t.Helper()
	return newDiffReceiptsHTTPFixtureWithHook(t, ctx, nil)
}

// newDiffReceiptsHTTPFixtureWithHook builds the HTTP fixture with the
// translations.PreviewAfterSnapshotReadHook wired (nil disables it). The hook
// fires after the preview snapshot-read transaction commits and before the
// diff computation, so a case can cancel the request context inside the
// compute window deterministically (fix round D3, ruling D-4 leg (c)).
func newDiffReceiptsHTTPFixtureWithHook(t *testing.T, ctx *Context, hook func(context.Context)) *diffReceiptsHTTPFixture {
	t.Helper()
	base := newP2_009Fixture(t, ctx)
	receiptService, err := receipts.NewService(ctx.DB, ctx.Backend,
		receipts.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService(receipts): %v", err)
	}
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(base.newID),
	}
	service, err := translations.NewService(translations.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Applications: base.applications,
		Languages:    base.languages,
		Namespaces:   base.namespaces,
		Environments: base.environments,
		Engine:       base.engine,
		Idempotency:  base.idem,
		Receipts:     receiptService,
		Audit:        base.audit,

		PreviewAfterSnapshotReadHook: hook,
	})
	if err != nil {
		t.Fatalf("NewService(translations): %v", err)
	}
	store := domain.NewTranslationStore(ctx.DB, ctx.Backend, storeOptions...)
	policy, err := identity.NewTransportPolicy(identity.ModeLoopbackHTTP)
	if err != nil {
		t.Fatalf("NewTransportPolicy: %v", err)
	}
	authenticator, err := reqscope.NewAuthenticator(base.identity, base.apiKeys, policy,
		reqscope.WithAuthenticatorClock(ctx.Clock.Now),
		reqscope.WithAuthenticatorRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	enforcer, err := reqscope.NewEnforcer(base.engine, base.applications,
		reqscope.WithEnforcerClock(ctx.Clock.Now),
		reqscope.WithEnforcerRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
	)
	if err != nil {
		t.Fatalf("NewEnforcer: %v", err)
	}
	// R-O (SEC-004) admission controls (fix round D3, ruling D-4): the handler
	// is constructed WITH the overload options EXACTLY as the production
	// composition root wires them in cmd/server/api.go:269-289 — the same
	// options with the same production default values from internal/config —
	// so a wiring regression cannot pass silently: the admission-controls case
	// saturates the semaphore and exhausts the rate bucket through these very
	// instances and requires the registered 503 overloaded / 429 rate_limited
	// answers. The bucket manager runs on the leg's manual clock (production
	// passes nil → time.Now) so token accrual is deterministic under test.
	exportSemaphore := overload.NewSemaphore(config.DefaultOverloadExportMaxConcurrent)
	exportRateLimit := overload.NewBucketManager(
		config.DefaultOverloadExportPerSubjectPerSecond,
		config.DefaultOverloadExportPerSubjectBurst,
		10*time.Minute,
		ctx.Clock.Now,
	)
	handler, err := translationapi.NewHandler(service, enforcer,
		translationapi.WithClock(ctx.Clock.Now),
		translationapi.WithRequestIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }),
		translationapi.WithExportConcurrencyLimit(exportSemaphore),
		translationapi.WithExportRateLimit(exportRateLimit),
		translationapi.WithExportTimeout(config.DefaultOverloadExportTimeout),
		translationapi.WithRetryAfterSeconds(config.DefaultOverloadRetryAfterSeconds),
	)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return &diffReceiptsHTTPFixture{
		base:            base,
		service:         service,
		store:           store,
		handler:         authenticator.Middleware(handler.Routes()),
		exportSemaphore: exportSemaphore,
		exportRateLimit: exportRateLimit,
	}
}

// seedPair writes the standard dev→prod delta set through the real store:
// three value-level deltas in namespace "app" (one creation, one
// modification, one deletion) plus one delta in namespace "admin" for the
// namespace-filter cases.
func (f *diffReceiptsHTTPFixture) seedPair(t *testing.T, applicationID string) {
	t.Helper()
	bg := context.Background()
	seed := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := f.store.PutValue(bg, applicationID, env, ns, key, locale, value); err != nil {
			t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}
	seed("dev", "app", "created", "en", "new")
	seed("dev", "app", "shared", "en", "source")
	seed("prod", "app", "shared", "en", "target")
	seed("prod", "app", "deleted", "en", "old")
	seed("dev", "admin", "panel", "en", "admin-source")
}

// basis reads the current review basis (the revisions the registered-required
// declared basis must equal) through direct domain reads.
func diffReceiptsHTTPBasis(t *testing.T, ctx *Context, applicationID string) (source, target, structure string) {
	t.Helper()
	bg := context.Background()
	sourceRevision, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, applicationID, "dev")
	if err != nil {
		t.Fatalf("source content revision: %v", err)
	}
	targetRevision, err := domain.EnvironmentContentRevisionOn(bg, ctx.DB, ctx.Backend, applicationID, "prod")
	if err != nil {
		t.Fatalf("target content revision: %v", err)
	}
	applications := domain.NewApplicationStore(ctx.DB, ctx.Backend)
	revisions, err := applications.Revisions(bg, applicationID)
	if err != nil {
		t.Fatalf("application revisions: %v", err)
	}
	return strconv.FormatInt(sourceRevision, 10),
		strconv.FormatInt(targetRevision, 10),
		strconv.FormatInt(revisions.StructureRevision, 10)
}

// previewBody renders the registered DiffPreviewRequest wire body.
func diffReceiptsPreviewBody(source, target, structure string) string {
	return fmt.Sprintf(`{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod",`+
		`"sourceContentRevision":%q,"targetContentRevision":%q,"structureRevision":%q}`,
		source, target, structure)
}

// postPreview issues one POST diffs:preview request and returns the recorder.
func (f *diffReceiptsHTTPFixture) postPreview(t *testing.T, ctx *Context, secret, appSlug, body, query, key string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/v1/applications/" + appSlug + "/diffs:preview"
	if query != "" {
		path += "?" + query
	}
	headers := mergeHeaders(bearerAuth(secret), withIdempotencyKey(key))
	return doRequest(t, f.handler, http.MethodPost, path, body, headers)
}

// expectedPreviewHash recomputes the API-008 payload hash INDEPENDENTLY from
// the public wire request plus the registered algorithm (coordinator ruling
// R-D, recorded in ADR-0053; fix round D3, ruling D-2): the test builds the
// canonical body from the registered field names and the envelope from the
// registered operationId, route template, and contentSchema — exactly what an
// independent client would compute — and the implementation's hash must match
// it byte-for-byte.
//
// The recomputation implements the REGISTERED algorithm — strict-parse,
// schema-validate, then CJSONv1 of the parsed validated value — hashing ALL
// present validated fields with their exact wire values: namespaceSlug is
// hashed whenever the field is PRESENT (non-nil) with the exact string sent,
// and the query map carries the exact wire spellings (a ?limit=007 hashes
// "007", never the normalized "7"). An explicit empty namespaceSlug is
// schema-invalid (registered minLength:1) and rejected before any hash
// exists, so no accepted request ever drops a present field — and this
// independent recomputation shares no drop/normalize logic with the server.
func diffReceiptsExpectedPreviewHash(t *testing.T, appSlug, source, target, structure string, namespaceSlug *string, query map[string][]string, receipt string) string {
	t.Helper()
	body := canonical.Object{
		"sourceEnvironmentSlug": "dev",
		"targetEnvironmentSlug": "prod",
		"sourceContentRevision": source,
		"targetContentRevision": target,
		"structureRevision":     structure,
	}
	if namespaceSlug != nil {
		body["namespaceSlug"] = *namespaceSlug
	}
	raw, err := canonical.Marshal(body)
	if err != nil {
		t.Fatalf("marshal canonical body: %v", err)
	}
	payloadSHA256, err := idempotency.HashCanonicalJSONBody(raw)
	if err != nil {
		t.Fatalf("HashCanonicalJSONBody: %v", err)
	}
	hash, err := idempotency.HashEnvelope(idempotency.Envelope{
		Operation:        receipts.OperationPreviewDiff,
		ApplicationScope: "application:" + appSlug,
		Target: idempotency.Target{
			Method: "POST",
			Route:  translations.RouteDiffPreview,
			Path:   map[string]string{"applicationSlug": appSlug},
			Query:  query,
		},
		Body: idempotency.Body{
			MediaType:     idempotency.MediaTypeOrdinaryJSON,
			ContentSchema: "https://github.com/sempeters/i18n/api/openapi/v1/openapi.json#/components/schemas/DiffPreviewRequest",
			SchemaVersion: 1,
			PayloadSHA256: payloadSHA256,
		},
		Receipt: receipt,
	})
	if err != nil {
		t.Fatalf("HashEnvelope: %v", err)
	}
	return hash
}

// assertDiffPreviewShape validates one preview response document against the
// registered DiffPreview schema shape (coordinator ruling R-G, recorded in
// ADR-0053): exactly the registered field set (additionalProperties:false),
// the receipt grammar, validitySeconds 900, the registered DiffSummary shape
// (exactly creations/deletions/modifications/unchanged), and the registered
// DiffDetail/DiffValueChange item shapes.
func assertDiffPreviewShape(t *testing.T, document map[string]any) {
	t.Helper()
	wantFields := map[string]bool{
		"schemaVersion": true, "kind": true, "receipt": true, "issuedAt": true,
		"expiresAt": true, "validitySeconds": true, "sourceContentRevision": true,
		"targetContentRevision": true, "structureRevision": true, "changeSetHash": true,
		"summary": true, "details": true, "nextCursor": true,
	}
	if len(document) != len(wantFields) {
		t.Errorf("preview document has %d fields, want exactly %d (additionalProperties:false): %v",
			len(document), len(wantFields), document)
	}
	for name := range wantFields {
		if _, ok := document[name]; !ok {
			t.Errorf("preview document lacks registered field %q", name)
		}
	}
	for name := range document {
		if !wantFields[name] {
			t.Errorf("preview document carries unregistered field %q (additionalProperties:false)", name)
		}
	}
	if document["schemaVersion"] != float64(1) {
		t.Errorf("schemaVersion = %v, want 1", document["schemaVersion"])
	}
	if document["kind"] != "diff-preview" {
		t.Errorf("kind = %v, want diff-preview", document["kind"])
	}
	receipt, ok := document["receipt"].(string)
	if !ok || !receipts.ValidTokenFormat(receipt) {
		t.Errorf("receipt = %v, want the ^r1_[A-Za-z0-9_-]{43}$ grammar", document["receipt"])
	}
	if document["validitySeconds"] != float64(900) {
		t.Errorf("validitySeconds = %v, want 900", document["validitySeconds"])
	}
	for _, name := range []string{"sourceContentRevision", "targetContentRevision", "structureRevision"} {
		revision, ok := document[name].(string)
		if !ok || revision == "" {
			t.Errorf("%s = %v, want a non-empty decimal string", name, document[name])
		}
	}
	if _, ok := document["changeSetHash"].(string); !ok {
		t.Errorf("changeSetHash = %v, want a string", document["changeSetHash"])
	}
	// The registered DiffSummary shape: exactly the four count fields.
	summary, ok := document["summary"].(map[string]any)
	if !ok {
		t.Fatalf("summary = %v, want an object", document["summary"])
	}
	if len(summary) != 4 {
		t.Errorf("summary has %d fields, want exactly 4 (creations/deletions/modifications/unchanged): %v", len(summary), summary)
	}
	for _, name := range []string{"creations", "deletions", "modifications", "unchanged"} {
		count, ok := summary[name].(float64)
		if !ok || count < 0 {
			t.Errorf("summary.%s = %v, want a non-negative integer", name, summary[name])
		}
	}
	// The registered DiffDetail / DiffValueChange item shapes.
	details, ok := document["details"].([]any)
	if !ok {
		t.Fatalf("details = %v, want an array", document["details"])
	}
	for _, item := range details {
		detail, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("detail item = %v, want an object", item)
		}
		if len(detail) != 4 {
			t.Errorf("detail has %d fields, want exactly 4 (namespaceSlug/translationKey/changeType/values): %v", len(detail), detail)
		}
		for _, name := range []string{"namespaceSlug", "translationKey", "changeType", "values"} {
			if _, ok := detail[name]; !ok {
				t.Errorf("detail lacks registered field %q", name)
			}
		}
		assertDiffChangeType(t, detail["changeType"])
		values, ok := detail["values"].([]any)
		if !ok {
			t.Fatalf("detail.values = %v, want an array", detail["values"])
		}
		for _, rawValue := range values {
			value, ok := rawValue.(map[string]any)
			if !ok {
				t.Fatalf("value change = %v, want an object", rawValue)
			}
			if len(value) != 6 {
				t.Errorf("value change has %d fields, want exactly 6 (locale/changeType/sourceValue/targetValue/sourceValueRevision/targetValueRevision): %v", len(value), value)
			}
			for _, name := range []string{"locale", "changeType", "sourceValue", "targetValue", "sourceValueRevision", "targetValueRevision"} {
				if _, ok := value[name]; !ok {
					t.Errorf("value change lacks registered field %q", name)
				}
			}
			assertDiffChangeType(t, value["changeType"])
		}
	}
	if cursor := document["nextCursor"]; cursor != nil {
		if _, ok := cursor.(string); !ok {
			t.Errorf("nextCursor = %v, want a string or null", cursor)
		}
	}
}

// assertDiffChangeType pins the registered changeType enum.
func assertDiffChangeType(t *testing.T, value any) {
	t.Helper()
	changeType, ok := value.(string)
	if !ok {
		t.Errorf("changeType = %v, want a string", value)
		return
	}
	switch changeType {
	case "creation", "deletion", "modification", "unchanged":
	default:
		t.Errorf("changeType = %q, want one of creation/deletion/modification/unchanged", changeType)
	}
}

// diffReceiptsPreviewHTTPWireContract proves the preview route's registered
// wire contract end to end (coordinator rulings R-D, R-G, R-I, recorded in
// ADR-0053): a registered-valid request answers 200 with the registered
// DiffPreview shape, the Idempotency-Replayed: false contract headers, and an
// Idempotency-Payload-Hash that an INDEPENDENT recomputation from the public
// request plus the registered algorithm reproduces byte-for-byte; a same-key
// retry answers the idempotent-replay envelope with receiptRedacted and never
// the raw token.
func diffReceiptsPreviewHTTPWireContract(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsHTTPFixture(t, ctx)
	application, secret := fixture.base.setupAPIKey(t, "acme", domain.ScopeContentRead)
	fixture.seedPair(t, application.ID)
	source, target, structure := diffReceiptsHTTPBasis(t, ctx, application.ID)
	body := diffReceiptsPreviewBody(source, target, structure)

	key := ctx.NextULID().String()
	recorder := fixture.postPreview(t, ctx, secret, "acme", body, "", key)
	if recorder.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("Idempotency-Replayed"); got != "false" {
		t.Errorf("Idempotency-Replayed = %q, want false on first execution", got)
	}
	document := decodeCanonical(t, recorder)
	assertDiffPreviewShape(t, document)

	// R-D: the payload hash an independent client recomputes from the public
	// request plus the registered algorithm must match the recorded hash.
	expected := diffReceiptsExpectedPreviewHash(t, "acme", source, target, structure, nil, map[string][]string{}, "")
	if got := recorder.Header().Get("Idempotency-Payload-Hash"); got != expected {
		t.Errorf("Idempotency-Payload-Hash = %s, want the independently recomputed %s", got, expected)
	}

	// The same-key retry replays: the idempotent-replay envelope with the
	// bounded non-secret summary and NEVER the raw receipt token.
	replay := fixture.postPreview(t, ctx, secret, "acme", body, "", key)
	if replay.Code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200 (body %s)", replay.Code, replay.Body.String())
	}
	if got := replay.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("replay Idempotency-Replayed = %q, want true", got)
	}
	replayDocument := decodeCanonical(t, replay)
	if replayDocument["kind"] != "idempotent-replay" {
		t.Errorf("replay kind = %v, want idempotent-replay", replayDocument["kind"])
	}
	if _, ok := replayDocument["receipt"]; ok {
		t.Errorf("replay envelope carries a receipt field — replays must never return the raw capability")
	}
	summary, ok := replayDocument["summary"].(map[string]any)
	if !ok {
		t.Fatalf("replay summary = %v, want an object", replayDocument["summary"])
	}
	if summary["receiptRedacted"] != true {
		t.Errorf("replay summary.receiptRedacted = %v, want true", summary["receiptRedacted"])
	}
}

// diffReceiptsPreviewHTTPStrictDecodeRejections proves the strict-decode
// contract of the preview route (coordinator rulings R-D and R-I, recorded in
// ADR-0053; fix round D3 rulings D-2 and m2): duplicate object names, invalid
// UTF-8, lone surrogates, unknown fields, missing/empty/malformed
// registered-required revision fields, non-string fields, trailing data,
// repeated singleton query parameters, invalid order values, and an explicitly
// present empty namespaceSlug (registered minLength:1, ruling D-2) are all
// rejected 400 validation_failed BEFORE the idempotency lookup — no
// idempotency record and no receipt row is written for any rejection. An
// oversized body is the registered 413 payload_too_large (ruling m2), and the
// absent-namespaceSlug control proves the rejections are field-specific (200
// with exactly one record of each kind written).
func diffReceiptsPreviewHTTPStrictDecodeRejections(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsHTTPFixture(t, ctx)
	application, secret := fixture.base.setupAPIKey(t, "acme", domain.ScopeContentRead)
	fixture.seedPair(t, application.ID)
	source, target, structure := diffReceiptsHTTPBasis(t, ctx, application.ID)
	valid := diffReceiptsPreviewBody(source, target, structure)

	invalidUTF8 := string([]byte{'{', '"', 's', 'o', 'u', 'r', 'c', 'e', 'E', 'n', 'v', 'i', 'r', 'o', 'n', 'm', 'e', 'n', 't', 'S', 'l', 'u', 'g', '"', ':', '"', 0xff, '"', '}'})
	cases := []struct {
		name  string
		body  string
		query string
	}{
		{"duplicate object name", `{"sourceEnvironmentSlug":"dev","sourceEnvironmentSlug":"prod","targetEnvironmentSlug":"prod","sourceContentRevision":"` + source + `","targetContentRevision":"` + target + `","structureRevision":"` + structure + `"}`, ""},
		{"invalid UTF-8", invalidUTF8, ""},
		{"lone surrogate", `{"sourceEnvironmentSlug":"\uD800","targetEnvironmentSlug":"prod","sourceContentRevision":"` + source + `","targetContentRevision":"` + target + `","structureRevision":"` + structure + `"}`, ""},
		{"unknown field (additionalProperties:false)", `{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod","sourceContentRevision":"` + source + `","targetContentRevision":"` + target + `","structureRevision":"` + structure + `","operation":"previewDiff"}`, ""},
		{"missing required revision fields", `{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod"}`, ""},
		{"empty required revision field", `{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod","sourceContentRevision":"","targetContentRevision":"` + target + `","structureRevision":"` + structure + `"}`, ""},
		{"malformed revision (leading zero)", `{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod","sourceContentRevision":"01","targetContentRevision":"` + target + `","structureRevision":"` + structure + `"}`, ""},
		{"non-string field", `{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod","sourceContentRevision":42,"targetContentRevision":"` + target + `","structureRevision":"` + structure + `"}`, ""},
		{"trailing data", valid + ` {}`, ""},
		{"repeated singleton query parameter", valid, "limit=1&limit=2"},
		{"invalid order value", valid, "order=sideways"},
		// D-2 (fix round D3): an explicitly present empty namespaceSlug is
		// schema-invalid (registered minLength:1) and rejected like every
		// required-field rejection — before the idempotency lookup.
		{"explicit empty namespaceSlug (registered minLength:1)", `{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod","sourceContentRevision":"` + source + `","targetContentRevision":"` + target + `","structureRevision":"` + structure + `","namespaceSlug":""}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := fixture.postPreview(t, ctx, secret, "acme", tc.body, tc.query, ctx.NextULID().String())
			requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
		})
	}

	// Wrong media type is the registered 415.
	request := httptest.NewRequest(http.MethodPost, "https://example.test/v1/applications/acme/diffs:preview", strings.NewReader(valid))
	request.RemoteAddr = "203.0.113.10:12345"
	request.Header.Set("Content-Type", "text/plain")
	request.Header.Set("Authorization", bearerAuth(secret)["Authorization"])
	request.Header.Set("Idempotency-Key", ctx.NextULID().String())
	recorder := httptest.NewRecorder()
	fixture.handler.ServeHTTP(recorder, request)
	requireAPIError(t, recorder, http.StatusUnsupportedMediaType, "unsupported_media_type")

	// m2 (fix round D3): an oversized preview body is the registered 413
	// payload_too_large — not 400 validation_failed — and writes no
	// idempotency record (the size check runs before the strict decode and
	// before the idempotency lookup).
	oversized := fixture.postPreview(t, ctx, secret, "acme", valid+strings.Repeat(" ", 5000), "", ctx.NextULID().String())
	requireAPIError(t, oversized, http.StatusRequestEntityTooLarge, "payload_too_large")

	// R-D: every rejection happened BEFORE the idempotency lookup — no
	// idempotency record was written for any rejected request, and no receipt
	// row exists either.
	var count int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM idempotency_records").Scan(&count); err != nil {
		t.Fatalf("count idempotency records: %v", err)
	}
	if count != 0 {
		t.Errorf("idempotency records = %d, want 0 (strict decode and validation run before the idempotency lookup)", count)
	}
	var receiptCount int
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM receipt_records").Scan(&receiptCount); err != nil {
		t.Fatalf("count receipt records: %v", err)
	}
	if receiptCount != 0 {
		t.Errorf("receipt records = %d, want 0 (no rejection may issue a receipt)", receiptCount)
	}

	// D-2 control (fix round D3): the ABSENT-field request is valid — the
	// explicit-empty rejection above is specific to the present empty string,
	// not a broken fixture. The control executes the full flow: 200 with
	// exactly one idempotency record and one receipt row written.
	control := fixture.postPreview(t, ctx, secret, "acme", valid, "", ctx.NextULID().String())
	if control.Code != http.StatusOK {
		t.Fatalf("absent-namespaceSlug control status = %d, want 200 (body %s)", control.Code, control.Body.String())
	}
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM idempotency_records").Scan(&count); err != nil {
		t.Fatalf("count idempotency records after control: %v", err)
	}
	if count != 1 {
		t.Errorf("idempotency records after control = %d, want 1 (the absent-field control executes the full flow)", count)
	}
	if err := ctx.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM receipt_records").Scan(&receiptCount); err != nil {
		t.Fatalf("count receipt records after control: %v", err)
	}
	if receiptCount != 1 {
		t.Errorf("receipt records after control = %d, want 1", receiptCount)
	}
}

// diffReceiptsPreviewHTTPReplayAndErrorMappings proves the preview route's
// HTTP error mappings and replay contract (coordinator rulings R-I and R-D,
// recorded in ADR-0053): a same-key retry with a changed query (the limit is
// hashed verbatim) is 409 idempotency_payload_mismatch; a missing or
// malformed Idempotency-Key is 400; a fresh key with a stale declared basis
// is a recorded 409 diff_snapshot_changed whose own retry replays; an expired
// key is 410 idempotency_key_expired; unauthenticated requests are 401 and
// authenticated callers without grants are 403 permission_denied.
func diffReceiptsPreviewHTTPReplayAndErrorMappings(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsHTTPFixture(t, ctx)
	application, secret := fixture.base.setupAPIKey(t, "acme", domain.ScopeContentRead)
	fixture.seedPair(t, application.ID)
	source, target, structure := diffReceiptsHTTPBasis(t, ctx, application.ID)
	body := diffReceiptsPreviewBody(source, target, structure)
	bg := context.Background()

	// First execution.
	key := ctx.NextULID().String()
	first := fixture.postPreview(t, ctx, secret, "acme", body, "", key)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200 (body %s)", first.Code, first.Body.String())
	}

	// Same key + changed query (limit is hashed verbatim, R-D) → 409
	// idempotency_payload_mismatch, never a silent replay.
	changed := fixture.postPreview(t, ctx, secret, "acme", body, "limit=5", key)
	requireAPIError(t, changed, http.StatusConflict, "idempotency_payload_mismatch")

	// Missing Idempotency-Key → 400.
	noKey := doRequest(t, fixture.handler, http.MethodPost, "/v1/applications/acme/diffs:preview", body, bearerAuth(secret))
	requireAPIError(t, noKey, http.StatusBadRequest, "invalid_idempotency_key")

	// Malformed Idempotency-Key → 400.
	malformed := fixture.postPreview(t, ctx, secret, "acme", body, "", "not-a-ulid")
	requireAPIError(t, malformed, http.StatusBadRequest, "invalid_idempotency_key")

	// A fresh key with a stale declared basis → recorded 409
	// diff_snapshot_changed, and its own retry replays the recorded outcome.
	staleBody := diffReceiptsPreviewBody("999999", target, structure)
	staleKey := ctx.NextULID().String()
	stale := fixture.postPreview(t, ctx, secret, "acme", staleBody, "", staleKey)
	// The service's diff_snapshot_changed maps onto the already-registered
	// wire code revision_conflict (no new contract code).
	requireAPIError(t, stale, http.StatusConflict, "revision_conflict")
	if got := stale.Header().Get("Idempotency-Replayed"); got != "false" {
		t.Errorf("stale-basis Idempotency-Replayed = %q, want false on first execution", got)
	}
	staleRetry := fixture.postPreview(t, ctx, secret, "acme", staleBody, "", staleKey)
	if staleRetry.Code != http.StatusConflict {
		t.Fatalf("stale retry status = %d, want the replayed 409 (body %s)", staleRetry.Code, staleRetry.Body.String())
	}
	if got := staleRetry.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("stale retry Idempotency-Replayed = %q, want true (recorded outcomes replay)", got)
	}
	replayDocument := decodeCanonical(t, staleRetry)
	if replayDocument["kind"] != "idempotent-replay" {
		t.Errorf("stale retry kind = %v, want idempotent-replay", replayDocument["kind"])
	}

	// Unauthenticated → 401; authenticated without grants → 403.
	anonymous := doRequest(t, fixture.handler, http.MethodPost, "/v1/applications/acme/diffs:preview", body,
		withIdempotencyKey(ctx.NextULID().String()))
	requireAPIError(t, anonymous, http.StatusUnauthorized, "authentication_required")
	_, grantlessSecret := fixture.base.setupAPIKey(t, "grantless")
	grantless := fixture.postPreview(t, ctx, grantlessSecret, "grantless", body, "", ctx.NextULID().String())
	requireAPIError(t, grantless, http.StatusForbidden, "permission_denied")

	// Expired key → 410 idempotency_key_expired without re-execution (the
	// clock only moves forward from here).
	ctx.Clock.Advance(400*24*time.Hour + time.Minute)
	expired := fixture.postPreview(t, ctx, secret, "acme", body, "", key)
	requireAPIError(t, expired, http.StatusGone, "idempotency_key_expired")
	var count int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&count); err != nil {
		t.Fatalf("count receipt records: %v", err)
	}
	if count != 1 {
		t.Errorf("receipt records = %d, want exactly 1 (expiry must not re-execute)", count)
	}
}

// diffReceiptsPreviewHTTPReviewSessionReceiptEnforced proves the receipt-bound
// review session over HTTP (coordinator rulings R-F, R-N, and R-I, recorded in
// ADR-0053): the paginated value/key pages and the full export REQUIRE the
// X-I18N-Receipt capability (missing → 400 validation_failed); the receipt is
// validated read-only with the fixed 15-minute window enforced (expired → 409
// receipt_expired) and every bound field revalidated against the current
// state (moved state → 409 receipt_stale); the cursor binds the receipt
// identity and expiry (a cursor presented with a different receipt → 400); and
// cursor validation runs BEFORE authorization (an authenticated caller without
// grants presenting a malformed cursor gets the grant-independent 400, not
// 403).
func diffReceiptsPreviewHTTPReviewSessionReceiptEnforced(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsHTTPFixture(t, ctx)
	application, secret := fixture.base.setupAPIKey(t, "acme", domain.ScopeContentRead)
	fixture.seedPair(t, application.ID)
	source, target, structure := diffReceiptsHTTPBasis(t, ctx, application.ID)
	body := diffReceiptsPreviewBody(source, target, structure)
	bg := context.Background()
	pairQuery := "source=dev&target=prod"

	// Issue the review session: limit=2 forces a nextCursor over the three
	// "app"-namespace deltas plus the "admin" delta (four value deltas).
	key := ctx.NextULID().String()
	preview := fixture.postPreview(t, ctx, secret, "acme", body, "limit=2", key)
	if preview.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (body %s)", preview.Code, preview.Body.String())
	}
	document := decodeCanonical(t, preview)
	token, ok := document["receipt"].(string)
	if !ok || token == "" {
		t.Fatalf("preview receipt = %v, want the raw token on first execution", document["receipt"])
	}
	nextCursor, ok := document["nextCursor"].(string)
	if !ok || nextCursor == "" {
		t.Fatalf("preview nextCursor = %v, want a continuation cursor (limit=2 over four deltas)", document["nextCursor"])
	}
	receiptHeader := map[string]string{"X-I18N-Receipt": token}

	// The presentation routes REQUIRE the receipt.
	for _, route := range []string{"values", "keys", "export"} {
		path := "/v1/applications/acme/diffs:preview/" + route + "?" + pairQuery
		recorder := doRequest(t, fixture.handler, http.MethodGet, path, "", bearerAuth(secret))
		requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
	}

	// With the receipt, the value pages paginate within the bound snapshot.
	page1 := doRequest(t, fixture.handler, http.MethodGet,
		"/v1/applications/acme/diffs:preview/values?"+pairQuery+"&limit=2", "",
		mergeHeaders(bearerAuth(secret), receiptHeader))
	if page1.Code != http.StatusOK {
		t.Fatalf("values page 1 status = %d, want 200 (body %s)", page1.Code, page1.Body.String())
	}
	page1Document := decodeCanonical(t, page1)
	if page1Document["kind"] != "diff-preview-value-page" {
		t.Errorf("values page kind = %v, want diff-preview-value-page", page1Document["kind"])
	}
	items, ok := page1Document["items"].([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("values page items = %v, want a non-empty array", page1Document["items"])
	}
	page1Cursor, ok := page1Document["nextCursor"].(string)
	if !ok || page1Cursor == "" {
		t.Fatalf("values page 1 nextCursor = %v, want a continuation cursor", page1Document["nextCursor"])
	}

	// Page 2 with the cursor and the same receipt.
	page2 := doRequest(t, fixture.handler, http.MethodGet,
		"/v1/applications/acme/diffs:preview/values?"+pairQuery+"&limit=2&cursor="+url.QueryEscape(page1Cursor), "",
		mergeHeaders(bearerAuth(secret), receiptHeader))
	if page2.Code != http.StatusOK {
		t.Fatalf("values page 2 status = %d, want 200 (body %s)", page2.Code, page2.Body.String())
	}

	// The key pages and the full export work with the receipt.
	keys := doRequest(t, fixture.handler, http.MethodGet,
		"/v1/applications/acme/diffs:preview/keys?"+pairQuery, "",
		mergeHeaders(bearerAuth(secret), receiptHeader))
	if keys.Code != http.StatusOK {
		t.Fatalf("keys status = %d, want 200 (body %s)", keys.Code, keys.Body.String())
	}
	if kind := decodeCanonical(t, keys)["kind"]; kind != "diff-preview-key-page" {
		t.Errorf("keys kind = %v, want diff-preview-key-page", kind)
	}
	export := doRequest(t, fixture.handler, http.MethodGet,
		"/v1/applications/acme/diffs:preview/export?"+pairQuery, "",
		mergeHeaders(bearerAuth(secret), receiptHeader))
	if export.Code != http.StatusOK {
		t.Fatalf("export status = %d, want 200 (body %s)", export.Code, export.Body.String())
	}
	exportDocument := decodeCanonical(t, export)
	if exportDocument["kind"] != "diff-preview-export" {
		t.Errorf("export kind = %v, want diff-preview-export", exportDocument["kind"])
	}
	for _, field := range []string{"summary", "details", "keys", "changeSetHash"} {
		if _, ok := exportDocument[field]; !ok {
			t.Errorf("export document lacks %q", field)
		}
	}

	// A cursor presented with a DIFFERENT receipt is rejected 400 (the cursor
	// binds the receipt identity and expiry, R-F).
	otherKey := ctx.NextULID().String()
	otherPreview := fixture.postPreview(t, ctx, secret, "acme", body, "", otherKey)
	if otherPreview.Code != http.StatusOK {
		t.Fatalf("second preview status = %d, want 200 (body %s)", otherPreview.Code, otherPreview.Body.String())
	}
	otherToken := decodeCanonical(t, otherPreview)["receipt"].(string)
	foreign := doRequest(t, fixture.handler, http.MethodGet,
		"/v1/applications/acme/diffs:preview/values?"+pairQuery+"&limit=2&cursor="+url.QueryEscape(page1Cursor), "",
		mergeHeaders(bearerAuth(secret), map[string]string{"X-I18N-Receipt": otherToken}))
	requireAPIError(t, foreign, http.StatusBadRequest, "validation_failed")

	// R-N: cursor validation runs BEFORE authorization. An authenticated
	// caller holding NO grants presenting a malformed cursor gets the
	// grant-independent 400 — not a grant-dependent 403.
	_, grantlessSecret := fixture.base.setupAPIKey(t, "grantless")
	malformedCursor := doRequest(t, fixture.handler, http.MethodGet,
		"/v1/applications/acme/diffs:preview/values?"+pairQuery+"&cursor=not-a-cursor", "",
		bearerAuth(grantlessSecret))
	requireAPIError(t, malformedCursor, http.StatusBadRequest, "validation_failed")
	// …while the same caller without a cursor reaches the gate and is denied.
	noCursor := doRequest(t, fixture.handler, http.MethodGet,
		"/v1/applications/acme/diffs:preview/values?"+pairQuery, "",
		mergeHeaders(bearerAuth(grantlessSecret), receiptHeader))
	requireAPIError(t, noCursor, http.StatusForbidden, "permission_denied")

	// A moved state invalidates the receipt: 409 receipt_stale.
	if _, err := fixture.store.PutValue(bg, application.ID, "prod", "app", "shared", "en", "moved"); err != nil {
		t.Fatalf("move state: %v", err)
	}
	moved := doRequest(t, fixture.handler, http.MethodGet,
		"/v1/applications/acme/diffs:preview/values?"+pairQuery, "",
		mergeHeaders(bearerAuth(secret), receiptHeader))
	requireAPIError(t, moved, http.StatusConflict, "receipt_stale")

	// A fresh session against the current state, then the fixed 15-minute
	// window: past expiry the same presentation is 409 receipt_expired.
	freshSource, freshTarget, freshStructure := diffReceiptsHTTPBasis(t, ctx, application.ID)
	freshBody := diffReceiptsPreviewBody(freshSource, freshTarget, freshStructure)
	freshPreview := fixture.postPreview(t, ctx, secret, "acme", freshBody, "", ctx.NextULID().String())
	if freshPreview.Code != http.StatusOK {
		t.Fatalf("fresh preview status = %d, want 200 (body %s)", freshPreview.Code, freshPreview.Body.String())
	}
	freshToken := decodeCanonical(t, freshPreview)["receipt"].(string)
	ctx.Clock.Advance(receipts.Validity + time.Minute)
	expired := doRequest(t, fixture.handler, http.MethodGet,
		"/v1/applications/acme/diffs:preview/values?"+pairQuery, "",
		mergeHeaders(bearerAuth(secret), map[string]string{"X-I18N-Receipt": freshToken}))
	requireAPIError(t, expired, http.StatusConflict, "receipt_expired")
	// The read-only check never consumed the receipt: the metadata row
	// survives with consumed_at NULL.
	var consumed *string
	if err := ctx.DB.QueryRowContext(bg, ctx.Rebind("SELECT consumed_at FROM receipt_records WHERE token_hash = ?"), receipts.HashToken(freshToken)).Scan(&consumed); err != nil {
		t.Fatalf("read receipt row: %v", err)
	}
	if consumed != nil {
		t.Errorf("receipt consumed_at = %v, want NULL (review presentations validate read-only and never consume)", *consumed)
	}
}

// diffReceiptsPreviewHTTPNamespaceFilterAndOrderDesc proves the registered
// namespaceSlug filter and order=desc over HTTP (coordinator rulings R-H and
// R-I, recorded in ADR-0053): the namespace filter narrows the diff scope to
// one namespace (an unknown namespace is 400), and order=desc reverses the
// deterministic pagination order against the ascending default.
func diffReceiptsPreviewHTTPNamespaceFilterAndOrderDesc(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsHTTPFixture(t, ctx)
	application, secret := fixture.base.setupAPIKey(t, "acme", domain.ScopeContentRead)
	fixture.seedPair(t, application.ID)
	source, target, structure := diffReceiptsHTTPBasis(t, ctx, application.ID)

	// The namespace filter narrows the diff scope: only "app" details.
	filteredBody := fmt.Sprintf(`{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod",`+
		`"sourceContentRevision":%q,"targetContentRevision":%q,"structureRevision":%q,"namespaceSlug":"app"}`,
		source, target, structure)
	filtered := fixture.postPreview(t, ctx, secret, "acme", filteredBody, "", ctx.NextULID().String())
	if filtered.Code != http.StatusOK {
		t.Fatalf("filtered preview status = %d, want 200 (body %s)", filtered.Code, filtered.Body.String())
	}
	filteredDocument := decodeCanonical(t, filtered)
	details, ok := filteredDocument["details"].([]any)
	if !ok || len(details) == 0 {
		t.Fatalf("filtered details = %v, want a non-empty array", filteredDocument["details"])
	}
	for _, item := range details {
		detail := item.(map[string]any)
		if detail["namespaceSlug"] != "app" {
			t.Errorf("filtered detail namespaceSlug = %v, want only \"app\"", detail["namespaceSlug"])
		}
	}
	// The filtered hash binds the namespaceSlug field verbatim (R-D).
	namespaceSlug := "app"
	expected := diffReceiptsExpectedPreviewHash(t, "acme", source, target, structure, &namespaceSlug, map[string][]string{}, "")
	if got := filtered.Header().Get("Idempotency-Payload-Hash"); got != expected {
		t.Errorf("filtered Idempotency-Payload-Hash = %s, want the independently recomputed %s (namespaceSlug hashed verbatim)", got, expected)
	}

	// An unknown namespace filter is a grant-independent 400.
	unknownBody := fmt.Sprintf(`{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod",`+
		`"sourceContentRevision":%q,"targetContentRevision":%q,"structureRevision":%q,"namespaceSlug":"nope"}`,
		source, target, structure)
	unknown := fixture.postPreview(t, ctx, secret, "acme", unknownBody, "", ctx.NextULID().String())
	requireAPIError(t, unknown, http.StatusBadRequest, "validation_failed")

	// order=desc reverses the deterministic pagination order.
	body := diffReceiptsPreviewBody(source, target, structure)
	ascending := fixture.postPreview(t, ctx, secret, "acme", body, "", ctx.NextULID().String())
	if ascending.Code != http.StatusOK {
		t.Fatalf("ascending preview status = %d, want 200 (body %s)", ascending.Code, ascending.Body.String())
	}
	descending := fixture.postPreview(t, ctx, secret, "acme", body, "order=desc", ctx.NextULID().String())
	if descending.Code != http.StatusOK {
		t.Fatalf("descending preview status = %d, want 200 (body %s)", descending.Code, descending.Body.String())
	}
	ascKeys := diffReceiptsDetailKeys(t, decodeCanonical(t, ascending))
	descKeys := diffReceiptsDetailKeys(t, decodeCanonical(t, descending))
	if len(ascKeys) != len(descKeys) || len(ascKeys) == 0 {
		t.Fatalf("ascending %v vs descending %v detail keys, want the same non-empty set", ascKeys, descKeys)
	}
	for i := range ascKeys {
		if ascKeys[i] != descKeys[len(descKeys)-1-i] {
			t.Fatalf("order=desc did not reverse the deterministic order: asc %v vs desc %v", ascKeys, descKeys)
		}
	}
	// The order parameter is hashed verbatim (R-D): the two requests produce
	// different payload hashes.
	ascHash := ascending.Header().Get("Idempotency-Payload-Hash")
	descHash := descending.Header().Get("Idempotency-Payload-Hash")
	if ascHash == descHash {
		t.Errorf("order=desc produced the identical payload hash %s — the order parameter must be hashed verbatim", ascHash)
	}
}

// diffReceiptsDetailKeys renders the (namespaceSlug, translationKey) sequence
// of one preview document's details for order comparison.
func diffReceiptsDetailKeys(t *testing.T, document map[string]any) []string {
	t.Helper()
	details, ok := document["details"].([]any)
	if !ok {
		t.Fatalf("details = %v, want an array", document["details"])
	}
	keys := make([]string, 0, len(details))
	for _, item := range details {
		detail := item.(map[string]any)
		keys = append(keys, detail["namespaceSlug"].(string)+"/"+detail["translationKey"].(string))
	}
	return keys
}

// diffReceiptsPreviewHTTPAdmissionControlsEnforced proves the R-O (SEC-004)
// admission controls at route level (fix round D3, ruling D-4), through the
// fixture whose handler wires the overload options exactly as the production
// composition root wires them (cmd/server/api.go:269-289):
//   - (a) a saturated concurrency semaphore answers 503 overloaded with
//     Retry-After BEFORE any validation or idempotency lookup — zero
//     idempotency records and zero receipt rows are written;
//   - (b) an exhausted per-subject rate bucket answers 429 rate_limited with
//     Retry-After after authorization and before any storage access — zero
//     NEW records are written — and the bucket recovers when the manual
//     clock advances (control);
//   - (c) a context canceled inside the compute window (via the
//     after-snapshot-read hook) aborts the preview WITHOUT issuing a receipt:
//     no idempotency record and no receipt row is written, and the
//     service-level companion proves the RAW context cancellation propagates
//     out of the compute phase (not a mapped service error) — which is what
//     pins the compute-phase cancellation check itself.
//
// All codes/statuses match docs/contract/error-codes-v1.json exactly:
// overloaded = 503 retryable with Retry-After; rate_limited = 429 retryable
// with Retry-After.
func diffReceiptsPreviewHTTPAdmissionControlsEnforced(t *testing.T, ctx *Context) {
	bg := context.Background()
	countRows := func(table string) int {
		t.Helper()
		var count int
		if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return count
	}

	// The hook fires inside the compute window (after the snapshot-read
	// transaction commits, before the diff computation) on every phase-B
	// preview through this fixture; hookCancel is armed only for leg (c).
	// Everything runs synchronously on the test goroutine.
	var hookCancel context.CancelFunc
	hookFired := false
	fixture := newDiffReceiptsHTTPFixtureWithHook(t, ctx, func(context.Context) {
		hookFired = true
		if hookCancel != nil {
			hookCancel()
		}
	})
	application := fixture.base.setupApp(t, "acme")
	keyID, secret := fixture.base.createAPIKey(t, application.ID, "admission")
	fixture.base.grantAPIKeyAll(t, application.ID, keyID, domain.ScopeContentRead)
	fixture.seedPair(t, application.ID)
	source, target, structure := diffReceiptsHTTPBasis(t, ctx, application.ID)
	body := diffReceiptsPreviewBody(source, target, structure)
	subject := authz.Subject{Kind: authz.SubjectAPIKey, ID: keyID}.String()

	// --- (a) saturated semaphore → 503 overloaded + Retry-After ---
	// Drain every slot through the fixture's own semaphore instance — the same
	// instance the handler acquired — so the next request finds the gate
	// saturated. Deterministic: no concurrency, no wall clock.
	for i := 0; i < fixture.exportSemaphore.Capacity(); i++ {
		if !fixture.exportSemaphore.Acquire() {
			t.Fatalf("semaphore slot %d of %d: Acquire failed before saturation", i, fixture.exportSemaphore.Capacity())
		}
	}
	saturated := fixture.postPreview(t, ctx, secret, "acme", body, "", ctx.NextULID().String())
	envelope := requireAPIError(t, saturated, http.StatusServiceUnavailable, "overloaded")
	if !envelope.Error.Retryable {
		t.Errorf("overloaded retryable = false, want true (registered retryable)")
	}
	wantRetryAfter := strconv.Itoa(config.DefaultOverloadRetryAfterSeconds)
	if got := saturated.Header().Get("Retry-After"); got != wantRetryAfter {
		t.Errorf("Retry-After header = %q, want %s", got, wantRetryAfter)
	}
	if envelope.Error.RetryAfterSeconds != config.DefaultOverloadRetryAfterSeconds {
		t.Errorf("retryAfterSeconds = %d, want %d", envelope.Error.RetryAfterSeconds, config.DefaultOverloadRetryAfterSeconds)
	}
	if got := countRows("idempotency_records"); got != 0 {
		t.Errorf("idempotency records = %d, want 0 (the semaphore gate sheds before any lookup)", got)
	}
	if got := countRows("receipt_records"); got != 0 {
		t.Errorf("receipt records = %d, want 0 (the semaphore gate sheds before issuance)", got)
	}
	// Release every slot: the same request must now succeed — the control
	// proving the 503 came from saturation, not a broken fixture.
	for i := 0; i < fixture.exportSemaphore.Capacity(); i++ {
		fixture.exportSemaphore.Release()
	}
	control := fixture.postPreview(t, ctx, secret, "acme", body, "", ctx.NextULID().String())
	if control.Code != http.StatusOK {
		t.Fatalf("post-release control status = %d, want 200 (body %s)", control.Code, control.Body.String())
	}
	if got := countRows("idempotency_records"); got != 1 {
		t.Fatalf("idempotency records after control = %d, want 1", got)
	}
	if got := countRows("receipt_records"); got != 1 {
		t.Fatalf("receipt records after control = %d, want 1", got)
	}

	// --- (b) exhausted rate bucket → 429 rate_limited + Retry-After ---
	// Drain the subject's bucket through the fixture's own manager instance
	// until it refuses (the bucket started full at the production burst and
	// earlier legs consumed some tokens); the manual clock is frozen, so no
	// token refills unless the case advances it.
	drained := 0
	for fixture.exportRateLimit.Allow(subject) {
		drained++
		if drained > config.DefaultOverloadExportPerSubjectBurst {
			t.Fatalf("rate bucket never exhausted after %d drains", drained)
		}
	}
	exhausted := fixture.postPreview(t, ctx, secret, "acme", body, "", ctx.NextULID().String())
	envelope = requireAPIError(t, exhausted, http.StatusTooManyRequests, "rate_limited")
	if !envelope.Error.Retryable {
		t.Errorf("rate_limited retryable = false, want true (registered retryable)")
	}
	if got := exhausted.Header().Get("Retry-After"); got != wantRetryAfter {
		t.Errorf("Retry-After header = %q, want %s", got, wantRetryAfter)
	}
	if envelope.Error.RetryAfterSeconds != config.DefaultOverloadRetryAfterSeconds {
		t.Errorf("retryAfterSeconds = %d, want %d", envelope.Error.RetryAfterSeconds, config.DefaultOverloadRetryAfterSeconds)
	}
	if got := countRows("idempotency_records"); got != 1 {
		t.Errorf("idempotency records = %d, want 1 (the rate gate sheds after authorization, before any storage access — zero NEW records)", got)
	}
	if got := countRows("receipt_records"); got != 1 {
		t.Errorf("receipt records = %d, want 1 (zero NEW rows)", got)
	}
	// Control: advancing the manual clock by one second refills the bucket
	// (perSecond tokens), and the same request succeeds again — proving the
	// 429 came from exhaustion, not a broken fixture.
	ctx.Clock.Advance(time.Second)
	recovered := fixture.postPreview(t, ctx, secret, "acme", body, "", ctx.NextULID().String())
	if recovered.Code != http.StatusOK {
		t.Fatalf("post-refill control status = %d, want 200 (body %s)", recovered.Code, recovered.Body.String())
	}
	if got := countRows("idempotency_records"); got != 2 {
		t.Fatalf("idempotency records after refill control = %d, want 2", got)
	}
	if got := countRows("receipt_records"); got != 2 {
		t.Fatalf("receipt records after refill control = %d, want 2", got)
	}

	// --- (c) canceled context mid-computation aborts WITHOUT a receipt ---
	// Arm the hook to cancel the request context inside the compute window,
	// then drive the route with a cancelable request context.
	hookFired = false
	reqCtx, cancel := context.WithCancel(bg)
	hookCancel = cancel
	defer cancel()
	request := httptest.NewRequestWithContext(reqCtx, http.MethodPost,
		"https://example.test/v1/applications/acme/diffs:preview", strings.NewReader(body))
	request.RemoteAddr = "203.0.113.10:12345"
	request.Header.Set("Content-Type", "application/json")
	for name, value := range mergeHeaders(bearerAuth(secret), withIdempotencyKey(ctx.NextULID().String())) {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	fixture.handler.ServeHTTP(recorder, request)
	if !hookFired {
		t.Fatalf("the after-snapshot-read hook never fired — the request never reached the compute window")
	}
	// The abort surfaces as the registered 500 internal_error mapping of the
	// raw unclassified cancellation (a real client has canceled and gone away;
	// pinning the mapping documents the server-side behavior).
	requireAPIError(t, recorder, http.StatusInternalServerError, "internal_error")
	// No idempotency record and no receipt row: the compute-phase cancellation
	// check fired BEFORE the idempotency primitive was entered.
	if got := countRows("idempotency_records"); got != 2 {
		t.Errorf("idempotency records = %d, want 2 (the aborted preview wrote none)", got)
	}
	if got := countRows("receipt_records"); got != 2 {
		t.Errorf("receipt records = %d, want 2 (the aborted preview issued none)", got)
	}

	// Service-level companion proving the compute-phase cancellation check
	// itself fired: the abort must propagate the RAW context cancellation out
	// of the compute phase — not a mapped *translations.Error, which is what
	// the idempotency primitive's error mapping would produce if the compute
	// check were absent and the abort surfaced downstream inside DoTx.
	hookFired = false
	svcCtx, svcCancel := context.WithCancel(bg)
	hookCancel = svcCancel
	defer svcCancel()
	actor := translations.Actor{Subject: authz.Subject{Kind: authz.SubjectAPIKey, ID: keyID}}
	_, err := fixture.service.PreviewDiff(svcCtx, actor, translations.PreviewDiffCommand{
		ApplicationSlug:               "acme",
		SourceEnvironmentSlug:         "dev",
		TargetEnvironmentSlug:         "prod",
		IdempotencyKey:                ctx.NextULID().String(),
		ExpectedSourceContentRevision: source,
		ExpectedTargetContentRevision: target,
		ExpectedStructureRevision:     structure,
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("service-level abort error = %v, want the raw context.Canceled from the compute-phase check", err)
	}
	var svcErr *translations.Error
	if errors.As(err, &svcErr) {
		t.Errorf("service-level abort returned a mapped service error (status %d code %s); want the raw context cancellation — the compute-phase check must fire before the idempotency primitive", svcErr.Status, svcErr.Code)
	}
	if !hookFired {
		t.Errorf("service-level companion: the after-snapshot-read hook never fired")
	}
	if got := countRows("idempotency_records"); got != 2 {
		t.Errorf("idempotency records after service-level companion = %d, want 2", got)
	}
	if got := countRows("receipt_records"); got != 2 {
		t.Errorf("receipt records after service-level companion = %d, want 2", got)
	}
}

// diffReceiptsPreviewHTTPCursorRouteFamilyBinding proves the D-3 cursor
// route-family rule at route level (fix round D3): the two route families
// share one cursor format, so the family rule keeps the receipt contract
// enforceable —
//   - a receipt-bound cursor (issued by POST diffs:preview) presented to a
//     receipt-less P4-002 route (GET diffs/values) is 400 validation_failed —
//     with OR without the X-I18N-Receipt header (the rule keys on the ROUTE
//     family, not the header);
//   - a receipt-less P4-002 cursor (issued by GET diffs/values) presented to
//     a receipt-bound review route (GET diffs:preview/values) WITH the
//     matching receipt is 400 validation_failed;
//   - the receipt-bound cursor with its matching X-I18N-Receipt on a review
//     route is 200 (the positive control).
//
// All rejections are the registered 400 validation_failed, grant-independent
// (cursor validation runs before authorization, R-N).
func diffReceiptsPreviewHTTPCursorRouteFamilyBinding(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsHTTPFixture(t, ctx)
	application, secret := fixture.base.setupAPIKey(t, "acme", domain.ScopeContentRead)
	fixture.seedPair(t, application.ID)
	source, target, structure := diffReceiptsHTTPBasis(t, ctx, application.ID)
	body := diffReceiptsPreviewBody(source, target, structure)
	pairQuery := "source=dev&target=prod"

	// Issue a review session whose first page carries a receipt-bound cursor
	// (limit=2 over the four seeded value deltas forces a continuation).
	preview := fixture.postPreview(t, ctx, secret, "acme", body, "limit=2", ctx.NextULID().String())
	if preview.Code != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (body %s)", preview.Code, preview.Body.String())
	}
	document := decodeCanonical(t, preview)
	token, ok := document["receipt"].(string)
	if !ok || token == "" {
		t.Fatalf("preview receipt = %v, want the raw token on first execution", document["receipt"])
	}
	receiptBoundCursor, ok := document["nextCursor"].(string)
	if !ok || receiptBoundCursor == "" {
		t.Fatalf("preview nextCursor = %v, want a receipt-bound continuation cursor", document["nextCursor"])
	}
	receiptHeader := map[string]string{"X-I18N-Receipt": token}

	// (1) The receipt-bound cursor presented to the receipt-less P4-002 route
	// → 400. The cursor's query identity (kind values, acme, dev→prod, no
	// order, no namespace filter) matches this request exactly, so the family
	// rule — not an identity mismatch — is what rejects it.
	p4002Path := "/v1/applications/acme/diffs/values?" + pairQuery + "&limit=2&cursor=" + url.QueryEscape(receiptBoundCursor)
	toP4002 := doRequest(t, fixture.handler, http.MethodGet, p4002Path, "", bearerAuth(secret))
	requireAPIError(t, toP4002, http.StatusBadRequest, "validation_failed")

	// (1b) Even WITH the matching receipt header presented, the P4-002 route
	// remains the receipt-less family — the rule keys on the route, not the
	// header — so the receipt-bound cursor is still rejected.
	toP4002WithHeader := doRequest(t, fixture.handler, http.MethodGet, p4002Path, "",
		mergeHeaders(bearerAuth(secret), receiptHeader))
	requireAPIError(t, toP4002WithHeader, http.StatusBadRequest, "validation_failed")

	// (2) A receipt-less P4-002 cursor presented to the review route WITH the
	// matching receipt → 400. First obtain the P4-002 cursor from the
	// receipt-less route itself (its own family's cursor, unchanged).
	p4002Page := doRequest(t, fixture.handler, http.MethodGet,
		"/v1/applications/acme/diffs/values?"+pairQuery+"&limit=2", "", bearerAuth(secret))
	if p4002Page.Code != http.StatusOK {
		t.Fatalf("P4-002 values page status = %d, want 200 (body %s)", p4002Page.Code, p4002Page.Body.String())
	}
	p4002Cursor, ok := decodeCanonical(t, p4002Page)["nextCursor"].(string)
	if !ok || p4002Cursor == "" {
		t.Fatalf("P4-002 nextCursor = %v, want a receipt-less continuation cursor", decodeCanonical(t, p4002Page)["nextCursor"])
	}
	reviewPath := "/v1/applications/acme/diffs:preview/values?" + pairQuery + "&limit=2&cursor=" + url.QueryEscape(p4002Cursor)
	toReview := doRequest(t, fixture.handler, http.MethodGet, reviewPath, "",
		mergeHeaders(bearerAuth(secret), receiptHeader))
	requireAPIError(t, toReview, http.StatusBadRequest, "validation_failed")

	// (3) Positive control: the receipt-bound cursor with its matching
	// X-I18N-Receipt on the review route → 200.
	okPath := "/v1/applications/acme/diffs:preview/values?" + pairQuery + "&limit=2&cursor=" + url.QueryEscape(receiptBoundCursor)
	okPage := doRequest(t, fixture.handler, http.MethodGet, okPath, "",
		mergeHeaders(bearerAuth(secret), receiptHeader))
	if okPage.Code != http.StatusOK {
		t.Fatalf("matching cursor+receipt on review route status = %d, want 200 (body %s)", okPage.Code, okPage.Body.String())
	}
	if kind := decodeCanonical(t, okPage)["kind"]; kind != "diff-preview-value-page" {
		t.Errorf("review page kind = %v, want diff-preview-value-page", kind)
	}
}

// diffReceiptsPreviewHTTPLimitSpellingPayloadHash proves the m3 exact-string
// limit hashing at route level (fix round D3): the registered envelope
// algorithm hashes the query as EXACT string values, so wire-distinct
// spellings of the same numeric limit produce different payload hashes —
//   - ?limit=007 and ?limit=7 answer 200 with DIFFERENT Idempotency-Payload-Hash
//     values, each matching the independent recomputation over the exact wire
//     spelling;
//   - a same-key retry across spellings is 409 idempotency_payload_mismatch;
//   - a same-key same-spelling retry replays (Idempotency-Replayed: true).
func diffReceiptsPreviewHTTPLimitSpellingPayloadHash(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsHTTPFixture(t, ctx)
	application, secret := fixture.base.setupAPIKey(t, "acme", domain.ScopeContentRead)
	fixture.seedPair(t, application.ID)
	source, target, structure := diffReceiptsHTTPBasis(t, ctx, application.ID)
	body := diffReceiptsPreviewBody(source, target, structure)

	// Two wire-distinct spellings of the same numeric limit (Atoi accepts
	// both) must hash differently and match the independent recomputation
	// over the EXACT wire spelling.
	padded := fixture.postPreview(t, ctx, secret, "acme", body, "limit=007", ctx.NextULID().String())
	if padded.Code != http.StatusOK {
		t.Fatalf("limit=007 status = %d, want 200 (body %s)", padded.Code, padded.Body.String())
	}
	plain := fixture.postPreview(t, ctx, secret, "acme", body, "limit=7", ctx.NextULID().String())
	if plain.Code != http.StatusOK {
		t.Fatalf("limit=7 status = %d, want 200 (body %s)", plain.Code, plain.Body.String())
	}
	paddedHash := padded.Header().Get("Idempotency-Payload-Hash")
	plainHash := plain.Header().Get("Idempotency-Payload-Hash")
	if paddedHash == "" || plainHash == "" {
		t.Fatalf("payload hashes = %q / %q, want both present", paddedHash, plainHash)
	}
	if paddedHash == plainHash {
		t.Errorf("?limit=007 and ?limit=7 produced the identical payload hash %s — the exact wire spelling must be hashed", paddedHash)
	}
	expectedPadded := diffReceiptsExpectedPreviewHash(t, "acme", source, target, structure, nil,
		map[string][]string{"limit": {"007"}}, "")
	if paddedHash != expectedPadded {
		t.Errorf("limit=007 payload hash = %s, want the independently recomputed %s (exact spelling \"007\")", paddedHash, expectedPadded)
	}
	expectedPlain := diffReceiptsExpectedPreviewHash(t, "acme", source, target, structure, nil,
		map[string][]string{"limit": {"7"}}, "")
	if plainHash != expectedPlain {
		t.Errorf("limit=7 payload hash = %s, want the independently recomputed %s (exact spelling \"7\")", plainHash, expectedPlain)
	}

	// Same key + different spelling → 409 idempotency_payload_mismatch.
	key := ctx.NextULID().String()
	first := fixture.postPreview(t, ctx, secret, "acme", body, "limit=007", key)
	if first.Code != http.StatusOK {
		t.Fatalf("first execution status = %d, want 200 (body %s)", first.Code, first.Body.String())
	}
	crossSpelling := fixture.postPreview(t, ctx, secret, "acme", body, "limit=7", key)
	requireAPIError(t, crossSpelling, http.StatusConflict, "idempotency_payload_mismatch")

	// Same key + same spelling → replay of the original result.
	sameSpelling := fixture.postPreview(t, ctx, secret, "acme", body, "limit=007", key)
	if sameSpelling.Code != http.StatusOK {
		t.Fatalf("same-spelling retry status = %d, want the replayed 200 (body %s)", sameSpelling.Code, sameSpelling.Body.String())
	}
	if got := sameSpelling.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("same-spelling retry Idempotency-Replayed = %q, want true", got)
	}
	if got := sameSpelling.Header().Get("Idempotency-Payload-Hash"); got != first.Header().Get("Idempotency-Payload-Hash") {
		t.Errorf("same-spelling retry payload hash = %s, want the original %s", got, first.Header().Get("Idempotency-Payload-Hash"))
	}
}

// diffReceiptsDeclaredRevisionBasisSkipsContentReads proves the R-Q cost half
// (fix round D3, ruling m22): a stale declared revision basis is a recorded
// 409 that performs ZERO content reads — the preview never enters the phase-B
// one-snapshot content read. Two complementary proofs:
//   - Behavioral, on BOTH backends: the PreviewAfterSnapshotReadHook (which
//     fires only after the phase-B content reads commit) never fires for a
//     stale-basis preview while it fires for a matching-basis control; the
//     stale preview is a recorded 409 diff_snapshot_changed with zero new
//     receipt rows, and its own retry replays the recorded outcome.
//   - Statement-count, on the SQLITE leg: driver-level instrumentation at the
//     database/sql Prepare seam (the pattern of
//     internal/api/translationapi/export_statement_count_test.go) over a full
//     preview stack on an isolated database opened through a counting driver
//     proves the stale-basis preview executes ZERO
//     translation_keys/translation_values statements while the matching-basis
//     control performs content reads — proving both the skip and the
//     instrument. The PostgreSQL leg runs the behavioral half only: the pgx
//     stdlib connector offers no driver-name seam for suite-level wrapping
//     (the R-P SQLite-only-instrumentation precedent); the remainder is
//     logged under NEEDS COORDINATOR in .tmp/FIX-D3-DECISIONS.md.
func diffReceiptsDeclaredRevisionBasisSkipsContentReads(t *testing.T, ctx *Context) {
	bg := context.Background()

	// ---- behavioral half (both backends) ----
	hookFired := false
	fixture := newDiffReceiptsServiceFixtureWithHook(t, ctx, func(context.Context) { hookFired = true })
	application := fixture.crud.createApplication(t, "acme")
	fixture.crud.buildStructure(t, application.ID)
	user := fixture.crud.createUser(t, "reviewer@example.com")
	fixture.crud.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)
	diffReceiptsSeedPair(t, fixture, application.ID)

	probe, err := fixture.service.DiffEnvironments(bg, actor, translations.DiffCommand{
		ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("DiffEnvironments: %v", err)
	}
	basis := translations.PreviewDiffCommand{
		ApplicationSlug:               application.Slug,
		SourceEnvironmentSlug:         "dev",
		TargetEnvironmentSlug:         "prod",
		ExpectedSourceContentRevision: probe.SourceVector.ContentRevision,
		ExpectedTargetContentRevision: probe.TargetVector.ContentRevision,
		ExpectedStructureRevision:     probe.TargetVector.StructureRevision,
	}
	countReceiptRows := func() int {
		t.Helper()
		var count int
		if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&count); err != nil {
			t.Fatalf("count receipt records: %v", err)
		}
		return count
	}

	// Control: a matching declared basis enters phase B — the hook fires and
	// a receipt is issued.
	hookFired = false
	matching := basis
	matching.IdempotencyKey = ctx.NextULID().String()
	first, err := fixture.service.PreviewDiff(bg, actor, matching)
	if err != nil {
		t.Fatalf("PreviewDiff(matching basis): %v", err)
	}
	if first.Status != 200 {
		t.Fatalf("matching-basis status = %d, want 200", first.Status)
	}
	if !hookFired {
		t.Fatalf("matching-basis control: the after-snapshot-read hook never fired — the control did not enter phase B")
	}

	// Move the state past the declared basis with a REAL edit.
	if _, err := fixture.crud.translations.PutValue(bg, application.ID, "prod", "app", "shared", "en", "moved"); err != nil {
		t.Fatalf("edit target: %v", err)
	}

	// Stale declared basis: recorded 409, the hook NEVER fires (the phase-B
	// content read is never entered), zero new receipt rows, and the own
	// retry replays the recorded outcome.
	rowsBefore := countReceiptRows()
	hookFired = false
	stale := basis
	stale.IdempotencyKey = ctx.NextULID().String()
	staleResult, err := fixture.service.PreviewDiff(bg, actor, stale)
	if err != nil {
		t.Fatalf("PreviewDiff(stale basis): %v", err)
	}
	if staleResult.Status != 409 || staleResult.Code != translations.CodeDiffSnapshotChanged {
		t.Fatalf("stale basis = %+v, want recorded 409 %s", staleResult, translations.CodeDiffSnapshotChanged)
	}
	if hookFired {
		t.Errorf("stale declared basis entered the phase-B content read (the after-snapshot-read hook fired) — R-Q requires zero content reads")
	}
	if got := countReceiptRows(); got != rowsBefore {
		t.Errorf("receipt rows = %d, want %d (a stale basis issues no receipt)", got, rowsBefore)
	}
	staleRetry, err := fixture.service.PreviewDiff(bg, actor, stale)
	if err != nil {
		t.Fatalf("PreviewDiff(stale retry): %v", err)
	}
	if !staleRetry.Replayed || staleRetry.Status != 409 {
		t.Errorf("stale retry = %+v, want replayed 409", staleRetry)
	}

	// ---- statement-count half (SQLite leg only) ----
	if ctx.Backend == storage.BackendSQLite {
		diffReceiptsDeclaredBasisStatementCount(t, ctx)
	}
}

// diffReceiptsStatementCounter accumulates driver-level statement counts at
// the database/sql Prepare seam: the modernc.org/sqlite connection implements
// neither driver.ExecerContext nor driver.QueryerContext, so database/sql
// reaches every logical statement — inside or outside a transaction — through
// exactly one Prepare call (the pattern of
// internal/api/translationapi/export_statement_count_test.go). content counts
// the statements that read the translation_keys or translation_values tables.
type diffReceiptsStatementCounter struct {
	total   atomic.Int64
	content atomic.Int64
}

func (c *diffReceiptsStatementCounter) reset() {
	c.total.Store(0)
	c.content.Store(0)
}

// diffReceiptsCountingDriver delegates to a real modernc sqlite Driver and
// wraps every connection it opens.
type diffReceiptsCountingDriver struct {
	inner   driver.Driver
	counter *diffReceiptsStatementCounter
}

func (d *diffReceiptsCountingDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &diffReceiptsCountingConn{inner: conn, counter: d.counter}, nil
}

// diffReceiptsCountingConn wraps one driver connection. database/sql never
// uses a connection concurrently, so the counting is exact.
type diffReceiptsCountingConn struct {
	inner   driver.Conn
	counter *diffReceiptsStatementCounter
}

// Prepare is the single statement count point (see the counter comment).
func (c *diffReceiptsCountingConn) Prepare(query string) (driver.Stmt, error) {
	c.counter.total.Add(1)
	if strings.Contains(query, "translation_keys") || strings.Contains(query, "translation_values") {
		c.counter.content.Add(1)
	}
	return c.inner.Prepare(query)
}

func (c *diffReceiptsCountingConn) Close() error { return c.inner.Close() }

func (c *diffReceiptsCountingConn) Begin() (driver.Tx, error) { return c.inner.Begin() }

// BeginTx delegates to the inner connection's ConnBeginTx so isolation and
// read-only options behave exactly as they do on the unwrapped driver.
func (c *diffReceiptsCountingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.inner.(driver.ConnBeginTx)
	if !ok {
		return c.Begin()
	}
	return beginner.BeginTx(ctx, opts)
}

// ResetSession preserves the inner connection's session-reset behavior on
// pool reuse.
func (c *diffReceiptsCountingConn) ResetSession(ctx context.Context) error {
	if resetter, ok := c.inner.(driver.SessionResetter); ok {
		return resetter.ResetSession(ctx)
	}
	return nil
}

// Ping preserves the inner connection's ping behavior (not counted: it is
// not a statement).
func (c *diffReceiptsCountingConn) Ping(ctx context.Context) error {
	if pinger, ok := c.inner.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

var (
	diffReceiptsCountingDriverMu sync.Mutex
	diffReceiptsCountingDriverN  int
)

// registerDiffReceiptsCountingDriver registers a fresh counting driver under
// a unique name and returns the name for storage.Config.DriverName.
func registerDiffReceiptsCountingDriver(t testing.TB, counter *diffReceiptsStatementCounter) string {
	t.Helper()
	diffReceiptsCountingDriverMu.Lock()
	defer diffReceiptsCountingDriverMu.Unlock()
	diffReceiptsCountingDriverN++
	name := fmt.Sprintf("sqlite-diff-receipts-count-%d", diffReceiptsCountingDriverN)
	sql.Register(name, &diffReceiptsCountingDriver{inner: &moderncsqlite.Driver{}, counter: counter})
	return name
}

// diffReceiptsDeclaredBasisStatementCount proves the R-Q cost half by direct
// statement counting on the SQLite leg (fix round D3, ruling m22): a full
// preview stack over an isolated database opened through the counting driver
// executes ZERO translation_keys/translation_values statements for a stale
// declared basis, while the matching-basis control performs content reads.
func diffReceiptsDeclaredBasisStatementCount(t *testing.T, ctx *Context) {
	bg := context.Background()
	counter := &diffReceiptsStatementCounter{}
	driverName := registerDiffReceiptsCountingDriver(t, counter)
	handle, err := storage.OpenIsolated(bg, storage.Config{
		Backend:    storage.BackendSQLite,
		Directory:  t.TempDir(),
		DriverName: driverName,
	}, sqlite.Opener{})
	if err != nil {
		t.Fatalf("open isolated counting database: %v", err)
	}
	t.Cleanup(func() {
		if err := handle.CloseContext(context.Background()); err != nil {
			t.Errorf("close counting database: %v", err)
		}
	})
	db := handle.DB
	if err := migrations.Migrate(bg, db, storage.BackendSQLite); err != nil {
		t.Fatalf("apply production migrations to counting database: %v", err)
	}

	// The full preview stack over the counting database — the same
	// composition newCRUDFixture builds over the leg database.
	newID := func() (string, error) { return ctx.ULIDs.NewULIDString() }
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(newID),
	}
	users := identity.NewUserStore(db, storage.BackendSQLite,
		identity.WithUserClock(ctx.Clock.Now),
		identity.WithUserIDGenerator(newID))
	lookup := suiteUserDirectory{store: users}
	applications := domain.NewApplicationStore(db, storage.BackendSQLite, storeOptions...)
	grants := domain.NewGrantStore(db, storage.BackendSQLite, lookup, storeOptions...)
	languages := domain.NewLanguageStore(db, storage.BackendSQLite, loadSuiteCatalog(t), storeOptions...)
	namespaces := domain.NewNamespaceStore(db, storage.BackendSQLite, storeOptions...)
	environments := domain.NewEnvironmentStore(db, storage.BackendSQLite, storeOptions...)
	translationStore := domain.NewTranslationStore(db, storage.BackendSQLite, storeOptions...)
	engine := authz.NewEngine(
		authz.NewDomainGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(ctx.Clock.Now),
	)
	idem, err := idempotency.NewService(db, storage.BackendSQLite, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(ctx.Clock.Now),
		idempotency.WithServiceSleep(ctx.Clock.Sleep))
	if err != nil {
		t.Fatalf("NewService(idempotency): %v", err)
	}
	receiptService, err := receipts.NewService(db, storage.BackendSQLite,
		receipts.WithServiceClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewService(receipts): %v", err)
	}
	service, err := translations.NewService(translations.Config{
		DB:           db,
		Rebind:       storage.BackendSQLite,
		StoreOptions: storeOptions,
		Applications: applications,
		Languages:    languages,
		Namespaces:   namespaces,
		Environments: environments,
		Engine:       engine,
		Idempotency:  idem,
		Receipts:     receiptService,
		Audit:        &recordingAudit{},
	})
	if err != nil {
		t.Fatalf("NewService(translations): %v", err)
	}

	// Seed one application with structure, one user with read/write grants,
	// and a dev→prod delta set — all through the real stores.
	application, err := applications.Create(bg, "acme", "Suite Application")
	if err != nil {
		t.Fatalf("create application: %v", err)
	}
	for _, locale := range []string{"en", "de"} {
		if _, err := languages.Add(bg, application.ID, locale, false); err != nil {
			t.Fatalf("add language %q: %v", locale, err)
		}
	}
	for _, slug := range []string{"app", "admin"} {
		if _, err := namespaces.Add(bg, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("add namespace %q: %v", slug, err)
		}
	}
	for _, slug := range []string{"dev", "prod"} {
		if _, err := environments.Create(bg, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("create environment %q: %v", slug, err)
		}
	}
	user, err := users.Create(bg, "reviewer@example.com", "Suite User", dummyPasswordHash)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	for _, scope := range []domain.Scope{domain.ScopeContentRead, domain.ScopeContentWrite} {
		if _, err := grants.Grant(bg, application.ID, user.ID, scope); err != nil {
			t.Fatalf("grant %q: %v", scope, err)
		}
	}
	engine.InvalidateAll()
	actor := actorFor(user)
	seed := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := translationStore.PutValue(bg, application.ID, env, ns, key, locale, value); err != nil {
			t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}
	seed("dev", "app", "created", "en", "new")
	seed("dev", "app", "shared", "en", "source")
	seed("prod", "app", "shared", "en", "target")
	seed("prod", "app", "deleted", "en", "old")

	probe := func() translations.EnvironmentDiff {
		t.Helper()
		diff, err := service.DiffEnvironments(bg, actor, translations.DiffCommand{
			ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod",
		})
		if err != nil {
			t.Fatalf("DiffEnvironments: %v", err)
		}
		return diff
	}
	basisCommand := func(diff translations.EnvironmentDiff, key string) translations.PreviewDiffCommand {
		return translations.PreviewDiffCommand{
			ApplicationSlug:               application.Slug,
			SourceEnvironmentSlug:         "dev",
			TargetEnvironmentSlug:         "prod",
			IdempotencyKey:                key,
			ExpectedSourceContentRevision: diff.SourceVector.ContentRevision,
			ExpectedTargetContentRevision: diff.TargetVector.ContentRevision,
			ExpectedStructureRevision:     diff.TargetVector.StructureRevision,
		}
	}

	// Move the state past the probed basis with a REAL edit, then measure the
	// stale-basis preview: zero content statements.
	basisDiff := probe()
	if _, err := translationStore.PutValue(bg, application.ID, "prod", "app", "shared", "en", "moved"); err != nil {
		t.Fatalf("edit target: %v", err)
	}
	counter.reset()
	staleResult, err := service.PreviewDiff(bg, actor, basisCommand(basisDiff, ctx.NextULID().String()))
	if err != nil {
		t.Fatalf("PreviewDiff(stale basis): %v", err)
	}
	if staleResult.Status != 409 || staleResult.Code != translations.CodeDiffSnapshotChanged {
		t.Fatalf("stale basis = %+v, want recorded 409 %s", staleResult, translations.CodeDiffSnapshotChanged)
	}
	if got := counter.total.Load(); got == 0 {
		t.Fatalf("statement counter recorded zero statements for the stale-basis preview — the instrument is not live")
	}
	if got := counter.content.Load(); got != 0 {
		t.Errorf("stale declared basis performed %d content statements (translation_keys/translation_values), want 0 — R-Q requires zero content reads", got)
	}

	// Control: a matching declared basis (re-probed after the edit) performs
	// content reads — proving the instrument counts and the flow reads content
	// whenever the basis is not stale.
	counter.reset()
	matchingResult, err := service.PreviewDiff(bg, actor, basisCommand(probe(), ctx.NextULID().String()))
	if err != nil {
		t.Fatalf("PreviewDiff(matching basis): %v", err)
	}
	if matchingResult.Status != 200 {
		t.Fatalf("matching-basis status = %d, want 200", matchingResult.Status)
	}
	if got := counter.content.Load(); got == 0 {
		t.Errorf("matching-basis control performed zero content statements — the instrument or the control is broken")
	}
}
