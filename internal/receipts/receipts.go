// Package receipts implements the opaque preview-receipt primitive of
// implementation plan P4-003 (requirements DFF-004, DOM-011, API-008;
// contract ADR-0016 "Opaque stateful receipt tokens").
//
// # Scope
//
// The package owns:
//
//   - Receipt token issuance (ADR-0016): 256 bits from the operating system
//     CSPRNG encoded as "r1_" plus exactly 43 unpadded base64url characters
//     (matching ^r1_[A-Za-z0-9_-]{43}$).
//   - Durable receipt storage over the receipt_records table (migration
//     0017): ONLY sha256(token UTF-8 bytes) is stored, never the raw token,
//     so a database read never yields a reusable capability. Token
//     comparison uses a constant-time hash/equality path.
//   - Fixed 15-minute validity (ADR-0011 section 5): issuedAt and expiresAt
//     are exactly 900 seconds apart. At now >= expiresAt a first-time apply
//     returns 409 receipt_expired. Record retention (400 days default under
//     API-008) never extends validity.
//   - Binding validation (DFF-004, DFF-007, DOM-011): a receipt binds the
//     operation, application, target environment, optional source
//     environment (copy/diff receipts only — exact-replace receipts have no
//     source), the complete namespace/locale scope, the relevant content
//     revisions (target, optional source, per-namespace), the application
//     structure revision, the optional canonical desired-payload SHA-256
//     (exact-replace only), and the change-set SHA-256.
//
// The package deliberately does NOT implement any HTTP transport, any
// authorization decision, or the API-008 idempotency primitive: those compose
// above it (internal/translations, internal/api, internal/idempotency). It
// also does not stage large desired-state payloads; the staged-change-set
// reference is the change-set hash, and large-payload staging is the
// exact-replace apply scope (P4-007).
//
// # Dependencies
//
// The package depends only on the standard library and the driver-neutral
// storage contracts in internal/storage/contract. It imports no concrete
// database adapter (ADR-0002). Every dependency (clock, randomness source) is
// constructor-injected so tests use deterministic clocks and entropy.
package receipts

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// Contract constants (ADR-0016, ADR-0011 section 5,
// docs/contract/defaults-v1.json).
const (
	// Validity is the fixed preview-receipt validity: exactly 900 seconds
	// (15 minutes). It is never extended by record retention and is not
	// configurable.
	Validity = 900 * time.Second
	// TokenPrefix is the opaque receipt token prefix.
	TokenPrefix = "r1_"
	// TokenEntropyBytes is the CSPRNG entropy length: 256 bits.
	TokenEntropyBytes = 32
	// TokenLength is the exact token length: len("r1_") + 43 base64url
	// characters (256 bits encode to ceil(256/6) = 43 unpadded characters).
	TokenLength = 3 + 43
)

// tokenPattern is the exact opaque receipt token grammar (ADR-0016):
// "r1_" plus exactly 43 unpadded base64url characters.
var tokenPattern = regexp.MustCompile(`^r1_[A-Za-z0-9_-]{43}$`)

// sha256HexPattern matches a "sha256:"-prefixed lowercase hex digest.
var sha256HexPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Operation identifiers (ADR-0010 grammar). Operation binding is EXACT
// (P4-003 coordinator ruling, recorded in ADR-0053): per ADR-0016 ("An
// exact-replace receipt binds: operation `applyExactReplace`…") and DFF-004
// ("Bind the receipt to operation"), a receipt binds the single precise
// operation it authorizes and NEVER authorizes a different flow. A preview
// issuance binds the APPLY operation it authorizes (ADR-0016 wording); the
// preview operationIds scope the preview REQUEST under API-008 and are never
// bound into a receipt. Cross-flow consumption (for example a diff-preview
// receipt presented to a copy or exact-replace apply) is 409 receipt_stale.
//
// P4-003 fix-round ruling 1: the OpenAPI registry wins. Every constant value
// below is the EXACT operationId registered in api/openapi/v1/openapi.json
// (ADR-0011 requires exact OpenAPI operationIds), verified against the
// registry on 2026-12-23:
//
//   - diff-preview:          "previewDiff"          POST /v1/applications/{applicationSlug}/diffs:preview
//   - copy-preview:          "previewPreviousCopy"  POST /v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:preview
//   - copy-apply:            "applyPreviousCopy"    POST /v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply
//   - exact-replace-preview: "previewExactReplace"  POST /v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:preview
//   - exact-replace-apply:   "applyExactReplace"    POST /v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply
//
// The Go identifier names are unchanged from P4-003 (renaming them would
// break the integration scope owned by the follow-up fix agent); the bound
// IDENTITIES are the registered operationIds above, verbatim. The registry
// contains every operation the receipt flows need, so no operationId was
// added to openapi.json.
const (
	// OperationApplyExactReplace is the operation an exact-replace receipt
	// binds and authorizes (DFF-007, ADR-0016). Exact-replace receipts have
	// no source environment or source content revision and bind the canonical
	// desired-payload SHA-256. Value = registered operationId
	// "applyExactReplace" (exact-replace:apply).
	OperationApplyExactReplace = "applyExactReplace"
	// OperationApplyCopy is the operation a copy receipt binds and
	// authorizes (DFF-003). Copy receipts bind the immediate-predecessor
	// source/target revisions and never contain a desired-payload hash.
	// Value = registered operationId "applyPreviousCopy"
	// (copy-previous:apply) — ruling 1; it was "applyCopy" at P4-003, which
	// the OpenAPI registry does not register.
	OperationApplyCopy = "applyPreviousCopy"
	// OperationDiffPreview is the operation a directional diff-review
	// receipt binds and authorizes (DFF-004): diff-review consumption. It
	// never authorizes a copy or exact-replace apply. Value = registered
	// operationId "previewDiff" (diffs:preview) — ruling 1; it was
	// "diffPreview" at P4-003, which the registry does not register.
	OperationDiffPreview = "previewDiff"
	// OperationPreviewExactReplace is the exact-replace PREVIEW request
	// operationId — the API-008 uniqueness scope of the preview request
	// itself. It is never bound into a receipt: the preview issuance binds
	// OperationApplyExactReplace, the apply operation it authorizes. Value =
	// registered operationId "previewExactReplace" (exact-replace:preview).
	OperationPreviewExactReplace = "previewExactReplace"
	// OperationPreviewCopy is the copy PREVIEW request operationId — the
	// API-008 uniqueness scope of the preview request itself. It is never
	// bound into a receipt: the preview issuance binds OperationApplyCopy.
	// Value = registered operationId "previewPreviousCopy"
	// (copy-previous:preview) — ruling 1; it was "previewCopy" at P4-003.
	OperationPreviewCopy = "previewPreviousCopy"
)

// Sentinel errors. Callers classify them with errors.Is; the HTTP layer maps
// them to the stable contract error codes via the Error Status/Code fields
// (P4-003 fix round: the former comment referenced nonexistent
// Error.HTTPStatus/HTTPCode fields).
var (
	// ErrInvalidToken reports a malformed or unknown receipt token (400
	// invalid_receipt).
	ErrInvalidToken = errors.New("receipts: invalid receipt token")
	// ErrExpired reports a receipt past its fixed 15-minute validity (409
	// receipt_expired). Validity derives from the stored issued_at, so it
	// applies even when the metadata row is retained beyond expiry.
	ErrExpired = errors.New("receipts: receipt expired")
	// ErrStale reports a receipt whose bindings no longer match the current
	// state (409 receipt_stale): a revision, scope, operation, target, or
	// change-count mismatch detected at first-time apply revalidation.
	ErrStale = errors.New("receipts: receipt stale")
	// ErrHashMismatch reports a desired-payload or change-set hash mismatch
	// against the receipt's bound hashes (409 receipt_hash_mismatch per the
	// normative docs/contract/error-codes-v1.json registry — P4-003 fix-round
	// ruling 2). Split from ErrStale so the HTTP layer maps the two
	// rejections to their distinct registered codes.
	ErrHashMismatch = errors.New("receipts: receipt hash mismatch")
	// ErrAlreadyConsumed reports a receipt that was already consumed by a
	// completed apply (409 receipt_stale). A completed API-008 retry replays
	// through the idempotency primitive before ever reaching this check.
	ErrAlreadyConsumed = errors.New("receipts: receipt already consumed")
	// ErrInvalidBinding reports a malformed receipt binding at issuance
	// (400 validation_failed — the registry-valid code; invalid_argument is
	// CLI-local and forbidden on the /v1 wire per error-codes-v1.json): an
	// empty required field, a hash outside the sha256: hex shape, or a
	// namespace-revision map that does not exactly cover the scope.
	ErrInvalidBinding = errors.New("receipts: invalid receipt binding")
	// ErrStorageUnavailable marks an infrastructure failure in the storage
	// layer (mapped to 503 database_unavailable by the HTTP layer). Driver
	// errors are wrapped with %w so errors.Is/As root-cause mapping works.
	ErrStorageUnavailable = errors.New("receipts: storage unavailable")
)

// Error is a contract error carrying the stable HTTP mapping for one
// rejection.
type Error struct {
	Status int
	Code   string
	Err    error
}

func (e *Error) Error() string { return fmt.Sprintf("HTTP %d %s: %v", e.Status, e.Code, e.Err) }
func (e *Error) Unwrap() error { return e.Err }

// newError builds one contract error.
func newError(status int, code string, err error) error {
	return &Error{Status: status, Code: code, Err: err}
}

// InvalidTokenError maps err to 400 invalid_receipt.
func InvalidTokenError(err error) error { return newError(400, "invalid_receipt", err) }

// ExpiredError maps err to 409 receipt_expired.
func ExpiredError(err error) error { return newError(409, "receipt_expired", err) }

// StaleError maps err to 409 receipt_stale.
func StaleError(err error) error { return newError(409, "receipt_stale", err) }

// HashMismatchError maps err to 409 receipt_hash_mismatch (P4-003 fix-round
// ruling 2: desired-payload and change-set hash mismatches use the
// registered receipt_hash_mismatch entry, not receipt_stale).
func HashMismatchError(err error) error { return newError(409, "receipt_hash_mismatch", err) }

// ValidationFailedError maps err to 400 validation_failed — the
// registry-valid code for package-level issuance rejections (P4-003
// fix-round ruling 2: invalid_argument is CLI-local and forbidden on the
// /v1 wire, so agent B's HTTP mapper can map this correctly).
func ValidationFailedError(err error) error { return newError(400, "validation_failed", err) }

// DB is the storage contract the store runs against: the neutral
// contract.DBTX plus transaction begin. It is satisfied by *sql.DB and
// *contract.Handle, so the same code runs unchanged on SQLite and PostgreSQL
// (ARC-003) and never selects a concrete driver (ADR-0002).
type DB interface {
	contract.DBTX
	contract.Beginner
}

// ChangeCounts is the bounded change-count summary bound into a receipt
// (ADR-0016 "bounded change counts"). It uses the closed common-v1
// changeCounts vocabulary.
type ChangeCounts struct {
	CreatedKeys    int `json:"createdKeys"`
	ModifiedKeys   int `json:"modifiedKeys"`
	DeletedKeys    int `json:"deletedKeys"`
	CreatedValues  int `json:"createdValues"`
	ModifiedValues int `json:"modifiedValues"`
	DeletedValues  int `json:"deletedValues"`
	MissingValues  int `json:"missingValues"`
}

// Binding is the complete set of values a receipt binds (DFF-004, DFF-007,
// DOM-011). Every field is validated at issuance and revalidated at
// first-time apply inside the apply transaction.
type Binding struct {
	// Operation is the receipt's operation identity: the single precise
	// operation the receipt authorizes (EXACT binding, P4-003 ruling /
	// ADR-0053). A preview issuance binds the apply operation it authorizes
	// (OperationApplyExactReplace or OperationApplyCopy); a diff review binds
	// OperationDiffPreview. Preview request operationIds are never bound.
	Operation string
	// ApplicationSlug is the application the receipt scopes.
	ApplicationSlug string
	// TargetEnvironment is the whole-environment target.
	TargetEnvironment string
	// SourceEnvironment is the source environment for copy/diff receipts.
	// It is EMPTY for exact-replace receipts, which have no source
	// (ADR-0016: "It has no source environment or source content
	// revision").
	SourceEnvironment string
	// ScopeNamespaces is the complete ASCII-sorted namespace set. It may be
	// EMPTY for zero-namespace applications (DOM-003, P4-003 fix-round
	// ruling 4); the namespace-revision map must then be empty too.
	ScopeNamespaces []string
	// ScopeLocales is the complete application-ordered locale list.
	ScopeLocales []string
	// TargetContentRevision is the target environment content revision.
	TargetContentRevision string
	// SourceContentRevision is the source environment content revision for
	// copy/diff receipts; empty for exact-replace receipts.
	SourceContentRevision string
	// NamespaceContentRevisions maps each relevant namespace slug to its
	// content revision, serialized canonically for storage. Its keys must
	// equal the ScopeNamespaces set exactly (finding E; empty map iff the
	// scope is empty, ruling 4).
	NamespaceContentRevisions map[string]string
	// StructureRevision is the application structure revision (DOM-011).
	StructureRevision string
	// DesiredPayloadHash is the canonical desired-payload SHA-256 for
	// exact-replace receipts (DFF-007); empty for copy/diff receipts.
	DesiredPayloadHash string
	// ChangeSetHash is the SHA-256 over the canonical change-set document.
	ChangeSetHash string
	// ChangeCounts is the bounded change-count summary.
	ChangeCounts ChangeCounts
}

// Validate checks the binding for issuance: required fields are non-empty,
// hashes carry the sha256: hex shape, the namespace-revision map exactly
// covers the scope namespace set, and the exact-replace/copy source and
// desired-payload rules hold.
//
// P4-003 fix-round ruling 4: an EMPTY namespace scope is valid (DOM-003
// permits zero-namespace applications); issuance accepts it and produces a
// valid empty review receipt. The namespace-revision map must then be empty
// too. Finding E: the map keys must equal the scope namespace set EXACTLY —
// nil, empty, incomplete, or unrelated maps are rejected at issuance
// (ADR-0016 requires every relevant target-namespace content revision).
func (b Binding) Validate() error {
	if b.Operation == "" {
		return fmt.Errorf("%w: operation is required", ErrInvalidBinding)
	}
	if b.ApplicationSlug == "" {
		return fmt.Errorf("%w: application slug is required", ErrInvalidBinding)
	}
	if b.TargetEnvironment == "" {
		return fmt.Errorf("%w: target environment is required", ErrInvalidBinding)
	}
	// Ruling 4: empty ScopeNamespaces is VALID (zero-namespace
	// applications, DOM-003). ScopeLocales stays required: DOM-003 requires
	// at least one language at application creation.
	if len(b.ScopeLocales) == 0 {
		return fmt.Errorf("%w: scope locales are required", ErrInvalidBinding)
	}
	if b.TargetContentRevision == "" {
		return fmt.Errorf("%w: target content revision is required", ErrInvalidBinding)
	}
	if b.StructureRevision == "" {
		return fmt.Errorf("%w: structure revision is required", ErrInvalidBinding)
	}
	if !sha256HexPattern.MatchString(b.ChangeSetHash) {
		return fmt.Errorf("%w: change-set hash %q", ErrInvalidBinding, b.ChangeSetHash)
	}
	// Finding E: NamespaceContentRevisions must bind EXACTLY the scope
	// namespace set — every relevant target-namespace content revision
	// (ADR-0016), no more, no less. Empty scope (ruling 4) requires an
	// empty map.
	if len(b.ScopeNamespaces) == 0 {
		if len(b.NamespaceContentRevisions) != 0 {
			return fmt.Errorf("%w: empty namespace scope requires empty namespace content revisions, got %d entries", ErrInvalidBinding, len(b.NamespaceContentRevisions))
		}
	} else {
		if len(b.NamespaceContentRevisions) != len(b.ScopeNamespaces) {
			return fmt.Errorf("%w: namespace content revisions cover %d namespaces, scope has %d", ErrInvalidBinding, len(b.NamespaceContentRevisions), len(b.ScopeNamespaces))
		}
		for _, namespace := range b.ScopeNamespaces {
			revision, ok := b.NamespaceContentRevisions[namespace]
			if !ok {
				return fmt.Errorf("%w: namespace content revisions lack scope namespace %q", ErrInvalidBinding, namespace)
			}
			if revision == "" {
				return fmt.Errorf("%w: namespace content revision for %q is empty", ErrInvalidBinding, namespace)
			}
		}
	}
	// Operation binding is EXACT (P4-003 ruling, ADR-0053): the bound
	// operation selects the binding rules below and is the only operation the
	// receipt ever authorizes. The bindable set is closed — preview request
	// operationIds and unknown operations are rejected at issuance.
	switch b.Operation {
	case OperationApplyExactReplace:
		// Exact-replace receipts bind a desired-payload hash and have NO
		// source (ADR-0016 "Payload and receipt bindings").
		if b.SourceEnvironment != "" || b.SourceContentRevision != "" {
			return fmt.Errorf("%w: exact-replace receipts have no source environment or source content revision", ErrInvalidBinding)
		}
		if !sha256HexPattern.MatchString(b.DesiredPayloadHash) {
			return fmt.Errorf("%w: exact-replace desired-payload hash %q", ErrInvalidBinding, b.DesiredPayloadHash)
		}
	case OperationApplyCopy, OperationDiffPreview:
		// Copy/diff receipts bind a source and have NO desired-payload hash
		// (ADR-0016 "Payload and receipt bindings").
		if b.SourceEnvironment == "" {
			return fmt.Errorf("%w: copy/diff receipts require a source environment", ErrInvalidBinding)
		}
		if b.SourceContentRevision == "" {
			return fmt.Errorf("%w: copy/diff receipts require a source content revision", ErrInvalidBinding)
		}
		if b.DesiredPayloadHash != "" {
			return fmt.Errorf("%w: copy/diff receipts never contain a desired-payload hash", ErrInvalidBinding)
		}
	case OperationPreviewExactReplace, OperationPreviewCopy:
		return fmt.Errorf("%w: operation %q is a preview request operation (API-008 scope of the preview request), never a receipt binding; a preview issuance binds the apply operation it authorizes", ErrInvalidBinding, b.Operation)
	default:
		return fmt.Errorf("%w: unknown receipt operation %q", ErrInvalidBinding, b.Operation)
	}
	return nil
}

// Record is one durable receipt_records row. The raw token is never part of
// a record; only its SHA-256 hash is stored.
type Record struct {
	TokenHash  string
	Binding    Binding
	IssuedAt   time.Time
	ExpiresAt  time.Time
	ConsumedAt *time.Time
}

// Expired reports whether the receipt is past its fixed validity at now:
// now >= expiresAt (the boundary is inclusive, ADR-0011 section 5).
func (r *Record) Expired(now time.Time) bool {
	return !now.Before(r.ExpiresAt)
}

// HashToken returns the stored representation of one raw token: the
// lowercase hex SHA-256 over the token's UTF-8 bytes. Only this hash is ever
// persisted or compared.
func HashToken(token string) string {
	digest := sha256.Sum256([]byte(token))
	return fmt.Sprintf("%x", digest)
}

// ValidTokenFormat reports whether token matches the exact opaque receipt
// grammar ^r1_[A-Za-z0-9_-]{43}$.
func ValidTokenFormat(token string) bool {
	return tokenPattern.MatchString(token)
}

// GenerateToken returns a fresh opaque receipt token: 256 bits from the
// operating system CSPRNG encoded as "r1_" plus exactly 43 unpadded base64url
// characters (ADR-0016). The raw token is returned to the caller exactly
// once; only its hash is persisted.
func GenerateToken() (string, error) {
	entropy := make([]byte, TokenEntropyBytes)
	if _, err := rand.Read(entropy); err != nil {
		return "", fmt.Errorf("receipts: generate token entropy: %w", err)
	}
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(entropy), nil
}

// ConstantTimeEqual reports whether two token hashes are equal using a
// constant-time comparison (ADR-0016 "Token comparison uses a constant-time
// hash/equality path").
func ConstantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// realClock is the production time source; tests inject manual clocks.
func realClock() time.Time { return time.Now().UTC() }

// formatTimestamp renders a timestamp for storage: RFC3339Nano in UTC, the
// TEXT convention every production migration uses on both backends (ARC-003).
func formatTimestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// parseTimestamp reads a stored RFC3339Nano UTC timestamp.
func parseTimestamp(value string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, value)
}

// storageError wraps a storage-layer failure with ErrStorageUnavailable.
// The driver error is wrapped with %w (P4-003 fix-round ruling 2), so
// errors.Is/As root-cause mapping works and the HTTP layer can still
// distinguish the failure as 503 database_unavailable via
// ErrStorageUnavailable.
func storageError(op string, err error) error {
	return fmt.Errorf("%w: %s: %w", ErrStorageUnavailable, op, err)
}
