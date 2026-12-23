package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/sempeters/i18n/conformance"
	"github.com/sempeters/i18n/internal/storage"
	"github.com/sempeters/i18n/scripts/build/summary"
)

// TestCLISuite is the executable helper invoked separately for each backend by
// run. It is skipped during ordinary unit tests; evaluateLeg rejects that skip
// if it ever occurs in a verification leg.
func TestCLISuite(t *testing.T) {
	helper := strings.TrimSpace(os.Getenv(helperEnv))
	if helper == "" {
		t.Skip("set I18N_CLISUITE_TEST_HELPER=1 only through the CLI workflow verification adapter")
	}
	if helper != "1" {
		t.Fatalf("%s = %q, want 1", helperEnv, helper)
	}
	suiteName := strings.TrimSpace(os.Getenv(conformance.EnvConformanceSuite))
	factory, ok := conformance.SuiteManifest[suiteName]
	if !ok || factory == nil {
		t.Fatalf("CLI suite %q is not present in conformance.SuiteManifest", suiteName)
	}
	suite := factory()
	if suite.Name != suiteName {
		t.Fatalf("manifest suite name = %q, want %q", suite.Name, suiteName)
	}

	backendName := strings.TrimSpace(os.Getenv(backendEnv))
	backend, err := storage.ParseBackend(backendName)
	if err != nil {
		t.Fatalf("parse %s: %v", backendEnv, err)
	}
	if backend.String() != backendName {
		t.Fatalf("backend = %q, want canonical name %q", backend.String(), backendName)
	}
	if selected := strings.TrimSpace(os.Getenv(conformance.EnvBackends)); selected != backendName {
		t.Fatalf("%s = %q, want only %q", conformance.EnvBackends, selected, backendName)
	}
	config := conformance.BackendConfig{Backend: backend}
	if backend == storage.BackendPostgreSQL {
		required, _, err := conformance.ResolveRequirePostgres(os.LookupEnv)
		if err != nil {
			t.Fatalf("resolve require flag: %v", err)
		}
		if !required {
			t.Fatalf("%s must be explicit for a PostgreSQL verification leg", conformance.EnvConformanceRequirePostgres)
		}
		config.Required = required
		resolution, err := conformance.ResolvePostgreSQLDSN(os.LookupEnv)
		if err != nil {
			t.Fatalf("resolve PostgreSQL DSN: %v", err)
		}
		config.DSN = resolution.Value
	}
	suite.RunWithBackends(t, []conformance.BackendConfig{config})
}

func TestResolveKind(t *testing.T) {
	t.Run("flag wins", func(t *testing.T) {
		t.Setenv(kindEnv, "security")
		kind, err := resolveKind("e2e")
		if err != nil || kind != summary.KindE2E {
			t.Fatalf("resolveKind = %q, %v; want e2e", kind, err)
		}
	})
	t.Run("env fallback", func(t *testing.T) {
		t.Setenv(kindEnv, "security")
		kind, err := resolveKind("")
		if err != nil || kind != summary.KindSecurity {
			t.Fatalf("resolveKind = %q, %v; want security", kind, err)
		}
	})
	t.Run("default e2e", func(t *testing.T) {
		os.Unsetenv(kindEnv)
		kind, err := resolveKind("")
		if err != nil || kind != summary.KindE2E {
			t.Fatalf("resolveKind = %q, %v; want e2e default", kind, err)
		}
	})
	t.Run("rejects conformance kind", func(t *testing.T) {
		if _, err := resolveKind("conformance"); err == nil {
			t.Fatal("resolveKind accepted the conformance kind; want rejection")
		}
	})
}

func TestEvaluateLegRejectsNoTest(t *testing.T) {
	outcome := legOutcome{events: []testEvent{{Action: "pass"}}, exitCode: 0}
	passed, code, _ := evaluateLeg(outcome, "sqlite")
	if passed || code != "cli_test_not_run" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want no-test rejection", passed, code)
	}
}

func TestEvaluateLegRejectsSkip(t *testing.T) {
	outcome := legOutcome{events: []testEvent{{Action: "skip", Test: testName + "/postgres"}}, exitCode: 0}
	passed, code, _ := evaluateLeg(outcome, "postgres")
	if passed || code != "cli_test_skipped" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want skip rejection", passed, code)
	}
}

func TestEvaluateLegRejectsFailure(t *testing.T) {
	outcome := legOutcome{
		events:   []testEvent{{Action: "fail", Test: testName + "/sqlite/native_identity"}},
		exitCode: 1,
	}
	passed, code, _ := evaluateLeg(outcome, "sqlite")
	if passed || code != "cli_test_failed" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want failure rejection", passed, code)
	}
}

func TestEvaluateLegAcceptsRootBackendAndCasePass(t *testing.T) {
	outcome := legOutcome{
		events: []testEvent{
			{Action: "pass", Test: testName},
			{Action: "pass", Test: testName + "/sqlite"},
			{Action: "pass", Test: testName + "/sqlite/native_identity[CLT-005,CLT-002]"},
		},
		exitCode: 0,
	}
	passed, code, message := evaluateLeg(outcome, "sqlite")
	if !passed || code != "" || message != "" {
		t.Fatalf("evaluateLeg() = passed %t, code %q, message %q; want pass", passed, code, message)
	}
}

// caseEvidenceTeethSuite returns a minimal valid two-case suite for the
// command-level case-evidence teeth tests (round-3 Tests minor 1).
func caseEvidenceTeethSuite(t *testing.T) conformance.Suite {
	t.Helper()
	noop := func(*testing.T, *conformance.Context) {}
	suite := conformance.Suite{
		Name: "teeth-suite",
		Cases: []conformance.Case{
			{Name: "alpha", Run: noop},
			{Name: "beta", Requirements: []string{"REQ-1"}, Run: noop},
		},
	}
	if err := suite.Validate(); err != nil {
		t.Fatalf("teeth suite must be valid: %v", err)
	}
	return suite
}

func rawCaseEvent(t *testing.T, action, test string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"Action": action, "Test": test})
	if err != nil {
		t.Fatalf("marshal raw event: %v", err)
	}
	return raw
}

// passingProcessOutcome returns a legOutcome whose process-level events satisfy
// evaluateLeg (root, backend, and case pass; exit 0), with rawEvents built
// separately so a test can make the process leg pass while the case evidence is
// incomplete — the exact gap evaluateLegWithCaseEvidence exists to close.
func passingProcessOutcome(t *testing.T, backend string, suite conformance.Suite) legOutcome {
	t.Helper()
	events := []testEvent{
		{Action: "pass", Test: testName},
		{Action: "pass", Test: testName + "/" + backend},
	}
	rawEvents := []json.RawMessage{
		rawCaseEvent(t, "pass", testName),
		rawCaseEvent(t, "pass", testName+"/"+backend),
	}
	for _, name := range suite.ExpectedCaseNames() {
		test := testName + "/" + backend + "/" + name
		events = append(events, testEvent{Action: "pass", Test: test})
		rawEvents = append(rawEvents, rawCaseEvent(t, "run", test), rawCaseEvent(t, "pass", test))
	}
	return legOutcome{events: events, rawEvents: rawEvents, exitCode: 0}
}

// Round-3 Tests minor 1 (command-level teeth): a leg whose process evaluation
// passes but whose case evidence is incomplete MUST be rejected. Deleting the
// conformance.ValidateRawCaseEvents call from evaluateLegWithCaseEvidence
// flips this test red, proving the wiring is load-bearing.
func TestEvaluateLegWithCaseEvidenceRejectsIncompleteCaseEvidence(t *testing.T) {
	suite := caseEvidenceTeethSuite(t)
	outcome := passingProcessOutcome(t, "sqlite", suite)

	if passed, _, _ := evaluateLeg(outcome, "sqlite"); !passed {
		t.Fatalf("process leg must pass on its own for this test to be meaningful")
	}

	// Drop beta's pass event from the raw stream, leaving a run with no pass.
	betaPass := testName + "/sqlite/beta[REQ-1]"
	filtered := outcome.rawEvents[:0]
	for _, raw := range outcome.rawEvents {
		var event testEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatalf("decode raw event: %v", err)
		}
		if event.Test == betaPass && event.Action == "pass" {
			continue
		}
		filtered = append(filtered, raw)
	}
	outcome.rawEvents = filtered

	passed, code, message := evaluateLegWithCaseEvidence(outcome, "sqlite", suite)
	if passed {
		t.Fatalf("evaluateLegWithCaseEvidence accepted incomplete case evidence; want rejection")
	}
	if code != "case_evidence_incomplete" {
		t.Fatalf("code = %q, want case_evidence_incomplete (message %q)", code, message)
	}
	if !strings.Contains(message, "case evidence incomplete") {
		t.Fatalf("message %q does not describe the case-evidence gap", message)
	}
}

func TestEvaluateLegWithCaseEvidenceAcceptsCompleteCaseEvidence(t *testing.T) {
	suite := caseEvidenceTeethSuite(t)
	outcome := passingProcessOutcome(t, "sqlite", suite)
	passed, code, message := evaluateLegWithCaseEvidence(outcome, "sqlite", suite)
	if !passed || code != "" || message != "" {
		t.Fatalf("evaluateLegWithCaseEvidence() = passed %t, code %q, message %q; want pass", passed, code, message)
	}
}

func TestPassedCasesListsCasePasses(t *testing.T) {
	events := []testEvent{
		{Action: "pass", Test: testName},
		{Action: "pass", Test: testName + "/sqlite"},
		{Action: "pass", Test: testName + "/sqlite/write_idempotency[API-008]"},
		{Action: "pass", Test: testName + "/sqlite/expiry_410[API-008]"},
		{Action: "pass", Test: testName + "/postgres/expiry_410[API-008]"},
		{Action: "run", Test: testName + "/sqlite/native_identity[CLT-005]"},
	}
	cases := passedCases(events, "sqlite")
	if len(cases) != 2 || cases[0] != "expiry_410[API-008]" || cases[1] != "write_idempotency[API-008]" {
		t.Fatalf("passedCases = %v, want the two sorted sqlite case passes", cases)
	}
}

func TestHelperEnvironmentIsolatesBackendDSNs(t *testing.T) {
	t.Setenv(conformance.EnvConformancePostgresDSN, "canonical-secret")
	t.Setenv(conformance.EnvPostgresDSN, "alias-secret")

	sqliteEntries := helperEnvironment("cli_translation_slice", "sqlite", "canonical-secret")
	joined := strings.Join(sqliteEntries, "\n")
	if strings.Contains(joined, "canonical-secret") || strings.Contains(joined, "alias-secret") {
		t.Fatal("SQLite leg environment contains a PostgreSQL DSN")
	}
	postgresEntries := helperEnvironment("cli_translation_slice", "postgres", "canonical-secret")
	joined = strings.Join(postgresEntries, "\n")
	if strings.Count(joined, "canonical-secret") != 1 {
		t.Fatal("PostgreSQL leg must receive the DSN exactly once under the canonical name")
	}
	if strings.Contains(joined, "alias-secret") {
		t.Fatal("PostgreSQL leg inherited a deprecated alias value")
	}
}
