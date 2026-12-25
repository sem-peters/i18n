package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sempeters/i18n/api/client"
)

// Structure administration commands for i18nctl (P7-007, requirements
// DOM-003, DOM-004, DOM-005, DOM-006, DOM-011, AUTH-010, CLT-003, API-008).
// Instance administrators create applications with an explicit initial
// aggregate, and application managers administer environments, languages,
// and namespaces — every mutation idempotent through the shared API-008
// ULID primitive with replay/409/410 handling.
//
//   i18nctl app create --slug S --name N --source-locale L --languages en,de
//       [--custom-locales x,y] [--owner USERID] [--namespaces a,b]
//       [--environments prod,staging] [--idempotency-key ULID]
//   i18nctl app list
//   i18nctl app get --app A
//   i18nctl app update --app A --name N [--idempotency-key ULID]
//   i18nctl env list --app A
//   i18nctl env create --app A --env E --name N [--idempotency-key ULID]
//   i18nctl env get --app A --env E
//   i18nctl env update --app A --env E --name N [--idempotency-key ULID]
//   i18nctl env reorder --app A --envs prod,staging [--idempotency-key ULID]
//   i18nctl lang list --app A
//   i18nctl lang add --app A --locale de [--custom] [--idempotency-key ULID]
//   i18nctl lang reorder --app A --locales en,de [--idempotency-key ULID]
//   i18nctl lang source --app A --locale en [--idempotency-key ULID]
//   i18nctl ns list --app A
//   i18nctl ns create --app A --ns N --name N [--idempotency-key ULID]
//   i18nctl ns get --app A --ns N
//   i18nctl ns update --app A --ns N --name N [--idempotency-key ULID]

func newAppCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "app",
		Short: "Application administration (P7-007)",
		Args:  cobra.NoArgs,
		Example: `  # Create an application with an explicit initial aggregate:
  i18nctl app create --slug shop --name Shop --source-locale en \
    --languages en,de --namespaces ui,emails --environments prod,staging

  # List and inspect applications:
  i18nctl app list
  i18nctl app get --app shop`,
	}
	command.AddCommand(
		newAppCreateCommand(deps),
		newAppListCommand(deps),
		newAppGetCommand(deps),
		newAppUpdateCommand(deps),
	)
	return command
}

func newAppCreateCommand(deps *commandDeps) *cobra.Command {
	var slug, name, sourceLocale, languages, customLocales, owner, namespaces, environments, idempotencyKey string
	command := &cobra.Command{
		Use:   "create",
		Short: "Create an application with an explicit initial aggregate (instance administrators only)",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("slug", slug); err != nil {
				return usageError(err)
			}
			if name == "" {
				return usageError(fmt.Errorf("--name is required"))
			}
			if sourceLocale == "" {
				return usageError(fmt.Errorf("--source-locale is required"))
			}
			languageList := splitNonEmpty(languages)
			if len(languageList) == 0 {
				return usageError(fmt.Errorf("--languages is required (comma-separated locales)"))
			}
			custom := map[string]bool{}
			for _, locale := range splitNonEmpty(customLocales) {
				custom[locale] = true
			}
			inputs := make([]client.CreateLanguageInput, 0, len(languageList))
			for _, locale := range languageList {
				inputs = append(inputs, client.CreateLanguageInput{Locale: locale, Custom: custom[locale]})
			}
			var namespaceInputs []client.CreateNamespaceInput
			for _, ns := range splitNonEmpty(namespaces) {
				if err := validateSlug("namespace", ns); err != nil {
					return usageError(err)
				}
				namespaceInputs = append(namespaceInputs, client.CreateNamespaceInput{NamespaceSlug: ns, DisplayName: ns})
			}
			var environmentInputs []client.CreateEnvironmentInput
			for _, env := range splitNonEmpty(environments) {
				if err := validateSlug("environment", env); err != nil {
					return usageError(err)
				}
				environmentInputs = append(environmentInputs, client.CreateEnvironmentInput{EnvironmentSlug: env, DisplayName: env})
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.CreateApplication(context.Background(), client.CreateApplicationRequest{
				ApplicationSlug:    slug,
				DisplayName:        name,
				SourceLocale:       sourceLocale,
				Languages:          inputs,
				InitialOwnerUserID: owner,
				Namespaces:         namespaceInputs,
				Environments:       environmentInputs,
			}, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion":   "i18nctl.app-create-result.v1",
				"applicationSlug": slug,
				"replayed":        replayed,
				"result":          result,
			})
		},
	}
	command.Flags().StringVar(&slug, "slug", "", "application slug (required)")
	command.Flags().StringVar(&name, "name", "", "display name (required)")
	command.Flags().StringVar(&sourceLocale, "source-locale", "", "default source locale (required)")
	command.Flags().StringVar(&languages, "languages", "", "comma-separated initial locales (required)")
	command.Flags().StringVar(&customLocales, "custom-locales", "", "comma-separated locales that are custom (no catalog entry)")
	command.Flags().StringVar(&owner, "owner", "", "initial Owner user ID (default: the creator)")
	command.Flags().StringVar(&namespaces, "namespaces", "", "comma-separated initial namespace slugs")
	command.Flags().StringVar(&environments, "environments", "", "comma-separated initial environment slugs")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("slug")
	_ = command.MarkFlagRequired("name")
	_ = command.MarkFlagRequired("source-locale")
	_ = command.MarkFlagRequired("languages")
	return command
}

func newAppListCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "list",
		Short: "List the applications the caller can access",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			applications, err := apiClient.ListApplications(context.Background())
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.app-list-result.v1",
				"applications":  applications,
			})
		},
	}
	return command
}

func newAppGetCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	command := &cobra.Command{
		Use:   "get",
		Short: "Read one application",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			application, err := apiClient.GetApplication(context.Background(), flags.app)
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.app-get-result.v1",
				"application":   application,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	_ = command.MarkFlagRequired("app")
	return command
}

func newAppUpdateCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var name, idempotencyKey string
	command := &cobra.Command{
		Use:   "update",
		Short: "Change an application's display name",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if name == "" {
				return usageError(fmt.Errorf("--name is required"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.UpdateApplication(context.Background(), flags.app, name, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.app-update-result.v1",
				"replayed":      replayed,
				"result":        result,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&name, "name", "", "new display name (required)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("name")
	return command
}

func newEnvCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "env",
		Short: "Environment administration (P7-007)",
		Args:  cobra.NoArgs,
	}
	command.AddCommand(
		newEnvListCommand(deps),
		newEnvCreateCommand(deps),
		newEnvGetCommand(deps),
		newEnvUpdateCommand(deps),
		newEnvReorderCommand(deps),
	)
	return command
}

func newEnvListCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	command := &cobra.Command{
		Use:   "list",
		Short: "List an application's environments in linear order",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			environments, err := apiClient.ListEnvironments(context.Background(), flags.app)
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.env-list-result.v1",
				"environments":  environments,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	_ = command.MarkFlagRequired("app")
	return command
}

func newEnvCreateCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var name, idempotencyKey string
	command := &cobra.Command{
		Use:   "create",
		Short: "Append one environment (starts with zero keys and zero values)",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("env", flags.environment); err != nil {
				return usageError(err)
			}
			if name == "" {
				return usageError(fmt.Errorf("--name is required"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.CreateEnvironment(context.Background(), flags.app, flags.environment, name, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.env-create-result.v1",
				"replayed":      replayed,
				"result":        result,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "environment slug (required)")
	command.Flags().StringVar(&name, "name", "", "display name (required)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	_ = command.MarkFlagRequired("name")
	return command
}

func newEnvGetCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	command := &cobra.Command{
		Use:   "get",
		Short: "Read one environment",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("env", flags.environment); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			environment, err := apiClient.GetEnvironment(context.Background(), flags.app, flags.environment)
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.env-get-result.v1",
				"environment":   environment,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "environment slug (required)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	return command
}

func newEnvUpdateCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var name, idempotencyKey string
	command := &cobra.Command{
		Use:   "update",
		Short: "Change an environment's display name",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("env", flags.environment); err != nil {
				return usageError(err)
			}
			if name == "" {
				return usageError(fmt.Errorf("--name is required"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.UpdateEnvironment(context.Background(), flags.app, flags.environment, name, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.env-update-result.v1",
				"replayed":      replayed,
				"result":        result,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "environment slug (required)")
	command.Flags().StringVar(&name, "name", "", "new display name (required)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	_ = command.MarkFlagRequired("name")
	return command
}

func newEnvReorderCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var environments, idempotencyKey string
	command := &cobra.Command{
		Use:   "reorder",
		Short: "Set the environment linear order (all slugs, in order)",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			slugs := splitNonEmpty(environments)
			if len(slugs) == 0 {
				return usageError(fmt.Errorf("--envs is required (comma-separated, in order)"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.ReorderEnvironments(context.Background(), flags.app, slugs, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.env-reorder-result.v1",
				"replayed":      replayed,
				"result":        result,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&environments, "envs", "", "comma-separated environment slugs in the new order (required)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("envs")
	return command
}

func newLangCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "lang",
		Short: "Language administration (P7-007)",
		Args:  cobra.NoArgs,
	}
	command.AddCommand(
		newLangListCommand(deps),
		newLangAddCommand(deps),
		newLangReorderCommand(deps),
		newLangSourceCommand(deps),
	)
	return command
}

func newLangListCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	command := &cobra.Command{
		Use:   "list",
		Short: "List an application's ordered languages",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			languages, err := apiClient.ListLanguages(context.Background(), flags.app)
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.lang-list-result.v1",
				"languages":     languages,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	_ = command.MarkFlagRequired("app")
	return command
}

func newLangAddCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var custom bool
	var idempotencyKey string
	command := &cobra.Command{
		Use:   "add",
		Short: "Add one language to the application",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if strings.TrimSpace(flags.locale) == "" {
				return usageError(fmt.Errorf("--locale is required"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.AddLanguage(context.Background(), flags.app, flags.locale, custom, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.lang-add-result.v1",
				"replayed":      replayed,
				"result":        result,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.locale, "locale", "", "locale to add (required)")
	command.Flags().BoolVar(&custom, "custom", false, "the locale is custom (no catalog entry)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("locale")
	return command
}

func newLangReorderCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var locales, idempotencyKey string
	command := &cobra.Command{
		Use:   "reorder",
		Short: "Set the language order (all locales, in order)",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			ordered := splitNonEmpty(locales)
			if len(ordered) == 0 {
				return usageError(fmt.Errorf("--locales is required (comma-separated, in order)"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.ReorderLanguages(context.Background(), flags.app, ordered, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.lang-reorder-result.v1",
				"replayed":      replayed,
				"result":        result,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&locales, "locales", "", "comma-separated locales in the new order (required)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("locales")
	return command
}

func newLangSourceCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var idempotencyKey string
	command := &cobra.Command{
		Use:   "source",
		Short: "Set the application's default source locale",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if strings.TrimSpace(flags.locale) == "" {
				return usageError(fmt.Errorf("--locale is required"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.SetSourceLocale(context.Background(), flags.app, flags.locale, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.lang-source-result.v1",
				"replayed":      replayed,
				"result":        result,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.locale, "locale", "", "new source locale (required)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("locale")
	return command
}

func newNsCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "ns",
		Short: "Namespace administration (P7-007)",
		Args:  cobra.NoArgs,
	}
	command.AddCommand(
		newNsListCommand(deps),
		newNsCreateCommand(deps),
		newNsGetCommand(deps),
		newNsUpdateCommand(deps),
	)
	return command
}

func newNsListCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	command := &cobra.Command{
		Use:   "list",
		Short: "List an application's namespaces",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			namespaces, err := apiClient.ListNamespaces(context.Background(), flags.app)
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.ns-list-result.v1",
				"namespaces":    namespaces,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	_ = command.MarkFlagRequired("app")
	return command
}

func newNsCreateCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var name, idempotencyKey string
	command := &cobra.Command{
		Use:   "create",
		Short: "Create one namespace",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("ns", flags.namespace); err != nil {
				return usageError(err)
			}
			if name == "" {
				return usageError(fmt.Errorf("--name is required"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.CreateNamespace(context.Background(), flags.app, flags.namespace, name, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.ns-create-result.v1",
				"replayed":      replayed,
				"result":        result,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.namespace, "ns", "", "namespace slug (required)")
	command.Flags().StringVar(&name, "name", "", "display name (required)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("ns")
	_ = command.MarkFlagRequired("name")
	return command
}

func newNsGetCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	command := &cobra.Command{
		Use:   "get",
		Short: "Read one namespace",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("ns", flags.namespace); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			namespace, err := apiClient.GetNamespace(context.Background(), flags.app, flags.namespace)
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.ns-get-result.v1",
				"namespace":     namespace,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.namespace, "ns", "", "namespace slug (required)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("ns")
	return command
}

func newNsUpdateCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var name, idempotencyKey string
	command := &cobra.Command{
		Use:   "update",
		Short: "Change a namespace's display name",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("ns", flags.namespace); err != nil {
				return usageError(err)
			}
			if name == "" {
				return usageError(fmt.Errorf("--name is required"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.UpdateNamespace(context.Background(), flags.app, flags.namespace, name, client.MutationOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.ns-update-result.v1",
				"replayed":      replayed,
				"result":        result,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.namespace, "ns", "", "namespace slug (required)")
	command.Flags().StringVar(&name, "name", "", "new display name (required)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("ns")
	_ = command.MarkFlagRequired("name")
	return command
}
