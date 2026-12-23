// Command clisuite runs CLI workflow suites (the e2e and security kinds) from
// conformance.SuiteManifest against both required database backends and writes
// the common verification envelope (implementation plan section 2: `make e2e
// SUITE=<name>` and `make security SUITE=<name>` for the CLI client slices,
// P2-011).
//
// It mirrors cmd/securitysuite's leg mechanics exactly — one `go test -json`
// subprocess per backend leg running the suite's TestCLISuite helper, raw
// event capture, and pass evaluation — and produces a workflow envelope whose
// backend legs carry real_backend/execution/exitCode evidence. It differs from
// cmd/securitysuite in one deliberate way: the envelope kind is taken from
// I18N_SUITE_KIND (which scripts/build/run-suite.sh sets from the make target)
// or the -kind flag, so one adapter serves both the e2e and security CLI
// workflow suites instead of hardcoding a single kind. Suite definitions stay
// in the conformance package so the same cases also run under plain
// `go test ./conformance`.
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
	helperEnv   = "I18N_CLISUITE_TEST_HELPER"
	backendEnv  = "I18N_CONFORMANCE_BACKEND"
	kindEnv     = "I18N_SUITE_KIND"
	testName    = "TestCLISuite"
	testCommand = "go test -json -count=1 -run ^TestCLISuite$ ./cmd/clisuite"
)

type testEvent struct {
	Action string `json:"Action"`
	Test   string `json:"Test"`
	Output string `json:"Output"`
}

// legResult is the per-backend evidence embedded in the envelope. The
// real_backend/execution/exitCode fields are the passed-evidence contract
// consumed by verification validation.
type legResult struct {
	RealBackend bool     `json:"real_backend"`
	Execution   string   `json:"execution"`
	Command     string   `json:"command,omitempty"`
	ExitCode    *int     `json:"exitCode,omitempty"`
	Cases       []string `json:"cases,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	RunError    string   `json:"runError,omitempty"`
}

type legOutcome struct {
	result    legResult
	events    []testEvent
	rawEvents []json.RawMessage
	exitCode  int
	parseErr  error
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// resolveKind picks the envelope kind from the -kind flag, then I18N_SUITE_KIND
// (set by run-suite.sh from the make target), then the e2e default. Only the
// workflow kinds this adapter serves are accepted.
func resolveKind(flagValue string) (summary.Kind, error) {
	value := strings.TrimSpace(flagValue)
	if value == "" {
		value = strings.TrimSpace(os.Getenv(kindEnv))
	}
	if value == "" {
		value = string(summary.KindE2E)
	}
	kind := summary.Kind(value)
	if kind != summary.KindE2E && kind != summary.KindSecurity {
		return summary.KindUnknown, fmt.Errorf("clisuite kind must be e2e or security, got %q", value)
	}
	return kind, nil
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	summaryResolution, err := conformance.ResolveSummaryFile(os.LookupEnv)
	if err != nil {
		return emitSimple(stdout, stderr, summary.KindE2E, "", "", summary.StatusFailed, configErrorCode(err), err.Error(), 1)
	}
	suiteResolution, err := conformance.ResolveSuiteSelector(os.LookupEnv)
	if err != nil {
		return emitSimple(stdout, stderr, summary.KindE2E, summaryResolution.Value, "", summary.StatusFailed, configErrorCode(err), err.Error(), 1)
	}
	goResolution, err := conformance.ResolveGoBinary(os.LookupEnv)
	if err != nil {
		return emitSimple(stdout, stderr, summary.KindE2E, summaryResolution.Value, suiteResolution.Value, summary.StatusFailed, configErrorCode(err), err.Error(), 1)
	}
	warnings := append(append(summaryResolution.Warnings, suiteResolution.Warnings...), goResolution.Warnings...)
	if err := conformance.WriteWarnings(stderr, warnings); err != nil {
		return emitSimple(stdout, stderr, summary.KindE2E, summaryResolution.Value, suiteResolution.Value, summary.StatusFailed, "console_write_failed", err.Error(), 1)
	}

	flags := flag.NewFlagSet("clisuite", flag.ContinueOnError)
	flags.SetOutput(stderr)
	suiteName := flags.String("suite", suiteResolution.Value, "suite name in conformance.SuiteManifest")
	summaryPath := flags.String("summary", summaryResolution.Value, "verification envelope output path")
	kindFlag := flags.String("kind", "", "verification envelope kind (e2e or security); defaults to I18N_SUITE_KIND")
	if err := flags.Parse(args); err != nil {
		return emitSimple(stdout, stderr, summary.KindE2E, *summaryPath, *suiteName, summary.StatusInvalidInvocation, "invalid_invocation", err.Error(), 2)
	}
	if flags.NArg() != 0 || strings.TrimSpace(*suiteName) == "" || strings.TrimSpace(*summaryPath) == "" {
		return emitSimple(stdout, stderr, summary.KindE2E, *summaryPath, *suiteName, summary.StatusInvalidInvocation, "invalid_invocation", "usage: clisuite -suite NAME -summary PATH [-kind KIND]", 2)
	}
	kind, err := resolveKind(*kindFlag)
	if err != nil {
		return emitSimple(stdout, stderr, summary.KindE2E, *summaryPath, *suiteName, summary.StatusInvalidInvocation, "invalid_invocation", err.Error(), 2)
	}

	suite, ok := conformance.LookupSuite(*suiteName)
	if !ok {
		return emitSimple(stdout, stderr, kind, *summaryPath, *suiteName, summary.StatusNotImplemented, "suite_not_implemented", fmt.Sprintf("CLI suite %q is not present in conformance.SuiteManifest", *suiteName), 3)
	}
	root, err := repositoryRoot()
	if err != nil {
		return emitSimple(stdout, stderr, kind, *summaryPath, *suiteName, summary.StatusFailed, "repository_root_not_found", err.Error(), 1)
	}

	envelope := summary.New(kind, *suiteName, summary.StatusFailed)
	envelope.StartedAt = time.Now().UTC()
	envelope.Requirements = suiteRequirements(suite)

	resolution, err := conformance.ResolvePostgreSQLDSN(os.LookupEnv)
	if err != nil {
		return emitSimple(stdout, stderr, kind, *summaryPath, *suiteName, summary.StatusFailed, configErrorCode(err), err.Error(), 1)
	}
	dsn := resolution.Value
	if err := conformance.WriteWarnings(stderr, resolution.Warnings); err != nil {
		return emitSimple(stdout, stderr, kind, *summaryPath, *suiteName, summary.StatusFailed, "console_write_failed", err.Error(), 1)
	}
	goBinary := goResolution.Value
	if goBinary == "" {
		goBinary = "go"
	}

	// Storage-backed CLI workflow suites run against both required backends
	// (implementation plan section 1 rule 5); a missing PostgreSQL DSN is a
	// failed leg, never a silent skip.
	allPassed := true
	var failedBackends []string
	for _, backend := range []string{"sqlite", "postgres"} {
		backendResult := summary.BackendResult{Backend: backend, Status: summary.StatusFailed}
		if backend == "postgres" && dsn == "" {
			backendResult.Result = marshalResult(legResult{
				RealBackend: false,
				Execution:   "not_run",
				Reason:      conformance.EnvConformancePostgresDSN + " is required; the PostgreSQL leg was not run",
			})
			backendResult.Error = &summary.Failure{Code: "postgres_dsn_required", Message: "postgres_dsn_required: set " + conformance.EnvConformancePostgresDSN}
		} else {
			outcome := executeLeg(ctx, root, *suiteName, backend, dsn, goBinary, stderr)
			passed, code, message := evaluateLegWithCaseEvidence(outcome, backend, suite)
			backendResult.Result = marshalResult(outcome.result)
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
		envelope.Result = marshalResult(map[string]any{
			"scope":         fmt.Sprintf("%s suite %q case evidence on both required backends (see conformance.SuiteManifest for the case catalog)", kind, *suiteName),
			"dual_backends": []string{"sqlite", "postgres"},
		})
		exitCode = 0
	} else {
		envelope.Error = &summary.Failure{Code: "cli_suite_failed", Message: "required CLI leg(s) failed or did not run: " + strings.Join(failedBackends, ", ")}
	}
	if err := summary.WriteFile(*summaryPath, envelope); err != nil {
		if _, printErr := fmt.Fprintln(stderr, err); printErr != nil {
			return 4
		}
		return 4
	}
	return exitCode
}

// executeLeg runs one backend leg in a subprocess and captures the raw go
// test JSON events.
func executeLeg(ctx context.Context, root, suiteName, backend, dsn, goBinary string, console io.Writer) legOutcome {
	command := exec.CommandContext(ctx, goBinary, "test", "-json", "-count=1", "-run", "^"+testName+"$", "./cmd/clisuite")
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

	rawEvents, events, parseErr := parseTestEvents(stdout.Bytes())
	for _, event := range events {
		if event.Output != "" {
			_, _ = fmt.Fprint(console, redact(event.Output, dsn))
		}
	}
	if text := redact(stderr.String(), dsn); text != "" {
		_, _ = fmt.Fprint(console, text)
	}

	result := legResult{
		RealBackend: true,
		Execution:   "ran",
		Command:     testCommand,
		ExitCode:    &exitCode,
		Cases:       passedCases(events, backend),
	}
	if runErr != nil {
		result.RunError = redact(runErr.Error(), dsn)
	}
	return legOutcome{result: result, events: events, rawEvents: rawEvents, exitCode: exitCode, parseErr: parseErr}
}

// helperEnvironment builds the leg environment: only the canonical harness
// names, with deprecated aliases stripped so the leg's own resolution cannot
// see conflicting values.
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
	return append(environment,
		helperEnv+"=1",
		conformance.EnvConformanceSuite+"="+suiteName,
		backendEnv+"="+backend,
		conformance.EnvBackends+"="+backend,
		conformance.EnvConformanceRequirePostgres+"=true",
		conformance.EnvConformancePostgresDSN+"="+backendDSN,
	)
}

// parseTestEvents decodes the raw go test JSON stream, returning both the raw
// events (for conformance.ValidateRawCaseEvents case-completeness enforcement)
// and the typed events (for console output and leg evaluation).
func parseTestEvents(data []byte) ([]json.RawMessage, []testEvent, error) {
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
		rawEvents = append(rawEvents, raw)
		events = append(events, event)
	}
	return rawEvents, events, nil
}

// passedCases returns the sorted case-level pass event names for the backend
// leg, without the root/backend prefixes.
func passedCases(events []testEvent, backend string) []string {
	prefix := testName + "/" + backend + "/"
	var cases []string
	for _, event := range events {
		if event.Action == "pass" && strings.HasPrefix(event.Test, prefix) {
			cases = append(cases, strings.TrimPrefix(event.Test, prefix))
		}
	}
	sort.Strings(cases)
	return cases
}

// evaluateLeg requires a clean exit plus passing root, backend, and at least
// one case event; any skip or failure fails the leg.
func evaluateLeg(outcome legOutcome, backend string) (bool, string, string) {
	if outcome.parseErr != nil {
		return false, "invalid_test_output", "could not decode raw go test output: " + outcome.parseErr.Error()
	}
	rootPass, backendPass, casePass := false, false, false
	backendPrefix := testName + "/" + backend
	for _, event := range outcome.events {
		if event.Action == "skip" {
			return false, "cli_test_skipped", "a required CLI test reported skip"
		}
		if event.Action == "fail" && (event.Test == "" || event.Test == testName || strings.HasPrefix(event.Test, testName+"/")) {
			return false, "cli_test_failed", "go test reported a failed CLI test"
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
		return false, "cli_test_failed", fmt.Sprintf("go test exited %d", outcome.exitCode)
	}
	if !rootPass || !backendPass || !casePass {
		return false, "cli_test_not_run", "passing root, backend, and case events are required; the leg may not have run"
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

func marshalResult(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`{"execution":"not_run","reason":"could not marshal leg result"}`)
	}
	return data
}

func configErrorCode(err error) string {
	var configErr *conformance.ConfigError
	if errors.As(err, &configErr) {
		return configErr.Code
	}
	return "invalid_harness_configuration"
}

func emitSimple(stdout, stderr io.Writer, kind summary.Kind, path, suiteName string, status summary.Status, code, message string, exitCode int) int {
	if strings.TrimSpace(suiteName) == "" {
		suiteName = "unknown"
	}
	envelope := summary.New(kind, suiteName, status)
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
