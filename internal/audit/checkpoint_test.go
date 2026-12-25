package audit

import (
	"context"
	"errors"
	"testing"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// rotationKeySource returns distinct material per key ID so rotation tests
// prove the new key's segment recomputes only under the new material.
func rotationKeySource() KeyMaterialSource {
	return KeyMaterialSourceFunc(func(_ context.Context, keyID string) ([]byte, error) {
		switch keyID {
		case genesisKeyID:
			return testKeyMaterial, nil
		case "key-2":
			return []byte("fedcba9876543210fedcba9876543210"), nil
		default:
			return nil, errors.New("unknown key id " + keyID)
		}
	})
}

// appendN appends n instance-scoped events and returns their results.
func appendN(t *testing.T, ctx context.Context, appender *Appender, n int) []AppendResult {
	t.Helper()
	results := make([]AppendResult, 0, n)
	for i := 0; i < n; i++ {
		result, err := appender.Append(ctx, testEvent("translation.value.written"))
		if err != nil {
			t.Fatalf("Append %d: %v", i+1, err)
		}
		results = append(results, result)
	}
	return results
}

func TestWriteCheckpointAnchorsRetentionState(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		appendN(t, ctx, appender, 3)

		checkpoint, err := appender.WriteCheckpoint(ctx)
		if err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}
		if checkpoint.Sequence != 1 {
			t.Errorf("checkpoint sequence = %d, want 1", checkpoint.Sequence)
		}
		if checkpoint.FirstRetainedSequence != 1 {
			t.Errorf("firstRetained = %d, want 1", checkpoint.FirstRetainedSequence)
		}
		if checkpoint.LastCompactedSequence != 0 {
			t.Errorf("lastCompacted = %d, want 0 (no compaction yet)", checkpoint.LastCompactedSequence)
		}
		if checkpoint.LastCompactedHash != genesisPreviousHash() {
			t.Errorf("lastCompactedHash = %q, want genesis", checkpoint.LastCompactedHash)
		}
		if checkpoint.PreviousCheckpointHash != genesisPreviousHash() {
			t.Errorf("previousCheckpointHash = %q, want genesis", checkpoint.PreviousCheckpointHash)
		}
		if checkpoint.KeyID != genesisKeyID {
			t.Errorf("keyId = %q, want genesis key", checkpoint.KeyID)
		}

		// A second checkpoint links to the first.
		second, err := appender.WriteCheckpoint(ctx)
		if err != nil {
			t.Fatalf("WriteCheckpoint second: %v", err)
		}
		if second.PreviousCheckpointHash != checkpoint.CheckpointHMAC {
			t.Errorf("second previousCheckpointHash does not link to the first checkpoint")
		}

		result, err := Verify(ctx, handle, handle.Backend, staticKeySource())
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		if result.EventsVerified != 3 || result.CheckpointsVerified != 2 {
			t.Errorf("Verify = %+v, want 3 events and 2 checkpoints", result)
		}
	})
}

func TestVerifyDetectsCheckpointTampering(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		appendN(t, ctx, appender, 2)
		if _, err := appender.WriteCheckpoint(ctx); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}

		// Tamper with an authenticated checkpoint column.
		if _, err := handle.DB.ExecContext(ctx, handle.Backend.Rebind(
			"UPDATE audit_checkpoints SET first_retained_sequence = 2 WHERE sequence = 1")); err != nil {
			t.Fatalf("tamper checkpoint: %v", err)
		}
		if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); !errors.Is(err, ErrChainBroken) {
			t.Fatalf("Verify after checkpoint tampering: expected ErrChainBroken, got %v", err)
		}
	})
}

func TestCompactPrefixAnchorsAndDeletes(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		results := appendN(t, ctx, appender, 5)

		checkpoint, err := CompactPrefix(ctx, handle, handle.Backend, staticKeySource(), 3)
		if err != nil {
			t.Fatalf("CompactPrefix: %v", err)
		}
		if checkpoint.FirstRetainedSequence != 4 {
			t.Errorf("firstRetained = %d, want 4", checkpoint.FirstRetainedSequence)
		}
		if checkpoint.LastCompactedSequence != 3 {
			t.Errorf("lastCompacted = %d, want 3", checkpoint.LastCompactedSequence)
		}
		if checkpoint.LastCompactedHash != results[2].EventHMAC {
			t.Errorf("lastCompactedHash does not anchor to event 3's HMAC")
		}

		// The prefix is gone; the retained suffix is untouched.
		var remaining int
		if err := handle.DB.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT COUNT(*) FROM audit_events")).Scan(&remaining); err != nil {
			t.Fatalf("count events: %v", err)
		}
		if remaining != 2 {
			t.Fatalf("remaining events = %d, want 2", remaining)
		}

		// Verification starts at the checkpoint anchor and recomputes the
		// retained suffix.
		result, err := Verify(ctx, handle, handle.Backend, staticKeySource())
		if err != nil {
			t.Fatalf("Verify after compaction: %v", err)
		}
		if result.EventsVerified != 2 || result.CheckpointsVerified != 1 {
			t.Errorf("Verify = %+v, want 2 events and 1 checkpoint", result)
		}
		if result.HeadSequence != 5 || result.HeadHash != results[4].EventHMAC {
			t.Errorf("Verify head = %d/%q, want 5/%q", result.HeadSequence, result.HeadHash, results[4].EventHMAC)
		}

		// Appends continue from the retained head.
		next, err := appender.Append(ctx, testEvent("translation.key.created"))
		if err != nil {
			t.Fatalf("Append after compaction: %v", err)
		}
		if next.Sequence != 6 || next.PreviousEventHash != results[4].EventHMAC {
			t.Errorf("append after compaction = %+v, want sequence 6 linked to event 5", next)
		}
	})
}

func TestCompactPrefixRefusesUnverifiedChain(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		appendN(t, ctx, appender, 3)

		// Tamper with a middle record: compaction must refuse to delete
		// anything from an unverified chain (ADR-0014).
		if _, err := handle.DB.ExecContext(ctx, handle.Backend.Rebind(
			"UPDATE audit_events SET action = 'tampered.action' WHERE sequence = 2")); err != nil {
			t.Fatalf("tamper event: %v", err)
		}
		if _, err := CompactPrefix(ctx, handle, handle.Backend, staticKeySource(), 2); err == nil {
			t.Fatal("CompactPrefix on a tampered chain: expected error, got nil")
		}
		var remaining int
		if err := handle.DB.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT COUNT(*) FROM audit_events")).Scan(&remaining); err != nil {
			t.Fatalf("count events: %v", err)
		}
		if remaining != 3 {
			t.Fatalf("remaining events = %d, want 3 (refused compaction deletes nothing)", remaining)
		}
	})
}

func TestVerifyDetectsUncheckpointedSuffixTruncation(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		appendN(t, ctx, appender, 5)
		if _, err := CompactPrefix(ctx, handle, handle.Backend, staticKeySource(), 3); err != nil {
			t.Fatalf("CompactPrefix: %v", err)
		}

		// Deleting the FIRST retained event is detectable: the checkpoint
		// anchors firstRetainedSequence=4, so the scan starts at 4 and the
		// remaining event 5 presents a sequence gap (ADR-0014: deleting a
		// middle record or truncating into the anchored suffix fails).
		if _, err := handle.DB.ExecContext(ctx, handle.Backend.Rebind(
			"DELETE FROM audit_events WHERE sequence = 4")); err != nil {
			t.Fatalf("delete first retained: %v", err)
		}
		if _, err := Verify(ctx, handle, handle.Backend, staticKeySource()); !errors.Is(err, ErrChainBroken) {
			t.Fatalf("Verify after first-retained deletion: expected ErrChainBroken, got %v", err)
		}
	})
}

func TestVerifyTailTruncationNeedsOperationalEvidence(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		results := appendN(t, ctx, appender, 5)

		// ADR-0014 threat boundary: truncating the chain TAIL leaves a
		// shorter but internally valid chain, so Verify alone cannot detect
		// it — detection comes from comparing the verified head hash against
		// separately held operational evidence (encrypted backup manifests,
		// copied checkpoint hashes). This test pins that boundary: the head
		// hash Verify reports after truncation differs from the pre-truncation
		// head, which is exactly the comparison operators make.
		before, err := Verify(ctx, handle, handle.Backend, staticKeySource())
		if err != nil {
			t.Fatalf("Verify before: %v", err)
		}
		if before.HeadHash != results[4].EventHMAC {
			t.Fatalf("head before = %q, want event 5 HMAC", before.HeadHash)
		}
		if _, err := handle.DB.ExecContext(ctx, handle.Backend.Rebind(
			"DELETE FROM audit_events WHERE sequence = 5")); err != nil {
			t.Fatalf("truncate tail: %v", err)
		}
		after, err := Verify(ctx, handle, handle.Backend, staticKeySource())
		if err != nil {
			t.Fatalf("Verify after tail truncation: %v (a shorter valid chain still verifies)", err)
		}
		if after.HeadHash == before.HeadHash {
			t.Fatal("head hash unchanged after tail truncation; operational comparison would not detect it")
		}
		if after.HeadSequence != 4 {
			t.Errorf("head sequence after truncation = %d, want 4", after.HeadSequence)
		}
	})
}

func TestRotateKeySignsRotationLink(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		source := rotationKeySource()
		appender, err := NewAppender(handle, handle.Backend, source, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		results := appendN(t, ctx, appender, 2)

		checkpoint, err := appender.RotateKey(ctx, "key-2")
		if err != nil {
			t.Fatalf("RotateKey: %v", err)
		}
		if checkpoint.KeyID != genesisKeyID {
			t.Errorf("rotation checkpoint keyId = %q, want the old genesis key", checkpoint.KeyID)
		}

		// The old key is retired and the new key is the single active key.
		var active, retired int
		if err := handle.DB.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT COUNT(*) FROM audit_keys WHERE state = 'active'")).Scan(&active); err != nil {
			t.Fatalf("count active keys: %v", err)
		}
		if err := handle.DB.QueryRowContext(ctx, handle.Backend.Rebind(
			"SELECT COUNT(*) FROM audit_keys WHERE state = 'retired' AND key_id = ?"), genesisKeyID).Scan(&retired); err != nil {
			t.Fatalf("count retired keys: %v", err)
		}
		if active != 1 || retired != 1 {
			t.Fatalf("active = %d, retired = %d; want 1/1", active, retired)
		}

		// The rotation link is the first event of the new key's segment: it
		// continues the old chain head and recomputes only under the new
		// key material.
		link, err := ReadEvent(ctx, handle, handle.Backend, 3)
		if err != nil {
			t.Fatalf("ReadEvent rotation link: %v", err)
		}
		if link.Action != ActionKeyRotated {
			t.Errorf("rotation link action = %q, want %q", link.Action, ActionKeyRotated)
		}
		if link.KeyID != "key-2" {
			t.Errorf("rotation link keyId = %q, want key-2", link.KeyID)
		}
		if link.PreviousEventHash != results[1].EventHMAC {
			t.Errorf("rotation link previousEventHash does not continue the old chain head")
		}
		if link.ChangeCounts["oldKeyId"] != genesisKeyID || link.ChangeCounts["newKeyId"] != "key-2" {
			t.Errorf("rotation link changeCounts = %v, want old/new key ids", link.ChangeCounts)
		}

		// The full multi-key chain verifies: old segment under the old key,
		// rotation link and new segment under the new key.
		result, err := Verify(ctx, handle, handle.Backend, source)
		if err != nil {
			t.Fatalf("Verify multi-key chain: %v", err)
		}
		if result.EventsVerified != 3 || result.CheckpointsVerified != 1 {
			t.Errorf("Verify = %+v, want 3 events and 1 checkpoint", result)
		}

		// New appends are signed under the new key.
		next, err := appender.Append(ctx, testEvent("identity.login.succeeded"))
		if err != nil {
			t.Fatalf("Append after rotation: %v", err)
		}
		if next.KeyID != "key-2" || next.Sequence != 4 {
			t.Errorf("append after rotation = %+v, want key-2 sequence 4", next)
		}
		if _, err := Verify(ctx, handle, handle.Backend, source); err != nil {
			t.Fatalf("Verify after post-rotation append: %v", err)
		}
	})
}

func TestVerifyDetectsOldSegmentTamperingAfterRotation(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		source := rotationKeySource()
		appender, err := NewAppender(handle, handle.Backend, source, WithClock(fixedClock()))
		if err != nil {
			t.Fatalf("NewAppender: %v", err)
		}
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		appendN(t, ctx, appender, 2)
		if _, err := appender.RotateKey(ctx, "key-2"); err != nil {
			t.Fatalf("RotateKey: %v", err)
		}

		// Tampering with an old-key event is still detected after rotation:
		// old verification keys remain available until their records expire.
		if _, err := handle.DB.ExecContext(ctx, handle.Backend.Rebind(
			"UPDATE audit_events SET actor_id = 'mallory' WHERE sequence = 1")); err != nil {
			t.Fatalf("tamper old segment: %v", err)
		}
		if _, err := Verify(ctx, handle, handle.Backend, source); !errors.Is(err, ErrChainBroken) {
			t.Fatalf("Verify after old-segment tampering: expected ErrChainBroken, got %v", err)
		}
	})
}

func TestRotateKeyRejectsInvalidNewKeyID(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		appender := newTestAppender(t, handle)
		if _, err := appender.EnsureActiveKey(ctx); err != nil {
			t.Fatalf("EnsureActiveKey: %v", err)
		}
		if _, err := appender.RotateKey(ctx, ""); err == nil {
			t.Fatal("RotateKey with empty key id: expected error, got nil")
		}
		if _, err := appender.RotateKey(ctx, genesisKeyID); err == nil {
			t.Fatal("RotateKey with the active key id: expected error, got nil")
		}
	})
}
