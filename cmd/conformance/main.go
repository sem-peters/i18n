// Command conformance runs suites from conformance.SuiteManifest against both
// required database backends and writes the common verification envelope.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/sempeters/i18n/conformance"
	"github.com/sempeters/i18n/scripts/build/summary"
)

const (
	helperEnv   = "I18N_CONFORMANCE_TEST_HELPER"
	backendEnv  = "I18N_CONFORMANCE_BACKEND"
	testName    = "TestConformanceSuite"
	testCommand = "go test -json -count=1 -run ^TestConformanceSuite$ ./cmd/conformance"
)

type testEvent struct {
	Action string `json:"Action"`
	Test   string `json:"Test"`
	Output string `json:"Output"`
}

type legResult struct {
	Execution    string            `json:"execution"`
	Command      string            `json:"command,omitempty"`
	ExitCode     *int              `json:"exitCode,omitempty"`
	Events       []json.RawMessage `json:"events,omitempty"`
	Stderr       string            `json:"stderr,omitempty"`
	RunError     string            `json:"runError,omitempty"`
	ConsoleError string            `json:"consoleError,omitempty"`
	Reason       string            `json:"reason,omitempty"`
}

type legOutcome struct {
	result     legResult
	events     []testEvent
	rawEvents  []json.RawMessage
	exitCode   int
	parseErr   error
	consoleErr error
}

type runnerMetadata struct {
	Source           string   `json:"source"`
	RequiredBackends []string `json:"requiredBackends"`
	Scope            string   `json:"scope"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	// Resolve the harness environment before flag parsing so alias conflicts
	// fail closed with a coded error even when no summary path is available.
	// The summary file resolves first: when it conflicts there is no path to
	// write an envelope to, so the failure goes to stdout.
	summaryResolution, err := conformance.ResolveSummaryFile(os.LookupEnv)
	if err != nil {
		return emitSimple(stdout, stderr, "", "", summary.StatusFailed, configErrorCode(err), err.Error(), 1)
	}
	suiteResolution, err := conformance.ResolveSuiteSelector(os.LookupEnv)
	if err != nil {
		return emitSimple(stdout, stderr, summaryResolution.Value, "", summary.StatusFailed, configErrorCode(err), err.Error(), 1)
	}
	goResolution, err := conformance.ResolveGoBinary(os.LookupEnv)
	if err != nil {
		return emitSimple(stdout, stderr, summaryResolution.Value, suiteResolution.Value, summary.StatusFailed, configErrorCode(err), err.Error(), 1)
	}
	warnings := append(append(summaryResolution.Warnings, suiteResolution.Warnings...), goResolution.Warnings...)
	if err := conformance.WriteWarnings(stderr, warnings); err != nil {
		return emitSimple(stdout, stderr, summaryResolution.Value, suiteResolution.Value, summary.StatusFailed, "console_write_failed", err.Error(), 1)
	}

	flags := flag.NewFlagSet("conformance", flag.ContinueOnError)
	flags.SetOutput(stderr)
	listSuites := flags.Bool("list", false, "list registered suite names and exit (P9-001 full-run aggregation)")
	suiteName := flags.String("suite", suiteResolution.Value, "suite name in conformance.SuiteManifest")
	summaryPath := flags.String("summary", summaryResolution.Value, "verification envelope output path")
	if err := flags.Parse(args); err != nil {
		return emitSimple(stdout, stderr, *summaryPath, *suiteName, summary.StatusInvalidInvocation, "invalid_invocation", err.Error(), 2)
	}
	if *listSuites {
		names := make([]string, 0, len(conformance.SuiteManifest))
		for name := range conformance.SuiteManifest {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintln(stdout, name)
		}
		return 0
	}
	if flags.NArg() != 0 || strings.TrimSpace(*suiteName) == "" || strings.TrimSpace(*summaryPath) == "" {
		return emitSimple(stdout, stderr, *summaryPath, *suiteName, summary.StatusInvalidInvocation, "invalid_invocation", "usage: conformance -suite NAME -summary PATH", 2)
	}

	suite, ok := conformance.LookupSuite(*suiteName)
	if !ok {
		return emitSimple(stdout, stderr, *summaryPath, *suiteName, summary.StatusNotImplemented, "suite_not_implemented", fmt.Sprintf("conformance suite %q is not present in conformance.SuiteManifest", *suiteName), 3)
	}
	root, err := repositoryRoot()
	if err != nil {
		return emitSimple(stdout, stderr, *summaryPath, *suiteName, summary.StatusFailed, "repository_root_not_found", err.Error(), 1)
	}

	envelope := summary.New(summary.KindConformance, *suiteName, summary.StatusFailed)
	envelope.StartedAt = time.Now().UTC()
	envelope.Requirements = suiteRequirements(suite)
	metadata, err := json.Marshal(runnerMetadata{
		Source: "conformance.SuiteManifest", RequiredBackends: []string{"sqlite", "postgres"},
		Scope: "Executable suite smoke evidence only; requirement completion remains subject to final traceability.",
	})
	if err != nil {
		return emitSimple(stdout, stderr, *summaryPath, *suiteName, summary.StatusFailed, "result_marshal_failed", err.Error(), 1)
	}
	envelope.Result = metadata

	resolution, err := conformance.ResolvePostgreSQLDSN(os.LookupEnv)
	if err != nil {
		return emitSimple(stdout, stderr, *summaryPath, *suiteName, summary.StatusFailed, configErrorCode(err), err.Error(), 1)
	}
	dsn := resolution.Value
	if err := conformance.WriteWarnings(stderr, resolution.Warnings); err != nil {
		return emitSimple(stdout, stderr, *summaryPath, *suiteName, summary.StatusFailed, "console_write_failed", err.Error(), 1)
	}
	goBinary := goResolution.Value
	if goBinary == "" {
		goBinary = "go"
	}
	allPassed := true
	var failedBackends []string
	for _, backend := range []string{"sqlite", "postgres"} {
		backendResult := summary.BackendResult{Backend: backend, Status: summary.StatusFailed}
		if backend == "postgres" && dsn == "" {
			backendResult.Result = marshalResult(legResult{
				Execution: "not_run",
				Reason:    conformance.EnvConformancePostgresDSN + " is required; the PostgreSQL leg was not run",
			})
			backendResult.Error = &summary.Failure{Code: "postgres_dsn_required", Message: "postgres_dsn_required: set " + conformance.EnvConformancePostgresDSN + " (deprecated aliases: " + conformance.EnvPostgresDSN + ", " + conformance.EnvPostgresURL + ", " + conformance.EnvLegacyPostgres + ")"}
		} else {
			outcome := executeLeg(ctx, root, *suiteName, backend, dsn, goBinary, stderr)
			backendResult.Result = marshalResult(outcome.result)
			passed, code, message := evaluateLegWithCaseEvidence(outcome, backend, suite)
			if passed {
				backendResult.Status = summary.StatusPassed
				backendResult.Error = nil
			} else {
				backendResult.Error = &summary.Failure{Code: code, Message: redact(message, dsn)}
			}
		}
		if backendResult.Status != summary.StatusPassed {
			allPassed = false
			failedBackends = append(failedBackends, backend)
		}
		envelope.Backends = append(envelope.Backends, backendResult)
	}

	envelope.FinishedAt = time.Now().UTC()
	exitCode := 1
	if allPassed {
		envelope.Status = summary.StatusPassed
		envelope.Error = nil
		exitCode = 0
	} else {
		envelope.Error = &summary.Failure{Code: "conformance_failed", Message: "required conformance leg(s) failed or did not run: " + strings.Join(failedBackends, ", ")}
	}
	if err := summary.WriteFile(*summaryPath, envelope); err != nil {
		if _, printErr := fmt.Fprintln(stderr, err); printErr != nil {
			return 4
		}
		return 4
	}
	return exitCode
}

func executeLeg(ctx context.Context, root, suiteName, backend, dsn, goBinary string, console io.Writer) legOutcome {
	command := exec.CommandContext(ctx, goBinary, "test", "-json", "-count=1", "-run", "^"+testName+"$", "./cmd/conformance")
	command.Dir = root
	command.Env = helperEnvironment(suiteName, backend, dsn)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	runErr := command.Run()
	exitCode := 0
	if runErr != nil {
		exitCode = -1
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
	}

	rawEvents, events, parseErr := parseTestEvents(stdout.Bytes(), dsn)
	var consoleErr error
	for _, event := range events {
		if event.Output != "" {
			if _, err := fmt.Fprint(console, redact(event.Output, dsn)); err != nil {
				consoleErr = errors.Join(consoleErr, fmt.Errorf("write test event output: %w", err))
			}
		}
	}
	stderrText := redact(stderr.String(), dsn)
	if stderrText != "" {
		if _, err := fmt.Fprint(console, stderrText); err != nil {
			consoleErr = errors.Join(consoleErr, fmt.Errorf("write test stderr: %w", err))
		}
	}
	result := legResult{Execution: "ran", Command: testCommand, ExitCode: &exitCode, Events: rawEvents, Stderr: stderrText}
	if runErr != nil {
		result.RunError = redact(runErr.Error(), dsn)
	}
	if consoleErr != nil {
		consoleErr = errors.New(redact(consoleErr.Error(), dsn))
		result.ConsoleError = consoleErr.Error()
	}
	return legOutcome{result: result, events: events, rawEvents: rawEvents, exitCode: exitCode, parseErr: parseErr, consoleErr: consoleErr}
}

func helperEnvironment(suiteName, backend, dsn string) []string {
	environment := make([]string, 0, len(os.Environ())+6)
	for _, entry := range os.Environ() {
		key := strings.SplitN(entry, "=", 2)[0]
		switch key {
		case helperEnv, backendEnv, conformance.EnvBackends,
			conformance.EnvConformanceSuite, conformance.EnvSuiteSelector,
			conformance.EnvConformanceSummaryFile, conformance.EnvSummaryFile,
			conformance.EnvConformanceGoBinary, conformance.EnvGo,
			conformance.EnvConformancePostgresDSN, conformance.EnvPostgresDSN, conformance.EnvPostgresURL, conformance.EnvLegacyPostgres,
			conformance.EnvConformanceRequirePostgres, conformance.EnvRequirePostgres:
			continue
		}
		environment = append(environment, entry)
	}
	backendDSN := ""
	if backend == "postgres" {
		backendDSN = dsn
	}
	// The leg receives only the canonical names; deprecated aliases are
	// stripped so the leg's own resolution cannot see conflicting values.
	return append(environment,
		helperEnv+"=1",
		conformance.EnvConformanceSuite+"="+suiteName,
		backendEnv+"="+backend,
		conformance.EnvBackends+"="+backend,
		conformance.EnvConformanceRequirePostgres+"=true",
		conformance.EnvConformancePostgresDSN+"="+backendDSN,
	)
}

// configErrorCode maps a resolver error to its machine-readable code, falling
// back to a generic harness-configuration code for non-ConfigError failures.
func configErrorCode(err error) string {
	var configErr *conformance.ConfigError
	if errors.As(err, &configErr) {
		return configErr.Code
	}
	return "invalid_harness_configuration"
}

func parseTestEvents(data []byte, dsn string) ([]json.RawMessage, []testEvent, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	var rawEvents []json.RawMessage
	var events []testEvent
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return rawEvents, events, fmt.Errorf("decode go test JSON: %w", err)
		}
		var event testEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			return rawEvents, events, fmt.Errorf("decode go test event: %w", err)
		}
		event.Action = redact(event.Action, dsn)
		event.Test = redact(event.Test, dsn)
		event.Output = redact(event.Output, dsn)
		var generic any
		if err := json.Unmarshal(raw, &generic); err != nil {
			return rawEvents, events, err
		}
		redactJSONValue(generic, dsn)
		redacted, err := json.Marshal(generic)
		if err != nil {
			return rawEvents, events, err
		}
		rawEvents = append(rawEvents, redacted)
		events = append(events, event)
	}
	return rawEvents, events, nil
}

func evaluateLeg(outcome legOutcome, backend string) (bool, string, string) {
	if outcome.parseErr != nil {
		return false, "invalid_test_output", "could not decode raw go test output: " + outcome.parseErr.Error()
	}
	if outcome.consoleErr != nil {
		return false, "console_write_failed", "could not write conformance console output: " + outcome.consoleErr.Error()
	}
	rootPass, backendPass, casePass := false, false, false
	backendPrefix := testName + "/" + backend
	for _, event := range outcome.events {
		if event.Action == "skip" {
			return false, "conformance_test_skipped", "a required conformance test reported skip"
		}
		if event.Action == "fail" && (event.Test == "" || event.Test == testName || strings.HasPrefix(event.Test, testName+"/")) {
			return false, "conformance_test_failed", "go test reported a failed conformance test"
		}
		switch {
		case event.Test == testName && event.Action == "pass":
			rootPass = true
		case event.Test == backendPrefix && event.Action == "pass":
			backendPass = true
		case strings.HasPrefix(event.Test, backendPrefix+"/") && event.Action == "pass":
			casePass = true
		}
	}
	if outcome.exitCode != 0 {
		return false, "conformance_test_failed", fmt.Sprintf("go test exited %d", outcome.exitCode)
	}
	if !rootPass || !backendPass || !casePass {
		return false, "conformance_test_not_run", "passing root, backend, and case events are required; the leg may not have run"
	}
	return true, "", ""
}

// evaluateLegWithCaseEvidence combines the process-level leg evaluation with
// the case-evidence completeness check (round-3 Tests minor 1). evaluateLeg
// only required that SOME case passed; conformance.ValidateRawCaseEvents
// additionally requires that EVERY expected case passed exactly once for this
// backend, rejecting missing, unexpected, duplicate, or other-backend case
// evidence.
//
// The two checks live in one function so the wiring has teeth: a command-level
// test feeds an outcome whose process leg passed but whose case evidence is
// incomplete and asserts the combined evaluation fails. Deleting the
// case-evidence check from this function flips that test red.
func evaluateLegWithCaseEvidence(outcome legOutcome, backend string, suite conformance.Suite) (bool, string, string) {
	passed, code, message := evaluateLeg(outcome, backend)
	if !passed {
		return passed, code, message
	}
	if err := conformance.ValidateRawCaseEvents(outcome.rawEvents, testName, backend, suite); err != nil {
		return false, "case_evidence_incomplete", "case evidence incomplete: " + err.Error()
	}
	return true, "", ""
}

func suiteRequirements(suite conformance.Suite) []string {
	seen := make(map[string]struct{})
	for _, testCase := range suite.Cases {
		for _, requirement := range testCase.Requirements {
			seen[requirement] = struct{}{}
		}
	}
	requirements := make([]string, 0, len(seen))
	for requirement := range seen {
		requirements = append(requirements, requirement)
	}
	sort.Strings(requirements)
	return requirements
}

func repositoryRoot() (string, error) {
	directory, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if info, statErr := os.Stat(filepath.Join(directory, "go.mod")); statErr == nil && !info.IsDir() {
			return directory, nil
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return "", fmt.Errorf("could not locate repository go.mod from working directory")
		}
		directory = parent
	}
}

func redact(value, dsn string) string {
	if dsn != "" {
		value = strings.ReplaceAll(value, dsn, "[REDACTED_POSTGRES_DSN]")
	}
	return value
}

func redactJSONValue(value any, dsn string) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if text, ok := child.(string); ok {
				typed[key] = redact(text, dsn)
			} else {
				redactJSONValue(child, dsn)
			}
		}
	case []any:
		for index, child := range typed {
			if text, ok := child.(string); ok {
				typed[index] = redact(text, dsn)
			} else {
				redactJSONValue(child, dsn)
			}
		}
	}
}

func marshalResult(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`{"execution":"not_run","reason":"could not marshal raw leg result"}`)
	}
	return data
}

func emitSimple(stdout, stderr io.Writer, path, suiteName string, status summary.Status, code, message string, exitCode int) int {
	if strings.TrimSpace(suiteName) == "" {
		suiteName = "unknown"
	}
	envelope := summary.New(summary.KindConformance, suiteName, status)
	envelope.Error = &summary.Failure{Code: code, Message: message}
	if path == "" {
		data, err := summary.Marshal(envelope)
		if err == nil {
			_, err = fmt.Fprintln(stdout, string(data))
		}
		if err != nil {
			if _, printErr := fmt.Fprintln(stderr, err); printErr != nil {
				return 4
			}
			return 4
		}
	} else if err := summary.WriteFile(path, envelope); err != nil {
		if _, printErr := fmt.Fprintln(stderr, err); printErr != nil {
			return 4
		}
		return 4
	}
	return exitCode
}
