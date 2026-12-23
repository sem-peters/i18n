package receipts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Store is the durable receipt_records repository (migration 0017). The zero
// value is not usable; construct one with NewStore. The store persists
// records only; issuance and validation coordination belongs to Service.
type Store struct {
	db      DB
	backend contract.Backend
	now     func() time.Time
}

// StoreOption customizes a Store.
type StoreOption func(*Store)

// WithClock overrides the time source (tests).
func WithClock(now func() time.Time) StoreOption {
	return func(s *Store) {
		if now != nil {
			s.now = now
		}
	}
}

// NewStore builds the repository over db for backend. A nil db panics at
// construction (fail fast), matching the NewStore convention across the
// codebase (internal/idempotency, authz.NewEngine).
func NewStore(db DB, backend contract.Backend, options ...StoreOption) *Store {
	if db == nil {
		panic("receipts: NewStore requires a database handle")
	}
	s := &Store{db: db, backend: backend, now: realClock}
	for _, option := range options {
		option(s)
	}
	return s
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

// GetByHash reads the receipt record for one stored token hash. It returns
// (nil, nil) when no record exists; infrastructure failures are wrapped with
// ErrStorageUnavailable.
func (s *Store) GetByHash(ctx context.Context, tokenHash string) (*Record, error) {
	query := s.backend.Rebind(`SELECT token_hash, operation, application_slug,
		target_environment, source_environment, scope_namespaces, scope_locales,
		target_content_revision, source_content_revision, namespace_content_revisions,
		structure_revision, desired_payload_hash, change_set_hash, change_counts,
		issued_at, expires_at, consumed_at
		FROM receipt_records WHERE token_hash = ?`)
	row := s.db.QueryRowContext(ctx, query, tokenHash)
	record, err := s.scanRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, storageError("get receipt record", err)
	}
	return record, nil
}

// scanRecord reads one receipt_records row.
func (s *Store) scanRecord(row *sql.Row) (*Record, error) {
	var (
		record           Record
		sourceEnv        sql.NullString
		sourceRevision   sql.NullString
		desiredHash      sql.NullString
		consumedAt       sql.NullString
		scopeNamespaces  string
		scopeLocales     string
		nsRevisions      string
		changeCounts     string
		issuedAt         string
		expiresAt        string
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
	if affected != 1 {
		return fmt.Errorf("receipts: mark consumed: expected 1 unconsumed row, got %d", affected)
	}
	return nil
}

// CleanupExpired deletes receipt records whose stored expires_at is at or
// before the given retention horizon and returns the number removed. The
// horizon is the API-008 retention boundary (400 days default), NOT the
// 15-minute validity: bounded metadata may be retained longer than validity,
// but retention never extends validity (ADR-0016). Expiry decisions at
// apply time never depend on the row being present: they derive from the
// stored issued_at/expires_at, so cleanup never makes an expired receipt
// usable again.
func (s *Store) CleanupExpired(ctx context.Context, retentionHorizon time.Time) (int64, error) {
	result, err := s.db.ExecContext(ctx, s.backend.Rebind(
		"DELETE FROM receipt_records WHERE expires_at <= ?"),
		formatTimestamp(retentionHorizon))
	if err != nil {
		return 0, storageError("delete expired receipt records", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, storageError("delete expired receipt records", err)
	}
	return deleted, nil
}
