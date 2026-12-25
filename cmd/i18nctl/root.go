package main

import (
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/sempeters/i18n/api/client"
)

// commandDeps carries the shared dependencies of every i18nctl subcommand:
// the resolved output sinks, the profile config store, and the protected
// token store. Constructing one per invocation keeps the root command
// testable: tests inject temporary config directories and buffer sinks.
type commandDeps struct {
	out         *output
	config      *configStore
	tokens      *tokenStore
	flagProfile string
	flagServer  string
	flagOutput  string
	// now is the clock for expiry checks (status); injected so tests control
	// time (round-1 Quality minor 5: status no longer calls time.Now
	// directly).
	now func() time.Time
}

// newProductionDeps builds the production dependency set from the
// environment. It is the single construction site shared by newRootCommand
// and execute (round-1 Quality minor 5: the two no longer duplicate the deps
// logic).
func newProductionDeps() *commandDeps {
	configDir, err := defaultConfigDir()
	if err != nil {
		// Fall back to a relative directory so help/version still work in
		// environments without a resolvable home directory.
		configDir = ".i18nctl"
	}
	return &commandDeps{
		out:    &output{stdout: os.Stdout, stderr: os.Stderr, format: outputJSON},
		config: newConfigStore(configDir),
		tokens: newTokenStore(configDir),
		now:    func() time.Time { return time.Now().UTC() },
	}
}

// buildClient resolves the effective profile for the current invocation and
// constructs the public API client. It is called inside each command's RunE
// so flag parsing has completed before the profile resolves.
func (d *commandDeps) buildClient(command *cobra.Command) (*client.Client, error) {
	profile, err := d.resolveProfile(command)
	if err != nil {
		return nil, err
	}
	if profile.ServerURL == "" {
		return nil, usageError(fmt.Errorf("a server URL is required: pass --server, set I18N_SERVER, or configure a profile with 'i18nctl login'"))
	}
	credential, _, err := d.tokens.resolveCredential(profile)
	if err != nil {
		// tokenStore classifies its own failures at the source (round-3 Tests
		// minor 4); return the classified error as-is.
		return nil, err
	}
	apiClient, err := client.New(profile.ServerURL, credential)
	if err != nil {
		return nil, err
	}
	return apiClient, nil
}

// resolveProfile resolves the effective profile for the current invocation.
func (d *commandDeps) resolveProfile(command *cobra.Command) (*Profile, error) {
	flagProfile, _ := command.Flags().GetString("profile")
	if flagProfile == "" {
		flagProfile = d.flagProfile
	}
	flagServer, _ := command.Flags().GetString("server")
	if flagServer == "" {
		flagServer = d.flagServer
	}
	return d.config.resolveProfile(flagProfile, flagServer)
}

// annotationNDJSON marks the commands whose output supports the NDJSON format
// (round-1 MAJOR-3: --output ndjson is rejected on every other command).
const annotationNDJSON = "i18nctl.ndjson"

// newRootCommand builds the i18nctl root command with the full command tree
// (P2-011). The version string is injected at build time.
func newRootCommand(version string) *cobra.Command {
	return newRootCommandWithDeps(version, nil)
}

// newRootCommandWithDeps builds the root command over explicit dependencies;
// a nil deps builds the production dependency set from the environment.
func newRootCommandWithDeps(version string, deps *commandDeps) *cobra.Command {
	if deps == nil {
		deps = newProductionDeps()
	}
	if deps.now == nil {
		deps.now = func() time.Time { return time.Now().UTC() }
	}

	command := &cobra.Command{
		Use:   "i18nctl",
		Short: "Agent-friendly client for the i18n control plane",
		Long: `i18nctl is the agent-friendly command-line client for the i18n control plane.
It reads and writes translations through the canonical /v1 REST endpoints,
authenticates with application API keys or first-party CLI tokens, and emits
stable JSON/NDJSON documents with deterministic exit codes for automation.

Secrets are accepted only through stdin or environment variables, never
command-line arguments. Credentials are stored in 0600 files inside a 0700
configuration directory (CLT-005).`,
		Version:       version,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		Example: `  # Store an API key for the "work" profile (reads the secret from stdin):
  i18nctl login --profile work --server https://i18n.example.com --api-key-stdin

  # Read one translation value:
  i18nctl get value --app shop --env prod --ns checkout --key cart.title --locale de

  # Write a value idempotently (a fresh ULID key is generated when omitted):
  i18nctl put value --app shop --env prod --ns checkout --key cart.title --locale de --value-stdin

  # List a namespace grid as NDJSON, following every page:
  i18nctl list --app shop --env prod --ns checkout --output ndjson --all`,
		PersistentPreRunE: func(command *cobra.Command, _ []string) error {
			// Resolve the output format after flag parsing so every
			// subcommand honors --output / I18N_OUTPUT. An explicitly
			// injected deps.out.format (tests, embedding) is preserved when
			// neither the flag nor the environment variable is set.
			value := deps.flagOutput
			if value == "" {
				value = os.Getenv("I18N_OUTPUT")
			}
			if value == "" {
				return nil
			}
			format, err := parseOutputFormat(value)
			if err != nil {
				return usageError(err)
			}
			// MAJOR-3: NDJSON is only valid on commands that declare support.
			if format == outputNDJSON && command.Annotations[annotationNDJSON] != "true" {
				return usageError(fmt.Errorf("output format %q is only supported by the commands that declare NDJSON support (list, diff review)", value))
			}
			deps.out.format = format
			return nil
		},
		RunE: func(command *cobra.Command, _ []string) error {
			// A help-write failure is a local I/O error, not a usage error;
			// wrap it so it is not misclassified as exit 2 (round-2 NEW-m4c).
			if err := command.Help(); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not write the help text", err)
			}
			return nil
		},
	}
	command.SetVersionTemplate("i18nctl {{.Version}}\n")
	// UX minor 9: the default cobra completion command is disabled. Shell
	// completion is deliberately not shipped in this slice: the command tree
	// is stable but completion scripts are a separate, unversioned surface
	// that would imply a compatibility contract the project has not ratified.
	// Agents consume the stable JSON/NDJSON output and --help text instead.
	command.CompletionOptions.DisableDefaultCmd = true

	command.PersistentFlags().StringVar(&deps.flagProfile, "profile", "", "named profile (env: I18N_PROFILE)")
	command.PersistentFlags().StringVar(&deps.flagServer, "server", "", "installation URL (env: I18N_SERVER)")
	command.PersistentFlags().StringVar(&deps.flagOutput, "output", "", "output format: json or ndjson (ndjson on list and diff review; env: I18N_OUTPUT)")

	command.AddCommand(
		newGetCommand(deps),
		newPutCommand(deps),
		newListCommand(deps),
		newDeleteCommand(deps),
		newExportCommand(deps),
		newImportCommand(deps),
		newDiffCommand(deps),
		newCopyPreviousCommand(deps),
		newExactReplaceCommand(deps),
		newSyncCommand(deps),
		newAutoTranslateCommand(deps),
		newAuditCommand(deps),
		newAppCommand(deps),
		newEnvCommand(deps),
		newLangCommand(deps),
		newNsCommand(deps),
		newLoginCommand(deps),
		newLogoutCommand(deps),
		newStatusCommand(deps),
		newProfileCommand(deps),
	)
	return command
}

// execute runs the root command and maps any failure onto its deterministic
// exit code, rendering structured errors to stderr. It returns the process
// exit code; main os.Exit()s with it.
func execute(version string, args []string) int {
	deps := newProductionDeps()
	root := newRootCommandWithDeps(version, deps)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		return deps.out.writeError(err)
	}
	return client.ExitOK
}
