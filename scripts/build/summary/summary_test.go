package summary

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPassedEnvelopeRoundTrip(t *testing.T) {
	envelope := New(KindE2E, "cli_smoke", StatusPassed)
	envelope.Requirements = []string{"CLT-002"}
	envelope.Result = json.RawMessage(`{"artifacts":2}`)
	envelope.Backends = []BackendResult{{
		Backend: "cli",
		Status:  StatusPassed,
		Result:  json.RawMessage(`{"real_backend":true,"executed":true}`),
	}}
	data, err := Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	decoded, err := ValidateJSON(data)
	if err != nil {
		t.Fatalf("validate envelope: %v", err)
	}
	if decoded.Kind != KindE2E || decoded.Suite != "cli_smoke" || decoded.Status != StatusPassed {
		t.Fatalf("unexpected envelope: %+v", decoded)
	}
}

func TestConformancePassRequiresBothBackends(t *testing.T) {
	envelope := New(KindConformance, "harness_smoke", StatusPassed)
	envelope.Backends = []BackendResult{{
		Backend: "sqlite",
		Status:  StatusPassed,
		Result:  json.RawMessage(`{"execution":"ran"}`),
	}}
	if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "exactly one sqlite and one postgres") {
		t.Fatalf("validation error = %v, want missing postgres error", err)
	}
	envelope.Backends = append(envelope.Backends, BackendResult{
		Backend: "postgres",
		Status:  StatusPassed,
		Result:  json.RawMessage(`{"execution":"ran"}`),
	})
	if err := envelope.Validate(); err != nil {
		t.Fatalf("valid dual-backend envelope without top-level result rejected: %v", err)
	}
}

func TestConformancePassRejectsSkippedBackend(t *testing.T) {
	envelope := New(KindConformance, "harness_smoke", StatusPassed)
	envelope.Backends = []BackendResult{
		{Backend: "sqlite", Status: StatusPassed, Result: json.RawMessage(`{"execution":"ran"}`)},
		{
			Backend: "postgres",
			Status:  StatusSkipped,
			Error:   &Failure{Code: "backend_unavailable", Message: "PostgreSQL was not run"},
		},
	}
	if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "postgres status") {
		t.Fatalf("validation error = %v, want skipped postgres error", err)
	}
}

func TestFailedEnvelopeRequiresError(t *testing.T) {
	envelope := New(KindSecurity, "authorization_matrix", StatusFailed)
	if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "without an error") {
		t.Fatalf("validation error = %v, want missing error detail", err)
	}
}

func TestNullCollectionsAreRejected(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Envelope)
		want   string
	}{
		{name: "requirements", mutate: func(envelope *Envelope) { envelope.Requirements = nil }, want: "requirements"},
		{name: "backends", mutate: func(envelope *Envelope) { envelope.Backends = nil }, want: "backends"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			envelope := New(KindBenchmark, "benchmark_smoke", StatusFailed)
			envelope.Error = &Failure{Code: "honest_outcome", Message: "truthful non-pass outcome"}
			test.mutate(&envelope)
			if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validation error = %v, want nil %s error", err, test.name)
			}
		})
	}
}

func TestEmptyCollectionsAndResultRemainValidForNonPassedEnvelope(t *testing.T) {
	envelope := New(KindTraceabilityCheck, "traceability-check", StatusSkipped)
	envelope.Error = &Failure{Code: "honest_outcome", Message: "truthful non-pass outcome"}
	envelope.Requirements = []string{}
	envelope.Backends = []BackendResult{}
	envelope.Result = json.RawMessage(`{}`)
	if err := envelope.Validate(); err != nil {
		t.Fatalf("empty arrays and empty result on non-pass envelope rejected: %v", err)
	}
	if envelope.Requirements == nil || envelope.Backends == nil {
		t.Fatal("empty collection fixture unexpectedly became nil")
	}
}

func TestUnknownFieldAndTrailingValueAreRejected(t *testing.T) {
	envelope := New(KindPhaseGate, "0", StatusFailed)
	envelope.Error = &Failure{Code: "honest_outcome", Message: "truthful non-pass outcome"}
	data, err := Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	object["unexpected"] = true
	withUnknownField, err := json.Marshal(object)
	if err != nil {
		t.Fatalf("marshal unknown-field fixture: %v", err)
	}
	if _, err := ValidateJSON(withUnknownField); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("validation error = %v, want unknown-field error", err)
	}
	withTrailingValue := append(data, []byte(` {}`)...)
	if _, err := ValidateJSON(withTrailingValue); err == nil || !strings.Contains(err.Error(), "multiple JSON values") {
		t.Fatalf("validation error = %v, want trailing-value error", err)
	}
}

func TestFinishedAtMustNotPrecedeStartedAt(t *testing.T) {
	envelope := New(KindRestoreDrill, "sqlite", StatusFailed)
	envelope.Error = &Failure{Code: "honest_outcome", Message: "truthful non-pass outcome"}
	envelope.StartedAt = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	envelope.FinishedAt = envelope.StartedAt.Add(-time.Second)
	if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "precedes") {
		t.Fatalf("validation error = %v, want timestamp-order error", err)
	}
}

func TestJSONSchemaIsEmbedded(t *testing.T) {
	schema := JSONSchema()
	if !strings.Contains(string(schema), SchemaVersion) {
		t.Fatalf("embedded schema does not contain %q", SchemaVersion)
	}
	schema[0] = 'X'
	if JSONSchema()[0] == 'X' {
		t.Fatal("JSONSchema returned mutable shared storage")
	}
}
