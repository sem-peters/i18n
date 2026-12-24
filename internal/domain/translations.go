package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// This file implements the translation storage semantics of implementation
// plan P2-006 (requirements DOM-007, DOM-008, DOM-009, DOM-011, DOM-013),
// consuming the P1-006 shared pure descriptors and the production translation
// tables created by migration 0010 (translation_keys, translation_values,
// translation_namespace_revisions).
//
// # Scope
//
// The store owns:
//
//   - The DOM-007 key grammar (ValidateTranslationKey): keys are 1-255
//     characters, case-sensitive, and match
//     ^[A-Za-z0-9](?:[A-Za-z0-9_.-]{0,253}[A-Za-z0-9])?$, with no trimming or
//     normalization (ADR-0006). Dots are literal key characters, not nesting.
//   - Environment-local presence (DOM-007): (namespace, translationKey) is the
//     logical identity across environments; key presence and values are
//     environment-specific, so every content row carries its environment slug
//     in the primary key. The same key text may exist in different namespaces
//     and different environments independently.
//   - Exact opaque UTF-8 values (DOM-008, ValidateTranslationValue): values
//     may contain empty text, newlines, Markdown, HTML, and placeholders.
//     Invalid UTF-8 is rejected; otherwise bytes are preserved exactly — no
//     trimming, case folding, Unicode normalization, line-ending conversion,
//     ICU parsing, or rich-text validation.
//   - The missing-versus-empty distinction (DOM-009): a missing value is the
//     ABSENCE of a row; an empty string is a present, intentional value.
//     GetValue reports presence separately from content, and no read path
//     ever substitutes another locale or environment (no fallback).
//   - Value versions and scope revisions (DOM-011): translation_values.version
//     is the per-value version for edit conflicts (starts at 1, increments on
//     each actual change); the environment content revision (the
//     environments.content_revision column from migration 0005, advanced
//     through the owning file's helper) and the per-(environment, namespace)
//     content revision (translation_namespace_revisions) advance once per
//     atomic content-changing operation on the actual-change path. Value and
//     key writes never touch the application structure revision.
//   - The DOM-013 safety limits: 1 MiB of UTF-8 per value, and 10,000 values
//     or 32 MiB of decoded JSON per atomic bulk upsert, whichever is reached
//     first (ValidateBulkUpsertBatch).
//   - The translation-aware storage effects used by later deletion
//     acceptance: environment-local key-presence/value removal with their
//     revision effects (DeleteKey, DeleteValue), the single-environment
//     scoped removal primitives later cascade orchestration composes
//     (DeleteNamespaceContent, DeleteLocaleValues), and the production DDL
//     ON DELETE CASCADE foreign keys that remove translation rows when an
//     environment, namespace, language, or application row is deleted. Public
//     DELETE activation, impact counts, confirmation, and cross-environment
//     cascade orchestration belong to P2-007/P7-006, NOT to this store.
//
// The store performs no authorization decision and exposes no public
// endpoint: who may write translations belongs to P2-001/P2-007.
//
// # Concurrency discipline
//
// Every mutator's FIRST statement inside its transaction is
// lockApplicationRevisionRowTx — the same review-round-1 F1 rule the
// P1-007/P1-008/P1-009 stores established — which takes the
// application_revisions row lock before any translation-row read or write and
// doubles as the application-existence backstop. Concurrent mutators on one
// application therefore serialize on both backends (PostgreSQL row lock;
// SQLite WAL write lock) and always observe the latest committed state.
// Content-revision increments happen only on the actual-change path, as the
// last statement; no-op writes (identical value bytes, an already-present
// key, an already-missing value) increment nothing.
//
// Review round 2 (F5), narrowed in round 3 (MAJOR-B), added an optimistic
// no-op pre-check OUTSIDE the transaction for the pure no-op paths (PutKey on
// a present key, unconditional PutValue with identical bytes, an all-no-op
// BulkUpsert batch of at most preCheckMaxItems items): the pre-check is a
// single autocommit read statement on the store handle, and when it proves
// the operation would change nothing the method returns without beginning a
// transaction at all — so no-op calls no longer rewrite the
// application_revisions lock row (one dead tuple per call on PostgreSQL) or
// take the application-wide writer lock. Because the pre-check is exactly ONE
// statement, its decision rests on a single snapshot and the early return
// linearizes at that statement: it writes nothing, and the rows it observed
// existing prove every parent scope exists (the production DDL foreign keys
// cascade), so the skipped existence checks cannot change the outcome.
// BulkUpsert batches larger than preCheckMaxItems skip the pre-check (a
// multi-statement pre-check would span multiple autocommit snapshots and
// could combine states that never coexisted — round 3 MAJOR-B) and take the
// lock-first path. Any operation that may write still takes the lock first
// and re-reads every row it decides from UNDER the lock, so the actual write
// is always based on the latest committed state. The pre-check is skipped
// when the store handle is an ambient *sql.Tx (the read would run inside the
// caller's transaction, where the caller owns the isolation discipline) and
// for compare-and-swap writes, whose base-version check must happen under the
// lock. Delete mutators deliberately keep lock-first with no pre-check: their
// no-op determination requires scope-existence classification whose sentinel
// precedence (application before environment before namespace before key)
// must stay transactional.
//
// Review round 2 (F1) also converted BulkUpsert from row-by-row statements
// (about four round trips per item) to set-based operations: chunked
// multi-row INSERTs, a chunked INSERT ... ON CONFLICT DO UPDATE for changed
// values, and set-based existence/read queries, so a 10,000-item batch costs
// dozens of statements instead of tens of thousands while the actual-change
// no-op detection is preserved by comparing the pre-read rows in Go.
//
// # Write-boundary invariant (DOM-007/DOM-008, review round 2 UX M10)
//
// The key grammar and the value rules are enforced at the store WRITE
// boundary: every mutator validates before any write, so stored rows always
// satisfy the grammar and UTF-8 rules. Read paths trust stored rows (a
// grammar violation in storage indicates corruption, not a client error) and
// never re-validate, trim, or normalize what they return.
//
// # Table ownership
//
// All SQL against the translation tables lives in this file. SQL against the
// structure tables (the environment row, the application-owned namespace and
// language rows) stays in their owning files (environments.go, namespaces.go,
// languages.go); this store reaches them only through the package-level
// helpers those files declare (requireEnvironmentRow,
// advanceEnvironmentContentRevisionTx, environmentContentRevisionRow,
// requireNamespaceRow, requireNamespaceRowsTx, requireLanguageRow,
// requireLanguageRowsTx), preserving the P1-006
// table-ownership boundary asserted by TestNoAggregateOrchestration. This is
// translation storage semantics (P2-006's assigned DOM-011 scope-revision
// effects), not the P2-013 aggregate orchestration that boundary prohibits.

// Translation key grammar bounds from DOM-007 / ADR-0006: 1-255 characters.
// The grammar is ASCII-only, so byte length and character length coincide.
// The machine-readable pattern is docs/contract/schemas/common-v1.schema.json
// under $defs.translationKey.
const (
	// MinTranslationKeyLength is the shortest valid translation key in bytes.
	MinTranslationKeyLength = 1
	// MaxTranslationKeyLength is the longest valid translation key in bytes.
	MaxTranslationKeyLength = 255
)

// DOM-013 safety limits.
const (
	// MaxTranslationValueBytes caps one value at 1 MiB of UTF-8 (DOM-013).
	MaxTranslationValueBytes = 1 << 20 // 1,048,576 bytes
	// MaxBulkUpsertValues caps one atomic bulk upsert at 10,000 values
	// (DOM-013).
	MaxBulkUpsertValues = 10_000
	// MaxBulkUpsertDecodedBytes caps one atomic bulk upsert at 32 MiB of
	// decoded JSON (DOM-013), whichever limit is reached first.
	MaxBulkUpsertDecodedBytes = 32 << 20 // 33,554,432 bytes
)

// Set-based bulk statement chunk sizes (review round 2, F1). Both backends
// bound the bind parameters per statement — SQLite 32766, PostgreSQL 65535 —
// so every chunk below keeps its statement under 31,000 parameters with a
// wide safety margin on both backends.
const (
	// bulkReadChunk bounds the batch items per set-based read statement.
	// The bulk reads chunk GLOBALLY by item count (review round 3, MAJOR-A):
	// statement count scales with the total item count, never with the
	// distinct namespace count. Each chunk is one VALUES-list JOIN (default
	// column names column1..columnN, identical on both backends) rather than
	// a row-value IN list, which PostgreSQL's parser stack depth limit
	// (SQLSTATE 54001) rejects at batch scale. The same bound sizes the
	// slug IN lists in requireNamespaceRowsTx / requireLanguageRowsTx.
	bulkReadChunk = 2000
	// bulkKeyWriteChunk bounds the key-presence rows per multi-row INSERT:
	// 6 columns per row = 12,000 parameters at the chunk size.
	bulkKeyWriteChunk = 2000
	// bulkValueWriteChunk bounds the value rows per multi-row INSERT or
	// upsert: 9 columns per row = 18,000 parameters at the chunk size.
	bulkValueWriteChunk = 2000
	// bulkRevisionChunk bounds the namespace-revision rows per multi-row
	// statement: 5 columns per row = 10,000 parameters at the chunk size.
	bulkRevisionChunk = 2000
	// preCheckMaxItems bounds the batches that get the optimistic all-no-op
	// pre-check (review round 3, MAJOR-B): the pre-check must be EXACTLY ONE
	// read statement so its decision rests on a single snapshot, and one
	// statement covers at most bulkReadChunk items. Larger batches skip the
	// pre-check and take the lock-first path (documented tradeoff: their
	// all-no-op re-runs pay the lock where small batches do not).
	preCheckMaxItems = bulkReadChunk
)

// translationKeyPattern is the DOM-007 / ADR-0006 normative key grammar. The
// first and last characters are ASCII alphanumeric; the middle (0-253
// characters) may also contain underscore, dot, and hyphen. A single
// alphanumeric character is valid; leading/trailing punctuation, whitespace,
// and non-ASCII characters are invalid. Case is significant and preserved.
var translationKeyPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_.-]{0,253}[A-Za-z0-9])?$`)

// ValidateTranslationKey validates one translation key against the DOM-007
// grammar. The value is used exactly as supplied: no trimming, case folding,
// Unicode normalization, or silent rewrite is performed.
func ValidateTranslationKey(key string) error {
	if len(key) < MinTranslationKeyLength || len(key) > MaxTranslationKeyLength {
		return fmt.Errorf("%w: length %d outside %d-%d bytes", ErrInvalidTranslationKey, len(key), MinTranslationKeyLength, MaxTranslationKeyLength)
	}
	if !translationKeyPattern.MatchString(key) {
		return fmt.Errorf("%w: %q does not match the DOM-007 grammar %s", ErrInvalidTranslationKey, key, translationKeyPattern)
	}
	return nil
}

// translationKeyPrefixPattern is the DOM-012 structured-search key-prefix
// grammar. A prefix is a leading substring of a key, not a complete key: it
// must START like a key (ASCII alphanumeric) and continue with key characters,
// but it may END on a separator (".", "_", "-"), which a complete key may
// not. The grammar lives in domain (with the DOM-007 key grammar) so every
// layer — the service and the HTTP surface — validates prefixes against one
// source of truth (P2-009: the HTTP layer must reject a malformed prefix
// grant-independently, before any authorization gate).
var translationKeyPrefixPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,254}$`)

// ValidateTranslationKeyPrefix validates one DOM-012 key-prefix filter
// against the prefix grammar. Like ValidateTranslationKey, the value is used
// exactly as supplied: no trimming, case folding, or silent rewrite.
func ValidateTranslationKeyPrefix(prefix string) error {
	if len(prefix) < MinTranslationKeyLength || len(prefix) > MaxTranslationKeyLength {
		return fmt.Errorf("%w: length %d outside %d-%d bytes", ErrInvalidTranslationKey, len(prefix), MinTranslationKeyLength, MaxTranslationKeyLength)
	}
	if !translationKeyPrefixPattern.MatchString(prefix) {
		return fmt.Errorf("%w: %q does not match the DOM-012 prefix grammar %s", ErrInvalidTranslationKey, prefix, translationKeyPrefixPattern)
	}
	return nil
}

// ValidateTranslationValue validates one opaque translation value (DOM-008,
// DOM-013): it must be valid UTF-8 and at most 1 MiB of UTF-8. The empty
// string is valid — it is an intentional present value, distinct from a
// missing value (DOM-009). The value is never trimmed, case-folded,
// normalized, or line-ending-converted.
func ValidateTranslationValue(value string) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: %d bytes are not valid UTF-8", ErrInvalidTranslationValue, len(value))
	}
	if len(value) > MaxTranslationValueBytes {
		return fmt.Errorf("%w: length %d exceeds %d bytes", ErrTranslationValueTooLarge, len(value), MaxTranslationValueBytes)
	}
	return nil
}

// TranslationKey is one environment-local key-presence row (DOM-007): the
// owning application, the environment and namespace the presence is local to,
// the exact case-sensitive key text, and the row timestamps. Key presence
// carries no values; a key may be present with every value missing.
type TranslationKey struct {
	ApplicationID   string
	EnvironmentSlug string
	NamespaceSlug   string
	Key             string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// TranslationValue is one exact stored value (DOM-008): the full
// environment-local identity (application, environment, namespace, key,
// locale), the opaque UTF-8 content, the per-value version for edit conflicts
// (DOM-011), and the row timestamps.
type TranslationValue struct {
	ApplicationID   string
	EnvironmentSlug string
	NamespaceSlug   string
	Key             string
	Locale          string
	Value           string
	Version         int64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// BulkUpsertItem is one value upsert of an atomic bulk batch (DOM-013,
// API-004): the target namespace, the exact key, the locale, and the opaque
// value. The batch never deletes omitted keys or values.
//
// P3-005 added the API-004 per-value optimistic-concurrency precondition and
// the explicit set-missing (canonical null) operation:
//
//   - BaseVersion is nil for an unconditional write. Non-nil requires the
//     stored per-value version to equal *BaseVersion — 0 requires the value
//     to be missing — and a mismatch returns ErrValueVersionConflict before
//     any content write (the same no-content-write conflict invariant
//     CompareAndPutValue establishes for single-value writes, ADR-0032).
//   - SetMissing returns the value to missing (DOM-009) instead of writing
//     Value; the Value field is ignored on this path. A missing value is an
//     actual-change no-op. SetMissing never creates key presence: setting an
//     already-missing value to missing changes nothing, and key creation is
//     exclusively the non-null value path's effect (API-004 key creation only
//     in existing namespaces).
type BulkUpsertItem struct {
	NamespaceSlug string
	Key           string
	Locale        string
	Value         string
	// BaseVersion is the optional optimistic-concurrency precondition
	// (DOM-011, RT-001, P3-005). nil keeps the unconditional write; non-nil
	// requires the stored per-value version to equal *BaseVersion (0 requires
	// the value to be missing). A negative value is a malformed request
	// (ErrInvalidBaseVersion), not a stale-write race.
	BaseVersion *int64
	// SetMissing returns the value to missing (DOM-009) instead of writing
	// Value — the canonical null cell of the API-004/API-006 upsert
	// contract. Value is ignored when SetMissing is true. A missing value is
	// an actual-change no-op; key presence is never created on this path.
	SetMissing bool
}

// BulkUpsertResult summarizes one committed atomic bulk upsert.
type BulkUpsertResult struct {
	// Items is the number of items supplied in the batch.
	Items int
	// Changed is the number of items that inserted, updated, or deleted a
	// value.
	Changed int
	// Unchanged is the number of items whose stored value already matched
	// the supplied bytes exactly (actual-change no-ops), plus SetMissing
	// items whose value was already missing.
	Unchanged int
	// KeysCreated is the number of key-presence rows the batch created.
	KeysCreated int
	// ValuesCreated is the number of value rows the batch inserted (missing
	// cells that received a value).
	ValuesCreated int
	// ValuesModified is the number of value rows the batch updated (present
	// cells whose bytes changed).
	ValuesModified int
	// ValuesDeleted is the number of value rows the batch returned to
	// missing (SetMissing items that removed a present row).
	ValuesDeleted int
}

// TranslationStore is the environment-local translation repository over the
// translation_keys, translation_values, and translation_namespace_revisions
// tables created by production migration 0010. The zero value is not usable;
// construct one with NewTranslationStore.
//
// The store performs no authorization decision: translation write enforcement
// belongs to P2-001/P2-007, and this store is an internal primitive with no
// public endpoint.
type TranslationStore struct {
	db     DBTX
	rebind Rebinder
	now    func() time.Time
	hooks  TxHooks
}

// NewTranslationStore builds the repository over db for the backend
// placeholder style described by rebind. db may be a *sql.DB,
// *contract.Handle, or *sql.Tx; atomic operations use the ambient-transaction
// pattern described in the package documentation. It panics on nil required
// dependencies, which are programmer errors.
func NewTranslationStore(db DBTX, rebind Rebinder, options ...StoreOption) *TranslationStore {
	if db == nil {
		panic("domain: NewTranslationStore requires a database handle")
	}
	if rebind == nil {
		panic("domain: NewTranslationStore requires a rebinder")
	}
	cfg := newStoreConfig(options)
	return &TranslationStore{db: db, rebind: rebind, now: cfg.now, hooks: cfg.hooks}
}

// PutKey creates environment-local key presence for (namespace, key) in the
// environment, or returns the existing presence unchanged (DOM-007). It
// reports created=true when a new presence row was inserted. Key presence is
// environment-local content, so creating it advances the environment content
// revision and the namespace content revision once (DOM-011); an
// already-present key is an actual-change no-op that advances nothing. The
// namespace must already exist (key creation is allowed only in existing
// namespaces, API-004); a missing namespace returns ErrNamespaceNotFound, a
// missing environment ErrEnvironmentNotFound, and an unknown application
// ErrApplicationNotFound.
//
// Review round 2 (F5): when the key is already present the method returns
// after one autocommit pre-check read, without beginning a transaction or
// taking the revision-row lock — the observed row proves the environment and
// namespace exist (FK cascades), and the no-op return is linearizable at that
// read. The pre-check is skipped for an ambient *sql.Tx handle; the creating
// path always takes the lock first and re-reads under it.
func (s *TranslationStore) PutKey(ctx context.Context, applicationID, environmentSlug, namespaceSlug, key string) (TranslationKey, bool, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return TranslationKey{}, false, fmt.Errorf("put translation key environment: %w", err)
	}
	if err := ValidateSlug(namespaceSlug); err != nil {
		return TranslationKey{}, false, fmt.Errorf("put translation key namespace: %w", err)
	}
	if err := ValidateTranslationKey(key); err != nil {
		return TranslationKey{}, false, fmt.Errorf("put translation key key: %w", err)
	}
	if _, ambient := s.db.(*sql.Tx); !ambient {
		// Optimistic no-op pre-check (review round 2, F5): a present key makes
		// this call a pure no-op, so return after one read without taking the
		// application-wide writer lock. The pre-check is skipped when the handle
		// is a caller-owned *sql.Tx, where the read would run inside the
		// caller's transaction.
		existing, err := s.readKeyTx(ctx, s.db, applicationID, environmentSlug, namespaceSlug, key)
		if err == nil {
			return existing, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return TranslationKey{}, false, storageError("put translation key pre-check", err)
		}
	}
	now := s.now()
	var stored TranslationKey
	created := false
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1): concurrent
		// mutators serialize here on both backends, and the lock doubles as the
		// application-existence backstop (review F4).
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		if err := requireEnvironmentRow(txCtx, tx, s.rebind, applicationID, environmentSlug); err != nil {
			return err
		}
		if err := requireNamespaceRow(txCtx, tx, s.rebind, applicationID, namespaceSlug); err != nil {
			return err
		}
		existing, err := s.readKeyTx(txCtx, tx, applicationID, environmentSlug, namespaceSlug, key)
		if err == nil {
			// Already present: actual-change no-op, advances nothing.
			stored = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		created = true
		stored = TranslationKey{
			ApplicationID:   applicationID,
			EnvironmentSlug: environmentSlug,
			NamespaceSlug:   namespaceSlug,
			Key:             key,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := s.insertKeyTx(txCtx, tx, stored); err != nil {
			return err
		}
		return s.advanceContentRevisionsTx(txCtx, tx, applicationID, environmentSlug, namespaceSlug, now)
	})
	if err != nil {
		return TranslationKey{}, false, markStorage("put translation key", err)
	}
	return stored, created, nil
}

// GetKey returns the environment-local key presence for (namespace, key) in
// the environment. A missing key returns ErrTranslationKeyNotFound; a missing
// environment returns ErrEnvironmentNotFound; a missing namespace returns
// ErrNamespaceNotFound; an unknown application returns ErrApplicationNotFound.
//
// The read is skip-check (review round 2, perf m1): the key row is read
// FIRST, and a present row proves the application, environment, and namespace
// all exist (the production DDL foreign keys cascade), so the common hit case
// costs one round trip. Only a miss runs the existence checks, in the fixed
// order application, environment, namespace, so the reported sentinel stays
// deterministic.
func (s *TranslationStore) GetKey(ctx context.Context, applicationID, environmentSlug, namespaceSlug, key string) (TranslationKey, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return TranslationKey{}, fmt.Errorf("get translation key environment: %w", err)
	}
	if err := ValidateSlug(namespaceSlug); err != nil {
		return TranslationKey{}, fmt.Errorf("get translation key namespace: %w", err)
	}
	if err := ValidateTranslationKey(key); err != nil {
		return TranslationKey{}, fmt.Errorf("get translation key key: %w", err)
	}
	stored, err := s.readKeyTx(ctx, s.db, applicationID, environmentSlug, namespaceSlug, key)
	if err == nil {
		return stored, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return TranslationKey{}, storageError("read translation key", err)
	}
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return TranslationKey{}, err
	}
	if err := requireEnvironmentRow(ctx, s.db, s.rebind, applicationID, environmentSlug); err != nil {
		return TranslationKey{}, err
	}
	if err := requireNamespaceRow(ctx, s.db, s.rebind, applicationID, namespaceSlug); err != nil {
		return TranslationKey{}, err
	}
	return TranslationKey{}, fmt.Errorf("%w: application %q environment %q namespace %q key %q",
		ErrTranslationKeyNotFound, applicationID, environmentSlug, namespaceSlug, key)
}

// ListKeys returns every environment-local key presence of one namespace in
// one environment, sorted ascending by key in ASCII byte order (the sort is
// applied in Go after the scan so the order holds on both backends
// independently of the backend collation, exactly like
// NamespaceStore.ListForApplication). An empty namespace returns an empty
// list.
//
// The read is skip-check (review round 2, perf m1): the key rows are queried
// FIRST, and any returned row proves the application, environment, and
// namespace exist (FK cascades). Only an empty result runs the existence
// checks, in the fixed order application, environment, namespace, so a missing
// scope is still classified with its own sentinel while the common non-empty
// case costs one round trip.
func (s *TranslationStore) ListKeys(ctx context.Context, applicationID, environmentSlug, namespaceSlug string) ([]TranslationKey, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return nil, fmt.Errorf("list translation keys environment: %w", err)
	}
	if err := ValidateSlug(namespaceSlug); err != nil {
		return nil, fmt.Errorf("list translation keys namespace: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(
		"SELECT application_id, environment_slug, namespace_slug, translation_key, created_at, updated_at FROM translation_keys WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ?"),
		applicationID, environmentSlug, namespaceSlug)
	if err != nil {
		return nil, storageError("list translation keys", err)
	}
	defer func() { _ = rows.Close() }()
	var keys []TranslationKey
	for rows.Next() {
		key, err := scanTranslationKey(rows)
		if err != nil {
			return nil, storageError("list translation keys", err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list translation keys", err)
	}
	if len(keys) == 0 {
		// Empty result: classify the scope so a missing application,
		// environment, or namespace still reports its own sentinel.
		if err := s.requireApplication(ctx, applicationID); err != nil {
			return nil, err
		}
		if err := requireEnvironmentRow(ctx, s.db, s.rebind, applicationID, environmentSlug); err != nil {
			return nil, err
		}
		if err := requireNamespaceRow(ctx, s.db, s.rebind, applicationID, namespaceSlug); err != nil {
			return nil, err
		}
		return nil, nil
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Key < keys[j].Key })
	return keys, nil
}

// ListEnvironmentKeyInputs reads every environment-local key presence of one
// environment across all namespaces and builds the P1-006/P1-009
// EnvironmentKeyInputs descriptor, wiring real translation storage into the
// virtual-only structure projection (StructureProjector.Project). Output is
// ordered by namespace slug then key, both ascending ASCII. Stored keys were
// validated against the DOM-007 grammar at write time, so the descriptor
// construction cannot fail on grammar; a failure indicates corrupted storage.
//
// The read is skip-check (review round 2, perf m1): the key rows are queried
// FIRST, and any returned row proves the application and environment exist
// (FK cascades). Only an empty result runs the existence checks so a missing
// application or environment still reports its own sentinel.
func (s *TranslationStore) ListEnvironmentKeyInputs(ctx context.Context, applicationID, environmentSlug string) (EnvironmentKeyInputs, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return EnvironmentKeyInputs{}, fmt.Errorf("list environment key inputs environment: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(
		"SELECT namespace_slug, translation_key FROM translation_keys WHERE application_id = ? AND environment_slug = ?"),
		applicationID, environmentSlug)
	if err != nil {
		return EnvironmentKeyInputs{}, storageError("list environment key inputs", err)
	}
	defer func() { _ = rows.Close() }()
	var inputs []EnvironmentLocalKeyInput
	for rows.Next() {
		var namespaceSlug, key string
		if err := rows.Scan(&namespaceSlug, &key); err != nil {
			return EnvironmentKeyInputs{}, storageError("list environment key inputs", err)
		}
		inputs = append(inputs, EnvironmentLocalKeyInput{
			EnvironmentSlug: environmentSlug,
			NamespaceSlug:   namespaceSlug,
			Key:             key,
		})
	}
	if err := rows.Err(); err != nil {
		return EnvironmentKeyInputs{}, storageError("list environment key inputs", err)
	}
	if len(inputs) == 0 {
		if err := s.requireApplication(ctx, applicationID); err != nil {
			return EnvironmentKeyInputs{}, err
		}
		if err := requireEnvironmentRow(ctx, s.db, s.rebind, applicationID, environmentSlug); err != nil {
			return EnvironmentKeyInputs{}, err
		}
	}
	sort.Slice(inputs, func(i, j int) bool {
		if inputs[i].NamespaceSlug != inputs[j].NamespaceSlug {
			return inputs[i].NamespaceSlug < inputs[j].NamespaceSlug
		}
		return inputs[i].Key < inputs[j].Key
	})
	descriptor, err := NewEnvironmentKeyInputs(inputs)
	if err != nil {
		return EnvironmentKeyInputs{}, storageError("list environment key inputs", err)
	}
	return descriptor, nil
}

// DeleteKey removes environment-local key presence for (namespace, key) in
// the environment together with every value stored under that key (DOM-007,
// DOM-010 storage effect): the value rows are deleted explicitly in the same
// transaction, and the production DDL ON DELETE CASCADE foreign key remains
// the backstop. Key removal is environment-local content, so it advances the
// environment content revision and the namespace content revision once
// (DOM-011). A missing key returns ErrTranslationKeyNotFound and writes
// nothing, including no revision increment. This is the storage primitive the
// P2-007 environment-local DELETE acceptance builds on; public DELETE
// activation and confirmation belong to later tasks.
func (s *TranslationStore) DeleteKey(ctx context.Context, applicationID, environmentSlug, namespaceSlug, key string) error {
	if err := ValidateSlug(environmentSlug); err != nil {
		return fmt.Errorf("delete translation key environment: %w", err)
	}
	if err := ValidateSlug(namespaceSlug); err != nil {
		return fmt.Errorf("delete translation key namespace: %w", err)
	}
	if err := ValidateTranslationKey(key); err != nil {
		return fmt.Errorf("delete translation key key: %w", err)
	}
	now := s.now()
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1).
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		if err := requireEnvironmentRow(txCtx, tx, s.rebind, applicationID, environmentSlug); err != nil {
			return err
		}
		if err := requireNamespaceRow(txCtx, tx, s.rebind, applicationID, namespaceSlug); err != nil {
			return err
		}
		// Read the presence row under the lock BEFORE any write, so a missing
		// key is classified ErrTranslationKeyNotFound without touching values.
		if _, err := s.readKeyTx(txCtx, tx, applicationID, environmentSlug, namespaceSlug, key); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: application %q environment %q namespace %q key %q",
					ErrTranslationKeyNotFound, applicationID, environmentSlug, namespaceSlug, key)
			}
			return err
		}
		if _, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"DELETE FROM translation_values WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ? AND translation_key = ?"),
			applicationID, environmentSlug, namespaceSlug, key); err != nil {
			return err
		}
		result, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"DELETE FROM translation_keys WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ? AND translation_key = ?"),
			applicationID, environmentSlug, namespaceSlug, key)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			// The row vanished under the lock. This is NOT a key-not-found
			// condition — readKeyTx confirmed the presence row under this same
			// revision-row lock above, so the DELETE affecting zero rows means
			// the row disappeared mid-transaction, which the lock makes
			// impossible unless storage is corrupt. Classify it as a storage
			// integrity failure (no domain sentinel) so markStorage wraps it as
			// ErrStorageUnavailable rather than misreporting
			// ErrTranslationKeyNotFound — which the service would record as a
			// known=true 404 and COMMIT. Matches the updateValueTx precedent
			// (review round 2, ux/spec/coherence minor 1).
			return fmt.Errorf("domain: translation key row vanished under the revision lock (storage corruption): application %q environment %q namespace %q key %q",
				applicationID, environmentSlug, namespaceSlug, key)
		}
		return s.advanceContentRevisionsTx(txCtx, tx, applicationID, environmentSlug, namespaceSlug, now)
	})
	if err != nil {
		return markStorage("delete translation key", err)
	}
	return nil
}

// PutValue upserts one exact opaque value for (namespace, key, locale) in the
// environment (DOM-008), creating the environment-local key presence when the
// key is not yet present (DOM-007; key creation only in existing namespaces,
// API-004). A new value starts at version 1; an actual change increments the
// per-value version by exactly one; writing bytes identical to the stored
// value is an actual-change no-op that leaves the version, the timestamps, and
// every content revision untouched (DOM-011). A committed change advances the
// environment content revision and the namespace content revision once.
//
// The namespace and the locale must already exist in the application; a
// missing namespace returns ErrNamespaceNotFound, a missing locale
// ErrLanguageNotFound, a missing environment ErrEnvironmentNotFound, and an
// unknown application ErrApplicationNotFound. The value is validated with
// ValidateTranslationValue before any write.
func (s *TranslationStore) PutValue(ctx context.Context, applicationID, environmentSlug, namespaceSlug, key, locale, value string) (TranslationValue, error) {
	return s.putValue(ctx, applicationID, environmentSlug, namespaceSlug, key, locale, value, nil)
}

// CompareAndPutValue is the optimistic-concurrency form of PutValue (DOM-011,
// RT-001 precursor): baseVersion must equal the currently stored per-value
// version, where baseVersion 0 requires the value to be missing. A mismatch
// returns ErrValueVersionConflict and makes no content or revision write — no
// translation-table write and no revision increment — so concurrent updates
// to the same value are detected while independent keys and locales commit
// independently. The HTTP layer maps the conflict to 409 in P2-008.
//
// No-content-write conflict guarantee (P2-008): the base-version check
// completes under the revision-row lock BEFORE any content write — the value
// row is read before ensureKeyTx, which is the only statement in this
// operation that can insert. Every ErrValueVersionConflict return therefore
// leaves the ambient transaction without any content or revision change, so
// a caller may honestly record the conflict as a committed known-failure
// outcome (the service layer does exactly that in P2-008);
// TestTranslationCompareAndSwapConflictIsWriteFree pins the invariant inside
// an ambient transaction. Precision note (P2-008 R1): the revision-row lock
// itself is a no-op UPDATE of application_revisions that physically rewrites
// the lock row (a dead tuple on PostgreSQL) while changing no data — the
// guarantee is "no content or revision write", not the absence of any
// physical row rewrite.
func (s *TranslationStore) CompareAndPutValue(ctx context.Context, applicationID, environmentSlug, namespaceSlug, key, locale string, baseVersion int64, value string) (TranslationValue, error) {
	if baseVersion < 0 {
		// A negative base version is a malformed request, not a stale-write
		// race: it can never match a stored version, so it is classified with
		// its own sentinel rather than ErrValueVersionConflict (review round 2,
		// quality minor 3).
		return TranslationValue{}, fmt.Errorf("put translation value base version: %w: negative %d", ErrInvalidBaseVersion, baseVersion)
	}
	return s.putValue(ctx, applicationID, environmentSlug, namespaceSlug, key, locale, value, &baseVersion)
}

// putValue implements PutValue and CompareAndPutValue. When baseVersion is
// nil the write is unconditional; otherwise it is a compare-and-swap on the
// per-value version.
//
// Review round 2 (F5): an unconditional write whose stored bytes already
// match returns after one autocommit pre-check read, without beginning a
// transaction or taking the revision-row lock — the observed value row proves
// the key, environment, namespace, and locale all exist (FK cascades), and
// the no-op return is linearizable at that read. The pre-check is skipped for
// compare-and-swap writes (the base-version check must run under the lock)
// and for an ambient *sql.Tx handle; every writing path still takes the lock
// first and re-reads the value under it.
//
// P2-008: inside the transaction the value row is read BEFORE ensureKeyTx and
// the base-version check completes before any content write, so every
// ErrValueVersionConflict branch makes no content or revision write (see
// CompareAndPutValue for the precise invariant and the lock-UPDATE caveat).
// The statement reorder preserves the observable contract — the same sentinel
// precedence (environment, namespace, locale, then the conflict), the same
// actual-change no-op rule, and the same revision effects. P2-008 R1 also
// removed the redundant ensureKeyTx SELECT on the present-value path (the
// migration 0010 foreign key proves the key row exists there).
func (s *TranslationStore) putValue(ctx context.Context, applicationID, environmentSlug, namespaceSlug, key, locale, value string, baseVersion *int64) (TranslationValue, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return TranslationValue{}, fmt.Errorf("put translation value environment: %w", err)
	}
	if err := ValidateSlug(namespaceSlug); err != nil {
		return TranslationValue{}, fmt.Errorf("put translation value namespace: %w", err)
	}
	if err := ValidateTranslationKey(key); err != nil {
		return TranslationValue{}, fmt.Errorf("put translation value key: %w", err)
	}
	if err := ValidateLocale(locale); err != nil {
		return TranslationValue{}, fmt.Errorf("put translation value locale: %w", err)
	}
	if err := ValidateTranslationValue(value); err != nil {
		return TranslationValue{}, fmt.Errorf("put translation value content: %w", err)
	}
	if _, ambient := s.db.(*sql.Tx); baseVersion == nil && !ambient {
		// Optimistic no-op pre-check (review round 2, F5): identical stored
		// bytes make this call a pure no-op.
		existing, err := s.readValueTx(ctx, s.db, applicationID, environmentSlug, namespaceSlug, key, locale)
		if err == nil && existing.Value == value {
			return existing, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return TranslationValue{}, storageError("put translation value pre-check", err)
		}
	}
	now := s.now()
	var stored TranslationValue
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1), before any
		// translation-row read, so a concurrent mutator's committed state is
		// always observed.
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		// Existence checks run in a fixed order (environment, namespace,
		// locale) so the reported sentinel is deterministic.
		if err := requireEnvironmentRow(txCtx, tx, s.rebind, applicationID, environmentSlug); err != nil {
			return err
		}
		if err := requireNamespaceRow(txCtx, tx, s.rebind, applicationID, namespaceSlug); err != nil {
			return err
		}
		if err := requireLanguageRow(txCtx, tx, s.rebind, applicationID, locale); err != nil {
			return err
		}
		// P2-008 (no-content-write conflict path): the value row is read BEFORE
		// ensureKeyTx and the compare-and-swap base-version check completes
		// before any content write. ensureKeyTx can INSERT a key-presence row,
		// so the P2-006 order (ensureKeyTx first, base-version check after)
		// could raise ErrValueVersionConflict with a key row already written
		// inside the transaction — harmless while every conflict rolled back,
		// but dishonest once the service layer records a conflict as a
		// committed known-failure idempotency outcome (the P2-007 round-1 F2
		// invariant: a recorded outcome commits the ambient transaction, so
		// the failing call must have made no content or revision write).
		// Reading the value first makes every ErrValueVersionConflict branch
		// satisfy that invariant by construction: a missing value with a
		// nonzero base version returns here before ensureKeyTx runs at all,
		// and a present value row proves its key row exists (the migration
		// 0010 foreign key, enforced immediately on both backends — SQLite
		// asserts PRAGMA foreign_keys = ON at connection open). The observable
		// contract is unchanged: the same sentinels, the same actual-change
		// no-op rule, and the same revision effects. Note the revision-row
		// lock itself is a no-op UPDATE of application_revisions that
		// physically rewrites the lock row (a dead tuple on PostgreSQL) while
		// changing no data; the invariant claimed here and tested by
		// TestTranslationCompareAndSwapConflictIsWriteFree is precisely "no
		// content or revision write" — no translation-table writes and no
		// revision advance — not the absence of any physical row rewrite.
		existing, err := s.readValueTx(txCtx, tx, applicationID, environmentSlug, namespaceSlug, key, locale)
		if errors.Is(err, sql.ErrNoRows) {
			// No stored value: the value is missing (DOM-009). A compare-and-swap
			// requires base version 0 for a missing value. The conflict returns
			// BEFORE ensureKeyTx, so no key-presence row has been written.
			if baseVersion != nil && *baseVersion != 0 {
				return fmt.Errorf("%w: application %q environment %q namespace %q key %q locale %q: base version %d but the value is missing",
					ErrValueVersionConflict, applicationID, environmentSlug, namespaceSlug, key, locale, *baseVersion)
			}
			if _, err := s.ensureKeyTx(txCtx, tx, applicationID, environmentSlug, namespaceSlug, key, now); err != nil {
				return err
			}
			stored = TranslationValue{
				ApplicationID:   applicationID,
				EnvironmentSlug: environmentSlug,
				NamespaceSlug:   namespaceSlug,
				Key:             key,
				Locale:          locale,
				Value:           value,
				Version:         1,
				CreatedAt:       now,
				UpdatedAt:       now,
			}
			if err := s.insertValueTx(txCtx, tx, stored); err != nil {
				return err
			}
			return s.advanceContentRevisionsTx(txCtx, tx, applicationID, environmentSlug, namespaceSlug, now)
		}
		if err != nil {
			return err
		}
		// The base-version check completes here, before any content write.
		if baseVersion != nil && existing.Version != *baseVersion {
			return fmt.Errorf("%w: application %q environment %q namespace %q key %q locale %q: base version %d but stored version is %d",
				ErrValueVersionConflict, applicationID, environmentSlug, namespaceSlug, key, locale, *baseVersion, existing.Version)
		}
		// P2-008 R1 (perf minor 2): no ensureKeyTx on this path. A present
		// value row proves the key-presence row exists — the migration 0010
		// foreign key is immediate and enforced on both backends (SQLite
		// asserts PRAGMA foreign_keys = ON at connection open; PostgreSQL
		// enforces immediately) — so the ensure would be a redundant SELECT
		// that always finds the key, on the common present-value write path.
		// This is the same skip-check FK trust the read paths (GetValue,
		// GetKey, ListKeys, ListValues) already rely on: a present row proves
		// its parent scopes exist. The former keyCreated term in the no-op
		// check below was already documented as defensive-only in P2-006.
		if existing.Value == value {
			// Actual-change no-op: identical bytes change nothing, including the
			// version, the timestamps, and every content revision.
			stored = existing
			return nil
		}
		stored = existing
		stored.Value = value
		stored.Version = existing.Version + 1
		stored.UpdatedAt = now
		if err := s.updateValueTx(txCtx, tx, stored); err != nil {
			return err
		}
		return s.advanceContentRevisionsTx(txCtx, tx, applicationID, environmentSlug, namespaceSlug, now)
	})
	if err != nil {
		return TranslationValue{}, markStorage("put translation value", err)
	}
	return stored, nil
}

// GetValue reads one exact value (DOM-008) and reports presence separately
// from content (DOM-009): present=false means the value is missing (no row has
// ever been supplied), while present=true with Value=="" is an intentional
// empty string. No fallback ever substitutes another locale or environment.
// A missing key therefore reads as a missing value (present=false), while a
// missing environment, namespace, or locale is classified with its own
// sentinel, and an unknown application returns ErrApplicationNotFound. To
// distinguish a missing KEY from a missing VALUE under a present key (the
// DOM-009 distinction export and deletion acceptance rely on), compose with
// GetKey: GetKey reports key presence, GetValue reports value presence.
//
// The read is skip-check (review round 2, perf m1): the value row is read
// FIRST, and a present row proves the application, environment, namespace,
// and locale all exist (the production DDL foreign keys cascade), so the
// common hit case costs one round trip instead of five. Only a miss runs the
// existence checks, in the fixed order application, environment, namespace,
// locale, so the reported sentinel stays deterministic.
func (s *TranslationStore) GetValue(ctx context.Context, applicationID, environmentSlug, namespaceSlug, key, locale string) (TranslationValue, bool, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return TranslationValue{}, false, fmt.Errorf("get translation value environment: %w", err)
	}
	if err := ValidateSlug(namespaceSlug); err != nil {
		return TranslationValue{}, false, fmt.Errorf("get translation value namespace: %w", err)
	}
	if err := ValidateTranslationKey(key); err != nil {
		return TranslationValue{}, false, fmt.Errorf("get translation value key: %w", err)
	}
	if err := ValidateLocale(locale); err != nil {
		return TranslationValue{}, false, fmt.Errorf("get translation value locale: %w", err)
	}
	stored, err := s.readValueTx(ctx, s.db, applicationID, environmentSlug, namespaceSlug, key, locale)
	if err == nil {
		return stored, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return TranslationValue{}, false, storageError("read translation value", err)
	}
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return TranslationValue{}, false, err
	}
	if err := requireEnvironmentRow(ctx, s.db, s.rebind, applicationID, environmentSlug); err != nil {
		return TranslationValue{}, false, err
	}
	if err := requireNamespaceRow(ctx, s.db, s.rebind, applicationID, namespaceSlug); err != nil {
		return TranslationValue{}, false, err
	}
	if err := requireLanguageRow(ctx, s.db, s.rebind, applicationID, locale); err != nil {
		return TranslationValue{}, false, err
	}
	return TranslationValue{}, false, nil
}

// ListValues returns every present value of one namespace in one environment
// (DOM-008), sorted by key then locale in ascending ASCII byte order (applied
// in Go so the order holds on both backends independently of collation).
// Missing values are absent from the list — they are the absence of a row
// (DOM-009), never synthesized as empty strings.
//
// The read is skip-check (review round 2, perf m1): the value rows are
// queried FIRST, and any returned row proves the application, environment,
// and namespace exist (FK cascades). Only an empty result runs the existence
// checks, in the fixed order application, environment, namespace, so a missing
// scope is still classified with its own sentinel while the common non-empty
// case costs one round trip.
func (s *TranslationStore) ListValues(ctx context.Context, applicationID, environmentSlug, namespaceSlug string) ([]TranslationValue, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return nil, fmt.Errorf("list translation values environment: %w", err)
	}
	if err := ValidateSlug(namespaceSlug); err != nil {
		return nil, fmt.Errorf("list translation values namespace: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(
		"SELECT application_id, environment_slug, namespace_slug, translation_key, locale, value, version, created_at, updated_at FROM translation_values WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ?"),
		applicationID, environmentSlug, namespaceSlug)
	if err != nil {
		return nil, storageError("list translation values", err)
	}
	defer func() { _ = rows.Close() }()
	var values []TranslationValue
	for rows.Next() {
		value, err := scanTranslationValue(rows)
		if err != nil {
			return nil, storageError("list translation values", err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list translation values", err)
	}
	if len(values) == 0 {
		// Empty result: classify the scope so a missing application,
		// environment, or namespace still reports its own sentinel.
		if err := s.requireApplication(ctx, applicationID); err != nil {
			return nil, err
		}
		if err := requireEnvironmentRow(ctx, s.db, s.rebind, applicationID, environmentSlug); err != nil {
			return nil, err
		}
		if err := requireNamespaceRow(ctx, s.db, s.rebind, applicationID, namespaceSlug); err != nil {
			return nil, err
		}
		return nil, nil
	}
	sort.Slice(values, func(i, j int) bool {
		if values[i].Key != values[j].Key {
			return values[i].Key < values[j].Key
		}
		return values[i].Locale < values[j].Locale
	})
	return values, nil
}

// ListSnapshotKeys reads every key presence of one environment in ONE
// set-based query over the (application_id, environment_slug) prefix,
// optionally restricted to the given namespace set (nil or empty reads every
// namespace). P3-001 round-1 MAJOR-1: the export snapshot replaces the
// per-namespace ListKeys loop (2N round trips inside one transaction) with
// this single set-based read, the same collapse P2-014 round-1 MAJOR-4
// applied to the cross-application listing reads.
//
// Skip-check contract: the caller MUST have already proven application and
// environment existence — and namespace membership for a filtered read — on
// the same handle (the export establishes them through the revisions,
// environment, and namespace-set reads earlier in the same transaction), so
// this primitive runs no existence checks of its own and an empty result is a
// valid empty scope, never a not-found classification. Callers that have not
// proven existence should use ListKeys per namespace. Output is sorted by
// (namespace slug, key) ascending ASCII in Go, so both backends return
// byte-identical order regardless of storage collation; stored rows were
// validated at write time and are trusted on read.
func (s *TranslationStore) ListSnapshotKeys(ctx context.Context, applicationID, environmentSlug string, namespaceSlugs []string) ([]TranslationKey, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return nil, fmt.Errorf("list snapshot keys environment: %w", err)
	}
	query, args, err := snapshotScopeQuery(
		"SELECT application_id, environment_slug, namespace_slug, translation_key, created_at, updated_at FROM translation_keys WHERE application_id = ? AND environment_slug = ?",
		"namespace_slug", applicationID, environmentSlug, namespaceSlugs)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(query), args...)
	if err != nil {
		return nil, storageError("list snapshot keys", err)
	}
	defer func() { _ = rows.Close() }()
	var keys []TranslationKey
	for rows.Next() {
		key, err := scanTranslationKey(rows)
		if err != nil {
			return nil, storageError("list snapshot keys", err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list snapshot keys", err)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].NamespaceSlug != keys[j].NamespaceSlug {
			return keys[i].NamespaceSlug < keys[j].NamespaceSlug
		}
		return keys[i].Key < keys[j].Key
	})
	return keys, nil
}

// ListSnapshotValues reads every present value of one environment in ONE
// set-based query over the (application_id, environment_slug) prefix,
// optionally restricted to the given namespace set (nil or empty reads every
// namespace). P3-001 round-1 MAJOR-1: the export snapshot replaces the
// per-namespace ListValues loop (2N round trips inside one transaction) with
// this single set-based read. Missing values are absent from the result —
// they are the absence of a row (DOM-009), never synthesized.
//
// Skip-check contract: identical to ListSnapshotKeys — the caller has proven
// application, environment, and (for a filtered read) namespace existence on
// the same handle, so no existence checks run here and an empty result is a
// valid empty scope. Output is sorted by (namespace slug, key, locale)
// ascending ASCII in Go, so both backends return byte-identical order.
func (s *TranslationStore) ListSnapshotValues(ctx context.Context, applicationID, environmentSlug string, namespaceSlugs []string) ([]TranslationValue, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return nil, fmt.Errorf("list snapshot values environment: %w", err)
	}
	query, args, err := snapshotScopeQuery(
		"SELECT application_id, environment_slug, namespace_slug, translation_key, locale, value, version, created_at, updated_at FROM translation_values WHERE application_id = ? AND environment_slug = ?",
		"namespace_slug", applicationID, environmentSlug, namespaceSlugs)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(query), args...)
	if err != nil {
		return nil, storageError("list snapshot values", err)
	}
	defer func() { _ = rows.Close() }()
	var values []TranslationValue
	for rows.Next() {
		value, err := scanTranslationValue(rows)
		if err != nil {
			return nil, storageError("list snapshot values", err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list snapshot values", err)
	}
	sort.Slice(values, func(i, j int) bool {
		if values[i].NamespaceSlug != values[j].NamespaceSlug {
			return values[i].NamespaceSlug < values[j].NamespaceSlug
		}
		if values[i].Key != values[j].Key {
			return values[i].Key < values[j].Key
		}
		return values[i].Locale < values[j].Locale
	})
	return values, nil
}

// snapshotScopeQuery appends the optional namespace filter to a set-based
// snapshot read: an empty namespaceSlugs reads every namespace of the
// environment (no IN list), otherwise the filter is a plain single-column IN
// list. Very large IN lists can hit PostgreSQL's parser stack depth limit
// (SQLSTATE 54001), the same guard requireNamespaceRowsTx applies at
// bulkReadChunk (declared in this file with the other set-based statement
// budgets), so a filter larger than one chunk is rejected rather than
// silently truncated — the export never filters by more than one namespace.
// Each slug is validated against the ADR-0006 grammar before it reaches the
// query.
func snapshotScopeQuery(baseQuery, namespaceColumn, applicationID, environmentSlug string, namespaceSlugs []string) (string, []any, error) {
	args := []any{applicationID, environmentSlug}
	if len(namespaceSlugs) == 0 {
		return baseQuery, args, nil
	}
	if len(namespaceSlugs) > bulkReadChunk {
		return "", nil, fmt.Errorf("%w: snapshot namespace filter exceeds %d slugs", ErrInvalidDescriptor, bulkReadChunk)
	}
	ordered := append([]string(nil), namespaceSlugs...)
	sort.Strings(ordered)
	var query strings.Builder
	query.WriteString(baseQuery)
	query.WriteString(" AND ")
	query.WriteString(namespaceColumn)
	query.WriteString(" IN (")
	for index, slug := range ordered {
		if err := ValidateSlug(slug); err != nil {
			return "", nil, fmt.Errorf("list snapshot namespace filter: %w", err)
		}
		if index > 0 {
			query.WriteString(", ")
		}
		query.WriteString("?")
		args = append(args, slug)
	}
	query.WriteString(")")
	return query.String(), args, nil
}

// DeleteValue removes one stored value for (namespace, key, locale) in the
// environment, transitioning it to missing while the key presence remains
// (DOM-009: a key whose values are all missing is still present). It reports
// removed=true when a row was deleted. Removing a value is environment-local
// content, so it advances the environment content revision and the namespace
// content revision once (DOM-011). Deleting an already-missing value is an
// actual-change no-op that reports removed=false and advances nothing; a
// missing key returns ErrTranslationKeyNotFound.
//
// Intentional asymmetry (review round 2, spec minor 3 — the specification is
// silent here, so the store documents its chosen semantics): PutValue CREATES
// a missing key presence, but DeleteValue REQUIRES it and returns
// ErrTranslationKeyNotFound for a missing key instead of silently succeeding.
// Deleting a value under a key that was never present would hide client
// errors (a typo'd key would look like a successful delete), whereas the
// DOM-009 already-missing no-op applies only under a present key. DeleteKey
// makes the same choice for key removal. The delete mutators deliberately
// keep the revision-row lock as their first statement with no optimistic
// pre-check: their no-op determination requires scope-existence
// classification whose sentinel precedence must stay transactional.
func (s *TranslationStore) DeleteValue(ctx context.Context, applicationID, environmentSlug, namespaceSlug, key, locale string) (bool, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return false, fmt.Errorf("delete translation value environment: %w", err)
	}
	if err := ValidateSlug(namespaceSlug); err != nil {
		return false, fmt.Errorf("delete translation value namespace: %w", err)
	}
	if err := ValidateTranslationKey(key); err != nil {
		return false, fmt.Errorf("delete translation value key: %w", err)
	}
	if err := ValidateLocale(locale); err != nil {
		return false, fmt.Errorf("delete translation value locale: %w", err)
	}
	now := s.now()
	removed := false
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1).
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		if err := requireEnvironmentRow(txCtx, tx, s.rebind, applicationID, environmentSlug); err != nil {
			return err
		}
		if err := requireNamespaceRow(txCtx, tx, s.rebind, applicationID, namespaceSlug); err != nil {
			return err
		}
		if err := requireLanguageRow(txCtx, tx, s.rebind, applicationID, locale); err != nil {
			return err
		}
		if _, err := s.readKeyTx(txCtx, tx, applicationID, environmentSlug, namespaceSlug, key); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: application %q environment %q namespace %q key %q",
					ErrTranslationKeyNotFound, applicationID, environmentSlug, namespaceSlug, key)
			}
			return err
		}
		result, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"DELETE FROM translation_values WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ? AND translation_key = ? AND locale = ?"),
			applicationID, environmentSlug, namespaceSlug, key, locale)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			// Already missing: actual-change no-op, advances nothing.
			return nil
		}
		removed = true
		return s.advanceContentRevisionsTx(txCtx, tx, applicationID, environmentSlug, namespaceSlug, now)
	})
	if err != nil {
		return false, markStorage("delete translation value", err)
	}
	return removed, nil
}

// ValidateBulkUpsertBatch validates one atomic bulk upsert batch against the
// DOM-013 limits and the per-item grammars, before any write: at most 10,000
// values, at most 32 MiB of decoded JSON (whichever is reached first), each
// value at most 1 MiB of valid UTF-8, and no duplicate (namespace, key,
// locale) identity within the batch. The decoded-size accounting sums the
// UTF-8 byte lengths of every namespace slug, key, locale, and value string in
// the batch — the decoded content, not the JSON wire encoding (ADR-0029); the
// HTTP layer additionally bounds the wire body in P3-005.
//
// P3-005: a SetMissing item skips value-content validation (its Value field
// is ignored — the canonical null cell carries no value bytes) and
// contributes no value bytes to the decoded-size accounting. A non-nil
// BaseVersion must be non-negative (a negative base version is
// ErrInvalidBaseVersion, a malformed request, never a stale-write race).
//
// P3-008: ValidateBulkUpsertBatch applies the package-level DOM-013 constants.
// ValidateBulkUpsertBatchWithLimits applies operator-configured limits that
// may be lower (never higher) than the DOM-013 ceilings, so the configurable
// overload controls (SEC-004) can shed load earlier without weakening the
// normative bounds.
func ValidateBulkUpsertBatch(items []BulkUpsertItem) error {
	return ValidateBulkUpsertBatchWithLimits(items, MaxBulkUpsertValues, MaxBulkUpsertDecodedBytes)
}

// ValidateBulkUpsertBatchWithLimits validates one atomic bulk upsert batch
// against explicit value-count and decoded-byte limits (P3-008, SEC-004). The
// limits must not exceed the DOM-013 package constants; a caller passing
// higher limits gets the DOM-013 ceilings (the normative bounds are never
// weakened by configuration). All other validation is identical to
// ValidateBulkUpsertBatch.
func ValidateBulkUpsertBatchWithLimits(items []BulkUpsertItem, maxValues int, maxDecodedBytes int64) error {
	if maxValues <= 0 || maxValues > MaxBulkUpsertValues {
		maxValues = MaxBulkUpsertValues
	}
	if maxDecodedBytes <= 0 || maxDecodedBytes > MaxBulkUpsertDecodedBytes {
		maxDecodedBytes = MaxBulkUpsertDecodedBytes
	}
	if len(items) > maxValues {
		return fmt.Errorf("%w: %d values exceed the %d-value atomic bulk upsert limit", ErrBulkUpsertLimitExceeded, len(items), maxValues)
	}
	decodedBytes := int64(0)
	seen := make(map[[3]string]struct{}, len(items))
	for index, item := range items {
		if err := ValidateSlug(item.NamespaceSlug); err != nil {
			return fmt.Errorf("bulk upsert item %d namespace: %w", index, err)
		}
		if err := ValidateTranslationKey(item.Key); err != nil {
			return fmt.Errorf("bulk upsert item %d key: %w", index, err)
		}
		if err := ValidateLocale(item.Locale); err != nil {
			return fmt.Errorf("bulk upsert item %d locale: %w", index, err)
		}
		if item.BaseVersion != nil && *item.BaseVersion < 0 {
			return fmt.Errorf("bulk upsert item %d base version: %w: negative %d", index, ErrInvalidBaseVersion, *item.BaseVersion)
		}
		if !item.SetMissing {
			if err := ValidateTranslationValue(item.Value); err != nil {
				return fmt.Errorf("bulk upsert item %d value: %w", index, err)
			}
		}
		identity := [3]string{item.NamespaceSlug, item.Key, item.Locale}
		if _, duplicate := seen[identity]; duplicate {
			return fmt.Errorf("%w: bulk upsert item %d duplicates (namespace, key, locale) %q/%q/%q",
				ErrInvalidDescriptor, index, item.NamespaceSlug, item.Key, item.Locale)
		}
		seen[identity] = struct{}{}
		decodedBytes += int64(len(item.NamespaceSlug) + len(item.Key) + len(item.Locale))
		if !item.SetMissing {
			decodedBytes += int64(len(item.Value))
		}
		if decodedBytes > maxDecodedBytes {
			return fmt.Errorf("%w: decoded batch size exceeds %d bytes at item %d", ErrBulkUpsertLimitExceeded, maxDecodedBytes, index)
		}
	}
	return nil
}

// BulkUpsert applies one atomic bulk upsert batch (DOM-013, API-004): every
// item commits or none does, per-value versions are maintained with the
// actual-change rule, omitted keys and values are never deleted, and key
// creation happens only in existing namespaces. The batch advances the
// environment content revision once when any item changed, and each affected
// namespace content revision once (DOM-011); an all-no-op batch advances
// nothing. Existence checks run in a fixed order (environment, then
// namespaces ascending, then locales ascending) so the reported sentinel is
// deterministic, and every check completes before the first write so a
// missing scope rolls the whole batch back cleanly.
//
// P3-005 extended the batch with the API-004 per-value base-revision
// precondition (BulkUpsertItem.BaseVersion) and the explicit set-missing
// operation (BulkUpsertItem.SetMissing, the canonical null cell):
//
//   - A non-nil BaseVersion makes the item a compare-and-swap on the
//     per-value version: the stored version must equal *BaseVersion (0
//     requires the value to be missing). A mismatch returns
//     ErrValueVersionConflict BEFORE any content write — the classification
//     loop runs entirely from the rows read under the revision-row lock
//     before the first insert/update/delete, so every conflict branch
//     satisfies the same no-content-write invariant CompareAndPutValue
//     establishes (ADR-0032) and the service layer can honestly record the
//     conflict as a committed known-failure idempotency outcome.
//   - A SetMissing item returns the value to missing (DOM-009): a present
//     row is deleted, a missing row is an actual-change no-op. SetMissing
//     never creates key presence.
//
// Review round 2 (F1): the batch runs as SET-BASED statements instead of
// row-by-row ones — set-based existence checks, chunked set-based reads of
// the existing key presences and values, chunked multi-row INSERTs for new
// keys and values, a chunked multi-row INSERT ... ON CONFLICT DO UPDATE for
// changed values, and a chunked multi-row DELETE for set-missing items — so
// a 10,000-item batch costs dozens of statements instead of roughly four per
// item. The actual-change no-op detection is preserved: the existing rows are
// read under the lock and compared in Go, and only items whose bytes differ
// are written.
//
// Review round 2 (F5), narrowed in round 3 (MAJOR-B): when every item's
// stored value already matches the supplied bytes exactly, the method may
// return after an optimistic pre-check read, without beginning a transaction
// or taking the revision-row lock (an all-no-op batch advances nothing
// anyway, and the observed rows prove every parent scope exists via the FK
// cascades). The pre-check is EXACTLY ONE read statement — at most
// preCheckMaxItems items — so its decision rests on a single snapshot: a
// single SQL statement is atomic on both backends, and the early return
// linearizes at that statement. Batches larger than preCheckMaxItems, empty
// batches (scope existence must still be classified), ambient *sql.Tx
// handles, any batch containing a compare-and-swap or set-missing item
// (P3-005: the base-version check must run under the lock, and the delete
// path's no-op determination requires the lock-held read), and any batch
// where an item would write all skip the pre-check and take the lock-first
// path, which re-reads everything under the lock. Tradeoff (documented per
// review round 3): all-no-op re-runs of batches larger than preCheckMaxItems
// pay the writer lock where smaller batches do not; the pre-check also costs
// writing batches of at most preCheckMaxItems one extra read statement
// (round 3 N2) — bounded, and compare-and-swap writes never pay it.
func (s *TranslationStore) BulkUpsert(ctx context.Context, applicationID, environmentSlug string, items []BulkUpsertItem) (BulkUpsertResult, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return BulkUpsertResult{}, fmt.Errorf("bulk upsert environment: %w", err)
	}
	if err := ValidateBulkUpsertBatch(items); err != nil {
		return BulkUpsertResult{}, fmt.Errorf("bulk upsert batch: %w", err)
	}
	result := BulkUpsertResult{Items: len(items)}
	// P3-005: the optimistic all-no-op pre-check is skipped when any item
	// carries a base-version precondition or a set-missing operation — the
	// CAS check must run under the revision-row lock, and the delete path's
	// no-op determination requires the lock-held read.
	hasPrecondition := false
	for _, item := range items {
		if item.BaseVersion != nil || item.SetMissing {
			hasPrecondition = true
			break
		}
	}
	if _, ambient := s.db.(*sql.Tx); len(items) > 0 && len(items) <= preCheckMaxItems && !ambient && !hasPrecondition {
		// Optimistic all-no-op pre-check (review round 2 F5, narrowed in
		// round 3 MAJOR-B): len(items) <= preCheckMaxItems guarantees
		// readExistingValueMapTx issues EXACTLY ONE statement, so this
		// decision rests on a single snapshot — no multi-statement
		// pre-check can combine states that never coexisted.
		existing, err := s.readExistingValueMapTx(ctx, s.db, applicationID, environmentSlug, items)
		if err != nil {
			return BulkUpsertResult{}, storageError("bulk upsert pre-check", err)
		}
		allUnchanged := true
		for _, item := range items {
			stored, ok := existing[bulkValueIdentity(item)]
			if !ok || stored.Value != item.Value {
				allUnchanged = false
				break
			}
		}
		if allUnchanged {
			result.Unchanged = len(items)
			return result, nil
		}
	}
	// The operation timestamp is captured after the pre-check in every
	// mutator (review round 3, m1), so it reflects the write decision point.
	now := s.now()
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1).
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		if err := requireEnvironmentRow(txCtx, tx, s.rebind, applicationID, environmentSlug); err != nil {
			return err
		}
		// Collect the distinct namespaces and locales in sorted order so
		// existence validation is deterministic and completes before writes.
		namespaces, locales := bulkDistinctScopes(items)
		if err := requireNamespaceRowsTx(txCtx, tx, s.rebind, applicationID, namespaces); err != nil {
			return err
		}
		if err := requireLanguageRowsTx(txCtx, tx, s.rebind, applicationID, locales); err != nil {
			return err
		}
		// Set-based reads under the lock (review round 2, F1): the existing
		// key presences and values the batch touches, compared in Go to
		// preserve the actual-change rule.
		existingKeys, err := s.readExistingKeySetTx(txCtx, tx, applicationID, environmentSlug, items)
		if err != nil {
			return err
		}
		existingValues, err := s.readExistingValueMapTx(txCtx, tx, applicationID, environmentSlug, items)
		if err != nil {
			return err
		}
		// Classify every item in Go: new key presences, new values, changed
		// values, set-missing deletions, and actual-change no-ops. The
		// classification completes BEFORE the first write, so a
		// compare-and-swap conflict (P3-005) returns ErrValueVersionConflict
		// with no content or revision write — the same invariant
		// CompareAndPutValue establishes for single-value writes.
		var newKeys [][2]string
		seenNewKeys := make(map[[2]string]struct{})
		var newValues []TranslationValue
		var changedValues []TranslationValue
		var deletedValues []TranslationValue
		changedNamespaces := make(map[string]struct{})
		for _, item := range items {
			identity := bulkValueIdentity(item)
			stored, hasValue := existingValues[identity]
			if item.SetMissing {
				// Set-missing path (P3-005, canonical null cell): a missing
				// value is an actual-change no-op; a present row is deleted.
				// Key presence is never created on this path. The base-version
				// check completes here, before any content write.
				if !hasValue {
					if item.BaseVersion != nil && *item.BaseVersion != 0 {
						return fmt.Errorf("%w: application %q environment %q namespace %q key %q locale %q: base version %d but the value is missing",
							ErrValueVersionConflict, applicationID, environmentSlug, item.NamespaceSlug, item.Key, item.Locale, *item.BaseVersion)
					}
					result.Unchanged++
					continue
				}
				if item.BaseVersion != nil && stored.Version != *item.BaseVersion {
					return fmt.Errorf("%w: application %q environment %q namespace %q key %q locale %q: base version %d but stored version is %d",
						ErrValueVersionConflict, applicationID, environmentSlug, item.NamespaceSlug, item.Key, item.Locale, *item.BaseVersion, stored.Version)
				}
				deletedValues = append(deletedValues, stored)
				result.ValuesDeleted++
				result.Changed++
				changedNamespaces[item.NamespaceSlug] = struct{}{}
				continue
			}
			// Upsert path. The compare-and-swap base-version check (P3-005)
			// completes here, before any content write: a missing value
			// requires base version 0; a present value requires the stored
			// version to equal the base version.
			if item.BaseVersion != nil {
				if !hasValue {
					if *item.BaseVersion != 0 {
						return fmt.Errorf("%w: application %q environment %q namespace %q key %q locale %q: base version %d but the value is missing",
							ErrValueVersionConflict, applicationID, environmentSlug, item.NamespaceSlug, item.Key, item.Locale, *item.BaseVersion)
					}
				} else if stored.Version != *item.BaseVersion {
					return fmt.Errorf("%w: application %q environment %q namespace %q key %q locale %q: base version %d but stored version is %d",
						ErrValueVersionConflict, applicationID, environmentSlug, item.NamespaceSlug, item.Key, item.Locale, *item.BaseVersion, stored.Version)
				}
			}
			keyIdentity := [2]string{item.NamespaceSlug, item.Key}
			if _, ok := existingKeys[keyIdentity]; !ok {
				if _, seen := seenNewKeys[keyIdentity]; !seen {
					seenNewKeys[keyIdentity] = struct{}{}
					newKeys = append(newKeys, keyIdentity)
				}
			}
			if !hasValue {
				// No stored value: the value is missing (DOM-009) and this
				// item inserts it at version 1.
				newValues = append(newValues, TranslationValue{
					ApplicationID:   applicationID,
					EnvironmentSlug: environmentSlug,
					NamespaceSlug:   item.NamespaceSlug,
					Key:             item.Key,
					Locale:          item.Locale,
					Value:           item.Value,
					Version:         1,
					CreatedAt:       now,
					UpdatedAt:       now,
				})
				result.Changed++
				result.ValuesCreated++
				changedNamespaces[item.NamespaceSlug] = struct{}{}
				continue
			}
			if stored.Value == item.Value {
				// Actual-change no-op item: identical bytes change nothing,
				// including the version, the timestamps, and every revision.
				result.Unchanged++
				continue
			}
			updated := stored
			updated.Value = item.Value
			updated.Version = stored.Version + 1
			updated.UpdatedAt = now
			changedValues = append(changedValues, updated)
			result.Changed++
			result.ValuesModified++
			changedNamespaces[item.NamespaceSlug] = struct{}{}
		}
		result.KeysCreated = len(newKeys)
		// Set-based writes (review round 2, F1), keys before the values that
		// reference them. A key can only be new when its value is also new
		// (values reference their key), so an all-no-op batch reaches here
		// with empty write sets and advances nothing.
		if err := s.insertKeyPairsTx(txCtx, tx, applicationID, environmentSlug, newKeys, now); err != nil {
			return err
		}
		if err := s.insertNewValuesTx(txCtx, tx, newValues); err != nil {
			return err
		}
		if err := s.upsertChangedValuesTx(txCtx, tx, changedValues); err != nil {
			return err
		}
		if err := s.deleteValuesTx(txCtx, tx, deletedValues); err != nil {
			return err
		}
		if result.Changed == 0 {
			// Actual-change rule: an all-no-op batch advances no revision.
			return nil
		}
		if err := advanceEnvironmentContentRevisionTx(txCtx, tx, s.rebind, applicationID, environmentSlug); err != nil {
			return err
		}
		ordered := make([]string, 0, len(changedNamespaces))
		for namespace := range changedNamespaces {
			ordered = append(ordered, namespace)
		}
		sort.Strings(ordered)
		return s.advanceNamespaceContentRevisionsTx(txCtx, tx, applicationID, environmentSlug, ordered, now)
	})
	if err != nil {
		return BulkUpsertResult{}, markStorage("bulk upsert translations", err)
	}
	return result, nil
}

// DeleteNamespaceContent removes every key presence and value of one namespace
// in ONE environment, with their revision effects (DOM-010 storage effect for
// later deletion acceptance). It reports the number of key-presence rows
// removed. When anything was removed, the environment content revision and the
// namespace content revision each advance once (DOM-011); the namespace
// content-revision row is kept and bumped, never deleted, so revisions stay
// monotonic while the namespace itself exists. An empty namespace is an
// actual-change no-op that advances nothing. Cross-environment cascade
// orchestration (calling this per environment, impact counts, confirmation)
// belongs to P7-006, not to this primitive.
func (s *TranslationStore) DeleteNamespaceContent(ctx context.Context, applicationID, environmentSlug, namespaceSlug string) (int, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return 0, fmt.Errorf("delete namespace content environment: %w", err)
	}
	if err := ValidateSlug(namespaceSlug); err != nil {
		return 0, fmt.Errorf("delete namespace content namespace: %w", err)
	}
	now := s.now()
	removed := 0
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1).
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		if err := requireEnvironmentRow(txCtx, tx, s.rebind, applicationID, environmentSlug); err != nil {
			return err
		}
		if err := requireNamespaceRow(txCtx, tx, s.rebind, applicationID, namespaceSlug); err != nil {
			return err
		}
		if _, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"DELETE FROM translation_values WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ?"),
			applicationID, environmentSlug, namespaceSlug); err != nil {
			return err
		}
		result, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"DELETE FROM translation_keys WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ?"),
			applicationID, environmentSlug, namespaceSlug)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			// Nothing was present: actual-change no-op, advances nothing.
			return nil
		}
		removed = int(affected)
		return s.advanceContentRevisionsTx(txCtx, tx, applicationID, environmentSlug, namespaceSlug, now)
	})
	if err != nil {
		return 0, markStorage("delete namespace content", err)
	}
	return removed, nil
}

// DeleteLocaleValues removes every stored value of one locale in ONE
// environment across all namespaces, with their revision effects (DOM-010
// storage effect for later language-deletion acceptance). It reports the
// number of value rows removed; key presence is locale-independent and remains
// (DOM-007). When anything was removed, the environment content revision
// advances once and each affected namespace content revision advances once
// (DOM-011). A locale with no values is an actual-change no-op. Cross-
// environment cascade orchestration belongs to P7-006, not to this primitive.
func (s *TranslationStore) DeleteLocaleValues(ctx context.Context, applicationID, environmentSlug, locale string) (int, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return 0, fmt.Errorf("delete locale values environment: %w", err)
	}
	if err := ValidateLocale(locale); err != nil {
		return 0, fmt.Errorf("delete locale values locale: %w", err)
	}
	now := s.now()
	removed := 0
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		// The revision-row lock is the FIRST statement (review F1).
		if err := lockApplicationRevisionRowTx(txCtx, tx, s.rebind, applicationID); err != nil {
			return err
		}
		if err := requireEnvironmentRow(txCtx, tx, s.rebind, applicationID, environmentSlug); err != nil {
			return err
		}
		if err := requireLanguageRow(txCtx, tx, s.rebind, applicationID, locale); err != nil {
			return err
		}
		// Collect the affected namespaces before deleting so their content
		// revisions can be advanced exactly once each.
		rows, err := tx.QueryContext(txCtx, s.rebind.Rebind(
			"SELECT DISTINCT namespace_slug FROM translation_values WHERE application_id = ? AND environment_slug = ? AND locale = ?"),
			applicationID, environmentSlug, locale)
		if err != nil {
			return err
		}
		var affectedNamespaces []string
		for rows.Next() {
			var namespace string
			if err := rows.Scan(&namespace); err != nil {
				_ = rows.Close()
				return err
			}
			affectedNamespaces = append(affectedNamespaces, namespace)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		result, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"DELETE FROM translation_values WHERE application_id = ? AND environment_slug = ? AND locale = ?"),
			applicationID, environmentSlug, locale)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			// No values in this locale: actual-change no-op, advances nothing.
			return nil
		}
		removed = int(affected)
		if err := advanceEnvironmentContentRevisionTx(txCtx, tx, s.rebind, applicationID, environmentSlug); err != nil {
			return err
		}
		sort.Strings(affectedNamespaces)
		// Set-based advance of every affected namespace revision exactly once
		// (review round 2, F1), reusing the bulk helper.
		return s.advanceNamespaceContentRevisionsTx(txCtx, tx, applicationID, environmentSlug, affectedNamespaces, now)
	})
	if err != nil {
		return 0, markStorage("delete locale values", err)
	}
	return removed, nil
}

// EnvironmentContentRevision returns the environment content revision
// (DOM-011), advanced once per atomic content-changing operation in the
// environment. A fresh environment has content revision 0. A missing
// environment returns ErrEnvironmentNotFound; an unknown application returns
// ErrApplicationNotFound. The method is named for the scope it reads —
// the ENVIRONMENT content revision — to stay distinct from
// NamespaceContentRevision (review round 2, quality minor 6).
func (s *TranslationStore) EnvironmentContentRevision(ctx context.Context, applicationID, environmentSlug string) (int64, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return 0, fmt.Errorf("environment content revision environment: %w", err)
	}
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return 0, err
	}
	return environmentContentRevisionRow(ctx, s.db, s.rebind, applicationID, environmentSlug)
}

// NamespaceContentRevision returns the per-(environment, namespace) content
// revision (DOM-011). A scope whose content has never changed has no revision
// row (rows are created lazily on the first actual change, never as shell
// rows) and reads as revision 0. A missing environment returns
// ErrEnvironmentNotFound; a missing namespace returns ErrNamespaceNotFound; an
// unknown application returns ErrApplicationNotFound.
func (s *TranslationStore) NamespaceContentRevision(ctx context.Context, applicationID, environmentSlug, namespaceSlug string) (int64, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return 0, fmt.Errorf("namespace content revision environment: %w", err)
	}
	if err := ValidateSlug(namespaceSlug); err != nil {
		return 0, fmt.Errorf("namespace content revision namespace: %w", err)
	}
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return 0, err
	}
	if err := requireEnvironmentRow(ctx, s.db, s.rebind, applicationID, environmentSlug); err != nil {
		return 0, err
	}
	if err := requireNamespaceRow(ctx, s.db, s.rebind, applicationID, namespaceSlug); err != nil {
		return 0, err
	}
	var revision int64
	err := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT content_revision FROM translation_namespace_revisions WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ?"),
		applicationID, environmentSlug, namespaceSlug).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, storageError("read namespace content revision", err)
	}
	return revision, nil
}

// NamespaceContentRevisionOn reads the per-(environment, namespace) content
// revision (DOM-011) on any DBTX — a pool handle or a caller's ambient
// transaction — in ONE query, with no existence re-checks. P3-001 round-1
// MAJOR-2: the export snapshot proves application, environment, and namespace
// existence through the revisions, environment, and namespace-set reads
// earlier in the same transaction, so NamespaceContentRevision's three
// re-checks would be pure-waste round trips on that path.
//
// Skip-check contract: the caller MUST have proven application, environment,
// and namespace existence on the same handle; a missing scope reads as
// revision 0 rather than its not-found sentinel. Callers that have not proven
// existence should use TranslationStore.NamespaceContentRevision. A scope
// whose content has never changed has no revision row (rows are created
// lazily on the first actual change, never as shell rows) and reads as
// revision 0, exactly like the checking form.
func NamespaceContentRevisionOn(ctx context.Context, db DBTX, rebind Rebinder, applicationID, environmentSlug, namespaceSlug string) (int64, error) {
	if err := ValidateSlug(environmentSlug); err != nil {
		return 0, fmt.Errorf("namespace content revision environment: %w", err)
	}
	if err := ValidateSlug(namespaceSlug); err != nil {
		return 0, fmt.Errorf("namespace content revision namespace: %w", err)
	}
	var revision int64
	err := db.QueryRowContext(ctx, rebind.Rebind(
		"SELECT content_revision FROM translation_namespace_revisions WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ?"),
		applicationID, environmentSlug, namespaceSlug).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, storageError("read namespace content revision", err)
	}
	return revision, nil
}

// requireApplication returns ErrApplicationNotFound unless the application
// exists. It is used only by the read paths, which take no revision-row lock;
// the mutators do not call it because their first statement is
// lockApplicationRevisionRowTx, whose zero-rows-affected result is the transactional
// existence backstop (review F4).
func (s *TranslationStore) requireApplication(ctx context.Context, applicationID string) error {
	var one int
	err := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT 1 FROM applications WHERE id = ?"), applicationID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		// Contextual error text convention (review round 2, quality minor 1):
		// "%w: application %q", matching lockApplicationRevisionRowTx and the
		// requireEnvironmentRow / requireNamespaceRow family.
		return fmt.Errorf("%w: application %q", ErrApplicationNotFound, applicationID)
	}
	if err != nil {
		return storageError("check application exists", err)
	}
	return nil
}

// Translation mutators take the application_revisions row lock as their
// FIRST in-transaction statement through the package-level
// lockApplicationRevisionRowTx (applications.go owns the application_revisions
// table and the canonical lock documentation).

// advanceContentRevisionsTx advances the environment content revision and the
// namespace content revision once each, as the LAST statement of a
// content-changing mutator on the actual-change path (DOM-011), atomically
// with the row changes so a committed change and its revision increments can
// never diverge.
func (s *TranslationStore) advanceContentRevisionsTx(ctx context.Context, tx DBTX, applicationID, environmentSlug, namespaceSlug string, now time.Time) error {
	if err := advanceEnvironmentContentRevisionTx(ctx, tx, s.rebind, applicationID, environmentSlug); err != nil {
		return err
	}
	return s.advanceNamespaceContentRevisionTx(ctx, tx, applicationID, environmentSlug, namespaceSlug, now)
}

// advanceNamespaceContentRevisionTx increments the per-(environment,
// namespace) content revision inside the caller's transaction (DOM-011). The
// revision row is created lazily on the first actual content change in that
// scope — never as a pre-created shell row — starting at revision 1; a fresh
// environment therefore still has zero translation rows of any kind. The
// revision-row lock every mutator takes first serializes concurrent writers,
// so the update-then-insert cannot race with another mutator.
func (s *TranslationStore) advanceNamespaceContentRevisionTx(ctx context.Context, tx DBTX, applicationID, environmentSlug, namespaceSlug string, now time.Time) error {
	result, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE translation_namespace_revisions SET content_revision = content_revision + 1, updated_at = ? WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ?"),
		formatTimestamp(now), applicationID, environmentSlug, namespaceSlug)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected > 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx, s.rebind.Rebind(
		"INSERT INTO translation_namespace_revisions (application_id, environment_slug, namespace_slug, content_revision, updated_at) VALUES (?, ?, ?, 1, ?)"),
		applicationID, environmentSlug, namespaceSlug, formatTimestamp(now))
	return err
}

// advanceNamespaceContentRevisionsTx advances the per-(environment,
// namespace) content revision of every listed namespace exactly once inside
// the caller's transaction (DOM-011) — the set-based bulk form of
// advanceNamespaceContentRevisionTx (review round 2, F1). Existing revision
// rows are read first and each new revision is computed in Go (existing + 1,
// or 1 for a scope whose first actual change lazily creates its row, never a
// pre-created shell), then written as one chunked multi-row INSERT ... ON
// CONFLICT DO UPDATE. The caller holds the revision-row lock, so the
// read-compute-write cannot race another mutator on the same application.
// Duplicate namespaces in the input are deduplicated defensively inside the
// function, so each namespace advances exactly once per call even if a future
// caller stops deduping at the source.
func (s *TranslationStore) advanceNamespaceContentRevisionsTx(ctx context.Context, tx DBTX, applicationID, environmentSlug string, namespaces []string, now time.Time) error {
	if len(namespaces) == 0 {
		return nil
	}
	// Defensive dedup (review round 3 final cleanup, spec minor): a duplicate
	// namespace inside one write chunk would make PostgreSQL reject the
	// multi-row INSERT ... ON CONFLICT DO UPDATE ("ON CONFLICT DO UPDATE
	// command cannot affect row a second time"). Both current call sites pass
	// deduped input (a map key set and a SELECT DISTINCT); dedup here so that
	// precondition cannot rot, and so each namespace advances exactly once
	// per call regardless of caller discipline.
	if len(namespaces) > 1 {
		seen := make(map[string]struct{}, len(namespaces))
		deduped := make([]string, 0, len(namespaces))
		for _, namespace := range namespaces {
			if _, ok := seen[namespace]; ok {
				continue
			}
			seen[namespace] = struct{}{}
			deduped = append(deduped, namespace)
		}
		namespaces = deduped
	}
	existing := make(map[string]int64, len(namespaces))
	for _, chunk := range chunkSlice(namespaces, bulkRevisionChunk) {
		var query strings.Builder
		query.WriteString("SELECT namespace_slug, content_revision FROM translation_namespace_revisions WHERE application_id = ? AND environment_slug = ? AND namespace_slug IN (")
		args := make([]any, 0, 2+len(chunk))
		args = append(args, applicationID, environmentSlug)
		for index, namespace := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("?")
			args = append(args, namespace)
		}
		query.WriteString(")")
		rows, err := tx.QueryContext(ctx, s.rebind.Rebind(query.String()), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var namespace string
			var revision int64
			if err := rows.Scan(&namespace, &revision); err != nil {
				_ = rows.Close()
				return err
			}
			existing[namespace] = revision
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}
	for _, chunk := range chunkSlice(namespaces, bulkRevisionChunk) {
		var query strings.Builder
		query.WriteString("INSERT INTO translation_namespace_revisions (application_id, environment_slug, namespace_slug, content_revision, updated_at) VALUES ")
		args := make([]any, 0, 5*len(chunk))
		for index, namespace := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("(?, ?, ?, ?, ?)")
			args = append(args, applicationID, environmentSlug, namespace, existing[namespace]+1, formatTimestamp(now))
		}
		query.WriteString(" ON CONFLICT (application_id, environment_slug, namespace_slug) DO UPDATE SET content_revision = EXCLUDED.content_revision, updated_at = EXCLUDED.updated_at")
		if _, err := tx.ExecContext(ctx, s.rebind.Rebind(query.String()), args...); err != nil {
			return err
		}
	}
	return nil
}

// bulkValueIdentity returns the (namespace, key, locale) identity of one bulk
// item, matching the translation_values primary-key columns below the
// application and environment scope.
func bulkValueIdentity(item BulkUpsertItem) [3]string {
	return [3]string{item.NamespaceSlug, item.Key, item.Locale}
}

// bulkDistinctScopes returns the distinct namespace slugs and locales of a
// batch, each sorted ascending, so existence validation reports the first
// missing scope in a deterministic order.
func bulkDistinctScopes(items []BulkUpsertItem) (namespaces, locales []string) {
	namespaceSet := make(map[string]struct{})
	localeSet := make(map[string]struct{})
	for _, item := range items {
		namespaceSet[item.NamespaceSlug] = struct{}{}
		localeSet[item.Locale] = struct{}{}
	}
	namespaces = make([]string, 0, len(namespaceSet))
	for namespace := range namespaceSet {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	locales = make([]string, 0, len(localeSet))
	for locale := range localeSet {
		locales = append(locales, locale)
	}
	sort.Strings(locales)
	return namespaces, locales
}

// readExistingKeySetTx reads the (namespace, key) presences referenced by
// items that already exist, as a set (review round 2 F1; round 3 MAJOR-A). The
// batch's distinct pairs are chunked GLOBALLY — statement count scales with
// the total item count, never with the distinct namespace count — and each
// chunk is one VALUES-list join against translation_keys. The join reads
// exactly the batch's pairs (no over-read) and avoids both row-value IN lists
// (PostgreSQL parser stack depth, SQLSTATE 54001) and per-namespace statement
// loops. The VALUES columns use the default names column1..columnN, which
// SQLite and PostgreSQL assign identically (verified on both backends).
//
// The VALUES list is the OUTER loop (CROSS JOIN with every identity condition
// in WHERE) so the plan is deterministic on both backends: SQLite may not
// reorder a CROSS JOIN, whereas a plain JOIN let its planner invert the loop
// and scan the whole (application, environment) scope once per VALUES row
// (measured 6.5 s vs 12 ms per 10K identities on a populated table).
// PostgreSQL plans both shapes as the same hash join (measured ~1.4 ms per
// 2K-row chunk), so the forced order costs it nothing.
func (s *TranslationStore) readExistingKeySetTx(ctx context.Context, db DBTX, applicationID, environmentSlug string, items []BulkUpsertItem) (map[[2]string]struct{}, error) {
	pairs := make([][2]string, 0, len(items))
	seen := make(map[[2]string]struct{}, len(items))
	for _, item := range items {
		identity := [2]string{item.NamespaceSlug, item.Key}
		if _, ok := seen[identity]; ok {
			continue
		}
		seen[identity] = struct{}{}
		pairs = append(pairs, identity)
	}
	existing := make(map[[2]string]struct{}, len(pairs))
	for _, chunk := range chunkSlice(pairs, bulkReadChunk) {
		var query strings.Builder
		query.WriteString("SELECT t.namespace_slug, t.translation_key FROM (VALUES ")
		args := make([]any, 0, 2*len(chunk)+2)
		for index, pair := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("(?, ?)")
			args = append(args, pair[0], pair[1])
		}
		query.WriteString(") b CROSS JOIN translation_keys t WHERE t.application_id = ? AND t.environment_slug = ? AND t.namespace_slug = b.column1 AND t.translation_key = b.column2")
		args = append(args, applicationID, environmentSlug)
		rows, err := db.QueryContext(ctx, s.rebind.Rebind(query.String()), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var namespaceSlug, key string
			if err := rows.Scan(&namespaceSlug, &key); err != nil {
				_ = rows.Close()
				return nil, err
			}
			existing[[2]string{namespaceSlug, key}] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return existing, nil
}

// readExistingValueMapTx reads the stored values referenced by items, keyed by
// their (namespace, key, locale) identity (review round 2 F1; round 3 MAJOR-A
// and N3). Like readExistingKeySetTx it chunks GLOBALLY by item count and
// joins a VALUES list of identity triples, so the statement count scales with
// the total item count and each statement reads EXACTLY the batch's
// identities — no other namespaces or locales of touched keys are read. The
// scanned rows carry the exact bytes and per-value versions that the
// actual-change comparison and the version increments are computed from; the
// byte comparison itself stays in Go because SQL TEXT equality follows the
// column collation, which the DOM-008 exact-bytes rule must not depend on.
// Like readExistingKeySetTx the VALUES list is the OUTER loop (CROSS JOIN,
// all identity conditions in WHERE): on a populated table a plain JOIN let
// SQLite's planner invert the loop and scan the (application, environment)
// scope once per VALUES row — measured 6.5 s vs 12 ms per 10K identities —
// while PostgreSQL plans both shapes as the same hash join.
func (s *TranslationStore) readExistingValueMapTx(ctx context.Context, db DBTX, applicationID, environmentSlug string, items []BulkUpsertItem) (map[[3]string]TranslationValue, error) {
	identities := make([][3]string, 0, len(items))
	for _, item := range items {
		identities = append(identities, bulkValueIdentity(item))
	}
	existing := make(map[[3]string]TranslationValue, len(identities))
	for _, chunk := range chunkSlice(identities, bulkReadChunk) {
		var query strings.Builder
		query.WriteString("SELECT t.application_id, t.environment_slug, t.namespace_slug, t.translation_key, t.locale, t.value, t.version, t.created_at, t.updated_at FROM (VALUES ")
		args := make([]any, 0, 3*len(chunk)+2)
		for index, identity := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("(?, ?, ?)")
			args = append(args, identity[0], identity[1], identity[2])
		}
		query.WriteString(") b CROSS JOIN translation_values t WHERE t.application_id = ? AND t.environment_slug = ? AND t.namespace_slug = b.column1 AND t.translation_key = b.column2 AND t.locale = b.column3")
		args = append(args, applicationID, environmentSlug)
		rows, err := db.QueryContext(ctx, s.rebind.Rebind(query.String()), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			value, err := scanTranslationValue(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			existing[[3]string{value.NamespaceSlug, value.Key, value.Locale}] = value
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return existing, nil
}

// insertKeyPairsTx inserts new key-presence rows as chunked multi-row INSERTs
// (review round 2, F1). The caller holds the revision-row lock and has already
// read the existing presences, so no inserted pair can conflict; a conflict
// would surface as a storage error rather than being silently ignored.
func (s *TranslationStore) insertKeyPairsTx(ctx context.Context, tx DBTX, applicationID, environmentSlug string, pairs [][2]string, now time.Time) error {
	for _, chunk := range chunkSlice(pairs, bulkKeyWriteChunk) {
		var query strings.Builder
		query.WriteString("INSERT INTO translation_keys (application_id, environment_slug, namespace_slug, translation_key, created_at, updated_at) VALUES ")
		args := make([]any, 0, 6*len(chunk))
		for index, pair := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("(?, ?, ?, ?, ?, ?)")
			args = append(args, applicationID, environmentSlug, pair[0], pair[1], formatTimestamp(now), formatTimestamp(now))
		}
		if _, err := tx.ExecContext(ctx, s.rebind.Rebind(query.String()), args...); err != nil {
			return err
		}
	}
	return nil
}

// insertNewValuesTx inserts new value rows as chunked multi-row INSERTs
// (review round 2, F1). The caller holds the revision-row lock and has already
// read the existing values, so no inserted row can conflict.
func (s *TranslationStore) insertNewValuesTx(ctx context.Context, tx DBTX, values []TranslationValue) error {
	for _, chunk := range chunkSlice(values, bulkValueWriteChunk) {
		var query strings.Builder
		query.WriteString("INSERT INTO translation_values (application_id, environment_slug, namespace_slug, translation_key, locale, value, version, created_at, updated_at) VALUES ")
		args := make([]any, 0, 9*len(chunk))
		for index, value := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("(?, ?, ?, ?, ?, ?, ?, ?, ?)")
			args = append(args, value.ApplicationID, value.EnvironmentSlug, value.NamespaceSlug, value.Key, value.Locale,
				value.Value, value.Version, formatTimestamp(value.CreatedAt), formatTimestamp(value.UpdatedAt))
		}
		if _, err := tx.ExecContext(ctx, s.rebind.Rebind(query.String()), args...); err != nil {
			return err
		}
	}
	return nil
}

// upsertChangedValuesTx rewrites changed value rows as chunked multi-row
// INSERT ... ON CONFLICT DO UPDATE statements (review round 2, F1). Each value
// carries its post-write state computed in Go from the row read under the
// lock — the new bytes, the incremented per-value version, the preserved
// created_at, and the operation timestamp — and the upsert writes exactly
// those columns, so the actual-change rule and the version semantics are
// identical to the single-row updateValueTx path. Only items whose bytes
// actually differ reach this helper; identical-byte no-ops are never written.
func (s *TranslationStore) upsertChangedValuesTx(ctx context.Context, tx DBTX, values []TranslationValue) error {
	for _, chunk := range chunkSlice(values, bulkValueWriteChunk) {
		var query strings.Builder
		query.WriteString("INSERT INTO translation_values (application_id, environment_slug, namespace_slug, translation_key, locale, value, version, created_at, updated_at) VALUES ")
		args := make([]any, 0, 9*len(chunk))
		for index, value := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("(?, ?, ?, ?, ?, ?, ?, ?, ?)")
			args = append(args, value.ApplicationID, value.EnvironmentSlug, value.NamespaceSlug, value.Key, value.Locale,
				value.Value, value.Version, formatTimestamp(value.CreatedAt), formatTimestamp(value.UpdatedAt))
		}
		query.WriteString(" ON CONFLICT (application_id, environment_slug, namespace_slug, translation_key, locale) DO UPDATE SET value = EXCLUDED.value, version = EXCLUDED.version, updated_at = EXCLUDED.updated_at")
		if _, err := tx.ExecContext(ctx, s.rebind.Rebind(query.String()), args...); err != nil {
			return err
		}
	}
	return nil
}

// deleteValuesTx removes value rows as chunked set-based DELETEs (P3-005:
// the set-missing path of the atomic bulk upsert). Each value carries the
// full primary-key identity read under the revision-row lock, so the DELETE
// targets exactly the rows the classification loop proved present. Key-
// presence rows are never touched — set-missing returns the value to missing
// while key presence remains (DOM-009).
//
// The identity list joins through a VALUES-list subquery (the same shape
// readExistingValueMapTx uses) rather than a bare row-value IN list, which
// PostgreSQL's parser stack depth limit (SQLSTATE 54001) rejects at batch
// scale. The VALUES columns use the default names column1..columnN, which
// SQLite and PostgreSQL assign identically.
//
// Invariant (P3-005 round-1 minor): the application_id and environment_slug
// args are read from chunk[0] because every value in the batch shares the
// same application and environment — BulkUpsert scopes the entire batch to
// one (applicationID, environmentSlug) pair and constructs every
// TranslationValue with those exact fields. The chunk slices preserve that
// uniformity, so chunk[0] is representative of every row in the chunk.
func (s *TranslationStore) deleteValuesTx(ctx context.Context, tx DBTX, values []TranslationValue) error {
	for _, chunk := range chunkSlice(values, bulkValueWriteChunk) {
		if len(chunk) == 0 {
			continue
		}
		var query strings.Builder
		query.WriteString("DELETE FROM translation_values WHERE application_id = ? AND environment_slug = ? AND (namespace_slug, translation_key, locale) IN (SELECT b.column1, b.column2, b.column3 FROM (VALUES ")
		args := make([]any, 0, 2+3*len(chunk))
		args = append(args, chunk[0].ApplicationID, chunk[0].EnvironmentSlug)
		for index, value := range chunk {
			if index > 0 {
				query.WriteString(", ")
			}
			query.WriteString("(?, ?, ?)")
			args = append(args, value.NamespaceSlug, value.Key, value.Locale)
		}
		query.WriteString(") b)")
		if _, err := tx.ExecContext(ctx, s.rebind.Rebind(query.String()), args...); err != nil {
			return err
		}
	}
	return nil
}

// ---- P4-006 staged set-based full-mirror apply (DFF-003, DFF-006) ----

// MirrorChangeSet is the staged write plan of one reviewed previous-
// environment full mirror (P4-006, DFF-003/DFF-006): the complete set of
// set-based writes that make the TARGET environment exactly match the SOURCE
// — key deletions, key creations, value creations, value modifications, and
// value deletions across ALL namespaces and ALL application locales —
// classified in Go from the recomputed in-transaction diff. It carries no
// SQL and no timestamps of its own beyond what the classifier stamped.
type MirrorChangeSet struct {
	// KeysToDelete are (namespace, key) presences present in the target but
	// absent from the source. Their value rows are removed with the presence
	// row (the same storage effect DeleteKey has), so the value deltas the
	// diff lists under a deleted key are redundant and never staged.
	KeysToDelete [][2]string
	// KeysToCreate are (namespace, key) presences present in the source but
	// absent from the target.
	KeysToCreate [][2]string
	// ValuesToCreate are new target value rows at version 1 carrying the
	// source text (created cells: present in source, missing in target).
	ValuesToCreate []TranslationValue
	// ValuesToModify are target value rows rewritten to the source text with
	// the per-value version incremented by exactly one and the stored
	// created_at preserved (modified cells: present on both sides, unequal).
	ValuesToModify []TranslationValue
	// ValuesToDelete are target value rows returned to missing (deleted
	// cells: missing in source, present in target). Only the primary-key
	// identity is read.
	ValuesToDelete []TranslationValue
}

// MirrorApplyResult summarizes one committed staged mirror apply.
type MirrorApplyResult struct {
	KeysCreated    int
	KeysDeleted    int
	ValuesCreated  int
	ValuesModified int
	ValuesDeleted  int
	// ChangedNamespaces is the ASCII-sorted set of namespaces whose content
	// changed; ApplyMirrorTx advances their per-namespace content revisions
	// itself, as its last statements on the actual-change path (the caller
	// must not advance them again).
	ChangedNamespaces []string
	// Changed reports whether any content row changed. A no-op mirror (the
	// source already equals the target) changes nothing and advances no
	// revision (the addendum §3 no-op rule); the caller still emits its one
	// noop outbox event.
	Changed bool
}

// MirrorChangeSetFromDiff classifies one recomputed directional diff
// (source → target, the direction that makes the target match the source)
// into the staged MirrorChangeSet (P4-006, DFF-006). It is PURE: no SQL, no
// store state — the diff and the target's stored value rows come from ONE
// coherent snapshot read (the copy apply's phase-B read-only snapshot, whose
// bound revisions the apply transaction re-verifies under the application
// revision-row lock before executing the staged writes — ADR-0055), so the
// classification describes one coherent database state.
//
// targetValues are the target environment's stored value rows from the SAME
// snapshot read the diff was computed from; they supply the per-value
// versions (modified cells increment the stored version by exactly one,
// DOM-011) and the preserved created_at timestamps. now stamps the new and
// rewritten rows.
//
// The classification fails closed on any violated diff invariant (a created
// or modified cell without a present source state, a deleted cell without a
// present target state, a staged cell whose stored target row is missing) —
// such a state indicates a computation bug, never a client error.
func MirrorChangeSetFromDiff(result DiffResult, targetValues []TranslationValue, applicationID, targetEnvironment string, now time.Time) (MirrorChangeSet, error) {
	stored := make(map[[3]string]TranslationValue, len(targetValues))
	for _, value := range targetValues {
		stored[[3]string{value.NamespaceSlug, value.Key, value.Locale}] = value
	}
	deletedKeys := make(map[[2]string]struct{})
	var mirror MirrorChangeSet
	for _, key := range result.Keys {
		identity := [2]string{key.NamespaceSlug, key.Key}
		switch key.Change {
		case DiffDeleted:
			deletedKeys[identity] = struct{}{}
			mirror.KeysToDelete = append(mirror.KeysToDelete, identity)
		case DiffCreated:
			mirror.KeysToCreate = append(mirror.KeysToCreate, identity)
		}
	}
	for _, detail := range result.Values {
		keyIdentity := [2]string{detail.NamespaceSlug, detail.Key}
		if _, deleted := deletedKeys[keyIdentity]; deleted {
			// The key deletion removes this cell with the presence row; a
			// deleted key's value deltas are redundant operations.
			continue
		}
		cellIdentity := [3]string{detail.NamespaceSlug, detail.Key, detail.Locale}
		switch detail.Change {
		case DiffCreated:
			if !detail.Source.Present {
				return MirrorChangeSet{}, fmt.Errorf("domain: mirror classify: created cell %v has no present source state", cellIdentity)
			}
			mirror.ValuesToCreate = append(mirror.ValuesToCreate, TranslationValue{
				ApplicationID:   applicationID,
				EnvironmentSlug: targetEnvironment,
				NamespaceSlug:   detail.NamespaceSlug,
				Key:             detail.Key,
				Locale:          detail.Locale,
				Value:           detail.Source.Text,
				Version:         1,
				CreatedAt:       now,
				UpdatedAt:       now,
			})
		case DiffModified:
			if !detail.Source.Present || !detail.Target.Present {
				return MirrorChangeSet{}, fmt.Errorf("domain: mirror classify: modified cell %v lacks a present side state", cellIdentity)
			}
			storedValue, ok := stored[cellIdentity]
			if !ok {
				return MirrorChangeSet{}, fmt.Errorf("domain: mirror classify: modified cell %v has no stored target row", cellIdentity)
			}
			updated := storedValue
			updated.Value = detail.Source.Text
			updated.Version = storedValue.Version + 1
			updated.UpdatedAt = now
			mirror.ValuesToModify = append(mirror.ValuesToModify, updated)
		case DiffDeleted:
			if detail.Source.Present || !detail.Target.Present {
				return MirrorChangeSet{}, fmt.Errorf("domain: mirror classify: deleted cell %v has an unexpected side state", cellIdentity)
			}
			storedValue, ok := stored[cellIdentity]
			if !ok {
				return MirrorChangeSet{}, fmt.Errorf("domain: mirror classify: deleted cell %v has no stored target row", cellIdentity)
			}
			mirror.ValuesToDelete = append(mirror.ValuesToDelete, storedValue)
		}
	}
	return mirror, nil
}

// ChangedNamespaces derives the ASCII-sorted namespace set whose content the
// change set touches (created/deleted keys and created/modified/deleted
// values).
func (m MirrorChangeSet) ChangedNamespaces() []string {
	seen := make(map[string]struct{})
	for _, pair := range m.KeysToDelete {
		seen[pair[0]] = struct{}{}
	}
	for _, pair := range m.KeysToCreate {
		seen[pair[0]] = struct{}{}
	}
	for _, value := range m.ValuesToCreate {
		seen[value.NamespaceSlug] = struct{}{}
	}
	for _, value := range m.ValuesToModify {
		seen[value.NamespaceSlug] = struct{}{}
	}
	for _, value := range m.ValuesToDelete {
		seen[value.NamespaceSlug] = struct{}{}
	}
	ordered := make([]string, 0, len(seen))
	for namespace := range seen {
		ordered = append(ordered, namespace)
	}
	sort.Strings(ordered)
	return ordered
}

// Changed reports whether the change set stages any content write.
func (m MirrorChangeSet) Changed() bool {
	return len(m.KeysToDelete) > 0 || len(m.KeysToCreate) > 0 ||
		len(m.ValuesToCreate) > 0 || len(m.ValuesToModify) > 0 || len(m.ValuesToDelete) > 0
}

// ApplyMirrorTx executes one staged MirrorChangeSet against the target
// environment with SET-BASED writes only (P4-006, DFF-006: staged set-based
// inserts/updates/deletes in one transaction — never row-by-row writes),
// reusing the P3-005 chunked multi-row helpers. It runs on the caller's
// transaction handle (the ambient apply transaction when the store is built
// over it) and commits or rolls back with the caller's work.
//
// Contract (fail-closed): the caller MUST hold the application revision-row
// lock (lockApplicationRevisionRowTx as its first statement) and MUST have
// re-validated every revision the change set is bound to through THIS
// transaction before applying (the R-A phase-C contract, ADR-0055 §16): the
// change set itself is computed from an earlier read-only snapshot outside
// any lock (phase B), and the in-tx lock plus the bound-revision
// revalidation is what proves the staged writes still describe the live
// state — any write that committed in between advanced a monotonic revision
// counter and is detected by the revalidation. ApplyMirrorTx performs the
// environment and per-namespace content-revision advances ITSELF, as its
// last statements on the actual-change path (matching the BulkUpsert
// discipline) — the caller must NOT advance them again; a no-op change set
// advances nothing.
func (s *TranslationStore) ApplyMirrorTx(ctx context.Context, tx DBTX, applicationID, targetEnvironment string, mirror MirrorChangeSet, now time.Time) (MirrorApplyResult, error) {
	if err := ValidateSlug(targetEnvironment); err != nil {
		return MirrorApplyResult{}, fmt.Errorf("apply mirror environment: %w", err)
	}
	result := MirrorApplyResult{
		KeysCreated:    len(mirror.KeysToCreate),
		KeysDeleted:    len(mirror.KeysToDelete),
		ValuesCreated:  len(mirror.ValuesToCreate),
		ValuesModified: len(mirror.ValuesToModify),
		ValuesDeleted:  len(mirror.ValuesToDelete),
		Changed:        mirror.Changed(),
	}
	if err := requireEnvironmentRow(ctx, tx, s.rebind, applicationID, targetEnvironment); err != nil {
		return MirrorApplyResult{}, err
	}
	// Set-based writes, in foreign-key-safe order: the deleted keys' values
	// and presence rows first, then the created key presences before the
	// values that reference them, then the value rewrites and deletions.
	if err := s.deleteKeyPairsTx(ctx, tx, applicationID, targetEnvironment, mirror.KeysToDelete); err != nil {
		return MirrorApplyResult{}, err
	}
	if err := s.insertKeyPairsTx(ctx, tx, applicationID, targetEnvironment, mirror.KeysToCreate, now); err != nil {
		return MirrorApplyResult{}, err
	}
	if err := s.insertNewValuesTx(ctx, tx, mirror.ValuesToCreate); err != nil {
		return MirrorApplyResult{}, err
	}
	if err := s.upsertChangedValuesTx(ctx, tx, mirror.ValuesToModify); err != nil {
		return MirrorApplyResult{}, err
	}
	if err := s.deleteValuesTx(ctx, tx, mirror.ValuesToDelete); err != nil {
		return MirrorApplyResult{}, err
	}
	if !result.Changed {
		// Actual-change rule: a no-op mirror advances no revision.
		return result, nil
	}
	if err := advanceEnvironmentContentRevisionTx(ctx, tx, s.rebind, applicationID, targetEnvironment); err != nil {
		return MirrorApplyResult{}, err
	}
	result.ChangedNamespaces = mirror.ChangedNamespaces()
	return result, s.advanceNamespaceContentRevisionsTx(ctx, tx, applicationID, targetEnvironment, result.ChangedNamespaces, now)
}

// deleteKeyPairsTx removes key-presence rows — together with every value row
// under them, the same storage effect DeleteKey has — as chunked set-based
// DELETEs (P4-006, DFF-006). The identity list joins through a VALUES-list
// subquery (the same shape deleteValuesTx uses) rather than a bare row-value
// IN list, which PostgreSQL's parser stack depth limit (SQLSTATE 54001)
// rejects at batch scale. Values are deleted before the presence rows so the
// statement order is foreign-key-safe on both backends.
func (s *TranslationStore) deleteKeyPairsTx(ctx context.Context, tx DBTX, applicationID, environmentSlug string, pairs [][2]string) error {
	for _, chunk := range chunkSlice(pairs, bulkKeyWriteChunk) {
		if len(chunk) == 0 {
			continue
		}
		var valuesQuery strings.Builder
		valuesQuery.WriteString("DELETE FROM translation_values WHERE application_id = ? AND environment_slug = ? AND (namespace_slug, translation_key) IN (SELECT b.column1, b.column2 FROM (VALUES ")
		args := make([]any, 0, 2+2*len(chunk))
		args = append(args, applicationID, environmentSlug)
		for index, pair := range chunk {
			if index > 0 {
				valuesQuery.WriteString(", ")
			}
			valuesQuery.WriteString("(?, ?)")
			args = append(args, pair[0], pair[1])
		}
		valuesQuery.WriteString(") b)")
		if _, err := tx.ExecContext(ctx, s.rebind.Rebind(valuesQuery.String()), args...); err != nil {
			return err
		}
		var keysQuery strings.Builder
		keysQuery.WriteString("DELETE FROM translation_keys WHERE application_id = ? AND environment_slug = ? AND (namespace_slug, translation_key) IN (SELECT b.column1, b.column2 FROM (VALUES ")
		keysArgs := make([]any, 0, 2+2*len(chunk))
		keysArgs = append(keysArgs, applicationID, environmentSlug)
		for index, pair := range chunk {
			if index > 0 {
				keysQuery.WriteString(", ")
			}
			keysQuery.WriteString("(?, ?)")
			keysArgs = append(keysArgs, pair[0], pair[1])
		}
		keysQuery.WriteString(") b)")
		if _, err := tx.ExecContext(ctx, s.rebind.Rebind(keysQuery.String()), keysArgs...); err != nil {
			return err
		}
	}
	return nil
}

// ensureKeyTx inserts the environment-local key-presence row when it is absent
// and reports whether it created one. It performs no revision effects of its
// own; the caller advances the content revisions once per operation on the
// actual-change path. The read-then-insert runs under the revision-row lock,
// so it cannot race with another mutator on the same application.
func (s *TranslationStore) ensureKeyTx(ctx context.Context, tx DBTX, applicationID, environmentSlug, namespaceSlug, key string, now time.Time) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT 1 FROM translation_keys WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ? AND translation_key = ?"),
		applicationID, environmentSlug, namespaceSlug, key).Scan(&one)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	_, err = tx.ExecContext(ctx, s.rebind.Rebind(
		"INSERT INTO translation_keys (application_id, environment_slug, namespace_slug, translation_key, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)"),
		applicationID, environmentSlug, namespaceSlug, key, formatTimestamp(now), formatTimestamp(now))
	if err != nil {
		return false, err
	}
	return true, nil
}

// insertKeyTx inserts one key-presence row inside the caller's transaction.
func (s *TranslationStore) insertKeyTx(ctx context.Context, tx DBTX, key TranslationKey) error {
	_, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"INSERT INTO translation_keys (application_id, environment_slug, namespace_slug, translation_key, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)"),
		key.ApplicationID, key.EnvironmentSlug, key.NamespaceSlug, key.Key,
		formatTimestamp(key.CreatedAt), formatTimestamp(key.UpdatedAt))
	return err
}

// insertValueTx inserts one value row inside the caller's transaction.
func (s *TranslationStore) insertValueTx(ctx context.Context, tx DBTX, value TranslationValue) error {
	_, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"INSERT INTO translation_values (application_id, environment_slug, namespace_slug, translation_key, locale, value, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)"),
		value.ApplicationID, value.EnvironmentSlug, value.NamespaceSlug, value.Key, value.Locale,
		value.Value, value.Version, formatTimestamp(value.CreatedAt), formatTimestamp(value.UpdatedAt))
	return err
}

// updateValueTx rewrites the value content, version, and updated_at of an
// existing value row inside the caller's transaction. The primary-key identity
// columns are unchanged.
func (s *TranslationStore) updateValueTx(ctx context.Context, tx DBTX, value TranslationValue) error {
	result, err := tx.ExecContext(ctx, s.rebind.Rebind(
		"UPDATE translation_values SET value = ?, version = ?, updated_at = ? WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ? AND translation_key = ? AND locale = ?"),
		value.Value, value.Version, formatTimestamp(value.UpdatedAt),
		value.ApplicationID, value.EnvironmentSlug, value.NamespaceSlug, value.Key, value.Locale)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		// The row vanished under the lock. This is NOT a key-not-found
		// condition — the key presence row still exists; the VALUE row
		// disappeared, which the revision-row lock makes impossible unless
		// storage is corrupt. Classify it as a storage integrity failure (no
		// domain sentinel) so markStorage wraps it as ErrStorageUnavailable
		// rather than misreporting ErrTranslationKeyNotFound (review round 2,
		// quality minor 2).
		return fmt.Errorf("domain: translation value row vanished under the revision lock (storage corruption): application %q environment %q namespace %q key %q locale %q",
			value.ApplicationID, value.EnvironmentSlug, value.NamespaceSlug, value.Key, value.Locale)
	}
	return nil
}

// readKeyTx reads one key-presence row from the given handle, returning
// sql.ErrNoRows when the key is absent.
func (s *TranslationStore) readKeyTx(ctx context.Context, db DBTX, applicationID, environmentSlug, namespaceSlug, key string) (TranslationKey, error) {
	row := db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT application_id, environment_slug, namespace_slug, translation_key, created_at, updated_at FROM translation_keys WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ? AND translation_key = ?"),
		applicationID, environmentSlug, namespaceSlug, key)
	return scanTranslationKey(row)
}

// readValueTx reads one value row from the given handle, returning
// sql.ErrNoRows when the value is missing (DOM-009).
func (s *TranslationStore) readValueTx(ctx context.Context, db DBTX, applicationID, environmentSlug, namespaceSlug, key, locale string) (TranslationValue, error) {
	row := db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT application_id, environment_slug, namespace_slug, translation_key, locale, value, version, created_at, updated_at FROM translation_values WHERE application_id = ? AND environment_slug = ? AND namespace_slug = ? AND translation_key = ? AND locale = ?"),
		applicationID, environmentSlug, namespaceSlug, key, locale)
	return scanTranslationValue(row)
}

// scanTranslationKey reads one translation_keys row from a single-row query or
// a rows iterator.
func scanTranslationKey(row interface{ Scan(...any) error }) (TranslationKey, error) {
	var (
		key                TranslationKey
		createdAt, updated string
	)
	if err := row.Scan(&key.ApplicationID, &key.EnvironmentSlug, &key.NamespaceSlug, &key.Key, &createdAt, &updated); err != nil {
		return TranslationKey{}, err
	}
	created, err := parseTimestamp(createdAt)
	if err != nil {
		return TranslationKey{}, fmt.Errorf("domain: parse created_at: %w", err)
	}
	updatedAt, err := parseTimestamp(updated)
	if err != nil {
		return TranslationKey{}, fmt.Errorf("domain: parse updated_at: %w", err)
	}
	key.CreatedAt = created
	key.UpdatedAt = updatedAt
	return key, nil
}

// scanTranslationValue reads one translation_values row from a single-row
// query or a rows iterator. The value content is scanned byte-exactly; the
// store validated UTF-8 and the size limit at write time.
func scanTranslationValue(row interface{ Scan(...any) error }) (TranslationValue, error) {
	var (
		value              TranslationValue
		createdAt, updated string
	)
	if err := row.Scan(&value.ApplicationID, &value.EnvironmentSlug, &value.NamespaceSlug, &value.Key,
		&value.Locale, &value.Value, &value.Version, &createdAt, &updated); err != nil {
		return TranslationValue{}, err
	}
	created, err := parseTimestamp(createdAt)
	if err != nil {
		return TranslationValue{}, fmt.Errorf("domain: parse created_at: %w", err)
	}
	updatedAt, err := parseTimestamp(updated)
	if err != nil {
		return TranslationValue{}, fmt.Errorf("domain: parse updated_at: %w", err)
	}
	value.CreatedAt = created
	value.UpdatedAt = updatedAt
	return value, nil
}
