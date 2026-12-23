package main

import (
	"os"
	"strings"
	"testing"

	"github.com/sempeters/i18n/conformance"
	"github.com/sempeters/i18n/internal/storage"
)

// TestSecuritySuite is the executable helper invoked separately for each
// backend by run. It is skipped during ordinary unit tests; evaluateLeg
// rejects that skip if it ever occurs in a verification leg.
func TestSecuritySuite(t *testing.T) {
	helper := strings.TrimSpace(os.Getenv(helperEnv))
	if helper == "" {
		t.Skip("set I18N_CONFORMANCE_TEST_HELPER=1 only through the security verification adapter")
	}
	if helper != "1" {
		t.Fatalf("%s = %q, want 1", helperEnv, helper)
	}
	suiteName := strings.TrimSpace(os.Getenv(conformance.EnvConformanceSuite))
	factory, ok := conformance.SuiteManifest[suiteName]
	if !ok || factory == nil {
		t.Fatalf("security suite %q is not present in conformance.SuiteManifest", suiteName)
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
	if passed || code != "security_test_not_run" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want no-test rejection", passed, code)
	}
}

func TestEvaluateLegRejectsSkip(t *testing.T) {
	outcome := legOutcome{events: []testEvent{{Action: "skip", Test: testName + "/postgres"}}, exitCode: 0}
	passed, code, _ := evaluateLeg(outcome, "postgres")
	if passed || code != "security_test_skipped" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want skip rejection", passed, code)
	}
}

func TestEvaluateLegRejectsFailure(t *testing.T) {
	outcome := legOutcome{
		events:   []testEvent{{Action: "fail", Test: testName + "/sqlite/https"}},
		exitCode: 1,
	}
	passed, code, _ := evaluateLeg(outcome, "sqlite")
	if passed || code != "security_test_failed" {
		t.Fatalf("evaluateLeg() = passed %t, code %q; want failure rejection", passed, code)
	}
}

func TestEvaluateLegAcceptsRootBackendAndCasePass(t *testing.T) {
	outcome := legOutcome{
		events: []testEvent{
			{Action: "pass", Test: testName},
			{Action: "pass", Test: testName + "/sqlite"},
			{Action: "pass", Test: testName + "/sqlite/https[AUTH-001,SEC-001,SEC-003]"},
		},
		exitCode: 0,
	}
	passed, code, message := evaluateLeg(outcome, "sqlite")
	if !passed || code != "" || message != "" {
		t.Fatalf("evaluateLeg() = passed %t, code %q, message %q; want pass", passed, code, message)
	}
}

func TestPassedCasesListsCasePasses(t *testing.T) {
	events := []testEvent{
		{Action: "pass", Test: testName},
		{Action: "pass", Test: testName + "/sqlite"},
		{Action: "pass", Test: testName + "/sqlite/cors[SEC-001]"},
		{Action: "pass", Test: testName + "/sqlite/csrf[SEC-001]"},
		{Action: "pass", Test: testName + "/postgres/cors[SEC-001]"},
		{Action: "run", Test: testName + "/sqlite/https[AUTH-001,SEC-001,SEC-003]"},
	}
	cases := passedCases(events, "sqlite")
	if len(cases) != 2 || cases[0] != "cors[SEC-001]" || cases[1] != "csrf[SEC-001]" {
		t.Fatalf("passedCases = %v, want the two sorted sqlite case passes", cases)
	}
}

func TestHelperEnvironmentIsolatesBackendDSNs(t *testing.T) {
	t.Setenv(conformance.EnvConformancePostgresDSN, "canonical-secret")
	t.Setenv(conformance.EnvPostgresDSN, "alias-secret")

	sqliteEntries := helperEnvironment("local_sessions", "sqlite", "canonical-secret")
	joined := strings.Join(sqliteEntries, "\n")
	if strings.Contains(joined, "canonical-secret") || strings.Contains(joined, "alias-secret") {
		t.Fatal("SQLite leg environment contains a PostgreSQL DSN")
	}
	postgresEntries := helperEnvironment("local_sessions", "postgres", "canonical-secret")
	joined = strings.Join(postgresEntries, "\n")
	if strings.Count(joined, "canonical-secret") != 1 {
		t.Fatal("PostgreSQL leg must receive the DSN exactly once under the canonical name")
	}
	if strings.Contains(joined, "alias-secret") {
		t.Fatal("PostgreSQL leg inherited a deprecated alias value")
	}
}
