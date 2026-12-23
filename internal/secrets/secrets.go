// Package secrets implements durable server key management (implementation
// plan P1-005; requirements SEC-002, SEC-003, and ADR-0014's key-storage
// rule).
//
// # Scope
//
// P1-003 generated the Argon2id password-hash pepper fresh on every boot and
// P1-004 generated the OIDC PKCE derivation key fresh on every boot. That was
// safe only because no account could exist before the P1-005 bootstrap: a
// restart would have orphaned every stored password hash and invalidated
// in-flight OIDC flows. This package replaces both ephemeral keys with
// durable, named key material persisted in the instance_secrets table
// (migration 0008), and provides the same durable storage for the audit HMAC
// key (ADR-0014) and the bootstrap-credential HMAC key (ADR-0018 section 6).
//
// # Storage format
//
// Each row of instance_secrets holds one named key. The material column uses
// one of two versioned forms:
//
//   - "v1:<base64 nonce>:<base64 ciphertext>" — the key is encrypted at rest
//     with AES-256-GCM under a key-encryption key (KEK). The KEK comes from an
//     operator-provided secret file (ADR-0003 secret-file rules: regular file,
//     not a symlink, mode 0600 or stricter), so plaintext key material is
//     never stored beside the database (ADR-0014).
//   - "p1:<base64>" — the key is stored encoded but unencrypted. This form is
//     only used when no KEK is configured; SEC-003 explicitly allows an
//     unencrypted database volume at the operator's risk, and the store
//     reportsEncrypted=false so the composition root can log a warning.
//
// # Concurrency
//
// LoadOrCreate serializes creation per store instance with a mutex and
// resolves cross-process races with an INSERT ... ON CONFLICT DO NOTHING
// followed by a re-read, so two servers starting against the same fresh
// database converge on one key rather than orphaning each other's material.
package secrets

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// DB is the storage contract the store runs against: the neutral
// contract.DBTX. It is satisfied by *sql.DB and *contract.Handle, so the same
// code runs unchanged on SQLite and PostgreSQL (ARC-003).
type DB interface {
	contract.DBTX
}

// Sentinel errors returned by the Store.
var (
	// ErrNotFound reports a Load of a name with no stored material.
	ErrNotFound = errors.New("secrets: name not found")
	// ErrInvalidMaterial reports a stored row whose material cannot be
	// decoded or decrypted: the database content is corrupted or was written
	// under a different KEK.
	ErrInvalidMaterial = errors.New("secrets: invalid stored key material")
	// ErrKEKRequired reports an operation that needs a KEK when none is
	// configured.
	ErrKEKRequired = errors.New("secrets: key-encryption key required")
)

// Material format prefixes. The version prefix lets a future rotation add a
// new form without misreading existing rows.
const (
	encryptedPrefix = "v1:"
	plaintextPrefix = "p1:"
)

// Well-known secret names used by the server composition root. They are
// constants so a typo fails at compile time rather than orphaning key
// material under a misspelled row.
const (
	// NamePasswordPepper is the Argon2id password-hash pepper (ADR-0018
	// section 4): a keyed pepper separate from session, audit, backup, and
	// API-key keys.
	NamePasswordPepper = "password-pepper"
	// NameOIDCPKCE is the OIDC PKCE verifier derivation key (ADR-0018
	// section 5.1), separate from the pepper.
	NameOIDCPKCE = "oidc-pkce"
	// NameBootstrapCredential is the HMAC key for bootstrap/recovery
	// credential hashes (ADR-0018 section 6: only a keyed hash is stored).
	NameBootstrapCredential = "bootstrap-credential"
	// NameAPIKeyHash is the HMAC key for application-owned API-key secret
	// hashes (P2-004, AUTH-008: only a keyed hash is stored), separate from
	// the password pepper, session, audit, backup, and bootstrap keys.
	NameAPIKeyHash = "api-key-hash"
)

// The audit chain HMAC key material is deliberately NOT named here: audit keys
// are per-key_id, and the internal/audit package derives each material row name
// with audit.KeySecretName(keyID) so a future P7-003 rotation adds a new row
// per key (review M2).

// Store manages durable named key material over the instance_secrets table.
// The zero value is not usable; construct one with NewStore.
type Store struct {
	db      DB
	backend contract.Backend
	now     func() time.Time
	kek     []byte // nil when no KEK is configured
	kekSet  bool   // true when WithKEK was called, so an empty KEK is rejected
	mu      sync.Mutex
}

// StoreOption customizes a Store.
type StoreOption func(*Store)

// WithClock overrides the time source (tests).
func WithClock(now func() time.Time) StoreOption {
	return func(s *Store) { s.now = now }
}

// WithKEK sets the key-encryption key used to encrypt material at rest with
// AES-256-GCM. The KEK must be exactly 32 bytes; an empty or wrong-length KEK
// is rejected by NewStore rather than silently treated as "no KEK" (review:
// Quality minor#6). When WithKEK is never called, material is stored encoded
// but unencrypted and ReportsEncrypted returns false so the caller can warn
// the operator (SEC-003 operator risk).
func WithKEK(kek []byte) StoreOption {
	return func(s *Store) {
		s.kekSet = true
		s.kek = append([]byte(nil), kek...)
	}
}

// NewStore builds the durable secret store over db for backend.
func NewStore(db DB, backend contract.Backend, options ...StoreOption) (*Store, error) {
	s := &Store{db: db, backend: backend, now: func() time.Time { return time.Now().UTC() }}
	for _, option := range options {
		option(s)
	}
	if s.kekSet && len(s.kek) != 32 {
		return nil, fmt.Errorf("secrets: KEK must be exactly 32 bytes, got %d", len(s.kek))
	}
	return s, nil
}

// ReportsEncrypted reports whether material is encrypted at rest (a KEK is
// configured). The composition root logs a warning when this is false.
func (s *Store) ReportsEncrypted() bool { return s.kek != nil }

// Load returns the decoded key material for name. It returns ErrNotFound when
// no row exists and ErrInvalidMaterial when the stored row cannot be decoded
// or decrypted.
func (s *Store) Load(ctx context.Context, name string) ([]byte, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	var material string
	err := s.db.QueryRowContext(ctx, s.backend.Rebind(
		"SELECT material FROM instance_secrets WHERE name = ?"), name).Scan(&material)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("secrets: load %q: %w", name, err)
	}
	return s.decode(name, material)
}

// LoadOrCreate returns the durable key material for name, generating and
// persisting a fresh random key of generateBytes bytes when no row exists.
// The generated key is returned exactly once to the caller and thereafter
// only ever loaded from durable storage, so a restart sees the same key.
func (s *Store) LoadOrCreate(ctx context.Context, name string, generateBytes int) ([]byte, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	if generateBytes < 16 {
		return nil, fmt.Errorf("secrets: refusing to generate a key shorter than 16 bytes for %q", name)
	}
	if material, err := s.Load(ctx, name); err == nil {
		return material, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	// Serialize creation within this process; the INSERT ... ON CONFLICT
	// path below resolves cross-process races.
	s.mu.Lock()
	defer s.mu.Unlock()

	// Re-check after taking the lock: another goroutine may have created the
	// row while we waited.
	if material, err := s.Load(ctx, name); err == nil {
		return material, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	fresh := make([]byte, generateBytes)
	if _, err := rand.Read(fresh); err != nil {
		return nil, fmt.Errorf("secrets: generate key for %q: %w", name, err)
	}
	material, err := s.encode(name, fresh)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC().Format(time.RFC3339Nano)
	insert := s.backend.Rebind(`INSERT INTO instance_secrets (name, material, created_at, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (name) DO NOTHING`)
	if _, err := s.db.ExecContext(ctx, insert, name, material, now, now); err != nil {
		return nil, fmt.Errorf("secrets: store key %q: %w", name, err)
	}
	// Read back the winning row: on a cross-process race the ON CONFLICT
	// clause kept the other process's material, and that material is the
	// durable key every caller must converge on.
	return s.Load(ctx, name)
}

// Delete removes the key material for name. It is used by rotation drills and
// tests; production rotation adds a new name and retires the old one rather
// than deleting in place.
func (s *Store) Delete(ctx context.Context, name string) error {
	if err := validName(name); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, s.backend.Rebind(
		"DELETE FROM instance_secrets WHERE name = ?"), name); err != nil {
		return fmt.Errorf("secrets: delete %q: %w", name, err)
	}
	return nil
}

// validName rejects empty or oversized secret names before they reach SQL.
func validName(name string) error {
	if name == "" || len(name) > 128 || strings.TrimSpace(name) != name {
		return fmt.Errorf("secrets: invalid name %q", name)
	}
	return nil
}

// encode renders key material for storage, encrypting with the KEK when one
// is configured. The secret name is bound as AES-GCM additional authenticated
// data (AAD), so ciphertext cannot be swapped between instance_secrets rows
// undetected: decrypting a row under a different name fails authentication
// (review M3).
func (s *Store) encode(name string, plaintext []byte) (string, error) {
	if s.kek == nil {
		return plaintextPrefix + base64.StdEncoding.EncodeToString(plaintext), nil
	}
	block, err := aes.NewCipher(s.kek)
	if err != nil {
		return "", fmt.Errorf("secrets: init KEK cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("secrets: init GCM: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("secrets: generate nonce: %w", err)
	}
	ciphertext := gcm.Seal(nil, nonce, plaintext, []byte(name))
	return encryptedPrefix + base64.StdEncoding.EncodeToString(nonce) + ":" +
		base64.StdEncoding.EncodeToString(ciphertext), nil
}

// decode reverses encode. It returns ErrInvalidMaterial for any row that does
// not match a known form or fails authentication, so a corrupted or
// wrong-KEK row fails closed instead of returning garbage key material.
func (s *Store) decode(name, material string) ([]byte, error) {
	switch {
	case strings.HasPrefix(material, plaintextPrefix):
		data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(material, plaintextPrefix))
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %v", ErrInvalidMaterial, name, err)
		}
		if len(data) == 0 {
			return nil, fmt.Errorf("%w: %q: empty key material", ErrInvalidMaterial, name)
		}
		return data, nil
	case strings.HasPrefix(material, encryptedPrefix):
		if s.kek == nil {
			return nil, fmt.Errorf("%w: %q: row is encrypted but no KEK is configured", ErrInvalidMaterial, name)
		}
		rest := strings.TrimPrefix(material, encryptedPrefix)
		nonceB64, ciphertextB64, found := strings.Cut(rest, ":")
		if !found {
			return nil, fmt.Errorf("%w: %q: malformed encrypted material", ErrInvalidMaterial, name)
		}
		nonce, err := base64.StdEncoding.DecodeString(nonceB64)
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %v", ErrInvalidMaterial, name, err)
		}
		ciphertext, err := base64.StdEncoding.DecodeString(ciphertextB64)
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %v", ErrInvalidMaterial, name, err)
		}
		block, err := aes.NewCipher(s.kek)
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %v", ErrInvalidMaterial, name, err)
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %v", ErrInvalidMaterial, name, err)
		}
		// The secret name is the AAD bound at encode time; opening under a
		// different name fails authentication (ciphertext swap detection).
		plaintext, err := gcm.Open(nil, nonce, ciphertext, []byte(name))
		if err != nil {
			return nil, fmt.Errorf("%w: %q: decryption failed (wrong KEK, corrupted row, or name mismatch)", ErrInvalidMaterial, name)
		}
		return plaintext, nil
	default:
		return nil, fmt.Errorf("%w: %q: unknown material form", ErrInvalidMaterial, name)
	}
}
