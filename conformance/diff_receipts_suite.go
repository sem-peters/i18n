package conformance

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/translations"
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
// ValidatePreviewReceipt over the real P2 stack) for the authorization
// boundary and the real environment-only reorder cases.
//
// Per the P4-003 verify clause the suite proves, on both backends:
//   - token tampering and forgery attempts are rejected (400 invalid_receipt)
//     and only sha256(token) is ever stored (DFF-004, ADR-0016);
//   - source and target edits after issuance invalidate the receipt (409
//     receipt_stale), and an environment-only reorder — which increments the
//     application structure revision and nothing else (DOM-011) — invalidates
//     it too;
//   - operation binding is EXACT (P4-003 ruling, ADR-0053): cross-flow
//     consumption (a diff-preview receipt presented to a copy or
//     exact-replace apply, and vice versa) is 409 receipt_stale;
//   - replay attacks fail: a consumed receipt presented under a fresh key or
//     subject is 409 receipt_stale, and a completed same-key retry replays
//     without re-execution or re-consumption;
//   - stale-versus-completed-replay ordering (ADR-0011 section 3 step 4): the
//     completed-record lookup precedes every stale receipt/revision check, so
//     an own-commit retry replays the original result even after the receipt's
//     fixed 900-second validity passed;
//   - concurrent same-key retries single-flight: exactly one execution
//     consumes the receipt, every other caller replays (API-008);
//   - controllable-clock retention/expiry: the fixed 900-second validity is
//     never extended by the 400-day default record retention (a retained but
//     expired receipt is 409 receipt_expired for a fresh key), and at
//     idempotency expiry the key is 410 without re-execution, even after
//     cleanup removed the record;
//   - authorization boundaries: preview issuance is fail-closed without
//     content.read on both sides (no receipt row is written), and a receipt's
//     capability is scope-bound — presenting it against another application,
//     target, source, or scope is 409 receipt_stale.
//
// It claims NO HTTP transport, no copy/exact-replace apply execution
// (P4-006/P4-007 own those), and no permission revalidation inside an apply
// transaction beyond the receipt binding checks (the apply flows own those).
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
			{Name: "stale_vs_completed_replay_ordering", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsStaleVsCompletedReplayOrdering},
			{Name: "concurrent_retries_single_flight", Requirements: []string{"API-008"}, Run: diffReceiptsConcurrentRetriesSingleFlight},
			{Name: "controllable_clock_retention_expiry", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsControllableClockRetentionExpiry},
			{Name: "authorization_boundary_enforced", Requirements: []string{"AUTH-003", "DFF-004"}, Run: diffReceiptsAuthorizationBoundaryEnforced},
			{Name: "receipt_scope_binding_enforced", Requirements: []string{"DFF-004", "DOM-011"}, Run: diffReceiptsScopeBindingEnforced},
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
// given fixed tokens in order (tests know the exact token values).
func diffReceiptsDeterministicTokens(tokens ...string) func() (string, error) {
	index := 0
	return func() (string, error) {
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

// diffReceiptsCopyBinding builds the binding a copy preview issuance binds:
// the APPLY operation it authorizes (exact operation binding, P4-003 ruling /
// ADR-0053; ADR-0016 wording), source and target, scope, revisions, and the
// change-set hash.
func diffReceiptsCopyBinding() receipts.Binding {
	return receipts.Binding{
		Operation:                 receipts.OperationApplyCopy,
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
// for diffReceiptsCopyBinding.
func diffReceiptsCopyValidation() receipts.Validation {
	return receipts.Validation{
		Operation:                 receipts.OperationApplyCopy,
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
	}
}

// diffReceiptsApplyRequest builds the API-008 request for one copy apply
// presenting one receipt token. Per ADR-0011 section 2 the exact receipt
// token is hashed into the canonical envelope under "receipt", so changing
// receipts changes the payload hash.
func diffReceiptsApplyRequest(t *testing.T, subject, key, token string) idempotency.Request {
	t.Helper()
	scope := idemScope(subject, receipts.OperationApplyCopy, "application:acme")
	hash, err := idempotency.HashEnvelope(idempotency.Envelope{
		Operation:        scope.Operation,
		ApplicationScope: scope.ApplicationScope,
		Target: idempotency.Target{
			Method: "POST",
			Route:  "/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy:apply",
			Path:   map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"},
			Query:  map[string][]string{},
		},
		Body:    idempotency.NoBody(),
		Receipt: token,
	})
	if err != nil {
		t.Fatalf("HashEnvelope: %v", err)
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
// 4). The execution counter proves how often the handler actually ran.
func diffReceiptsMakeApplyHandler(fixture *diffReceiptsFixture, token string, executions *int64) idempotency.TxHandler {
	return func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		atomic.AddInt64(executions, 1)
		var currentRevision string
		if err := tx.QueryRowContext(txCtx, "SELECT revision FROM diff_receipts_target_revision WHERE id = 1").Scan(&currentRevision); err != nil {
			return idempotency.Outcome{}, err
		}
		current := diffReceiptsCopyValidation()
		current.TargetContentRevision = currentRevision
		if _, err := fixture.receipts.Validate(txCtx, tx, token, current); err != nil {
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
// appears in no column of its receipt_records row (DFF-004, ADR-0016).
func diffReceiptsTokenTamperingRejected(t *testing.T, ctx *Context) {
	token := diffReceiptsToken("T")
	fixture := newDiffReceiptsFixture(t, ctx, token)
	bg := context.Background()

	if _, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue: %v", err)
	}
	// The original validates against matching current state.
	if _, err := fixture.receipts.Validate(bg, nil, token, diffReceiptsCopyValidation()); err != nil {
		t.Fatalf("Validate(original): %v", err)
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
		_, err := fixture.receipts.Validate(bg, nil, tampered, diffReceiptsCopyValidation())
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
		_, err := fixture.receipts.Validate(bg, nil, forged, diffReceiptsCopyValidation())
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

// ---- cases: binding invalidation (conformance) ----

// diffReceiptsSourceEditInvalidates proves a source-environment edit after
// issuance (source content revision change, source environment change) is
// 409 receipt_stale (DFF-004, DOM-011).
func diffReceiptsSourceEditInvalidates(t *testing.T, ctx *Context) {
	token := diffReceiptsToken("S")
	fixture := newDiffReceiptsFixture(t, ctx, token)
	bg := context.Background()
	if _, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue: %v", err)
	}

	cases := map[string]func(*receipts.Validation){
		"source content revision edited": func(v *receipts.Validation) { v.SourceContentRevision = "8" },
		"source environment changed":     func(v *receipts.Validation) { v.SourceEnvironment = "staging" },
	}
	for name, mutate := range cases {
		current := diffReceiptsCopyValidation()
		mutate(&current)
		_, err := fixture.receipts.Validate(bg, nil, token, current)
		requireReceiptError(t, err, 409, "receipt_stale", name)
		if !errors.Is(err, receipts.ErrStale) {
			t.Errorf("%s: error = %v, want ErrStale", name, err)
		}
	}
}

// diffReceiptsTargetEditInvalidates proves a target-environment edit after
// issuance (target content revision, per-namespace content revision) is 409
// receipt_stale (DFF-004, DOM-011).
func diffReceiptsTargetEditInvalidates(t *testing.T, ctx *Context) {
	token := diffReceiptsToken("E")
	fixture := newDiffReceiptsFixture(t, ctx, token)
	bg := context.Background()
	if _, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue: %v", err)
	}

	cases := map[string]func(*receipts.Validation){
		"target content revision edited": func(v *receipts.Validation) { v.TargetContentRevision = "43" },
		"namespace revision edited": func(v *receipts.Validation) {
			v.NamespaceContentRevisions = map[string]string{"admin": "3", "app": "43"}
		},
		"target environment changed": func(v *receipts.Validation) { v.TargetEnvironment = "staging" },
		"change-set hash changed":    func(v *receipts.Validation) { v.ChangeSetHash = "sha256:" + strings.Repeat("b", 64) },
	}
	for name, mutate := range cases {
		current := diffReceiptsCopyValidation()
		mutate(&current)
		_, err := fixture.receipts.Validate(bg, nil, token, current)
		requireReceiptError(t, err, 409, "receipt_stale", name)
	}
}

// diffReceiptsScopeBindingEnforced proves the receipt capability is
// scope-bound (the authorization boundary of receipt validation): presenting
// it against another application, another scope namespace set, or another
// locale list is 409 receipt_stale — a receipt issued for one application
// never authorizes another (DFF-004, DOM-011: "Unrelated applications must
// not invalidate an operation", and conversely a foreign receipt must not
// authorize this one).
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
		_, err := fixture.receipts.Validate(bg, nil, token, current)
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
	_, err := otherFixture.receipts.Validate(bg, nil, otherToken, diffReceiptsCopyValidation())
	requireReceiptError(t, err, 409, "receipt_stale", "foreign receipt against acme state")
}

// ---- cases: exact operation binding (security) ----

// diffReceiptsCrossFlowOperationBindingEnforced proves the P4-003 ruling at
// suite level (ADR-0053): operation binding is EXACT — a receipt authorizes
// only the precise operation it was issued for, and every cross-flow
// presentation is 409 receipt_stale (DFF-004, ADR-0016).
func diffReceiptsCrossFlowOperationBindingEnforced(t *testing.T, ctx *Context) {
	bg := context.Background()

	// A diff-review receipt must never authorize a copy or exact-replace
	// apply, nor a preview request operation.
	diffToken := diffReceiptsToken("D")
	diffFixture := newDiffReceiptsFixture(t, ctx, diffToken)
	diffBinding := diffReceiptsCopyBinding()
	diffBinding.Operation = receipts.OperationDiffPreview
	if _, err := diffFixture.receipts.Issue(bg, diffBinding); err != nil {
		t.Fatalf("Issue(diff): %v", err)
	}
	diffCurrent := diffReceiptsCopyValidation()
	diffCurrent.Operation = receipts.OperationDiffPreview
	if _, err := diffFixture.receipts.Validate(bg, nil, diffToken, diffCurrent); err != nil {
		t.Fatalf("Validate(diff matching): %v", err)
	}
	for _, cross := range []string{receipts.OperationApplyCopy, receipts.OperationApplyExactReplace, receipts.OperationPreviewCopy, receipts.OperationPreviewExactReplace} {
		current := diffCurrent
		current.Operation = cross
		_, err := diffFixture.receipts.Validate(bg, nil, diffToken, current)
		requireReceiptError(t, err, 409, "receipt_stale", "diff receipt presented to "+cross)
	}

	// A copy receipt must never authorize a diff review or an exact-replace
	// apply.
	copyToken := diffReceiptsToken("P")
	copyFixture := newDiffReceiptsFixture(t, ctx, copyToken)
	if _, err := copyFixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue(copy): %v", err)
	}
	for _, cross := range []string{receipts.OperationDiffPreview, receipts.OperationApplyExactReplace} {
		current := diffReceiptsCopyValidation()
		current.Operation = cross
		_, err := copyFixture.receipts.Validate(bg, nil, copyToken, current)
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
	if _, err := exactFixture.receipts.Validate(bg, nil, exactToken, exactCurrent); err != nil {
		t.Fatalf("Validate(exact matching): %v", err)
	}
	for _, cross := range []string{receipts.OperationApplyCopy, receipts.OperationDiffPreview} {
		current := exactCurrent
		current.Operation = cross
		_, err := exactFixture.receipts.Validate(bg, nil, exactToken, current)
		requireReceiptError(t, err, 409, "receipt_stale", "exact-replace receipt presented to "+cross)
	}
	// A changed desired-payload hash is also stale (DFF-007 binding).
	mismatched := exactCurrent
	mismatched.DesiredPayloadHash = "sha256:" + strings.Repeat("e", 64)
	_, err := exactFixture.receipts.Validate(bg, nil, exactToken, mismatched)
	requireReceiptError(t, err, 409, "receipt_stale", "exact-replace desired-payload hash mismatch")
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
	handler := diffReceiptsMakeApplyHandler(fixture, token, &executions)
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
	handler := diffReceiptsMakeApplyHandler(fixture, token, &executions)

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
// retries single-flight on the leg backend: exactly one execution validates
// and consumes the receipt, every other caller waits and replays the
// original result (API-008).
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

	const callers = 8
	release := make(chan struct{})
	var executions int64
	var replays int64
	var failures int64
	apply := diffReceiptsMakeApplyHandler(fixture, token, &executions)
	// The leader blocks before doing any work so every other caller piles
	// up as a single-flight waiter.
	handler := func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		<-release
		return apply(txCtx, tx)
	}
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			result, err := fixture.idem.DoTx(bg, request, handler)
			if err != nil {
				atomic.AddInt64(&failures, 1)
				t.Errorf("DoTx: %v", err)
				return
			}
			if result.Replayed {
				atomic.AddInt64(&replays, 1)
			}
		}()
	}
	deadline := time.Now().Add(15 * time.Second)
	for fixture.idem.WaiterCount() < callers-1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := fixture.idem.WaiterCount(); got != callers-1 {
		t.Errorf("waiters = %d, want %d", got, callers-1)
	}
	close(release)
	wg.Wait()
	if executions != 1 {
		t.Errorf("executions = %d, want exactly 1", executions)
	}
	if replays != callers-1 {
		t.Errorf("replays = %d, want %d", replays, callers-1)
	}
	if failures != 0 {
		t.Errorf("failures = %d", failures)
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
// section 5):
//   - the fixed 900-second receipt validity is never extended by the 400-day
//     default record retention: long after expiry the metadata row is still
//     retained, yet a fresh first-time consumption is 409 receipt_expired;
//   - at idempotency expiry (ULID timestamp + 400 days) the same key is 410
//     idempotency_key_expired without re-execution — one instant before the
//     boundary it still replays, and after cleanup removed the record the
//     expired key still returns 410 from the ULID timestamp.
func diffReceiptsControllableClockRetentionExpiry(t *testing.T, ctx *Context) {
	token := diffReceiptsToken("K")
	fixture := newDiffReceiptsFixture(t, ctx, token)
	bg := context.Background()
	diffReceiptsSeedRevisionCounter(t, ctx)
	if _, err := fixture.receipts.Issue(bg, diffReceiptsCopyBinding()); err != nil {
		t.Fatalf("Issue: %v", err)
	}

	// (a) Fixed 900-second validity vs 400-day record retention.
	ctx.Clock.Advance(400 * 24 * time.Hour)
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
	fresh, err := fixture.idem.DoTx(bg, freshRequest, diffReceiptsMakeApplyHandler(fixture, token, &freshExecutions))
	if err != nil {
		t.Fatalf("fresh-key DoTx: %v", err)
	}
	if fresh.Status != 409 || fresh.Record.FailureCode != "receipt_expired" {
		t.Errorf("retained-but-expired receipt = %+v, want recorded 409 receipt_expired", fresh)
	}

	// (b) Idempotency expiry boundary on a fresh, valid receipt. The clock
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
	handler := diffReceiptsMakeApplyHandler(validFixture, validToken, &executions)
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
	before, err := validFixture.idem.DoTx(bg, request, handler)
	if err != nil {
		t.Fatalf("just-before-expiry DoTx: %v", err)
	}
	if !before.Replayed {
		t.Errorf("just before expiry = %+v, want replay", before)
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
	removed, err := validFixture.idem.Store().CleanupExpired(bg, expiry)
	if err != nil {
		t.Fatalf("CleanupExpired: %v", err)
	}
	if removed < 1 {
		t.Errorf("cleanup removed %d, want at least 1", removed)
	}
	gone, err := validFixture.idem.Store().Get(bg, request.Scope, key)
	if err != nil {
		t.Fatalf("Get after cleanup: %v", err)
	}
	if gone != nil {
		t.Errorf("record still exists after cleanup: %+v", gone)
	}
	_, err = validFixture.idem.DoTx(bg, request, handler)
	if !errors.As(err, &contractErr) || contractErr.Status != 410 {
		t.Errorf("post-cleanup error = %v, want 410", err)
	}
	if executions != 1 {
		t.Errorf("executions = %d after cleanup, want 1 (expired keys never re-execute)", executions)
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

// diffReceiptsSeedPair seeds one ordered dev→prod pair through the P2-006
// store.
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

// diffReceiptsCurrentValidation builds the receipts.Validation a
// first-time consumption presents, derived from one fresh service diff read
// plus independent per-namespace revision reads — the same current state an
// apply would revalidate inside its transaction.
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
	}
	if operation != receipts.OperationApplyExactReplace {
		validation.SourceEnvironment = diff.SourceEnvironment
		validation.SourceContentRevision = diff.SourceVector.ContentRevision
	}
	return validation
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

	preview, err := fixture.service.PreviewDiff(bg, actor, translations.PreviewDiffCommand{
		ApplicationSlug:       application.Slug,
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("PreviewDiff: %v", err)
	}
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
	// revision binding.
	current := diffReceiptsCurrentValidation(t, ctx, fixture, application.ID, after, receipts.OperationDiffPreview)
	_, err = fixture.service.ValidatePreviewReceipt(bg, nil, token, current)
	requireServiceError(t, err, 409, "receipt_stale", "receipt after environment-only reorder")
	if !strings.Contains(err.Error(), "structure revision") {
		t.Errorf("error = %v, want the structure-revision mismatch to be reported", err)
	}
}

// diffReceiptsAuthorizationBoundaryEnforced proves the authorization
// boundary of preview receipt issuance against the REAL stack (AUTH-003,
// DFF-004): PreviewDiff requires content.read at whole-environment scope on
// BOTH sides, fail-closed — a caller without grants is denied and NO receipt
// row is written; a caller with grants obtains a receipt whose binding
// matches the diff.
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
	})
	requireServiceError(t, err, 403, translations.CodePermissionDenied, "preview without grants")
	var count int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&count); err != nil {
		t.Fatalf("count receipt records: %v", err)
	}
	if count != 0 {
		t.Errorf("receipt records = %d, want 0 for a denied preview", count)
	}

	// A caller holding content.read on the application obtains a receipt
	// binding the diff (operation diffPreview by default).
	reviewer := fixture.crud.createUser(t, "reviewer@example.com")
	fixture.crud.grant(t, application.ID, reviewer.ID, "content.read")
	preview, err := fixture.service.PreviewDiff(bg, actorFor(reviewer), translations.PreviewDiffCommand{
		ApplicationSlug:       application.Slug,
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("PreviewDiff(granted): %v", err)
	}
	if !receipts.ValidTokenFormat(preview.Receipt.Token) {
		t.Errorf("token %q does not match ^r1_[A-Za-z0-9_-]{43}$", preview.Receipt.Token)
	}
	binding := preview.Receipt.Record.Binding
	if binding.Operation != receipts.OperationDiffPreview ||
		binding.ApplicationSlug != application.Slug ||
		binding.TargetEnvironment != "prod" ||
		binding.SourceEnvironment != "dev" ||
		binding.ChangeSetHash != preview.Diff.ChangeSetHash {
		t.Errorf("binding = %+v, want the diffPreview binding of the dev→prod diff", binding)
	}
	if preview.Receipt.Record.ExpiresAt.Sub(preview.Receipt.Record.IssuedAt) != receipts.Validity {
		t.Errorf("validity = %s, want %s", preview.Receipt.Record.ExpiresAt.Sub(preview.Receipt.Record.IssuedAt), receipts.Validity)
	}
}
