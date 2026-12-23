package commands

import (
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/datasetadapter"
)

type datasetStatusDecision struct {
	status               string
	datasetContentStatus string
	acceptanceStatus     string
	acceptanceEligible   bool
	exitCode             int
}

// resolveDatasetValidationStatus prevents generic dataset content validity from
// becoming reference acceptance. systemEvidenceValid represents the complete
// real product/backend/hardware/performance evidence boundary; the native
// dataset command currently always supplies false.
func resolveDatasetValidationStatus(mode string, contentValid bool, profileConformanceStatus string, readView dataset.NamespaceReadViewValidation, systemEvidenceValid bool, writeCoverage *datasetadapter.WriteCoverage) datasetStatusDecision {
	decision := datasetStatusDecision{datasetContentStatus: "invalid", acceptanceStatus: "not_evaluated", exitCode: 1}
	if contentValid {
		decision.datasetContentStatus = "valid"
	}
	if mode == runnerModeSmoke {
		if contentValid && readView.Valid && readView.AcceptanceMode == dataset.ReadViewBenchmarkOnly {
			decision.status = "mechanics_valid"
			decision.exitCode = 0
		} else {
			decision.status = "failed"
		}
		return decision
	}

	allReferenceEvidence := contentValid && profileConformanceStatus == "valid" && systemEvidenceValid &&
		referenceWriteCoverageValid(writeCoverage) && referenceReadViewEvidenceValid(readView)
	if allReferenceEvidence {
		decision.status = "valid"
		decision.acceptanceStatus = "valid"
		decision.acceptanceEligible = true
		decision.exitCode = 0
		return decision
	}
	if !contentValid {
		decision.status = "failed"
		decision.acceptanceStatus = "failed"
		return decision
	}
	decision.status = "not_evaluated"
	return decision
}

func referenceReadViewEvidenceValid(readView dataset.NamespaceReadViewValidation) bool {
	evidence := readView.ProductCJSONv1
	if !readView.ContentValid || !readView.Valid || !readView.ReferenceAcceptanceValid ||
		!readView.ProductCanonicalConfirmed || !readView.ProductAPISchemaConfirmed ||
		!readView.ProductCanonicalJSON || !readView.CJSONV1Compliant ||
		!readView.AllPresentNonEmpty || !readView.AllInitialRevision || !readView.Deterministic ||
		evidence == nil || !evidence.ReadViewConfirmed {
		return false
	}
	actualHash := "sha256:" + readView.PayloadSHA256
	return readView.Format == datasetadapter.CJSONFormatJSON &&
		readView.Compliance == datasetadapter.CJSONViewCodec &&
		readView.MediaType == datasetadapter.CJSONViewMediaType &&
		readView.ContentEncoding == datasetadapter.CJSONViewEncoding &&
		readView.ProductAPISchemaEvidence == datasetadapter.CJSONViewSchema &&
		evidence.SchemaSnapshot == datasetadapter.CJSONViewSchema &&
		evidence.SchemaSHA256 == datasetadapter.CJSONViewSchemaSHA256 &&
		evidence.CodecConformance == datasetadapter.CJSONViewCodec &&
		evidence.CodecVersion == datasetadapter.CJSONViewCodecVersion &&
		evidence.MediaType == datasetadapter.CJSONViewMediaType &&
		evidence.ContentEncoding == datasetadapter.CJSONViewEncoding &&
		validRawSHA256(readView.PayloadSHA256) && evidence.PayloadSHA256 == actualHash &&
		evidence.RepresentationSHA256 == actualHash &&
		evidence.Application == readView.Application && evidence.Environment == readView.Environment &&
		evidence.Namespace != nil && *evidence.Namespace == readView.Namespace &&
		evidence.ContentRevision == dataset.InitialValueRevision &&
		evidence.StructureRevision == dataset.InitialValueRevision &&
		validPrefixedSHA256(evidence.ExportStructureHash)
}

func validRawSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validPrefixedSHA256(value string) bool {
	return strings.HasPrefix(value, "sha256:") && validRawSHA256(strings.TrimPrefix(value, "sha256:"))
}

// referenceWriteCoverageValid requires observed-run evidence. Deterministic
// sequence analysis is published separately but cannot satisfy this check.
func referenceWriteCoverageValid(coverage *datasetadapter.WriteCoverage) bool {
	if coverage == nil || !coverage.ObservedRun || coverage.SequenceSource == "" || coverage.OfferedWrites != 36000 || coverage.UniqueTargets != 36000 ||
		coverage.RepeatedTargets != 0 || !coverage.NoTargetRepeats || coverage.CoordinateSpaceSize != 20000000 ||
		coverage.FullDatasetCoverage || !coverage.AllLocalesRepresented || len(coverage.LocaleCounts) != dataset.ReferenceLocales ||
		coverage.ProfileSHA256 != datasetadapter.NormativeProfileSHA256 || coverage.OperationDigest != datasetadapter.NormativeOperationDigest ||
		coverage.Permutation != "profile-2026-12-22-locale-block-7919" || coverage.PermutationIdentity == "" ||
		coverage.CoordinateHash == "" || coverage.CoordinateHashAlgorithm == "" || coverage.Execution == nil ||
		!coverage.Execution.HasCompleteReferenceShape() || len(coverage.SubjectCounts) != 10 {
		return false
	}
	for _, locale := range dataset.LocaleCatalog() {
		if coverage.LocaleCounts[locale] != 1800 {
			return false
		}
	}
	for subject := 0; subject < 10; subject++ {
		if coverage.SubjectCounts[strconv.Itoa(subject)] != 3600 {
			return false
		}
	}
	return true
}
