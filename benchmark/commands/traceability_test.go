package commands

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestSmokeRequirementTraceabilityUsesExactOperationSets(t *testing.T) {
	got := smokeRequirementTraceability()
	want := map[string][]string{
		"sustained_mixed_load":          {"PERF-002", "PERF-004", "PERF-005", "SEC-004"},
		"cold_full_environment_export":  {"PERF-003", "PERF-005", "API-003"},
		"large_atomic_copy":             {"DFF-006", "PERF-004", "PERF-005"},
		"large_atomic_exact_replace":    {"DFF-006", "DFF-007", "PERF-004", "PERF-005"},
		"large_atomic_auto_translation": {"TR-005", "PERF-004", "PERF-005"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("traceability = %#v, want %#v", got, want)
	}
}

func TestSmokeRequirementUnionIsExactAndSerialized(t *testing.T) {
	want := []string{"API-003", "DFF-006", "DFF-007", "PERF-002", "PERF-003", "PERF-004", "PERF-005", "SEC-004", "TR-005"}
	got := smokeRequirementUnion()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("requirement union = %#v, want %#v", got, want)
	}
	report := benchmarkSmokeReport{RequirementIDs: got, RequirementIDsBySuite: smokeRequirementTraceability()}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		RequirementIDs        []string            `json:"requirement_ids"`
		RequirementIDsBySuite map[string][]string `json:"requirement_ids_by_suite"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.RequirementIDs, want) || !reflect.DeepEqual(decoded.RequirementIDsBySuite, smokeRequirementTraceability()) {
		t.Fatalf("serialized requirement evidence = %+v", decoded)
	}
}
