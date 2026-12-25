package audit

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file implements the P7-003 tamper-evidence completion of ADR-0014:
// HMAC-authenticated checkpoints, verified-prefix retention compaction, and
// key rotation with a signed rotation link. The append-only event chain and
// its verification live in appender.go and verify.go; this file adds the
// retention-safe anchors that make prefix deletion and key rotation
// verifiable.
//
// Threat boundary (ADR-0014): the mechanism is tamper-evident, not
// tamper-proof. An attacker with both database write access and every
// required HMAC key can rewrite history; separate checkpoint copies,
// protected keys, and monitoring reduce but do not eliminate that risk.

// checkpointHashDomain is the ADR-0014 HMAC domain separator for
// checkpoints. Unlike the event HMAC, the previous checkpoint hash is a
// canonical field inside the checkpoint document, so no separate raw32 term
// is prepended.
const checkpointHashDomain = "i18n-audit-checkpoint-v1\n"

// DefaultCheckpointInterval is the ADR-0014 default period between
// periodic checkpoints (86,400 seconds). A checkpoint is also written
// before every audit-prefix compaction and during key rotation,
// independent of the interval.
const DefaultCheckpointInterval = 86400 * time.Second

// ActionKeyRotated is the audit action of the rotation-link event that
// opens the new key's chain segment (ADR-0014 key rotation).
const ActionKeyRotated = "audit.key.rotated"

// Checkpoint is one audit_checkpoints row. Sequence is the checkpoint
// series number (monotonic from 1); the remaining fields are the ADR-0014
// checkpoint content. FirstRetainedSequence and LastCompactedSequence are
// decimal strings in the canonical HMAC input per ADR-0009 (sequences are
// strings, never JSON numbers).
type Checkpoint struct {
	Sequence               int64
	FirstRetainedSequence  int64
	LastCompactedSequence  int64
	LastCompactedHash      string
	PreviousCheckpointHash string
	CreatedAt              time.Time
	KeyID                  string
	CheckpointHMAC         string
}

// canonicalCheckpointInput renders the CJSONv1 checkpoint body that the
// ADR-0014 checkpoint HMAC covers: every stored column except
// checkpoint_hmac itself.
func (c Checkpoint) canonicalCheckpointInput() ([]byte, error) {
	document := map[string]any{
		"createdAt":              c.CreatedAt.UTC().Format(time.RFC3339Nano),
		"firstRetainedSequence":  strconv.FormatInt(c.FirstRetainedSequence, 10),
		"keyId":                  c.KeyID,
		"lastCompactedHash":      c.LastCompactedHash,
		"lastCompactedSequence":  strconv.FormatInt(c.LastCompactedSequence, 10),
		"previousCheckpointHash": c.PreviousCheckpointHash,
		"sequence":               strconv.FormatInt(c.Sequence, 10),
	}
	return marshalCanonical(document)
}

// computeCheckpointHMAC computes the ADR-0014 checkpoint HMAC:
//
//	checkpointHmac = HMAC-SHA-256(auditKey, "i18n-audit-checkpoint-v1\n" ||
//		CJSONv1(checkpoint without checkpointHmac))
//
// It returns the stored representation ("hmac-sha256:" + 64 lowercase hex).
func computeCheckpointHMAC(key []byte, canonical []byte) (string, error) {
	if len(key) == 0 {
		return "", fmt.Errorf("audit: empty checkpoint key material")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(checkpointHashDomain))
	mac.Write(canonical)
	return hashPrefix + hex.EncodeToString(mac.Sum(nil)), nil
}

// checkpointColumns is the audit_checkpoints column list in scan order.
const checkpointColumns = "sequence, first_retained_sequence, last_compacted_sequence, last_compacted_hash, previous_checkpoint_hash, created_at, key_id, checkpoint_hmac"

// scanCheckpoint scans one audit_checkpoints row.
func scanCheckpoint(scan func(...any) error) (Checkpoint, error) {
	var (
		row       Checkpoint
		createdAt string
	)
	if err := scan(
		&row.Sequence, &row.FirstRetainedSequence, &row.LastCompactedSequence,
		&row.LastCompactedHash, &row.PreviousCheckpointHash, &createdAt,
		&row.KeyID, &row.CheckpointHMAC,
	); err != nil {
		return Checkpoint{}, err
	}
	parsed, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("audit: checkpoint created_at: %w", err)
	}
	row.CreatedAt = parsed
	return row, nil
}

// LatestCheckpoint returns the highest-sequence checkpoint, or an error
// wrapping sql.ErrNoRows when no checkpoint has been written yet.
func LatestCheckpoint(ctx context.Context, db contract.DBTX, backend contract.Backend) (Checkpoint, error) {
	row, err := scanCheckpoint(db.QueryRowContext(ctx, backend.Rebind(
		"SELECT "+checkpointColumns+" FROM audit_checkpoints ORDER BY sequence DESC LIMIT 1")).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Checkpoint{}, fmt.Errorf("audit: no checkpoint: %w", sql.ErrNoRows)
	}
	if err != nil {
		return Checkpoint{}, fmt.Errorf("audit: read latest checkpoint: %w", err)
	}
	return row, nil
}

// listCheckpoints returns every checkpoint in ascending sequence order.
func listCheckpoints(ctx context.Context, db contract.DBTX, backend contract.Backend) ([]Checkpoint, error) {
	rows, err := db.QueryContext(ctx, backend.Rebind(
		"SELECT "+checkpointColumns+" FROM audit_checkpoints ORDER BY sequence ASC"))
	if err != nil {
		return nil, fmt.Errorf("audit: list checkpoints: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Checkpoint
	for rows.Next() {
		row, err := scanCheckpoint(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("audit: scan checkpoint: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit: iterate checkpoints: %w", err)
	}
	return out, nil
}

// chainRetentionState reads the current retention anchors inside tx: the
// first retained event sequence and the compaction high-water marks carried
// from the latest checkpoint.
func chainRetentionState(ctx context.Context, tx *sql.Tx, backend contract.Backend) (firstRetained, lastCompacted int64, lastCompactedHash string, err error) {
	lastCompactedHash = genesisPreviousHash()
	latest, lerr := LatestCheckpoint(ctx, tx, backend)
	if lerr == nil {
		lastCompacted = latest.LastCompactedSequence
		lastCompactedHash = latest.LastCompactedHash
	} else if !errors.Is(lerr, sql.ErrNoRows) {
		return 0, 0, "", lerr
	}
	var minSequence sql.NullInt64
	if err := tx.QueryRowContext(ctx, backend.Rebind(
		"SELECT MIN(sequence) FROM audit_events")).Scan(&minSequence); err != nil {
		return 0, 0, "", fmt.Errorf("audit: read first retained sequence: %w", err)
	}
	if minSequence.Valid {
		firstRetained = minSequence.Int64
	} else {
		firstRetained = lastCompacted + 1
	}
	return firstRetained, lastCompacted, lastCompactedHash, nil
}

// writeCheckpointTx inserts one checkpoint inside tx, signed under keyID
// with keyMaterial. The caller serializes chain-mutating operations (the
// active-key row lock, as AppendTx uses) and supplies the retention anchors.
func writeCheckpointTx(ctx context.Context, tx *sql.Tx, backend contract.Backend, now time.Time, keyID string, keyMaterial []byte, firstRetained, lastCompacted int64, lastCompactedHash string) (Checkpoint, error) {
	previousHash := genesisPreviousHash()
	var latestSequence sql.NullInt64
	var latestHMAC sql.NullString
	err := tx.QueryRowContext(ctx, backend.Rebind(
		"SELECT sequence, checkpoint_hmac FROM audit_checkpoints ORDER BY sequence DESC LIMIT 1")).Scan(&latestSequence, &latestHMAC)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Checkpoint{}, fmt.Errorf("audit: read checkpoint head: %w", err)
	}
	nextSequence := int64(1)
	if err == nil && latestSequence.Valid {
		nextSequence = latestSequence.Int64 + 1
		previousHash = latestHMAC.String
	}

	checkpoint := Checkpoint{
		Sequence:               nextSequence,
		FirstRetainedSequence:  firstRetained,
		LastCompactedSequence:  lastCompacted,
		LastCompactedHash:      lastCompactedHash,
		PreviousCheckpointHash: previousHash,
		CreatedAt:              now.UTC(),
		KeyID:                  keyID,
	}
	canonical, err := checkpoint.canonicalCheckpointInput()
	if err != nil {
		return Checkpoint{}, fmt.Errorf("audit: canonicalize checkpoint: %w", err)
	}
	checkpointHMAC, err := computeCheckpointHMAC(keyMaterial, canonical)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("audit: compute checkpoint hmac: %w", err)
	}
	checkpoint.CheckpointHMAC = checkpointHMAC

	insert := backend.Rebind(`INSERT INTO audit_checkpoints
		(sequence, first_retained_sequence, last_compacted_sequence, last_compacted_hash,
		 previous_checkpoint_hash, created_at, key_id, checkpoint_hmac)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if _, err := tx.ExecContext(ctx, insert,
		checkpoint.Sequence,
		checkpoint.FirstRetainedSequence,
		checkpoint.LastCompactedSequence,
		checkpoint.LastCompactedHash,
		checkpoint.PreviousCheckpointHash,
		checkpoint.CreatedAt.UTC().Format(time.RFC3339Nano),
		checkpoint.KeyID,
		checkpoint.CheckpointHMAC,
	); err != nil {
		return Checkpoint{}, fmt.Errorf("audit: insert checkpoint: %w", err)
	}
	return checkpoint, nil
}

// lockActiveKeyTx reads the active key_id inside tx, taking the row lock on
// PostgreSQL that serializes every chain-mutating operation (appends,
// checkpoints, compaction, rotation).
func lockActiveKeyTx(ctx context.Context, tx *sql.Tx, backend contract.Backend) (string, error) {
	keyQuery := activeKeyQuery
	if backend == contract.BackendPostgreSQL {
		keyQuery += " FOR UPDATE"
	}
	var keyID string
	if err := tx.QueryRowContext(ctx, backend.Rebind(keyQuery)).Scan(&keyID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNoActiveKey
		}
		return "", fmt.Errorf("audit: lock active key: %w", err)
	}
	return keyID, nil
}

// WriteCheckpoint writes a periodic HMAC-authenticated checkpoint anchoring
// the current retention state (ADR-0014: every 86,400 seconds by default and
// before every compaction). It returns the written checkpoint including its
// checkpointHmac, which operators copy to separate operational evidence.
func (a *Appender) WriteCheckpoint(ctx context.Context) (Checkpoint, error) {
	// Warm the active key material outside the transaction (the P2-013 R3
	// pool-deadlock constraint: keyMaterial reads through the pool on cache
	// miss, and a tx holding the only connection would block).
	a.preloadActiveKeyMaterial(ctx)
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("audit: begin checkpoint tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	keyID, err := lockActiveKeyTx(ctx, tx, a.backend)
	if err != nil {
		return Checkpoint{}, err
	}
	keyMaterial, err := a.keyMaterial(ctx, keyID)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("%w: %s: %v", ErrKeyMaterialUnavailable, keyID, err)
	}
	firstRetained, lastCompacted, lastCompactedHash, err := chainRetentionState(ctx, tx, a.backend)
	if err != nil {
		return Checkpoint{}, err
	}
	checkpoint, err := writeCheckpointTx(ctx, tx, a.backend, a.now(), keyID, keyMaterial,
		firstRetained, lastCompacted, lastCompactedHash)
	if err != nil {
		return Checkpoint{}, err
	}
	if err := tx.Commit(); err != nil {
		return Checkpoint{}, fmt.Errorf("audit: commit checkpoint: %w", err)
	}
	return checkpoint, nil
}

// CompactPrefix deletes the verified event prefix up to and including
// upToSequence after first persisting a checkpoint that anchors the new
// first retained event to the last compacted hash (ADR-0014 retention
// compaction). The whole chain is verified before any delete: compaction
// deletes only a verified prefix. The checkpoint write and the delete
// commit in one transaction, so a crash never leaves a deleted prefix
// without its anchor.
func CompactPrefix(ctx context.Context, db DB, backend contract.Backend, keySource KeyMaterialSource, upToSequence int64, options ...AppenderOption) (Checkpoint, error) {
	if upToSequence < 1 {
		return Checkpoint{}, fmt.Errorf("audit: compaction sequence %d is below 1", upToSequence)
	}
	if _, err := Verify(ctx, db, backend, keySource); err != nil {
		return Checkpoint{}, fmt.Errorf("audit: compaction refuses unverified chain: %w", err)
	}

	appender, err := NewAppender(db, backend, keySource, options...)
	if err != nil {
		return Checkpoint{}, err
	}
	appender.preloadActiveKeyMaterial(ctx)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("audit: begin compaction tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	keyID, err := lockActiveKeyTx(ctx, tx, backend)
	if err != nil {
		return Checkpoint{}, err
	}
	keyMaterial, err := appender.keyMaterial(ctx, keyID)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("%w: %s: %v", ErrKeyMaterialUnavailable, keyID, err)
	}

	// The anchor hash is the event_hmac of the last compacted event.
	var lastCompactedHash string
	err = tx.QueryRowContext(ctx, backend.Rebind(
		"SELECT event_hmac FROM audit_events WHERE sequence = ?"), upToSequence).Scan(&lastCompactedHash)
	if errors.Is(err, sql.ErrNoRows) {
		return Checkpoint{}, fmt.Errorf("audit: compaction sequence %d does not exist", upToSequence)
	}
	if err != nil {
		return Checkpoint{}, fmt.Errorf("audit: read compaction anchor: %w", err)
	}

	// Carry the previous compaction high-water marks forward when the new
	// prefix extends them; the anchor always advances to upToSequence.
	_, lastCompacted, _, err := chainRetentionState(ctx, tx, backend)
	if err != nil {
		return Checkpoint{}, err
	}
	if upToSequence < lastCompacted {
		return Checkpoint{}, fmt.Errorf("audit: compaction sequence %d is below the high-water mark %d", upToSequence, lastCompacted)
	}

	checkpoint, err := writeCheckpointTx(ctx, tx, backend, appender.now(), keyID, keyMaterial,
		upToSequence+1, upToSequence, lastCompactedHash)
	if err != nil {
		return Checkpoint{}, err
	}
	if _, err := tx.ExecContext(ctx, backend.Rebind(
		"DELETE FROM audit_events WHERE sequence <= ?"), upToSequence); err != nil {
		return Checkpoint{}, fmt.Errorf("audit: delete compacted prefix: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Checkpoint{}, fmt.Errorf("audit: commit compaction: %w", err)
	}
	return checkpoint, nil
}

// RotateKey rotates the audit HMAC key (ADR-0014): it checkpoints the old
// chain, retires the old key metadata row, registers newKeyID as the single
// active key, and appends the rotation-link event under the new key. The
// rotation link is the first event of the new key's chain segment: its
// previousEventHash is the old chain's last hash and its HMAC recomputes
// only under the new key material, so the old-to-new link is signed. Old
// key material must remain available from the KeyMaterialSource until every
// record signed by the old key has expired.
func (a *Appender) RotateKey(ctx context.Context, newKeyID string) (Checkpoint, error) {
	if newKeyID == "" || len(newKeyID) > maxKeyIDBytes {
		return Checkpoint{}, fmt.Errorf("%w: invalid new key id length %d", ErrInvalidEvent, len(newKeyID))
	}
	// Warm both key materials outside the transaction (the P2-013 R3
	// pool-deadlock constraint): the active key through the standard
	// preload, the successor key directly.
	a.preloadActiveKeyMaterial(ctx)
	if _, err := a.keyMaterial(ctx, newKeyID); err != nil {
		return Checkpoint{}, fmt.Errorf("%w: %s: %v", ErrKeyMaterialUnavailable, newKeyID, err)
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("audit: begin rotation tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	oldKeyID, err := lockActiveKeyTx(ctx, tx, a.backend)
	if err != nil {
		return Checkpoint{}, err
	}
	if newKeyID == oldKeyID {
		return Checkpoint{}, fmt.Errorf("audit: new key id equals the active key %s", oldKeyID)
	}
	oldKeyMaterial, err := a.keyMaterial(ctx, oldKeyID)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("%w: %s: %v", ErrKeyMaterialUnavailable, oldKeyID, err)
	}
	newKeyMaterial, err := a.keyMaterial(ctx, newKeyID)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("%w: %s: %v", ErrKeyMaterialUnavailable, newKeyID, err)
	}
	if len(newKeyMaterial) == 0 {
		return Checkpoint{}, fmt.Errorf("%w: %s: empty key material", ErrKeyMaterialUnavailable, newKeyID)
	}

	now := a.now()

	// 1. Checkpoint the old chain under the old key.
	firstRetained, lastCompacted, lastCompactedHash, err := chainRetentionState(ctx, tx, a.backend)
	if err != nil {
		return Checkpoint{}, err
	}
	checkpoint, err := writeCheckpointTx(ctx, tx, a.backend, now, oldKeyID, oldKeyMaterial,
		firstRetained, lastCompacted, lastCompactedHash)
	if err != nil {
		return Checkpoint{}, err
	}

	// 2. Retire the old key, then register the new active key. The order
	// matters: AppendTx resolves the single active key, so the old row must
	// be retired before the new row becomes visible.
	if _, err := tx.ExecContext(ctx, a.backend.Rebind(
		"UPDATE audit_keys SET state = 'retired', retired_at = ? WHERE key_id = ?"),
		now.UTC().Format(time.RFC3339Nano), oldKeyID); err != nil {
		return Checkpoint{}, fmt.Errorf("audit: retire old key: %w", err)
	}
	if _, err := tx.ExecContext(ctx, a.backend.Rebind(
		"INSERT INTO audit_keys (key_id, state, created_at) VALUES (?, 'active', ?)"),
		newKeyID, now.UTC().Format(time.RFC3339Nano)); err != nil {
		return Checkpoint{}, fmt.Errorf("audit: register new key: %w", err)
	}

	// 3. Append the rotation-link event. AppendTx resolves the new active
	// key and links previousEventHash to the old chain head, so the event
	// HMAC is the signed old-to-new rotation link (ADR-0014).
	link := Event{
		OccurredAt: now,
		ActorType:  ActorTypeSystem,
		ActorID:    "audit-key-rotation",
		ScopeType:  ScopeTypeInstance,
		Action:     ActionKeyRotated,
		ChangeCounts: map[string]string{
			"oldKeyId": oldKeyID,
			"newKeyId": newKeyID,
		},
	}
	if _, err := a.AppendTx(ctx, tx, link); err != nil {
		return Checkpoint{}, fmt.Errorf("audit: append rotation link: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Checkpoint{}, fmt.Errorf("audit: commit rotation: %w", err)
	}
	return checkpoint, nil
}
