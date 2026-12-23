package architecture_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// productionHarnessRootFixtures is deliberately independent of the guard's
// harness allowlist. It covers current non-harness roots, planned ADR-0002
// roots, and unlisted future roots so the mutation test proves default denial.
var productionHarnessRootFixtures = []string{
	// Current production and non-harness tooling roots.
	modulePath + "/cmd/i18nctl",
	modulePath + "/cmd/server",
	modulePath + "/cmd/server/spa",
	modulePath + "/internal/canonical",
	modulePath + "/internal/spaassets",
	modulePath + "/internal/storage",
	modulePath + "/internal/storage/contract",
	modulePath + "/internal/storage/postgres",
	modulePath + "/internal/storage/sqlite",
	modulePath + "/scripts/build",
	modulePath + "/scripts/build/summary",
	modulePath + "/scripts/build/summarycmd",

	// Planned production roots from ADR-0002 and the public client boundary.
	modulePath + "/api/client",
	modulePath + "/internal/api",
	modulePath + "/internal/audit",
	modulePath + "/internal/config",
	modulePath + "/internal/domain",
	modulePath + "/internal/jobs",
	modulePath + "/internal/outbox",
	modulePath + "/internal/port",
	modulePath + "/internal/provider/google",
	modulePath + "/internal/realtime",
	modulePath + "/internal/service",

	// Unlisted roots and harness-name lookalikes must not inherit an exemption.
	modulePath,
	modulePath + "/benchmarkish",
	modulePath + "/cmd/benchmarkish",
	modulePath + "/cmd/future",
	modulePath + "/future",
	modulePath + "/internal/future",
	modulePath + "/internal/testutilish",
}

func TestProductionHarnessDependencyMutations_ARC_004(t *testing.T) {
	root := newHarnessDependencyMutationModule(t)
	packages, output, err := listPackages(root, "./...")
	if err != nil {
		t.Fatalf("go list for mutation fixture: %v\n%s", err, output)
	}
	if violations := packageLoadViolations(packages); len(violations) != 0 {
		t.Fatalf("mutation fixture did not load cleanly: %v\n%s", violations, output)
	}

	graph := makeGraph(packages)
	violations := prohibitedEdgeViolations(graph)
	targets := []string{testutilRoot, benchmarkRoot + "/metrics"}
	wantViolations := len(productionHarnessRootFixtures) * len(targets)
	if len(violations) != wantViolations {
		t.Errorf("mutation fixture produced %d prohibited edges, want %d: %v", len(violations), wantViolations, violations)
	}

	for _, from := range productionHarnessRootFixtures {
		for _, to := range targets {
			name := strings.TrimPrefix(from, modulePath) + "_to_" + strings.TrimPrefix(to, modulePath)
			name = strings.NewReplacer("/", "_", ".", "_").Replace(name)
			t.Run(name, func(t *testing.T) {
				if !graph.hasEdge(from, to) {
					t.Fatalf("mutation edge %s -> %s is missing from go list output", from, to)
				}
				if reason := prohibitedHarnessDependencyEdge(from, to); reason == "" {
					t.Errorf("new production harness guard accepted mutation %s -> %s", from, to)
				}
				if !hasEdgeViolation(violations, from, to) {
					t.Errorf("main graph violation path did not reject mutation %s -> %s", from, to)
				}
			})
		}
	}

	t.Run("test_go_files_are_not_production_edges", func(t *testing.T) {
		const testOnlyPath = modulePath + "/internal/testonly"
		var testOnly *listedPackage
		for index := range packages {
			if packages[index].ImportPath == testOnlyPath {
				testOnly = &packages[index]
				break
			}
		}
		if testOnly == nil {
			t.Fatalf("test-only fixture package %s is missing", testOnlyPath)
		}
		for _, to := range targets {
			if !containsString(testOnly.TestImports, to) {
				t.Errorf("internal _test.go mutation %s is missing from TestImports", to)
			}
			if !containsString(testOnly.XTestImports, to) {
				t.Errorf("external _test.go mutation %s is missing from XTestImports", to)
			}
			if graph.hasEdge(testOnlyPath, to) {
				t.Errorf("test-only import %s -> %s leaked into the production graph", testOnlyPath, to)
			}
			if hasEdgeViolation(violations, testOnlyPath, to) {
				t.Errorf("test-only import %s -> %s caused a production violation", testOnlyPath, to)
			}
		}
	})
}

func TestAllowedHarnessDependencies_ARC_004(t *testing.T) {
	tests := []struct {
		name string
		from string
		to   string
	}{
		{name: "benchmark_uses_testutil", from: benchmarkRoot + "/runner", to: testutilRoot},
		{name: "benchmark_uses_benchmark", from: benchmarkRoot + "/runner", to: benchmarkRoot + "/metrics"},
		{name: "backendsmoke_uses_benchmark", from: modulePath + "/cmd/backendsmoke", to: benchmarkRoot + "/backendsmoke"},
		{name: "benchmark_command_uses_benchmark", from: modulePath + "/cmd/benchmark", to: benchmarkRoot + "/commands"},
		{name: "benchmark_report_uses_benchmark", from: modulePath + "/cmd/benchmarkreport", to: benchmarkRoot + "/metrics"},
		{name: "conformance_command_uses_testutil", from: modulePath + "/cmd/conformance", to: testutilRoot},
		{name: "conformance_uses_testutil", from: modulePath + "/conformance", to: testutilRoot},
		{name: "testutil_uses_benchmark", from: testutilRoot, to: benchmarkRoot + "/metrics"},
		{name: "architecture_uses_testutil", from: modulePath + "/tests/architecture", to: testutilRoot},
		{name: "architecture_uses_benchmark", from: modulePath + "/tests/architecture", to: benchmarkRoot + "/metrics"},
		{name: "harness_uses_testutil", from: modulePath + "/tests/harness", to: testutilRoot},
		{name: "harness_uses_benchmark", from: modulePath + "/tests/harness", to: benchmarkRoot + "/metrics"},
		{name: "external_importer_is_out_of_scope", from: "example.com/production", to: testutilRoot},
		{name: "testutil_lookalike_target", from: modulePath + "/internal/canonical", to: modulePath + "/internal/testutilish"},
		{name: "benchmark_lookalike_target", from: modulePath + "/internal/canonical", to: modulePath + "/benchmarkish"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if reason := prohibitedHarnessDependencyEdge(test.from, test.to); reason != "" {
				t.Errorf("new production harness guard rejected allowed edge %s -> %s: %s", test.from, test.to, reason)
			}
			if reason := prohibitedEdge(test.from, test.to); reason != "" {
				t.Errorf("complete guard rejected allowed edge %s -> %s: %s", test.from, test.to, reason)
			}
		})
	}
}

func newHarnessDependencyMutationModule(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeArchitectureFixture(t, root, "go.mod", "module "+modulePath+"\n\ngo 1.27.5\n")

	targets := []string{testutilRoot, benchmarkRoot + "/metrics"}
	for _, target := range targets {
		writeArchitectureFixturePackage(t, root, target, "doc.go", "package fixture\n")
	}

	mutation := fmt.Sprintf("package fixture\n\nimport (\n\t_ %q\n\t_ %q\n)\n", targets[0], targets[1])
	for _, from := range productionHarnessRootFixtures {
		writeArchitectureFixturePackage(t, root, from, "mutation.go", mutation)
	}

	const testOnlyPath = modulePath + "/internal/testonly"
	writeArchitectureFixturePackage(t, root, testOnlyPath, "doc.go", "package fixture\n")
	writeArchitectureFixturePackage(t, root, testOnlyPath, "internal_test.go", mutation)
	writeArchitectureFixturePackage(t, root, testOnlyPath, "external_test.go", strings.Replace(mutation, "package fixture", "package fixture_test", 1))
	return root
}

func writeArchitectureFixturePackage(t *testing.T, root, importPath, name, contents string) {
	t.Helper()
	if importPath != modulePath && !within(importPath, modulePath) {
		t.Fatalf("fixture import path %s is outside %s", importPath, modulePath)
	}
	relative := strings.TrimPrefix(strings.TrimPrefix(importPath, modulePath), "/")
	if relative == "" {
		relative = "."
	}
	directory := filepath.Join(root, filepath.FromSlash(relative))
	writeArchitectureFixture(t, directory, name, contents)
}

func writeArchitectureFixture(t *testing.T, directory, name, contents string) {
	t.Helper()
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatalf("create fixture directory %s: %v", directory, err)
	}
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write fixture %s: %v", path, err)
	}
}

func hasEdgeViolation(violations []string, from, to string) bool {
	prefix := fmt.Sprintf("prohibited edge %s -> %s:", from, to)
	for _, violation := range violations {
		if strings.HasPrefix(violation, prefix) {
			return true
		}
	}
	return false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
