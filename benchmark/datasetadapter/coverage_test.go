package datasetadapter

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/runner"
)

func TestExecutionCoverageFirst1000Operations(t *testing.T) {
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewExecutionCoverageRecorder(generator)
	if err != nil {
		t.Fatal(err)
	}
	permutation, err := newWritePermutation(generator)
	if err != nil {
		t.Fatal(err)
	}
	shape := generator.Shape()
	for global := uint64(0); global < 1000; global++ {
		operation, err := NormativeOperationAt(global)
		if err != nil {
			t.Fatal(err)
		}
		request := runner.Request{Operation: operation.Operation, Sequence: global}
		switch operation.Operation {
		case runner.OperationNamespaceRead:
			coordinate := readCoordinate(shape, operation.OperationOrdinal, true)
			request.Application = shape.ApplicationSlug(coordinate.application)
			request.Environment = shape.EnvironmentSlug(coordinate.environment)
			request.Namespace = shape.NamespaceSlug(coordinate.namespace)
		case runner.OperationMetadataRead:
			coordinate := readCoordinate(shape, operation.OperationOrdinal, false)
			request.Application = shape.ApplicationSlug(coordinate.application)
			request.Environment = shape.EnvironmentSlug(coordinate.environment)
		case runner.OperationSingleValueWrite:
			record := newWriteCoverageRecord(t, generator, permutation, operation.OperationOrdinal, true, true)
			if record.GlobalRequestOrdinal != global {
				t.Fatalf("write global = %d, want %d", record.GlobalRequestOrdinal, global)
			}
			if err := recorder.Record(record); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := recorder.Record(NewOperationCoverageRecord(request, operation.Sequence(), true, true)); err != nil {
			t.Fatal(err)
		}
	}
	execution := recorder.ExecutionSnapshot()
	assertOrdinalCoverage(t, "reads", execution.CanonicalNamespaceReadOrdinalCoverage, 950, 949)
	assertOrdinalCoverage(t, "metadata", execution.MetadataReadOrdinalCoverage, 40, 39)
	assertOrdinalCoverage(t, "writes", execution.WriteOrdinalCoverage, 10, 9)
	for subject := 0; subject < 10; subject++ {
		key := strconv.Itoa(subject)
		if execution.SubjectAttemptCounts[key] != 1 || execution.SubjectCompletedCounts[key] != 1 {
			t.Errorf("subject %s write coverage = %d/%d", key, execution.SubjectAttemptCounts[key], execution.SubjectCompletedCounts[key])
		}
	}
}

func TestExecutionCoverage36000CompletedWrites(t *testing.T) {
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	permutation, err := newWritePermutation(generator)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewExecutionCoverageRecorder(generator)
	if err != nil {
		t.Fatal(err)
	}
	analysis, err := AnalyzeWriteCoverage(context.Background(), generator, 36000)
	if err != nil {
		t.Fatal(err)
	}
	for ordinal := uint64(0); ordinal < 36000; ordinal++ {
		if err := recorder.Record(newWriteCoverageRecord(t, generator, permutation, ordinal, true, true)); err != nil {
			t.Fatal(err)
		}
	}
	observed := recorder.Snapshot(analysis)
	if !observed.ObservedRun || observed.SequenceSource != "observed-run" || observed.Execution == nil {
		t.Fatalf("observed snapshot = %+v", observed)
	}
	if analysis.ObservedRun || analysis.Execution != nil {
		t.Fatal("snapshot mutated deterministic input analysis")
	}
	execution := observed.Execution
	if execution.OfferedWriteCount != 36000 || execution.CompletedWriteCount != 36000 ||
		execution.UniqueAttemptedCoordinateCount != 36000 || execution.UniqueCompletedCoordinateCount != 36000 || execution.RepeatAttemptCount != 0 {
		t.Fatalf("write execution coverage = %+v", execution)
	}
	for _, locale := range dataset.LocaleCatalog() {
		if execution.LocaleAttemptCounts[locale] != 1800 || execution.LocaleCompletedCounts[locale] != 1800 {
			t.Errorf("locale %s attempted/completed = %d/%d", locale, execution.LocaleAttemptCounts[locale], execution.LocaleCompletedCounts[locale])
		}
	}
	for subject := 0; subject < 10; subject++ {
		key := strconv.Itoa(subject)
		if execution.SubjectAttemptCounts[key] != 3600 || execution.SubjectCompletedCounts[key] != 3600 {
			t.Errorf("subject %s attempted/completed = %d/%d", key, execution.SubjectAttemptCounts[key], execution.SubjectCompletedCounts[key])
		}
	}
	assertOrdinalCoverage(t, "writes", execution.WriteOrdinalCoverage, 36000, 35999)
	if execution.AttemptedCoordinateHash == "" || execution.AttemptedCoordinateHash != execution.CoordinateHash || execution.CoordinateHashAlgorithm != coordinateSetHashAlgorithm {
		t.Fatalf("coordinate hashes = %+v", execution)
	}
	if observed.FullDatasetCoverage {
		t.Fatal("observed snapshot claims full 20M coverage")
	}
	t.Logf("completed write evidence: offered=%d completed=%d uniqueAttempted=%d uniqueCompleted=%d repeats=%d coordinateHash=%s",
		execution.OfferedWriteCount, execution.CompletedWriteCount, execution.UniqueAttemptedCoordinateCount,
		execution.UniqueCompletedCoordinateCount, execution.RepeatAttemptCount, execution.CoordinateHash)
}

func TestExecutionCoverageHasCompleteReferenceShape(t *testing.T) {
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	permutation, err := newWritePermutation(generator)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewExecutionCoverageRecorder(generator)
	if err != nil {
		t.Fatal(err)
	}
	shape := generator.Shape()
	for global := uint64(0); global < normativeTotalRequests; global++ {
		operation, err := NormativeOperationAt(global)
		if err != nil {
			t.Fatal(err)
		}
		if operation.Operation == runner.OperationSingleValueWrite {
			if err := recorder.Record(newWriteCoverageRecord(t, generator, permutation, operation.OperationOrdinal, true, true)); err != nil {
				t.Fatal(err)
			}
			continue
		}
		request := runner.Request{Operation: operation.Operation, Sequence: global}
		if operation.Operation == runner.OperationNamespaceRead {
			coordinate := readCoordinate(shape, operation.OperationOrdinal, true)
			request.Application = shape.ApplicationSlug(coordinate.application)
			request.Environment = shape.EnvironmentSlug(coordinate.environment)
			request.Namespace = shape.NamespaceSlug(coordinate.namespace)
		} else {
			coordinate := readCoordinate(shape, operation.OperationOrdinal, false)
			request.Application = shape.ApplicationSlug(coordinate.application)
			request.Environment = shape.EnvironmentSlug(coordinate.environment)
		}
		if err := recorder.Record(NewOperationCoverageRecord(request, operation.Sequence(), true, true)); err != nil {
			t.Fatal(err)
		}
	}
	execution := recorder.ExecutionSnapshot()
	if !execution.HasCompleteReferenceShape() {
		t.Fatalf("complete-shape recorder mechanics were rejected: %+v", execution)
	}
	t.Logf("complete-shape recorder mechanics: reads=%d metadata=%d writes=%d coordinateHash=%s",
		execution.CanonicalNamespaceReadOrdinalCoverage.CompletedCount,
		execution.MetadataReadOrdinalCoverage.CompletedCount,
		execution.CompletedWriteCount, execution.CoordinateHash)
}

func TestExecutionCoverageAttemptedCompletedAndRepeats(t *testing.T) {
	generator, err := dataset.NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	permutation, err := newWritePermutation(generator)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewExecutionCoverageRecorder(generator)
	if err != nil {
		t.Fatal(err)
	}
	for ordinal := uint64(0); ordinal < 10; ordinal++ {
		completed := ordinal != 7
		good := completed && ordinal != 8
		if err := recorder.Record(newWriteCoverageRecord(t, generator, permutation, ordinal, completed, good)); err != nil {
			t.Fatal(err)
		}
	}
	if err := recorder.Record(newWriteCoverageRecord(t, generator, permutation, 7, true, true)); err != nil {
		t.Fatal(err)
	}
	execution := recorder.ExecutionSnapshot()
	if execution.OfferedWriteCount != 11 || execution.CompletedWriteCount != 10 ||
		execution.UniqueAttemptedCoordinateCount != 10 || execution.UniqueCompletedCoordinateCount != 10 || execution.RepeatAttemptCount != 1 {
		t.Fatalf("attempted/completed/repeat coverage = %+v", execution)
	}
	repeatLocale := dataset.LocaleCatalog()[7]
	if execution.LocaleAttemptCounts[repeatLocale] != 2 || execution.LocaleCompletedCounts[repeatLocale] != 1 {
		t.Errorf("repeat locale evidence = %+v", execution.LocaleAttemptCounts)
	}
	if execution.SubjectAttemptCounts["7"] != 2 || execution.SubjectCompletedCounts["7"] != 1 {
		t.Errorf("repeat subject evidence = %+v", execution.SubjectAttemptCounts)
	}
	coverage := execution.WriteOrdinalCoverage
	if coverage.OfferedCount != 11 || coverage.CompletedCount != 10 || coverage.UniqueAttemptedCount != 10 || coverage.UniqueCompletedCount != 10 || !coverage.Contiguous || !coverage.CompletedContiguous {
		t.Fatalf("ordinal repeat evidence = %+v", coverage)
	}

	zero := newWriteCoverageRecord(t, generator, permutation, 0, true, true)
	encoded, err := json.Marshal(zero)
	if err != nil {
		t.Fatal(err)
	}
	if zero.WriteOrdinal == nil || *zero.WriteOrdinal != 0 || !strings.Contains(string(encoded), `"writeOrdinal":0`) {
		t.Fatalf("zero write ordinal was not preserved: %s", encoded)
	}
	invalid := zero
	invalid.Locale = "not-a-locale"
	if err := recorder.Record(invalid); err == nil {
		t.Fatal("invalid coordinate was accepted")
	}
	invalid = zero
	invalid.Completed = false
	invalid.Good = true
	if err := recorder.Record(invalid); err == nil {
		t.Fatal("good but incomplete record was accepted")
	}
}

func newWriteCoverageRecord(t *testing.T, generator *dataset.Generator, permutation writePermutation, ordinal uint64, completed, good bool) OperationCoverageRecord {
	t.Helper()
	subject := ordinal % 10
	global := (ordinal/10)*1000 + 990 + subject
	operation, err := NormativeOperationAt(global)
	if err != nil {
		t.Fatal(err)
	}
	if operation.Operation != runner.OperationSingleValueWrite || operation.OperationOrdinal != ordinal {
		t.Fatalf("write ordinal %d mapped to %+v", ordinal, operation)
	}
	coordinate, err := writeCoordinate(generator, permutation, ordinal)
	if err != nil {
		t.Fatal(err)
	}
	shape := generator.Shape()
	key, err := generator.KeyAt(coordinate.application, coordinate.namespace, coordinate.key)
	if err != nil {
		t.Fatal(err)
	}
	request := runner.Request{
		Operation: runner.OperationSingleValueWrite, Sequence: global,
		Application: shape.ApplicationSlug(coordinate.application), Environment: shape.EnvironmentSlug(coordinate.environment),
		Namespace: shape.NamespaceSlug(coordinate.namespace), Key: key, Locale: shape.LocaleSlug(coordinate.locale),
		WriteOrdinal: ordinal, BaseRevision: dataset.InitialValueRevision,
	}
	return NewOperationCoverageRecord(request, operation.Sequence(), completed, good)
}

func assertOrdinalCoverage(t *testing.T, name string, coverage OrdinalCoverage, wantCount uint64, wantMaximum uint64) {
	t.Helper()
	if coverage.OfferedCount != wantCount || coverage.CompletedCount != wantCount ||
		coverage.UniqueAttemptedCount != wantCount || coverage.UniqueCompletedCount != wantCount ||
		coverage.MinimumOrdinal != 0 || coverage.MaximumOrdinal != wantMaximum || !coverage.Contiguous || !coverage.CompletedContiguous {
		t.Errorf("%s ordinal coverage = %+v, want count=%d max=%d contiguous", name, coverage, wantCount, wantMaximum)
	}
}
