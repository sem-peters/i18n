package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sempeters/i18n/api/client"
)

// Auto-translation commands for i18nctl (P6-012, requirements CLT-003,
// CLT-004, TR-009, API-008). Agents can start jobs idempotently, select
// filters/options, check status, cancel, and list jobs, using ULID keys with
// replay/409/410 handling for start and cancellation.
//
//   i18nctl autotranslate start --app A --env E [--source-locale L]
//       [--target-locales de,fr] [--namespaces ns1,ns2] [--include-empty]
//       [--idempotency-key ULID]
//   i18nctl autotranslate status --app A --job-id ID
//   i18nctl autotranslate cancel --app A --job-id ID [--idempotency-key ULID]
//   i18nctl autotranslate list --app A

func newAutoTranslateCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "autotranslate",
		Short: "Auto-translation job management (P6-012)",
		Args:  cobra.NoArgs,
		Example: `  # Start an auto-translation job (missing values only, the default):
  i18nctl autotranslate start --app shop --env prod --target-locales de,fr

  # Check job status:
  i18nctl autotranslate status --app shop --job-id job_20260124T120000

  # Cancel a queued/running job:
  i18nctl autotranslate cancel --app shop --job-id job_20260124T120000`,
	}
	command.AddCommand(
		newAutoTranslateStartCommand(deps),
		newAutoTranslateStatusCommand(deps),
		newAutoTranslateCancelCommand(deps),
		newAutoTranslateListCommand(deps),
	)
	return command
}

func newAutoTranslateStartCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var sourceLocale string
	var targetLocales string
	var namespaces string
	var includeEmpty bool
	var idempotencyKey string
	command := &cobra.Command{
		Use:   "start",
		Short: "Start an auto-translation job idempotently",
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
			result, err := apiClient.AutoTranslateStart(context.Background(), client.AutoTranslateStartRequest{
				Application:    flags.app,
				Environment:    flags.environment,
				SourceLocale:   sourceLocale,
				TargetLocales:  splitNonEmpty(targetLocales),
				NamespaceSlugs: splitNonEmpty(namespaces),
				IncludeEmpty:   includeEmpty,
				IdempotencyKey: idempotencyKey,
			})
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.autotranslate-start-result.v1",
				"jobId":         result.JobID,
				"state":         result.State,
				"totalPairs":    result.TotalPairs,
				"warnings":      result.Warnings,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "target environment slug (required)")
	command.Flags().StringVar(&sourceLocale, "source-locale", "", "source locale (default: application default source)")
	command.Flags().StringVar(&targetLocales, "target-locales", "", "comma-separated target locales (default: all except source)")
	command.Flags().StringVar(&namespaces, "namespaces", "", "comma-separated namespace slugs (default: all)")
	command.Flags().BoolVar(&includeEmpty, "include-empty", false, "include intentionally empty values (default: missing only, TR-003)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	return command
}

func newAutoTranslateStatusCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var jobID string
	command := &cobra.Command{
		Use:   "status",
		Short: "Read one auto-translation job's state and progress",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if jobID == "" {
				return usageError(fmt.Errorf("--job-id is required"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, err := apiClient.AutoTranslateStatus(context.Background(), flags.app, jobID)
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.autotranslate-status-result.v1",
				"jobId":         result.JobID,
				"state":         result.State,
				"progress":      result.Progress,
				"result":        result.Result,
				"resultExpired": result.ResultExpired,
				"createdAt":     result.CreatedAt,
				"expiresAt":     result.ExpiresAt,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&jobID, "job-id", "", "job identifier (required)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("job-id")
	return command
}

func newAutoTranslateCancelCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var jobID string
	var idempotencyKey string
	command := &cobra.Command{
		Use:   "cancel",
		Short: "Cancel a queued or running auto-translation job",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if jobID == "" {
				return usageError(fmt.Errorf("--job-id is required"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, err := apiClient.AutoTranslateCancel(context.Background(), flags.app, jobID, idempotencyKey)
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.autotranslate-cancel-result.v1",
				"jobId":         result.JobID,
				"state":         result.State,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&jobID, "job-id", "", "job identifier (required)")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("job-id")
	return command
}

func newAutoTranslateListCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	command := &cobra.Command{
		Use:   "list",
		Short: "List auto-translation jobs for an application",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			jobs, err := apiClient.AutoTranslateList(context.Background(), flags.app, false)
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.autotranslate-list-result.v1",
				"jobs":          jobs,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	_ = command.MarkFlagRequired("app")
	return command
}

// splitNonEmpty splits a comma-separated flag value, dropping empty entries.
func splitNonEmpty(value string) []string {
	if value == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
