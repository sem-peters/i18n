package translations

import (
	"context"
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
// PreviewDiff issuance and ValidatePreviewReceipt revalidation over the real
// stack on SQLite always and PostgreSQL when I18N_CONFORMANCE_POSTGRES_DSN is
// set (the same dual-backend discipline as the rest of this package). The
// comprehensive dual-backend acceptance evidence lives in the conformance
// suite (`make conformance SUITE=diff_receipts` and `make security
// SUITE=diff_receipts`).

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
// revalidate inside its transaction.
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
			})
			if err != nil {
				t.Fatalf("PreviewDiff: %v", err)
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
			if binding.Operation != receipts.OperationDiffPreview {
				t.Errorf("operation = %q, want %q", binding.Operation, receipts.OperationDiffPreview)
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

// TestPreviewDiffCopyPreviewBindsApplyCopy proves a copy preview binds the
// APPLY operation it authorizes (exact operation binding, P4-003 ruling /
// ADR-0053; ADR-0016 wording), with the source environment and revision
// bound and no desired-payload hash.
func TestPreviewDiffCopyPreviewBindsApplyCopy(t *testing.T) {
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
				Operation:             receipts.OperationApplyCopy,
			})
			if err != nil {
				t.Fatalf("PreviewDiff: %v", err)
			}
			binding := result.Receipt.Record.Binding
			if binding.Operation != receipts.OperationApplyCopy {
				t.Errorf("operation = %q, want %q", binding.Operation, receipts.OperationApplyCopy)
			}
			if binding.SourceEnvironment != "dev" || binding.SourceContentRevision == "" {
				t.Errorf("copy receipt must bind the source: %+v", binding)
			}
			if binding.DesiredPayloadHash != "" {
				t.Errorf("copy receipt carries a desired-payload hash %q", binding.DesiredPayloadHash)
			}
		})
	}
}

// TestPreviewDiffRejectsInvalidOperations proves the fail-closed operation
// gate of PreviewDiff: the exact-replace preview (P4-007 scope — it diffs
// the desired payload against the target, not a source environment), the
// preview request operationIds (never bound into a receipt), and unknown
// operations are all 400 invalid_argument, and a desired-payload hash on a
// copy/diff receipt is rejected at issuance.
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
			}{
				{"exact-replace preview is P4-007 scope", receipts.OperationApplyExactReplace, "sha256:" + strings.Repeat("b", 64)},
				{"preview request operationId previewCopy", receipts.OperationPreviewCopy, ""},
				{"preview request operationId previewExactReplace", receipts.OperationPreviewExactReplace, ""},
				{"unknown operation", "applyExactReplce", ""},
				{"desired-payload hash on a diff receipt", receipts.OperationDiffPreview, "sha256:" + strings.Repeat("b", 64)},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					_, err := fixture.service.PreviewDiff(bg, actor, PreviewDiffCommand{
						ApplicationSlug:       application.Slug,
						SourceEnvironmentSlug: "dev",
						TargetEnvironmentSlug: "prod",
						Operation:             tc.operation,
						DesiredPayloadHash:    tc.payload,
					})
					var serviceErr *Error
					if !errors.As(err, &serviceErr) || serviceErr.Status != 400 || serviceErr.Code != CodeInvalidArgument {
						t.Fatalf("error = %v, want 400 invalid_argument", err)
					}
				})
			}
		})
	}
}

// TestValidatePreviewReceiptRoundTripAndCrossFlow proves the service-level
// revalidation entry point over the real stack on both backends: a matching
// current state validates, a cross-flow operation presentation is 409
// receipt_stale (exact operation binding, P4-003 ruling), a revision edit
// after issuance is 409 receipt_stale, and validation inside a transaction
// consumes the receipt so a second first-time consumption is 409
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
			})
			if err != nil {
				t.Fatalf("PreviewDiff: %v", err)
			}
			token := result.Receipt.Token

			// Matching current state validates (no transaction: no
			// consumption mark).
			current := currentValidationFromDiff(t, fixture, handle, application.ID, result.Diff, receipts.OperationDiffPreview)
			if _, err := fixture.service.ValidatePreviewReceipt(bg, nil, token, current); err != nil {
				t.Fatalf("ValidatePreviewReceipt: %v", err)
			}

			// Cross-flow consumption is forbidden: the diff-preview receipt
			// must not authorize a copy apply (P4-003 ruling, ADR-0053).
			crossFlow := current
			crossFlow.Operation = receipts.OperationApplyCopy
			_, err = fixture.service.ValidatePreviewReceipt(bg, nil, token, crossFlow)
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
			stale := currentValidationFromDiff(t, fixture, handle, application.ID, edited, receipts.OperationDiffPreview)
			_, err = fixture.service.ValidatePreviewReceipt(bg, nil, token, stale)
			if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "receipt_stale" {
				t.Fatalf("stale error = %v, want 409 receipt_stale", err)
			}

			// Validation inside a transaction consumes the receipt; a second
			// first-time consumption is 409 receipt_stale.
			tx, err := handle.DB.BeginTx(bg, nil)
			if err != nil {
				t.Fatalf("begin tx: %v", err)
			}
			if _, err := fixture.service.ValidatePreviewReceipt(bg, tx, token, current); err != nil {
				_ = tx.Rollback()
				t.Fatalf("ValidatePreviewReceipt in tx: %v", err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatalf("commit: %v", err)
			}
			_, err = fixture.service.ValidatePreviewReceipt(bg, nil, token, current)
			if !errors.As(err, &serviceErr) || serviceErr.Status != 409 || serviceErr.Code != "receipt_stale" {
				t.Fatalf("consumed error = %v, want 409 receipt_stale", err)
			}
		})
	}
}

// TestPreviewDiffAuthorizationFailClosed proves PreviewDiff keeps the
// DiffEnvironments authorization boundary: content.read at whole-environment
// scope on BOTH sides, fail-closed — a caller without grants is denied
// before any receipt is issued.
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
			})
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 403 {
				t.Fatalf("error = %v, want 403 forbidden", err)
			}
			// No receipt record was issued for the denied caller.
			var count int
			if err := handle.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM receipt_records").Scan(&count); err != nil {
				t.Fatalf("count receipt records: %v", err)
			}
			if count != 0 {
				t.Errorf("receipt records = %d, want 0 for a denied preview", count)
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
			})
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 500 || serviceErr.Code != CodeInternalError {
				t.Fatalf("error = %v, want 500 internal_error", err)
			}
		})
	}
}
