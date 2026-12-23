package config

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Environment variable names and reserved partitions (ADR-0003, ADR-0018
// section 2). The production loader recognizes the canonical names below
// before rejecting unknown variables; the reserved I18N_CONFORMANCE_ and
// I18N_DATASET_ prefixes and the documented conformance-only names are
// ignored rather than merged into server configuration, and variables without
// the I18N_ prefix (such as the harness-only POSTGRES_DSN) are never
// examined. I18N_POSTGRES_DSN and I18N_POSTGRES_URL are the exception among
// the harness names: ADR-0018 section 2.1 and the contract fixture make them
// deprecated production aliases for I18N_DATABASE__DSN.
const (
	// EnvConfigFile selects the optional YAML file. It is handled during file
	// selection, not applied to Config.
	EnvConfigFile = "I18N_CONFIG_FILE"

	environmentPrefix         = "I18N_"
	reservedConformancePrefix = "I18N_CONFORMANCE_"
	reservedDatasetPrefix     = "I18N_DATASET_"
)

// reservedExactNames are documented conformance-harness variables that the
// production loader ignores (ADR-0018 section 2.2; the contract fixture's
// reservedNamespaces.conformanceOnly list). They are not server
// configuration, so they neither apply nor fail startup.
var reservedExactNames = map[string]bool{
	"I18N_REQUIRE_POSTGRES": true,
	"I18N_SUITE_SELECTOR":   true,
	"I18N_SUMMARY_FILE":     true,
	"I18N_GO":               true,
}

// envBinding maps one canonical environment variable to its configuration
// key. Aliases are deprecated names accepted under the ADR-0018 conflict
// rule: every set value in the group must be identical, identical values are
// accepted with a deprecated_environment_alias warning, and differing values
// are an environment_alias_conflict error. Values are never echoed in
// conflict errors because DSN aliases carry credentials.
type envBinding struct {
	name    string
	key     string // dotted lowerCamelCase configuration key
	aliases []string
	set     func(l *loader, raw string) error
}

// envBindings is the closed registry of production environment variables.
// Unknown I18N_* variables are fatal, so every accepted name must be listed
// here. The registry is verified against deriveEnvName by test.
var envBindings = []envBinding{
	{name: "I18N_HTTP__ADDR", key: "http.addr", aliases: []string{"I18N_HTTP_ADDR"},
		set: stringSetter(func(l *loader) *string { return &l.cfg.HTTP.Addr })},
	{name: "I18N_HTTP__MODE", key: "http.mode",
		set: stringSetter(func(l *loader) *DeploymentMode { return &l.cfg.HTTP.Mode })},
	{name: "I18N_HTTP__READ_HEADER_TIMEOUT_SECONDS", key: "http.readHeaderTimeoutSeconds",
		set: secondsSetter("http.readHeaderTimeoutSeconds", func(l *loader) *time.Duration { return &l.cfg.HTTP.ReadHeaderTimeout })},
	{name: "I18N_HTTP__READ_BODY_TIMEOUT_SECONDS", key: "http.readBodyTimeoutSeconds",
		set: secondsSetter("http.readBodyTimeoutSeconds", func(l *loader) *time.Duration { return &l.cfg.HTTP.ReadBodyTimeout })},
	{name: "I18N_HTTP__IDLE_TIMEOUT_SECONDS", key: "http.idleTimeoutSeconds",
		set: secondsSetter("http.idleTimeoutSeconds", func(l *loader) *time.Duration { return &l.cfg.HTTP.IdleTimeout })},
	{name: "I18N_HTTP__GRACEFUL_SHUTDOWN_TIMEOUT_SECONDS", key: "http.gracefulShutdownTimeoutSeconds",
		set: secondsSetter("http.gracefulShutdownTimeoutSeconds", func(l *loader) *time.Duration { return &l.cfg.HTTP.GracefulShutdownTimeout })},
	{name: "I18N_HTTP__TLS__CERT_FILE", key: "http.tls.certFile",
		set: stringSetter(func(l *loader) *string { return &l.cfg.HTTP.TLS.CertFile })},
	{name: "I18N_HTTP__TLS__KEY_FILE", key: "http.tls.keyFile",
		set: stringSetter(func(l *loader) *string { return &l.cfg.HTTP.TLS.KeyFile })},
	{name: "I18N_HTTP__TLS__MIN_VERSION", key: "http.tls.minVersion",
		set: stringSetter(func(l *loader) *string { return &l.cfg.HTTP.TLS.MinVersion })},

	{name: "I18N_DATABASE__DRIVER", key: "database.driver",
		set: stringSetter(func(l *loader) *DatabaseDriver { return &l.cfg.Database.Driver })},
	{name: "I18N_DATABASE__PATH", key: "database.path",
		set: stringSetter(func(l *loader) *string { return &l.cfg.Database.Path })},
	{name: "I18N_DATABASE__DSN", key: "database.dsn", aliases: []string{"I18N_POSTGRES_DSN", "I18N_POSTGRES_URL"},
		set: func(l *loader, raw string) error { l.dsn.envScalar = raw; return nil }},
	{name: "I18N_DATABASE__DSN_FILE", key: "database.dsnFile",
		set: func(l *loader, raw string) error { l.dsn.envFile = raw; return nil }},
	{name: "I18N_DATABASE__MAX_OPEN_CONNS", key: "database.maxOpenConns",
		set: countSetter("database.maxOpenConns", func(l *loader) *int { return &l.cfg.Database.MaxOpenConns })},
	{name: "I18N_DATABASE__MAX_IDLE_CONNS", key: "database.maxIdleConns",
		set: countSetter("database.maxIdleConns", func(l *loader) *int { return &l.cfg.Database.MaxIdleConns })},
	{name: "I18N_DATABASE__CONN_MAX_LIFETIME_SECONDS", key: "database.connMaxLifetimeSeconds",
		set: secondsSetter("database.connMaxLifetimeSeconds", func(l *loader) *time.Duration { return &l.cfg.Database.ConnMaxLifetime })},
	{name: "I18N_DATABASE__CONN_MAX_IDLE_TIME_SECONDS", key: "database.connMaxIdleTimeSeconds",
		set: secondsSetter("database.connMaxIdleTimeSeconds", func(l *loader) *time.Duration { return &l.cfg.Database.ConnMaxIdleTime })},
	{name: "I18N_DATABASE__STARTUP_TIMEOUT_SECONDS", key: "database.startupTimeoutSeconds",
		set: secondsSetter("database.startupTimeoutSeconds", func(l *loader) *time.Duration { return &l.cfg.Database.StartupTimeout })},

	{name: "I18N_AUTH__SESSION__IDLE_TIMEOUT_SECONDS", key: "auth.session.idleTimeoutSeconds",
		set: secondsSetter("auth.session.idleTimeoutSeconds", func(l *loader) *time.Duration { return &l.cfg.Auth.Session.IdleTimeout })},
	{name: "I18N_AUTH__SESSION__ABSOLUTE_TIMEOUT_SECONDS", key: "auth.session.absoluteTimeoutSeconds",
		set: secondsSetter("auth.session.absoluteTimeoutSeconds", func(l *loader) *time.Duration { return &l.cfg.Auth.Session.AbsoluteTimeout })},
	{name: "I18N_AUTH__SESSION__ROTATION_INTERVAL_SECONDS", key: "auth.session.rotationIntervalSeconds",
		set: secondsSetter("auth.session.rotationIntervalSeconds", func(l *loader) *time.Duration { return &l.cfg.Auth.Session.RotationInterval })},
	{name: "I18N_AUTH__LOGIN_RATE_LIMIT__PER_IP_PER_MINUTE", key: "auth.loginRateLimit.perIpPerMinute",
		set: countSetter("auth.loginRateLimit.perIpPerMinute", func(l *loader) *int { return &l.cfg.Auth.LoginRateLimit.PerIPPerMinute })},
	{name: "I18N_AUTH__LOGIN_RATE_LIMIT__PER_IP_BURST", key: "auth.loginRateLimit.perIpBurst",
		set: countSetter("auth.loginRateLimit.perIpBurst", func(l *loader) *int { return &l.cfg.Auth.LoginRateLimit.PerIPBurst })},
	{name: "I18N_AUTH__LOGIN_RATE_LIMIT__PER_ACCOUNT_PER_MINUTE", key: "auth.loginRateLimit.perAccountPerMinute",
		set: countSetter("auth.loginRateLimit.perAccountPerMinute", func(l *loader) *int { return &l.cfg.Auth.LoginRateLimit.PerAccountPerMinute })},
	{name: "I18N_AUTH__LOGIN_RATE_LIMIT__PER_ACCOUNT_BURST", key: "auth.loginRateLimit.perAccountBurst",
		set: countSetter("auth.loginRateLimit.perAccountBurst", func(l *loader) *int { return &l.cfg.Auth.LoginRateLimit.PerAccountBurst })},

	{name: "I18N_AUTH__OIDC__ENABLED", key: "auth.oidc.enabled",
		set: boolSetter("auth.oidc.enabled", func(l *loader) *bool { return &l.cfg.Auth.OIDC.Enabled })},
	{name: "I18N_AUTH__OIDC__PROVIDER_URL", key: "auth.oidc.providerUrl",
		set: stringSetter(func(l *loader) *string { return &l.cfg.Auth.OIDC.ProviderURL })},
	{name: "I18N_AUTH__OIDC__CLIENT_ID", key: "auth.oidc.clientId",
		set: stringSetter(func(l *loader) *string { return &l.cfg.Auth.OIDC.ClientID })},
	{name: "I18N_AUTH__OIDC__CLIENT_SECRET", key: "auth.oidc.clientSecret",
		set: func(l *loader, raw string) error { l.oidcSecret.envScalar = raw; return nil }},
	{name: "I18N_AUTH__OIDC__CLIENT_SECRET_FILE", key: "auth.oidc.clientSecretFile",
		set: func(l *loader, raw string) error { l.oidcSecret.envFile = raw; return nil }},
	{name: "I18N_AUTH__OIDC__REDIRECT_URI", key: "auth.oidc.redirectUri",
		set: stringSetter(func(l *loader) *string { return &l.cfg.Auth.OIDC.RedirectURI })},
	{name: "I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_PER_MINUTE", key: "auth.oidc.startRateLimit.perIpPerMinute",
		set: countSetter("auth.oidc.startRateLimit.perIpPerMinute", func(l *loader) *int { return &l.cfg.Auth.OIDC.StartRateLimit.PerIPPerMinute })},
	{name: "I18N_AUTH__OIDC__START_RATE_LIMIT__PER_IP_BURST", key: "auth.oidc.startRateLimit.perIpBurst",
		set: countSetter("auth.oidc.startRateLimit.perIpBurst", func(l *loader) *int { return &l.cfg.Auth.OIDC.StartRateLimit.PerIPBurst })},

	{name: "I18N_RETENTION__IDEMPOTENCY_SECONDS", key: "retention.idempotencySeconds",
		set: secondsSetter("retention.idempotencySeconds", func(l *loader) *time.Duration { return &l.cfg.Retention.Idempotency })},
	{name: "I18N_RETENTION__JOB_RESULT_SECONDS", key: "retention.jobResultSeconds",
		set: secondsSetter("retention.jobResultSeconds", func(l *loader) *time.Duration { return &l.cfg.Retention.JobResult })},
	{name: "I18N_RETENTION__REALTIME_REPLAY_SECONDS", key: "retention.realtimeReplaySeconds",
		set: secondsSetter("retention.realtimeReplaySeconds", func(l *loader) *time.Duration { return &l.cfg.Retention.RealtimeReplay })},
	{name: "I18N_RETENTION__AUDIT_SECONDS", key: "retention.auditSeconds",
		set: secondsSetter("retention.auditSeconds", func(l *loader) *time.Duration { return &l.cfg.Retention.Audit })},

	{name: "I18N_PROVIDER__GOOGLE__CREDENTIALS_JSON", key: "provider.google.credentialsJson",
		set: func(l *loader, raw string) error { l.googleCred.envScalar = raw; return nil }},
	{name: "I18N_PROVIDER__GOOGLE__CREDENTIALS_FILE", key: "provider.google.credentialsFile",
		set: func(l *loader, raw string) error { l.googleCred.envFile = raw; return nil }},

	{name: "I18N_SECRETS__MASTER_KEY_FILE", key: "secrets.masterKeyFile",
		set: stringSetter(func(l *loader) *string { return &l.cfg.Secrets.MasterKeyFile })},

	{name: "I18N_OVERLOAD__EXPORT__MAX_CONCURRENT", key: "overload.export.maxConcurrent",
		set: countSetter("overload.export.maxConcurrent", func(l *loader) *int { return &l.cfg.Overload.Export.MaxConcurrent })},
	{name: "I18N_OVERLOAD__EXPORT__PER_SUBJECT_PER_SECOND", key: "overload.export.perSubjectPerSecond",
		set: countSetter("overload.export.perSubjectPerSecond", func(l *loader) *int { return &l.cfg.Overload.Export.PerSubjectPerSecond })},
	{name: "I18N_OVERLOAD__EXPORT__PER_SUBJECT_BURST", key: "overload.export.perSubjectBurst",
		set: countSetter("overload.export.perSubjectBurst", func(l *loader) *int { return &l.cfg.Overload.Export.PerSubjectBurst })},
	{name: "I18N_OVERLOAD__EXPORT__TIMEOUT_SECONDS", key: "overload.export.timeoutSeconds",
		set: secondsSetter("overload.export.timeoutSeconds", func(l *loader) *time.Duration { return &l.cfg.Overload.Export.Timeout })},

	{name: "I18N_OVERLOAD__WRITE__MAX_BODY_BYTES", key: "overload.write.maxBodyBytes",
		set: int64Setter("overload.write.maxBodyBytes", func(l *loader) *int64 { return &l.cfg.Overload.Write.MaxBodyBytes })},
	{name: "I18N_OVERLOAD__WRITE__MAX_DECODED_BYTES", key: "overload.write.maxDecodedBytes",
		set: int64Setter("overload.write.maxDecodedBytes", func(l *loader) *int64 { return &l.cfg.Overload.Write.MaxDecodedBytes })},
	{name: "I18N_OVERLOAD__WRITE__MAX_VALUES", key: "overload.write.maxValues",
		set: countSetter("overload.write.maxValues", func(l *loader) *int { return &l.cfg.Overload.Write.MaxValues })},
	{name: "I18N_OVERLOAD__WRITE__PER_SUBJECT_PER_SECOND", key: "overload.write.perSubjectPerSecond",
		set: countSetter("overload.write.perSubjectPerSecond", func(l *loader) *int { return &l.cfg.Overload.Write.PerSubjectPerSecond })},
	{name: "I18N_OVERLOAD__WRITE__PER_SUBJECT_BURST", key: "overload.write.perSubjectBurst",
		set: countSetter("overload.write.perSubjectBurst", func(l *loader) *int { return &l.cfg.Overload.Write.PerSubjectBurst })},
	{name: "I18N_OVERLOAD__WRITE__TIMEOUT_SECONDS", key: "overload.write.timeoutSeconds",
		set: secondsSetter("overload.write.timeoutSeconds", func(l *loader) *time.Duration { return &l.cfg.Overload.Write.Timeout })},

	{name: "I18N_OVERLOAD__SNAPSHOT__MAX_FILE_BYTES", key: "overload.snapshot.maxFileBytes",
		set: int64Setter("overload.snapshot.maxFileBytes", func(l *loader) *int64 { return &l.cfg.Overload.Snapshot.MaxFileBytes })},
	{name: "I18N_OVERLOAD__SNAPSHOT__MAX_TOTAL_BYTES", key: "overload.snapshot.maxTotalBytes",
		set: int64Setter("overload.snapshot.maxTotalBytes", func(l *loader) *int64 { return &l.cfg.Overload.Snapshot.MaxTotalBytes })},
	{name: "I18N_OVERLOAD__SNAPSHOT__MAX_OPEN_FILES", key: "overload.snapshot.maxOpenFiles",
		set: countSetter("overload.snapshot.maxOpenFiles", func(l *loader) *int { return &l.cfg.Overload.Snapshot.MaxOpenFiles })},

	{name: "I18N_OVERLOAD__RETRY_AFTER_SECONDS", key: "overload.retryAfterSeconds",
		set: uint64Setter("overload.retryAfterSeconds", func(l *loader) *uint64 { return &l.cfg.Overload.RetryAfterSeconds })},
}

// envGroupOf maps every recognized name — canonical or deprecated alias — to
// its binding so each group is processed exactly once per load.
var envGroupOf = func() map[string]*envBinding {
	groups := make(map[string]*envBinding, len(envBindings)*2)
	for i := range envBindings {
		binding := &envBindings[i]
		groups[binding.name] = binding
		for _, alias := range binding.aliases {
			groups[alias] = binding
		}
	}
	return groups
}()

// applyEnvironment applies the I18N_* layer in sorted name order so the
// first reported error is deterministic. Reserved prefixes and non-I18N_
// variables are ignored (ADR-0018 section 2).
func (l *loader) applyEnvironment(env map[string]string) error {
	names := make([]string, 0, len(env))
	for name := range env {
		if !strings.HasPrefix(name, environmentPrefix) {
			continue
		}
		if strings.HasPrefix(name, reservedConformancePrefix) || strings.HasPrefix(name, reservedDatasetPrefix) {
			continue
		}
		if reservedExactNames[name] {
			continue
		}
		if name == EnvConfigFile {
			continue // consumed during configuration file selection
		}
		names = append(names, name)
	}
	sort.Strings(names)

	processed := make(map[*envBinding]bool, len(envBindings))
	for _, name := range names {
		binding, ok := envGroupOf[name]
		if !ok {
			return newError(CodeUnknownEnvironmentVariable, name,
				"not a documented production variable; accepted names are listed in docs/configuration.md")
		}
		if processed[binding] {
			continue
		}
		processed[binding] = true
		if err := l.applyEnvGroup(binding, env); err != nil {
			return err
		}
	}
	return nil
}

// applyEnvGroup resolves one canonical variable plus its deprecated aliases
// and applies the winning value. Empty strings mean unset everywhere.
func (l *loader) applyEnvGroup(binding *envBinding, env map[string]string) error {
	canonical := env[binding.name]

	setAlias, setAliasName := "", ""
	for _, alias := range binding.aliases {
		value := env[alias]
		if value == "" {
			continue
		}
		if setAlias != "" && value != setAlias {
			return newError(CodeEnvironmentAliasConflict, binding.name,
				"deprecated alias %s conflicts with %s; values are not echoed", alias, setAliasName)
		}
		if setAlias == "" {
			setAlias, setAliasName = value, alias
		}
	}

	value := canonical
	switch {
	case canonical != "" && setAlias != "":
		if canonical != setAlias {
			return newError(CodeEnvironmentAliasConflict, binding.name,
				"deprecated alias %s conflicts with the canonical value; values are not echoed", setAliasName)
		}
		l.warn(WarningDeprecatedEnvironmentAlias)
	case canonical == "" && setAlias != "":
		value = setAlias
		l.warn(WarningDeprecatedEnvironmentAlias)
	}
	if value == "" {
		return nil
	}
	if err := binding.set(l, value); err != nil {
		return err
	}
	l.markExplicit(binding.key)
	return nil
}

// deriveEnvName maps a dotted lowerCamelCase configuration key to its
// canonical environment variable name (ADR-0003): each path segment becomes
// UPPER_SNAKE_CASE and segments join with double underscores under I18N_.
func deriveEnvName(key string) string {
	var b strings.Builder
	b.WriteString(environmentPrefix)
	for i, segment := range strings.Split(key, ".") {
		if i > 0 {
			b.WriteString("__")
		}
		for j, r := range segment {
			if unicode.IsUpper(r) && j > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToUpper(r))
		}
	}
	return b.String()
}

// parseUintStrict parses an unsigned integer environment value. Only plain
// decimal digits are accepted: signs, spaces, and separators are invalid.
func parseUintStrict(key, raw string) (uint64, error) {
	if raw == "" {
		return 0, newError(CodeInvalidValue, key, "value must be an unsigned integer, got an empty string")
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0, newError(CodeInvalidValue, key, "value %q must be an unsigned integer number of seconds or count", raw)
		}
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, newError(CodeInvalidValue, key, "value %q is out of range: %v", raw, err)
	}
	return value, nil
}

func stringSetter[T ~string](target func(l *loader) *T) func(*loader, string) error {
	return func(l *loader, raw string) error {
		*target(l) = T(raw)
		return nil
	}
}

// boolSetter parses a strict boolean environment value. Only the exact
// lowercase words "true" and "false" are accepted: numeric and mixed-case
// forms are rejected so a typo can never silently enable or disable a
// security-relevant flow (ADR-0003 strict loading).
func boolSetter(key string, target func(l *loader) *bool) func(*loader, string) error {
	return func(l *loader, raw string) error {
		switch raw {
		case "true":
			*target(l) = true
		case "false":
			*target(l) = false
		default:
			return newError(CodeInvalidValue, key, "value %q must be exactly \"true\" or \"false\"", raw)
		}
		return nil
	}
}

func secondsSetter(key string, target func(l *loader) *time.Duration) func(*loader, string) error {
	return func(l *loader, raw string) error {
		seconds, err := parseUintStrict(key, raw)
		if err != nil {
			return err
		}
		duration, err := durationFromSeconds(key, seconds)
		if err != nil {
			return err
		}
		*target(l) = duration
		return nil
	}
}

func countSetter(key string, target func(l *loader) *int) func(*loader, string) error {
	return func(l *loader, raw string) error {
		value, err := parseUintStrict(key, raw)
		if err != nil {
			return err
		}
		if value > math.MaxInt32 {
			return newError(CodeInvalidValue, key, "value %d exceeds the maximum supported count %d", value, int64(math.MaxInt32))
		}
		*target(l) = int(value)
		return nil
	}
}

// int64Setter parses an unsigned integer environment value into an *int64
// (byte-size fields). Values above math.MaxInt64 are rejected.
func int64Setter(key string, target func(l *loader) *int64) func(*loader, string) error {
	return func(l *loader, raw string) error {
		value, err := parseUintStrict(key, raw)
		if err != nil {
			return err
		}
		if value > math.MaxInt64 {
			return newError(CodeInvalidValue, key, "value %d exceeds the maximum supported byte count %d", value, int64(math.MaxInt64))
		}
		*target(l) = int64(value)
		return nil
	}
}

// uint64Setter parses an unsigned integer environment value into a *uint64
// (used for the Retry-After seconds hint). P3-008 round-1 UX D4: the value
// is bounded to math.MaxInt32 because the composition root converts it to
// int (int(cfg.Overload.RetryAfterSeconds)) when wiring the handler option —
// an unbounded uint64 would wrap through that conversion.
func uint64Setter(key string, target func(l *loader) *uint64) func(*loader, string) error {
	return func(l *loader, raw string) error {
		value, err := parseUintStrict(key, raw)
		if err != nil {
			return err
		}
		if value > math.MaxInt32 {
			return newError(CodeInvalidValue, key, "value %d exceeds the maximum supported count %d", value, int64(math.MaxInt32))
		}
		*target(l) = value
		return nil
	}
}
