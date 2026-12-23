// Package identity implements local account authentication and SPA session
// management (implementation plan P1-003; requirements AUTH-001, SEC-001,
// SEC-003).
//
// # Scope
//
// The package owns:
//
//   - Argon2id local password hashing with a keyed pepper and versioned PHC
//     strings (ADR-0018 section 4), including constant-time verification and
//     dummy-hash verification for unknown accounts.
//   - The user directory: create, look up by email or ID, disable/enable.
//     There is deliberately no public registration; bootstrap is P1-005.
//   - Opaque server-side SPA sessions: 256-bit CSPRNG session IDs stored only
//     as SHA-256 hashes, idle and absolute expiry, rotation with family
//     reuse detection, and single/family revocation (ADR-0018 section 3.1).
//   - Session-bound CSRF tokens (ADR-0018 section 3.2): 256 random bits,
//     server-side hash only, 24-hour rotation.
//   - Login rate limiting as ADR-0012 token buckets (per IP and per account).
//   - The HTTP layer: POST /v1/auth/login, GET /v1/auth/csrf, the SEC-003
//     transport-policy mode matrix, session-bound CSRF enforcement for
//     cookie-authenticated mutations, and restrictive same-origin CORS.
//   - The identity/login audit action contracts (ADR-0018 section 6) as
//     constants plus a recorder hook. Durable audit emission is deliberately
//     NOT implemented here; it arrives with the P1-005 AuditAppender.
//   - The OIDC browser authorization-code flow (P1-004, oidc.go): state,
//     nonce, and PKCE (S256) with hashed-at-rest flow state, token exchange,
//     ID token validation, and (issuer, subject) mapping to existing users
//     with no auto-provisioning. The OIDC routes mount only when the service
//     is built with an OIDC client.
//   - The public localLogout activation (P2-001, logout.go): POST
//     /v1/auth/logout through LogoutHandler only, using the shared API-008
//     primitive (internal/idempotency) with the ADR-0018 section 7 narrow
//     post-self_logout replay proof persisted in logout_replay_records.
//
// The package deliberately does NOT implement CLI token/device endpoints
// (P2-011) or any authorization decision (internal/authz owns the P2-001
// engine). Bootstrap/recovery (P1-005) lives in bootstrap.go. The public
// localLogout route (P2-001) lives in logout.go and mounts ONLY through
// LogoutHandler; the P1-003 Handler.Routes() deliberately remain logout-free
// so Phase-1 route-absence evidence stays valid.
//
// # Dependencies
//
// The package depends only on the standard library, golang.org/x/crypto
// (Argon2id, ADR-0004 pin v0.62.0), the driver-neutral storage contracts
// in internal/storage/contract, the production canonical codec
// (internal/canonical), and the shared API-008 primitive
// (internal/idempotency, which imports neither this package nor authz, so no
// cycle is possible). It imports no concrete database adapter, no HTTP
// framework, and no test doubles; every dependency (clock, ID and token
// generation, audit recording) is constructor-injected.
package identity

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// DB is the storage contract the identity stores run against: the neutral
// contract.DBTX plus transaction begin. It is satisfied by *sql.DB and
// *contract.Handle, so the same code runs unchanged on SQLite and PostgreSQL
// (ARC-003) and never selects a concrete driver (ADR-0002).
type DB interface {
	contract.DBTX
	contract.Beginner
}

// Sentinel errors returned by the stores and service. The HTTP layer maps
// them to stable contract error codes; callers must be able to distinguish
// them with errors.Is.
var (
	// ErrDuplicateEmail reports a create that would violate the users.email
	// uniqueness constraint.
	ErrDuplicateEmail = errors.New("identity: email already registered")
	// ErrUserNotFound reports a lookup that matched no user.
	ErrUserNotFound = errors.New("identity: user not found")
	// ErrNoLocalCredential reports a user without a local password row
	// (for example an OIDC-only account).
	ErrNoLocalCredential = errors.New("identity: no local credential")
	// ErrInvalidCredentials reports a failed login. Unknown email, wrong
	// password, disabled user, and missing credential all collapse into this
	// error at the HTTP boundary so accounts cannot be enumerated.
	ErrInvalidCredentials = errors.New("identity: invalid credentials")
	// ErrUserDisabled reports an operation on a disabled user.
	ErrUserDisabled = errors.New("identity: user disabled")
	// ErrInvalidEmail reports a malformed email address.
	ErrInvalidEmail = errors.New("identity: invalid email")
	// ErrInvalidDisplayName reports an empty or over-long display name.
	ErrInvalidDisplayName = errors.New("identity: invalid display name")

	// ErrSessionNotFound reports a session ID whose hash matches no row.
	ErrSessionNotFound = errors.New("identity: session not found")
	// ErrSessionExpired reports a session past its idle or absolute expiry.
	ErrSessionExpired = errors.New("identity: session expired")
	// ErrSessionRevoked reports a revoked session, including a family revoked
	// after rotated-ID reuse was detected.
	ErrSessionRevoked = errors.New("identity: session revoked")
	// ErrSessionNotActive reports a session in a terminal state where the
	// requested transition is not allowed.
	ErrSessionNotActive = errors.New("identity: session not active")

	// ErrCSRFMissing reports a mutation without the X-I18N-CSRF header.
	ErrCSRFMissing = errors.New("identity: csrf token missing")
	// ErrCSRFInvalid reports a CSRF token that does not match the
	// session-bound hash.
	ErrCSRFInvalid = errors.New("identity: csrf token invalid")
	// ErrCSRFExpired reports a CSRF token past its expiry.
	ErrCSRFExpired = errors.New("identity: csrf token expired")

	// ErrInvalidPassword reports a password outside the ADR-0018 length
	// bounds (12-1024 bytes of exact UTF-8).
	ErrInvalidPassword = errors.New("identity: invalid password length")

	// ErrDerivationSaturated reports that every password-derivation slot is
	// held; the caller fails fast (HTTP 503 overloaded, ADR-0012 and
	// ADR-0026 D1) instead of allocating another 64 MiB Argon2id memory
	// block.
	ErrDerivationSaturated = errors.New("identity: password derivation capacity saturated")

	// ErrStorageUnavailable marks an infrastructure failure in the storage
	// layer: a driver error, a transaction begin/commit failure, or an
	// unparseable stored row. The HTTP layer maps it to 503
	// database_unavailable — retryable with Retry-After — per
	// docs/contract/error-codes-v1.json and ADR-0026 D2, instead of
	// collapsing it into an authentication failure or a non-retryable 500
	// internal_error. Domain sentinels are never wrapped with this error.
	ErrStorageUnavailable = errors.New("identity: storage unavailable")
) // TokenBytes is the size of session IDs and CSRF tokens: 256 CSPRNG bits
// (ADR-0018 sections 3.1 and 3.2).
const TokenBytes = 32

// hashToken returns the stored form of a raw session ID or CSRF token:
// "sha256:" followed by the lowercase hex SHA-256 digest. Only this hash is
// ever persisted; the raw value is shown to the client exactly once. The
// format matches the published contract fixtures (for example
// docs/contract/fixtures/identity/csrf-cases-v1.json).
func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// HashToken returns the stored hash form of a raw session ID or CSRF token.
// It is the exported form of hashToken for conformance suites and external
// test harnesses that need to compute the same stored representation without
// duplicating the algorithm (P2-001 review round 1, quality minor 11).
func HashToken(raw string) string {
	return hashToken(raw)
}

// newRandomToken returns 256 CSPRNG bits encoded as 43 unpadded base64url
// characters, the cookie- and header-safe form used for session IDs and CSRF
// tokens.
func newRandomToken() (string, error) {
	buf := make([]byte, TokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("identity: generate random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// ulidAlphabet is the Crockford base32 alphabet used for ULIDs.
const ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newULID returns a canonical 26-character ULID: 48 bits of Unix
// milliseconds followed by 80 bits of CSPRNG entropy. User IDs and session
// family IDs use this format.
func newULID(now time.Time) (string, error) {
	var id [16]byte
	ms := now.UnixMilli()
	id[0] = byte(ms >> 40)
	id[1] = byte(ms >> 32)
	id[2] = byte(ms >> 24)
	id[3] = byte(ms >> 16)
	id[4] = byte(ms >> 8)
	id[5] = byte(ms)
	if _, err := rand.Read(id[6:]); err != nil {
		return "", fmt.Errorf("identity: generate ULID entropy: %w", err)
	}
	return encodeULID(id), nil
}

// encodeULID renders a 16-byte ULID value as 26 Crockford base32 characters.
// The 128-bit value occupies a 130-bit space with two leading zero bits, so
// the first character carries only the top three bits of the value — the
// canonical ULID layout.
func encodeULID(id [16]byte) string {
	var out [26]byte
	position := -2
	for index := range out {
		var group int
		for bit := 0; bit < 5; bit++ {
			group <<= 1
			if position >= 0 {
				group |= (int(id[position/8]) >> (7 - uint(position%8))) & 1
			}
			position++
		}
		out[index] = ulidAlphabet[group]
	}
	return string(out[:])
}

// formatTimestamp renders a timestamp for storage: RFC3339Nano in UTC, the
// TEXT convention every production migration uses on both backends (ARC-003).
func formatTimestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// formatAPITimestamp renders a timestamp for API responses: RFC 3339 UTC with
// exactly millisecond precision, matching the common-v1.schema.json timestamp
// pattern. Storage keeps the RFC3339Nano TEXT convention above; only the
// wire format is millisecond-precision.
func formatAPITimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// parseTimestamp reads a stored RFC3339Nano UTC timestamp.
func parseTimestamp(value string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, value)
}

// scanBool normalizes the SQLite INTEGER and PostgreSQL BOOLEAN driver
// representations of a boolean column.
func scanBool(raw any) (bool, error) {
	switch value := raw.(type) {
	case bool:
		return value, nil
	case int64:
		return value != 0, nil
	default:
		return false, fmt.Errorf("identity: boolean column scanned as %T", raw)
	}
}

// realClock is the production time source; tests inject manual clocks.
func realClock() time.Time { return time.Now().UTC() }

// storageError wraps a storage-layer failure with ErrStorageUnavailable so
// the HTTP layer can map it to 503 database_unavailable (ADR-0026 D2). The
// original driver error is preserved as text; callers must check sentinel
// errors (for example sql.ErrNoRows) BEFORE wrapping, which is why stores
// mark errors only after their sentinel checks.
func storageError(op string, err error) error {
	return fmt.Errorf("%w: %s: %v", ErrStorageUnavailable, op, err)
}

// isDomainSentinel reports whether err is one of the package's domain
// sentinel errors — an expected business-rule outcome — rather than an
// infrastructure failure.
func isDomainSentinel(err error) bool {
	return errors.Is(err, ErrDuplicateEmail) ||
		errors.Is(err, ErrUserNotFound) ||
		errors.Is(err, ErrNoLocalCredential) ||
		errors.Is(err, ErrInvalidCredentials) ||
		errors.Is(err, ErrUserDisabled) ||
		errors.Is(err, ErrInvalidEmail) ||
		errors.Is(err, ErrInvalidDisplayName) ||
		errors.Is(err, ErrSessionNotFound) ||
		errors.Is(err, ErrSessionExpired) ||
		errors.Is(err, ErrSessionRevoked) ||
		errors.Is(err, ErrSessionNotActive) ||
		errors.Is(err, ErrCSRFMissing) ||
		errors.Is(err, ErrCSRFInvalid) ||
		errors.Is(err, ErrCSRFExpired) ||
		errors.Is(err, ErrInvalidPassword) ||
		errors.Is(err, ErrDerivationSaturated) ||
		errors.Is(err, ErrOIDCNotConfigured) ||
		errors.Is(err, ErrOIDCInvalidRequest) ||
		errors.Is(err, ErrOIDCStateNotFound) ||
		errors.Is(err, ErrOIDCStateExpired) ||
		errors.Is(err, ErrOIDCBindingMismatch) ||
		errors.Is(err, ErrOIDCNonceMismatch) ||
		errors.Is(err, ErrOIDCTokenExchange) ||
		errors.Is(err, ErrOIDCProviderUnavailable) ||
		errors.Is(err, ErrOIDCInvalidIDToken) ||
		errors.Is(err, ErrOIDCIdentityNotLinked) ||
		errors.Is(err, ErrOIDCIdentityConflict) ||
		errors.Is(err, ErrBootstrapAlreadyCompleted) ||
		errors.Is(err, ErrRecoveryCredentialNotFound) ||
		errors.Is(err, ErrRecoveryCredentialNotIssued) ||
		errors.Is(err, ErrRecoveryCredentialExpired) ||
		errors.Is(err, ErrNoInstanceAdministrator)
}

// markStorage passes domain sentinels and already-marked errors through
// unchanged and wraps anything else as a storage failure. It is used at
// transaction boundaries where driver errors (begin/commit/rollback) arrive
// pre-wrapped by contract.WithTx alongside callback errors.
func markStorage(op string, err error) error {
	if err == nil || isDomainSentinel(err) || errors.Is(err, ErrStorageUnavailable) {
		return err
	}
	return storageError(op, err)
}
