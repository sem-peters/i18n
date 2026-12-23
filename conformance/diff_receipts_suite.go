package conformance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
//     get the documented 503 idempotency_recovery_required, and post-completion
//     callers replay the original status and byte-identical summary;
//   - controllable-clock retention/expiry: the fixed 900-second validity is
//     never extended by the 400-day default record retention, cleanup is
//     exercised immediately-before / at / after the boundary (row survival
//     without cleanup invoked proves nothing), and at idempotency expiry the
//     key is 410 without re-execution, even after cleanup removed the record;
//   - authorization boundaries: preview issuance is fail-closed without
//     content.read on both sides (no receipt row and no idempotency record is
//     written), and a receipt's capability is scope-bound — presenting it
//     against another application, target, source, or scope is 409
//     receipt_stale.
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
			{Name: "preview_replay_redacts_receipt", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsPreviewReplayRedactsReceipt},
			{Name: "declared_revision_basis_ordering", Requirements: []string{"API-008", "DFF-004"}, Run: diffReceiptsDeclaredRevisionBasisOrdering},
			{Name: "torn_read_one_snapshot_binding", Requirements: []string{"DFF-004", "DOM-011"}, Run: diffReceiptsTornReadOneSnapshotBinding},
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
// for diffReceiptsCopyBinding. P4-003 fix round (ruling 3): it carries the
// TRUTHFUL change counts — consumption enforces the bound counts, so a
// validation without them is a deterministic 409 receipt_stale.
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
		ChangeCounts:              receipts.ChangeCounts{CreatedKeys: 1, CreatedValues: 2},
	}
}

// diffReceiptsApplyRequest builds the API-008 request for one copy apply
// presenting one receipt token. Per ADR-0011 section 2 the exact receipt
// token is hashed into the canonical envelope under "receipt", so changing
// receipts changes the payload hash. P4-003 fix round (ruling 1 + agent A
// finding D): the route template is the REGISTERED copy-previous:apply (not
// the unregistered copy:apply), and the receipt-aware no-body constructor
// (HashNoBodyEnvelopeWithReceipt) hashes the token into the envelope.
func diffReceiptsApplyRequest(t *testing.T, subject, key, token string) idempotency.Request {
	t.Helper()
	scope := idemScope(subject, receipts.OperationApplyCopy, "application:acme")
	hash, err := idempotency.HashNoBodyEnvelopeWithReceipt(
		scope.Operation,
		scope.ApplicationScope,
		"POST",
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply",
		map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"},
		map[string][]string{},
		token,
	)
	if err != nil {
		t.Fatalf("HashNoBodyEnvelopeWithReceipt: %v", err)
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
	current := diffReceiptsCurrentValidation(t, ctx, fixture, application.ID, after, receipts.OperationDiffPreview)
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
	current := diffReceiptsCurrentValidation(t, ctx, fixture, application.ID, after, receipts.OperationDiffPreview)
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
	current2 := diffReceiptsCurrentValidation(t, ctx, fixture, application.ID, after2, receipts.OperationDiffPreview)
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
	diffBinding.Operation = receipts.OperationDiffPreview
	if _, err := diffFixture.receipts.Issue(bg, diffBinding); err != nil {
		t.Fatalf("Issue(diff): %v", err)
	}
	diffCurrent := diffReceiptsCopyValidation()
	diffCurrent.Operation = receipts.OperationDiffPreview
	if _, err := diffFixture.receipts.Check(bg, diffToken, diffCurrent); err != nil {
		t.Fatalf("Check(diff matching): %v", err)
	}
	for _, cross := range []string{receipts.OperationApplyCopy, receipts.OperationApplyExactReplace, receipts.OperationPreviewCopy, receipts.OperationPreviewExactReplace} {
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
	for _, cross := range []string{receipts.OperationDiffPreview, receipts.OperationApplyExactReplace} {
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
	for _, cross := range []string{receipts.OperationApplyCopy, receipts.OperationDiffPreview} {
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
// retries are gated by the DURABLE record (P4-003 fix round, finding 7): every
// caller uses a fully INDEPENDENT idempotency.Service and receipts.Service
// over the same leg database, so no process-local in-flight map is shared and
// the durable primary-key election plus completed-record replay are what
// coordinate the callers. The case proves, deterministically:
//   - while the leader's execution is in flight (its running record durable),
//     independent callers observe the running record with no local owner and
//     get the documented 503 idempotency_recovery_required — never a
//     re-execution (exactly one execution total);
//   - after completion, independent callers replay the ORIGINAL status and the
//     BYTE-IDENTICAL result summary from the durable record;
//   - the receipt is consumed exactly once.
//
// All waits are bounded (channel selects with timeouts) — no wall-clock
// polling and no unbounded WaitGroup waits.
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
	const waitBound = 30 * time.Second

	// The leader: an independent service pair whose handler blocks after its
	// running record is durable, so every other caller deterministically
	// observes the in-flight state.
	leaderIdem, leaderReceipts := newDiffReceiptsIndependentServices(t, ctx)
	release := make(chan struct{})
	leaderInside := make(chan struct{})
	var executions int64
	// The leader's apply logic runs WITHOUT its own counting (the wrapper
	// counts the execution when the handler is ENTERED, before blocking, so
	// the in-flight phase already observes exactly one execution).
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

	// Phase 1: independent callers while the leader is in flight. The durable
	// record is running with no local owner in THEIR instances → the
	// documented 503 idempotency_recovery_required, never a re-execution.
	for i := 1; i < callers; i++ {
		idemService, receiptService := newDiffReceiptsIndependentServices(t, ctx)
		_, err := idemService.DoTx(bg, request, diffReceiptsMakeApplyHandler(receiptService, token, &executions))
		var contractErr *idempotency.Error
		if !errors.As(err, &contractErr) || contractErr.Status != 503 || contractErr.Code != "idempotency_recovery_required" {
			t.Errorf("caller %d during flight: error = %v, want 503 idempotency_recovery_required (durable running record, no local owner)", i, err)
		}
	}
	if got := atomic.LoadInt64(&executions); got != 1 {
		t.Errorf("executions during flight = %d, want exactly 1 (the durable record gated every independent caller)", got)
	}

	// Release the leader: it completes the first execution with 200.
	close(release)
	var leaderOutcome outcome
	select {
	case leaderOutcome = <-leaderDone:
	case <-time.After(waitBound):
		t.Fatal("leader did not complete within the bound")
	}
	if leaderOutcome.err != nil {
		t.Fatalf("leader DoTx: %v", leaderOutcome.err)
	}
	if leaderOutcome.result.Status != 200 || leaderOutcome.result.Replayed {
		t.Fatalf("leader = %+v, want first-execution 200", leaderOutcome.result)
	}
	originalSummary := append([]byte(nil), leaderOutcome.result.Summary...)

	// Phase 2: independent callers after completion replay the ORIGINAL
	// status and the BYTE-IDENTICAL summary from the durable record — their
	// in-flight maps are empty, so the replay provably comes from the
	// database, not from a shared process-local map.
	var wg sync.WaitGroup
	replayDone := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			idemService, receiptService := newDiffReceiptsIndependentServices(t, ctx)
			result, err := idemService.DoTx(bg, request, diffReceiptsMakeApplyHandler(receiptService, token, &executions))
			if err != nil {
				t.Errorf("replay caller %d: %v", index, err)
				return
			}
			if !result.Replayed || result.Status != 200 {
				t.Errorf("replay caller %d = %+v, want replayed 200", index, result)
				return
			}
			if string(result.Summary) != string(originalSummary) {
				t.Errorf("replay caller %d summary = %s, want the byte-identical original %s", index, result.Summary, originalSummary)
			}
		}(i)
	}
	go func() {
		wg.Wait()
		close(replayDone)
	}()
	select {
	case <-replayDone:
	case <-time.After(waitBound):
		t.Fatal("replay callers did not finish within the bound")
	}
	if got := atomic.LoadInt64(&executions); got != 1 {
		t.Errorf("executions = %d, want exactly 1 across all %d independent callers", got, callers+1)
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
	current := diffReceiptsCurrentValidation(t, ctx, fixture, application.ID, after, receipts.OperationDiffPreview)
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
	if binding.Operation != receipts.OperationDiffPreview ||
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
// preview issuance (P4-003 fix round, finding 2) on the leg backend:
//   - deterministically, the repeatable-read snapshot mechanism the issuance
//     relies on: inside one repeatable-read transaction, a write that commits
//     CONCURRENTLY from the pool must not change what the transaction reads;
//   - under a concurrent writer, every issued receipt's binding satisfies the
//     single-writer invariant — the bound target content revision equals the
//     SUM of the bound per-namespace content revisions (every write in this
//     scenario touches exactly one namespace of the target environment, and
//     each actual-change write advances the environment revision and that
//     namespace's revision by exactly one in the same transaction). A torn
//     read — diff and environment revision from one state, namespace
//     revisions from another — breaks the invariant.
func diffReceiptsTornReadOneSnapshotBinding(t *testing.T, ctx *Context) {
	fixture := newDiffReceiptsServiceFixture(t, ctx)
	bg := context.Background()
	application := fixture.crud.createApplication(t, "acme")
	fixture.crud.buildStructure(t, application.ID)
	user := fixture.crud.createUser(t, "reviewer@example.com")
	fixture.crud.grantReadWrite(t, application.ID, user.ID)
	actor := actorFor(user)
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

	// (ii) Under a concurrent writer, every issued receipt satisfies the
	// single-writer invariant. The writer paces its writes (a short sleep
	// between them): the SQLite adapter serializes writers through immediate
	// transactions with a 5s busy timeout, so a zero-pause hot loop would
	// starve the preview's own write transactions rather than exercise the
	// binding; the invariant needs writes to land between preview reads,
	// which any interleaving provides. The stop channel is closed via defer
	// so a failing assertion still stops the writer before the leg's
	// cleanup closes the database.
	const previews = 24
	stop := make(chan struct{})
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := fixture.crud.translations.PutValue(bg, application.ID, "prod", "app", fmt.Sprintf("conc-%d", i), "en", fmt.Sprintf("v%d", i)); err != nil {
				select {
				case <-stop:
					return // teardown race: the test is already ending
				default:
				}
				t.Errorf("concurrent writer PutValue: %v", err)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	defer func() {
		close(stop)
		writerDone := make(chan struct{})
		go func() {
			writerWG.Wait()
			close(writerDone)
		}()
		select {
		case <-writerDone:
		case <-time.After(30 * time.Second):
			t.Error("concurrent writer did not stop within the bound")
		}
	}()
	for i := 0; i < previews; i++ {
		result, err := fixture.service.PreviewDiff(bg, actor, translations.PreviewDiffCommand{
			ApplicationSlug:       application.Slug,
			SourceEnvironmentSlug: "dev",
			TargetEnvironmentSlug: "prod",
			IdempotencyKey:        ctx.NextULID().String(),
		})
		if err != nil {
			t.Fatalf("PreviewDiff(%d) under concurrent write: %v", i, err)
		}
		binding := result.Receipt.Record.Binding
		target, err := strconv.ParseInt(binding.TargetContentRevision, 10, 64)
		if err != nil {
			t.Fatalf("parse bound target revision %q: %v", binding.TargetContentRevision, err)
		}
		var namespaceSum int64
		for namespace, revision := range binding.NamespaceContentRevisions {
			parsed, err := strconv.ParseInt(revision, 10, 64)
			if err != nil {
				t.Fatalf("parse bound namespace revision %s=%q: %v", namespace, revision, err)
			}
			namespaceSum += parsed
		}
		if target != namespaceSum {
			t.Errorf("preview %d: TORN binding — target content revision %d != Σ namespace revisions %d %v (diff and namespace revisions came from different states)", i, target, namespaceSum, binding.NamespaceContentRevisions)
		}
	}
}
