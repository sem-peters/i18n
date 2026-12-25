package conformance

import (
	"context"
	"errors"
	"testing"

	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/secrets"
)

// AuditIntegritySuite is the executable mapping for `make conformance
// SUITE=audit_integrity` (implementation plan P7-003, REQ OPS-004,
// ADR-0014). It proves the tamper-evidence completion against the real
// production migrations on every selected backend leg: HMAC-authenticated
// checkpoints anchoring the retention state, checkpoint tampering and
// linkage detection, verified-prefix retention compaction that refuses an
// unverified chain, retained-prefix deletion detection, and key rotation
// with a signed rotation link over a multi-key chain.
//
// Threat boundary (ADR-0014): the mechanism is tamper-evident, not
// tamper-proof. Tail truncation leaves a shorter internally valid chain;
// detecting it requires comparing the verified head hash against separately
// held operational evidence (encrypted backup manifests), which is pinned by
// the internal/audit unit tests rather than claimed here.
func AuditIntegritySuite() Suite {
	return Suite{
		Name:           "audit_integrity",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "checkpoint_anchors_retention_state", Requirements: []string{"OPS-004"}, Run: auditIntegrityCheckpointAnchors},
			{Name: "checkpoint_tampering_detected", Requirements: []string{"OPS-004"}, Run: auditIntegrityCheckpointTampering},
			{Name: "compaction_deletes_verified_prefix", Requirements: []string{"OPS-004", "OPS-005"}, Run: auditIntegrityCompactionDeletesPrefix},
			{Name: "compaction_refuses_unverified_chain", Requirements: []string{"OPS-004"}, Run: auditIntegrityCompactionRefusesUnverified},
			{Name: "retained_prefix_deletion_detected", Requirements: []string{"OPS-004"}, Run: auditIntegrityRetainedPrefixDeletion},
			{Name: "key_rotation_signs_link", Requirements: []string{"OPS-004", "SEC-003"}, Run: auditIntegrityKeyRotation},
			{Name: "old_segment_tampering_detected_after_rotation", Requirements: []string{"OPS-004"}, Run: auditIntegrityOldSegmentTampering},
		},
	}
}

// auditIntegrityFixture bundles the durable secret store and audit appender
// over one leg database, wired the way the production composition root
// wires them: per-key HMAC material in instance_secrets under
// audit.KeySecretName(keyID), the manual conformance clock, and a warmed
// key-material cache (P2-013 R3).
type auditIntegrityFixture struct {
	secrets    *secrets.Store
	appender   *audit.Appender
	keySource  audit.KeyMaterialSource
	auditKeyID string
}

func newAuditIntegrityFixture(t *testing.T, ctx *Context) *auditIntegrityFixture {
	t.Helper()
	migrateProduction(t, ctx)
	bg := context.Background()

	secretStore, err := secrets.NewStore(ctx.Storage, ctx.Backend,
		secrets.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	keySource := audit.KeyMaterialSourceFunc(func(ctx context.Context, keyID string) ([]byte, error) {
		return secretStore.Load(ctx, audit.KeySecretName(keyID))
	})
	appender, err := audit.NewAppender(ctx.Storage, ctx.Backend, keySource,
		audit.WithClock(ctx.Clock.Now),
	)
	if err != nil {
		t.Fatalf("NewAppender: %v", err)
	}
	auditKeyID, err := appender.EnsureActiveKey(bg)
	if err != nil {
		t.Fatalf("EnsureActiveKey: %v", err)
	}
	if _, err := secretStore.LoadOrCreate(bg, audit.KeySecretName(auditKeyID), 32); err != nil {
		t.Fatalf("provision audit key material: %v", err)
	}
	if err := appender.WarmKeyCache(bg); err != nil {
		t.Fatalf("WarmKeyCache: %v", err)
	}
	return &auditIntegrityFixture{
		secrets:    secretStore,
		appender:   appender,
		keySource:  keySource,
		auditKeyID: auditKeyID,
	}
}

// provisionRotationKey provisions HMAC material for a successor key ID,
// matching the composition-root provisioning step rotation requires.
func (f *auditIntegrityFixture) provisionRotationKey(t *testing.T, keyID string) {
	t.Helper()
	if _, err := f.secrets.LoadOrCreate(context.Background(), audit.KeySecretName(keyID), 32); err != nil {
		t.Fatalf("provision rotation key material: %v", err)
	}
}

// appendIntegrityEvents appends n instance-scoped events.
func appendIntegrityEvents(t *testing.T, f *auditIntegrityFixture, n int) []audit.AppendResult {
	t.Helper()
	bg := context.Background()
	results := make([]audit.AppendResult, 0, n)
	for i := 0; i < n; i++ {
		result, err := f.appender.Append(bg, audit.Event{
			ActorType: audit.ActorTypeUser,
			ActorID:   "user-1",
			ScopeType: audit.ScopeTypeInstance,
			Action:    "translation.value.written",
		})
		if err != nil {
			t.Fatalf("Append %d: %v", i+1, err)
		}
		results = append(results, result)
	}
	return results
}

func auditIntegrityCheckpointAnchors(t *testing.T, ctx *Context) {
	f := newAuditIntegrityFixture(t, ctx)
	bg := context.Background()
	appendIntegrityEvents(t, f, 3)

	checkpoint, err := f.appender.WriteCheckpoint(bg)
	if err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	if checkpoint.Sequence != 1 || checkpoint.FirstRetainedSequence != 1 {
		t.Fatalf("checkpoint = %+v, want sequence 1 anchoring first retained 1", checkpoint)
	}
	if checkpoint.LastCompactedSequence != 0 {
		t.Fatalf("lastCompacted = %d, want 0 (no compaction yet)", checkpoint.LastCompactedSequence)
	}
	if checkpoint.KeyID != f.auditKeyID {
		t.Fatalf("checkpoint keyId = %q, want the active key %q", checkpoint.KeyID, f.auditKeyID)
	}

	// A second checkpoint links to the first through previousCheckpointHash.
	second, err := f.appender.WriteCheckpoint(bg)
	if err != nil {
		t.Fatalf("WriteCheckpoint second: %v", err)
	}
	if second.PreviousCheckpointHash != checkpoint.CheckpointHMAC {
		t.Fatal("second checkpoint does not link to the first (ADR-0014 checkpoint linkage)")
	}

	result, err := audit.Verify(bg, ctx.Storage, ctx.Backend, f.keySource)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if result.EventsVerified != 3 || result.CheckpointsVerified != 2 {
		t.Fatalf("Verify = %+v, want 3 events and 2 checkpoints", result)
	}
}

func auditIntegrityCheckpointTampering(t *testing.T, ctx *Context) {
	f := newAuditIntegrityFixture(t, ctx)
	bg := context.Background()
	appendIntegrityEvents(t, f, 2)
	if _, err := f.appender.WriteCheckpoint(bg); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}

	// Tamper with an authenticated checkpoint column: the recomputed HMAC
	// no longer matches (ADR-0014: checkpoints are HMAC-authenticated).
	if _, err := ctx.DB.ExecContext(bg, ctx.Backend.Rebind(
		"UPDATE audit_checkpoints SET first_retained_sequence = 2 WHERE sequence = 1")); err != nil {
		t.Fatalf("tamper checkpoint: %v", err)
	}
	if _, err := audit.Verify(bg, ctx.Storage, ctx.Backend, f.keySource); !errors.Is(err, audit.ErrChainBroken) {
		t.Fatalf("Verify after checkpoint tampering: expected ErrChainBroken, got %v", err)
	}
}

func auditIntegrityCompactionDeletesPrefix(t *testing.T, ctx *Context) {
	f := newAuditIntegrityFixture(t, ctx)
	bg := context.Background()
	results := appendIntegrityEvents(t, f, 5)

	checkpoint, err := audit.CompactPrefix(bg, ctx.Storage, ctx.Backend, f.keySource, 3,
		audit.WithClock(ctx.Clock.Now))
	if err != nil {
		t.Fatalf("CompactPrefix: %v", err)
	}
	if checkpoint.FirstRetainedSequence != 4 || checkpoint.LastCompactedSequence != 3 {
		t.Fatalf("checkpoint = %+v, want firstRetained 4 / lastCompacted 3", checkpoint)
	}
	if checkpoint.LastCompactedHash != results[2].EventHMAC {
		t.Fatal("checkpoint does not anchor the new first retained event to the last compacted hash")
	}

	var remaining int
	if err := ctx.DB.QueryRowContext(bg, ctx.Backend.Rebind(
		"SELECT COUNT(*) FROM audit_events")).Scan(&remaining); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if remaining != 2 {
		t.Fatalf("remaining events = %d, want 2 (only the verified prefix is deleted)", remaining)
	}

	// Verification starts at the checkpoint anchor and recomputes the
	// retained suffix; appends continue from the retained head.
	verified, err := audit.Verify(bg, ctx.Storage, ctx.Backend, f.keySource)
	if err != nil {
		t.Fatalf("Verify after compaction: %v", err)
	}
	if verified.EventsVerified != 2 || verified.CheckpointsVerified != 1 {
		t.Fatalf("Verify = %+v, want 2 events and 1 checkpoint", verified)
	}
	next, err := f.appender.Append(bg, audit.Event{
		ActorType: audit.ActorTypeUser,
		ActorID:   "user-1",
		ScopeType: audit.ScopeTypeInstance,
		Action:    "translation.key.created",
	})
	if err != nil {
		t.Fatalf("Append after compaction: %v", err)
	}
	if next.Sequence != 6 || next.PreviousEventHash != results[4].EventHMAC {
		t.Fatalf("append after compaction = %+v, want sequence 6 linked to event 5", next)
	}
}

func auditIntegrityCompactionRefusesUnverified(t *testing.T, ctx *Context) {
	f := newAuditIntegrityFixture(t, ctx)
	bg := context.Background()
	appendIntegrityEvents(t, f, 3)

	// Tamper with a middle record: compaction deletes only a VERIFIED
	// prefix (ADR-0014), so it must refuse and delete nothing.
	if _, err := ctx.DB.ExecContext(bg, ctx.Backend.Rebind(
		"UPDATE audit_events SET action = 'tampered.action' WHERE sequence = 2")); err != nil {
		t.Fatalf("tamper event: %v", err)
	}
	if _, err := audit.CompactPrefix(bg, ctx.Storage, ctx.Backend, f.keySource, 2,
		audit.WithClock(ctx.Clock.Now)); err == nil {
		t.Fatal("CompactPrefix on a tampered chain: expected error, got nil")
	}
	var remaining int
	if err := ctx.DB.QueryRowContext(bg, ctx.Backend.Rebind(
		"SELECT COUNT(*) FROM audit_events")).Scan(&remaining); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if remaining != 3 {
		t.Fatalf("remaining events = %d, want 3 (refused compaction deletes nothing)", remaining)
	}
}

func auditIntegrityRetainedPrefixDeletion(t *testing.T, ctx *Context) {
	f := newAuditIntegrityFixture(t, ctx)
	bg := context.Background()
	appendIntegrityEvents(t, f, 5)
	if _, err := audit.CompactPrefix(bg, ctx.Storage, ctx.Backend, f.keySource, 3,
		audit.WithClock(ctx.Clock.Now)); err != nil {
		t.Fatalf("CompactPrefix: %v", err)
	}

	// Deleting the first retained event breaks the checkpoint anchor: the
	// scan starts at firstRetainedSequence=4 and event 5 presents a gap.
	if _, err := ctx.DB.ExecContext(bg, ctx.Backend.Rebind(
		"DELETE FROM audit_events WHERE sequence = 4")); err != nil {
		t.Fatalf("delete first retained: %v", err)
	}
	if _, err := audit.Verify(bg, ctx.Storage, ctx.Backend, f.keySource); !errors.Is(err, audit.ErrChainBroken) {
		t.Fatalf("Verify after retained-prefix deletion: expected ErrChainBroken, got %v", err)
	}
}

func auditIntegrityKeyRotation(t *testing.T, ctx *Context) {
	f := newAuditIntegrityFixture(t, ctx)
	bg := context.Background()
	results := appendIntegrityEvents(t, f, 2)
	f.provisionRotationKey(t, "key-2")

	checkpoint, err := f.appender.RotateKey(bg, "key-2")
	if err != nil {
		t.Fatalf("RotateKey: %v", err)
	}
	if checkpoint.KeyID != f.auditKeyID {
		t.Fatalf("rotation checkpoint keyId = %q, want the old key %q (the old chain is checkpointed first)",
			checkpoint.KeyID, f.auditKeyID)
	}

	// The old key is retired and the new key is the single active key.
	var active, retired int
	if err := ctx.DB.QueryRowContext(bg, ctx.Backend.Rebind(
		"SELECT COUNT(*) FROM audit_keys WHERE state = 'active'")).Scan(&active); err != nil {
		t.Fatalf("count active keys: %v", err)
	}
	if err := ctx.DB.QueryRowContext(bg, ctx.Backend.Rebind(
		"SELECT COUNT(*) FROM audit_keys WHERE state = 'retired' AND key_id = ?"), f.auditKeyID).Scan(&retired); err != nil {
		t.Fatalf("count retired keys: %v", err)
	}
	if active != 1 || retired != 1 {
		t.Fatalf("active = %d, retired = %d; want 1/1", active, retired)
	}

	// The rotation link is the first event of the new key's segment: it
	// continues the old chain head and recomputes only under the new key
	// material (ADR-0014: rotation signs a link with the old last hash).
	link, err := audit.ReadEvent(bg, ctx.Storage, ctx.Backend, 3)
	if err != nil {
		t.Fatalf("ReadEvent rotation link: %v", err)
	}
	if link.Action != audit.ActionKeyRotated || link.KeyID != "key-2" {
		t.Fatalf("rotation link = %q under %q, want %q under key-2", link.Action, link.KeyID, audit.ActionKeyRotated)
	}
	if link.PreviousEventHash != results[1].EventHMAC {
		t.Fatal("rotation link does not continue the old chain head")
	}

	// The full multi-key chain verifies: old segment under the old key,
	// rotation link and new appends under the new key.
	verified, err := audit.Verify(bg, ctx.Storage, ctx.Backend, f.keySource)
	if err != nil {
		t.Fatalf("Verify multi-key chain: %v", err)
	}
	if verified.EventsVerified != 3 || verified.CheckpointsVerified != 1 {
		t.Fatalf("Verify = %+v, want 3 events and 1 checkpoint", verified)
	}
	next, err := f.appender.Append(bg, audit.Event{
		ActorType: audit.ActorTypeUser,
		ActorID:   "user-1",
		ScopeType: audit.ScopeTypeInstance,
		Action:    "identity.login.succeeded",
	})
	if err != nil {
		t.Fatalf("Append after rotation: %v", err)
	}
	if next.KeyID != "key-2" || next.Sequence != 4 {
		t.Fatalf("append after rotation = %+v, want key-2 sequence 4", next)
	}
	if _, err := audit.Verify(bg, ctx.Storage, ctx.Backend, f.keySource); err != nil {
		t.Fatalf("Verify after post-rotation append: %v", err)
	}
}

func auditIntegrityOldSegmentTampering(t *testing.T, ctx *Context) {
	f := newAuditIntegrityFixture(t, ctx)
	bg := context.Background()
	appendIntegrityEvents(t, f, 2)
	f.provisionRotationKey(t, "key-2")
	if _, err := f.appender.RotateKey(bg, "key-2"); err != nil {
		t.Fatalf("RotateKey: %v", err)
	}

	// Old verification keys remain available until every record signed by
	// them has expired (ADR-0014), so tampering with an old-segment event
	// is still detected after rotation.
	if _, err := ctx.DB.ExecContext(bg, ctx.Backend.Rebind(
		"UPDATE audit_events SET actor_id = 'mallory' WHERE sequence = 1")); err != nil {
		t.Fatalf("tamper old segment: %v", err)
	}
	if _, err := audit.Verify(bg, ctx.Storage, ctx.Backend, f.keySource); !errors.Is(err, audit.ErrChainBroken) {
		t.Fatalf("Verify after old-segment tampering: expected ErrChainBroken, got %v", err)
	}
}
