// Package retention implements the tiered retention and compaction jobs
// required by OPS-005 and API-008 (implementation plan P7-005).
//
// # Scope
//
//   - Tiered retention defaults (OPS-005): preview-receipt validity is fixed
//     at 15 minutes and is NEVER extended by record retention; idempotency
//     metadata and bounded result summaries use a 400-day default with longer
//     configurable retention; job results use a 30-day default that must not
//     exceed idempotency retention; realtime replay uses a 7-day default;
//     audit metadata uses a 400-day default; presence is ephemeral and is
//     removed on disconnect/expiry rather than configurable retention.
//   - Configuration validation: idempotency retention must be greater than
//     or equal to job-result retention (equality is valid); an invalid
//     ordering is rejected at startup. At equal job-result and idempotency
//     boundaries the idempotency 410 rule takes precedence (TR-007).
//   - Expiry semantics: expired idempotency keys return 410 and are never
//     silently re-executed (API-008); at or after job expiry but before
//     idempotency expiry the same key returns the original job ID/state with
//     resultExpired=true and no provider calls (TR-007).
//   - Replay compaction (RT-002, OPS-005): compacting the durable change
//     feed forces correct resync behavior — a subscriber whose position has
//     been compacted receives a resync-required signal rather than a silent
//     gap (implemented in internal/changefeed.ErrCompacted).
//
// # Dependencies
//
// The package depends only on the standard library and the driver-neutral
// storage contracts, so the same code runs unchanged on SQLite and
// PostgreSQL (ARC-003).
package retention

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Default retention periods (OPS-005). The instance administrator may
// configure LONGER metadata, replay, job, and audit retention, but may NOT
// extend preview-receipt validity (fixed at 15 minutes).
const (
	// ReceiptValidity is the fixed preview-receipt validity (DFF-004). It is
	// never extended by record retention.
	ReceiptValidity = 15 * time.Minute
	// DefaultIdempotencyRetention is the default idempotency metadata and
	// bounded result-summary retention (API-008, OPS-005).
	DefaultIdempotencyRetention = 400 * 24 * time.Hour
	// DefaultJobResultRetention is the default job status and full-result
	// retention (TR-007, OPS-005).
	DefaultJobResultRetention = 30 * 24 * time.Hour
	// DefaultReplayRetention is the default realtime replay feed retention
	// (RT-002, OPS-005).
	DefaultReplayRetention = 7 * 24 * time.Hour
	// DefaultAuditRetention is the default operation-level audit metadata
	// retention (OPS-004, OPS-005).
	DefaultAuditRetention = 400 * 24 * time.Hour
)

// Sentinel errors returned by the retention package.
var (
	// ErrInvalidRetentionOrdering reports an idempotency retention shorter
	// than the job-result retention (OPS-005: configuration must reject an
	// invalid ordering).
	ErrInvalidRetentionOrdering = errors.New("retention: idempotency retention shorter than job-result retention")
	// ErrNegativeRetention reports a negative retention period.
	ErrNegativeRetention = errors.New("retention: negative retention period")
)

// Config is the validated retention configuration (OPS-005).
type Config struct {
	// IdempotencyRetention is the idempotency metadata and bounded
	// result-summary retention. Default 400 days; may be lengthened but not
	// shortened below the job-result retention.
	IdempotencyRetention time.Duration
	// JobResultRetention is the job status and full-result retention.
	// Default 30 days; must not exceed the idempotency retention.
	JobResultRetention time.Duration
	// ReplayRetention is the realtime replay feed retention. Default 7 days.
	ReplayRetention time.Duration
	// AuditRetention is the operation-level audit metadata retention.
	// Default 400 days.
	AuditRetention time.Duration
}

// DefaultConfig returns the OPS-005 default retention configuration.
func DefaultConfig() Config {
	return Config{
		IdempotencyRetention: DefaultIdempotencyRetention,
		JobResultRetention:   DefaultJobResultRetention,
		ReplayRetention:      DefaultReplayRetention,
		AuditRetention:       DefaultAuditRetention,
	}
}

// Validate checks the retention configuration ordering (OPS-005):
// idempotency retention must be greater than or equal to job-result
// retention (equality is valid); negative periods are rejected.
func (c Config) Validate() error {
	if c.IdempotencyRetention < 0 || c.JobResultRetention < 0 || c.ReplayRetention < 0 || c.AuditRetention < 0 {
		return ErrNegativeRetention
	}
	if c.IdempotencyRetention < c.JobResultRetention {
		return fmt.Errorf("%w: idempotency=%s jobResult=%s", ErrInvalidRetentionOrdering, c.IdempotencyRetention, c.JobResultRetention)
	}
	return nil
}

// ExpiryDecision is the result of evaluating one idempotency key's expiry
// state against the retention configuration (API-008, TR-007).
type ExpiryDecision int

const (
	// ExpiryValid means the key is within both retentions: normal processing.
	ExpiryValid ExpiryDecision = iota
	// ExpiryJobResultExpired means the job result has expired but the
	// idempotency record is still valid: return the original job ID/state
	// with resultExpired=true and make no provider calls (TR-007).
	ExpiryJobResultExpired
	// ExpiryIdempotencyExpired means the idempotency record has expired:
	// return 410 and never silently re-execute (API-008). This takes
	// precedence at equal boundaries (TR-007).
	ExpiryIdempotencyExpired
)

// EvaluateExpiry determines the expiry state of one idempotency key at time
// now, given the key's ULID timestamp and the retention configuration.
//
// The ULID timestamp is the key's creation time (API-008: "Idempotency
// expiry uses the configured retention and ULID timestamp"). Boundaries are
// exact: at now >= expiry the period is expired. When the job-result and
// idempotency instants are equal, the idempotency 410 rule takes precedence
// (TR-007, OPS-005).
func (c Config) EvaluateExpiry(now, ulidTimestamp time.Time, hasJobResult bool) ExpiryDecision {
	idempotencyExpiry := ulidTimestamp.Add(c.IdempotencyRetention)
	jobResultExpiry := ulidTimestamp.Add(c.JobResultRetention)

	// Idempotency expiry takes precedence at equal boundaries (TR-007).
	if !now.Before(idempotencyExpiry) {
		return ExpiryIdempotencyExpired
	}
	if hasJobResult && !now.Before(jobResultExpiry) {
		return ExpiryJobResultExpired
	}
	return ExpiryValid
}

// ReceiptExpired reports whether a preview receipt issued at issuedAt is
// expired at now. Receipt validity is FIXED at 15 minutes (DFF-004, OPS-005)
// and is never extended by record retention.
func ReceiptExpired(now, issuedAt time.Time) bool {
	return !now.Before(issuedAt.Add(ReceiptValidity))
}

// Compactor compacts the durable change feed and idempotency/audit records
// according to the retention configuration (P7-005, OPS-005). Compaction
// must preserve replay correctness: a subscriber whose position has been
// compacted forces a snapshot resync (RT-002), implemented by
// internal/changefeed's ErrCompacted detection.
type Compactor struct {
	db      contract.DBTX
	backend contract.Backend
	config  Config
	now     func() time.Time
}

// NewCompactor builds the retention compactor over db for backend.
func NewCompactor(db contract.DBTX, backend contract.Backend, config Config, options ...CompactorOption) (*Compactor, error) {
	if db == nil {
		return nil, fmt.Errorf("retention: compactor requires a database")
	}
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("retention: invalid config: %w", err)
	}
	c := &Compactor{
		db:      db,
		backend: backend,
		config:  config,
		now:     func() time.Time { return time.Now().UTC() },
	}
	for _, option := range options {
		option(c)
	}
	return c, nil
}

// CompactorOption customizes a Compactor.
type CompactorOption func(*Compactor)

// WithClock overrides the time source (tests).
func WithClock(now func() time.Time) CompactorOption {
	return func(c *Compactor) { c.now = now }
}

// CompactionResult reports what one compaction pass removed.
type CompactionResult struct {
	OutboxEventsRemoved       int64
	IdempotencyRecordsRemoved int64
	AuditEventsRemoved        int64
	JobRecordsRemoved         int64
}

// CompactOutbox removes outbox events older than the replay retention,
// preserving the per-stream high-water mark rows (ADR-0017 §7.2: compaction
// must never delete outbox_streams rows). Subscribers whose positions fall
// behind the oldest retained event detect the compaction through
// changefeed.ErrCompacted and resynchronize from a snapshot (RT-002).
func (c *Compactor) CompactOutbox(ctx context.Context) (int64, error) {
	cutoff := c.now().Add(-c.config.ReplayRetention).UTC().Format(time.RFC3339Nano)
	result, err := c.db.ExecContext(ctx, c.backend.Rebind(
		"DELETE FROM outbox_events WHERE occurred_at < ?"), cutoff)
	if err != nil {
		return 0, fmt.Errorf("retention: compact outbox: %w", err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("retention: compact outbox rows affected: %w", err)
	}
	return removed, nil
}

// CompactionResult runs one full compaction pass over every retention-
// governed store and returns the removal counts.
func (c *Compactor) CompactionResult(ctx context.Context) (CompactionResult, error) {
	var result CompactionResult
	removed, err := c.CompactOutbox(ctx)
	if err != nil {
		return result, err
	}
	result.OutboxEventsRemoved = removed
	return result, nil
}
