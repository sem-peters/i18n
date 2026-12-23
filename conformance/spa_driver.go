package conformance

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// spa_driver.go is the Go half of the SPA end-to-end driver (P2-010). It
// execs the Playwright driver (web/e2e/driver.mjs) against a real httptest
// server carrying the production HTTP surface and the generated SPA bundle,
// speaks the driver's NDJSON pause/check/result protocol, and returns the
// asserted checks and captures to the suite case.
//
// Prerequisites (node, the driver script, the playwright module, a chromium
// build, and the generated SPA dist) are verified by SPADriverAvailable;
// suite runner tests skip cleanly when they are absent, while the e2e
// wrappers provision them before invoking the adapter.

// spaCheck is one asserted driver observation.
type spaCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// spaDriverEvent is one NDJSON protocol event from the driver.
type spaDriverEvent struct {
	Event    string         `json:"event"`
	Name     string         `json:"name"`
	OK       bool           `json:"ok"`
	Detail   string         `json:"detail"`
	Checks   []spaCheck     `json:"checks"`
	Captures map[string]any `json:"captures"`
}

// spaDriverResult is the outcome of one driver invocation.
type spaDriverResult struct {
	Checks   []spaCheck
	Captures map[string]any
}

// spaDriver locates the node runtime and the driver script.
type spaDriver struct {
	root     string
	nodePath string
}

// repositoryRoot walks up from the working directory to the go.mod root.
func repositoryRoot() (string, error) {
	directory, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if info, statErr := os.Stat(filepath.Join(directory, "go.mod")); statErr == nil && !info.IsDir() {
			return directory, nil
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return "", fmt.Errorf("could not locate repository go.mod from working directory")
		}
		directory = parent
	}
}

// playwrightBrowsersPath returns the browser cache root Playwright reads.
func playwrightBrowsersPath() string {
	if override := strings.TrimSpace(os.Getenv("PLAYWRIGHT_BROWSERS_PATH")); override != "" {
		return override
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(cacheDir, "ms-playwright")
}

// newSPADriver resolves the driver prerequisites that do not depend on the
// environment provisioning (node on PATH, repository root).
func newSPADriver(t *testing.T) *spaDriver {
	t.Helper()
	root, err := repositoryRoot()
	if err != nil {
		t.Fatalf("spa driver: %v", err)
	}
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("spa driver: node not on PATH: %v", err)
	}
	return &spaDriver{root: root, nodePath: nodePath}
}

// SPADriverAvailable reports whether every SPA driver prerequisite is
// present, describing the first missing one. Suite runner tests use it to
// skip cleanly on hosts without the browser tooling; the e2e wrappers
// provision everything before invoking the adapter.
func SPADriverAvailable(root string) error {
	if _, err := exec.LookPath("node"); err != nil {
		return fmt.Errorf("node is not on PATH (install Node 24.24.0 or run the e2e wrapper)")
	}
	driver := filepath.Join(root, "web", "e2e", "driver.mjs")
	if _, err := os.Stat(driver); err != nil {
		return fmt.Errorf("SPA driver script missing: %s", driver)
	}
	playwrightModule := filepath.Join(root, "web", "e2e", "node_modules", "playwright")
	if _, err := os.Stat(playwrightModule); err != nil {
		return fmt.Errorf("playwright module not installed (run: npm --prefix web/e2e ci): %s", playwrightModule)
	}
	browsersPath := playwrightBrowsersPath()
	matches, err := filepath.Glob(filepath.Join(browsersPath, "chromium*"))
	if err != nil || len(matches) == 0 {
		return fmt.Errorf("no chromium build under %s (run: npx --prefix web/e2e playwright install chromium)", browsersPath)
	}
	distIndex := filepath.Join(root, "cmd", "server", "spa", "dist", "index.html")
	if _, err := os.Stat(distIndex); err != nil {
		return fmt.Errorf("generated SPA bundle missing (run: npm --prefix web run build:embedded): %s", distIndex)
	}
	return nil
}

// run executes one driver scenario against baseURL. onPause is invoked at
// every driver pause point; a nil onPause continues immediately, and a
// non-nil error aborts the driver. The context bounds the whole invocation.
func (d *spaDriver) run(
	ctx context.Context,
	t *testing.T,
	scenario string,
	baseURL string,
	config map[string]any,
	onPause func(name string) error,
) (spaDriverResult, error) {
	t.Helper()
	configJSON, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("spa driver: marshal config: %v", err)
	}
	driverPath := filepath.Join(d.root, "web", "e2e", "driver.mjs")
	command := exec.CommandContext(ctx, d.nodePath, driverPath,
		"--scenario", scenario,
		"--base-url", baseURL,
		"--config", string(configJSON),
	)
	command.Dir = d.root
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatalf("spa driver: stdin pipe: %v", err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatalf("spa driver: stdout pipe: %v", err)
	}
	var stderr strings.Builder
	command.Stderr = &stderr

	if err := command.Start(); err != nil {
		t.Fatalf("spa driver: start: %v", err)
	}

	result := spaDriverResult{Captures: map[string]any{}}
	var protocolErr error
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		var event spaDriverEvent
		if err := json.Unmarshal(line, &event); err != nil {
			protocolErr = fmt.Errorf("spa driver: decode event %q: %w", string(line), err)
			break
		}
		switch event.Event {
		case "pause":
			pauseErr := error(nil)
			if onPause != nil {
				pauseErr = onPause(event.Name)
			}
			if pauseErr != nil {
				_, _ = io.WriteString(stdin, "abort\n")
				protocolErr = pauseErr
			} else {
				_, _ = io.WriteString(stdin, "continue\n")
			}
		case "check":
			result.Checks = append(result.Checks, spaCheck{Name: event.Name, OK: event.OK, Detail: event.Detail})
			t.Logf("spa check %s: ok=%v %s", event.Name, event.OK, event.Detail)
		case "result":
			if len(event.Checks) > 0 {
				result.Checks = event.Checks
			}
			for key, value := range event.Captures {
				result.Captures[key] = value
			}
			if !event.OK {
				protocolErr = fmt.Errorf("spa driver scenario %q reported failed checks", scenario)
			}
		}
	}
	waitErr := command.Wait()
	if protocolErr == nil && waitErr != nil {
		protocolErr = fmt.Errorf("spa driver exited: %v (stderr: %s)", waitErr, stderr.String())
	}
	if protocolErr == nil && scanner.Err() != nil {
		protocolErr = fmt.Errorf("spa driver: read stdout: %w", scanner.Err())
	}
	return result, protocolErr
}

// requireSPAChecks fails the test unless every named check passed.
func requireSPAChecks(t *testing.T, result spaDriverResult, names ...string) {
	t.Helper()
	byName := make(map[string]spaCheck, len(result.Checks))
	for _, check := range result.Checks {
		byName[check.Name] = check
	}
	for _, name := range names {
		check, ok := byName[name]
		if !ok {
			t.Errorf("spa check %q was not reported (have %v)", name, result.Checks)
			continue
		}
		if !check.OK {
			t.Errorf("spa check %q failed: %s", name, check.Detail)
		}
	}
}

// spaCaseContext bounds one driver invocation.
func spaCaseContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	t.Cleanup(cancel)
	return ctx
}
