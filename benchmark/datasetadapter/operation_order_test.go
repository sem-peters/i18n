package datasetadapter

import (
	"bytes"
	"context"
	"testing"

	"github.com/sempeters/i18n/benchmark/runner"
)

func TestNormativeFirst1000OperationOrderDigest(t *testing.T) {
	var output bytes.Buffer
	evidence, err := WriteNormativeFirst1000(context.Background(), &output)
	if err != nil {
		t.Fatal(err)
	}
	if !evidence.Valid || evidence.ProfileSHA256 != NormativeProfileSHA256 || evidence.ActualOperationDigest != NormativeOperationDigest || evidence.LineCount != 1000 || evidence.ByteCount != 28430 {
		t.Fatalf("operation-order evidence = %+v", evidence)
	}
	lines := bytes.Split(output.Bytes(), []byte{'\n'})
	if len(lines) != 1001 || len(lines[1000]) != 0 {
		t.Fatalf("serialized line count/framing = %d", len(lines))
	}
	checks := map[int]string{
		0:   "0,0,canonicalNamespaceRead",
		950: "950,0,metadataRead",
		990: "990,0,singleValueWrite",
		999: "999,9,singleValueWrite",
	}
	for index, want := range checks {
		if got := string(lines[index]); got != want {
			t.Errorf("line %d = %q, want %q", index, got, want)
		}
	}
	t.Logf("operation_order_evidence=%+v", evidence)
}

func TestNormativeOperationSelectionDoesNotUseGlobalMod100(t *testing.T) {
	tests := []struct {
		global    uint64
		operation runner.Operation
		ordinal   uint64
		subject   uint64
	}{
		{global: 990, operation: runner.OperationSingleValueWrite, ordinal: 0, subject: 0},
		{global: 995, operation: runner.OperationSingleValueWrite, ordinal: 5, subject: 5},
		{global: 1000, operation: runner.OperationNamespaceRead, ordinal: 950, subject: 0},
		{global: 1990, operation: runner.OperationSingleValueWrite, ordinal: 10, subject: 0},
		{global: 1999, operation: runner.OperationSingleValueWrite, ordinal: 19, subject: 9},
		{global: 2990, operation: runner.OperationSingleValueWrite, ordinal: 20, subject: 0},
	}
	for _, test := range tests {
		operation, err := NormativeOperationAt(test.global)
		if err != nil {
			t.Fatal(err)
		}
		if operation.Operation != test.operation || operation.OperationOrdinal != test.ordinal || operation.SubjectOrdinal != test.subject {
			t.Errorf("global %d = %+v, want operation=%s ordinal=%d subject=%d", test.global, operation, test.operation, test.ordinal, test.subject)
		}
		sequence := operation.Sequence()
		if sequence.GlobalSequence != test.global || sequence.OperationOrdinal != test.ordinal || sequence.SubjectOrdinal != test.subject ||
			sequence.SuperblockOrdinal != operation.SuperblockOrdinal || sequence.OrdinalInSuperblock != test.global%normativeSuperblockRequests ||
			sequence.SubjectRequestOrdinal != operation.SubjectRequestOrdinal {
			t.Errorf("global %d runner sequence = %+v", test.global, sequence)
		}
	}
	if _, err := NormativeOperationAt(normativeTotalRequests); err == nil {
		t.Fatal("out-of-range global request ordinal was accepted")
	}
}

func TestNormativeOperationTotalsAndOrdinalRanges(t *testing.T) {
	readSeen := make([]bool, 3420000)
	metadataSeen := make([]bool, 144000)
	writeSeen := make([]bool, 36000)
	var readCounts, metadataCounts, writeCounts [normativeSubjectCount]uint64
	var readTotal, metadataTotal, writeTotal uint64
	for global := uint64(0); global < normativeTotalRequests; global++ {
		operation, err := NormativeOperationAt(global)
		if err != nil {
			t.Fatal(err)
		}
		if operation.GlobalRequestOrdinal != global || operation.SubjectOrdinal != global%normativeSubjectCount {
			t.Fatalf("global %d identity = %+v", global, operation)
		}
		if operation.PerSubjectOrdinal() != operation.OperationOrdinal/normativeSubjectCount {
			t.Fatalf("global %d per-subject ordinal = %+v", global, operation)
		}
		switch operation.Operation {
		case runner.OperationNamespaceRead:
			if operation.OperationOrdinal >= uint64(len(readSeen)) {
				t.Fatalf("global %d read ordinal %d outside range", global, operation.OperationOrdinal)
			}
			if readSeen[operation.OperationOrdinal] {
				t.Fatalf("duplicate read ordinal %d at global %d", operation.OperationOrdinal, global)
			}
			readSeen[operation.OperationOrdinal] = true
			readCounts[operation.SubjectOrdinal]++
			readTotal++
		case runner.OperationMetadataRead:
			if operation.OperationOrdinal >= uint64(len(metadataSeen)) {
				t.Fatalf("global %d metadata ordinal %d outside range", global, operation.OperationOrdinal)
			}
			if metadataSeen[operation.OperationOrdinal] {
				t.Fatalf("duplicate metadata ordinal %d at global %d", operation.OperationOrdinal, global)
			}
			metadataSeen[operation.OperationOrdinal] = true
			metadataCounts[operation.SubjectOrdinal]++
			metadataTotal++
		case runner.OperationSingleValueWrite:
			if operation.OperationOrdinal >= uint64(len(writeSeen)) {
				t.Fatalf("global %d write ordinal %d outside range", global, operation.OperationOrdinal)
			}
			if writeSeen[operation.OperationOrdinal] {
				t.Fatalf("duplicate write ordinal %d at global %d", operation.OperationOrdinal, global)
			}
			writeSeen[operation.OperationOrdinal] = true
			writeCounts[operation.SubjectOrdinal]++
			writeTotal++
			wantGlobal := operation.SuperblockOrdinal*1000 + 990 + operation.SubjectOrdinal
			if global != wantGlobal {
				t.Fatalf("write global rule: got %d, want %d", global, wantGlobal)
			}
		default:
			t.Fatalf("global %d has unknown operation %q", global, operation.Operation)
		}
	}
	if readTotal != 3420000 || metadataTotal != 144000 || writeTotal != 36000 {
		t.Fatalf("operation totals = %d/%d/%d", readTotal, metadataTotal, writeTotal)
	}
	for subject := uint64(0); subject < normativeSubjectCount; subject++ {
		if readCounts[subject] != 342000 || metadataCounts[subject] != 14400 || writeCounts[subject] != 3600 {
			t.Errorf("subject %d totals = %d/%d/%d", subject, readCounts[subject], metadataCounts[subject], writeCounts[subject])
		}
	}
	for ordinal, seen := range readSeen {
		if !seen {
			t.Fatalf("read ordinal %d was not covered", ordinal)
		}
	}
	for ordinal, seen := range metadataSeen {
		if !seen {
			t.Fatalf("metadata ordinal %d was not covered", ordinal)
		}
	}
	for ordinal, seen := range writeSeen {
		if !seen {
			t.Fatalf("write ordinal %d was not covered", ordinal)
		}
	}
	t.Logf("operation totals: reads=%d metadata=%d writes=%d; per subject reads=%d metadata=%d writes=%d", readTotal, metadataTotal, writeTotal, readCounts[0], metadataCounts[0], writeCounts[0])
}
