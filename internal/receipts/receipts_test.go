package receipts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// openTestDB opens an isolated database through the real adapter and applies
// the production migrations, so the receipts tests exercise the real schema
// on both backends (ARC-003).
func openTestDB(t *testing.T, backend contract.Backend) *contract.Handle {
	t.Helper()
	ctx := context.Background()
	var handle *contract.Handle
	var err error
	switch backend {
	case contract.BackendSQLite:
		handle, err = sqlite.OpenIsolated(ctx, contract.Config{
			Backend:   contract.BackendSQLite,
			Directory: t.TempDir(),
		})
	case contract.BackendPostgreSQL:
		dsn := strings.TrimSpace(os.Getenv("I18N_CONFORMANCE_POSTGRES_DSN"))
		if dsn == "" {
			t.Skip("PostgreSQL DSN not configured; set I18N_CONFORMANCE_POSTGRES_DSN to run the PostgreSQL leg")
		}
		handle, err = postgres.OpenIsolated(ctx, contract.Config{
			Backend: contract.BackendPostgreSQL,
			DSN:     dsn,
		})
	default:
		t.Fatalf("unsupported backend %q", backend)
	}
	if err != nil {
		t.Fatalf("open isolated %s: %v", backend, err)
	}
	t.Cleanup(func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close %s handle: %v", backend, err)
		}
	})
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate %s: %v", backend, err)
	}
	return handle
}

// forEachBackend runs the test body against SQLite always and PostgreSQL
// when a DSN is configured.
func forEachBackend(t *testing.T, body func(t *testing.T, handle *contract.Handle)) {
	t.Helper()
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			body(t, handle)
		})
	}
}

// newManualClock returns a manual clock starting at a fixed instant.
func newManualClock() *testutil.ManualClock {
	return testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
}

// testBinding builds a valid diff-preview binding for tests.
func testBinding() Binding {
	return Binding{
		Operation:                 OperationPreviewDiff,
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
		ChangeCounts:              ChangeCounts{CreatedKeys: 1, ModifiedKeys: 2, DeletedKeys: 3, CreatedValues: 4, ModifiedValues: 5, DeletedValues: 6, MissingValues: 7},
	}
}

// testExactReplaceBinding builds a valid exact-replace binding. Per the
// exact operation-binding ruling (P4-003, ADR-0053), the preview issuance
// binds the APPLY operation it authorizes (ADR-0016: "An exact-replace
// receipt binds: operation applyExactReplace").
func testExactReplaceBinding() Binding {
	return Binding{
		Operation:         OperationApplyExactReplace,
		ApplicationSlug:   "acme",
		TargetEnvironment: "prod",
		// Exact-replace receipts have NO source (ADR-0016).
		ScopeNamespaces:           []string{"admin", "app"},
		ScopeLocales:              []string{"en", "de"},
		TargetContentRevision:     "42",
		NamespaceContentRevisions: map[string]string{"admin": "3", "app": "42"},
		StructureRevision:         "5",
		DesiredPayloadHash:        "sha256:" + strings.Repeat("b", 64),
		ChangeSetHash:             "sha256:" + strings.Repeat("c", 64),
		ChangeCounts:              ChangeCounts{CreatedKeys: 1, ModifiedKeys: 2, DeletedKeys: 3, CreatedValues: 4, ModifiedValues: 5, DeletedValues: 6, MissingValues: 7},
	}
}

// testValidation builds the matching current-state validation for
// testBinding. It carries the same ChangeCounts as the binding: ruling 3
// enforces the bounded change counts at consumption, so a validation without
// them is a deterministic mismatch.
func testValidation() Validation {
	return Validation{
		Operation:                 OperationPreviewDiff,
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
		ChangeCounts:              ChangeCounts{CreatedKeys: 1, ModifiedKeys: 2, DeletedKeys: 3, CreatedValues: 4, ModifiedValues: 5, DeletedValues: 6, MissingValues: 7},
	}
}

// deterministicTokenGenerator returns a token generator that produces a
// fixed token sequence for tests. P4-003 fix round, finding G: the index is
// mutex-guarded — the former unsynchronized closure raced and could hand out
// duplicate tokens under concurrent issuance.
func deterministicTokenGenerator(tokens ...string) func() (string, error) {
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

// validTestToken returns a syntactically valid test token.
func validTestToken(fill string) string {
	return TokenPrefix + strings.Repeat(fill, 43)
}

// numberedToken returns the i-th syntactically valid distinct test token
// (zero-padded decimal fills the 43-character grammar).
func numberedToken(i int) string {
	return fmt.Sprintf("%s%043d", TokenPrefix, i)
}

// validateInTx runs service.Validate inside a fresh transaction and rolls it
// back, for tests that exercise the consuming path without persisting the
// consumption. Tests that need the consumption to commit manage the
// transaction themselves.
func validateInTx(t *testing.T, service *Service, handle *contract.Handle, token string, current Validation) (*Record, error) {
	t.Helper()
	tx, err := handle.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	return service.Validate(context.Background(), tx, token, current)
}

// ---- token format tests ----

func TestGenerateTokenFormat(t *testing.T) {
	t.Parallel()
	token, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if !ValidTokenFormat(token) {
		t.Errorf("token %q does not match ^r1_[A-Za-z0-9_-]{43}$", token)
	}
	if len(token) != TokenLength {
		t.Errorf("token length = %d, want %d", len(token), TokenLength)
	}
	// Two tokens must differ (CSPRNG entropy).
	other, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if token == other {
		t.Error("two generated tokens are identical; CSPRNG entropy is not varying")
	}
}

func TestValidTokenFormat(t *testing.T) {
	t.Parallel()
	valid := []string{
		"r1_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"r1_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"r1_0123456789abcdefghijklmnopqrstuvwxyzABCDEFG",
		// The base64url-specific alphabet characters at exactly 43 chars.
		validTestToken("-"),
		validTestToken("_"),
	}
	for _, token := range valid {
		if !ValidTokenFormat(token) {
			t.Errorf("ValidTokenFormat(%q) = false, want true", token)
		}
	}
	invalid := []string{
		"",
		"r1_",
		"r1_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",   // 42 chars
		"r1_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", // 44 chars
		"r2_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",  // wrong prefix
		"r1_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA!",  // invalid char
		"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", // no prefix
	}
	for _, token := range invalid {
		if ValidTokenFormat(token) {
			t.Errorf("ValidTokenFormat(%q) = true, want false", token)
		}
	}
}

func TestHashTokenDeterministic(t *testing.T) {
	t.Parallel()
	token := validTestToken("A")
	hash1 := HashToken(token)
	hash2 := HashToken(token)
	if hash1 != hash2 {
		t.Errorf("HashToken not deterministic: %q vs %q", hash1, hash2)
	}
	// Verify it is the expected SHA-256 hex digest.
	digest := sha256.Sum256([]byte(token))
	want := hex.EncodeToString(digest[:])
	if hash1 != want {
		t.Errorf("HashToken = %q, want %q", hash1, want)
	}
}

func TestConstantTimeEqual(t *testing.T) {
	t.Parallel()
	if !ConstantTimeEqual("abc", "abc") {
		t.Error("ConstantTimeEqual(abc, abc) = false, want true")
	}
	if ConstantTimeEqual("abc", "abd") {
		t.Error("ConstantTimeEqual(abc, abd) = true, want false")
	}
	if ConstantTimeEqual("abc", "abcd") {
		t.Error("ConstantTimeEqual(abc, abcd) = true, want false (length mismatch)")
	}
}

// ---- binding validation tests ----

func TestBindingValidate(t *testing.T) {
	t.Parallel()
	if err := testBinding().Validate(); err != nil {
		t.Errorf("testBinding().Validate(): %v", err)
	}
	if err := testExactReplaceBinding().Validate(); err != nil {
		t.Errorf("testExactReplaceBinding().Validate(): %v", err)
	}

	// Exact-replace receipts must NOT have a source.
	bad := testExactReplaceBinding()
	bad.SourceEnvironment = "dev"
	if err := bad.Validate(); !errors.Is(err, ErrInvalidBinding) {
		t.Errorf("exact-replace with source: error = %v, want ErrInvalidBinding", err)
	}

	// Copy/diff receipts MUST have a source.
	bad = testBinding()
	bad.SourceEnvironment = ""
	if err := bad.Validate(); !errors.Is(err, ErrInvalidBinding) {
		t.Errorf("diff without source: error = %v, want ErrInvalidBinding", err)
	}

	// Copy/diff receipts must NOT have a desired-payload hash.
	bad = testBinding()
	bad.DesiredPayloadHash = "sha256:" + strings.Repeat("d", 64)
	if err := bad.Validate(); !errors.Is(err, ErrInvalidBinding) {
		t.Errorf("diff with desired-payload hash: error = %v, want ErrInvalidBinding", err)
	}

	// Exact-replace receipts MUST have a desired-payload hash.
	bad = testExactReplaceBinding()
	bad.DesiredPayloadHash = ""
	if err := bad.Validate(); !errors.Is(err, ErrInvalidBinding) {
		t.Errorf("exact-replace without desired-payload hash: error = %v, want ErrInvalidBinding", err)
	}

	// Change-set hash must be a sha256: hex digest.
	bad = testBinding()
	bad.ChangeSetHash = "not-a-hash"
	if err := bad.Validate(); !errors.Is(err, ErrInvalidBinding) {
		t.Errorf("bad change-set hash: error = %v, want ErrInvalidBinding", err)
	}

	// Exact operation binding (P4-003 ruling, ADR-0053): preview request
	// operationIds are never bound into a receipt — a preview issuance binds
	// the apply operation it authorizes.
	bad = testExactReplaceBinding()
	bad.Operation = OperationPreviewExactReplace
	if err := bad.Validate(); !errors.Is(err, ErrInvalidBinding) {
		t.Errorf("preview operation bound: error = %v, want ErrInvalidBinding", err)
	}
	bad = testBinding()
	bad.Operation = OperationPreviewPreviousCopy
	if err := bad.Validate(); !errors.Is(err, ErrInvalidBinding) {
		t.Errorf("preview copy operation bound: error = %v, want ErrInvalidBinding", err)
	}

	// The bindable operation set is closed: unknown operations are rejected
	// at issuance (fail-closed).
	bad = testBinding()
	bad.Operation = "applyExactReplce"
	if err := bad.Validate(); !errors.Is(err, ErrInvalidBinding) {
		t.Errorf("unknown operation: error = %v, want ErrInvalidBinding", err)
	}
}

// ---- service tests over both backends ----

func TestIssueAndValidateSuccess(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("A")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)),
		)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()

		issued, err := service.Issue(ctx, testBinding())
		if err != nil {
			t.Fatalf("Issue: %v", err)
		}
		if issued.Token != token {
			t.Errorf("issued token = %q, want %q", issued.Token, token)
		}
		// issuedAt and expiresAt are exactly 900 seconds apart.
		if issued.Record.ExpiresAt.Sub(issued.Record.IssuedAt) != Validity {
			t.Errorf("validity = %s, want %s", issued.Record.ExpiresAt.Sub(issued.Record.IssuedAt), Validity)
		}

		// Validate with matching current state succeeds inside the apply
		// transaction (ruling 5: consumption requires a tx).
		record, err := validateInTx(t, service, handle, token, testValidation())
		if err != nil {
			t.Fatalf("Validate: %v", err)
		}
		if record == nil {
			t.Fatal("Validate returned nil record")
		}
		if record.Binding.Operation != OperationPreviewDiff {
			t.Errorf("record operation = %q, want %q", record.Binding.Operation, OperationPreviewDiff)
		}
	})
}

func TestValidateMalformedToken(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		service, err := NewService(handle.DB, handle.Backend, WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}

		_, err = validateInTx(t, service, handle, "not-a-valid-token", testValidation())
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 400 || contractErr.Code != "invalid_receipt" {
			t.Fatalf("error = %v, want 400 invalid_receipt", err)
		}
		if !errors.Is(err, ErrInvalidToken) {
			t.Errorf("error = %v, want ErrInvalidToken", err)
		}
	})
}

func TestValidateUnknownToken(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		service, err := NewService(handle.DB, handle.Backend, WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}

		// Syntactically valid but never issued.
		_, err = validateInTx(t, service, handle, validTestToken("Z"), testValidation())
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 400 || contractErr.Code != "invalid_receipt" {
			t.Fatalf("error = %v, want 400 invalid_receipt", err)
		}
	})
}

func TestValidateExpiredReceipt(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("B")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)),
		)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()

		if _, err := service.Issue(ctx, testBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}

		// Advance to exactly the expiry boundary: now >= expiresAt is expired.
		clock.Advance(Validity)
		_, err = validateInTx(t, service, handle, token, testValidation())
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_expired" {
			t.Fatalf("error = %v, want 409 receipt_expired", err)
		}
		if !errors.Is(err, ErrExpired) {
			t.Errorf("error = %v, want ErrExpired", err)
		}
	})
}

func TestValidateJustBeforeExpiry(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("C")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)),
		)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()

		if _, err := service.Issue(ctx, testBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}

		// One nanosecond before expiry: still valid.
		clock.Advance(Validity - time.Nanosecond)
		if _, err := validateInTx(t, service, handle, token, testValidation()); err != nil {
			t.Fatalf("Validate just before expiry: %v", err)
		}
	})
}

func TestValidateStaleBindings(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		tok := validTestToken("D")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(tok)),
		)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()

		if _, err := service.Issue(ctx, testBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}

		cases := []struct {
			name   string
			mutate func(*Validation)
		}{
			{"target content revision changed", func(v *Validation) { v.TargetContentRevision = "43" }},
			{"source content revision changed", func(v *Validation) { v.SourceContentRevision = "8" }},
			{"structure revision changed", func(v *Validation) { v.StructureRevision = "6" }},
			{"target environment changed", func(v *Validation) { v.TargetEnvironment = "staging" }},
			{"source environment changed", func(v *Validation) { v.SourceEnvironment = "staging" }},
			{"application changed", func(v *Validation) { v.ApplicationSlug = "other" }},
			{"scope namespaces changed", func(v *Validation) { v.ScopeNamespaces = []string{"app"} }},
			{"scope locales changed", func(v *Validation) { v.ScopeLocales = []string{"en"} }},
			{"namespace revisions changed", func(v *Validation) { v.NamespaceContentRevisions = map[string]string{"admin": "3", "app": "43"} }},
			// Ruling 3: the bounded change counts are enforced at
			// consumption — a deterministic mismatch is 409 receipt_stale.
			{"change counts changed", func(v *Validation) { v.ChangeCounts.CreatedKeys = 99 }},
			// Exact operation binding (P4-003 ruling, ADR-0053): a
			// diff-preview receipt must NEVER authorize a copy or
			// exact-replace apply — cross-flow consumption is 409
			// receipt_stale.
			{"operation mismatch: diff preview must not authorize copy apply", func(v *Validation) { v.Operation = OperationApplyPreviousCopy }},
			{"operation mismatch: diff preview must not authorize exact-replace apply", func(v *Validation) { v.Operation = OperationApplyExactReplace }},
			{"operation mismatch: diff preview must not authorize preview request operation", func(v *Validation) { v.Operation = OperationPreviewPreviousCopy }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				current := testValidation()
				tc.mutate(&current)
				_, err := validateInTx(t, service, handle, tok, current)
				var contractErr *Error
				if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_stale" {
					t.Fatalf("error = %v, want 409 receipt_stale", err)
				}
				if !errors.Is(err, ErrStale) {
					t.Errorf("error = %v, want ErrStale", err)
				}
			})
		}

		// Ruling 2: a change-set hash mismatch is 409 receipt_hash_mismatch
		// (the registered code), NOT receipt_stale.
		t.Run("change-set hash changed is receipt_hash_mismatch", func(t *testing.T) {
			current := testValidation()
			current.ChangeSetHash = "sha256:" + strings.Repeat("e", 64)
			_, err := validateInTx(t, service, handle, tok, current)
			var contractErr *Error
			if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_hash_mismatch" {
				t.Fatalf("error = %v, want 409 receipt_hash_mismatch", err)
			}
			if !errors.Is(err, ErrHashMismatch) {
				t.Errorf("error = %v, want ErrHashMismatch", err)
			}
		})
	})
}

func TestValidateExactReplaceReceipt(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("E")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)),
		)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()

		if _, err := service.Issue(ctx, testExactReplaceBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}

		// Matching apply validation succeeds: the receipt binds
		// OperationApplyExactReplace (the apply operation the preview
		// issuance authorizes, ADR-0016 wording) and the apply presents
		// exactly that operation — exact equality, no preview→apply mapping.
		// The transaction is rolled back so the cross-flow checks below
		// still see an unconsumed receipt.
		current := Validation{
			Operation:         OperationApplyExactReplace,
			ApplicationSlug:   "acme",
			TargetEnvironment: "prod",
			// No source for exact-replace.
			ScopeNamespaces:           []string{"admin", "app"},
			ScopeLocales:              []string{"en", "de"},
			TargetContentRevision:     "42",
			NamespaceContentRevisions: map[string]string{"admin": "3", "app": "42"},
			StructureRevision:         "5",
			DesiredPayloadHash:        "sha256:" + strings.Repeat("b", 64),
			ChangeSetHash:             "sha256:" + strings.Repeat("c", 64),
			ChangeCounts:              ChangeCounts{CreatedKeys: 1, ModifiedKeys: 2, DeletedKeys: 3, CreatedValues: 4, ModifiedValues: 5, DeletedValues: 6, MissingValues: 7},
		}
		if _, err := validateInTx(t, service, handle, token, current); err != nil {
			t.Fatalf("Validate exact-replace apply: %v", err)
		}

		// Cross-flow consumption is forbidden (P4-003 ruling, ADR-0053): the
		// exact-replace receipt must never authorize a copy apply or a diff
		// review — each is 409 receipt_stale.
		for _, crossOperation := range []string{OperationApplyPreviousCopy, OperationPreviewDiff, OperationPreviewExactReplace} {
			cross := current
			cross.Operation = crossOperation
			_, err := validateInTx(t, service, handle, token, cross)
			var contractErr *Error
			if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_stale" {
				t.Errorf("cross-flow operation %q: error = %v, want 409 receipt_stale", crossOperation, err)
			}
			if !errors.Is(err, ErrStale) {
				t.Errorf("cross-flow operation %q: error = %v, want ErrStale", crossOperation, err)
			}
		}
	})
}

func TestValidateExactReplaceDesiredPayloadHashMismatch(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("F")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)),
		)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()

		if _, err := service.Issue(ctx, testExactReplaceBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}

		current := Validation{
			Operation:                 OperationApplyExactReplace,
			ApplicationSlug:           "acme",
			TargetEnvironment:         "prod",
			ScopeNamespaces:           []string{"admin", "app"},
			ScopeLocales:              []string{"en", "de"},
			TargetContentRevision:     "42",
			NamespaceContentRevisions: map[string]string{"admin": "3", "app": "42"},
			StructureRevision:         "5",
			DesiredPayloadHash:        "sha256:" + strings.Repeat("f", 64), // different!
			ChangeSetHash:             "sha256:" + strings.Repeat("c", 64),
			ChangeCounts:              ChangeCounts{CreatedKeys: 1, ModifiedKeys: 2, DeletedKeys: 3, CreatedValues: 4, ModifiedValues: 5, DeletedValues: 6, MissingValues: 7},
		}
		// Ruling 2: a desired-payload hash mismatch is 409
		// receipt_hash_mismatch (the registered code), not receipt_stale.
		_, err = validateInTx(t, service, handle, token, current)
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_hash_mismatch" {
			t.Fatalf("error = %v, want 409 receipt_hash_mismatch", err)
		}
		if !errors.Is(err, ErrHashMismatch) {
			t.Errorf("error = %v, want ErrHashMismatch", err)
		}
	})
}

func TestValidateConsumedReceipt(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("G")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)),
		)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()

		if _, err := service.Issue(ctx, testBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}

		// First validation inside a transaction consumes the receipt.
		tx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		if _, err := service.Validate(ctx, tx, token, testValidation()); err != nil {
			_ = tx.Rollback()
			t.Fatalf("first Validate: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}

		// Second first-time validation (a fresh apply, not an API-008
		// replay) is rejected as already consumed.
		_, err = validateInTx(t, service, handle, token, testValidation())
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_stale" {
			t.Fatalf("error = %v, want 409 receipt_stale", err)
		}
		if !errors.Is(err, ErrAlreadyConsumed) {
			t.Errorf("error = %v, want ErrAlreadyConsumed", err)
		}
	})
}

func TestRetentionNeverExtendsValidity(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("H")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)),
		)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()

		if _, err := service.Issue(ctx, testBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}

		// Advance far past the 15-minute validity but well within any
		// record-retention window (simulating 400-day metadata retention).
		clock.Advance(400 * 24 * time.Hour)

		// The metadata row still exists...
		record, err := service.Lookup(ctx, token)
		if err != nil {
			t.Fatalf("Lookup: %v", err)
		}
		if record == nil {
			t.Fatal("metadata row was removed; retention should preserve it")
		}

		// ...but validation still returns 409 receipt_expired: retention
		// never extends validity (ADR-0016, ADR-0011 section 5).
		_, err = validateInTx(t, service, handle, token, testValidation())
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_expired" {
			t.Fatalf("error = %v, want 409 receipt_expired", err)
		}
	})
}

func TestCleanupExpired(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("I")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)),
		)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()

		if _, err := service.Issue(ctx, testBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}

		// Cleanup with a horizon before expiry removes nothing.
		deleted, err := service.Store().CleanupExpired(ctx, clock.Now())
		if err != nil {
			t.Fatalf("CleanupExpired: %v", err)
		}
		if deleted != 0 {
			t.Errorf("deleted = %d, want 0 (receipt not past horizon)", deleted)
		}

		// Advance past expiry and clean up with a horizon at now.
		clock.Advance(Validity + time.Second)
		deleted, err = service.Store().CleanupExpired(ctx, clock.Now())
		if err != nil {
			t.Fatalf("CleanupExpired: %v", err)
		}
		if deleted != 1 {
			t.Errorf("deleted = %d, want 1", deleted)
		}

		// The record is gone.
		record, err := service.Lookup(ctx, token)
		if err != nil {
			t.Fatalf("Lookup: %v", err)
		}
		if record != nil {
			t.Error("record still exists after cleanup")
		}

		// Validation now returns 400 invalid_receipt (unknown token), not
		// 409 receipt_expired — cleanup removed the row, and the registry
		// answers unknown tokens with 400 per ADR-0016.
		_, err = validateInTx(t, service, handle, token, testValidation())
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 400 || contractErr.Code != "invalid_receipt" {
			t.Fatalf("error = %v, want 400 invalid_receipt after cleanup", err)
		}
	})
}
