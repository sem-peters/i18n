package memory

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestApplicationDatabaseBoundariesAcceptOnlyDisjointNamedCgroups(t *testing.T) {
	valid, err := ApplicationDatabaseBoundaries("/sys/fs/cgroup/app", "/sys/fs/cgroup/app2")
	if err != nil {
		t.Fatalf("siblings with a common string prefix were rejected: %v", err)
	}
	if len(valid) != 2 || valid[0].Component != ComponentApplication || valid[1].Component != ComponentDatabase {
		t.Fatalf("unexpected boundaries: %+v", valid)
	}

	tests := []struct {
		name        string
		application string
		database    string
		wantError   string
	}{
		{name: "duplicate path", application: "/cgroup/service", database: "/cgroup/service", wantError: "duplicate cgroup path"},
		{name: "application parent", application: "/cgroup/service", database: "/cgroup/service/database", wantError: "nested cgroup"},
		{name: "database parent", application: "/cgroup/service/application", database: "/cgroup/service", wantError: "nested cgroup"},
		{name: "relative application", application: "cgroup/app", database: "/cgroup/db", wantError: "not absolute"},
		{name: "relative database", application: "/cgroup/app", database: "cgroup/db", wantError: "not absolute"},
		{name: "root", application: "/", database: "/cgroup/db", wantError: "root"},
		{name: "empty", application: "", database: "/cgroup/db", wantError: "empty"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ApplicationDatabaseBoundaries(test.application, test.database); err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("error = %v, want text %q", err, test.wantError)
			}
		})
	}
}

func TestBoundaryInputValidation(t *testing.T) {
	boundary, err := NewBoundary(ComponentApplication, "/cgroup/service/../application")
	if err != nil {
		t.Fatalf("NewBoundary() error = %v", err)
	}
	if boundary.CgroupPath != "/cgroup/application" {
		t.Fatalf("cleaned path = %q", boundary.CgroupPath)
	}

	for _, boundary := range []Boundary{
		{Component: "", CgroupPath: "/cgroup/app"},
		{Component: " application", CgroupPath: "/cgroup/app"},
		{Component: "application\n", CgroupPath: "/cgroup/app"},
	} {
		if err := ValidateBoundaries([]Boundary{boundary}); err == nil {
			t.Errorf("invalid component %q unexpectedly succeeded", boundary.Component)
		}
	}
	application := Boundary{Component: ComponentApplication, CgroupPath: "/cgroup/app"}
	database := Boundary{Component: ComponentDatabase, CgroupPath: "/cgroup/db"}
	unclean := Boundary{Component: ComponentApplication, CgroupPath: "/cgroup/app/../app"}
	if err := ValidateBoundaries([]Boundary{unclean}); err == nil || !strings.Contains(err.Error(), "not lexically clean") {
		t.Errorf("unclean path error = %v", err)
	}
	if err := ValidateBoundaries([]Boundary{application, application}); err == nil || !strings.Contains(err.Error(), "duplicate component") {
		t.Errorf("duplicate component error = %v", err)
	}
	if err := validateApplicationDatabaseBoundaries([]Boundary{application}); err == nil {
		t.Error("incomplete application+database set passed required validation")
	}
	if err := validateApplicationDatabaseBoundaries([]Boundary{application, database}); err != nil {
		t.Errorf("valid application+database set rejected: %v", err)
	}
	if err := ValidateBoundaries(nil); err == nil {
		t.Error("empty boundaries unexpectedly succeeded")
	}
	if _, err := NewBoundary("bad\x00name", "/cgroup/app"); err == nil {
		t.Error("NUL in component unexpectedly succeeded")
	}
	if _, err := NewBoundary(ComponentApplication, "/cgroup/\x00app"); err == nil {
		t.Error("NUL in path unexpectedly succeeded")
	}
}

func TestCgroupReaderAndRawSampleJSON(t *testing.T) {
	root := t.TempDir()
	applicationPath := filepath.Join(root, "application")
	databasePath := filepath.Join(root, "database")
	for _, path := range []string{applicationPath, databasePath} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(applicationPath, "memory.current"), []byte("1073741824\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(databasePath, "memory.current"), []byte("2048\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	boundaries, err := ApplicationDatabaseBoundaries(applicationPath, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	clock := newManualClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	// Temp-directory fixtures are deliberately synthetic even though they use
	// the real file parser; they are not host cgroup benchmark evidence.
	sampler, err := NewSampler(NewCgroupReader(), clock, boundaries, ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	sample, err := sampler.TakeSample(context.Background(), PhaseLoad)
	if err != nil {
		t.Fatalf("TakeSample() error = %v", err)
	}
	if sample.TotalBytes == nil || *sample.TotalBytes != 1073741824+2048 {
		t.Fatalf("total = %v, want combined value", sample.TotalBytes)
	}
	if len(sample.Components) != 2 || sample.Components[0].Bytes == nil || *sample.Components[0].Bytes != 1073741824 || sample.Components[1].Bytes == nil || *sample.Components[1].Bytes != 2048 {
		t.Fatalf("unexpected raw components: %+v", sample.Components)
	}
	if sample.Provenance != ProvenanceSynthetic {
		t.Fatalf("provenance = %q, want synthetic", sample.Provenance)
	}
	encoded, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"provenance":"synthetic"`, `"total_bytes":1073743872`, `"component":"application"`, `"component":"database"`, `"cgroup_path":`, `"scheduled_for":`, `"timestamp":`} {
		if !strings.Contains(string(encoded), fragment) {
			t.Errorf("sample JSON %s missing %s", encoded, fragment)
		}
	}
}

func TestReadMemoryCurrentValidation(t *testing.T) {
	valid := map[string]uint64{
		"0\n":                  0,
		"  42\n":               42,
		"18446744073709551615": math.MaxUint64,
	}
	for contents, want := range valid {
		t.Run("valid_"+strings.ReplaceAll(contents, "\n", "_"), func(t *testing.T) {
			directory := t.TempDir()
			if err := os.WriteFile(filepath.Join(directory, "memory.current"), []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := readMemoryCurrent(directory)
			if err != nil || got != want {
				t.Fatalf("readMemoryCurrent() = %d, %v; want %d", got, err, want)
			}
		})
	}

	invalid := []string{"", "-1", "+1", "1.0", "1 2", "12x", "18446744073709551616", strings.Repeat("1", maxMemoryCurrentBytes+1)}
	for _, contents := range invalid {
		t.Run("invalid_"+fmtName(contents), func(t *testing.T) {
			directory := t.TempDir()
			if err := os.WriteFile(filepath.Join(directory, "memory.current"), []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := readMemoryCurrent(directory); err == nil {
				t.Fatalf("contents %q unexpectedly succeeded", contents)
			}
		})
	}
	if _, err := readMemoryCurrent(t.TempDir()); err == nil {
		t.Error("missing memory.current unexpectedly succeeded")
	}
}

func fmtName(value string) string {
	if len(value) > 24 {
		return "long"
	}
	return strings.NewReplacer("\n", "_", " ", "_", "/", "_", "+", "plus", "-", "minus", ".", "dot").Replace(value)
}

func TestCgroupReaderRetainsOtherComponentOnParseFailure(t *testing.T) {
	root := t.TempDir()
	applicationPath := filepath.Join(root, "app")
	databasePath := filepath.Join(root, "db")
	for _, path := range []string{applicationPath, databasePath} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(applicationPath, "memory.current"), []byte("99"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(databasePath, "memory.current"), []byte("not-a-number"), 0o600); err != nil {
		t.Fatal(err)
	}
	boundaries, err := ApplicationDatabaseBoundaries(applicationPath, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	reading, err := NewCgroupReader().Read(context.Background(), boundaries)
	if err != nil {
		t.Fatalf("Read() high-level error = %v", err)
	}
	if len(reading.Components) != 2 || reading.Components[0].Err != nil || reading.Components[0].Bytes != 99 || reading.Components[1].Err == nil {
		t.Fatalf("unexpected partial reading: %+v", reading)
	}
	sampler, err := NewSampler(NewCgroupReader(), newManualClock(testStart), boundaries, ProvenanceSynthetic)
	if err != nil {
		t.Fatal(err)
	}
	sample, err := sampler.TakeSample(context.Background(), PhaseLoad)
	if err != nil {
		t.Fatal(err)
	}
	if sample.TotalBytes != nil || sample.Error == "" || sample.Components[0].Bytes == nil || sample.Components[1].Bytes != nil {
		t.Fatalf("parse failure was not preserved as missing total: %+v", sample)
	}
	encoded, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"total_bytes":null`) || !strings.Contains(string(encoded), `"bytes":null`) {
		t.Fatalf("missing values are not explicit in JSON: %s", encoded)
	}
}

func TestCgroupReaderRejectsResolvedDuplicateAndNestedPaths(t *testing.T) {
	t.Run("duplicate symlink", func(t *testing.T) {
		root := t.TempDir()
		realApplication := filepath.Join(root, "real-application")
		if err := os.Mkdir(realApplication, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realApplication, "memory.current"), []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(root, "alias")
		if err := os.Symlink(realApplication, alias); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		boundaries, err := ApplicationDatabaseBoundaries(realApplication, alias)
		if err != nil {
			t.Fatalf("lexical validation should pass before resolution: %v", err)
		}
		if _, err := NewCgroupReader().Read(context.Background(), boundaries); err == nil || !strings.Contains(err.Error(), "duplicate cgroup path") {
			t.Fatalf("resolved duplicate error = %v", err)
		}
	})

	t.Run("nested symlink", func(t *testing.T) {
		root := t.TempDir()
		parent := filepath.Join(root, "service")
		child := filepath.Join(parent, "database")
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{parent, child} {
			if err := os.WriteFile(filepath.Join(path, "memory.current"), []byte("1"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		alias := filepath.Join(root, "alias")
		if err := os.Symlink(child, alias); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		boundaries, err := ApplicationDatabaseBoundaries(parent, alias)
		if err != nil {
			t.Fatalf("lexical validation should pass before resolution: %v", err)
		}
		if _, err := NewCgroupReader().Read(context.Background(), boundaries); err == nil || !strings.Contains(err.Error(), "nested cgroup") {
			t.Fatalf("resolved nested error = %v", err)
		}
	})
}

func TestCgroupReaderContextAndBoundaryErrors(t *testing.T) {
	boundaries := testBoundaries()
	if _, err := NewCgroupReader().Read(context.TODO(), boundaries); err == nil {
		t.Error("unresolvable cgroup boundaries unexpectedly succeeded")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewCgroupReader().Read(ctx, boundaries); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Read() error = %v", err)
	}
	if _, err := NewCgroupReader().Read(context.Background(), boundaries[:1]); err == nil {
		t.Error("incomplete boundaries unexpectedly succeeded")
	}
}
