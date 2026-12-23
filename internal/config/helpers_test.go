package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// loadForTest loads with a hermetic environment and no default file search so
// tests never depend on the host machine. A zero-argument call must still pass
// an empty (non-nil) environment: a nil slice would make Load read os.Environ.
func loadForTest(t *testing.T, env ...string) (Config, error) {
	t.Helper()
	if env == nil {
		env = []string{}
	}
	return Load(LoadOptions{Environ: env, SearchPaths: []string{}})
}

func mustLoad(t *testing.T, env ...string) Config {
	t.Helper()
	cfg, err := loadForTest(t, env...)
	if err != nil {
		t.Fatalf("Load(%v): %v", env, err)
	}
	return cfg
}

// requireErrorCode asserts that err is a *Error with the wanted code.
func requireErrorCode(t *testing.T, err error, code string) *Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %q, got nil", code)
	}
	var configErr *Error
	if !errors.As(err, &configErr) {
		t.Fatalf("error %v is not a *Error", err)
	}
	if configErr.Code != code {
		t.Fatalf("error code = %q, want %q (error: %v)", configErr.Code, code, err)
	}
	return configErr
}

// writeTempFile writes contents into a fresh temporary directory and returns
// the path.
func writeTempFile(t *testing.T, name, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

// writeSecretFile writes a mode-0600 secret file and returns its path.
func writeSecretFile(t *testing.T, name, contents string) string {
	t.Helper()
	return writeTempFile(t, name, contents)
}

// loadWithYAML loads configuration from an injected YAML file plus optional
// environment overrides.
func loadWithYAML(t *testing.T, yaml string, env ...string) (Config, error) {
	t.Helper()
	path := writeTempFile(t, "i18n.yaml", yaml)
	entries := append([]string{}, env...)
	return Load(LoadOptions{ConfigFile: path, Environ: entries, SearchPaths: []string{}})
}

func mustLoadWithYAML(t *testing.T, yaml string, env ...string) Config {
	t.Helper()
	cfg, err := loadWithYAML(t, yaml, env...)
	if err != nil {
		t.Fatalf("Load with YAML: %v", err)
	}
	return cfg
}
