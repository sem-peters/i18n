package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sempeters/i18n/scripts/build/summary"
)

func TestEmitAndValidatePassedEnvelope(t *testing.T) {
	envelope := newPassedE2EEnvelope()
	envelope.Requirements = []string{"CLT-002", "API-008"}
	data, err := summary.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	validatedEnvelope, err := summary.ValidateJSON(data)
	if err != nil {
		t.Fatalf("validate emitted envelope: %v", err)
	}
	if len(validatedEnvelope.Requirements) != 2 || validatedEnvelope.Requirements[1] != "API-008" {
		t.Fatalf("requirements = %v", validatedEnvelope.Requirements)
	}

	path := filepath.Join(t.TempDir(), "summary.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write envelope fixture: %v", err)
	}
	var validated bytes.Buffer
	if err := run([]string{
		"validate",
		"--file", path,
		"--exit-code", "0",
		"--expected-kind", "e2e",
		"--expected-suite", "cli_smoke",
	}, &validated); err != nil {
		t.Fatalf("validate envelope: %v", err)
	}
	if _, err := summary.ValidateJSON(validated.Bytes()); err != nil {
		t.Fatalf("validate compacted output: %v", err)
	}
}

func TestEmitRejectsFailureWithoutErrorDetail(t *testing.T) {
	var output bytes.Buffer
	err := run([]string{"emit", "--kind", "security", "--suite", "authorization", "--status", "failed"}, &output)
	if err == nil || !strings.Contains(err.Error(), "without an error") {
		t.Fatalf("emit error = %v, want missing error detail", err)
	}
}

func TestValidateAcceptsFailedEnvelopeWithFailedProcess(t *testing.T) {
	envelope := summary.New(summary.KindE2E, "cli_smoke", summary.StatusFailed)
	envelope.Error = &summary.Failure{Code: "suite_failed", Message: "cli smoke suite failed"}
	data, err := summary.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	path := filepath.Join(t.TempDir(), "summary.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write envelope fixture: %v", err)
	}
	var output bytes.Buffer
	if err := run([]string{
		"validate",
		"--file", path,
		"--exit-code", "1",
		"--expected-kind", "e2e",
		"--expected-suite", "cli_smoke",
	}, &output); err != nil {
		t.Fatalf("validate failed envelope with nonzero process exit: %v", err)
	}
	validated, err := summary.ValidateJSON(output.Bytes())
	if err != nil {
		t.Fatalf("validate compacted output: %v", err)
	}
	if validated.Status != summary.StatusFailed {
		t.Fatalf("validated status = %q, want %q", validated.Status, summary.StatusFailed)
	}
}

func newPassedE2EEnvelope() summary.Envelope {
	envelope := summary.New(summary.KindE2E, "cli_smoke", summary.StatusPassed)
	envelope.Result = json.RawMessage(`{"executed":true,"evidence":"cli"}`)
	envelope.Backends = []summary.BackendResult{{
		Backend: "cli",
		Status:  summary.StatusPassed,
		Result:  json.RawMessage(`{"executed":true,"real_backend":true}`),
	}}
	return envelope
}
