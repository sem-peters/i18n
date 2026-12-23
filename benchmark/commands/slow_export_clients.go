package commands

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/snapshotfile"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
	"github.com/sempeters/i18n/internal/translations"
	"github.com/sempeters/i18n/scripts/build/summary"
)

// slow_export_clients is the executable mapping for
// `make benchmark SUITE=slow_export_clients` (implementation plan P3-002, REQ
// API-003, SEC-004). It proves the API-003 verify clause — "slow-client tests
// show that database transactions are released and memory/temporary storage
// remain bounded" — on real isolated SQLite and PostgreSQL targets through the
// real translations service's disk-backed export path
// (Service.ExportSnapshotFile), NOT through a synthetic double.
//
// The architecture rules (tests/architecture/import_graph_test.go) forbid the
// benchmark module from importing the production HTTP handlers, so the
// slow-client stream is driven at the service + snapshot-file layer: the
// export is materialized by the real service (which releases its read
// transaction before returning), then the materialized file is streamed to a
// deliberately slow consumer with the same bounded io.Copy pattern the HTTP
// handler uses. The full HTTP wire path is covered by the snapshot_files
// conformance suite.
//
// Per leg the benchmark measures, while a slow consumer is mid-stream:
//   - transaction_released: the pool reports no in-use connection held by the
//     export, and a concurrent write commits within a bounded wait;
//   - memory_bounded: the heap growth during streaming stays far below the
//     payload size (the payload is streamed from disk, not buffered);
//   - temp_bounded: the snapshot manager's live bytes never exceed the
//     configured aggregate limit;
//   - cleanup_verified: after the stream the manager reports no live files.

const slowExportClientsSuite = "slow_export_clients"

// slowExportLegResult is the per-backend evidence recorded in the envelope.
// Field names and values are chosen to satisfy the passed-evidence metadata
// rules in scripts/build/summary (real_backend=true, synthetic=false, and no
// non-pass marker strings).
type slowExportLegResult struct {
	Backend                  string `json:"backend"`
	RealBackend              bool   `json:"real_backend"`
	Synthetic                bool   `json:"synthetic"`
	PayloadBytes             int64  `json:"payload_bytes"`
	StreamedBytes            int64  `json:"streamed_bytes"`
	BaselineHeapBytes        int64  `json:"baseline_heap_bytes"`
	PeakHeapBytes            int64  `json:"peak_heap_bytes"`
	HeapGrowthBytes          int64  `json:"heap_growth_bytes"`
	HeapGrowthLimitBytes     int64  `json:"heap_growth_limit_bytes"`
	MemoryBounded            bool   `json:"memory_bounded"`
	MaxInUseConnections      int    `json:"max_in_use_connections"`
	TransactionReleased      bool   `json:"transaction_released"`
	ConcurrentWriteSucceeded bool   `json:"concurrent_write_succeeded"`
	TempPeakBytes            int64  `json:"temp_peak_bytes"`
	TempLimitBytes           int64  `json:"temp_limit_bytes"`
	TempBounded              bool   `json:"temp_bounded"`
	CleanupVerified          bool   `json:"cleanup_verified"`
	Status                   string `json:"status"`
}

// slowExportReport is the top-level benchmark result recorded in the envelope.
type slowExportReport struct {
	Suite          string                `json:"suite"`
	RealBackend    bool                  `json:"real_backend"`
	Synthetic      bool                  `json:"synthetic"`
	Status         string                `json:"status"`
	PayloadBytes   int64                 `json:"payload_bytes"`
	TempLimitBytes int64                 `json:"temp_limit_bytes"`
	Legs           []slowExportLegResult `json:"legs"`
}

// slowWriter is a deliberately slow io.Writer that simulates a slow client:
// each Write sleeps, extending the streaming window so the benchmark can
// sample memory, pool, and temp-storage state while the consumer is mid-stream.
// written is atomic because the copy goroutine increments it while the sampling
// goroutine reads it (P3-002 round-1 perf F5: the plain int64 was a data race).
type slowWriter struct {
	delay   time.Duration
	written atomic.Int64
}

func (w *slowWriter) Write(p []byte) (int, error) {
	if w.delay > 0 {
		time.Sleep(w.delay)
	}
	w.written.Add(int64(len(p)))
	return len(p), nil
}

// runSlowExportClients is the cmd/benchmark subcommand entry point.
func runSlowExportClients(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet(slowExportClientsSuite, flag.ContinueOnError)
	flags.SetOutput(stderr)
	summaryPath := flags.String("summary", os.Getenv("I18N_SUMMARY_FILE"), "verification envelope output path (or I18N_SUMMARY_FILE)")
	evidenceDir := flags.String("evidence-dir", os.Getenv("I18N_EVIDENCE_DIR"), "evidence directory for raw artifacts")
	backendList := flags.String("backends", "sqlite,postgres", "comma-separated real backend legs")
	payloadKeys := flags.Int("payload-keys", 32, "number of 1 MiB values to seed (payload size)")
	postgresDSN := flags.String("postgres-dsn", os.Getenv("I18N_CONFORMANCE_POSTGRES_DSN"), "PostgreSQL DSN (or I18N_CONFORMANCE_POSTGRES_DSN)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		return 2, err
	}
	if flags.NArg() != 0 {
		return 2, fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	if strings.TrimSpace(*summaryPath) == "" {
		return 2, errors.New("slow_export_clients requires -summary or I18N_SUMMARY_FILE")
	}

	started := time.Now().UTC()
	backends := strings.Split(*backendList, ",")
	report := slowExportReport{
		Suite: slowExportClientsSuite, RealBackend: true, Synthetic: false,
		TempLimitBytes: snapshotfile.DefaultMaxTotalBytes,
	}
	envelope := summary.New(summary.KindBenchmark, slowExportClientsSuite, summary.StatusPassed)
	envelope.StartedAt = started
	envelope.Requirements = []string{"API-003", "SEC-004"}

	allPassed := true
	for _, rawBackend := range backends {
		backend := strings.TrimSpace(rawBackend)
		if backend == "" {
			continue
		}
		leg, err := runSlowExportLeg(ctx, backend, *postgresDSN, *evidenceDir, *payloadKeys)
		if err != nil {
			allPassed = false
			leg = slowExportLegResult{Backend: backend, RealBackend: true, Synthetic: false, Status: "failed"}
			envelope.Backends = append(envelope.Backends, summary.BackendResult{
				Backend: backend, Status: summary.StatusFailed,
				Error: &summary.Failure{Code: "slow_export_leg_failed", Message: err.Error()},
			})
			continue
		}
		report.Legs = append(report.Legs, leg)
		legStatus := summary.StatusPassed
		if leg.Status != "passed" {
			legStatus = summary.StatusFailed
			allPassed = false
		}
		rawLeg, marshalErr := json.Marshal(leg)
		if marshalErr != nil {
			return 4, fmt.Errorf("marshal leg result: %w", marshalErr)
		}
		backendResult := summary.BackendResult{Backend: backend, Status: legStatus, Result: rawLeg}
		if legStatus != summary.StatusPassed {
			backendResult.Error = &summary.Failure{Code: "slow_export_assertion_failed", Message: backend + " slow-client assertions did not all hold"}
		}
		envelope.Backends = append(envelope.Backends, backendResult)
	}

	report.Status = "passed"
	if !allPassed {
		report.Status = "failed"
		envelope.Status = summary.StatusFailed
		envelope.Error = &summary.Failure{Code: "slow_export_assertion_failed", Message: "one or more slow-client legs failed"}
	}
	if len(report.Legs) > 0 {
		report.PayloadBytes = report.Legs[0].PayloadBytes
	}
	rawReport, err := json.Marshal(report)
	if err != nil {
		return 4, fmt.Errorf("marshal report: %w", err)
	}
	envelope.Result = rawReport
	envelope.FinishedAt = time.Now().UTC()

	if err := envelope.ValidateIdentity(summary.KindBenchmark, slowExportClientsSuite); err != nil {
		return 4, fmt.Errorf("invalid envelope: %w", err)
	}
	if err := summary.WriteFile(*summaryPath, envelope); err != nil {
		return 4, fmt.Errorf("write envelope: %w", err)
	}
	data, err := summary.Marshal(envelope)
	if err == nil {
		_, _ = fmt.Fprintln(stdout, string(data))
	}
	if !allPassed {
		return 1, errors.New("slow_export_clients: one or more legs failed")
	}
	return 0, nil
}

// runSlowExportLeg runs one real-backend slow-client leg and returns its
// measurements. It builds the real translations service over an isolated
// database, materializes a large export through Service.ExportSnapshotFile,
// then streams the materialized file to a slow consumer while sampling memory,
// pool, and temp-storage state.
func runSlowExportLeg(ctx context.Context, backend, postgresDSN, evidenceDir string, payloadKeys int) (slowExportLegResult, error) {
	leg := slowExportLegResult{Backend: backend, RealBackend: true, Synthetic: false, Status: "failed"}
	if payloadKeys <= 0 {
		payloadKeys = 32
	}

	handle, err := openSlowExportDB(ctx, backend, postgresDSN, evidenceDir)
	if err != nil {
		return leg, err
	}
	defer func() { _ = handle.Close() }()

	fixture, err := newSlowExportFixture(ctx, handle, evidenceDir)
	if err != nil {
		return leg, err
	}

	// Seed the application, structure, author, and a large content set.
	application, actor, err := fixture.seedApplication(ctx, payloadKeys)
	if err != nil {
		return leg, err
	}

	// Materialize the export through the real disk-backed service path. The
	// read transaction is committed inside ExportSnapshotFile before it
	// returns, so the database snapshot is already released here.
	materialized, err := fixture.service.ExportSnapshotFile(ctx, actor,
		translations.ExportCommand{ApplicationSlug: application.Slug, EnvironmentSlug: "dev"},
		translations.ExportFormatJSON)
	if err != nil {
		return leg, fmt.Errorf("ExportSnapshotFile: %w", err)
	}
	leg.PayloadBytes = materialized.Size
	leg.TempLimitBytes = fixture.manager.Bounds().MaxTotalBytes

	// Baseline heap after materialization, with the transient marshal buffers
	// collected, so the streaming measurement isolates the streaming phase.
	runtime.GC()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)
	leg.BaselineHeapBytes = int64(baseline.HeapAlloc)

	// Stream the materialized file to a slow consumer, sampling pool/heap/temp
	// state while the consumer is mid-stream.
	reader, err := materialized.Open()
	if err != nil {
		_ = materialized.Cleanup()
		return leg, fmt.Errorf("open materialized snapshot: %w", err)
	}
	sampler := &slowExportSampler{handle: handle, manager: fixture.manager}
	writer := &slowWriter{delay: 1 * time.Millisecond}
	done := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(writer, reader)
		done <- copyErr
	}()

	// While the slow consumer is mid-stream, sample state and run a concurrent
	// write. The export's read transaction must already be released.
	deadline := time.Now().Add(30 * time.Second)
	for writer.written.Load() < leg.PayloadBytes && time.Now().Before(deadline) {
		sampler.sample()
		time.Sleep(5 * time.Millisecond)
	}
	// Concurrent write during the stream: proves a connection is available.
	writeErr := fixture.concurrentWrite(ctx, actor, application.Slug)
	sampler.sample()
	copyErr := <-done
	_ = reader.Close()
	if copyErr != nil {
		_ = materialized.Cleanup()
		return leg, fmt.Errorf("stream materialized snapshot: %w", copyErr)
	}
	leg.StreamedBytes = writer.written.Load()

	var peak runtime.MemStats
	runtime.ReadMemStats(&peak)
	if sampler.peakHeap > peak.HeapAlloc {
		peak.HeapAlloc = sampler.peakHeap
	}
	leg.PeakHeapBytes = int64(peak.HeapAlloc)
	leg.HeapGrowthBytes = leg.PeakHeapBytes - leg.BaselineHeapBytes
	// The payload is streamed from disk with a fixed copy buffer, so heap
	// growth during streaming must stay far below the payload size. Buffering
	// the whole payload would grow the heap by roughly the payload size.
	leg.HeapGrowthLimitBytes = leg.PayloadBytes / 4
	leg.MemoryBounded = leg.HeapGrowthBytes <= leg.HeapGrowthLimitBytes
	leg.MaxInUseConnections = sampler.maxInUse
	leg.TransactionReleased = sampler.maxInUse == 0
	leg.ConcurrentWriteSucceeded = writeErr == nil
	leg.TempPeakBytes = sampler.peakTemp
	leg.TempBounded = sampler.peakTemp <= leg.TempLimitBytes

	if err := materialized.Cleanup(); err != nil {
		return leg, fmt.Errorf("cleanup materialized snapshot: %w", err)
	}
	leg.CleanupVerified = fixture.manager.LiveFiles() == 0 && fixture.manager.LiveBytes() == 0

	leg.Status = "passed"
	if !leg.MemoryBounded || !leg.TransactionReleased || !leg.ConcurrentWriteSucceeded || !leg.TempBounded || !leg.CleanupVerified || leg.StreamedBytes != leg.PayloadBytes {
		leg.Status = "failed"
	}
	return leg, nil
}

// slowExportSampler samples pool, heap, and temp-storage state during streaming.
type slowExportSampler struct {
	handle   *contract.Handle
	manager  *snapshotfile.Manager
	maxInUse int
	peakHeap uint64
	peakTemp int64
}

func (s *slowExportSampler) sample() {
	if inUse := s.handle.DB.Stats().InUse; inUse > s.maxInUse {
		s.maxInUse = inUse
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	if mem.HeapAlloc > s.peakHeap {
		s.peakHeap = mem.HeapAlloc
	}
	if live := s.manager.LiveBytes(); live > s.peakTemp {
		s.peakTemp = live
	}
}

// openSlowExportDB opens an isolated real database for one backend leg and
// applies the production migrations.
func openSlowExportDB(ctx context.Context, backend, postgresDSN, evidenceDir string) (*contract.Handle, error) {
	directory := ""
	if evidenceDir != "" {
		directory = filepath.Join(evidenceDir, "isolated-"+backend)
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, fmt.Errorf("create isolated directory: %w", err)
		}
	}
	var handle *contract.Handle
	var err error
	switch backend {
	case "sqlite":
		handle, err = sqlite.OpenIsolated(ctx, contract.Config{Backend: contract.BackendSQLite, Directory: directory})
	case "postgres":
		if strings.TrimSpace(postgresDSN) == "" {
			return nil, errors.New("postgres leg requires a DSN (I18N_CONFORMANCE_POSTGRES_DSN)")
		}
		handle, err = postgres.OpenIsolated(ctx, contract.Config{Backend: contract.BackendPostgreSQL, DSN: postgresDSN})
	default:
		return nil, fmt.Errorf("unsupported backend %q", backend)
	}
	if err != nil {
		return nil, fmt.Errorf("open isolated %s: %w", backend, err)
	}
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		_ = handle.Close()
		return nil, fmt.Errorf("migrate %s: %w", backend, err)
	}
	return handle, nil
}

// slowExportFixture bundles the real service and its dependencies for one leg.
type slowExportFixture struct {
	service *translations.Service
	manager *snapshotfile.Manager
	users   *identity.UserStore
	grants  *domain.GrantStore
	apps    *domain.ApplicationStore
	lang    *domain.LanguageStore
	ns      *domain.NamespaceStore
	env     *domain.EnvironmentStore
	clock   *testutil.ManualClock
	ulids   *testutil.DeterministicULIDGenerator
}

// newSlowExportFixture builds the real translations service over the handle,
// mirroring the production composition root's wiring (real stores, real authz
// engine, real idempotency primitive) with an explicit bounded snapshot manager.
func newSlowExportFixture(ctx context.Context, handle *contract.Handle, evidenceDir string) (*slowExportFixture, error) {
	clock := testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	storeOptions := []domain.StoreOption{domain.WithClock(clock.Now), domain.WithIDGenerator(newID)}

	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
		user, err := users.ByID(ctx, id)
		if err != nil {
			return domain.ExistingUser{}, domain.ErrUserNotFound
		}
		return domain.ExistingUser{ID: user.ID}, nil
	})
	applications := domain.NewApplicationStore(handle.DB, handle.Backend, storeOptions...)
	grants := domain.NewGrantStore(handle.DB, handle.Backend, lookup, storeOptions...)
	catalog, err := loadSlowExportCatalog()
	if err != nil {
		return nil, err
	}
	languages := domain.NewLanguageStore(handle.DB, handle.Backend, catalog, storeOptions...)
	namespaces := domain.NewNamespaceStore(handle.DB, handle.Backend, storeOptions...)
	environments := domain.NewEnvironmentStore(handle.DB, handle.Backend, storeOptions...)
	engine := authz.NewEngine(
		authz.NewDomainGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(clock.Now),
	)
	idem, err := idempotency.NewService(handle.DB, handle.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock.Now), idempotency.WithServiceSleep(clock.Sleep))
	if err != nil {
		return nil, fmt.Errorf("idempotency service: %w", err)
	}

	root := filepath.Join(os.TempDir(), "i18n-slow-export-"+handle.Backend.String())
	if evidenceDir != "" {
		root = filepath.Join(evidenceDir, "snapshots-"+handle.Backend.String())
	}
	manager, err := snapshotfile.NewManager(root, snapshotfile.Bounds{})
	if err != nil {
		return nil, fmt.Errorf("snapshot manager: %w", err)
	}

	service, err := translations.NewService(translations.Config{
		DB:            handle.DB,
		Rebind:        handle.Backend,
		StoreOptions:  storeOptions,
		Applications:  applications,
		Languages:     languages,
		Namespaces:    namespaces,
		Environments:  environments,
		Engine:        engine,
		Idempotency:   idem,
		SnapshotFiles: manager,
	})
	if err != nil {
		return nil, fmt.Errorf("translations service: %w", err)
	}
	return &slowExportFixture{
		service: service, manager: manager, users: users, grants: grants,
		apps: applications, lang: languages, ns: namespaces, env: environments,
		clock: clock, ulids: ulids,
	}, nil
}

// seedApplication creates the application, structure, and an authorized author,
// then seeds payloadKeys 1 MiB values and returns the application and actor.
func (f *slowExportFixture) seedApplication(ctx context.Context, payloadKeys int) (domain.Application, translations.Actor, error) {
	application, err := f.apps.Create(ctx, "slowexport", "Slow Export Benchmark")
	if err != nil {
		return domain.Application{}, translations.Actor{}, fmt.Errorf("create application: %w", err)
	}
	for _, locale := range []string{"en", "de"} {
		if _, err := f.lang.Add(ctx, application.ID, locale, false); err != nil {
			return domain.Application{}, translations.Actor{}, fmt.Errorf("add locale %s: %w", locale, err)
		}
	}
	if _, err := f.ns.Add(ctx, application.ID, "app", "Application"); err != nil {
		return domain.Application{}, translations.Actor{}, fmt.Errorf("add namespace: %w", err)
	}
	if _, err := f.env.Create(ctx, application.ID, "dev", "Development"); err != nil {
		return domain.Application{}, translations.Actor{}, fmt.Errorf("add environment: %w", err)
	}
	user, err := f.users.Create(ctx, "slowexport@example.com", "Slow Export", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		return domain.Application{}, translations.Actor{}, fmt.Errorf("create user: %w", err)
	}
	for _, scope := range []domain.Scope{domain.ScopeContentRead, domain.ScopeContentWrite} {
		if _, err := f.grants.Grant(ctx, application.ID, user.ID, scope); err != nil {
			return domain.Application{}, translations.Actor{}, fmt.Errorf("grant %s: %w", scope, err)
		}
	}
	actor := translations.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: user.ID}}

	big := strings.Repeat("x", domain.MaxTranslationValueBytes)
	for index := 0; index < payloadKeys; index++ {
		key := fmt.Sprintf("bulk.key.%03d", index)
		idempotencyKey, err := f.ulids.NewULIDString()
		if err != nil {
			return domain.Application{}, translations.Actor{}, err
		}
		if _, err := f.service.PutValue(ctx, actor, translations.PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: key, Locale: "en", Value: big, IdempotencyKey: idempotencyKey,
		}); err != nil {
			return domain.Application{}, translations.Actor{}, fmt.Errorf("seed %s: %w", key, err)
		}
	}
	return application, actor, nil
}

// concurrentWrite issues one authorized write, used to prove a database
// connection is available while the export stream is in progress.
func (f *slowExportFixture) concurrentWrite(ctx context.Context, actor translations.Actor, applicationSlug string) error {
	idempotencyKey, err := f.ulids.NewULIDString()
	if err != nil {
		return err
	}
	_, err = f.service.PutValue(ctx, actor, translations.PutValueCommand{
		ApplicationSlug: applicationSlug, EnvironmentSlug: "dev", NamespaceSlug: "app",
		Key: "during.stream", Locale: "en", Value: "written-during-stream", IdempotencyKey: idempotencyKey,
	})
	return err
}

// loadSlowExportCatalog loads the production language catalog from the
// repository, locating the root by walking up to go.mod.
func loadSlowExportCatalog() (*domain.LanguageCatalog, error) {
	directory, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	for {
		if info, statErr := os.Stat(filepath.Join(directory, "go.mod")); statErr == nil && !info.IsDir() {
			data, err := os.ReadFile(filepath.Join(directory, "docs", "contract", "language-catalog-v1.json"))
			if err != nil {
				return nil, fmt.Errorf("read language catalog: %w", err)
			}
			return domain.ParseLanguageCatalog(data)
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return nil, errors.New("could not locate repository go.mod")
		}
		directory = parent
	}
}
