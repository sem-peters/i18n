package datasetadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/runner"
)

func TestWritePermutationExhaustsReducedCoordinateSpaces(t *testing.T) {
	shapes := []dataset.Shape{
		{Applications: 1, Environments: 1, Namespaces: 1, KeysPerNamespace: 1, Locales: 1},
		{Applications: 2, Environments: 2, Namespaces: 2, KeysPerNamespace: 3, Locales: 3},
		{Applications: 2, Environments: 3, Namespaces: 2, KeysPerNamespace: 2, Locales: 5},
	}
	for _, shape := range shapes {
		t.Run(fmt.Sprintf("%d_values", shape.TotalValues()), func(t *testing.T) {
			generator, err := dataset.NewGenerator(shape, dataset.DefaultSeed)
			if err != nil {
				t.Fatal(err)
			}
			permutation, err := newWritePermutation(generator)
			if err != nil {
				t.Fatal(err)
			}
			if gcd(permutation.step, permutation.nonLocaleCount) != 1 {
				t.Fatalf("step %d is not coprime to non-locale count %d", permutation.step, permutation.nonLocaleCount)
			}
			seenOrdinals := make(map[uint64]struct{}, permutation.modulus)
			seenCoordinates := make(map[valueCoordinate]struct{}, permutation.modulus)
			for ordinal := uint64(0); ordinal < permutation.modulus; ordinal++ {
				permuted, err := permutation.permute(ordinal)
				if err != nil {
					t.Fatal(err)
				}
				if permuted >= permutation.modulus {
					t.Fatalf("permuted ordinal %d outside domain", permuted)
				}
				seenOrdinals[permuted] = struct{}{}
				coordinate, err := writeCoordinate(generator, permutation, ordinal)
				if err != nil {
					t.Fatal(err)
				}
				seenCoordinates[coordinate] = struct{}{}
			}
			if len(seenOrdinals) != int(permutation.modulus) || len(seenCoordinates) != int(permutation.modulus) {
				t.Fatalf("permutation is not exhaustive: ordinals=%d coordinates=%d want=%d", len(seenOrdinals), len(seenCoordinates), permutation.modulus)
			}
			if _, err := permutation.permute(permutation.modulus); err == nil {
				t.Fatal("out-of-domain ordinal was accepted")
			}
		})
	}
}

func TestNormativeWriteCoordinateFormula(t *testing.T) {
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	permutation, err := newWritePermutation(generator)
	if err != nil {
		t.Fatal(err)
	}
	for _, ordinal := range []uint64{0, 1, 19, 20, 21, 39, 40, 7919, 35999} {
		coordinate, err := writeCoordinate(generator, permutation, ordinal)
		if err != nil {
			t.Fatal(err)
		}
		nonLocale := ((ordinal / 20) * 7919) % 1000000
		expected := valueCoordinate{locale: int(ordinal % 20)}
		expected.application = int(nonLocale % 25)
		nonLocale /= 25
		expected.environment = int(nonLocale % 4)
		nonLocale /= 4
		expected.namespace = int(nonLocale % 50)
		nonLocale /= 50
		expected.key = int(nonLocale % 200)
		if coordinate != expected {
			t.Errorf("write ordinal %d coordinate = %+v, want %+v", ordinal, coordinate, expected)
		}
	}
}

func TestReferenceWriteSequence36000NoRepeatsAndAll20Locales(t *testing.T) {
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	coverage, err := AnalyzeWriteCoverage(context.Background(), generator, 36000)
	if err != nil {
		t.Fatal(err)
	}
	if coverage.OfferedWrites != 36000 || coverage.UniqueTargets != 36000 || coverage.RepeatedTargets != 0 || !coverage.NoTargetRepeats {
		t.Fatalf("write uniqueness coverage = %+v", coverage)
	}
	if coverage.CoordinateSpaceSize != 20000000 || coverage.FullDatasetCoverage {
		t.Fatalf("full dataset coverage was incorrectly claimed: %+v", coverage)
	}
	if coverage.CoverageFraction != 0.0018 {
		t.Fatalf("coverage fraction = %f, want 0.0018", coverage.CoverageFraction)
	}
	if !coverage.AllLocalesRepresented || len(coverage.LocaleCounts) != dataset.ReferenceLocales {
		t.Fatalf("locale coverage = %+v", coverage.LocaleCounts)
	}
	for _, locale := range dataset.LocaleCatalog() {
		if coverage.LocaleCounts[locale] != 1800 {
			t.Errorf("locale %q has %d offered writes, want 1800", locale, coverage.LocaleCounts[locale])
		}
	}
	if len(coverage.SubjectCounts) != 10 {
		t.Fatalf("subject coverage = %+v", coverage.SubjectCounts)
	}
	for subject := 0; subject < 10; subject++ {
		key := fmt.Sprintf("%d", subject)
		if coverage.SubjectCounts[key] != 3600 {
			t.Errorf("subject %s has %d offered writes, want 3600", key, coverage.SubjectCounts[key])
		}
	}
	if len(coverage.ApplicationCounts) != dataset.ReferenceApplications || len(coverage.EnvironmentCounts) != dataset.ReferenceEnvironments || len(coverage.NamespaceCounts) != dataset.ReferenceNamespaces {
		t.Fatalf("application/environment/namespace coverage is incomplete: apps=%d envs=%d namespaces=%d", len(coverage.ApplicationCounts), len(coverage.EnvironmentCounts), len(coverage.NamespaceCounts))
	}
	for application, count := range coverage.ApplicationCounts {
		if count == 0 {
			t.Errorf("application %q has no offered write", application)
		}
	}
	for environment, count := range coverage.EnvironmentCounts {
		if count == 0 {
			t.Errorf("environment %q has no offered write", environment)
		}
	}
	for namespace, count := range coverage.NamespaceCounts {
		if count == 0 {
			t.Errorf("namespace %q has no offered write", namespace)
		}
	}
	if coverage.ProfileSHA256 != NormativeProfileSHA256 || coverage.OperationDigest != NormativeOperationDigest || coverage.Permutation != "profile-2026-12-22-locale-block-7919" {
		t.Fatalf("coverage identity = %+v", coverage)
	}
	if coverage.CoordinateHash == "" || coverage.CoordinateHashAlgorithm != coordinateHashAlgorithm || coverage.Execution != nil {
		t.Fatalf("deterministic coordinate evidence = %+v", coverage)
	}
	if coverage.ObservedRun || coverage.SequenceSource != "deterministic-factory-sequence-analysis" {
		t.Fatalf("sequence analysis was mislabeled as an observed run: %+v", coverage)
	}
	encoded, err := json.Marshal(coverage)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("reference_write_coverage=%s", encoded)
}

func TestFactoryUsesOperationOrdinalsAndExactWriteValues(t *testing.T) {
	ctx := context.Background()
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	validation, err := generator.Validate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	factory, err := NewFactory(FactoryConfig{
		Generator: generator, Validation: validation, Mode: runner.ModeSmoke,
		IDs: SyntheticIDGenerator{Seed: validation.ContentFingerprint},
	})
	if err != nil {
		t.Fatal(err)
	}

	namespace, err := factory.NewRequestAtOrdinal(ctx, runner.OperationNamespaceRead, OperationSequence{GlobalSequence: 90, OperationOrdinal: 4})
	if err != nil {
		t.Fatal(err)
	}
	if namespace.Sequence != 90 || namespace.Application != "app00" || namespace.Environment != "development" || namespace.Namespace != "ns001" {
		t.Fatalf("namespace ordinal request = %+v", namespace)
	}
	metadata, err := factory.NewRequestAtOrdinal(ctx, runner.OperationMetadataRead, OperationSequence{GlobalSequence: 91, OperationOrdinal: 3})
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Sequence != 91 || metadata.Application != "app01" || metadata.Environment != "staging" || metadata.Namespace != "" {
		t.Fatalf("metadata ordinal request = %+v", metadata)
	}

	seen := make(map[string]struct{})
	for ordinal := uint64(0); ordinal < uint64(generator.Shape().TotalValues()); ordinal++ {
		request, err := factory.NewRequestAtOrdinal(ctx, runner.OperationSingleValueWrite, OperationSequence{GlobalSequence: 1000 + ordinal, OperationOrdinal: ordinal})
		if err != nil {
			t.Fatal(err)
		}
		if request.Sequence != 1000+ordinal || request.WriteOrdinal != ordinal || request.BaseRevision != dataset.InitialValueRevision {
			t.Fatalf("write sequence metadata = %+v", request)
		}
		var payload dataset.Value
		if err := json.Unmarshal(request.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("benchmark-write-%d", ordinal); payload.Value != want {
			t.Fatalf("write ordinal %d payload value = %q, want %q", ordinal, payload.Value, want)
		}
		target := request.Application + "\x00" + request.Environment + "\x00" + request.Namespace + "\x00" + request.Key + "\x00" + request.Locale
		if _, exists := seen[target]; exists {
			t.Fatalf("duplicate target at write ordinal %d: %q", ordinal, target)
		}
		seen[target] = struct{}{}
	}
	if len(seen) != int(generator.Shape().TotalValues()) {
		t.Fatalf("factory covered %d targets, want %d", len(seen), generator.Shape().TotalValues())
	}
}
