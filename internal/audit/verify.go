package audit

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// VerifyResult is the outcome of one chain verification pass.
type VerifyResult struct {
	// EventsVerified is the number of events whose link and HMAC recomputed
	// successfully.
	EventsVerified int64
	// CheckpointsVerified is the number of checkpoints whose linkage and
	// HMAC recomputed successfully (P7-003).
	CheckpointsVerified int64
	// HeadSequence is the highest sequence verified (0 for an empty chain).
	HeadSequence int64
	// HeadHash is the event HMAC of the highest-sequence event (the genesis
	// hash for an empty chain).
	HeadHash string
}

// auditEventColumns is the shared column list for reading audit_events rows.
// Every column except event_hmac is authenticated by the event HMAC, so the
// scan must populate all of them on the StoredEvent (review M1: kind,
// schema_version, and key_id are authenticated, not discarded).
const auditEventColumns = `sequence, occurred_at, schema_version, kind, actor_type, actor_id,
		scope_type, scope_id, action, request_id, correlation_id,
		idempotency_key, content_revision, structure_revision, change_counts,
		previous_event_hash, key_id, event_hmac`

// scanStoredEvent reads one audit_events row from a row or rows scanner into a
// StoredEvent, parsing the stored timestamps and the TEXT schema_version.
// The stored kind and schema_version are carried on the row so verification
// authenticates them; unsupported values are rejected here so a tampered or
// foreign row fails closed with a clear error.
func scanStoredEvent(scan func(...any) error) (StoredEvent, error) {
	var (
		row               StoredEvent
		occurredAt        string
		schemaVersionRaw  string
		scopeID           sql.NullString
		requestID         sql.NullString
		correlationID     sql.NullString
		idempotencyKey    sql.NullString
		contentRevision   sql.NullInt64
		structureRevision sql.NullInt64
		changeCounts      string
	)
	if err := scan(
		&row.Sequence, &occurredAt, &schemaVersionRaw, &row.Kind,
		&row.ActorType, &row.ActorID, &row.ScopeType, &scopeID,
		&row.Action, &requestID, &correlationID, &idempotencyKey,
		&contentRevision, &structureRevision, &changeCounts,
		&row.PreviousEventHash, &row.KeyID, &row.EventHMAC,
	); err != nil {
		return StoredEvent{}, err
	}
	parsedOccurredAt, err := time.Parse(time.RFC3339Nano, occurredAt)
	if err != nil {
		return StoredEvent{}, fmt.Errorf("occurred_at: %w", err)
	}
	row.OccurredAt = parsedOccurredAt
	// schema_version is stored as TEXT (migration 0002) but authenticated as a
	// safe-integer JSON number per ADR-0009, so parse it back to an integer.
	parsedSchemaVersion, err := strconv.ParseInt(schemaVersionRaw, 10, 64)
	if err != nil {
		return StoredEvent{}, fmt.Errorf("schema_version %q is not an integer: %w", schemaVersionRaw, err)
	}
	row.SchemaVersion = parsedSchemaVersion
	if row.Kind != Kind {
		return StoredEvent{}, fmt.Errorf("unsupported kind %q", row.Kind)
	}
	if row.SchemaVersion != SchemaVersion {
		return StoredEvent{}, fmt.Errorf("unsupported schema_version %d", row.SchemaVersion)
	}
	if row.KeyID == "" || len(row.KeyID) > maxKeyIDBytes {
		return StoredEvent{}, fmt.Errorf("invalid key_id length %d", len(row.KeyID))
	}
	row.ScopeID = scopeID.String
	row.RequestID = requestID.String
	row.CorrelationID = correlationID.String
	row.IdempotencyKey = idempotencyKey.String
	if contentRevision.Valid {
		value := contentRevision.Int64
		row.ContentRevision = &value
	}
	if structureRevision.Valid {
		value := structureRevision.Int64
		row.StructureRevision = &value
	}
	if err := json.Unmarshal([]byte(changeCounts), &row.ChangeCounts); err != nil {
		return StoredEvent{}, fmt.Errorf("change_counts: %w", err)
	}
	return row, nil
}

// Verify recomputes the complete audit chain from the genesis hash: every
// event's previousEventHash must link to the immediately preceding event's
// eventHmac, sequences must be contiguous from 1, and every eventHmac must
// recompute under the key material for its stored key_id over the stored
// column values (including kind, schema_version, and key_id). It returns the
// first divergence wrapped with ErrChainBroken.
//
// This is the early tamper-detection primitive P1-005 delivers. The full
// acceptance — checkpoints, retention compaction, key rotation links, and
// combined database+key compromise limitations — is separately owned by
// P7-003 (ADR-0014, ADR-0019 section 3) and is not claimed here.
func Verify(ctx context.Context, db contract.DBTX, backend contract.Backend, keySource KeyMaterialSource) (VerifyResult, error) {
	result := VerifyResult{HeadHash: genesisPreviousHash()}

	// keyMaterial caches key bytes per key_id so a multi-key chain (after a
	// P7-003 rotation) reads each key once.
	keyMaterial := map[string][]byte{}
	materialFor := func(keyID string) ([]byte, error) {
		material, ok := keyMaterial[keyID]
		if !ok {
			var err error
			material, err = keySource.KeyMaterial(ctx, keyID)
			if err != nil {
				return nil, err
			}
			keyMaterial[keyID] = material
		}
		return material, nil
	}

	// P7-003 (ADR-0014): verify the checkpoint chain first — every
	// checkpoint's HMAC must recompute under its key_id and each
	// previousCheckpointHash must link to the preceding checkpoint (genesis
	// for the first). The latest checkpoint anchors the event scan: after
	// retention compaction the deleted prefix is gone, so verification
	// starts at firstRetainedSequence with lastCompactedHash as the
	// expected previous hash instead of the genesis hash.
	expectedSequence := int64(1)
	previousHash := genesisPreviousHash()
	checkpoints, err := listCheckpoints(ctx, db, backend)
	if err != nil {
		return VerifyResult{}, err
	}
	previousCheckpointHash := genesisPreviousHash()
	for _, checkpoint := range checkpoints {
		if checkpoint.PreviousCheckpointHash != previousCheckpointHash {
			return result, fmt.Errorf("%w: checkpoint %d previous hash link mismatch",
				ErrChainBroken, checkpoint.Sequence)
		}
		material, err := materialFor(checkpoint.KeyID)
		if err != nil {
			return result, fmt.Errorf("%w: checkpoint %d key %s: %v",
				ErrKeyMaterialUnavailable, checkpoint.Sequence, checkpoint.KeyID, err)
		}
		canonical, err := checkpoint.canonicalCheckpointInput()
		if err != nil {
			return result, fmt.Errorf("%w: checkpoint %d canonical input: %v",
				ErrChainBroken, checkpoint.Sequence, err)
		}
		expectedHMAC, err := computeCheckpointHMAC(material, canonical)
		if err != nil {
			return result, fmt.Errorf("%w: checkpoint %d hmac input: %v",
				ErrChainBroken, checkpoint.Sequence, err)
		}
		if !hmac.Equal([]byte(expectedHMAC), []byte(checkpoint.CheckpointHMAC)) {
			return result, fmt.Errorf("%w: checkpoint %d HMAC mismatch (stored value does not recompute under key %s)",
				ErrChainBroken, checkpoint.Sequence, checkpoint.KeyID)
		}
		previousCheckpointHash = checkpoint.CheckpointHMAC
		result.CheckpointsVerified++
	}
	if len(checkpoints) > 0 {
		latest := checkpoints[len(checkpoints)-1]
		expectedSequence = latest.FirstRetainedSequence
		previousHash = latest.LastCompactedHash
		result.HeadSequence = latest.LastCompactedSequence
		result.HeadHash = latest.LastCompactedHash
	}

	rows, err := db.QueryContext(ctx, backend.Rebind(
		"SELECT "+auditEventColumns+" FROM audit_events ORDER BY sequence ASC"))
	if err != nil {
		return VerifyResult{}, fmt.Errorf("audit: read chain for verification: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		row, err := scanStoredEvent(rows.Scan)
		if err != nil {
			return result, fmt.Errorf("%w: event scan: %v", ErrChainBroken, err)
		}
		if row.Sequence != expectedSequence {
			return result, fmt.Errorf("%w: sequence gap: got %d, want %d",
				ErrChainBroken, row.Sequence, expectedSequence)
		}
		if row.PreviousEventHash != previousHash {
			return result, fmt.Errorf("%w: event %d previous hash link mismatch",
				ErrChainBroken, row.Sequence)
		}

		material, err := materialFor(row.KeyID)
		if err != nil {
			return result, fmt.Errorf("%w: event %d key %s: %v",
				ErrKeyMaterialUnavailable, row.Sequence, row.KeyID, err)
		}
		// The canonical input is built from the STORED column values (via
		// row.chain()), so tampering with kind, schema_version, key_id, or any
		// other authenticated column changes the recomputed HMAC.
		canonical, err := row.Event.canonicalHMACInput(row.chain())
		if err != nil {
			return result, fmt.Errorf("%w: event %d canonical input: %v", ErrChainBroken, row.Sequence, err)
		}
		expectedHMAC, err := computeEventHMAC(material, row.PreviousEventHash, canonical)
		if err != nil {
			return result, fmt.Errorf("%w: event %d hmac input: %v", ErrChainBroken, row.Sequence, err)
		}
		// Constant-time comparison so verification itself does not leak a
		// timing signal about how much of a stored HMAC matches.
		if !hmac.Equal([]byte(expectedHMAC), []byte(row.EventHMAC)) {
			return result, fmt.Errorf("%w: event %d HMAC mismatch (stored value does not recompute under key %s)",
				ErrChainBroken, row.Sequence, row.KeyID)
		}
		previousHash = row.EventHMAC
		expectedSequence++
		result.EventsVerified++
		result.HeadSequence = row.Sequence
		result.HeadHash = row.EventHMAC
	}
	if err := rows.Err(); err != nil {
		return VerifyResult{}, fmt.Errorf("audit: iterate chain: %w", err)
	}
	return result, nil
}

// ReadEvent reads back one stored event by sequence, including its chain
// fields. It is the inspection primitive tests and operators use to confirm a
// durable append; sql.ErrNoRows is returned wrapped for an unknown sequence.
func ReadEvent(ctx context.Context, db contract.DBTX, backend contract.Backend, sequence int64) (StoredEvent, error) {
	row, err := scanStoredEvent(db.QueryRowContext(ctx, backend.Rebind(
		"SELECT "+auditEventColumns+" FROM audit_events WHERE sequence = ?"), sequence).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return StoredEvent{}, fmt.Errorf("audit: event %d: %w", sequence, sql.ErrNoRows)
	}
	if err != nil {
		return StoredEvent{}, fmt.Errorf("audit: read event %d: %w", sequence, err)
	}
	return row, nil
}
