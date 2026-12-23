package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/sempeters/i18n/api/client"
)

// Stable machine-readable output for i18nctl (P2-011, requirement CLT-004).
// Success documents are written to stdout as canonical-shaped JSON (or NDJSON
// for paginated lists); structured errors are written to stderr as the
// cli-error-v1 envelope (docs/contract/schemas/cli-error-v1.schema.json,
// ADR-0039 round 1 MAJOR-6). Exit codes are deterministic (api/client
// exit-code constants).
//
// Round-1 dispositions encoded here:
//   - MAJOR-1: errors that are not classified *client.Error values come from
//     cobra's machinery (flag parsing, unknown commands, args validation,
//     required flags) and are usage errors — they render with exit code 2 and
//     preserve the original message. Every RunE path returns *client.Error by
//     construction, so a non-client error is never a misclassified
//     command failure.
//   - MAJOR-3: --output table is rejected (no renderer exists); --output
//     ndjson is rejected on commands that do not declare NDJSON support.
//   - MAJOR-6: the stderr envelope is built from struct types and uses the
//     distinct kind "cli-error" governed by cli-error-v1.schema.json, so it
//     never claims to be the server error-v1 wire shape it does not satisfy.
//   - MAJOR-7: NDJSON output is buffered through a bufio.Writer.

// outputFormat is the --output flag value.
type outputFormat string

const (
	outputJSON   outputFormat = "json"
	outputNDJSON outputFormat = "ndjson"
)

// parseOutputFormat validates one --output flag / I18N_OUTPUT value.
// Round-1 (MAJOR-3): "table" is rejected — no table renderer exists, and
// accepting it silently emitted JSON. Only json and ndjson are valid.
func parseOutputFormat(value string) (outputFormat, error) {
	switch outputFormat(value) {
	case "", outputJSON:
		return outputJSON, nil
	case outputNDJSON:
		return outputNDJSON, nil
	case "table":
		return "", fmt.Errorf("output format %q is not implemented; use json or ndjson", value)
	default:
		return "", fmt.Errorf("invalid output format %q: must be json or ndjson", value)
	}
}

// output carries the resolved output sinks and format for one invocation.
type output struct {
	stdout io.Writer
	stderr io.Writer
	format outputFormat
}

// writeJSON renders one value as indented JSON followed by a newline. The
// document shapes are the stable contract; indentation is for human
// readability and does not change the parsed content. Encoding failures are
// client-internal errors (exit 1), returned as *client.Error so the exit-code
// classification stays uniform (MAJOR-1 invariant: RunE returns *client.Error).
func (o *output) writeJSON(value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return client.NewLocalError(client.CodeLocalInternalError, "could not encode the output document", err)
	}
	if _, err := fmt.Fprintf(o.stdout, "%s\n", raw); err != nil {
		// A stdout write failure (e.g. a broken pipe) is a local I/O failure,
		// not a network/transport error (round-2 NEW-m4a).
		return client.NewLocalError(client.CodeLocalInternalError, "could not write the output document", err)
	}
	return nil
}

// writeNDJSON renders a page of translation cells as NDJSON by delegating to
// the public client's framing contract (api/client.WriteCellNDJSON), so the
// byte-level NDJSON shape is defined once and tested by the conformance suite
// against the real server (round-1 UX minor 8). Each cell is one compact JSON
// line, followed by exactly one cursor-trailer line (UX minor 4).
func (o *output) writeNDJSON(cells []client.Cell, nextCursor *string) error {
	return client.WriteCellNDJSON(o.stdout, cells, nextCursor)
}

// cliErrorEnvelope is the CLI stderr error document, governed by
// docs/contract/schemas/cli-error-v1.schema.json (MAJOR-6). It is built from
// struct types (not map[string]any) so the field set is closed by
// construction. Unlike the server error-v1 wire shape it explicitly permits:
// status 0 for local failures (no HTTP response), an empty requestId for
// local failures, the replayed marker for API-008 replayed failures, and the
// CLI-local error codes registered in docs/contract/error-codes-v1.json.
type cliErrorEnvelope struct {
	SchemaVersion int          `json:"schemaVersion"`
	Kind          string       `json:"kind"`
	Error         cliErrorBody `json:"error"`
}

// cliErrorBody is the error object inside the cli-error-v1 envelope.
type cliErrorBody struct {
	Status            int                  `json:"status"`
	Code              string               `json:"code"`
	Message           string               `json:"message"`
	RequestID         string               `json:"requestId"`
	Retryable         bool                 `json:"retryable"`
	RetryAfterSeconds int                  `json:"retryAfterSeconds,omitempty"`
	Replayed          bool                 `json:"replayed,omitempty"`
	Details           []client.ErrorDetail `json:"details"`
}

// writeError renders one error to stderr as the cli-error-v1 envelope and
// returns its deterministic exit code.
//
// MAJOR-1: an error that is not a classified *client.Error originates from
// cobra's machinery (unknown command, flag parsing, args validation, required
// flags) — all usage errors. It renders with exit code 2 and preserves the
// original message text. This is sound because every command RunE path
// returns *client.Error by construction (writeJSON/writeNDJSON included), so
// a non-client error can only be a usage failure.
func (o *output) writeError(err error) int {
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		clientErr = client.NewLocalError(client.CodeLocalInvalidArgument, err.Error(), err)
	}
	details := clientErr.Details
	if details == nil {
		details = []client.ErrorDetail{}
	}
	envelope := cliErrorEnvelope{
		SchemaVersion: 1,
		Kind:          "cli-error",
		Error: cliErrorBody{
			Status:            clientErr.Status,
			Code:              clientErr.Code,
			Message:           clientErr.Message,
			RequestID:         clientErr.RequestID,
			Retryable:         clientErr.Retryable,
			RetryAfterSeconds: clientErr.RetryAfterSeconds,
			Replayed:          clientErr.Replayed,
			Details:           details,
		},
	}
	raw, marshalErr := json.MarshalIndent(envelope, "", "  ")
	if marshalErr != nil {
		// The envelope is a fixed flat struct, so a marshal failure is a
		// programmer error; fail closed with a minimal valid document.
		fmt.Fprintf(o.stderr, "{\"schemaVersion\":1,\"kind\":\"cli-error\",\"error\":{\"status\":0,\"code\":\"cli_internal_error\",\"message\":\"could not encode the error envelope\",\"requestId\":\"\",\"retryable\":false,\"details\":[]}}\n")
		return client.ExitError
	}
	fmt.Fprintf(o.stderr, "%s\n", raw)
	return clientErr.ExitCode()
}
