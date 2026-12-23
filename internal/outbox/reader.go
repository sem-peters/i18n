package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Reader reads the durable outbox feed for replay. It holds no in-memory
// state: every read queries the committed outbox tables, so a fresh Reader
// over the same database observes exactly what any writer committed,
// including after a restart (RT-003 restart recovery).
type Reader struct {
	db      contract.DBTX
	backend contract.Backend
}

// NewReader builds the reader over db for backend.
func NewReader(db contract.DBTX, backend contract.Backend) (*Reader, error) {
	if db == nil {
		return nil, fmt.Errorf("outbox: reader requires a database")
	}
	return &Reader{db: db, backend: backend}, nil
}

// ReadStream returns up to limit committed events of one stream with
// sequence greater than afterSequence, ordered by ascending sequence. It is
// the reconnect-replay read (RT-002/RT-003): a caller that last saw
// afterSequence pages forward with the returned records' sequences until a
// page returns fewer than limit records. afterSequence must be >= 0 and
// limit must be within [1, MaxPageSize].
func (r *Reader) ReadStream(ctx context.Context, streamID string, afterSequence int64, limit int) ([]Record, error) {
	if strings.TrimSpace(streamID) == "" {
		return nil, fmt.Errorf("%w: empty", ErrInvalidStream)
	}
	if afterSequence < 0 {
		return nil, fmt.Errorf("%w: %d", ErrInvalidPosition, afterSequence)
	}
	if limit < 1 || limit > MaxPageSize {
		return nil, fmt.Errorf("%w: %d (must be within [1, %d])", ErrInvalidLimit, limit, MaxPageSize)
	}
	rows, err := r.db.QueryContext(ctx, r.backend.Rebind(`SELECT stream_id, sequence, event_type, occurred_at, payload
		FROM outbox_events WHERE stream_id = ? AND sequence > ? ORDER BY sequence ASC LIMIT ?`),
		streamID, afterSequence, limit)
	if err != nil {
		return nil, fmt.Errorf("outbox: read stream: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var records []Record
	for rows.Next() {
		var (
			record Record
			ended  string
		)
		if err := rows.Scan(&record.StreamID, &record.Sequence, &record.Type, &ended, &record.Payload); err != nil {
			return nil, fmt.Errorf("outbox: scan stream record: %w", err)
		}
		parsed, err := time.Parse(time.RFC3339Nano, ended)
		if err != nil {
			return nil, fmt.Errorf("outbox: parse occurred_at of sequence %d: %w", record.Sequence, err)
		}
		record.OccurredAt = parsed
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("outbox: read stream: %w", err)
	}
	return records, nil
}

// LatestSequence returns the stream's durable high-water mark: the greatest
// sequence a committed append assigned on this stream, or 0 when the stream
// has never been appended to. Relay and polling recovery (P5-003) compare
// this mark against a consumer's last-seen position to detect missed
// wakeups without reading the events themselves.
func (r *Reader) LatestSequence(ctx context.Context, streamID string) (int64, error) {
	if strings.TrimSpace(streamID) == "" {
		return 0, fmt.Errorf("%w: empty", ErrInvalidStream)
	}
	var sequence int64
	err := r.db.QueryRowContext(ctx, r.backend.Rebind(
		"SELECT last_sequence FROM outbox_streams WHERE stream_id = ?"), streamID).Scan(&sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("outbox: read stream high-water mark: %w", err)
	}
	return sequence, nil
}
