package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/sempeters/i18n/scripts/build/summary"
)

func TestEmbeddedReleaseMatrixMatchesFile(t *testing.T) {
	onDisk := readRepositoryFile(t, "scripts/build/release-matrix.json")
	if !bytes.Equal(releaseMatrixJSON, onDisk) {
		t.Fatal("embedded release matrix differs from scripts/build/release-matrix.json")
	}
}

func TestReleaseMatrix(t *testing.T) {
	matrix, err := parseReleaseMatrix(releaseMatrixJSON)
	if err != nil {
		t.Fatalf("parse release matrix: %v", err)
	}
	for _, test := range []struct {
		name     string
		actual   []string
		expected []string
	}{
		{name: "server binaries", actual: matrix.Server.Binaries.Targets, expected: []string{"linux/amd64", "linux/arm64"}},
		{name: "server containers", actual: matrix.Server.Containers.Targets, expected: []string{"linux/amd64", "linux/arm64"}},
		{name: "CLI binaries", actual: matrix.CLI.Binaries.Targets, expected: []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if !reflect.DeepEqual(test.actual, test.expected) {
				t.Fatalf("targets = %v, want %v", test.actual, test.expected)
			}
		})
	}
	if matrix.UnlistedTargets.Support != "unsupported" || matrix.UnlistedTargets.Release {
		t.Fatalf("unlisted target policy = %+v, want unsupported with release=false", matrix.UnlistedTargets)
	}
	for name, group := range map[string]targetGroup{
		"server binaries":   matrix.Server.Binaries,
		"server containers": matrix.Server.Containers,
		"CLI binaries":      matrix.CLI.Binaries,
	} {
		if group.Support != "supported" {
			t.Errorf("%s support label = %q, want supported", name, group.Support)
		}
	}
}

func TestReleaseMatrixRejectsDuplicateTargets(t *testing.T) {
	matrix, err := parseReleaseMatrix(releaseMatrixJSON)
	if err != nil {
		t.Fatalf("parse release matrix: %v", err)
	}
	matrix.Server.Binaries.Targets = append(matrix.Server.Binaries.Targets, matrix.Server.Binaries.Targets[0])
	if err := matrix.validate(); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate validation error = %v, want duplicate-target error", err)
	}
}

func TestCISkeleton(t *testing.T) {
	continuousIntegration := string(readRepositoryFile(t, ".github/workflows/ci.yml"))
	for _, required := range []string{
		"actions/checkout@v7.0.1",
		"actions/setup-go@v7.1.0",
		"actions/setup-node@v7.2.0",
		"go-version-file: go.mod",
		"node-version: 24.24.0",
		"run: make tools",
		"run: make test",
		"run: make lint",
		"run: make license",
		"run: make build",
	} {
		if !strings.Contains(continuousIntegration, required) {
			t.Errorf("CI workflow does not contain %q", required)
		}
	}

	release := string(readRepositoryFile(t, ".github/workflows/release.yml"))
	for _, required := range []string{"workflow_dispatch:", "actions/upload-artifact@v7.0.2", "make release VERSION="} {
		if !strings.Contains(release, required) {
			t.Errorf("release workflow does not contain %q", required)
		}
	}
}

func TestReleaseAutomationDoesNotPublish(t *testing.T) {
	contents := string(readRepositoryFile(t, ".github/workflows/release.yml")) +
		string(readRepositoryFile(t, "scripts/build/release.sh"))
	for _, forbidden := range []string{"gh release", "git push", "docker push", "registry login"} {
		if strings.Contains(contents, forbidden) {
			t.Errorf("release automation contains prohibited publication command %q", forbidden)
		}
	}
}

func TestReleaseVersionInjectionUsesMainPackageSymbol(t *testing.T) {
	for _, name := range []string{"Makefile", "scripts/build/release.sh", "scripts/build/Dockerfile"} {
		contents := string(readRepositoryFile(t, name))
		if !strings.Contains(contents, "main.version") {
			t.Errorf("%s does not inject the main.version linker symbol", name)
		}
		if strings.Contains(contents, "-X github.com/sempeters/i18n/cmd/") {
			t.Errorf("%s uses an ineffective module-path symbol for a main package", name)
		}
	}
}

func TestRequiredMakeTargets(t *testing.T) {
	makefile := string(readRepositoryFile(t, "Makefile"))
	for _, target := range []string{
		"build", "test", "lint", "license", "release", "conformance", "e2e",
		"benchmark", "security", "restore-drill", "phase-gate", "traceability-check",
	} {
		pattern := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(target) + `:`)
		if !pattern.MatchString(makefile) {
			t.Errorf("Makefile target %q is missing", target)
		}
	}
}

func TestMissingSuitesFailHonestly(t *testing.T) {
	for _, test := range []struct {
		kind          string
		selector      string
		expectedKind  summary.Kind
		expectedSuite string
		expectedPath  string
	}{
		{kind: "conformance", selector: "not_implemented", expectedKind: summary.KindConformance, expectedSuite: "not_implemented", expectedPath: "scripts/conformance/not_implemented.sh"},
		{kind: "e2e", selector: "not_implemented", expectedKind: summary.KindE2E, expectedSuite: "not_implemented", expectedPath: "scripts/e2e/not_implemented.sh"},
		{kind: "benchmark", selector: "not_implemented", expectedKind: summary.KindBenchmark, expectedSuite: "not_implemented", expectedPath: "scripts/benchmark/not_implemented.sh"},
		{kind: "security", selector: "not_implemented", expectedKind: summary.KindSecurity, expectedSuite: "not_implemented", expectedPath: "scripts/security/not_implemented.sh"},
		{kind: "restore-drill", selector: "sqlite", expectedKind: summary.KindRestoreDrill, expectedSuite: "sqlite", expectedPath: "scripts/restore-drill/sqlite.sh"},
		{kind: "phase-gate", selector: "0", expectedKind: summary.KindPhaseGate, expectedSuite: "0", expectedPath: "scripts/phase-gate/0.sh"},
		{kind: "traceability-check", expectedKind: summary.KindTraceabilityCheck, expectedSuite: "traceability-check", expectedPath: "scripts/traceability-check.sh"},
	} {
		t.Run(test.kind, func(t *testing.T) {
			// The isolated root contains no suite implementations. Real restore,
			// phase-gate, or traceability paths may exist without changing this test.
			root := newDispatcherSuiteRepository(t)
			arguments := []string{filepath.Join(root, "scripts/build/run-suite.sh"), test.kind}
			if test.selector != "" {
				arguments = append(arguments, test.selector)
			}
			command := exec.Command("bash", arguments...)
			command.Dir = root
			command.Env = append(os.Environ(), "I18N_EVIDENCE_DIR="+filepath.Join(t.TempDir(), "evidence"))
			var stderr bytes.Buffer
			command.Stderr = &stderr
			output, err := command.Output()
			assertExitCode(t, err, 3)
			envelope, validationErr := summary.ValidateJSON(output)
			if validationErr != nil {
				t.Fatalf("missing suite returned invalid envelope: %v; JSON: %s", validationErr, output)
			}
			if envelope.Status != summary.StatusNotImplemented || envelope.Kind != test.expectedKind || envelope.Suite != test.expectedSuite {
				t.Fatalf("unexpected missing-suite envelope: %+v", envelope)
			}
			if !strings.Contains(stderr.String(), "not implemented") || !strings.Contains(stderr.String(), test.expectedPath) {
				t.Fatalf("missing suite error is not actionable: %s", stderr.String())
			}
		})
	}
}

func TestInvalidSuiteInvocationFailsHonestly(t *testing.T) {
	for _, test := range []struct {
		kind     string
		selector string
	}{
		{kind: "conformance"},
		{kind: "restore-drill", selector: "oracle"},
	} {
		t.Run(test.kind, func(t *testing.T) {
			root := repositoryRoot(t)
			arguments := []string{filepath.Join(root, "scripts/build/run-suite.sh"), test.kind}
			if test.selector != "" {
				arguments = append(arguments, test.selector)
			}
			command := exec.Command("bash", arguments...)
			output, err := command.Output()
			assertExitCode(t, err, 2)
			envelope, validationErr := summary.ValidateJSON(output)
			if validationErr != nil {
				t.Fatalf("invalid invocation returned invalid envelope: %v; JSON: %s", validationErr, output)
			}
			if envelope.Status != summary.StatusInvalidInvocation {
				t.Fatalf("invalid invocation status = %q", envelope.Status)
			}
		})
	}
}

func assertExitCode(t *testing.T, err error, expected int) {
	t.Helper()
	if err == nil {
		t.Fatalf("command returned success, want exit %d", expected)
	}
	exitError, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("command error = %v, want process exit %d", err, expected)
	}
	if exitError.ExitCode() != expected {
		t.Fatalf("command exit = %d, want %d", exitError.ExitCode(), expected)
	}
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	return root
}

func readRepositoryFile(t *testing.T, name string) []byte {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(repositoryRoot(t), name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return contents
}
