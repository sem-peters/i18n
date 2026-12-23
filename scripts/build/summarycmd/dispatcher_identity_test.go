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

func TestUsageRequiresValidatorIdentity(t *testing.T) {
	var output bytes.Buffer
	err := run(nil, &output)
	if err == nil || !strings.Contains(err.Error(), "validate --file PATH --expected-kind KIND --expected-suite SUITE") {
		t.Fatalf("usage error = %v, want mandatory validator identity", err)
	}
}

func TestValidateDispatcherIdentity(t *testing.T) {
	tests := []struct {
		name          string
		envelopeKind  summary.Kind
		envelopeSuite string
		expectedKind  string
		expectedSuite string
		wantErrors    []string
	}{
		{
			name:          "correct identity",
			envelopeKind:  summary.KindE2E,
			envelopeSuite: "requested",
			expectedKind:  "e2e",
			expectedSuite: "requested",
		},
		{
			name:          "wrong kind",
			envelopeKind:  summary.KindSecurity,
			envelopeSuite: "requested",
			expectedKind:  "e2e",
			expectedSuite: "requested",
			wantErrors:    []string{"invalid_summary", "kind", "security", "e2e"},
		},
		{
			name:          "wrong suite",
			envelopeKind:  summary.KindE2E,
			envelopeSuite: "different_suite",
			expectedKind:  "e2e",
			expectedSuite: "requested",
			wantErrors:    []string{"invalid_summary", "suite", "different_suite", "requested"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeDispatcherIdentityEnvelope(t, newDispatcherPassedEnvelope(t, test.envelopeKind, test.envelopeSuite))
			var output bytes.Buffer
			err := run([]string{
				"validate",
				"--file", path,
				"--exit-code", "0",
				"--expected-kind", test.expectedKind,
				"--expected-suite", test.expectedSuite,
			}, &output)
			if len(test.wantErrors) != 0 {
				if err == nil {
					t.Fatalf("validate succeeded, want identity error; output: %s", output.String())
				}
				for _, want := range test.wantErrors {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("validate error %q does not contain %q", err, want)
					}
				}
				if output.Len() != 0 {
					t.Fatalf("validate wrote output for rejected identity: %s", output.String())
				}
				return
			}
			if err != nil {
				t.Fatalf("validate correct identity: %v", err)
			}
			envelope, err := summary.ValidateJSON(output.Bytes())
			if err != nil {
				t.Fatalf("validate compacted output: %v", err)
			}
			if envelope.Kind != test.envelopeKind || envelope.Suite != test.envelopeSuite {
				t.Fatalf("validated identity = %s/%s, want %s/%s", envelope.Kind, envelope.Suite, test.envelopeKind, test.envelopeSuite)
			}
		})
	}
}

func TestValidateRejectsMissingExpectedIdentity(t *testing.T) {
	path := writeDispatcherIdentityEnvelope(t, newDispatcherPassedEnvelope(t, summary.KindE2E, "requested"))
	tests := []struct {
		name       string
		arguments  []string
		wantDetail string
	}{
		{
			name:       "no flags",
			arguments:  []string{"validate"},
			wantDetail: "requires --file",
		},
		{
			name:       "no identity flags",
			arguments:  []string{"validate", "--file", path, "--exit-code", "0"},
			wantDetail: "requires --expected-kind and --expected-suite",
		},
		{
			name:       "half flags missing kind",
			arguments:  []string{"validate", "--file", path, "--exit-code", "0", "--expected-suite", "requested"},
			wantDetail: "requires --expected-kind and --expected-suite",
		},
		{
			name:       "half flags missing suite",
			arguments:  []string{"validate", "--file", path, "--exit-code", "0", "--expected-kind", "e2e"},
			wantDetail: "requires --expected-kind and --expected-suite",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			err := run(test.arguments, &output)
			if err == nil {
				t.Fatal("validate succeeded without mandatory invocation identity")
			}
			if !strings.Contains(err.Error(), "invalid_invocation") || !strings.Contains(err.Error(), test.wantDetail) {
				t.Fatalf("validate error = %q, want invalid_invocation containing %q", err, test.wantDetail)
			}
			if output.Len() != 0 {
				t.Fatalf("validate wrote output without complete identity: %s", output.String())
			}
		})
	}
}

func TestValidateRejectsInvalidEnvelopeWithExpectedIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid-summary.json")
	if err := os.WriteFile(path, []byte(`{"schemaVersion":`), 0o600); err != nil {
		t.Fatalf("write invalid envelope: %v", err)
	}
	var output bytes.Buffer
	err := run([]string{
		"validate",
		"--file", path,
		"--exit-code", "0",
		"--expected-kind", "e2e",
		"--expected-suite", "requested",
	}, &output)
	if err == nil || !strings.Contains(err.Error(), "decode verification envelope") {
		t.Fatalf("validate error = %v, want invalid envelope error", err)
	}
	if output.Len() != 0 {
		t.Fatalf("validate wrote output for invalid envelope: %s", output.String())
	}
}

func TestValidateDispatcherNonzeroSuiteExit(t *testing.T) {
	t.Run("failed envelope preserves nonzero process result", func(t *testing.T) {
		envelope := summary.New(summary.KindE2E, "requested", summary.StatusFailed)
		envelope.Error = &summary.Failure{Code: "suite_failed", Message: "synthetic suite failure"}
		path := writeDispatcherIdentityEnvelope(t, envelope)
		var output bytes.Buffer
		if err := run([]string{
			"validate",
			"--file", path,
			"--exit-code", "7",
			"--expected-kind", "e2e",
			"--expected-suite", "requested",
		}, &output); err != nil {
			t.Fatalf("validate failed envelope with nonzero suite exit: %v", err)
		}
		validated, err := summary.ValidateJSON(output.Bytes())
		if err != nil {
			t.Fatalf("validate compacted output: %v", err)
		}
		if validated.Status != summary.StatusFailed {
			t.Fatalf("validated status = %q, want %q", validated.Status, summary.StatusFailed)
		}
	})

	t.Run("passed envelope cannot hide nonzero process result", func(t *testing.T) {
		path := writeDispatcherIdentityEnvelope(t, newDispatcherPassedEnvelope(t, summary.KindE2E, "requested"))
		var output bytes.Buffer
		err := run([]string{
			"validate",
			"--file", path,
			"--exit-code", "7",
			"--expected-kind", "e2e",
			"--expected-suite", "requested",
		}, &output)
		if err == nil || !strings.Contains(err.Error(), "exited 7 with passed status") {
			t.Fatalf("validate error = %v, want process/status mismatch", err)
		}
	})
}

func newDispatcherPassedEnvelope(t *testing.T, kind summary.Kind, suite string) summary.Envelope {
	t.Helper()
	envelope := summary.New(kind, suite, summary.StatusPassed)
	backend := "cli"
	backendResult := `{"executed":true,"real_backend":true}`
	switch kind {
	case summary.KindE2E:
		envelope.Result = json.RawMessage(`{"executed":true,"evidence":"cli"}`)
	case summary.KindSecurity:
		backend = "authorization"
		backendResult = `{"matrix":"authorization","executed":true,"real_backend":true}`
		envelope.Result = json.RawMessage(`{"matrix":"authorization","executed":true}`)
	default:
		t.Fatalf("no passed-evidence fixture defined for kind %q", kind)
	}
	envelope.Backends = []summary.BackendResult{{
		Backend: backend,
		Status:  summary.StatusPassed,
		Result:  json.RawMessage(backendResult),
	}}
	return envelope
}

func writeDispatcherIdentityEnvelope(t *testing.T, envelope summary.Envelope) string {
	t.Helper()
	data, err := summary.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope fixture: %v", err)
	}
	path := filepath.Join(t.TempDir(), "summary.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write envelope fixture: %v", err)
	}
	return path
}
