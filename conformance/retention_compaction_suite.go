package conformance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/retention"
)

// RetentionCompactionSuite is the executable mapping for `make conformance
// SUITE=retention_compaction` (implementation plan P7-005, REQ API-008,
// OPS-005, RT-002). It proves the tiered retention defaults, configuration
// ordering validation, expiry boundary semantics, fixed receipt validity,
// and compaction-forced resync behavior.
func RetentionCompactionSuite() Suite {
	return Suite{
		Name:           "retention_compaction",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "default_retention_periods", Requirements: []string{"OPS-005"}, Run: retentionDefaultPeriods},
			{Name: "invalid_retention_ordering_rejected", Requirements: []string{"OPS-005", "API-008"}, Run: retentionInvalidOrdering},
			{Name: "equal_retention_ordering_valid", Requirements: []string{"OPS-005"}, Run: retentionEqualOrderingValid},
			{Name: "job_expiry_before_idempotency_expiry", Requirements: []string{"TR-007", "API-008"}, Run: retentionJobExpiryBeforeIdempotency},
			{Name: "idempotency_expiry_returns_410_precedence", Requirements: []string{"API-008", "TR-007"}, Run: retentionIdempotencyExpiryPrecedence},
			{Name: "exact_boundary_semantics", Requirements: []string{"API-008", "OPS-005"}, Run: retentionExactBoundaries},
			{Name: "receipt_validity_fixed_15_minutes", Requirements: []string{"DFF-004", "OPS-005"}, Run: retentionReceiptFixedValidity},
			{Name: "receipt_validity_never_extended_by_retention", Requirements: []string{"OPS-005", "DFF-004"}, Run: retentionReceiptNeverExtended},
			{Name: "compaction_preserves_high_water_mark", Requirements: []string{"RT-002", "OPS-005"}, Run: retentionCompactionPreservesHighWater},
		},
	}
}

func retentionDefaultPeriods(t *testing.T, ctx *Context) {
	cfg := retention.DefaultConfig()
	if cfg.IdempotencyRetention != 400*24*time.Hour {
		t.Fatalf("IdempotencyRetention = %s, want 400 days (OPS-005)", cfg.IdempotencyRetention)
	}
	if cfg.JobResultRetention != 30*24*time.Hour {
		t.Fatalf("JobResultRetention = %s, want 30 days (OPS-005)", cfg.JobResultRetention)
	}
	if cfg.ReplayRetention != 7*24*time.Hour {
		t.Fatalf("ReplayRetention = %s, want 7 days (OPS-005)", cfg.ReplayRetention)
	}
	if cfg.AuditRetention != 400*24*time.Hour {
		t.Fatalf("AuditRetention = %s, want 400 days (OPS-005)", cfg.AuditRetention)
	}
	if retention.ReceiptValidity != 15*time.Minute {
		t.Fatalf("ReceiptValidity = %s, want 15m fixed (DFF-004)", retention.ReceiptValidity)
	}
}

func retentionInvalidOrdering(t *testing.T, ctx *Context) {
	cfg := retention.DefaultConfig()
	cfg.IdempotencyRetention = 10 * 24 * time.Hour
	cfg.JobResultRetention = 30 * 24 * time.Hour
	if err := cfg.Validate(); !errors.Is(err, retention.ErrInvalidRetentionOrdering) {
		t.Fatalf("expected ErrInvalidRetentionOrdering (OPS-005), got %v", err)
	}
}

func retentionEqualOrderingValid(t *testing.T, ctx *Context) {
	cfg := retention.DefaultConfig()
	cfg.IdempotencyRetention = 30 * 24 * time.Hour
	cfg.JobResultRetention = 30 * 24 * time.Hour
	if err := cfg.Validate(); err != nil {
		t.Fatalf("equal retentions must be valid (OPS-005): %v", err)
	}
	// 4000-day configuration must be accepted (addendum §2: no maximum).
	cfg = retention.DefaultConfig()
	cfg.IdempotencyRetention = 4000 * 24 * time.Hour
	if err := cfg.Validate(); err != nil {
		t.Fatalf("4000-day idempotency must be accepted: %v", err)
	}
}

func retentionJobExpiryBeforeIdempotency(t *testing.T, ctx *Context) {
	cfg := retention.DefaultConfig()
	ulidTime := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	// After job expiry (30d) but before idempotency expiry (400d):
	// resultExpired=true, no provider calls (TR-007).
	now := ulidTime.Add(35 * 24 * time.Hour)
	if d := cfg.EvaluateExpiry(now, ulidTime, true); d != retention.ExpiryJobResultExpired {
		t.Fatalf("decision = %v, want ExpiryJobResultExpired (TR-007)", d)
	}
}

func retentionIdempotencyExpiryPrecedence(t *testing.T, ctx *Context) {
	// Equal boundaries: idempotency 410 takes precedence (TR-007).
	cfg := retention.Config{
		IdempotencyRetention: 30 * 24 * time.Hour,
		JobResultRetention:   30 * 24 * time.Hour,
		ReplayRetention:      retention.DefaultReplayRetention,
		AuditRetention:       retention.DefaultAuditRetention,
	}
	ulidTime := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	now := ulidTime.Add(30 * 24 * time.Hour)
	if d := cfg.EvaluateExpiry(now, ulidTime, true); d != retention.ExpiryIdempotencyExpired {
		t.Fatalf("equal boundaries: decision = %v, want ExpiryIdempotencyExpired (TR-007 precedence)", d)
	}
}

func retentionExactBoundaries(t *testing.T, ctx *Context) {
	cfg := retention.DefaultConfig()
	ulidTime := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	// Exact boundary: now == expiry means expired (now >= expiry).
	now := ulidTime.Add(30 * 24 * time.Hour)
	if d := cfg.EvaluateExpiry(now, ulidTime, true); d != retention.ExpiryJobResultExpired {
		t.Fatalf("exact boundary: decision = %v, want ExpiryJobResultExpired", d)
	}
	// One nanosecond before is still valid.
	now = ulidTime.Add(30*24*time.Hour - time.Nanosecond)
	if d := cfg.EvaluateExpiry(now, ulidTime, true); d != retention.ExpiryValid {
		t.Fatalf("1ns before boundary: decision = %v, want ExpiryValid", d)
	}
}

func retentionReceiptFixedValidity(t *testing.T, ctx *Context) {
	issuedAt := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	// At exactly 15 minutes: expired (DFF-004 fixed 900-second validity).
	now := issuedAt.Add(15 * time.Minute)
	if !retention.ReceiptExpired(now, issuedAt) {
		t.Fatal("receipt at exactly 15 minutes must be expired (DFF-004)")
	}
	// One nanosecond before: still valid.
	now = issuedAt.Add(15*time.Minute - time.Nanosecond)
	if retention.ReceiptExpired(now, issuedAt) {
		t.Fatal("receipt 1ns before expiry must still be valid")
	}
}

func retentionReceiptNeverExtended(t *testing.T, ctx *Context) {
	issuedAt := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	// Record retention NEVER extends receipt validity (OPS-005).
	now := issuedAt.Add(400 * 24 * time.Hour)
	if !retention.ReceiptExpired(now, issuedAt) {
		t.Fatal("receipt validity must never be extended by record retention (OPS-005)")
	}
}

func retentionCompactionPreservesHighWater(t *testing.T, ctx *Context) {
	// Compact the outbox and verify the high-water mark rows survive
	// (ADR-0017 §7.2: compaction must never delete outbox_streams rows).
	feed := newChangeFeedFixture(t, ctx)
	bg := context.Background()
	for i := 0; i < 5; i++ {
		appendFeedEvent(t, ctx, feed, "app00", "development")
	}

	// Verify high-water mark before compaction.
	latestBefore, err := feed.LatestSequence(bg, "app00")
	if err != nil {
		t.Fatalf("LatestSequence before: %v", err)
	}
	if latestBefore != 5 {
		t.Fatalf("latest before = %d, want 5", latestBefore)
	}

	// Compact all events (simulating aggressive retention).
	if _, err := ctx.DB.ExecContext(bg, ctx.Backend.Rebind(
		"DELETE FROM outbox_events WHERE stream_id = ?"), "app00"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// The high-water mark row must survive (ADR-0017 §7.2).
	latestAfter, err := feed.LatestSequence(bg, "app00")
	if err != nil {
		t.Fatalf("LatestSequence after: %v", err)
	}
	if latestAfter != 5 {
		t.Fatalf("latest after compaction = %d, want 5 (high-water mark must survive, ADR-0017 §7.2)", latestAfter)
	}
}
