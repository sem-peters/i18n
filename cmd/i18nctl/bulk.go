package main

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/sempeters/i18n/api/client"
)

// Bulk workflow commands for i18nctl (P3-007, requirements CLT-003, CLT-004,
// API-008). Every command maps onto the canonical P3-001/P3-003/P3-004 export
// endpoints and the P3-005 bulk upsert endpoint through the public client
// package:
//
//   i18nctl export --app A --env E [--ns N] [--locale L]
//                       [--format canonical-json|canonical-ndjson|locale-json]
//                       [--output-file PATH]
//                   (getExportEnvironment / getExportNamespace /
//                    getExportEnvironmentLocale / getExportNamespaceLocale)
//   i18nctl import upsert --app A --env E (--file PATH | --stdin)
//                       [--format canonical-json|canonical-ndjson]
//                       [--idempotency-key ULID]
//                   (bulkUpsert, POST .../imports:upsert)
//
// The export command downloads an atomic snapshot with format selection and
// writes the exact response bytes (plus the revision-vector headers as a
// machine-readable sidecar when --output-file is used). The import upsert
// command reads one canonical upsert document from a file or stdin and
// atomically applies it; every write supplies an API-008 ULID idempotency key
// (caller-supplied after strict validation, otherwise freshly generated) and
// handles the four-case rendering: first-execution success, recorded failure,
// replay, and pre-record rejection surface as distinct stable documents and
// exit codes — including payload-mismatch 409 and expiry 410.

// maxBulkUpsertInputBytes bounds one bulk upsert input read from a file or
// stdin at 64 MiB + 1 — the published wire limit
// (docs/contract/defaults-v1.json limitsBytes.bulkUpsertRawBody) plus one
// byte so an over-limit input is detected rather than silently truncated.
const maxBulkUpsertInputBytes = 64<<20 + 1

// newExportCommand builds the "export" command over the snapshot export
// endpoints with format selection.
func newExportCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var format string
	var outputFile string
	command := &cobra.Command{
		Use:   "export",
		Short: "Download an atomic snapshot export with format selection",
		Args:  cobra.NoArgs,
		Example: `  # Complete-environment canonical JSON snapshot:
  i18nctl export --app shop --env prod --format canonical-json

  # Single-namespace canonical NDJSON snapshot:
  i18nctl export --app shop --env prod --ns checkout --format canonical-ndjson

  # Per-locale nested JSON convenience export:
  i18nctl export --app shop --env prod --locale de --format locale-json

  # Write the snapshot to a file (revision headers go to a sidecar):
  i18nctl export --app shop --env prod --output-file snapshot.json`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("env", flags.environment); err != nil {
				return usageError(err)
			}
			if flags.namespace != "" {
				if err := validateSlug("ns", flags.namespace); err != nil {
					return usageError(err)
				}
			}
			if flags.locale != "" {
				if err := validateLocale(flags.locale); err != nil {
					return usageError(err)
				}
			}
			// P3-007 round-1 (coherence/ux): validate --format BEFORE
			// buildClient on EVERY branch, so an invalid format is a usage
			// error (exit 2) rather than being masked by a profile/server
			// resolution failure — and so --locale no longer silently
			// ignores an invalid --format.
			parsedFormat, formatErr := parseExportFormat(format)
			if formatErr != nil {
				return usageError(formatErr)
			}
			if parsedFormat == client.ExportFormatLocaleJSON && flags.locale == "" {
				return usageError(fmt.Errorf("--format locale-json requires --locale"))
			}
			if parsedFormat != client.ExportFormatLocaleJSON && flags.locale != "" {
				return usageError(fmt.Errorf("--locale requires --format locale-json"))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			ctx := command.Context()
			var result *client.ExportResult
			switch {
			case flags.locale != "" && flags.namespace != "":
				// Per-locale single-namespace convenience export (API-007).
				result, err = apiClient.ExportNamespaceLocale(ctx, flags.app, flags.environment, flags.namespace, flags.locale)
			case flags.locale != "":
				// Per-locale environment convenience export (API-007).
				result, err = apiClient.ExportLocale(ctx, flags.app, flags.environment, flags.locale)
			case flags.namespace != "":
				// Canonical single-namespace export (API-002) with format
				// selection.
				result, err = apiClient.ExportNamespace(ctx, flags.app, flags.environment, flags.namespace, parsedFormat)
			default:
				// Canonical complete-environment export (API-002) with format
				// selection.
				result, err = apiClient.ExportEnvironment(ctx, flags.app, flags.environment, parsedFormat)
			}
			if err != nil {
				return err
			}
			return deps.writeExportResult(result, outputFile)
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "environment slug (required)")
	command.Flags().StringVar(&flags.namespace, "ns", "", "namespace slug (omit for the complete-environment export)")
	command.Flags().StringVar(&flags.locale, "locale", "", "locale tag for the per-locale nested JSON convenience export")
	command.Flags().StringVar(&format, "format", "canonical-json", "snapshot format: canonical-json, canonical-ndjson, or locale-json (requires --locale)")
	command.Flags().StringVar(&outputFile, "output-file", "", "write the snapshot bytes to this file instead of stdout")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	return command
}

// parseExportFormat validates one --format flag value.
func parseExportFormat(value string) (client.ExportFormat, error) {
	switch client.ExportFormat(value) {
	case "", client.ExportFormatCanonicalJSON:
		return client.ExportFormatCanonicalJSON, nil
	case client.ExportFormatCanonicalNDJSON:
		return client.ExportFormatCanonicalNDJSON, nil
	case client.ExportFormatLocaleJSON:
		return client.ExportFormatLocaleJSON, nil
	default:
		return "", fmt.Errorf("invalid --format %q: must be canonical-json, canonical-ndjson, or locale-json", value)
	}
}

// writeExportResult renders one completed export. Without --output-file the
// EXACT snapshot bytes go to stdout (the machine-readable payload) — no
// trailing newline is appended (P3-007 round-1 ux: the previous newline
// append mutated the payload, breaking ETag verification and CJSONv1
// round-trip). With --output-file the bytes are written to the file and a
// machine-readable JSON sidecar carrying the revision-vector headers goes to
// stdout, so agents can branch on the snapshot identity without parsing the
// payload.
func (d *commandDeps) writeExportResult(result *client.ExportResult, outputFile string) error {
	if outputFile == "" {
		if _, err := d.out.stdout.Write(result.Body); err != nil {
			return client.NewLocalError(client.CodeLocalInternalError, "could not write the export payload", err)
		}
		return nil
	}
	if err := os.WriteFile(outputFile, result.Body, 0o600); err != nil {
		return client.NewLocalError(client.CodeLocalInternalError, "could not write the export file", err)
	}
	return d.out.writeJSON(map[string]any{
		"schemaVersion":       1,
		"kind":                "cli-export-result",
		"outputFile":          outputFile,
		"contentType":         result.ContentType,
		"contentRevision":     result.ContentRevision,
		"structureRevision":   result.StructureRevision,
		"exportStructureHash": result.ExportStructureHash,
		"etag":                result.ETag,
		"bytes":               len(result.Body),
	})
}

// newImportCommand builds the "import" parent command with its upsert
// subcommand.
func newImportCommand(deps *commandDeps) *cobra.Command {
	command := &cobra.Command{
		Use:   "import",
		Short: "Import translations through the atomic bulk upsert endpoint",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := command.Help(); err != nil {
				return client.NewLocalError(client.CodeLocalInternalError, "could not write the help text", err)
			}
			return nil
		},
	}
	command.AddCommand(newImportUpsertCommand(deps))
	return command
}

// newImportUpsertCommand builds the "import upsert" command over the P3-005
// atomic canonical bulk upsert endpoint.
func newImportUpsertCommand(deps *commandDeps) *cobra.Command {
	var flags translateFlags
	var file string
	var stdin bool
	var format string
	var idempotencyKey string
	command := &cobra.Command{
		Use:   "upsert",
		Short: "Atomically upsert one canonical batch from a file or stdin (idempotent, ULID keyed)",
		Args:  cobra.NoArgs,
		Example: `  # Upsert one canonical JSON document from a file:
  i18nctl import upsert --app shop --env prod --file batch.json

  # Upsert one canonical NDJSON stream from stdin with an explicit key:
  i18nctl import upsert --app shop --env prod --stdin --format canonical-ndjson \
    --idempotency-key 01ARZ3NDEKTSV4RRFFQ69G5FAV < batch.ndjson`,
		RunE: func(command *cobra.Command, _ []string) error {
			if err := validateSlug("app", flags.app); err != nil {
				return usageError(err)
			}
			if err := validateSlug("env", flags.environment); err != nil {
				return usageError(err)
			}
			// --file and --stdin are mutually exclusive; exactly one is
			// required.
			fileSet := command.Flags().Changed("file")
			if fileSet && stdin {
				return usageError(fmt.Errorf("--file and --stdin are mutually exclusive"))
			}
			if !fileSet && !stdin {
				return usageError(fmt.Errorf("one of --file or --stdin is required"))
			}
			contentType, err := parseUpsertContentType(format)
			if err != nil {
				return usageError(err)
			}
			var body []byte
			if stdin {
				body, err = io.ReadAll(io.LimitReader(command.InOrStdin(), maxBulkUpsertInputBytes))
				if err != nil {
					return client.NewLocalError(client.CodeLocalInvalidArgument, "could not read the upsert payload from stdin", err)
				}
			} else {
				// P3-007 round-1 (perf MAJOR): read through os.Open +
				// io.LimitReader, NOT os.ReadFile — the previous os.ReadFile
				// loaded the entire file into memory before the size check,
				// so a 2 GiB file caused a 2 GiB RSS spike. The LimitReader
				// bounds the read at the wire limit + 1 byte so an over-limit
				// file is detected rather than silently truncated.
				fileHandle, openErr := os.Open(file)
				if openErr != nil {
					return client.NewLocalError(client.CodeLocalInvalidArgument, "could not open the upsert file", openErr)
				}
				body, err = io.ReadAll(io.LimitReader(fileHandle, maxBulkUpsertInputBytes))
				closeErr := fileHandle.Close()
				if err != nil {
					return client.NewLocalError(client.CodeLocalInvalidArgument, "could not read the upsert file", err)
				}
				if closeErr != nil {
					return client.NewLocalError(client.CodeLocalInvalidArgument, "could not close the upsert file", closeErr)
				}
			}
			if len(body) == 0 {
				return usageError(fmt.Errorf("the upsert payload is empty"))
			}
			if int64(len(body)) > maxBulkUpsertInputBytes-1 {
				return usageError(fmt.Errorf("the upsert payload exceeds the %d-byte wire limit", maxBulkUpsertInputBytes-1))
			}
			apiClient, err := deps.buildClient(command)
			if err != nil {
				return err
			}
			result, replayed, err := apiClient.BulkUpsert(command.Context(), flags.app, flags.environment, body, contentType, client.BulkUpsertOptions{IdempotencyKey: idempotencyKey})
			if err != nil {
				return err
			}
			return deps.writeMutationResult(result, replayed)
		},
	}
	command.Flags().StringVar(&flags.app, "app", "", "application slug (required)")
	command.Flags().StringVar(&flags.environment, "env", "", "environment slug (required)")
	command.Flags().StringVar(&file, "file", "", "read the canonical upsert payload from this file")
	command.Flags().BoolVar(&stdin, "stdin", false, "read the canonical upsert payload from stdin")
	command.Flags().StringVar(&format, "format", "canonical-json", "payload format: canonical-json or canonical-ndjson")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "API-008 ULID idempotency key (generated when omitted)")
	_ = command.MarkFlagRequired("app")
	_ = command.MarkFlagRequired("env")
	return command
}

// parseUpsertContentType validates one --format flag value for the import
// upsert command and maps it onto the wire Content-Type.
func parseUpsertContentType(value string) (string, error) {
	switch client.ExportFormat(value) {
	case "", client.ExportFormatCanonicalJSON:
		return client.CanonicalJSONMediaType, nil
	case client.ExportFormatCanonicalNDJSON:
		return client.CanonicalNDJSONMediaType, nil
	default:
		return "", fmt.Errorf("invalid --format %q: must be canonical-json or canonical-ndjson", value)
	}
}
