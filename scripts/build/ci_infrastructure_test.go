package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestExistingVerificationTargetsAreWired(t *testing.T) {
	makefile := string(readRepositoryFile(t, "Makefile"))
	for _, required := range []string{
		"test: test-web test-go test-contract test-architecture",
		"bash docs/contract/tests/run.sh",
		"--package=@stoplight/spectral-cli@$(SPECTRAL_CLI_VERSION)",
		"--package=@stoplight/spectral-rulesets@$(SPECTRAL_RULESETS_VERSION)",
		"SPECTRAL_CLI_VERSION ?= 6.17.1",
		"SPECTRAL_RULESETS_VERSION ?= 1.23.1",
		"bash scripts/build/go-packages.sh --go-files | xargs gofmt -l",
		"$(GO) test -race -count=1 ./tests/architecture",
		"build-server: web-build-embedded",
		"$(NPM) --prefix web test",
		"$(NPM) --prefix web run build:embedded",
		"$(EVIDENCE_ABS)/contract/spectral.json",
	} {
		if !strings.Contains(makefile, required) {
			t.Errorf("Makefile does not contain %q", required)
		}
	}
}

func TestCLIBuildStaysIndependentOfNode(t *testing.T) {
	makefile := string(readRepositoryFile(t, "Makefile"))
	start := strings.Index(makefile, "build-cli:\n")
	if start < 0 {
		t.Fatal("build-cli target is missing")
	}
	remainder := makefile[start+len("build-cli:\n"):]
	end := strings.Index(remainder, "\n\n")
	if end < 0 {
		t.Fatal("build-cli recipe is not terminated")
	}
	recipe := remainder[:end]
	for _, forbidden := range []string{"web-build", "npm", "NPM", "web-install"} {
		if strings.Contains(recipe, forbidden) {
			t.Errorf("build-cli recipe unexpectedly depends on Node/web tool %q", forbidden)
		}
	}
}

func TestCIUsesIsolatedPostgresAndRetainsEvidence(t *testing.T) {
	const dsn = "postgresql://i18n_phase0:2f2c7a61465a57e216757a14c76c41856e6b41984e91de62@127.0.0.1:15433/i18n_phase0?sslmode=disable"
	for _, name := range []string{".github/workflows/ci.yml", ".github/workflows/release.yml"} {
		t.Run(name, func(t *testing.T) {
			workflow := string(readRepositoryFile(t, name))
			for _, required := range []string{
				"postgres:16.10-bookworm@sha256:38471f330eb885e04de130b768d6db4e10469e2311879c7e5c699f6d2d8a1c74",
				"- 15433:5432",
				"I18N_CONFORMANCE_POSTGRES_DSN: " + dsn,
				"I18N_CONFORMANCE_REQUIRE_POSTGRES: \"1\"",
				"I18N_POSTGRES_DSN: " + dsn,
				"I18N_REQUIRE_POSTGRES: \"1\"",
				".tmp/build/evidence/",
				".tmp/verification-evidence/",
			} {
				if !strings.Contains(workflow, required) {
					t.Errorf("workflow does not contain %q", required)
				}
			}
			if count := strings.Count(workflow, dsn); count != 2 {
				t.Errorf("DSN occurs %d times, want identical canonical and compatibility values exactly twice", count)
			}
		})
	}
	ci := string(readRepositoryFile(t, ".github/workflows/ci.yml"))
	if !strings.Contains(ci, "make conformance SUITE=harness_smoke") {
		t.Error("CI does not run the dual-backend conformance dispatcher")
	}
}

func TestGoPackageFileModeCoversCurrentInfrastructurePackages(t *testing.T) {
	root := repositoryRoot(t)
	command := exec.Command("bash", filepath.Join(root, "scripts/build/go-packages.sh"), "--go-files")
	command.Dir = root
	output, err := command.Output()
	if err != nil {
		t.Fatalf("list first-party Go files: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	seen := make(map[string]bool, len(lines))
	for _, line := range lines {
		if line == "" || seen[line] {
			t.Fatalf("empty or duplicate Go file in enumerator output: %q", line)
		}
		seen[line] = true
		if !filepath.IsAbs(line) || filepath.Ext(line) != ".go" {
			t.Errorf("invalid Go file entry %q", line)
		}
		if _, err := os.Stat(line); err != nil {
			t.Errorf("enumerated file %q: %v", line, err)
		}
	}
	for _, name := range []string{
		"cmd/conformance/main.go",
		"cmd/server/main.go",
		"scripts/build/main.go",
		"scripts/build/summary/catalog.go",
		"tests/architecture/import_graph_test.go",
	} {
		path := filepath.Join(root, name)
		if !seen[path] {
			t.Errorf("Go file enumerator omitted %s", name)
		}
	}
	optional := filepath.Join(root, "cmd/benchmarkreport/adapter.go")
	if _, err := os.Stat(optional); err == nil && !seen[optional] {
		t.Error("Go file enumerator omitted cmd/benchmarkreport/adapter.go")
	}
}
