package client

// Contract types for the i18n control plane public client (P2-011, requirements
// CLT-002, CLT-004, API-001, API-008). Every shape mirrors the published
// contract in docs/contract/schemas/ and api/openapi/v1/openapi.json; the
// package is deliberately self-contained (standard library only) because
// ADR-0002 prohibits the CLI and the public client boundary from importing
// internal/ server packages.

// Error envelope media type (ADR-0010, docs/contract/schemas/error-v1.schema.json).
const ErrorMediaType = "application/vnd.i18n.error+json; schema=1"

// Canonical JSON media type for success envelopes (ADR-0009).
const CanonicalJSONMediaType = "application/vnd.i18n.canonical+json; schema=1"

// Canonical NDJSON media type for streamed success envelopes (ADR-0009,
// P3-007 bulk workflows).
const CanonicalNDJSONMediaType = "application/vnd.i18n.canonical+ndjson; schema=1"

// Contract error codes registered in docs/contract/error-codes-v1.json
// (ADR-0010/ADR-0026). The client classifies responses by these codes; it
// adds no new codes.
const (
	CodeValidationFailed            = "validation_failed"
	CodeInvalidJSON                 = "invalid_json"
	CodeAuthenticationRequired      = "authentication_required"
	CodeAuthenticationFailed        = "authentication_failed"
	CodePermissionDenied            = "permission_denied"
	CodeResourceNotFound            = "resource_not_found"
	CodeRevisionConflict            = "revision_conflict"
	CodeValueTooLarge               = "value_too_large"
	CodePayloadTooLarge             = "payload_too_large"
	CodeRateLimited                 = "rate_limited"
	CodeInternalError               = "internal_error"
	CodeDatabaseUnavailable         = "database_unavailable"
	CodeInsecureTransport           = "insecure_transport"
	CodeInvalidIdempotencyKey       = "invalid_idempotency_key"
	CodeIdempotencyPayloadMismatch  = "idempotency_payload_mismatch"
	CodeIdempotencyKeyExpired       = "idempotency_key_expired"
	CodeIdempotencyWaitTimeout      = "idempotency_wait_timeout"
	CodeIdempotencyRecoveryRequired = "idempotency_recovery_required"
	CodeIdempotencyClockSkew        = "idempotency_clock_skew"
	// Receipt capability codes (ADR-0016, registered in
	// docs/contract/error-codes-v1.json): a presented receipt no longer matches
	// the current state (stale), passed its fixed 900-second validity
	// (expired), or its bound hashes mismatch (hash_mismatch). All answer 409.
	CodeReceiptStale        = "receipt_stale"
	CodeReceiptExpired      = "receipt_expired"
	CodeReceiptHashMismatch = "receipt_hash_mismatch"
)

// Operation IDs for the seven canonical translation endpoints (P2-009,
// ADR-0036 section 2). They appear in the mutation-result and
// idempotent-replay envelopes' operation field.
const (
	OperationPutKey      = "putTranslationKey"
	OperationGetKey      = "getTranslationKey"
	OperationDeleteKey   = "deleteTranslationKey"
	OperationPutValue    = "putTranslationValue"
	OperationGetValue    = "getTranslationValue"
	OperationDeleteValue = "deleteTranslationValue"
	OperationListCells   = "listTranslationCells"
)

// ErrorDetail is one structured error detail (error-v1 schema items: closed
// {field, reason, message} object).
type ErrorDetail struct {
	Field   string `json:"field"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// ErrorBody is the error object inside the error-v1 envelope.
type ErrorBody struct {
	Status            int           `json:"status"`
	Code              string        `json:"code"`
	Message           string        `json:"message"`
	RequestID         string        `json:"requestId"`
	Retryable         bool          `json:"retryable"`
	RetryAfterSeconds int           `json:"retryAfterSeconds,omitempty"`
	Details           []ErrorDetail `json:"details"`
}

// ErrorEnvelope is the structured error contract
// (docs/contract/schemas/error-v1.schema.json), uniform across every /v1
// error response.
type ErrorEnvelope struct {
	SchemaVersion int       `json:"schemaVersion"`
	Kind          string    `json:"kind"`
	Error         ErrorBody `json:"error"`
}

// TranslationKeyResource is the GET key read resource (kind
// "translation-key").
type TranslationKeyResource struct {
	SchemaVersion   int    `json:"schemaVersion"`
	Kind            string `json:"kind"`
	ApplicationSlug string `json:"applicationSlug"`
	EnvironmentSlug string `json:"environmentSlug"`
	NamespaceSlug   string `json:"namespaceSlug"`
	TranslationKey  string `json:"translationKey"`
	Present         bool   `json:"present"`
}

// TranslationValueResource is the GET value read resource (kind
// "translation-value"). A missing value is a valid 200 with Value nil and
// ValueRevision "0" (DOM-009: missing is distinct from a present empty
// string, and no fallback occurs).
type TranslationValueResource struct {
	SchemaVersion   int     `json:"schemaVersion"`
	Kind            string  `json:"kind"`
	ApplicationSlug string  `json:"applicationSlug"`
	EnvironmentSlug string  `json:"environmentSlug"`
	NamespaceSlug   string  `json:"namespaceSlug"`
	TranslationKey  string  `json:"translationKey"`
	Locale          string  `json:"locale"`
	Value           *string `json:"value"`
	ValueRevision   string  `json:"valueRevision"`
}

// Cell is one translation grid cell inside a list page. A missing cell
// encodes Value nil with ValueRevision "0"; a present empty string remains
// present (DOM-009).
type Cell struct {
	NamespaceSlug  string  `json:"namespaceSlug"`
	TranslationKey string  `json:"translationKey"`
	Locale         string  `json:"locale"`
	Value          *string `json:"value"`
	ValueRevision  string  `json:"valueRevision"`
}

// CellPage is one deterministic page of translation grid cells (kind
// "translation-cell-page"). NextCursor is nil when the page is the last.
type CellPage struct {
	SchemaVersion int     `json:"schemaVersion"`
	Kind          string  `json:"kind"`
	Items         []Cell  `json:"items"`
	NextCursor    *string `json:"nextCursor"`
}

// ChangeCounts carries the seven required common-v1 change-count fields in a
// recorded mutation summary (ADR-0036 section 6). The object is omitted
// entirely when every count is zero.
type ChangeCounts struct {
	CreatedKeys    int64 `json:"createdKeys"`
	ModifiedKeys   int64 `json:"modifiedKeys"`
	DeletedKeys    int64 `json:"deletedKeys"`
	CreatedValues  int64 `json:"createdValues"`
	ModifiedValues int64 `json:"modifiedValues"`
	DeletedValues  int64 `json:"deletedValues"`
	MissingValues  int64 `json:"missingValues"`
}

// RevisionVector is the common-v1 revisionVector object carried in mutation
// and replay summaries: the post-operation revision identity of the affected
// environment (docs/contract/schemas/common-v1.schema.json #/$defs/revisionVector).
type RevisionVector struct {
	ContentRevision     string `json:"contentRevision"`
	StructureRevision   string `json:"structureRevision"`
	ExportStructureHash string `json:"exportStructureHash"`
}

// MutationSummary is the bounded non-secret recorded summary inside the
// mutation-result and idempotent-replay envelopes. The field set mirrors the
// registered schemas (docs/contract/schemas/mutation-result-v1.schema.json
// `result` and idempotent-replay-v1.schema.json `summary`, both
// additionalProperties:false): resourceType, resourceId, state, changeCounts,
// revisionVector, secretRedacted, receiptRedacted, receiptExpiresAt,
// desiredPayloadHash, changeSetHash, and (replay summaries) details.
//
// Deliberately NOT modeled: the mutation-result `secret` and `receipt`
// properties. They are endpoint-specific FIRST-EXECUTION-only secret-bearing
// fields (a newly generated credential or capability shown once, per API-008);
// the CLI never renders secrets, so decoding them would only create a leak
// path. No review-family flow populates them (verified against
// internal/translations/copy_apply.go buildCopyApplySummary,
// exact_replace_apply.go buildExactReplaceApplySummary, and
// receipts.go buildPreviewSummary). Every other registered field is carried so
// the CLI output shows the original result's revisions and hashes (CLT-004).
type MutationSummary struct {
	ResourceType       string          `json:"resourceType"`
	ResourceID         string          `json:"resourceId,omitempty"`
	State              string          `json:"state,omitempty"`
	ChangeCounts       *ChangeCounts   `json:"changeCounts,omitempty"`
	RevisionVector     *RevisionVector `json:"revisionVector,omitempty"`
	SecretRedacted     bool            `json:"secretRedacted,omitempty"`
	ReceiptRedacted    bool            `json:"receiptRedacted,omitempty"`
	ReceiptExpiresAt   string          `json:"receiptExpiresAt,omitempty"`
	DesiredPayloadHash string          `json:"desiredPayloadHash,omitempty"`
	ChangeSetHash      string          `json:"changeSetHash,omitempty"`
	Details            []ErrorDetail   `json:"details,omitempty"`
}

// IdempotencyMeta is the idempotency block of the mutation-result-v1
// envelope (first execution).
type IdempotencyMeta struct {
	IdempotencyKey string `json:"idempotencyKey"`
	PayloadHash    string `json:"payloadHash"`
	Replayed       bool   `json:"replayed"`
	CompletedAt    string `json:"completedAt"`
	ExpiresAt      string `json:"expiresAt"`
}

// MutationResultEnvelope is the mutation-result-v1 envelope rendered on a
// first-execution success.
type MutationResultEnvelope struct {
	SchemaVersion int             `json:"schemaVersion"`
	Kind          string          `json:"kind"`
	Operation     string          `json:"operation"`
	Result        MutationSummary `json:"result"`
	Idempotency   IdempotencyMeta `json:"idempotency"`
	ResultExpired bool            `json:"resultExpired"`
}

// ReplayRecord is the record block of the idempotent-replay-v1 envelope.
type ReplayRecord struct {
	IdempotencyKey string `json:"idempotencyKey"`
	PayloadHash    string `json:"payloadHash"`
	CompletedAt    string `json:"completedAt"`
	ExpiresAt      string `json:"expiresAt"`
}

// ReplayFailure is the failure block of the idempotent-replay-v1 envelope,
// present iff the original recorded status is >= 400.
type ReplayFailure struct {
	Code              string `json:"code"`
	Retryable         bool   `json:"retryable"`
	RetryAfterSeconds int    `json:"retryAfterSeconds,omitempty"`
}

// IdempotentReplayEnvelope is the idempotent-replay-v1 envelope rendered on
// an API-008 replay (Idempotency-Replayed: true).
type IdempotentReplayEnvelope struct {
	SchemaVersion  int             `json:"schemaVersion"`
	Kind           string          `json:"kind"`
	Operation      string          `json:"operation"`
	OriginalStatus int             `json:"originalStatus"`
	Summary        MutationSummary `json:"summary"`
	Failure        *ReplayFailure  `json:"failure,omitempty"`
	Record         ReplayRecord    `json:"record"`
	ResultExpired  bool            `json:"resultExpired"`
}

// ListOptions is the closed set of structured query filters for the
// listTranslationCells operation (DOM-012). The zero value lists the full
// grid with the server default page size. ExactKey and KeyPrefix are
// mutually exclusive.
type ListOptions struct {
	Locale     string // optional locale filter
	ValueState string // "", "missing", "empty", or "nonempty"
	ExactKey   string // optional exact-key filter
	KeyPrefix  string // optional key-prefix filter
	Limit      int    // 0 = server default (100); max 1000
	Cursor     string // opaque cursor from a previous page's nextCursor
}

// putValueRequest is the canonical single-value write body
// (PUT .../values/{locale}): {"value": string (required), "baseVersion":
// int64 (optional, >= 0)}. It is a struct so the field set is closed by
// construction and encoding is allocation-light (round-1 Perf minor 4).
// BaseVersion is the P2-008 compare-and-swap precondition: nil = unconditional
// write, 0 = requires-missing, n = requires stored version n.
type putValueRequest struct {
	Value       string `json:"value"`
	BaseVersion *int64 `json:"baseVersion,omitempty"`
}

// PutValueOptions carries the optional parameters of one value write.
type PutValueOptions struct {
	// BaseVersion is the optional optimistic-concurrency precondition
	// (DOM-011, RT-001, P2-008): nil keeps the unconditional write, 0
	// requires the value to be missing, n requires stored version n.
	BaseVersion *int64
	// IdempotencyKey is the API-008 ULID key. Empty means the client
	// generates a fresh ULID for the request.
	IdempotencyKey string
}

// MutationOptions carries the optional parameters of one key mutation
// (put/delete key, delete value).
type MutationOptions struct {
	// IdempotencyKey is the API-008 ULID key. Empty means the client
	// generates a fresh ULID for the request.
	IdempotencyKey string
}
