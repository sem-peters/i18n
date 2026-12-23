package translations

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file adds the `make test` regression net for the P4-003
// preview-receipt integration (DFF-004, DOM-011, API-008): the service-level
// PreviewDiff issuance and ValidatePreviewReceipt/CheckPreviewReceipt
// revalidation over the real stack on SQLite always and PostgreSQL when
// I18N_CONFORMANCE_POSTGRES_DSN is set (the same dual-backend discipline as
// the rest of this package). The comprehensive dual-backend acceptance
// evidence lives in the conformance suite (`make conformance SUITE=diff_receipts`
// and `make security SUITE=diff_receipts`).

// newReceiptsTestFixture builds the P4-003 stack over the leg database: the
// same stores and engine as newTestFixture plus the internal/receipts
// service wired into the translations Service Config (P4-003). The leg's
// manual clock drives both services so validity/retention cases are
// controllable.
func newReceiptsTestFixture(t *testing.T, handle *contract.Handle) *testFixture {
	t.Helper()
	clock := testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	storeOptions := []domain.StoreOption{domain.WithClock(clock.Now), domain.WithIDGenerator(newID)}

	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
		user, err := users.ByID(ctx, id)
		if err != nil {
			return domain.ExistingUser{}, domain.ErrUserNotFound
		}
		return domain.ExistingUser{ID: user.ID}, nil
	})
	applications := domain.NewApplicationStore(handle.DB, handle.Backend, storeOptions...)
	grants := domain.NewGrantStore(handle.DB, handle.Backend, lookup, storeOptions...)
	languages := domain.NewLanguageStore(handle.DB, handle.Backend, loadTestCatalog(t), storeOptions...)
	namespaces := domain.NewNamespaceStore(handle.DB, handle.Backend, storeOptions...)
	environments := domain.NewEnvironmentStore(handle.DB, handle.Backend, storeOptions...)
	store := domain.NewTranslationStore(handle.DB, handle.Backend, storeOptions...)
	engine := authz.NewEngine(
		authz.NewDomainGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(clock.Now),
	)
	idem, err := idempotency.NewService(handle.DB, handle.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock.Now), idempotency.WithServiceSleep(clock.Sleep))
	if err != nil {
		t.Fatalf("NewService(idempotency): %v", err)
	}
	receiptService, err := receipts.NewService(handle.DB, handle.Backend,
		receipts.WithServiceClock(clock.Now))
	if err != nil {
		t.Fatalf("NewService(receipts): %v", err)
	}
	audit := &recordingAuditLog{}
	service, err := NewService(Config{
		DB:           handle.DB,
		Rebind:       handle.Backend,
		StoreOptions: storeOptions,
		Applications: applications,
		Languages:    languages,
		Namespaces:   namespaces,
		Environments: environments,
		Engine:       engine,
		Idempotency:  idem,
		Receipts:     receiptService,
		Audit:        audit,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return &testFixture{
		users: users, applications: applications, grants: grants, languages: languages,
		namespaces: namespaces, environments: environments, store: store, engine: engine,
		idem: idem, service: service, audit: audit, clock: clock, ulids: ulids,
	}
}

// nextPreviewKey mints the next deterministic idempotency key for one
// preview request.
func nextPreviewKey(t *testing.T, fixture *testFixture) string {
	t.Helper()
	key, err := fixture.ulids.NewULIDString()
	if err != nil {
		t.Fatalf("NewULIDString: %v", err)
	}
	return key
}

// seedReceiptDiff seeds one ordered dev→prod pair through the P2-006 store.
func seedReceiptDiff(t *testing.T, fixture *testFixture, applicationID string) {
	t.Helper()
	bg := context.Background()
	seed := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := fixture.store.PutValue(bg, applicationID, env, ns, key, locale, value); err != nil {
			t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}
	seed("dev", "app", "created", "en", "new")
	seed("dev", "app", "shared", "en", "source")
	seed("prod", "app", "shared", "en", "target")
	seed("prod", "app", "deleted", "en", "old")
}

// currentValidationFromDiff builds the receipts.Validation a first-time
// consumption presents, derived from one fresh diff read plus independent
// per-namespace revision reads — the same current state an apply would
// revalidate inside its transaction. P4-003 fix round (ruling 3): the
// validation carries the TRUTHFUL change counts recomputed from the same
// diff, because consumption enforces the bound counts.
func currentValidationFromDiff(t *testing.T, fixture *testFixture, handle *contract.Handle, applicationID string, diff EnvironmentDiff, operation string) receipts.Validation {
	t.Helper()
	bg := context.Background()
	namespaceRevisions := make(map[string]string, len(diff.Namespaces))
	for _, namespace := range diff.Namespaces {
		revision, err := domain.NamespaceContentRevisionOn(bg, handle.DB, handle.Backend, applicationID, diff.TargetEnvironment, namespace)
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

// TestPreviewDiffIssuesBoundReceipt proves PreviewDiff issues an opaque
// receipt binding exactly the DFF-004 set over the real stack on both
// backends: the token matches ^r1_[A-Za-z0-9_-]{43}$, only its SHA-256 hash
// is stored, issuedAt/expiresAt are exactly 900 seconds apart, and every
// binding field matches the diff and independent revision reads.
func TestPreviewDiffIssuesBoundReceipt(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			result, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture),
			})
			if err != nil {
				t.Fatalf("PreviewDiff: %v", err)
			}
			if result.Replayed || result.ReceiptRedacted || result.Status != 200 {
				t.Fatalf("first execution = %+v, want first-execution 200 with the raw receipt", result)
			}
			token := result.Receipt.Token
			if !receipts.ValidTokenFormat(token) {
				t.Fatalf("token %q does not match ^r1_[A-Za-z0-9_-]{43}$", token)
			}
			record := result.Receipt.Record
			if record.ExpiresAt.Sub(record.IssuedAt) != receipts.Validity {
				t.Errorf("validity = %s, want %s", record.ExpiresAt.Sub(record.IssuedAt), receipts.Validity)
			}
			// Only the SHA-256 hash is stored, never the raw token.
			if record.TokenHash != receipts.HashToken(token) {
				t.Errorf("stored token hash does not match sha256(token)")
			}
			if record.TokenHash == token {
				t.Errorf("raw token stored instead of its hash")
			}

			// The binding carries exactly the DFF-004 set, consistent with
			// the diff and independent revision reads.
			binding := record.Binding
			if binding.Operation != receipts.OperationPreviewDiff {
				t.Errorf("operation = %q, want %q", binding.Operation, receipts.OperationPreviewDiff)
			}
			if binding.ApplicationSlug != application.Slug || binding.TargetEnvironment != "prod" || binding.SourceEnvironment != "dev" {
				t.Errorf("identity binding = %q/%q→%q", binding.ApplicationSlug, binding.SourceEnvironment, binding.TargetEnvironment)
			}
			diff := result.Diff
			if binding.TargetContentRevision != diff.TargetVector.ContentRevision ||
				binding.SourceContentRevision != diff.SourceVector.ContentRevision ||
				binding.StructureRevision != diff.TargetVector.StructureRevision {
				t.Errorf("revision bindings = target %q source %q structure %q, want %q/%q/%q",
					binding.TargetContentRevision, binding.SourceContentRevision, binding.StructureRevision,
					diff.TargetVector.ContentRevision, diff.SourceVector.ContentRevision, diff.TargetVector.StructureRevision)
			}
			if binding.ChangeSetHash != diff.ChangeSetHash {
				t.Errorf("change-set hash = %q, want %q", binding.ChangeSetHash, diff.ChangeSetHash)
			}
			if binding.DesiredPayloadHash != "" {
				t.Errorf("diff receipt carries a desired-payload hash %q", binding.DesiredPayloadHash)
			}
			if strings.Join(binding.ScopeNamespaces, ",") != strings.Join(diff.Namespaces, ",") ||
				strings.Join(binding.ScopeLocales, ",") != strings.Join(diff.Locales, ",") {
				t.Errorf("scope binding = %v/%v, want %v/%v", binding.ScopeNamespaces, binding.ScopeLocales, diff.Namespaces, diff.Locales)
			}
			if binding.ChangeCounts.CreatedKeys != diff.Result.CreatedKeys ||
				binding.ChangeCounts.ModifiedKeys != diff.Result.ModifiedKeys ||
				binding.ChangeCounts.DeletedKeys != diff.Result.DeletedKeys {
				t.Errorf("change counts = %+v, want diff counts %+v", binding.ChangeCounts, diff.Result)
			}
			for _, namespace := range diff.Namespaces {
				revision, err := domain.NamespaceContentRevisionOn(bg, handle.DB, handle.Backend, application.ID, "prod", namespace)
				if err != nil {
					t.Fatalf("NamespaceContentRevisionOn(%s): %v", namespace, err)
				}
				if binding.NamespaceContentRevisions[namespace] != strconv.FormatInt(revision, 10) {
					t.Errorf("namespace revision %s = %q, want %d", namespace, binding.NamespaceContentRevisions[namespace], revision)
				}
			}
		})
	}
}

// TestPreviewDiffCopyOperationIssuanceRejected proves the P4-004 fix round
// ruling F-2(c) guard on both backends: PreviewDiff must not mint a NEW
// receipt bound to any operation other than previewDiff — a first-page
// request carrying the copy operation is rejected fail-closed with the
// registered 400 validation_failed and writes ZERO receipt rows. Copy-preview
// issuance composes PlanPreviousCopy (which enforces the DFF-003
// immediate-predecessor rule in-snapshot) and issues from the plan's binding
// (P4-006); the binding shape that test asserts is pinned by the
// copy_planning suite's plan_binding_inputs_valid case. A positive control
// proves the guard is operation-specific: the default diff-review issuance
// still succeeds.
func TestPreviewDiffCopyOperationIssuanceRejected(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			countReceiptRows := func() int {
				var n int
				if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&n); err != nil {
					t.Fatalf("count receipt rows: %v", err)
				}
				return n
			}
			before := countReceiptRows()

			// First-page issuance carrying the copy operation: rejected.
			_, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				Operation:             receipts.OperationApplyPreviousCopy,
				IdempotencyKey:        nextPreviewKey(t, fixture),
			})
			requireServiceError(t, err, 400, "validation_failed")
			if after := countReceiptRows(); after != before {
				t.Fatalf("receipt rows = %d after the rejected issuance, want %d (zero rows written)", after, before)
			}

			// Positive control: the default diff-review issuance still works.
			result, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture),
			})
			if err != nil {
				t.Fatalf("PreviewDiff(default): %v", err)
			}
			if result.Receipt.Record.Binding.Operation != receipts.OperationPreviewDiff {
				t.Errorf("default binding operation = %q, want %q", result.Receipt.Record.Binding.Operation, receipts.OperationPreviewDiff)
			}
			if after := countReceiptRows(); after != before+1 {
				t.Errorf("receipt rows = %d after the control issuance, want %d", after, before+1)
			}
		})
	}
}

// TestPreviewDiffRejectsInvalidOperations proves the fail-closed operation
// gate of PreviewDiff: the exact-replace preview (P4-007 scope — it diffs
// the desired payload against the target, not a source environment), the
// preview request operationIds (never bound into a receipt), and unknown
// operations are all 400 invalid_argument (the service-flow code, mapped to
// the wire's validation_failed), and a desired-payload hash on a copy/diff
// receipt is rejected with the registry-valid 400 validation_failed issuance
// code (P4-003 fix-round ruling 2).
func TestPreviewDiffRejectsInvalidOperations(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			cases := []struct {
				name      string
				operation string
				payload   string
				wantCode  string
			}{
				{"exact-replace preview is P4-007 scope", receipts.OperationApplyExactReplace, "sha256:" + strings.Repeat("b", 64), CodeInvalidArgument},
				{"copy operation first-page issuance is P4-006 scope", receipts.OperationApplyPreviousCopy, "", "validation_failed"},
				{"preview request operationId previewCopy", receipts.OperationPreviewPreviousCopy, "", CodeInvalidArgument},
				{"preview request operationId previewExactReplace", receipts.OperationPreviewExactReplace, "", CodeInvalidArgument},
				{"unknown operation", "applyExactReplce", "", CodeInvalidArgument},
				{"desired-payload hash on a diff receipt", receipts.OperationPreviewDiff, "sha256:" + strings.Repeat("b", 64), "validation_failed"},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					_, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
						ApplicationSlug:       application.Slug,
						SourceEnvironmentSlug: "dev",
						TargetEnvironmentSlug: "prod",
						Operation:             tc.operation,
						DesiredPayloadHash:    tc.payload,
						IdempotencyKey:        nextPreviewKey(t, fixture),
					})
					var serviceErr *Error
					if !errors.As(err, &serviceErr) || serviceErr.Status != 400 || serviceErr.Code != tc.wantCode {
						t.Fatalf("error = %v, want 400 %s", err, tc.wantCode)
					}
				})
			}
		})
	}
}

// TestValidatePreviewReceiptRoundTripAndCrossFlow proves the service-level
// revalidation entry points over the real stack on both backends: a matching
// current state passes the read-only check, a cross-flow operation
// presentation is 409 receipt_stale (exact operation binding, P4-003 ruling),
// a revision edit after issuance is 409 receipt_stale, consumption attempts
// with the recomputed EDITED state remain rejected (P4-003 fix round,
// finding 8: known-stale input can never consume a receipt), and successful
// consumption uses a FRESH receipt against matching current state inside a
// transaction, after which a second first-time consumption is 409
// receipt_stale.
func TestValidatePreviewReceiptRoundTripAndCrossFlow(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			result, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture),
			})
			if err != nil {
				t.Fatalf("PreviewDiff: %v", err)
			}
			token := result.Receipt.Token

			// Matching current state passes the READ-ONLY check (no
			// consumption mark — CheckPreviewReceipt never consumes).
			current := currentValidationFromDiff(t, fixture, handle, application.ID, result.Diff, receipts.OperationPreviewDiff)
			if _, err := fixture.service.CheckPreviewReceipt(bg, token, current); err != nil {
				t.Fatalf("CheckPreviewReceipt: %v", err)
			}

			// Cross-flow consumption is forbidden: the diff-preview receipt
			// must not authorize a copy apply (P4-003 ruling, ADR-0053).
			crossFlow := current
			crossFlow.Operation = receipts.OperationApplyPreviousCopy
			_, err = fixture.service.CheckPreviewReceipt(bg, token, crossFlow)
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "receipt_stale" {
				t.Fatalf("cross-flow error = %v, want 409 receipt_stale", err)
			}

			// A source edit after issuance invalidates the receipt.
			if _, err := fixture.store.PutValue(bg, application.ID, "dev", "app", "shared", "en", "edited"); err != nil {
				t.Fatalf("edit source: %v", err)
			}
			edited, err := fixture.service.DiffEnvironments(bg, actor, DiffCommand{
				ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod",
			})
			if err != nil {
				t.Fatalf("DiffEnvironments after edit: %v", err)
			}
			stale := currentValidationFromDiff(t, fixture, handle, application.ID, edited, receipts.OperationPreviewDiff)
			_, err = fixture.service.CheckPreviewReceipt(bg, token, stale)
			if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "receipt_stale" {
				t.Fatalf("stale error = %v, want 409 receipt_stale", err)
			}

			// Finding 8: a consumption attempt presenting the recomputed
			// EDITED state inside a transaction must remain rejected — known-
			// stale input can never consume a receipt — and the rolled-back
			// transaction leaves the receipt unconsumed.
			tx, err := handle.DB.BeginTx(bg, nil)
			if err != nil {
				t.Fatalf("begin tx: %v", err)
			}
			_, err = fixture.service.ValidatePreviewReceipt(bg, tx, token, stale)
			_ = tx.Rollback()
			if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "receipt_stale" {
				t.Fatalf("stale consumption error = %v, want 409 receipt_stale", err)
			}
			record, err := fixture.service.CheckPreviewReceipt(bg, token, current)
			if err != nil {
				t.Fatalf("receipt was consumed by the rejected attempt: %v", err)
			}
			if record.ConsumedAt != nil {
				t.Fatalf("receipt consumed by a rejected attempt: %+v", record.ConsumedAt)
			}

			// Successful consumption uses a FRESH receipt issued against the
			// current (edited) state, consumed inside a transaction whose
			// current state matches.
			fresh, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture),
			})
			if err != nil {
				t.Fatalf("PreviewDiff(fresh): %v", err)
			}
			freshCurrent := currentValidationFromDiff(t, fixture, handle, application.ID, fresh.Diff, receipts.OperationPreviewDiff)
			tx, err = handle.DB.BeginTx(bg, nil)
			if err != nil {
				t.Fatalf("begin tx: %v", err)
			}
			if _, err := fixture.service.ValidatePreviewReceipt(bg, tx, fresh.Receipt.Token, freshCurrent); err != nil {
				_ = tx.Rollback()
				t.Fatalf("ValidatePreviewReceipt in tx: %v", err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatalf("commit: %v", err)
			}
			// A second first-time consumption of the consumed receipt is 409
			// receipt_stale.
			_, err = fixture.service.CheckPreviewReceipt(bg, fresh.Receipt.Token, freshCurrent)
			if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "receipt_stale" {
				t.Fatalf("consumed error = %v, want 409 receipt_stale", err)
			}
		})
	}
}

// TestPreviewDiffIdempotentReplayRedactsReceipt proves the API-008 integration
// of preview issuance (P4-003 fix round, finding 1) over the real stack on
// both backends: an ordinary same-key retry REPLAYS the original status and
// byte-identical bounded summary with receiptRedacted:true and NEVER a
// reusable raw token (no fresh receipt row is minted), while a same-key
// retry with a different payload is 409 idempotency_payload_mismatch.
func TestPreviewDiffIdempotentReplayRedactsReceipt(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			key := nextPreviewKey(t, fixture)
			cmd := PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        key,
			}
			first, err := fixture.service.PreviewDiff(bg, actor, cmd)
			if err != nil {
				t.Fatalf("PreviewDiff(first): %v", err)
			}
			if first.Replayed || first.Receipt.Token == "" {
				t.Fatalf("first = %+v, want first execution with the raw token", first)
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
			if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&count); err != nil {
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
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "idempotency_payload_mismatch" {
				t.Fatalf("changed-payload error = %v, want 409 idempotency_payload_mismatch", err)
			}
		})
	}
}

// TestPreviewDiffDeclaredRevisionBasisOrdering proves the ADR-0011 section 3
// step 4 ordering for the declared review basis (P4-003 fix round, finding 1):
// the completed-record lookup precedes the stale revision check, so an
// own-commit retry replays the original result even after the state moved
// past the declared revisions, while a FRESH key presenting the same stale
// declared basis is a recorded 409 diff_snapshot_changed that its own retry
// replays.
func TestPreviewDiffDeclaredRevisionBasisOrdering(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			probe, err := fixture.service.DiffEnvironments(bg, actor, DiffCommand{
				ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod",
			})
			if err != nil {
				t.Fatalf("DiffEnvironments: %v", err)
			}
			key := nextPreviewKey(t, fixture)
			cmd := PreviewDiffCommand{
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

			// Move the state past the declared basis.
			if _, err := fixture.store.PutValue(bg, application.ID, "prod", "app", "shared", "en", "moved"); err != nil {
				t.Fatalf("edit target: %v", err)
			}

			// The own-commit retry replays the original 200 — the completed
			// record is looked up BEFORE the stale revision check.
			retry, err := fixture.service.PreviewDiff(bg, actor, cmd)
			if err != nil {
				t.Fatalf("PreviewDiff(retry): %v", err)
			}
			if !retry.Replayed || retry.Status != 200 {
				t.Errorf("retry = %+v, want replayed 200 (completed-record lookup precedes stale checks)", retry)
			}

			// A FRESH key presenting the same now-stale declared basis is a
			// recorded 409 diff_snapshot_changed…
			staleCmd := cmd
			staleCmd.IdempotencyKey = nextPreviewKey(t, fixture)
			stale, err := fixture.service.PreviewDiff(bg, actor, staleCmd)
			if err != nil {
				t.Fatalf("PreviewDiff(stale basis): %v", err)
			}
			if stale.Status != 409 || stale.Code != CodeDiffSnapshotChanged {
				t.Fatalf("stale basis = %+v, want recorded 409 %s", stale, CodeDiffSnapshotChanged)
			}
			if stale.Err() == nil {
				t.Error("stale basis result.Err() = nil, want a 409 error")
			}
			// …and its own retry replays the recorded 409.
			staleRetry, err := fixture.service.PreviewDiff(bg, actor, staleCmd)
			if err != nil {
				t.Fatalf("PreviewDiff(stale retry): %v", err)
			}
			if !staleRetry.Replayed || staleRetry.Status != 409 {
				t.Errorf("stale retry = %+v, want replayed 409", staleRetry)
			}
		})
	}
}

// TestPreviewDiffExpiredKeyDoesNotReexecute proves the 410 half of the API-008
// integration (P4-003 fix round, finding 1): after idempotency expiry the same
// key is 410 idempotency_key_expired WITHOUT re-execution — no fresh receipt
// row is minted.
func TestPreviewDiffExpiredKeyDoesNotReexecute(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			key := nextPreviewKey(t, fixture)
			cmd := PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        key,
			}
			if _, err := fixture.service.PreviewDiff(bg, actor, cmd); err != nil {
				t.Fatalf("PreviewDiff(first): %v", err)
			}
			// Advance past the ULID timestamp + 400-day default retention.
			fixture.clock.Advance(400*24*time.Hour + time.Minute)
			_, err := fixture.service.PreviewDiff(bg, actor, cmd)
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 410 || serviceErr.Code != "idempotency_key_expired" {
				t.Fatalf("expired-key error = %v, want 410 idempotency_key_expired", err)
			}
			var count int
			if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&count); err != nil {
				t.Fatalf("count receipt records: %v", err)
			}
			if count != 1 {
				t.Errorf("receipt records = %d, want exactly 1 (expiry must not re-execute)", count)
			}
		})
	}
}

// TestPreviewDiffAuthorizationFailClosed proves PreviewDiff keeps the
// DiffEnvironments authorization boundary: content.read at whole-environment
// scope on BOTH sides, fail-closed — a caller without grants is denied
// before any receipt is issued and before the idempotency primitive runs.
func TestPreviewDiffAuthorizationFailClosed(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newReceiptsTestFixture(t, handle)
			bg := context.Background()
			application, _, _ := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			stranger, err := fixture.users.Create(bg, "stranger@example.com", "Stranger", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
			if err != nil {
				t.Fatalf("create stranger: %v", err)
			}
			strangerActor := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: stranger.ID}}
			_, err = fixture.service.PreviewDiff(bg, strangerActor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture),
			})
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 403 {
				t.Fatalf("error = %v, want 403 forbidden", err)
			}
			// No receipt record was issued for the denied caller, and the
			// denial never reached the idempotency primitive.
			var count int
			if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&count); err != nil {
				t.Fatalf("count receipt records: %v", err)
			}
			if count != 0 {
				t.Errorf("receipt records = %d, want 0 for a denied preview", count)
			}
			if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM idempotency_records").Scan(&count); err != nil {
				t.Fatalf("count idempotency records: %v", err)
			}
			if count != 0 {
				t.Errorf("idempotency records = %d, want 0 for a denied preview (authorization precedes the primitive)", count)
			}
		})
	}
}

// TestPreviewDiffReceiptsNotConfigured proves the fail-closed configuration
// gate: a translations Service built without the receipts primitive reports
// a coded internal error instead of issuing anything.
func TestPreviewDiffReceiptsNotConfigured(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle) // no Receipts wired
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedReceiptDiff(t, fixture, application.ID)

			_, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
				ApplicationSlug:       application.Slug,
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
				IdempotencyKey:        nextPreviewKey(t, fixture),
			})
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 500 || serviceErr.Code != CodeInternalError {
				t.Fatalf("error = %v, want 500 internal_error", err)
			}
		})
	}
}
