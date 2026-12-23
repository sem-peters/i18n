package commands

import (
	"strconv"
	"strings"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/datasetadapter"
)

func completeReferenceReadView() dataset.NamespaceReadViewValidation {
	payloadHash := strings.Repeat("a", 64)
	namespace := "ns000"
	return dataset.NamespaceReadViewValidation{
		ContentValid: true, Valid: true, ReferenceAcceptanceValid: true,
		ProductCanonicalConfirmed: true, ProductAPISchemaConfirmed: true,
		ProductAPISchemaEvidence: datasetadapter.CJSONViewSchema,
		ProductCanonicalJSON:     true, CJSONV1Compliant: true,
		AllPresentNonEmpty: true, AllInitialRevision: true, Deterministic: true,
		Format: datasetadapter.CJSONFormatJSON, Compliance: datasetadapter.CJSONViewCodec,
		MediaType: datasetadapter.CJSONViewMediaType, ContentEncoding: datasetadapter.CJSONViewEncoding,
		Application: "app00", Environment: "development", Namespace: namespace, PayloadSHA256: payloadHash,
		ProductCJSONv1: &dataset.ProductCJSONv1ReadViewEvidence{
			SchemaSnapshot: datasetadapter.CJSONViewSchema, SchemaSHA256: datasetadapter.CJSONViewSchemaSHA256,
			CodecConformance: datasetadapter.CJSONViewCodec, CodecVersion: datasetadapter.CJSONViewCodecVersion,
			ReadViewConfirmed: true, MediaType: datasetadapter.CJSONViewMediaType,
			ContentEncoding: datasetadapter.CJSONViewEncoding,
			PayloadSHA256:   "sha256:" + payloadHash, RepresentationSHA256: "sha256:" + payloadHash,
			Application: "app00", Environment: "development", Namespace: &namespace,
			ContentRevision: dataset.InitialValueRevision, StructureRevision: dataset.InitialValueRevision,
			ExportStructureHash: "sha256:" + strings.Repeat("d", 64),
		},
	}
}

func TestReferenceReadViewRejectsLegacyStringAttestation(t *testing.T) {
	readView := completeReferenceReadView()
	readView.ProductCJSONv1 = &dataset.ProductCJSONv1ReadViewEvidence{
		SchemaSnapshot: "arbitrary", CodecConformance: "self-attestation", ReadViewConfirmed: true,
	}
	if referenceReadViewEvidenceValid(readView) {
		t.Fatal("legacy string attestation satisfied the structured reference gate")
	}
}

func TestReferenceMixedEvidenceIsNotEvaluatedAndFailsProcess(t *testing.T) {
	// This is the shape of /tmp/opencode/i18n-normative-dataset-validation.json:
	// complete valid content, but no confirmed product read view or acceptance.
	readView := dataset.NamespaceReadViewValidation{
		ContentValid: true, Valid: false, ReferenceAcceptanceValid: false,
		ProductCanonicalConfirmed: false,
	}
	decision := resolveDatasetValidationStatus(
		runnerModeReference, true, "not_evaluated_independent_profile_verification_required", readView, false, nil,
	)
	if decision.status != "not_evaluated" {
		t.Fatalf("top-level status = %q, want not_evaluated", decision.status)
	}
	if decision.datasetContentStatus != "valid" {
		t.Fatalf("dataset content status = %q, want valid", decision.datasetContentStatus)
	}
	if decision.acceptanceStatus != "not_evaluated" || decision.acceptanceEligible {
		t.Fatalf("acceptance decision = %+v", decision)
	}
	if decision.exitCode == 0 {
		t.Fatal("mixed reference evidence returned a passing process exit code")
	}
}

func TestReferenceStatusRequiresEveryEvidenceBoundary(t *testing.T) {
	missingProduct := completeReferenceReadView()
	missingProduct.ProductCanonicalConfirmed = false
	missingProduct.ProductCJSONv1 = nil
	missingCodec := completeReferenceReadView()
	missingCodec.ProductCJSONv1.CodecConformance = ""
	invalidReadView := completeReferenceReadView()
	invalidReadView.ReferenceAcceptanceValid = false
	missingExecution := completeWriteCoverage()
	missingExecution.Execution = nil
	deterministicOnly := completeWriteCoverage()
	deterministicOnly.ObservedRun = false
	deterministicOnly.SequenceSource = "deterministic-factory-sequence-analysis"
	completeCoverage := completeWriteCoverage()
	if !referenceWriteCoverageValid(completeCoverage) || !completeCoverage.Execution.HasCompleteReferenceShape() || !referenceReadViewEvidenceValid(completeReferenceReadView()) {
		t.Fatal("complete boundary fixture is invalid")
	}

	tests := []struct {
		name                string
		profileStatus       string
		readView            dataset.NamespaceReadViewValidation
		systemEvidenceValid bool
		coverage            *datasetadapter.WriteCoverage
		wantStatus          string
		wantAcceptance      string
		wantEligible        bool
		wantExitCode        int
	}{
		{name: "all evidence present", profileStatus: "valid", readView: completeReferenceReadView(), systemEvidenceValid: true, coverage: completeCoverage, wantStatus: "valid", wantAcceptance: "valid", wantEligible: true, wantExitCode: 0},
		{name: "product schema missing", profileStatus: "valid", readView: missingProduct, systemEvidenceValid: true, coverage: completeWriteCoverage(), wantStatus: "not_evaluated", wantAcceptance: "not_evaluated", wantExitCode: 1},
		{name: "codec evidence missing", profileStatus: "valid", readView: missingCodec, systemEvidenceValid: true, coverage: completeWriteCoverage(), wantStatus: "not_evaluated", wantAcceptance: "not_evaluated", wantExitCode: 1},
		{name: "read view invalid", profileStatus: "valid", readView: invalidReadView, systemEvidenceValid: true, coverage: completeWriteCoverage(), wantStatus: "not_evaluated", wantAcceptance: "not_evaluated", wantExitCode: 1},
		{name: "profile not verified", profileStatus: "not_evaluated", readView: completeReferenceReadView(), systemEvidenceValid: true, coverage: completeWriteCoverage(), wantStatus: "not_evaluated", wantAcceptance: "not_evaluated", wantExitCode: 1},
		{name: "backend and performance evidence missing", profileStatus: "valid", readView: completeReferenceReadView(), systemEvidenceValid: false, coverage: completeWriteCoverage(), wantStatus: "not_evaluated", wantAcceptance: "not_evaluated", wantExitCode: 1},
		{name: "execution evidence missing", profileStatus: "valid", readView: completeReferenceReadView(), systemEvidenceValid: true, coverage: missingExecution, wantStatus: "not_evaluated", wantAcceptance: "not_evaluated", wantExitCode: 1},
		{name: "deterministic analysis only", profileStatus: "valid", readView: completeReferenceReadView(), systemEvidenceValid: true, coverage: deterministicOnly, wantStatus: "not_evaluated", wantAcceptance: "not_evaluated", wantExitCode: 1},
		{name: "coverage missing", profileStatus: "valid", readView: completeReferenceReadView(), systemEvidenceValid: true, coverage: nil, wantStatus: "not_evaluated", wantAcceptance: "not_evaluated", wantExitCode: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decision := resolveDatasetValidationStatus(runnerModeReference, true, test.profileStatus, test.readView, test.systemEvidenceValid, test.coverage)
			if decision.status != test.wantStatus || decision.acceptanceStatus != test.wantAcceptance ||
				decision.acceptanceEligible != test.wantEligible || decision.exitCode != test.wantExitCode || decision.datasetContentStatus != "valid" {
				t.Fatalf("decision = %+v, want status=%s acceptance=%s eligible=%t exit=%d", decision, test.wantStatus, test.wantAcceptance, test.wantEligible, test.wantExitCode)
			}
		})
	}
}

func TestReferenceInvalidContentFails(t *testing.T) {
	decision := resolveDatasetValidationStatus(runnerModeReference, false, "not_evaluated", dataset.NamespaceReadViewValidation{}, false, nil)
	if decision.status != "failed" || decision.datasetContentStatus != "invalid" || decision.exitCode == 0 {
		t.Fatalf("invalid content decision = %+v", decision)
	}
}

func TestSmokeStatusIsExplicitMechanicsOnly(t *testing.T) {
	readView := dataset.NamespaceReadViewValidation{ContentValid: true, Valid: true, AcceptanceMode: dataset.ReadViewBenchmarkOnly}
	decision := resolveDatasetValidationStatus(runnerModeSmoke, true, "not_evaluated_smoke_shape", readView, false, nil)
	if decision.status != "mechanics_valid" || decision.status == "valid" {
		t.Fatalf("smoke status = %q, want mechanics_valid", decision.status)
	}
	if decision.exitCode != 0 || decision.acceptanceStatus != "not_evaluated" || decision.acceptanceEligible {
		t.Fatalf("smoke decision = %+v", decision)
	}
}

func TestReferenceRejectsIncompleteWriteCoverage(t *testing.T) {
	readView := completeReferenceReadView()
	coverage := completeWriteCoverage()
	coverage.UniqueTargets = 35999
	coverage.RepeatedTargets = 1
	coverage.NoTargetRepeats = false
	decision := resolveDatasetValidationStatus(runnerModeReference, true, "valid", readView, true, coverage)
	if decision.status != "not_evaluated" || decision.exitCode == 0 || decision.acceptanceEligible {
		t.Fatalf("repeated-write coverage decision = %+v", decision)
	}
}

func TestReferenceDoesNotAcceptDeterministicAnalysisAsObservedRun(t *testing.T) {
	readView := completeReferenceReadView()
	coverage := completeWriteCoverage()
	coverage.ObservedRun = false
	coverage.SequenceSource = "deterministic-factory-sequence-analysis"
	decision := resolveDatasetValidationStatus(runnerModeReference, true, "valid", readView, true, coverage)
	if decision.status != "not_evaluated" || decision.exitCode == 0 || decision.acceptanceEligible {
		t.Fatalf("deterministic analysis was accepted as an observed run: %+v", decision)
	}
}

func TestReferenceRejectsMissingExecutionEvidence(t *testing.T) {
	readView := completeReferenceReadView()
	coverage := completeWriteCoverage()
	coverage.Execution = nil
	decision := resolveDatasetValidationStatus(runnerModeReference, true, "valid", readView, true, coverage)
	if decision.status != "not_evaluated" || decision.exitCode == 0 || decision.acceptanceEligible {
		t.Fatalf("missing execution evidence decision = %+v", decision)
	}
}

func completeWriteCoverage() *datasetadapter.WriteCoverage {
	localeCounts := make(map[string]uint64, dataset.ReferenceLocales)
	subjectCounts := make(map[string]uint64, 10)
	for _, locale := range dataset.LocaleCatalog() {
		localeCounts[locale] = 1800
	}
	for subject := 0; subject < 10; subject++ {
		subjectCounts[strconv.Itoa(subject)] = 3600
	}
	return &datasetadapter.WriteCoverage{
		ObservedRun: true, SequenceSource: "observed-test-run",
		Permutation: "profile-2026-12-22-locale-block-7919", PermutationIdentity: strings.Repeat("b", 64),
		ProfileSHA256: datasetadapter.NormativeProfileSHA256, OperationDigest: datasetadapter.NormativeOperationDigest,
		OfferedWrites: 36000, UniqueTargets: 36000, NoTargetRepeats: true,
		CoordinateSpaceSize: 20000000, AllLocalesRepresented: true,
		FullDatasetCoverage: false, LocaleCounts: localeCounts, SubjectCounts: subjectCounts,
		CoordinateHash: strings.Repeat("c", 64), CoordinateHashAlgorithm: "test-coordinate-algorithm",
		Execution: completeExecutionCoverage(),
	}
}

func completeExecutionCoverage() *datasetadapter.WriteExecutionCoverage {
	localeAttempt := make(map[string]uint64, dataset.ReferenceLocales)
	localeCompleted := make(map[string]uint64, dataset.ReferenceLocales)
	subjectAttempt := make(map[string]uint64, 10)
	subjectCompleted := make(map[string]uint64, 10)
	for _, locale := range dataset.LocaleCatalog() {
		localeAttempt[locale] = 1800
		localeCompleted[locale] = 1800
	}
	for subject := 0; subject < 10; subject++ {
		key := strconv.Itoa(subject)
		subjectAttempt[key] = 3600
		subjectCompleted[key] = 3600
	}
	applicationCounts := make(map[string]uint64, dataset.ReferenceApplications)
	for application := 0; application < dataset.ReferenceApplications; application++ {
		applicationCounts[dataset.ReferenceShape.ApplicationSlug(application)] = 1440
	}
	environmentCounts := make(map[string]uint64, dataset.ReferenceEnvironments)
	for environment := 0; environment < dataset.ReferenceEnvironments; environment++ {
		environmentCounts[dataset.ReferenceShape.EnvironmentSlug(environment)] = 9000
	}
	namespaceCounts := make(map[string]uint64, dataset.ReferenceNamespaces)
	for namespace := 0; namespace < dataset.ReferenceNamespaces; namespace++ {
		namespaceCounts[dataset.ReferenceShape.NamespaceSlug(namespace)] = 720
	}
	keyCounts := make(map[string]uint64, 1800)
	for key := 0; key < 1800; key++ {
		keyCounts[strconv.Itoa(key)] = 20
	}
	hash := strings.Repeat("d", 64)
	return &datasetadapter.WriteExecutionCoverage{
		OfferedWriteCount: 36000, CompletedWriteCount: 36000,
		UniqueAttemptedCoordinateCount: 36000, UniqueCompletedCoordinateCount: 36000,
		LocaleAttemptCounts: localeAttempt, LocaleCompletedCounts: localeCompleted,
		SubjectAttemptCounts: subjectAttempt, SubjectCompletedCounts: subjectCompleted,
		CanonicalNamespaceReadOrdinalCoverage: completeOrdinalCoverage(3420000, 3419999),
		MetadataReadOrdinalCoverage:           completeOrdinalCoverage(144000, 143999),
		WriteOrdinalCoverage:                  completeOrdinalCoverage(36000, 35999),
		ApplicationCounts:                     applicationCounts, EnvironmentCounts: environmentCounts,
		NamespaceCounts: namespaceCounts, KeyCounts: keyCounts,
		AttemptedCoordinateHash: hash, CoordinateHash: hash,
		CoordinateHashAlgorithm: "sha256-sorted-coordinate-set-v1",
	}
}

func completeOrdinalCoverage(count, maximum uint64) datasetadapter.OrdinalCoverage {
	return datasetadapter.OrdinalCoverage{
		OfferedCount: count, CompletedCount: count, UniqueAttemptedCount: count, UniqueCompletedCount: count,
		MinimumOrdinal: 0, MaximumOrdinal: maximum, Contiguous: true, CompletedContiguous: true,
	}
}
