package receipts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Store is the durable receipt_records repository (migration 0017). The zero
// value is not usable; construct one with NewStore. The store persists
// records only; issuance and validation coordination belongs to Service.
//
// Every timestamp arrives as a parameter; the store carries no clock state.
type Store struct {
	db      DB
	backend contract.Backend
}

// NewStore builds the repository over db for backend. A nil db panics at
// construction (fail fast), matching the NewStore convention across the
// codebase (internal/idempotency, authz.NewEngine).
func NewStore(db DB, backend contract.Backend) *Store {
	if db == nil {
		panic("receipts: NewStore requires a database handle")
	}
	return &Store{db: db, backend: backend}
}

// serializeStringList encodes a string slice as a canonical JSON array for
// storage in a TEXT column.
func serializeStringList(values []string) string {
	encoded, _ := json.Marshal(values)
	return string(encoded)
}

// parseStringList decodes a stored canonical JSON array.
func parseStringList(raw string) ([]string, error) {
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, fmt.Errorf("receipts: parse string list: %w", err)
	}
	return values, nil
}

// serializeStringMap encodes a string map as a canonical JSON object for
// storage in a TEXT column.
func serializeStringMap(values map[string]string) string {
	encoded, _ := json.Marshal(values)
	return string(encoded)
}

// parseStringMap decodes a stored canonical JSON object.
func parseStringMap(raw string) (map[string]string, error) {
	values := make(map[string]string)
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, fmt.Errorf("receipts: parse string map: %w", err)
	}
	return values, nil
}

// serializeChangeCounts encodes the bounded change counts as canonical JSON.
func serializeChangeCounts(counts ChangeCounts) string {
	encoded, _ := json.Marshal(counts)
	return string(encoded)
}

// parseChangeCounts decodes stored bounded change counts.
func parseChangeCounts(raw string) (ChangeCounts, error) {
	var counts ChangeCounts
	if err := json.Unmarshal([]byte(raw), &counts); err != nil {
		return ChangeCounts{}, fmt.Errorf("receipts: parse change counts: %w", err)
	}
	return counts, nil
}

// getByHash reads the receipt record for one stored token hash through q
// (the database handle or a transaction). It returns (nil, nil) when no
// record exists; infrastructure failures are wrapped with
// ErrStorageUnavailable.
func (s *Store) getByHash(ctx context.Context, q contract.DBTX, tokenHash string) (*Record, error) {
	query := s.backend.Rebind(`SELECT token_hash, operation, application_slug,
		target_environment, source_environment, scope_namespaces, scope_locales,
		target_content_revision, source_content_revision, namespace_content_revisions,
		structure_revision, desired_payload_hash, change_set_hash, change_counts,
		issued_at, expires_at, consumed_at
		FROM receipt_records WHERE token_hash = ?`)
	row := q.QueryRowContext(ctx, query, tokenHash)
	record, err := s.scanRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, storageError("get receipt record", err)
	}
	return record, nil
}

// GetByHash reads the receipt record for one stored token hash OUTSIDE any
// transaction. It is used by the read-only, non-authorizing paths
// (Service.Check, Service.Lookup); the consuming validation uses
// GetByHashTx so the whole check/consume sequence runs inside the apply
// transaction (ADR-0053).
func (s *Store) GetByHash(ctx context.Context, tokenHash string) (*Record, error) {
	return s.getByHash(ctx, s.db, tokenHash)
}

// GetByHashTx reads the receipt record for one stored token hash INSIDE tx.
// The consuming validation reads through the apply transaction so a
// concurrent consumer is serialized by the database instead of being
// observed through a stale outside-the-tx read.
func (s *Store) GetByHashTx(ctx context.Context, tx *sql.Tx, tokenHash string) (*Record, error) {
	return s.getByHash(ctx, tx, tokenHash)
}

// scanRecord reads one receipt_records row.
func (s *Store) scanRecord(row *sql.Row) (*Record, error) {
	var (
		record          Record
		sourceEnv       sql.NullString
		sourceRevision  sql.NullString
		desiredHash     sql.NullString
		consumedAt      sql.NullString
		scopeNamespaces string
		scopeLocales    string
		nsRevisions     string
		changeCounts    string
		issuedAt        string
		expiresAt       string
	)
	err := row.Scan(&record.TokenHash, &record.Binding.Operation,
		&record.Binding.ApplicationSlug, &record.Binding.TargetEnvironment,
		&sourceEnv, &scopeNamespaces, &scopeLocales,
		&record.Binding.TargetContentRevision, &sourceRevision, &nsRevisions,
		&record.Binding.StructureRevision, &desiredHash,
		&record.Binding.ChangeSetHash, &changeCounts,
		&issuedAt, &expiresAt, &consumedAt)
	if err != nil {
		return nil, err
	}
	if sourceEnv.Valid {
		record.Binding.SourceEnvironment = sourceEnv.String
	}
	if sourceRevision.Valid {
		record.Binding.SourceContentRevision = sourceRevision.String
	}
	if desiredHash.Valid {
		record.Binding.DesiredPayloadHash = desiredHash.String
	}
	if record.Binding.ScopeNamespaces, err = parseStringList(scopeNamespaces); err != nil {
		return nil, err
	}
	if record.Binding.ScopeLocales, err = parseStringList(scopeLocales); err != nil {
		return nil, err
	}
	if record.Binding.NamespaceContentRevisions, err = parseStringMap(nsRevisions); err != nil {
		return nil, err
	}
	if record.Binding.ChangeCounts, err = parseChangeCounts(changeCounts); err != nil {
		return nil, err
	}
	if record.IssuedAt, err = parseTimestamp(issuedAt); err != nil {
		return nil, fmt.Errorf("receipts: parse issued_at: %w", err)
	}
	if record.ExpiresAt, err = parseTimestamp(expiresAt); err != nil {
		return nil, fmt.Errorf("receipts: parse expires_at: %w", err)
	}
	if consumedAt.Valid {
		parsed, err := parseTimestamp(consumedAt.String)
		if err != nil {
			return nil, fmt.Errorf("receipts: parse consumed_at: %w", err)
		}
		record.ConsumedAt = &parsed
	}
	return &record, nil
}

// InsertTx inserts a new receipt record inside tx. The token hash primary
// key is the uniqueness boundary: a duplicate hash is a storage failure.
func (s *Store) InsertTx(ctx context.Context, tx *sql.Tx, record *Record) error {
	var sourceEnv, sourceRevision, desiredHash any
	if record.Binding.SourceEnvironment != "" {
		sourceEnv = record.Binding.SourceEnvironment
	}
	if record.Binding.SourceContentRevision != "" {
		sourceRevision = record.Binding.SourceContentRevision
	}
	if record.Binding.DesiredPayloadHash != "" {
		desiredHash = record.Binding.DesiredPayloadHash
	}
	insert := s.backend.Rebind(`INSERT INTO receipt_records
		(token_hash, operation, application_slug, target_environment,
		 source_environment, scope_namespaces, scope_locales,
		 target_content_revision, source_content_revision,
		 namespace_content_revisions, structure_revision,
		 desired_payload_hash, change_set_hash, change_counts,
		 issued_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err := tx.ExecContext(ctx, insert,
		record.TokenHash, record.Binding.Operation, record.Binding.ApplicationSlug,
		record.Binding.TargetEnvironment, sourceEnv,
		serializeStringList(record.Binding.ScopeNamespaces),
		serializeStringList(record.Binding.ScopeLocales),
		record.Binding.TargetContentRevision, sourceRevision,
		serializeStringMap(record.Binding.NamespaceContentRevisions),
		record.Binding.StructureRevision, desiredHash,
		record.Binding.ChangeSetHash, serializeChangeCounts(record.Binding.ChangeCounts),
		formatTimestamp(record.IssuedAt), formatTimestamp(record.ExpiresAt))
	return err
}

// Insert persists a new receipt record in its own transaction.
func (s *Store) Insert(ctx context.Context, record *Record) error {
	err := contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		return s.InsertTx(txCtx, tx, record)
	})
	if err != nil {
		return storageError("insert receipt record", err)
	}
	return nil
}

// MarkConsumedTx marks a receipt consumed inside tx. The consumed_at
// timestamp records that a completed apply used this receipt; a subsequent
// first-time apply presenting the same token is rejected 409 receipt_stale.
// A completed API-008 retry replays through the idempotency primitive before
// ever reaching this check (ADR-0011 section 3 step 4).
//
// The UPDATE is conditional (consumed_at IS NULL), so it is the
// serialization point of concurrent consumers: exactly one wins. A loser
// (0 rows affected — a concurrent transaction consumed the receipt first)
// gets an error wrapping ErrAlreadyConsumed, which Service.Validate maps to
// 409 receipt_stale instead of a 500 storage error (ADR-0053).
func (s *Store) MarkConsumedTx(ctx context.Context, tx *sql.Tx, tokenHash string, consumedAt time.Time) error {
	update := s.backend.Rebind(`UPDATE receipt_records SET consumed_at = ?
		WHERE token_hash = ? AND consumed_at IS NULL`)
	result, err := tx.ExecContext(ctx, update, formatTimestamp(consumedAt), tokenHash)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return fmt.Errorf("%w: mark consumed: concurrent consumer won the race", ErrAlreadyConsumed)
	}
	if affected != 1 {
		return fmt.Errorf("receipts: mark consumed: expected at most 1 unconsumed row, got %d", affected)
	}
	return nil
}

// cleanupBatchSize bounds one cleanup batch: each keyset page scans at most
// this many candidate rows and each batch transaction deletes at most this
// many rows, so no single DELETE holds the writer lock for the whole
// backlog. It also bounds the IN-list placeholder count of one set-based
// DELETE (500 is far below every backend's variable limit).
const cleanupBatchSize = 500

// CleanupExpired deletes receipt records whose stored expires_at is at or
// before the given retention horizon and returns the number removed. The
// horizon is the API-008 retention boundary (400 days default), NOT the
// 15-minute validity: bounded metadata may be retained longer than validity,
// but retention never extends validity (ADR-0016). Expiry decisions at
// apply time never depend on the row being present: they derive from the
// stored issued_at/expires_at, so cleanup never makes an expired receipt
// usable again.
//
// Expiry is compared in Go, never in SQL. expires_at is TEXT in RFC3339Nano,
// whose variable-width fractional seconds make lexicographic order differ
// from chronological order within one second: "...05.5Z" sorts BEFORE
// "...05Z" because '.' < 'Z', so a SQL `expires_at <= ?` delete can remove
// live rows up to a second early or retain expired ones. The SQL pre-filter
// uses a bound one second in the future, a guaranteed superset of the expired
// rows: any row expiring at or before the horizon falls in an earlier second
// than the bound, and across different seconds RFC3339Nano UTC strings sort
// chronologically (the same pattern internal/idempotency/store.go documents).
// The exact comparison then runs on the parsed timestamps and deletes go by
// primary key in bounded keyset batches, so mixed stored formats compare
// correctly and the writer lock is held only per batch.
//
// Each batch is deleted with ONE set-based statement — a single
// `DELETE ... WHERE token_hash IN (...)` over the exact primary keys the Go
// comparison selected — not one statement per row (coordinator ruling R-P,
// recorded in ADR-0053). The batch's row count is accumulated batch-local
// and merged into the returned total only after that batch's transaction
// commits, so a rolled-back batch never inflates the returned count.
func (s *Store) CleanupExpired(ctx context.Context, retentionHorizon time.Time) (int64, error) {
	var deleted int64
	lastTokenHash := ""
	for {
		// Keyset page over the superset pre-filter: rows are scanned in
		// token_hash order, at most cleanupBatchSize per page, resuming
		// after the last scanned hash (never an OFFSET).
		rows, err := s.db.QueryContext(ctx, s.backend.Rebind(
			`SELECT token_hash, expires_at FROM receipt_records
				WHERE expires_at <= ? AND token_hash > ? ORDER BY token_hash LIMIT ?`),
			formatTimestamp(retentionHorizon.Add(time.Second)), lastTokenHash, cleanupBatchSize)
		if err != nil {
			return deleted, storageError("select expired receipt records", err)
		}
		type candidate struct {
			tokenHash string
			expiresAt string
		}
		var batch []candidate
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.tokenHash, &c.expiresAt); err != nil {
				rows.Close()
				return deleted, storageError("scan expired receipt record", err)
			}
			batch = append(batch, c)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return deleted, storageError("read expired receipt records", err)
		}
		rows.Close()
		if len(batch) == 0 {
			return deleted, nil
		}
		lastTokenHash = batch[len(batch)-1].tokenHash
		// Exact expiry comparison in Go on the parsed timestamps.
		var expired []string
		for _, c := range batch {
			expires, err := parseTimestamp(c.expiresAt)
			if err != nil {
				return deleted, storageError("parse receipt record expires_at", err)
			}
			if !retentionHorizon.Before(expires) {
				expired = append(expired, c.tokenHash)
			}
		}
		if len(expired) > 0 {
			// One bounded transaction per batch holding ONE set-based
			// DELETE, so the writer lock is never held for the whole
			// backlog. The count merges only after the commit succeeds.
			batchDeleted, err := s.deleteBatch(ctx, expired)
			if err != nil {
				return deleted, storageError("delete expired receipt records", err)
			}
			deleted += batchDeleted
		}
		if len(batch) < cleanupBatchSize {
			// Last page of the pre-filter.
			return deleted, nil
		}
	}
}

// deleteBatch removes one batch of receipt rows in a single set-based
// DELETE statement inside one bounded transaction and returns the number of
// rows it removed. The count is batch-local: on any failure the transaction
// rolls back and the caller reports only previously committed batches, so a
// rolled-back batch never inflates the returned total (coordinator ruling
// R-P, recorded in ADR-0053).
func (s *Store) deleteBatch(ctx context.Context, tokenHashes []string) (int64, error) {
	var deleted int64
	err := contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		placeholders := make([]string, len(tokenHashes))
		args := make([]any, len(tokenHashes))
		for i, tokenHash := range tokenHashes {
			placeholders[i] = "?"
			args[i] = tokenHash
		}
		delete := s.backend.Rebind("DELETE FROM receipt_records WHERE token_hash IN (" + strings.Join(placeholders, ",") + ")")
		result, err := tx.ExecContext(txCtx, delete, args...)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		deleted = affected
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}
