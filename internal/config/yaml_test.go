package config

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestYAMLFullDocument_ARC005(t *testing.T) {
	cfg := mustLoadWithYAML(t, `
http:
  addr: 127.0.0.1:9000
  mode: loopback-http
  readHeaderTimeoutSeconds: 15
  readBodyTimeoutSeconds: 45
  idleTimeoutSeconds: 180
  gracefulShutdownTimeoutSeconds: 40
database:
  driver: sqlite
  path: /var/lib/i18n/i18n.db
  maxOpenConns: 6
  maxIdleConns: 3
  connMaxLifetimeSeconds: 3600
  connMaxIdleTimeSeconds: 600
  startupTimeoutSeconds: 45
auth:
  session:
    idleTimeoutSeconds: 100000
    absoluteTimeoutSeconds: 2000000
    rotationIntervalSeconds: 50000
  loginRateLimit:
    perIpPerMinute: 40
    perIpBurst: 12
    perAccountPerMinute: 8
    perAccountBurst: 4
retention:
  idempotencySeconds: 40000000
  jobResultSeconds: 3000000
  realtimeReplaySeconds: 700000
  auditSeconds: 40000000
provider:
  google:
    credentialsJson: '{"type":"service_account","private_key":"yaml-secret"}'
    applications:
      app-one:
        credentialsJson: '{"type":"service_account","private_key":"app-secret"}'
`)

	if cfg.HTTP.Addr != "127.0.0.1:9000" || cfg.HTTP.Mode != ModeLoopbackHTTP {
		t.Errorf("HTTP = %+v", cfg.HTTP)
	}
	if cfg.HTTP.ReadHeaderTimeout != 15*time.Second || cfg.HTTP.ReadBodyTimeout != 45*time.Second ||
		cfg.HTTP.IdleTimeout != 180*time.Second || cfg.HTTP.GracefulShutdownTimeout != 40*time.Second {
		t.Errorf("HTTP timeouts = %+v", cfg.HTTP)
	}
	if cfg.Database.Driver != DriverSQLite || cfg.Database.Path != "/var/lib/i18n/i18n.db" {
		t.Errorf("Database = %+v", cfg.Database)
	}
	if cfg.Database.MaxOpenConns != 6 || cfg.Database.MaxIdleConns != 3 {
		t.Errorf("pool = %+v", cfg.Database)
	}
	if cfg.Database.ConnMaxLifetime != time.Hour || cfg.Database.ConnMaxIdleTime != 10*time.Minute {
		t.Errorf("pool durations = %+v", cfg.Database)
	}
	if cfg.Database.StartupTimeout != 45*time.Second {
		t.Errorf("StartupTimeout = %s, want 45s", cfg.Database.StartupTimeout)
	}
	if cfg.Auth.Session.IdleTimeout != 100000*time.Second ||
		cfg.Auth.Session.AbsoluteTimeout != 2000000*time.Second ||
		cfg.Auth.Session.RotationInterval != 50000*time.Second {
		t.Errorf("Session = %+v", cfg.Auth.Session)
	}
	if cfg.Auth.LoginRateLimit != (LoginRateLimitConfig{PerIPPerMinute: 40, PerIPBurst: 12, PerAccountPerMinute: 8, PerAccountBurst: 4}) {
		t.Errorf("LoginRateLimit = %+v", cfg.Auth.LoginRateLimit)
	}
	if cfg.Retention.Idempotency != 40000000*time.Second || cfg.Retention.JobResult != 3000000*time.Second ||
		cfg.Retention.RealtimeReplay != 700000*time.Second || cfg.Retention.Audit != 40000000*time.Second {
		t.Errorf("Retention = %+v", cfg.Retention)
	}
	if cfg.Provider.Google.CredentialsJSON != `{"type":"service_account","private_key":"yaml-secret"}` {
		t.Errorf("Google.CredentialsJSON = %q", cfg.Provider.Google.CredentialsJSON)
	}
	app, ok := cfg.Provider.Google.Applications["app-one"]
	if !ok || app.CredentialsJSON != `{"type":"service_account","private_key":"app-secret"}` {
		t.Errorf("Google.Applications = %+v", cfg.Provider.Google.Applications)
	}
}

func TestYAMLUnknownKeysAreFatal_ARC005(t *testing.T) {
	for name, yaml := range map[string]string{
		"top level":    "unknownSection:\n  key: value\n",
		"http":         "http:\n  unknownKey: value\n",
		"nested tls":   "http:\n  tls:\n    unknownKey: value\n",
		"database":     "database:\n  username: admin\n",
		"retention":    "retention:\n  receiptValiditySeconds: 900\n",
		"snake case":   "http:\n  read_header_timeout_seconds: 10\n",
		"app override": "provider:\n  google:\n    applications:\n      app-one:\n        unknownKey: x\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadWithYAML(t, yaml)
			requireErrorCode(t, err, CodeUnknownConfigKey)
		})
	}
}

func TestYAMLDuplicateKeysAreFatal_ARC005(t *testing.T) {
	_, err := loadWithYAML(t, `
http:
  addr: 127.0.0.1:9000
  addr: 127.0.0.1:9001
`)
	requireErrorCode(t, err, CodeDuplicateConfigKey)
}

func TestYAMLTypeErrorsAreFatal_ARC005(t *testing.T) {
	for name, yaml := range map[string]string{
		"string for seconds":  "http:\n  readHeaderTimeoutSeconds: soon\n",
		"negative seconds":    "retention:\n  jobResultSeconds: -5\n",
		"float seconds":       "retention:\n  jobResultSeconds: 1.5\n",
		"sequence for string": "http:\n  addr: [127.0.0.1, 9000]\n",
		"string for count":    "database:\n  maxOpenConns: many\n",
		"human duration":      "retention:\n  jobResultSeconds: 30d\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadWithYAML(t, yaml)
			requireErrorCode(t, err, CodeInvalidValue)
		})
	}
}

func TestYAMLMultipleDocumentsAreFatal_ARC005(t *testing.T) {
	_, err := loadWithYAML(t, "http:\n  addr: 127.0.0.1:9000\n---\nhttp:\n  addr: 127.0.0.1:9001\n")
	requireErrorCode(t, err, CodeInvalidValue)
}

func TestYAMLEmptyFileKeepsDefaults_ARC005(t *testing.T) {
	cfg := mustLoadWithYAML(t, "")
	if cfg.HTTP.Addr != DefaultAddr || cfg.Database.Driver != DriverSQLite {
		t.Fatalf("empty YAML changed defaults: %+v", cfg)
	}
	cfg = mustLoadWithYAML(t, "# only a comment\n")
	if cfg.HTTP.Addr != DefaultAddr {
		t.Fatalf("comment-only YAML changed defaults: %+v", cfg)
	}
}

func TestYAMLInvalidEnumValuesAreFatal_ARC005(t *testing.T) {
	_, err := loadWithYAML(t, "http:\n  mode: bogus\n")
	requireErrorCode(t, err, CodeInvalidValue)

	_, err = loadWithYAML(t, "database:\n  driver: postgresql\n")
	requireErrorCode(t, err, CodeInvalidValue)
}

func TestYAMLEmptyValuesMeanUnset(t *testing.T) {
	cfg := mustLoadWithYAML(t, `
http:
  addr: ""
database:
  driver: ""
  path: ""
`)
	if cfg.HTTP.Addr != DefaultAddr {
		t.Errorf("Addr = %q, want the default for an empty YAML value", cfg.HTTP.Addr)
	}
	if cfg.Database.Driver != DriverSQLite || cfg.Database.Path != DefaultSQLitePath {
		t.Errorf("Database = %+v, want SQLite defaults", cfg.Database)
	}
}

func TestYAMLGoogleAppOverrideMutualExclusion_ARC005(t *testing.T) {
	credFile := writeSecretFile(t, "app-google.json", `{"private_key":"file-secret"}`)
	_, err := loadWithYAML(t, `
provider:
  google:
    applications:
      app-one:
        credentialsJson: '{"private_key":"inline-secret"}'
        credentialsFile: `+credFile+`
`)
	requireErrorCode(t, err, CodeMutuallyExclusive)
}

func TestYAMLGoogleAppOverrideSecretFile_ARC005(t *testing.T) {
	credFile := writeSecretFile(t, "app-google.json", "{\"private_key\":\"file-secret\"}\n")
	cfg := mustLoadWithYAML(t, `
provider:
  google:
    applications:
      app-one:
        credentialsFile: `+credFile+`
`)
	app, ok := cfg.Provider.Google.Applications["app-one"]
	if !ok {
		t.Fatalf("Applications = %+v, want app-one", cfg.Provider.Google.Applications)
	}
	if app.CredentialsJSON != `{"private_key":"file-secret"}` {
		t.Fatalf("app credentials = %q, want the file content without the trailing LF", app.CredentialsJSON)
	}
	if app.CredentialsFile != credFile {
		t.Fatalf("CredentialsFile = %q, want %q", app.CredentialsFile, credFile)
	}
}

func TestYAMLRetentionOrdering_ARC005(t *testing.T) {
	t.Run("idempotency shorter than job result is rejected", func(t *testing.T) {
		_, err := loadWithYAML(t, `
retention:
  idempotencySeconds: 3000000
  jobResultSeconds: 3000001
`)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("equal values are valid", func(t *testing.T) {
		cfg := mustLoadWithYAML(t, `
retention:
  idempotencySeconds: 34560000
  jobResultSeconds: 34560000
`)
		if cfg.Retention.Idempotency != cfg.Retention.JobResult {
			t.Fatalf("Retention = %+v, want equal values", cfg.Retention)
		}
	})
}

func TestYAMLReadErrorIsConfigFileError(t *testing.T) {
	dir := t.TempDir()
	// A directory path cannot be read as a configuration file.
	_, err := Load(LoadOptions{ConfigFile: dir, Environ: []string{}, SearchPaths: []string{}})
	configErr := requireErrorCode(t, err, CodeConfigFile)
	if !strings.Contains(configErr.Error(), "regular file") {
		t.Fatalf("error = %v, want a regular-file message", configErr)
	}
}

// TestYAMLTypeErrorMessagesNameKeyAndLine_ReviewF1 verifies the review round 1
// fix: numeric type errors carry the configuration key and line number, and
// the error code appears exactly once (no doubled prefix, intact unwrap).
func TestYAMLTypeErrorMessagesNameKeyAndLine_ReviewF1(t *testing.T) {
	_, err := loadWithYAML(t, `
retention:
  jobResultSeconds: 1.5
`)
	configErr := requireErrorCode(t, err, CodeInvalidValue)
	message := configErr.Error()
	if configErr.Key != "retention.jobResultSeconds" {
		t.Errorf("error key = %q, want retention.jobResultSeconds", configErr.Key)
	}
	if !strings.Contains(message, "retention.jobResultSeconds") {
		t.Errorf("message %q does not name the configuration key", message)
	}
	if !strings.Contains(message, "line 3") {
		t.Errorf("message %q does not contain the line number", message)
	}
	if count := strings.Count(message, CodeInvalidValue); count != 1 {
		t.Errorf("code prefix appears %d times in %q, want exactly 1", count, message)
	}
	// The unwrap chain must reach the *Error itself, not a re-wrapped copy.
	var nested *Error
	if !errors.As(err, &nested) || nested != configErr {
		t.Errorf("unwrap chain does not reach the original *Error")
	}
}

func TestYAMLUnknownFieldMessageOmitsStructNames_ReviewMinor4(t *testing.T) {
	_, err := loadWithYAML(t, "http:\n  bogusKey: 1\n")
	configErr := requireErrorCode(t, err, CodeUnknownConfigKey)
	message := configErr.Error()
	if strings.Contains(message, "yamlHTTP") || strings.Contains(message, "config.") {
		t.Errorf("message %q leaks Go struct names", message)
	}
	if !strings.Contains(message, "bogusKey") {
		t.Errorf("message %q does not name the unknown field", message)
	}
}

func TestYAMLTrailingDocumentSeparatorIsAllowed_ReviewMinor3(t *testing.T) {
	cfg := mustLoadWithYAML(t, "http:\n  addr: 127.0.0.1:9000\n---\n")
	if cfg.HTTP.Addr != "127.0.0.1:9000" {
		t.Fatalf("Addr = %q, want the YAML value", cfg.HTTP.Addr)
	}
	// A second non-empty document is still rejected.
	_, err := loadWithYAML(t, "http:\n  addr: 127.0.0.1:9000\n---\nhttp:\n  addr: 127.0.0.1:9001\n")
	requireErrorCode(t, err, CodeInvalidValue)
}

func TestYAMLNullNumericMeansUnset(t *testing.T) {
	cfg := mustLoadWithYAML(t, `
retention:
  jobResultSeconds:
http:
  readHeaderTimeoutSeconds: null
`)
	if cfg.Retention.JobResult != DefaultJobResultRetention {
		t.Errorf("JobResult = %s, want the default for a null value", cfg.Retention.JobResult)
	}
	if cfg.HTTP.ReadHeaderTimeout != DefaultReadHeaderTimeout {
		t.Errorf("ReadHeaderTimeout = %s, want the default for a null value", cfg.HTTP.ReadHeaderTimeout)
	}
}

// TestYAMLTLSPositiveAndDerivation_ReviewF6 covers the previously untested
// yaml.go TLS path: values applied from YAML, mode derivation from YAML TLS
// material, and partial-TLS rejection.
func TestYAMLTLSPositiveAndDerivation_ReviewF6(t *testing.T) {
	t.Run("TLS values applied from YAML with explicit mode", func(t *testing.T) {
		cfg := mustLoadWithYAML(t, `
http:
  addr: 127.0.0.1:8443
  mode: https
  tls:
    certFile: /run/secrets/tls.crt
    keyFile: /run/secrets/tls.key
    minVersion: "1.3"
`)
		if cfg.HTTP.TLS.CertFile != "/run/secrets/tls.crt" || cfg.HTTP.TLS.KeyFile != "/run/secrets/tls.key" {
			t.Fatalf("TLS = %+v, want the YAML values", cfg.HTTP.TLS)
		}
		if cfg.HTTP.TLS.MinVersion != "1.3" || !cfg.HTTP.TLS.Enabled {
			t.Fatalf("TLS = %+v, want minVersion 1.3 and enabled", cfg.HTTP.TLS)
		}
	})

	t.Run("YAML TLS material without a mode derives https", func(t *testing.T) {
		cfg := mustLoadWithYAML(t, `
http:
  tls:
    certFile: /run/secrets/tls.crt
    keyFile: /run/secrets/tls.key
`)
		if cfg.HTTP.Mode != ModeHTTPS {
			t.Fatalf("Mode = %q, want derived https", cfg.HTTP.Mode)
		}
		if !slices.Contains(cfg.Warnings, WarningDerivedDeploymentMode) {
			t.Fatalf("Warnings = %v, want %s", cfg.Warnings, WarningDerivedDeploymentMode)
		}
	})

	t.Run("partial TLS from YAML is rejected", func(t *testing.T) {
		// Certificate without a key derives https, which then fails
		// validation because both files are required.
		_, err := loadWithYAML(t, `
http:
  tls:
    certFile: /run/secrets/tls.crt
`)
		requireErrorCode(t, err, CodeInvalidConfiguration)

		// Partial TLS with an explicit non-HTTPS mode is inapplicable.
		_, err = loadWithYAML(t, `
http:
  mode: loopback-http
  tls:
    keyFile: /run/secrets/tls.key
`)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})
}

// TestYAMLNumericOverflow_ReviewF7 reaches the overflow branches that the
// original tests missed: duration overflow inside durationFromSeconds and
// count overflow inside setYAMLCount.
func TestYAMLNumericOverflow_ReviewF7(t *testing.T) {
	t.Run("seconds overflowing time.Duration", func(t *testing.T) {
		// 10^10 seconds fits uint64 but exceeds maxDurationSeconds
		// (~9.22*10^9), reaching the durationFromSeconds overflow branch.
		_, err := loadWithYAML(t, `
retention:
  idempotencySeconds: 10000000000
`)
		configErr := requireErrorCode(t, err, CodeInvalidValue)
		if configErr.Key != "retention.idempotencySeconds" {
			t.Fatalf("error key = %q, want retention.idempotencySeconds", configErr.Key)
		}
		if !strings.Contains(configErr.Error(), "maximum representable duration") {
			t.Fatalf("error = %v, want the duration overflow message", configErr)
		}
	})

	t.Run("count overflowing int32", func(t *testing.T) {
		_, err := loadWithYAML(t, `
database:
  maxOpenConns: 99999999999
`)
		configErr := requireErrorCode(t, err, CodeInvalidValue)
		if configErr.Key != "database.maxOpenConns" {
			t.Fatalf("error key = %q, want database.maxOpenConns", configErr.Key)
		}
	})

	t.Run("uint64 parse overflow", func(t *testing.T) {
		_, err := loadWithYAML(t, `
retention:
  idempotencySeconds: 99999999999999999999999
`)
		requireErrorCode(t, err, CodeInvalidValue)
	})
}

func TestYAMLConfigFileSizeCap_ReviewPerfM2(t *testing.T) {
	path := writeTempFile(t, "big.yaml", strings.Repeat("# padding\n", maxConfigFileBytes/10+1))
	_, err := Load(LoadOptions{ConfigFile: path, Environ: []string{}, SearchPaths: []string{}})
	configErr := requireErrorCode(t, err, CodeConfigFile)
	if !strings.Contains(configErr.Error(), "byte limit") {
		t.Fatalf("error = %v, want a size-limit message", configErr)
	}
}

// TestExampleYAMLLoads keeps the operator-facing i18n.example.yaml honest: the
// shipped example must load cleanly through the production loader.
func TestExampleYAMLLoads_ReviewF4(t *testing.T) {
	path := filepath.Join("..", "..", "i18n.example.yaml")
	cfg, err := Load(LoadOptions{ConfigFile: path, Environ: []string{}, SearchPaths: []string{}})
	if err != nil {
		t.Fatalf("i18n.example.yaml does not load: %v", err)
	}
	if cfg.Database.Driver != DriverSQLite {
		t.Fatalf("example driver = %q, want sqlite", cfg.Database.Driver)
	}
}

// TestYAMLOverloadFullDocument_P3008 proves the overload section parses from
// YAML with every field landing on the correct Config field (P3-008 round-1
// TESTS: the overload section had zero YAML test coverage).
func TestYAMLOverloadFullDocument_P3008(t *testing.T) {
	cfg := mustLoadWithYAML(t, `
overload:
  export:
    maxConcurrent: 32
    perSubjectPerSecond: 50
    perSubjectBurst: 100
    timeoutSeconds: 300
  write:
    maxBodyBytes: 1048576
    maxDecodedBytes: 524288
    maxValues: 500
    perSubjectPerSecond: 5
    perSubjectBurst: 10
    timeoutSeconds: 120
  snapshot:
    maxFileBytes: 10485760
    maxTotalBytes: 104857600
    maxOpenFiles: 8
  retryAfterSeconds: 15
`)
	if cfg.Overload.Export.MaxConcurrent != 32 {
		t.Errorf("Overload.Export.MaxConcurrent = %d, want 32", cfg.Overload.Export.MaxConcurrent)
	}
	if cfg.Overload.Export.PerSubjectPerSecond != 50 {
		t.Errorf("Overload.Export.PerSubjectPerSecond = %d, want 50", cfg.Overload.Export.PerSubjectPerSecond)
	}
	if cfg.Overload.Export.PerSubjectBurst != 100 {
		t.Errorf("Overload.Export.PerSubjectBurst = %d, want 100", cfg.Overload.Export.PerSubjectBurst)
	}
	if cfg.Overload.Export.Timeout != 300*time.Second {
		t.Errorf("Overload.Export.Timeout = %s, want 300s", cfg.Overload.Export.Timeout)
	}
	if cfg.Overload.Write.MaxBodyBytes != 1048576 {
		t.Errorf("Overload.Write.MaxBodyBytes = %d, want 1048576", cfg.Overload.Write.MaxBodyBytes)
	}
	if cfg.Overload.Write.MaxDecodedBytes != 524288 {
		t.Errorf("Overload.Write.MaxDecodedBytes = %d, want 524288", cfg.Overload.Write.MaxDecodedBytes)
	}
	if cfg.Overload.Write.MaxValues != 500 {
		t.Errorf("Overload.Write.MaxValues = %d, want 500", cfg.Overload.Write.MaxValues)
	}
	if cfg.Overload.Write.PerSubjectPerSecond != 5 {
		t.Errorf("Overload.Write.PerSubjectPerSecond = %d, want 5", cfg.Overload.Write.PerSubjectPerSecond)
	}
	if cfg.Overload.Write.PerSubjectBurst != 10 {
		t.Errorf("Overload.Write.PerSubjectBurst = %d, want 10", cfg.Overload.Write.PerSubjectBurst)
	}
	if cfg.Overload.Write.Timeout != 120*time.Second {
		t.Errorf("Overload.Write.Timeout = %s, want 120s", cfg.Overload.Write.Timeout)
	}
	if cfg.Overload.Snapshot.MaxFileBytes != 10485760 {
		t.Errorf("Overload.Snapshot.MaxFileBytes = %d, want 10485760", cfg.Overload.Snapshot.MaxFileBytes)
	}
	if cfg.Overload.Snapshot.MaxTotalBytes != 104857600 {
		t.Errorf("Overload.Snapshot.MaxTotalBytes = %d, want 104857600", cfg.Overload.Snapshot.MaxTotalBytes)
	}
	if cfg.Overload.Snapshot.MaxOpenFiles != 8 {
		t.Errorf("Overload.Snapshot.MaxOpenFiles = %d, want 8", cfg.Overload.Snapshot.MaxOpenFiles)
	}
	if cfg.Overload.RetryAfterSeconds != 15 {
		t.Errorf("Overload.RetryAfterSeconds = %d, want 15", cfg.Overload.RetryAfterSeconds)
	}
}

// TestYAMLOverloadPartialDocument_P3008 proves a partial overload section
// leaves unset fields at their defaults (the YAML pointer-field pattern).
func TestYAMLOverloadPartialDocument_P3008(t *testing.T) {
	cfg := mustLoadWithYAML(t, `
overload:
  export:
    maxConcurrent: 16
  retryAfterSeconds: 45
`)
	if cfg.Overload.Export.MaxConcurrent != 16 {
		t.Errorf("Overload.Export.MaxConcurrent = %d, want 16", cfg.Overload.Export.MaxConcurrent)
	}
	// Unset fields keep their defaults.
	if cfg.Overload.Export.PerSubjectPerSecond != DefaultOverloadExportPerSubjectPerSecond {
		t.Errorf("Overload.Export.PerSubjectPerSecond = %d, want default %d",
			cfg.Overload.Export.PerSubjectPerSecond, DefaultOverloadExportPerSubjectPerSecond)
	}
	if cfg.Overload.Write.MaxValues != DefaultOverloadWriteMaxValues {
		t.Errorf("Overload.Write.MaxValues = %d, want default %d",
			cfg.Overload.Write.MaxValues, DefaultOverloadWriteMaxValues)
	}
	if cfg.Overload.RetryAfterSeconds != 45 {
		t.Errorf("Overload.RetryAfterSeconds = %d, want 45", cfg.Overload.RetryAfterSeconds)
	}
}

// TestYAMLOverloadUnknownKeyFatal_P3008 proves unknown keys inside the
// overload section are fatal (KnownFields strict decoding).
func TestYAMLOverloadUnknownKeyFatal_P3008(t *testing.T) {
	path := writeTempFile(t, "overload-unknown.yaml", `
overload:
  export:
    maxConcurrent: 32
    bogusField: 1
`)
	_, err := Load(LoadOptions{ConfigFile: path, Environ: []string{}, SearchPaths: []string{}})
	requireErrorCode(t, err, CodeUnknownConfigKey)
}

// TestYAMLOverloadInvalidTypeFatal_P3008 proves non-integer values in
// overload numeric fields are fatal with the key and line number.
func TestYAMLOverloadInvalidTypeFatal_P3008(t *testing.T) {
	path := writeTempFile(t, "overload-badtype.yaml", `
overload:
  write:
    maxBodyBytes: "not-a-number"
`)
	_, err := Load(LoadOptions{ConfigFile: path, Environ: []string{}, SearchPaths: []string{}})
	configErr := requireErrorCode(t, err, CodeInvalidValue)
	if !strings.Contains(configErr.Error(), "maxBodyBytes") {
		t.Fatalf("error = %v, want it to name maxBodyBytes", configErr)
	}
}

// TestYAMLOverloadRetryAfterOverflow_P3008 proves the uint64 upper bound
// (P3-008 round-1 UX D4: uint64Setter/setYAMLUint64 lacked the upper bound
// their int64Setter sibling had).
func TestYAMLOverloadRetryAfterOverflow_P3008(t *testing.T) {
	path := writeTempFile(t, "overload-overflow.yaml", `
overload:
  retryAfterSeconds: 99999999999
`)
	_, err := Load(LoadOptions{ConfigFile: path, Environ: []string{}, SearchPaths: []string{}})
	requireErrorCode(t, err, CodeInvalidValue)
}
