package conformance

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/storage"
)

func TestBackendConfigsFromEnvKeepPostgreSQLDSNOutOfSQLite_ARC_003(t *testing.T) {
	t.Setenv(EnvBackends, "sqlite,postgres")
	t.Setenv(EnvConformancePostgresDSN, "postgresql://user:secret@db.example/i18n")
	t.Setenv(EnvPostgresDSN, "")
	t.Setenv(EnvPostgresURL, "")
	t.Setenv(EnvLegacyPostgres, "")
	t.Setenv(EnvConformanceRequirePostgres, "true")
	t.Setenv(EnvRequirePostgres, "")
	configs, err := BackendConfigsFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 2 {
		t.Fatalf("got %d backend configs, want 2", len(configs))
	}
	if configs[0].Backend != storage.BackendSQLite || configs[0].DSN != "" {
		t.Fatalf("SQLite config received another backend's DSN: %+v", configs[0])
	}
	if configs[1].Backend != storage.BackendPostgreSQL || configs[1].DSN == "" || !configs[1].Required {
		t.Fatalf("PostgreSQL config = %+v", configs[1])
	}
}

// lookupFrom builds a lookup function from a name/value map, mirroring
// os.LookupEnv semantics (present means the key exists, even when empty).
func lookupFrom(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, present := values[name]
		return value, present
	}
}

func TestResolvePostgreSQLDSNCanonicalOnly(t *testing.T) {
	resolution, err := ResolvePostgreSQLDSN(lookupFrom(map[string]string{
		EnvConformancePostgresDSN: "postgresql://canonical",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Value != "postgresql://canonical" || resolution.Source != EnvConformancePostgresDSN {
		t.Fatalf("resolution = %+v", resolution)
	}
	if len(resolution.Warnings) != 0 {
		t.Fatalf("canonical-only resolution produced warnings: %+v", resolution.Warnings)
	}
}

func TestResolvePostgreSQLDSNAliasOnlyWarns(t *testing.T) {
	for _, alias := range []string{EnvPostgresDSN, EnvPostgresURL, EnvLegacyPostgres} {
		t.Run(alias, func(t *testing.T) {
			resolution, err := ResolvePostgreSQLDSN(lookupFrom(map[string]string{alias: "postgresql://alias"}))
			if err != nil {
				t.Fatal(err)
			}
			if resolution.Value != "postgresql://alias" || resolution.Source != alias {
				t.Fatalf("resolution = %+v", resolution)
			}
			if len(resolution.Warnings) != 1 || resolution.Warnings[0].Code != "deprecated_environment_alias" ||
				resolution.Warnings[0].Canonical != EnvConformancePostgresDSN || resolution.Warnings[0].Alias != alias {
				t.Fatalf("warnings = %+v, want one deprecated_environment_alias for %s", resolution.Warnings, alias)
			}
		})
	}
}

func TestResolvePostgreSQLDSNIdenticalCanonicalAndAliasAccepted(t *testing.T) {
	// CI workflows set the canonical name and the deprecated alias to the same
	// value; this must be accepted with a deprecation warning, never a conflict.
	resolution, err := ResolvePostgreSQLDSN(lookupFrom(map[string]string{
		EnvConformancePostgresDSN: "postgresql://same",
		EnvPostgresDSN:            "postgresql://same",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Value != "postgresql://same" || resolution.Source != EnvConformancePostgresDSN {
		t.Fatalf("resolution = %+v", resolution)
	}
	if len(resolution.Warnings) != 1 || resolution.Warnings[0].Alias != EnvPostgresDSN {
		t.Fatalf("warnings = %+v, want one warning for the alias", resolution.Warnings)
	}
}

func TestResolvePostgreSQLDSNConflictDoesNotEchoValues(t *testing.T) {
	resolution, err := ResolvePostgreSQLDSN(lookupFrom(map[string]string{
		EnvConformancePostgresDSN: "postgres://one",
		EnvPostgresDSN:            "postgres://two",
	}))
	if err == nil {
		t.Fatalf("conflicting aliases accepted: %+v", resolution)
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("error type = %T, want *ConfigError", err)
	}
	if configErr.Code != "environment_alias_conflict" {
		t.Fatalf("code = %q, want environment_alias_conflict", configErr.Code)
	}
	for _, secret := range []string{"postgres://one", "postgres://two"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error echoes DSN value %q: %s", secret, err.Error())
		}
	}
	for _, name := range []string{EnvConformancePostgresDSN, EnvPostgresDSN} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("error does not name %s: %s", name, err.Error())
		}
	}
}

func TestResolvePostgreSQLDSNEmptyValuesAreUnset(t *testing.T) {
	resolution, err := ResolvePostgreSQLDSN(lookupFrom(map[string]string{
		EnvConformancePostgresDSN: "",
		EnvPostgresDSN:            "postgresql://alias",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Value != "postgresql://alias" || resolution.Source != EnvPostgresDSN {
		t.Fatalf("resolution = %+v, want the non-empty alias to win over an empty canonical", resolution)
	}

	empty, err := ResolvePostgreSQLDSN(lookupFrom(map[string]string{EnvConformancePostgresDSN: ""}))
	if err != nil {
		t.Fatal(err)
	}
	if empty.Value != "" || empty.Source != "" {
		t.Fatalf("empty-only resolution = %+v, want no selection", empty)
	}
}

func TestResolvePostgreSQLDSNMissingIsNotAnError(t *testing.T) {
	resolution, err := ResolvePostgreSQLDSN(lookupFrom(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Value != "" {
		t.Fatalf("resolution = %+v, want empty DSN", resolution)
	}
}

func TestResolveRequirePostgres(t *testing.T) {
	t.Run("unset is false", func(t *testing.T) {
		required, warnings, err := ResolveRequirePostgres(lookupFrom(map[string]string{}))
		if err != nil || required || len(warnings) != 0 {
			t.Fatalf("required=%t warnings=%+v err=%v", required, warnings, err)
		}
	})
	t.Run("canonical true", func(t *testing.T) {
		required, warnings, err := ResolveRequirePostgres(lookupFrom(map[string]string{EnvConformanceRequirePostgres: "1"}))
		if err != nil || !required || len(warnings) != 0 {
			t.Fatalf("required=%t warnings=%+v err=%v", required, warnings, err)
		}
	})
	t.Run("deprecated alias warns", func(t *testing.T) {
		required, warnings, err := ResolveRequirePostgres(lookupFrom(map[string]string{EnvRequirePostgres: "true"}))
		if err != nil || !required {
			t.Fatalf("required=%t err=%v", required, err)
		}
		if len(warnings) != 1 || warnings[0].Alias != EnvRequirePostgres || warnings[0].Canonical != EnvConformanceRequirePostgres {
			t.Fatalf("warnings = %+v", warnings)
		}
	})
	t.Run("identical canonical and alias accepted", func(t *testing.T) {
		required, _, err := ResolveRequirePostgres(lookupFrom(map[string]string{
			EnvConformanceRequirePostgres: "1",
			EnvRequirePostgres:            "1",
		}))
		if err != nil || !required {
			t.Fatalf("required=%t err=%v", required, err)
		}
	})
	t.Run("differing values conflict", func(t *testing.T) {
		_, _, err := ResolveRequirePostgres(lookupFrom(map[string]string{
			EnvConformanceRequirePostgres: "1",
			EnvRequirePostgres:            "0",
		}))
		var configErr *ConfigError
		if !errors.As(err, &configErr) || configErr.Code != "environment_alias_conflict" {
			t.Fatalf("err = %v, want environment_alias_conflict ConfigError", err)
		}
	})
	t.Run("invalid boolean", func(t *testing.T) {
		_, _, err := ResolveRequirePostgres(lookupFrom(map[string]string{EnvConformanceRequirePostgres: "maybe"}))
		var configErr *ConfigError
		if !errors.As(err, &configErr) {
			t.Fatalf("err = %v, want a *ConfigError", err)
		}
		if configErr.Code != "invalid_value" {
			t.Fatalf("code = %q, want invalid_value", configErr.Code)
		}
		if !strings.Contains(err.Error(), EnvConformanceRequirePostgres) {
			t.Fatalf("err = %v, want a boolean parse error naming the canonical variable", err)
		}
	})
}

// TestResolveHarnessAliasPairs exercises the ADR-0018 section 2.2 rule for the
// suite selector, summary file, and go binary pairs: canonical wins, identical
// alias values are accepted with a deprecated_environment_alias warning,
// differing values are an environment_alias_conflict that never echoes values,
// and empty values count as unset.
func TestResolveHarnessAliasPairs(t *testing.T) {
	pairs := []struct {
		name      string
		canonical string
		alias     string
		resolve   func(func(string) (string, bool)) (Resolution, error)
	}{
		{"suite selector", EnvConformanceSuite, EnvSuiteSelector, ResolveSuiteSelector},
		{"summary file", EnvConformanceSummaryFile, EnvSummaryFile, ResolveSummaryFile},
		{"go binary", EnvConformanceGoBinary, EnvGo, ResolveGoBinary},
	}
	for _, pair := range pairs {
		t.Run(pair.name, func(t *testing.T) {
			t.Run("canonical only", func(t *testing.T) {
				resolution, err := pair.resolve(lookupFrom(map[string]string{pair.canonical: "value"}))
				if err != nil {
					t.Fatal(err)
				}
				if resolution.Value != "value" || resolution.Source != pair.canonical || len(resolution.Warnings) != 0 {
					t.Fatalf("resolution = %+v", resolution)
				}
			})
			t.Run("alias only warns", func(t *testing.T) {
				resolution, err := pair.resolve(lookupFrom(map[string]string{pair.alias: "value"}))
				if err != nil {
					t.Fatal(err)
				}
				if resolution.Value != "value" || resolution.Source != pair.alias {
					t.Fatalf("resolution = %+v", resolution)
				}
				if len(resolution.Warnings) != 1 || resolution.Warnings[0].Code != "deprecated_environment_alias" ||
					resolution.Warnings[0].Canonical != pair.canonical || resolution.Warnings[0].Alias != pair.alias {
					t.Fatalf("warnings = %+v", resolution.Warnings)
				}
			})
			t.Run("identical canonical and alias accepted with warning", func(t *testing.T) {
				resolution, err := pair.resolve(lookupFrom(map[string]string{pair.canonical: "value", pair.alias: "value"}))
				if err != nil {
					t.Fatal(err)
				}
				if resolution.Value != "value" || resolution.Source != pair.canonical {
					t.Fatalf("resolution = %+v", resolution)
				}
				if len(resolution.Warnings) != 1 || resolution.Warnings[0].Alias != pair.alias {
					t.Fatalf("warnings = %+v, want one warning for the alias", resolution.Warnings)
				}
			})
			t.Run("differing values conflict without echo", func(t *testing.T) {
				_, err := pair.resolve(lookupFrom(map[string]string{pair.canonical: "alpha-7f3d", pair.alias: "beta-9c2e"}))
				var configErr *ConfigError
				if !errors.As(err, &configErr) || configErr.Code != "environment_alias_conflict" {
					t.Fatalf("err = %v, want environment_alias_conflict ConfigError", err)
				}
				for _, sentinel := range []string{"alpha-7f3d", "beta-9c2e"} {
					if strings.Contains(err.Error(), sentinel) {
						t.Fatalf("error echoes value %q: %s", sentinel, err.Error())
					}
				}
				for _, name := range []string{pair.canonical, pair.alias} {
					if !strings.Contains(err.Error(), name) {
						t.Fatalf("error does not name %s: %s", name, err.Error())
					}
				}
			})
			t.Run("empty canonical is unset", func(t *testing.T) {
				resolution, err := pair.resolve(lookupFrom(map[string]string{pair.canonical: "", pair.alias: "value"}))
				if err != nil {
					t.Fatal(err)
				}
				if resolution.Value != "value" || resolution.Source != pair.alias {
					t.Fatalf("resolution = %+v, want the alias to win over an empty canonical", resolution)
				}
			})
			t.Run("unset resolves empty without error", func(t *testing.T) {
				resolution, err := pair.resolve(lookupFrom(map[string]string{}))
				if err != nil {
					t.Fatal(err)
				}
				if resolution.Value != "" || resolution.Source != "" || len(resolution.Warnings) != 0 {
					t.Fatalf("resolution = %+v", resolution)
				}
			})
		})
	}
}

func TestBackendConfigsFromEnvPropagatesAliasConflict(t *testing.T) {
	t.Setenv(EnvBackends, "sqlite,postgres")
	t.Setenv(EnvConformancePostgresDSN, "postgres://one")
	t.Setenv(EnvPostgresDSN, "postgres://two")
	t.Setenv(EnvPostgresURL, "")
	t.Setenv(EnvLegacyPostgres, "")
	t.Setenv(EnvConformanceRequirePostgres, "")
	t.Setenv(EnvRequirePostgres, "")
	_, err := BackendConfigsFromEnv()
	var configErr *ConfigError
	if !errors.As(err, &configErr) || configErr.Code != "environment_alias_conflict" {
		t.Fatalf("err = %v, want environment_alias_conflict ConfigError", err)
	}
}

// TestEnvironmentAliasesV1ConformanceLoaderFixture executes the fixture cases
// owned by the conformance harness (loader "conformance") against
// ResolvePostgreSQLDSN, closing the loop between the published contract
// artifact, the production loader (internal/config), and this harness.
func TestEnvironmentAliasesV1ConformanceLoaderFixture(t *testing.T) {
	path := filepath.Join("..", "docs", "contract", "fixtures", "config", "environment-aliases-v1.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read contract fixture %s: %v", path, err)
	}
	var fixture struct {
		Kind  string `json:"kind"`
		Cases []struct {
			Name     string            `json:"name"`
			Loader   string            `json:"loader"`
			Values   map[string]string `json:"values"`
			Expected struct {
				Status string `json:"status"`
				Code   string `json:"code"`
			} `json:"expected"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("decode contract fixture: %v", err)
	}
	if fixture.Kind != "environment-alias-cases" {
		t.Fatalf("fixture kind = %q, want environment-alias-cases", fixture.Kind)
	}
	executed := 0
	for _, tc := range fixture.Cases {
		if tc.Loader != "conformance" {
			continue
		}
		executed++
		t.Run(tc.Name, func(t *testing.T) {
			values := make(map[string]string, len(tc.Values))
			for name, value := range tc.Values {
				values[name] = value
			}
			// Sort for deterministic conflict-pair reporting.
			names := make([]string, 0, len(values))
			for name := range values {
				names = append(names, name)
			}
			sort.Strings(names)
			resolution, err := ResolvePostgreSQLDSN(lookupFrom(values))
			switch tc.Expected.Status {
			case "error":
				if err == nil {
					t.Fatalf("expected error %q, got resolution %+v", tc.Expected.Code, resolution)
				}
				var configErr *ConfigError
				if !errors.As(err, &configErr) || configErr.Code != tc.Expected.Code {
					t.Fatalf("err = %v, want code %q", err, tc.Expected.Code)
				}
			default:
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
	if executed == 0 {
		t.Fatal("fixture contains no conformance-loader cases")
	}
}
