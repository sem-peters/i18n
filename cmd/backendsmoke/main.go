// Command backendsmoke runs the shared storage fixture on real isolated
// SQLite and PostgreSQL databases and emits mechanics-only evidence.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"

	"github.com/sempeters/i18n/benchmark/backendsmoke"
	"github.com/sempeters/i18n/internal/storage"
	"github.com/sempeters/i18n/scripts/build/summary"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("backendsmoke", flag.ContinueOnError)
	flags.SetOutput(stderr)
	summaryPath := flags.String("summary", os.Getenv("I18N_SUMMARY_FILE"), "common verification envelope path")
	evidenceDir := flags.String("evidence-dir", "", "retained private evidence directory")
	expectedKind := flags.String("expected-kind", "", "required common envelope kind")
	expectedSuite := flags.String("expected-suite", "", "required common envelope suite")
	profile := flags.String("profile", backendsmoke.Profile, "required mechanics profile")
	timeout := flags.Duration("timeout", 120*time.Second, "total dual-backend timeout")
	if err := flags.Parse(args); err != nil {
		return emitSimple(stdout, stderr, *summaryPath, summary.StatusInvalidInvocation, "invalid_invocation", err.Error(), 2)
	}
	code, message := validateInvocation(*expectedKind, *expectedSuite, *profile, *summaryPath, *evidenceDir, flags.NArg())
	if code != "" {
		return emitSimple(stdout, stderr, *summaryPath, summary.StatusInvalidInvocation, code, message, 2)
	}
	if err := os.MkdirAll(*evidenceDir, 0o700); err != nil {
		return emitSimple(stdout, stderr, *summaryPath, summary.StatusFailed, "evidence_dir_failed", err.Error(), 1)
	}
	if err := os.Chmod(*evidenceDir, 0o700); err != nil {
		return emitSimple(stdout, stderr, *summaryPath, summary.StatusFailed, "evidence_dir_failed", err.Error(), 1)
	}

	started := time.Now().UTC()
	resolution, err := backendsmoke.ResolvePostgresDSN(os.LookupEnv)
	if err != nil {
		report := backendsmoke.NewReport(started, nil)
		configCode := "postgres_dsn_required"
		var configErr *backendsmoke.ConfigError
		if errors.As(err, &configErr) {
			configCode = configErr.Code
		}
		report.Backends = []backendsmoke.LegEvidence{
			{Backend: "sqlite", Status: "not_implemented", Synthetic: false, Operations: map[string]backendsmoke.OperationCount{}, Assertions: []backendsmoke.Assertion{}, ErrorCode: "postgres_config_precondition", Error: "SQLite was not run because mandatory PostgreSQL configuration failed"},
			{Backend: "postgres", Status: "failed", Synthetic: false, Operations: map[string]backendsmoke.OperationCount{}, Assertions: []backendsmoke.Assertion{}, ErrorCode: configCode, Error: err.Error()},
		}
		report.ErrorCode = configCode
		report.Error = err.Error()
		report.FinishedAt = time.Now().UTC()
		_, _ = backendsmoke.WriteJSON(*evidenceDir, "native-report.json", report)
		return emitReport(stdout, stderr, *summaryPath, *expectedKind, *expectedSuite, report, 2)
	}
	redactor := backendsmoke.NewRedactor(resolution.DSN)
	report := backendsmoke.NewReport(started, resolution.Warnings)
	fixture := backendsmoke.Fixture()
	fixtureArtifact, err := backendsmoke.WriteJSON(*evidenceDir, "artifacts/fixture.json", fixture)
	if err != nil {
		return emitSimple(stdout, stderr, *summaryPath, summary.StatusFailed, "fixture_evidence_failed", redactor.Text(err.Error()), 1)
	}
	report.Artifacts = append(report.Artifacts, fixtureArtifact)
	report.Fixture = backendsmoke.NewFixtureEvidence(fixture, fixtureArtifact.SHA256)

	runCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	for _, backend := range []storage.Backend{storage.BackendSQLite, storage.BackendPostgreSQL} {
		dsn := ""
		if backend == storage.BackendPostgreSQL {
			dsn = resolution.DSN
		}
		leg, artifacts := runLeg(runCtx, *evidenceDir, backend, dsn, redactor)
		report.Backends = append(report.Backends, leg)
		report.Artifacts = append(report.Artifacts, artifacts...)
	}
	report.FinishedAt = time.Now().UTC()
	if len(report.Backends) == 2 {
		report.CrossBackend = backendsmoke.CompareLegs(report.Backends[0], report.Backends[1])
	}
	allPassed := report.CrossBackend.Passed
	report.RealBackend = true
	for _, leg := range report.Backends {
		allPassed = allPassed && leg.Status == "mechanics_passed" && leg.RealBackend && !leg.Synthetic
		report.RealBackend = report.RealBackend && leg.RealBackend
	}
	if allPassed {
		report.Status = "mechanics_passed"
		report.AcceptanceStatus = "mechanics_completed"
	}
	if _, err := backendsmoke.WriteJSON(*evidenceDir, "native-report.json", report); err != nil {
		return emitSimple(stdout, stderr, *summaryPath, summary.StatusFailed, "native_report_failed", redactor.Text(err.Error()), 1)
	}
	exitCode := 1
	if report.Status == "mechanics_passed" {
		exitCode = 3
	}
	return emitReport(stdout, stderr, *summaryPath, *expectedKind, *expectedSuite, report, exitCode)
}

func validateInvocation(kind, suite, profile, summaryPath, evidenceDir string, positional int) (string, string) {
	if kind == "" || suite == "" {
		return "identity_required", "-expected-kind=benchmark and -expected-suite=benchmark_smoke are mandatory"
	}
	if kind != "benchmark" || os.Getenv("I18N_SUITE_KIND") != "" && os.Getenv("I18N_SUITE_KIND") != "benchmark" {
		return "wrong_kind", "expected benchmark identity"
	}
	if suite != backendsmoke.Suite || os.Getenv("I18N_SUITE_SELECTOR") != "" && os.Getenv("I18N_SUITE_SELECTOR") != backendsmoke.Suite {
		return "wrong_suite", "expected benchmark_smoke identity"
	}
	if profile != backendsmoke.Profile {
		return "wrong_profile", "expected profile " + backendsmoke.Profile
	}
	if strings.TrimSpace(summaryPath) == "" || strings.TrimSpace(evidenceDir) == "" || positional != 0 {
		return "invalid_invocation", "-summary and -evidence-dir are required and positional arguments are not accepted"
	}
	return "", ""
}

func runLeg(ctx context.Context, evidenceDir string, backend storage.Backend, dsn string, redactor *backendsmoke.Redactor) (backendsmoke.LegEvidence, []backendsmoke.Artifact) {
	name := backend.String()
	leg := backendsmoke.LegEvidence{Backend: name, Status: "failed", Synthetic: false, Adapter: "internal/storage/" + name, Operations: map[string]backendsmoke.OperationCount{}, Assertions: []backendsmoke.Assertion{}}
	if backend == storage.BackendPostgreSQL {
		leg.Adapter = "internal/storage/postgres"
	}
	relative := "artifacts/" + name + "-samples.ndjson"
	path := filepath.Join(evidenceDir, relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		leg.ErrorCode, leg.Error = "artifact_failed", redactor.Text(err.Error())
		return leg, nil
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		leg.ErrorCode, leg.Error = "artifact_failed", redactor.Text(err.Error())
		return leg, nil
	}
	started := time.Now()
	result, runErr := backendsmoke.RunFixture(ctx, backendsmoke.FixtureConfig{Backend: backend, DSN: dsn, Directory: filepath.Join(evidenceDir, "isolated")})
	duration := time.Since(started)
	counts := operationCounts(result, duration, runErr, ctx.Err())
	attempted, succeeded, failed, expectedFailures := aggregateOperationCounts(counts)
	durationNS := duration.Nanoseconds()
	timeouts := uint64(0)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		timeouts = 1
	}
	contextStatus := contextStatus(ctx.Err())
	sample := backendsmoke.Sample{
		SchemaVersion: backendsmoke.SampleSchemaVersion, Backend: name, Operation: backendsmoke.WallTimeOperation,
		Sequence: 1, ConfiguredRows: backendsmoke.FixtureValueCount, Attempted: attempted, Succeeded: succeeded,
		Failed: failed, ExpectedFailures: expectedFailures, OK: runErr == nil && ctx.Err() == nil,
		ContextStatus: contextStatus, Timeouts: &timeouts, TimeoutStatus: "measured_from_context_after_cleanup",
		DurationNS: &durationNS, DurationUnit: "nanoseconds", DurationSemantics: backendsmoke.WallTimeSemantics,
	}
	if runErr != nil {
		sample.Error = redactor.Text(runErr.Error())
	}
	encodeErr := json.NewEncoder(file).Encode(sample)
	closeErr := file.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		closeErr = errors.Join(closeErr, err)
	}
	leg.Version = result.Version
	leg.ContextStatus = contextStatus
	leg.IdentityVerified = result.IdentityVerified
	leg.RealBackend = result.IdentityVerified
	leg.Isolation = "isolated-target-cleaned"
	if !result.CleanupVerified {
		leg.Isolation = "cleanup-not-verified"
	}
	leg.FinalStateSHA256 = result.FinalStateSHA256
	leg.Operations = counts
	leg.Assertions = fixtureAssertions(result)
	leg.Status = "mechanics_passed"
	for _, assertion := range leg.Assertions {
		if !assertion.Passed {
			leg.Status = "failed"
		}
	}
	if runErr != nil || encodeErr != nil || closeErr != nil || !result.IdentityVerified || !result.CleanupVerified {
		leg.Status = "failed"
		leg.ErrorCode = name + "_mechanics_failed"
		joined := errors.Join(runErr, encodeErr, closeErr)
		if joined == nil {
			joined = errors.New("backend identity or cleanup verification failed")
		}
		leg.Error = redactor.Text(joined.Error())
	}
	sampleArtifact, hashErr := backendsmoke.HashArtifact(evidenceDir, relative, "raw-ndjson", name)
	resultArtifact, resultErr := backendsmoke.WriteJSON(evidenceDir, "artifacts/"+name+"-result.json", result)
	if hashErr != nil || resultErr != nil {
		leg.Status = "failed"
		leg.ErrorCode = "artifact_hash_failed"
		leg.Error = redactor.Text(errors.Join(hashErr, resultErr).Error())
		return leg, nil
	}
	leg.Artifact = &sampleArtifact
	return leg, []backendsmoke.Artifact{sampleArtifact, resultArtifact}
}

func operationCounts(result backendsmoke.FixtureResult, duration time.Duration, runErr, contextErr error) map[string]backendsmoke.OperationCount {
	unmeasured := func(count backendsmoke.OperationCount) backendsmoke.OperationCount {
		count.TimeoutStatus = "not_measured"
		count.DurationStatus = "not_measured"
		return count
	}
	rows := func(items int) backendsmoke.OperationCount {
		operations := uint64(items)
		return unmeasured(backendsmoke.OperationCount{Attempted: operations, Succeeded: operations})
	}
	phase := func() backendsmoke.OperationCount {
		return unmeasured(backendsmoke.OperationCount{Attempted: 1, Succeeded: 1})
	}
	counts := map[string]backendsmoke.OperationCount{
		"insert":             rows(result.Inserted),
		"exact_read":         rows(result.ExactReads),
		"update":             rows(result.Updated),
		"updated_exact_read": rows(result.UpdatedExactReads),
	}
	if result.Inserted == backendsmoke.FixtureValueCount {
		counts["fixture_migration"] = phase()
	}
	if result.MissingVsEmptyVerified {
		counts["missing_vs_empty"] = phase()
	}
	if result.CommittedRows == 1 && result.CommittedEvents == 1 {
		counts["transaction_commit"] = phase()
		counts["atomic_snapshot_read"] = phase()
	}
	if result.FinalStateSHA256 != "" {
		counts["forced_rollback"] = unmeasured(backendsmoke.OperationCount{Attempted: 2, Succeeded: 2, ExpectedFailures: 2})
		counts["final_state_read"] = phase()
	}
	if result.CleanupVerified {
		counts["identity_and_cleanup"] = phase()
	}
	durationNS := duration.Nanoseconds()
	timeouts := uint64(0)
	if errors.Is(contextErr, context.DeadlineExceeded) {
		timeouts = 1
	}
	wall := backendsmoke.OperationCount{
		Attempted: 1, Timeouts: &timeouts, TimeoutStatus: "measured_from_context_after_cleanup",
		DurationNS: &durationNS, DurationStatus: "measured_wall_time_including_cleanup",
	}
	if runErr == nil && contextErr == nil {
		wall.Succeeded = 1
	} else {
		wall.Failed = 1
	}
	counts[backendsmoke.WallTimeOperation] = wall
	return counts
}

func aggregateOperationCounts(counts map[string]backendsmoke.OperationCount) (attempted, succeeded, failed, expected uint64) {
	for name, count := range counts {
		if name == backendsmoke.WallTimeOperation {
			continue
		}
		attempted += count.Attempted
		succeeded += count.Succeeded
		failed += count.Failed
		expected += count.ExpectedFailures
	}
	return attempted, succeeded, failed, expected
}

func contextStatus(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	default:
		return "active"
	}
}

func fixtureAssertions(result backendsmoke.FixtureResult) []backendsmoke.Assertion {
	assert := func(name string, expected, actual any) backendsmoke.Assertion {
		return backendsmoke.Assertion{Name: name, Expected: expected, Actual: actual, Passed: reflect.DeepEqual(expected, actual)}
	}
	return []backendsmoke.Assertion{
		assert("real_backend_identity", true, result.IdentityVerified),
		assert("inserted", backendsmoke.FixtureValueCount, result.Inserted),
		assert("exact_reads", backendsmoke.FixtureValueCount, result.ExactReads),
		assert("updated", backendsmoke.FixtureValueCount, result.Updated),
		assert("updated_exact_reads", backendsmoke.FixtureValueCount, result.UpdatedExactReads),
		assert("missing_vs_empty", true, result.MissingVsEmptyVerified),
		assert("committed_rows", 1, result.CommittedRows),
		assert("committed_events", 1, result.CommittedEvents),
		assert("rollback_rows", 0, result.RollbackRows),
		assert("rollback_events", 0, result.RollbackEvents),
		assert("snapshot_value", "committed", result.SnapshotValue),
		assert("snapshot_payload", "committed-event", result.SnapshotPayload),
		assert("final_state_present", true, result.FinalStateSHA256 != ""),
		assert("cleanup_verified", true, result.CleanupVerified),
	}
}

func emitReport(stdout, stderr io.Writer, path, kind, suite string, report backendsmoke.Report, exitCode int) int {
	if report.Status == "mechanics_passed" {
		if exitCode == 0 {
			return emitSimple(stdout, stderr, path, summary.StatusFailed, "inconsistent_mechanics_result", "mechanics-completed report has a zero exit code", 4)
		}
		if err := validateMechanicsReport(report); err != nil {
			return emitSimple(stdout, stderr, path, summary.StatusFailed, "wrong_mechanics_identity", err.Error(), 4)
		}
	} else if exitCode == 0 {
		return emitSimple(stdout, stderr, path, summary.StatusFailed, "inconsistent_mechanics_result", "non-passed mechanics report has a zero exit code", 4)
	}
	envelope := summary.New(summary.KindBenchmark, backendsmoke.Suite, summary.StatusFailed)
	envelope.StartedAt = report.StartedAt
	envelope.FinishedAt = report.FinishedAt
	rawReport, err := json.Marshal(report)
	if err != nil {
		return emitSimple(stdout, stderr, path, summary.StatusFailed, "result_marshal_failed", err.Error(), 4)
	}
	envelope.Result = rawReport
	for _, leg := range report.Backends {
		status := summary.StatusFailed
		switch leg.Status {
		case "mechanics_passed", "not_implemented":
			status = summary.StatusNotImplemented
		}
		rawLeg, marshalErr := json.Marshal(leg)
		if marshalErr != nil {
			return emitSimple(stdout, stderr, path, summary.StatusFailed, "result_marshal_failed", marshalErr.Error(), 4)
		}
		result := summary.BackendResult{Backend: leg.Backend, Status: status, Result: rawLeg}
		if status != summary.StatusPassed {
			code, message := leg.ErrorCode, leg.Error
			if leg.Status == "mechanics_passed" {
				code = "mechanics_acceptance_not_implemented"
				message = leg.Backend + " storage mechanics completed; requirement and performance acceptance remain not implemented"
			}
			if code == "" {
				code = "backend_mechanics_failed"
			}
			if message == "" {
				message = leg.Backend + " mechanics did not pass"
			}
			result.Error = &summary.Failure{Code: code, Message: message}
		}
		envelope.Backends = append(envelope.Backends, result)
	}
	if report.Status == "mechanics_passed" {
		envelope.Status = summary.StatusNotImplemented
		envelope.Error = &summary.Failure{Code: "mechanics_acceptance_not_implemented", Message: "real storage mechanics completed; requirement and performance acceptance remain not implemented"}
	} else {
		code, message := report.ErrorCode, report.Error
		if code == "" {
			code = "backend_mechanics_failed"
		}
		if message == "" {
			message = "one or more real storage mechanics legs failed; performance acceptance is not claimed"
		}
		envelope.Error = &summary.Failure{Code: code, Message: message}
	}
	if err := envelope.ValidateIdentity(summary.Kind(kind), suite); err != nil {
		return emitSimple(stdout, stderr, path, summary.StatusFailed, "invalid_common_envelope", err.Error(), 4)
	}
	if err := summary.WriteFile(path, envelope); err != nil {
		return emitSimple(stdout, stderr, path, summary.StatusFailed, "invalid_common_envelope", err.Error(), 4)
	}
	data, err := summary.Marshal(envelope)
	if err != nil {
		return emitSimple(stdout, stderr, path, summary.StatusFailed, "invalid_common_envelope", err.Error(), 4)
	}
	if _, err := fmt.Fprintln(stdout, string(data)); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 4
	}
	return exitCode
}

func validateMechanicsReport(report backendsmoke.Report) error {
	if report.Profile != backendsmoke.Profile || report.Suite != backendsmoke.Suite || report.ErrorCode != "" || report.Error != "" ||
		report.ContextStatus != "active" || report.AcceptanceScope != backendsmoke.AcceptanceScope || report.AcceptanceStatus != "mechanics_completed" ||
		report.RequirementAcceptance != "not_claimed" || !report.RealBackend || report.Synthetic || report.ReferenceEvidence ||
		report.PerformanceAcceptance != "not_claimed" || report.PerformanceTargetsMeasured || !report.CrossBackend.Passed {
		return errors.New("passed report has wrong mechanics, backend, reference, or performance identity")
	}
	if report.Fixture.ConfiguredRows != backendsmoke.FixtureValueCount || report.Fixture.ConfiguredNullValues != 1 ||
		report.Fixture.ConfiguredEmptyValues != 1 || report.Fixture.ConfiguredNonEmptyValues != backendsmoke.FixtureValueCount-2 ||
		len(report.Fixture.DefinitionSHA256) != 64 {
		return errors.New("passed report has wrong fixture identity")
	}
	if len(report.Backends) != 2 || report.Backends[0].Backend != "sqlite" || report.Backends[1].Backend != "postgres" {
		return errors.New("passed report requires exact sqlite and postgres legs")
	}
	if len(report.Artifacts) < 3 {
		return errors.New("passed report requires fixture and per-backend artifacts")
	}
	for _, leg := range report.Backends {
		if leg.Status != "mechanics_passed" || leg.ContextStatus != "active" || !leg.RealBackend || leg.Synthetic || !leg.IdentityVerified || leg.Version == "" ||
			leg.FinalStateSHA256 == "" || leg.Artifact == nil || leg.Artifact.Bytes <= 0 || len(leg.Artifact.SHA256) != 64 ||
			len(leg.Operations) == 0 || len(leg.Assertions) == 0 {
			return fmt.Errorf("passed %s leg has incomplete real-backend evidence", leg.Backend)
		}
		for name, count := range leg.Operations {
			timedOut := count.Timeouts != nil && *count.Timeouts != 0
			if count.Attempted == 0 || count.Succeeded == 0 || count.Failed != 0 || timedOut {
				return fmt.Errorf("passed %s leg has invalid operation count %s", leg.Backend, name)
			}
		}
		for _, assertion := range leg.Assertions {
			if !assertion.Passed {
				return fmt.Errorf("passed %s leg contains failed assertion %s", leg.Backend, assertion.Name)
			}
		}
	}
	return nil
}

func emitSimple(stdout, stderr io.Writer, path string, status summary.Status, code, message string, exitCode int) int {
	if strings.TrimSpace(path) == "" {
		_, _ = fmt.Fprintln(stderr, message)
		return exitCode
	}
	envelope := summary.New(summary.KindBenchmark, backendsmoke.Suite, status)
	envelope.Error = &summary.Failure{Code: code, Message: message}
	if err := summary.WriteFile(path, envelope); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 4
	}
	data, err := summary.Marshal(envelope)
	if err == nil {
		_, err = fmt.Fprintln(stdout, string(data))
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 4
	}
	return exitCode
}
