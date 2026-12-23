package summary

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPassedEvidenceRejectsEmptyReferenceCopy(t *testing.T) {
	envelope := New(KindBenchmark, "reference_copy", StatusPassed)
	envelope.Requirements = []string{"DFF-006", "PERF-004", "PERF-005"}
	if err := envelope.Validate(); err == nil {
		t.Fatal("empty reference_copy passed envelope was accepted")
	}
}

func TestPassedEvidenceRejectsFailedBackend(t *testing.T) {
	envelope := validReferenceCopyEnvelope()
	envelope.Backends[1].Status = StatusFailed
	envelope.Backends[1].Error = &Failure{Code: "postgres_failed", Message: "postgres leg failed"}
	if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "postgres status") {
		t.Fatalf("validation error = %v, want failed postgres rejection", err)
	}
}

func TestPassedEvidenceRejectsNonAcceptanceMetadata(t *testing.T) {
	tests := []struct {
		name   string
		result string
	}{
		{name: "synthetic", result: `{"synthetic":true,"acceptance_eligible":true,"performance_status":"measured","acceptance_status":"passed","reference_evidence":true}`},
		{name: "acceptance ineligible", result: `{"acceptance_eligible":false,"performance_status":"measured","acceptance_status":"passed","reference_evidence":true}`},
		{name: "not measured", result: `{"acceptance_eligible":true,"performance_status":"not_measured","acceptance_status":"passed","reference_evidence":true}`},
		{name: "not evaluated", result: `{"acceptance_eligible":true,"performance_status":"measured","acceptance_status":"not_evaluated","reference_evidence":true}`},
		{name: "missing acceptance status", result: `{"acceptance_eligible":true,"performance_status":"measured","reference_evidence":true}`},
		{name: "unclear acceptance status", result: `{"acceptance_eligible":true,"performance_status":"measured","acceptance_status":"unclear","reference_evidence":true}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			envelope := validReferenceCopyEnvelope()
			envelope.Result = json.RawMessage(test.result)
			if err := envelope.Validate(); err == nil {
				t.Fatalf("passed envelope with %s metadata was accepted", test.name)
			}
		})
	}
}

func TestPassedEvidenceAcceptsOrdinaryBackendOnlyEvidence(t *testing.T) {
	for _, fixture := range meaninglessResultFixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			envelope := New(KindE2E, "cli_smoke", StatusPassed)
			envelope.Result = fixture.raw
			envelope.Backends = []BackendResult{{Backend: "cli", Status: StatusPassed, Result: json.RawMessage(`{"ran":true}`)}}
			if err := envelope.Validate(); err != nil {
				t.Fatalf("ordinary backend evidence with empty envelope result %s rejected: %v", fixture.name, err)
			}
		})
	}
}

func TestPassedEvidenceRejectsEmptyResultWhenNoOtherEvidenceExists(t *testing.T) {
	for _, fixture := range meaninglessResultFixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			envelope := New(KindE2E, "cli_smoke", StatusPassed)
			envelope.Result = fixture.raw
			envelope.Backends = []BackendResult{{Backend: "cli", Status: StatusPassed}}
			if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "result evidence") {
				t.Fatalf("result %s validation error = %v, want empty-result rejection", fixture.name, err)
			}
		})
	}
}

func TestPassedEvidenceRejectsEmptyRequiredTopLevelResult(t *testing.T) {
	for _, fixture := range meaninglessResultFixtures() {
		t.Run("reference/"+fixture.name, func(t *testing.T) {
			envelope := validReferenceCopyEnvelope()
			envelope.Result = fixture.raw
			if err := envelope.Validate(); err == nil {
				t.Fatal("reference envelope with empty required top-level result was accepted")
			}
		})
		t.Run("traceability/"+fixture.name, func(t *testing.T) {
			envelope := New(KindTraceabilityCheck, "traceability-check", StatusPassed)
			envelope.Result = fixture.raw
			if err := envelope.Validate(); err == nil {
				t.Fatal("traceability envelope with empty manifest result was accepted")
			}
		})
	}
}

func TestPassedEvidenceFailsClosedForReferenceNames(t *testing.T) {
	envelope := New(KindBenchmark, "reference_exact_replace", StatusPassed)
	envelope.Result = json.RawMessage(`{"evidence":"present but acceptance is unclear"}`)
	envelope.Backends = []BackendResult{
		{Backend: "sqlite", Status: StatusPassed, Result: json.RawMessage(`{"real_backend":true}`)},
		{Backend: "postgres", Status: StatusPassed, Result: json.RawMessage(`{"real_backend":true}`)},
	}
	if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "acceptance status is unclear") {
		t.Fatalf("validation error = %v, want unclear reference acceptance rejection", err)
	}
}

func TestPassedEvidenceRejectsUnknownKind(t *testing.T) {
	for _, status := range []Status{StatusPassed, StatusFailed, StatusSkipped, StatusNotImplemented, StatusInvalidInvocation} {
		t.Run(string(status), func(t *testing.T) {
			envelope := New(KindUnknown, "reference_copy", status)
			envelope.Error = &Failure{Code: "honest_outcome", Message: "truthful non-pass outcome"}
			if status == StatusPassed {
				envelope.Error = nil
			}
			if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "unknown verification kind") {
				t.Fatalf("validation error = %v, want unknown-kind rejection", err)
			}
		})
	}
}

func TestPassedEvidenceAcceptsValidDualConformance(t *testing.T) {
	envelope := New(KindConformance, "harness_smoke", StatusPassed)
	envelope.Backends = []BackendResult{
		{Backend: "sqlite", Status: StatusPassed, Result: json.RawMessage(`{"execution":"ran"}`)},
		{Backend: "postgres", Status: StatusPassed, Result: json.RawMessage(`{"execution":"ran"}`)},
	}
	if err := envelope.Validate(); err != nil {
		t.Fatalf("valid dual-conformance envelope rejected: %v", err)
	}
}

func TestNonPassedEvidenceOutcomesRemainValid(t *testing.T) {
	for _, status := range []Status{StatusFailed, StatusSkipped, StatusNotImplemented, StatusInvalidInvocation} {
		t.Run(string(status), func(t *testing.T) {
			envelope := New(KindBenchmark, "reference_copy", status)
			envelope.Error = &Failure{Code: "honest_outcome", Message: "truthful non-pass outcome"}
			if err := envelope.Validate(); err != nil {
				t.Fatalf("truthful %s envelope rejected: %v", status, err)
			}
		})
	}
}

type resultFixture struct {
	name string
	raw  json.RawMessage
}

func meaninglessResultFixtures() []resultFixture {
	return []resultFixture{
		{name: "missing", raw: nil},
		{name: "empty raw message", raw: json.RawMessage{}},
		{name: "null", raw: json.RawMessage(`null`)},
		{name: "empty object", raw: json.RawMessage(`{}`)},
		{name: "empty array", raw: json.RawMessage(`[]`)},
		{name: "blank string", raw: json.RawMessage(`"   "`)},
		{name: "false", raw: json.RawMessage(`false`)},
		{name: "zero", raw: json.RawMessage(`0`)},
	}
}

func validReferenceCopyEnvelope() Envelope {
	envelope := New(KindBenchmark, "reference_copy", StatusPassed)
	envelope.Requirements = []string{"DFF-006", "PERF-004", "PERF-005"}
	envelope.Result = json.RawMessage(`{"acceptance_eligible":true,"performance_status":"measured","acceptance_status":"passed","reference_evidence":true}`)
	envelope.Backends = []BackendResult{
		{Backend: "sqlite", Status: StatusPassed, Result: json.RawMessage(`{"real_backend":true,"execution":"ran"}`)},
		{Backend: "postgres", Status: StatusPassed, Result: json.RawMessage(`{"real_backend":true,"execution":"ran"}`)},
	}
	return envelope
}
