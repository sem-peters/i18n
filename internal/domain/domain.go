// Package domain implements the application persistence and naming primitives
// of the i18n control plane (implementation plan P1-006; requirements DOM-001,
// DOM-002, DOM-003, with approved revision metadata for DOM-011), the language
// and source-locale primitives (implementation plan P1-007; requirements
// DOM-004, DOM-011, TR-002), the application-owned namespace primitives
// (implementation plan P1-008; requirements DOM-005, DOM-011), the linear
// environment primitives (implementation plan P1-009; requirements DOM-006,
// DOM-011), the deletion primitives (implementation plan P1-010;
// requirements DOM-010, OPS-004), and the translation storage semantics
// (implementation plan P2-006; requirements DOM-007, DOM-008, DOM-009,
// DOM-011, DOM-013).
//
// # Scope
//
// The package owns:
//
//   - The ADR-0006 slug grammar (short lowercase ASCII slugs, 1-32
//     characters), separate mutable display names, and the ADR-0007 locale
//     grammar consumed by the ordered-locales descriptor.
//   - The application repository: create, get by slug/ID, list, and guarded
//     updates. Slugs are immutable in v1 and the immutability rule is
//     enforced at the persistence layer (ErrImmutableSlug); display names
//     are mutable. Application slugs are instance-unique.
//   - The approved revision metadata primitive (DOM-011): the
//     application_revisions row created atomically with its application, and
//     atomic structure-revision/realtime-sequence allocation.
//   - The direct-membership repository (DOM-001) with initial-Owner
//     designation (DOM-003): one transaction persists the membership and the
//     complete application-level grant set.
//   - The grant repository: application-level grant rows and the full-grant
//     set the initial Owner receives.
//   - Shared pure descriptors (application identity, ordered locales,
//     ASCII-sorted namespace slugs, environment identity/linear order, and
//     environment-local key input). Descriptors are virtual-only: they are
//     plain values with validating constructors and create no database rows
//     of any kind.
//   - Consumer-owned port declarations for P1-007 (languages), P1-008
//     (namespaces), and P1-009 (environments), plus the identity-agnostic
//     existing-user lookup port over P1-003's user directory.
//   - The application-owned namespace repository (P1-008): basic add, remove,
//     get, display-name update, and ASCII-sorted list over the
//     application_namespaces table only, with namespace-set changes
//     incrementing the application structure revision atomically (DOM-011)
//     and display-metadata changes leaving it untouched, plus the
//     virtual-only structure projector whose output is environment identity +
//     application ordered locales + application namespaces sorted ASCII by
//     slug + only the environment-local keys supplied as input.
//   - The language and source-locale primitives (P1-007): the parsed
//     predefined language catalog with Google mappings and custom-locale
//     warnings, and the application-owned language repository over the
//     application_languages table only — ordered locale list, default source
//     set/reassign, basic add/reorder/remove with source-language protection
//     — with every mutator taking the application_revisions row lock first
//     and incrementing the structure revision atomically on the
//     actual-change path (DOM-004, DOM-011).
//   - The linear environment primitives (P1-009): the environment repository
//     over the environments table only — ordered creation and insertion,
//     re-linking removal, reorder, display-name update, immediate-predecessor
//     resolution at execution time, and the EnvironmentLinearOrder port
//     descriptor — with every mutator taking the application_revisions row
//     lock first and incrementing the structure revision atomically on the
//     actual-change path (DOM-006, DOM-011), plus the integrated virtual-only
//     structure projector that wires the real P1-007/P1-008/P1-009 consumer
//     ports (environment identity + application ordered locales +
//     application namespaces sorted ASCII by slug + only environment-local
//     keys) and the read/export-time missing-cell synthesis. New
//     environments have zero keys and zero value rows; no
//     environment_languages/environment_namespaces rows, physical
//     missing-value shell rows, or empty-shell key rows are ever created.
//   - The deletion primitives (P1-010): the structure-only / virtual-empty
//     projection impact counter over the real consumer ports, the reusable
//     environment re-linking / language removal / namespace removal ports
//     (implemented by the P1-009/P1-007/P1-008 stores), the pure
//     source-language protection evaluator, and the internal confirmation
//     hook and audit-hook CONTRACTS. Confirmed cascading deletion with public
//     routes, confirmation tokens, incarnation bindings, ABA prevention, and
//     durable audit append remains HELD/P7-006 and is NOT implemented.
//   - The translation storage semantics (P2-006): the DOM-007 key grammar,
//     environment-local key presence, exact opaque UTF-8 values (DOM-008),
//     the missing-versus-empty distinction (DOM-009), per-value versions and
//     environment/namespace content revisions (DOM-011), the DOM-013 size
//     limits, and the translation-aware storage deletion/revision effects
//     later deletion acceptance composes — over the translation tables of
//     production migration 0010.
//
// The package deliberately does NOT implement confirmed cascading deletion
// with public activation (P7-006), named roles (P2-002), any public
// HTTP endpoint (P2-013/P2-014), any instance-administrator authorization
// decision (P2-001), or full aggregate orchestration (P2-013). It performs no
// authorization decision of any kind.
//
// # Dependencies
//
// ADR-0002 prohibits domain packages from importing storage, API, job,
// realtime, configuration, adapter, driver, or benchmark packages, so this
// package depends only on the Go standard library. It declares its own
// minimal storage contracts (DBTX, Beginner, Rebinder, TxHooks); they are
// satisfied structurally by *sql.DB, *sql.Tx, *contract.Handle, and
// contract.Backend, so the same stores run unchanged on SQLite and
// PostgreSQL (ARC-003) without selecting a concrete driver (ADR-0002).
// Every dependency (clock, ID generation, transaction hooks, the user
// directory) is constructor-injected.
//
// # Transactions
//
// Stores accept a DBTX handle. Atomic multi-statement operations use the
// ambient-transaction pattern: when the handle is a *sql.Tx the operation
// runs inside that caller-owned transaction (the composition pattern P2-013
// uses for full aggregate orchestration); otherwise the handle must implement
// Beginner (*sql.DB or *contract.Handle) and the store begins and commits its
// own transaction. Callback, begin, and before-commit failures roll back; a
// panic rolls back before propagating.
package domain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DBTX is the common database/sql surface the stores run against. It is
// implemented by *sql.DB, *sql.Tx, and *contract.Handle, so stores work
// unchanged against a pool, an ambient transaction, or a storage handle.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Beginner is implemented by *sql.DB and *contract.Handle. It keeps
// transaction startup behind a small interface while callbacks still use
// database/sql's *sql.Tx.
type Beginner interface {
	BeginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error)
}

// DB is a handle that can both run statements and begin transactions.
type DB interface {
	DBTX
	Beginner
}

// Rebinder adapts question-mark placeholders to the backend's native
// placeholders. contract.Backend satisfies it structurally; the domain
// package never imports the storage contract package (ADR-0002).
type Rebinder interface {
	Rebind(query string) string
}

// TxHooks contains transaction boundaries useful for failure injection. Every
// method may return an error. BeforeCommit and rollback hooks run while the
// transaction can still be rolled back; AfterCommit runs after a successful
// commit and therefore cannot honestly report a rollback. The method set
// mirrors the storage contract's hook interface, so the shared test doubles
// (for example testutil.CrashPoints) satisfy it structurally.
type TxHooks interface {
	BeforeBegin(context.Context) error
	AfterBegin(context.Context) error
	BeforeCommit(context.Context) error
	AfterCommit(context.Context) error
	BeforeRollback(context.Context) error
	AfterRollback(context.Context) error
}

// TxOptions controls BeginTx and optional boundary hooks.
type TxOptions struct {
	Isolation sql.IsolationLevel
	ReadOnly  bool
	Hooks     TxHooks
}

// withTx executes fn in one transaction. Callback, begin, and before-commit
// failures roll back. A panic also rolls back before propagating. A commit
// failure is returned with an explicit outcome-unknown message: the outcome
// must be reconciled against durable state before any retry, and the
// transaction is never rolled back or retried blindly afterwards.
func withTx(ctx context.Context, db Beginner, options TxOptions, fn func(context.Context, *sql.Tx) error) (returnErr error) {
	if db == nil {
		return errors.New("domain: with transaction: nil beginner")
	}
	if fn == nil {
		return errors.New("domain: with transaction: nil callback")
	}
	hooks := options.Hooks
	if hooks != nil {
		if err := hooks.BeforeBegin(ctx); err != nil {
			return fmt.Errorf("domain: before begin: %w", err)
		}
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: options.Isolation, ReadOnly: options.ReadOnly})
	if err != nil {
		return fmt.Errorf("domain: begin transaction: %w", err)
	}
	finished := false
	defer func() {
		if finished {
			return
		}
		if hooks != nil {
			returnErr = errors.Join(returnErr, wrapHookError("before rollback", hooks.BeforeRollback(ctx)))
		}
		returnErr = errors.Join(returnErr, wrapHookError("rollback", tx.Rollback()))
		if hooks != nil {
			returnErr = errors.Join(returnErr, wrapHookError("after rollback", hooks.AfterRollback(ctx)))
		}
	}()
	if hooks != nil {
		if err := hooks.AfterBegin(ctx); err != nil {
			return fmt.Errorf("domain: after begin: %w", err)
		}
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if hooks != nil {
		if err := hooks.BeforeCommit(ctx); err != nil {
			return fmt.Errorf("domain: before commit: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		// The server may have accepted the commit. Do not roll back or retry
		// blindly; the caller must reconcile durable state first.
		finished = true
		return fmt.Errorf("domain: commit transaction (outcome unknown; reconcile durable state before retry): %w", err)
	}
	finished = true
	if hooks != nil {
		if err := hooks.AfterCommit(ctx); err != nil {
			return fmt.Errorf("domain: after commit hook failed (commit completed): %w", err)
		}
	}
	return nil
}

// storeTx runs fn as one atomic unit of work over db. When db is already a
// *sql.Tx, fn runs on that ambient transaction and atomicity (including any
// hook boundaries) is the caller's responsibility — the pattern full
// aggregate orchestration uses. Otherwise db must implement Beginner and a
// new transaction is begun, committed, or rolled back here, with the
// supplied hooks fired at their boundaries.
func storeTx(ctx context.Context, db DBTX, hooks TxHooks, fn func(context.Context, DBTX) error) error {
	if tx, ok := db.(*sql.Tx); ok {
		return fn(ctx, tx)
	}
	beginner, ok := db.(Beginner)
	if !ok {
		return errors.New("domain: atomic operation requires a *sql.DB, *contract.Handle, or *sql.Tx handle")
	}
	return withTx(ctx, beginner, TxOptions{Hooks: hooks}, func(txCtx context.Context, tx *sql.Tx) error {
		return fn(txCtx, tx)
	})
}

// chunkSlice splits s into consecutive chunks of at most size elements, in
// order. It serves the set-based bulk statements (review round 2, F1): both
// backends bound the number of bind parameters per statement (SQLite 32766,
// PostgreSQL 65535), so multi-row writes and IN lists are issued in chunks
// whose parameter count stays safely under both limits. An empty slice yields
// no chunks, so callers loop without a special case.
func chunkSlice[T any](s []T, size int) [][]T {
	if size <= 0 {
		panic("domain: chunkSlice requires a positive chunk size")
	}
	var chunks [][]T
	for len(s) > 0 {
		n := size
		if n > len(s) {
			n = len(s)
		}
		chunks = append(chunks, s[:n])
		s = s[n:]
	}
	return chunks
}

func wrapHookError(stage string, err error) error {
	if err == nil || errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return fmt.Errorf("%s: %w", stage, err)
}

// insertOnConflictDoNothing executes one INSERT ... ON CONFLICT DO NOTHING
// statement (the query argument carries the full clause) and reports whether
// a row was inserted. It is the shared duplicate-safe insert path introduced
// by P2-002 (ADR-0031 §5): a raised unique violation would abort the
// surrounding transaction on PostgreSQL (SQLSTATE 25P02) and poison ambient
// composition — notably the API-008 DoTx handler, which must still write the
// completed idempotency record after classifying a duplicate — while a
// suppressed conflict affects 0 rows and leaves the transaction usable.
// ON CONFLICT DO NOTHING has identical semantics on both backends (SQLite
// >= 3.24 upsert, PostgreSQL >= 9.5), verified by the dual-backend test
// suites (ARC-003). Callers map inserted == false to their duplicate
// sentinel; the suppressed conflict is always the table's primary key
// because these tables carry no other unique constraint. Foreign-key
// violations are NOT suppressed and still surface as errors (the integrity
// backstop against concurrent deletes).
func insertOnConflictDoNothing(ctx context.Context, tx DBTX, rebind Rebinder, query string, args ...any) (bool, error) {
	result, err := tx.ExecContext(ctx, rebind.Rebind(query), args...)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected != 0, nil
}

// storeConfig holds the constructor-injected dependencies shared by every
// store. The zero value is not usable; constructors apply defaults first.
type storeConfig struct {
	now   func() time.Time
	newID func() (string, error)
	hooks TxHooks
}

// StoreOption customizes the stores constructed with it.
type StoreOption func(*storeConfig)

// WithClock overrides the time source (tests). ID generation follows the
// injected clock, exactly like the identity package's stores.
func WithClock(now func() time.Time) StoreOption {
	return func(cfg *storeConfig) {
		if now != nil {
			cfg.now = now
		}
	}
}

// WithIDGenerator overrides the ID generator (tests).
func WithIDGenerator(newID func() (string, error)) StoreOption {
	return func(cfg *storeConfig) {
		if newID != nil {
			cfg.newID = newID
		}
	}
}

// WithTxHooks installs transaction boundary hooks for failure injection
// (tests). Production stores run without hooks.
func WithTxHooks(hooks TxHooks) StoreOption {
	return func(cfg *storeConfig) { cfg.hooks = hooks }
}

// newStoreConfig returns the production defaults; the ID generator closure
// reads cfg.now at call time so an injected clock also drives ID timestamps.
func newStoreConfig(options []StoreOption) storeConfig {
	cfg := storeConfig{now: realClock}
	cfg.newID = func() (string, error) { return newULID(cfg.now()) }
	for _, option := range options {
		if option != nil {
			option(&cfg)
		}
	}
	return cfg
}

// realClock is the production time source; tests inject manual clocks.
func realClock() time.Time { return time.Now().UTC() }

// formatTimestamp renders a timestamp for storage: RFC3339Nano in UTC, the
// TEXT convention every production migration uses on both backends (ARC-003).
func formatTimestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// parseTimestamp reads a stored RFC3339Nano UTC timestamp.
func parseTimestamp(value string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, value)
}

// ulidAlphabet is the Crockford base32 alphabet used for ULIDs.
const ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newULID returns a canonical 26-character ULID: 48 bits of Unix
// milliseconds followed by 80 bits of CSPRNG entropy. Application IDs use
// this format, matching the identity package's user and session family IDs.
// The generator lives in this package because ADR-0002 keeps the domain
// package independent of the identity and storage packages.
func newULID(now time.Time) (string, error) {
	var id [16]byte
	ms := now.UnixMilli()
	id[0] = byte(ms >> 40)
	id[1] = byte(ms >> 32)
	id[2] = byte(ms >> 24)
	id[3] = byte(ms >> 16)
	id[4] = byte(ms >> 8)
	id[5] = byte(ms)
	if _, err := rand.Read(id[6:]); err != nil {
		return "", fmt.Errorf("domain: generate ULID entropy: %w", err)
	}
	return encodeULID(id), nil
}

// encodeULID renders a 16-byte ULID value as 26 Crockford base32 characters.
func encodeULID(id [16]byte) string {
	var out [26]byte
	position := -2
	for index := range out {
		var group int
		for bit := 0; bit < 5; bit++ {
			group <<= 1
			if position >= 0 {
				group |= (int(id[position/8]) >> (7 - uint(position%8))) & 1
			}
			position++
		}
		out[index] = ulidAlphabet[group]
	}
	return string(out[:])
}

// isUniqueViolation reports whether err is a backend unique-constraint
// violation. Both adapters surface the constraint in the error text. Where a
// store classifies a unique violation as a domain sentinel, the affected
// primary key is a fresh 80-bit-random ULID, so the documented unique column
// is the only realistic path (the same reasoning the identity package uses).
//
// Why error-string matching instead of a typed errors.As check: ADR-0002
// prohibits this package from importing driver packages — it depends only on
// the Go standard library and its own DBTX contract so the same stores run
// unchanged on both backends (ARC-003). The two drivers' typed errors are
// unrelated types sharing no interface: pgx surfaces *pgconn.PgError with
// SQLSTATE code "23505", while modernc.org/sqlite surfaces *sqlite.Error
// whose Code() is an extended result code that distinguishes
// SQLITE_CONSTRAINT_UNIQUE (2067) from SQLITE_CONSTRAINT_PRIMARYKEY (1555) —
// and the stores rely on primary-key violations too, because the realistic
// unique path is often the composite primary key (for example
// (application_id, slug)). A typed check would therefore mean importing both
// drivers and encoding both code schemes here, which ADR-0002 prohibits.
//
// Fragility contract: the match is case-insensitive substring matching for
// "unique" or "duplicate". If either driver rewords its error text so the
// constraint violation no longer contains either word, this reports false
// and the stores return the raw driver error instead of their domain
// sentinels (ErrDuplicateApplicationSlug, ErrDuplicateMembership,
// ErrDuplicateGrant, ErrDuplicateLanguage, ErrDuplicateNamespaceSlug,
// ErrDuplicateEnvironmentSlug), breaking callers' errors.Is classification.
// The domain test suite and the conformance suites run against BOTH real
// backends, so such a driver change is caught by tests on upgrade rather
// than silently misclassifying.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique") || strings.Contains(message, "duplicate")
}

// storageError wraps a storage-layer failure with ErrStorageUnavailable so
// callers can map infrastructure failures separately from domain rules. The
// original driver error is preserved as text; callers must check sentinel
// errors (for example sql.ErrNoRows) BEFORE wrapping, which is why stores
// mark errors only after their sentinel checks.
func storageError(op string, err error) error {
	return fmt.Errorf("%w: %s: %v", ErrStorageUnavailable, op, err)
}

// markStorage passes domain sentinels and already-marked errors through
// unchanged and wraps anything else as a storage failure. It is used at
// transaction boundaries where driver errors (begin/commit/rollback) arrive
// pre-wrapped by withTx alongside callback errors.
func markStorage(op string, err error) error {
	if err == nil || isDomainSentinel(err) || errors.Is(err, ErrStorageUnavailable) {
		return err
	}
	return storageError(op, err)
}
