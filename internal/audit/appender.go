package audit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// DB is the storage contract the appender runs against: the neutral
// contract.DBTX plus transaction begin. It is satisfied by *sql.DB and
// *contract.Handle, so the same code runs unchanged on SQLite and PostgreSQL
// (ARC-003) and never selects a concrete driver (ADR-0002).
type DB interface {
	contract.DBTX
	contract.Beginner
}

// KeyMaterialSource provides the HMAC key material for an audit key_id
// registered in audit_keys. The production implementation is the
// internal/secrets durable store; tests inject a static source. Key material
// is never read from or written to the audit tables themselves (ADR-0014:
// audit_keys holds metadata only).
type KeyMaterialSource interface {
	// KeyMaterial returns the HMAC key bytes for keyID.
	KeyMaterial(ctx context.Context, keyID string) ([]byte, error)
}

// KeyMaterialSourceFunc adapts a function to KeyMaterialSource.
type KeyMaterialSourceFunc func(ctx context.Context, keyID string) ([]byte, error)

// KeyMaterial implements KeyMaterialSource.
func (f KeyMaterialSourceFunc) KeyMaterial(ctx context.Context, keyID string) ([]byte, error) {
	return f(ctx, keyID)
}

// Appender appends hash-chained audit events to the audit_events table and
// manages audit key metadata in audit_keys. The zero value is not usable;
// construct one with NewAppender.
type Appender struct {
	db        DB
	backend   contract.Backend
	keySource KeyMaterialSource
	now       func() time.Time

	// keyCache memoizes successfully loaded key material per key_id
	// (P2-012 round-1 PERF m1: the secrets-store load — a database round trip
	// plus decode and optional KEK decryption — otherwise runs on every
	// append). Key material is immutable per key_id by design: rotation
	// (P7-003) registers a NEW key_id with its own material row, so a cache
	// entry never needs invalidation — a successor key is a natural cache
	// miss. Failures and empty material are deliberately NOT cached (see
	// keyMaterial): the composition root provisions material after
	// registering the key metadata row, so an append racing that
	// provisioning must succeed on the next attempt. The map grows by at most
	// one entry per key rotation over the process lifetime.
	keyCacheMu sync.RWMutex
	keyCache   map[string][]byte
}

// AppenderOption customizes an Appender.
type AppenderOption func(*Appender)

// WithClock overrides the time source (tests).
func WithClock(now func() time.Time) AppenderOption {
	return func(a *Appender) { a.now = now }
}

// NewAppender builds the appender over db for backend. keySource provides the
// HMAC key material for registered key IDs and is required.
func NewAppender(db DB, backend contract.Backend, keySource KeyMaterialSource, options ...AppenderOption) (*Appender, error) {
	if keySource == nil {
		return nil, fmt.Errorf("audit: appender requires a key material source")
	}
	a := &Appender{db: db, backend: backend, keySource: keySource, now: func() time.Time { return time.Now().UTC() }, keyCache: make(map[string][]byte)}
	for _, option := range options {
		option(a)
	}
	return a, nil
}

// AppendResult is the outcome of one durable append: the assigned chain
// fields. The raw key material is never part of the result.
type AppendResult struct {
	Sequence          int64
	PreviousEventHash string
	KeyID             string
	EventHMAC         string
}

// genesisKeyID is the deterministic key_id of the initial audit key. The
// key_id is metadata only (ADR-0014: audit_keys holds metadata, never key
// material — the HMAC key comes from the KeyMaterialSource), so a stable
// well-known identifier is safe and makes concurrent EnsureActiveKey calls on
// a fresh database converge on one row through the primary-key ON CONFLICT
// instead of registering two active keys under different random IDs. Key
// rotation (P7-003) adds successor keys with fresh random IDs.
const genesisKeyID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

// activeKeyQuery is the shared SELECT for the single active audit key.
// Extracted from four duplicated inline copies (P2-013 R3 minor). AppendTx
// appends " FOR UPDATE" on PostgreSQL; all other callers use the bare form.
const activeKeyQuery = "SELECT key_id FROM audit_keys WHERE state = 'active' ORDER BY created_at LIMIT 1"

// EnsureActiveKey returns the key_id of the single active audit key,
// registering the initial key metadata row in audit_keys when none exists.
// The key material itself is provisioned through the KeyMaterialSource under
// the returned key_id; this method only manages the metadata row (ADR-0014:
// audit_keys holds metadata only).
func (a *Appender) EnsureActiveKey(ctx context.Context) (string, error) {
	var keyID string
	err := a.db.QueryRowContext(ctx, a.backend.Rebind(activeKeyQuery)).Scan(&keyID)
	if err == nil {
		return keyID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("audit: read active key: %w", err)
	}
	// No active key: register the genesis key. The deterministic key_id makes
	// the insert idempotent across concurrent first-boot races: the primary
	// key ON CONFLICT keeps exactly one row and every caller re-reads it.
	now := a.now().UTC().Format(time.RFC3339Nano)
	insert := a.backend.Rebind("INSERT INTO audit_keys (key_id, state, created_at) VALUES (?, 'active', ?) ON CONFLICT (key_id) DO NOTHING")
	if _, err := a.db.ExecContext(ctx, insert, genesisKeyID, now); err != nil {
		return "", fmt.Errorf("audit: register audit key: %w", err)
	}
	err = a.db.QueryRowContext(ctx, a.backend.Rebind(activeKeyQuery)).Scan(&keyID)
	if err != nil {
		return "", fmt.Errorf("audit: read active key after register: %w", err)
	}
	return keyID, nil
}

// Append durably appends one event in its own transaction. It is the
// fire-and-forget path for events that do not need to commit atomically with
// a triggering mutation (for example login success/failure); bootstrap and
// recovery use AppendTx instead so the audit event commits in the same
// transaction as the identity mutation (ADR-0018 section 6).
//
// Pool-deadlock prevention (P2-013 round-2 CONFIRMED MAJOR): the active key
// material is pre-loaded into keyCache BEFORE BeginTx. Inside the append
// transaction, a keyMaterial cache miss would call keySource.KeyMaterial —
// which reads through the pool (secrets.Store.Load uses the pool handle, not
// the tx). At MaxOpenConns(1) the tx holds the only connection and the pool
// read blocks until the context deadline, dropping the event. Pre-loading
// outside the tx eliminates the circular wait entirely: by the time AppendTx
// runs, the cache is warm and keyMaterial returns without a pool read. The
// pre-load is best-effort — errors are ignored here and surfaced
// authoritatively by AppendTx inside the tx. A key rotation racing between
// the pre-load read and the tx's FOR UPDATE key read would cause a cache
// miss inside the tx; this cannot occur while only the genesis key exists
// (rotation is P7-003, not yet implemented).
func (a *Appender) Append(ctx context.Context, event Event) (AppendResult, error) {
	a.preloadActiveKeyMaterial(ctx)
	var result AppendResult
	err := contract.WithTx(ctx, a.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		var err error
		result, err = a.AppendTx(txCtx, tx, event)
		return err
	})
	if err != nil {
		return AppendResult{}, err
	}
	return result, nil
}

// preloadActiveKeyMaterial warms the key-material cache for the currently
// active key outside any transaction (P2-013 round-2 CONFIRMED MAJOR). Best-
// effort: every error path returns silently — AppendTx resolves the active
// key authoritatively inside its own transaction and surfaces any failure
// through the normal error return.
func (a *Appender) preloadActiveKeyMaterial(ctx context.Context) {
	var keyID string
	err := a.db.QueryRowContext(ctx, a.backend.Rebind(activeKeyQuery)).Scan(&keyID)
	if err != nil {
		return
	}
	// Warm the cache; the error is deliberately discarded — AppendTx
	// re-resolves and re-loads inside the tx if this pre-load failed.
	_, _ = a.keyMaterial(ctx, keyID)
}

// WarmKeyCache loads the active key's HMAC material into the appender's
// in-process cache outside any transaction (P2-013 R3 MAJOR). Unlike the
// best-effort preloadActiveKeyMaterial used internally by Append, WarmKeyCache
// returns any error — the composition root calls it at startup after
// EnsureActiveKey and key-material provisioning so direct AppendTx callers
// (IdentityBridge.AppendAuditTx in bootstrap/recovery, AccessBridge.
// AppendAccessAuditTx in request-path delegation mutations) never face a
// cold-cache pool read inside a caller-opened transaction.
//
// Why this matters: keyMaterial reads through the pool on cache miss
// (secrets.Store.Load uses the pool handle, not the tx). A direct AppendTx
// caller that opens its own transaction at MaxOpenConns(1) with a cold cache
// deadlocks — the tx holds the only connection and the pool read blocks until
// the context deadline. Warming the cache at startup eliminates this for every
// subsequent AppendTx call. A key rotation (P7-003, not yet implemented) would
// need WarmKeyCache to be called again after the rotation commits.
//
// The composition root should log a warning on failure rather than fail
// startup — the cache self-heals on the first successful Append (which
// pre-loads before opening its own tx).
func (a *Appender) WarmKeyCache(ctx context.Context) error {
	var keyID string
	if err := a.db.QueryRowContext(ctx, a.backend.Rebind(activeKeyQuery)).Scan(&keyID); err != nil {
		return fmt.Errorf("audit: warm key cache: read active key: %w", err)
	}
	if _, err := a.keyMaterial(ctx, keyID); err != nil {
		return fmt.Errorf("audit: warm key cache: load key material for %s: %w", keyID, err)
	}
	return nil
}

// keyMaterial returns the HMAC key material for keyID, memoizing successful
// non-empty loads in keyCache (P2-012 round-1 PERF m1). Only successful,
// non-empty loads are cached: a failed or empty load can be a provisioning
// race — the composition root registers the audit_keys metadata row before
// provisioning the material under audit.KeySecretName(keyID) — and caching
// it would pin the failure for the process lifetime. The returned slice is
// shared between appenders; callers must treat it as read-only.
func (a *Appender) keyMaterial(ctx context.Context, keyID string) ([]byte, error) {
	a.keyCacheMu.RLock()
	material, ok := a.keyCache[keyID]
	a.keyCacheMu.RUnlock()
	if ok {
		return material, nil
	}
	material, err := a.keySource.KeyMaterial(ctx, keyID)
	if err != nil {
		return nil, err
	}
	if len(material) == 0 {
		// Not cached: AppendTx reports the empty material, and a later
		// provisioning fix must be visible to the next append.
		return material, nil
	}
	a.keyCacheMu.Lock()
	a.keyCache[keyID] = material
	a.keyCacheMu.Unlock()
	return material, nil
}

// AppendTx appends one event inside the caller's transaction. The event row
// commits or rolls back with the caller's mutation, which is the atomic
// append the bootstrap/recovery flows require: the minimal durable audit
// append commits before success is returned, and a failure rolls back every
// state change together (ADR-0019 section 3).
//
// Sequence allocation serializes on the active audit_keys row: on PostgreSQL
// the row is locked FOR UPDATE for the duration of the transaction; SQLite
// serializes writers at the database level, so the read-modify-write of the
// chain head is safe without an explicit clause (the same backend-branching
// pattern internal/identity uses for session rotation).
//
// Duration bound (P1-005): the FOR UPDATE lock is held until the caller's
// transaction commits or rolls back, so AppendTx callers MUST keep the
// surrounding transaction short and always bound it with a context deadline.
// A caller that wraps AppendTx in a long-running transaction holds the
// instance-wide append lock for that entire duration and stalls every other
// appender; on PostgreSQL the adapter's lock_timeout default makes the
// waiters fail fast instead of queueing indefinitely, and the fire-and-forget
// IdentityBridge.RecordAudit path additionally bounds each append with its
// own timeout derived from the request context.
//
// Pool-deadlock constraint for direct AppendTx callers (P2-013 R3 MAJOR):
// keyMaterial reads through the pool on cache miss (secrets.Store.Load uses
// the pool handle, not the tx). A caller that opens its own transaction and
// then calls AppendTx at MaxOpenConns(1) with a COLD cache deadlocks — the tx
// holds the only connection and the pool read blocks until the context
// deadline. This affects IdentityBridge.AppendAuditTx (bootstrap/recovery)
// and AccessBridge.AppendAccessAuditTx (request-path delegation mutations
// inside idempotency DoTx). The composition root MUST call WarmKeyCache at
// startup after EnsureActiveKey and key-material provisioning; the Append
// fire-and-forget path pre-loads automatically before opening its own tx.
// Callers opening a tx under pool pressure outside the composition root
// should call WarmKeyCache before BeginTx.
func (a *Appender) AppendTx(ctx context.Context, tx *sql.Tx, event Event) (AppendResult, error) {
	if err := event.validate(); err != nil {
		return AppendResult{}, err
	}
	if event.OccurredAt.IsZero() {
		event.OccurredAt = a.now()
	}

	// Resolve the active key and serialize concurrent appenders on its row.
	keyQuery := activeKeyQuery
	if a.backend == contract.BackendPostgreSQL {
		keyQuery += " FOR UPDATE"
	}
	var keyID string
	if err := tx.QueryRowContext(ctx, a.backend.Rebind(keyQuery)).Scan(&keyID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AppendResult{}, ErrNoActiveKey
		}
		return AppendResult{}, fmt.Errorf("audit: lock active key: %w", err)
	}
	keyMaterial, err := a.keyMaterial(ctx, keyID)
	if err != nil {
		return AppendResult{}, fmt.Errorf("%w: %s: %v", ErrKeyMaterialUnavailable, keyID, err)
	}
	if len(keyMaterial) == 0 {
		return AppendResult{}, fmt.Errorf("%w: %s: empty key material", ErrKeyMaterialUnavailable, keyID)
	}

	// Read the chain head: the highest-sequence event's hash becomes this
	// event's previousEventHash; the genesis hash is 32 zero bytes.
	var (
		nextSequence int64 = 1
		previousHash       = genesisPreviousHash()
	)
	var headSequence sql.NullInt64
	var headHash sql.NullString
	err = tx.QueryRowContext(ctx, a.backend.Rebind(
		"SELECT sequence, event_hmac FROM audit_events ORDER BY sequence DESC LIMIT 1")).Scan(&headSequence, &headHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AppendResult{}, fmt.Errorf("audit: read chain head: %w", err)
	}
	if err == nil && headSequence.Valid {
		nextSequence = headSequence.Int64 + 1
		previousHash = headHash.String
	}

	chain := chainFields{
		Sequence:          nextSequence,
		PreviousEventHash: previousHash,
		KeyID:             keyID,
		Kind:              Kind,
		SchemaVersion:     SchemaVersion,
	}
	canonical, err := event.canonicalHMACInput(chain)
	if err != nil {
		return AppendResult{}, fmt.Errorf("audit: canonicalize event: %w", err)
	}
	eventHMAC, err := computeEventHMAC(keyMaterial, previousHash, canonical)
	if err != nil {
		return AppendResult{}, fmt.Errorf("audit: compute event hmac: %w", err)
	}
	changeCounts, err := event.canonicalChangeCounts()
	if err != nil {
		return AppendResult{}, fmt.Errorf("audit: canonicalize change counts: %w", err)
	}

	insert := a.backend.Rebind(`INSERT INTO audit_events
		(sequence, occurred_at, schema_version, kind, actor_type, actor_id,
		 scope_type, scope_id, action, request_id, correlation_id,
		 idempotency_key, content_revision, structure_revision, change_counts,
		 previous_event_hash, key_id, event_hmac)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err = tx.ExecContext(ctx, insert,
		nextSequence,
		event.OccurredAt.UTC().Format(time.RFC3339Nano),
		strconv.Itoa(SchemaVersion),
		Kind,
		event.ActorType,
		event.ActorID,
		event.ScopeType,
		nullableColumn(event.ScopeID),
		event.Action,
		nullableColumn(event.RequestID),
		nullableColumn(event.CorrelationID),
		nullableColumn(event.IdempotencyKey),
		nullableInt64Column(event.ContentRevision),
		nullableInt64Column(event.StructureRevision),
		changeCounts,
		previousHash,
		keyID,
		eventHMAC,
	)
	if err != nil {
		return AppendResult{}, fmt.Errorf("audit: insert event: %w", err)
	}
	return AppendResult{
		Sequence:          nextSequence,
		PreviousEventHash: previousHash,
		KeyID:             keyID,
		EventHMAC:         eventHMAC,
	}, nil
}

// nullableColumn renders an empty optional string as SQL NULL.
func nullableColumn(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// nullableInt64Column renders a nil revision pointer as SQL NULL.
func nullableInt64Column(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}
