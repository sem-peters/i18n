// Package changefeed generalizes the generic transactional outbox primitive
// (internal/outbox, P4-005) into the durable per-application change feed
// required by RT-002/RT-003/DOM-011/OPS-005 (implementation plan P5-001).
//
// # Scope
//
// The package owns:
//
//   - Application-scoped stream identity: one ordered stream per application
//     (StreamForApplication), so the per-stream sequence is the monotonic
//     per-application realtime replay sequence DOM-011 requires.
//   - Typed event construction for every pre-Phase-6 mutation type:
//     single-value writes, key creation/deletion, bulk upserts, copy, and
//     exact replace each append ordered per-application events in their content
//     transactions (AppendTx), so a rolled-back mutation leaves no event and a
//     committed mutation leaves a durable replay record (RT-003).
//   - Durable replay reads with gap/compaction detection (ReadFrom): a caller
//     replaying from a sequence position can detect when the requested
//     position has been compacted away and must resynchronize from a snapshot
//     (RT-002, OPS-005).
//
// The package embeds no WebSocket or hub policy: post-commit wakeup and relay
// belong to internal/realtime (P5-003), and retention compaction to OPS-005.
// Auto-translation events are added by P6-010.
//
// # Dependencies
//
// The package depends only on the standard library, internal/outbox, and the
// driver-neutral storage contracts in internal/storage/contract, so the same
// code runs unchanged on SQLite and PostgreSQL (ARC-003).
package changefeed

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// Event types for every pre-Phase-6 mutation type (P5-001). The generic
// outbox primitive defines no type constants (ADR-0050); this package owns the
// change-feed policy layer that binds them.
const (
	// EventValueWritten is emitted when a single translation value is written
	// (putTranslationValue) or returned to missing (deleteTranslationValue).
	EventValueWritten = "value-written"
	// EventKeyCreated is emitted when environment-local key presence is
	// created (putTranslationKey, or a putTranslationValue that creates the
	// key presence).
	EventKeyCreated = "key-created"
	// EventKeyDeleted is emitted when environment-local key presence is
	// removed (deleteTranslationKey).
	EventKeyDeleted = "key-deleted"
	// EventBulkUpserted is emitted once per atomic canonical bulk upsert
	// (bulkUpsert) with the batch change counts.
	EventBulkUpserted = "bulk-upserted"
	// EventEnvironmentReplaced is emitted exactly once per copy or exact
	// replace apply (DFF-006); it mirrors the P4-006 event type so existing
	// consumers keep working unchanged.
	EventEnvironmentReplaced = "environment-replaced"
)

// Sentinel errors returned by the feed.
var (
	// ErrCompacted reports that the requested replay position has been
	// compacted away; the caller must resynchronize from a snapshot (RT-002).
	ErrCompacted = errors.New("changefeed: replay position compacted")
	// ErrInvalidStream reports an empty application slug.
	ErrInvalidStream = errors.New("changefeed: invalid application slug")
	// ErrInvalidPosition reports a negative replay position.
	ErrInvalidPosition = errors.New("changefeed: invalid replay position")
)

// StreamForApplication returns the durable change-feed stream identity for one
// application. The application slug is the stream id, so the outbox per-stream
// sequence IS the monotonic per-application realtime replay sequence (DOM-011).
func StreamForApplication(applicationSlug string) (string, error) {
	if strings.TrimSpace(applicationSlug) == "" {
		return "", fmt.Errorf("%w: empty", ErrInvalidStream)
	}
	return applicationSlug, nil
}

// ValueWrittenPayload is the canonical payload of one value-written event.
type ValueWrittenPayload struct {
	Kind                string `json:"kind"`
	EnvironmentSlug     string `json:"environmentSlug"`
	NamespaceSlug       string `json:"namespaceSlug"`
	TranslationKey      string `json:"translationKey"`
	Locale              string `json:"locale"`
	ValueVersion        int64  `json:"valueVersion"`
	ContentRevision     string `json:"contentRevision"`
	StructureRevision   string `json:"structureRevision"`
	Missing             bool   `json:"missing"`
	BaseValueVersion    *int64 `json:"baseValueVersion,omitempty"`
}

// KeyCreatedPayload is the canonical payload of one key-created event.
type KeyCreatedPayload struct {
	Kind              string `json:"kind"`
	EnvironmentSlug   string `json:"environmentSlug"`
	NamespaceSlug     string `json:"namespaceSlug"`
	TranslationKey    string `json:"translationKey"`
	ContentRevision   string `json:"contentRevision"`
	StructureRevision string `json:"structureRevision"`
}

// KeyDeletedPayload is the canonical payload of one key-deleted event.
type KeyDeletedPayload struct {
	Kind              string `json:"kind"`
	EnvironmentSlug   string `json:"environmentSlug"`
	NamespaceSlug     string `json:"namespaceSlug"`
	TranslationKey    string `json:"translationKey"`
	ContentRevision   string `json:"contentRevision"`
	StructureRevision string `json:"structureRevision"`
}

// BulkUpsertedPayload is the canonical payload of one bulk-upserted event.
type BulkUpsertedPayload struct {
	Kind              string `json:"kind"`
	EnvironmentSlug   string `json:"environmentSlug"`
	CreatedValues     int    `json:"createdValues"`
	UpdatedValues     int    `json:"updatedValues"`
	DeletedValues     int    `json:"deletedValues"`
	ContentRevision   string `json:"contentRevision"`
	StructureRevision string `json:"structureRevision"`
}

// EnvironmentReplacedPayload is the canonical payload of one
// environment-replaced event (copy or exact replace apply, DFF-006).
type EnvironmentReplacedPayload struct {
	Kind                string `json:"kind"`
	TargetEnvironment   string `json:"targetEnvironment"`
	SourceEnvironment   string `json:"sourceEnvironment,omitempty"`
	Noop                bool   `json:"noop"`
	CreatedValues       int    `json:"createdValues"`
	UpdatedValues       int    `json:"updatedValues"`
	DeletedValues       int    `json:"deletedValues"`
	ContentRevision     string `json:"contentRevision"`
	StructureRevision   string `json:"structureRevision"`
	ExportStructureHash string `json:"exportStructureHash"`
	ChangeSetHash       string `json:"changeSetHash"`
}

// Feed is the durable per-application change feed. It wraps the generic
// outbox Appender/Reader with application-scoped stream identity and typed
// event construction. The zero value is not usable; construct one with
// NewFeed.
type Feed struct {
	appender *outbox.Appender
	reader   *outbox.Reader
	db       contract.DBTX
	backend  contract.Backend
}

// NewFeed builds the change feed over db for backend.
func NewFeed(db outbox.DB, backend contract.Backend) (*Feed, error) {
	appender, err := outbox.NewAppender(db, backend)
	if err != nil {
		return nil, fmt.Errorf("changefeed: construct outbox appender: %w", err)
	}
	reader, err := outbox.NewReader(db, backend)
	if err != nil {
		return nil, fmt.Errorf("changefeed: construct outbox reader: %w", err)
	}
	return &Feed{appender: appender, reader: reader, db: db, backend: backend}, nil
}

// appendTx marshals payload and appends one typed event inside the caller's
// transaction, returning the assigned per-application sequence.
func (f *Feed) appendTx(ctx context.Context, tx *sql.Tx, applicationSlug, eventType string, payload any) (int64, error) {
	streamID, err := StreamForApplication(applicationSlug)
	if err != nil {
		return 0, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("changefeed: marshal %s payload: %w", eventType, err)
	}
	return f.appender.AppendTx(ctx, tx, outbox.Event{
		StreamID: streamID,
		Type:     eventType,
		Payload:  string(raw),
	})
}

// AppendValueWritten appends one value-written event inside the caller's
// content transaction (RT-003).
func (f *Feed) AppendValueWritten(ctx context.Context, tx *sql.Tx, applicationSlug string, payload ValueWrittenPayload) (int64, error) {
	payload.Kind = EventValueWritten
	return f.appendTx(ctx, tx, applicationSlug, EventValueWritten, payload)
}

// AppendKeyCreated appends one key-created event inside the caller's content
// transaction (RT-003).
func (f *Feed) AppendKeyCreated(ctx context.Context, tx *sql.Tx, applicationSlug string, payload KeyCreatedPayload) (int64, error) {
	payload.Kind = EventKeyCreated
	return f.appendTx(ctx, tx, applicationSlug, EventKeyCreated, payload)
}

// AppendKeyDeleted appends one key-deleted event inside the caller's content
// transaction (RT-003).
func (f *Feed) AppendKeyDeleted(ctx context.Context, tx *sql.Tx, applicationSlug string, payload KeyDeletedPayload) (int64, error) {
	payload.Kind = EventKeyDeleted
	return f.appendTx(ctx, tx, applicationSlug, EventKeyDeleted, payload)
}

// AppendBulkUpserted appends one bulk-upserted event inside the caller's
// content transaction (RT-003).
func (f *Feed) AppendBulkUpserted(ctx context.Context, tx *sql.Tx, applicationSlug string, payload BulkUpsertedPayload) (int64, error) {
	payload.Kind = EventBulkUpserted
	return f.appendTx(ctx, tx, applicationSlug, EventBulkUpserted, payload)
}

// AppendEnvironmentReplaced appends the one environment-replaced event a copy
// or exact replace apply commits in its content transaction (DFF-006, RT-003).
func (f *Feed) AppendEnvironmentReplaced(ctx context.Context, tx *sql.Tx, applicationSlug string, payload EnvironmentReplacedPayload) (int64, error) {
	payload.Kind = EventEnvironmentReplaced
	return f.appendTx(ctx, tx, applicationSlug, EventEnvironmentReplaced, payload)
}

// Event is one durable change-feed event as read back for replay.
type Event struct {
	Sequence   int64
	Type       string
	Payload    string
	OccurredAt time.Time
}

// LatestSequence returns the application's durable change-feed high-water
// mark: the greatest sequence a committed append assigned, or 0 when the
// application has never emitted an event.
func (f *Feed) LatestSequence(ctx context.Context, applicationSlug string) (int64, error) {
	streamID, err := StreamForApplication(applicationSlug)
	if err != nil {
		return 0, err
	}
	return f.reader.LatestSequence(ctx, streamID)
}

// ReadFrom returns up to limit committed events of one application's feed
// with sequence greater than afterSequence, ordered by ascending sequence.
//
// Gap/compaction detection (RT-002, OPS-005): when afterSequence is greater
// than zero but less than the feed's oldest retained sequence, the requested
// position has been compacted away and ErrCompacted is returned — the caller
// must atomically resynchronize from a snapshot rather than replay. A
// afterSequence of zero always replays from the oldest retained event (or
// returns empty when the feed is empty), so a fresh subscriber never sees a
// spurious compaction error.
func (f *Feed) ReadFrom(ctx context.Context, applicationSlug string, afterSequence int64, limit int) ([]Event, error) {
	streamID, err := StreamForApplication(applicationSlug)
	if err != nil {
		return nil, err
	}
	if afterSequence < 0 {
		return nil, fmt.Errorf("%w: %d", ErrInvalidPosition, afterSequence)
	}
	if limit < 1 || limit > outbox.MaxPageSize {
		return nil, fmt.Errorf("%w: %d", outbox.ErrInvalidLimit, limit)
	}

	// Compaction detection: find the oldest retained sequence. When the
	// caller's position is behind it (and non-zero), replay would silently
	// skip committed events, so fail with ErrCompacted instead (RT-002:
	// "If the requested feed position has compacted, perform an atomic
	// snapshot resynchronization").
	if afterSequence > 0 {
		oldest, err := f.oldestSequence(ctx, streamID)
		if err != nil {
			return nil, err
		}
		if oldest > 0 && afterSequence < oldest-1 {
			return nil, fmt.Errorf("%w: position %d, oldest retained %d", ErrCompacted, afterSequence, oldest)
		}
	}

	records, err := f.reader.ReadStream(ctx, streamID, afterSequence, limit)
	if err != nil {
		return nil, err
	}
	events := make([]Event, 0, len(records))
	for _, record := range records {
		events = append(events, Event{
			Sequence:   record.Sequence,
			Type:       record.Type,
			Payload:    record.Payload,
			OccurredAt: record.OccurredAt,
		})
	}
	return events, nil
}

// oldestSequence returns the smallest retained sequence on the stream, or 0
// when the stream has no retained events.
func (f *Feed) oldestSequence(ctx context.Context, streamID string) (int64, error) {
	var nullable sql.NullInt64
	err := f.db.QueryRowContext(ctx, f.backend.Rebind(
		"SELECT MIN(sequence) FROM outbox_events WHERE stream_id = ?"), streamID).Scan(&nullable)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("changefeed: read oldest sequence: %w", err)
	}
	if !nullable.Valid {
		return 0, nil
	}
	return nullable.Int64, nil
}
