// Package audit implements the early durable AuditAppender (implementation
// plan P1-005; requirements OPS-004, SEC-002) over the audit foundation
// tables from P1-002 (migration 0002: audit_keys, audit_events,
// audit_checkpoints).
//
// # Scope
//
// The package owns:
//
//   - The durable audit event append: every event carries the ADR-0014
//     hash-chain tamper evidence (previousEventHash, keyId, eventHmac) with
//     the domain-separated HMAC-SHA-256 construction
//     "i18n-audit-v1\n" || raw32(previousEventHash) || CJSONv1(event).
//   - Audit key metadata management over audit_keys. Key material is never
//     stored beside the database in plaintext: it arrives through the
//     injected KeyMaterialSource (the internal/secrets durable store, which
//     encrypts at rest when a KEK is configured).
//   - Atomic append inside the caller's database transaction (AppendTx), so
//     the minimal bootstrap/recovery audit event commits in the same
//     transaction as the triggering identity mutation before success is
//     returned (ADR-0018 section 6, ADR-0019 section 3).
//   - Chain verification (Verify): recompute every link and HMAC from the
//     genesis hash and report the first divergence. This is the early
//     detection primitive; the full tamper-evidence acceptance (checkpoints,
//     compaction, key rotation, combined-threat limitations) is separately
//     owned by P7-003 and is deliberately not claimed here.
//
// The package deliberately does NOT implement checkpoint writing, retention
// compaction, or key rotation (P7-003), or any HTTP route. Operation-level
// mutation auditing for translation writes (P2-012) IS implemented here as
// the TranslationBridge (internal/audit/translations.go), which adapts the
// translations package's fire-and-forget AuditRecorder port to this durable
// appender; it claims no P7-003 tamper-evidence completion.
//
// # Dependencies
//
// The package depends on the standard library, the driver-neutral storage
// contracts in internal/storage/contract, and the service packages whose
// audit contract ports it bridges: internal/identity (IdentityBridge),
// internal/access (AccessBridge), and internal/translations
// (TranslationBridge). It imports no concrete database adapter and not the
// internal/domain package; the dependency runs one-directionally FROM this
// package TO those service packages, which depend only on their own ports and
// never import internal/audit (ADR-0002: "A service may append to both
// through ports in one transaction"). P2-012 round-1 quality minor 4 / UX
// minor 6: an earlier revision of this section claimed the package imported
// no service packages at all, which the bridge imports contradicted.
package audit

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SchemaVersion is the audit event schema version emitted by this appender.
const SchemaVersion = 1

// Kind is the canonical kind string every audit event carries (ADR-0014).
const Kind = "audit-event"

// hashDomain is the ADR-0014 HMAC domain separator for audit events.
const hashDomain = "i18n-audit-v1\n"

// hashPrefix is the stored hash representation prefix (ADR-0014: "Hashes use
// hmac-sha256: plus 64 lowercase hex characters").
const hashPrefix = "hmac-sha256:"

// Sentinel errors returned by the appender and verifier.
var (
	// ErrNoActiveKey reports an append when no active audit key exists.
	ErrNoActiveKey = errors.New("audit: no active audit key")
	// ErrKeyMaterialUnavailable reports that the key material source could
	// not provide the key for a key_id registered in audit_keys.
	ErrKeyMaterialUnavailable = errors.New("audit: key material unavailable")
	// ErrChainBroken reports a verification divergence: a recomputed hash or
	// HMAC does not match the stored value, or the sequence chain has a gap.
	ErrChainBroken = errors.New("audit: chain verification failed")
	// ErrInvalidEvent reports an event that fails required-field validation
	// before append.
	ErrInvalidEvent = errors.New("audit: invalid event")
)

// Actor types recorded in audit_events.actor_type.
const (
	ActorTypeUser      = "user"
	ActorTypeSystem    = "system"
	ActorTypeAPIKey    = "api-key"
	ActorTypeAnonymous = "anonymous"
)

// Scope types recorded in audit_events.scope_type (the migration CHECK
// constraint allows exactly these two values).
const (
	ScopeTypeInstance    = "instance"
	ScopeTypeApplication = "application"
)

// Event is one durable audit event. It maps onto the audit_events columns
// from migration 0002. Sequence, PreviousEventHash, KeyID, and EventHMAC are
// assigned by the Appender at append time and are never caller-supplied, so
// they are not part of this type; the appender returns them in the
// AppendResult.
type Event struct {
	// OccurredAt is the event time; the Appender stamps it from its clock
	// when zero.
	OccurredAt time.Time
	// ActorType is one of the ActorType* constants.
	ActorType string
	// ActorID is the stable actor identifier (user ID, API-key ID, or a
	// system principal name).
	ActorID string
	// ScopeType is ScopeTypeInstance or ScopeTypeApplication.
	ScopeType string
	// ScopeID is the application slug for application scope; empty (NULL)
	// for instance scope.
	ScopeID string
	// Action is the stable action name (for example
	// "identity.login.succeeded").
	Action string
	// RequestID and CorrelationID are optional non-secret request
	// identifiers.
	RequestID     string
	CorrelationID string
	// IdempotencyKey is the applicable API-008 ULID, when the triggering
	// operation carried one.
	IdempotencyKey string
	// ContentRevision and StructureRevision bind the event to the DOM-011
	// revision vector when the operation advanced revisions. The pointers
	// distinguish "not applicable" (nil) from an explicit zero.
	ContentRevision   *int64
	StructureRevision *int64
	// ChangeCounts carries bounded change counts and non-secret event
	// metadata as a string map (for example {"reason":"password_mismatch"}
	// or {"created":"1"}). It is stored as canonical JSON text in the
	// change_counts column. Large operations write one parent event with
	// counts, never millions of child rows (ADR-0014).
	ChangeCounts map[string]string
}

// Field length caps bound every audit event column so a single event cannot
// carry unbounded data into the append-only chain (review: Perf m2). They are
// generous ceilings over the real contract values (ULIDs are 26 chars, action
// names are dotted identifiers), not tight fits.
const (
	maxActorTypeBytes        = 32
	maxActorIDBytes          = 128
	maxScopeIDBytes          = 128
	maxActionBytes           = 128
	maxRequestIDBytes        = 64
	maxCorrelationIDBytes    = 64
	maxIdempotencyKeyBytes   = 64
	maxKeyIDBytes            = 64
	maxChangeCountsEntries   = 64
	maxChangeCountValueBytes = 256
)

// validate checks the required fields and length caps before append (the
// conformance required-field evidence).
func (e Event) validate() error {
	if e.ActorType == "" {
		return fmt.Errorf("%w: actor type is required", ErrInvalidEvent)
	}
	if len(e.ActorType) > maxActorTypeBytes {
		return fmt.Errorf("%w: actor type exceeds %d bytes", ErrInvalidEvent, maxActorTypeBytes)
	}
	if e.ActorID == "" {
		return fmt.Errorf("%w: actor id is required", ErrInvalidEvent)
	}
	if len(e.ActorID) > maxActorIDBytes {
		return fmt.Errorf("%w: actor id exceeds %d bytes", ErrInvalidEvent, maxActorIDBytes)
	}
	if e.Action == "" {
		return fmt.Errorf("%w: action is required", ErrInvalidEvent)
	}
	if len(e.Action) > maxActionBytes {
		return fmt.Errorf("%w: action exceeds %d bytes", ErrInvalidEvent, maxActionBytes)
	}
	if len(e.RequestID) > maxRequestIDBytes {
		return fmt.Errorf("%w: request id exceeds %d bytes", ErrInvalidEvent, maxRequestIDBytes)
	}
	if len(e.CorrelationID) > maxCorrelationIDBytes {
		return fmt.Errorf("%w: correlation id exceeds %d bytes", ErrInvalidEvent, maxCorrelationIDBytes)
	}
	if len(e.IdempotencyKey) > maxIdempotencyKeyBytes {
		return fmt.Errorf("%w: idempotency key exceeds %d bytes", ErrInvalidEvent, maxIdempotencyKeyBytes)
	}
	if len(e.ChangeCounts) > maxChangeCountsEntries {
		return fmt.Errorf("%w: change counts exceed %d entries", ErrInvalidEvent, maxChangeCountsEntries)
	}
	for key, value := range e.ChangeCounts {
		if len(value) > maxChangeCountValueBytes {
			return fmt.Errorf("%w: change count %q exceeds %d bytes", ErrInvalidEvent, key, maxChangeCountValueBytes)
		}
	}
	switch e.ScopeType {
	case ScopeTypeInstance:
		if e.ScopeID != "" {
			return fmt.Errorf("%w: instance scope must not carry a scope ID", ErrInvalidEvent)
		}
	case ScopeTypeApplication:
		if e.ScopeID == "" {
			return fmt.Errorf("%w: application scope requires a scope ID", ErrInvalidEvent)
		}
		if len(e.ScopeID) > maxScopeIDBytes {
			return fmt.Errorf("%w: scope id exceeds %d bytes", ErrInvalidEvent, maxScopeIDBytes)
		}
	default:
		return fmt.Errorf("%w: invalid scope type %q", ErrInvalidEvent, e.ScopeType)
	}
	return nil
}

// chainFields carries the columns that the appender assigns or that are read
// back from storage and that the ADR-0014 event HMAC authenticates alongside
// the caller-supplied Event fields: the sequence, the previous-event hash,
// the key_id, the kind, and the schema_version. Both the append path (which
// assigns them) and the verify path (which reads the stored values) build this
// struct, so the canonical bytes are identical for the same logical event and
// tampering with any stored column — including kind, schema_version, or
// key_id — changes the recomputed HMAC and is detected (review M1).
type chainFields struct {
	Sequence          int64
	PreviousEventHash string
	KeyID             string
	Kind              string
	SchemaVersion     int64
}

// canonicalHMACInput renders the CJSONv1 event body that the ADR-0014 HMAC
// covers: every stored column except event_hmac itself. Sequences and
// revisions are decimal strings per ADR-0009 ("Unsigned 64-bit revisions and
// sequences are decimal strings ... never JSON numbers"); schemaVersion is a
// safe-integer JSON number. Optional NULL columns are JSON null, and an absent
// ChangeCounts map is an empty object so the canonical form is stable.
func (e Event) canonicalHMACInput(chain chainFields) ([]byte, error) {
	changeCounts := e.ChangeCounts
	if changeCounts == nil {
		changeCounts = map[string]string{}
	}
	document := map[string]any{
		"action":            e.Action,
		"actorId":           e.ActorID,
		"actorType":         e.ActorType,
		"changeCounts":      changeCounts,
		"contentRevision":   nullableDecimalString(e.ContentRevision),
		"correlationId":     nullableString(e.CorrelationID),
		"idempotencyKey":    nullableString(e.IdempotencyKey),
		"keyId":             chain.KeyID,
		"kind":              chain.Kind,
		"occurredAt":        e.OccurredAt.UTC().Format(time.RFC3339Nano),
		"previousEventHash": chain.PreviousEventHash,
		"requestId":         nullableString(e.RequestID),
		"schemaVersion":     chain.SchemaVersion,
		"scopeId":           nullableString(e.ScopeID),
		"scopeType":         e.ScopeType,
		"sequence":          strconv.FormatInt(chain.Sequence, 10),
		"structureRevision": nullableDecimalString(e.StructureRevision),
	}
	return marshalCanonical(document)
}

// KeySecretName derives the instance_secrets row name that holds the HMAC
// key material for the audit key keyID. The composition root provisions
// material under this name and the KeyMaterialSource looks it up per key, so
// a future P7-003 key rotation registers a new key_id with its own material
// row without disturbing existing keys (review M2). The name is namespaced
// under the audit-hmac prefix to keep it distinct from the password pepper,
// OIDC PKCE, and bootstrap-credential keys.
func KeySecretName(keyID string) string {
	return "audit-hmac/" + keyID
}

// canonicalChangeCounts renders the ChangeCounts map as canonical JSON text
// for the change_counts column.
func (e Event) canonicalChangeCounts() (string, error) {
	changeCounts := e.ChangeCounts
	if changeCounts == nil {
		changeCounts = map[string]string{}
	}
	raw, err := marshalCanonical(changeCounts)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// nullableString renders an optional string column as JSON null or string.
func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// nullableDecimalString renders an optional revision as JSON null or a
// decimal string (ADR-0009: revisions are strings, never JSON numbers).
func nullableDecimalString(value *int64) any {
	if value == nil {
		return nil
	}
	return strconv.FormatInt(*value, 10)
}

// genesisPreviousHash is the ADR-0014 genesis previous hash: 32 zero bytes
// rendered in the stored hash format.
func genesisPreviousHash() string {
	return hashPrefix + strings.Repeat("00", 32)
}

// rawHashBytes decodes a stored "hmac-sha256:<64 hex>" hash to its raw 32
// bytes for the HMAC input's raw32(previousEventHash) term.
func rawHashBytes(stored string) ([]byte, error) {
	if !strings.HasPrefix(stored, hashPrefix) {
		return nil, fmt.Errorf("audit: hash %q lacks the %q prefix", stored, hashPrefix)
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(stored, hashPrefix))
	if err != nil {
		return nil, fmt.Errorf("audit: decode hash: %w", err)
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("audit: hash has %d bytes, want 32", len(raw))
	}
	return raw, nil
}

// computeEventHMAC computes the ADR-0014 event HMAC:
//
//	eventHmac = HMAC-SHA-256(auditKey, "i18n-audit-v1\n" ||
//		raw32(previousEventHash) || CJSONv1(event without eventHmac))
//
// It returns the stored representation ("hmac-sha256:" + 64 lowercase hex).
func computeEventHMAC(key []byte, previousEventHash string, canonicalEvent []byte) (string, error) {
	previousRaw, err := rawHashBytes(previousEventHash)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(hashDomain))
	mac.Write(previousRaw)
	mac.Write(canonicalEvent)
	return hashPrefix + hex.EncodeToString(mac.Sum(nil)), nil
}

// StoredEvent is one audit_events row as read back from the database,
// including every chain field the Appender assigns and the stored kind and
// schema_version, so verification authenticates the stored values rather than
// package constants (review M1).
type StoredEvent struct {
	Event
	Sequence          int64
	SchemaVersion     int64
	Kind              string
	PreviousEventHash string
	KeyID             string
	EventHMAC         string
}

// chain builds the HMAC chain fields from the stored row for verification.
func (s StoredEvent) chain() chainFields {
	return chainFields{
		Sequence:          s.Sequence,
		PreviousEventHash: s.PreviousEventHash,
		KeyID:             s.KeyID,
		Kind:              s.Kind,
		SchemaVersion:     s.SchemaVersion,
	}
}
