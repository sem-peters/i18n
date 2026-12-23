package config

import (
	"crypto/tls"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRetentionOrderingValidation_ARC005(t *testing.T) {
	t.Run("idempotency shorter than job result is rejected", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_RETENTION__IDEMPOTENCY_SECONDS=34560000",
			"I18N_RETENTION__JOB_RESULT_SECONDS=34560001",
		)
		configErr := requireErrorCode(t, err, CodeInvalidConfiguration)
		if configErr.Key != "retention.idempotencySeconds" {
			t.Fatalf("error key = %q, want retention.idempotencySeconds", configErr.Key)
		}
	})

	t.Run("equal values are valid", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_RETENTION__IDEMPOTENCY_SECONDS=34560000",
			"I18N_RETENTION__JOB_RESULT_SECONDS=34560000",
		)
		if cfg.Retention.Idempotency != cfg.Retention.JobResult {
			t.Fatalf("Retention = %+v, want equal values", cfg.Retention)
		}
	})

	t.Run("idempotency longer than job result is valid", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_RETENTION__IDEMPOTENCY_SECONDS=40000000",
			"I18N_RETENTION__JOB_RESULT_SECONDS=3000000",
		)
		if cfg.Retention.Idempotency <= cfg.Retention.JobResult {
			t.Fatalf("Retention = %+v", cfg.Retention)
		}
	})
}

func TestRetentionMinimums_ADR0019(t *testing.T) {
	cases := []struct {
		name  string
		env   string
		below string
		atMin string
	}{
		{"idempotency", "I18N_RETENTION__IDEMPOTENCY_SECONDS", "34559999", "34560000"},
		{"job result", "I18N_RETENTION__JOB_RESULT_SECONDS", "2591999", "2592000"},
		{"realtime replay", "I18N_RETENTION__REALTIME_REPLAY_SECONDS", "604799", "604800"},
		{"audit", "I18N_RETENTION__AUDIT_SECONDS", "34559999", "34560000"},
	}
	for _, tc := range cases {
		t.Run(tc.name+" below minimum", func(t *testing.T) {
			_, err := loadForTest(t, tc.env+"="+tc.below)
			requireErrorCode(t, err, CodeInvalidConfiguration)
		})
		t.Run(tc.name+" at minimum", func(t *testing.T) {
			// Job result at its minimum must be paired with a valid
			// idempotency value so the ordering rule does not mask the check.
			env := []string{tc.env + "=" + tc.atMin}
			if tc.name == "job result" {
				env = append(env, "I18N_RETENTION__IDEMPOTENCY_SECONDS=34560000")
			}
			if _, err := loadForTest(t, env...); err != nil {
				t.Fatalf("value at the documented minimum rejected: %v", err)
			}
		})
	}
}

func TestRetentionHasNoMaximum_ADR0019(t *testing.T) {
	// ADR-0019 withdraws every retention maximum: a 4000-day retention is
	// valid when the minimums and ordering hold.
	const fourThousandDays = 4000 * 24 * 60 * 60 // 345600000 seconds
	cfg := mustLoad(t,
		"I18N_RETENTION__IDEMPOTENCY_SECONDS=345600000",
		"I18N_RETENTION__JOB_RESULT_SECONDS=345600000",
		"I18N_RETENTION__REALTIME_REPLAY_SECONDS=345600000",
		"I18N_RETENTION__AUDIT_SECONDS=345600000",
	)
	if cfg.Retention.Idempotency != fourThousandDays*time.Second {
		t.Fatalf("Idempotency = %s, want 4000 days", cfg.Retention.Idempotency)
	}
}

func TestDeploymentModeValidation_SEC003(t *testing.T) {
	t.Run("https requires certificate and key", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_HTTP__MODE=https")
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("https with certificate and key is valid", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_HTTP__MODE=https",
			"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
			"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		)
		if cfg.HTTP.Mode != ModeHTTPS || !cfg.HTTP.TLS.Enabled {
			t.Fatalf("HTTP = %+v, want https with TLS enabled", cfg.HTTP)
		}
		if cfg.HTTP.TLS.MinVersion != "1.2" {
			t.Fatalf("MinVersion = %q, want the 1.2 default", cfg.HTTP.TLS.MinVersion)
		}
	})

	for _, version := range []string{"1.0", "1.1", "2.0", "tls1.2"} {
		t.Run("minVersion "+version+" is rejected", func(t *testing.T) {
			_, err := loadForTest(t,
				"I18N_HTTP__MODE=https",
				"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
				"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
				"I18N_HTTP__TLS__MIN_VERSION="+version,
			)
			requireErrorCode(t, err, CodeInvalidValue)
		})
	}

	t.Run("minVersion 1.3 is accepted", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_HTTP__MODE=https",
			"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
			"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
			"I18N_HTTP__TLS__MIN_VERSION=1.3",
		)
		if cfg.HTTP.TLS.MinVersionTLS() != tls.VersionTLS13 {
			t.Fatalf("MinVersionTLS = %#x, want TLS 1.3", cfg.HTTP.TLS.MinVersionTLS())
		}
	})

	t.Run("minVersion 1.2 maps to the TLS 1.2 constant", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_HTTP__MODE=https",
			"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
			"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		)
		if cfg.HTTP.TLS.MinVersion != "1.2" {
			t.Fatalf("MinVersion = %q, want the 1.2 default", cfg.HTTP.TLS.MinVersion)
		}
		if cfg.HTTP.TLS.MinVersionTLS() != tls.VersionTLS12 {
			t.Fatalf("MinVersionTLS = %#x, want TLS 1.2", cfg.HTTP.TLS.MinVersionTLS())
		}
	})

	t.Run("loopback mode requires a loopback address", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_HTTP__MODE=loopback-http",
			"I18N_HTTP__ADDR=0.0.0.0:8080",
		)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("loopback mode rejects TLS settings", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_HTTP__MODE=loopback-http",
			"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
			"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("minVersion outside https is rejected", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_HTTP__MODE=loopback-http",
			"I18N_HTTP__TLS__MIN_VERSION=1.3",
		)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("non-loopback address without a mode is rejected (SEC-003 explicit opt-in)", func(t *testing.T) {
		// SEC-003 requires an explicit opt-in for non-loopback plain HTTP:
		// silently deriving the mode would disable interactive authentication
		// without the operator choosing it.
		_, err := loadForTest(t, "I18N_HTTP__ADDR=:8080")
		configErr := requireErrorCode(t, err, CodeInvalidConfiguration)
		if configErr.Key != "http.mode" {
			t.Fatalf("error key = %q, want http.mode", configErr.Key)
		}
		if !strings.Contains(configErr.Error(), "non-loopback-http") {
			t.Fatalf("error = %v, want it to name the required explicit mode", configErr)
		}
	})

	t.Run("explicit loopback address without a mode derives loopback-http with a warning", func(t *testing.T) {
		cfg := mustLoad(t, "I18N_HTTP__ADDR=127.0.0.1:9000")
		if cfg.HTTP.Mode != ModeLoopbackHTTP {
			t.Fatalf("Mode = %q, want derived %q", cfg.HTTP.Mode, ModeLoopbackHTTP)
		}
		if !slices.Contains(cfg.Warnings, WarningDerivedDeploymentMode) {
			t.Fatalf("Warnings = %v, want %s", cfg.Warnings, WarningDerivedDeploymentMode)
		}
	})

	t.Run("zero-configuration start derives loopback-http silently", func(t *testing.T) {
		cfg := mustLoad(t)
		if cfg.HTTP.Mode != ModeLoopbackHTTP {
			t.Fatalf("Mode = %q, want %q", cfg.HTTP.Mode, ModeLoopbackHTTP)
		}
		if len(cfg.Warnings) != 0 {
			t.Fatalf("Warnings = %v, want none for a pure default start", cfg.Warnings)
		}
	})

	t.Run("TLS material without a mode derives https with a warning", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
			"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		)
		if cfg.HTTP.Mode != ModeHTTPS {
			t.Fatalf("Mode = %q, want derived https", cfg.HTTP.Mode)
		}
		if !slices.Contains(cfg.Warnings, WarningDerivedDeploymentMode) {
			t.Fatalf("Warnings = %v, want %s", cfg.Warnings, WarningDerivedDeploymentMode)
		}
	})

	t.Run("explicit non-loopback-http mode is accepted", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_HTTP__MODE=non-loopback-http",
			"I18N_HTTP__ADDR=0.0.0.0:8080",
		)
		if cfg.HTTP.Mode != ModeNonLoopbackHTTP {
			t.Fatalf("Mode = %q", cfg.HTTP.Mode)
		}
	})

	t.Run("non-loopback-http rejects TLS settings", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_HTTP__MODE=non-loopback-http",
			"I18N_HTTP__ADDR=0.0.0.0:8080",
			"I18N_HTTP__TLS__CERT_FILE=/run/secrets/tls.crt",
			"I18N_HTTP__TLS__KEY_FILE=/run/secrets/tls.key",
		)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("invalid mode value is rejected", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_HTTP__MODE=plain")
		requireErrorCode(t, err, CodeInvalidValue)
	})
}

func TestListenAddressValidation_ARC005(t *testing.T) {
	// Loopback addresses derive loopback-http mode and are accepted as-is.
	loopback := []string{
		"127.0.0.1:8080",
		"[::1]:8080",
		"localhost:8080",
		"127.0.0.1:0",
	}
	for _, addr := range loopback {
		t.Run("valid "+addr, func(t *testing.T) {
			if _, err := loadForTest(t, "I18N_HTTP__ADDR="+addr); err != nil {
				t.Fatalf("address %q rejected: %v", addr, err)
			}
		})
	}

	// Non-loopback addresses are well-formed but require the explicit
	// SEC-003 opt-in mode (F2).
	nonLoopback := []string{":8080", "0.0.0.0:8080"}
	for _, addr := range nonLoopback {
		t.Run("valid with explicit mode "+addr, func(t *testing.T) {
			cfg, err := loadForTest(t,
				"I18N_HTTP__ADDR="+addr,
				"I18N_HTTP__MODE=non-loopback-http",
			)
			if err != nil {
				t.Fatalf("address %q with explicit mode rejected: %v", addr, err)
			}
			if cfg.HTTP.Mode != ModeNonLoopbackHTTP {
				t.Fatalf("Mode = %q, want %q", cfg.HTTP.Mode, ModeNonLoopbackHTTP)
			}
		})
		t.Run("rejected without explicit mode "+addr, func(t *testing.T) {
			_, err := loadForTest(t, "I18N_HTTP__ADDR="+addr)
			requireErrorCode(t, err, CodeInvalidConfiguration)
		})
	}

	invalid := []string{
		"127.0.0.1",
		"127.0.0.1:",
		"127.0.0.1:abc",
		"127.0.0.1:65536",
		"127.0.0.1:-1",
		"http://127.0.0.1:8080",
	}
	for _, addr := range invalid {
		t.Run("invalid "+addr, func(t *testing.T) {
			_, err := loadForTest(t, "I18N_HTTP__ADDR="+addr)
			requireErrorCode(t, err, CodeInvalidValue)
		})
	}
}

func TestLoopbackDetection(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:8080", true},
		{"127.1.2.3:8080", true},
		{"[::1]:8080", true},
		{"localhost:8080", true},
		{"LOCALHOST:8080", true},
		{":8080", false},
		{"0.0.0.0:8080", false},
		{"[::]:8080", false},
		{"192.168.1.10:8080", false},
		{"example.com:8080", false},
	}
	for _, tc := range cases {
		if got := isLoopbackAddr(tc.addr); got != tc.want {
			t.Errorf("isLoopbackAddr(%q) = %t, want %t", tc.addr, got, tc.want)
		}
	}
}

func TestSessionCrossFieldValidation_ADR0018(t *testing.T) {
	t.Run("rotation longer than idle is rejected", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS=1000",
			"I18N_AUTH__SESSION__ROTATION_INTERVAL_SECONDS=2000",
		)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("idle longer than absolute is rejected", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS=3000000",
			"I18N_AUTH__SESSION__ABSOLUTE_TIMEOUT_SECONDS=2000000",
		)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("zero session timeout is rejected", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS=0")
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("idle timeout below the 60s refresh interval is rejected", func(t *testing.T) {
		// Round-2 F5: the identity layer's fixed 60s idle-refresh interval
		// must not exceed the idle timeout, so sub-60s values fail here at
		// config validation instead of at service construction.
		_, err := loadForTest(t, "I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS=59")
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("idle timeout of exactly 60s is accepted", func(t *testing.T) {
		// Rotation interval must also fit under the 60s idle timeout.
		cfg := mustLoad(t,
			"I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS=60",
			"I18N_AUTH__SESSION__ROTATION_INTERVAL_SECONDS=30",
		)
		if cfg.Auth.Session.IdleTimeout != 60*time.Second {
			t.Fatalf("IdleTimeout = %v, want 60s", cfg.Auth.Session.IdleTimeout)
		}
	})
}

func TestDatabasePoolValidation(t *testing.T) {
	t.Run("idle greater than open is rejected", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_DATABASE__MAX_OPEN_CONNS=2",
			"I18N_DATABASE__MAX_IDLE_CONNS=5",
		)
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("zero values defer to adapter defaults", func(t *testing.T) {
		cfg := mustLoad(t)
		if cfg.Database.MaxOpenConns != 0 || cfg.Database.MaxIdleConns != 0 {
			t.Fatalf("pool = %+v, want zeros", cfg.Database)
		}
	})

	t.Run("equal open and idle is valid", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_DATABASE__MAX_OPEN_CONNS=4",
			"I18N_DATABASE__MAX_IDLE_CONNS=4",
		)
		if cfg.Database.MaxOpenConns != 4 || cfg.Database.MaxIdleConns != 4 {
			t.Fatalf("pool = %+v", cfg.Database)
		}
	})
}

func TestLoginRateLimitValidation(t *testing.T) {
	_, err := loadForTest(t, "I18N_AUTH__LOGIN_RATE_LIMIT__PER_IP_PER_MINUTE=0")
	requireErrorCode(t, err, CodeInvalidConfiguration)

	_, err = loadForTest(t, "I18N_AUTH__LOGIN_RATE_LIMIT__PER_ACCOUNT_BURST=0")
	requireErrorCode(t, err, CodeInvalidConfiguration)
}

func TestHTTPTimeoutValidation(t *testing.T) {
	_, err := loadForTest(t, "I18N_HTTP__READ_HEADER_TIMEOUT_SECONDS=0")
	requireErrorCode(t, err, CodeInvalidConfiguration)

	_, err = loadForTest(t, "I18N_HTTP__GRACEFUL_SHUTDOWN_TIMEOUT_SECONDS=0")
	requireErrorCode(t, err, CodeInvalidConfiguration)
}

func TestValidateDefaultConfigIsIdempotent(t *testing.T) {
	cfg := mustLoad(t)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate on a loaded configuration: %v", err)
	}
}

func TestValidateRejectsHandBuiltInvalidConfig(t *testing.T) {
	// Validate is a standalone entry point for operator tooling, not only a
	// Load step: a hand-built contradictory configuration must fail too.
	cfg := mustLoad(t)
	cfg.Retention.Idempotency = time.Hour
	cfg.Retention.JobResult = 2 * time.Hour
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate accepted idempotency retention shorter than job-result retention")
	} else {
		requireErrorCode(t, err, CodeInvalidConfiguration)
	}
}

// TestLoadAndValidateAgreeOnErrorCodes_ReviewF5 verifies the review round 1
// fix: the same invalid value produces the same error code whether it arrives
// through Load (early checks) or through a direct Validate call, because both
// paths share the same rule helpers.
func TestLoadAndValidateAgreeOnErrorCodes_ReviewF5(t *testing.T) {
	t.Run("invalid driver", func(t *testing.T) {
		_, loadErr := loadForTest(t, "I18N_DATABASE__DRIVER=mysql")
		loadCode := requireErrorCode(t, loadErr, CodeInvalidValue)

		cfg := mustLoad(t)
		cfg.Database.Driver = "mysql"
		validateCode := requireErrorCode(t, cfg.Validate(), CodeInvalidValue)
		if loadCode.Code != validateCode.Code {
			t.Fatalf("Load code %q != Validate code %q for the same invalid driver", loadCode.Code, validateCode.Code)
		}
	})

	t.Run("invalid mode", func(t *testing.T) {
		_, loadErr := loadForTest(t, "I18N_HTTP__MODE=bogus")
		requireErrorCode(t, loadErr, CodeInvalidValue)

		cfg := mustLoad(t)
		cfg.HTTP.Mode = "bogus"
		requireErrorCode(t, cfg.Validate(), CodeInvalidValue)
	})

	t.Run("malformed address", func(t *testing.T) {
		_, loadErr := loadForTest(t, "I18N_HTTP__ADDR=not-an-address")
		requireErrorCode(t, loadErr, CodeInvalidValue)

		cfg := mustLoad(t)
		cfg.HTTP.Addr = "not-an-address"
		requireErrorCode(t, cfg.Validate(), CodeInvalidValue)
	})

	t.Run("empty application override slug", func(t *testing.T) {
		// Review round 3: the YAML loading path and direct Validate must
		// report the same code for an empty application override key.
		_, loadErr := loadWithYAML(t, `
provider:
  google:
    applications:
      "":
        credentialsJson: '{"private_key":"x"}'
`)
		requireErrorCode(t, loadErr, CodeInvalidValue)

		cfg := mustLoad(t)
		cfg.Provider.Google.Applications = map[string]GoogleAppOverride{
			"": {CredentialsJSON: "{\"private_key\":\"x\"}"},
		}
		requireErrorCode(t, cfg.Validate(), CodeInvalidValue)
	})
}

func TestStartupTimeoutAndPoolDefaults_P1002(t *testing.T) {
	t.Run("zero startup timeout is rejected", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_DATABASE__STARTUP_TIMEOUT_SECONDS=0")
		configErr := requireErrorCode(t, err, CodeInvalidConfiguration)
		if configErr.Key != "database.startupTimeoutSeconds" {
			t.Fatalf("error key = %q, want database.startupTimeoutSeconds", configErr.Key)
		}
	})

	t.Run("startup timeout defaults to 30 seconds", func(t *testing.T) {
		cfg := mustLoad(t)
		if cfg.Database.StartupTimeout != DefaultStartupTimeout {
			t.Fatalf("StartupTimeout = %s, want %s", cfg.Database.StartupTimeout, DefaultStartupTimeout)
		}
	})

	t.Run("configured startup timeout is honored", func(t *testing.T) {
		cfg := mustLoad(t, "I18N_DATABASE__STARTUP_TIMEOUT_SECONDS=45")
		if cfg.Database.StartupTimeout != 45*time.Second {
			t.Fatalf("StartupTimeout = %s, want 45s", cfg.Database.StartupTimeout)
		}
	})

	t.Run("pool durations default to bounded values", func(t *testing.T) {
		cfg := mustLoad(t)
		if cfg.Database.ConnMaxLifetime != DefaultConnMaxLifetime || cfg.Database.ConnMaxIdleTime != DefaultConnMaxIdleTime {
			t.Fatalf("pool durations = %s/%s, want %s/%s",
				cfg.Database.ConnMaxLifetime, cfg.Database.ConnMaxIdleTime, DefaultConnMaxLifetime, DefaultConnMaxIdleTime)
		}
	})

	t.Run("explicit zero disables a pool duration limit", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_DATABASE__CONN_MAX_LIFETIME_SECONDS=0",
			"I18N_DATABASE__CONN_MAX_IDLE_TIME_SECONDS=0",
		)
		if cfg.Database.ConnMaxLifetime != 0 || cfg.Database.ConnMaxIdleTime != 0 {
			t.Fatalf("pool durations = %s/%s, want explicit 0 disables",
				cfg.Database.ConnMaxLifetime, cfg.Database.ConnMaxIdleTime)
		}
	})
}

// TestValidateOverload_P3008 proves the overload validation rules (P3-008
// round-1 TESTS: validateOverload had zero test coverage). Every limit must
// be positive, cross-field ordering must hold, and retryAfterSeconds must be
// positive (round-1 UX D4).
func TestValidateOverload_P3008(t *testing.T) {
	t.Run("defaults are valid", func(t *testing.T) {
		cfg := mustLoad(t)
		if err := cfg.Validate(); err != nil {
			t.Fatalf("default config fails validation: %v", err)
		}
	})

	t.Run("zero maxConcurrent is rejected", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_OVERLOAD__EXPORT__MAX_CONCURRENT=0")
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("zero perSubjectPerSecond is rejected", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_OVERLOAD__EXPORT__PER_SUBJECT_PER_SECOND=0")
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("zero maxBodyBytes is rejected", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_OVERLOAD__WRITE__MAX_BODY_BYTES=0")
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("zero maxValues is rejected", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_OVERLOAD__WRITE__MAX_VALUES=0")
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("zero retryAfterSeconds is rejected (UX D4)", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_OVERLOAD__RETRY_AFTER_SECONDS=0")
		configErr := requireErrorCode(t, err, CodeInvalidConfiguration)
		if configErr.Key != "overload.retryAfterSeconds" {
			t.Fatalf("error key = %q, want overload.retryAfterSeconds", configErr.Key)
		}
	})

	t.Run("zero export timeout is rejected", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_OVERLOAD__EXPORT__TIMEOUT_SECONDS=0")
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("zero write timeout is rejected", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_OVERLOAD__WRITE__TIMEOUT_SECONDS=0")
		requireErrorCode(t, err, CodeInvalidConfiguration)
	})

	t.Run("maxDecodedBytes exceeding maxBodyBytes is rejected", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_OVERLOAD__WRITE__MAX_BODY_BYTES=1024",
			"I18N_OVERLOAD__WRITE__MAX_DECODED_BYTES=2048",
		)
		configErr := requireErrorCode(t, err, CodeInvalidConfiguration)
		if configErr.Key != "overload.write.maxDecodedBytes" {
			t.Fatalf("error key = %q, want overload.write.maxDecodedBytes", configErr.Key)
		}
	})

	t.Run("maxFileBytes exceeding maxTotalBytes is rejected", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_OVERLOAD__SNAPSHOT__MAX_FILE_BYTES=2048",
			"I18N_OVERLOAD__SNAPSHOT__MAX_TOTAL_BYTES=1024",
		)
		configErr := requireErrorCode(t, err, CodeInvalidConfiguration)
		if configErr.Key != "overload.snapshot.maxFileBytes" {
			t.Fatalf("error key = %q, want overload.snapshot.maxFileBytes", configErr.Key)
		}
	})

	t.Run("retryAfterSeconds overflow is rejected (UX D4)", func(t *testing.T) {
		_, err := loadForTest(t, "I18N_OVERLOAD__RETRY_AFTER_SECONDS=99999999999")
		requireErrorCode(t, err, CodeInvalidValue)
	})

	t.Run("write limits above DOM-013 ceiling emit warning (UX D4)", func(t *testing.T) {
		cfg := mustLoad(t,
			"I18N_OVERLOAD__WRITE__MAX_VALUES=50000",
			"I18N_OVERLOAD__WRITE__MAX_BODY_BYTES=134217728",
		)
		found := false
		for _, w := range cfg.Warnings {
			if w == WarningOverloadLimitAboveCeiling {
				found = true
			}
		}
		if !found {
			t.Fatalf("Warnings = %v, want %q for maxValues above ceiling", cfg.Warnings, WarningOverloadLimitAboveCeiling)
		}
	})

	t.Run("write limits at ceiling do not emit warning", func(t *testing.T) {
		cfg := mustLoad(t)
		for _, w := range cfg.Warnings {
			if w == WarningOverloadLimitAboveCeiling {
				t.Fatalf("default config emitted %q unexpectedly", WarningOverloadLimitAboveCeiling)
			}
		}
	})
}
