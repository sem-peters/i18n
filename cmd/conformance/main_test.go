package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/sempeters/i18n/conformance"
	"github.com/sempeters/i18n/internal/storage"
)

// TestConformanceSuite is the executable helper invoked separately for each
// backend by run. It is skipped during ordinary unit tests; evaluateLeg rejects
// that skip if it ever occurs in a verification leg.
func TestConformanceSuite(t *testing.T) {
	helper := strings.TrimSpace(os.Getenv(helperEnv))
	if helper == "" {
		t.Skip("set I18N_CONFORMANCE_TEST_HELPER=1 only through the conformance verification adapter")
	}
	if helper != "1" {
		t.Fatalf("%s = %q, want 1", helperEnv, helper)
	}
	suiteName := strings.TrimSpace(os.Getenv(conformance.EnvConformanceSuite))
	factory, ok := conformance.SuiteManifest[suiteName]
	if !ok || factory == nil {
		t.Fatalf("conformance suite %q is not present in conformance.SuiteManifest", suiteName)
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

func TestEvaluateLegRejectsNoTest(t *testing.T) {
	outcome := legOutcome{events: []testEvent{{Action: "pass"}}, exitCode: 0}
	passed, code, _ := evaluateLeg(outcome, "sqlite")
	if passed || code != "conformance_test_not_run" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want no-test rejection", passed, code)
	}
}

func TestEvaluateLegRejectsSkip(t *testing.T) {
	outcome := legOutcome{events: []testEvent{{Action: "skip", Test: testName + "/postgres"}}, exitCode: 0}
	passed, code, _ := evaluateLeg(outcome, "postgres")
	if passed || code != "conformance_test_skipped" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want skip rejection", passed, code)
	}
}

func TestEvaluateLegRejectsFailure(t *testing.T) {
	outcome := legOutcome{
		events:   []testEvent{{Action: "fail", Test: testName + "/sqlite/migration_and_crud"}},
		exitCode: 1,
	}
	passed, code, _ := evaluateLeg(outcome, "sqlite")
	if passed || code != "conformance_test_failed" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want failure rejection", passed, code)
	}
}

func TestEvaluateLegRejectsConsoleWriteFailure(t *testing.T) {
	outcome := legOutcome{consoleErr: errors.New("injected write failure"), exitCode: 0}
	passed, code, _ := evaluateLeg(outcome, "sqlite")
	if passed || code != "console_write_failed" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want console-write rejection", passed, code)
	}
}

func TestEvaluateLegAcceptsRootBackendAndCasePass(t *testing.T) {
	outcome := legOutcome{
		events: []testEvent{
			{Action: "pass", Test: testName},
			{Action: "pass", Test: testName + "/sqlite"},
			{Action: "pass", Test: testName + "/sqlite/migration_and_crud[ARC-002,ARC-003]"},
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
// evaluateLeg (root, backend, and case pass; exit 0). The rawEvents are built
// separately so a test can make the process leg pass while the case evidence is
// incomplete — the exact gap evaluateLegWithCaseEvidence exists to close.
func passingProcessOutcome(t *testing.T, backend string, suite conformance.Suite) legOutcome {
	t.Helper()
	events := []testEvent{
		{Action: "pass", Test: testName},
		{Action: "pass", Test: testName + "/" + backend},
	}
	var rawEvents []json.RawMessage
	rawEvents = append(rawEvents,
		rawCaseEvent(t, "pass", testName),
		rawCaseEvent(t, "pass", testName+"/"+backend))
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

	// Sanity: the process leg on its own passes.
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

// TestEvaluateLegWithCaseEvidenceAcceptsNestedSubtestEvidence is the
// command-level regression test for nested t.Run subtests inside a case: the
// raw stream carries subtest events (e.g. .../alpha/present_value) between
// the case-level run and pass, and the combined evaluation must accept them.
func TestEvaluateLegWithCaseEvidenceAcceptsNestedSubtestEvidence(t *testing.T) {
	suite := caseEvidenceTeethSuite(t)
	outcome := passingProcessOutcome(t, "sqlite", suite)
	alpha := testName + "/sqlite/alpha"
	// Interleave nested subtest events into the raw stream the way go test
	// emits them: after the case-level run, before the case-level pass.
	var rawEvents []json.RawMessage
	for _, raw := range outcome.rawEvents {
		rawEvents = append(rawEvents, raw)
		var event testEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatalf("decode raw event: %v", err)
		}
		if event.Test == alpha && event.Action == "run" {
			rawEvents = append(rawEvents,
				rawCaseEvent(t, "run", alpha+"/present_value"),
				rawCaseEvent(t, "pass", alpha+"/present_value"),
				rawCaseEvent(t, "run", alpha+"/missing_key"),
				rawCaseEvent(t, "pass", alpha+"/missing_key"))
		}
	}
	outcome.rawEvents = rawEvents
	passed, code, message := evaluateLegWithCaseEvidence(outcome, "sqlite", suite)
	if !passed || code != "" || message != "" {
		t.Fatalf("evaluateLegWithCaseEvidence() = passed %t, code %q, message %q; want pass", passed, code, message)
	}
}

// TestEvaluateLegWithCaseEvidenceNestedPassDoesNotRescueMissingCasePass pins
// that nested subtest tolerance does not weaken the adapter: a nested pass
// under a case whose own case-level pass is absent still fails the leg with
// case_evidence_incomplete.
func TestEvaluateLegWithCaseEvidenceNestedPassDoesNotRescueMissingCasePass(t *testing.T) {
	suite := caseEvidenceTeethSuite(t)
	outcome := passingProcessOutcome(t, "sqlite", suite)
	alpha := testName + "/sqlite/alpha"
	var rawEvents []json.RawMessage
	for _, raw := range outcome.rawEvents {
		var event testEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatalf("decode raw event: %v", err)
		}
		if event.Test == alpha && event.Action == "pass" {
			// Replace the case-level pass with nested subtest passes only.
			rawEvents = append(rawEvents,
				rawCaseEvent(t, "run", alpha+"/present_value"),
				rawCaseEvent(t, "pass", alpha+"/present_value"))
			continue
		}
		rawEvents = append(rawEvents, raw)
	}
	outcome.rawEvents = rawEvents
	passed, code, _ := evaluateLegWithCaseEvidence(outcome, "sqlite", suite)
	if passed {
		t.Fatalf("evaluateLegWithCaseEvidence accepted a missing case pass masked by nested subtest passes")
	}
	if code != "case_evidence_incomplete" {
		t.Fatalf("code = %q, want case_evidence_incomplete", code)
	}
}

func TestEvaluateLegWithCaseEvidencePropagatesProcessFailure(t *testing.T) {
	suite := caseEvidenceTeethSuite(t)
	outcome := passingProcessOutcome(t, "sqlite", suite)
	outcome.exitCode = 1 // process-level failure
	passed, code, _ := evaluateLegWithCaseEvidence(outcome, "sqlite", suite)
	if passed {
		t.Fatalf("evaluateLegWithCaseEvidence accepted a failed process leg")
	}
	if code == "case_evidence_incomplete" {
		t.Fatalf("process failure must surface its own code, not case_evidence_incomplete")
	}
}

func TestParseTestEventsRedactsPostgresDSN(t *testing.T) {
	const dsn = "postgresql://user:secret@db.example:5432/i18n?sslmode=disable"
	input, err := json.Marshal(map[string]any{
		"Action": "output",
		"Test":   testName + "/postgres",
		"Output": "connection failed for " + dsn + "\n",
		"Detail": map[string]any{"dsn": dsn},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawEvents, events, err := parseTestEvents(input, dsn)
	if err != nil {
		t.Fatalf("parseTestEvents: %v", err)
	}
	if len(rawEvents) != 1 || len(events) != 1 {
		t.Fatalf("got %d raw events and %d events, want one each", len(rawEvents), len(events))
	}
	if bytes.Contains(rawEvents[0], []byte(dsn)) || strings.Contains(events[0].Output, dsn) {
		t.Fatalf("DSN leaked into parsed events: raw=%s event=%+v", rawEvents[0], events[0])
	}
	if !bytes.Contains(rawEvents[0], []byte("[REDACTED_POSTGRES_DSN]")) || !strings.Contains(events[0].Output, "[REDACTED_POSTGRES_DSN]") {
		t.Fatalf("redaction marker missing: raw=%s event=%+v", rawEvents[0], events[0])
	}
}

func TestHelperEnvironmentIsolatesBackendDSNs(t *testing.T) {
	t.Setenv(conformance.EnvConformancePostgresDSN, "canonical-secret")
	t.Setenv(conformance.EnvPostgresDSN, "alias-secret")
	t.Setenv(conformance.EnvPostgresURL, "url-secret")
	t.Setenv(conformance.EnvLegacyPostgres, "legacy-secret")
	t.Setenv(conformance.EnvRequirePostgres, "true")

	sqliteEntries := helperEnvironment("harness_smoke", "sqlite", "canonical-secret")
	sqlite := environmentMap(sqliteEntries)
	if value := sqlite[conformance.EnvConformancePostgresDSN]; value != "" {
		t.Fatalf("SQLite received PostgreSQL DSN %q", value)
	}
	for _, key := range []string{conformance.EnvPostgresDSN, conformance.EnvPostgresURL, conformance.EnvLegacyPostgres, conformance.EnvRequirePostgres} {
		if _, present := sqlite[key]; present {
			t.Fatalf("SQLite inherited deprecated alias %s", key)
		}
	}
	joined := strings.Join(sqliteEntries, "\n")
	for _, secret := range []string{"canonical-secret", "alias-secret", "url-secret", "legacy-secret"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("SQLite environment contains %q", secret)
		}
	}

	postgres := environmentMap(helperEnvironment("harness_smoke", "postgres", "canonical-secret"))
	if postgres[conformance.EnvConformancePostgresDSN] != "canonical-secret" {
		t.Fatalf("PostgreSQL DSN was not propagated exactly once under the canonical name")
	}
	if postgres[conformance.EnvConformanceRequirePostgres] != "true" {
		t.Fatalf("PostgreSQL leg is not required: %+v", postgres)
	}
	for _, key := range []string{conformance.EnvPostgresDSN, conformance.EnvPostgresURL, conformance.EnvLegacyPostgres, conformance.EnvRequirePostgres} {
		if _, present := postgres[key]; present {
			t.Fatalf("PostgreSQL inherited ambiguous fallback %s", key)
		}
	}
}

func environmentMap(entries []string) map[string]string {
	result := make(map[string]string, len(entries))
	for _, entry := range entries {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			result[key] = value
		}
	}
	return result
}

func TestHelperEnvironmentStripsHarnessSelectors(t *testing.T) {
	t.Setenv(conformance.EnvConformanceSuite, "parent-suite-7f3d")
	t.Setenv(conformance.EnvSuiteSelector, "parent-alias-suite-9c2e")
	t.Setenv(conformance.EnvConformanceSummaryFile, "/nonexistent-parent-summary-7f3d.json")
	t.Setenv(conformance.EnvSummaryFile, "/nonexistent-alias-summary-9c2e.json")
	t.Setenv(conformance.EnvConformanceGoBinary, "/nonexistent-parent-go-7f3d")
	t.Setenv(conformance.EnvGo, "/nonexistent-alias-go-9c2e")

	entries := helperEnvironment("config", "sqlite", "")
	leg := environmentMap(entries)
	if leg[conformance.EnvConformanceSuite] != "config" {
		t.Fatalf("leg suite = %q, want the leg's own suite name under the canonical variable", leg[conformance.EnvConformanceSuite])
	}
	for _, key := range []string{
		conformance.EnvSuiteSelector,
		conformance.EnvConformanceSummaryFile, conformance.EnvSummaryFile,
		conformance.EnvConformanceGoBinary, conformance.EnvGo,
	} {
		if _, present := leg[key]; present {
			t.Fatalf("leg inherited harness variable %s", key)
		}
	}
	joined := strings.Join(entries, "\n")
	for _, leaked := range []string{
		"parent-suite-7f3d", "parent-alias-suite-9c2e",
		"/nonexistent-parent-summary-7f3d.json", "/nonexistent-alias-summary-9c2e.json",
		"/nonexistent-parent-go-7f3d", "/nonexistent-alias-go-9c2e",
	} {
		if strings.Contains(joined, leaked) {
			t.Fatalf("leg environment contains parent value %q", leaked)
		}
	}
}

// isolateHarnessEnv pins every suite/summary/go variable to a controlled value
// (empty means unset for the resolvers) so run() tests are hermetic.
func isolateHarnessEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		conformance.EnvConformanceSuite, conformance.EnvSuiteSelector,
		conformance.EnvConformanceSummaryFile, conformance.EnvSummaryFile,
		conformance.EnvConformanceGoBinary, conformance.EnvGo,
	} {
		t.Setenv(name, "")
	}
}

func decodeSimpleError(t *testing.T, data []byte) (string, string) {
	t.Helper()
	var envelope struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatalf("decode envelope: %v; raw=%s", err, data)
	}
	if envelope.Error == nil {
		t.Fatalf("envelope has no error: %s", data)
	}
	return envelope.Error.Code, envelope.Error.Message
}

func TestRunRejectsConflictingSuiteSelector(t *testing.T) {
	isolateHarnessEnv(t)
	t.Setenv(conformance.EnvConformanceSuite, "alpha-suite-7f3d")
	t.Setenv(conformance.EnvSuiteSelector, "beta-suite-9c2e")
	var stdout, stderr bytes.Buffer
	if exitCode := run(context.Background(), nil, &stdout, &stderr); exitCode != 1 {
		t.Fatalf("exit code = %d, want 1; stdout=%s stderr=%s", exitCode, stdout.String(), stderr.String())
	}
	code, message := decodeSimpleError(t, stdout.Bytes())
	if code != "environment_alias_conflict" {
		t.Fatalf("error code = %q, want environment_alias_conflict", code)
	}
	for _, sentinel := range []string{"alpha-suite-7f3d", "beta-suite-9c2e"} {
		if strings.Contains(message, sentinel) {
			t.Fatalf("error message echoes value %q: %s", sentinel, message)
		}
	}
}

func TestRunRejectsConflictingSummaryFile(t *testing.T) {
	isolateHarnessEnv(t)
	t.Setenv(conformance.EnvConformanceSummaryFile, "/tmp/alpha-7f3d.json")
	t.Setenv(conformance.EnvSummaryFile, "/tmp/beta-9c2e.json")
	var stdout, stderr bytes.Buffer
	if exitCode := run(context.Background(), nil, &stdout, &stderr); exitCode != 1 {
		t.Fatalf("exit code = %d, want 1; stdout=%s stderr=%s", exitCode, stdout.String(), stderr.String())
	}
	code, message := decodeSimpleError(t, stdout.Bytes())
	if code != "environment_alias_conflict" {
		t.Fatalf("error code = %q, want environment_alias_conflict", code)
	}
	for _, sentinel := range []string{"alpha-7f3d", "beta-9c2e"} {
		if strings.Contains(message, sentinel) {
			t.Fatalf("error message echoes value %q: %s", sentinel, message)
		}
	}
}

func TestRunRejectsConflictingGoBinary(t *testing.T) {
	isolateHarnessEnv(t)
	t.Setenv(conformance.EnvConformanceGoBinary, "/nonexistent-alpha-go-7f3d")
	t.Setenv(conformance.EnvGo, "/nonexistent-beta-go-9c2e")
	var stdout, stderr bytes.Buffer
	if exitCode := run(context.Background(), nil, &stdout, &stderr); exitCode != 1 {
		t.Fatalf("exit code = %d, want 1; stdout=%s stderr=%s", exitCode, stdout.String(), stderr.String())
	}
	code, _ := decodeSimpleError(t, stdout.Bytes())
	if code != "environment_alias_conflict" {
		t.Fatalf("error code = %q, want environment_alias_conflict", code)
	}
}

func TestRunWarnsOnIdenticalSuiteAlias(t *testing.T) {
	isolateHarnessEnv(t)
	t.Setenv(conformance.EnvConformanceSuite, "config")
	t.Setenv(conformance.EnvSuiteSelector, "config")
	var stdout, stderr bytes.Buffer
	// No summary path is configured, so the run stops at usage validation
	// after emitting the deprecation warning; the warning must still appear.
	if exitCode := run(context.Background(), nil, &stdout, &stderr); exitCode != 2 {
		t.Fatalf("exit code = %d, want 2 (usage); stdout=%s stderr=%s", exitCode, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "deprecated_environment_alias") ||
		!strings.Contains(stderr.String(), conformance.EnvSuiteSelector) ||
		!strings.Contains(stderr.String(), conformance.EnvConformanceSuite) {
		t.Fatalf("stderr missing deprecation warning: %s", stderr.String())
	}
	code, _ := decodeSimpleError(t, stdout.Bytes())
	if code != "invalid_invocation" {
		t.Fatalf("error code = %q, want invalid_invocation", code)
	}
}

func TestRunCanonicalSuiteOnlyProducesNoWarning(t *testing.T) {
	isolateHarnessEnv(t)
	t.Setenv(conformance.EnvConformanceSuite, "config")
	var stdout, stderr bytes.Buffer
	if exitCode := run(context.Background(), nil, &stdout, &stderr); exitCode != 2 {
		t.Fatalf("exit code = %d, want 2 (usage); stdout=%s stderr=%s", exitCode, stdout.String(), stderr.String())
	}
	if strings.Contains(stderr.String(), "deprecated_environment_alias") {
		t.Fatalf("canonical-only resolution produced a warning: %s", stderr.String())
	}
}
