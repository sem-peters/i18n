package datasetadapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/sempeters/i18n/benchmark/runner"
)

const (
	normativeSuperblockRequests = uint64(1000)
	normativeSubjectCount       = uint64(10)
	normativeSuperblockCount    = uint64(3600)
	normativeTotalRequests      = normativeSuperblockRequests * normativeSuperblockCount
)

// NormativeOperation describes one global request and its operation-specific
// ordinal. Operation selection depends on subjectRequestOrdinal, never on
// globalRequestOrdinal%100.
type NormativeOperation struct {
	GlobalRequestOrdinal  uint64           `json:"global_request_ordinal"`
	SuperblockOrdinal     uint64           `json:"superblock_ordinal"`
	SubjectRequestOrdinal uint64           `json:"subject_request_ordinal"`
	SubjectOrdinal        uint64           `json:"subject_ordinal"`
	OperationOrdinal      uint64           `json:"operation_ordinal"`
	Operation             runner.Operation `json:"operation"`
}

// Sequence returns the additive runner boundary consumed by the factory.
func (o NormativeOperation) Sequence() runner.OperationSequence {
	return runner.OperationSequence{
		GlobalSequence: o.GlobalRequestOrdinal, OperationOrdinal: o.OperationOrdinal, SubjectOrdinal: o.SubjectOrdinal,
		SuperblockOrdinal: o.SuperblockOrdinal, OrdinalInSuperblock: o.GlobalRequestOrdinal % normativeSuperblockRequests,
		SubjectRequestOrdinal: o.SubjectRequestOrdinal,
	}
}

// PerSubjectOrdinal returns floor(operationOrdinal/10).
func (o NormativeOperation) PerSubjectOrdinal() uint64 {
	return o.OperationOrdinal / normativeSubjectCount
}

// NormativeOperationAt maps one offered global request ordinal to its operation
// and operation-specific ordinal using the final 1,000-request superblock.
func NormativeOperationAt(globalRequestOrdinal uint64) (NormativeOperation, error) {
	if globalRequestOrdinal >= normativeTotalRequests {
		return NormativeOperation{}, fmt.Errorf("datasetadapter: global request ordinal %d outside offered range 0..%d", globalRequestOrdinal, normativeTotalRequests-1)
	}
	superblock := globalRequestOrdinal / normativeSuperblockRequests
	ordinalInSuperblock := globalRequestOrdinal % normativeSuperblockRequests
	subjectRequestOrdinal := ordinalInSuperblock / normativeSubjectCount
	subject := globalRequestOrdinal % normativeSubjectCount
	operation := NormativeOperation{
		GlobalRequestOrdinal: globalRequestOrdinal, SuperblockOrdinal: superblock,
		SubjectRequestOrdinal: subjectRequestOrdinal, SubjectOrdinal: subject,
	}
	switch {
	case subjectRequestOrdinal <= 94:
		operation.Operation = runner.OperationNamespaceRead
		operation.OperationOrdinal = superblock*950 + subjectRequestOrdinal*10 + subject
	case subjectRequestOrdinal <= 98:
		operation.Operation = runner.OperationMetadataRead
		operation.OperationOrdinal = superblock*40 + (subjectRequestOrdinal-95)*10 + subject
	case subjectRequestOrdinal == 99:
		operation.Operation = runner.OperationSingleValueWrite
		operation.OperationOrdinal = superblock*10 + subject
	default:
		return NormativeOperation{}, fmt.Errorf("datasetadapter: invalid subject request ordinal %d", subjectRequestOrdinal)
	}
	return operation, nil
}

// NormativeOperationSequence is the runner-facing form of NormativeOperationAt.
func NormativeOperationSequence(globalRequestOrdinal uint64) (runner.Operation, runner.OperationSequence, error) {
	operation, err := NormativeOperationAt(globalRequestOrdinal)
	if err != nil {
		return "", runner.OperationSequence{}, err
	}
	return operation.Operation, operation.Sequence(), nil
}

// OperationOrderEvidence binds the final profile and the independently
// serialized first-1,000 operation order.
type OperationOrderEvidence struct {
	ProfileSHA256           string `json:"profile_sha256"`
	ExpectedOperationDigest string `json:"expected_operation_digest"`
	ActualOperationDigest   string `json:"actual_operation_digest"`
	LineCount               int    `json:"line_count"`
	ByteCount               int64  `json:"byte_count"`
	Valid                   bool   `json:"valid"`
}

// WriteNormativeFirst1000 serializes globalRequestOrdinal,subject,operation as
// UTF-8 lines with exactly one LF per line, including line 999, and verifies the
// final operation digest. It does not use the digest as an allocation rule.
func WriteNormativeFirst1000(ctx context.Context, output io.Writer) (OperationOrderEvidence, error) {
	evidence := OperationOrderEvidence{ProfileSHA256: NormativeProfileSHA256, ExpectedOperationDigest: NormativeOperationDigest}
	if ctx == nil {
		return evidence, errors.New("datasetadapter: nil context")
	}
	if output == nil {
		return evidence, errors.New("datasetadapter: nil operation-order writer")
	}
	hash := sha256.New()
	counter := &operationOrderCounter{writer: io.MultiWriter(output, hash)}
	for global := uint64(0); global < normativeSuperblockRequests; global++ {
		if global%100 == 0 {
			if err := ctx.Err(); err != nil {
				return evidence, err
			}
		}
		operation, err := NormativeOperationAt(global)
		if err != nil {
			return evidence, err
		}
		if _, err := fmt.Fprintf(counter, "%d,%d,%s\n", global, operation.SubjectOrdinal, normativeOperationName(operation.Operation)); err != nil {
			return evidence, err
		}
		evidence.LineCount++
	}
	evidence.ByteCount = counter.count
	evidence.ActualOperationDigest = hex.EncodeToString(hash.Sum(nil))
	evidence.Valid = evidence.LineCount == 1000 && evidence.ByteCount == 28430 && evidence.ActualOperationDigest == NormativeOperationDigest
	if !evidence.Valid {
		return evidence, fmt.Errorf("datasetadapter: normative first-1000 mismatch: lines=%d bytes=%d digest=%s", evidence.LineCount, evidence.ByteCount, evidence.ActualOperationDigest)
	}
	return evidence, nil
}

func normativeOperationName(operation runner.Operation) string {
	switch operation {
	case runner.OperationNamespaceRead:
		return "canonicalNamespaceRead"
	case runner.OperationMetadataRead:
		return "metadataRead"
	case runner.OperationSingleValueWrite:
		return "singleValueWrite"
	default:
		return "unknown"
	}
}

type operationOrderCounter struct {
	writer io.Writer
	count  int64
}

func (w *operationOrderCounter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	w.count += int64(n)
	return n, err
}
