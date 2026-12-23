package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sempeters/i18n/conformance"
	"github.com/sempeters/i18n/internal/storage"
	"github.com/sempeters/i18n/scripts/build/summary"
)

// TestSPASuite is the executable helper invoked separately for each backend by
// run. It is skipped during ordinary unit tests; evaluateLeg rejects that skip
// if it ever occurs in a verification leg.
func TestSPASuite(t *testing.T) {
	helper := strings.TrimSpace(os.Getenv(helperEnv))
	if helper == "" {
		t.Skip("set I18N_SPASUITE_TEST_HELPER=1 only through the SPA workflow verification adapter")
	}
	if helper != "1" {
		t.Fatalf("%s = %q, want 1", helperEnv, helper)
	}
	suiteName := strings.TrimSpace(os.Getenv(conformance.EnvConformanceSuite))
	factory, ok := conformance.SuiteManifest[suiteName]
	if !ok || factory == nil {
		t.Fatalf("SPA suite %q is not present in conformance.SuiteManifest", suiteName)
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
	if passed || code != "spa_test_not_run" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want no-test rejection", passed, code)
	}
}

func TestEvaluateLegRejectsSkip(t *testing.T) {
	outcome := legOutcome{events: []testEvent{{Action: "skip", Test: testName + "/postgres"}}, exitCode: 0}
	passed, code, _ := evaluateLeg(outcome, "postgres")
	if passed || code != "spa_test_skipped" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want skip rejection", passed, code)
	}
}

func TestEvaluateLegRejectsFailure(t *testing.T) {
	outcome := legOutcome{
		events:   []testEvent{{Action: "fail", Test: testName + "/sqlite/inline_edit"}},
		exitCode: 1,
	}
	passed, code, _ := evaluateLeg(outcome, "sqlite")
	if passed || code != "spa_test_failed" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want failure rejection", passed, code)
	}
}

func TestEvaluateLegAcceptsRootBackendAndCasePass(t *testing.T) {
	outcome := legOutcome{
		events: []testEvent{
			{Action: "pass", Test: testName},
			{Action: "pass", Test: testName + "/sqlite"},
			{Action: "pass", Test: testName + "/sqlite/inline_edit[CLT-003,CLT-006,API-008]"},
		},
		exitCode: 0,
	}
	passed, code, message := evaluateLeg(outcome, "sqlite")
	if !passed || code != "" || message != "" {
		t.Fatalf("evaluateLeg() = passed %t, code %q, message %q; want pass", passed, code, message)
	}
}

// caseEvidenceTeethSuite returns a minimal valid two-case suite for the
// command-level case-evidence teeth tests.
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

// Command-level teeth: a leg whose process evaluation passes but whose case
// evidence is incomplete MUST be rejected. Deleting the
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
		{Action: "pass", Test: testName + "/sqlite/inline_edit[API-008]"},
		{Action: "pass", Test: testName + "/sqlite/translation_table[CLT-003]"},
		{Action: "pass", Test: testName + "/postgres/translation_table[CLT-003]"},
		{Action: "run", Test: testName + "/sqlite/inline_edit[API-008]"},
	}
	cases := passedCases(events, "sqlite")
	if len(cases) != 2 || cases[0] != "inline_edit[API-008]" || cases[1] != "translation_table[CLT-003]" {
		t.Fatalf("passedCases = %v, want the two sorted sqlite case passes", cases)
	}
}

func TestHelperEnvironmentIsolatesBackendDSNs(t *testing.T) {
	t.Setenv(conformance.EnvConformancePostgresDSN, "canonical-secret")
	t.Setenv(conformance.EnvPostgresDSN, "alias-secret")

	sqliteEntries := helperEnvironment("spa_translation_slice", "sqlite", "canonical-secret")
	joined := strings.Join(sqliteEntries, "\n")
	if strings.Contains(joined, "canonical-secret") || strings.Contains(joined, "alias-secret") {
		t.Fatal("SQLite leg environment contains a PostgreSQL DSN")
	}
	postgresEntries := helperEnvironment("spa_translation_slice", "postgres", "canonical-secret")
	joined = strings.Join(postgresEntries, "\n")
	if strings.Count(joined, "canonical-secret") != 1 {
		t.Fatal("PostgreSQL leg must receive the DSN exactly once under the canonical name")
	}
	if strings.Contains(joined, "alias-secret") {
		t.Fatal("PostgreSQL leg inherited a deprecated alias value")
	}
}

func TestParseTestEventsDecodesStream(t *testing.T) {
	data := []byte("" +
		"{\"Action\":\"run\",\"Test\":\"TestSPASuite\"}\n" +
		"{\"Action\":\"pass\",\"Test\":\"TestSPASuite/sqlite\"}\n")
	rawEvents, events, err := parseTestEvents(data)
	if err != nil {
		t.Fatalf("parseTestEvents: %v", err)
	}
	if len(rawEvents) != 2 || len(events) != 2 {
		t.Fatalf("parseTestEvents returned %d raw / %d typed events, want 2/2", len(rawEvents), len(events))
	}
	if events[1].Action != "pass" || events[1].Test != "TestSPASuite/sqlite" {
		t.Fatalf("events[1] = %+v, want the sqlite pass event", events[1])
	}
}

func TestParseTestEventsRejectsMalformedJSON(t *testing.T) {
	if _, _, err := parseTestEvents([]byte("{not json}\n")); err == nil {
		t.Fatal("parseTestEvents accepted malformed JSON; want an error")
	}
}

func TestSuiteRequirementsUnionsAndSorts(t *testing.T) {
	suite := conformance.Suite{
		Name: "spa_write_idempotency",
		Cases: []conformance.Case{
			{Name: "a", Requirements: []string{"CLT-003", "API-008"}},
			{Name: "b", Requirements: []string{"AUTH-001", "API-008"}},
		},
	}
	requirements := suiteRequirements(suite)
	want := []string{"API-008", "AUTH-001", "CLT-003"}
	if len(requirements) != len(want) {
		t.Fatalf("suiteRequirements = %v, want %v", requirements, want)
	}
	for index := range want {
		if requirements[index] != want[index] {
			t.Fatalf("suiteRequirements = %v, want %v", requirements, want)
		}
	}
}

func TestRedactReplacesTheDSN(t *testing.T) {
	const dsn = "postgres://i18n@127.0.0.1:5433/i18n?sslmode=disable"
	if got := redact("failed with "+dsn, dsn); got != "failed with [REDACTED_POSTGRES_DSN]" {
		t.Fatalf("redact = %q, want the DSN replaced", got)
	}
	if got := redact("no dsn here", ""); got != "no dsn here" {
		t.Fatalf("redact with an empty DSN = %q, want the input unchanged", got)
	}
}

func TestMarshalResultFallsBackOnUnmarshalableValues(t *testing.T) {
	if got := marshalResult(map[string]string{"execution": "passed"}); !strings.Contains(string(got), "passed") {
		t.Fatalf("marshalResult = %s, want the marshaled value", got)
	}
	fallback := marshalResult(make(chan int))
	if !strings.Contains(string(fallback), "not_run") {
		t.Fatalf("marshalResult fallback = %s, want the not_run reason", fallback)
	}
}

func TestConfigErrorCodeMapsConfigErrors(t *testing.T) {
	configErr := &conformance.ConfigError{Code: "environment_alias_conflict", Message: "conflict"}
	if got := configErrorCode(configErr); got != "environment_alias_conflict" {
		t.Fatalf("configErrorCode = %q, want the config error code", got)
	}
	if got := configErrorCode(errors.New("plain")); got != "invalid_harness_configuration" {
		t.Fatalf("configErrorCode = %q, want invalid_harness_configuration", got)
	}
}

func TestEmitSimpleWritesTheEnvelope(t *testing.T) {
	var stdout, stderr bytes.Buffer
	exitCode := emitSimple(&stdout, &stderr, summary.KindE2E, "", "spa_translation_slice",
		summary.StatusFailed, "spa_test_failed", "leg failed", 1)
	if exitCode != 1 {
		t.Fatalf("emitSimple exit code = %d, want 1", exitCode)
	}
	envelope, err := summary.ValidateJSON(stdout.Bytes())
	if err != nil {
		t.Fatalf("emitSimple wrote an invalid envelope: %v", err)
	}
	if envelope.Suite != "spa_translation_slice" || envelope.Status != summary.StatusFailed {
		t.Fatalf("envelope = %+v, want the fail status for spa_translation_slice", envelope)
	}
	if envelope.Error == nil || envelope.Error.Code != "spa_test_failed" {
		t.Fatalf("envelope error = %+v, want code spa_test_failed", envelope.Error)
	}
}

func TestEmitSimpleDefaultsBlankSuiteName(t *testing.T) {
	var stdout, stderr bytes.Buffer
	emitSimple(&stdout, &stderr, summary.KindE2E, "", "   ",
		summary.StatusFailed, "code", "message", 2)
	envelope, err := summary.ValidateJSON(stdout.Bytes())
	if err != nil {
		t.Fatalf("emitSimple wrote an invalid envelope: %v", err)
	}
	if envelope.Suite != "unknown" {
		t.Fatalf("envelope suite = %q, want unknown for a blank name", envelope.Suite)
	}
}

func TestEmitSimpleWritesTheSummaryFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "summary.json")
	var stdout, stderr bytes.Buffer
	// emitSimple is the error-path emitter: it always attaches the failure,
	// which a passed envelope forbids (validateOutcome).
	exitCode := emitSimple(&stdout, &stderr, summary.KindE2E, path, "spa_write_idempotency",
		summary.StatusFailed, "spa_test_failed", "leg failed", 1)
	if exitCode != 1 {
		t.Fatalf("emitSimple exit code = %d, want 1", exitCode)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("summary file not written: %v", err)
	}
	envelope, err := summary.ValidateJSON(data)
	if err != nil {
		t.Fatalf("summary file is not a valid envelope: %v", err)
	}
	if envelope.Status != summary.StatusFailed || envelope.Error == nil || envelope.Error.Code != "spa_test_failed" {
		t.Fatalf("envelope = %+v, want the failed status with code spa_test_failed", envelope)
	}
}

func TestRepositoryRootFindsGoMod(t *testing.T) {
	root, err := repositoryRoot()
	if err != nil {
		t.Fatalf("repositoryRoot: %v", err)
	}
	if info, statErr := os.Stat(filepath.Join(root, "go.mod")); statErr != nil || info.IsDir() {
		t.Fatalf("repositoryRoot = %q, want a directory containing go.mod", root)
	}
}
