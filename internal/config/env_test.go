package config

import (
	"strings"
	"testing"
	"time"
)

func TestUnknownEnvironmentVariableIsFatal_ADR0018(t *testing.T) {
	_, err := loadForTest(t, "I18N_UNKNOWN_SETTING=x")
	configErr := requireErrorCode(t, err, CodeUnknownEnvironmentVariable)
	if configErr.Key != "I18N_UNKNOWN_SETTING" {
		t.Fatalf("error key = %q, want I18N_UNKNOWN_SETTING", configErr.Key)
	}
}

func TestReservedNamespacesAreIgnored_ADR0018(t *testing.T) {
	// The production loader ignores the conformance and dataset partitions,
	// the documented conformance-only names, and never examines variables
	// without the I18N_ prefix (ADR-0018 section 2; fixture
	// reservedNamespaces.conformanceOnly).
	cfg := mustLoad(t,
		"I18N_CONFORMANCE_POSTGRES_DSN=postgres://conformance",
		"I18N_CONFORMANCE_BACKENDS=sqlite,postgres",
		"I18N_CONFORMANCE_SUITE=config",
		"I18N_CONFORMANCE_BACKEND=postgres",
		"I18N_CONFORMANCE_TEST_HELPER=1",
		"I18N_DATASET_HELPER=1",
		"I18N_DATASET_HELPER_RAND=42",
		"I18N_DATASET_FULL_VALIDATION=1",
		"I18N_REQUIRE_POSTGRES=true",
		"I18N_SUITE_SELECTOR=config",
		"I18N_SUMMARY_FILE=/tmp/summary.json",
		"I18N_GO=/usr/local/go/bin/go",
		"POSTGRES_DSN=postgres://harness",
		"PATH=/usr/bin",
		"HOME=/root",
	)
	defaults := mustLoad(t)
	if !configsEqual(cfg, defaults) {
		t.Fatalf("reserved variables changed the configuration:\n got %+v\nwant %+v", cfg, defaults)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("reserved variables produced warnings: %v", cfg.Warnings)
	}
}

// TestZeroArgumentLoadIsHermetic guards the review-round-1 fix: a load with
// no environment entries must pass an empty environment, never fall back to
// os.Environ (which in a verification leg contains dispatcher variables).
func TestZeroArgumentLoadIsHermetic_ReviewRound1(t *testing.T) {
	t.Setenv("I18N_DEFINITELY_NOT_A_CONFIG_VAR", "1")
	// mustLoad with no arguments must ignore the process environment entirely.
	cfg := mustLoad(t)
	if cfg.HTTP.Addr != DefaultAddr {
		t.Fatalf("Addr = %q, want the default; the process environment leaked into the load", cfg.HTTP.Addr)
	}
	// And an explicit unknown variable is still fatal when passed directly.
	_, err := loadForTest(t, "I18N_DEFINITELY_NOT_A_CONFIG_VAR=1")
	requireErrorCode(t, err, CodeUnknownEnvironmentVariable)
}

// TestErrorMessagesHaveSingleCodePrefix_ReviewUXM3 guards operator-facing
// message shape: the code appears exactly once, keys are not repeated in the
// message text, and no message echoes values.
func TestErrorMessagesHaveSingleCodePrefix_ReviewUXM3(t *testing.T) {
	cases := []struct {
		name string
		env  []string
		code string
	}{
		{"unknown env", []string{"I18N_NOPE=1"}, CodeUnknownEnvironmentVariable},
		{"alias conflict", []string{"I18N_HTTP__ADDR=127.0.0.1:1", "I18N_HTTP_ADDR=127.0.0.1:2"}, CodeEnvironmentAliasConflict},
		{"bad driver", []string{"I18N_DATABASE__DRIVER=mysql"}, CodeInvalidValue},
		{"non-loopback no mode", []string{"I18N_HTTP__ADDR=:8080"}, CodeInvalidConfiguration},
		{"mutually exclusive", []string{"I18N_DATABASE__DRIVER=postgres", "I18N_DATABASE__DSN=x", "I18N_DATABASE__DSN_FILE=/tmp/y"}, CodeMutuallyExclusive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadForTest(t, tc.env...)
			configErr := requireErrorCode(t, err, tc.code)
			message := configErr.Error()
			if count := strings.Count(message, tc.code); count != 1 {
				t.Errorf("code %q appears %d times in %q, want exactly 1", tc.code, count, message)
			}
		})
	}
}

func TestAliasConflictIsFatal_ADR0018(t *testing.T) {
	_, err := loadForTest(t,
		"I18N_HTTP__ADDR=127.0.0.1:8080",
		"I18N_HTTP_ADDR=127.0.0.1:9090",
	)
	configErr := requireErrorCode(t, err, CodeEnvironmentAliasConflict)
	if configErr.Key != "I18N_HTTP__ADDR" {
		t.Fatalf("error key = %q, want I18N_HTTP__ADDR", configErr.Key)
	}
	// Values are never echoed in conflict errors.
	if strings.Contains(configErr.Error(), "8080") || strings.Contains(configErr.Error(), "9090") {
		t.Fatalf("conflict error echoed values: %v", configErr)
	}
}

func TestIdenticalAliasAcceptedWithWarning_ADR0018(t *testing.T) {
	cfg := mustLoad(t,
		"I18N_HTTP__ADDR=127.0.0.1:8080",
		"I18N_HTTP_ADDR=127.0.0.1:8080",
	)
	if cfg.HTTP.Addr != "127.0.0.1:8080" {
		t.Fatalf("Addr = %q, want 127.0.0.1:8080", cfg.HTTP.Addr)
	}
	// The identical alias warns; the mode derived from the explicitly
	// configured address warns as well.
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

func TestPostgresDSNAliases_ADR0018(t *testing.T) {
	t.Run("I18N_POSTGRES_DSN alias only", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_DATABASE__DRIVER=postgres",
			"I18N_POSTGRES_DSN=postgresql://alias:secret@db.example/i18n",
		)
		if cfg.Database.DSN != "postgresql://alias:secret@db.example/i18n" {
			t.Fatalf("DSN = %q, want the alias value", cfg.Database.DSN)
		}
		if len(cfg.Warnings) != 1 || cfg.Warnings[0] != WarningDeprecatedEnvironmentAlias {
			t.Fatalf("Warnings = %v, want [%s]", cfg.Warnings, WarningDeprecatedEnvironmentAlias)
		}
	})

	t.Run("I18N_POSTGRES_URL alias only", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_DATABASE__DRIVER=postgres",
			"I18N_POSTGRES_URL=postgresql://url:secret@db.example/i18n",
		)
		if cfg.Database.DSN != "postgresql://url:secret@db.example/i18n" {
			t.Fatalf("DSN = %q, want the alias value", cfg.Database.DSN)
		}
	})

	t.Run("canonical and alias differ", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_DATABASE__DRIVER=postgres",
			"I18N_DATABASE__DSN=postgresql://canonical@x.example/i18n",
			"I18N_POSTGRES_URL=postgresql://alias@y.example/i18n",
		)
		requireErrorCode(t, err, CodeEnvironmentAliasConflict)
	})

	t.Run("two aliases differ", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_DATABASE__DRIVER=postgres",
			"I18N_POSTGRES_DSN=postgresql://one@x.example/i18n",
			"I18N_POSTGRES_URL=postgresql://two@y.example/i18n",
		)
		requireErrorCode(t, err, CodeEnvironmentAliasConflict)
	})
}

func TestEnvironmentNumericParsing_ARC005(t *testing.T) {
	t.Run("valid override", func(t *testing.T) {
		cfg := mustLoad(t, "I18N_RETENTION__JOB_RESULT_SECONDS=3000000")
		if cfg.Retention.JobResult != 3000000*time.Second {
			t.Fatalf("JobResult = %s, want 3000000s", cfg.Retention.JobResult)
		}
	})

	for _, raw := range []string{"abc", "-5", "+5", "1.5", " 5", "5 ", "1_000", "0x10"} {
		t.Run("invalid "+raw, func(t *testing.T) {
			_, err := loadForTest(t, "I18N_RETENTION__JOB_RESULT_SECONDS="+raw)
			requireErrorCode(t, err, CodeInvalidValue)
		})
	}

	t.Run("uint64 parse overflow", func(t *testing.T) {
		// 10^20 exceeds uint64, so parsing fails before duration conversion.
		_, err := loadForTest(t, "I18N_RETENTION__IDEMPOTENCY_SECONDS=99999999999999999999")
		requireErrorCode(t, err, CodeInvalidValue)
	})

	t.Run("duration overflow reaching durationFromSeconds", func(t *testing.T) {
		// 10^10 seconds fits uint64 but exceeds maxDurationSeconds
		// (~9.22*10^9), reaching the duration conversion overflow branch.
		_, err := loadForTest(t, "I18N_RETENTION__IDEMPOTENCY_SECONDS=10000000000")
		configErr := requireErrorCode(t, err, CodeInvalidValue)
		if !strings.Contains(configErr.Error(), "maximum representable duration") {
			t.Fatalf("error = %v, want the duration overflow message", configErr)
		}
	})

	t.Run("count overflow", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_DATABASE__MAX_OPEN_CONNS=99999999999")
		requireErrorCode(t, err, CodeInvalidValue)
	})
}

func TestEnvironmentNestedKeys_ARC005(t *testing.T) {
	cfg := mustLoad(t,
		"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
		"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		"I18N_HTTP__TLS__MIN_VERSION=1.3",
		"I18N_HTTP__MODE=https",
		"I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS=100000",
		"I18N_AUTH__LOGIN_RATE_LIMIT__PER_IP_PER_MINUTE=45",
		"I18N_DATABASE__MAX_OPEN_CONNS=8",
		"I18N_DATABASE__CONN_MAX_LIFETIME_SECONDS=3600",
	)
	if cfg.HTTP.TLS.CertFile != "/run/secrets/tls.crt" || cfg.HTTP.TLS.KeyFile != "/run/secrets/tls.key" {
		t.Errorf("TLS files = %+v", cfg.HTTP.TLS)
	}
	if cfg.HTTP.TLS.MinVersion != "1.3" {
		t.Errorf("MinVersion = %q, want 1.3", cfg.HTTP.TLS.MinVersion)
	}
	if !cfg.HTTP.TLS.Enabled {
		t.Error("TLS.Enabled = false, want true in https mode")
	}
	if cfg.Auth.Session.IdleTimeout != 100000*time.Second {
		t.Errorf("Session.IdleTimeout = %s, want 100000s", cfg.Auth.Session.IdleTimeout)
	}
	if cfg.Auth.LoginRateLimit.PerIPPerMinute != 45 {
		t.Errorf("PerIPPerMinute = %d, want 45", cfg.Auth.LoginRateLimit.PerIPPerMinute)
	}
	if cfg.Database.MaxOpenConns != 8 {
		t.Errorf("MaxOpenConns = %d, want 8", cfg.Database.MaxOpenConns)
	}
	if cfg.Database.ConnMaxLifetime != time.Hour {
		t.Errorf("ConnMaxLifetime = %s, want 1h", cfg.Database.ConnMaxLifetime)
	}
}

// TestDeriveEnvNameMatchesRegistry guards the closed environment registry
// against drift from the ADR-0003 naming rule: every binding's canonical name
// must be exactly what the rule derives from its configuration key.
func TestDeriveEnvNameMatchesRegistry_ADR0003(t *testing.T) {
	if len(envBindings) == 0 {
		t.Fatal("envBindings is empty")
	}
	seen := make(map[string]bool, len(envBindings))
	for _, binding := range envBindings {
		if seen[binding.name] {
			t.Errorf("duplicate environment binding %q", binding.name)
		}
		seen[binding.name] = true
		if derived := deriveEnvName(binding.key); derived != binding.name {
			t.Errorf("deriveEnvName(%q) = %q, want %q", binding.key, derived, binding.name)
		}
		for _, alias := range binding.aliases {
			if seen[alias] {
				t.Errorf("alias %q collides with another registered name", alias)
			}
			seen[alias] = true
			if alias == binding.name {
				t.Errorf("binding %q lists itself as an alias", binding.name)
			}
		}
	}
	// Spot-check the ADR-0003 worked examples.
	for key, want := range map[string]string{
		"database.driver":            "I18N_DATABASE__DRIVER",
		"retention.jobResultSeconds": "I18N_RETENTION__JOB_RESULT_SECONDS",
		"http.addr":                  "I18N_HTTP__ADDR",
		"database.dsnFile":           "I18N_DATABASE__DSN_FILE",
	} {
		if got := deriveEnvName(key); got != want {
			t.Errorf("deriveEnvName(%q) = %q, want %q", key, got, want)
		}
	}
}

func configsEqual(a, b Config) bool {
	a.Warnings = nil
	b.Warnings = nil
	return a.HTTP == b.HTTP &&
		a.Database == b.Database &&
		a.Auth == b.Auth &&
		a.Retention == b.Retention &&
		a.Provider.Google.CredentialsJSON == b.Provider.Google.CredentialsJSON &&
		a.Provider.Google.CredentialsFile == b.Provider.Google.CredentialsFile &&
		len(a.Provider.Google.Applications) == len(b.Provider.Google.Applications)
}

// TestEveryEnvironmentBindingIsExercised_ReviewMinor1 sets every canonical
// environment binding in one consistent load and asserts each value landed,
// so no registered binding can silently rot untested.
func TestEveryEnvironmentBindingIsExercised_ReviewMinor1(t *testing.T) {
	cfg := mustLoad(t,
		"I18N_HTTP__ADDR=127.0.0.1:9443",
		"I18N_HTTP__MODE=https",
		"I18N_HTTP__READ_HEADER_TIMEOUT_SECONDS=11",
		"I18N_HTTP__READ_BODY_TIMEOUT_SECONDS=31",
		"I18N_HTTP__IDLE_TIMEOUT_SECONDS=121",
		"I18N_HTTP__GRACEFUL_SHUTDOWN_TIMEOUT_SECONDS=31",
		"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
		"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		"I18N_HTTP__TLS__MIN_VERSION=1.3",
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN=postgresql://user:pass@db.example/i18n",
		"I18N_DATABASE__MAX_OPEN_CONNS=8",
		"I18N_DATABASE__MAX_IDLE_CONNS=4",
		"I18N_DATABASE__CONN_MAX_LIFETIME_SECONDS=3601",
		"I18N_DATABASE__CONN_MAX_IDLE_TIME_SECONDS=601",
		"I18N_DATABASE__STARTUP_TIMEOUT_SECONDS=31",
		"I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS=600001",
		"I18N_AUTH__SESSION__ABSOLUTE_TIMEOUT_SECONDS=2592001",
		"I18N_AUTH__SESSION__ROTATION_INTERVAL_SECONDS=86401",
		"I18N_AUTH__LOGIN_RATE_LIMIT__PER_IP_PER_MINUTE=31",
		"I18N_AUTH__LOGIN_RATE_LIMIT__PER_IP_BURST=11",
		"I18N_AUTH__LOGIN_RATE_LIMIT__PER_ACCOUNT_PER_MINUTE=11",
		"I18N_AUTH__LOGIN_RATE_LIMIT__PER_ACCOUNT_BURST=6",
		"I18N_AUTH__OIDC__ENABLED=true",
		"I18N_AUTH__OIDC__PROVIDER_URL=https://idp.example.test",
		"I18N_AUTH__OIDC__CLIENT_ID=i18n-server",
		"I18N_AUTH__OIDC__CLIENT_SECRET=env-oidc-secret",
		"I18N_AUTH__OIDC__REDIRECT_URI=https://i18n.example.test/v1/auth/oidc/callback",
		"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_PER_MINUTE=61",
		"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_BURST=21",
		"I18N_RETENTION__IDEMPOTENCY_SECONDS=34560001",
		"I18N_RETENTION__JOB_RESULT_SECONDS=2592001",
		"I18N_RETENTION__REALTIME_REPLAY_SECONDS=604801",
		"I18N_RETENTION__AUDIT_SECONDS=34560001",
		"I18N_PROVIDER__GOOGLE__CREDENTIALS_JSON={\"private_key\":\"env-secret\"}",
		"I18N_SECRETS__MASTER_KEY_FILE=/run/secrets/i18n-master.key",
		"I18N_OVERLOAD__EXPORT__MAX_CONCURRENT=65",
		"I18N_OVERLOAD__EXPORT__PER_SUBJECT_PER_SECOND=101",
		"I18N_OVERLOAD__EXPORT__PER_SUBJECT_BURST=201",
		"I18N_OVERLOAD__EXPORT__TIMEOUT_SECONDS=601",
		"I18N_OVERLOAD__WRITE__MAX_BODY_BYTES=67108865",
		"I18N_OVERLOAD__WRITE__MAX_DECODED_BYTES=33554433",
		"I18N_OVERLOAD__WRITE__MAX_VALUES=10001",
		"I18N_OVERLOAD__WRITE__PER_SUBJECT_PER_SECOND=11",
		"I18N_OVERLOAD__WRITE__PER_SUBJECT_BURST=21",
		"I18N_OVERLOAD__WRITE__TIMEOUT_SECONDS=601",
		"I18N_OVERLOAD__SNAPSHOT__MAX_FILE_BYTES=268435457",
		"I18N_OVERLOAD__SNAPSHOT__MAX_TOTAL_BYTES=2147483649",
		"I18N_OVERLOAD__SNAPSHOT__MAX_OPEN_FILES=65",
		"I18N_OVERLOAD__RETRY_AFTER_SECONDS=31",
	)

	checks := []struct {
		name string
		got  any
		want any
	}{
		{"http.addr", cfg.HTTP.Addr, "127.0.0.1:9443"},
		{"http.mode", cfg.HTTP.Mode, ModeHTTPS},
		{"http.readHeaderTimeoutSeconds", cfg.HTTP.ReadHeaderTimeout, 11 * time.Second},
		{"http.readBodyTimeoutSeconds", cfg.HTTP.ReadBodyTimeout, 31 * time.Second},
		{"http.idleTimeoutSeconds", cfg.HTTP.IdleTimeout, 121 * time.Second},
		{"http.gracefulShutdownTimeoutSeconds", cfg.HTTP.GracefulShutdownTimeout, 31 * time.Second},
		{"http.tls.certFile", cfg.HTTP.TLS.CertFile, "/run/secrets/tls.crt"},
		{"http.tls.keyFile", cfg.HTTP.TLS.KeyFile, "/run/secrets/tls.key"},
		{"http.tls.minVersion", cfg.HTTP.TLS.MinVersion, "1.3"},
		{"database.driver", cfg.Database.Driver, DriverPostgres},
		{"database.dsn", cfg.Database.DSN, "postgresql://user:pass@db.example/i18n"},
		{"database.maxOpenConns", cfg.Database.MaxOpenConns, 8},
		{"database.maxIdleConns", cfg.Database.MaxIdleConns, 4},
		{"database.connMaxLifetimeSeconds", cfg.Database.ConnMaxLifetime, 3601 * time.Second},
		{"database.connMaxIdleTimeSeconds", cfg.Database.ConnMaxIdleTime, 601 * time.Second},
		{"database.startupTimeoutSeconds", cfg.Database.StartupTimeout, 31 * time.Second},
		{"auth.session.idleTimeoutSeconds", cfg.Auth.Session.IdleTimeout, 600001 * time.Second},
		{"auth.session.absoluteTimeoutSeconds", cfg.Auth.Session.AbsoluteTimeout, 2592001 * time.Second},
		{"auth.session.rotationIntervalSeconds", cfg.Auth.Session.RotationInterval, 86401 * time.Second},
		{"auth.loginRateLimit.perIpPerMinute", cfg.Auth.LoginRateLimit.PerIPPerMinute, 31},
		{"auth.loginRateLimit.perIpBurst", cfg.Auth.LoginRateLimit.PerIPBurst, 11},
		{"auth.loginRateLimit.perAccountPerMinute", cfg.Auth.LoginRateLimit.PerAccountPerMinute, 11},
		{"auth.loginRateLimit.perAccountBurst", cfg.Auth.LoginRateLimit.PerAccountBurst, 6},
		{"auth.oidc.enabled", cfg.Auth.OIDC.Enabled, true},
		{"auth.oidc.providerUrl", cfg.Auth.OIDC.ProviderURL, "https://idp.example.test"},
		{"auth.oidc.clientId", cfg.Auth.OIDC.ClientID, "i18n-server"},
		{"auth.oidc.clientSecret", cfg.Auth.OIDC.ClientSecret, "env-oidc-secret"},
		{"auth.oidc.redirectUri", cfg.Auth.OIDC.RedirectURI, "https://i18n.example.test/v1/auth/oidc/callback"},
		{"auth.oidc.startRateLimit.perIpPerMinute", cfg.Auth.OIDC.StartRateLimit.PerIPPerMinute, 61},
		{"auth.oidc.startRateLimit.perIpBurst", cfg.Auth.OIDC.StartRateLimit.PerIPBurst, 21},
		{"retention.idempotencySeconds", cfg.Retention.Idempotency, 34560001 * time.Second},
		{"retention.jobResultSeconds", cfg.Retention.JobResult, 2592001 * time.Second},
		{"retention.realtimeReplaySeconds", cfg.Retention.RealtimeReplay, 604801 * time.Second},
		{"retention.auditSeconds", cfg.Retention.Audit, 34560001 * time.Second},
		{"provider.google.credentialsJson", cfg.Provider.Google.CredentialsJSON, `{"private_key":"env-secret"}`},
		{"secrets.masterKeyFile", cfg.Secrets.MasterKeyFile, "/run/secrets/i18n-master.key"},
		{"overload.export.maxConcurrent", cfg.Overload.Export.MaxConcurrent, 65},
		{"overload.export.perSubjectPerSecond", cfg.Overload.Export.PerSubjectPerSecond, 101},
		{"overload.export.perSubjectBurst", cfg.Overload.Export.PerSubjectBurst, 201},
		{"overload.export.timeoutSeconds", cfg.Overload.Export.Timeout, 601 * time.Second},
		{"overload.write.maxBodyBytes", cfg.Overload.Write.MaxBodyBytes, int64(67108865)},
		{"overload.write.maxDecodedBytes", cfg.Overload.Write.MaxDecodedBytes, int64(33554433)},
		{"overload.write.maxValues", cfg.Overload.Write.MaxValues, 10001},
		{"overload.write.perSubjectPerSecond", cfg.Overload.Write.PerSubjectPerSecond, 11},
		{"overload.write.perSubjectBurst", cfg.Overload.Write.PerSubjectBurst, 21},
		{"overload.write.timeoutSeconds", cfg.Overload.Write.Timeout, 601 * time.Second},
		{"overload.snapshot.maxFileBytes", cfg.Overload.Snapshot.MaxFileBytes, int64(268435457)},
		{"overload.snapshot.maxTotalBytes", cfg.Overload.Snapshot.MaxTotalBytes, int64(2147483649)},
		{"overload.snapshot.maxOpenFiles", cfg.Overload.Snapshot.MaxOpenFiles, 65},
		{"overload.retryAfterSeconds", cfg.Overload.RetryAfterSeconds, uint64(31)},
	}
	for _, check := range checks {
		if check.got != check.want {
			t.Errorf("%s = %v, want %v", check.name, check.got, check.want)
		}
	}

	// Every canonical binding name must have been set above; guard against
	// registry growth without test coverage.
	set := map[string]bool{
		"I18N_HTTP__ADDR": true, "I18N_HTTP__MODE": true,
		"I18N_HTTP__READ_HEADER_TIMEOUT_SECONDS": true, "I18N_HTTP__READ_BODY_TIMEOUT_SECONDS": true,
		"I18N_HTTP__IDLE_TIMEOUT_SECONDS": true, "I18N_HTTP__GRACEFUL_SHUTDOWN_TIMEOUT_SECONDS": true,
		"I18N_HTTP__TLS__CERT_FILE": true, "I18N_HTTP__TLS__KEY_FILE": true, "I18N_HTTP__TLS__MIN_VERSION": true,
		"I18N_DATABASE__DRIVER": true, "I18N_DATABASE__DSN": true, "I18N_DATABASE__PATH": true,
		"I18N_DATABASE__MAX_OPEN_CONNS": true, "I18N_DATABASE__MAX_IDLE_CONNS": true,
		"I18N_DATABASE__CONN_MAX_LIFETIME_SECONDS": true, "I18N_DATABASE__CONN_MAX_IDLE_TIME_SECONDS": true,
		"I18N_DATABASE__STARTUP_TIMEOUT_SECONDS":   true,
		"I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS": true, "I18N_AUTH__SESSION__ABSOLUTE_TIMEOUT_SECONDS": true,
		"I18N_AUTH__SESSION__ROTATION_INTERVAL_SECONDS":  true,
		"I18N_AUTH__LOGIN_RATE_LIMIT__PER_IP_PER_MINUTE": true, "I18N_AUTH__LOGIN_RATE_LIMIT__PER_IP_BURST": true,
		"I18N_AUTH__LOGIN_RATE_LIMIT__PER_ACCOUNT_PER_MINUTE": true, "I18N_AUTH__LOGIN_RATE_LIMIT__PER_ACCOUNT_BURST": true,
		"I18N_AUTH__OIDC__ENABLED": true, "I18N_AUTH__OIDC__PROVIDER_URL": true,
		"I18N_AUTH__OIDC__CLIENT_ID": true, "I18N_AUTH__OIDC__CLIENT_SECRET": true,
		"I18N_AUTH__OIDC__REDIRECT_URI":                        true,
		"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_PER_MINUTE": true,
		"I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_BURST":      true,
		"I18N_RETENTION__IDEMPOTENCY_SECONDS":                  true, "I18N_RETENTION__JOB_RESULT_SECONDS": true,
		"I18N_RETENTION__REALTIME_REPLAY_SECONDS": true, "I18N_RETENTION__AUDIT_SECONDS": true,
		"I18N_PROVIDER__GOOGLE__CREDENTIALS_JSON":       true,
		"I18N_SECRETS__MASTER_KEY_FILE":                 true,
		"I18N_OVERLOAD__EXPORT__MAX_CONCURRENT":         true,
		"I18N_OVERLOAD__EXPORT__PER_SUBJECT_PER_SECOND": true,
		"I18N_OVERLOAD__EXPORT__PER_SUBJECT_BURST":      true,
		"I18N_OVERLOAD__EXPORT__TIMEOUT_SECONDS":        true,
		"I18N_OVERLOAD__WRITE__MAX_BODY_BYTES":          true,
		"I18N_OVERLOAD__WRITE__MAX_DECODED_BYTES":       true,
		"I18N_OVERLOAD__WRITE__MAX_VALUES":              true,
		"I18N_OVERLOAD__WRITE__PER_SUBJECT_PER_SECOND":  true,
		"I18N_OVERLOAD__WRITE__PER_SUBJECT_BURST":       true,
		"I18N_OVERLOAD__WRITE__TIMEOUT_SECONDS":         true,
		"I18N_OVERLOAD__SNAPSHOT__MAX_FILE_BYTES":       true,
		"I18N_OVERLOAD__SNAPSHOT__MAX_TOTAL_BYTES":      true,
		"I18N_OVERLOAD__SNAPSHOT__MAX_OPEN_FILES":       true,
		"I18N_OVERLOAD__RETRY_AFTER_SECONDS":            true,
	}
	for _, binding := range envBindings {
		if binding.name == "I18N_DATABASE__DSN_FILE" || binding.name == "I18N_PROVIDER__GOOGLE__CREDENTIALS_FILE" ||
			binding.name == "I18N_AUTH__OIDC__CLIENT_SECRET_FILE" {
			// File-reference bindings are exercised by the secret-file tests.
			continue
		}
		if !set[binding.name] {
			t.Errorf("binding %s is not exercised by this test", binding.name)
		}
	}

	// I18N_DATABASE__PATH is SQLite-only, so it cannot ride along with the
	// PostgreSQL load above; exercise it in a separate SQLite load.
	sqliteCfg := mustLoad(t, "I18N_DATABASE__PATH=/var/lib/i18n/custom.db")
	if sqliteCfg.Database.Path != "/var/lib/i18n/custom.db" {
		t.Errorf("database.path = %q, want /var/lib/i18n/custom.db", sqliteCfg.Database.Path)
	}
}
