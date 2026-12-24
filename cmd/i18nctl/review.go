package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/sempeters/i18n/api/client"
)

// Review commands for i18nctl (P4-009, requirements CLT-003, CLT-004,
// DFF-004, API-008). Every command maps onto the receipt-bound preview
// family through the public client package:
//
//   i18nctl diff preview --app A --source S --target T [--ns N] [--limit N]
//       [--order asc|desc] [--idempotency-key ULID]
//       [--source-content-revision R --target-content-revision R --structure-revision R]
//                   (PreviewDiff, POST diffs:preview)
//   i18nctl diff review --app A --source S --target T --receipt R [--ns N]
//       [--limit N] [--order asc|desc] [--cursor C] [--all] [--keys] [--export]
//                   (ReviewDiffValues / ReviewDiffKeys / ReviewDiffExport,
//                    GET diffs:preview/values|keys|export)
//   i18nctl copy-previous preview --app A --env E [--limit N] [--order asc|desc]
//       [--cursor C] [--receipt R] [--all] [--idempotency-key ULID]
//       [--source-content-revision R --target-content-revision R --structure-revision R]
//                   (PreviewPreviousCopy, POST copy-previous:preview)
//   i18nctl copy-previous apply --app A --env E --receipt R
//       --source-content-revision R --target-content-revision R
//       --structure-revision R --change-set-hash H [--idempotency-key ULID]
//       [--refresh-snapshot FILE] [--if-none-match ETAG]
//                   (ApplyPreviousCopy, POST copy-previous:apply)
//   i18nctl exact-replace preview --app A --env E (--file PATH | --stdin)
//       [--format canonical-json|canonical-ndjson] [--limit N] [--order asc|desc]
//       [--cursor C] [--receipt R] [--all] [--idempotency-key ULID]
//                   (PreviewExactReplace, POST exact-replace:preview)
//   i18nctl exact-replace apply --app A --env E --receipt R (--file PATH | --stdin)
//       [--format canonical-json|canonical-ndjson] [--idempotency-key ULID]
//       [--refresh-snapshot FILE] [--if-none-match ETAG]
//                   (ApplyExactReplace, POST exact-replace:apply)
//
// Design rulings (recorded in ADR-0058):
//   - Never bypass review: every apply REQUIRES --receipt, validated against
//     the ADR-0016 token grammar client-side before any network call; an
//     apply without a receipt is a usage error (exit 2).
//   - The declared review basis comes from the three revision flags (all or
//     none) or — when absent — from a FRESH environments read
//     (ListEnvironments), mirroring the SPA's freshEnvironments rule: a fresh
//     review after an apply declares the current basis, never a cached one.
//   - Copy/exact-replace cursor continuations re-POST the preview with the
//     cursor, the receipt, and a FRESH ULID key (generated when
//     --idempotency-key is omitted) and adopt the re-issued receipt of each
//     response; --all follows every continuation automatically and prints the
//     collected document carrying the FINAL receipt.
//   - Diff inspection uses the receipt-bound GET review routes (the receipt
//     is unchanged across pages — the checks are read-only).
//   - Replayed previews print the cli-preview-replay wrapper (a replay never
//     carries the receipt token — receiptRedacted); replayed applies print
//     the existing cli-mutation-replay wrapper.
//   - Post-apply snapshot refresh: --refresh-snapshot FILE performs the
//     P3-001 conditional GET (If-None-Match when --if-none-match holds an
//     ETag, unconditional otherwise); 304 prints "unchanged" and leaves the
//     file untouched, 200 atomically replaces the file and prints "updated".

// maxExactReplaceInputBytes bounds one exact-replace desired-state input
// read from a file or stdin at 64 MiB + 1 — the normative wire ceiling
// (translations.MaxExactReplaceBodyBytes) plus one byte so an over-limit
// input is detected rather than silently truncated.
const maxExactReplaceInputBytes = 64<<20 + 1

// maxDiffPageSize mirrors the server's registered page-size cap
// (translations.MaxDiffPageSize).
const maxDiffPageSize = 1000

// reviewFlags carries the shared flags of the review commands.
type reviewFlags struct {
	app              string
	source           string
	target           string
	environment      string
	namespace        string
	limit            int
	order            string
	cursor           string
	receipt          string
	idempotencyKey   string
	sourceContentRev string
	targetContentRev string
	structureRev     string
	changeSetHash    string
	all              bool
	keys             bool
	exportDoc        bool
	file             string
	stdin            bool
	format           string
	refreshSnapshot  string
	ifNoneMatch      string
}

// addBasisFlags registers the three declared-basis revision flags. They are
// all-or-none: a partial set is a usage error.
func addBasisFlags(command *cobra.Command, flags *reviewFlags) {
	command.Flags().StringVar(&flags.sourceContentRev, "source-content-revision", "", "declared source content revision (all three basis flags or none; default: fresh read)")
	command.Flags().StringVar(&flags.targetContentRev, "target-content-revision", "", "declared target content revision (all three basis flags or none; default: fresh read)")
	command.Flags().StringVar(&flags.structureRev, "structure-revision", "", "declared application structure revision (all three basis flags or none; default: fresh read)")
}

// addPreviewFlags registers the closed preview query flags.
func addPreviewFlags(command *cobra.Command, flags *reviewFlags) {
	command.Flags().IntVar(&flags.limit, "limit", 0, "page size (0 = server default, max 1000)")
	command.Flags().StringVar(&flags.order, "order", "", "page order: asc or desc (default: server default asc)")
	command.Flags().StringVar(&flags.cursor, "cursor", "", "opaque continuation cursor from a previous response")
	command.Flags().StringVar(&flags.receipt, "receipt", "", "X-I18N-Receipt capability of the review session (required on continuations)")
	command.Flags().StringVar(&flags.idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted; continuations always need a fresh key)")
}

// basisFlagsSet reports how many of the three basis flags were explicitly set.
func (f *reviewFlags) basisFlagsSet(command *cobra.Command) int {
	count := 0
	for _, name := range []string{"source-content-revision", "target-content-revision", "structure-revision"} {
		if command.Flags().Changed(name) {
			count++
		}
	}
	return count
}

// validateBasisFlags enforces the all-or-none rule and the registered
// revision shape client-side.
func (f *reviewFlags) validateBasisFlags(command *cobra.Command) error {
	set := f.basisFlagsSet(command)
	if set != 0 && set != 3 {
		return usageError(fmt.Errorf("--source-content-revision, --target-content-revision, and --structure-revision must be given together (all three or none)"))
	}
	if set == 3 {
		for name, revision := range map[string]string{
			"source-content-revision": f.sourceContentRev,
			"target-content-revision": f.targetContentRev,
			"structure-revision":      f.structureRev,
		} {
			if !client.ValidRevision(revision) {
				return usageError(fmt.Errorf("--%s must be a decimal revision string of at most 20 bytes", name))
			}
		}
	}
	return nil
}

// validatePreviewQueryFlags validates the closed preview query flags
// client-side.
func (f *reviewFlags) validatePreviewQueryFlags() error {
	if f.limit < 0 || f.limit > maxDiffPageSize {
		return usageError(fmt.Errorf("--limit must be between 0 and %d", maxDiffPageSize))
	}
	if f.order != "" && f.order != "asc" && f.order != "desc" {
		return usageError(fmt.Errorf("invalid --order %q: must be asc or desc", f.order))
	}
	if f.receipt != "" && !client.ValidReceiptToken(f.receipt) {
		return usageError(fmt.Errorf("--receipt must match the r1_ token grammar (^r1_[A-Za-z0-9_-]{43}$)"))
	}
	return nil
}

// previewQuery builds the client PreviewQuery from the flags.
func (f *reviewFlags) previewQuery(command *cobra.Command) client.PreviewQuery {
	query := client.PreviewQuery{Order: f.order, Cursor: f.cursor}
	if command.Flags().Changed("limit") {
		limit := f.limit
		query.Limit = &limit
	}
	return query
}

// requireReceipt validates the REQUIRED --receipt flag of an apply command
// client-side: an apply without a receipt never reaches the network (DFF-004:
// never bypass review).
func (f *reviewFlags) requireReceipt() error {
	if f.receipt == "" {
		return usageError(fmt.Errorf("--receipt is required: an apply needs the X-I18N-Receipt capability the preview issued; run the preview command first"))
	}
	if !client.ValidReceiptToken(f.receipt) {
		return usageError(fmt.Errorf("--receipt must match the r1_ token grammar (^r1_[A-Za-z0-9_-]{43}$)"))
	}
	return nil
}

// resolveDiffBasis resolves the declared review basis of a diff preview: the
// explicit flags when all three are set, otherwise a FRESH environments read
// (the SPA's freshEnvironments rule — a fresh review declares the current
// basis, never a cached one).
func resolveDiffBasis(ctx context.Context, apiClient *client.Client, flags *reviewFlags, command *cobra.Command) (sourceRevision, targetRevision, structureRevision string, err error) {
	if flags.basisFlagsSet(command) == 3 {
		return flags.sourceContentRev, flags.targetContentRev, flags.structureRev, nil
	}
	environments, err := apiClient.ListEnvironments(ctx, flags.app)
	if err != nil {
		return "", "", "", err
	}
	source := client.FindEnvironment(environments, flags.source)
	if source == nil {
		return "", "", "", &client.Error{Status: 404, Code: client.CodeResourceNotFound, Message: "the source environment was not found in the application"}
	}
	target := client.FindEnvironment(environments, flags.target)
	if target == nil {
		return "", "", "", &client.Error{Status: 404, Code: client.CodeResourceNotFound, Message: "the target environment was not found in the application"}
	}
	return source.ContentRevision, target.ContentRevision, target.StructureRevision, nil
}

// resolveCopyBasis resolves the declared review basis of a copy preview: the
// explicit flags when all three are set, otherwise a fresh environments read
// resolving the DFF-003 immediate predecessor by position. A target without a
// predecessor mirrors the server's registered 400 answer; a missing target
// mirrors its 404.
func resolveCopyBasis(ctx context.Context, apiClient *client.Client, flags *reviewFlags, command *cobra.Command) (sourceRevision, targetRevision, structureRevision string, err error) {
	if flags.basisFlagsSet(command) == 3 {
		return flags.sourceContentRev, flags.targetContentRev, flags.structureRev, nil
	}
	environments, err := apiClient.ListEnvironments(ctx, flags.app)
	if err != nil {
		return "", "", "", err
	}
	target := client.FindEnvironment(environments, flags.environment)
	if target == nil {
		return "", "", "", &client.Error{Status: 404, Code: client.CodeResourceNotFound, Message: "the target environment was not found in the application"}
	}
	predecessor := client.ImmediatePredecessor(environments, flags.environment)
	if predecessor == nil {
		// Mirrors the server's registered answer for a first-environment
		// target (400 validation_failed) so the exit code agrees with the
		// wire behavior (exit 8).
		return "", "", "", &client.Error{Status: 400, Code: client.CodeValidationFailed, Message: "the target environment is the first environment of the application and has no immediate predecessor to copy from"}
	}
	return predecessor.ContentRevision, target.ContentRevision, target.StructureRevision, nil
}

// newDiffCommand builds the "diff" parent command with its preview and
// review subcommands.
func newDiffCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "diff",
		Short: "Receipt-bound directional diff review (preview and inspect)",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := command.Help(); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not write the help text", err)
			}
			return nil
		},
	}
	command.AddCommand(newDiffPreviewCommand(deps), newDiffReviewCommand(deps))
	return command
}

func newDiffPreviewCommand(deps *commandDeps) *cobra.Command {
	var flags reviewFlags
	command := &cobra.Command{
		Use:   "preview",
		Short: "Issue a receipt-bound diff preview session (first page + receipt)",
		Args:  cobra.NoArgs,
		Example: `  # Preview the dev -> prod diff (the basis is read fresh):
  i18nctl diff preview --app shop --source dev --target prod

  # Preview one namespace with an explicit page size and basis:
  i18nctl diff preview --app shop --source dev --target prod --ns checkout \
    --limit 50 --source-content-revision 3 --target-content-revision 5 --structure-revision 2`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("source", flags.source); err != nil {
				return usageError(err)
			}
			if err := validateSlug("target", flags.target); err != nil {
				return usageError(err)
			}
			if flags.source == flags.target {
				return usageError(fmt.Errorf("--source and --target must be distinct"))
			}
			if flags.namespace != "" {
				if err := validateSlug("ns", flags.namespace); err != nil {
					return usageError(err)
				}
			}
			if err := flags.validatePreviewQueryFlags(); err != nil {
				return err
			}
			if err := flags.validateBasisFlags(command); err != nil {
				return err
			}
			if flags.cursor != "" {
				return usageError(fmt.Errorf("diff preview issues the first page only; inspect further pages with 'i18nctl diff review --cursor'"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			ctx := command.Context()
			sourceRevision, targetRevision, structureRevision, err := resolveDiffBasis(ctx, apiClient, &flags, command)
			if err != nil {
				return err
			}
			result, err := apiClient.PreviewDiff(ctx, flags.app, client.DiffPreviewRequest{
				SourceEnvironmentSlug: flags.source,
				TargetEnvironmentSlug: flags.target,
				SourceContentRevision: sourceRevision,
				TargetContentRevision: targetRevision,
				StructureRevision:     structureRevision,
				NamespaceSlug:         flags.namespace,
			}, flags.previewQuery(command), client.PreviewOptions{IdempotencyKey: flags.idempotencyKey})
			if err != nil {
				return err
			}
			return deps.writePreviewResult(result)
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.source, "source", "", "source environment slug (required)")
	command.Flags().StringVar(&flags.target, "target", "", "target environment slug (required)")
	command.Flags().StringVar(&flags.namespace, "ns", "", "namespace slug filter (omit for the whole-application diff)")
	addPreviewFlags(command, &flags)
	addBasisFlags(command, &flags)
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("source")
	_ = command.MarkFlagRequired("target")
	return command
}

func newDiffReviewCommand(deps *commandDeps) *cobra.Command {
	var flags reviewFlags
	command := &cobra.Command{
		Use:         "review",
		Short:       "Inspect a diff review session through the receipt-bound review routes",
		Args:        cobra.NoArgs,
		Annotations: map[string]string{annotationNDJSON: "true"},
		Example: `  # One page of value-level details:
  i18nctl diff review --app shop --source dev --target prod --receipt r1_...

  # Every page of value details as NDJSON (one detail per line + cursor trailer):
  i18nctl diff review --app shop --source dev --target prod --receipt r1_... --all --output ndjson

  # The key summaries or the full export document:
  i18nctl diff review --app shop --source dev --target prod --receipt r1_... --keys
  i18nctl diff review --app shop --source dev --target prod --receipt r1_... --export`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("source", flags.source); err != nil {
				return usageError(err)
			}
			if err := validateSlug("target", flags.target); err != nil {
				return usageError(err)
			}
			if flags.source == flags.target {
				return usageError(fmt.Errorf("--source and --target must be distinct"))
			}
			if flags.namespace != "" {
				if err := validateSlug("ns", flags.namespace); err != nil {
					return usageError(err)
				}
			}
			if err := flags.requireReceipt(); err != nil {
				return err
			}
			if err := flags.validatePreviewQueryFlags(); err != nil {
				return err
			}
			if flags.keys && flags.exportDoc {
				return usageError(fmt.Errorf("--keys and --export are mutually exclusive"))
			}
			if deps.out.format == outputNDJSON && (flags.keys || flags.exportDoc) {
				return usageError(fmt.Errorf("--output ndjson is supported on the value-details inspection only (not --keys or --export)"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			ctx := command.Context()
			query := client.ReviewQuery{
				Source:        flags.source,
				Target:        flags.target,
				NamespaceSlug: flags.namespace,
				Cursor:        flags.cursor,
				Order:         flags.order,
				Paged:         true,
			}
			if command.Flags().Changed("limit") {
				limit := flags.limit
				query.Limit = &limit
			}
			switch {
			case flags.exportDoc:
				if flags.all || flags.cursor != "" || query.Limit != nil || flags.order != "" {
					return usageError(fmt.Errorf("--export accepts only --source, --target, --ns, and --receipt"))
				}
				document, err := apiClient.ReviewDiffExport(ctx, flags.app, query, flags.receipt)
				if err != nil {
					return err
				}
				return deps.out.writeJSON(document)
			case flags.keys:
				return deps.runDiffReviewKeys(ctx, apiClient, &flags, query)
			default:
				return deps.runDiffReviewValues(ctx, apiClient, &flags, query)
			}
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.source, "source", "", "source environment slug (required)")
	command.Flags().StringVar(&flags.target, "target", "", "target environment slug (required)")
	command.Flags().StringVar(&flags.namespace, "ns", "", "namespace slug filter (omit for the whole-application review)")
	command.Flags().BoolVar(&flags.keys, "keys", false, "inspect the key-level summaries instead of the value details")
	command.Flags().BoolVar(&flags.exportDoc, "export", false, "load the receipt-bound full export document")
	command.Flags().BoolVar(&flags.all, "all", false, "follow cursor pagination until exhaustion")
	command.Flags().IntVar(&flags.limit, "limit", 0, "page size (0 = server default, max 1000)")
	command.Flags().StringVar(&flags.order, "order", "", "page order: asc or desc (default: server default asc)")
	command.Flags().StringVar(&flags.cursor, "cursor", "", "opaque continuation cursor from a previous response")
	command.Flags().StringVar(&flags.receipt, "receipt", "", "X-I18N-Receipt capability of the review session (required)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("source")
	_ = command.MarkFlagRequired("target")
	_ = command.MarkFlagRequired("receipt")
	return command
}

// runDiffReviewValues runs the value-details inspection of a diff review
// session, following cursors automatically when --all is set.
func (d *commandDeps) runDiffReviewValues(ctx context.Context, apiClient *client.Client, flags *reviewFlags, query client.ReviewQuery) error {
	if !flags.all {
		page, err := apiClient.ReviewDiffValues(ctx, flags.app, query, flags.receipt)
		if err != nil {
			return err
		}
		if d.out.format == outputNDJSON {
			return client.WriteDetailNDJSON(d.out.stdout, page.Items, page.NextCursor)
		}
		return d.out.writeJSON(page)
	}
	// --all: walk every page, collecting the details. The receipt is
	// unchanged across pages (the review checks are read-only).
	var all []client.DiffDetail
	seen := map[string]bool{}
	cursor := query.Cursor
	pages := 0
	for {
		pageQuery := query
		pageQuery.Cursor = cursor
		page, err := apiClient.ReviewDiffValues(ctx, flags.app, pageQuery, flags.receipt)
		if err != nil {
			return err
		}
		pages++
		all = append(all, page.Items...)
		if page.NextCursor == nil || *page.NextCursor == "" {
			if d.out.format == outputNDJSON {
				return client.WriteDetailNDJSON(d.out.stdout, all, nil)
			}
			return d.out.writeJSON(map[string]any{
				"schemaVersion": 1,
				"kind":          "cli-diff-review",
				"receipt":       flags.receipt,
				"pages":         pages,
				"items":         all,
				"nextCursor":    nil,
			})
		}
		if seen[*page.NextCursor] {
			return client.NewLocalError(client.CodeLocalInvalidResponse, "the server returned a repeated pagination cursor", nil)
		}
		seen[*page.NextCursor] = true
		cursor = *page.NextCursor
	}
}

// runDiffReviewKeys runs the key-summaries inspection of a diff review
// session, following cursors automatically when --all is set.
func (d *commandDeps) runDiffReviewKeys(ctx context.Context, apiClient *client.Client, flags *reviewFlags, query client.ReviewQuery) error {
	if !flags.all {
		page, err := apiClient.ReviewDiffKeys(ctx, flags.app, query, flags.receipt)
		if err != nil {
			return err
		}
		return d.out.writeJSON(page)
	}
	var all []client.ReviewKeySummary
	seen := map[string]bool{}
	cursor := query.Cursor
	pages := 0
	for {
		pageQuery := query
		pageQuery.Cursor = cursor
		page, err := apiClient.ReviewDiffKeys(ctx, flags.app, pageQuery, flags.receipt)
		if err != nil {
			return err
		}
		pages++
		all = append(all, page.Items...)
		if page.NextCursor == nil || *page.NextCursor == "" {
			return d.out.writeJSON(map[string]any{
				"schemaVersion": 1,
				"kind":          "cli-diff-review",
				"receipt":       flags.receipt,
				"pages":         pages,
				"items":         all,
				"nextCursor":    nil,
			})
		}
		if seen[*page.NextCursor] {
			return client.NewLocalError(client.CodeLocalInvalidResponse, "the server returned a repeated pagination cursor", nil)
		}
		seen[*page.NextCursor] = true
		cursor = *page.NextCursor
	}
}

// newCopyPreviousCommand builds the "copy-previous" parent command with its
// preview and apply subcommands.
func newCopyPreviousCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "copy-previous",
		Short: "Receipt-bound immediate-predecessor copy review (preview and apply)",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := command.Help(); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not write the help text", err)
			}
			return nil
		},
	}
	command.AddCommand(newCopyPreviousPreviewCommand(deps), newCopyPreviousApplyCommand(deps))
	return command
}

func newCopyPreviousPreviewCommand(deps *commandDeps) *cobra.Command {
	var flags reviewFlags
	command := &cobra.Command{
		Use:   "preview",
		Short: "Issue a receipt-bound copy preview session (first page, continuation, or --all walk)",
		Args:  cobra.NoArgs,
		Example: `  # Preview the copy of prod from its immediate predecessor (basis read fresh):
  i18nctl copy-previous preview --app shop --env prod

  # Continue to the next page (the response re-issues the receipt — adopt it):
  i18nctl copy-previous preview --app shop --env prod --cursor CURSOR --receipt r1_...

  # Walk every page automatically; the collected document carries the final receipt:
  i18nctl copy-previous preview --app shop --env prod --all`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("env", flags.environment); err != nil {
				return usageError(err)
			}
			if err := flags.validatePreviewQueryFlags(); err != nil {
				return err
			}
			if err := flags.validateBasisFlags(command); err != nil {
				return err
			}
			if flags.cursor != "" && flags.receipt == "" {
				return usageError(fmt.Errorf("a cursor continuation requires --receipt (the review session capability)"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			ctx := command.Context()
			sourceRevision, targetRevision, structureRevision, err := resolveCopyBasis(ctx, apiClient, &flags, command)
			if err != nil {
				return err
			}
			body := client.CopyPreviewRequest{
				SourceContentRevision: sourceRevision,
				TargetContentRevision: targetRevision,
				StructureRevision:     structureRevision,
			}
			if !flags.all {
				result, err := apiClient.PreviewPreviousCopy(ctx, flags.app, flags.environment, body, flags.previewQuery(command), client.PreviewOptions{
					IdempotencyKey: flags.idempotencyKey,
					Receipt:        flags.receipt,
				})
				if err != nil {
					return err
				}
				return deps.writePreviewResult(result)
			}
			return deps.runCopyPreviewAll(ctx, apiClient, &flags, body, command)
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "target environment slug (required; the source is its immediate predecessor)")
	command.Flags().BoolVar(&flags.all, "all", false, "follow every cursor continuation automatically and print the collected document")
	addPreviewFlags(command, &flags)
	addBasisFlags(command, &flags)
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	return command
}

// runCopyPreviewAll walks every copy-preview continuation automatically. Each
// continuation carries the cursor, the current receipt, and a FRESH ULID key
// (generated per page — reusing the issuance key would be a payload-mismatch
// 409 because the query differs), and adopts the re-issued receipt of each
// response. The collected document carries the FINAL receipt for the apply.
func (d *commandDeps) runCopyPreviewAll(ctx context.Context, apiClient *client.Client, flags *reviewFlags, body client.CopyPreviewRequest, command *cobra.Command) error {
	query := flags.previewQuery(command)
	receipt := flags.receipt
	var all []client.DiffDetail
	var first *client.PreviewDocument
	seen := map[string]bool{}
	cursor := query.Cursor
	pages := 0
	for {
		pageQuery := query
		pageQuery.Cursor = cursor
		// A continuation always needs a fresh key: the caller-supplied key
		// applies to the first request only.
		key := ""
		if pages == 0 {
			key = flags.idempotencyKey
		}
		result, err := apiClient.PreviewPreviousCopy(ctx, flags.app, flags.environment, body, pageQuery, client.PreviewOptions{IdempotencyKey: key, Receipt: receipt})
		if err != nil {
			return err
		}
		if result.Replayed || result.Document == nil {
			return client.NewLocalError(client.CodeLocalInvalidResponse, "a preview replay carries no receipt token; issue a fresh preview with a fresh key to continue the walk", nil)
		}
		document := result.Document
		if first == nil {
			first = document
		}
		pages++
		all = append(all, document.Details...)
		receipt = document.Receipt
		if document.NextCursor == nil || *document.NextCursor == "" {
			return d.out.writeJSON(map[string]any{
				"schemaVersion":         1,
				"kind":                  "cli-preview-collection",
				"flow":                  "copy-previous",
				"receipt":               receipt,
				"expiresAt":             document.ExpiresAt,
				"pages":                 pages,
				"summary":               first.Summary,
				"details":               all,
				"sourceContentRevision": first.SourceContentRevision,
				"targetContentRevision": first.TargetContentRevision,
				"structureRevision":     first.StructureRevision,
				"changeSetHash":         first.ChangeSetHash,
			})
		}
		if seen[*document.NextCursor] {
			return client.NewLocalError(client.CodeLocalInvalidResponse, "the server returned a repeated pagination cursor", nil)
		}
		seen[*document.NextCursor] = true
		cursor = *document.NextCursor
	}
}

func newCopyPreviousApplyCommand(deps *commandDeps) *cobra.Command {
	var flags reviewFlags
	command := &cobra.Command{
		Use:   "apply",
		Short: "Apply a reviewed copy session (requires the preview's receipt — never bypasses review)",
		Args:  cobra.NoArgs,
		Example: `  # Apply the reviewed copy (all body fields come from the preview output):
  i18nctl copy-previous apply --app shop --env prod --receipt r1_... \
    --source-content-revision 3 --target-content-revision 5 \
    --structure-revision 2 --change-set-hash sha256:...

  # Apply and refresh the held snapshot afterwards (304 = unchanged, 200 = updated):
  i18nctl copy-previous apply --app shop --env prod --receipt r1_... \
    --source-content-revision 3 --target-content-revision 5 \
    --structure-revision 2 --change-set-hash sha256:... \
    --refresh-snapshot snapshot.json --if-none-match '"v1-..."'`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("env", flags.environment); err != nil {
				return usageError(err)
			}
			if err := flags.requireReceipt(); err != nil {
				return err
			}
			for name, revision := range map[string]string{
				"source-content-revision": flags.sourceContentRev,
				"target-content-revision": flags.targetContentRev,
				"structure-revision":      flags.structureRev,
			} {
				if !client.ValidRevision(revision) {
					return usageError(fmt.Errorf("--%s is required and must be a decimal revision string of at most 20 bytes (copy it from the preview output)", name))
				}
			}
			if !client.ValidSha256Digest(flags.changeSetHash) {
				return usageError(fmt.Errorf("--change-set-hash is required and must match the sha256:<64 lowercase hex> shape (copy it from the preview output)"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			ctx := command.Context()
			result, replayed, err := apiClient.ApplyPreviousCopy(ctx, flags.app, flags.environment, client.CopyApplyRequest{
				SourceContentRevision: flags.sourceContentRev,
				TargetContentRevision: flags.targetContentRev,
				StructureRevision:     flags.structureRev,
				ChangeSetHash:         flags.changeSetHash,
			}, client.ApplyOptions{Receipt: flags.receipt, IdempotencyKey: flags.idempotencyKey})
			if err != nil {
				return applyGuidance(err)
			}
			return deps.writeApplyResult(result, replayed, &flags, apiClient, ctx, flags.environment)
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "target environment slug (required)")
	command.Flags().StringVar(&flags.receipt, "receipt", "", "X-I18N-Receipt capability the preview issued (required)")
	command.Flags().StringVar(&flags.sourceContentRev, "source-content-revision", "", "source content revision from the preview output (required)")
	command.Flags().StringVar(&flags.targetContentRev, "target-content-revision", "", "target content revision from the preview output (required)")
	command.Flags().StringVar(&flags.structureRev, "structure-revision", "", "structure revision from the preview output (required)")
	command.Flags().StringVar(&flags.changeSetHash, "change-set-hash", "", "change-set hash from the preview output (required)")
	command.Flags().StringVar(&flags.idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	addRefreshFlags(command, &flags)
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	_ = command.MarkFlagRequired("receipt")
	return command
}

// newExactReplaceCommand builds the "exact-replace" parent command with its
// preview and apply subcommands.
func newExactReplaceCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "exact-replace",
		Short: "Receipt-bound complete desired-state replace review (preview and apply)",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := command.Help(); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not write the help text", err)
			}
			return nil
		},
	}
	command.AddCommand(newExactReplacePreviewCommand(deps), newExactReplaceApplyCommand(deps))
	return command
}

// readDesiredStateInput reads the exact-replace desired-state payload from
// --file or --stdin (mutually exclusive, exactly one required), bounded at
// the normative 64 MiB wire ceiling + 1 byte.
func readDesiredStateInput(command *cobra.Command, flags *reviewFlags) ([]byte, string, error) {
	fileSet := command.Flags().Changed("file")
	if fileSet && flags.stdin {
		return nil, "", usageError(fmt.Errorf("--file and --stdin are mutually exclusive"))
	}
	if !fileSet && !flags.stdin {
		return nil, "", usageError(fmt.Errorf("one of --file or --stdin is required"))
	}
	contentType, err := parseUpsertContentType(flags.format)
	if err != nil {
		return nil, "", usageError(err)
	}
	var body []byte
	if flags.stdin {
		body, err = io.ReadAll(io.LimitReader(command.InOrStdin(), maxExactReplaceInputBytes))
		if err != nil {
			return nil, "", client.NewLocalError(client.CodeLocalInvalidArgument, "could not read the desired-state payload from stdin", err)
		}
	} else {
		fileHandle, openErr := os.Open(flags.file)
		if openErr != nil {
			return nil, "", client.NewLocalError(client.CodeLocalInvalidArgument, "could not open the desired-state file", openErr)
		}
		body, err = io.ReadAll(io.LimitReader(fileHandle, maxExactReplaceInputBytes))
		closeErr := fileHandle.Close()
		if err != nil {
			return nil, "", client.NewLocalError(client.CodeLocalInvalidArgument, "could not read the desired-state file", err)
		}
		if closeErr != nil {
			return nil, "", client.NewLocalError(client.CodeLocalInvalidArgument, "could not close the desired-state file", closeErr)
		}
	}
	if len(body) == 0 {
		return nil, "", usageError(fmt.Errorf("the desired-state payload is empty"))
	}
	if int64(len(body)) > maxExactReplaceInputBytes-1 {
		return nil, "", usageError(fmt.Errorf("the desired-state payload exceeds the %d-byte wire limit", maxExactReplaceInputBytes-1))
	}
	return body, contentType, nil
}

func newExactReplacePreviewCommand(deps *commandDeps) *cobra.Command {
	var flags reviewFlags
	command := &cobra.Command{
		Use:   "preview",
		Short: "Issue a receipt-bound exact-replace preview over a complete desired-state payload",
		Args:  cobra.NoArgs,
		Example: `  # Preview a complete canonical desired-state document from a file:
  i18nctl exact-replace preview --app shop --env prod --file desired.json

  # Preview a canonical NDJSON desired state from stdin:
  i18nctl exact-replace preview --app shop --env prod --stdin --format canonical-ndjson < desired.ndjson

  # Continue to the next page (re-send the SAME bytes; the response re-issues the receipt):
  i18nctl exact-replace preview --app shop --env prod --file desired.json --cursor CURSOR --receipt r1_...`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("env", flags.environment); err != nil {
				return usageError(err)
			}
			if err := flags.validatePreviewQueryFlags(); err != nil {
				return err
			}
			if flags.cursor != "" && flags.receipt == "" {
				return usageError(fmt.Errorf("a cursor continuation requires --receipt (the review session capability)"))
			}
			body, contentType, err := readDesiredStateInput(command, &flags)
			if err != nil {
				return err
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			ctx := command.Context()
			if !flags.all {
				result, err := apiClient.PreviewExactReplace(ctx, flags.app, flags.environment, body, contentType, flags.previewQuery(command), client.PreviewOptions{
					IdempotencyKey: flags.idempotencyKey,
					Receipt:        flags.receipt,
				})
				if err != nil {
					return err
				}
				return deps.writePreviewResult(result)
			}
			return deps.runExactReplacePreviewAll(ctx, apiClient, &flags, body, contentType, command)
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "target environment slug (required)")
	command.Flags().StringVar(&flags.file, "file", "", "read the complete canonical desired-state payload from this file")
	command.Flags().BoolVar(&flags.stdin, "stdin", false, "read the complete canonical desired-state payload from stdin")
	command.Flags().StringVar(&flags.format, "format", "canonical-json", "payload format: canonical-json or canonical-ndjson")
	command.Flags().BoolVar(&flags.all, "all", false, "follow every cursor continuation automatically and print the collected document")
	addPreviewFlags(command, &flags)
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	return command
}

// runExactReplacePreviewAll walks every exact-replace continuation
// automatically, re-sending the EXACT same desired-state bytes with the
// cursor, the current receipt, and a fresh ULID key per page, adopting the
// re-issued receipt of each response.
func (d *commandDeps) runExactReplacePreviewAll(ctx context.Context, apiClient *client.Client, flags *reviewFlags, body []byte, contentType string, command *cobra.Command) error {
	query := flags.previewQuery(command)
	receipt := flags.receipt
	var all []client.DiffDetail
	var first *client.PreviewDocument
	seen := map[string]bool{}
	cursor := query.Cursor
	pages := 0
	for {
		pageQuery := query
		pageQuery.Cursor = cursor
		key := ""
		if pages == 0 {
			key = flags.idempotencyKey
		}
		result, err := apiClient.PreviewExactReplace(ctx, flags.app, flags.environment, body, contentType, pageQuery, client.PreviewOptions{IdempotencyKey: key, Receipt: receipt})
		if err != nil {
			return err
		}
		if result.Replayed || result.Document == nil {
			return client.NewLocalError(client.CodeLocalInvalidResponse, "a preview replay carries no receipt token; issue a fresh preview with a fresh key to continue the walk", nil)
		}
		document := result.Document
		if first == nil {
			first = document
		}
		pages++
		all = append(all, document.Details...)
		receipt = document.Receipt
		if document.NextCursor == nil || *document.NextCursor == "" {
			return d.out.writeJSON(map[string]any{
				"schemaVersion":         1,
				"kind":                  "cli-preview-collection",
				"flow":                  "exact-replace",
				"receipt":               receipt,
				"expiresAt":             document.ExpiresAt,
				"pages":                 pages,
				"summary":               first.Summary,
				"details":               all,
				"targetContentRevision": first.TargetContentRevision,
				"structureRevision":     first.StructureRevision,
				"desiredPayloadHash":    first.DesiredPayloadHash,
				"changeSetHash":         first.ChangeSetHash,
			})
		}
		if seen[*document.NextCursor] {
			return client.NewLocalError(client.CodeLocalInvalidResponse, "the server returned a repeated pagination cursor", nil)
		}
		seen[*document.NextCursor] = true
		cursor = *document.NextCursor
	}
}

func newExactReplaceApplyCommand(deps *commandDeps) *cobra.Command {
	var flags reviewFlags
	command := &cobra.Command{
		Use:   "apply",
		Short: "Apply a reviewed exact-replace session (requires the preview's receipt and the exact same payload bytes)",
		Args:  cobra.NoArgs,
		Example: `  # Apply the reviewed desired state (the SAME bytes the preview was issued over):
  i18nctl exact-replace apply --app shop --env prod --receipt r1_... --file desired.json

  # Apply from stdin and refresh the held snapshot afterwards:
  i18nctl exact-replace apply --app shop --env prod --receipt r1_... --stdin \
    --refresh-snapshot snapshot.json --if-none-match '"v1-..."' < desired.json`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("env", flags.environment); err != nil {
				return usageError(err)
			}
			if err := flags.requireReceipt(); err != nil {
				return err
			}
			body, contentType, err := readDesiredStateInput(command, &flags)
			if err != nil {
				return err
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			ctx := command.Context()
			result, replayed, err := apiClient.ApplyExactReplace(ctx, flags.app, flags.environment, body, contentType, client.ApplyOptions{Receipt: flags.receipt, IdempotencyKey: flags.idempotencyKey})
			if err != nil {
				return applyGuidance(err)
			}
			return deps.writeApplyResult(result, replayed, &flags, apiClient, ctx, flags.environment)
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "target environment slug (required)")
	command.Flags().StringVar(&flags.receipt, "receipt", "", "X-I18N-Receipt capability the preview issued (required)")
	command.Flags().StringVar(&flags.file, "file", "", "read the complete canonical desired-state payload from this file (the exact preview bytes)")
	command.Flags().BoolVar(&flags.stdin, "stdin", false, "read the complete canonical desired-state payload from stdin (the exact preview bytes)")
	command.Flags().StringVar(&flags.format, "format", "canonical-json", "payload format: canonical-json or canonical-ndjson")
	command.Flags().StringVar(&flags.idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	addRefreshFlags(command, &flags)
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	_ = command.MarkFlagRequired("receipt")
	return command
}

// addRefreshFlags registers the post-apply snapshot refresh flags.
func addRefreshFlags(command *cobra.Command, flags *reviewFlags) {
	command.Flags().StringVar(&flags.refreshSnapshot, "refresh-snapshot", "", "after a successful apply, refresh this held snapshot file through the P3-001 conditional GET")
	command.Flags().StringVar(&flags.ifNoneMatch, "if-none-match", "", "the held snapshot ETag for the conditional refresh (If-None-Match); omit for an unconditional GET")
}

// writePreviewResult renders one classified preview outcome. A first
// execution prints the preview document verbatim (its kind field identifies
// the flow); a replay prints the cli-preview-replay wrapper — a replay never
// carries the receipt token (receiptRedacted), so the agent must issue a
// fresh preview with a fresh key to recover the review session.
func (d *commandDeps) writePreviewResult(result *client.PreviewResult) error {
	if result.Replayed {
		return d.out.writeJSON(map[string]any{
			"schemaVersion": 1,
			"kind":          "cli-preview-replay",
			"replayed":      true,
			"replay":        result.Replay,
		})
	}
	return d.out.writeJSON(result.Document)
}

// applyGuidance augments an apply failure with the recovery guidance the
// agent needs, preserving the error's classification and deterministic exit
// code (WithMessage keeps status, code, and replayed marker):
//   - 409 receipt_stale / receipt_expired / receipt_hash_mismatch /
//     revision_conflict → the only resolution is a fresh preview;
//   - 409 idempotency_payload_mismatch → the key was used with a different
//     payload; retry the original request or use a fresh key;
//   - 410 idempotency_key_expired → the key record expired; generate a fresh
//     ULID (the receipt may still be valid).
func applyGuidance(err error) error {
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		return err
	}
	switch clientErr.Code {
	case "receipt_stale", "receipt_expired", "receipt_hash_mismatch", client.CodeRevisionConflict:
		return clientErr.WithMessage(clientErr.Message + "; request a fresh preview (the review basis or receipt no longer matches the current state)")
	case client.CodeIdempotencyPayloadMismatch:
		return clientErr.WithMessage(clientErr.Message + "; the idempotency key was already used with a different payload — retry the original request or generate a fresh ULID key")
	case client.CodeIdempotencyKeyExpired:
		return clientErr.WithMessage(clientErr.Message + "; the idempotency key record expired — generate a fresh ULID key (the receipt may still be valid)")
	}
	return err
}

// writeApplyResult renders one classified apply outcome, optionally followed
// by the post-apply snapshot refresh. Without --refresh-snapshot the apply
// result prints exactly like every other mutation (the mutation-result
// envelope or the cli-mutation-replay wrapper). With --refresh-snapshot the
// single output document wraps both: the apply result and the refresh
// outcome (304 = unchanged, 200 = updated and the file atomically replaced).
func (d *commandDeps) writeApplyResult(result any, replayed bool, flags *reviewFlags, apiClient *client.Client, ctx context.Context, environment string) error {
	if flags.refreshSnapshot == "" {
		return d.writeMutationResult(result, replayed)
	}
	refresh, err := d.refreshSnapshot(ctx, apiClient, flags, environment)
	if err != nil {
		return err
	}
	var applyDocument any
	if replayed {
		applyDocument = map[string]any{
			"schemaVersion": 1,
			"kind":          "cli-mutation-replay",
			"replayed":      true,
			"result":        result,
		}
	} else {
		applyDocument = result
	}
	return d.out.writeJSON(map[string]any{
		"schemaVersion":   1,
		"kind":            "cli-apply-with-refresh",
		"apply":           applyDocument,
		"snapshotRefresh": refresh,
	})
}

// refreshSnapshot performs the post-apply authorized snapshot refresh: the
// P3-001 conditional GET on the environment export with the held ETag
// (If-None-Match) when --if-none-match is set, an unconditional GET
// otherwise. A 304 leaves the file untouched and reports "unchanged"; a 200
// atomically replaces the file and reports "updated" with the new revision
// vector.
func (d *commandDeps) refreshSnapshot(ctx context.Context, apiClient *client.Client, flags *reviewFlags, environment string) (map[string]any, error) {
	result, err := apiClient.ExportEnvironmentConditional(ctx, flags.app, environment, client.ExportFormatCanonicalJSON, flags.ifNoneMatch)
	if err != nil {
		return nil, err
	}
	if result.NotModified {
		return map[string]any{
			"status": "unchanged",
			"file":   flags.refreshSnapshot,
		}, nil
	}
	// Atomic replace: write a temporary file in the same directory and
	// rename, so a reader never observes a partial snapshot.
	temporary := flags.refreshSnapshot + ".tmp"
	if err := os.WriteFile(temporary, result.Result.Body, 0o600); err != nil {
		return nil, client.NewLocalError(client.CodeLocalInternalError, "could not write the refreshed snapshot file", err)
	}
	if err := os.Rename(temporary, flags.refreshSnapshot); err != nil {
		_ = os.Remove(temporary)
		return nil, client.NewLocalError(client.CodeLocalInternalError, "could not replace the snapshot file", err)
	}
	return map[string]any{
		"status":            "updated",
		"file":              flags.refreshSnapshot,
		"contentRevision":   result.Result.ContentRevision,
		"structureRevision": result.Result.StructureRevision,
		"etag":              result.Result.ETag,
		"bytes":             len(result.Result.Body),
	}, nil
}
