// Package config loads, validates, and prints the i18n server configuration.
//
// The implementation follows ADR-0003 (externalized, validated, redacted
// configuration), ADR-0018 (canonical environment names and deprecated
// aliases), and ADR-0019 (retention minimums, ordering, and no maximums).
// Configuration areas and defaults mirror docs/contract/defaults-v1.json and
// the ADR-0018 session defaults. Per ADR-0002 this package depends only on
// the standard library and the YAML port; it imports no domain, storage, or
// HTTP packages.
//
// # Sources and precedence
//
// Layers apply from lowest to highest precedence (ADR-0003):
//
//  1. Documented defaults.
//  2. An optional YAML file selected by the --config flag, I18N_CONFIG_FILE,
//     or the default search path (./i18n.yaml, then /etc/i18n/i18n.yaml).
//  3. Environment variables beginning with I18N_.
//  4. Secret-file values selected by a ..._FILE environment variable or a
//     YAML ...File property. A file reference replaces the scalar value at
//     the same key; specifying both forms at the same layer is a startup
//     error.
//
// Nested YAML keys are lowerCamelCase. Environment path segments are
// UPPER_SNAKE_CASE joined by double underscores under the I18N_ prefix:
// database.driver maps to I18N_DATABASE__DRIVER and
// retention.jobResultSeconds maps to I18N_RETENTION__JOB_RESULT_SECONDS.
//
// An empty string means the source does not set the key: lower-precedence
// layers and defaults still apply. It never erases a value set by a lower
// layer, so deployment tooling can leave a variable present-but-empty without
// overriding a YAML file.
//
// Unknown YAML keys, duplicate YAML keys, unknown I18N_* environment
// variables, invalid values, and contradictory cross-field settings are
// fatal: Load rejects the configuration before any listener opens or migration
// runs. The reserved I18N_CONFORMANCE_ and I18N_DATASET_ prefixes and
// non-I18N_ variables are ignored by this production loader (ADR-0018
// section 2). Deprecated aliases (I18N_HTTP_ADDR, I18N_POSTGRES_DSN,
// I18N_POSTGRES_URL) are accepted only when the canonical value is absent or
// identical; differing values are an environment_alias_conflict error and
// identical values emit a deprecated_environment_alias warning.
//
// Durations are unsigned integer seconds in YAML, environment, and printed
// output; human duration strings are deliberately not accepted because they
// would be ambiguous (ADR-0003).
//
// Secret files must be regular files, must not be symlinks, and must have
// mode 0600 or stricter on POSIX. At most 64 KiB are read, one trailing LF
// and an optional preceding CR are removed, and embedded NUL bytes are
// rejected. File contents never appear in error messages.
//
// MarshalEffectiveJSON prints the effective configuration once at startup as
// structured JSON with every secret replaced by "[REDACTED]" (ADR-0003).
package config

import (
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"slices"
	"strings"
	"time"
)

// DeploymentMode is the SEC-003 authentication mode table selection.
type DeploymentMode string

const (
	// ModeHTTPS serves TLS 1.2+ with Secure, HttpOnly, SameSite cookies.
	ModeHTTPS DeploymentMode = "https"
	// ModeLoopbackHTTP is the explicit loopback development mode: cookies may
	// omit Secure but HttpOnly, SameSite, and CSRF remain required.
	ModeLoopbackHTTP DeploymentMode = "loopback-http"
	// ModeNonLoopbackHTTP is the explicit insecure opt-in: interactive cookie
	// and CLI user/OIDC login are disabled (SEC-003).
	ModeNonLoopbackHTTP DeploymentMode = "non-loopback-http"
)

// DatabaseDriver is the configured database backend. ADR-0003 requires the
// value to be exactly "sqlite" or "postgres"; storage-level aliases such as
// "postgresql" are deliberately rejected here.
type DatabaseDriver string

const (
	DriverSQLite   DatabaseDriver = "sqlite"
	DriverPostgres DatabaseDriver = "postgres"
)

// Documented defaults (docs/contract/defaults-v1.json, ADR-0003, ADR-0018).
// Addr, Database.Driver, Database.Path, HTTP.Mode, and TLS.MinVersion are
// defaulted during load finalization because their defaults depend on other
// values: the default database is SQLite at ./data/i18n.db (ADR-0003).
const (
	DefaultAddr          = "127.0.0.1:8080"
	DefaultSQLitePath    = "./data/i18n.db"
	DefaultTLSMinVersion = "1.2"

	DefaultReadHeaderTimeoutSeconds       = 10
	DefaultReadBodyTimeoutSeconds         = 30
	DefaultIdleTimeoutSeconds             = 120
	DefaultGracefulShutdownTimeoutSeconds = 30

	// DefaultStartupTimeoutSeconds bounds database opening plus the production
	// migration chain at server startup (P1-002).
	DefaultStartupTimeoutSeconds = 30

	// Default connection-pool lifetime bounds (P1-002 review): connections are
	// recycled so a restarted or failed-over database cannot leave the pool
	// holding stale connections indefinitely. An explicit 0 disables a limit.
	DefaultConnMaxLifetimeSeconds = 1800 // 30 minutes
	DefaultConnMaxIdleTimeSeconds = 600  // 10 minutes

	// ADR-0018 section 3 session defaults.
	DefaultSessionIdleTimeoutSeconds      = 7 * 24 * 60 * 60  // 604800 (7 days)
	DefaultSessionAbsoluteTimeoutSeconds  = 30 * 24 * 60 * 60 // 2592000 (30 days)
	DefaultSessionRotationIntervalSeconds = 24 * 60 * 60      // 86400 (24 hours)

	// Login rate limits from defaults-v1.json (ADR-0012).
	DefaultLoginPerIPPerMinute      = 30
	DefaultLoginPerIPBurst          = 10
	DefaultLoginPerAccountPerMinute = 10
	DefaultLoginPerAccountBurst     = 5

	// OIDC start rate limit from defaults-v1.json rateLimits.oidcStartPerIp
	// (P1-004 review: the OIDC start route charges a dedicated per-IP bucket,
	// separate from the shared login bucket the callback charges).
	DefaultOIDCStartPerIPPerMinute = 60
	DefaultOIDCStartPerIPBurst     = 20

	// Retention defaults and minimums (defaults-v1.json, ADR-0019). ADR-0019
	// withdraws every maximum: only the minimums and the ordering rule remain.
	DefaultIdempotencyRetentionSeconds    = 400 * 24 * 60 * 60 // 34560000 (400 days)
	DefaultJobResultRetentionSeconds      = 30 * 24 * 60 * 60  // 2592000 (30 days)
	DefaultRealtimeReplayRetentionSeconds = 7 * 24 * 60 * 60   // 604800 (7 days)
	DefaultAuditRetentionSeconds          = 400 * 24 * 60 * 60 // 34560000 (400 days)

	MinIdempotencyRetentionSeconds    = DefaultIdempotencyRetentionSeconds
	MinJobResultRetentionSeconds      = DefaultJobResultRetentionSeconds
	MinRealtimeReplayRetentionSeconds = DefaultRealtimeReplayRetentionSeconds
	MinAuditRetentionSeconds          = DefaultAuditRetentionSeconds

	// ReceiptValiditySeconds is fixed at 900 by ADR-0003 and ADR-0019 and is
	// deliberately not configurable; it is not a RetentionConfig field.
	ReceiptValiditySeconds = 900

	// P3-008 bulk overload control defaults (SEC-004, PERF-002). Every value
	// mirrors docs/contract/defaults-v1.json so the documented defaults and
	// the Go constants stay in sync (guarded by defaults_sync_test.go).

	// Export overload defaults: concurrency.globalExports,
	// rateLimits.exportPerSubject, timeoutsSeconds.exportHandler.
	DefaultOverloadExportMaxConcurrent       = 64
	DefaultOverloadExportPerSubjectPerSecond = 100
	DefaultOverloadExportPerSubjectBurst     = 200
	DefaultOverloadExportTimeoutSeconds      = 600

	// Write (bulk upsert) overload defaults: limitsBytes.bulkUpsertRawBody,
	// limitsBytes.bulkUpsertDecodedJson, limitsBytes.bulkUpsertValues,
	// rateLimits.writePerSubject, timeoutsSeconds.largeApplyHandler.
	DefaultOverloadWriteMaxBodyBytes        = 64 << 20 // 67,108,864 bytes
	DefaultOverloadWriteMaxDecodedBytes     = 32 << 20 // 33,554,432 bytes
	DefaultOverloadWriteMaxValues           = 10_000
	DefaultOverloadWritePerSubjectPerSecond = 10
	DefaultOverloadWritePerSubjectBurst     = 20
	DefaultOverloadWriteTimeoutSeconds      = 600

	// Snapshot temporary-storage bounds (P3-002 Bounds plumbing, deferred
	// from ADR-0044 to this task): limitsBytes.snapshotTemporaryPerExport,
	// limitsBytes.aggregateTemporary, concurrency.globalExports.
	DefaultOverloadSnapshotMaxFileBytes  = 256 << 20 // 268,435,456 bytes
	DefaultOverloadSnapshotMaxTotalBytes = 2 << 30   // 2,147,483,648 bytes
	DefaultOverloadSnapshotMaxOpenFiles  = 64

	// DefaultOverloadRetryAfterSeconds is the Retry-After hint emitted on
	// 429 rate_limited and 503 overloaded responses when the operator does
	// not configure a more specific value (SEC-004: "Return 429 or 503 with
	// Retry-After where appropriate").
	DefaultOverloadRetryAfterSeconds = 30
)

// Default durations derived from the second constants above.
const (
	DefaultReadHeaderTimeout       = time.Duration(DefaultReadHeaderTimeoutSeconds) * time.Second
	DefaultReadBodyTimeout         = time.Duration(DefaultReadBodyTimeoutSeconds) * time.Second
	DefaultIdleTimeout             = time.Duration(DefaultIdleTimeoutSeconds) * time.Second
	DefaultGracefulShutdownTimeout = time.Duration(DefaultGracefulShutdownTimeoutSeconds) * time.Second
	DefaultStartupTimeout          = time.Duration(DefaultStartupTimeoutSeconds) * time.Second
	DefaultConnMaxLifetime         = time.Duration(DefaultConnMaxLifetimeSeconds) * time.Second
	DefaultConnMaxIdleTime         = time.Duration(DefaultConnMaxIdleTimeSeconds) * time.Second

	DefaultSessionIdleTimeout      = time.Duration(DefaultSessionIdleTimeoutSeconds) * time.Second
	DefaultSessionAbsoluteTimeout  = time.Duration(DefaultSessionAbsoluteTimeoutSeconds) * time.Second
	DefaultSessionRotationInterval = time.Duration(DefaultSessionRotationIntervalSeconds) * time.Second

	DefaultIdempotencyRetention    = time.Duration(DefaultIdempotencyRetentionSeconds) * time.Second
	DefaultJobResultRetention      = time.Duration(DefaultJobResultRetentionSeconds) * time.Second
	DefaultRealtimeReplayRetention = time.Duration(DefaultRealtimeReplayRetentionSeconds) * time.Second
	DefaultAuditRetention          = time.Duration(DefaultAuditRetentionSeconds) * time.Second

	MinIdempotencyRetention    = time.Duration(MinIdempotencyRetentionSeconds) * time.Second
	MinJobResultRetention      = time.Duration(MinJobResultRetentionSeconds) * time.Second
	MinRealtimeReplayRetention = time.Duration(MinRealtimeReplayRetentionSeconds) * time.Second
	MinAuditRetention          = time.Duration(MinAuditRetentionSeconds) * time.Second

	DefaultOverloadExportTimeout = time.Duration(DefaultOverloadExportTimeoutSeconds) * time.Second
	DefaultOverloadWriteTimeout  = time.Duration(DefaultOverloadWriteTimeoutSeconds) * time.Second
)

// maxDurationSeconds bounds second values so seconds*time.Second cannot
// overflow a time.Duration.
const maxDurationSeconds = uint64(math.MaxInt64 / int64(time.Second))

// Config is the fully resolved and validated server configuration. Durations
// are time.Duration values for consumers; every external representation
// (YAML, environment, printed JSON) uses unsigned integer seconds.
//
// Treat a loaded Config as immutable: copies share map and slice storage
// (Provider.Google.Applications, Warnings). Use EffectiveRedacted, which deep
// copies, before mutating or handing a copy to untrusted code.
type Config struct {
	HTTP      HTTPConfig
	Database  DatabaseConfig
	Auth      AuthConfig
	Retention RetentionConfig
	Provider  ProviderConfig
	Secrets   SecretsConfig
	Overload  OverloadConfig

	// Warnings holds non-secret warning codes emitted during loading, such as
	// deprecated_environment_alias. It is printed with the effective config.
	Warnings []string
}

// SecretsConfig holds the durable key-management settings (P1-005).
// MasterKeyFile is the path of an operator-provided secret file holding the
// 32-byte key-encryption key (KEK) that encrypts durable key material at rest
// in the instance_secrets table (ADR-0014: plaintext keys are never stored
// beside the database). The file follows the ADR-0003 secret-file rules
// (regular file, not a symlink, mode 0600 or stricter). The path itself is
// not a secret and is printed; the file contents are read by the secrets
// store at startup and never pass through this package. When empty, durable
// key material is stored encoded but unencrypted and the composition root
// logs a warning (SEC-003 permits an unencrypted database volume at the
// operator's risk).
type SecretsConfig struct {
	MasterKeyFile string
}

// HTTPConfig is the listener configuration.
type HTTPConfig struct {
	Addr                    string
	Mode                    DeploymentMode
	ReadHeaderTimeout       time.Duration
	ReadBodyTimeout         time.Duration
	IdleTimeout             time.Duration
	GracefulShutdownTimeout time.Duration
	TLS                     TLSConfig
}

// TLSConfig holds the HTTPS listener settings. CertFile and KeyFile are
// paths, not secret contents; the key material is read by net/http at serve
// time and never passes through this package.
type TLSConfig struct {
	// Enabled is derived: it is true exactly when Mode is ModeHTTPS.
	Enabled    bool
	CertFile   string
	KeyFile    string
	MinVersion string // "1.2" or "1.3"; SEC-003 forbids earlier versions
}

// MinVersionTLS returns the crypto/tls constant for the configured minimum
// version. Validate rejects any other value before the listener opens.
func (t TLSConfig) MinVersionTLS() uint16 {
	if t.MinVersion == "1.3" {
		return tls.VersionTLS13
	}
	return tls.VersionTLS12
}

// DatabaseConfig is the database selection and pool configuration. DSN is a
// secret: it is always redacted from printed output. DSNFile records the path
// of the secret file the DSN was read from, when a file reference was used.
type DatabaseConfig struct {
	Driver          DatabaseDriver
	Path            string // SQLite only
	DSN             string // secret; PostgreSQL only; resolved value
	DSNFile         string // path of the secret file used, if any
	MaxOpenConns    int    // 0 defers to the storage adapter default
	MaxIdleConns    int    // 0 defers to the storage adapter default
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration

	// StartupTimeout bounds database opening plus the production migration
	// chain at server startup (P1-002). It must be positive.
	StartupTimeout time.Duration
}

// AuthConfig holds session, login rate-limit, and OIDC settings. Cookie names
// and attributes are derived from the deployment mode by ADR-0018 and SEC-003
// and are deliberately not configurable; see Config.SessionCookieName.
type AuthConfig struct {
	Session        SessionConfig
	LoginRateLimit LoginRateLimitConfig
	OIDC           OIDCConfig
}

// SessionConfig holds the ADR-0018 section 3 session lifetimes.
type SessionConfig struct {
	IdleTimeout      time.Duration
	AbsoluteTimeout  time.Duration
	RotationInterval time.Duration
}

// LoginRateLimitConfig holds the login throttle buckets (ADR-0012).
type LoginRateLimitConfig struct {
	PerIPPerMinute      int
	PerIPBurst          int
	PerAccountPerMinute int
	PerAccountBurst     int
}

// OIDCConfig holds the browser OIDC authorization-code flow settings
// (P1-004, ADR-0018 section 5.1). OIDC is disabled by default; enabling it
// requires every other field. ClientSecret is a secret: it is always redacted
// from printed output, and ClientSecretFile records the path of the secret
// file it was read from, when a file reference was used. The flow lifetimes
// (10-minute state/nonce, 60-second clock skew) are fixed by ADR-0018 and are
// deliberately not configurable here.
type OIDCConfig struct {
	Enabled          bool
	ProviderURL      string
	ClientID         string
	ClientSecret     string // secret; resolved value
	ClientSecretFile string // path of the secret file used, if any
	RedirectURI      string
	StartRateLimit   OIDCStartRateLimitConfig
}

// OIDCStartRateLimitConfig holds the dedicated per-IP throttle bucket for the
// OIDC start route (defaults-v1.json rateLimits.oidcStartPerIp). The callback
// route charges the shared auth.loginRateLimit per-IP bucket instead: a
// callback presents a consumed-once state, so it needs no separate account
// dimension, and the start bucket keeps anonymous redirect generation from
// exhausting the login bucket legitimate sign-ins need.
type OIDCStartRateLimitConfig struct {
	PerIPPerMinute int
	PerIPBurst     int
}

// RetentionConfig holds the configurable retention periods. Receipt validity
// is fixed at ReceiptValiditySeconds and is not part of this struct.
type RetentionConfig struct {
	Idempotency    time.Duration
	JobResult      time.Duration
	RealtimeReplay time.Duration
	Audit          time.Duration
}

// OverloadConfig holds the P3-008 bulk overload controls (SEC-004, PERF-002):
// export concurrency and rate limits, write (bulk upsert) size and rate
// limits, handler timeouts, snapshot temporary-storage bounds, and the
// Retry-After hint emitted on 429/503 overload responses. Every default
// mirrors docs/contract/defaults-v1.json; the defaults still permit PERF-002's
// sustained mixed load (1,000 requests/second with 95% namespace reads).
type OverloadConfig struct {
	Export            OverloadExportConfig
	Write             OverloadWriteConfig
	Snapshot          OverloadSnapshotConfig
	RetryAfterSeconds uint64
}

// OverloadExportConfig holds the export overload controls. MaxConcurrent
// bounds concurrently running export materializations (concurrency.globalExports);
// a saturated semaphore answers 503 overloaded with Retry-After. The
// per-subject token bucket (rateLimits.exportPerSubject) answers 429
// rate_limited with Retry-After when a single subject exceeds its rate.
// Timeout bounds one export handler invocation (timeoutsSeconds.exportHandler).
type OverloadExportConfig struct {
	MaxConcurrent       int
	PerSubjectPerSecond int
	PerSubjectBurst     int
	Timeout             time.Duration
}

// OverloadWriteConfig holds the bulk upsert (write) overload controls.
// MaxBodyBytes bounds the raw request body on the wire
// (limitsBytes.bulkUpsertRawBody); MaxDecodedBytes and MaxValues bound the
// parsed batch (limitsBytes.bulkUpsertDecodedJson, limitsBytes.bulkUpsertValues).
// The per-subject token bucket (rateLimits.writePerSubject) answers 429
// rate_limited with Retry-After. Timeout bounds one bulk upsert handler
// invocation (timeoutsSeconds.largeApplyHandler).
type OverloadWriteConfig struct {
	MaxBodyBytes        int64
	MaxDecodedBytes     int64
	MaxValues           int
	PerSubjectPerSecond int
	PerSubjectBurst     int
	Timeout             time.Duration
}

// OverloadSnapshotConfig holds the P3-002 disk-backed snapshot
// temporary-storage bounds, plumbed through configuration for the first time
// in P3-008 (ADR-0044 explicitly deferred this plumbing). The values map onto
// snapshotfile.Bounds at the composition root.
type OverloadSnapshotConfig struct {
	MaxFileBytes  int64
	MaxTotalBytes int64
	MaxOpenFiles  int
}

// ProviderConfig holds translation provider credentials.
type ProviderConfig struct {
	Google GoogleConfig
}

// GoogleConfig holds the global Google Translate credentials and optional
// per-application overrides. CredentialsJSON is a secret and is always
// redacted from printed output; CredentialsFile records the path of the
// secret file it was read from, when a file reference was used. App-level
// overrides are YAML-only in this task; the precedence resolution between
// global and app-level credentials belongs to P6-001.
type GoogleConfig struct {
	CredentialsJSON string
	CredentialsFile string
	Applications    map[string]GoogleAppOverride
}

// GoogleAppOverride is one application-level credential override.
type GoogleAppOverride struct {
	CredentialsJSON string
	CredentialsFile string
}

// SessionCookieName returns the SPA session cookie name for the deployment
// mode (ADR-0018 section 3). Non-loopback plain HTTP disables interactive
// cookie authentication, so it returns "".
func (c Config) SessionCookieName() string {
	switch c.HTTP.Mode {
	case ModeHTTPS:
		return "__Host-i18n_session"
	case ModeLoopbackHTTP:
		return "i18n_session_dev"
	default:
		return ""
	}
}

// InteractiveAuthEnabled reports whether interactive cookie/SPA
// authentication and CLI user/OIDC login are permitted in the deployment mode
// (SEC-003 mode table).
func (c Config) InteractiveAuthEnabled() bool {
	return c.HTTP.Mode != ModeNonLoopbackHTTP
}

// LoadOptions controls where Load reads configuration from.
type LoadOptions struct {
	// ConfigFile is an explicit YAML path (the --config flag). It wins over
	// I18N_CONFIG_FILE and the default search path, and it must exist.
	ConfigFile string

	// Environ supplies environment entries in "KEY=VALUE" form. Nil reads
	// os.Environ(); tests inject a hermetic list.
	Environ []string

	// SearchPaths lists default-search candidates used when neither
	// ConfigFile nor I18N_CONFIG_FILE selects a file. Nil uses the ADR-0003
	// defaults ("i18n.yaml", then "/etc/i18n/i18n.yaml"); an empty slice
	// disables the search entirely.
	SearchPaths []string
}

// Load resolves the effective configuration from defaults, the optional YAML
// file, environment overrides, and secret-file references, then validates it.
// On any failure it returns a zero Config and an *Error with a stable code.
func Load(opts LoadOptions) (Config, error) {
	env, err := environmentMap(opts.Environ)
	if err != nil {
		return Config{}, err
	}
	l := &loader{}
	l.setDefaults()

	yamlPath, err := selectConfigFile(opts, env)
	if err != nil {
		return Config{}, err
	}
	if yamlPath != "" {
		if err := l.applyYAMLFile(yamlPath); err != nil {
			return Config{}, err
		}
	}
	if err := l.applyEnvironment(env); err != nil {
		return Config{}, err
	}
	// Early checks run before secret files are read so an inapplicable or
	// invalid file reference is rejected without opening the file.
	if err := l.earlyChecks(); err != nil {
		return Config{}, err
	}
	if err := l.resolveSecrets(); err != nil {
		return Config{}, err
	}
	if err := l.applyFinalDefaults(); err != nil {
		return Config{}, err
	}
	l.warnOverloadCeilings()

	cfg := l.cfg
	cfg.Warnings = l.warnings
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// warnOverloadCeilings emits WarningOverloadLimitAboveCeiling when a
// configured P3-008 write limit exceeds the DOM-013 normative ceiling
// (P3-008 round-1 UX D4). The config package cannot import internal/domain
// (ADR-0002 stdlib-only), so the ceilings are the config package's own
// DefaultOverloadWriteMaxValues / DefaultOverloadWriteMaxDecodedBytes
// constants — which mirror the DOM-013 values through docs/contract/
// defaults-v1.json (limitsBytes.bulkUpsertValues / bulkUpsertDecodedJson),
// guarded by defaults_sync_test.go. The service clamps the effective limit
// to the ceiling at construction; the warning makes that clamp visible in
// the printed effective configuration rather than silently showing a value
// that overstates what is enforced.
func (l *loader) warnOverloadCeilings() {
	if l.cfg.Overload.Write.MaxValues > DefaultOverloadWriteMaxValues {
		l.warn(WarningOverloadLimitAboveCeiling)
	}
	if l.cfg.Overload.Write.MaxDecodedBytes > DefaultOverloadWriteMaxDecodedBytes {
		l.warn(WarningOverloadLimitAboveCeiling)
	}
}

// loader carries the working configuration plus the raw secret-slot inputs
// that need layer-aware resolution after all scalar layers have been applied.
type loader struct {
	cfg      Config
	warnings []string

	// explicit records which keys the operator actually set (YAML or
	// environment), as opposed to values that came from defaults. Deployment
	// mode derivation and its warning depend on this distinction.
	explicit map[string]bool

	dsn           secretInput
	googleCred    secretInput
	googleAppCred map[string]*secretInput
	oidcSecret    secretInput
}

// markExplicit records that the operator set a configuration key.
func (l *loader) markExplicit(key string) {
	if l.explicit == nil {
		l.explicit = make(map[string]bool)
	}
	l.explicit[key] = true
}

func (l *loader) setDefaults() {
	l.cfg.HTTP.ReadHeaderTimeout = DefaultReadHeaderTimeout
	l.cfg.HTTP.ReadBodyTimeout = DefaultReadBodyTimeout
	l.cfg.HTTP.IdleTimeout = DefaultIdleTimeout
	l.cfg.HTTP.GracefulShutdownTimeout = DefaultGracefulShutdownTimeout
	l.cfg.Database.ConnMaxLifetime = DefaultConnMaxLifetime
	l.cfg.Database.ConnMaxIdleTime = DefaultConnMaxIdleTime
	l.cfg.Database.StartupTimeout = DefaultStartupTimeout
	l.cfg.Auth.Session.IdleTimeout = DefaultSessionIdleTimeout
	l.cfg.Auth.Session.AbsoluteTimeout = DefaultSessionAbsoluteTimeout
	l.cfg.Auth.Session.RotationInterval = DefaultSessionRotationInterval
	l.cfg.Auth.LoginRateLimit = LoginRateLimitConfig{
		PerIPPerMinute:      DefaultLoginPerIPPerMinute,
		PerIPBurst:          DefaultLoginPerIPBurst,
		PerAccountPerMinute: DefaultLoginPerAccountPerMinute,
		PerAccountBurst:     DefaultLoginPerAccountBurst,
	}
	l.cfg.Auth.OIDC.StartRateLimit = OIDCStartRateLimitConfig{
		PerIPPerMinute: DefaultOIDCStartPerIPPerMinute,
		PerIPBurst:     DefaultOIDCStartPerIPBurst,
	}
	l.cfg.Retention.Idempotency = DefaultIdempotencyRetention
	l.cfg.Retention.JobResult = DefaultJobResultRetention
	l.cfg.Retention.RealtimeReplay = DefaultRealtimeReplayRetention
	l.cfg.Retention.Audit = DefaultAuditRetention
	l.cfg.Overload.Export = OverloadExportConfig{
		MaxConcurrent:       DefaultOverloadExportMaxConcurrent,
		PerSubjectPerSecond: DefaultOverloadExportPerSubjectPerSecond,
		PerSubjectBurst:     DefaultOverloadExportPerSubjectBurst,
		Timeout:             DefaultOverloadExportTimeout,
	}
	l.cfg.Overload.Write = OverloadWriteConfig{
		MaxBodyBytes:        DefaultOverloadWriteMaxBodyBytes,
		MaxDecodedBytes:     DefaultOverloadWriteMaxDecodedBytes,
		MaxValues:           DefaultOverloadWriteMaxValues,
		PerSubjectPerSecond: DefaultOverloadWritePerSubjectPerSecond,
		PerSubjectBurst:     DefaultOverloadWritePerSubjectBurst,
		Timeout:             DefaultOverloadWriteTimeout,
	}
	l.cfg.Overload.Snapshot = OverloadSnapshotConfig{
		MaxFileBytes:  DefaultOverloadSnapshotMaxFileBytes,
		MaxTotalBytes: DefaultOverloadSnapshotMaxTotalBytes,
		MaxOpenFiles:  DefaultOverloadSnapshotMaxOpenFiles,
	}
	l.cfg.Overload.RetryAfterSeconds = DefaultOverloadRetryAfterSeconds
}

// warn records a warning code once; Warnings is a set of codes, not a log.
func (l *loader) warn(code string) {
	for _, existing := range l.warnings {
		if existing == code {
			return
		}
	}
	l.warnings = append(l.warnings, code)
}

// earlyChecks applies the driver default and rejects invalid enums and
// inapplicable backend-specific settings before any secret file is read.
// Enum checks share helpers with Validate so Load and direct Validate calls
// always report the same code for the same invalid value.
func (l *loader) earlyChecks() error {
	if l.cfg.Database.Driver == "" {
		l.cfg.Database.Driver = DriverSQLite
	}
	if err := checkDriverEnum(l.cfg.Database.Driver); err != nil {
		return err
	}
	// Address format is checked before mode derivation so a malformed
	// address reports invalid_value instead of being masked by the
	// non-loopback mode error.
	if l.cfg.HTTP.Addr != "" {
		if err := checkAddrFormat(l.cfg.HTTP.Addr); err != nil {
			return err
		}
	}
	if l.cfg.HTTP.Mode != "" {
		if err := checkModeEnum(l.cfg.HTTP.Mode); err != nil {
			return err
		}
	}
	// Backend-specific settings are rejected when inapplicable (ADR-0003).
	if l.cfg.Database.Driver == DriverSQLite && l.dsn.specified() {
		return newError(CodeInvalidConfiguration, "database.dsn",
			"SQLite does not accept a DSN or DSN file; set database.driver to %q to use PostgreSQL", DriverPostgres)
	}
	if l.cfg.Database.Driver == DriverPostgres && l.cfg.Database.Path != "" {
		return newError(CodeInvalidConfiguration, "database.path",
			"PostgreSQL does not accept database.path; it is SQLite-only")
	}
	return nil
}

// applyFinalDefaults fills the defaults that depend on other resolved values
// and derives the deployment mode when the operator did not select one.
func (l *loader) applyFinalDefaults() error {
	if l.cfg.HTTP.Addr == "" {
		l.cfg.HTTP.Addr = DefaultAddr
	}
	if l.cfg.Database.Driver == DriverSQLite && l.cfg.Database.Path == "" {
		l.cfg.Database.Path = DefaultSQLitePath
	}
	if l.cfg.HTTP.Mode == "" {
		mode, warn, err := deriveDeploymentMode(l.cfg.HTTP, l.explicit)
		if err != nil {
			return err
		}
		l.cfg.HTTP.Mode = mode
		if warn {
			l.warn(WarningDerivedDeploymentMode)
		}
	}
	if l.cfg.HTTP.Mode == ModeHTTPS && l.cfg.HTTP.TLS.MinVersion == "" {
		l.cfg.HTTP.TLS.MinVersion = DefaultTLSMinVersion
	}
	l.cfg.HTTP.TLS.Enabled = l.cfg.HTTP.Mode == ModeHTTPS
	return nil
}

// deriveDeploymentMode selects the mode when the operator did not set
// http.mode explicitly. It returns the mode, whether a derived_deployment_mode
// warning should be emitted, and any error.
//
// SEC-003 requires an explicit opt-in for non-loopback plain HTTP: a
// non-loopback listen address without TLS material and without an explicit
// mode is a startup error, not a silent downgrade that disables interactive
// authentication. Loopback derivation keeps the zero-configuration default
// working; configuring TLS material derives https. The warning is emitted
// when the derivation consumed explicit operator input (an address or TLS
// material was configured without a mode); a pure zero-configuration start
// derives loopback-http silently because the effective-config print already
// shows the mode.
func deriveDeploymentMode(http HTTPConfig, explicit map[string]bool) (mode DeploymentMode, warn bool, err error) {
	if http.TLS.CertFile != "" || http.TLS.KeyFile != "" {
		return ModeHTTPS, true, nil
	}
	if isLoopbackAddr(http.Addr) {
		return ModeLoopbackHTTP, explicit["http.addr"], nil
	}
	return "", false, newError(CodeInvalidConfiguration, "http.mode",
		"listen address %q is non-loopback; set http.mode explicitly to %q (SEC-003 explicit insecure opt-in) or configure http.tls for %q",
		http.Addr, ModeNonLoopbackHTTP, ModeHTTPS)
}

// isLoopbackAddr reports whether the host part of a host:port listen address
// is loopback. An empty host (":8080") binds every interface and is not
// loopback. Unresolvable hostnames are treated as non-loopback: configuration
// validation must not depend on DNS.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return isLoopbackHost(host)
}

// isLoopbackHost reports whether a URL host name is loopback: the name
// "localhost" (case-insensitive) or a loopback IP literal. Unresolvable
// hostnames are treated as non-loopback: configuration validation must not
// depend on DNS.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// resolveSecrets applies ADR-0003 layer 4: every secret-file reference is
// read and replaces the scalar value at the same key.
func (l *loader) resolveSecrets() error {
	value, fileUsed, err := l.dsn.resolve("database.dsn")
	if err != nil {
		return err
	}
	l.cfg.Database.DSN = value
	l.cfg.Database.DSNFile = fileUsed

	value, fileUsed, err = l.googleCred.resolve("provider.google.credentialsJson")
	if err != nil {
		return err
	}
	l.cfg.Provider.Google.CredentialsJSON = value
	l.cfg.Provider.Google.CredentialsFile = fileUsed

	value, fileUsed, err = l.oidcSecret.resolve("auth.oidc.clientSecret")
	if err != nil {
		return err
	}
	l.cfg.Auth.OIDC.ClientSecret = value
	l.cfg.Auth.OIDC.ClientSecretFile = fileUsed

	if len(l.googleAppCred) > 0 {
		apps := make(map[string]GoogleAppOverride, len(l.googleAppCred))
		for _, slug := range sortedKeys(l.googleAppCred) {
			value, fileUsed, err := l.googleAppCred[slug].resolve("provider.google.applications." + slug + ".credentialsJson")
			if err != nil {
				return err
			}
			apps[slug] = GoogleAppOverride{CredentialsJSON: value, CredentialsFile: fileUsed}
		}
		l.cfg.Provider.Google.Applications = apps
	}
	return nil
}

// selectConfigFile chooses the YAML file: the explicit flag, then
// I18N_CONFIG_FILE, then the first existing default-search candidate. An
// explicitly selected file must exist and be a regular file. Errors carry the
// key of the source that selected the file so operators can tell a bad
// --config flag apart from a bad I18N_CONFIG_FILE variable.
func selectConfigFile(opts LoadOptions, env map[string]string) (string, error) {
	explicit := opts.ConfigFile
	key := "--config"
	if explicit == "" {
		explicit = env[EnvConfigFile]
		key = EnvConfigFile
	}
	if explicit != "" {
		if err := requireRegularFile(explicit); err != nil {
			return "", newError(CodeConfigFile, key, "%v", err)
		}
		return explicit, nil
	}
	search := opts.SearchPaths
	if search == nil {
		search = []string{"i18n.yaml", "/etc/i18n/i18n.yaml"}
	}
	for _, candidate := range search {
		info, err := os.Stat(candidate)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", newError(CodeConfigFile, "", "cannot stat configuration file candidate %q: %v", candidate, err)
		}
		if !info.Mode().IsRegular() {
			return "", newError(CodeConfigFile, "", "configuration file candidate %q is not a regular file", candidate)
		}
		return candidate, nil
	}
	return "", nil
}

func requireRegularFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("cannot stat configuration file %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("configuration file %q is not a regular file", path)
	}
	return nil
}

// environmentMap converts KEY=VALUE entries into a map. Later entries win,
// matching process-environment semantics.
func environmentMap(environ []string) (map[string]string, error) {
	if environ == nil {
		environ = os.Environ()
	}
	env := make(map[string]string, len(environ))
	for _, entry := range environ {
		key, value, found := strings.Cut(entry, "=")
		if !found {
			return nil, newError(CodeInvalidValue, "", "environment entry %q is not in KEY=VALUE form", entry)
		}
		env[key] = value
	}
	return env, nil
}

// durationFromSeconds converts an unsigned seconds value into a Duration,
// rejecting values that would overflow.
func durationFromSeconds(key string, seconds uint64) (time.Duration, error) {
	if seconds > maxDurationSeconds {
		return 0, newError(CodeInvalidValue, key,
			"duration %d seconds exceeds the maximum representable duration", seconds)
	}
	return time.Duration(seconds) * time.Second, nil
}

// sortedKeys returns the map keys in sorted order so error selection and
// output are deterministic.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
