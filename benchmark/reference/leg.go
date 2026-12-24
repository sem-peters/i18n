package reference

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/memory"
	"github.com/sempeters/i18n/benchmark/runner"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// LegShape describes the loaded scope of one leg. The reference shape is one
// reference application with the complete profile structure; the smoke shape
// is a small prefix used only for developer mechanics dry-runs (never
// acceptance evidence).
type LegShape struct {
	Name             string
	Reference        bool
	Generator        *dataset.Generator
	AppIndex         int
	SourceEnvIndex   int
	TargetEnvIndex   int
	AppSlug          string
	SourceSlug       string
	TargetSlug       string
	Locales          []string
	NamespaceSlugs   []string
	EnvironmentSlugs []string
	ValueCount       int64
	KeyCount         int64
}

// ReferenceLegShape derives the reference leg scope from the verified profile
// and the reference generator.
func ReferenceLegShape(generator *dataset.Generator, profile ProfileIdentity) LegShape {
	shape := generator.Shape()
	namespaceSlugs := make([]string, 0, profile.NamespaceCount)
	for i := 0; i < profile.NamespaceCount; i++ {
		namespaceSlugs = append(namespaceSlugs, fmt.Sprintf("ns%03d", i))
	}
	return LegShape{
		Name:             "reference",
		Reference:        true,
		Generator:        generator,
		AppIndex:         ApplicationIndex,
		SourceEnvIndex:   SourceEnvironmentIndex,
		TargetEnvIndex:   TargetEnvironmentIndex,
		AppSlug:          ApplicationSlug,
		SourceSlug:       profile.Environments[SourceEnvironmentIndex],
		TargetSlug:       profile.Environments[TargetEnvironmentIndex],
		Locales:          append([]string(nil), profile.Locales...),
		NamespaceSlugs:   namespaceSlugs,
		EnvironmentSlugs: append([]string(nil), profile.Environments...),
		ValueCount:       shape.ValuesPerApplicationEnvironment(),
		KeyCount:         shape.KeysPerApplicationEnvironment(),
	}
}

// SmokeLegShape derives a small developer dry-run scope from the smoke
// generator. Smoke legs are mechanics evidence only, never acceptance.
func SmokeLegShape(generator *dataset.Generator) LegShape {
	shape := generator.Shape()
	envs := shape.EnvironmentSlugs()
	locales := shape.LocaleSlugs()
	namespaces := shape.NamespaceSlugs()
	return LegShape{
		Name:             "smoke",
		Reference:        false,
		Generator:        generator,
		AppIndex:         0,
		SourceEnvIndex:   0,
		TargetEnvIndex:   1,
		AppSlug:          shape.ApplicationSlug(0),
		SourceSlug:       envs[0],
		TargetSlug:       envs[1],
		Locales:          locales,
		NamespaceSlugs:   namespaces,
		EnvironmentSlugs: envs,
		ValueCount:       shape.ValuesPerApplicationEnvironment(),
		KeyCount:         shape.KeysPerApplicationEnvironment(),
	}
}

// LegConfig configures one backend leg run.
type LegConfig struct {
	Suite            string
	Backend          string // "sqlite" | "postgres"
	Op               runner.LargeOperation
	RootDir          string
	LegDir           string
	CacheDir         string
	ArtifactDir      string
	ProfilePath      string
	CatalogPath      string
	PostgresAdminDSN string
	AppCgroupPath    string
	DBCgroupPath     string
	ServerVersion    string
	Node             string
	Shape            LegShape
	Profile          ProfileIdentity
	Evidence         DatasetEvidence
	Identity         runner.Identity
	Hardware         HardwareIdentity
	SkipIdle         bool // developer dry-runs only; reference legs must not skip
	SkipMemory       bool // developer dry-runs only; reference legs must not skip
}

// RunLeg executes one complete backend leg: initial load, snapshot, fresh
// desired-state database, three disposable warm-ups, ten measured runs through
// the real apply flow, PERF-004 memory evaluations, target evaluation, and the
// leg report.
func RunLeg(ctx context.Context, cfg LegConfig) (LegReport, error) {
	report := LegReport{
		Backend:           cfg.Backend,
		Status:            "invalid",
		IntegrationStatus: "real-product-apply-flow-" + cfg.Backend + " (P4-006/P4-007 service flows over production migrations)",
		RealBackend:       true,
		Synthetic:         !cfg.Shape.Reference,
		PerformanceStatus: "measured",
		Identity:          cfg.Identity,
		Hardware:          cfg.Hardware,
		Dataset: datasetEvidenceRoot{
			CacheHit:            cfg.Evidence.CacheHit,
			CachePath:           cfg.Evidence.CachePath,
			ContentFingerprint:  cfg.Evidence.ContentFingerprint,
			ProfileFingerprint:  cfg.Evidence.ProfileFingerprint,
			ScanDurationNanos:   cfg.Evidence.ScanDurationNanos,
			TotalValues:         cfg.Evidence.Validation.TotalValues,
			ValidationComplete:  cfg.Evidence.Validation.Complete,
			ValidationValid:     cfg.Evidence.Validation.Valid,
			ProfileScanComplete: cfg.Evidence.ProfileVerification.ContentScanCompleted,
			ProfileValid:        cfg.Evidence.ProfileVerification.Valid,
			GeneratorSchema:     dataset.GeneratorSchemaVersion,
			Seed:                cfg.Profile.Seed,
		},
		Shape: shapeEvidence{
			Name:             cfg.Shape.Name,
			Reference:        cfg.Shape.Reference,
			Application:      cfg.Shape.AppSlug,
			SourceEnv:        cfg.Shape.SourceSlug,
			TargetEnv:        cfg.Shape.TargetSlug,
			Locales:          len(cfg.Shape.Locales),
			Namespaces:       len(cfg.Shape.NamespaceSlugs),
			KeysPerNamespace: int(cfg.Shape.KeyCount / int64(len(cfg.Shape.NamespaceSlugs))),
			Environments:     cfg.Shape.EnvironmentSlugs,
			ValuesPerEnv:     cfg.Shape.ValueCount,
			Note:             "one environment is one operation's scope (profile shape); the target starts empty and receives the full 200,000-value mirror/desired state",
		},
	}
	if !cfg.Shape.Reference {
		report.Limitations = append(report.Limitations, "developer smoke dry-run: small shape, synthetic identity, no acceptance claim")
	}

	legStart := time.Now().UTC()

	// Memory boundaries are validated before any work so a misconfigured leg
	// fails fast and honestly. The paths are resolved once here and used
	// everywhere (load window, idle sampler, published report): the cgroup
	// reader resolves symlinks internally and returns the resolved paths in
	// every sample component, so the collection boundaries must be the same
	// resolved paths or the evaluation's component check would mismatch.
	var boundaries []memory.Boundary
	var loadWin *loadWindow
	appCgroupPath, dbCgroupPath := cfg.AppCgroupPath, cfg.DBCgroupPath
	if !cfg.SkipMemory {
		var err error
		boundaries, err = memory.ApplicationDatabaseBoundaries(cfg.AppCgroupPath, cfg.DBCgroupPath)
		if err != nil {
			return report, fmt.Errorf("reference: memory boundaries: %w", err)
		}
		for i := range boundaries {
			resolved, err := filepath.EvalSymlinks(boundaries[i].CgroupPath)
			if err != nil {
				return report, fmt.Errorf("reference: resolve %s cgroup boundary %q: %w", boundaries[i].Component, boundaries[i].CgroupPath, err)
			}
			boundaries[i].CgroupPath = resolved
		}
		appCgroupPath = boundaries[0].CgroupPath
		dbCgroupPath = boundaries[1].CgroupPath
		// Probe both boundaries with one synchronous read before any work so
		// an unreadable or misconfigured cgroup fails within seconds instead
		// of after a multi-hour leg. Component read failures travel inside the
		// reading, so they are checked explicitly here.
		probe, err := memory.NewCgroupReader().Read(ctx, boundaries)
		if err != nil {
			return report, fmt.Errorf("reference: memory boundary probe: %w", err)
		}
		for _, component := range probe.Components {
			if component.Err != nil {
				return report, fmt.Errorf("reference: memory boundary probe read %s %q: %w", component.Component, component.CgroupPath, component.Err)
			}
		}
		loadWin = startLoadWindow(ctx, memory.NewCgroupReader(), boundaries, legStart)
	}

	ops, err := newBackendOps(cfg)
	if err != nil {
		return report, err
	}
	legCtx := &LegContext{
		Ops:         ops,
		CatalogPath: cfg.CatalogPath,
		TargetSlug:  cfg.Shape.TargetSlug,
		SourceSlug:  cfg.Shape.SourceSlug,
		Hooks:       &lockHooks{},
		TempDirScan: cfg.LegDir,
		payloads:    &payloadCache{shape: cfg.Shape},
	}
	legCtx.Shape = cfg.Shape

	fail := func(err error) (LegReport, error) {
		report.Error = err.Error()
		report.Blockers = append(report.Blockers, "leg technical failure: "+err.Error())
		return report, err
	}

	// ---- initial load + snapshot ----
	if err := ops.PrepareInitial(ctx); err != nil {
		return fail(err)
	}
	initial, err := ops.OpenInitial(ctx)
	if err != nil {
		return fail(err)
	}
	initialFixture, err := NewFixture(initial, FixtureOptions{LanguageCatalogPath: cfg.CatalogPath})
	if err != nil {
		return fail(err)
	}
	if err := initialFixture.SetupStructure(ctx, cfg.Shape); err != nil {
		return fail(err)
	}
	loaded, err := LoadEnvironment(ctx, initialFixture.Translations, cfg.Shape.Generator, initialFixture.Application.ID, cfg.Shape.AppIndex, cfg.Shape.SourceEnvIndex)
	if err != nil {
		return fail(err)
	}
	if loaded != cfg.Shape.ValueCount {
		return fail(fmt.Errorf("reference: loaded %d source values, want %d", loaded, cfg.Shape.ValueCount))
	}
	report.Shape.LoadedValues = loaded
	if err := ops.Snapshot(ctx); err != nil {
		return fail(err)
	}

	// ---- fresh desired-state database (built once, verified per run) ----
	// The fresh database must carry the complete post-operation desired state
	// so the post-compaction size comparison is equivalent: the source
	// environment's content (present in both post-operation states) plus the
	// target environment's desired content — for a copy that is the SOURCE
	// content mirrored into the target environment (the post-copy state), for
	// an exact replace the target environment's own generated content.
	freshLoad := func(ctx context.Context, handle *contract.Handle) error {
		freshFixture, err := NewFixture(handle, FixtureOptions{LanguageCatalogPath: cfg.CatalogPath})
		if err != nil {
			return err
		}
		if err := freshFixture.SetupStructure(ctx, cfg.Shape); err != nil {
			return err
		}
		if _, err := LoadEnvironmentInto(ctx, freshFixture.Translations, cfg.Shape.Generator, freshFixture.Application.ID, cfg.Shape.AppIndex, cfg.Shape.SourceEnvIndex, cfg.Shape.SourceEnvIndex); err != nil {
			return err
		}
		contentEnvIndex := cfg.Shape.TargetEnvIndex
		if cfg.Op == runner.LargeOperationCopy {
			contentEnvIndex = cfg.Shape.SourceEnvIndex
		}
		n, err := LoadEnvironmentInto(ctx, freshFixture.Translations, cfg.Shape.Generator, freshFixture.Application.ID, cfg.Shape.AppIndex, contentEnvIndex, cfg.Shape.TargetEnvIndex)
		if err != nil {
			return err
		}
		if n != cfg.Shape.ValueCount {
			return fmt.Errorf("reference: fresh target load %d values, want %d", n, cfg.Shape.ValueCount)
		}
		return nil
	}
	if err := ops.BuildFresh(ctx, freshLoad); err != nil {
		return fail(err)
	}

	// ---- adapter + request factory ----
	adapter := NewAdapter(cfg.Op, legCtx, cfg.Profile, cfg.Evidence)
	ulids := NewULIDGenerator()
	factory := &RequestFactory{Adapter: adapter, ULIDs: ulids, Identity: cfg.Identity}

	// ---- three disposable warm-ups (profile largeOperationDisposableWarmups) ----
	warmups := warmupEvidence{Note: "three disposable restore+preview+apply cycles before the measured runs (profile largeOperationDisposableWarmups=3); measurements discarded"}
	for w := 1; w <= 3; w++ {
		req, err := factory.NewLargeOperationRequest(ctx, cfg.Op, 1000+w)
		if err != nil {
			return fail(err)
		}
		prep, err := adapter.PrepareRun(ctx, req)
		if err != nil {
			return fail(fmt.Errorf("reference: warmup %d prepare: %w", w, err))
		}
		wallStart := time.Now()
		if _, err := adapter.Apply(ctx, req); err != nil {
			return fail(fmt.Errorf("reference: warmup %d apply: %w", w, err))
		}
		warmups.Completed++
		warmups.WallNanos = append(warmups.WallNanos, time.Since(wallStart).Nanoseconds())
		warmups.InitialStateRestored = append(warmups.InitialStateRestored, prep.InitialStateRestored)
		if err := ops.CloseWork(ctx); err != nil {
			return fail(err)
		}
	}
	report.Warmups = warmups

	// ---- ten measured runs through the runner ----
	rawRel := filepath.Join("artifacts", cfg.Backend, "raw-runs.ndjson")
	rawPath := filepath.Join(cfg.ArtifactDir, rawRel)
	if err := os.MkdirAll(filepath.Dir(rawPath), 0o700); err != nil {
		return fail(err)
	}
	rawFile, err := os.OpenFile(rawPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fail(err)
	}
	var runCfg runner.LargeOperationConfig
	if cfg.Shape.Reference {
		runCfg, err = runner.ReferenceLargeOperationConfig(cfg.Op)
	} else {
		runCfg, err = runner.SmokeLargeOperationConfig(cfg.Op)
		runCfg.ExpectedValues = cfg.Shape.ValueCount
	}
	if err != nil {
		_ = rawFile.Close()
		return fail(err)
	}
	runCfg.Backend = cfg.Backend
	runCfg.RawSamples = rawFile
	summary, runErr := runner.RunLargeOperation(ctx, runCfg, adapter, factory, cfg.Identity)
	if err := rawFile.Close(); err != nil {
		return fail(err)
	}
	workDone := time.Now().UTC()

	// ---- memory evaluations ----
	var loadEval memory.LoadEvaluation
	var idleEval memory.IdleEvaluation
	var loadRawRef, idleRawRef *artifactRef
	var memoryNote string
	if !cfg.SkipMemory {
		loadCollection := loadWin.stop(boundaries, legStart)
		if len(loadCollection.Samples) == 0 {
			// The work phase ended before the first one-second sample slot.
			// This is only reachable for tiny developer dry-run shapes (the
			// reference work phase runs for minutes); record an explicit
			// not-eligible evaluation with the reason instead of a technical
			// error, so the dry-run report stays honest and readable.
			loadEval = memory.LoadEvaluation{Evidence: memory.Evidence{
				Status:     memory.StatusNotEligible,
				Eligible:   false,
				Passed:     false,
				Provenance: memory.ProvenanceActual,
				Reasons:    []string{"the work phase ended before the first one-second load sample slot; no load memory samples were collected"},
			}}
		} else {
			loadEval, err = memory.EvaluateLoad(loadCollection)
			if err != nil {
				return fail(fmt.Errorf("reference: evaluate load memory: %w", err))
			}
		}
		loadRawPath := filepath.Join(cfg.ArtifactDir, "artifacts", cfg.Backend, "memory-load.json")
		loadRef, err := writeJSONArtifact(loadRawPath, loadCollection)
		if err != nil {
			return fail(err)
		}
		loadRawRef = &loadRef
		if !cfg.SkipIdle {
			idleCollection, idleAttempts, err := collectIdle(ctx, appCgroupPath, dbCgroupPath)
			for _, attempt := range idleAttempts {
				note, marshalErr := json.Marshal(attempt)
				if marshalErr != nil {
					return fail(fmt.Errorf("reference: marshal idle attempt: %w", marshalErr))
				}
				// Every attempt — published and retracted — is published in the
				// leg report limitations (ADR-0059 D-05).
				report.Limitations = append(report.Limitations, "PERF-004 idle collection attempt "+string(note))
			}
			if err != nil {
				return fail(fmt.Errorf("reference: idle memory collection: %w", err))
			}
			idleEval, err = memory.EvaluateIdle(idleCollection)
			if err != nil {
				return fail(fmt.Errorf("reference: evaluate idle memory: %w", err))
			}
			idleRawPath := filepath.Join(cfg.ArtifactDir, "artifacts", cfg.Backend, "memory-idle.json")
			idleRef, err := writeJSONArtifact(idleRawPath, idleCollection)
			if err != nil {
				return fail(err)
			}
			idleRawRef = &idleRef
		} else {
			memoryNote = "idle collection skipped (developer dry-run only)"
		}
	} else {
		memoryNote = "memory sampling skipped (developer dry-run only)"
	}

	// ---- raw artifact references ----
	rawRef, err := artifactRefFor(rawPath)
	if err != nil {
		return fail(err)
	}
	if rawRef.SHA256 != summary.RawSamples.SHA256 {
		return fail(fmt.Errorf("reference: raw runs artifact hash %s does not match runner digest %s", rawRef.SHA256, summary.RawSamples.SHA256))
	}

	// ---- target evaluation ----
	targets, blockers := evaluateTargets(cfg, summary, loadEval, idleEval, workDone.Sub(legStart))
	postCompactOK := countPostCompactOK(adapter)

	allPass := len(blockers) == 0
	report.Result = LegResult{
		RawSamples:               summary.RawSamples,
		OperationsCompleted:      summary.RunsAttempted,
		P95Nanos:                 summary.ApplyWallP95Nanos,
		RunsCompleted:            summary.RunsAttempted,
		ApplyWallDurationsNanos:  summary.ApplyWallDurationsNanos,
		SortedApplyWallNanos:     summary.SortedApplyWallNanos,
		ApplyWallP95Nanos:        summary.ApplyWallP95Nanos,
		ApplyWallP95Rank:         summary.ApplyWallP95Rank,
		WriteLockDurationsNanos:  summary.WriteLockDurationsNanos,
		SortedWriteLockNanos:     summary.SortedWriteLockNanos,
		WriteLockP95Nanos:        summary.WriteLockP95Nanos,
		WriteLockP95Rank:         summary.WriteLockP95Rank,
		MaxTemporaryStorageBytes: summary.MaxTemporaryStorageBytes,
		TemporaryStorageByRun:    summary.TemporaryStorageByRun,
		MaxDatabaseSizeRatio:     summary.MaxDatabaseSizeRatio,
		DatabaseSizeRatios:       summary.DatabaseSizeRatios,
		AtomicityVerifiedRuns:    summary.AtomicityVerifiedRuns,
		ValidEventRuns:           summary.ValidEventRuns,
		PostCompactionContentOK:  postCompactOK,
		P95Formula:               summary.P95Formula,
		Targets:                  targets,
		Memory: memoryEvidence{
			ApplicationBoundary: appCgroupPath,
			DatabaseBoundary:    dbCgroupPath,
			BoundaryNote:        memoryBoundaryNote(cfg),
			Load:                loadEval,
			Idle:                idleEval,
			LoadRawArtifact:     loadRawRef,
			IdleRawArtifact:     idleRawRef,
		},
	}
	report.RawArtifacts = []artifactRef{rawRef}
	if loadRawRef != nil && loadRawRef.SHA256 != "" {
		report.RawArtifacts = append(report.RawArtifacts, *loadRawRef)
	}
	if idleRawRef != nil && idleRawRef.SHA256 != "" {
		report.RawArtifacts = append(report.RawArtifacts, *idleRawRef)
	}
	report.Blockers = blockers
	if memoryNote != "" {
		report.Limitations = append(report.Limitations, memoryNote)
	}
	if runErr != nil {
		report.Limitations = append(report.Limitations, "runner reported: "+runErr.Error())
	}

	if runErr != nil {
		report.Status = "invalid"
		report.AcceptanceEligible = false
		report.ReferenceEvidence = false
		report.AcceptanceStatus = "blocked"
		report.Blockers = append(report.Blockers, "runner error: "+runErr.Error())
		return report, nil
	}
	report.Status = "valid"
	report.ReferenceEvidence = true
	if allPass {
		report.AcceptanceEligible = true
		report.AcceptanceStatus = "passed"
	} else {
		report.AcceptanceEligible = false
		report.AcceptanceStatus = "blocked"
	}
	return report, nil
}

// newBackendOps constructs the backend operations for the leg.
func newBackendOps(cfg LegConfig) (BackendOps, error) {
	switch cfg.Backend {
	case "sqlite":
		return NewSQLiteOps(cfg.LegDir), nil
	case "postgres":
		if cfg.PostgresAdminDSN == "" {
			return nil, fmt.Errorf("reference: postgres admin DSN required for the postgres leg")
		}
		return NewPostgresOps(cfg.PostgresAdminDSN), nil
	default:
		return nil, fmt.Errorf("reference: unsupported backend %q", cfg.Backend)
	}
}

// memoryBoundaryNote records the cgroup boundary mapping honestly.
func memoryBoundaryNote(cfg LegConfig) string {
	if cfg.Backend == "sqlite" {
		return "embedded SQLite: the application and database engine share one process, so the application boundary contains the dominant database memory by construction; the database boundary is a real holder process keeping the leg snapshot database file open (ADR-0059); both components are published raw per sample and the combined total is their sum per PERF-004"
	}
	return "dedicated PostgreSQL server container cgroup (database) plus benchmark process container cgroup (application); disjoint cgroup v2 paths with actual provenance"
}

// countPostCompactOK counts the runs whose post-compaction content
// re-verification passed.
func countPostCompactOK(adapter *Adapter) int {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	count := 0
	for _, state := range adapter.runs {
		if state.postCompactOK {
			count++
		}
	}
	return count
}

// evaluateTargets evaluates every DFF-006/PERF-004 target of the leg and
// returns the evaluations plus the blocker list (empty when all pass).
func evaluateTargets(cfg LegConfig, summary runner.LargeOperationSummary, loadEval memory.LoadEvaluation, idleEval memory.IdleEvaluation, workDuration time.Duration) (map[string]TargetEvaluation, []string) {
	targets := make(map[string]TargetEvaluation)
	var blockers []string
	add := func(name string, status string, actual, target any, reason string) {
		targets[name] = TargetEvaluation{Status: status, Actual: actual, Target: target, Reason: reason}
		if status != "pass" {
			blockers = append(blockers, name+": "+reason)
		}
	}
	gib := float64(1 << 30)

	// Ten runs, all successful, nearest-rank p95 = 10th sorted duration.
	if summary.RunsAttempted == 10 && len(summary.ApplyWallDurationsNanos) == 10 && summary.ApplyWallP95Rank == 10 {
		add("ten_runs", "pass", summary.RunsAttempted, 10, "ten measured runs completed with the tenth sorted duration as p95")
	} else {
		add("ten_runs", "fail", summary.RunsAttempted, 10, fmt.Sprintf("runs attempted %d with %d wall samples and p95 rank %d, want 10/10/10", summary.RunsAttempted, len(summary.ApplyWallDurationsNanos), summary.ApplyWallP95Rank))
	}

	// Apply wall p95 < 10s.
	if summary.ApplyWallP95Nanos > 0 && summary.ApplyWallP95Nanos < int64(10*time.Second) {
		add("apply_wall_p95", "pass", summary.ApplyWallP95Nanos, "<10s", fmt.Sprintf("apply wall p95 %d ns (%.3fs) is below the 10s budget", summary.ApplyWallP95Nanos, float64(summary.ApplyWallP95Nanos)/1e9))
	} else {
		add("apply_wall_p95", "fail", summary.ApplyWallP95Nanos, "<10s", fmt.Sprintf("apply wall p95 %d ns (%.3fs) misses the 10s budget on this hardware", summary.ApplyWallP95Nanos, float64(summary.ApplyWallP95Nanos)/1e9))
	}

	// Write-lock p95 < 5s.
	if summary.WriteLockSamples == 10 && summary.WriteLockP95Nanos > 0 && summary.WriteLockP95Nanos < int64(5*time.Second) {
		add("write_lock_p95", "pass", summary.WriteLockP95Nanos, "<5s", fmt.Sprintf("write-lock p95 %d ns (%.3fs) is below the 5s budget", summary.WriteLockP95Nanos, float64(summary.WriteLockP95Nanos)/1e9))
	} else {
		add("write_lock_p95", "fail", summary.WriteLockP95Nanos, "<5s", fmt.Sprintf("write-lock p95 %d ns over %d samples misses the 5s budget on this hardware", summary.WriteLockP95Nanos, summary.WriteLockSamples))
	}

	// Temporary storage < 1 GiB per operation.
	if summary.TemporaryStorageSamples == 10 && summary.MaxTemporaryStorageBytes < runner.GiB {
		add("temporary_storage", "pass", summary.MaxTemporaryStorageBytes, "<1GiB", fmt.Sprintf("maximum per-operation temporary storage %d bytes (%.1f MiB) is below 1 GiB", summary.MaxTemporaryStorageBytes, float64(summary.MaxTemporaryStorageBytes)/(1<<20)))
	} else {
		add("temporary_storage", "fail", summary.MaxTemporaryStorageBytes, "<1GiB", fmt.Sprintf("maximum per-operation temporary storage %d bytes over %d samples misses the 1 GiB budget", summary.MaxTemporaryStorageBytes, summary.TemporaryStorageSamples))
	}

	// PERF-004 load memory: p95 < 3 GiB and max < 3.5 GiB.
	if loadEval.Eligible && loadEval.P95Bytes != nil && loadEval.MaxBytes != nil {
		if *loadEval.P95Bytes < memory.LoadP95LimitBytes && *loadEval.MaxBytes < memory.LoadMaxLimitBytes {
			add("memory_load_p95", "pass", *loadEval.P95Bytes, "<3GiB", fmt.Sprintf("load memory p95 %d bytes (%.2f GiB) over %d one-second samples is below 3 GiB", *loadEval.P95Bytes, float64(*loadEval.P95Bytes)/gib, loadEval.ActualSamples))
			add("memory_load_max", "pass", *loadEval.MaxBytes, "<3.5GiB", fmt.Sprintf("load memory maximum %d bytes (%.2f GiB) is below 3.5 GiB", *loadEval.MaxBytes, float64(*loadEval.MaxBytes)/gib))
		} else {
			add("memory_load_p95", "fail", *loadEval.P95Bytes, "<3GiB", fmt.Sprintf("load memory p95 %d bytes misses the 3 GiB ceiling on this hardware", *loadEval.P95Bytes))
			add("memory_load_max", "fail", *loadEval.MaxBytes, "<3.5GiB", fmt.Sprintf("load memory maximum %d bytes misses the 3.5 GiB ceiling on this hardware", *loadEval.MaxBytes))
		}
	} else {
		add("memory_load_p95", "not_evaluated", nil, "<3GiB", "load memory collection is not eligible: "+joinReasons(loadEval.Reasons))
		add("memory_load_max", "not_evaluated", nil, "<3.5GiB", "load memory collection is not eligible: "+joinReasons(loadEval.Reasons))
	}

	// PERF-004 idle memory: mean < 1 GiB.
	if idleEval.Eligible && idleEval.MeanBytes != nil {
		if *idleEval.MeanBytes < float64(memory.IdleMeanLimitBytes) {
			add("memory_idle_mean", "pass", *idleEval.MeanBytes, "<1GiB", fmt.Sprintf("idle memory mean %.1f bytes (%.3f GiB) over 15 one-minute samples after the 30-minute cooldown is below 1 GiB", *idleEval.MeanBytes, *idleEval.MeanBytes/gib))
		} else {
			add("memory_idle_mean", "fail", *idleEval.MeanBytes, "<1GiB", fmt.Sprintf("idle memory mean %.1f bytes misses the 1 GiB ceiling on this hardware", *idleEval.MeanBytes))
		}
	} else {
		add("memory_idle_mean", "not_evaluated", nil, "<1GiB", "idle memory collection is not eligible: "+joinReasons(idleEval.Reasons))
	}

	// Post-compaction database size ratio <= 1.25.
	if summary.DatabaseSizeSamples == 10 && summary.MaxDatabaseSizeRatio > 0 && summary.MaxDatabaseSizeRatio <= 1.25 {
		add("database_size_ratio", "pass", summary.MaxDatabaseSizeRatio, "<=1.25", fmt.Sprintf("maximum post-compaction vs fresh desired-state database size ratio %.4f over %d runs is within 1.25", summary.MaxDatabaseSizeRatio, summary.DatabaseSizeSamples))
	} else {
		add("database_size_ratio", "fail", summary.MaxDatabaseSizeRatio, "<=1.25", fmt.Sprintf("maximum database size ratio %.4f over %d samples misses the 1.25 budget", summary.MaxDatabaseSizeRatio, summary.DatabaseSizeSamples))
	}

	// Atomicity: 10/10 independently verified.
	if summary.AtomicityVerifiedRuns == 10 {
		add("atomicity", "pass", summary.AtomicityVerifiedRuns, 10, "all ten runs proved post-apply target equality by independent reads")
	} else {
		add("atomicity", "fail", summary.AtomicityVerifiedRuns, 10, fmt.Sprintf("only %d of 10 runs proved atomicity by independent reads", summary.AtomicityVerifiedRuns))
	}

	// Exactly one durable post-commit event per apply: 10/10.
	if summary.ValidEventRuns == 10 {
		add("durable_events", "pass", summary.ValidEventRuns, 10, "all ten runs committed exactly one durable environment-replaced event read back from the outbox")
	} else {
		add("durable_events", "fail", summary.ValidEventRuns, 10, fmt.Sprintf("only %d of 10 runs showed exactly one durable post-commit event", summary.ValidEventRuns))
	}

	_ = workDuration
	return targets, blockers
}

// joinReasons flattens evaluation reasons for blocker messages.
func joinReasons(reasons []string) string {
	if len(reasons) == 0 {
		return "no reasons recorded"
	}
	out := reasons[0]
	for _, reason := range reasons[1:] {
		out += "; " + reason
	}
	return out
}

// writeJSONArtifact writes one JSON artifact file and returns its reference.
func writeJSONArtifact(path string, value any) (artifactRef, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return artifactRef{}, err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return artifactRef{}, err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return artifactRef{}, err
	}
	return artifactRefFor(path)
}

// artifactRefFor builds the artifact reference of one file.
func artifactRefFor(path string) (artifactRef, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return artifactRef{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return artifactRef{}, err
	}
	sum := sha256.Sum256(data)
	return artifactRef{Path: path, Bytes: info.Size(), SHA256: hex.EncodeToString(sum[:])}, nil
}
