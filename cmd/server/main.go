package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/health"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

var version = "dev"

// Listen address, timeouts, TLS, and shutdown behavior now come from the
// validated server configuration in internal/config (P1-001) instead of the
// Phase 0 scaffold constants. The default values themselves are unchanged
// from ADR-0012 and docs/contract/defaults-v1.json.
//
// Database opening, production migrations, and readiness wiring come from
// P1-002: the server opens the configured backend through its storage
// adapter, applies the embedded production migrations on startup, and reports
// readiness from real database connectivity plus migration status.
//
// Startup (database open plus the migration chain) is bounded by
// database.startupTimeoutSeconds from the validated configuration
// (default 30s). Startup uses its own context (see run) so a serve-context
// cancellation during boot cannot interrupt a migration mid-flight; every
// migration still commits atomically and the next startup resumes from
// recorded history.

func main() {
	// Logs go to stderr so stdout carries exactly one machine-readable
	// artifact: the redacted effective-configuration JSON printed at startup
	// (serve) or the one-time recovery credential (bootstrap).
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Subcommand routing: "server bootstrap ..." runs the explicit offline
	// administrator bootstrap/recovery command (P1-005, SEC-002); any other
	// invocation serves HTTP. The bootstrap command is deliberately offline —
	// no public HTTP route exposes it.
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "bootstrap" {
		if err := runBootstrap(ctx, args[1:], os.Stdout, os.Stderr); err != nil {
			logger.Error("bootstrap failed", "error", err)
			os.Exit(1)
		}
		return
	}

	configFile := flag.String("config", "", "path to the optional YAML configuration file (overrides I18N_CONFIG_FILE and the default search path)")
	// The top-level --help must mention the bootstrap subcommand: without
	// this, "server --help" lists only the serve flags and the offline
	// bootstrap/recovery command is undiscoverable (round-1 UX minor 1).
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintf(out, "Usage: %s [options]            serve HTTP (default)\n", os.Args[0])
		fmt.Fprintf(out, "       %s bootstrap [options]  offline administrator bootstrap/recovery (P1-005);\n", os.Args[0])
		fmt.Fprintf(out, "                               run %s bootstrap --help for its flags\n\n", os.Args[0])
		fmt.Fprintf(out, "Serve options:\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	if err := run(ctx, config.LoadOptions{ConfigFile: *configFile}, os.Stdout); err != nil {
		logger.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

// loadAndPrintConfig loads and validates the server configuration and prints
// the redacted effective configuration exactly once at startup as structured
// JSON (ADR-0003). Non-secret warning codes are logged alongside it.
func loadAndPrintConfig(opts config.LoadOptions, stdout io.Writer) (config.Config, error) {
	cfg, err := config.Load(opts)
	if err != nil {
		return config.Config{}, fmt.Errorf("load configuration: %w", err)
	}
	effective, err := cfg.MarshalEffectiveJSON()
	if err != nil {
		return config.Config{}, fmt.Errorf("marshal effective configuration: %w", err)
	}
	if _, err := fmt.Fprintf(stdout, "%s\n", effective); err != nil {
		return config.Config{}, fmt.Errorf("print effective configuration: %w", err)
	}
	for _, warning := range cfg.Warnings {
		slog.Warn("configuration warning", "code", warning)
	}
	return cfg, nil
}

// openDatabase opens the configured database through the selected storage
// adapter. Adapter selection happens here at the composition root; the
// neutral storage packages never choose a driver (ADR-0002). The returned
// handle is owned by the caller.
func openDatabase(ctx context.Context, cfg config.Config) (*contract.Handle, error) {
	pool := contract.Config{
		MaxOpenConns:    cfg.Database.MaxOpenConns,
		MaxIdleConns:    cfg.Database.MaxIdleConns,
		ConnMaxLifetime: cfg.Database.ConnMaxLifetime,
		ConnMaxIdleTime: cfg.Database.ConnMaxIdleTime,
	}
	switch cfg.Database.Driver {
	case config.DriverSQLite:
		// SQLite creates the database file but not its parent directory, so
		// the zero-configuration default ./data/i18n.db must create it to
		// work on a clean node (ARC-002).
		if dir := filepath.Dir(cfg.Database.Path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return nil, fmt.Errorf("create SQLite parent directory: %w", err)
			}
		}
		pool.Backend = contract.BackendSQLite
		pool.DSN = cfg.Database.Path
		handle, err := sqlite.Open(ctx, pool)
		if err != nil {
			return nil, fmt.Errorf("open SQLite database: %w", err)
		}
		return handle, nil
	case config.DriverPostgres:
		pool.Backend = contract.BackendPostgreSQL
		pool.DSN = cfg.Database.DSN
		handle, err := postgres.Open(ctx, pool)
		if err != nil {
			// Adapter errors can echo connection targets and credentials in
			// several formats (full DSN, host=... user=... database=...);
			// redact the DSN and each of its components before the error
			// reaches logs (OPS-003 redaction rule).
			return nil, fmt.Errorf("open PostgreSQL database: %s", newSecretRedactor(cfg.Database.DSN)(err.Error()))
		}
		return handle, nil
	default:
		return nil, fmt.Errorf("unsupported database driver %q", cfg.Database.Driver)
	}
}

// newSecretRedactor returns a function that removes the DSN and each of its
// sensitive components — password, user, host, port, database — from text.
// pgx formats errors in several shapes (the verbatim DSN on parse failures,
// host=... user=... database=... on connect failures), so redacting only the
// full DSN would leave components exposed. Both URL-form and keyword-form
// DSNs are understood. Components shorter than 3 characters are skipped so
// redaction cannot corrupt unrelated words; the full DSN is always redacted.
func newSecretRedactor(dsn string) func(string) string {
	secrets := map[string]struct{}{}
	if dsn != "" {
		secrets[dsn] = struct{}{}
	}
	if parsed, err := url.Parse(dsn); err == nil {
		if parsed.User != nil {
			if name := parsed.User.Username(); name != "" {
				secrets[name] = struct{}{}
			}
			if password, ok := parsed.User.Password(); ok && password != "" {
				secrets[password] = struct{}{}
			}
		}
		for _, component := range []string{parsed.Hostname(), parsed.Port(), strings.TrimPrefix(parsed.Path, "/")} {
			if component != "" {
				secrets[component] = struct{}{}
			}
		}
	}
	// Keyword form: host=... port=... user=... password=... dbname=...
	for _, field := range strings.Fields(dsn) {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(key) {
		case "host", "port", "user", "password", "dbname", "database":
			if component := strings.Trim(value, "'"); component != "" {
				secrets[component] = struct{}{}
			}
		}
	}
	// Redact longest first so overlapping components cannot partially
	// survive each other's replacement.
	ordered := make([]string, 0, len(secrets))
	for secret := range secrets {
		ordered = append(ordered, secret)
	}
	sort.Slice(ordered, func(i, j int) bool { return len(ordered[i]) > len(ordered[j]) })
	return func(text string) string {
		for _, secret := range ordered {
			if len(secret) < 3 {
				continue
			}
			text = strings.ReplaceAll(text, secret, "[REDACTED]")
		}
		return text
	}
}

// newHTTPServer keeps its original three-argument shape for the pinned tests;
// the production composition root uses newHTTPServerWithAPI to additionally
// mount the combined /v1 API surface (P2-014).
func newHTTPServer(cfg config.Config, checker health.Checker, identityHandler http.Handler) (*http.Server, error) {
	return newHTTPServerWithAPI(cfg, checker, identityHandler, nil)
}

func newHTTPServerWithAPI(cfg config.Config, checker health.Checker, identityHandler, apiHandler http.Handler) (*http.Server, error) {
	return newHTTPServerWithAPIAndMetrics(cfg, checker, identityHandler, apiHandler, nil)
}

// newHTTPServerWithAPIAndMetrics is newHTTPServerWithAPI plus the protected
// Prometheus metrics endpoint (P8-006, OPS-003).
func newHTTPServerWithAPIAndMetrics(cfg config.Config, checker health.Checker, identityHandler, apiHandler, metricsHandler http.Handler) (*http.Server, error) {
	handler, err := newHandlerWithAPIAndMetrics(checker, identityHandler, apiHandler, metricsHandler)
	if err != nil {
		return nil, fmt.Errorf("construct HTTP server: %w", err)
	}
	server := &http.Server{
		Addr:              cfg.HTTP.Addr,
		Handler:           handler,
		ReadHeaderTimeout: cfg.HTTP.ReadHeaderTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
	}
	// ReadBodyTimeout and the handler-level timeouts from defaults-v1.json are
	// per-route concerns wired by later tasks; one global ReadTimeout would
	// conflict with long-running export and WebSocket routes.
	if cfg.HTTP.Mode == config.ModeHTTPS {
		// SEC-003: HTTPS deployments must use TLS 1.2 or later. Configuration
		// validation rejects lower minimums before the listener opens.
		server.TLSConfig = &tls.Config{MinVersion: cfg.HTTP.TLS.MinVersionTLS()}
	}
	return server, nil
}

func run(ctx context.Context, opts config.LoadOptions, stdout io.Writer) error {
	cfg, err := loadAndPrintConfig(opts, stdout)
	if err != nil {
		return err
	}
	if err := checkDatabaseDrivers(); err != nil {
		return err
	}

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), cfg.Database.StartupTimeout)
	defer cancelStartup()

	handle, err := openDatabase(startupCtx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		if err := handle.Close(); err != nil {
			slog.Error("close database", "error", err)
		}
	}()

	// Production migrations run on every startup before the listener opens
	// (P1-002, OPS-002). The migrator's preflight hook proves the connected
	// server matches the configured backend family before any DDL runs, each
	// migration commits atomically with its history row, and re-running an
	// already-migrated database is a no-op.
	before, beforeErr := migrations.CheckStatus(startupCtx, handle.DB, handle.Backend)
	if err := migrations.Migrate(startupCtx, handle.DB, handle.Backend); err != nil {
		return fmt.Errorf("run production migrations: %w", err)
	}
	after, err := migrations.CheckStatus(startupCtx, handle.DB, handle.Backend)
	if err != nil {
		return fmt.Errorf("verify production migrations: %w", err)
	}

	// Readiness pins the status verified at startup: in the single-node v1
	// topology (ARC-001) migrations run exclusively at startup, so the schema
	// cannot change underneath the process and probes collapse to a
	// connectivity ping (the unpinned per-check verification remains the
	// default for checkers constructed elsewhere).
	checker := health.NewDatabaseChecker(handle, handle.Backend)
	checker.PinStatus(after)

	// The P1-003 identity routes (local login, session-bound CSRF) mount
	// over the migrated database. The SEC-003 mode policy inside the
	// handler disables interactive authentication on non-loopback plain
	// HTTP, so the routes are mounted in every mode and reject there.
	// run() needs the full identity stack (not only its HTTP handler) so the
	// P2-014 API stack can reuse its durable audit Appender, shared API-008
	// idempotency service, identity service, and secret store.
	idStack, err := newIdentityStack(ctx, cfg, handle)
	if err != nil {
		return err
	}

	// P2-014: the application-service stack — the translations, applications,
	// and structure services with their durable audit bridges, mounted on one
	// /v1 mux behind the reqscope Authenticator (with CSRF for
	// cookie-authenticated mutations). This is the production composition-root
	// wiring that ADR-0036 section 10, ADR-0037 section 4, and ADR-0038 assign
	// to P2-014.
	apiStack, err := newAPIStack(ctx, cfg, handle, idStack)
	if err != nil {
		return err
	}
	// Drain and stop the async translation audit bridge on every return path
	// (ADR-0037: composition roots must CloseCtx on graceful shutdown).
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), cfg.HTTP.GracefulShutdownTimeout)
		defer cancel()
		apiStack.close(closeCtx)
	}()

	// The startup log must never claim "already current" when the database
	// records migrations this binary does not know: that is a downgrade, and
	// readiness will keep reporting schema_newer_than_binary.
	switch {
	case beforeErr == nil && len(before.UnknownVersions) > 0:
		slog.Warn("database schema is newer than this binary; readiness will report schema_newer_than_binary",
			"backend", handle.Backend,
			"unknown_versions", before.UnknownVersions,
			"applied", after.AppliedCount,
			"latest_version", after.LatestVersion)
	case beforeErr == nil && before.PendingCount == 0:
		slog.Info("production migrations already current",
			"backend", handle.Backend, "applied", after.AppliedCount,
			"latest_version", after.LatestVersion, "pending_before", 0)
	case beforeErr == nil:
		slog.Info("production migrations applied",
			"backend", handle.Backend, "applied", after.AppliedCount,
			"latest_version", after.LatestVersion, "pending_before", before.PendingCount)
	default:
		slog.Info("production migrations applied",
			"backend", handle.Backend, "applied", after.AppliedCount,
			"latest_version", after.LatestVersion)
	}

	server, err := newHTTPServerWithAPIAndMetrics(cfg, checker, idStack.handler, apiStack.handler, apiStack.metricsHandler)
	if err != nil {
		return err
	}

	serveErrors := make(chan error, 1)
	go func() {
		slog.Info("starting HTTP listener", "address", cfg.HTTP.Addr, "mode", cfg.HTTP.Mode, "version", version)
		if cfg.HTTP.Mode == config.ModeHTTPS {
			serveErrors <- server.ListenAndServeTLS(cfg.HTTP.TLS.CertFile, cfg.HTTP.TLS.KeyFile)
			return
		}
		serveErrors <- server.ListenAndServe()
	}()

	select {
	case err := <-serveErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownContext, cancel := context.WithTimeout(context.Background(), cfg.HTTP.GracefulShutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownContext); err != nil {
			return err
		}
		if err := <-serveErrors; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
