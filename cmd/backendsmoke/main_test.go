package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/benchmark/backendsmoke"
	"github.com/sempeters/i18n/scripts/build/summary"
)

func TestMissingPostgreSQLIsFailedNotSkipped(t *testing.T) {
	clearCommandEnvironment(t)
	root := t.TempDir()
	summaryPath := filepath.Join(root, "summary.json")
	evidenceDir := filepath.Join(root, "evidence")
	exitCode := run(context.Background(), commandArgs(summaryPath, evidenceDir), &bytes.Buffer{}, &bytes.Buffer{})
	if exitCode == 0 {
		t.Fatal("missing PostgreSQL DSN returned success")
	}
	envelope := readEnvelope(t, summaryPath)
	if envelope.Status != summary.StatusFailed || envelope.Error == nil || envelope.Error.Code != "postgres_dsn_required" {
		t.Fatalf("missing DSN envelope = %+v", envelope)
	}
	if len(envelope.Backends) != 2 || envelope.Backends[0].Backend != "sqlite" || envelope.Backends[1].Backend != "postgres" {
		t.Fatalf("missing DSN backends = %+v", envelope.Backends)
	}
	legs := make([]backendsmoke.LegEvidence, len(envelope.Backends))
	for index, backend := range envelope.Backends {
		if backend.Status == summary.StatusPassed || backend.Status == summary.StatusSkipped {
			t.Fatalf("missing PostgreSQL produced a fake pass or skip: %+v", backend)
		}
		if err := json.Unmarshal(backend.Result, &legs[index]); err != nil {
			t.Fatalf("decode %s leg: %v", backend.Backend, err)
		}
		if legs[index].RealBackend || legs[index].Synthetic {
			t.Fatalf("missing PostgreSQL produced false backend identity: %+v", legs[index])
		}
	}
	if envelope.Backends[0].Status != summary.StatusNotImplemented || envelope.Backends[0].Error == nil || envelope.Backends[0].Error.Code != "postgres_config_precondition" {
		t.Fatalf("unrun SQLite leg = %+v", envelope.Backends[0])
	}
	if envelope.Backends[1].Status != summary.StatusFailed || envelope.Backends[1].Error == nil || envelope.Backends[1].Error.Code != "postgres_dsn_required" {
		t.Fatalf("PostgreSQL failure = %+v", envelope.Backends[1])
	}
	assertPrivateFile(t, filepath.Join(evidenceDir, "native-report.json"))
}

func TestBrokenPostgreSQLIsFailedAndRedacted(t *testing.T) {
	clearCommandEnvironment(t)
	const dsn = "://broken_user:broken_secret"
	t.Setenv(backendsmoke.EnvPostgresDSN, dsn)
	root := t.TempDir()
	summaryPath := filepath.Join(root, "summary.json")
	evidenceDir := filepath.Join(root, "evidence")
	var stdout, stderr bytes.Buffer
	exitCode := run(context.Background(), commandArgs(summaryPath, evidenceDir), &stdout, &stderr)
	if exitCode == 0 {
		t.Fatal("broken PostgreSQL DSN returned success")
	}
	envelope := readEnvelope(t, summaryPath)
	if envelope.Status != summary.StatusFailed || len(envelope.Backends) != 2 || envelope.Backends[1].Status != summary.StatusFailed {
		t.Fatalf("broken DSN envelope = %+v", envelope)
	}
	for _, path := range []string{summaryPath} {
		assertNoSecrets(t, path, dsn, "broken_user", "broken_secret")
	}
	assertNoSecretsInText(t, stdout.String(), dsn, "broken_user", "broken_secret")
	assertNoSecretsInText(t, stderr.String(), dsn, "broken_user", "broken_secret")
	err := filepath.WalkDir(evidenceDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		assertNoSecrets(t, path, dsn, "broken_user", "broken_secret")
		return nil
	})
	if err != nil {
		t.Fatalf("walk retained evidence: %v", err)
	}
}

func TestWrongIdentityAndProfileAreInvalidInvocation(t *testing.T) {
	tests := []struct {
		name string
		args func(string, string) []string
		code string
	}{
		{name: "missing identity", args: func(summaryPath, evidenceDir string) []string {
			return []string{"-summary=" + summaryPath, "-evidence-dir=" + evidenceDir}
		}, code: "identity_required"},
		{name: "wrong kind", args: func(summaryPath, evidenceDir string) []string {
			args := commandArgs(summaryPath, evidenceDir)
			args[0] = "-expected-kind=conformance"
			return args
		}, code: "wrong_kind"},
		{name: "wrong suite", args: func(summaryPath, evidenceDir string) []string {
			args := commandArgs(summaryPath, evidenceDir)
			args[1] = "-expected-suite=reference"
			return args
		}, code: "wrong_suite"},
		{name: "wrong profile", args: func(summaryPath, evidenceDir string) []string {
			return append(commandArgs(summaryPath, evidenceDir), "-profile=reference")
		}, code: "wrong_profile"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearCommandEnvironment(t)
			root := t.TempDir()
			summaryPath := filepath.Join(root, "summary.json")
			exitCode := run(context.Background(), test.args(summaryPath, filepath.Join(root, "evidence")), &bytes.Buffer{}, &bytes.Buffer{})
			if exitCode != 2 {
				t.Fatalf("exit code = %d, want 2", exitCode)
			}
			envelope := readEnvelope(t, summaryPath)
			if envelope.Status != summary.StatusInvalidInvocation || envelope.Error == nil || envelope.Error.Code != test.code {
				t.Fatalf("wrong identity envelope = %+v", envelope)
			}
			if envelope.Kind != summary.KindBenchmark || envelope.Suite != backendsmoke.Suite {
				t.Fatalf("wrong identity changed envelope identity: %+v", envelope)
			}
		})
	}
}

func TestCommonEnvelopeMechanicsPolicy(t *testing.T) {
	report := validMechanicsReport()
	root := t.TempDir()
	summaryPath := filepath.Join(root, "summary.json")
	if exitCode := emitReport(&bytes.Buffer{}, &bytes.Buffer{}, summaryPath, "benchmark", backendsmoke.Suite, report, 3); exitCode != 3 {
		t.Fatalf("valid mechanics-only envelope exit = %d, want 3", exitCode)
	}
	envelope := readEnvelope(t, summaryPath)
	if envelope.Status != summary.StatusNotImplemented || len(envelope.Requirements) != 0 {
		t.Fatalf("mechanics completion became gate-visible acceptance: %+v", envelope)
	}
	if err := envelope.ValidateIdentity(summary.KindBenchmark, backendsmoke.Suite); err != nil {
		t.Fatalf("common policy rejected mechanics envelope: %v", err)
	}
	var result backendsmoke.Report
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result.Status != "mechanics_passed" || result.AcceptanceScope != backendsmoke.AcceptanceScope || result.AcceptanceStatus != "mechanics_completed" ||
		!result.RealBackend || result.Synthetic || result.ReferenceEvidence || result.PerformanceTargetsMeasured || result.PerformanceAcceptance != "not_claimed" {
		t.Fatalf("wrong mechanics metadata: %+v", result)
	}

	for _, test := range []struct {
		name   string
		mutate func(*backendsmoke.Report)
	}{
		{name: "reference claim", mutate: func(report *backendsmoke.Report) { report.ReferenceEvidence = true }},
		{name: "performance claim", mutate: func(report *backendsmoke.Report) { report.PerformanceTargetsMeasured = true }},
		{name: "wrong backend identity", mutate: func(report *backendsmoke.Report) { report.Backends[0].RealBackend = false }},
		{name: "synthetic leg", mutate: func(report *backendsmoke.Report) { report.Backends[0].Synthetic = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			changed := validMechanicsReport()
			test.mutate(&changed)
			path := filepath.Join(root, strings.ReplaceAll(test.name, " ", "-")+".json")
			if exitCode := emitReport(&bytes.Buffer{}, &bytes.Buffer{}, path, "benchmark", backendsmoke.Suite, changed, 3); exitCode == 0 {
				t.Fatal("false acceptance identity returned success")
			}
			if envelope := readEnvelope(t, path); envelope.Status != summary.StatusFailed || envelope.Error == nil || envelope.Error.Code != "wrong_mechanics_identity" {
				t.Fatalf("false identity envelope = %+v", envelope)
			}
		})
	}
}

func commandArgs(summaryPath, evidenceDir string) []string {
	return []string{"-expected-kind=benchmark", "-expected-suite=benchmark_smoke", "-summary=" + summaryPath, "-evidence-dir=" + evidenceDir}
}

func clearCommandEnvironment(t *testing.T) {
	t.Helper()
	for _, key := range []string{backendsmoke.EnvPostgresDSN, backendsmoke.EnvPostgresDSNAlias, backendsmoke.EnvPostgresURLAlias, backendsmoke.EnvLegacyPostgres, "I18N_SUITE_KIND", "I18N_SUITE_SELECTOR"} {
		unsetEnvironment(t, key)
	}
}

func unsetEnvironment(t *testing.T, key string) {
	t.Helper()
	value, present := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv(key, value)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func readEnvelope(t *testing.T, path string) summary.Envelope {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := summary.ValidateJSON(data)
	if err != nil {
		t.Fatalf("invalid envelope %s: %v", path, err)
	}
	return envelope
}

func assertPrivateFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("%s mode = %o, want 600", path, info.Mode().Perm())
	}
}

func assertNoSecrets(t *testing.T, path string, secrets ...string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecretsInText(t, string(data), secrets...)
}

func assertNoSecretsInText(t *testing.T, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(text, secret) {
			t.Fatalf("retained output leaked %q", secret)
		}
	}
}

func validMechanicsReport() backendsmoke.Report {
	started := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	report := backendsmoke.NewReport(started, nil)
	report.Status = "mechanics_passed"
	report.AcceptanceStatus = "mechanics_completed"
	report.RealBackend = true
	report.FinishedAt = started.Add(time.Second)
	report.Fixture = backendsmoke.FixtureEvidence{ConfiguredRows: backendsmoke.FixtureValueCount, ConfiguredNullValues: 1, ConfiguredEmptyValues: 1, ConfiguredNonEmptyValues: backendsmoke.FixtureValueCount - 2, DefinitionSHA256: strings.Repeat("a", 64)}
	report.CrossBackend = backendsmoke.CrossBackend{IdenticalAssertions: true, IdenticalOperationCounts: true, IdenticalFinalState: true, Passed: true}
	for _, backend := range []string{"sqlite", "postgres"} {
		report.Backends = append(report.Backends, backendsmoke.LegEvidence{
			Backend: backend, Status: "mechanics_passed", ContextStatus: "active", RealBackend: true, Synthetic: false, IdentityVerified: true,
			Version: "policy-fixture", FinalStateSHA256: strings.Repeat("b", 64),
			Operations: map[string]backendsmoke.OperationCount{"insert": {Attempted: 1, Succeeded: 1, TimeoutStatus: "not_measured", DurationStatus: "not_measured"}},
			Assertions: []backendsmoke.Assertion{{Name: "inserted", Expected: 1, Actual: 1, Passed: true}},
			Artifact:   &backendsmoke.Artifact{Path: "artifacts/" + backend + ".ndjson", Bytes: 1, SHA256: strings.Repeat("c", 64)},
		})
		report.Artifacts = append(report.Artifacts, backendsmoke.Artifact{Path: "artifacts/" + backend + ".ndjson", Bytes: 1, SHA256: strings.Repeat("c", 64)})
	}
	report.Artifacts = append(report.Artifacts, backendsmoke.Artifact{Path: "artifacts/fixture.json", Bytes: 1, SHA256: strings.Repeat("a", 64)})
	return report
}
