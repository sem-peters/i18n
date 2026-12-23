package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sempeters/i18n/scripts/build/summary"
)

type dispatcherSuiteResult struct {
	stdout string
	stderr string
	err    error
}

type dispatcherEvidenceManifest struct {
	Kind              string  `json:"kind"`
	Suite             string  `json:"suite"`
	ExitCode          int     `json:"exitCode"`
	Validation        string  `json:"validation"`
	RawSummary        string  `json:"rawSummary"`
	ValidatedSummary  *string `json:"validatedSummary"`
	DispatcherSummary *string `json:"dispatcherSummary"`
}

func TestRunSuiteDispatcherIdentityAndRawRetention(t *testing.T) {
	tests := []struct {
		name           string
		envelopeKind   string
		envelopeSuite  string
		wantExit       int
		wantValidation string
	}{
		{name: "correct identity", envelopeKind: "e2e", envelopeSuite: "requested", wantExit: 0, wantValidation: "valid"},
		{name: "wrong kind", envelopeKind: "security", envelopeSuite: "requested", wantExit: 4, wantValidation: "invalid"},
		{name: "wrong suite", envelopeKind: "e2e", envelopeSuite: "different_suite", wantExit: 4, wantValidation: "invalid"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := newDispatcherSuiteRepository(t)
			evidenceParent := filepath.Join(t.TempDir(), "evidence")
			writeDispatcherPassedFixture(t, root, summary.Kind(test.envelopeKind), test.envelopeSuite)
			writeDispatcherSuite(t, root, "e2e", "requested", `cat dispatcher-fixture.json > "$I18N_SUMMARY_FILE"
`)

			result := runDispatcherSuite(t, root, evidenceParent, "e2e", "requested")
			assertDispatcherSuiteExit(t, result.err, test.wantExit)
			evidenceDir := dispatcherEvidenceDirectory(t, result.stderr, evidenceParent)
			rawPath := filepath.Join(evidenceDir, "raw-summary.json")
			manifestPath := filepath.Join(evidenceDir, "manifest.json")
			if !strings.Contains(result.stderr, "evidence directory: "+evidenceDir) || !strings.Contains(result.stderr, "evidence manifest: "+manifestPath) {
				t.Fatalf("dispatcher did not print retained evidence paths; stderr:\n%s", result.stderr)
			}
			assertDispatcherPathMode(t, evidenceParent, 0o700)
			assertDispatcherPathMode(t, evidenceDir, 0o700)
			assertDispatcherPathMode(t, rawPath, 0o600)
			assertDispatcherPathMode(t, manifestPath, 0o600)

			raw := readDispatcherEnvelope(t, rawPath)
			if raw.Kind != summary.Kind(test.envelopeKind) || raw.Suite != test.envelopeSuite || raw.Status != summary.StatusPassed {
				t.Fatalf("retained raw envelope has unexpected identity/status: %+v", raw)
			}
			manifest := readDispatcherEvidenceManifest(t, manifestPath)
			if manifest.Kind != "e2e" || manifest.Suite != "requested" || manifest.ExitCode != test.wantExit || manifest.Validation != test.wantValidation {
				t.Fatalf("unexpected evidence manifest: %+v", manifest)
			}
			if manifest.RawSummary != rawPath {
				t.Fatalf("manifest rawSummary = %q, want %q", manifest.RawSummary, rawPath)
			}

			if test.wantExit == 0 {
				if manifest.ValidatedSummary == nil || manifest.DispatcherSummary != nil {
					t.Fatalf("correct identity manifest has unexpected validation outputs: %+v", manifest)
				}
				validated := readDispatcherEnvelope(t, *manifest.ValidatedSummary)
				if validated.Kind != summary.KindE2E || validated.Suite != "requested" || validated.Status != summary.StatusPassed {
					t.Fatalf("unexpected validated envelope: %+v", validated)
				}
				return
			}

			if manifest.ValidatedSummary != nil || manifest.DispatcherSummary == nil {
				t.Fatalf("mismatched identity manifest has unexpected validation outputs: %+v", manifest)
			}
			dispatcher := readDispatcherEnvelope(t, *manifest.DispatcherSummary)
			if dispatcher.Error == nil || dispatcher.Error.Code != "invalid_summary" {
				t.Fatalf("dispatcher failure = %+v, want invalid_summary error", dispatcher.Error)
			}
			if !strings.Contains(result.stdout, `"code":"invalid_summary"`) {
				t.Fatalf("dispatcher stdout does not contain invalid_summary: %s", result.stdout)
			}
		})
	}
}

func TestRunSuiteDispatcherPreservesNonzeroExitAndRawSummary(t *testing.T) {
	root := newDispatcherSuiteRepository(t)
	evidenceParent := filepath.Join(t.TempDir(), "evidence")
	writeDispatcherSuite(t, root, "e2e", "requested", `go run ./scripts/build/summarycmd emit \
  --kind e2e \
  --suite requested \
  --status failed \
  --error-code suite_failed \
  --error-message "synthetic suite failure" \
  > "$I18N_SUMMARY_FILE"
exit 7
`)

	result := runDispatcherSuite(t, root, evidenceParent, "e2e", "requested")
	assertDispatcherSuiteExit(t, result.err, 7)
	evidenceDir := dispatcherEvidenceDirectory(t, result.stderr, evidenceParent)
	rawPath := filepath.Join(evidenceDir, "raw-summary.json")
	assertDispatcherPathMode(t, evidenceDir, 0o700)
	assertDispatcherPathMode(t, rawPath, 0o600)
	raw := readDispatcherEnvelope(t, rawPath)
	if raw.Kind != summary.KindE2E || raw.Suite != "requested" || raw.Status != summary.StatusFailed || raw.Error == nil || raw.Error.Code != "suite_failed" {
		t.Fatalf("unexpected retained raw envelope: %+v", raw)
	}
	manifest := readDispatcherEvidenceManifest(t, filepath.Join(evidenceDir, "manifest.json"))
	if manifest.ExitCode != 7 || manifest.Validation != "valid" || manifest.RawSummary != rawPath || manifest.ValidatedSummary == nil || manifest.DispatcherSummary != nil {
		t.Fatalf("nonzero suite exit produced unexpected manifest: %+v", manifest)
	}
	if !strings.Contains(result.stdout, `"status":"failed"`) {
		t.Fatalf("dispatcher stdout does not contain validated failed envelope: %s", result.stdout)
	}
}

func writeDispatcherPassedFixture(t *testing.T, root string, kind summary.Kind, suite string) {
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
	data, err := summary.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal passed dispatcher fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "dispatcher-fixture.json"), data, 0o600); err != nil {
		t.Fatalf("write passed dispatcher fixture: %v", err)
	}
}

func newDispatcherSuiteRepository(t *testing.T) string {
	t.Helper()
	sourceRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve source repository: %v", err)
	}
	root := t.TempDir()
	for _, name := range []string{"go.mod", "go.sum"} {
		copyDispatcherFile(t, filepath.Join(sourceRoot, name), filepath.Join(root, name))
	}
	copyDispatcherFile(t,
		filepath.Join(sourceRoot, "scripts/build/run-suite.sh"),
		filepath.Join(root, "scripts/build/run-suite.sh"),
	)
	for _, directory := range []string{"summary", "summarycmd"} {
		copyDispatcherDirectory(t,
			filepath.Join(sourceRoot, "scripts/build", directory),
			filepath.Join(root, "scripts/build", directory),
		)
	}
	return root
}

func copyDispatcherDirectory(t *testing.T, source, destination string) {
	t.Helper()
	entries, err := os.ReadDir(source)
	if err != nil {
		t.Fatalf("read directory %s: %v", source, err)
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		t.Fatalf("create directory %s: %v", destination, err)
	}
	for _, entry := range entries {
		sourcePath := filepath.Join(source, entry.Name())
		destinationPath := filepath.Join(destination, entry.Name())
		if entry.IsDir() {
			copyDispatcherDirectory(t, sourcePath, destinationPath)
			continue
		}
		if strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		copyDispatcherFile(t, sourcePath, destinationPath)
	}
}

func copyDispatcherFile(t *testing.T, source, destination string) {
	t.Helper()
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatalf("read %s: %v", source, err)
	}
	info, err := os.Stat(source)
	if err != nil {
		t.Fatalf("stat %s: %v", source, err)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		t.Fatalf("create parent for %s: %v", destination, err)
	}
	if err := os.WriteFile(destination, data, info.Mode().Perm()); err != nil {
		t.Fatalf("write %s: %v", destination, err)
	}
	if err := os.Chmod(destination, info.Mode().Perm()); err != nil {
		t.Fatalf("chmod %s: %v", destination, err)
	}
}

func writeDispatcherSuite(t *testing.T, root, kind, selector, body string) {
	t.Helper()
	path := filepath.Join(root, "scripts", kind, selector+".sh")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create suite directory: %v", err)
	}
	content := "#!/usr/bin/env bash\nset -euo pipefail\n" + body
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatalf("write suite %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatalf("chmod suite %s: %v", path, err)
	}
}

func runDispatcherSuite(t *testing.T, root, evidenceParent, kind, selector string) dispatcherSuiteResult {
	t.Helper()
	command := exec.Command("bash", filepath.Join(root, "scripts/build/run-suite.sh"), kind, selector)
	command.Dir = root
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "I18N_EVIDENCE_DIR=") {
			command.Env = append(command.Env, value)
		}
	}
	command.Env = append(command.Env, "I18N_EVIDENCE_DIR="+evidenceParent)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	return dispatcherSuiteResult{stdout: stdout.String(), stderr: stderr.String(), err: err}
}

func assertDispatcherSuiteExit(t *testing.T, err error, want int) {
	t.Helper()
	if want == 0 {
		if err != nil {
			t.Fatalf("dispatcher exit error = %v, want success", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("dispatcher succeeded, want exit %d", want)
	}
	exitError, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("dispatcher error = %v, want process exit %d", err, want)
	}
	if exitError.ExitCode() != want {
		t.Fatalf("dispatcher exit = %d, want %d", exitError.ExitCode(), want)
	}
}

func dispatcherEvidenceDirectory(t *testing.T, stderr, evidenceParent string) string {
	t.Helper()
	for _, line := range strings.Split(stderr, "\n") {
		if !strings.HasPrefix(line, "evidence directory: ") {
			continue
		}
		directory := strings.TrimPrefix(line, "evidence directory: ")
		relative, err := filepath.Rel(evidenceParent, directory)
		if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) || filepath.IsAbs(relative) {
			t.Fatalf("evidence directory %q is outside configurable parent %q", directory, evidenceParent)
		}
		return directory
	}
	t.Fatalf("dispatcher did not print evidence directory; stderr:\n%s", stderr)
	return ""
}

func readDispatcherEnvelope(t *testing.T, path string) summary.Envelope {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read retained envelope %s: %v", path, err)
	}
	envelope, err := summary.ValidateJSON(data)
	if err != nil {
		t.Fatalf("validate retained envelope %s: %v", path, err)
	}
	return envelope
}

func readDispatcherEvidenceManifest(t *testing.T, path string) dispatcherEvidenceManifest {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read evidence manifest %s: %v", path, err)
	}
	var manifest dispatcherEvidenceManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("decode evidence manifest %s: %v", path, err)
	}
	return manifest
}

func assertDispatcherPathMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat retained path %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("retained path %s mode = %04o, want %04o", path, got, want)
	}
}
