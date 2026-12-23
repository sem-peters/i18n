package receipts

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	moderncsqlite "modernc.org/sqlite"
)

// This file adds the P4-003 fix round C regression net for the receipts
// package (coordinator rulings R-E, R-J, R-P, R-R, recorded in ADR-0053):
// the fixed 900-second validity-interval revalidation (R-E), scope
// uniqueness and canonicality at issuance and stored-binding revalidation
// (R-J), set-based batch cleanup deletes with batch-local counts and
// EXPLAIN-verified access paths (R-P), and the operation-constant
// classification pin (R-R). Storage-backed tests run on both backends
// through forEachBackend unless noted.

// ---- R-E: fixed 900-second validity-interval revalidation ----

// insertRawRowWithExpiry inserts one receipt row directly through the store
// with a crafted validity interval, bypassing issuance — the legacy /
// directly-inserted row scenario of ruling R-E.
func insertRawRowWithExpiry(t *testing.T, service *Service, handle *contract.Handle, token string, binding Binding, issuedAt, expiresAt time.Time) {
	t.Helper()
	record := &Record{
		TokenHash: HashToken(token),
		Binding:   binding,
		IssuedAt:  issuedAt,
		ExpiresAt: expiresAt,
	}
	if err := service.Store().Insert(context.Background(), record); err != nil {
		t.Fatalf("insert raw row: %v", err)
	}
}

// TestValidateRejectsNonFixedValidityInterval_RE proves that consumption
// reverifies the stored expiresAt - issuedAt == 900s EXACTLY (coordinator
// ruling R-E, recorded in ADR-0053; ADR-0016: "issuedAt and expiresAt are
// exactly 900 seconds apart"): a legacy or directly inserted row with an
// extended — or shortened — interval is rejected 409 receipt_stale, whether
// presented through the consuming Validate or the read-only Check. A
// legitimately issued receipt (exactly 900 seconds) still validates.
func TestValidateRejectsNonFixedValidityInterval_RE(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		service, err := NewService(handle.DB, handle.Backend, WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()
		now := clock.Now()

		cases := []struct {
			name     string
			issuedAt time.Time
			expires  time.Time
		}{
			{"extended interval (legacy row)", now, now.Add(Validity + time.Hour)},
			{"shortened interval", now, now.Add(Validity - time.Hour)},
			// Past its stored expiry AND a wrong interval: the interval
			// revalidation precedes the expiry comparison, so the row is
			// uniformly classified receipt_stale (ruling R-E).
			{"extended interval already past stored expiry", now.Add(-2 * time.Hour), now},
		}
		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				token := numberedToken(7000 + i)
				insertRawRowWithExpiry(t, service, handle, token, testBinding(), tc.issuedAt, tc.expires)
				current := testValidation()

				_, err := validateInTx(t, service, handle, token, current)
				var contractErr *Error
				if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_stale" {
					t.Fatalf("Validate error = %v, want 409 receipt_stale", err)
				}
				if !errors.Is(err, ErrStale) {
					t.Errorf("Validate error = %v, want ErrStale", err)
				}
				// The read-only Check path revalidates the same interval.
				if _, err := service.Check(ctx, token, current); !errors.As(err, &contractErr) || contractErr.Code != "receipt_stale" {
					t.Errorf("Check error = %v, want 409 receipt_stale", err)
				}
				// The row must NOT have been consumed.
				record, lerr := service.Lookup(ctx, token)
				if lerr != nil {
					t.Fatalf("Lookup: %v", lerr)
				}
				if record == nil || record.ConsumedAt != nil {
					t.Errorf("record = %+v, want present and unconsumed", record)
				}
			})
		}

		// Control: a legitimately issued receipt (issuedAt/expiresAt exactly
		// 900 seconds apart) still validates — the revalidation must not
		// reject well-formed rows.
		token := validTestToken("E")
		control, err := NewService(handle.DB, handle.Backend,
			WithServiceClock(clock.Now),
			WithServiceTokenGenerator(deterministicTokenGenerator(token)))
		if err != nil {
			t.Fatalf("NewService(control): %v", err)
		}
		issued, err := control.Issue(ctx, testBinding())
		if err != nil {
			t.Fatalf("Issue(control): %v", err)
		}
		if got := issued.Record.ExpiresAt.Sub(issued.Record.IssuedAt); got != Validity {
			t.Fatalf("control validity = %s, want %s", got, Validity)
		}
		if _, err := validateInTx(t, control, handle, token, testValidation()); err != nil {
			t.Errorf("control Validate: %v, want success", err)
		}
	})
}

// ---- R-J: scope uniqueness and canonicality ----

// TestBindingValidateScopeCanonicality_RJ proves issuance rejects duplicate
// and non-canonical scope entries (coordinator ruling R-J, recorded in
// ADR-0053; receipt-v1.schema.json requires uniqueItems): the ruling's
// regression — ScopeNamespaces ["admin","admin"] with revisions
// {"admin":"3","app":"42"} — previously passed the length-only cover check.
func TestBindingValidateScopeCanonicality_RJ(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(*Binding)
	}{
		{"duplicate namespaces (ruling regression)", func(b *Binding) {
			b.ScopeNamespaces = []string{"admin", "admin"}
			b.NamespaceContentRevisions = map[string]string{"admin": "3", "app": "42"}
		}},
		{"unsorted namespaces", func(b *Binding) {
			b.ScopeNamespaces = []string{"app", "admin"}
		}},
		{"duplicate locales", func(b *Binding) {
			b.ScopeLocales = []string{"en", "en"}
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
	// Controls: the canonical binding and the empty scope remain valid.
	if err := testBinding().Validate(); err != nil {
		t.Errorf("canonical binding: %v, want valid", err)
	}
	empty := testBinding()
	empty.ScopeNamespaces = nil
	empty.NamespaceContentRevisions = nil
	if err := empty.Validate(); err != nil {
		t.Errorf("empty scope: %v, want valid", err)
	}
}

// TestValidateRejectsNonCanonicalStoredScope_RJ proves stored-binding
// revalidation rejects a directly inserted row whose stored scope carries
// duplicate entries — even when the presented current state mirrors it
// exactly — with 409 receipt_stale and no consumption (coordinator ruling
// R-J, recorded in ADR-0053).
func TestValidateRejectsNonCanonicalStoredScope_RJ(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		clock := newManualClock()
		service, err := NewService(handle.DB, handle.Backend, WithServiceClock(clock.Now))
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		ctx := context.Background()
		token := numberedToken(7100)
		binding := testBinding()
		binding.ScopeNamespaces = []string{"admin", "admin"}
		binding.NamespaceContentRevisions = map[string]string{"admin": "3", "app": "42"}
		insertRawRow(t, service, handle, token, binding, clock.Now())

		// The presented current state mirrors the stored row EXACTLY — so
		// without the stored-binding revalidation, exact-equality would let
		// the duplicate-scope row pass and consume.
		current := testValidation()
		current.ScopeNamespaces = []string{"admin", "admin"}
		current.NamespaceContentRevisions = map[string]string{"admin": "3", "app": "42"}
		_, err = validateInTx(t, service, handle, token, current)
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Status != 409 || contractErr.Code != "receipt_stale" {
			t.Fatalf("error = %v, want 409 receipt_stale", err)
		}
		if !errors.Is(err, ErrStale) {
			t.Errorf("error = %v, want ErrStale", err)
		}
		record, lerr := service.Lookup(ctx, token)
		if lerr != nil {
			t.Fatalf("Lookup: %v", lerr)
		}
		if record == nil || record.ConsumedAt != nil {
			t.Errorf("record = %+v, want present and unconsumed", record)
		}
	})
}

// ---- R-R: operation-constant classification pin ----

// TestApplyOperationClassificationPin_RR pins the idempotency package's
// fail-closed apply set against the receipts binding constants (coordinator
// ruling R-R, recorded in ADR-0053). idempotency cannot import receipts (the
// dependency direction is receipts tests → idempotency), so this behavioral
// pin is the drift guard: the body-carrying apply operations must be rejected
// by the no-body receipt helper, and the request-only preview operations must
// not be.
func TestApplyOperationClassificationPin_RR(t *testing.T) {
	t.Parallel()
	const route = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply"
	path := map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"}
	receipt := validTestToken("P")

	for _, operation := range []string{OperationApplyPreviousCopy, OperationApplyExactReplace} {
		if _, err := idempotency.HashNoBodyEnvelopeWithReceipt(operation, "application:acme", "POST", route, path, nil, receipt); !errors.Is(err, idempotency.ErrInvalidRequest) {
			t.Errorf("apply operation %q: HashNoBodyEnvelopeWithReceipt error = %v, want ErrInvalidRequest (apply flows hash their canonical body)", operation, err)
		}
	}
	for _, operation := range []string{OperationPreviewDiff, OperationPreviewPreviousCopy, OperationPreviewExactReplace} {
		if _, err := idempotency.HashNoBodyEnvelopeWithReceipt(operation, "application:acme", "POST", route, path, nil, receipt); err != nil {
			t.Errorf("request-only operation %q: HashNoBodyEnvelopeWithReceipt error = %v, want success (not an apply operation)", operation, err)
		}
	}
	// The bindable set is exactly {previewDiff, applyPreviousCopy,
	// applyExactReplace}: the request-only preview operations are rejected as
	// receipt bindings at issuance.
	for _, operation := range []string{OperationPreviewPreviousCopy, OperationPreviewExactReplace} {
		b := testBinding()
		b.Operation = operation
		if err := b.Validate(); !errors.Is(err, ErrInvalidBinding) {
			t.Errorf("binding with request-only operation %q: error = %v, want ErrInvalidBinding", operation, err)
		}
	}
	for _, operation := range []string{OperationPreviewDiff, OperationApplyPreviousCopy, OperationApplyExactReplace} {
		b := testBinding()
		b.Operation = operation
		switch operation {
		case OperationApplyExactReplace:
			b.SourceEnvironment = ""
			b.SourceContentRevision = ""
			b.DesiredPayloadHash = "sha256:" + strings.Repeat("b", 64)
		}
		if err := b.Validate(); err != nil {
			t.Errorf("binding with bindable operation %q: %v, want valid", operation, err)
		}
	}
}

// ---- R-P: set-based batch deletes, batch-local counts, EXPLAIN evidence ----

// statementCounter accumulates driver-level statement counts for the cleanup
// statement-count test. The count is taken at the driver's Prepare entry
// point: the wrapper deliberately implements no Exec/Query fast path and no
// ConnPrepareContext, so database/sql reaches every logical statement —
// inside or outside a transaction — through exactly one Prepare call (the
// same seam internal/api/translationapi/export_statement_count_test.go
// uses).
type statementCounter struct {
	total          atomic.Int64
	cleanupSelects atomic.Int64
	cleanupDeletes atomic.Int64
}

func (c *statementCounter) reset() {
	c.total.Store(0)
	c.cleanupSelects.Store(0)
	c.cleanupDeletes.Store(0)
}

type countingDriver struct {
	inner   driver.Driver
	counter *statementCounter
}

func (d *countingDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &countingConn{inner: conn, counter: d.counter}, nil
}

type countingConn struct {
	inner   driver.Conn
	counter *statementCounter
}

func (c *countingConn) Prepare(query string) (driver.Stmt, error) {
	c.counter.total.Add(1)
	if strings.Contains(query, "SELECT token_hash, expires_at FROM receipt_records") {
		c.counter.cleanupSelects.Add(1)
	}
	if strings.HasPrefix(strings.TrimSpace(query), "DELETE FROM receipt_records") {
		c.counter.cleanupDeletes.Add(1)
	}
	return c.inner.Prepare(query)
}

func (c *countingConn) Close() error { return c.inner.Close() }

func (c *countingConn) Begin() (driver.Tx, error) { return c.inner.Begin() }

var (
	registerCountingDriverMu sync.Mutex
	registerCountingDriverN  int
)

// registerCountingDriver registers a fresh counting driver under a unique
// name and returns the name for contract.Config.DriverName.
func registerCountingDriver(t testing.TB, counter *statementCounter) string {
	t.Helper()
	registerCountingDriverMu.Lock()
	defer registerCountingDriverMu.Unlock()
	registerCountingDriverN++
	name := fmt.Sprintf("receipts-statement-count-%d", registerCountingDriverN)
	sql.Register(name, &countingDriver{inner: &moderncsqlite.Driver{}, counter: counter})
	return name
}

// TestCleanupExpiredSetBasedBatchStatements_RP proves on SQLite (driver-level
// statement counting; the PostgreSQL driver is not injectable through
// contract.Config) that cleanup deletes with ONE set-based statement per
// batch — not one statement per row (coordinator ruling R-P, recorded in
// ADR-0053): 1203 expired rows across three batches cost exactly three
// DELETE statements and three keyset-page SELECTs, and the returned count is
// exact.
func TestCleanupExpiredSetBasedBatchStatements_RP(t *testing.T) {
	t.Parallel()
	counter := &statementCounter{}
	ctx := context.Background()
	handle, err := sqlite.OpenIsolated(ctx, contract.Config{
		Backend:    contract.BackendSQLite,
		Directory:  t.TempDir(),
		DriverName: registerCountingDriver(t, counter),
	})
	if err != nil {
		t.Fatalf("open isolated sqlite: %v", err)
	}
	defer func() { _ = handle.Close() }()
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	store := NewStore(handle.DB, handle.Backend)
	H := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)

	// 1203 expired rows (three batches: 500 + 500 + 203) plus 100 live rows
	// far outside the pre-filter bound.
	rows := make(map[string]time.Time)
	for i := 0; i < 1203; i++ {
		rows[numberedToken(i)] = H.Add(-time.Second)
	}
	for i := 0; i < 100; i++ {
		rows[numberedToken(20000+i)] = H.Add(24 * time.Hour)
	}
	insertCleanupRows(t, handle, rows, H.Add(-Validity))

	counter.reset()
	deleted, err := store.CleanupExpired(ctx, H)
	if err != nil {
		t.Fatalf("CleanupExpired: %v", err)
	}
	if deleted != 1203 {
		t.Errorf("deleted = %d, want 1203", deleted)
	}
	if got := counter.cleanupDeletes.Load(); got != 3 {
		t.Errorf("DELETE statements = %d, want 3 (one set-based DELETE per batch — ruling R-P; the per-row loop cost 1203)", got)
	}
	if got := counter.cleanupSelects.Load(); got != 3 {
		t.Errorf("keyset-page SELECTs = %d, want 3 (500 + 500 + 203 candidates)", got)
	}
	if remaining := countReceiptRows(t, handle); remaining != 100 {
		t.Errorf("remaining rows = %d, want 100 (live rows must survive)", remaining)
	}
}

// TestCleanupExpiredRolledBackBatchCount_RP proves the batch-count fix on
// both backends (coordinator ruling R-P, recorded in ADR-0053): when a batch
// transaction rolls back, its rows do NOT inflate the returned count — only
// previously committed batches are reported. A trigger deterministically
// aborts the delete of one row in the second batch; the first batch (500
// rows) has already committed, so the returned count must be exactly 500,
// and a re-run after dropping the trigger removes the remaining 703.
func TestCleanupExpiredRolledBackBatchCount_RP(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		store := NewStore(handle.DB, handle.Backend)
		H := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)

		rows := make(map[string]time.Time)
		for i := 0; i < 1203; i++ {
			rows[numberedToken(i)] = H.Add(-time.Second)
		}
		insertCleanupRows(t, handle, rows, H.Add(-Validity))

		// The poison row sorts into the second batch (tokens 500..999).
		poison := HashToken(numberedToken(600))
		installFailDeleteTrigger(t, ctx, handle, poison)
		defer dropFailDeleteTrigger(t, ctx, handle)

		deleted, err := store.CleanupExpired(ctx, H)
		if err == nil {
			t.Fatal("CleanupExpired error = nil, want the injected batch failure")
		}
		if !errors.Is(err, ErrStorageUnavailable) {
			t.Errorf("error = %v, want ErrStorageUnavailable in the chain", err)
		}
		if deleted != 500 {
			t.Errorf("deleted = %d, want 500 (only the committed first batch — a rolled-back batch must not inflate the count, ruling R-P)", deleted)
		}
		if remaining := countReceiptRows(t, handle); remaining != 703 {
			t.Errorf("remaining rows = %d, want 703 (the rolled-back batch must be intact)", remaining)
		}

		// After dropping the trigger, a re-run removes exactly the rest.
		dropFailDeleteTrigger(t, ctx, handle)
		deleted, err = store.CleanupExpired(ctx, H)
		if err != nil {
			t.Fatalf("CleanupExpired re-run: %v", err)
		}
		if deleted != 703 {
			t.Errorf("re-run deleted = %d, want 703", deleted)
		}
		if remaining := countReceiptRows(t, handle); remaining != 0 {
			t.Errorf("remaining rows = %d, want 0", remaining)
		}
	})
}

// installFailDeleteTrigger creates a trigger that aborts any DELETE of the
// row with the given token hash — deterministic failure injection for the
// batch-rollback test, using real database mechanics on both backends.
func installFailDeleteTrigger(t *testing.T, ctx context.Context, handle *contract.Handle, tokenHash string) {
	t.Helper()
	var ddl []string
	switch handle.Backend {
	case contract.BackendSQLite:
		ddl = []string{fmt.Sprintf(`CREATE TRIGGER rp_fail_delete BEFORE DELETE ON receipt_records
			WHEN OLD.token_hash = '%s' BEGIN SELECT RAISE(ABORT, 'injected batch failure'); END`, tokenHash)}
	case contract.BackendPostgreSQL:
		ddl = []string{
			`CREATE FUNCTION rp_fail_delete_fn() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'injected batch failure'; END; $$ LANGUAGE plpgsql`,
			fmt.Sprintf(`CREATE TRIGGER rp_fail_delete BEFORE DELETE ON receipt_records
				FOR EACH ROW WHEN (OLD.token_hash = '%s') EXECUTE FUNCTION rp_fail_delete_fn()`, tokenHash),
		}
	default:
		t.Fatalf("unsupported backend %q", handle.Backend)
	}
	for _, stmt := range ddl {
		if _, err := handle.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("install trigger: %v", err)
		}
	}
}

func dropFailDeleteTrigger(t *testing.T, ctx context.Context, handle *contract.Handle) {
	t.Helper()
	var ddl []string
	switch handle.Backend {
	case contract.BackendSQLite:
		ddl = []string{`DROP TRIGGER IF EXISTS rp_fail_delete`}
	case contract.BackendPostgreSQL:
		ddl = []string{
			`DROP TRIGGER IF EXISTS rp_fail_delete ON receipt_records`,
			`DROP FUNCTION IF EXISTS rp_fail_delete_fn()`,
		}
	default:
		t.Fatalf("unsupported backend %q", handle.Backend)
	}
	for _, stmt := range ddl {
		if _, err := handle.DB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("drop trigger: %v", err)
		}
	}
}

// TestCleanupExpiredExplainAccessPath_RP runs real EXPLAIN on both backends
// against the cleanup access path (coordinator ruling R-P, recorded in
// ADR-0053) and records the evidence for the migration-0018 decision: the
// measured plans use the existing migration-0017 indexes (the token_hash
// primary key for the keyset scan and the IN-list delete;
// receipt_records_expiry remains available for the pre-filter), so NO new
// index is demanded and no migration 0018 was added. Measured on
// 2026-12-23:
//
//   - SQLite:   SEARCH receipt_records USING INDEX sqlite_autoindex_receipt_records_1 (token_hash>?)
//     (keyset scan in primary-key order, expires_at filtered per
//     row — no full table scan, no sort); DELETE ... IN (...)
//     uses primary-key lookups.
//   - Postgres: with 2000 rows analyzed, Index Scan using
//     receipt_records_pkey (Index Cond: token_hash > ..., Filter:
//     expires_at <= ...); the DELETE IN (...) plan is an Index Scan
//     with token_hash = ANY(...). (On an empty table the planner
//     correctly prefers a seq scan — cost 12.42 — which flips to
//     the index scan at any realistic table size.)
func TestCleanupExpiredExplainAccessPath_RP(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		H := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)

		// Seed a realistic table so the planner has statistics.
		rows := make(map[string]time.Time)
		for i := 0; i < 2000; i++ {
			rows[numberedToken(i)] = H.Add(-time.Second)
		}
		insertCleanupRows(t, handle, rows, H.Add(-Validity))
		if handle.Backend == contract.BackendPostgreSQL {
			if _, err := handle.DB.ExecContext(ctx, "ANALYZE receipt_records"); err != nil {
				t.Fatalf("analyze: %v", err)
			}
		}

		selectQuery := handle.Backend.Rebind(`SELECT token_hash, expires_at FROM receipt_records
			WHERE expires_at <= ? AND token_hash > ? ORDER BY token_hash LIMIT ?`)
		deleteQuery := handle.Backend.Rebind("DELETE FROM receipt_records WHERE token_hash IN (?,?,?)")
		bound := formatTimestamp(H.Add(time.Second))

		var plans []string
		switch handle.Backend {
		case contract.BackendSQLite:
			for _, q := range []struct {
				query string
				args  []any
			}{
				{"EXPLAIN QUERY PLAN " + selectQuery, []any{bound, "", 500}},
				{"EXPLAIN QUERY PLAN " + deleteQuery, []any{"a", "b", "c"}},
			} {
				rows, err := handle.DB.QueryContext(ctx, q.query, q.args...)
				if err != nil {
					t.Fatalf("explain: %v", err)
				}
				for rows.Next() {
					var id, parent, notUsed int
					var detail string
					if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
						rows.Close()
						t.Fatalf("scan explain row: %v", err)
					}
					plans = append(plans, detail)
				}
				rows.Close()
			}
			joined := strings.Join(plans, "\n")
			if !strings.Contains(joined, "USING INDEX") {
				t.Errorf("SQLite cleanup plan uses no index:\n%s", joined)
			}
			if strings.Contains(joined, "SCAN receipt_records\n") || strings.HasPrefix(joined, "SCAN receipt_records") {
				t.Errorf("SQLite cleanup plan contains a full table scan:\n%s", joined)
			}
		case contract.BackendPostgreSQL:
			for _, q := range []struct {
				query string
				args  []any
			}{
				{"EXPLAIN " + selectQuery, []any{bound, "", 500}},
				{"EXPLAIN " + deleteQuery, []any{"a", "b", "c"}},
			} {
				rows, err := handle.DB.QueryContext(ctx, q.query, q.args...)
				if err != nil {
					t.Fatalf("explain: %v", err)
				}
				for rows.Next() {
					var line string
					if err := rows.Scan(&line); err != nil {
						rows.Close()
						t.Fatalf("scan explain row: %v", err)
					}
					plans = append(plans, line)
				}
				rows.Close()
			}
			joined := strings.Join(plans, "\n")
			if strings.Contains(joined, "Seq Scan on receipt_records") {
				t.Errorf("Postgres cleanup plan contains a sequential scan at a realistic table size:\n%s", joined)
			}
			if !strings.Contains(joined, "Index Scan") && !strings.Contains(joined, "Index Only Scan") && !strings.Contains(joined, "Bitmap") {
				t.Errorf("Postgres cleanup plan uses no index:\n%s", joined)
			}
		default:
			t.Fatalf("unsupported backend %q", handle.Backend)
		}
		t.Logf("cleanup access plan (%s):\n%s", handle.Backend, strings.Join(plans, "\n"))
	})
}
