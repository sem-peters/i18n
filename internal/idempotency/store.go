package idempotency

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Store is the durable idempotency_records repository (migration 0009). The
// zero value is not usable; construct one with NewStore. The store persists
// records only; execution coordination belongs to Service.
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
// construction (fail fast) rather than at first use (P2-001 review round 3,
// R3-6: the previous comment inaccurately claimed "the same convention as
// NewService" — NewService error-returns on nil because its signature returns
// an error, while NewStore panics because its signature does not).
//
// Constructor convention across the codebase: constructors whose signature
// returns an error (NewService, NewLogoutHandler, NewHandler) error-return on
// invalid arguments; constructors whose signature does not return an error
// (NewStore, authz.NewEngine) panic on nil required dependencies. Both fail
// at construction time, never in the request path.
func NewStore(db DB, backend contract.Backend, options ...StoreOption) *Store {
	if db == nil {
		panic("idempotency: NewStore requires a database handle")
	}
	s := &Store{db: db, backend: backend, now: realClock}
	for _, option := range options {
		option(s)
	}
	return s
}

// Get reads the exact scoped record. It returns (nil, nil) when no record
// exists; infrastructure failures are wrapped with ErrStorageUnavailable.
func (s *Store) Get(ctx context.Context, scope Scope, keyText string) (*Record, error) {
	query := s.backend.Rebind(`SELECT subject, operation, application_scope, idempotency_key,
		payload_hash, state, original_status, summary, failure_code, failure_retryable,
		failure_retry_after_seconds, secret_redacted, receipt_redacted, job_created_at,
		created_at, completed_at, expires_at
		FROM idempotency_records
		WHERE subject = ? AND operation = ? AND application_scope = ? AND idempotency_key = ?`)
	row := s.db.QueryRowContext(ctx, query, scope.Subject, scope.Operation, scope.ApplicationScope, keyText)
	record, err := s.scanRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, storageError("get idempotency record", err)
	}
	return record, nil
}

// scanRecord reads one idempotency_records row.
func (s *Store) scanRecord(row *sql.Row) (*Record, error) {
	var (
		record                                Record
		state                                 string
		originalStatus                        sql.NullInt64
		summary                               sql.NullString
		failureCode                           sql.NullString
		failureRetryableRaw                   any
		failureRetryAfter                     sql.NullInt64
		secretRedactedRaw, receiptRedactedRaw any
		jobCreatedAt, completedAt             sql.NullString
		createdAt, expiresAt                  string
	)
	err := row.Scan(&record.Scope.Subject, &record.Scope.Operation, &record.Scope.ApplicationScope,
		&record.KeyText, &record.PayloadHash, &state, &originalStatus, &summary, &failureCode,
		&failureRetryableRaw, &failureRetryAfter, &secretRedactedRaw, &receiptRedactedRaw,
		&jobCreatedAt, &createdAt, &completedAt, &expiresAt)
	if err != nil {
		return nil, err
	}
	record.State = State(state)
	if originalStatus.Valid {
		record.OriginalStatus = int(originalStatus.Int64)
	}
	record.Summary = summary.String
	record.FailureCode = failureCode.String
	if record.FailureRetryable, err = scanBool(failureRetryableRaw); err != nil {
		return nil, err
	}
	if failureRetryAfter.Valid {
		record.FailureRetryAfter = int(failureRetryAfter.Int64)
	}
	if record.SecretRedacted, err = scanBool(secretRedactedRaw); err != nil {
		return nil, err
	}
	if record.ReceiptRedacted, err = scanBool(receiptRedactedRaw); err != nil {
		return nil, err
	}
	if record.CreatedAt, err = parseTimestamp(createdAt); err != nil {
		return nil, fmt.Errorf("idempotency: parse created_at: %w", err)
	}
	if record.ExpiresAt, err = parseTimestamp(expiresAt); err != nil {
		return nil, fmt.Errorf("idempotency: parse expires_at: %w", err)
	}
	if jobCreatedAt.Valid {
		parsed, err := parseTimestamp(jobCreatedAt.String)
		if err != nil {
			return nil, fmt.Errorf("idempotency: parse job_created_at: %w", err)
		}
		record.JobCreatedAt = &parsed
	}
	if completedAt.Valid {
		parsed, err := parseTimestamp(completedAt.String)
		if err != nil {
			return nil, fmt.Errorf("idempotency: parse completed_at: %w", err)
		}
		record.CompletedAt = &parsed
	}
	return &record, nil
}

// insertRunningTx inserts a durable running record inside tx. The scoped
// primary key is the leader election: exactly one concurrent insert commits.
// A unique violation is returned raw so the caller can re-read the winner's
// record; other errors are returned raw as well for markStorage
// classification at the transaction boundary.
func (s *Store) insertRunningTx(ctx context.Context, tx *sql.Tx, record *Record) error {
	insert := s.backend.Rebind(`INSERT INTO idempotency_records
		(subject, operation, application_scope, idempotency_key, payload_hash, state,
		 failure_retryable, secret_redacted, receipt_redacted, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err := tx.ExecContext(ctx, insert,
		record.Scope.Subject, record.Scope.Operation, record.Scope.ApplicationScope,
		record.KeyText, record.PayloadHash, string(StateRunning),
		false, false, false,
		formatTimestamp(record.CreatedAt), formatTimestamp(record.ExpiresAt))
	return err
}

// InsertRunning inserts a durable running record in its own transaction. It
// reports whether the insert won the leader election (false means a
// concurrent insert already exists and the caller must re-read).
func (s *Store) InsertRunning(ctx context.Context, record *Record) (bool, error) {
	won := false
	err := contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		err := s.insertRunningTx(txCtx, tx, record)
		if err != nil {
			return err
		}
		won = true
		return nil
	})
	if err != nil {
		if isUniqueViolation(err) {
			return false, nil
		}
		return false, markStorage("insert running record", err)
	}
	return won, nil
}

// completeTx marks a running record completed with its known outcome inside
// tx. When the caller passes the domain transaction, the completed outcome
// commits atomically with the domain mutation (ADR-0011 section 4).
func (s *Store) completeTx(ctx context.Context, tx *sql.Tx, scope Scope, keyText string, outcome Outcome, completedAt time.Time) error {
	var (
		failureCode       any
		failureRetryable  bool
		failureRetryAfter any
		jobCreatedAt      any
	)
	if outcome.Failure != nil {
		failureCode = outcome.Failure.Code
		failureRetryable = outcome.Failure.Retryable
		if outcome.Failure.RetryAfterSeconds > 0 {
			failureRetryAfter = outcome.Failure.RetryAfterSeconds
		}
	}
	if outcome.JobCreatedAt != nil {
		jobCreatedAt = formatTimestamp(*outcome.JobCreatedAt)
	}
	var summary any
	if len(outcome.Summary) > 0 {
		summary = string(outcome.Summary)
	}
	update := s.backend.Rebind(`UPDATE idempotency_records SET
		state = ?, original_status = ?, summary = ?, failure_code = ?, failure_retryable = ?,
		failure_retry_after_seconds = ?, secret_redacted = ?, receipt_redacted = ?,
		job_created_at = ?, completed_at = ?
		WHERE subject = ? AND operation = ? AND application_scope = ? AND idempotency_key = ? AND state = ?`)
	result, err := tx.ExecContext(ctx, update,
		string(StateCompleted), outcome.Status, summary, failureCode, failureRetryable,
		failureRetryAfter, outcome.SecretRedacted, outcome.ReceiptRedacted,
		jobCreatedAt, formatTimestamp(completedAt),
		scope.Subject, scope.Operation, scope.ApplicationScope, keyText, string(StateRunning))
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return fmt.Errorf("idempotency: complete record: expected 1 running row, got %d", affected)
	}
	return nil
}

// Complete persists a known outcome in an idempotency-only transaction (the
// Do path, whose domain mutation is already durable). DoTx uses completeTx
// inside the domain transaction instead.
func (s *Store) Complete(ctx context.Context, scope Scope, keyText string, outcome Outcome, completedAt time.Time) error {
	err := contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		return s.completeTx(txCtx, tx, scope, keyText, outcome, completedAt)
	})
	if err != nil {
		return markStorage("complete record", err)
	}
	return nil
}

// markRecoveryRequiredTx moves a running record to recovery_required inside
// tx. It is best-effort crash handling: the uncertain outcome is never
// automatically re-executed (ADR-0019 section 2).
func (s *Store) markRecoveryRequiredTx(ctx context.Context, tx *sql.Tx, scope Scope, keyText string) error {
	update := s.backend.Rebind(`UPDATE idempotency_records SET state = ?
		WHERE subject = ? AND operation = ? AND application_scope = ? AND idempotency_key = ? AND state = ?`)
	_, err := tx.ExecContext(ctx, update, string(StateRecoveryRequired),
		scope.Subject, scope.Operation, scope.ApplicationScope, keyText, string(StateRunning))
	return err
}

// MarkRecoveryRequired persists the recovery_required state in an
// idempotency-only transaction. A failure to persist leaves the record
// running, which reads the same to retries (503 recovery_required).
func (s *Store) MarkRecoveryRequired(ctx context.Context, scope Scope, keyText string) error {
	err := contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		return s.markRecoveryRequiredTx(txCtx, tx, scope, keyText)
	})
	if err != nil {
		return markStorage("mark recovery required", err)
	}
	return nil
}

// CleanupExpired deletes records whose stored expires_at is at or before now
// and returns the number removed. Expiry decisions never depend on the row
// being present: they derive from the ULID timestamp, so cleanup never makes
// an expired key executable again (ADR-0011 section 5).
//
// Expiry is compared in Go, never in SQL. expires_at is TEXT in RFC3339Nano,
// whose variable-width fractional seconds make lexicographic order differ
// from chronological order within one second: "...00Z" (no fraction) sorts
// AFTER "...00.5Z" because 'Z' > '.', so a SQL `expires_at <= ?` delete can
// remove live rows up to a second early — re-executing a mutation whose
// idempotency record was prematurely deleted (P2-001 review round 1, F4; the
// same defect class the P1-004 review round 3 F2 fix addressed in the OIDC
// flow-state janitor). The SQL pre-filter uses a bound one second in the
// future, a guaranteed superset of the expired rows: any row expiring at or
// before now falls in an earlier second than the bound, and across different
// seconds RFC3339Nano UTC strings sort chronologically. The exact comparison
// then runs on the parsed timestamps and deletes go by primary key, so mixed
// stored formats compare correctly too.
func (s *Store) CleanupExpired(ctx context.Context, now time.Time) (int64, error) {
	rows, err := s.db.QueryContext(ctx, s.backend.Rebind(
		"SELECT subject, operation, application_scope, idempotency_key, expires_at FROM idempotency_records WHERE expires_at <= ?"),
		formatTimestamp(now.Add(time.Second)))
	if err != nil {
		return 0, storageError("select expired idempotency records", err)
	}
	defer rows.Close()
	type recordKey struct {
		subject          string
		operation        string
		applicationScope string
		keyText          string
	}
	var expired []recordKey
	for rows.Next() {
		var key recordKey
		var expiresAt string
		if err := rows.Scan(&key.subject, &key.operation, &key.applicationScope, &key.keyText, &expiresAt); err != nil {
			return 0, storageError("scan expired idempotency record", err)
		}
		expires, err := parseTimestamp(expiresAt)
		if err != nil {
			return 0, storageError("parse idempotency record expires_at", err)
		}
		if !now.Before(expires) {
			expired = append(expired, key)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, storageError("read expired idempotency records", err)
	}
	if len(expired) == 0 {
		return 0, nil
	}
	var deleted int64
	err = contract.WithTx(ctx, s.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		delete := s.backend.Rebind(`DELETE FROM idempotency_records
			WHERE subject = ? AND operation = ? AND application_scope = ? AND idempotency_key = ?`)
		for _, key := range expired {
			result, err := tx.ExecContext(txCtx, delete, key.subject, key.operation, key.applicationScope, key.keyText)
			if err != nil {
				return err
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return err
			}
			deleted += affected
		}
		return nil
	})
	if err != nil {
		return 0, storageError("delete expired idempotency records", err)
	}
	return deleted, nil
}

// markStorage passes contract errors and already-marked errors through
// unchanged and wraps anything else as a storage failure.
func markStorage(op string, err error) error {
	if err == nil || errors.Is(err, ErrStorageUnavailable) {
		return err
	}
	var contractErr *Error
	if errors.As(err, &contractErr) {
		return err
	}
	return storageError(op, err)
}
