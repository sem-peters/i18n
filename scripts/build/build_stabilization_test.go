package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseStabilization(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	command := exec.Command("bash", "scripts/build/release-stabilization-test.sh")
	command.Dir = root
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("release stabilization tests failed: %v\n%s", err, output)
	}
	t.Logf("%s", output)
}

func TestDockerfileStabilization(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	contents, err := os.ReadFile(filepath.Join(root, "scripts/build/Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	dockerfile := string(contents)
	for _, required := range []string{
		"FROM --platform=$BUILDPLATFORM node:24.24.0 AS web-build",
		"test \"$(npm --version)\" = \"11.21.3\"",
		"npm --prefix web ci --no-audit --no-fund",
		"COPY web/index.html web/tsconfig.json web/vite.config.ts web/vitest.config.ts ./web/",
		"COPY web/spa ./web/spa",
		"npm --prefix web run build:embedded",
		"test -s cmd/server/spa/dist/index.html",
		"diff -r web/dist cmd/server/spa/dist",
		"COPY internal ./internal",
		"RUN rm -rf cmd/server/spa/dist",
		"COPY --from=web-build /src/cmd/server/spa/dist ./cmd/server/spa/dist",
		"FROM gcr.io/distroless/static-debian13:nonroot",
	} {
		if !strings.Contains(dockerfile, required) {
			t.Errorf("Dockerfile does not contain %q", required)
		}
	}
	runtimeStart := strings.LastIndex(dockerfile, "FROM gcr.io/distroless/static-debian13:nonroot")
	if runtimeStart < 0 {
		t.Fatal("Dockerfile has no distroless production runtime stage")
	}
	runtimeStage := dockerfile[runtimeStart:]
	for _, forbidden := range []string{"node:", "npm ", "npm\t"} {
		if strings.Contains(runtimeStage, forbidden) {
			t.Errorf("production runtime stage contains Node/npm reference %q", forbidden)
		}
	}
}
