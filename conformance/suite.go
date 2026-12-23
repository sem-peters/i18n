package conformance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// Case is one backend-neutral conformance scenario. Requirements are emitted
// in the subtest name so acceptance evidence remains traceable to the plan.
type Case struct {
	Name         string
	Requirements []string
	Run          func(*testing.T, *Context)
}

// EvidenceName is the exact case component emitted by RunWithBackends. The
// verification adapter must use this same value when it validates raw events;
// maintaining a second naming algorithm would allow evidence to drift.
func (c Case) EvidenceName() string {
	name := c.Name
	if len(c.Requirements) > 0 {
		name += "[" + joinRequirements(c.Requirements) + "]"
	}
	return name
}

// Suite describes a reusable shared suite. The same Cases and Migrations are
// executed for every selected backend; no backend-specific test body is needed.
type Suite struct {
	Name           string
	Migrations     []storage.Migration
	MigrationHooks storage.MigrationHooks
	MigrationTable string
	Cases          []Case
}

// Validate rejects suite definitions that cannot produce complete, unambiguous
// case evidence. In particular, duplicate case names must never be silently
// collapsed by a raw-event consumer.
func (s Suite) Validate() error {
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("conformance suite name is required")
	}
	if len(s.Cases) == 0 {
		return fmt.Errorf("conformance suite %q has no cases; an empty suite is not evidence", s.Name)
	}
	seenNames := make(map[string]struct{}, len(s.Cases))
	seenEvidenceNames := make(map[string]struct{}, len(s.Cases))
	for _, testCase := range s.Cases {
		if strings.TrimSpace(testCase.Name) == "" {
			return fmt.Errorf("conformance suite %q contains an unnamed case", s.Name)
		}
		if testCase.Name != strings.TrimSpace(testCase.Name) || strings.ContainsAny(testCase.Name, "/\x00 \t\r\n") {
			return fmt.Errorf("conformance case name %q is not a stable raw-event name", testCase.Name)
		}
		if testCase.Run == nil {
			return fmt.Errorf("conformance case %q has no Run function", testCase.Name)
		}
		if _, ok := seenNames[testCase.Name]; ok {
			return fmt.Errorf("duplicate conformance case %q", testCase.Name)
		}
		seenNames[testCase.Name] = struct{}{}
		evidenceName := testCase.EvidenceName()
		if _, ok := seenEvidenceNames[evidenceName]; ok {
			return fmt.Errorf("duplicate conformance case evidence name %q", evidenceName)
		}
		seenEvidenceNames[evidenceName] = struct{}{}
		seenRequirements := make(map[string]struct{}, len(testCase.Requirements))
		for _, requirement := range testCase.Requirements {
			if strings.TrimSpace(requirement) == "" || requirement != strings.TrimSpace(requirement) || strings.ContainsAny(requirement, ",[]/") {
				return fmt.Errorf("conformance case %q has invalid requirement %q", testCase.Name, requirement)
			}
			if _, ok := seenRequirements[requirement]; ok {
				return fmt.Errorf("conformance case %q repeats requirement %q", testCase.Name, requirement)
			}
			seenRequirements[requirement] = struct{}{}
		}
	}
	return nil
}

// ExpectedCaseNames returns the complete ordered set of case components that a
// verification leg must contain. It is intentionally derived from Cases, not a
// separately maintained manifest that can become stale.
func (s Suite) ExpectedCaseNames() []string {
	names := make([]string, 0, len(s.Cases))
	for _, testCase := range s.Cases {
		names = append(names, testCase.EvidenceName())
	}
	return names
}

// ValidateRawCaseEvents validates the case-level terminal events in a raw go
// test JSON stream. The command adapter retains responsibility for process
// exit status and root/backend events; this function makes the case evidence
// exact: every expected case passes once, and missing, unexpected, duplicate,
// or other-backend case evidence is rejected.
//
// Nested t.Run subtests inside a case are legitimate Go testing practice.
// Their events are attributed to the enclosing case (which must still be a
// registered case on the leg's backend), but only case-level events count
// toward exactly-once evidence: the case's own terminal event is emitted
// after all subtests complete and already reflects their outcome, so a
// nested pass can never substitute for a missing case pass and a nested
// failure surfaces as the case's own fail event.
//
// It is kept here so the command owner can wire one small call into
// cmd/conformance without duplicating the suite's naming and case manifest.
func ValidateRawCaseEvents(rawEvents []json.RawMessage, rootTest, backend string, suite Suite) error {
	if err := suite.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(rootTest) == "" || strings.Contains(rootTest, "/") {
		return fmt.Errorf("invalid root test name %q", rootTest)
	}
	parsedBackend, err := storage.ParseBackend(backend)
	if err != nil {
		return fmt.Errorf("parse evidence backend: %w", err)
	}
	expected := make(map[string]struct{}, len(suite.Cases))
	for _, testCase := range suite.Cases {
		expected[testCase.EvidenceName()] = struct{}{}
	}
	started := make(map[string]struct{}, len(suite.Cases))
	passed := make(map[string]struct{}, len(suite.Cases))
	for index, raw := range rawEvents {
		var event struct {
			Action string `json:"Action"`
			Test   string `json:"Test"`
		}
		if err := json.Unmarshal(raw, &event); err != nil {
			return fmt.Errorf("decode raw case event %d: %w", index, err)
		}
		eventBackend, caseName, nested, ok := splitRawCaseTest(rootTest, event.Test)
		if !ok {
			continue
		}
		if eventBackend != parsedBackend.String() {
			// A leg is run in a separate process with exactly one backend. Even
			// an output event for another backend therefore indicates contaminated
			// evidence, not merely an event that can be ignored.
			return fmt.Errorf("other-backend case evidence %q in %s leg", event.Test, parsedBackend)
		}
		switch event.Action {
		case "run":
			if _, ok := expected[caseName]; !ok {
				return fmt.Errorf("unexpected case evidence %q", event.Test)
			}
			if nested {
				// A nested t.Run subtest start belongs to the enclosing case;
				// only the case-level start counts toward exactly-once evidence.
				continue
			}
			if _, ok := started[caseName]; ok {
				return fmt.Errorf("duplicate case start evidence for %q", event.Test)
			}
			started[caseName] = struct{}{}
		case "pass":
			if _, ok := expected[caseName]; !ok {
				return fmt.Errorf("unexpected case evidence %q", event.Test)
			}
			if nested {
				// A nested t.Run subtest pass belongs to the enclosing case and
				// never counts as the case's own pass: the case-level pass event
				// is emitted only after every subtest completed, and a failing
				// subtest fails the case's own terminal event instead.
				continue
			}
			if _, ok := passed[caseName]; ok {
				return fmt.Errorf("duplicate case pass evidence for %q", event.Test)
			}
			passed[caseName] = struct{}{}
		case "fail", "skip":
			return fmt.Errorf("case evidence %q has terminal action %q", event.Test, event.Action)
		}
	}
	missing := make([]string, 0)
	for _, testCase := range suite.Cases {
		name := testCase.EvidenceName()
		if _, ok := passed[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) != 0 {
		return fmt.Errorf("missing expected case evidence: %s", strings.Join(missing, ", "))
	}
	return nil
}

// splitRawCaseTest splits a raw go test event name into its backend and case
// components. Case evidence lives at exactly rootTest/backend/case; deeper
// paths are nested t.Run subtests inside a case and are attributed to the
// enclosing case (nested=true). Suite.Validate forbids "/" in case names and
// requirements, so the first path segment after the backend unambiguously
// identifies the registered case a nested event belongs to.
func splitRawCaseTest(rootTest, testName string) (backend, caseName string, nested bool, ok bool) {
	prefix := rootTest + "/"
	if !strings.HasPrefix(testName, prefix) {
		return "", "", false, false
	}
	remainder := strings.TrimPrefix(testName, prefix)
	parts := strings.SplitN(remainder, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false, false
	}
	caseParts := strings.SplitN(parts[1], "/", 2)
	if caseParts[0] == "" {
		return "", "", false, false
	}
	return parts[0], caseParts[0], len(caseParts) == 2, true
}

// Context contains only generic infrastructure and fixtures. Domain suites can
// add their own repositories and fixtures without changing this package.
type Context struct {
	T        *testing.T
	Backend  storage.Backend
	Config   BackendConfig
	DB       *sql.DB
	Storage  *storage.Handle
	Clock    *testutil.ManualClock
	ULIDs    *testutil.DeterministicULIDGenerator
	Failures *testutil.CrashPoints
	Migrator storage.Migrator

	// Directory is the fresh parent supplied to OpenIsolated for this case.
	// SQLite creates one private child below it; PostgreSQL does not use it.
	// Keeping it here lets cleanup evidence inspect the actual private target
	// rather than trusting the adapter's cleanup return value.
	Directory string
}

// NewContext opens an isolated target and applies the supplied migrations.
// Cleanup is registered with testing.T and is idempotent through Handle.Close.
func NewContext(t *testing.T, config BackendConfig, suite Suite) (*Context, error) {
	t.Helper()
	config, err := normalizeBackendConfig(config)
	if err != nil {
		return nil, err
	}
	if config.Backend == storage.BackendPostgreSQL && strings.TrimSpace(config.DSN) == "" {
		return nil, fmt.Errorf("%w: no DSN configured", storage.ErrPostgreSQLUnavailable)
	}
	setupCtx, cancelSetup := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelSetup()
	opener, err := openerForBackend(config.Backend)
	if err != nil {
		return nil, err
	}
	directory := t.TempDir()
	handle, err := storage.OpenIsolated(setupCtx, storage.Config{
		Backend:   config.Backend,
		DSN:       config.DSN,
		Directory: directory,
	}, opener)
	if err != nil {
		return nil, err
	}
	closeWithError := func(err error) (*Context, error) {
		closeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if closeErr := handle.CloseContext(closeCtx); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close setup database: %w", closeErr))
		}
		return nil, err
	}
	clock := testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	migrator := storage.Migrator{
		Backend:    config.Backend,
		Migrations: suite.Migrations,
		Hooks:      suite.MigrationHooks,
		Table:      suite.MigrationTable,
		Now:        clock.Now,
	}
	if len(suite.Migrations) > 0 || suite.MigrationTable != "" || hasMigrationHooks(suite.MigrationHooks) {
		if err := migrator.Migrate(setupCtx, handle.DB); err != nil {
			return closeWithError(fmt.Errorf("apply conformance migrations: %w", err))
		}
	}
	conformanceCtx := &Context{
		T:         t,
		Backend:   config.Backend,
		Config:    config,
		DB:        handle.DB,
		Storage:   handle,
		Clock:     clock,
		ULIDs:     testutil.NewDeterministicULIDGenerator(clock, 1),
		Failures:  testutil.NewCrashPoints(),
		Migrator:  migrator,
		Directory: directory,
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := handle.CloseContext(closeCtx); err != nil {
			t.Errorf("close %s conformance database: %v", config.Backend, err)
		}
	})
	return conformanceCtx, nil
}

func normalizeBackendConfig(config BackendConfig) (BackendConfig, error) {
	backend, err := storage.ParseBackend(config.Backend.String())
	if err != nil {
		return BackendConfig{}, err
	}
	config.Backend = backend
	// OpenIsolated deliberately treats a supplied SQLite DSN as caller-owned.
	// Such a target cannot provide per-case isolation or ownership-safe cleanup,
	// so the conformance composition root must use an empty DSN and a fresh
	// directory instead of silently sharing a database between cases.
	if backend == storage.BackendSQLite && strings.TrimSpace(config.DSN) != "" {
		return BackendConfig{}, fmt.Errorf("SQLite conformance DSN must be empty for an isolated private target; got a caller-owned DSN")
	}
	return config, nil
}

func normalizeBackendConfigs(configs []BackendConfig) ([]BackendConfig, error) {
	if len(configs) == 0 {
		return nil, fmt.Errorf("conformance suite has no backend legs")
	}
	normalized := make([]BackendConfig, 0, len(configs))
	seen := make(map[storage.Backend]struct{}, len(configs))
	for _, config := range configs {
		config, err := normalizeBackendConfig(config)
		if err != nil {
			return nil, fmt.Errorf("conformance backend configuration: %w", err)
		}
		if _, ok := seen[config.Backend]; ok {
			return nil, fmt.Errorf("duplicate conformance backend %q", config.Backend)
		}
		seen[config.Backend] = struct{}{}
		normalized = append(normalized, config)
	}
	return normalized, nil
}

func validateRequiredBackendSelection(configs []BackendConfig, required bool) error {
	if !required {
		return nil
	}
	for _, config := range configs {
		backend, err := storage.ParseBackend(config.Backend.String())
		if err != nil {
			return err
		}
		if backend == storage.BackendPostgreSQL {
			return nil
		}
	}
	return fmt.Errorf("PostgreSQL is required but no PostgreSQL backend leg was selected")
}

func postgresRequiredFromEnv() (bool, error) {
	required, _, err := ResolveRequirePostgres(os.LookupEnv)
	return required, err
}

// openerForBackend is the conformance composition root's explicit adapter
// selection. The neutral storage package never chooses a concrete driver.
func openerForBackend(backend storage.Backend) (storage.Opener, error) {
	switch backend {
	case storage.BackendSQLite:
		return sqlite.Opener{}, nil
	case storage.BackendPostgreSQL:
		return postgres.Opener{}, nil
	default:
		return nil, fmt.Errorf("no storage opener for backend %q", backend)
	}
}

func hasMigrationHooks(hooks storage.MigrationHooks) bool {
	return hooks.BeforeMigrate != nil || hooks.AfterMigrate != nil || hooks.BeforeMigration != nil || hooks.AfterMigration != nil
}

// Run executes a suite using BackendConfigsFromEnv.
func (s Suite) Run(t *testing.T) {
	t.Helper()
	configs, err := BackendConfigsFromEnv()
	if err != nil {
		t.Fatalf("conformance configuration: %v", err)
	}
	required, err := postgresRequiredFromEnv()
	if err != nil {
		t.Fatalf("conformance configuration: %v", err)
	}
	// BackendConfigsFromEnv quite correctly returns only the selected legs.
	// Check the independent required flag here as well, so "sqlite" plus
	// I18N_REQUIRE_POSTGRES=1 cannot accidentally certify an omitted leg.
	if err := validateRequiredBackendSelection(configs, required); err != nil {
		t.Fatalf("conformance configuration: %v", err)
	}
	s.RunWithBackends(t, configs)
}

// RunWithBackends is the explicit runner used by CI wrappers and tests. A
// missing optional PostgreSQL DSN skips the PostgreSQL parent subtest. A DSN
// that is present but cannot connect is always fatal, as is any required leg.
func (s Suite) RunWithBackends(t *testing.T, configs []BackendConfig) {
	t.Helper()
	if err := s.Validate(); err != nil {
		t.Fatalf("invalid conformance suite: %v", err)
	}
	required := false
	for _, config := range configs {
		required = required || config.Required
	}
	if err := validateRequiredBackendSelection(configs, required); err != nil {
		t.Fatalf("conformance backend configuration: %v", err)
	}
	normalized, err := normalizeBackendConfigs(configs)
	if err != nil {
		t.Fatalf("conformance backend configuration: %v", err)
	}
	for _, config := range normalized {
		config := config
		t.Run(config.Backend.String(), func(t *testing.T) {
			if config.Backend == storage.BackendPostgreSQL && strings.TrimSpace(config.DSN) == "" {
				if config.Required {
					t.Fatalf("PostgreSQL is required but %s is not set", EnvConformancePostgresDSN)
				}
				t.Skipf("PostgreSQL unavailable: set %s to a real DSN; this backend was not run", EnvConformancePostgresDSN)
				return
			}
			for _, testCase := range s.Cases {
				testCase := testCase
				name := testCase.EvidenceName()
				t.Run(name, func(t *testing.T) {
					// A shared case is evidence only when it actually ran. SkipNow
					// runs cleanups, so this check also covers a case that calls
					// t.Skip after opening its target (including parallel cases).
					t.Cleanup(func() {
						if t.Skipped() {
							t.Errorf("conformance case %q skipped; complete expected case evidence is required", name)
						}
					})
					ctx, err := NewContext(t, config, s)
					if err != nil {
						if config.Backend == storage.BackendPostgreSQL && errors.Is(err, storage.ErrPostgreSQLUnavailable) && !config.Required && config.DSN == "" {
							t.Skipf("PostgreSQL unavailable: %v", err)
							return
						}
						t.Fatalf("open %s conformance target: %v", config.Backend, err)
					}
					testCase.Run(t, ctx)
				})
			}
		})
	}
}

func joinRequirements(requirements []string) string {
	return strings.Join(requirements, ",")
}

// NextULID returns the next deterministic fixture identifier.
func (c *Context) NextULID() ULID {
	c.T.Helper()
	value, err := c.ULIDs.NewULID()
	if err != nil {
		c.T.Fatalf("generate deterministic ULID: %v", err)
	}
	return value
}

// ULID is an alias that keeps conformance fixture signatures compact.
type ULID = testutil.ULID

// WithTx uses the context's crash points when no other hooks are supplied.
func (c *Context) WithTx(ctx context.Context, options storage.TxOptions, fn func(context.Context, *sql.Tx) error) error {
	if options.Hooks == nil {
		options.Hooks = c.Failures
	}
	return storage.WithTx(ctx, c.DB, options, fn)
}

// Rebind adapts a question-mark query to the current backend.
func (c *Context) Rebind(query string) string { return c.Backend.Rebind(query) }
