package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/sempeters/i18n/scripts/build/summary"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(arguments []string, output io.Writer) error {
	if len(arguments) == 0 {
		return fmt.Errorf("usage: summarycmd emit [flags] | summarycmd validate --file PATH --expected-kind KIND --expected-suite SUITE [--exit-code N]")
	}
	switch arguments[0] {
	case "emit":
		return runEmit(arguments[1:], output)
	case "validate":
		return runValidate(arguments[1:], output)
	default:
		return fmt.Errorf("unknown summarycmd command %q", arguments[0])
	}
}

func runEmit(arguments []string, output io.Writer) error {
	flags := flag.NewFlagSet("summarycmd emit", flag.ContinueOnError)
	kind := flags.String("kind", "unknown", "verification kind")
	suite := flags.String("suite", "unknown", "suite or selector")
	status := flags.String("status", "failed", "verification status")
	errorCode := flags.String("error-code", "", "machine-readable error code")
	errorMessage := flags.String("error-message", "", "human-readable error message")
	requirements := flags.String("requirements", "", "comma-separated requirement IDs")
	resultFile := flags.String("result-file", "", "optional file containing suite-specific JSON")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("summarycmd emit accepts flags only")
	}

	envelope := summary.New(summary.Kind(*kind), *suite, summary.Status(*status))
	if *requirements != "" {
		for _, requirement := range strings.Split(*requirements, ",") {
			requirement = strings.TrimSpace(requirement)
			if requirement == "" {
				return fmt.Errorf("requirements contains an empty ID")
			}
			envelope.Requirements = append(envelope.Requirements, requirement)
		}
	}
	if *resultFile != "" {
		result, err := os.ReadFile(*resultFile)
		if err != nil {
			return fmt.Errorf("read result file: %w", err)
		}
		envelope.Result = json.RawMessage(result)
	}
	if *errorCode != "" || *errorMessage != "" {
		if *errorCode == "" || *errorMessage == "" {
			return fmt.Errorf("error-code and error-message must be supplied together")
		}
		envelope.Error = &summary.Failure{Code: *errorCode, Message: *errorMessage}
	}
	data, err := summary.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("emit verification envelope: %w", err)
	}
	data = append(data, '\n')
	_, err = output.Write(data)
	return err
}

func runValidate(arguments []string, output io.Writer) error {
	flags := flag.NewFlagSet("summarycmd validate", flag.ContinueOnError)
	file := flags.String("file", "", "envelope JSON file")
	exitCode := flags.Int("exit-code", -1, "suite process exit code for pass/fail consistency")
	expectedKind := flags.String("expected-kind", "", "required verification kind")
	expectedSuite := flags.String("expected-suite", "", "required suite or selector")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if flags.NArg() != 0 || *file == "" {
		return fmt.Errorf("invalid_invocation: summarycmd validate requires --file and accepts no positional arguments")
	}
	if *expectedKind == "" || *expectedSuite == "" {
		return fmt.Errorf("invalid_invocation: summarycmd validate requires --expected-kind and --expected-suite")
	}
	data, err := os.ReadFile(*file)
	if err != nil {
		return fmt.Errorf("read verification envelope: %w", err)
	}
	envelope, err := summary.ValidateJSON(data)
	if err != nil {
		return err
	}
	if err := envelope.ValidateIdentity(summary.Kind(*expectedKind), *expectedSuite); err != nil {
		return err
	}
	if *exitCode == 0 && envelope.Status != summary.StatusPassed {
		return fmt.Errorf("suite exited zero with non-passed status %q", envelope.Status)
	}
	if *exitCode > 0 && envelope.Status == summary.StatusPassed {
		return fmt.Errorf("suite exited %d with passed status", *exitCode)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		return fmt.Errorf("compact verification envelope: %w", err)
	}
	compact.WriteByte('\n')
	_, err = output.Write(compact.Bytes())
	return err
}
