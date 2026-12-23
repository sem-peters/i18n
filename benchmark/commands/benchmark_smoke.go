package commands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/datasetadapter"
	"github.com/sempeters/i18n/benchmark/runner"
	"github.com/sempeters/i18n/benchmark/smoke"
)

type benchmarkSmokeReport struct {
	Suite                 string               `json:"suite"`
	RequirementIDs        []string             `json:"requirement_ids"`
	RequirementIDsBySuite map[string][]string  `json:"requirement_ids_by_suite"`
	Mode                  string               `json:"mode"`
	Status                string               `json:"status"`
	StatusScope           string               `json:"status_scope"`
	Synthetic             bool                 `json:"synthetic"`
	AcceptanceEligible    bool                 `json:"acceptance_eligible"`
	PerformanceStatus     string               `json:"performance_status"`
	WorkDir               string               `json:"work_dir"`
	Backends              []backendSmokeReport `json:"backends"`
	RawArtifacts          []fileEvidence       `json:"raw_artifacts"`
	Limitations           []string             `json:"limitations,omitempty"`
}

type backendSmokeReport struct {
	Backend           string                                  `json:"backend"`
	IntegrationStatus string                                  `json:"integration_status"`
	Status            string                                  `json:"status"`
	Dataset           *dataset.ValidationSummary              `json:"dataset,omitempty"`
	ReadView          *dataset.NamespaceReadViewValidation    `json:"read_view,omitempty"`
	Precompute        *datasetadapter.PrecomputeEvidence      `json:"precompute,omitempty"`
	Sustained         *runner.SustainedSummary                `json:"sustained,omitempty"`
	ColdExport        *runner.ColdExportSummary               `json:"cold_export,omitempty"`
	LargeOperations   map[string]runner.LargeOperationSummary `json:"large_operations,omitempty"`
	Memory            memorySmokeReport                       `json:"memory"`
	RawArtifacts      []fileEvidence                          `json:"raw_artifacts"`
}

func runBenchmarkSmoke(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("benchmark_smoke", flag.ContinueOnError)
	flags.SetOutput(stderr)
	output := flags.String("output", "", "also write the JSON report to this path")
	workParent := flags.String("work-dir", "", "parent directory for preserved raw artifacts; a unique run directory is created")
	backendList := flags.String("backends", "sqlite,postgres", "comma-separated synthetic adapter legs (sqlite,postgres)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		return 2, err
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected benchmark_smoke arguments: %v", flags.Args())
	}
	backends, err := parseSmokeBackends(*backendList)
	if err != nil {
		return 2, err
	}
	parent := *workParent
	if parent == "" {
		parent = os.TempDir()
	}
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return 1, err
	}
	workDir, err := os.MkdirTemp(parent, "i18n-benchmark-smoke-")
	if err != nil {
		return 1, fmt.Errorf("create benchmark smoke work directory: %w", err)
	}
	report := benchmarkSmokeReport{
		Suite: "benchmark_smoke", RequirementIDs: smokeRequirementUnion(), RequirementIDsBySuite: smokeRequirementTraceability(),
		Mode: runnerModeSmoke, StatusScope: "smoke-mechanics-only-not-reference-acceptance",
		Synthetic: true, AcceptanceEligible: false, PerformanceStatus: "not_measured",
		WorkDir: workDir,
		Limitations: []string{
			"All target, realtime, storage, reset, compaction, and memory adapters are synthetic smoke doubles; this is not a SQLite or PostgreSQL performance run.",
			"No reference acceptance threshold is evaluated and no performance pass is claimed. Real product/storage/server/cgroup integrations remain required.",
			"Benchmark-owned JSON is not product CJSONv1; structured product-schema and actual streamed response evidence remain required.",
			"Cold resets do not restart a service/database, large-operation events are non-durable, and compaction is only a smoke file rewrite.",
		},
	}
	allValid := true
	for _, backend := range backends {
		leg, err := runBackendSmoke(ctx, backend, workDir)
		if err != nil {
			return 1, fmt.Errorf("%s smoke failed (raw artifacts preserved in %s): %w", backend, workDir, err)
		}
		if leg.Status != "mechanics_valid" {
			allValid = false
		}
		report.Backends = append(report.Backends, leg)
		report.RawArtifacts = append(report.RawArtifacts, leg.RawArtifacts...)
	}
	report.Status = "invalid"
	exitCode := 1
	if allValid {
		report.Status = "mechanics_valid"
		exitCode = 0
	}
	if err := writeJSON(stdout, *output, report); err != nil {
		return 1, err
	}
	return exitCode, nil
}

func runBackendSmoke(ctx context.Context, backend, workDir string) (backendSmokeReport, error) {
	leg := backendSmokeReport{
		Backend: backend, IntegrationStatus: "synthetic-adapter-only-not-a-backend-benchmark", Status: "invalid",
		LargeOperations: make(map[string]runner.LargeOperationSummary),
	}
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		return leg, err
	}
	validation, err := generator.Validate(ctx)
	if err != nil {
		return leg, err
	}
	if !validation.Valid {
		return leg, errors.New("smoke dataset validation failed")
	}
	readView, err := dataset.ValidateBenchmarkNamespaceReadView(ctx, generator, 0, 0, 0)
	if err != nil {
		return leg, err
	}
	if !readView.Valid {
		return leg, fmt.Errorf("smoke read-view validation failed: %v", readView.Errors)
	}
	leg.Dataset = &validation
	leg.ReadView = &readView
	factory, err := datasetadapter.NewFactory(datasetadapter.FactoryConfig{
		Generator: generator, Validation: validation, Mode: runner.ModeSmoke,
		Hasher: datasetadapter.BenchmarkHasher{},
		IDs:    datasetadapter.SyntheticIDGenerator{Seed: validation.ContentFingerprint},
	})
	if err != nil {
		return leg, err
	}
	precompute, err := factory.Precompute(ctx)
	if err != nil {
		return leg, err
	}
	leg.Precompute = &precompute
	shape := generator.Shape()
	if precompute.NamespaceHashes != int(shape.NamespaceFetches()) || precompute.EnvironmentHashes != shape.Applications*shape.Environments {
		return leg, fmt.Errorf("incomplete request-hash precompute: %+v", precompute)
	}
	hub := smoke.NewHub()
	target, err := smoke.NewTarget(generator, backend, factory.DatasetIdentity(), hub)
	if err != nil {
		return leg, err
	}

	sustainedValid, err := runSustainedSmokeLeg(ctx, backend, workDir, target, factory, hub, &leg)
	if err != nil {
		return leg, err
	}
	coldValid, err := runColdSmokeLeg(ctx, backend, workDir, target, factory, &leg)
	if err != nil {
		return leg, err
	}
	largeValid, err := runLargeSmokeLegs(ctx, backend, workDir, generator, factory, target, &leg)
	if err != nil {
		return leg, err
	}
	leg.Memory, err = runMemorySmoke(ctx, backend, workDir)
	if err != nil {
		return leg, fmt.Errorf("memory smoke: %w", err)
	}
	leg.RawArtifacts = append(leg.RawArtifacts, leg.Memory.LoadRawFile, leg.Memory.IdleRawFile)
	if sustainedValid && coldValid && largeValid && leg.Memory.Status == "valid" {
		leg.Status = "mechanics_valid"
	}
	return leg, nil
}

func runSustainedSmokeLeg(ctx context.Context, backend, workDir string, target *smoke.Target, factory *datasetadapter.Factory, hub *smoke.Hub, leg *backendSmokeReport) (bool, error) {
	rawPath := filepath.Join(workDir, backend+"-sustained.ndjson")
	wsPath := filepath.Join(workDir, backend+"-sustained-websockets.ndjson")
	rawFile, err := createRawArtifact(rawPath)
	if err != nil {
		return false, err
	}
	wsFile, err := createRawArtifact(wsPath)
	if err != nil {
		_ = rawFile.Close()
		return false, err
	}
	cfg := runner.SmokeSustainedConfig()
	cfg.Backend = backend
	cfg.Duration = 40 * time.Millisecond
	cfg.Interval = 20 * time.Millisecond
	cfg.RawSamples = rawFile
	cfg.RawWebSocketEvents = wsFile
	summary, runErr := runner.RunSustained(ctx, cfg, target, factory, hub)
	rawEvidence, rawErr := finishRawArtifact(rawFile, rawPath, summary.RawSamples.SHA256)
	wsEvidence, wsErr := finishRawArtifact(wsFile, wsPath, summary.WebSockets.RawEvents.SHA256)
	if runErr != nil || rawErr != nil || wsErr != nil {
		return false, errors.Join(runErr, rawErr, wsErr)
	}
	leg.Sustained = &summary
	leg.RawArtifacts = append(leg.RawArtifacts, rawEvidence, wsEvidence)
	intervals := int(cfg.Duration / cfg.Interval)
	expectedOperations := intervals * cfg.RequestsPerInterval
	expectedEvents := int64(intervals * cfg.SingleValueWrites * cfg.WebSocketClients)
	ns := summary.Operations[string(runner.OperationNamespaceRead)]
	valid := summary.TotalOffered == int64(expectedOperations) && summary.TotalCompleted == int64(expectedOperations) &&
		summary.TotalErrors == 0 && summary.TotalContractErrors == 0 && summary.OfferedLoadMaintained &&
		summary.RawSamples.Records == uint64(expectedOperations) && ns.LatencySamples == intervals*cfg.NamespaceReads &&
		ns.KernelTimingSamples == 0 && ns.FallbackTimingSamples == ns.LatencySamples &&
		summary.WebSockets.ConnectedClients == cfg.WebSocketClients && summary.WebSockets.AuthorizedClients == cfg.WebSocketClients &&
		summary.WebSockets.ConnectionErrors == 0 && summary.WebSockets.ReceiveErrors == 0 &&
		summary.WebSockets.ExpectedEvents == expectedEvents && summary.WebSockets.ReceivedEvents == expectedEvents &&
		summary.WebSockets.SequenceGaps == 0 && summary.WebSockets.DuplicateEvents == 0 && summary.WebSockets.OutOfOrderEvents == 0 &&
		summary.Synthetic && !summary.AcceptanceEligible && summary.PerformanceStatus == "not_measured" &&
		hub.ValidateHubEmpty() == nil
	return valid, nil
}

func runColdSmokeLeg(ctx context.Context, backend, workDir string, target *smoke.Target, factory *datasetadapter.Factory, leg *backendSmokeReport) (bool, error) {
	path := filepath.Join(workDir, backend+"-cold-export.ndjson")
	file, err := createRawArtifact(path)
	if err != nil {
		return false, err
	}
	cfg := runner.SmokeColdExportConfig()
	cfg.Backend = backend
	cfg.RawSamples = file
	summary, runErr := runner.RunColdExports(ctx, cfg, target, factory, target)
	evidence, evidenceErr := finishRawArtifact(file, path, summary.RawSamples.SHA256)
	if runErr != nil || evidenceErr != nil {
		return false, errors.Join(runErr, evidenceErr)
	}
	leg.ColdExport = &summary
	leg.RawArtifacts = append(leg.RawArtifacts, evidence)
	valid := summary.RunsAttempted == 10 && summary.RunsIncluded == 10 && summary.P95Rank == 10 &&
		len(summary.SortedDurationsNanos) == 10 && summary.P95Nanos == summary.SortedDurationsNanos[9] &&
		summary.RawSamples.Records == 10 && summary.Synthetic && !summary.AcceptanceEligible && summary.PerformanceStatus == "not_measured"
	return valid, nil
}

func runLargeSmokeLegs(ctx context.Context, backend, workDir string, generator *dataset.Generator, factory *datasetadapter.Factory, target *smoke.Target, leg *backendSmokeReport) (bool, error) {
	allValid := true
	shape := generator.Shape()
	for _, operation := range []runner.LargeOperation{runner.LargeOperationCopy, runner.LargeOperationExactReplace, runner.LargeOperationAutoTranslation} {
		cfg, err := runner.SmokeLargeOperationConfig(operation)
		if err != nil {
			return false, err
		}
		cfg.Backend = backend
		cfg.ExpectedValues = shape.ValuesPerApplicationEnvironment()
		if operation == runner.LargeOperationAutoTranslation {
			cfg.ExpectedValues = int64(shape.KeysPerNamespace * (shape.Locales - 1))
		}
		path := filepath.Join(workDir, backend+"-large-"+string(operation)+".ndjson")
		file, err := createRawArtifact(path)
		if err != nil {
			return false, err
		}
		cfg.RawSamples = file
		adapter, err := smoke.NewLargeAdapter(generator, filepath.Join(workDir, backend+"-large-"+string(operation)+"-files"))
		if err != nil {
			_ = file.Close()
			return false, err
		}
		requests := smoke.LargeRequests{Requests: factory, IDs: datasetadapter.SyntheticIDGenerator{Seed: factory.DatasetIdentity().ContentSHA256 + ":" + string(operation)}}
		identity, err := target.BenchmarkIdentity(ctx)
		if err != nil {
			_ = file.Close()
			return false, err
		}
		summary, runErr := runner.RunLargeOperation(ctx, cfg, adapter, requests, identity)
		evidence, evidenceErr := finishRawArtifact(file, path, summary.RawSamples.SHA256)
		if runErr != nil || evidenceErr != nil {
			return false, errors.Join(runErr, evidenceErr)
		}
		leg.LargeOperations[string(operation)] = summary
		leg.RawArtifacts = append(leg.RawArtifacts, evidence)
		valid := summary.RunsAttempted == 10 && len(summary.ApplyWallDurationsNanos) == 10 && summary.ApplyWallP95Rank == 10 &&
			summary.WriteLockSamples == 10 && summary.WriteLockP95Rank == 10 && summary.TemporaryStorageSamples == 10 &&
			summary.DatabaseSizeSamples == 10 && summary.AtomicityVerifiedRuns == 10 && summary.RawSamples.Records == 10 &&
			summary.Synthetic && !summary.AcceptanceEligible && summary.PerformanceStatus == "not_measured"
		if operation != runner.LargeOperationAutoTranslation && summary.ValidEventRuns != 0 {
			// The smoke double is deliberately non-durable; a valid durable event
			// count here would indicate mislabeled evidence.
			valid = false
		}
		allValid = allValid && valid
	}
	return allValid, nil
}

func createRawArtifact(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create raw artifact %q: %w", path, err)
	}
	return file, nil
}

func finishRawArtifact(file *os.File, path, expectedSHA256 string) (fileEvidence, error) {
	if err := file.Close(); err != nil {
		return fileEvidence{}, fmt.Errorf("close raw artifact %q: %w", path, err)
	}
	return evidenceForFile(path, expectedSHA256)
}

func evidenceForFile(path, expectedSHA256 string) (evidence fileEvidence, retErr error) {
	file, err := os.Open(path)
	if err != nil {
		return fileEvidence{}, err
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return fileEvidence{}, err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return fileEvidence{}, err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if expectedSHA256 != "" && digest != expectedSHA256 {
		return fileEvidence{}, fmt.Errorf("raw artifact %q SHA-256 %s does not match runner digest %s", path, digest, expectedSHA256)
	}
	return fileEvidence{Path: path, Bytes: info.Size(), SHA256: digest}, nil
}

func smokeRequirementTraceability() map[string][]string {
	return map[string][]string{
		"sustained_mixed_load":          {"PERF-002", "PERF-004", "PERF-005", "SEC-004"},
		"cold_full_environment_export":  {"PERF-003", "PERF-005", "API-003"},
		"large_atomic_copy":             runner.LargeOperationRequirementIDs(runner.LargeOperationCopy),
		"large_atomic_exact_replace":    runner.LargeOperationRequirementIDs(runner.LargeOperationExactReplace),
		"large_atomic_auto_translation": runner.LargeOperationRequirementIDs(runner.LargeOperationAutoTranslation),
	}
}

func smokeRequirementUnion() []string {
	unique := make(map[string]struct{})
	for _, requirements := range smokeRequirementTraceability() {
		for _, requirement := range requirements {
			unique[requirement] = struct{}{}
		}
	}
	result := make([]string, 0, len(unique))
	for requirement := range unique {
		result = append(result, requirement)
	}
	sort.Strings(result)
	return result
}

func parseSmokeBackends(value string) ([]string, error) {
	seen := make(map[string]bool)
	var backends []string
	for _, item := range strings.Split(value, ",") {
		backend := strings.TrimSpace(item)
		if backend != "sqlite" && backend != "postgres" {
			return nil, fmt.Errorf("unsupported smoke backend %q", backend)
		}
		if seen[backend] {
			return nil, fmt.Errorf("duplicate smoke backend %q", backend)
		}
		seen[backend] = true
		backends = append(backends, backend)
	}
	if len(backends) == 0 {
		return nil, errors.New("at least one smoke backend is required")
	}
	return backends, nil
}
