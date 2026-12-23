package datasetadapter

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/runner"
)

const coordinateSetHashAlgorithm = "sha256-sorted-coordinate-set-v1"

// OperationCoverageRecord is the additive raw runner record consumed by
// ExecutionCoverageRecorder. WriteOrdinal is present for every write, including
// ordinal zero. Completed records may be good or failed; Good never substitutes
// for Completed.
type OperationCoverageRecord struct {
	GlobalRequestOrdinal  uint64           `json:"globalRequestOrdinal"`
	RequestSequence       uint64           `json:"requestSequence"`
	SuperblockOrdinal     uint64           `json:"superblockOrdinal"`
	OrdinalInSuperblock   uint64           `json:"ordinalInSuperblock"`
	SubjectRequestOrdinal uint64           `json:"subjectRequestOrdinal"`
	OperationOrdinal      uint64           `json:"operationOrdinal"`
	WriteOrdinal          *uint64          `json:"writeOrdinal,omitempty"`
	SubjectOrdinal        uint64           `json:"subjectOrdinal"`
	Operation             runner.Operation `json:"operation"`
	Coordinate            string           `json:"coordinate"`
	Application           string           `json:"application"`
	Environment           string           `json:"environment"`
	Namespace             string           `json:"namespace"`
	Key                   string           `json:"key"`
	Locale                string           `json:"locale"`
	Completed             bool             `json:"completed"`
	Good                  bool             `json:"good"`
}

// NewOperationCoverageRecord preserves the request coordinate and additive
// runner sequence in one raw coverage record.
func NewOperationCoverageRecord(request runner.Request, sequence runner.OperationSequence, completed, good bool) OperationCoverageRecord {
	record := OperationCoverageRecord{
		GlobalRequestOrdinal: sequence.GlobalSequence, RequestSequence: request.Sequence, SuperblockOrdinal: sequence.SuperblockOrdinal,
		OrdinalInSuperblock: sequence.OrdinalInSuperblock, SubjectRequestOrdinal: sequence.SubjectRequestOrdinal,
		OperationOrdinal: sequence.OperationOrdinal, SubjectOrdinal: sequence.SubjectOrdinal,
		Operation: request.Operation, Coordinate: CoordinateIdentity(request),
		Application: request.Application, Environment: request.Environment, Namespace: request.Namespace,
		Key: request.Key, Locale: request.Locale, Completed: completed, Good: good,
	}
	if request.Operation == runner.OperationSingleValueWrite {
		writeOrdinal := request.WriteOrdinal
		record.WriteOrdinal = &writeOrdinal
	}
	return record
}

// CoordinateIdentity returns an unambiguous coordinate for raw coverage logs.
// Contract slugs, keys, and locales cannot contain NUL.
func CoordinateIdentity(request runner.Request) string {
	return coordinateIdentityParts(request.Application, request.Environment, request.Namespace, request.Key, request.Locale)
}

func coordinateIdentityParts(application, environment, namespace, key, locale string) string {
	return strings.Join([]string{application, environment, namespace, key, locale}, "\x00")
}

// ExecutionCoverageRecorder validates and aggregates raw attempted/completed
// operation records. It is safe for concurrent runner goroutines.
type ExecutionCoverageRecorder struct {
	generator   *dataset.Generator
	permutation writePermutation

	mu                   sync.Mutex
	attemptedCoordinates map[string]struct{}
	completedCoordinates map[string]struct{}
	localeAttempt        map[string]uint64
	localeCompleted      map[string]uint64
	subjectAttempt       map[string]uint64
	subjectCompleted     map[string]uint64
	applicationCounts    map[string]uint64
	environmentCounts    map[string]uint64
	namespaceCounts      map[string]uint64
	keyCounts            map[string]uint64
	readOrdinals         ordinalCoverageAccumulator
	metadataOrdinals     ordinalCoverageAccumulator
	writeOrdinals        ordinalCoverageAccumulator
}

// NewExecutionCoverageRecorder constructs a recorder bound to the same
// validated generator used by the request factory.
func NewExecutionCoverageRecorder(generator *dataset.Generator) (*ExecutionCoverageRecorder, error) {
	permutation, err := newWritePermutation(generator)
	if err != nil {
		return nil, err
	}
	return &ExecutionCoverageRecorder{
		generator: generator, permutation: permutation,
		attemptedCoordinates: make(map[string]struct{}), completedCoordinates: make(map[string]struct{}),
		localeAttempt: make(map[string]uint64), localeCompleted: make(map[string]uint64),
		subjectAttempt: make(map[string]uint64), subjectCompleted: make(map[string]uint64),
		applicationCounts: make(map[string]uint64), environmentCounts: make(map[string]uint64),
		namespaceCounts: make(map[string]uint64), keyCounts: make(map[string]uint64),
	}, nil
}

// Record validates and records one attempted operation and its final completion
// status. Call exactly once per attempt after the outcome is known.
func (r *ExecutionCoverageRecorder) Record(record OperationCoverageRecord) error {
	if r == nil || r.generator == nil {
		return errors.New("datasetadapter: nil coverage recorder")
	}
	if !record.Completed && record.Good {
		return errors.New("datasetadapter: good operation is not marked completed")
	}
	normative, err := NormativeOperationAt(record.GlobalRequestOrdinal)
	if err != nil {
		return err
	}
	if record.RequestSequence != record.GlobalRequestOrdinal {
		return fmt.Errorf("datasetadapter: request/global sequence mismatch at global %d", record.GlobalRequestOrdinal)
	}
	if normative.Operation != record.Operation || normative.OperationOrdinal != record.OperationOrdinal ||
		normative.SubjectOrdinal != record.SubjectOrdinal || normative.SuperblockOrdinal != record.SuperblockOrdinal ||
		normative.SubjectRequestOrdinal != record.SubjectRequestOrdinal ||
		record.OrdinalInSuperblock != record.GlobalRequestOrdinal%normativeSuperblockRequests {
		return fmt.Errorf("datasetadapter: coverage sequence mismatch at global %d", record.GlobalRequestOrdinal)
	}
	if record.Coordinate == "" || record.Coordinate != coordinateIdentityParts(record.Application, record.Environment, record.Namespace, record.Key, record.Locale) {
		return fmt.Errorf("datasetadapter: raw coordinate missing or inconsistent at global %d", record.GlobalRequestOrdinal)
	}
	shape := r.generator.Shape()
	switch record.Operation {
	case runner.OperationNamespaceRead:
		if record.WriteOrdinal != nil {
			return errors.New("datasetadapter: namespace read contains a write ordinal")
		}
		expected := readCoordinate(shape, record.OperationOrdinal, true)
		if record.Application != shape.ApplicationSlug(expected.application) || record.Environment != shape.EnvironmentSlug(expected.environment) || record.Namespace != shape.NamespaceSlug(expected.namespace) {
			return fmt.Errorf("datasetadapter: namespace-read coordinate mismatch at ordinal %d", record.OperationOrdinal)
		}
	case runner.OperationMetadataRead:
		if record.WriteOrdinal != nil {
			return errors.New("datasetadapter: metadata read contains a write ordinal")
		}
		expected := readCoordinate(shape, record.OperationOrdinal, false)
		if record.Application != shape.ApplicationSlug(expected.application) || record.Environment != shape.EnvironmentSlug(expected.environment) || record.Namespace != "" {
			return fmt.Errorf("datasetadapter: metadata coordinate mismatch at ordinal %d", record.OperationOrdinal)
		}
	case runner.OperationSingleValueWrite:
		if record.WriteOrdinal == nil || *record.WriteOrdinal != record.OperationOrdinal {
			return fmt.Errorf("datasetadapter: write ordinal missing or mismatched at global %d", record.GlobalRequestOrdinal)
		}
		expected, err := writeCoordinate(r.generator, r.permutation, record.OperationOrdinal)
		if err != nil {
			return err
		}
		key, err := r.generator.KeyAt(expected.application, expected.namespace, expected.key)
		if err != nil {
			return err
		}
		if record.Application != shape.ApplicationSlug(expected.application) || record.Environment != shape.EnvironmentSlug(expected.environment) ||
			record.Namespace != shape.NamespaceSlug(expected.namespace) || record.Key != key || record.Locale != shape.LocaleSlug(expected.locale) {
			return fmt.Errorf("datasetadapter: write coordinate mismatch at ordinal %d", record.OperationOrdinal)
		}
	default:
		return fmt.Errorf("datasetadapter: unsupported coverage operation %q", record.Operation)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	switch record.Operation {
	case runner.OperationNamespaceRead:
		r.readOrdinals.record(record.OperationOrdinal, record.Completed)
	case runner.OperationMetadataRead:
		r.metadataOrdinals.record(record.OperationOrdinal, record.Completed)
	case runner.OperationSingleValueWrite:
		r.writeOrdinals.record(record.OperationOrdinal, record.Completed)
		if _, exists := r.attemptedCoordinates[record.Coordinate]; !exists {
			r.attemptedCoordinates[record.Coordinate] = struct{}{}
		}
		r.localeAttempt[record.Locale]++
		subject := strconv.FormatUint(record.SubjectOrdinal, 10)
		r.subjectAttempt[subject]++
		r.applicationCounts[record.Application]++
		r.environmentCounts[record.Environment]++
		r.namespaceCounts[record.Namespace]++
		r.keyCounts[record.Key]++
		if record.Completed {
			r.completedCoordinates[record.Coordinate] = struct{}{}
			r.localeCompleted[record.Locale]++
			r.subjectCompleted[subject]++
		}
	}
	return nil
}

// Snapshot attaches separate observed execution evidence to deterministic
// offered-mapping analysis. The input analysis remains unchanged.
func (r *ExecutionCoverageRecorder) Snapshot(analysis WriteCoverage) WriteCoverage {
	execution := r.ExecutionSnapshot()
	analysis.Execution = &execution
	analysis.ObservedRun = true
	analysis.SequenceSource = "observed-run"
	return analysis
}

// ExecutionSnapshot returns a deep copy of the current attempted/completed
// evidence. Repeated attempts remain visible in offered and repeat counts.
func (r *ExecutionCoverageRecorder) ExecutionSnapshot() WriteExecutionCoverage {
	if r == nil {
		return WriteExecutionCoverage{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	attemptedWriteCount := r.writeOrdinals.attemptedTotal
	return WriteExecutionCoverage{
		OfferedWriteCount: attemptedWriteCount, CompletedWriteCount: r.writeOrdinals.completedTotal,
		UniqueAttemptedCoordinateCount: uint64(len(r.attemptedCoordinates)),
		UniqueCompletedCoordinateCount: uint64(len(r.completedCoordinates)),
		RepeatAttemptCount:             attemptedWriteCount - uint64(len(r.attemptedCoordinates)),
		LocaleAttemptCounts:            cloneCounts(r.localeAttempt), LocaleCompletedCounts: cloneCounts(r.localeCompleted),
		SubjectAttemptCounts: cloneCounts(r.subjectAttempt), SubjectCompletedCounts: cloneCounts(r.subjectCompleted),
		CanonicalNamespaceReadOrdinalCoverage: r.readOrdinals.snapshot(),
		MetadataReadOrdinalCoverage:           r.metadataOrdinals.snapshot(),
		WriteOrdinalCoverage:                  r.writeOrdinals.snapshot(),
		ApplicationCounts:                     cloneCounts(r.applicationCounts), EnvironmentCounts: cloneCounts(r.environmentCounts),
		NamespaceCounts: cloneCounts(r.namespaceCounts), KeyCounts: cloneCounts(r.keyCounts),
		AttemptedCoordinateHash: hashCoordinateSet(r.attemptedCoordinates),
		CoordinateHash:          hashCoordinateSet(r.completedCoordinates), CoordinateHashAlgorithm: coordinateSetHashAlgorithm,
	}
}

// HasCompleteReferenceShape checks only the structural counts, ranges, maps,
// and hashes required by the final profile. It does not prove record provenance,
// a real backend, or an observed run; reference acceptance requires independent
// provenance evidence in addition to this structural check.
func (c WriteExecutionCoverage) HasCompleteReferenceShape() bool {
	if c.OfferedWriteCount != 36000 || c.CompletedWriteCount != 36000 ||
		c.UniqueAttemptedCoordinateCount != 36000 || c.UniqueCompletedCoordinateCount != 36000 || c.RepeatAttemptCount != 0 ||
		!validOrdinalCoverage(c.CanonicalNamespaceReadOrdinalCoverage, 3420000, 3419999) ||
		!validOrdinalCoverage(c.MetadataReadOrdinalCoverage, 144000, 143999) ||
		!validOrdinalCoverage(c.WriteOrdinalCoverage, 36000, 35999) ||
		c.CoordinateHashAlgorithm != coordinateSetHashAlgorithm || c.AttemptedCoordinateHash == "" ||
		c.AttemptedCoordinateHash != c.CoordinateHash || len(c.ApplicationCounts) != dataset.ReferenceApplications ||
		len(c.EnvironmentCounts) != dataset.ReferenceEnvironments || len(c.NamespaceCounts) != dataset.ReferenceNamespaces ||
		len(c.KeyCounts) != 1800 || len(c.LocaleAttemptCounts) != dataset.ReferenceLocales ||
		len(c.LocaleCompletedCounts) != dataset.ReferenceLocales || len(c.SubjectAttemptCounts) != 10 || len(c.SubjectCompletedCounts) != 10 {
		return false
	}
	for _, locale := range dataset.LocaleCatalog() {
		if c.LocaleAttemptCounts[locale] != 1800 || c.LocaleCompletedCounts[locale] != 1800 {
			return false
		}
	}
	for subject := 0; subject < 10; subject++ {
		key := strconv.Itoa(subject)
		if c.SubjectAttemptCounts[key] != 3600 || c.SubjectCompletedCounts[key] != 3600 {
			return false
		}
	}
	for _, counts := range []map[string]uint64{c.ApplicationCounts, c.EnvironmentCounts, c.NamespaceCounts, c.KeyCounts} {
		for _, count := range counts {
			if count == 0 {
				return false
			}
		}
	}
	return true
}

func validOrdinalCoverage(coverage OrdinalCoverage, count, maximum uint64) bool {
	return coverage.OfferedCount == count && coverage.CompletedCount == count &&
		coverage.UniqueAttemptedCount == count && coverage.UniqueCompletedCount == count &&
		coverage.MinimumOrdinal == 0 && coverage.MaximumOrdinal == maximum && coverage.Contiguous && coverage.CompletedContiguous
}

func cloneCounts(input map[string]uint64) map[string]uint64 {
	output := make(map[string]uint64, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

func hashCoordinateSet(coordinates map[string]struct{}) string {
	ordered := make([]string, 0, len(coordinates))
	for coordinate := range coordinates {
		ordered = append(ordered, coordinate)
	}
	sort.Strings(ordered)
	hash := sha256.New()
	writePermutationString(hash, coordinateSetHashAlgorithm)
	writePermutationString(hash, NormativeProfileSHA256)
	writePermutationString(hash, NormativeOperationDigest)
	for _, coordinate := range ordered {
		writePermutationString(hash, coordinate)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

type ordinalCoverageAccumulator struct {
	attemptedTotal uint64
	completedTotal uint64
	attempted      ordinalBitSet
	completed      ordinalBitSet
}

func (a *ordinalCoverageAccumulator) record(ordinal uint64, completed bool) {
	a.attemptedTotal++
	a.attempted.add(ordinal)
	if completed {
		a.completedTotal++
		a.completed.add(ordinal)
	}
}

func (a *ordinalCoverageAccumulator) snapshot() OrdinalCoverage {
	return OrdinalCoverage{
		OfferedCount: a.attemptedTotal, CompletedCount: a.completedTotal,
		UniqueAttemptedCount: a.attempted.count, UniqueCompletedCount: a.completed.count,
		MinimumOrdinal: a.attempted.minimum, MaximumOrdinal: a.attempted.maximum,
		Contiguous: a.attempted.contiguous(), CompletedContiguous: a.completed.contiguous(),
	}
}

type ordinalBitSet struct {
	words       []uint64
	count       uint64
	minimum     uint64
	maximum     uint64
	initialized bool
}

func (s *ordinalBitSet) add(ordinal uint64) {
	index := ordinal / 64
	for uint64(len(s.words)) <= index {
		s.words = append(s.words, 0)
	}
	mask := uint64(1) << (ordinal % 64)
	if s.words[index]&mask != 0 {
		return
	}
	s.words[index] |= mask
	s.count++
	if !s.initialized || ordinal < s.minimum {
		s.minimum = ordinal
	}
	if !s.initialized || ordinal > s.maximum {
		s.maximum = ordinal
	}
	s.initialized = true
}

func (s *ordinalBitSet) contiguous() bool {
	return s.count != 0 && s.maximum-s.minimum+1 == s.count
}
