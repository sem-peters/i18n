package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoadDefaultsZeroConfiguration_ARC002_ARC005(t *testing.T) {
	cfg := mustLoad(t)

	if cfg.HTTP.Addr != "127.0.0.1:8080" {
		t.Errorf("HTTP.Addr = %q, want 127.0.0.1:8080", cfg.HTTP.Addr)
	}
	if cfg.HTTP.Mode != ModeLoopbackHTTP {
		t.Errorf("HTTP.Mode = %q, want %q", cfg.HTTP.Mode, ModeLoopbackHTTP)
	}
	if cfg.HTTP.ReadHeaderTimeout != 10*time.Second {
		t.Errorf("ReadHeaderTimeout = %s, want 10s", cfg.HTTP.ReadHeaderTimeout)
	}
	if cfg.HTTP.ReadBodyTimeout != 30*time.Second {
		t.Errorf("ReadBodyTimeout = %s, want 30s", cfg.HTTP.ReadBodyTimeout)
	}
	if cfg.HTTP.IdleTimeout != 120*time.Second {
		t.Errorf("IdleTimeout = %s, want 120s", cfg.HTTP.IdleTimeout)
	}
	if cfg.HTTP.GracefulShutdownTimeout != 30*time.Second {
		t.Errorf("GracefulShutdownTimeout = %s, want 30s", cfg.HTTP.GracefulShutdownTimeout)
	}
	if cfg.HTTP.TLS.Enabled {
		t.Error("TLS.Enabled = true, want false for the loopback default")
	}

	// ARC-002: embedded SQLite is the zero-configuration default.
	if cfg.Database.Driver != DriverSQLite {
		t.Errorf("Database.Driver = %q, want %q", cfg.Database.Driver, DriverSQLite)
	}
	if cfg.Database.Path != "./data/i18n.db" {
		t.Errorf("Database.Path = %q, want ./data/i18n.db", cfg.Database.Path)
	}
	if cfg.Database.DSN != "" || cfg.Database.DSNFile != "" {
		t.Errorf("SQLite default must not carry a DSN: %+v", cfg.Database)
	}

	if cfg.Auth.Session.IdleTimeout != 7*24*time.Hour {
		t.Errorf("Session.IdleTimeout = %s, want 168h (7 days)", cfg.Auth.Session.IdleTimeout)
	}
	if cfg.Auth.Session.AbsoluteTimeout != 30*24*time.Hour {
		t.Errorf("Session.AbsoluteTimeout = %s, want 720h (30 days)", cfg.Auth.Session.AbsoluteTimeout)
	}
	if cfg.Auth.Session.RotationInterval != 24*time.Hour {
		t.Errorf("Session.RotationInterval = %s, want 24h", cfg.Auth.Session.RotationInterval)
	}
	if cfg.Auth.LoginRateLimit != (LoginRateLimitConfig{PerIPPerMinute: 30, PerIPBurst: 10, PerAccountPerMinute: 10, PerAccountBurst: 5}) {
		t.Errorf("LoginRateLimit = %+v, want defaults-v1.json values", cfg.Auth.LoginRateLimit)
	}

	if cfg.Retention.Idempotency != 400*24*time.Hour {
		t.Errorf("Retention.Idempotency = %s, want 400 days", cfg.Retention.Idempotency)
	}
	if cfg.Retention.JobResult != 30*24*time.Hour {
		t.Errorf("Retention.JobResult = %s, want 30 days", cfg.Retention.JobResult)
	}
	if cfg.Retention.RealtimeReplay != 7*24*time.Hour {
		t.Errorf("Retention.RealtimeReplay = %s, want 7 days", cfg.Retention.RealtimeReplay)
	}
	if cfg.Retention.Audit != 400*24*time.Hour {
		t.Errorf("Retention.Audit = %s, want 400 days", cfg.Retention.Audit)
	}

	if cfg.Provider.Google.CredentialsJSON != "" || cfg.Provider.Google.CredentialsFile != "" || cfg.Provider.Google.Applications != nil {
		t.Errorf("Provider.Google = %+v, want empty", cfg.Provider.Google)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("Warnings = %v, want none", cfg.Warnings)
	}
}

func TestSQLiteDefaultWhenNoConfigProvided_ARC002(t *testing.T) {
	cfg := mustLoad(t)
	if cfg.Database.Driver != DriverSQLite || cfg.Database.Path != DefaultSQLitePath {
		t.Fatalf("default database = %+v, want SQLite at %s", cfg.Database, DefaultSQLitePath)
	}
}

func TestPostgresSelectionViaEnvironment_ARC002(t *testing.T) {
	cfg := mustLoad(t,
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN=postgresql://user:pass@db.example/i18n",
	)
	if cfg.Database.Driver != DriverPostgres {
		t.Fatalf("Driver = %q, want postgres", cfg.Database.Driver)
	}
	if cfg.Database.DSN != "postgresql://user:pass@db.example/i18n" {
		t.Fatalf("DSN = %q, want the configured value", cfg.Database.DSN)
	}
	if cfg.Database.Path != "" {
		t.Fatalf("Path = %q, want empty for PostgreSQL (SQLite default must not leak)", cfg.Database.Path)
	}
}

func TestPostgresSelectionViaYAML_ARC002(t *testing.T) {
	cfg := mustLoadWithYAML(t, `
database:
  driver: postgres
  dsn: postgresql://yaml:secret@db.example/i18n
`)
	if cfg.Database.Driver != DriverPostgres {
		t.Fatalf("Driver = %q, want postgres", cfg.Database.Driver)
	}
	if cfg.Database.DSN != "postgresql://yaml:secret@db.example/i18n" {
		t.Fatalf("DSN = %q, want the YAML value", cfg.Database.DSN)
	}
}

func TestPostgresRequiresDSN_ARC005(t *testing.T) {
	_, err := loadForTest(t, "I18N_DATABASE__DRIVER=postgres")
	requireErrorCode(t, err, CodeInvalidConfiguration)
}

func TestSQLiteRejectsDSN_ARC005(t *testing.T) {
	_, err := loadForTest(t, "I18N_DATABASE__DSN=postgresql://user:pass@db.example/i18n")
	requireErrorCode(t, err, CodeInvalidConfiguration)

	// An inapplicable DSN file reference is rejected before the file is read:
	// the error must be the applicability error, not a file error.
	_, err = loadForTest(t, "I18N_DATABASE__DSN_FILE=/nonexistent/secret-dsn")
	configErr := requireErrorCode(t, err, CodeInvalidConfiguration)
	if configErr.Key != "database.dsn" {
		t.Fatalf("error key = %q, want database.dsn", configErr.Key)
	}
}

func TestPostgresRejectsSQLitePath_ARC005(t *testing.T) {
	_, err := loadForTest(t,
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN=postgresql://user:pass@db.example/i18n",
		"I18N_DATABASE__PATH=/data/i18n.db",
	)
	requireErrorCode(t, err, CodeInvalidConfiguration)
}

func TestInvalidDriverRejected_ARC005(t *testing.T) {
	// ADR-0003: database.driver is exactly sqlite or postgres. Storage-level
	// aliases accepted by the conformance harness are invalid here.
	for _, driver := range []string{"mysql", "postgresql", "pgx", "sqlite3", "SQLITE", ""} {
		t.Run(driver, func(t *testing.T) {
			if driver == "" {
				t.Skip("empty means unset and selects the SQLite default")
			}
			_, err := loadForTest(t, "I18N_DATABASE__DRIVER="+driver)
			requireErrorCode(t, err, CodeInvalidValue)
		})
	}
}

func TestPrecedenceEnvironmentOverYAMLOverDefault_ARC005(t *testing.T) {
	const yaml = `
http:
  addr: 10.0.0.5:9000
  mode: non-loopback-http
retention:
  jobResultSeconds: 3000000
`
	// YAML only: YAML beats defaults.
	cfg := mustLoadWithYAML(t, yaml)
	if cfg.HTTP.Addr != "10.0.0.5:9000" {
		t.Errorf("Addr = %q, want the YAML value", cfg.HTTP.Addr)
	}
	if cfg.Retention.JobResult != 3000000*time.Second {
		t.Errorf("JobResult = %s, want 3000000s", cfg.Retention.JobResult)
	}
	if cfg.Retention.Idempotency != DefaultIdempotencyRetention {
		t.Errorf("Idempotency = %s, want the default", cfg.Retention.Idempotency)
	}

	// Environment beats YAML for the same key; YAML still applies elsewhere.
	cfg = mustLoadWithYAML(t, yaml, "I18N_HTTP__ADDR=10.0.0.9:9100")
	if cfg.HTTP.Addr != "10.0.0.9:9100" {
		t.Errorf("Addr = %q, want the environment value", cfg.HTTP.Addr)
	}
	if cfg.Retention.JobResult != 3000000*time.Second {
		t.Errorf("JobResult = %s, want the YAML value to survive", cfg.Retention.JobResult)
	}
}

func TestSecretFileReplacesScalarAcrossLayers_ARC005(t *testing.T) {
	dsnFile := writeSecretFile(t, "dsn", "postgresql://file:file-secret@db.example/i18n\n")
	const yamlScalar = "database:\n  driver: postgres\n  dsn: postgresql://yaml:yaml-secret@db.example/i18n\n"

	t.Run("environment file beats YAML scalar", func(t *testing.T) {
		cfg := mustLoadWithYAML(t, yamlScalar, "I18N_DATABASE__DSN_FILE="+dsnFile)
		if cfg.Database.DSN != "postgresql://file:file-secret@db.example/i18n" {
			t.Fatalf("DSN = %q, want the file content (layer 4 beats layer 2)", cfg.Database.DSN)
		}
		if cfg.Database.DSNFile != dsnFile {
			t.Fatalf("DSNFile = %q, want %q", cfg.Database.DSNFile, dsnFile)
		}
	})

	t.Run("YAML file beats environment scalar", func(t *testing.T) {
		cfg := mustLoadWithYAML(t,
			"database:\n  driver: postgres\n  dsnFile: "+dsnFile+"\n",
			"I18N_DATABASE__DSN=postgresql://env:env-secret@db.example/i18n",
		)
		if cfg.Database.DSN != "postgresql://file:file-secret@db.example/i18n" {
			t.Fatalf("DSN = %q, want the file content (layer 4 beats layer 3)", cfg.Database.DSN)
		}
	})

	t.Run("environment file beats YAML file", func(t *testing.T) {
		otherFile := writeSecretFile(t, "other-dsn", "postgresql://env-file:env-file-secret@db.example/i18n")
		cfg := mustLoadWithYAML(t,
			"database:\n  driver: postgres\n  dsnFile: "+dsnFile+"\n",
			"I18N_DATABASE__DSN_FILE="+otherFile,
		)
		if cfg.Database.DSN != "postgresql://env-file:env-file-secret@db.example/i18n" {
			t.Fatalf("DSN = %q, want the environment-selected file", cfg.Database.DSN)
		}
		if cfg.Database.DSNFile != otherFile {
			t.Fatalf("DSNFile = %q, want %q", cfg.Database.DSNFile, otherFile)
		}
	})
}

func TestScalarAndFileMutuallyExclusiveAtSameLayer_ARC005(t *testing.T) {
	dsnFile := writeSecretFile(t, "dsn", "postgresql://file:secret@db.example/i18n")

	t.Run("environment scalar plus environment file", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_DATABASE__DRIVER=postgres",
			"I18N_DATABASE__DSN=postgresql://env:secret@db.example/i18n",
			"I18N_DATABASE__DSN_FILE="+dsnFile,
		)
		requireErrorCode(t, err, CodeMutuallyExclusive)
	})

	t.Run("YAML scalar plus YAML file", func(t *testing.T) {
		_, err := loadWithYAML(t, `
database:
  driver: postgres
  dsn: postgresql://yaml:secret@db.example/i18n
  dsnFile: `+dsnFile+`
`)
		requireErrorCode(t, err, CodeMutuallyExclusive)
	})

	t.Run("google credentials scalar plus file in environment", func(t *testing.T) {
		credFile := writeSecretFile(t, "google.json", `{"type":"service_account"}`)
		_, err := loadForTest(t,
			"I18N_PROVIDER__GOOGLE__CREDENTIALS_JSON={\"type\":\"service_account\"}",
			"I18N_PROVIDER__GOOGLE__CREDENTIALS_FILE="+credFile,
		)
		requireErrorCode(t, err, CodeMutuallyExclusive)
	})
}

func TestConfigFileSelection_ARC005(t *testing.T) {
	const yaml = "http:\n  addr: 127.0.0.1:9001\n"

	t.Run("explicit flag path", func(t *testing.T) {
		path := writeTempFile(t, "flag.yaml", yaml)
		cfg, err := Load(LoadOptions{ConfigFile: path, Environ: []string{}, SearchPaths: []string{}})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.HTTP.Addr != "127.0.0.1:9001" {
			t.Fatalf("Addr = %q, want the flag-selected file value", cfg.HTTP.Addr)
		}
	})

	t.Run("I18N_CONFIG_FILE environment", func(t *testing.T) {
		path := writeTempFile(t, "env.yaml", yaml)
		cfg, err := Load(LoadOptions{Environ: []string{"I18N_CONFIG_FILE=" + path}, SearchPaths: []string{}})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.HTTP.Addr != "127.0.0.1:9001" {
			t.Fatalf("Addr = %q, want the env-selected file value", cfg.HTTP.Addr)
		}
	})

	t.Run("flag wins over environment", func(t *testing.T) {
		flagPath := writeTempFile(t, "flag.yaml", "http:\n  addr: 127.0.0.1:9001\n")
		envPath := writeTempFile(t, "env.yaml", "http:\n  addr: 127.0.0.1:9002\n")
		cfg, err := Load(LoadOptions{
			ConfigFile:  flagPath,
			Environ:     []string{"I18N_CONFIG_FILE=" + envPath},
			SearchPaths: []string{},
		})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.HTTP.Addr != "127.0.0.1:9001" {
			t.Fatalf("Addr = %q, want the flag-selected file to win", cfg.HTTP.Addr)
		}
	})

	t.Run("explicit missing file is fatal", func(t *testing.T) {
		_, err := Load(LoadOptions{ConfigFile: "/nonexistent/i18n.yaml", Environ: []string{}, SearchPaths: []string{}})
		requireErrorCode(t, err, CodeConfigFile)
	})

	t.Run("default search picks the first existing candidate", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(dir+"/first.yaml", []byte("http:\n  addr: 127.0.0.1:9101\n"), 0o600); err != nil {
			t.Fatalf("write first candidate: %v", err)
		}
		if err := os.WriteFile(dir+"/second.yaml", []byte("http:\n  addr: 127.0.0.1:9102\n"), 0o600); err != nil {
			t.Fatalf("write second candidate: %v", err)
		}
		cfg, err := Load(LoadOptions{
			Environ:     []string{},
			SearchPaths: []string{dir + "/missing.yaml", dir + "/first.yaml", dir + "/second.yaml"},
		})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.HTTP.Addr != "127.0.0.1:9101" {
			t.Fatalf("Addr = %q, want the first existing candidate", cfg.HTTP.Addr)
		}
	})

	t.Run("no candidate exists means no YAML layer", func(t *testing.T) {
		cfg, err := Load(LoadOptions{Environ: []string{}, SearchPaths: []string{"/nonexistent/a.yaml", "/nonexistent/b.yaml"}})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.HTTP.Addr != DefaultAddr {
			t.Fatalf("Addr = %q, want the default", cfg.HTTP.Addr)
		}
	})

	t.Run("nil SearchPaths uses the documented default search", func(t *testing.T) {
		// With SearchPaths nil the loader searches ./i18n.yaml first
		// (ADR-0003). Chdir into a fresh directory holding one.
		dir := t.TempDir()
		if err := os.WriteFile(dir+"/i18n.yaml", []byte("http:\n  addr: 127.0.0.1:9201\n"), 0o600); err != nil {
			t.Fatalf("write i18n.yaml: %v", err)
		}
		t.Chdir(dir)
		cfg, err := Load(LoadOptions{Environ: []string{}})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.HTTP.Addr != "127.0.0.1:9201" {
			t.Fatalf("Addr = %q, want the ./i18n.yaml value from the default search", cfg.HTTP.Addr)
		}
	})

	t.Run("error key identifies the selecting source", func(t *testing.T) {
		// Review minor#2: a bad --config flag and a bad I18N_CONFIG_FILE
		// variable must be distinguishable in the error.
		_, err := Load(LoadOptions{ConfigFile: "/nonexistent/flag.yaml", Environ: []string{}, SearchPaths: []string{}})
		flagErr := requireErrorCode(t, err, CodeConfigFile)
		if flagErr.Key != "--config" {
			t.Errorf("flag error key = %q, want --config", flagErr.Key)
		}

		_, err = Load(LoadOptions{Environ: []string{"I18N_CONFIG_FILE=/nonexistent/env.yaml"}, SearchPaths: []string{}})
		envErr := requireErrorCode(t, err, CodeConfigFile)
		if envErr.Key != EnvConfigFile {
			t.Errorf("env error key = %q, want %s", envErr.Key, EnvConfigFile)
		}
	})
}

func TestDeprecatedAliasWarnsAndApplies_ARC005(t *testing.T) {
	cfg := mustLoad(t, "I18N_HTTP_ADDR=127.0.0.1:8181")
	if cfg.HTTP.Addr != "127.0.0.1:8181" {
		t.Fatalf("Addr = %q, want the alias value applied", cfg.HTTP.Addr)
	}
	// The alias warns, and the mode derived from the explicitly configured
	// address warns as well.
	want := map[string]bool{WarningDeprecatedEnvironmentAlias: true, WarningDerivedDeploymentMode: true}
	if len(cfg.Warnings) != len(want) {
		t.Fatalf("Warnings = %v, want %v", cfg.Warnings, want)
	}
	for _, warning := range cfg.Warnings {
		if !want[warning] {
			t.Errorf("unexpected warning %q in %v", warning, cfg.Warnings)
		}
	}
}

func TestEmptyEnvironmentValueMeansUnset(t *testing.T) {
	cfg := mustLoad(t, "I18N_HTTP__ADDR=", "I18N_DATABASE__DRIVER=", "I18N_RETENTION__JOB_RESULT_SECONDS=")
	if cfg.HTTP.Addr != DefaultAddr {
		t.Errorf("Addr = %q, want the default for an empty value", cfg.HTTP.Addr)
	}
	if cfg.Database.Driver != DriverSQLite {
		t.Errorf("Driver = %q, want the SQLite default for an empty value", cfg.Database.Driver)
	}
	if cfg.Retention.JobResult != DefaultJobResultRetention {
		t.Errorf("JobResult = %s, want the default for an empty value", cfg.Retention.JobResult)
	}

	// An empty DSN is unset, so PostgreSQL still requires one.
	_, err := loadForTest(t, "I18N_DATABASE__DRIVER=postgres", "I18N_DATABASE__DSN=")
	requireErrorCode(t, err, CodeInvalidConfiguration)
}

func TestSessionCookieNameAndInteractiveAuth_ADR0018(t *testing.T) {
	cases := []struct {
		mode            DeploymentMode
		wantCookie      string
		wantInteractive bool
	}{
		{ModeHTTPS, "__Host-i18n_session", true},
		{ModeLoopbackHTTP, "i18n_session_dev", true},
		{ModeNonLoopbackHTTP, "", false},
	}
	for _, tc := range cases {
		t.Run(string(tc.mode), func(t *testing.T) {
			cfg := Config{HTTP: HTTPConfig{Mode: tc.mode}}
			if got := cfg.SessionCookieName(); got != tc.wantCookie {
				t.Errorf("SessionCookieName = %q, want %q", got, tc.wantCookie)
			}
			if got := cfg.InteractiveAuthEnabled(); got != tc.wantInteractive {
				t.Errorf("InteractiveAuthEnabled = %t, want %t", got, tc.wantInteractive)
			}
		})
	}
}

func TestLoadErrorMessagesNeverContainSecrets(t *testing.T) {
	const secret = "super-secret-dsn-password"
	// Alias conflict on the DSN must not echo either value.
	_, err := loadForTest(t,
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN=postgresql://user:"+secret+"@a.example/i18n",
		"I18N_POSTGRES_DSN=postgresql://user:"+secret+"@b.example/i18n",
	)
	configErr := requireErrorCode(t, err, CodeEnvironmentAliasConflict)
	if strings.Contains(configErr.Error(), secret) {
		t.Fatalf("alias conflict error leaked the secret: %v", configErr)
	}
}
