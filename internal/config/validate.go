package config

import (
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Validate rejects an unsafe or contradictory resolved configuration before
// any listener opens or migration runs (ADR-0003). It expects a fully
// resolved configuration as produced by Load; hand-built configurations must
// apply the documented defaults themselves. The first failure is returned in
// a deterministic field order with a stable code.
func (c Config) Validate() error {
	if err := c.validateHTTP(); err != nil {
		return err
	}
	if err := c.validateDatabase(); err != nil {
		return err
	}
	if err := c.validateAuth(); err != nil {
		return err
	}
	if err := c.validateOIDC(); err != nil {
		return err
	}
	if err := c.validateRetention(); err != nil {
		return err
	}
	if err := c.validateProvider(); err != nil {
		return err
	}
	return c.validateOverload()
}

// checkDriverEnum validates the database driver allowed set. It is shared by
// Load's early checks and Validate so both paths report the same code for the
// same invalid value (F5: one code per error category).
func checkDriverEnum(driver DatabaseDriver) error {
	switch driver {
	case DriverSQLite, DriverPostgres:
		return nil
	default:
		return newError(CodeInvalidValue, "database.driver",
			"must be exactly %q or %q (ADR-0003); got %q", DriverSQLite, DriverPostgres, driver)
	}
}

// checkModeEnum validates the deployment mode allowed set; see checkDriverEnum
// for why it is shared.
func checkModeEnum(mode DeploymentMode) error {
	switch mode {
	case ModeHTTPS, ModeLoopbackHTTP, ModeNonLoopbackHTTP:
		return nil
	default:
		return newError(CodeInvalidValue, "http.mode",
			"must be one of %q, %q, %q; got %q", ModeHTTPS, ModeLoopbackHTTP, ModeNonLoopbackHTTP, mode)
	}
}

// checkAddrFormat validates the host:port shape of a listen address. It is
// shared by Load's early checks and Validate so a malformed address always
// reports invalid_value on every path, before mode derivation can mask it
// with a cross-field error.
func checkAddrFormat(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return newError(CodeInvalidValue, "http.addr",
			"listen address %q must be in host:port form: %v", addr, err)
	}
	if !isAllDigits(port) {
		return newError(CodeInvalidValue, "http.addr",
			"listen address %q must have a numeric port", addr)
	}
	portNumber, err := strconv.ParseUint(port, 10, 32)
	if err != nil || portNumber > 65535 {
		return newError(CodeInvalidValue, "http.addr",
			"listen address %q port must be between 0 and 65535", addr)
	}
	return nil
}

func (c Config) validateHTTP() error {
	if err := checkAddrFormat(c.HTTP.Addr); err != nil {
		return err
	}

	switch c.HTTP.Mode {
	case ModeHTTPS:
		if c.HTTP.TLS.CertFile == "" || c.HTTP.TLS.KeyFile == "" {
			return newError(CodeInvalidConfiguration, "http.tls",
				"https mode requires both http.tls.certFile and http.tls.keyFile")
		}
		// SEC-003: HTTPS deployments must use TLS 1.2 or later.
		switch c.HTTP.TLS.MinVersion {
		case "1.2", "1.3":
		default:
			return newError(CodeInvalidValue, "http.tls.minVersion",
				"HTTPS deployments must use TLS 1.2 or later (SEC-003); got %q", c.HTTP.TLS.MinVersion)
		}
	case ModeLoopbackHTTP:
		if c.HTTP.TLS.CertFile != "" || c.HTTP.TLS.KeyFile != "" || c.HTTP.TLS.MinVersion != "" {
			return newError(CodeInvalidConfiguration, "http.tls",
				"TLS settings are only applicable in https mode")
		}
		if !isLoopbackAddr(c.HTTP.Addr) {
			return newError(CodeInvalidConfiguration, "http.addr",
				"loopback-http mode requires a loopback listen address; got %q", c.HTTP.Addr)
		}
	case ModeNonLoopbackHTTP:
		if c.HTTP.TLS.CertFile != "" || c.HTTP.TLS.KeyFile != "" || c.HTTP.TLS.MinVersion != "" {
			return newError(CodeInvalidConfiguration, "http.tls",
				"TLS settings are only applicable in https mode")
		}
	default:
		return checkModeEnum(c.HTTP.Mode)
	}

	for _, timeout := range []struct {
		key   string
		value time.Duration
	}{
		{"http.readHeaderTimeoutSeconds", c.HTTP.ReadHeaderTimeout},
		{"http.readBodyTimeoutSeconds", c.HTTP.ReadBodyTimeout},
		{"http.idleTimeoutSeconds", c.HTTP.IdleTimeout},
		{"http.gracefulShutdownTimeoutSeconds", c.HTTP.GracefulShutdownTimeout},
	} {
		if timeout.value <= 0 {
			return newError(CodeInvalidConfiguration, timeout.key, "must be a positive duration")
		}
	}
	return nil
}

func (c Config) validateDatabase() error {
	switch c.Database.Driver {
	case DriverSQLite:
		if c.Database.Path == "" {
			return newError(CodeInvalidConfiguration, "database.path", "SQLite requires a database path")
		}
		if c.Database.DSN != "" || c.Database.DSNFile != "" {
			return newError(CodeInvalidConfiguration, "database.dsn",
				"SQLite does not accept a DSN or DSN file; set database.driver to %q to use PostgreSQL", DriverPostgres)
		}
	case DriverPostgres:
		if c.Database.DSN == "" {
			return newError(CodeInvalidConfiguration, "database.dsn",
				"PostgreSQL requires a DSN or a DSN secret file (ADR-0003)")
		}
		if c.Database.Path != "" {
			return newError(CodeInvalidConfiguration, "database.path",
				"PostgreSQL does not accept database.path; it is SQLite-only")
		}
	default:
		return checkDriverEnum(c.Database.Driver)
	}
	if c.Database.MaxOpenConns < 0 || c.Database.MaxIdleConns < 0 {
		return newError(CodeInvalidConfiguration, "database", "connection pool sizes must not be negative")
	}
	// A zero MaxOpenConns defers to the storage adapter default, so the
	// ordering rule only applies when the operator set an explicit bound.
	if c.Database.MaxOpenConns > 0 && c.Database.MaxIdleConns > c.Database.MaxOpenConns {
		return newError(CodeInvalidConfiguration, "database.maxIdleConns",
			"must not exceed database.maxOpenConns (%d)", c.Database.MaxOpenConns)
	}
	if c.Database.ConnMaxLifetime < 0 || c.Database.ConnMaxIdleTime < 0 {
		return newError(CodeInvalidConfiguration, "database", "connection pool durations must not be negative")
	}
	if c.Database.StartupTimeout <= 0 {
		return newError(CodeInvalidConfiguration, "database.startupTimeoutSeconds", "must be a positive duration")
	}
	return nil
}

func (c Config) validateAuth() error {
	session := c.Auth.Session
	for _, timeout := range []struct {
		key   string
		value time.Duration
	}{
		{"auth.session.idleTimeoutSeconds", session.IdleTimeout},
		{"auth.session.absoluteTimeoutSeconds", session.AbsoluteTimeout},
		{"auth.session.rotationIntervalSeconds", session.RotationInterval},
	} {
		if timeout.value <= 0 {
			return newError(CodeInvalidConfiguration, timeout.key, "must be a positive duration")
		}
	}
	// The identity layer persists the sliding session refresh at most once
	// per its fixed idle-refresh interval (identity.DefaultIdleRefreshInterval,
	// 60s) and requires that interval not to exceed the idle timeout, so
	// idle timeouts below 60s are rejected here at config validation instead
	// of failing later at identity service construction (round-2 F5). This
	// rule is checked before the cross-field rules so it fires regardless of
	// the other session values.
	if session.IdleTimeout < 60*time.Second {
		return newError(CodeInvalidConfiguration, "auth.session.idleTimeoutSeconds",
			"must be at least 60 seconds (the identity idle-refresh interval)")
	}
	if session.RotationInterval > session.IdleTimeout {
		return newError(CodeInvalidConfiguration, "auth.session.rotationIntervalSeconds",
			"must not exceed auth.session.idleTimeoutSeconds")
	}
	if session.IdleTimeout > session.AbsoluteTimeout {
		return newError(CodeInvalidConfiguration, "auth.session.idleTimeoutSeconds",
			"must not exceed auth.session.absoluteTimeoutSeconds")
	}
	for _, limit := range []struct {
		key   string
		value int
	}{
		{"auth.loginRateLimit.perIpPerMinute", c.Auth.LoginRateLimit.PerIPPerMinute},
		{"auth.loginRateLimit.perIpBurst", c.Auth.LoginRateLimit.PerIPBurst},
		{"auth.loginRateLimit.perAccountPerMinute", c.Auth.LoginRateLimit.PerAccountPerMinute},
		{"auth.loginRateLimit.perAccountBurst", c.Auth.LoginRateLimit.PerAccountBurst},
	} {
		if limit.value <= 0 {
			return newError(CodeInvalidConfiguration, limit.key, "must be positive")
		}
	}
	return nil
}

// validateOIDC enforces the P1-004 OIDC configuration contract. OIDC is
// disabled by default; a disabled configuration must not carry provider
// settings (they would be dead configuration that misleads operators), and an
// enabled configuration must be complete and transport-safe:
//
//   - the deployment mode must permit interactive authentication (SEC-003:
//     non-loopback plain HTTP disables OIDC login);
//   - providerUrl and redirectUri must be absolute https URLs; plain http is
//     accepted only for a loopback host in the explicit loopback-http
//     development mode (the fake-provider development case);
//   - providerUrl and redirectUri carry no fragment or userinfo;
//   - clientId and the resolved clientSecret must be present (confidential
//     client, ADR-0018 section 5.1);
//   - the start rate-limit bucket must be positive (validated even when OIDC
//     is disabled, matching the always-validated login buckets).
func (c Config) validateOIDC() error {
	oidc := c.Auth.OIDC
	for _, limit := range []struct {
		key   string
		value int
	}{
		{"auth.oidc.startRateLimit.perIpPerMinute", oidc.StartRateLimit.PerIPPerMinute},
		{"auth.oidc.startRateLimit.perIpBurst", oidc.StartRateLimit.PerIPBurst},
	} {
		if limit.value <= 0 {
			return newError(CodeInvalidConfiguration, limit.key, "must be positive")
		}
	}
	if !oidc.Enabled {
		switch {
		case oidc.ProviderURL != "":
			return newError(CodeInvalidConfiguration, "auth.oidc.providerUrl",
				"requires auth.oidc.enabled; set auth.oidc.enabled to true or remove the OIDC settings")
		case oidc.ClientID != "":
			return newError(CodeInvalidConfiguration, "auth.oidc.clientId",
				"requires auth.oidc.enabled; set auth.oidc.enabled to true or remove the OIDC settings")
		case oidc.ClientSecret != "" || oidc.ClientSecretFile != "":
			return newError(CodeInvalidConfiguration, "auth.oidc.clientSecret",
				"requires auth.oidc.enabled; set auth.oidc.enabled to true or remove the OIDC settings")
		case oidc.RedirectURI != "":
			return newError(CodeInvalidConfiguration, "auth.oidc.redirectUri",
				"requires auth.oidc.enabled; set auth.oidc.enabled to true or remove the OIDC settings")
		}
		return nil
	}
	if c.HTTP.Mode == ModeNonLoopbackHTTP {
		return newError(CodeInvalidConfiguration, "auth.oidc.enabled",
			"OIDC login requires a deployment mode with interactive authentication enabled; non-loopback plain HTTP disables it (SEC-003)")
	}
	allowLoopbackHTTP := c.HTTP.Mode == ModeLoopbackHTTP
	if strings.TrimSpace(oidc.ProviderURL) == "" {
		return newError(CodeInvalidConfiguration, "auth.oidc.providerUrl",
			"auth.oidc.enabled requires auth.oidc.providerUrl")
	}
	if err := checkOIDCURL("auth.oidc.providerUrl", oidc.ProviderURL, allowLoopbackHTTP); err != nil {
		return err
	}
	if strings.TrimSpace(oidc.ClientID) == "" {
		return newError(CodeInvalidConfiguration, "auth.oidc.clientId",
			"auth.oidc.enabled requires auth.oidc.clientId")
	}
	if oidc.ClientSecret == "" {
		return newError(CodeInvalidConfiguration, "auth.oidc.clientSecret",
			"auth.oidc.enabled requires auth.oidc.clientSecret or an auth.oidc.clientSecretFile secret file (confidential client, ADR-0018 section 5.1)")
	}
	if strings.TrimSpace(oidc.RedirectURI) == "" {
		return newError(CodeInvalidConfiguration, "auth.oidc.redirectUri",
			"auth.oidc.enabled requires auth.oidc.redirectUri")
	}
	return checkOIDCURL("auth.oidc.redirectUri", oidc.RedirectURI, allowLoopbackHTTP)
}

// checkOIDCURL validates one OIDC endpoint URL. https is always accepted;
// plain http is accepted only when allowLoopbackHTTP is set (the explicit
// loopback-http development mode) and the host is loopback. Fragments and
// userinfo are always refused: the provider URL is embedded in browser
// redirects and the redirect URI is browser-facing, so neither may carry
// fragment or userinfo components (P1-004 review, UX minor 3).
func checkOIDCURL(key, raw string, allowLoopbackHTTP bool) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return newError(CodeInvalidValue, key, "must be an absolute URL; got %q", raw)
	}
	if parsed.Fragment != "" || parsed.User != nil {
		return newError(CodeInvalidValue, key, "must not carry a fragment or userinfo; got %q", raw)
	}
	switch parsed.Scheme {
	case "https":
		return nil
	case "http":
		if allowLoopbackHTTP && isLoopbackHost(parsed.Hostname()) {
			return nil
		}
		return newError(CodeInvalidConfiguration, key,
			"plain http is accepted only for a loopback host in loopback-http mode (SEC-003); use https")
	default:
		return newError(CodeInvalidValue, key,
			"scheme must be https (or http for a loopback host in loopback-http mode); got %q", parsed.Scheme)
	}
}

func (c Config) validateRetention() error {
	// ADR-0019: documented minimums remain, every maximum is withdrawn, and
	// idempotencySeconds >= jobResultSeconds is mandatory with equality valid.
	for _, retention := range []struct {
		key     string
		value   time.Duration
		minimum time.Duration
	}{
		{"retention.idempotencySeconds", c.Retention.Idempotency, MinIdempotencyRetention},
		{"retention.jobResultSeconds", c.Retention.JobResult, MinJobResultRetention},
		{"retention.realtimeReplaySeconds", c.Retention.RealtimeReplay, MinRealtimeReplayRetention},
		{"retention.auditSeconds", c.Retention.Audit, MinAuditRetention},
	} {
		if retention.value < retention.minimum {
			return newError(CodeInvalidConfiguration, retention.key,
				"must be at least %d seconds (ADR-0019 minimum); no maximum applies", secondsOf(retention.minimum))
		}
	}
	if c.Retention.Idempotency < c.Retention.JobResult {
		return newError(CodeInvalidConfiguration, "retention.idempotencySeconds",
			"must be greater than or equal to retention.jobResultSeconds (%d seconds); equality is valid",
			secondsOf(c.Retention.JobResult))
	}
	return nil
}

func (c Config) validateProvider() error {
	for _, slug := range sortedKeys(c.Provider.Google.Applications) {
		if slug == "" {
			// Same code as the YAML loading path (applyYAML) so Load and
			// direct Validate agree: an empty key is a malformed value.
			return newError(CodeInvalidValue, "provider.google.applications",
				"application override keys must not be empty")
		}
	}
	return nil
}

// validateOverload enforces the P3-008 bulk overload control contract
// (SEC-004, PERF-002). Every concurrency, rate, and size limit must be
// positive (a zero or negative value would either panic the enforcement
// primitive or silently disable a protection SEC-004 requires), and every
// timeout must be positive. The defaults permit PERF-002's sustained mixed
// load; operators may lower limits to shed load more aggressively but may
// not disable the controls entirely.
func (c Config) validateOverload() error {
	for _, limit := range []struct {
		key   string
		value int
	}{
		{"overload.export.maxConcurrent", c.Overload.Export.MaxConcurrent},
		{"overload.export.perSubjectPerSecond", c.Overload.Export.PerSubjectPerSecond},
		{"overload.export.perSubjectBurst", c.Overload.Export.PerSubjectBurst},
		{"overload.write.maxValues", c.Overload.Write.MaxValues},
		{"overload.write.perSubjectPerSecond", c.Overload.Write.PerSubjectPerSecond},
		{"overload.write.perSubjectBurst", c.Overload.Write.PerSubjectBurst},
		{"overload.snapshot.maxOpenFiles", c.Overload.Snapshot.MaxOpenFiles},
	} {
		if limit.value <= 0 {
			return newError(CodeInvalidConfiguration, limit.key, "must be positive")
		}
	}
	for _, limit := range []struct {
		key   string
		value int64
	}{
		{"overload.write.maxBodyBytes", c.Overload.Write.MaxBodyBytes},
		{"overload.write.maxDecodedBytes", c.Overload.Write.MaxDecodedBytes},
		{"overload.snapshot.maxFileBytes", c.Overload.Snapshot.MaxFileBytes},
		{"overload.snapshot.maxTotalBytes", c.Overload.Snapshot.MaxTotalBytes},
	} {
		if limit.value <= 0 {
			return newError(CodeInvalidConfiguration, limit.key, "must be positive")
		}
	}
	for _, timeout := range []struct {
		key   string
		value time.Duration
	}{
		{"overload.export.timeoutSeconds", c.Overload.Export.Timeout},
		{"overload.write.timeoutSeconds", c.Overload.Write.Timeout},
	} {
		if timeout.value <= 0 {
			return newError(CodeInvalidConfiguration, timeout.key, "must be a positive duration")
		}
	}
	// P3-008 round-1 UX D4: retryAfterSeconds must be positive. A zero value
	// would load cleanly but the handler's zero-value fallback would silently
	// substitute the default — a contradiction between the printed config
	// (showing 0) and the enforced behavior (using 30).
	if c.Overload.RetryAfterSeconds == 0 {
		return newError(CodeInvalidConfiguration, "overload.retryAfterSeconds", "must be positive")
	}
	// The write decoded-byte limit must not exceed the wire body limit: a
	// decoded batch larger than the wire bound can never arrive, so a
	// configuration that inverts the ordering is contradictory (ADR-0003).
	if c.Overload.Write.MaxDecodedBytes > c.Overload.Write.MaxBodyBytes {
		return newError(CodeInvalidConfiguration, "overload.write.maxDecodedBytes",
			"must not exceed overload.write.maxBodyBytes (%d); a decoded batch larger than the wire bound can never arrive",
			c.Overload.Write.MaxBodyBytes)
	}
	// The snapshot aggregate bound must be at least the per-file bound: a
	// single file larger than the aggregate can never be written, so the
	// ordering is contradictory.
	if c.Overload.Snapshot.MaxFileBytes > c.Overload.Snapshot.MaxTotalBytes {
		return newError(CodeInvalidConfiguration, "overload.snapshot.maxFileBytes",
			"must not exceed overload.snapshot.maxTotalBytes (%d); a single file larger than the aggregate can never be written",
			c.Overload.Snapshot.MaxTotalBytes)
	}
	return nil
}

func isAllDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// secondsOf converts a whole-seconds Duration to its unsigned seconds value
// for messages and printed output. All configuration durations are constructed
// from integer seconds, so the division is exact.
func secondsOf(d time.Duration) uint64 {
	return uint64(d / time.Second)
}
