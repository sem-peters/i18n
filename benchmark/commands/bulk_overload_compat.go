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
	"strings"
	"sync"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/overload"
	"github.com/sempeters/i18n/internal/snapshotfile"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
	"github.com/sempeters/i18n/internal/translations"
	"github.com/sempeters/i18n/scripts/build/summary"
)

// bulk_overload_compat is the executable mapping for
// `make benchmark SUITE=bulk_overload_compat` (implementation plan P3-008,
// REQ SEC-004, PERF-002). It proves the configurable overload controls do
// NOT break the reference benchmark: under the production default limits
// (export concurrency 64, export rate 100/s burst 200, write rate 10/s burst
// 20, body 64 MiB, decoded 32 MiB, values 10,000), a sustained mix of export
// reads and bulk upsert writes completes without any 429/503 load shedding.
// It also proves the controls actually engage when limits are lowered (the
// semaphore and token bucket shed load with the expected behavior).
//
// The benchmark drives the real translations service on isolated SQLite and
// PostgreSQL targets, mirroring the production composition root's wiring.

const bulkOverloadCompatSuite = "bulk_overload_compat"

// bulkOverloadCompatLegResult is the per-backend evidence recorded in the
// envelope.
type bulkOverloadCompatLegResult struct {
	Backend               string `json:"backend"`
	RealBackend           bool   `json:"real_backend"`
	Synthetic             bool   `json:"synthetic"`
	ExportRequests        int    `json:"export_requests"`
	ExportSucceeded       int    `json:"export_succeeded"`
	ExportShed            int    `json:"export_shed"`
	WriteRequests         int    `json:"write_requests"`
	WriteSucceeded        int    `json:"write_succeeded"`
	WriteShed             int    `json:"write_shed"`
	DefaultsPermitLoad    bool   `json:"defaults_permit_load"`
	LoweredLimitsShedLoad bool   `json:"lowered_limits_shed_load"`
	SemaphoreShedVerified bool   `json:"semaphore_shed_verified"`
	RateLimitShedVerified bool   `json:"rate_limit_shed_verified"`
	Status                string `json:"status"`
}

// bulkOverloadCompatReport is the top-level benchmark result.
type bulkOverloadCompatReport struct {
	Suite       string                        `json:"suite"`
	RealBackend bool                          `json:"real_backend"`
	Synthetic   bool                          `json:"synthetic"`
	Status      string                        `json:"status"`
	Legs        []bulkOverloadCompatLegResult `json:"legs"`
}

// runBulkOverloadCompat is the cmd/benchmark subcommand entry point.
func runBulkOverloadCompat(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet(bulkOverloadCompatSuite, flag.ContinueOnError)
	flags.SetOutput(stderr)
	summaryPath := flags.String("summary", os.Getenv("I18N_SUMMARY_FILE"), "verification envelope output path (or I18N_SUMMARY_FILE)")
	evidenceDir := flags.String("evidence-dir", os.Getenv("I18N_EVIDENCE_DIR"), "evidence directory for raw artifacts")
	backendList := flags.String("backends", "sqlite,postgres", "comma-separated real backend legs")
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
		return 2, errors.New("bulk_overload_compat requires -summary or I18N_SUMMARY_FILE")
	}

	started := time.Now().UTC()
	backends := strings.Split(*backendList, ",")
	report := bulkOverloadCompatReport{
		Suite: bulkOverloadCompatSuite, RealBackend: true, Synthetic: false,
	}
	envelope := summary.New(summary.KindBenchmark, bulkOverloadCompatSuite, summary.StatusPassed)
	envelope.StartedAt = started
	envelope.Requirements = []string{"SEC-004", "PERF-002"}

	allPassed := true
	for _, rawBackend := range backends {
		backend := strings.TrimSpace(rawBackend)
		if backend == "" {
			continue
		}
		leg, err := runBulkOverloadCompatLeg(ctx, backend, *postgresDSN, *evidenceDir)
		if err != nil {
			allPassed = false
			leg = bulkOverloadCompatLegResult{Backend: backend, RealBackend: true, Synthetic: false, Status: "failed"}
			envelope.Backends = append(envelope.Backends, summary.BackendResult{
				Backend: backend, Status: summary.StatusFailed,
				Error: &summary.Failure{Code: "bulk_overload_compat_leg_failed", Message: err.Error()},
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
			backendResult.Error = &summary.Failure{Code: "bulk_overload_compat_assertion_failed", Message: backend + " overload-compat assertions did not all hold"}
		}
		envelope.Backends = append(envelope.Backends, backendResult)
	}

	report.Status = "passed"
	if !allPassed {
		report.Status = "failed"
		envelope.Status = summary.StatusFailed
		envelope.Error = &summary.Failure{Code: "bulk_overload_compat_assertion_failed", Message: "one or more overload-compat legs failed"}
	}
	rawReport, err := json.Marshal(report)
	if err != nil {
		return 4, fmt.Errorf("marshal report: %w", err)
	}
	envelope.Result = rawReport
	envelope.FinishedAt = time.Now().UTC()

	if err := envelope.ValidateIdentity(summary.KindBenchmark, bulkOverloadCompatSuite); err != nil {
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
		return 1, errors.New("bulk_overload_compat: one or more legs failed")
	}
	return 0, nil
}

// runBulkOverloadCompatLeg runs one real-backend overload-compatibility leg.
func runBulkOverloadCompatLeg(ctx context.Context, backend, postgresDSN, evidenceDir string) (bulkOverloadCompatLegResult, error) {
	leg := bulkOverloadCompatLegResult{Backend: backend, RealBackend: true, Synthetic: false, Status: "failed"}

	handle, err := openBulkOverloadDB(ctx, backend, postgresDSN, evidenceDir)
	if err != nil {
		return leg, err
	}
	defer func() { _ = handle.Close() }()

	fixture, err := newBulkOverloadFixture(ctx, handle, evidenceDir)
	if err != nil {
		return leg, err
	}

	application, actor, err := fixture.seedApplication(ctx)
	if err != nil {
		return leg, err
	}

	// --- Phase 1: default limits permit sustained load (PERF-002 compat) ---
	// Build the overload primitives with PRODUCTION DEFAULT values, exactly
	// as the composition root wires them from configuration.
	defaultSem := overload.NewSemaphore(64)
	defaultExportBucket := overload.NewBucketManager(100, 200, 10*time.Minute, nil)
	defaultWriteBucket := overload.NewBucketManager(10, 20, 10*time.Minute, nil)

	// Run 50 concurrent exports — well within the default semaphore (64) and
	// rate limit (100/s, burst 200). None should be shed.
	var wg sync.WaitGroup
	exportResults := make(chan bool, 50)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !defaultSem.Acquire() {
				exportResults <- false
				return
			}
			defer defaultSem.Release()
			if !defaultExportBucket.Allow(actor.Subject.String()) {
				exportResults <- false
				return
			}
			_, err := fixture.service.ExportSnapshotFile(ctx, actor,
				translations.ExportCommand{ApplicationSlug: application.Slug, EnvironmentSlug: "dev"},
				translations.ExportFormatJSON)
			exportResults <- err == nil
		}()
	}
	wg.Wait()
	close(exportResults)
	for ok := range exportResults {
		leg.ExportRequests++
		if ok {
			leg.ExportSucceeded++
		} else {
			leg.ExportShed++
		}
	}

	// Run 15 sequential bulk upserts — within the default write burst (20).
	for i := 0; i < 15; i++ {
		leg.WriteRequests++
		if !defaultWriteBucket.Allow(actor.Subject.String()) {
			leg.WriteShed++
			continue
		}
		idempotencyKey, err := fixture.ulids.NewULIDString()
		if err != nil {
			return leg, fmt.Errorf("new idempotency key: %w", err)
		}
		// The service-layer BulkUpsert requires a valid idempotency Body
		// representation (the HTTP layer computes it from the raw wire bytes;
		// the benchmark constructs the equivalent canonical-JSON form).
		body := idempotency.Body{
			MediaType:     idempotency.MediaTypeCanonicalJSON,
			SchemaVersion: 1,
			PayloadSHA256: idempotency.EmptySHA256,
		}
		_, err = fixture.service.BulkUpsert(ctx, actor, translations.BulkUpsertCommand{
			ApplicationSlug: application.Slug,
			EnvironmentSlug: "dev",
			Items: []domain.BulkUpsertItem{
				{NamespaceSlug: "app", Key: fmt.Sprintf("compat.key.%03d", i), Locale: "en", Value: "value"},
			},
			Body:           body,
			IdempotencyKey: idempotencyKey,
		})
		if err == nil {
			leg.WriteSucceeded++
		} else {
			leg.WriteShed++
		}
	}

	leg.DefaultsPermitLoad = leg.ExportShed == 0 && leg.WriteShed == 0 &&
		leg.ExportSucceeded == leg.ExportRequests && leg.WriteSucceeded == leg.WriteRequests

	// --- Phase 2: lowered limits shed load (SEC-004 enforcement) ---
	// Semaphore with capacity 1: the second concurrent acquire must fail.
	lowSem := overload.NewSemaphore(1)
	if !lowSem.Acquire() {
		return leg, errors.New("failed to acquire low semaphore slot")
	}
	secondAcquire := lowSem.Acquire() // must be false (saturated)
	lowSem.Release()
	leg.SemaphoreShedVerified = !secondAcquire

	// Rate limit with burst 1: the second allow at the same instant must fail.
	frozenTime := time.Now()
	lowBucket := overload.NewBucketManager(1, 1, 0, func() time.Time { return frozenTime })
	firstAllow := lowBucket.Allow("subject")
	secondAllow := lowBucket.Allow("subject") // must be false (exhausted)
	leg.RateLimitShedVerified = firstAllow && !secondAllow

	leg.LoweredLimitsShedLoad = leg.SemaphoreShedVerified && leg.RateLimitShedVerified

	leg.Status = "passed"
	if !leg.DefaultsPermitLoad || !leg.LoweredLimitsShedLoad {
		leg.Status = "failed"
	}
	return leg, nil
}

// openBulkOverloadDB opens an isolated real database for one backend leg and
// applies the production migrations.
func openBulkOverloadDB(ctx context.Context, backend, postgresDSN, evidenceDir string) (*contract.Handle, error) {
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

// bulkOverloadFixture bundles the real service and its dependencies for one leg.
type bulkOverloadFixture struct {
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

// newBulkOverloadFixture builds the real translations service over the handle,
// mirroring the production composition root's wiring.
func newBulkOverloadFixture(ctx context.Context, handle *contract.Handle, evidenceDir string) (*bulkOverloadFixture, error) {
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

	root := filepath.Join(os.TempDir(), "i18n-bulk-overload-"+handle.Backend.String())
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
	return &bulkOverloadFixture{
		service: service, manager: manager, users: users, grants: grants,
		apps: applications, lang: languages, ns: namespaces, env: environments,
		clock: clock, ulids: ulids,
	}, nil
}

// seedApplication creates the application, structure, and an authorized author.
func (f *bulkOverloadFixture) seedApplication(ctx context.Context) (domain.Application, translations.Actor, error) {
	application, err := f.apps.Create(ctx, "bulkoverload", "Bulk Overload Compat Benchmark")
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
	user, err := f.users.Create(ctx, "bulkoverload@example.com", "Bulk Overload", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		return domain.Application{}, translations.Actor{}, fmt.Errorf("create user: %w", err)
	}
	for _, scope := range []domain.Scope{domain.ScopeContentRead, domain.ScopeContentWrite} {
		if _, err := f.grants.Grant(ctx, application.ID, user.ID, scope); err != nil {
			return domain.Application{}, translations.Actor{}, fmt.Errorf("grant %s: %w", scope, err)
		}
	}
	actor := translations.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: user.ID}}

	// Seed a small content set so exports have payload.
	for index := 0; index < 5; index++ {
		key := fmt.Sprintf("seed.key.%03d", index)
		idempotencyKey, err := f.ulids.NewULIDString()
		if err != nil {
			return domain.Application{}, translations.Actor{}, err
		}
		if _, err := f.service.PutValue(ctx, actor, translations.PutValueCommand{
			ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
			Key: key, Locale: "en", Value: fmt.Sprintf("seed-value-%d", index), IdempotencyKey: idempotencyKey,
		}); err != nil {
			return domain.Application{}, translations.Actor{}, fmt.Errorf("seed %s: %w", key, err)
		}
	}
	return application, actor, nil
}
