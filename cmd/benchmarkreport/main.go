// Command benchmarkreport adapts native benchmark JSON to the common
// verification envelope. Native "valid" is never copied to the common status.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/sempeters/i18n/scripts/build/summary"
)

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("evidence file must not be empty")
	}
	*s = append(*s, value)
	return nil
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(arguments []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("benchmarkreport", flag.ContinueOnError)
	flags.SetOutput(stderr)
	kind := flags.String("expected-kind", "benchmark", "required common envelope kind")
	suite := flags.String("expected-suite", "", "required native and common suite identity")
	nativePath := flags.String("native-report", "", "native benchmark JSON report")
	summaryPath := flags.String("summary", "", "I18N_SUMMARY_FILE destination")
	nativeExit := flags.Int("native-exit-code", -1, "observed go run exit code")
	command := flags.String("command", "", "observed native command, redacted before publication")
	profilePath := flags.String("profile-file", "", "normative benchmark profile JSON")
	startedText := flags.String("started-at", "", "native start time (RFC3339)")
	finishedText := flags.String("finished-at", "", "native finish time (RFC3339)")
	var evidenceFiles stringList
	flags.Var(&evidenceFiles, "evidence-file", "additional raw file to hash and preserve (repeatable)")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *suite == "" || *nativePath == "" || *summaryPath == "" || *nativeExit < 0 {
		_, _ = fmt.Fprintln(stderr, "benchmarkreport requires -expected-suite, -native-report, -summary, and a nonnegative -native-exit-code; positional arguments are not accepted")
		return 2
	}
	now := time.Now().UTC()
	cfg := Config{
		ExpectedKind: *kind, ExpectedSuite: *suite, NativeReport: *nativePath,
		SummaryFile: *summaryPath, NativeExitCode: *nativeExit, Command: *command,
		ProfileFile: *profilePath, EvidenceFiles: evidenceFiles,
		StartedAt: now, FinishedAt: now,
	}
	var err error
	if *startedText != "" {
		cfg.StartedAt, err = time.Parse(time.RFC3339Nano, *startedText)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "parse started-at: %v\n", err)
			return 2
		}
	}
	if *finishedText != "" {
		cfg.FinishedAt, err = time.Parse(time.RFC3339Nano, *finishedText)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "parse finished-at: %v\n", err)
			return 2
		}
	}

	envelope, adaptErr := Adapt(cfg)
	data, marshalErr := summary.Marshal(envelope)
	if marshalErr != nil {
		_, _ = fmt.Fprintf(stderr, "validate adapted envelope: %v\n", marshalErr)
		return 1
	}
	data = append(data, '\n')
	if _, err := summary.ValidateJSON(data); err != nil {
		_, _ = fmt.Fprintf(stderr, "validate adapted envelope: %v\n", err)
		return 1
	}
	if err := writePrivate(*summaryPath, data); err != nil {
		_, _ = fmt.Fprintf(stderr, "write common summary: %v\n", err)
		return 1
	}
	if _, err := stdout.Write(data); err != nil {
		_, _ = fmt.Fprintf(stderr, "write common summary stdout: %v\n", err)
		return 1
	}
	if adaptErr != nil {
		_, _ = fmt.Fprintln(stderr, adaptErr)
		return 1
	}
	switch envelope.Status {
	case summary.StatusPassed:
		return 0
	case summary.StatusNotImplemented, summary.StatusSkipped:
		return 3
	default:
		return 1
	}
}

func writePrivate(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}
