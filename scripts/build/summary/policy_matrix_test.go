package summary

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestOrdinaryPassedEvidenceLocationMatrix(t *testing.T) {
	for _, kind := range []Kind{KindBenchmark, KindSecurity, KindE2E} {
		t.Run(string(kind)+"/envelope only", func(t *testing.T) {
			envelope := New(kind, "ordinary_suite", StatusPassed)
			envelope.Result = json.RawMessage(`{"executed":true}`)
			envelope.Backends = []BackendResult{{Backend: "sqlite", Status: StatusPassed}}
			if err := envelope.Validate(); err != nil {
				t.Fatalf("ordinary envelope-only evidence rejected: %v", err)
			}
		})
		t.Run(string(kind)+"/backend only", func(t *testing.T) {
			envelope := New(kind, "ordinary_suite", StatusPassed)
			envelope.Backends = []BackendResult{{
				Backend: "sqlite",
				Status:  StatusPassed,
				Result:  json.RawMessage(`{"real_backend":true,"executed":true}`),
			}}
			if err := envelope.Validate(); err != nil {
				t.Fatalf("ordinary backend-only evidence rejected: %v", err)
			}
		})
		t.Run(string(kind)+"/backend required", func(t *testing.T) {
			envelope := New(kind, "ordinary_suite", StatusPassed)
			envelope.Result = json.RawMessage(`{"executed":true}`)
			if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "real passed backend") {
				t.Fatalf("validation error = %v, want real-backend requirement", err)
			}
		})
	}
}

func TestOrdinaryPassedEvidenceRejectsSyntheticAndNonPassLabels(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Envelope)
	}{
		{
			name: "synthetic suite",
			mutate: func(envelope *Envelope) {
				envelope.Suite = "synthetic_smoke"
			},
		},
		{
			name: "synthetic backend",
			mutate: func(envelope *Envelope) {
				envelope.Backends[0].Backend = "synthetic-sqlite"
			},
		},
		{
			name: "synthetic metadata",
			mutate: func(envelope *Envelope) {
				envelope.Backends[0].Result = json.RawMessage(`{"synthetic":true,"executed":true}`)
			},
		},
		{
			name: "acceptance ineligible",
			mutate: func(envelope *Envelope) {
				envelope.Result = json.RawMessage(`{"acceptance_eligible":false,"executed":true}`)
			},
		},
		{
			name: "not measured",
			mutate: func(envelope *Envelope) {
				envelope.Result = json.RawMessage(`{"performance_status":"not_measured","executed":true}`)
			},
		},
		{
			name: "not evaluated",
			mutate: func(envelope *Envelope) {
				envelope.Result = json.RawMessage(`{"acceptance_status":"not_evaluated","executed":true}`)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			envelope := New(KindE2E, "ordinary_suite", StatusPassed)
			envelope.Result = json.RawMessage(`{"executed":true}`)
			envelope.Backends = []BackendResult{{
				Backend: "sqlite",
				Status:  StatusPassed,
				Result:  json.RawMessage(`{"real_backend":true,"executed":true}`),
			}}
			test.mutate(&envelope)
			if err := envelope.Validate(); err == nil {
				t.Fatal("passed envelope with synthetic or non-pass evidence was accepted")
			}
		})
	}
}

func TestConformanceRequiresMeaningfulEvidenceOnEachLeg(t *testing.T) {
	for _, fixture := range meaninglessResultFixtures() {
		for leg := 0; leg < 2; leg++ {
			t.Run(fmt.Sprintf("%s/leg %d", fixture.name, leg), func(t *testing.T) {
				envelope := New(KindConformance, "harness_smoke", StatusPassed)
				envelope.Result = json.RawMessage(`{"source":"conformance.SuiteManifest"}`)
				envelope.Backends = validDualLegs()
				envelope.Backends[leg].Result = fixture.raw
				if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "meaningful leg result evidence") {
					t.Fatalf("validation error = %v, want meaningful leg rejection", err)
				}
			})
		}
	}
}

func TestPhaseGateRequiresTopLevelAndMeaningfulEvidenceOnEachLeg(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		if err := validPhaseGateEnvelope().Validate(); err != nil {
			t.Fatalf("valid phase-gate rejected: %v", err)
		}
	})
	t.Run("top-level result required", func(t *testing.T) {
		envelope := validPhaseGateEnvelope()
		envelope.Result = nil
		if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "phase-gate result evidence") {
			t.Fatalf("validation error = %v, want top-level phase-gate evidence rejection", err)
		}
	})
	t.Run("exact dual backends required", func(t *testing.T) {
		envelope := validPhaseGateEnvelope()
		envelope.Backends = envelope.Backends[:1]
		if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "exactly one sqlite and one postgres") {
			t.Fatalf("validation error = %v, want dual-backend rejection", err)
		}
	})
	for _, fixture := range meaninglessResultFixtures() {
		for leg := 0; leg < 2; leg++ {
			t.Run(fmt.Sprintf("%s/leg %d", fixture.name, leg), func(t *testing.T) {
				envelope := validPhaseGateEnvelope()
				envelope.Backends[leg].Result = fixture.raw
				if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "phase-gate leg result evidence") {
					t.Fatalf("validation error = %v, want phase-gate leg evidence rejection", err)
				}
			})
		}
	}
}

func TestRestoreDrillRequiresOneMatchingBackendAndRestoreEvidence(t *testing.T) {
	valid := []struct {
		name     string
		envelope Envelope
	}{
		{name: "sqlite backend evidence", envelope: validRestoreDrillEnvelope("sqlite")},
		{name: "postgres envelope evidence", envelope: validRestoreDrillEnvelope("postgres")},
	}
	valid[1].envelope.Result = json.RawMessage(`{"restore":"verified"}`)
	valid[1].envelope.Backends[0].Result = nil
	for _, test := range valid {
		t.Run(test.name, func(t *testing.T) {
			if err := test.envelope.Validate(); err != nil {
				t.Fatalf("valid single-backend restore drill rejected: %v", err)
			}
		})
	}

	t.Run("both backends rejected", func(t *testing.T) {
		envelope := validRestoreDrillEnvelope("sqlite")
		envelope.Backends = append(envelope.Backends, BackendResult{
			Backend: "postgres",
			Status:  StatusPassed,
			Result:  json.RawMessage(`{"restore":"verified"}`),
		})
		if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "exactly one sqlite backend") {
			t.Fatalf("validation error = %v, want single-backend rejection", err)
		}
	})
	t.Run("matching suite backend required", func(t *testing.T) {
		envelope := validRestoreDrillEnvelope("sqlite")
		envelope.Backends[0].Backend = "postgres"
		if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "exactly one sqlite backend") {
			t.Fatalf("validation error = %v, want matching-backend rejection", err)
		}
	})
	t.Run("suite must name sqlite or postgres", func(t *testing.T) {
		envelope := validRestoreDrillEnvelope("sqlite")
		envelope.Suite = "mysql"
		if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "must be sqlite or postgres") {
			t.Fatalf("validation error = %v, want suite rejection", err)
		}
	})
	for _, fixture := range meaninglessResultFixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			envelope := validRestoreDrillEnvelope("sqlite")
			envelope.Backends[0].Result = fixture.raw
			if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "restore evidence") {
				t.Fatalf("validation error = %v, want restore-evidence rejection", err)
			}
		})
	}
}

func TestTraceabilityRequiresManifestAndRejectsFakeLegs(t *testing.T) {
	t.Run("manifest without backends round trips", func(t *testing.T) {
		envelope := validTraceabilityEnvelope()
		data, err := Marshal(envelope)
		if err != nil {
			t.Fatalf("marshal traceability manifest: %v", err)
		}
		decoded, err := ValidateJSON(data)
		if err != nil {
			t.Fatalf("validate traceability manifest: %v", err)
		}
		if decoded.Kind != KindTraceabilityCheck || len(decoded.Backends) != 0 || !meaningfulPassResult(decoded.Result) {
			t.Fatalf("unexpected traceability round trip: %+v", decoded)
		}
	})
	t.Run("real leg cannot replace manifest", func(t *testing.T) {
		envelope := validTraceabilityEnvelope()
		envelope.Result = nil
		envelope.Backends = []BackendResult{{
			Backend: "sqlite",
			Status:  StatusPassed,
			Result:  json.RawMessage(`{"real_backend":true,"executed":true}`),
		}}
		if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "traceability/evidence-manifest result") {
			t.Fatalf("validation error = %v, want manifest rejection", err)
		}
	})
	for _, backend := range []string{"fake", "mock", "cli", "synthetic-sqlite"} {
		t.Run("fake leg "+backend, func(t *testing.T) {
			envelope := validTraceabilityEnvelope()
			envelope.Backends = []BackendResult{{
				Backend: backend,
				Status:  StatusPassed,
				Result:  json.RawMessage(`{"executed":true}`),
			}}
			if err := envelope.Validate(); err == nil {
				t.Fatal("traceability manifest with fake backend leg was accepted")
			}
		})
	}
}

func TestResultDeclaredReferenceUsesStrictReferencePolicy(t *testing.T) {
	t.Run("top-level declaration", func(t *testing.T) {
		envelope := validReferenceCopyEnvelope()
		envelope.Suite = "ordinary_copy"
		if err := envelope.Validate(); err != nil {
			t.Fatalf("valid result-declared reference rejected: %v", err)
		}
		envelope.Backends = envelope.Backends[:1]
		if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "exactly one sqlite and one postgres") {
			t.Fatalf("validation error = %v, want result-declared reference dual-backend rejection", err)
		}
	})
	t.Run("backend declaration cannot bypass policy", func(t *testing.T) {
		envelope := validReferenceCopyEnvelope()
		envelope.Suite = "ordinary_copy"
		envelope.Result = json.RawMessage(`{"acceptance_eligible":true,"performance_status":"measured","acceptance_status":"passed"}`)
		envelope.Backends[0].Result = json.RawMessage(`{"real_backend":true,"execution":"ran","reference_evidence":true}`)
		if err := envelope.Validate(); err != nil {
			t.Fatalf("valid backend-declared reference rejected: %v", err)
		}
		envelope.Backends = envelope.Backends[:1]
		if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "exactly one sqlite and one postgres") {
			t.Fatalf("validation error = %v, want backend-declared reference dual-backend rejection", err)
		}
	})
}

func TestReferenceLegsRequireMeaningfulResultsAndRealBackendMetadata(t *testing.T) {
	for _, fixture := range meaninglessResultFixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			envelope := validReferenceCopyEnvelope()
			envelope.Backends[0].Result = fixture.raw
			if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "meaningful reference leg result evidence") {
				t.Fatalf("validation error = %v, want reference leg evidence rejection", err)
			}
		})
	}
	t.Run("explicit real backend required", func(t *testing.T) {
		envelope := validReferenceCopyEnvelope()
		envelope.Backends[0].Result = json.RawMessage(`{"execution":"ran"}`)
		if err := envelope.Validate(); err == nil || !strings.Contains(err.Error(), "real_backend=true") {
			t.Fatalf("validation error = %v, want real_backend rejection", err)
		}
	})
}

func TestMeaningfulPassResultDistinctions(t *testing.T) {
	for _, fixture := range meaninglessResultFixtures() {
		t.Run("meaningless/"+fixture.name, func(t *testing.T) {
			if meaningfulPassResult(fixture.raw) {
				t.Fatal("empty result was considered meaningful")
			}
		})
	}
	for _, raw := range []string{`true`, `1`, `"ran"`, `{"ran":true}`, `[1]`} {
		t.Run("meaningful/"+raw, func(t *testing.T) {
			if !meaningfulPassResult(json.RawMessage(raw)) {
				t.Fatal("nonempty result was not considered meaningful")
			}
		})
	}
}

func validDualLegs() []BackendResult {
	return []BackendResult{
		{Backend: "sqlite", Status: StatusPassed, Result: json.RawMessage(`{"execution":"ran"}`)},
		{Backend: "postgres", Status: StatusPassed, Result: json.RawMessage(`{"execution":"ran"}`)},
	}
}

func validPhaseGateEnvelope() Envelope {
	envelope := New(KindPhaseGate, "0", StatusPassed)
	envelope.Result = json.RawMessage(`{"gate":"0","acceptance_status":"passed"}`)
	envelope.Backends = validDualLegs()
	return envelope
}

func validRestoreDrillEnvelope(suite string) Envelope {
	envelope := New(KindRestoreDrill, suite, StatusPassed)
	envelope.Backends = []BackendResult{{
		Backend: suite,
		Status:  StatusPassed,
		Result:  json.RawMessage(`{"restore":"verified"}`),
	}}
	return envelope
}

func validTraceabilityEnvelope() Envelope {
	envelope := New(KindTraceabilityCheck, "traceability-check", StatusPassed)
	envelope.Result = json.RawMessage(`{"schemaVersion":"i18n.verification-evidence.v1","manifest":"manifest.json","entries":1}`)
	return envelope
}
