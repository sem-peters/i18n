package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sempeters/i18n/api/client"
)

// Identity commands for i18nctl (P2-011, requirements CLT-005, SEC-001,
// SEC-003). Identity behavior is CLI-only per the P2-011 plan text: these
// commands implement native login/logout/status/profile and token-storage
// behavior against the public contracts; they contain no server identity or
// HTTP handler logic.
//
//   i18nctl login  --api-key-stdin | --api-key-env VAR   (API-key profile)
//   i18nctl logout                                       (erase the profile credential)
//   i18nctl status                                       (redacted profile status)
//   i18nctl profile list | use | remove                  (named profiles)
//
// The local email/password login and OIDC device flows are contracted in
// ADR-0021 against server routes owned by P2-001 (x-deferred-until: P2-001);
// until that server activation lands, those flows are not offered (MAJOR-8:
// the plan done-when text is reconciled in ADR-0039). API-key profiles are
// fully functional against the P2-009 endpoints today.
//
// Secrets are accepted only through stdin or environment variables — never
// command-line arguments (CLT-004) — and stored only in 0600 files inside
// the 0700 token directory (CLT-005). Stable output carries secretRedacted:
// true and never a raw secret (cli-token-output-v1 schema).

// newLoginCommand builds the "login" command. The API-key flow verifies the
// credential against the server before reporting success (MAJOR-2: login
// never claims "authenticated" without a server round-trip), then stores the
// credential before the profile metadata (Spec minor m10: the token file is
// written first so a metadata failure never leaves a profile pointing at a
// missing credential).
func newLoginCommand(deps *commandDeps) *cobra.Command {
	var apiKeyStdin bool
	var apiKeyEnv string
	var loginServer string
	command := &cobra.Command{
		Use:   "login",
		Short: "Verify and store an API key for a named profile",
		Args:  cobra.NoArgs,
		Example: `  # Verify and store an API key read from stdin:
  i18nctl login --profile work --server https://i18n.example.com --api-key-stdin

  # Read the secret from an environment variable instead:
  i18nctl login --profile work --api-key-env I18N_API_KEY`,
		RunE: func(command *cobra.Command, _ []string) error {
			profile, err := deps.resolveProfile(command)
			if err != nil {
				return err
			}
			// UX minor 7: the login-specific flag is named --login-server so
			// it never shadows the persistent --server flag.
			if loginServer != "" {
				profile.ServerURL = loginServer
			}
			if profile.ServerURL == "" {
				return usageError(fmt.Errorf("a server URL is required: pass --server or set I18N_SERVER"))
			}
			var secret string
			switch {
			case apiKeyStdin:
				// UX minor 13: read through command.InOrStdin() so tests and
				// embedding can substitute the input stream.
				raw, err := io.ReadAll(io.LimitReader(command.InOrStdin(), maxAPIKeyBytes+1))
				if err != nil {
					return client.NewLocalError(client.CodeLocalInvalidArgument, "could not read the API key from stdin", err)
				}
				if len(raw) > maxAPIKeyBytes {
					return usageError(fmt.Errorf("the API key exceeds the %d-byte limit", maxAPIKeyBytes))
				}
				secret = strings.TrimSpace(string(raw))
			case apiKeyEnv != "":
				secret = strings.TrimSpace(os.Getenv(apiKeyEnv))
				if secret == "" {
					return usageError(fmt.Errorf("environment variable %s is empty or unset", apiKeyEnv))
				}
			default:
				return usageError(fmt.Errorf("one of --api-key-stdin or --api-key-env VAR is required (local login and OIDC device flow await the P2-001 server routes)"))
			}
			if !strings.HasPrefix(secret, apiKeySecretPrefix) {
				return usageError(fmt.Errorf("the credential is not an API key: expected the %q prefix", apiKeySecretPrefix))
			}

			// MAJOR-2 (round 1 + round-2 residual): verify the credential against
			// the server before reporting success or storing anything. Only a
			// proven authentication stores the credential: a 204, a 2xx with an
			// exact known media type and a known contract document kind, or a 404
			// carrying the error media type with the resource_not_found allow-list
			// code (round-4 ISSUE-1; round-5 FIX-1/FIX-4). A definitive 401 rejection fails the login. A 403, 5xx,
			// transport failure, or unparseable response is indeterminate or
			// policy-refused: nothing is stored and no authenticated state is
			// claimed (ADR-0021 §5.3/5.4). The real classification is surfaced
			// rather than a blanket network_error (round-2 NEW-m4b).
			probeClient, err := client.New(profile.ServerURL, secret)
			if err != nil {
				return err
			}
			authenticated, err := probeClient.VerifyCredential(command.Context())
			if err != nil {
				// Indeterminate (5xx/transport/invalid) or policy-refused (403):
				// preserve the classified error's exit code, retryable hint, and
				// requestId, and add the login-specific outcome (round-3 UX
				// minor a: state "nothing was stored" consistently with the 401
				// path below).
				var clientErr *client.Error
				if errors.As(err, &clientErr) {
					return clientErr.WithMessage(clientErr.Message + "; nothing was stored")
				}
				return err
			}
			if !authenticated {
				// Definitive 401 rejection: nothing was stored.
				return &client.Error{
					Status:  401,
					Code:    client.CodeAuthenticationFailed,
					Message: "the server rejected the credential; nothing was stored",
				}
			}

			// Spec minor m10: store the credential (0600 token file) BEFORE
			// the profile metadata, so a metadata failure never leaves a
			// profile pointing at a missing credential. Both writes happen
			// only after verification succeeds, so a failed login never
			// replaces a working profile (ADR-0021 section 5.1).
			profile.AuthMethod = AuthMethodAPIKey
			profile.StorageBackend = StorageBackendFile0600
			profile.EnvVar = ""
			if err := deps.tokens.save(&tokenFile{
				ProfileName: profile.Name,
				AuthMethod:  AuthMethodAPIKey,
				APIKey:      secret,
			}); err != nil {
				// tokenStore.save classifies its own failures (usage vs internal)
				// at the source (round-3 Tests minor 4); return it as-is.
				return err
			}
			if err := deps.config.saveProfile(*profile); err != nil {
				// Roll back the token file so no orphan credential remains.
				_ = deps.tokens.erase(profile.Name)
				// saveProfile classifies its own failures (usage vs internal) at
				// the source (round-2 config-load fix); return it as-is.
				return err
			}
			return deps.out.writeJSON(cliTokenOutput{
				SchemaVersion:  1,
				Kind:           "cli-token-status",
				ProfileName:    profile.Name,
				AuthMethod:     AuthMethodAPIKey,
				StorageBackend: StorageBackendFile0600,
				State:          "authenticated",
				Authenticated:  true,
				SecretRedacted: true,
			})
		},
	}
	command.Flags().BoolVar(&apiKeyStdin, "api-key-stdin", false, "read the API key secret from stdin")
	command.Flags().StringVar(&apiKeyEnv, "api-key-env", "", "read the API key secret from the named environment variable")
	command.Flags().StringVar(&loginServer, "login-server", "", "installation URL to store for this profile (defaults to --server/I18N_SERVER)")
	return command
}

// maxAPIKeyBytes bounds one API-key secret read: the P2-004 secret is
// "i18n_k_" plus 43 base64url characters; the bound admits generous whitespace
// framing while rejecting unbounded input.
const maxAPIKeyBytes = 4096

// apiKeySecretPrefix is the fixed non-secret prefix of every raw API-key
// secret (P2-004, internal/domain.APIKeySecretPrefix). The CLI keeps its own
// copy of the constant because it cannot import internal/ packages
// (ADR-0002).
const apiKeySecretPrefix = "i18n_k_"

// newLogoutCommand builds the "logout" command. For API-key profiles logout
// is a local erase of the stored credential (API keys are revoked through the
// server's API-key administration surface, not through a CLI token
// revocation). For token-family profiles it would call revokeCliToken; that
// server route is P2-001 scope, so the command reports logout_pending rather
// than falsely claiming server revocation (ADR-0021 section 5.4).
func newLogoutCommand(deps *commandDeps) *cobra.Command {
	return &cobra.Command{
		Use:     "logout",
		Short:   "Erase the selected profile's stored credential",
		Args:    cobra.NoArgs,
		Example: `  i18nctl logout --profile work`,
		RunE: func(command *cobra.Command, _ []string) error {
			profile, err := deps.resolveProfile(command)
			if err != nil {
				return err
			}
			tokens, err := deps.tokens.load(profile.Name)
			if err != nil {
				// tokenStore classifies its own failures at the source (round-3
				// Tests minor 4); return the classified error as-is.
				return err
			}
			if tokens == nil {
				// A repeated local logout after logged-out is a local no-op
				// (ADR-0021 section 5.4).
				return deps.out.writeJSON(cliTokenOutput{
					SchemaVersion:  1,
					Kind:           "cli-token-logout",
					ProfileName:    profile.Name,
					AuthMethod:     profile.AuthMethod,
					StorageBackend: profile.StorageBackend,
					State:          "logged_out",
					Authenticated:  false,
					SecretRedacted: true,
				})
			}
			if tokens.AuthMethod != AuthMethodAPIKey {
				// Token-family revocation needs the P2-001 server route; keep
				// the credential intact and report the pending state rather
				// than falsely claiming server revocation.
				return deps.out.writeJSON(cliTokenOutput{
					SchemaVersion:  1,
					Kind:           "cli-token-logout-pending",
					ProfileName:    profile.Name,
					AuthMethod:     tokens.AuthMethod,
					StorageBackend: StorageBackendFile0600,
					State:          "logout_pending",
					Authenticated:  true,
					Retryable:      true,
					SecretRedacted: true,
				})
			}
			if err := deps.tokens.erase(profile.Name); err != nil {
				// tokenStore.erase classifies its own failures at the source
				// (round-3 Tests minor 4); return the classified error as-is.
				return err
			}
			return deps.out.writeJSON(cliTokenOutput{
				SchemaVersion:  1,
				Kind:           "cli-token-logout",
				ProfileName:    profile.Name,
				AuthMethod:     AuthMethodAPIKey,
				StorageBackend: StorageBackendFile0600,
				State:          "logged_out",
				Authenticated:  false,
				SecretRedacted: true,
			})
		},
	}
}

// newStatusCommand builds the "status" command. It reports the local profile
// state as the redacted cli-token-output-v1 document. The reported
// storageBackend is the backend the credential was actually resolved from
// (UX minor 12: an environment-fallback credential never reports file-0600).
func newStatusCommand(deps *commandDeps) *cobra.Command {
	return &cobra.Command{
		Use:     "status",
		Short:   "Show the selected profile's redacted authentication status",
		Args:    cobra.NoArgs,
		Example: `  i18nctl status --profile work`,
		RunE: func(command *cobra.Command, _ []string) error {
			profile, err := deps.resolveProfile(command)
			if err != nil {
				return err
			}
			credential, effectiveBackend, err := deps.tokens.resolveCredential(profile)
			if err != nil {
				// tokenStore classifies its own failures at the source (round-3
				// Tests minor 4); return the classified error as-is.
				return err
			}
			document := cliTokenOutput{
				SchemaVersion:  1,
				Kind:           "cli-token-status",
				ProfileName:    profile.Name,
				AuthMethod:     profile.AuthMethod,
				StorageBackend: effectiveBackend,
				SecretRedacted: true,
			}
			if credential == "" {
				document.State = "logged_out"
				document.Authenticated = false
				return deps.out.writeJSON(document)
			}
			tokens, err := deps.tokens.load(profile.Name)
			if err != nil {
				// tokenStore classifies its own failures at the source (round-3
				// Tests minor 4); return the classified error as-is.
				return err
			}
			document.State = "authenticated"
			document.Authenticated = true
			if tokens != nil {
				if tokens.AccessTokenExpiry != nil {
					document.AccessTokenExpiresAt = formatCLITimestamp(*tokens.AccessTokenExpiry)
				}
				if tokens.RefreshTokenExpiry != nil {
					document.RefreshTokenExpiresAt = formatCLITimestamp(*tokens.RefreshTokenExpiry)
				}
				// A stored access token past its expiry without a usable
				// refresh token is reauthentication_required, never silently
				// authenticated (ADR-0021 section 5.3). The clock is injected
				// (Quality minor 5) so tests control time.
				if tokens.AuthMethod != AuthMethodAPIKey && tokens.AccessTokenExpiry != nil &&
					!deps.now().Before(*tokens.AccessTokenExpiry) && tokens.RefreshToken == "" {
					document.Kind = "cli-token-reauthentication"
					document.State = "reauthentication_required"
					document.Authenticated = false
					document.Reason = "expired"
				}
			}
			return deps.out.writeJSON(document)
		},
	}
}

// cliTokenOutput is the stable redacted CLI token output envelope
// (docs/contract/schemas/cli-token-output-v1.schema.json). It carries no
// access token, refresh token, password, device/user code, PKCE verifier, or
// client secret.
//
// AuthMethod and StorageBackend are omitempty (round-2 NEW-m2): a fresh-install
// profile with no configured credential has no honest auth method or storage
// backend, and emitting empty strings violated the schema's closed enums. They
// are emitted with valid enum values whenever a credential or profile config
// exists, and omitted otherwise (the schema marks them optional).
type cliTokenOutput struct {
	SchemaVersion         int            `json:"schemaVersion"`
	Kind                  string         `json:"kind"`
	ProfileName           string         `json:"profileName"`
	AuthMethod            AuthMethod     `json:"authMethod,omitempty"`
	StorageBackend        StorageBackend `json:"storageBackend,omitempty"`
	State                 string         `json:"state"`
	Authenticated         bool           `json:"authenticated"`
	AccessTokenExpiresAt  string         `json:"accessTokenExpiresAt,omitempty"`
	RefreshTokenExpiresAt string         `json:"refreshTokenExpiresAt,omitempty"`
	Reason                string         `json:"reason,omitempty"`
	Retryable             bool           `json:"retryable,omitempty"`
	SecretRedacted        bool           `json:"secretRedacted"`
}

// formatCLITimestamp renders the wire timestamp format: millisecond-precision
// UTC (common-v1.schema.json timestamp pattern).
func formatCLITimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// newProfileCommand builds the "profile" parent command for named-profile
// administration. UX minor 1: only the implemented subcommands (list, use,
// remove) are advertised — there is no "add" subcommand (profiles are created
// by login).
func newProfileCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "profile",
		Short: "Manage named profiles (list, use, remove)",
		Long: `Manage named profiles. Profiles are created by 'i18nctl login' and selected
with 'i18nctl profile use'; this command lists, selects, and removes them.`,
		Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			// A help-write failure is a local I/O error, not a usage error
			// (round-2 NEW-m4c).
			if err := command.Help(); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not write the help text", err)
			}
			return nil
		},
	}
	command.AddCommand(newProfileListCommand(deps), newProfileUseCommand(deps), newProfileRemoveCommand(deps))
	return command
}

func newProfileListCommand(deps *commandDeps) *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Short:   "List named profiles (non-secret metadata only)",
		Args:    cobra.NoArgs,
		Example: `  i18nctl profile list`,
		RunE: func(command *cobra.Command, _ []string) error {
			config, err := deps.config.load()
			if err != nil {
				// load classifies config I/O/corruption as CodeLocalInternalError
				// at the source (round-2 config-load fix); return it as-is.
				return err
			}
			profiles := make([]Profile, 0, len(config.Profiles))
			for _, name := range sortedProfileNames(config.Profiles) {
				profiles = append(profiles, config.Profiles[name])
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": 1,
				"kind":          "cli-profile-list",
				"current":       config.Current,
				"profiles":      profiles,
			})
		},
	}
}

func newProfileUseCommand(deps *commandDeps) *cobra.Command {
	return &cobra.Command{
		Use:     "use NAME",
		Short:   "Select the current named profile",
		Args:    cobra.ExactArgs(1),
		Example: `  i18nctl profile use work`,
		RunE: func(command *cobra.Command, args []string) error {
			name := args[0]
			if err := ValidateProfileName(name); err != nil {
				return usageError(err)
			}
			// MAJOR-1 / UX minor 2: selecting a nonexistent profile is a usage
			// error (exit 2) with the actual message, not an internal error.
			// setCurrent classifies its own failures (round-2 config-load fix).
			if err := deps.config.setCurrent(name); err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": 1,
				"kind":          "cli-profile-current",
				"current":       name,
			})
		},
	}
}

func newProfileRemoveCommand(deps *commandDeps) *cobra.Command {
	return &cobra.Command{
		Use:     "remove NAME",
		Short:   "Remove a named profile and its stored credential",
		Args:    cobra.ExactArgs(1),
		Example: `  i18nctl profile remove work`,
		RunE: func(command *cobra.Command, args []string) error {
			name := args[0]
			if err := ValidateProfileName(name); err != nil {
				return usageError(err)
			}
			// UX minor 2: removing a nonexistent profile is a usage error,
			// consistent with profile use. removeProfile classifies its own
			// failures (round-2 config-load fix).
			if err := deps.config.removeProfile(name); err != nil {
				return err
			}
			if err := deps.tokens.erase(name); err != nil {
				// tokenStore.erase classifies its own failures at the source
				// (round-3 Tests minor 4); return the classified error as-is.
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": 1,
				"kind":          "cli-profile-removed",
				"profileName":   name,
			})
		},
	}
}

// sortedProfileNames returns the profile names in deterministic order
// (Quality minor 5: the standard sort package replaces the former hand-rolled
// insertion sort).
func sortedProfileNames(profiles map[string]Profile) []string {
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
