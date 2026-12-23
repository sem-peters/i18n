// Package runner provides reproducible performance-benchmark scaffolding.
//
// The package deliberately separates benchmark mechanics from the product
// storage, HTTP, realtime, and operating-system integrations. A synthetic
// adapter can test the mechanics, but it can never make a reference
// acceptance check eligible. Reference runs require real measurements and
// explicit evidence for every required step.
package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// Operation identifies a benchmark operation.
type Operation string

const (
	OperationNamespaceRead       Operation = "namespace_read"
	OperationMetadataRead        Operation = "metadata_read"
	OperationSingleValueWrite    Operation = "single_value_write"
	OperationFullEnvironmentRead Operation = "full_environment_export"
)

// Format and encoding values used by read contracts. FormatCanonicalJSON is
// reserved for the product CJSONv1 snapshot schema; FormatBenchmarkJSON is the
// explicitly non-product deterministic smoke encoding.
const (
	FormatCanonicalJSON = "canonical-json"
	FormatBenchmarkJSON = "benchmark-json"
	CanonicalMediaType  = "application/vnd.i18n.canonical+json; schema=1"
	EncodingIdentity    = "identity"
)

// Timing bases are explicit so client-observed or synthetic durations cannot
// silently be reported as kernel-final-byte server time.
const (
	TimingKernelFinalByte = "kernel-final-byte"
	TimingClientObserved  = "client-observed"
	TimingSynthetic       = "synthetic"
)

// DatasetIdentity binds a run to the exact generated input.
type DatasetIdentity struct {
	Schema                  string `json:"schema"`
	ProfileSchemaVersion    int    `json:"profile_schema_version"`
	ProfileVersion          string `json:"profile_version"`
	ProfileSHA256           string `json:"profile_sha256"`
	Seed                    string `json:"seed"`
	ContentSHA256           string `json:"content_sha256"`
	Shape                   string `json:"shape"`
	TotalValues             int64  `json:"total_values"`
	ApplicationEnvironments int64  `json:"application_environments"`
	LogicalKeys             int64  `json:"logical_keys"`
	NamespaceValueCount     int64  `json:"namespace_value_count"`
	EnvironmentValueCount   int64  `json:"environment_value_count"`
}

// Identity describes the system under test. Synthetic must be true for every
// test double; reference evaluation refuses synthetic identities.
type Identity struct {
	Backend       string          `json:"backend"`
	ServerVersion string          `json:"server_version"`
	Node          string          `json:"node"`
	Dataset       DatasetIdentity `json:"dataset"`
	Synthetic     bool            `json:"synthetic"`
	IdentityNote  string          `json:"identity_note,omitempty"`
}

// IdentityProvider is implemented by targets that can attest their identity.
type IdentityProvider interface {
	BenchmarkIdentity(context.Context) (Identity, error)
}

// Request is an integration-neutral operation request. RequestFactory is
// responsible for product-specific paths, authentication, valid unique ULID
// idempotency keys, and expected canonical payload hashes.
type Request struct {
	Operation                Operation `json:"operation"`
	Sequence                 uint64    `json:"sequence"`
	Subject                  string    `json:"subject,omitempty"`
	WriteOrdinal             uint64    `json:"write_ordinal,omitempty"`
	BaseRevision             string    `json:"base_revision,omitempty"`
	Application              string    `json:"application,omitempty"`
	Environment              string    `json:"environment,omitempty"`
	Namespace                string    `json:"namespace,omitempty"`
	Key                      string    `json:"key,omitempty"`
	Locale                   string    `json:"locale,omitempty"`
	Payload                  []byte    `json:"-"`
	IdempotencyKey           string    `json:"idempotency_key,omitempty"`
	Format                   string    `json:"format,omitempty"`
	ContentEncoding          string    `json:"content_encoding,omitempty"`
	ExpectedPayloadSHA256    string    `json:"expected_payload_sha256,omitempty"`
	ExpectedValueCount       int64     `json:"expected_value_count,omitempty"`
	ExpectAllPresentNonEmpty bool      `json:"expect_all_present_non_empty,omitempty"`
}

// RequestFactory creates deterministic requests. Implementations must not
// reuse idempotency keys across independent reference runs.
type RequestFactory interface {
	NewRequest(context.Context, Operation, uint64) (Request, error)
	DatasetIdentity() DatasetIdentity
}

// OperationSequence separates the global offered-load ordinal from the
// zero-based ordinal within one operation type. SubjectOrdinal is the stable
// zero-based API-key subject assignment (global sequence modulo ten).
// SubjectRequestOrdinal selects the operation within that subject's normative
// 100-request residue class; it is never derived from global sequence modulo
// 100. Run-scoped identity and replay freshness remain separate evidence.
type OperationSequence struct {
	GlobalSequence        uint64 `json:"global_sequence"`
	OperationOrdinal      uint64 `json:"operation_ordinal"`
	SubjectOrdinal        uint64 `json:"subject_ordinal"`
	SuperblockOrdinal     uint64 `json:"superblock_ordinal"`
	OrdinalInSuperblock   uint64 `json:"ordinal_in_superblock"`
	SubjectRequestOrdinal uint64 `json:"subject_request_ordinal"`
}

// OperationOrdinalRequestFactory is the additive reference integration
// boundary. The legacy RequestFactory remains available for smoke mechanics.
// Adapters aliasing this interface must alias OperationSequence as well;
// structurally identical named parameter types do not satisfy Go interfaces.
type OperationOrdinalRequestFactory interface {
	NewRequestAtOrdinal(context.Context, Operation, OperationSequence) (Request, error)
}

// ServerTiming is supplied by server instrumentation. HeadersParsedAt must
// be the instant request headers were parsed, not handler entry or client send
// time. FinalByteAt must be captured after the successful connection write
// containing the final response byte returns to the server.
type ServerTiming struct {
	Basis                   string    `json:"basis"`
	HeadersParsedAt         time.Time `json:"headers_parsed_at"`
	FinalByteAt             time.Time `json:"final_byte_at"`
	DurationNanos           int64     `json:"duration_nanos"`
	FinalByteHandedToKernel bool      `json:"final_byte_handed_to_kernel"`
	HeadersParsedEvidence   string    `json:"headers_parsed_evidence,omitempty"`
	FinalByteEvidence       string    `json:"final_byte_evidence,omitempty"`
	Synthetic               bool      `json:"synthetic"`
}

// ValidForReference reports whether the measurement has the required kernel
// final-byte semantics and non-synthetic evidence.
func (s *ServerTiming) ValidForReference() bool {
	return s != nil && !s.Synthetic && s.Basis == TimingKernelFinalByte &&
		s.FinalByteHandedToKernel && !s.HeadersParsedAt.IsZero() &&
		!s.FinalByteAt.IsZero() && s.DurationNanos >= 0 &&
		s.FinalByteAt.Sub(s.HeadersParsedAt) == time.Duration(s.DurationNanos) &&
		s.HeadersParsedEvidence != "" && s.FinalByteEvidence != ""
}

// Duration returns the measured server duration when present.
func (s *ServerTiming) Duration() time.Duration {
	if s == nil {
		return 0
	}
	return time.Duration(s.DurationNanos)
}

// Result is the integration-neutral outcome of an operation. Payload metadata
// is computed by streaming the response; large payloads must not be buffered
// merely to populate these fields.
type Result struct {
	StatusCode           int               `json:"status_code"`
	BytesReceived        int64             `json:"bytes_received"`
	PayloadSHA256        string            `json:"payload_sha256,omitempty"`
	ValueCount           int64             `json:"value_count,omitempty"`
	AllPresentNonEmpty   bool              `json:"all_present_non_empty"`
	Format               string            `json:"format,omitempty"`
	ContentEncoding      string            `json:"content_encoding,omitempty"`
	ServerTiming         *ServerTiming     `json:"server_timing,omitempty"`
	TimingError          string            `json:"timing_error,omitempty"`
	EventCommitted       bool              `json:"event_committed"`
	EventSequence        uint64            `json:"event_sequence,omitempty"`
	ExpectedWSRecipients int               `json:"expected_ws_recipients,omitempty"`
	Evidence             map[string]string `json:"evidence,omitempty"`
}

// Target executes product operations.
type Target interface {
	Do(context.Context, Request) (Result, error)
}

// WebSocketRequest describes an authorized subscription.
type WebSocketRequest struct {
	ClientID    int    `json:"client_id"`
	Subject     string `json:"subject,omitempty"`
	Application string `json:"application,omitempty"`
	Environment string `json:"environment,omitempty"`
	Namespace   string `json:"namespace,omitempty"`
	Authorized  bool   `json:"authorized"`
}

// WebSocketEvent is one received realtime event. Content is intentionally not
// retained in benchmark reports.
type WebSocketEvent struct {
	Sequence   uint64    `json:"sequence"`
	ReceivedAt time.Time `json:"received_at"`
	Bytes      int64     `json:"bytes"`
	EventType  string    `json:"event_type,omitempty"`
}

// WebSocketClient is the realtime adapter boundary.
type WebSocketClient interface {
	Receive(context.Context) (WebSocketEvent, error)
	Close() error
}

// WebSocketConnection pairs a client with the factory's authorization
// evidence. Merely requesting a scope is not proof that access was granted.
type WebSocketConnection struct {
	Client        WebSocketClient `json:"-"`
	Authorized    bool            `json:"authorized"`
	ScopeEvidence string          `json:"scope_evidence,omitempty"`
}

// WebSocketFactory opens authorized product WebSocket subscriptions.
type WebSocketFactory interface {
	Open(context.Context, WebSocketRequest) (WebSocketConnection, error)
}

// RawWriter serializes raw records as NDJSON and hashes the exact bytes. It is
// safe for concurrent operation goroutines.
type RawWriter struct {
	mu   sync.Mutex
	w    io.Writer
	hash interface {
		Write([]byte) (int, error)
		Sum([]byte) []byte
	}
	count uint64
	err   error
}

// NewRawWriter constructs a streaming NDJSON writer.
func NewRawWriter(w io.Writer) *RawWriter {
	if w == nil {
		w = io.Discard
	}
	return &RawWriter{w: w, hash: sha256.New()}
}

// Write appends one JSON record followed by a newline.
func (w *RawWriter) Write(v any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	b, err := json.Marshal(v)
	if err != nil {
		w.err = fmt.Errorf("marshal raw benchmark record: %w", err)
		return w.err
	}
	b = append(b, '\n')
	var n int
	if n, err = w.w.Write(b); err != nil {
		w.err = fmt.Errorf("write raw benchmark record: %w", err)
		return w.err
	}
	if n != len(b) {
		w.err = fmt.Errorf("write raw benchmark record: %w", io.ErrShortWrite)
		return w.err
	}
	if _, err = w.hash.Write(b); err != nil {
		w.err = fmt.Errorf("hash raw benchmark record: %w", err)
		return w.err
	}
	w.count++
	return nil
}

// Count returns the number of complete records written.
func (w *RawWriter) Count() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.count
}

// SHA256 returns the digest of all complete NDJSON records written so far.
func (w *RawWriter) SHA256() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return hex.EncodeToString(w.hash.Sum(nil))
}

// Err returns the first persistent output error.
func (w *RawWriter) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// RawEvidence describes an NDJSON sidecar.
type RawEvidence struct {
	Records  uint64 `json:"records"`
	SHA256   string `json:"sha256"`
	Format   string `json:"format"`
	Included bool   `json:"included"`
}

func rawEvidence(w *RawWriter) RawEvidence {
	if w == nil {
		return RawEvidence{Format: "ndjson"}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return RawEvidence{
		Records: w.count,
		SHA256:  hex.EncodeToString(w.hash.Sum(nil)),
		Format:  "ndjson",
		// A partial sidecar is not complete evidence. The persistent error is
		// also joined into the run result by each runner.
		Included: w.count > 0 && w.err == nil,
	}
}

// Check is an objective threshold evaluation. Status is not_evaluated when a
// smoke run or missing integration makes acceptance evidence unavailable.
type Check struct {
	Status string `json:"status"`
	Actual any    `json:"actual,omitempty"`
	Target any    `json:"target,omitempty"`
	Reason string `json:"reason,omitempty"`
}

const (
	CheckPass         = "pass"
	CheckFail         = "fail"
	CheckNotEvaluated = "not_evaluated"
)

// NotEvaluated returns an explicit non-claim.
func NotEvaluated(reason string) Check {
	return Check{Status: CheckNotEvaluated, Reason: reason}
}

// referenceEvidenceBlocker identifies certification evidence that cannot be
// inferred from the current adapter attestations. This is intentionally
// internal: adding the required proof interfaces requires coordinator
// sequencing with the adapter owners.
type referenceEvidenceBlocker struct {
	check  string
	reason string
}

func baseReferenceEvidenceBlockers() []referenceEvidenceBlocker {
	return []referenceEvidenceBlocker{
		{check: "independent_identity", reason: "independent target/factory identity and normative profile verification is not attached"},
		{check: "concrete_kernel_timing", reason: "correlated header-parse and complete final-kernel-byte proof is not attached"},
		{check: "independent_raw_artifacts", reason: "independent raw artifact count and hash verification is not attached"},
	}
}

func applyReferenceEvidenceBlockers(checks map[string]Check, extra ...referenceEvidenceBlocker) []string {
	blockers := append(baseReferenceEvidenceBlockers(), extra...)
	reasons := make([]string, 0, len(blockers))
	for _, blocker := range blockers {
		checks[blocker.check] = NotEvaluated(blocker.reason)
		reasons = append(reasons, blocker.reason)
	}
	return reasons
}

// Evaluate returns pass/fail for a boolean objective check.
func Evaluate(ok bool, actual, target any) Check {
	status := CheckFail
	if ok {
		status = CheckPass
	}
	return Check{Status: status, Actual: actual, Target: target}
}

// ValidateIdentity rejects missing or ambiguous backend identities.
func ValidateIdentity(identity Identity) error {
	if identity.Backend != "sqlite" && identity.Backend != "postgres" {
		return fmt.Errorf("backend must be sqlite or postgres, got %q", identity.Backend)
	}
	if identity.Dataset.Schema == "" || identity.Dataset.Seed == "" || identity.Dataset.ContentSHA256 == "" {
		return errors.New("dataset schema, seed, and content SHA-256 are required")
	}
	return nil
}

// ValidateReferenceIdentity fails closed before a reference run. The dataset
// fingerprint and seed are published in the raw report for comparison with the
// independent dataset_validation report.
func ValidateReferenceIdentity(identity Identity, identityErr error) error {
	if identityErr != nil {
		return identityErr
	}
	if err := ValidateIdentity(identity); err != nil {
		return err
	}
	if identity.Synthetic {
		return errors.New("synthetic identities are not eligible for reference benchmarks")
	}
	if identity.ServerVersion == "" || identity.Node == "" {
		return errors.New("reference server version and node identity are required")
	}
	dataset := identity.Dataset
	if dataset.ProfileSchemaVersion != 1 {
		return fmt.Errorf("reference dataset profile schema is missing or unsupported: %d", dataset.ProfileSchemaVersion)
	}
	if err := validateReferenceProfile(dataset.ProfileVersion, dataset.ProfileSHA256, ReferenceFirst1000SHA256); err != nil {
		return err
	}
	if dataset.Shape != ModeReference || dataset.TotalValues != 20000000 ||
		dataset.ApplicationEnvironments != 100 || dataset.LogicalKeys != 250000 ||
		dataset.EnvironmentValueCount != 200000 || dataset.NamespaceValueCount != 4000 {
		return fmt.Errorf("reference dataset identity has wrong shape: %+v", dataset)
	}
	return nil
}

// ErrorString converts an error to a stable raw-report string.
func ErrorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// IsTimeout reports context deadline exhaustion without hiding other errors.
func IsTimeout(ctx context.Context, err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)
}
