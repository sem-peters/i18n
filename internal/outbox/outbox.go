// Package outbox implements the generic transactional outbox / change-feed
// primitive (implementation plan P4-005; requirement RT-003) over the outbox
// foundation tables from production migration 0016 (outbox_streams,
// outbox_events).
//
// # Scope
//
// The package owns:
//
//   - Atomic append inside the caller's database transaction (AppendTx): the
//     event row and its per-stream sequence allocation commit or roll back
//     together with the caller's mutation, so a committed mutation always
//     leaves a durable replay record and a rolled-back mutation leaves none
//     (RT-003).
//   - Per-stream ordered sequence allocation from the outbox_streams
//     high-water mark, atomic inside the caller's transaction (ADR-0017
//     section 7.1: allocation must be atomic in the same transaction as the
//     mutation; a read-then-write allocator outside the transaction is
//     prohibited). Committed sequences are unique, monotonic, and gap-free
//     per stream on both backends.
//   - Durable replay reads over the committed feed (Reader.ReadStream,
//     Reader.LatestSequence) with a bounded page size.
//
// The package deliberately embeds NO feature policy. Stream identity, event
// type, and payload are caller-defined and opaque: the primitive stores and
// replays them verbatim, defines no event-type constants or closed sets, and
// knows nothing about copy planning, environment replacement, applications,
// or environments (ADR-0050). Post-commit hub wakeup and relay belong to
// P5-003, per-feature event emission to P4-006/P5-001, and retention
// compaction to OPS-005 — which must never delete outbox_streams high-water
// rows (ADR-0017 section 7.2).
//
// # Dependencies
//
// The package depends only on the standard library and the driver-neutral
// storage contracts in internal/storage/contract — the same dependency shape
// as the internal/audit appender (ADR-0002). It imports no concrete adapter,
// no driver, and no domain or service package, so the same code runs
// unchanged on SQLite and PostgreSQL (ARC-003).
package outbox

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Sentinel errors returned by the appender and reader.
var (
	// ErrInvalidEvent reports an event that fails required-field validation
	// before append (empty stream id or event type).
	ErrInvalidEvent = errors.New("outbox: invalid event")
	// ErrInvalidStream reports a read against an empty stream id.
	ErrInvalidStream = errors.New("outbox: invalid stream id")
	// ErrInvalidPosition reports a negative replay position.
	ErrInvalidPosition = errors.New("outbox: invalid replay position")
	// ErrInvalidLimit reports a page limit outside [1, MaxPageSize].
	ErrInvalidLimit = errors.New("outbox: invalid page limit")
)

// MaxPageSize bounds one replay read so a caller cannot issue an unbounded
// feed scan (RT-002's bounded change feed). Larger result sets are paged
// through repeatedly with the returned last sequence as the next position.
const MaxPageSize = 1000

// Event is one caller-defined outbox event to append. StreamID, Type, and
// Payload are opaque to the primitive: it stores and replays them verbatim
// and assigns the per-stream sequence. The zero value is invalid.
type Event struct {
	// StreamID is the caller-defined ordered stream (partition) the event
	// belongs to — for example an application slug once a feature binds one.
	// Required: must be non-empty after trimming.
	StreamID string
	// Type is the caller-defined event type. Required: must be non-empty
	// after trimming. The primitive defines no type constants and validates
	// no closed set.
	Type string
	// Payload is the opaque event payload (typically canonical JSON). It is
	// stored and replayed verbatim; the primitive never parses, validates,
	// or interprets it. May be empty.
	Payload string
	// OccurredAt is the event time; the Appender stamps it from its clock
	// when zero.
	OccurredAt time.Time
}

// validate rejects events missing their required caller-defined fields.
func (e Event) validate() error {
	if strings.TrimSpace(e.StreamID) == "" {
		return fmt.Errorf("%w: empty stream id", ErrInvalidEvent)
	}
	if strings.TrimSpace(e.Type) == "" {
		return fmt.Errorf("%w: empty event type", ErrInvalidEvent)
	}
	return nil
}

// Record is one durable outbox row as read back for replay. Sequence is the
// per-stream sequence assigned at append time.
type Record struct {
	StreamID   string
	Sequence   int64
	Type       string
	Payload    string
	OccurredAt time.Time
}
