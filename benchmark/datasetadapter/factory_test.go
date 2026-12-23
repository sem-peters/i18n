package datasetadapter_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/datasetadapter"
	"github.com/sempeters/i18n/benchmark/runner"
)

var _ runner.OperationOrdinalRequestFactory = (*datasetadapter.Factory)(nil)
var _ datasetadapter.ReferenceEligibilityEvidence = (*datasetadapter.Factory)(nil)

func TestFactoryDeterministicRequestsAndPrecompute(t *testing.T) {
	ctx := context.Background()
	generator, err := dataset.NewSmokeGenerator()
	if err != nil {
		t.Fatal(err)
	}
	validation, err := generator.Validate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newFactory := func() *datasetadapter.Factory {
		factory, err := datasetadapter.NewFactory(datasetadapter.FactoryConfig{
			Generator: generator, Validation: validation, Mode: runner.ModeSmoke,
			IDs: datasetadapter.SyntheticIDGenerator{Seed: validation.ContentFingerprint},
		})
		if err != nil {
			t.Fatal(err)
		}
		return factory
	}
	first := newFactory()
	second := newFactory()
	evidence, err := first.Precompute(ctx)
	if err != nil {
		t.Fatalf("Precompute: %v", err)
	}
	if evidence.NamespaceHashes != 8 || evidence.EnvironmentHashes != 4 || !evidence.SyntheticIDs {
		t.Fatalf("precompute evidence = %+v", evidence)
	}
	if _, err := second.Precompute(ctx); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []runner.Operation{runner.OperationNamespaceRead, runner.OperationFullEnvironmentRead, runner.OperationMetadataRead, runner.OperationSingleValueWrite} {
		left, err := first.NewRequest(ctx, operation, 7)
		if err != nil {
			t.Fatalf("NewRequest(%s): %v", operation, err)
		}
		right, err := second.NewRequest(ctx, operation, 7)
		if err != nil {
			t.Fatal(err)
		}
		if left.ExpectedPayloadSHA256 != right.ExpectedPayloadSHA256 || left.IdempotencyKey != right.IdempotencyKey || string(left.Payload) != string(right.Payload) {
			t.Fatalf("requests differ for %s: %+v %+v", operation, left, right)
		}
	}
	namespace, err := first.NewRequest(ctx, runner.OperationNamespaceRead, 0)
	if err != nil {
		t.Fatal(err)
	}
	view, err := generator.Namespace(0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := view.JSON(ctx)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(payload)
	if namespace.ExpectedPayloadSHA256 != hex.EncodeToString(digest[:]) || namespace.ExpectedValueCount != 9 || !namespace.ExpectAllPresentNonEmpty {
		t.Fatalf("namespace request = %+v", namespace)
	}
	write, err := first.NewRequest(ctx, runner.OperationSingleValueWrite, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !runner.ValidULID(write.IdempotencyKey) || len(write.Payload) == 0 {
		t.Fatalf("write request = %+v", write)
	}
}

func TestFactoryRejectsUnconfirmedReferenceIntegrations(t *testing.T) {
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	// Construct validation metadata only to exercise constructor rejection paths.
	// No reference run or performance evidence is created by this unit test.
	validation := dataset.ValidationSummary{Manifest: generator.Manifest(), Complete: true, Valid: true, TotalValues: 20000000, LogicalKeys: 250000}
	validation.ContentFingerprint = "unit-test-fingerprint"
	validation.PerApplicationEnvironment = make([]dataset.ScopeCount, 100)
	_, err = datasetadapter.NewFactory(datasetadapter.FactoryConfig{
		Generator: generator, Validation: validation, Mode: runner.ModeReference,
		IDs: datasetadapter.SyntheticIDGenerator{Seed: "synthetic"},
	})
	if err == nil || !strings.Contains(err.Error(), "NewFactoryWithContext") {
		t.Fatalf("legacy reference construction bypassed independent verification guard: %v", err)
	}
}

func TestFactoryReferenceVerificationIdentityAndBlockers(t *testing.T) {
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately invalid/arbitrary declared metadata proves that reference
	// identity comes from independent verification, not these fields.
	validation := dataset.ValidationSummary{Manifest: generator.Manifest(), Complete: false, Valid: false}
	validation.ContentFingerprint = "arbitrary-declared-fingerprint"
	independentFingerprint := strings.Repeat("a", 64)
	verifier := &stubProfileVerifier{verification: datasetadapter.ProfileVerification{
		Complete: true, ContentScanCompleted: true, Valid: true,
		ProfileSchemaVersion: datasetadapter.NormativeProfileSchemaVersion, ProfileVersion: datasetadapter.NormativeProfileVersion,
		ProfileSHA256: datasetadapter.NormativeProfileSHA256, OperationDigest: datasetadapter.NormativeOperationDigest,
		ProfileSeed: dataset.DefaultSeed, GeneratorSeed: generator.Seed(), Shape: generator.Shape(),
		TotalValues: 20000000, LogicalKeys: 250000, PresentValues: 20000000, NonEmptyValues: 20000000,
		InitialRevisionValues: 20000000, AllInitialRevision: true,
		ProfileFingerprintSHA256: independentFingerprint, ManifestCountsMatch: true,
	}}
	t.Logf("independent actual: version=%q profileSHA=%q operationDigest=%q seed=%q metadata=%+v",
		verifier.verification.ProfileVersion, verifier.verification.ProfileSHA256, verifier.verification.OperationDigest,
		verifier.verification.GeneratorSeed, validation.Profile)
	t.Logf("independent expected: version=%q profileSHA=%q operationDigest=%q seed=%q metadata=%+v",
		datasetadapter.NormativeProfileVersion, datasetadapter.NormativeProfileSHA256, datasetadapter.NormativeOperationDigest,
		datasetadapter.ProfileSeed, datasetadapter.NormativeProfileMetadata)
	t.Logf("validation identity: seed=%q profileSHA=%q metadata=%+v", validation.Seed, validation.ProfileSHA256, validation.Profile)
	factory, err := datasetadapter.NewFactoryWithContext(context.Background(), datasetadapter.FactoryConfig{
		Generator: generator, Validation: validation, Mode: runner.ModeReference,
		Hasher: confirmedHasher{}, IDs: realIDGenerator{}, ProfileVerifier: verifier,
	})
	if err != nil {
		t.Fatalf("NewFactoryWithContext: %v", err)
	}
	if !verifier.called {
		t.Fatal("independent profile verifier was not called")
	}
	identity := factory.DatasetIdentity()
	if identity.Seed != validation.Seed || identity.Seed == validation.SeedHex {
		t.Fatalf("identity seed = %q, want full validation seed %q", identity.Seed, validation.Seed)
	}
	if identity.ProfileSchemaVersion != validation.Profile.SchemaVersion || identity.ProfileVersion != validation.Profile.ProfileVersion {
		t.Fatalf("identity profile = %d/%q, want %d/%q", identity.ProfileSchemaVersion, identity.ProfileVersion, validation.Profile.SchemaVersion, validation.Profile.ProfileVersion)
	}
	if identity.ContentSHA256 != independentFingerprint || identity.ContentSHA256 == validation.ContentFingerprint {
		t.Fatalf("identity fingerprint = %q, want independent fingerprint", identity.ContentSHA256)
	}
	if identity.TotalValues != 20000000 || identity.ApplicationEnvironments != 100 || identity.LogicalKeys != 250000 {
		t.Fatalf("identity counts = %+v", identity)
	}
	if factory.IndependentProfileVerification() == nil {
		t.Fatal("independent profile evidence is not attached to the factory")
	}
	if blockers := factory.ReferenceBlockers(); len(blockers) == 0 || !strings.Contains(strings.Join(blockers, " "), "product-schema") {
		t.Fatalf("reference blockers = %v", blockers)
	}
	if evidence, err := factory.Precompute(context.Background()); err == nil || evidence.AcceptanceEligible || evidence.PerformanceStatus != "not_measured" || evidence.IndependentProfile == nil {
		t.Fatalf("reference precompute bypassed eligibility blockers: evidence=%+v err=%v", evidence, err)
	}
	if _, err := factory.NewRequestAtOrdinal(context.Background(), runner.OperationMetadataRead, datasetadapter.OperationSequence{}); err == nil || !strings.Contains(err.Error(), "not eligible") {
		t.Fatalf("reference request bypassed eligibility blockers: %v", err)
	}
	if _, err := factory.NewRequest(context.Background(), runner.OperationMetadataRead, 0); err == nil || !strings.Contains(err.Error(), "NewRequestAtOrdinal") {
		t.Fatalf("legacy reference request bypassed ordinal guard: %v", err)
	}
}

func TestFactoryReferenceRejectsFailedIndependentVerification(t *testing.T) {
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	validation := dataset.ValidationSummary{Manifest: generator.Manifest()}
	verifier := &stubProfileVerifier{verification: datasetadapter.ProfileVerification{Complete: true, ContentScanCompleted: true, Valid: false}}
	if _, err := datasetadapter.NewFactoryWithContext(context.Background(), datasetadapter.FactoryConfig{
		Generator: generator, Validation: validation, Mode: runner.ModeReference, ProfileVerifier: verifier,
	}); err == nil {
		t.Fatal("failed independent verification was accepted")
	}
}

type stubProfileVerifier struct {
	verification datasetadapter.ProfileVerification
	called       bool
}

func (v *stubProfileVerifier) VerifyReferenceProfile(context.Context, *dataset.Generator, *dataset.ValidationSummary) (datasetadapter.ProfileVerification, error) {
	v.called = true
	return v.verification, nil
}

type confirmedHasher struct{ datasetadapter.BenchmarkHasher }

func (confirmedHasher) ProductAPISchemaEvidence() string { return "unit-test-contract-only" }

type realIDGenerator struct{}

func (realIDGenerator) NewID(sequence uint64) (string, error) {
	return runner.SyntheticULID("unit-test-not-product", sequence), nil
}
func (realIDGenerator) Synthetic() bool { return false }
