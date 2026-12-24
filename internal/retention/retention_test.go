package retention

import (
	"errors"
	"testing"
	"time"
)

func TestDefaultConfig(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	if cfg.IdempotencyRetention != 400*24*time.Hour {
		t.Fatalf("IdempotencyRetention = %s, want 400 days", cfg.IdempotencyRetention)
	}
	if cfg.JobResultRetention != 30*24*time.Hour {
		t.Fatalf("JobResultRetention = %s, want 30 days", cfg.JobResultRetention)
	}
	if cfg.ReplayRetention != 7*24*time.Hour {
		t.Fatalf("ReplayRetention = %s, want 7 days", cfg.ReplayRetention)
	}
	if cfg.AuditRetention != 400*24*time.Hour {
		t.Fatalf("AuditRetention = %s, want 400 days", cfg.AuditRetention)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config should be valid: %v", err)
	}
}

func TestConfigValidateOrdering(t *testing.T) {
	t.Parallel()
	// Idempotency shorter than job-result is rejected (OPS-005).
	cfg := DefaultConfig()
	cfg.IdempotencyRetention = 10 * 24 * time.Hour
	cfg.JobResultRetention = 30 * 24 * time.Hour
	if err := cfg.Validate(); !errors.Is(err, ErrInvalidRetentionOrdering) {
		t.Fatalf("expected ErrInvalidRetentionOrdering, got %v", err)
	}

	// Equality is valid (OPS-005: "equality is valid").
	cfg = DefaultConfig()
	cfg.IdempotencyRetention = 30 * 24 * time.Hour
	cfg.JobResultRetention = 30 * 24 * time.Hour
	if err := cfg.Validate(); err != nil {
		t.Fatalf("equal retentions should be valid: %v", err)
	}

	// Longer idempotency is valid (configuration may only lengthen).
	cfg = DefaultConfig()
	cfg.IdempotencyRetention = 4000 * 24 * time.Hour
	if err := cfg.Validate(); err != nil {
		t.Fatalf("4000-day idempotency should be valid (addendum §2: no maximum): %v", err)
	}

	// Negative periods are rejected.
	cfg = DefaultConfig()
	cfg.ReplayRetention = -time.Hour
	if err := cfg.Validate(); !errors.Is(err, ErrNegativeRetention) {
		t.Fatalf("expected ErrNegativeRetention, got %v", err)
	}
}

func TestEvaluateExpiry(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	ulidTime := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	// Within both retentions: valid.
	now := ulidTime.Add(10 * 24 * time.Hour)
	if d := cfg.EvaluateExpiry(now, ulidTime, true); d != ExpiryValid {
		t.Fatalf("within retentions: decision = %v, want ExpiryValid", d)
	}

	// After job-result expiry (30d) but before idempotency expiry (400d):
	// resultExpired=true, no provider calls (TR-007).
	now = ulidTime.Add(35 * 24 * time.Hour)
	if d := cfg.EvaluateExpiry(now, ulidTime, true); d != ExpiryJobResultExpired {
		t.Fatalf("after job expiry: decision = %v, want ExpiryJobResultExpired", d)
	}

	// At or after idempotency expiry (400d): 410, never re-execute (API-008).
	now = ulidTime.Add(400 * 24 * time.Hour)
	if d := cfg.EvaluateExpiry(now, ulidTime, true); d != ExpiryIdempotencyExpired {
		t.Fatalf("at idempotency expiry: decision = %v, want ExpiryIdempotencyExpired", d)
	}
	now = ulidTime.Add(401 * 24 * time.Hour)
	if d := cfg.EvaluateExpiry(now, ulidTime, true); d != ExpiryIdempotencyExpired {
		t.Fatalf("after idempotency expiry: decision = %v, want ExpiryIdempotencyExpired", d)
	}

	// Equal boundaries: idempotency 410 takes precedence (TR-007).
	equalCfg := Config{
		IdempotencyRetention: 30 * 24 * time.Hour,
		JobResultRetention:   30 * 24 * time.Hour,
		ReplayRetention:      DefaultReplayRetention,
		AuditRetention:       DefaultAuditRetention,
	}
	now = ulidTime.Add(30 * 24 * time.Hour)
	if d := equalCfg.EvaluateExpiry(now, ulidTime, true); d != ExpiryIdempotencyExpired {
		t.Fatalf("equal boundaries: decision = %v, want ExpiryIdempotencyExpired (TR-007 precedence)", d)
	}

	// Exact boundary: now == expiry means expired (exact now >= expiry).
	now = ulidTime.Add(30 * 24 * time.Hour)
	if d := cfg.EvaluateExpiry(now, ulidTime, true); d != ExpiryJobResultExpired {
		t.Fatalf("exact job boundary: decision = %v, want ExpiryJobResultExpired (now >= expiry)", d)
	}
	// One nanosecond before the boundary is still valid.
	now = ulidTime.Add(30*24*time.Hour - time.Nanosecond)
	if d := cfg.EvaluateExpiry(now, ulidTime, true); d != ExpiryValid {
		t.Fatalf("1ns before job boundary: decision = %v, want ExpiryValid", d)
	}

	// Without a job result, only idempotency expiry applies.
	now = ulidTime.Add(35 * 24 * time.Hour)
	if d := cfg.EvaluateExpiry(now, ulidTime, false); d != ExpiryValid {
		t.Fatalf("no job result, within idempotency: decision = %v, want ExpiryValid", d)
	}
}

func TestReceiptExpired(t *testing.T) {
	t.Parallel()
	issuedAt := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)

	// Within the fixed 15-minute validity.
	now := issuedAt.Add(14 * time.Minute)
	if ReceiptExpired(now, issuedAt) {
		t.Fatal("receipt within 15 minutes should not be expired")
	}

	// At exactly 15 minutes: expired (DFF-004: fixed 900-second validity,
	// now >= expiresAt).
	now = issuedAt.Add(15 * time.Minute)
	if !ReceiptExpired(now, issuedAt) {
		t.Fatal("receipt at exactly 15 minutes should be expired (fixed validity)")
	}

	// After 15 minutes: expired. Record retention NEVER extends validity
	// (OPS-005).
	now = issuedAt.Add(400 * 24 * time.Hour)
	if !ReceiptExpired(now, issuedAt) {
		t.Fatal("receipt validity is never extended by record retention (OPS-005)")
	}

	// One nanosecond before expiry is still valid.
	now = issuedAt.Add(15*time.Minute - time.Nanosecond)
	if ReceiptExpired(now, issuedAt) {
		t.Fatal("receipt 1ns before expiry should still be valid")
	}
}

func TestReceiptValidityConstant(t *testing.T) {
	t.Parallel()
	if ReceiptValidity != 15*time.Minute {
		t.Fatalf("ReceiptValidity = %s, want 15m (DFF-004 fixed)", ReceiptValidity)
	}
	if ReceiptValidity != 900*time.Second {
		t.Fatalf("ReceiptValidity = %s, want 900s", ReceiptValidity)
	}
}
