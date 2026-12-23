package outbox

import (
	"context"
	"database/sql"
	"fmt"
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

// Appender appends ordered events to the outbox. The zero value is not
// usable; construct one with NewAppender.
type Appender struct {
	db      DB
	backend contract.Backend
	now     func() time.Time
}

// AppenderOption customizes an Appender.
type AppenderOption func(*Appender)

// WithClock overrides the time source (tests).
func WithClock(now func() time.Time) AppenderOption {
	return func(a *Appender) { a.now = now }
}

// NewAppender builds the appender over db for backend. The appender holds no
// in-memory event state: every append reads and writes only the durable
// outbox tables, so any number of appenders over the same database allocate
// from one shared per-stream high-water mark.
func NewAppender(db DB, backend contract.Backend, options ...AppenderOption) (*Appender, error) {
	if db == nil {
		return nil, fmt.Errorf("outbox: appender requires a database")
	}
	a := &Appender{db: db, backend: backend, now: func() time.Time { return time.Now().UTC() }}
	for _, option := range options {
		option(a)
	}
	return a, nil
}

// AppendTx appends one event inside the caller's transaction and returns the
// assigned per-stream sequence. The event row, the stream high-water mark
// increment, and the caller's own mutation commit or roll back together,
// which is the atomic append RT-003 requires: a rolled-back caller
// transaction leaves no event and consumes no sequence, and a committed one
// leaves a durable replay record readable by any Reader after commit.
//
// Sequence allocation runs entirely on the caller's transaction — the lazy
// stream-row insert, the atomic high-water increment, and the read-back all
// use tx, never the pool — so AppendTx introduces no pool-deadlock class at
// MaxOpenConns(1) (unlike appenders that resolve external key material
// through the pool mid-transaction; see internal/audit's AppendTx notes).
//
// Concurrency: on PostgreSQL the high-water UPDATE takes the stream row lock
// until the transaction ends, serializing concurrent same-stream appenders;
// on SQLite the adapter's immediate transaction lock serializes writers
// database-wide. Either way two committed appenders never receive the same
// sequence, and appends to different streams do not block each other on
// PostgreSQL. ADR-0017 section 7.1's prohibition on read-then-write
// allocators outside the mutation transaction is satisfied by construction:
// the increment and the event insert share the caller's transaction.
//
// Duration bound: the stream row lock is held until the caller's transaction
// commits or rolls back, so callers MUST keep the surrounding transaction
// short and bound it with a context deadline — the same constraint
// internal/audit documents for its AppendTx.
func (a *Appender) AppendTx(ctx context.Context, tx *sql.Tx, event Event) (int64, error) {
	if err := event.validate(); err != nil {
		return 0, err
	}
	if event.OccurredAt.IsZero() {
		event.OccurredAt = a.now()
	}

	// Lazily create the stream's high-water row on its first append. The
	// deterministic primary key makes the insert idempotent across concurrent
	// first appenders (the primary-key ON CONFLICT keeps exactly one row),
	// and the row commits or rolls back with the caller's transaction.
	if _, err := tx.ExecContext(ctx, a.backend.Rebind(
		"INSERT INTO outbox_streams (stream_id, last_sequence) VALUES (?, 0) ON CONFLICT (stream_id) DO NOTHING"),
		event.StreamID); err != nil {
		return 0, fmt.Errorf("outbox: ensure stream: %w", err)
	}

	// Atomically increment the high-water mark inside the caller's
	// transaction. The UPDATE holds the stream row lock (PostgreSQL) or the
	// database write lock (SQLite) until the transaction ends, so the
	// follow-up read-back observes this transaction's own increment and no
	// concurrent appender can interleave an increment between the two
	// statements.
	if _, err := tx.ExecContext(ctx, a.backend.Rebind(
		"UPDATE outbox_streams SET last_sequence = last_sequence + 1 WHERE stream_id = ?"),
		event.StreamID); err != nil {
		return 0, fmt.Errorf("outbox: allocate sequence: %w", err)
	}
	var sequence int64
	if err := tx.QueryRowContext(ctx, a.backend.Rebind(
		"SELECT last_sequence FROM outbox_streams WHERE stream_id = ?"),
		event.StreamID).Scan(&sequence); err != nil {
		return 0, fmt.Errorf("outbox: read allocated sequence: %w", err)
	}

	insert := a.backend.Rebind(`INSERT INTO outbox_events
		(stream_id, sequence, event_type, occurred_at, payload)
		VALUES (?, ?, ?, ?, ?)`)
	if _, err := tx.ExecContext(ctx, insert,
		event.StreamID,
		sequence,
		event.Type,
		event.OccurredAt.UTC().Format(time.RFC3339Nano),
		event.Payload,
	); err != nil {
		return 0, fmt.Errorf("outbox: insert event: %w", err)
	}
	return sequence, nil
}

// Append durably appends one event in its own transaction. It is the
// fire-and-forget path for events that do not need to commit atomically with
// a triggering mutation; features that mutate content use AppendTx inside
// their content transaction instead (RT-003).
func (a *Appender) Append(ctx context.Context, event Event) (int64, error) {
	var sequence int64
	err := contract.WithTx(ctx, a.db, contract.TxOptions{}, func(txCtx context.Context, tx *sql.Tx) error {
		var err error
		sequence, err = a.AppendTx(txCtx, tx, event)
		return err
	})
	if err != nil {
		return 0, err
	}
	return sequence, nil
}
