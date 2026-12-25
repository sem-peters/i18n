// Package commands implements the machine-readable benchmark command entry
// points without depending on the root command or build files.
package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Main dispatches benchmark commands and returns a process exit code.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		if _, err := fmt.Fprintln(stderr, "usage: benchmark <dataset_validation|benchmark_smoke|slow_export_clients|bulk_overload_compat|audit_retention_scale|reference_copy|reference_exact_replace> [options]"); err != nil {
			return 1
		}
		return 2
	}
	var err error
	exitCode := 0
	switch args[0] {
	case "dataset_validation":
		exitCode, err = runDatasetValidation(ctx, args[1:], stdout, stderr)
	case "benchmark_smoke":
		exitCode, err = runBenchmarkSmoke(ctx, args[1:], stdout, stderr)
	case "slow_export_clients":
		exitCode, err = runSlowExportClients(ctx, args[1:], stdout, stderr)
	case "bulk_overload_compat":
		exitCode, err = runBulkOverloadCompat(ctx, args[1:], stdout, stderr)
	case "audit_retention_scale":
		exitCode, err = runAuditRetentionScale(ctx, args[1:], stdout, stderr)
	case "reference_copy", "reference_exact_replace":
		exitCode, err = runReferenceLarge(ctx, args[0], args[1:], stdout, stderr)
	case "help", "-h", "--help":
		if _, err := fmt.Fprintln(stdout, "usage: benchmark <dataset_validation|benchmark_smoke|slow_export_clients|bulk_overload_compat|audit_retention_scale|reference_copy|reference_exact_replace> [options]"); err != nil {
			return 1
		}
		return 0
	default:
		if _, err := fmt.Fprintf(stderr, "unknown benchmark command %q\n", args[0]); err != nil {
			return 1
		}
		return 2
	}
	if err != nil {
		reportErr := writeJSON(stdout, "", errorReport{Suite: args[0], Status: "error", Error: err.Error()})
		if reportErr != nil {
			err = errors.Join(err, reportErr)
		}
		if _, stderrErr := fmt.Fprintln(stderr, err); stderrErr != nil {
			return 1
		}
		if reportErr != nil {
			return 1
		}
		if exitCode != 0 {
			return exitCode
		}
		return 1
	}
	return exitCode
}

type errorReport struct {
	Suite  string `json:"suite"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

func writeJSON(output io.Writer, path string, value any) error {
	contents, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal benchmark report: %w", err)
	}
	contents = append(contents, '\n')
	if path != "" {
		if err := writeFilePrivate(path, contents); err != nil {
			return err
		}
	}
	if output == nil {
		return errors.New("benchmark report output is nil")
	}
	n, err := output.Write(contents)
	if err != nil {
		return fmt.Errorf("write benchmark report: %w", err)
	}
	if n != len(contents) {
		return fmt.Errorf("write benchmark report: %w", io.ErrShortWrite)
	}
	return nil
}

func writeFilePrivate(path string, contents []byte) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return fmt.Errorf("create benchmark output directory: %w", err)
	}
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		return fmt.Errorf("write benchmark output %q: %w", path, err)
	}
	return nil
}
