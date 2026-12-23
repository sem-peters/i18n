package backendsmoke

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArtifactHashAndPermissions(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	artifact, err := WriteJSON(root, "artifacts/fixture.json", map[string]any{"seed": FixtureSeed})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, artifact.Path))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	if artifact.SHA256 != hex.EncodeToString(digest[:]) || artifact.Bytes != int64(len(data)) {
		t.Fatalf("wrong artifact identity: %+v", artifact)
	}
	info, err := os.Stat(filepath.Join(root, artifact.Path))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("artifact mode = %o, want 600", info.Mode().Perm())
	}
	if err := os.WriteFile(filepath.Join(root, artifact.Path), append(data, ' '), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := HashArtifact(root, artifact.Path, artifact.Role, "")
	if err != nil {
		t.Fatal(err)
	}
	if changed.SHA256 == artifact.SHA256 {
		t.Fatal("artifact tampering did not change SHA-256")
	}
}

func TestCompareLegsChecksIdenticalMechanicsNotTimings(t *testing.T) {
	ten, ninetyNine := int64(10), int64(99)
	left := LegEvidence{
		Backend: "sqlite", FinalStateSHA256: strings.Repeat("a", 64),
		Assertions: []Assertion{{Name: "rollback_rows", Expected: 0, Actual: 0, Passed: true}},
		Operations: map[string]OperationCount{"insert": {Attempted: 200, Succeeded: 200, DurationNS: &ten, DurationStatus: "measured"}},
	}
	right := LegEvidence{
		Backend: "postgres", FinalStateSHA256: strings.Repeat("a", 64),
		Assertions: []Assertion{{Name: "rollback_rows", Expected: 0, Actual: 0, Passed: true}},
		Operations: map[string]OperationCount{"insert": {Attempted: 200, Succeeded: 200, DurationNS: &ninetyNine, DurationStatus: "measured"}},
	}
	if comparison := CompareLegs(left, right); !comparison.Passed {
		t.Fatalf("identical mechanics with different timings rejected: %+v", comparison)
	}
	right.Assertions[0].Actual = 1
	right.Assertions[0].Passed = false
	if comparison := CompareLegs(left, right); comparison.Passed || comparison.IdenticalAssertions {
		t.Fatalf("different rollback assertions accepted: %+v", comparison)
	}
	right = left
	right.Backend = "postgres"
	right.Operations = map[string]OperationCount{"insert": {Attempted: 199, Succeeded: 199, TimeoutStatus: "not_measured", DurationStatus: "not_measured"}}
	if comparison := CompareLegs(left, right); comparison.Passed || comparison.IdenticalOperationCounts {
		t.Fatalf("different operation counts accepted: %+v", comparison)
	}
}

func TestFixtureEvidenceShape(t *testing.T) {
	fixture := Fixture()
	evidence := NewFixtureEvidence(fixture, strings.Repeat("a", 64))
	if evidence.ConfiguredRows != 200 || evidence.ConfiguredNullValues != 1 || evidence.ConfiguredEmptyValues != 1 || evidence.ConfiguredNonEmptyValues != 198 {
		t.Fatalf("wrong fixture shape: %+v", evidence)
	}
	if len(fixture.Migration.Statements) != 2 || fixture.Migration.Version != 1 {
		t.Fatalf("fixture must have one shared migration: %+v", fixture.Migration)
	}
	report := NewReport(time.Now(), nil)
	if report.Warnings == nil || report.Backends == nil || report.Artifacts == nil {
		t.Fatal("report collections must be arrays, not null")
	}
}
