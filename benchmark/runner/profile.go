package runner

import (
	"bytes"
	"crypto/sha256"
	"fmt"
)

const (
	// ReferenceProfileVersion and ReferenceProfileSHA256 pin the final atomic
	// API profile. No other profile hash is accepted for reference scheduling.
	ReferenceProfileVersion = "2026-12-22"
	ReferenceProfileSHA256  = "1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34"

	// ReferenceFirst1000SHA256 covers the normative UTF-8 serialization of
	// 1000 lines and 28430 bytes, including the LF after line 999.
	ReferenceFirst1000SHA256    = "2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc"
	ReferenceFirst1000Lines     = 1000
	ReferenceFirst1000ByteCount = 28430

	ReferenceSuperblockRequests = 1000
	ReferenceSuperblockCount    = 3600
	ReferenceSubjectCount       = 10
	ReferenceScheduleShape      = "normative-1000-superblock"
	SmokeScheduleShape          = "non-normative-small-smoke"

	ReferenceNamespaceReadTotal = 3420000
	ReferenceMetadataReadTotal  = 144000
	ReferenceWriteTotal         = 36000
)

type scheduledOperation struct {
	operation Operation
	sequence  OperationSequence
}

func newOperationSequence(globalOrdinal, operationOrdinal uint64) OperationSequence {
	ordinalInSuperblock := globalOrdinal % ReferenceSuperblockRequests
	return OperationSequence{
		GlobalSequence:        globalOrdinal,
		OperationOrdinal:      operationOrdinal,
		SubjectOrdinal:        globalOrdinal % ReferenceSubjectCount,
		SuperblockOrdinal:     globalOrdinal / ReferenceSuperblockRequests,
		OrdinalInSuperblock:   ordinalInSuperblock,
		SubjectRequestOrdinal: ordinalInSuperblock / ReferenceSubjectCount,
	}
}

// normativeOperationAt implements the final profile's allocation rule. The
// operation depends on subjectRequestOrdinal, never globalRequestOrdinal%100.
func normativeOperationAt(globalOrdinal uint64) scheduledOperation {
	sequence := newOperationSequence(globalOrdinal, 0)
	superblock := sequence.SuperblockOrdinal
	subjectRequest := sequence.SubjectRequestOrdinal
	subject := sequence.SubjectOrdinal

	switch {
	case subjectRequest <= 94:
		sequence.OperationOrdinal = superblock*950 + subjectRequest*10 + subject
		return scheduledOperation{operation: OperationNamespaceRead, sequence: sequence}
	case subjectRequest <= 98:
		sequence.OperationOrdinal = superblock*40 + (subjectRequest-95)*10 + subject
		return scheduledOperation{operation: OperationMetadataRead, sequence: sequence}
	default:
		sequence.OperationOrdinal = superblock*10 + subject
		return scheduledOperation{operation: OperationSingleValueWrite, sequence: sequence}
	}
}

func operationForSubjectRequest(subjectRequest uint64) Operation {
	switch {
	case subjectRequest <= 94:
		return OperationNamespaceRead
	case subjectRequest <= 98:
		return OperationMetadataRead
	default:
		return OperationSingleValueWrite
	}
}

func normativeOperationName(operation Operation) string {
	switch operation {
	case OperationNamespaceRead:
		return "canonicalNamespaceRead"
	case OperationMetadataRead:
		return "metadataRead"
	case OperationSingleValueWrite:
		return "singleValueWrite"
	default:
		return "unknown"
	}
}

// normativeFirst1000Serialisation reproduces the exact profile artifact used
// for the compatibility digest. The digest is a check, not an allocation rule.
func normativeFirst1000Serialisation() []byte {
	serialized := make([]byte, 0, ReferenceFirst1000ByteCount)
	for subjectRequest := uint64(0); subjectRequest < 100; subjectRequest++ {
		operation := normativeOperationName(operationForSubjectRequest(subjectRequest))
		for subject := uint64(0); subject < ReferenceSubjectCount; subject++ {
			globalOrdinal := subjectRequest*ReferenceSubjectCount + subject
			serialized = append(serialized, fmt.Sprintf("%d,%d,%s\n", globalOrdinal, subject, operation)...)
		}
	}
	return serialized
}

func isNormativeSuperblockConfig(cfg SustainedConfig) bool {
	return (cfg.ScheduleShape == ReferenceScheduleShape || cfg.ScheduleShape == "") &&
		cfg.RequestsPerInterval == ReferenceSuperblockRequests &&
		cfg.NamespaceReads == 950 && cfg.MetadataReads == 40 && cfg.SingleValueWrites == 10
}

func validateReferenceProfile(version, profileSHA256, first1000SHA256 string) error {
	if version != ReferenceProfileVersion || profileSHA256 != ReferenceProfileSHA256 {
		return fmt.Errorf("stale or unsupported reference profile version/SHA-256 %q/%q; require %q/%q",
			version, profileSHA256, ReferenceProfileVersion, ReferenceProfileSHA256)
	}
	serialized := normativeFirst1000Serialisation()
	digest := fmt.Sprintf("%x", sha256.Sum256(serialized))
	if len(serialized) != ReferenceFirst1000ByteCount || bytes.Count(serialized, []byte{'\n'}) != ReferenceFirst1000Lines ||
		digest != ReferenceFirst1000SHA256 || first1000SHA256 != ReferenceFirst1000SHA256 {
		return fmt.Errorf("normative first-1000 digest mismatch: lines=%d bytes=%d digest=%s configured=%s",
			bytes.Count(serialized, []byte{'\n'}), len(serialized), digest, first1000SHA256)
	}
	return nil
}
