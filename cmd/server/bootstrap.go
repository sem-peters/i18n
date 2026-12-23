package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"

	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/migrations"
)

// The offline bootstrap and recovery command (P1-005, SEC-002, OPS-004).
//
// Bootstrap remains an explicit offline command for an operator with
// deployment and database access (ADR-0018 section 6). There is no default
// password and no public first-user signup: this command is the only way the
// initial instance administrator comes into existence, and it is not exposed
// through any HTTP route. The command:
//
//   - creates a local email/password administrator or an OIDC administrator
//     (mapping the external (issuer, subject) tuple to the new user),
//   - persists the instance-administrator marker as identity data only
//     (enforcement is deferred to P2-001; no public administration route
//     exists),
//   - issues a one-time recovery credential ("bs1_" plus 43 base64url
//     characters, 15-minute validity, single-use, only its keyed hash
//     stored), shown exactly once on stdout,
//   - rotates recovery state and revokes relevant sessions on recovery, and
//   - writes the identity.bootstrap.* audit events atomically with the
//     identity mutation through the durable AuditAppender, so the minimal
//     append commits before success is returned (ADR-0019 section 3).
//
// Secrets arrive through protected files (mode 0600, not symlinks), never
// through command-line arguments, matching the CLT-004 secret-handling rule.

// bootstrapOptions carries the parsed bootstrap command flags.
type bootstrapOptions struct {
	configFile          string
	email               string
	displayName         string
	passwordFile        string
	oidcIssuer          string
	oidcSubject         string
	recover             bool
	consumeRecoveryFile string
}

// runBootstrap executes the offline bootstrap/recovery command. It shares the
// serve path's configuration loading, database opening, production migrations,
// and identity stack construction, so the command operates on exactly the same
// durable keys and audit chain as the running server.
func runBootstrap(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return runBootstrapWithOptions(ctx, args, stdout, stderr, nil)
}

// runBootstrapWithOptions is runBootstrap with an injectable base configuration
// loader (tests supply a hermetic environment through baseLoadOptions; the
// production entry point passes nil). An explicit --config flag overrides the
// base options' config file exactly as it overrides the environment in
// production.
func runBootstrapWithOptions(ctx context.Context, args []string, stdout, stderr io.Writer, baseLoadOptions *config.LoadOptions) error {
	flags := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var opts bootstrapOptions
	flags.StringVar(&opts.configFile, "config", "", "path to the optional YAML configuration file (overrides I18N_CONFIG_FILE and the default search path)")
	flags.StringVar(&opts.email, "email", "", "email address of the instance administrator to bootstrap or recover")
	flags.StringVar(&opts.displayName, "display-name", "", "display name of the instance administrator to bootstrap")
	flags.StringVar(&opts.passwordFile, "password-file", "", "path to a mode-0600 file holding the local administrator password (local bootstrap; never pass the password as an argument)")
	flags.StringVar(&opts.oidcIssuer, "oidc-issuer", "", "OIDC issuer for an OIDC administrator bootstrap")
	flags.StringVar(&opts.oidcSubject, "oidc-subject", "", "OIDC subject for an OIDC administrator bootstrap")
	flags.BoolVar(&opts.recover, "recover", false, "issue a fresh one-time recovery credential for the existing administrator with --email (rotates the previous credential)")
	flags.StringVar(&opts.consumeRecoveryFile, "consume-recovery-file", "", "path to a mode-0600 file holding a one-time recovery credential to consume (revokes the administrator's sessions and rotates recovery state)")
	if err := flags.Parse(args); err != nil {
		// Asking for help is not a failure: flag.ErrHelp means the usage
		// text was already printed to stderr, so the command exits 0
		// instead of logging an ERROR and exiting 1 (round-1 UX M2).
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return fmt.Errorf("parse bootstrap flags: %w", err)
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("bootstrap accepts no positional arguments; got %v", flags.Args())
	}
	if err := opts.validate(); err != nil {
		return err
	}

	// Load configuration without printing the effective config to stdout:
	// stdout carries exactly one machine-readable artifact, the bootstrap
	// result (including the one-time recovery credential).
	loadOptions := config.LoadOptions{ConfigFile: opts.configFile}
	if baseLoadOptions != nil {
		loadOptions = *baseLoadOptions
		if opts.configFile != "" {
			loadOptions.ConfigFile = opts.configFile
		}
	}
	cfg, err := config.Load(loadOptions)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	for _, warning := range cfg.Warnings {
		slog.Warn("configuration warning", "code", warning)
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

	// The bootstrap command applies the production migrations so it works on
	// a fresh database exactly like server startup does (OPS-002).
	if err := migrations.Migrate(startupCtx, handle.DB, handle.Backend); err != nil {
		return fmt.Errorf("run production migrations: %w", err)
	}

	stack, err := newIdentityStack(ctx, cfg, handle)
	if err != nil {
		return err
	}

	switch {
	case opts.consumeRecoveryFile != "":
		return consumeRecovery(ctx, stack, opts, stdout)
	case opts.recover:
		return recoverAdmin(ctx, stack, opts, stdout)
	default:
		return bootstrapAdmin(ctx, stack, opts, stdout)
	}
}

// validate checks the flag combinations before any database work.
func (o *bootstrapOptions) validate() error {
	// The three operations are mutually exclusive: consume a recovery
	// credential, issue a replacement recovery credential for an existing
	// administrator, or create the initial administrator.
	isConsume := o.consumeRecoveryFile != ""
	isRecover := o.recover
	isCreate := !isConsume && !isRecover &&
		(o.email != "" || o.displayName != "" || o.passwordFile != "" || o.oidcIssuer != "" || o.oidcSubject != "")
	if isConsume && (isRecover || o.email != "" || o.displayName != "" || o.passwordFile != "" || o.oidcIssuer != "" || o.oidcSubject != "") {
		return fmt.Errorf("bootstrap operations are mutually exclusive: --consume-recovery-file cannot be combined with administrator or --recover flags")
	}
	if isRecover && (o.displayName != "" || o.passwordFile != "" || o.oidcIssuer != "" || o.oidcSubject != "") {
		return fmt.Errorf("bootstrap operations are mutually exclusive: --recover takes only --email")
	}
	switch {
	case isConsume:
		return nil
	case isRecover:
		if o.email == "" {
			return fmt.Errorf("--recover requires --email")
		}
		return nil
	case isCreate:
		if o.email == "" {
			return fmt.Errorf("bootstrap requires --email")
		}
		if o.displayName == "" {
			return fmt.Errorf("bootstrap requires --display-name")
		}
		local := o.passwordFile != ""
		oidc := o.oidcIssuer != "" || o.oidcSubject != ""
		if local == oidc {
			return fmt.Errorf("bootstrap requires exactly one of --password-file (local administrator) or --oidc-issuer with --oidc-subject (OIDC administrator)")
		}
		if oidc && (o.oidcIssuer == "" || o.oidcSubject == "") {
			return fmt.Errorf("OIDC bootstrap requires both --oidc-issuer and --oidc-subject")
		}
		return nil
	default:
		return fmt.Errorf("bootstrap requires one operation: administrator flags (--email with --password-file or --oidc-issuer/--oidc-subject), --recover with --email, or --consume-recovery-file")
	}
}

// bootstrapAdmin creates the initial instance administrator (local or OIDC)
// and prints the one-time recovery credential exactly once.
func bootstrapAdmin(ctx context.Context, stack *identityStack, opts bootstrapOptions, stdout io.Writer) error {
	var (
		result identity.BootstrapResult
		err    error
	)
	if opts.passwordFile != "" {
		password, err := readSecretValueFile(opts.passwordFile, "bootstrap password")
		if err != nil {
			return err
		}
		result, err = stack.bootstrap.BootstrapLocalAdmin(ctx, opts.email, opts.displayName, password)
		if err != nil {
			return fmt.Errorf("bootstrap local administrator: %w", err)
		}
	} else {
		result, err = stack.bootstrap.BootstrapOIDCAdmin(ctx, opts.email, opts.displayName, opts.oidcIssuer, opts.oidcSubject)
		if err != nil {
			return fmt.Errorf("bootstrap OIDC administrator: %w", err)
		}
	}
	slog.Info("instance administrator bootstrapped",
		"userId", result.User.ID, "email", result.User.Email,
		"isInstanceAdministrator", result.User.IsInstanceAdministrator)
	// The recovery credential is the one secret-producing output: it is
	// displayed exactly once and only its keyed hash is persisted.
	if _, err := fmt.Fprintf(stdout, "%s\n", result.RecoveryCredential); err != nil {
		return fmt.Errorf("print recovery credential: %w", err)
	}
	slog.Info("one-time recovery credential issued (shown once)",
		"expiresAt", result.RecoveryExpiresAt.UTC().Format("2006-01-02T15:04:05Z"))
	return nil
}

// recoverAdmin issues a fresh one-time recovery credential for the existing
// instance administrator, rotating the previous credential, and prints the
// new credential exactly once.
func recoverAdmin(ctx context.Context, stack *identityStack, opts bootstrapOptions, stdout io.Writer) error {
	user, err := stack.service.Users().ByEmail(ctx, opts.email)
	if err != nil {
		if errors.Is(err, identity.ErrUserNotFound) {
			return fmt.Errorf("recover: %w", err)
		}
		return fmt.Errorf("recover: look up administrator: %w", err)
	}
	result, err := stack.bootstrap.IssueRecoveryCredential(ctx, user.ID)
	if err != nil {
		return fmt.Errorf("issue recovery credential: %w", err)
	}
	slog.Info("recovery credential rotated", "userId", user.ID, "email", user.Email)
	if _, err := fmt.Fprintf(stdout, "%s\n", result.RecoveryCredential); err != nil {
		return fmt.Errorf("print recovery credential: %w", err)
	}
	slog.Info("one-time recovery credential issued (shown once)",
		"expiresAt", result.RecoveryExpiresAt.UTC().Format("2006-01-02T15:04:05Z"))
	return nil
}

// consumeRecovery consumes a one-time recovery credential from a protected
// file: it revokes the administrator's active sessions, rotates the recovery
// state, and prints the replacement credential exactly once.
func consumeRecovery(ctx context.Context, stack *identityStack, opts bootstrapOptions, stdout io.Writer) error {
	raw, err := readSecretValueFile(opts.consumeRecoveryFile, "recovery credential")
	if err != nil {
		return err
	}
	result, err := stack.bootstrap.ConsumeRecoveryCredential(ctx, strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("consume recovery credential: %w", err)
	}
	slog.Info("recovery credential consumed",
		"userId", result.User.ID, "email", result.User.Email,
		"revokedSessions", result.RevokedSessions)
	if _, err := fmt.Fprintf(stdout, "%s\n", result.ReplacementCredential); err != nil {
		return fmt.Errorf("print replacement recovery credential: %w", err)
	}
	slog.Info("replacement recovery credential issued (shown once)",
		"expiresAt", result.ReplacementExpiresAt.UTC().Format("2006-01-02T15:04:05Z"))
	return nil
}

// readSecretValueFile reads one secret value from a protected file under the
// ADR-0003 secret-file rules: a regular file, not a symlink, mode 0600 or
// stricter on POSIX, at most 64 KiB, no embedded NUL bytes. Exactly one
// trailing line ending is removed (a trailing CRLF counts as one line ending);
// any further trailing blank lines are preserved as part of the value, so an
// operator who needs a value ending in a newline must encode it deliberately.
// The contents never appear in error messages.
func readSecretValueFile(path, description string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("cannot stat %s file %q: %w", description, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s file %q must not be a symlink", description, path)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s file %q must be a regular file", description, path)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm&^0o600 != 0 {
			return "", fmt.Errorf("%s file %q has mode %04o; mode 0600 or stricter is required", description, path, perm)
		}
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("cannot read %s file %q: %w", description, path, err)
	}
	if len(content) > 64*1024 {
		return "", fmt.Errorf("%s file %q exceeds the 64 KiB limit", description, path)
	}
	text := string(content)
	if strings.IndexByte(text, 0) >= 0 {
		return "", fmt.Errorf("%s file %q contains a NUL byte", description, path)
	}
	text = strings.TrimSuffix(text, "\n")
	text = strings.TrimSuffix(text, "\r")
	return text, nil
}
