package conformance

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/storage"
)

// ConfigSuite is the executable mapping for `make conformance SUITE=config`
// (implementation plan P1-001, REQ ARC-002, ARC-005, SEC-003). It runs the
// server configuration contract — defaults, both database selections,
// environment alias handling, retention ordering, secret files, and redaction
// — as shared cases under every selected backend leg. The cases are
// deliberately hermetic: every load passes an explicit environment list and
// an empty search path, so leg-process variables such as I18N_POSTGRES_DSN
// can never leak into a case.
func ConfigSuite() Suite {
	return Suite{
		Name: "config",
		Cases: []Case{
			{Name: "sqlite_default_selection", Requirements: []string{"ARC-002", "ARC-005"}, Run: configSQLiteDefaultSelection},
			{Name: "postgres_selection_matches_leg", Requirements: []string{"ARC-002", "ARC-005"}, Run: configPostgresSelectionMatchesLeg},
			{Name: "environment_aliases_fixture", Requirements: []string{"ARC-005"}, Run: configEnvironmentAliasesFixture},
			{Name: "retention_ordering_enforced", Requirements: []string{"ARC-005"}, Run: configRetentionOrderingEnforced},
			{Name: "secret_file_reference_enforced", Requirements: []string{"ARC-005", "SEC-003"}, Run: configSecretFileReferenceEnforced},
			{Name: "secret_redaction_effective_print", Requirements: []string{"ARC-005", "SEC-003"}, Run: configSecretRedactionEffectivePrint},
		},
	}
}

// hermeticLoad loads configuration with an explicit environment and no file
// search, so a case never reads the leg process environment or the host
// filesystem outside its own temporary directories. A zero-argument call must
// still pass an empty (non-nil) environment: a nil slice would make Load read
// os.Environ, which in a verification leg contains dispatcher variables.
func hermeticLoad(t *testing.T, env ...string) (config.Config, error) {
	t.Helper()
	if env == nil {
		env = []string{}
	}
	return config.Load(config.LoadOptions{Environ: env, SearchPaths: []string{}})
}

func mustHermeticLoad(t *testing.T, env ...string) config.Config {
	t.Helper()
	cfg, err := hermeticLoad(t, env...)
	if err != nil {
		t.Fatalf("load configuration %v: %v", env, err)
	}
	return cfg
}

func requireConfigErrorCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected configuration error %q, got nil", code)
	}
	var configErr *config.Error
	if !errors.As(err, &configErr) {
		t.Fatalf("error %v is not a *config.Error", err)
	}
	if configErr.Code != code {
		t.Fatalf("error code = %q, want %q (error: %v)", configErr.Code, code, err)
	}
}

func configSQLiteDefaultSelection(t *testing.T, _ *Context) {
	cfg := mustHermeticLoad(t)
	if cfg.Database.Driver != config.DriverSQLite {
		t.Fatalf("default driver = %q, want sqlite (ARC-002 zero-configuration default)", cfg.Database.Driver)
	}
	if cfg.Database.Path != config.DefaultSQLitePath {
		t.Fatalf("default path = %q, want %q", cfg.Database.Path, config.DefaultSQLitePath)
	}
	if cfg.HTTP.Mode != config.ModeLoopbackHTTP {
		t.Fatalf("default mode = %q, want %q", cfg.HTTP.Mode, config.ModeLoopbackHTTP)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("zero-configuration load produced warnings: %v", cfg.Warnings)
	}
}

// configPostgresSelectionMatchesLeg proves configuration selects each
// database backend and that the selection matches the leg the case runs
// under: the SQLite leg loads the zero-configuration default, the PostgreSQL
// leg loads an explicit driver+DSN selection built from the leg's own DSN.
func configPostgresSelectionMatchesLeg(t *testing.T, ctx *Context) {
	switch ctx.Backend {
	case storage.BackendSQLite:
		cfg := mustHermeticLoad(t)
		if cfg.Database.Driver != config.DriverSQLite {
			t.Fatalf("sqlite leg: driver = %q, want sqlite", cfg.Database.Driver)
		}
	case storage.BackendPostgreSQL:
		if strings.TrimSpace(ctx.Config.DSN) == "" {
			t.Fatalf("postgres leg has no DSN; the leg may not run")
		}
		cfg := mustHermeticLoad(t,
			"I18N_DATABASE__DRIVER=postgres",
			"I18N_DATABASE__DSN="+ctx.Config.DSN,
		)
		if cfg.Database.Driver != config.DriverPostgres {
			t.Fatalf("postgres leg: driver = %q, want postgres", cfg.Database.Driver)
		}
		if cfg.Database.DSN != ctx.Config.DSN {
			t.Fatal("postgres leg: loaded DSN does not match the leg DSN")
		}
		if cfg.Database.Path != "" {
			t.Fatalf("postgres leg: path = %q, want empty (SQLite default must not leak)", cfg.Database.Path)
		}
	default:
		t.Fatalf("unexpected leg backend %q", ctx.Backend)
	}
}

// configEnvironmentAliasesFixture executes the production cases of the
// published contract fixture docs/contract/fixtures/config/environment-aliases-v1.json
// (ADR-0018 section 2) against the production loader.
func configEnvironmentAliasesFixture(t *testing.T, _ *Context) {
	fixturePath := contractFixturePath(t, "config", "environment-aliases-v1.json")
	data, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read contract fixture %s: %v", fixturePath, err)
	}
	var fixture struct {
		Kind  string `json:"kind"`
		Cases []struct {
			Name     string            `json:"name"`
			Loader   string            `json:"loader"`
			Values   map[string]string `json:"values"`
			Expected struct {
				Status    string            `json:"status"`
				Effective map[string]string `json:"effective"`
				Warnings  []string          `json:"warnings"`
				Code      string            `json:"code"`
			} `json:"expected"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("decode contract fixture: %v", err)
	}
	if fixture.Kind != "environment-alias-cases" {
		t.Fatalf("fixture kind = %q, want environment-alias-cases", fixture.Kind)
	}

	for _, testCase := range fixture.Cases {
		if testCase.Loader != "production" {
			// The conformance-harness loader contract is owned by the
			// conformance harness configuration, not this suite.
			continue
		}
		env := make([]string, 0, len(testCase.Values))
		for name, value := range testCase.Values {
			env = append(env, name+"="+value)
		}
		sort.Strings(env)

		cfg, err := hermeticLoad(t, env...)
		if testCase.Expected.Status == "error" {
			requireConfigErrorCode(t, err, testCase.Expected.Code)
			continue
		}
		if err != nil {
			t.Fatalf("fixture case %q: load %v: %v", testCase.Name, env, err)
		}
		for key, want := range testCase.Expected.Effective {
			switch key {
			case "http.addr":
				if cfg.HTTP.Addr != want {
					t.Errorf("fixture case %q: http.addr = %q, want %q", testCase.Name, cfg.HTTP.Addr, want)
				}
			case "http.mode":
				if string(cfg.HTTP.Mode) != want {
					t.Errorf("fixture case %q: http.mode = %q, want %q", testCase.Name, cfg.HTTP.Mode, want)
				}
			case "database.dsn":
				if cfg.Database.DSN != want {
					t.Errorf("fixture case %q: database.dsn = %q, want %q", testCase.Name, cfg.Database.DSN, want)
				}
			default:
				t.Fatalf("fixture case %q uses unmapped effective key %q", testCase.Name, key)
			}
		}
		wantWarnings := append([]string{}, testCase.Expected.Warnings...)
		gotWarnings := append([]string{}, cfg.Warnings...)
		sort.Strings(wantWarnings)
		sort.Strings(gotWarnings)
		if strings.Join(gotWarnings, ",") != strings.Join(wantWarnings, ",") {
			t.Errorf("fixture case %q: warnings = %v, want %v", testCase.Name, gotWarnings, wantWarnings)
		}
	}
}

func configRetentionOrderingEnforced(t *testing.T, _ *Context) {
	// Idempotency retention shorter than job-result retention is invalid
	// (ADR-0003, ADR-0019); equality is valid.
	_, err := hermeticLoad(t,
		"I18N_RETENTION__IDEMPOTENCY_SECONDS=34560000",
		"I18N_RETENTION__JOB_RESULT_SECONDS=34560001",
	)
	requireConfigErrorCode(t, err, config.CodeInvalidConfiguration)

	cfg := mustHermeticLoad(t,
		"I18N_RETENTION__IDEMPOTENCY_SECONDS=34560000",
		"I18N_RETENTION__JOB_RESULT_SECONDS=34560000",
	)
	if cfg.Retention.Idempotency != cfg.Retention.JobResult {
		t.Fatalf("equal retention values rejected or altered: %+v", cfg.Retention)
	}
}

func configSecretFileReferenceEnforced(t *testing.T, _ *Context) {
	dir := t.TempDir()
	dsnPath := filepath.Join(dir, "dsn")
	const dsn = "postgresql://user:file-secret@db.example/i18n"
	if err := os.WriteFile(dsnPath, []byte(dsn+"\n"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	cfg := mustHermeticLoad(t,
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN_FILE="+dsnPath,
	)
	if cfg.Database.DSN != dsn {
		t.Fatalf("DSN = %q, want the secret file content without the trailing LF", cfg.Database.DSN)
	}
	if cfg.Database.DSNFile != dsnPath {
		t.Fatalf("DSNFile = %q, want %q", cfg.Database.DSNFile, dsnPath)
	}

	// Group/other-readable secret files are refused (ADR-0003).
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dsnPath, 0o644); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		_, err := hermeticLoad(t,
			"I18N_DATABASE__DRIVER=postgres",
			"I18N_DATABASE__DSN_FILE="+dsnPath,
		)
		requireConfigErrorCode(t, err, config.CodeSecretFile)
	}
}

func configSecretRedactionEffectivePrint(t *testing.T, _ *Context) {
	const secret = "postgresql://user:redaction-secret@db.example/i18n"
	cfg := mustHermeticLoad(t,
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN="+secret,
	)
	printed, err := cfg.MarshalEffectiveJSON()
	if err != nil {
		t.Fatalf("marshal effective configuration: %v", err)
	}
	output := string(printed)
	if strings.Contains(output, "redaction-secret") || strings.Contains(output, secret) {
		t.Fatalf("effective configuration print leaked the DSN:\n%s", output)
	}
	if !strings.Contains(output, config.RedactedPlaceholder) {
		t.Fatalf("effective configuration print did not redact the DSN:\n%s", output)
	}
	if !json.Valid(printed) {
		t.Fatalf("effective configuration print is not valid JSON:\n%s", output)
	}
}

// contractFixturePath resolves a docs/contract/fixtures path independently of
// the working directory: verification legs run from the repository root while
// ordinary unit tests run from the package directory.
func contractFixturePath(t *testing.T, elements ...string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve conformance source path")
	}
	root := filepath.Dir(filepath.Dir(file)) // conformance/ -> repository root
	parts := append([]string{root, "docs", "contract", "fixtures"}, elements...)
	return filepath.Join(parts...)
}
