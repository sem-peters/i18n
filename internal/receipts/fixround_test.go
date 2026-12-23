package receipts

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file adds the P4-003 fix-round regression net (findings A–J of the
// fix brief): transactional consumption and the concurrent-loser mapping
// (A), fractional-timestamp cleanup boundaries and bounded batches (B),
// binding completeness (E), the error contract (F), generator hardening
// (G), and the ruling-3/4/5 behaviors. All storage-backed tests run on both
// backends through forEachBackend.

// ---- finding E: namespace-revision map validation at issuance ----

func TestBindingValidateNamespaceRevisionMap(t *testing.T) {
	t.Parallel()
	// Exact cover: keys equal the scope set — valid.
	if err := testBinding().Validate(); err != nil {
		t.Errorf("exact cover: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Binding)
	}{
		{"nil map with non-empty scope", func(b *Binding) { b.NamespaceContentRevisions = nil }},
		{"empty map with non-empty scope", func(b *Binding) { b.NamespaceContentRevisions = map[string]string{} }},
		{"incomplete map (missing scope namespace)", func(b *Binding) { b.NamespaceContentRevisions = map[string]string{"admin": "3"} }},
		{"unrelated map (extra key outside scope)", func(b *Binding) {
			b.NamespaceContentRevisions = map[string]string{"admin": "3", "app": "42", "other": "1"}
		}},
		{"wrong key set (same size, different keys)", func(b *Binding) {
			b.NamespaceContentRevisions = map[string]string{"admin": "3", "other": "42"}
		}},
		{"empty revision value", func(b *Binding) {
			b.NamespaceContentRevisions = map[string]string{"admin": "3", "app": ""}
		}},
		{"empty scope with non-empty map (ruling 4)", func(b *Binding) {
			b.ScopeNamespaces = nil
			b.NamespaceContentRevisions = map[string]string{"admin": "3"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := testBinding()
			tc.mutate(&b)
			if err := b.Validate(); !errors.Is(err, ErrInvalidBinding) {
				t.Errorf("error = %v, want ErrInvalidBinding", err)
			}
		})
	}
	// Ruling 4: empty scope with an empty (or nil) map is VALID.
	for _, m := range []map[string]string{nil, {}} {
		b := testBinding()
		b.ScopeNamespaces = nil
		b.NamespaceContentRevisions = m
		if err := b.Validate(); err != nil {
			t.Errorf("empty scope with map %v: %v, want valid (ruling 4)", m, err)
		}
	}
}

// ---- ruling 4: empty-scope issuance ----

func TestIssueEmptyScope(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("N")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()

		// DOM-003 permits zero-namespace applications: an empty namespace
		// scope with an empty revision map must issue a valid (empty)
		// review receipt (ruling 4).
		binding := testBinding()
		binding.ScopeNamespaces = nil
		binding.NamespaceContentRevisions = nil
		issued, err := service.Issue(ctx, binding)
		if err != nil {
			t.Fatalf("Issue(empty scope): %v", err)
		}
		if issued.Record.ExpiresAt.Sub(issued.Record.IssuedAt) != Validity {
			t.Errorf("validity = %s, want %s", issued.Record.ExpiresAt.Sub(issued.Record.IssuedAt), Validity)
		}

		// The empty receipt round-trips through storage and validates
		// against matching (also empty) current state.
		current := testValidation()
		current.ScopeNamespaces = nil
		current.NamespaceContentRevisions = nil
		record, err := validateInTx(t, service, handle, token, current)
		if err != nil {
			t.Fatalf("Validate(empty scope): %v", err)
		}
		if len(record.Binding.ScopeNamespaces) != 0 {
			t.Errorf("stored scope namespaces = %v, want empty", record.Binding.ScopeNamespaces)
		}
		if len(record.Binding.NamespaceContentRevisions) != 0 {
			t.Errorf("stored namespace revisions = %v, want empty", record.Binding.NamespaceContentRevisions)
		}

		// A non-empty current scope against the empty-scope receipt is a
		// deterministic mismatch (409 receipt_stale).
		mismatched := testValidation()
		if _, err := validateInTx(t, service, handle, token, mismatched); err == nil {
			t.Error("Validate with non-empty current scope against empty-scope receipt: want 409")
		} else {
			var contractErr *Error
			if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_stale" {
				t.Errorf("error = %v, want 409 receipt_stale", err)
			}
		}
	})
}

// ---- finding E: stored-binding closed-set revalidation at consumption ----

// insertRawRow inserts one receipt row directly through the store, bypassing
// issuance validation — the legacy / directly-inserted row scenario of
// finding E.
func insertRawRow(t *testing.T, service *Service, handle *contract.Handle, token string, binding Binding, issuedAt time.Time) {
	t.Helper()
	record := &Record{
		TokenHash: HashToken(token),
		Binding:   binding,
		IssuedAt:  issuedAt,
		ExpiresAt: issuedAt.Add(Validity),
	}
	if err := service.Store().Insert(context.Background(), record); err != nil {
		t.Fatalf("insert raw row: %v", err)
	}
}

func TestValidateLegacyStoredBindingRevalidation(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		service, err := NewService(handle.DB, handle.Backend, WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		now := clock.Now()

		// Each row's stored operation is NOT in the closed set of
		// registered receipt-bound operationIds, and the presented current
		// state mirrors it exactly — so WITHOUT the consumption-time
		// revalidation (finding E) exact-equality would let every one of
		// these pass and consume.
		cases := []struct {
			name      string
			operation string
		}{
			{"preview request operationId bound (forbidden)", OperationPreviewPreviousCopy},
			{"legacy pre-fix operation value applyCopy (unregistered)", "applyCopy"},
			{"legacy pre-fix operation value diffPreview (unregistered)", "diffPreview"},
			{"unknown operation", "totallyUnknownOp"},
		}
		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				token := numberedToken(9000 + i)
				binding := testBinding()
				binding.Operation = tc.operation
				insertRawRow(t, service, handle, token, binding, now)

				current := testValidation()
				current.Operation = tc.operation
				_, err := validateInTx(t, service, handle, token, current)
				var contractErr *Error
				if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_stale" {
					t.Fatalf("error = %v, want 409 receipt_stale", err)
				}
				if !errors.Is(err, ErrStale) {
					t.Errorf("error = %v, want ErrStale", err)
				}
				if !strings.Contains(err.Error(), "stored binding") {
					t.Errorf("error = %v, want the stored-binding revalidation path", err)
				}
				// The row must NOT have been consumed.
				record, lerr := service.Lookup(context.Background(), token)
				if lerr != nil {
					t.Fatalf("Lookup: %v", lerr)
				}
				if record == nil || record.ConsumedAt != nil {
					t.Errorf("record = %+v, want present and unconsumed", record)
				}
			})
		}

		// Control: a legitimately issued receipt still validates — the
		// revalidation must not reject well-formed rows.
		token := validTestToken("L")
		control, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)))
		if err != nil {
			t.Fatalf("NewService(control): %v", err)
		}
		if _, err := control.Issue(context.Background(), testBinding()); err != nil {
			t.Fatalf("Issue(control): %v", err)
		}
		if _, err := validateInTx(t, control, handle, token, testValidation()); err != nil {
			t.Errorf("control Validate: %v, want success", err)
		}
	})
}

// ---- ruling 5: Validate requires a transaction; Check is read-only ----

func TestValidateRequiresTransaction(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("M")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()
		if _, err := service.Issue(ctx, testBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}

		// A nil tx is a loud caller programming error — never a silent
		// reusable-receipt mode (ruling 5).
		_, err = service.Validate(ctx, nil, token, testValidation())
		if err == nil {
			t.Fatal("Validate with nil tx: want error")
		}
		var contractErr *Error
		if errors.As(err, &contractErr) {
			t.Errorf("nil-tx error = %v, want a plain programming error, not a contract rejection", err)
		}
		if !strings.Contains(err.Error(), "non-nil") {
			t.Errorf("nil-tx error = %v, want an actionable message", err)
		}

		// Nothing was consumed: the receipt still validates inside a tx.
		record, lerr := service.Lookup(ctx, token)
		if lerr != nil {
			t.Fatalf("Lookup: %v", lerr)
		}
		if record == nil || record.ConsumedAt != nil {
			t.Fatalf("record = %+v, want present and unconsumed after nil-tx rejection", record)
		}
		if _, err := validateInTx(t, service, handle, token, testValidation()); err != nil {
			t.Errorf("Validate in tx after nil-tx rejection: %v, want success", err)
		}
	})
}

func TestCheckReadOnlyNonAuthorizing(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("K")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()
		if _, err := service.Issue(ctx, testBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}

		// Check succeeds read-only...
		if _, err := service.Check(ctx, token, testValidation()); err != nil {
			t.Fatalf("Check: %v", err)
		}
		// ...and NEVER consumes: the receipt still validates (and consumes)
		// inside a real apply transaction afterwards.
		record, lerr := service.Lookup(ctx, token)
		if lerr != nil {
			t.Fatalf("Lookup: %v", lerr)
		}
		if record == nil || record.ConsumedAt != nil {
			t.Fatalf("record = %+v, want unconsumed after Check (non-authorizing)", record)
		}
		if _, err := validateInTx(t, service, handle, token, testValidation()); err != nil {
			t.Errorf("Validate after Check: %v, want success (Check must not burn the receipt)", err)
		}

		// Check reports the same rejections as Validate, without consuming.
		t.Run("rejections", func(t *testing.T) {
			mismatched := testValidation()
			mismatched.TargetContentRevision = "43"
			if _, err := service.Check(ctx, token, mismatched); err == nil {
				t.Error("Check with mismatched state: want 409")
			} else {
				var contractErr *Error
				if !errors.As(err, &contractErr) || contractErr.Code != "receipt_stale" {
					t.Errorf("error = %v, want 409 receipt_stale", err)
				}
			}
			if _, err := service.Check(ctx, "not-a-token", testValidation()); err == nil {
				t.Error("Check with malformed token: want 400")
			} else {
				var contractErr *Error
				if !errors.As(err, &contractErr) || contractErr.Code != "invalid_receipt" {
					t.Errorf("error = %v, want 400 invalid_receipt", err)
				}
			}
			if _, err := service.Check(ctx, validTestToken("Z"), testValidation()); err == nil {
				t.Error("Check with unknown token: want 400")
			}
			// Expired: advance past validity; Check reports receipt_expired.
			clock.Advance(Validity)
			if _, err := service.Check(ctx, token, testValidation()); err == nil {
				t.Error("Check with expired receipt: want 409")
			} else {
				var contractErr *Error
				if !errors.As(err, &contractErr) || contractErr.Code != "receipt_expired" {
					t.Errorf("error = %v, want 409 receipt_expired", err)
				}
			}
		})
	})
}

// ---- finding A: concurrent loser maps to 409 receipt_stale ----

func TestMarkConsumedTxLoserSignal(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("J")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()
		if _, err := service.Issue(ctx, testBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}
		tokenHash := HashToken(token)

		// Winner consumes and commits.
		tx1, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin tx1: %v", err)
		}
		if err := service.Store().MarkConsumedTx(ctx, tx1, tokenHash, clock.Now()); err != nil {
			t.Fatalf("MarkConsumedTx(winner): %v", err)
		}
		if err := tx1.Commit(); err != nil {
			t.Fatalf("commit tx1: %v", err)
		}

		// Loser: the conditional UPDATE affects 0 rows and must signal
		// ErrAlreadyConsumed (which Validate maps to 409 receipt_stale),
		// not a generic storage error.
		tx2, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin tx2: %v", err)
		}
		defer func() { _ = tx2.Rollback() }()
		err = service.Store().MarkConsumedTx(ctx, tx2, tokenHash, clock.Now())
		if !errors.Is(err, ErrAlreadyConsumed) {
			t.Errorf("loser error = %v, want ErrAlreadyConsumed", err)
		}
		if errors.Is(err, ErrStorageUnavailable) {
			t.Errorf("loser error = %v, must NOT be a storage failure", err)
		}
	})
}

func TestValidateConcurrentLoserReceiptStale(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		token := validTestToken("Q")
		service, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()
		if _, err := service.Issue(ctx, testBinding()); err != nil {
			t.Fatalf("Issue: %v", err)
		}

		// Genuine concurrent first-time applies of the SAME receipt, each
		// in its own transaction. Exactly one may consume; every loser must
		// get 409 receipt_stale (ErrAlreadyConsumed) — never a 500-class
		// storage error (finding A). On PostgreSQL losers either observe the
		// consumed row or lose the conditional UPDATE (0 rows); on SQLite
		// transactions serialize at BEGIN and losers observe the consumed
		// row. Both paths map to the same contract rejection.
		const callers = 4
		start := make(chan struct{})
		errs := make([]error, callers)
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				tx, err := handle.DB.BeginTx(ctx, nil)
				if err != nil {
					errs[i] = err
					return
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := service.Validate(ctx, tx, token, testValidation()); err != nil {
					errs[i] = err
					return
				}
				errs[i] = tx.Commit()
			}(i)
		}
		close(start)
		wg.Wait()

		var winners int
		for i, err := range errs {
			if err == nil {
				winners++
				continue
			}
			var contractErr *Error
			if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_stale" {
				t.Errorf("caller %d: error = %v, want 409 receipt_stale (never a storage/500 error)", i, err)
				continue
			}
			if !errors.Is(err, ErrAlreadyConsumed) {
				t.Errorf("caller %d: error = %v, want ErrAlreadyConsumed", i, err)
			}
		}
		if winners != 1 {
			t.Errorf("winners = %d, want exactly 1", winners)
		}
		// The receipt was consumed exactly once.
		record, lerr := service.Lookup(ctx, token)
		if lerr != nil {
			t.Fatalf("Lookup: %v", lerr)
		}
		if record == nil || record.ConsumedAt == nil {
			t.Errorf("record = %+v, want consumed exactly once", record)
		}
	})
}

// ---- finding G: token generator hardening ----

func TestIssueRejectsMalformedGeneratorToken(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		for name, generate := range map[string]func() (string, error){
			"malformed token": func() (string, error) { return "not-a-token", nil },
			"empty token":     func() (string, error) { return "", nil },
			"wrong prefix":    func() (string, error) { return "r2_" + strings.Repeat("A", 43), nil },
		} {
			t.Run(name, func(t *testing.T) {
				service, err := NewService(handle.DB, handle.Backend,
					WithServiceClock(clock.Now),
					WithServiceTokenGenerator(generate))
				if err != nil {
					t.Fatalf("NewService: %v", err)
				}
				_, err = service.Issue(context.Background(), testBinding())
				if err == nil {
					t.Fatal("Issue with faulty generator: want error")
				}
				// A faulty generator is a server-side fault, not a client
				// rejection: plain error, actionable message.
				var contractErr *Error
				if errors.As(err, &contractErr) {
					t.Errorf("error = %v, want a plain server-fault error, not a contract rejection", err)
				}
				if !strings.Contains(err.Error(), "generator") {
					t.Errorf("error = %v, want an actionable generator message", err)
				}
				// Nothing was persisted: a faulty double must not persist an
				// unreachable receipt (finding G).
				var count int
				if qerr := handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM receipt_records").Scan(&count); qerr != nil {
					t.Fatalf("count rows: %v", qerr)
				}
				if count != 0 {
					t.Errorf("receipt_records rows = %d, want 0 (nothing persisted)", count)
				}
			})
		}
	})
}

func TestDeterministicTokenGeneratorConcurrent(t *testing.T) {
	t.Parallel()
	// Finding G: the deterministic test double must be concurrency-safe —
	// no races, no duplicate tokens under concurrent issuance (run with
	// -race).
	const n = 64
	tokens := make([]string, n)
	for i := range tokens {
		tokens[i] = numberedToken(i)
	}
	generate := deterministicTokenGenerator(tokens...)
	results := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = generate()
		}(i)
	}
	wg.Wait()
	seen := make(map[string]int, n)
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		seen[results[i]]++
	}
	if len(seen) != n {
		t.Errorf("distinct tokens = %d, want %d (duplicates under concurrency)", len(seen), n)
	}
	for _, token := range tokens {
		if seen[token] != 1 {
			t.Errorf("token %q handed out %d times, want exactly 1", token, seen[token])
		}
	}
}

// ---- finding F: error contract ----

func TestIssueInvalidBindingValidationFailed(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		service, err := NewService(handle.DB, handle.Backend, WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		binding := testBinding()
		binding.ChangeSetHash = "not-a-hash"
		_, err = service.Issue(context.Background(), binding)
		var contractErr *Error
		if !errors.As(err, &contractErr) {
			t.Fatalf("error = %v, want a contract error", err)
		}
		// Ruling 2: issuance rejections use the registry-valid
		// validation_failed code; invalid_argument is CLI-local and
		// forbidden on the /v1 wire.
		if contractErr.Status != 400 || contractErr.Code != "validation_failed" {
			t.Errorf("error = %d %s, want 400 validation_failed", contractErr.Status, contractErr.Code)
		}
		if contractErr.Code == "invalid_argument" {
			t.Errorf("code = invalid_argument, forbidden on the /v1 wire (ruling 2)")
		}
		if !errors.Is(err, ErrInvalidBinding) {
			t.Errorf("error = %v, want ErrInvalidBinding in the chain", err)
		}
	})
}

func TestStorageErrorWrapsRootCause(t *testing.T) {
	t.Parallel()
	// Ruling 2 / finding F: the driver error is wrapped with %w so
	// errors.Is/As root-cause mapping works, while ErrStorageUnavailable
	// stays in the chain for the 503 database_unavailable mapping.
	root := errors.New("driver exploded")
	err := storageError("get receipt record", root)
	if !errors.Is(err, ErrStorageUnavailable) {
		t.Errorf("error = %v, want ErrStorageUnavailable in the chain", err)
	}
	if !errors.Is(err, root) {
		t.Errorf("error = %v, want the root cause reachable via errors.Is (%%w wrapping)", err)
	}
}

// ---- finding B: fractional-timestamp cleanup boundaries + bounded batches ----

// insertCleanupRows inserts receipt rows with crafted expiry timestamps
// directly through the store (cleanup is a store-level concern).
func insertCleanupRows(t *testing.T, handle *contract.Handle, rows map[string]time.Time, issuedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	tx, err := handle.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	store := NewStore(handle.DB, handle.Backend)
	for token, expiresAt := range rows {
		record := &Record{
			TokenHash: HashToken(token),
			Binding:   testBinding(),
			IssuedAt:  issuedAt,
			ExpiresAt: expiresAt,
		}
		if err := store.InsertTx(ctx, tx, record); err != nil {
			t.Fatalf("InsertTx(%s): %v", token, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func countReceiptRows(t *testing.T, handle *contract.Handle) int {
	t.Helper()
	var count int
	if err := handle.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM receipt_records").Scan(&count); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return count
}

func TestCleanupExpiredFractionalBoundaries(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		store := NewStore(handle.DB, handle.Backend)
		// H lands exactly on a second boundary: RFC3339Nano renders it
		// without a fractional component.
		H := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
		tokenA := numberedToken(100) // expires H-1ns   (fractional TEXT)
		tokenB := numberedToken(101) // expires H       (non-fractional TEXT)
		tokenC := numberedToken(102) // expires H+500ms (fractional TEXT — the hazard row)
		tokenD := numberedToken(103) // expires H+1s    (non-fractional TEXT)
		tokenE := numberedToken(104) // expires H-500ms (fractional TEXT)
		rows := map[string]time.Time{
			tokenA: H.Add(-time.Nanosecond),
			tokenB: H,
			tokenC: H.Add(500 * time.Millisecond),
			tokenD: H.Add(time.Second),
			tokenE: H.Add(-500 * time.Millisecond),
		}
		// Prove the lexicographic hazard this test guards against: C
		// expires 500ms AFTER B chronologically, yet its TEXT sorts BEFORE
		// B's because '.' < 'Z'. The old SQL `expires_at <= ?` delete
		// removed C up to a second early.
		if !(formatTimestamp(rows[tokenC]) < formatTimestamp(rows[tokenB])) {
			t.Fatalf("test setup invalid: %q should sort before %q lexicographically",
				formatTimestamp(rows[tokenC]), formatTimestamp(rows[tokenB]))
		}
		if got := formatTimestamp(H); got != "2026-01-02T03:04:05Z" {
			t.Fatalf("formatTimestamp(H) = %q, want no fraction", got)
		}
		if got := formatTimestamp(rows[tokenC]); got != "2026-01-02T03:04:05.5Z" {
			t.Fatalf("formatTimestamp(C) = %q, want trimmed fraction", got)
		}
		insertCleanupRows(t, handle, rows, H.Add(-Validity))

		present := func(token string) bool {
			record, err := store.GetByHash(ctx, HashToken(token))
			if err != nil {
				t.Fatalf("GetByHash: %v", err)
			}
			return record != nil
		}
		cleanup := func(horizon time.Time) int64 {
			deleted, err := store.CleanupExpired(ctx, horizon)
			if err != nil {
				t.Fatalf("CleanupExpired(%s): %v", horizon, err)
			}
			return deleted
		}

		// Immediately before B's boundary (H-1ns): A and E are at/past
		// their expiry; B, C, D survive.
		if deleted := cleanup(H.Add(-time.Nanosecond)); deleted != 2 {
			t.Errorf("cleanup(H-1ns) deleted = %d, want 2 (A, E)", deleted)
		}
		if present(tokenA) || present(tokenE) {
			t.Error("A and E must be deleted at H-1ns")
		}
		if !present(tokenB) || !present(tokenC) || !present(tokenD) {
			t.Error("B, C, D must survive cleanup at H-1ns")
		}

		// At B's boundary (H): B is deleted (inclusive boundary). C must
		// SURVIVE — this is the fractional hazard: C's TEXT sorts before
		// H's TEXT, so a SQL lexicographic delete would have removed a row
		// that expires 500ms in the future.
		if deleted := cleanup(H); deleted != 1 {
			t.Errorf("cleanup(H) deleted = %d, want 1 (B)", deleted)
		}
		if present(tokenB) {
			t.Error("B must be deleted at its expiry boundary (inclusive)")
		}
		if !present(tokenC) {
			t.Error("C must SURVIVE cleanup at H — it expires 500ms in the future (fractional-TEXT hazard)")
		}
		if !present(tokenD) {
			t.Error("D must survive cleanup at H")
		}

		// At C's boundary (H+500ms): C is deleted (inclusive).
		if deleted := cleanup(H.Add(500 * time.Millisecond)); deleted != 1 {
			t.Errorf("cleanup(H+500ms) deleted = %d, want 1 (C)", deleted)
		}
		if present(tokenC) {
			t.Error("C must be deleted at its expiry boundary")
		}
		if !present(tokenD) {
			t.Error("D must survive cleanup at H+500ms")
		}

		// Immediately before D's boundary: nothing is deleted.
		if deleted := cleanup(H.Add(time.Second - time.Nanosecond)); deleted != 0 {
			t.Errorf("cleanup(H+1s-1ns) deleted = %d, want 0", deleted)
		}
		if !present(tokenD) {
			t.Error("D must survive immediately before its boundary")
		}
		// At D's boundary: D is deleted.
		if deleted := cleanup(H.Add(time.Second)); deleted != 1 {
			t.Errorf("cleanup(H+1s) deleted = %d, want 1 (D)", deleted)
		}
		if count := countReceiptRows(t, handle); count != 0 {
			t.Errorf("rows after full cleanup = %d, want 0", count)
		}
	})
}

func TestCleanupExpiredBoundedBatches(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		store := NewStore(handle.DB, handle.Backend)
		H := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)

		// More prefilter rows than one batch: 750 deletable rows plus 100
		// hazard-zone rows (expire at H+500ms — inside the +1s superset
		// prefilter but NOT deletable at H). The keyset pagination must
		// walk past the kept rows across pages and delete exactly the
		// deletable set, holding the writer lock only per batch.
		rows := make(map[string]time.Time)
		for i := 0; i < cleanupBatchSize+250; i++ {
			rows[numberedToken(i)] = H.Add(-time.Second)
		}
		for i := 0; i < 100; i++ {
			rows[numberedToken(10000+i)] = H.Add(500 * time.Millisecond)
		}
		insertCleanupRows(t, handle, rows, H.Add(-Validity))
		if got := countReceiptRows(t, handle); got != len(rows) {
			t.Fatalf("rows inserted = %d, want %d", got, len(rows))
		}

		deleted, err := store.CleanupExpired(ctx, H)
		if err != nil {
			t.Fatalf("CleanupExpired: %v", err)
		}
		if want := int64(cleanupBatchSize + 250); deleted != want {
			t.Errorf("deleted = %d, want %d (all deletable rows across batches)", deleted, want)
		}
		if remaining := countReceiptRows(t, handle); remaining != 100 {
			t.Errorf("remaining rows = %d, want 100 (hazard-zone rows must survive)", remaining)
		}

		// At the hazard rows' own boundary they are deleted too.
		deleted, err = store.CleanupExpired(ctx, H.Add(500*time.Millisecond))
		if err != nil {
			t.Fatalf("CleanupExpired at hazard boundary: %v", err)
		}
		if deleted != 100 {
			t.Errorf("deleted at hazard boundary = %d, want 100", deleted)
		}
		if remaining := countReceiptRows(t, handle); remaining != 0 {
			t.Errorf("remaining rows = %d, want 0", remaining)
		}
	})
}
