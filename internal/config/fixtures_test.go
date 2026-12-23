package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

// TestEnvironmentAliasesV1Fixture executes the published contract fixture
// docs/contract/fixtures/config/environment-aliases-v1.json against the
// production loader. ADR-0018 section 2 requires root owners to implement
// these mappings before strict loading; this test keeps the implementation
// and the contract artifact from drifting apart.
func TestEnvironmentAliasesV1Fixture_ADR0018(t *testing.T) {
	path := filepath.Join("..", "..", "docs", "contract", "fixtures", "config", "environment-aliases-v1.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read contract fixture %s: %v", path, err)
	}
	var fixture struct {
		SchemaVersion int    `json:"schemaVersion"`
		Kind          string `json:"kind"`
		Cases         []struct {
			Name     string            `json:"name"`
			Loader   string            `json:"loader"`
			Values   map[string]string `json:"values"`
			Expected struct {
				Status    string            `json:"status"`
				Effective map[string]string `json:"effective"`
				Warnings  []string          `json:"warnings"`
				Code      string            `json:"code"`
			} `json:"expected"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("decode contract fixture: %v", err)
	}
	if fixture.Kind != "environment-alias-cases" {
		t.Fatalf("fixture kind = %q, want environment-alias-cases", fixture.Kind)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("fixture contains no cases")
	}

	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			if tc.Loader != "production" {
				// The conformance-harness loader contract (including its own
				// alias-conflict rule) is owned by the conformance package,
				// not by the production server loader under test here.
				t.Skipf("loader %q is owned by the conformance harness", tc.Loader)
			}
			env := make([]string, 0, len(tc.Values))
			for name, value := range tc.Values {
				env = append(env, name+"="+value)
			}
			sort.Strings(env)

			cfg, err := Load(LoadOptions{Environ: env, SearchPaths: []string{}})
			if tc.Expected.Status == "error" {
				requireErrorCode(t, err, tc.Expected.Code)
				return
			}
			if err != nil {
				t.Fatalf("Load(%v): %v", env, err)
			}

			if len(tc.Expected.Effective) == 0 {
				// No effective keys means the variables must not change the
				// configuration at all.
				defaults := mustLoad(t)
				if !reflect.DeepEqual(cfg, defaults) {
					t.Fatalf("configuration changed:\n got %+v\nwant %+v", cfg, defaults)
				}
			}
			for key, want := range tc.Expected.Effective {
				switch key {
				case "http.addr":
					if cfg.HTTP.Addr != want {
						t.Errorf("http.addr = %q, want %q", cfg.HTTP.Addr, want)
					}
				case "http.mode":
					if string(cfg.HTTP.Mode) != want {
						t.Errorf("http.mode = %q, want %q", cfg.HTTP.Mode, want)
					}
				case "database.dsn":
					if cfg.Database.DSN != want {
						t.Errorf("database.dsn = %q, want %q", cfg.Database.DSN, want)
					}
				default:
					t.Fatalf("fixture uses unmapped effective key %q; extend this runner", key)
				}
			}

			wantWarnings := append([]string{}, tc.Expected.Warnings...)
			gotWarnings := append([]string{}, cfg.Warnings...)
			sort.Strings(wantWarnings)
			sort.Strings(gotWarnings)
			if !reflect.DeepEqual(gotWarnings, wantWarnings) {
				t.Errorf("warnings = %v, want %v", gotWarnings, wantWarnings)
			}
		})
	}
}
