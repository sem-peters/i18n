package datasetadapter

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
)

func TestReferenceDerivationMatchesDatasetVectors(t *testing.T) {
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	coordinates := []valueCoordinate{
		{application: 0, environment: 0, namespace: 0, key: 0, locale: 0},
		{application: 0, environment: 3, namespace: 49, key: 199, locale: 19},
		{application: 24, environment: 0, namespace: 49, key: 199, locale: 19},
		{application: 24, environment: 3, namespace: 0, key: 0, locale: 0},
		{application: 7, environment: 2, namespace: 13, key: 87, locale: 11},
	}
	for _, coordinate := range coordinates {
		expectedKey, err := ReferenceKeyAt(coordinate.application, coordinate.namespace, coordinate.key)
		if err != nil {
			t.Fatal(err)
		}
		actualKey, err := generator.KeyAt(coordinate.application, coordinate.namespace, coordinate.key)
		if err != nil {
			t.Fatal(err)
		}
		if actualKey != expectedKey {
			t.Errorf("key at %+v = %q, want %q", coordinate, actualKey, expectedKey)
		}
		expected, err := ReferenceValueAt(coordinate.application, coordinate.environment, coordinate.namespace, coordinate.key, coordinate.locale)
		if err != nil {
			t.Fatal(err)
		}
		actual, err := generator.ValueAt(coordinate.application, coordinate.environment, coordinate.namespace, coordinate.key, coordinate.locale)
		if err != nil {
			t.Fatal(err)
		}
		if actual != expected {
			t.Errorf("value at %+v differs:\nactual=%+v\nexpected=%+v", coordinate, actual, expected)
		}
	}
}

func TestVerifyReferenceProfileRejectsSmokeShapeWithoutContentScan(t *testing.T) {
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	verification, err := VerifyReferenceProfile(context.Background(), generator, nil)
	if err != nil {
		t.Fatal(err)
	}
	if verification.Valid || verification.ContentScanCompleted || verification.TotalValues != 0 {
		t.Fatalf("smoke shape produced reference evidence: %+v", verification)
	}
}

func TestManifestIdentityIncludesProfileAndCatalogDigests(t *testing.T) {
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	independent := &ProfileVerification{
		TotalValues: 20000000, LogicalKeys: 250000, PresentValues: 20000000,
		NonEmptyValues: 20000000, InitialRevisionValues: 20000000,
		Shape: generator.Shape(), GeneratorSeed: generator.Seed(),
	}
	declared := &dataset.ValidationSummary{Manifest: generator.Manifest()}
	declared.TotalValues = independent.TotalValues
	declared.LogicalKeys = independent.LogicalKeys
	declared.PresentValues = independent.PresentValues
	declared.NonEmptyValues = independent.NonEmptyValues
	declared.InitialRevisionValues = independent.InitialRevisionValues
	manifest := generator.Manifest()
	t.Logf("counts: declared total/logical/present/nonempty/initial=%d/%d/%d/%d/%d independent=%d/%d/%d/%d/%d",
		declared.TotalValues, declared.LogicalKeys, declared.PresentValues, declared.NonEmptyValues, declared.InitialRevisionValues,
		independent.TotalValues, independent.LogicalKeys, independent.PresentValues, independent.NonEmptyValues, independent.InitialRevisionValues)
	t.Logf("shape: declared=%+v manifest=%+v independent=%+v equal=%t", declared.Shape, manifest.Shape, independent.Shape, declared.Shape == independent.Shape && manifest.Shape == independent.Shape)
	t.Logf("seed: declared=%q manifest=%q independent=%q equal=%t", declared.Seed, manifest.Seed, independent.GeneratorSeed, declared.Seed == independent.GeneratorSeed && manifest.Seed == independent.GeneratorSeed)
	t.Logf("profile: declared=%+v manifest=%+v normative=%+v equal=%t", declared.Profile, manifest.Profile, NormativeProfileMetadata, declared.Profile == NormativeProfileMetadata && manifest.Profile == NormativeProfileMetadata)
	t.Logf("profile source: declared=%q manifest=%q normative=%q equal=%t", declared.ProfileSource, manifest.ProfileSource, NormativeProfileSource, declared.ProfileSource == NormativeProfileSource && manifest.ProfileSource == NormativeProfileSource)
	t.Logf("profile SHA: declared=%q manifest=%q normative=%q equal=%t", declared.ProfileSHA256, manifest.ProfileSHA256, NormativeProfileSHA256, declared.ProfileSHA256 == NormativeProfileSHA256 && manifest.ProfileSHA256 == NormativeProfileSHA256)
	t.Logf("catalog source: declared=%q manifest=%q expected=%q equal=%t", declared.LanguageCatalogSource, manifest.LanguageCatalogSource, dataset.LanguageCatalogSource, declared.LanguageCatalogSource == dataset.LanguageCatalogSource && manifest.LanguageCatalogSource == dataset.LanguageCatalogSource)
	t.Logf("catalog SHA: declared=%q manifest=%q expected=%q equal=%t", declared.LanguageCatalogSHA256, manifest.LanguageCatalogSHA256, dataset.LanguageCatalogSHA256, declared.LanguageCatalogSHA256 == dataset.LanguageCatalogSHA256 && manifest.LanguageCatalogSHA256 == dataset.LanguageCatalogSHA256)
	t.Logf("schema: declared=%q manifest=%q expected=%q equal=%t", declared.SchemaVersion, manifest.SchemaVersion, dataset.GeneratorSchemaVersion, declared.SchemaVersion == dataset.GeneratorSchemaVersion && manifest.SchemaVersion == dataset.GeneratorSchemaVersion)
	t.Logf("manifestIdentityAndCountsMatch=%t", manifestIdentityAndCountsMatch(declared, independent, generator))
	if !manifestIdentityAndCountsMatch(declared, independent, generator) {
		t.Fatal("current manifest identity was rejected")
	}
	declared.ProfileSHA256 = "stale-profile-digest"
	if manifestIdentityAndCountsMatch(declared, independent, generator) {
		t.Fatal("stale profile digest was accepted")
	}
	declared.ProfileSHA256 = dataset.ProfileSHA256
	declared.LanguageCatalogSHA256 = "stale-catalog-digest"
	if manifestIdentityAndCountsMatch(declared, independent, generator) {
		t.Fatal("stale language catalog digest was accepted")
	}
}

func TestVerifyReferenceProfileOptIn(t *testing.T) {
	if os.Getenv("I18N_DATASETADAPTER_FULL_VALIDATION") != "1" {
		t.Skip("set I18N_DATASETADAPTER_FULL_VALIDATION=1 to scan all 20 million values")
	}
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	var declared *dataset.ValidationSummary
	if path := os.Getenv("I18N_DATASETADAPTER_DECLARED_REPORT"); path != "" {
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var report struct {
			Validation dataset.ValidationSummary `json:"validation"`
		}
		if err := json.Unmarshal(contents, &report); err != nil {
			t.Fatal(err)
		}
		declared = &report.Validation
	}
	verification, err := VerifyReferenceProfile(context.Background(), generator, declared)
	if err != nil {
		t.Fatal(err)
	}
	if !verification.Valid || !verification.ContentScanCompleted || !verification.AllInitialRevision {
		t.Fatalf("independent reference verification failed: %+v", verification)
	}
	if declared != nil && !verification.ManifestCountsMatch {
		t.Fatalf("declared manifest does not match independent scan: %+v", verification)
	}
	encoded, err := json.Marshal(verification)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("independent_reference_verification=%s", encoded)
}
