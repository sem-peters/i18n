package smoke

import (
	"context"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/datasetadapter"
	"github.com/sempeters/i18n/benchmark/runner"
)

func TestTargetAndFactoryDatasetIdentityMatch(t *testing.T) {
	ctx := context.Background()
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	validation, err := generator.Validate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	factory, err := datasetadapter.NewFactory(datasetadapter.FactoryConfig{
		Generator: generator, Validation: validation, Mode: runner.ModeSmoke,
		IDs: datasetadapter.SyntheticIDGenerator{Seed: validation.ContentFingerprint},
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := NewTarget(generator, "sqlite", factory.DatasetIdentity(), NewHub())
	if err != nil {
		t.Fatal(err)
	}
	identity, err := target.BenchmarkIdentity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if identity.Dataset != factory.DatasetIdentity() {
		t.Fatalf("target/factory identity mismatch:\ntarget=%+v\nfactory=%+v", identity.Dataset, factory.DatasetIdentity())
	}
	if identity.Dataset.Seed != dataset.DefaultSeed || identity.Dataset.Seed != validation.Seed {
		t.Fatalf("identity seed = %q, want full validation seed %q", identity.Dataset.Seed, validation.Seed)
	}
	if identity.Dataset.ProfileSchemaVersion != validation.Profile.SchemaVersion || identity.Dataset.ProfileVersion != validation.Profile.ProfileVersion {
		t.Fatalf("identity profile = %d/%q, want %d/%q", identity.Dataset.ProfileSchemaVersion, identity.Dataset.ProfileVersion, validation.Profile.SchemaVersion, validation.Profile.ProfileVersion)
	}
	if !identity.Synthetic {
		t.Fatal("synthetic smoke target was marked as a real backend")
	}
}
