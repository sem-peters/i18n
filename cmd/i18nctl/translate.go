package main

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/sempeters/i18n/api/client"
)

// Translation commands for i18nctl (P2-011, requirements CLT-003, CLT-004,
// API-008). Every command maps onto the canonical P2-009 endpoints through
// the public client package:
//
//   i18nctl get value   --app A --env E --ns N --key K --locale L   (getTranslationValue)
//   i18nctl get key     --app A --env E --ns N --key K              (getTranslationKey)
//   i18nctl put value   --app A --env E --ns N --key K --locale L (--value V | --value-stdin)
//                       [--base-version N] [--idempotency-key ULID] (putTranslationValue)
//   i18nctl put key     --app A --env E --ns N --key K [--idempotency-key ULID]
//                                                           (putTranslationKey)
//   i18nctl list        --app A --env E --ns N [filters] [--all]    (listTranslationCells)
//   i18nctl delete value --app A --env E --ns N --key K --locale L [--idempotency-key ULID]
//                                                           (deleteTranslationValue)
//   i18nctl delete key  --app A --env E --ns N --key K [--idempotency-key ULID]
//                                                           (deleteTranslationKey)
//
// Every mutation supplies an API-008 ULID idempotency key (caller-supplied
// after strict validation, otherwise freshly generated) and handles the
// four-case rendering: first-execution success, recorded failure, replay,
// and pre-record rejection surface as distinct stable documents and exit
// codes. Secrets and large values are read from stdin (--value-stdin), never
// required as command-line arguments (CLT-004).
//
// Client-side grammar validation lives in validate.go and mirrors the
// server's internal/domain validators, so malformed input fails with a usage
// error (exit 2) before any network call.

// translateFlags carries the shared target flags of every translation
// command.
type translateFlags struct {
	app         string
	environment string
	namespace   string
	key         string
	locale      string
}

// addTargetFlags registers the --app/--env/--ns flags on one command.
func addTargetFlags(command *cobra.Command, flags *translateFlags) {
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "environment slug (required)")
	command.Flags().StringVar(&flags.namespace, "ns", "", "namespace slug (required)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	_ = command.MarkFlagRequired("ns")
}

// addKeyFlag registers the --key flag on one command.
func addKeyFlag(command *cobra.Command, flags *translateFlags) {
	command.Flags().StringVar(&flags.key, "key", "", "translation key (required)")
	_ = command.MarkFlagRequired("key")
}

// addLocaleFlag registers the --locale flag on one command.
func addLocaleFlag(command *cobra.Command, flags *translateFlags) {
	command.Flags().StringVar(&flags.locale, "locale", "", "locale tag (required)")
	_ = command.MarkFlagRequired("locale")
}

// validateTarget enforces the client-side grammar of the target flags using
// the validate.go mirrors of the server validators.
func (f *translateFlags) validateTarget(needKey, needLocale bool) error {
	if err := validateSlug("app", f.app); err != nil {
		return err
	}
	if err := validateSlug("env", f.environment); err != nil {
		return err
	}
	if err := validateSlug("ns", f.namespace); err != nil {
		return err
	}
	if needKey {
		if err := validateTranslationKey(f.key); err != nil {
			return err
		}
	}
	if needLocale {
		if err := validateLocale(f.locale); err != nil {
			return err
		}
	}
	return nil
}

// usageError wraps one client-side argument validation failure so the root
// command maps it onto the deterministic usage exit code (exit 2).
func usageError(err error) error {
	return client.NewLocalError(client.CodeLocalInvalidArgument, err.Error(), nil)
}

// newGetCommand builds the "get" parent command with its value/key
// subcommands.
func newGetCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "get",
		Short: "Read translation keys and values",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			// A help-write failure is a local I/O error, not a usage error
			// (round-2 NEW-m4c).
			if err := command.Help(); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not write the help text", err)
			}
			return nil
		},
	}
	command.AddCommand(newGetValueCommand(deps), newGetKeyCommand(deps))
	return command
}

func newGetValueCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	command := &cobra.Command{
		Use:     "value",
		Short:   "Read one exact translation value (missing is value=null, not an error)",
		Args:    cobra.NoArgs,
		Example: `  i18nctl get value --app shop --env prod --ns checkout --key cart.title --locale de`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := flags.validateTarget(true, true); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			resource, err := apiClient.GetValue(command.Context(), flags.app, flags.environment, flags.namespace, flags.key, flags.locale)
			if err != nil {
				return err
			}
			return deps.out.writeJSON(resource)
		},
	}
	addTargetFlags(command, &flags)
	addKeyFlag(command, &flags)
	addLocaleFlag(command, &flags)
	return command
}

func newGetKeyCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	command := &cobra.Command{
		Use:     "key",
		Short:   "Read environment-local key presence (404 when the key is absent)",
		Args:    cobra.NoArgs,
		Example: `  i18nctl get key --app shop --env prod --ns checkout --key cart.title`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := flags.validateTarget(true, false); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			resource, err := apiClient.GetKey(command.Context(), flags.app, flags.environment, flags.namespace, flags.key)
			if err != nil {
				return err
			}
			return deps.out.writeJSON(resource)
		},
	}
	addTargetFlags(command, &flags)
	addKeyFlag(command, &flags)
	return command
}

// newPutCommand builds the "put" parent command with its value/key
// subcommands.
func newPutCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "put",
		Short: "Write translation keys and values (idempotent, ULID keyed)",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			// A help-write failure is a local I/O error, not a usage error
			// (round-2 NEW-m4c).
			if err := command.Help(); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not write the help text", err)
			}
			return nil
		},
	}
	command.AddCommand(newPutValueCommand(deps), newPutKeyCommand(deps))
	return command
}

func newPutValueCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var value string
	var valueStdin bool
	var baseVersion int64
	var idempotencyKey string
	command := &cobra.Command{
		Use:   "value",
		Short: "Write one exact opaque UTF-8 value, creating key presence when absent",
		Args:  cobra.NoArgs,
		Example: `  # Write a value read from stdin (a fresh ULID idempotency key is generated):
  i18nctl put value --app shop --env prod --ns checkout --key cart.title --locale de --value-stdin

  # Write with an optimistic-concurrency precondition and an explicit key:
  i18nctl put value --app shop --env prod --ns checkout --key cart.title --locale de \
    --value "Warenkorb" --base-version 3 --idempotency-key 01ARZ3NDEKTSV4RRFFQ69G5FAV`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := flags.validateTarget(true, true); err != nil {
				return usageError(err)
			}
			// UX minor 5: --value and --value-stdin are mutually exclusive.
			valueSet := command.Flags().Changed("value")
			if valueSet && valueStdin {
				return usageError(fmt.Errorf("--value and --value-stdin are mutually exclusive"))
			}
			if !valueSet && !valueStdin {
				return usageError(fmt.Errorf("one of --value or --value-stdin is required"))
			}
			if valueStdin {
				// UX minor 13: read through command.InOrStdin() so tests and
				// embedding can substitute the input stream.
				raw, err := io.ReadAll(io.LimitReader(command.InOrStdin(), MaxTranslationValueBytes+1))
				if err != nil {
					return client.NewLocalError(client.CodeLocalInvalidArgument, "could not read the value from stdin", err)
				}
				// UX minor 6: raw stdin IS the value (no JSON framing), so the
				// bound is exactly the DOM-013 1 MiB value limit.
				if len(raw) > MaxTranslationValueBytes {
					return usageError(fmt.Errorf("the stdin value exceeds the %d-byte limit", MaxTranslationValueBytes))
				}
				value = string(raw)
			}
			if err := validateTranslationValue(value); err != nil {
				return usageError(err)
			}
			if baseVersion < 0 {
				return usageError(fmt.Errorf("--base-version must be >= 0"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			options := client.PutValueOptions{IdempotencyKey: idempotencyKey}
			if command.Flags().Changed("base-version") {
				options.BaseVersion = &baseVersion
			}
			result, replayed, err := apiClient.PutValue(command.Context(), flags.app, flags.environment, flags.namespace, flags.key, flags.locale, value, options)
			if err != nil {
				return err
			}
			return deps.writeMutationResult(result, replayed)
		},
	}
	addTargetFlags(command, &flags)
	addKeyFlag(command, &flags)
	addLocaleFlag(command, &flags)
	command.Flags().StringVar(&value, "value", "", "the exact value bytes (prefer --value-stdin for scripted use)")
	command.Flags().BoolVar(&valueStdin, "value-stdin", false, "read the exact value bytes from stdin")
	command.Flags().Int64Var(&baseVersion, "base-version", 0, "optimistic-concurrency precondition: required stored value version (0 requires missing)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	return command
}

func newPutKeyCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var idempotencyKey string
	command := &cobra.Command{
		Use:     "key",
		Short:   "Create environment-local key presence without values",
		Args:    cobra.NoArgs,
		Example: `  i18nctl put key --app shop --env prod --ns checkout --key cart.title`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := flags.validateTarget(true, false); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.PutKey(command.Context(), flags.app, flags.environment, flags.namespace, flags.key, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.writeMutationResult(result, replayed)
		},
	}
	addTargetFlags(command, &flags)
	addKeyFlag(command, &flags)
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	return command
}

// newListCommand builds the "list" command over the namespace translation
// grid with the DOM-012 structured filters and automatic pagination. It is
// the only command that supports --output ndjson (MAJOR-3).
func newListCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var locale, valueState, exactKey, keyPrefix, cursor string
	var limit int
	var all bool
	command := &cobra.Command{
		Use:   "list",
		Short: "List translation grid cells with structured filters and cursor pagination",
		Args:  cobra.NoArgs,
		Example: `  # One page as JSON:
  i18nctl list --app shop --env prod --ns checkout

  # Every page as NDJSON (one cell per line plus a cursor trailer):
  i18nctl list --app shop --env prod --ns checkout --output ndjson --all

  # Structured filters:
  i18nctl list --app shop --env prod --ns checkout --state missing --locale de`,
		Annotations: map[string]string{annotationNDJSON: "true"},
		RunE: func(command *cobra.Command, _ []string) error {
			if err := flags.validateTarget(false, false); err != nil {
				return usageError(err)
			}
			if exactKey != "" && keyPrefix != "" {
				return usageError(fmt.Errorf("--exact-key and --key-prefix are mutually exclusive"))
			}
			if exactKey != "" {
				if err := validateTranslationKey(exactKey); err != nil {
					return usageError(err)
				}
			}
			if keyPrefix != "" {
				if err := validateTranslationKeyPrefix(keyPrefix); err != nil {
					return usageError(err)
				}
			}
			if locale != "" {
				if err := validateLocale(locale); err != nil {
					return usageError(err)
				}
			}
			switch valueState {
			case "", "missing", "empty", "nonempty":
			default:
				return usageError(fmt.Errorf("invalid --state %q: must be missing, empty, or nonempty", valueState))
			}
			if limit < 0 || limit > 1000 {
				return usageError(fmt.Errorf("--limit must be between 0 and 1000"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			options := client.ListOptions{
				Locale:     locale,
				ValueState: valueState,
				ExactKey:   exactKey,
				KeyPrefix:  keyPrefix,
				Limit:      limit,
				Cursor:     cursor,
			}
			if all {
				// Perf minor 5: --all fetches every page, so default to the
				// maximum page size (1000) when the caller did not set --limit,
				// minimizing round trips.
				if !command.Flags().Changed("limit") {
					options.Limit = 1000
				}
				cells, err := apiClient.ListAll(command.Context(), flags.app, flags.environment, flags.namespace, options)
				if err != nil {
					return err
				}
				if deps.out.format == outputNDJSON {
					// The walk is exhausted, so the trailer cursor is nil.
					return deps.out.writeNDJSON(cells, nil)
				}
				return deps.out.writeJSON(map[string]any{
					"schemaVersion": 1,
					"kind":          "translation-cell-page",
					"items":         cells,
					"nextCursor":    nil,
				})
			}
			page, err := apiClient.ListCells(command.Context(), flags.app, flags.environment, flags.namespace, options)
			if err != nil {
				return err
			}
			if deps.out.format == outputNDJSON {
				return deps.out.writeNDJSON(page.Items, page.NextCursor)
			}
			return deps.out.writeJSON(page)
		},
	}
	addTargetFlags(command, &flags)
	command.Flags().StringVar(&locale, "locale", "", "filter to one locale")
	command.Flags().StringVar(&valueState, "state", "", "filter by value state: missing, empty, or nonempty")
	command.Flags().StringVar(&exactKey, "exact-key", "", "filter to one exact translation key")
	command.Flags().StringVar(&keyPrefix, "key-prefix", "", "filter by literal key prefix")
	command.Flags().IntVar(&limit, "limit", 0, "page size (0 = server default 100, max 1000; --all defaults to 1000)")
	command.Flags().StringVar(&cursor, "cursor", "", "opaque pagination cursor from a previous response")
	command.Flags().BoolVar(&all, "all", false, "follow cursor pagination until exhaustion")
	return command
}

// newDeleteCommand builds the "delete" parent command with its value/key
// subcommands.
func newDeleteCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "delete",
		Short: "Delete translation keys and values (idempotent, ULID keyed)",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			// A help-write failure is a local I/O error, not a usage error
			// (round-2 NEW-m4c).
			if err := command.Help(); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not write the help text", err)
			}
			return nil
		},
	}
	command.AddCommand(newDeleteValueCommand(deps), newDeleteKeyCommand(deps))
	return command
}

func newDeleteValueCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var idempotencyKey string
	command := &cobra.Command{
		Use:     "value",
		Short:   "Return one value to missing while key presence remains",
		Args:    cobra.NoArgs,
		Example: `  i18nctl delete value --app shop --env prod --ns checkout --key cart.title --locale de`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := flags.validateTarget(true, true); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.DeleteValue(command.Context(), flags.app, flags.environment, flags.namespace, flags.key, flags.locale, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.writeMutationResult(result, replayed)
		},
	}
	addTargetFlags(command, &flags)
	addKeyFlag(command, &flags)
	addLocaleFlag(command, &flags)
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	return command
}

func newDeleteKeyCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var idempotencyKey string
	command := &cobra.Command{
		Use:     "key",
		Short:   "Delete environment-local key presence together with every value under the key",
		Args:    cobra.NoArgs,
		Example: `  i18nctl delete key --app shop --env prod --ns checkout --key cart.title`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := flags.validateTarget(true, false); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.DeleteKey(command.Context(), flags.app, flags.environment, flags.namespace, flags.key, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.writeMutationResult(result, replayed)
		},
	}
	addTargetFlags(command, &flags)
	addKeyFlag(command, &flags)
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	return command
}

// writeMutationResult renders one classified mutation outcome as the stable
// success document. Replays are wrapped so agents can distinguish a replay
// from a first execution without parsing headers.
func (d *commandDeps) writeMutationResult(result any, replayed bool) error {
	if replayed {
		return d.out.writeJSON(map[string]any{
			"schemaVersion": 1,
			"kind":          "cli-mutation-replay",
			"replayed":      true,
			"result":        result,
		})
	}
	return d.out.writeJSON(result)
}
