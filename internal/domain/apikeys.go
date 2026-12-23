package domain

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// This file implements the application-owned API-key persistence and
// authentication primitives (implementation plan P2-004; requirements
// AUTH-004, AUTH-007, AUTH-008) over the production migration 0014 tables
// (application_api_keys, application_api_key_grants,
// application_api_key_role_assignments).
//
// The store owns the API-key secret lifecycle at the storage boundary:
// 256-bit CSPRNG secret generation, keyed-hash-only persistence, one-time
// secret return, optional expiration, disable/revoke, audited rotation with a
// configurable overlap, and last-used metadata. It persists API-key direct
// grants and API-key role assignments (the API-key subject dimension of
// AUTH-004) and computes the effective-scope union the authorization engine
// consumes for api-key subjects.
//
// The store makes no authorization decision (the P2-001 engine evaluates the
// expanded grant union), performs no caller authorization (access.manage
// enforcement belongs to the consuming service layer), and applies no
// idempotency (the P2-004 access service composes the P2-001 API-008
// primitive around these primitives). Scope strings stay opaque here;
// ValidateScope checks only the storage shape.
//
// # Secret handling (AUTH-008)
//
//   - GenerateAPIKeySecret returns 256 CSPRNG bits as "i18n_k_" plus 43
//     unpadded base64url characters. The raw secret is returned to the caller
//     exactly once (creation/rotation) and is NEVER persisted.
//   - HashAPIKeySecret is the only stored form: a keyed HMAC-SHA-256 under
//     the store's injected durable key, domain-separated from every other key
//     use, rendered "hmac-sha256:" plus 64 lowercase hex characters. The key
//     is constructor-injected from the internal/secrets durable store at the
//     composition root; the domain package never imports it (ADR-0002).
//   - APIKeySecretPrefix is the non-secret identification prefix safe to list
//     and display; it is a small prefix of a high-entropy secret, leaving the
//     overwhelming majority of the entropy unknown.
//   - Authentication looks a presented secret up by its keyed hash and
//     compares in constant time; the raw secret is never written to a row,
//     a log, or an idempotency record.

// APIKeyState is the lifecycle state of one application-owned API key.
type APIKeyState string

const (
	// APIKeyStateActive is a key that authenticates (subject to expiration).
	APIKeyStateActive APIKeyState = "active"
	// APIKeyStateDisabled is a temporarily inert key; it can be re-enabled.
	APIKeyStateDisabled APIKeyState = "disabled"
	// APIKeyStateRevoked is a permanently revoked key; revocation is final.
	APIKeyStateRevoked APIKeyState = "revoked"
)

// Secret-format constants (AUTH-008: at least 256 bits of randomness).
const (
	// APIKeySecretBytes is the size of the raw API-key secret: 256 CSPRNG
	// bits, matching the identity package's TokenBytes convention.
	APIKeySecretBytes = 32
	// APIKeySecretPrefix is the fixed, non-secret prefix of every raw API-key
	// secret, making the credential type recognizable.
	APIKeySecretPrefix = "i18n_k_"
	// apiKeyPrefixLength is the length of the stored display prefix
	// (APIKeySecretPrefix plus a few base64url characters of the secret).
	apiKeyPrefixLength = 12
	// apiKeyHashDomain separates the API-key HMAC from every other key use
	// (password pepper, session, audit, backup, and bootstrap keys are
	// separate by ADR-0018 section 4).
	apiKeyHashDomain = "i18n/api-key-v1\x00"
	// apiKeyHashPrefix is the stored-form prefix of a keyed API-key hash.
	apiKeyHashPrefix = "hmac-sha256:"
	// MinAPIKeyHMACKeyBytes is the minimum accepted API-key HMAC key length
	// (256 bits), enforced at the domain boundary (P2-004 round-1 tests-m7) so
	// a miswired composition root cannot persist weakly-keyed hashes.
	MinAPIKeyHMACKeyBytes = 32
	// LastUsedThrottle bounds last-used writes to at most one per key per
	// window (P2-004 round-1 spec-minor-3 / perf-m1), avoiding a write per
	// authentication while keeping the metadata fresh enough to be useful.
	LastUsedThrottle = 60 * time.Second
)

// apiKeyColumns is the column list every API-key read selects, in scan order.
const apiKeyColumns = "id, application_id, name, key_prefix, key_hash, state, created_by, created_at, expires_at, last_used_at, rotated_at, previous_key_hash, previous_valid_until"

// APIKey is one application-owned API key row (AUTH-007). KeyHash is the
// keyed HMAC-SHA-256 of the current secret; the raw secret is never stored.
// CreatedBy is the creator's stable subject ID recorded as plain metadata
// with no foreign key, so the key and its grants remain stable when the
// creator leaves. It holds whichever subject kind made the call — a user ID
// or, when an API-key subject holding access.manage administered the key
// (P2-004 round-1 spec-minor-5 / tests-m6, a documented and accepted
// decision), an API-key ID; it is observational metadata, never an
// authorization input. PreviousKeyHash/PreviousValidUntil carry the
// rotation-overlap previous secret (AUTH-008).
type APIKey struct {
	ID                 string
	ApplicationID      string
	Name               string
	KeyPrefix          string
	KeyHash            string
	State              APIKeyState
	CreatedBy          string
	CreatedAt          time.Time
	ExpiresAt          *time.Time
	LastUsedAt         *time.Time
	RotatedAt          *time.Time
	PreviousKeyHash    string
	PreviousValidUntil *time.Time
}

// APIKeyGrant is one direct scoped grant to an API key (AUTH-004), mirroring
// Grant for the API-key subject dimension.
type APIKeyGrant struct {
	ApplicationID string
	APIKeyID      string
	Scope         Scope
	CreatedAt     time.Time
}

// APIKeyRoleAssignment is one role assignment to an API key (AUTH-004),
// mirroring RoleAssignment for the API-key subject dimension. Roles are
// shared with users through application_roles/application_role_grants.
type APIKeyRoleAssignment struct {
	ApplicationID string
	APIKeyID      string
	RoleSlug      string
	CreatedAt     time.Time
}

// GenerateAPIKeySecret returns a fresh raw API-key secret: 256 CSPRNG bits
// encoded as "i18n_k_" plus 43 unpadded base64url characters. It is a pure
// function with no stored state; the raw secret must be shown to the caller
// exactly once and never persisted.
func GenerateAPIKeySecret() (string, error) {
	buf := make([]byte, APIKeySecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("domain: generate api key secret: %w", err)
	}
	return APIKeySecretPrefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

// HashAPIKeySecret returns the stored form of a raw API-key secret: the keyed
// HMAC-SHA-256 under hmacKey, domain-separated, rendered "hmac-sha256:" plus
// 64 lowercase hex characters. Only this keyed hash is ever persisted
// (AUTH-008). It is exported so the service layer and conformance suites can
// compute the same stored representation without duplicating the algorithm.
func HashAPIKeySecret(hmacKey []byte, raw string) string {
	mac := hmac.New(sha256.New, hmacKey)
	mac.Write([]byte(apiKeyHashDomain))
	mac.Write([]byte(raw))
	return apiKeyHashPrefix + hex.EncodeToString(mac.Sum(nil))
}

// APIKeySecretPrefixOf returns the non-secret display prefix of a raw secret:
// the fixed credential prefix plus a few base64url characters, safe to store
// and list because the overwhelming majority of the secret's entropy remains
// unknown.
//
// Precondition (P2-004 round-1 quality-minor-7): the input is a well-formed
// generated secret (APIKeySecretPrefix plus 43 base64url characters). The
// function is defensive regardless: it never echoes back an input that lacks
// the credential prefix or is shorter than the prefix length — such input
// yields only the fixed, non-secret prefix — so a malformed value can never
// leak secret material through a display prefix.
func APIKeySecretPrefixOf(raw string) string {
	if !strings.HasPrefix(raw, APIKeySecretPrefix) || len(raw) < apiKeyPrefixLength {
		return APIKeySecretPrefix
	}
	return raw[:apiKeyPrefixLength]
}

// APIKeyStore is the API-key repository over the application_api_keys,
// application_api_key_grants, and application_api_key_role_assignments
// tables. The zero value is not usable; construct one with NewAPIKeyStore.
//
// Verb families follow the package convention:
//   - key identity: Create / Get / List / Rotate / Disable / Enable / Revoke;
//   - authentication: Authenticate (keyed-hash lookup, state/expiry/overlap
//     enforcement, last-used touch);
//   - direct grants: Grant / RevokeGrant / ListGrantsForAPIKey;
//   - role assignments: AssignRole / UnassignRole / ListRoleAssignmentsForAPIKey.
//
// The effective-scopes union read the engine consumes for api-key subjects
// lives here (ListEffectiveScopesForAPIKey), mirroring
// GrantStore.ListEffectiveScopesForUser.
type APIKeyStore struct {
	db      DBTX
	rebind  Rebinder
	now     func() time.Time
	newID   func() (string, error)
	hmacKey []byte
	hooks   TxHooks
}

// NewAPIKeyStore builds the repository over db. hmacKey is the durable
// API-key HMAC key from the internal/secrets store; it is required and must
// be at least MinAPIKeyHMACKeyBytes (256 bits), because only a strongly keyed
// hash may be persisted (AUTH-008; P2-004 round-1 tests-m7). It panics on nil
// or weak required dependencies, which are programmer errors.
func NewAPIKeyStore(db DBTX, rebind Rebinder, hmacKey []byte, options ...StoreOption) *APIKeyStore {
	if db == nil {
		panic("domain: NewAPIKeyStore requires a database handle")
	}
	if rebind == nil {
		panic("domain: NewAPIKeyStore requires a rebinder")
	}
	if len(hmacKey) < MinAPIKeyHMACKeyBytes {
		panic("domain: NewAPIKeyStore requires an API-key HMAC key of at least 32 bytes")
	}
	cfg := newStoreConfig(options)
	return &APIKeyStore{
		db:      db,
		rebind:  rebind,
		now:     cfg.now,
		newID:   cfg.newID,
		hmacKey: append([]byte(nil), hmacKey...),
		hooks:   cfg.hooks,
	}
}

// rowScanner is the shared Scan surface of *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanAPIKey scans one API-key row from apiKeyColumns order, converting the
// nullable columns and the state string.
func scanAPIKey(scanner rowScanner) (APIKey, error) {
	var (
		key                                 APIKey
		state                               string
		createdBy, expiresAt, lastUsedAt    sql.NullString
		rotatedAt, prevHash, prevValidUntil sql.NullString
		createdAt                           string
	)
	if err := scanner.Scan(
		&key.ID, &key.ApplicationID, &key.Name, &key.KeyPrefix, &key.KeyHash, &state,
		&createdBy, &createdAt, &expiresAt, &lastUsedAt, &rotatedAt, &prevHash, &prevValidUntil,
	); err != nil {
		return APIKey{}, err
	}
	key.State = APIKeyState(state)
	key.CreatedBy = createdBy.String
	parsed, err := parseTimestamp(createdAt)
	if err != nil {
		return APIKey{}, fmt.Errorf("parse created_at: %w", err)
	}
	key.CreatedAt = parsed
	if expiresAt.Valid {
		value, err := parseTimestamp(expiresAt.String)
		if err != nil {
			return APIKey{}, fmt.Errorf("parse expires_at: %w", err)
		}
		key.ExpiresAt = &value
	}
	if lastUsedAt.Valid {
		value, err := parseTimestamp(lastUsedAt.String)
		if err != nil {
			return APIKey{}, fmt.Errorf("parse last_used_at: %w", err)
		}
		key.LastUsedAt = &value
	}
	if rotatedAt.Valid {
		value, err := parseTimestamp(rotatedAt.String)
		if err != nil {
			return APIKey{}, fmt.Errorf("parse rotated_at: %w", err)
		}
		key.RotatedAt = &value
	}
	key.PreviousKeyHash = prevHash.String
	if prevValidUntil.Valid {
		value, err := parseTimestamp(prevValidUntil.String)
		if err != nil {
			return APIKey{}, fmt.Errorf("parse previous_valid_until: %w", err)
		}
		key.PreviousValidUntil = &value
	}
	return key, nil
}

// nullableTimestamp renders a *time.Time for storage: RFC3339Nano UTC, or nil
// for SQL NULL.
func nullableTimestamp(value *time.Time) any {
	if value == nil {
		return nil
	}
	return formatTimestamp(*value)
}

// nullableString renders a string for storage, mapping "" to SQL NULL for the
// nullable metadata columns.
func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// Create inserts one new active API key, generating its id and secret
// internally. It returns the stored key and the raw secret, which is shown
// exactly once and never persisted (AUTH-008). It is the convenience path for
// fixture seeding and standalone use; the P2-004 service pre-commits the id
// before the idempotency flow and calls CreateWithID so the result summary
// and audit event can name the key (quality m8).
func (s *APIKeyStore) Create(ctx context.Context, applicationID, name, createdBy string, expiresAt *time.Time) (APIKey, string, error) {
	id, err := s.newID()
	if err != nil {
		return APIKey{}, "", err
	}
	return s.CreateWithID(ctx, id, applicationID, name, createdBy, expiresAt)
}

// CreateWithID inserts one new active API key with a caller-supplied id,
// generating its secret internally. It returns the stored key and the raw
// secret, which is shown exactly once and never persisted (AUTH-008). A
// missing application returns ErrApplicationNotFound. The key hash is over a
// fresh random secret, so no realistic unique conflict exists; the insert is
// a plain INSERT inside the caller's transaction.
func (s *APIKeyStore) CreateWithID(ctx context.Context, id, applicationID, name, createdBy string, expiresAt *time.Time) (APIKey, string, error) {
	if err := ValidateDisplayName(name); err != nil {
		return APIKey{}, "", err
	}
	if expiresAt != nil && !expiresAt.After(s.now()) {
		return APIKey{}, "", fmt.Errorf("%w: expiration must be in the future", ErrInvalidDescriptor)
	}
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return APIKey{}, "", err
	}
	rawSecret, err := GenerateAPIKeySecret()
	if err != nil {
		return APIKey{}, "", err
	}
	key := APIKey{
		ID:            id,
		ApplicationID: applicationID,
		Name:          name,
		KeyPrefix:     APIKeySecretPrefixOf(rawSecret),
		KeyHash:       HashAPIKeySecret(s.hmacKey, rawSecret),
		State:         APIKeyStateActive,
		CreatedBy:     createdBy,
		CreatedAt:     s.now(),
		ExpiresAt:     expiresAt,
	}
	err = storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		_, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"INSERT INTO application_api_keys (id, application_id, name, key_prefix, key_hash, state, created_by, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)"),
			key.ID, key.ApplicationID, key.Name, key.KeyPrefix, key.KeyHash, string(key.State),
			nullableString(key.CreatedBy), formatTimestamp(key.CreatedAt), nullableTimestamp(key.ExpiresAt))
		return err
	})
	if err != nil {
		return APIKey{}, "", markStorage("create api key", err)
	}
	return key, rawSecret, nil
}

// Get reads one API key within the application. A missing key returns
// ErrAPIKeyNotFound.
func (s *APIKeyStore) Get(ctx context.Context, applicationID, id string) (APIKey, error) {
	row := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT "+apiKeyColumns+" FROM application_api_keys WHERE application_id = ? AND id = ?"),
		applicationID, id)
	key, err := scanAPIKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return APIKey{}, ErrAPIKeyNotFound
	}
	if err != nil {
		return APIKey{}, storageError("get api key", err)
	}
	return key, nil
}

// List returns the application's API keys ordered by id ascending for
// deterministic listings. Because key IDs are ULIDs whose leading 48 bits are
// the creation timestamp, id order IS creation order, and the ordering is
// served by the (application_id, id) index (P2-004 round-1 perf-m4). The raw
// secret and key hash are never meaningfully listable; callers display
// KeyPrefix and metadata only.
func (s *APIKeyStore) List(ctx context.Context, applicationID string) ([]APIKey, error) {
	rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(
		"SELECT "+apiKeyColumns+" FROM application_api_keys WHERE application_id = ? ORDER BY id ASC"),
		applicationID)
	if err != nil {
		return nil, storageError("list api keys", err)
	}
	defer func() { _ = rows.Close() }()
	var keys []APIKey
	for rows.Next() {
		key, err := scanAPIKey(rows)
		if err != nil {
			return nil, storageError("list api keys", err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list api keys", err)
	}
	return keys, nil
}

// RotationOverlapError reports a rotation refused because a previous secret
// is still inside its overlap window (the window doubles as a rotation
// cooldown). It carries the remaining cooldown so the service can hint
// Retry-After accurately (P2-004 R2 ux-m3). It unwraps to
// ErrAPIKeyRotationOverlap, so errors.Is classification and the
// domain-sentinel pass-through in markStorage are unchanged.
type RotationOverlapError struct {
	// RetryAfter is the remaining cooldown before a rotation is accepted.
	RetryAfter time.Duration
}

// Error implements the error interface.
func (e *RotationOverlapError) Error() string {
	return fmt.Sprintf("%s (retry after %s)", ErrAPIKeyRotationOverlap, e.RetryAfter.Round(time.Second))
}

// Unwrap returns the sentinel so errors.Is(err, ErrAPIKeyRotationOverlap) holds.
func (e *RotationOverlapError) Unwrap() error { return ErrAPIKeyRotationOverlap }

// Rotate replaces an API key's secret, returning the updated key and the new
// raw secret (shown once). The current hash moves to previous_key_hash, valid
// until now+overlap, so both the old and new secrets authenticate during the
// short configurable overlap (AUTH-008); after it only the new secret does.
//
// Rotation is deliberately guarded so a caller never receives a secret that
// cannot authenticate (P2-004 round-1 F2, ux-m1, spec-minor-4):
//
//   - State guard: only an ACTIVE, unexpired key may be rotated. A revoked,
//     disabled, or expired key returns its sentinel (ErrAPIKeyRevoked,
//     ErrAPIKeyDisabled, ErrAPIKeyExpired) rather than a dead secret. The
//     guard is evaluated on the SELECT snapshot AND re-checked in the UPDATE
//     (WHERE state = 'active'), so a concurrent disable/revoke that commits
//     between the two still fails the rotation (R2 TOCTOU hardening) instead
//     of returning a secret for a key that is no longer active.
//   - Overlap cooldown (ux-m1 decision): a rotation is refused with
//     ErrAPIKeyRotationOverlap while a previous secret is still inside its
//     overlap window. The window therefore doubles as a rotation cooldown, so
//     no valid secret is ever cut early by a stacked rotation and every
//     issued secret is guaranteed its full overlap window.
//   - Optimistic guard (F2 + R2 TOCTOU): the UPDATE applies only WHERE
//     key_hash still equals the hash read in this transaction AND state is
//     still 'active'. A concurrent modification (rotation, disable, or
//     revoke) matches 0 rows; the already-generated secret is discarded
//     without ever being returned, and the row is re-read to report the
//     accurate sentinel (ErrAPIKeyConcurrentRotation, ErrAPIKeyDisabled,
//     ErrAPIKeyRevoked, or ErrAPIKeyExpired). Two rotations can never both
//     issue a secret from the same base hash and orphan one. On PostgreSQL
//     the row lock plus WHERE re-evaluation under READ COMMITTED makes exactly
//     one concurrent rotation win; on SQLite the write serialization (BEGIN
//     IMMEDIATE) plus the same guard gives the identical outcome.
//
// A missing key returns ErrAPIKeyNotFound.
func (s *APIKeyStore) Rotate(ctx context.Context, applicationID, id string, overlap time.Duration) (APIKey, string, error) {
	if overlap < 0 {
		return APIKey{}, "", fmt.Errorf("%w: rotation overlap must not be negative", ErrInvalidDescriptor)
	}
	now := s.now()
	var (
		rotated   APIKey
		rawSecret string
	)
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		current, err := getAPIKeyTx(txCtx, tx, s.rebind, applicationID, id)
		if err != nil {
			return err
		}
		// State guard (SELECT snapshot): refuse a key that is already
		// non-active or expired. The UPDATE below re-checks state = 'active',
		// so a concurrent disable/revoke that commits after this read still
		// fails the rotation rather than returning a dead secret.
		switch current.State {
		case APIKeyStateRevoked:
			return ErrAPIKeyRevoked
		case APIKeyStateDisabled:
			return ErrAPIKeyDisabled
		}
		if current.ExpiresAt != nil && !now.Before(*current.ExpiresAt) {
			return ErrAPIKeyExpired
		}
		// Overlap cooldown: refuse to stack a rotation while a previous
		// secret is still inside its window (ux-m1). The typed error carries
		// the remaining cooldown so the service can hint Retry-After (R2 ux-m3).
		if current.PreviousValidUntil != nil && now.Before(*current.PreviousValidUntil) {
			return &RotationOverlapError{RetryAfter: current.PreviousValidUntil.Sub(now)}
		}
		// Generate the secret after the state/cooldown guards (so those
		// rejections mint nothing) but before the optimistic UPDATE guard:
		// the new hash is needed for the UPDATE, so a guard failure below
		// discards the already-generated secret without ever returning it
		// (R2 quality-m1: minted but discarded, never returned).
		secret, err := GenerateAPIKeySecret()
		if err != nil {
			return err
		}
		validUntil := now.Add(overlap)
		newHash := HashAPIKeySecret(s.hmacKey, secret)
		newPrefix := APIKeySecretPrefixOf(secret)
		// Optimistic guard (F2 + R2 TOCTOU): match the hash read above AND
		// require the key to still be active, so a concurrent rotation,
		// disable, or revoke that commits between the SELECT and this UPDATE
		// matches 0 rows instead of letting the rotation succeed on a stale
		// snapshot.
		result, err := tx.ExecContext(txCtx, s.rebind.Rebind(
			"UPDATE application_api_keys SET key_hash = ?, key_prefix = ?, previous_key_hash = ?, previous_valid_until = ?, rotated_at = ? WHERE application_id = ? AND id = ? AND key_hash = ? AND state = ?"),
			newHash, newPrefix, nullableString(current.KeyHash), formatTimestamp(validUntil), formatTimestamp(now),
			applicationID, id, current.KeyHash, string(APIKeyStateActive))
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			// A concurrent modification (rotation, disable, or revoke) changed
			// the row after our SELECT. The generated secret is discarded,
			// never returned. Re-read to report the accurate sentinel rather
			// than a misleading generic conflict.
			latest, rerr := getAPIKeyTx(txCtx, tx, s.rebind, applicationID, id)
			if rerr != nil {
				return rerr
			}
			switch latest.State {
			case APIKeyStateRevoked:
				return ErrAPIKeyRevoked
			case APIKeyStateDisabled:
				return ErrAPIKeyDisabled
			}
			if latest.ExpiresAt != nil && !now.Before(*latest.ExpiresAt) {
				return ErrAPIKeyExpired
			}
			return ErrAPIKeyConcurrentRotation
		}
		rotated = current
		rotated.KeyHash = newHash
		rotated.KeyPrefix = newPrefix
		rotated.PreviousKeyHash = current.KeyHash
		rotated.PreviousValidUntil = &validUntil
		rotated.RotatedAt = &now
		rawSecret = secret
		return nil
	})
	if err != nil {
		return APIKey{}, "", markStorage("rotate api key", err)
	}
	return rotated, rawSecret, nil
}

// getAPIKeyTx reads one API key inside the caller's transaction, mapping a
// missing row to ErrAPIKeyNotFound.
func getAPIKeyTx(ctx context.Context, tx DBTX, rebind Rebinder, applicationID, id string) (APIKey, error) {
	row := tx.QueryRowContext(ctx, rebind.Rebind(
		"SELECT "+apiKeyColumns+" FROM application_api_keys WHERE application_id = ? AND id = ?"),
		applicationID, id)
	key, err := scanAPIKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return APIKey{}, ErrAPIKeyNotFound
	}
	if err != nil {
		return APIKey{}, storageError("get api key", err)
	}
	return key, nil
}

// Disable moves an active API key to the disabled state. An already-disabled
// key is a no-op (idempotent); a revoked key returns ErrAPIKeyRevoked; a
// missing key returns ErrAPIKeyNotFound.
func (s *APIKeyStore) Disable(ctx context.Context, applicationID, id string) error {
	return s.setState(ctx, applicationID, id, APIKeyStateDisabled)
}

// Enable moves a disabled API key back to the active state. An already-active
// key is a no-op (idempotent); a revoked key returns ErrAPIKeyRevoked; a
// missing key returns ErrAPIKeyNotFound.
func (s *APIKeyStore) Enable(ctx context.Context, applicationID, id string) error {
	return s.setState(ctx, applicationID, id, APIKeyStateActive)
}

// setState transitions a key to target, enforcing the lifecycle rules:
// revocation is permanent (a revoked key never leaves the revoked state),
// reaching the target state already is an idempotent no-op, and enabling an
// expired key is refused with ErrAPIKeyExpired because it would report success
// for a credential that still cannot authenticate (P2-004 round-1
// spec-minor-4). Disabling an expired key is harmless and allowed.
func (s *APIKeyStore) setState(ctx context.Context, applicationID, id string, target APIKeyState) error {
	now := s.now()
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		current, err := getAPIKeyTx(txCtx, tx, s.rebind, applicationID, id)
		if err != nil {
			return err
		}
		if current.State == APIKeyStateRevoked {
			return ErrAPIKeyRevoked
		}
		if current.State == target {
			return nil
		}
		if target == APIKeyStateActive && current.ExpiresAt != nil && !now.Before(*current.ExpiresAt) {
			return ErrAPIKeyExpired
		}
		_, err = tx.ExecContext(txCtx, s.rebind.Rebind(
			"UPDATE application_api_keys SET state = ? WHERE application_id = ? AND id = ?"),
			string(target), applicationID, id)
		return err
	})
	if err != nil {
		return markStorage("set api key state", err)
	}
	return nil
}

// Revoke permanently revokes an API key (AUTH-008 immediate revocation). The
// state check in evaluateAPIKeyAuth dominates every other check, so after
// revocation NEITHER the current secret NOR a rotation-overlap previous
// secret authenticates — both match the row and are rejected as revoked. The
// previous hash is deliberately retained (not purged) so the revocation is
// reported consistently as ErrAPIKeyRevoked for any formerly valid secret and
// the row keeps its full audit trail; the retained hash is inert because the
// revoked state is checked first and revocation is permanent. An
// already-revoked key is a no-op (idempotent); a missing key returns
// ErrAPIKeyNotFound.
func (s *APIKeyStore) Revoke(ctx context.Context, applicationID, id string) error {
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		current, err := getAPIKeyTx(txCtx, tx, s.rebind, applicationID, id)
		if err != nil {
			return err
		}
		if current.State == APIKeyStateRevoked {
			return nil
		}
		_, err = tx.ExecContext(txCtx, s.rebind.Rebind(
			"UPDATE application_api_keys SET state = ? WHERE application_id = ? AND id = ?"),
			string(APIKeyStateRevoked), applicationID, id)
		return err
	})
	if err != nil {
		return markStorage("revoke api key", err)
	}
	return nil
}

// evaluateAPIKeyAuth reports whether one candidate row authenticates a
// presented secret whose keyed hash is hash at instant now. It returns nil
// when the key is usable, else the specific sentinel: revoked, disabled,
// expired (past expires_at), or expired (a previous-hash match past its
// rotation-overlap window). A current-hash match is not bound by the overlap
// window.
func evaluateAPIKeyAuth(key APIKey, hash string, now time.Time) error {
	switch key.State {
	case APIKeyStateRevoked:
		return ErrAPIKeyRevoked
	case APIKeyStateDisabled:
		return ErrAPIKeyDisabled
	}
	if key.ExpiresAt != nil && !now.Before(*key.ExpiresAt) {
		return ErrAPIKeyExpired
	}
	if subtle.ConstantTimeCompare([]byte(key.KeyHash), []byte(hash)) != 1 {
		// The row matched via previous_key_hash: the rotation-overlap window
		// must still be open.
		if key.PreviousValidUntil == nil || !now.Before(*key.PreviousValidUntil) {
			return ErrAPIKeyExpired
		}
	}
	return nil
}

// Authenticate verifies a presented raw API-key secret and returns the
// matching key, enforcing the full lifecycle (AUTH-008): the keyed-hash
// lookup matches the current secret or a rotation-overlap previous secret
// still inside its window; a revoked, disabled, or expired key is rejected
// with its specific sentinel; an unknown secret returns ErrAPIKeyNotFound so
// a presented secret never reveals whether a key exists.
//
// The lookup is ONE statement observing one snapshot on both backends
// (ARC-003). The raw secret is never persisted; only its keyed hash is
// compared, in constant time.
//
// Last-used metadata (AUTH-008) is updated on success BEST-EFFORT and
// THROTTLED (P2-004 round-1 spec-minor-3 / perf-m1): at most one write per
// key per LastUsedThrottle window, and a touch failure never rejects an
// otherwise valid authentication — the metadata is observational, not part of
// the credential decision.
func (s *APIKeyStore) Authenticate(ctx context.Context, rawSecret string) (APIKey, error) {
	if rawSecret == "" {
		return APIKey{}, ErrAPIKeyNotFound
	}
	hash := HashAPIKeySecret(s.hmacKey, rawSecret)
	now := s.now()
	rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(
		"SELECT "+apiKeyColumns+" FROM application_api_keys WHERE key_hash = ? OR previous_key_hash = ?"),
		hash, hash)
	if err != nil {
		return APIKey{}, storageError("authenticate api key", err)
	}
	var (
		matched  APIKey
		found    bool
		firstErr error
	)
	for rows.Next() {
		key, err := scanAPIKey(rows)
		if err != nil {
			_ = rows.Close()
			return APIKey{}, storageError("authenticate api key", err)
		}
		found = true
		if err := evaluateAPIKeyAuth(key, hash, now); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		matched = key
		break
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return APIKey{}, storageError("authenticate api key", err)
	}
	if err := rows.Close(); err != nil {
		return APIKey{}, storageError("authenticate api key", err)
	}
	if !found {
		return APIKey{}, ErrAPIKeyNotFound
	}
	if firstErr != nil && matched.ID == "" {
		return APIKey{}, firstErr
	}
	// Touch the last-used metadata on success, best-effort and throttled:
	// skip the write when the stored value is fresh enough, and never fail the
	// authentication because an observational metadata write failed.
	if matched.LastUsedAt == nil || now.Sub(*matched.LastUsedAt) >= LastUsedThrottle {
		if _, err := s.db.ExecContext(ctx, s.rebind.Rebind(
			"UPDATE application_api_keys SET last_used_at = ? WHERE application_id = ? AND id = ?"),
			formatTimestamp(now), matched.ApplicationID, matched.ID); err == nil {
			matched.LastUsedAt = &now
		}
	}
	return matched, nil
}

// requireApplication returns ErrApplicationNotFound unless the application
// exists; the foreign key remains the integrity backstop against concurrent
// deletes.
func (s *APIKeyStore) requireApplication(ctx context.Context, applicationID string) error {
	var one int
	err := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT 1 FROM applications WHERE id = ?"), applicationID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrApplicationNotFound
	}
	if err != nil {
		return storageError("check application exists", err)
	}
	return nil
}

// requireNotRevoked returns ErrAPIKeyNotFound when the key is missing and
// ErrAPIKeyRevoked when it exists but is revoked, so no meaningless permanent
// grant or role assignment is issued against a revoked key (P2-004 round-1
// ux-m2). Disabled or expired keys may be pre-provisioned: the lifecycle filter
// in ListEffectiveScopesForAPIKey keeps their grants inert until the key is
// active again, so storing the grant is harmless and takes effect on re-enable.
func (s *APIKeyStore) requireNotRevoked(ctx context.Context, applicationID, id string) error {
	var state string
	err := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT state FROM application_api_keys WHERE application_id = ? AND id = ?"), applicationID, id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAPIKeyNotFound
	}
	if err != nil {
		return storageError("check api key state", err)
	}
	if APIKeyState(state) == APIKeyStateRevoked {
		return ErrAPIKeyRevoked
	}
	return nil
}

// requireRole returns ErrRoleNotFound unless the role exists in the
// application; the composite foreign key remains the integrity backstop.
func (s *APIKeyStore) requireRole(ctx context.Context, applicationID, slug string) error {
	var one int
	err := s.db.QueryRowContext(ctx, s.rebind.Rebind(
		"SELECT 1 FROM application_roles WHERE application_id = ? AND slug = ?"), applicationID, slug).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRoleNotFound
	}
	if err != nil {
		return storageError("check role exists", err)
	}
	return nil
}

// Grant issues one direct scoped grant to an existing API key (AUTH-004). A
// duplicate (application, api key, scope) returns ErrDuplicateAPIKeyGrant; a
// missing key or application returns ErrAPIKeyNotFound or
// ErrApplicationNotFound; a revoked key returns ErrAPIKeyRevoked (ux-m2). The
// scope shape is validated here; the interpreted vocabulary level rules are
// enforced at issuance by the service layer (ADR-0002 keeps this package
// authz-free).
func (s *APIKeyStore) Grant(ctx context.Context, applicationID, apiKeyID string, scope Scope) (APIKeyGrant, error) {
	if err := ValidateScope(scope); err != nil {
		return APIKeyGrant{}, err
	}
	if err := s.requireApplication(ctx, applicationID); err != nil {
		return APIKeyGrant{}, err
	}
	if err := s.requireNotRevoked(ctx, applicationID, apiKeyID); err != nil {
		return APIKeyGrant{}, err
	}
	grant := APIKeyGrant{
		ApplicationID: applicationID,
		APIKeyID:      apiKeyID,
		Scope:         scope,
		CreatedAt:     s.now(),
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		inserted, err := insertOnConflictDoNothing(txCtx, tx, s.rebind,
			"INSERT INTO application_api_key_grants (application_id, api_key_id, scope, created_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING",
			grant.ApplicationID, grant.APIKeyID, string(grant.Scope), formatTimestamp(grant.CreatedAt))
		if err != nil {
			return err
		}
		if !inserted {
			return fmt.Errorf("%w: application %q api key %q scope %q", ErrDuplicateAPIKeyGrant, grant.ApplicationID, grant.APIKeyID, grant.Scope)
		}
		return nil
	})
	if err != nil {
		return APIKeyGrant{}, markStorage("grant api key scope", err)
	}
	return grant, nil
}

// RevokeGrant deletes one direct API-key grant. A missing grant returns
// ErrAPIKeyGrantNotFound. Revocation takes effect immediately because
// authorization reads current rows (P2-001).
func (s *APIKeyStore) RevokeGrant(ctx context.Context, applicationID, apiKeyID string, scope Scope) error {
	if err := ValidateScope(scope); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, s.rebind.Rebind(
		"DELETE FROM application_api_key_grants WHERE application_id = ? AND api_key_id = ? AND scope = ?"),
		applicationID, apiKeyID, string(scope))
	if err != nil {
		return storageError("revoke api key grant", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return storageError("revoke api key grant rows affected", err)
	}
	if affected == 0 {
		return ErrAPIKeyGrantNotFound
	}
	return nil
}

// ListGrantsForAPIKey returns the key's direct grants within one application,
// ordered by scope ascending for deterministic listings.
func (s *APIKeyStore) ListGrantsForAPIKey(ctx context.Context, applicationID, apiKeyID string) ([]APIKeyGrant, error) {
	rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(
		"SELECT application_id, api_key_id, scope, created_at FROM application_api_key_grants WHERE application_id = ? AND api_key_id = ? ORDER BY scope ASC"),
		applicationID, apiKeyID)
	if err != nil {
		return nil, storageError("list api key grants", err)
	}
	defer func() { _ = rows.Close() }()
	var grants []APIKeyGrant
	for rows.Next() {
		var (
			grant     APIKeyGrant
			scope     string
			createdAt string
		)
		if err := rows.Scan(&grant.ApplicationID, &grant.APIKeyID, &scope, &createdAt); err != nil {
			return nil, storageError("list api key grants", err)
		}
		parsed, err := parseTimestamp(createdAt)
		if err != nil {
			return nil, storageError("list api key grants", fmt.Errorf("parse created_at: %w", err))
		}
		grant.Scope = Scope(scope)
		grant.CreatedAt = parsed
		grants = append(grants, grant)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list api key grants", err)
	}
	return grants, nil
}

// AssignRole assigns one existing role to an existing API key within the
// application (AUTH-004). A duplicate (application, api key, role) returns
// ErrDuplicateAPIKeyRoleAssignment; a missing role returns ErrRoleNotFound; a
// missing key returns ErrAPIKeyNotFound; a revoked key returns
// ErrAPIKeyRevoked (ux-m2).
func (s *APIKeyStore) AssignRole(ctx context.Context, applicationID, apiKeyID, roleSlug string) (APIKeyRoleAssignment, error) {
	if err := s.requireNotRevoked(ctx, applicationID, apiKeyID); err != nil {
		return APIKeyRoleAssignment{}, err
	}
	if err := s.requireRole(ctx, applicationID, roleSlug); err != nil {
		return APIKeyRoleAssignment{}, err
	}
	assignment := APIKeyRoleAssignment{
		ApplicationID: applicationID,
		APIKeyID:      apiKeyID,
		RoleSlug:      roleSlug,
		CreatedAt:     s.now(),
	}
	err := storeTx(ctx, s.db, s.hooks, func(txCtx context.Context, tx DBTX) error {
		inserted, err := insertOnConflictDoNothing(txCtx, tx, s.rebind,
			"INSERT INTO application_api_key_role_assignments (application_id, api_key_id, role_slug, created_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING",
			assignment.ApplicationID, assignment.APIKeyID, assignment.RoleSlug, formatTimestamp(assignment.CreatedAt))
		if err != nil {
			return err
		}
		if !inserted {
			return fmt.Errorf("%w: application %q api key %q role %q", ErrDuplicateAPIKeyRoleAssignment, assignment.ApplicationID, assignment.APIKeyID, assignment.RoleSlug)
		}
		return nil
	})
	if err != nil {
		return APIKeyRoleAssignment{}, markStorage("assign api key role", err)
	}
	return assignment, nil
}

// UnassignRole removes one API-key role assignment. Revocation takes effect
// immediately because authorization reads current rows (P2-001). A missing
// assignment returns ErrAPIKeyRoleAssignmentNotFound.
func (s *APIKeyStore) UnassignRole(ctx context.Context, applicationID, apiKeyID, roleSlug string) error {
	result, err := s.db.ExecContext(ctx, s.rebind.Rebind(
		"DELETE FROM application_api_key_role_assignments WHERE application_id = ? AND api_key_id = ? AND role_slug = ?"),
		applicationID, apiKeyID, roleSlug)
	if err != nil {
		return storageError("unassign api key role", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return storageError("unassign api key role rows affected", err)
	}
	if affected == 0 {
		return ErrAPIKeyRoleAssignmentNotFound
	}
	return nil
}

// ListRoleAssignmentsForAPIKey returns the key's role assignments within one
// application, ordered by role slug ascending for deterministic listings.
func (s *APIKeyStore) ListRoleAssignmentsForAPIKey(ctx context.Context, applicationID, apiKeyID string) ([]APIKeyRoleAssignment, error) {
	rows, err := s.db.QueryContext(ctx, s.rebind.Rebind(
		"SELECT application_id, api_key_id, role_slug, created_at FROM application_api_key_role_assignments WHERE application_id = ? AND api_key_id = ? ORDER BY role_slug ASC"),
		applicationID, apiKeyID)
	if err != nil {
		return nil, storageError("list api key role assignments", err)
	}
	defer func() { _ = rows.Close() }()
	var assignments []APIKeyRoleAssignment
	for rows.Next() {
		var (
			assignment APIKeyRoleAssignment
			createdAt  string
		)
		if err := rows.Scan(&assignment.ApplicationID, &assignment.APIKeyID, &assignment.RoleSlug, &createdAt); err != nil {
			return nil, storageError("list api key role assignments", err)
		}
		parsed, err := parseTimestamp(createdAt)
		if err != nil {
			return nil, storageError("list api key role assignments", fmt.Errorf("parse created_at: %w", err))
		}
		assignment.CreatedAt = parsed
		assignments = append(assignments, assignment)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list api key role assignments", err)
	}
	return assignments, nil
}

// ListEffectiveScopesForAPIKey returns the distinct scope strings an ACTIVE,
// unexpired API key holds within one application from BOTH direct grants
// (application_api_key_grants) and role assignments
// (application_api_key_role_assignments joined with the shared
// application_role_grants), computed in ONE statement (ADR-0031 §6).
//
// Lifecycle enforcement (AUTH-008, P2-004 round-1 F1): the key row is read in
// the SAME statement as the grant union through a LEFT JOIN, so the key's
// state and expiry are observed in one snapshot and a revoked, disabled, or
// expired key returns an EMPTY set — the engine therefore denies a revoked or
// disabled key immediately on re-derivation (after the mutation path's cache
// invalidation), instead of serving grants that outlive the key. This makes
// the engine revocation-aware rather than relying solely on pre-authentication.
// The state/expiry filter is applied in Go over the joined key columns because
// RFC3339Nano timestamps have variable-width fractional seconds and do NOT
// compare chronologically as TEXT.
//
// A single SELECT observes one snapshot on both backends (ARC-003), so a
// concurrent grant or assignment mutation cannot tear the union between two
// separate reads. UNION (not UNION ALL) deduplicates scopes reachable through
// both paths. A missing key, a non-active key, an expired key, and a key with
// no grants all return an empty set, never an error, so evaluation stays
// default-deny. The store performs no coverage evaluation; interpretation
// belongs to internal/authz.
//
// Cache note: the engine caches the returned (already-filtered) scope set. A
// revocation or disable is event-driven and invalidates the cache, so denial
// is immediate; an expiry is time-driven and is enforced exactly at
// authentication (Authenticate, uncached) and at the engine after the
// decision-input cache's TTL backstop or an explicit invalidation.
func (s *APIKeyStore) ListEffectiveScopesForAPIKey(ctx context.Context, applicationID, apiKeyID string) ([]Scope, error) {
	now := s.now()
	// The subquery is already filtered to the one target (application_id,
	// api_key_id), and api_key_id is globally unique (it is the
	// application_api_keys primary key), so the JOIN needs only
	// s.api_key_id = k.id — the s.application_id = k.application_id conjunct
	// was redundant with the subquery's own application_id filter (R2 perf-m3).
	query := s.rebind.Rebind(
		`SELECT k.state, k.expires_at, s.scope
		 FROM application_api_keys k
		 LEFT JOIN (
		   SELECT api_key_id, scope FROM application_api_key_grants WHERE application_id = ? AND api_key_id = ?
		   UNION
		   SELECT a.api_key_id, g.scope FROM application_api_key_role_assignments a
		   JOIN application_role_grants g ON g.application_id = a.application_id AND g.role_slug = a.role_slug
		   WHERE a.application_id = ? AND a.api_key_id = ?
		 ) s ON s.api_key_id = k.id
		 WHERE k.application_id = ? AND k.id = ?
		 ORDER BY s.scope ASC`)
	rows, err := s.db.QueryContext(ctx, query, applicationID, apiKeyID, applicationID, apiKeyID, applicationID, apiKeyID)
	if err != nil {
		return nil, storageError("list effective scopes for api key", err)
	}
	defer func() { _ = rows.Close() }()
	var (
		scopes       []Scope
		keyState     string
		keyExpiresAt sql.NullString
		readKey      bool
	)
	for rows.Next() {
		var (
			rowState   string
			rowExpires sql.NullString
			rowScope   sql.NullString
		)
		if err := rows.Scan(&rowState, &rowExpires, &rowScope); err != nil {
			return nil, storageError("list effective scopes for api key", err)
		}
		if !readKey {
			// Every row carries the same key columns; capture them once.
			keyState = rowState
			keyExpiresAt = rowExpires
			readKey = true
		}
		if rowScope.Valid {
			scopes = append(scopes, Scope(rowScope.String))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, storageError("list effective scopes for api key", err)
	}
	if !readKey {
		// No such key in this application: default-deny empty set.
		return nil, nil
	}
	// Lifecycle filter (AUTH-008): only an active, unexpired key holds scopes.
	if APIKeyState(keyState) != APIKeyStateActive {
		return nil, nil
	}
	if keyExpiresAt.Valid {
		expiry, err := parseTimestamp(keyExpiresAt.String)
		if err != nil {
			return nil, storageError("list effective scopes for api key", fmt.Errorf("parse expires_at: %w", err))
		}
		if !now.Before(expiry) {
			return nil, nil
		}
	}
	return scopes, nil
}
