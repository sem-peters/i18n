package main

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/sempeters/i18n/api/client"
)

// Audit commands for i18nctl (P7-004, requirements AUTH-003, OPS-004,
// CLT-003, CLT-004). Authorized users can filter and paginate audit records
// through the CLI without crossing application or instance scope.
//
//   i18nctl audit list --app A [--after N] [--limit M] [--action PREFIX]
//   i18nctl audit list --instance [--after N] [--limit M] [--action PREFIX]

func newAuditCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "audit",
		Short: "Scoped audit record reading (P7-004)",
		Args:  cobra.NoArgs,
		Example: `  # List audit events for an application:
  i18nctl audit list --app shop

  # Paginate with a cursor and filter by action prefix:
  i18nctl audit list --app shop --after 100 --action translation.

  # Instance-scope audit (instance administrators only):
  i18nctl audit list --instance`,
	}
	command.AddCommand(newAuditListCommand(deps))
	return command
}

func newAuditListCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var instance bool
	var after int64
	var limit int
	var actionPrefix string
	command := &cobra.Command{
		Use:   "list",
		Short: "List audit events within the authorized scope",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if !instance {
				if err := validateSlug("app", flags.app); err != nil {
					return usageError(err)
				}
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			opts := client.AuditListOptions{
				After:        after,
				Limit:        limit,
				ActionPrefix: actionPrefix,
			}
			var result *client.AuditListResult
			if instance {
				result, err = apiClient.AuditListInstance(context.Background(), opts)
			} else {
				result, err = apiClient.AuditListApplication(context.Background(), flags.app, opts)
			}
			if err != nil {
				return err
			}
			return deps.out.writeJSON(map[string]any{
				"schemaVersion": "i18nctl.audit-list-result.v1",
				"events":        result.Events,
				"nextCursor":    result.NextCursor,
			})
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required unless --instance)")
	command.Flags().BoolVar(&instance, "instance", false, "instance-scope audit (instance administrators only)")
	command.Flags().Int64Var(&after, "after", 0, "paginate: only events with sequence > N")
	command.Flags().IntVar(&limit, "limit", 100, "page size (1-500)")
	command.Flags().StringVar(&actionPrefix, "action", "", "filter by action name prefix")
	return command
}

// ensure fmt import is used.
var _ = fmt.Sprintf
