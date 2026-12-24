package commands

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
	"strings"
	"syscall"
	"time"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/reference"
	"github.com/sempeters/i18n/benchmark/runner"
)

// runReferenceLarge executes one P4-010 reference benchmark suite command
// (reference_copy | reference_exact_replace). Three modes:
//
//   - leg mode (-backend sqlite|postgres -leg-output PATH): runs one complete
//     backend leg inside the benchmark container and writes the leg report.
//   - merge mode (-merge -legs A,B -output PATH): merges the two leg reports
//     into the root native report (runs on the host).
//   - holder mode (-holder-file PATH): opens the leg snapshot database file
//     and holds it open until signaled (the sqlite leg's database cgroup
//     boundary process).
func runReferenceLarge(ctx context.Context, suite string, args []string, stdout, stderr io.Writer) (int, error) {
	op, ok := reference.OperationForSuite(suite)
	if !ok {
		return 2, fmt.Errorf("reference: unsupported suite %q", suite)
	}
	flags := flag.NewFlagSet(suite, flag.ContinueOnError)
	flags.SetOutput(stderr)
	backend := flags.String("backend", "", "leg backend (sqlite|postgres); empty for merge/holder modes")
	legOutput := flags.String("leg-output", "", "leg report output path (leg mode)")
	merge := flags.Bool("merge", false, "merge leg reports into the root native report")
	legs := flags.String("legs", "", "comma-separated leg report paths (merge mode)")
	output := flags.String("output", "", "root native report output path (merge mode); also mirrors the leg report (leg mode)")
	holderFile := flags.String("holder-file", "", "database file to hold open (holder mode)")
	root := flags.String("root", "", "repository root (default: working directory)")
	legDir := flags.String("leg-dir", "", "per-leg working directory (databases)")
	cacheDir := flags.String("cache-dir", "", "dataset fingerprint cache directory")
	artifactDir := flags.String("artifact-dir", "", "artifact root directory")
	profilePath := flags.String("profile", "", "normative benchmark profile path")
	catalogPath := flags.String("catalog", "", "language catalog path")
	postgresAdminDSN := flags.String("postgres-admin-dsn", os.Getenv("I18N_BENCH_PG_ADMIN_DSN"), "postgres administrative DSN (postgres leg)")
	appCgroup := flags.String("app-cgroup", os.Getenv("I18N_BENCH_APP_CGROUP"), "application cgroup boundary directory")
	dbCgroup := flags.String("db-cgroup", os.Getenv("I18N_BENCH_DB_CGROUP"), "database cgroup boundary directory")
	serverVersion := flags.String("server-version", os.Getenv("I18N_BENCH_SERVER_VERSION"), "server version identity string")
	node := flags.String("node", os.Getenv("I18N_BENCH_NODE"), "node identity string")
	smoke := flags.Bool("smoke", false, "developer dry-run shape (mechanics only, never acceptance evidence)")
	skipIdle := flags.Bool("skip-idle", false, "developer dry-run: skip the idle memory collection")
	skipMemory := flags.Bool("skip-memory", false, "developer dry-run: skip memory sampling entirely")
	timeout := flags.Duration("timeout", 8*time.Hour, "total leg timeout")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		return 2, err
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("reference: unexpected arguments: %v", flags.Args())
	}
	if *root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return 2, err
		}
		*root = cwd
	}
	if *profilePath == "" {
		*profilePath = filepath.Join(*root, "docs", "contract", "benchmark-profile-v1.json")
	}
	if *catalogPath == "" {
		*catalogPath = filepath.Join(*root, "docs", "contract", "language-catalog-v1.json")
	}
	if *node == "" {
		*node = "benchmark-container"
	}

	switch {
	case *holderFile != "":
		return runHolderMode(ctx, *holderFile)
	case *merge:
		return runMergeMode(ctx, suite, op, *legs, *output, *profilePath, stdout)
	default:
		return runLegMode(ctx, suite, op, legModeConfig{
			backend:          *backend,
			legOutput:        *legOutput,
			output:           *output,
			root:             *root,
			legDir:           *legDir,
			cacheDir:         *cacheDir,
			artifactDir:      *artifactDir,
			profilePath:      *profilePath,
			catalogPath:      *catalogPath,
			postgresAdminDSN: *postgresAdminDSN,
			appCgroup:        *appCgroup,
			dbCgroup:         *dbCgroup,
			serverVersion:    *serverVersion,
			node:             *node,
			smoke:            *smoke,
			skipIdle:         *skipIdle,
			skipMemory:       *skipMemory,
			timeout:          *timeout,
		}, stdout, stderr)
	}
}

// legModeConfig carries the leg-mode flag values.
type legModeConfig struct {
	backend          string
	legOutput        string
	output           string
	root             string
	legDir           string
	cacheDir         string
	artifactDir      string
	profilePath      string
	catalogPath      string
	postgresAdminDSN string
	appCgroup        string
	dbCgroup         string
	serverVersion    string
	node             string
	smoke            bool
	skipIdle         bool
	skipMemory       bool
	timeout          time.Duration
}

// runLegMode executes one backend leg and writes its report.
func runLegMode(ctx context.Context, suite string, op runner.LargeOperation, cfg legModeConfig, stdout, stderr io.Writer) (int, error) {
	if cfg.backend != "sqlite" && cfg.backend != "postgres" {
		return 2, fmt.Errorf("reference: -backend must be sqlite or postgres, got %q", cfg.backend)
	}
	if cfg.serverVersion == "" {
		// Probe the real storage engine so the published identity describes
		// the actual system under test (ADR-0059).
		probed, err := reference.ProbeServerVersion(ctx, cfg.backend, cfg.postgresAdminDSN)
		if err != nil {
			return 1, err
		}
		cfg.serverVersion = probed
	}
	if cfg.legOutput == "" {
		return 2, fmt.Errorf("reference: -leg-output is required in leg mode")
	}
	if cfg.legDir == "" {
		return 2, fmt.Errorf("reference: -leg-dir is required in leg mode")
	}
	if cfg.artifactDir == "" {
		return 2, fmt.Errorf("reference: -artifact-dir is required in leg mode")
	}
	if cfg.cacheDir == "" {
		cfg.cacheDir = filepath.Join(cfg.root, ".tmp", "benchmark-cache")
	}
	legCtx, cancel := context.WithTimeout(ctx, cfg.timeout)
	defer cancel()

	profile, err := reference.LoadProfileIdentity(cfg.profilePath)
	if err != nil {
		return 1, err
	}
	hardware := reference.CollectHardware(cfg.legDir)

	var shape reference.LegShape
	var evidence reference.DatasetEvidence
	var identity runner.Identity
	if cfg.smoke {
		generator, err := dataset.NewSmokeGenerator()
		if err != nil {
			return 1, err
		}
		validation, err := generator.Validate(legCtx)
		if err != nil {
			return 1, err
		}
		shape = reference.SmokeLegShape(generator)
		evidence = reference.DatasetEvidence{
			Generator:          generator,
			Validation:         validation,
			ContentFingerprint: validation.ContentFingerprint,
			ProfileFingerprint: validation.ContentFingerprint,
			CacheHit:           false,
			CachePath:          "smoke-no-cache",
		}
		identity = runner.Identity{
			Backend:       cfg.backend,
			ServerVersion: cfg.serverVersion + " (smoke dry-run)",
			Node:          cfg.node,
			Synthetic:     true,
			Dataset: runner.DatasetIdentity{
				Schema:                  dataset.GeneratorSchemaVersion,
				ProfileSchemaVersion:    dataset.ProfileSchemaVersion,
				ProfileVersion:          profile.ProfileVersion,
				ProfileSHA256:           profile.SHA256,
				Seed:                    profile.Seed,
				ContentSHA256:           validation.ContentFingerprint,
				Shape:                   runner.ModeSmoke,
				TotalValues:             generator.Shape().TotalValues(),
				ApplicationEnvironments: int64(generator.Shape().Applications * generator.Shape().Environments),
				LogicalKeys:             generator.Shape().TotalLogicalKeys(),
				NamespaceValueCount:     generator.Shape().ValuesPerNamespace(),
				EnvironmentValueCount:   generator.Shape().ValuesPerApplicationEnvironment(),
			},
			IdentityNote: "developer smoke dry-run — mechanics only, never acceptance evidence",
		}
	} else {
		evidence, err = reference.LoadDatasetEvidence(legCtx, cfg.cacheDir, profile)
		if err != nil {
			return 1, err
		}
		shape = reference.ReferenceLegShape(evidence.Generator, profile)
		identity, err = reference.BuildRunnerIdentity(cfg.backend, cfg.serverVersion, cfg.node, profile, evidence)
		if err != nil {
			return 1, err
		}
	}

	legCfg := reference.LegConfig{
		Suite:            suite,
		Backend:          cfg.backend,
		Op:               op,
		RootDir:          cfg.root,
		LegDir:           cfg.legDir,
		CacheDir:         cfg.cacheDir,
		ArtifactDir:      cfg.artifactDir,
		ProfilePath:      cfg.profilePath,
		CatalogPath:      cfg.catalogPath,
		PostgresAdminDSN: cfg.postgresAdminDSN,
		AppCgroupPath:    cfg.appCgroup,
		DBCgroupPath:     cfg.dbCgroup,
		ServerVersion:    cfg.serverVersion,
		Node:             cfg.node,
		Shape:            shape,
		Profile:          profile,
		Evidence:         evidence,
		Identity:         identity,
		Hardware:         hardware,
		SkipIdle:         cfg.skipIdle,
		SkipMemory:       cfg.skipMemory,
	}
	report, runErr := reference.RunLeg(legCtx, legCfg)
	if runErr != nil {
		// Still write the report: the failure evidence is published honestly.
		_ = writeLegReport(cfg.legOutput, report)
		fmt.Fprintf(stderr, "reference: leg %s failed: %v\n", cfg.backend, runErr)
		return 1, runErr
	}
	if err := writeLegReport(cfg.legOutput, report); err != nil {
		return 1, err
	}
	if cfg.output != "" {
		if err := writeLegReport(cfg.output, report); err != nil {
			return 1, err
		}
	}
	// Exit 0 when the leg completed and produced a valid measurement report;
	// target outcomes live in the report (the adapter evaluates them
	// independently). Technical failures exit nonzero above.
	if report.Status != "valid" {
		fmt.Fprintf(stderr, "reference: leg %s completed with status %s (blockers: %v)\n", cfg.backend, report.Status, report.Blockers)
		return 1, fmt.Errorf("reference: leg %s status %s", cfg.backend, report.Status)
	}
	fmt.Fprintf(stderr, "reference: leg %s completed: status=%s acceptance_eligible=%v blockers=%v\n",
		cfg.backend, report.Status, report.AcceptanceEligible, report.Blockers)
	return 0, nil
}

// writeLegReport writes one leg report JSON file privately.
func writeLegReport(path string, report reference.LegReport) error {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("reference: marshal leg report: %w", err)
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// runMergeMode merges the two leg reports into the root native report.
func runMergeMode(ctx context.Context, suite string, op runner.LargeOperation, legsCSV, output, profilePath string, stdout io.Writer) (int, error) {
	_ = ctx
	_ = op
	if output == "" {
		return 2, fmt.Errorf("reference: -output is required in merge mode")
	}
	paths := strings.Split(legsCSV, ",")
	if len(paths) != 2 {
		return 2, fmt.Errorf("reference: -legs must name exactly two leg reports, got %d", len(paths))
	}
	profile, err := reference.LoadProfileIdentity(profilePath)
	if err != nil {
		return 1, err
	}
	var legs []reference.LegReport
	for _, path := range paths {
		data, err := os.ReadFile(strings.TrimSpace(path))
		if err != nil {
			return 1, fmt.Errorf("reference: read leg report %q: %w", path, err)
		}
		var leg reference.LegReport
		if err := json.Unmarshal(data, &leg); err != nil {
			return 1, fmt.Errorf("reference: parse leg report %q: %w", path, err)
		}
		legs = append(legs, leg)
	}
	// Order: sqlite first, then postgres (the adapter sorts independently).
	if legs[0].Backend == "postgres" && legs[1].Backend == "sqlite" {
		legs[0], legs[1] = legs[1], legs[0]
	}
	root := reference.MergeRoot(suite, profile, legs)
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return 1, fmt.Errorf("reference: marshal root report: %w", err)
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(output), 0o700); err != nil {
		return 1, err
	}
	if err := os.WriteFile(output, data, 0o600); err != nil {
		return 1, err
	}
	// The -output file is the single canonical native report (the wrapper's
	// benchmark_run_native always passes -output and the adapter reads the
	// file). Nothing is written to stdout here: commands.Main emits its own
	// error document there on failure, and concatenating the two produced
	// invalid JSON in native-stdout.json (P4-010 fix, ADR-0059).
	_ = stdout
	if root.Status != "valid" {
		return 1, fmt.Errorf("reference: merged report status %s", root.Status)
	}
	return 0, nil
}

// runHolderMode waits for the leg's immutable snapshot database file to exist
// and be non-empty, then opens it read-only and holds it open until signaled —
// the sqlite leg's database cgroup boundary process. It deliberately does NOT
// create the file: the leg's PrepareInitial removes stale database files at
// leg start and Snapshot creates snapshot.db later, so a holder that created
// the path up front would pin a deleted inode and the published "holder keeps
// the snapshot open" claim would be false. Waiting for the real file keeps the
// claim true: the holder pins the exact inode every Restore copies from.
func runHolderMode(ctx context.Context, path string) (int, error) {
	const waitTimeout = 8 * time.Hour
	deadline := time.Now().Add(waitTimeout)
	for {
		info, err := os.Stat(path)
		if err == nil && info.Size() > 0 {
			break
		}
		if err != nil && !os.IsNotExist(err) {
			return 1, fmt.Errorf("reference: holder stat %q: %w", path, err)
		}
		if time.Now().After(deadline) {
			return 1, fmt.Errorf("reference: holder timed out after %s waiting for non-empty %q (the leg never created its snapshot)", waitTimeout, path)
		}
		select {
		case <-ctx.Done():
			return 1, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	file, err := os.OpenFile(path, os.O_RDONLY, 0o600)
	if err != nil {
		return 1, fmt.Errorf("reference: holder open %q: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(os.Stderr, "reference: holder holding %q open (pid %d)\n", path, os.Getpid())
	<-sigCtx.Done()
	return 0, nil
}
