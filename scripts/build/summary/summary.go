// Package summary defines the common machine-readable verification result
// envelope shared by conformance, E2E, benchmark, security, and operations
// entry points.
package summary

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

const SchemaVersion = "i18n.verification-result.v1"

//go:embed schema.json
var schemaJSON []byte

// JSONSchema returns a copy of the JSON Schema for non-Go suite runners. The
// Go Validate method also enforces cross-field rules that the schema describes.
func JSONSchema() []byte {
	return append([]byte(nil), schemaJSON...)
}

type Kind string

const (
	KindUnknown           Kind = "unknown"
	KindConformance       Kind = "conformance"
	KindE2E               Kind = "e2e"
	KindBenchmark         Kind = "benchmark"
	KindSecurity          Kind = "security"
	KindRestoreDrill      Kind = "restore-drill"
	KindPhaseGate         Kind = "phase-gate"
	KindTraceabilityCheck Kind = "traceability-check"
)

type Status string

const (
	StatusPassed            Status = "passed"
	StatusFailed            Status = "failed"
	StatusSkipped           Status = "skipped"
	StatusNotImplemented    Status = "not_implemented"
	StatusInvalidInvocation Status = "invalid_invocation"
)

type Failure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type BackendResult struct {
	Backend string          `json:"backend"`
	Status  Status          `json:"status"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Failure        `json:"error,omitempty"`
}

type Envelope struct {
	SchemaVersion string          `json:"schemaVersion"`
	Kind          Kind            `json:"kind"`
	Suite         string          `json:"suite"`
	Status        Status          `json:"status"`
	StartedAt     time.Time       `json:"startedAt"`
	FinishedAt    time.Time       `json:"finishedAt"`
	Requirements  []string        `json:"requirements"`
	Backends      []BackendResult `json:"backends"`
	Result        json.RawMessage `json:"result,omitempty"`
	Error         *Failure        `json:"error,omitempty"`
}

func New(kind Kind, suite string, status Status) Envelope {
	now := time.Now().UTC()
	return Envelope{
		SchemaVersion: SchemaVersion,
		Kind:          kind,
		Suite:         suite,
		Status:        status,
		StartedAt:     now,
		FinishedAt:    now,
		Requirements:  []string{},
		Backends:      []BackendResult{},
	}
}

func Marshal(envelope Envelope) ([]byte, error) {
	if err := envelope.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(envelope)
}

func ValidateJSON(data []byte) (Envelope, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var envelope Envelope
	if err := decoder.Decode(&envelope); err != nil {
		return Envelope{}, fmt.Errorf("decode verification envelope: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Envelope{}, fmt.Errorf("decode verification envelope: multiple JSON values")
		}
		return Envelope{}, fmt.Errorf("decode verification envelope trailing data: %w", err)
	}
	if err := envelope.Validate(); err != nil {
		return Envelope{}, err
	}
	return envelope, nil
}

func (envelope Envelope) Validate() error {
	if envelope.SchemaVersion != SchemaVersion {
		return fmt.Errorf("schemaVersion = %q, want %q", envelope.SchemaVersion, SchemaVersion)
	}
	if envelope.Kind == KindUnknown {
		return fmt.Errorf("unknown verification kind is not valid evidence")
	}
	if !envelope.Kind.valid() {
		return fmt.Errorf("invalid kind %q", envelope.Kind)
	}
	if strings.TrimSpace(envelope.Suite) == "" {
		return fmt.Errorf("suite must not be empty")
	}
	if !envelope.Status.valid() {
		return fmt.Errorf("invalid status %q", envelope.Status)
	}
	if envelope.StartedAt.IsZero() || envelope.FinishedAt.IsZero() {
		return fmt.Errorf("startedAt and finishedAt are required")
	}
	if envelope.FinishedAt.Before(envelope.StartedAt) {
		return fmt.Errorf("finishedAt precedes startedAt")
	}
	if envelope.Requirements == nil {
		return fmt.Errorf("requirements must be an array, not null or missing")
	}
	if err := ValidateRequirementIDs(envelope.Requirements); err != nil {
		return err
	}
	if envelope.Backends == nil {
		return fmt.Errorf("backends must be an array, not null or missing")
	}
	if len(envelope.Result) != 0 && !json.Valid(envelope.Result) {
		return fmt.Errorf("result contains invalid JSON")
	}
	if err := validateOutcome(envelope.Status, envelope.Error, "envelope"); err != nil {
		return err
	}
	seenBackends := make(map[string]struct{}, len(envelope.Backends))
	for index, backend := range envelope.Backends {
		if strings.TrimSpace(backend.Backend) == "" {
			return fmt.Errorf("backends[%d].backend must not be empty", index)
		}
		if envelope.Kind == KindConformance && backend.Backend != "sqlite" && backend.Backend != "postgres" {
			return fmt.Errorf("backends[%d].backend = %q, want sqlite or postgres", index, backend.Backend)
		}
		if _, duplicate := seenBackends[backend.Backend]; duplicate {
			return fmt.Errorf("duplicate backend result %q", backend.Backend)
		}
		seenBackends[backend.Backend] = struct{}{}
		if !backend.Status.valid() {
			return fmt.Errorf("backends[%d] has invalid status %q", index, backend.Status)
		}
		if len(backend.Result) != 0 && !json.Valid(backend.Result) {
			return fmt.Errorf("backends[%d].result contains invalid JSON", index)
		}
		if err := validateOutcome(backend.Status, backend.Error, fmt.Sprintf("backends[%d]", index)); err != nil {
			return err
		}
	}
	if envelope.Status == StatusPassed {
		if err := envelope.validatePassedEvidence(seenBackends); err != nil {
			return err
		}
	}
	return nil
}

func (envelope Envelope) validatePassedEvidence(seenBackends map[string]struct{}) error {
	if strings.Contains(strings.ToLower(envelope.Suite), "synthetic") {
		return fmt.Errorf("passed suite %q has a synthetic label and is not passed evidence", envelope.Suite)
	}
	reference := envelope.referencePassedSuite()
	dualBackend := envelope.Kind == KindConformance || envelope.Kind == KindPhaseGate || reference
	if dualBackend {
		_, sqlite := seenBackends["sqlite"]
		_, postgres := seenBackends["postgres"]
		if len(envelope.Backends) != 2 || !sqlite || !postgres {
			return fmt.Errorf("passed kind %q suite %q requires exactly one sqlite and one postgres backend", envelope.Kind, envelope.Suite)
		}
	}
	if envelope.Kind == KindRestoreDrill {
		if envelope.Suite != "sqlite" && envelope.Suite != "postgres" {
			return fmt.Errorf("passed restore-drill suite %q must be sqlite or postgres", envelope.Suite)
		}
		if len(envelope.Backends) != 1 {
			return fmt.Errorf("passed restore-drill suite %q requires exactly one %s backend", envelope.Suite, envelope.Suite)
		}
		if _, matching := seenBackends[envelope.Suite]; !matching {
			return fmt.Errorf("passed restore-drill suite %q requires exactly one %s backend", envelope.Suite, envelope.Suite)
		}
	}
	ordinaryBackendSuite := (envelope.Kind == KindBenchmark || envelope.Kind == KindSecurity || envelope.Kind == KindE2E) && !reference
	if ordinaryBackendSuite && len(envelope.Backends) == 0 {
		return fmt.Errorf("passed kind %q suite %q requires at least one real passed backend", envelope.Kind, envelope.Suite)
	}
	for index, backend := range envelope.Backends {
		if strings.Contains(strings.ToLower(backend.Backend), "synthetic") {
			return fmt.Errorf("backends[%d] synthetic backend %q is not passed evidence", index, backend.Backend)
		}
		if backend.Status != StatusPassed {
			return fmt.Errorf("backend %s status %s prevents a passed envelope", backend.Backend, backend.Status)
		}
		if err := validatePassedResultMetadata(backend.Result, fmt.Sprintf("backends[%d].result", index), reference, false); err != nil {
			return err
		}
	}
	if reference && !meaningfulPassResult(envelope.Result) {
		return fmt.Errorf("passed reference suite %q requires meaningful top-level result evidence", envelope.Suite)
	}
	if err := validatePassedResultMetadata(envelope.Result, "result", reference, reference); err != nil {
		return err
	}
	if reference {
		for index, backend := range envelope.Backends {
			if !meaningfulPassResult(backend.Result) {
				return fmt.Errorf("backends[%d] %s requires meaningful reference leg result evidence", index, backend.Backend)
			}
			if err := requireRealBackendMetadata(backend.Result, fmt.Sprintf("backends[%d].result", index)); err != nil {
				return err
			}
		}
	}
	if envelope.Kind == KindTraceabilityCheck {
		for index, backend := range envelope.Backends {
			if backend.Backend != "sqlite" && backend.Backend != "postgres" {
				return fmt.Errorf("backends[%d].backend = %q is not a real traceability-check backend; omit fake legs", index, backend.Backend)
			}
		}
	}

	switch envelope.Kind {
	case KindConformance:
		for index, backend := range envelope.Backends {
			if !meaningfulPassResult(backend.Result) {
				return fmt.Errorf("backends[%d] %s requires meaningful leg result evidence", index, backend.Backend)
			}
		}
	case KindPhaseGate:
		if !meaningfulPassResult(envelope.Result) {
			return fmt.Errorf("passed phase-gate requires meaningful phase-gate result evidence")
		}
		for index, backend := range envelope.Backends {
			if !meaningfulPassResult(backend.Result) {
				return fmt.Errorf("backends[%d] %s requires meaningful phase-gate leg result evidence", index, backend.Backend)
			}
		}
	case KindRestoreDrill:
		if !meaningfulPassResult(envelope.Result) && !meaningfulPassResult(envelope.Backends[0].Result) {
			return fmt.Errorf("passed restore-drill requires meaningful restore evidence")
		}
	case KindTraceabilityCheck:
		if !meaningfulPassResult(envelope.Result) {
			return fmt.Errorf("passed traceability-check requires a meaningful traceability/evidence-manifest result")
		}
	case KindBenchmark, KindSecurity, KindE2E:
		if !reference && !meaningfulPassResult(envelope.Result) && !envelope.hasMeaningfulBackendResult() {
			return fmt.Errorf("passed kind %q suite %q requires meaningful envelope or backend result evidence", envelope.Kind, envelope.Suite)
		}
	default:
		return fmt.Errorf("unsupported passed verification kind %q", envelope.Kind)
	}
	return nil
}

func (envelope Envelope) referencePassedSuite() bool {
	switch envelope.Kind {
	case KindBenchmark, KindSecurity, KindE2E:
	default:
		return false
	}
	if strings.Contains(strings.ToLower(envelope.Suite), "reference") {
		return true
	}
	var value any
	if len(bytes.TrimSpace(envelope.Result)) != 0 && json.Unmarshal(envelope.Result, &value) == nil && declaresReferenceEvidence(value) {
		return true
	}
	for _, backend := range envelope.Backends {
		value = nil
		if len(bytes.TrimSpace(backend.Result)) != 0 && json.Unmarshal(backend.Result, &value) == nil && declaresReferenceEvidence(value) {
			return true
		}
	}
	return false
}

func declaresReferenceEvidence(value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			switch key {
			case "reference_evidence":
				if evidence, ok := child.(bool); !ok || evidence {
					return true
				}
			case "mode":
				if mode, ok := child.(string); ok && strings.EqualFold(strings.TrimSpace(mode), "reference") {
					return true
				}
			case "acceptance_scope":
				if scope, ok := child.(string); ok && strings.Contains(strings.ToLower(scope), "reference") {
					return true
				}
			}
			if declaresReferenceEvidence(child) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if declaresReferenceEvidence(child) {
				return true
			}
		}
	}
	return false
}

func (envelope Envelope) hasMeaningfulBackendResult() bool {
	for _, backend := range envelope.Backends {
		if meaningfulPassResult(backend.Result) {
			return true
		}
	}
	return false
}

func meaningfulPassResult(raw json.RawMessage) bool {
	if len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return false
	}
	switch typed := value.(type) {
	case nil:
		return false
	case map[string]any:
		return len(typed) != 0
	case []any:
		return len(typed) != 0
	case string:
		return strings.TrimSpace(typed) != ""
	case bool:
		return typed
	case float64:
		return typed != 0
	default:
		return true
	}
}

func requireRealBackendMetadata(raw json.RawMessage, location string) error {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("%s contains invalid reference leg metadata: %w", location, err)
	}
	object, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("%s reference backend identity is unclear: real_backend=true is required", location)
	}
	real, ok := object["real_backend"].(bool)
	if !ok || !real {
		return fmt.Errorf("%s reference backend identity is unclear: real_backend=true is required", location)
	}
	return nil
}

func validatePassedResultMetadata(raw json.RawMessage, location string, reference, requireAcceptance bool) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("%s contains invalid result metadata: %w", location, err)
	}
	if requireAcceptance {
		object, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("%s reference acceptance status is unclear", location)
		}
		eligible, ok := object["acceptance_eligible"].(bool)
		if !ok || !eligible {
			return fmt.Errorf("%s reference acceptance status is unclear: acceptance_eligible=true is required", location)
		}
		status, ok := object["acceptance_status"].(string)
		if !ok || !clearReferenceAcceptanceStatus(status) {
			return fmt.Errorf("%s reference acceptance status is unclear: an explicit passing acceptance_status is required", location)
		}
	}
	return validatePassedMetadataValue(value, location, reference)
}

func validatePassedMetadataValue(value any, location string, reference bool) error {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			path := location + "." + key
			if text, ok := child.(string); ok && nonPassMetadataText(text) {
				return fmt.Errorf("%s contains non-pass evidence %q", path, text)
			}
			switch key {
			case "synthetic":
				synthetic, ok := child.(bool)
				if !ok || synthetic {
					return fmt.Errorf("%s must be false for passed evidence", path)
				}
			case "acceptance_eligible":
				eligible, ok := child.(bool)
				if !ok || !eligible {
					return fmt.Errorf("%s must be true for passed evidence", path)
				}
			case "real_backend":
				real, ok := child.(bool)
				if !ok || !real {
					return fmt.Errorf("%s must be true for passed evidence", path)
				}
			case "reference_evidence":
				if reference {
					evidence, ok := child.(bool)
					if !ok || !evidence {
						return fmt.Errorf("%s must be true for passed reference evidence", path)
					}
				}
			case "acceptance_status":
				if reference {
					status, ok := child.(string)
					if !ok || !clearReferenceAcceptanceStatus(status) {
						return fmt.Errorf("%s has unclear reference acceptance status %q", path, status)
					}
				}
			}
			if err := validatePassedMetadataValue(child, path, reference); err != nil {
				return err
			}
		}
	case []any:
		for index, child := range typed {
			if err := validatePassedMetadataValue(child, fmt.Sprintf("%s[%d]", location, index), reference); err != nil {
				return err
			}
		}
	}
	return nil
}

func nonPassMetadataText(text string) bool {
	normalized := strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(text)))
	return normalized == "synthetic" || strings.HasPrefix(normalized, "synthetic_") ||
		normalized == "not_measured" || strings.HasPrefix(normalized, "not_measured_") ||
		normalized == "not_evaluated" || strings.HasPrefix(normalized, "not_evaluated_") ||
		normalized == "mechanics_completed"
}

func clearReferenceAcceptanceStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pass", "passed", "eligible", "accepted", "valid", "measured", "reference_dataset_acceptance_passed":
		return true
	default:
		return false
	}
}

// ValidateIdentity validates an envelope and binds it to the invocation that
// requested it. Suite runners must use this check at the dispatcher boundary;
// an envelope is not portable evidence for a different kind or suite.
func (envelope Envelope) ValidateIdentity(expectedKind Kind, expectedSuite string) error {
	if err := envelope.Validate(); err != nil {
		return err
	}
	if expectedKind == KindUnknown || !expectedKind.valid() {
		return fmt.Errorf("invalid expected kind %q", expectedKind)
	}
	if strings.TrimSpace(expectedSuite) == "" {
		return fmt.Errorf("expected suite must not be empty")
	}
	if envelope.Kind != expectedKind {
		return fmt.Errorf("invalid_summary: kind = %q, want %q", envelope.Kind, expectedKind)
	}
	if envelope.Suite != expectedSuite {
		return fmt.Errorf("invalid_summary: suite = %q, want %q", envelope.Suite, expectedSuite)
	}
	return nil
}

func validateOutcome(status Status, failure *Failure, location string) error {
	if status == StatusPassed {
		if failure != nil {
			return fmt.Errorf("%s has passed status with an error", location)
		}
		return nil
	}
	if failure == nil {
		return fmt.Errorf("%s has %s status without an error", location, status)
	}
	if strings.TrimSpace(failure.Code) == "" || strings.TrimSpace(failure.Message) == "" {
		return fmt.Errorf("%s error code and message must not be empty", location)
	}
	return nil
}

func (kind Kind) valid() bool {
	switch kind {
	case KindConformance, KindE2E, KindBenchmark, KindSecurity, KindRestoreDrill, KindPhaseGate, KindTraceabilityCheck:
		return true
	default:
		return false
	}
}

func (status Status) valid() bool {
	switch status {
	case StatusPassed, StatusFailed, StatusSkipped, StatusNotImplemented, StatusInvalidInvocation:
		return true
	default:
		return false
	}
}
