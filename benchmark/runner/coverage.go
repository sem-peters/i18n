package runner

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// OrdinalCoverage reports offered, target-attempted, target-completed, and good
// operation counts and ranges. Offered includes saturation/construction
// failures; attempted starts immediately before Target.Do; completed follows
// Target.Do regardless of its outcome. Good is a subset of completed.
type OrdinalCoverage struct {
	OfferedCount   uint64 `json:"offeredCount"`
	AttemptedCount uint64 `json:"attemptedCount"`
	CompletedCount uint64 `json:"completedCount"`
	GoodCount      uint64 `json:"goodCount"`

	MinOfferedOrdinal   *uint64 `json:"minOfferedOrdinal,omitempty"`
	MaxOfferedOrdinal   *uint64 `json:"maxOfferedOrdinal,omitempty"`
	MinAttemptedOrdinal *uint64 `json:"minAttemptedOrdinal,omitempty"`
	MaxAttemptedOrdinal *uint64 `json:"maxAttemptedOrdinal,omitempty"`
	MinCompletedOrdinal *uint64 `json:"minCompletedOrdinal,omitempty"`
	MaxCompletedOrdinal *uint64 `json:"maxCompletedOrdinal,omitempty"`
	MinGoodOrdinal      *uint64 `json:"minGoodOrdinal,omitempty"`
	MaxGoodOrdinal      *uint64 `json:"maxGoodOrdinal,omitempty"`
}

// WriteOrdinalCoverage adds independent uniqueness and repeat evidence for the
// bounded write-ordinal sequence.
type WriteOrdinalCoverage struct {
	OrdinalCoverage
	UniqueOfferedCount   uint64 `json:"uniqueOfferedCount"`
	UniqueAttemptedCount uint64 `json:"uniqueAttemptedCount"`
	UniqueCompletedCount uint64 `json:"uniqueCompletedCount"`
	RepeatOfferedCount   uint64 `json:"repeatOfferedCount"`
	RepeatAttemptCount   uint64 `json:"repeatAttemptCount"`
	RepeatCompletedCount uint64 `json:"repeatCompletedCount"`
	OfferedSHA256        string `json:"offeredSha256,omitempty"`
	AttemptedSHA256      string `json:"attemptedSha256,omitempty"`
	CompletedSHA256      string `json:"completedSha256,omitempty"`
}

// SubjectOperationCoverage publishes the actual mix for one API-key subject.
type SubjectOperationCoverage struct {
	SubjectOrdinal uint64 `json:"subject_ordinal"`
	Subject        string `json:"subject"`

	OfferedNamespaceReads   uint64 `json:"offered_namespace_reads"`
	AttemptedNamespaceReads uint64 `json:"attempted_namespace_reads"`
	CompletedNamespaceReads uint64 `json:"completed_namespace_reads"`
	GoodNamespaceReads      uint64 `json:"good_namespace_reads"`

	OfferedMetadataReads   uint64 `json:"offered_metadata_reads"`
	AttemptedMetadataReads uint64 `json:"attempted_metadata_reads"`
	CompletedMetadataReads uint64 `json:"completed_metadata_reads"`
	GoodMetadataReads      uint64 `json:"good_metadata_reads"`

	OfferedWrites   uint64 `json:"offered_writes"`
	AttemptedWrites uint64 `json:"attempted_writes"`
	CompletedWrites uint64 `json:"completed_writes"`
	GoodWrites      uint64 `json:"good_writes"`
}

// CoverageEvidence keeps deterministic offered arithmetic separate from actual
// attempted and completed execution coverage. Field names required by the
// final profile retain their published camelCase spelling.
type CoverageEvidence struct {
	OfferedWriteCount   uint64 `json:"offeredWriteCount"`
	AttemptedWriteCount uint64 `json:"attemptedWriteCount"`
	CompletedWriteCount uint64 `json:"completedWriteCount"`
	GoodWriteCount      uint64 `json:"goodWriteCount"`

	UniqueAttemptedCoordinateCount uint64 `json:"uniqueAttemptedCoordinateCount"`
	UniqueCompletedCoordinateCount uint64 `json:"uniqueCompletedCoordinateCount"`
	RepeatAttemptCount             uint64 `json:"repeatAttemptCount"`
	RepeatCompletedCount           uint64 `json:"repeatCompletedCount"`

	LocaleAttemptCounts    map[string]uint64 `json:"localeAttemptCounts"`
	LocaleCompletedCounts  map[string]uint64 `json:"localeCompletedCounts"`
	SubjectAttemptCounts   map[string]uint64 `json:"subjectAttemptCounts"`
	SubjectCompletedCounts map[string]uint64 `json:"subjectCompletedCounts"`

	CanonicalNamespaceReadOrdinalCoverage OrdinalCoverage      `json:"canonicalNamespaceReadOrdinalCoverage"`
	MetadataReadOrdinalCoverage           OrdinalCoverage      `json:"metadataReadOrdinalCoverage"`
	WriteOrdinalCoverage                  WriteOrdinalCoverage `json:"writeOrdinalCoverage"`

	ApplicationCounts          map[string]uint64 `json:"applicationCounts"`
	ApplicationCompletedCounts map[string]uint64 `json:"applicationCompletedCounts"`
	EnvironmentCounts          map[string]uint64 `json:"environmentCounts"`
	EnvironmentCompletedCounts map[string]uint64 `json:"environmentCompletedCounts"`
	NamespaceCounts            map[string]uint64 `json:"namespaceCounts"`
	NamespaceCompletedCounts   map[string]uint64 `json:"namespaceCompletedCounts"`
	KeyCounts                  map[string]uint64 `json:"keyCounts"`
	KeyCompletedCounts         map[string]uint64 `json:"keyCompletedCounts"`

	CoordinateHash          string `json:"coordinateHash,omitempty"`
	CompletedCoordinateHash string `json:"completedCoordinateHash,omitempty"`
}

type coverageStage uint8

const (
	coverageOffered coverageStage = iota
	coverageAttempted
	coverageCompleted
	coverageGood
	coverageStageCount
)

type ordinalTracker struct {
	counts  [coverageStageCount]uint64
	minimum [coverageStageCount]uint64
	maximum [coverageStageCount]uint64
	present [coverageStageCount]bool
}

func (t *ordinalTracker) mark(stage coverageStage, ordinal uint64) {
	t.counts[stage]++
	if !t.present[stage] || ordinal < t.minimum[stage] {
		t.minimum[stage] = ordinal
	}
	if !t.present[stage] || ordinal > t.maximum[stage] {
		t.maximum[stage] = ordinal
	}
	t.present[stage] = true
}

type subjectTracker struct {
	subject    string
	operations map[Operation]*ordinalTracker
}

type coordinateTracker struct {
	attempted map[string]struct{}
	completed map[string]struct{}

	repeatAttempted uint64
	repeatCompleted uint64

	localeAttempted  map[string]uint64
	localeCompleted  map[string]uint64
	subjectAttempted map[string]uint64
	subjectCompleted map[string]uint64
	appAttempted     map[string]uint64
	appCompleted     map[string]uint64
	envAttempted     map[string]uint64
	envCompleted     map[string]uint64
	nsAttempted      map[string]uint64
	nsCompleted      map[string]uint64
	keyAttempted     map[string]uint64
	keyCompleted     map[string]uint64
}

type coverageTracker struct {
	mu         sync.Mutex
	operations map[Operation]*ordinalTracker
	subjects   map[uint64]*subjectTracker

	writeOfferedOrdinals   map[uint64]struct{}
	writeAttemptedOrdinals map[uint64]struct{}
	writeCompletedOrdinals map[uint64]struct{}
	writeRepeatOffered     uint64
	writeRepeatAttempted   uint64
	writeRepeatCompleted   uint64

	coordinates coordinateTracker
}

func newCoverageTracker() *coverageTracker {
	operations := make(map[Operation]*ordinalTracker)
	for _, operation := range []Operation{OperationNamespaceRead, OperationMetadataRead, OperationSingleValueWrite} {
		operations[operation] = &ordinalTracker{}
	}
	return &coverageTracker{
		operations:             operations,
		subjects:               make(map[uint64]*subjectTracker),
		writeOfferedOrdinals:   make(map[uint64]struct{}),
		writeAttemptedOrdinals: make(map[uint64]struct{}),
		writeCompletedOrdinals: make(map[uint64]struct{}),
		coordinates: coordinateTracker{
			attempted: make(map[string]struct{}), completed: make(map[string]struct{}),
			localeAttempted: make(map[string]uint64), localeCompleted: make(map[string]uint64),
			subjectAttempted: make(map[string]uint64), subjectCompleted: make(map[string]uint64),
			appAttempted: make(map[string]uint64), appCompleted: make(map[string]uint64),
			envAttempted: make(map[string]uint64), envCompleted: make(map[string]uint64),
			nsAttempted: make(map[string]uint64), nsCompleted: make(map[string]uint64),
			keyAttempted: make(map[string]uint64), keyCompleted: make(map[string]uint64),
		},
	}
}

func newSubjectTracker() *subjectTracker {
	operations := make(map[Operation]*ordinalTracker)
	for _, operation := range []Operation{OperationNamespaceRead, OperationMetadataRead, OperationSingleValueWrite} {
		operations[operation] = &ordinalTracker{}
	}
	return &subjectTracker{operations: operations}
}

func (c *coverageTracker) subject(ordinal uint64, subject string) *subjectTracker {
	tracker := c.subjects[ordinal]
	if tracker == nil {
		tracker = newSubjectTracker()
		c.subjects[ordinal] = tracker
	}
	if subject != "" {
		tracker.subject = subject
	} else if tracker.subject == "" {
		tracker.subject = strconv.FormatUint(ordinal, 10)
	}
	return tracker
}

func markOrdinalSet(set map[uint64]struct{}, ordinal uint64, repeats *uint64) {
	if _, exists := set[ordinal]; exists {
		*repeats++
		return
	}
	set[ordinal] = struct{}{}
}

func (c *coverageTracker) offer(operation Operation, globalOrdinal, operationOrdinal uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	tracker := c.operations[operation]
	if tracker == nil {
		return fmt.Errorf("coverage: unknown operation %q", operation)
	}
	tracker.mark(coverageOffered, operationOrdinal)
	subjectOrdinal := globalOrdinal % ReferenceSubjectCount
	c.subject(subjectOrdinal, "").operations[operation].mark(coverageOffered, operationOrdinal)
	if operation == OperationSingleValueWrite {
		markOrdinalSet(c.writeOfferedOrdinals, operationOrdinal, &c.writeRepeatOffered)
	}
	return nil
}

func (c *coverageTracker) attempt(request Request, operation Operation, globalOrdinal, operationOrdinal uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	tracker := c.operations[operation]
	if tracker == nil {
		return fmt.Errorf("coverage: unknown operation %q", operation)
	}
	tracker.mark(coverageAttempted, operationOrdinal)
	subjectOrdinal := globalOrdinal % ReferenceSubjectCount
	subject := c.subject(subjectOrdinal, request.Subject)
	subject.operations[operation].mark(coverageAttempted, operationOrdinal)
	if operation == OperationSingleValueWrite {
		markOrdinalSet(c.writeAttemptedOrdinals, operationOrdinal, &c.writeRepeatAttempted)
		c.coordinates.attempt(request, subject.subject)
	}
	return nil
}

func (c *coverageTracker) complete(request Request, operation Operation, globalOrdinal, operationOrdinal uint64, good bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	tracker := c.operations[operation]
	if tracker == nil {
		return fmt.Errorf("coverage: unknown operation %q", operation)
	}
	tracker.mark(coverageCompleted, operationOrdinal)
	subjectOrdinal := globalOrdinal % ReferenceSubjectCount
	subject := c.subject(subjectOrdinal, request.Subject)
	subject.operations[operation].mark(coverageCompleted, operationOrdinal)
	if good {
		tracker.mark(coverageGood, operationOrdinal)
		subject.operations[operation].mark(coverageGood, operationOrdinal)
	}
	if operation == OperationSingleValueWrite {
		markOrdinalSet(c.writeCompletedOrdinals, operationOrdinal, &c.writeRepeatCompleted)
		c.coordinates.complete(request, subject.subject)
	}
	return nil
}

func coordinateKey(request Request) string {
	return strings.Join([]string{request.Application, request.Environment, request.Namespace, request.Key, request.Locale}, "\x00")
}

func (c *coordinateTracker) attempt(request Request, subject string) {
	key := coordinateKey(request)
	if _, exists := c.attempted[key]; exists {
		c.repeatAttempted++
	} else {
		c.attempted[key] = struct{}{}
	}
	c.localeAttempted[request.Locale]++
	c.subjectAttempted[subject]++
	c.appAttempted[request.Application]++
	c.envAttempted[request.Environment]++
	c.nsAttempted[request.Namespace]++
	c.keyAttempted[request.Key]++
}

func (c *coordinateTracker) complete(request Request, subject string) {
	key := coordinateKey(request)
	if _, exists := c.completed[key]; exists {
		c.repeatCompleted++
	} else {
		c.completed[key] = struct{}{}
	}
	c.localeCompleted[request.Locale]++
	c.subjectCompleted[subject]++
	c.appCompleted[request.Application]++
	c.envCompleted[request.Environment]++
	c.nsCompleted[request.Namespace]++
	c.keyCompleted[request.Key]++
}

func ordinalPointer(value uint64, present bool) *uint64 {
	if !present {
		return nil
	}
	copy := value
	return &copy
}

func summarizeOrdinal(tracker *ordinalTracker) OrdinalCoverage {
	if tracker == nil {
		return OrdinalCoverage{}
	}
	return OrdinalCoverage{
		OfferedCount: tracker.counts[coverageOffered], AttemptedCount: tracker.counts[coverageAttempted],
		CompletedCount: tracker.counts[coverageCompleted], GoodCount: tracker.counts[coverageGood],
		MinOfferedOrdinal:   ordinalPointer(tracker.minimum[coverageOffered], tracker.present[coverageOffered]),
		MaxOfferedOrdinal:   ordinalPointer(tracker.maximum[coverageOffered], tracker.present[coverageOffered]),
		MinAttemptedOrdinal: ordinalPointer(tracker.minimum[coverageAttempted], tracker.present[coverageAttempted]),
		MaxAttemptedOrdinal: ordinalPointer(tracker.maximum[coverageAttempted], tracker.present[coverageAttempted]),
		MinCompletedOrdinal: ordinalPointer(tracker.minimum[coverageCompleted], tracker.present[coverageCompleted]),
		MaxCompletedOrdinal: ordinalPointer(tracker.maximum[coverageCompleted], tracker.present[coverageCompleted]),
		MinGoodOrdinal:      ordinalPointer(tracker.minimum[coverageGood], tracker.present[coverageGood]),
		MaxGoodOrdinal:      ordinalPointer(tracker.maximum[coverageGood], tracker.present[coverageGood]),
	}
}

func cloneCounts(input map[string]uint64) map[string]uint64 {
	output := make(map[string]uint64, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

func coordinateDigest(coordinates map[string]struct{}) string {
	if len(coordinates) == 0 {
		return ""
	}
	keys := make([]string, 0, len(coordinates))
	for key := range coordinates {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	hash := sha256.New()
	var size [8]byte
	for _, key := range keys {
		binary.BigEndian.PutUint64(size[:], uint64(len(key)))
		_, _ = hash.Write(size[:])
		_, _ = hash.Write([]byte(key))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func ordinalDigest(ordinals map[uint64]struct{}) string {
	if len(ordinals) == 0 {
		return ""
	}
	values := make([]uint64, 0, len(ordinals))
	for ordinal := range ordinals {
		values = append(values, ordinal)
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	hash := sha256.New()
	var encoded [8]byte
	for _, ordinal := range values {
		binary.BigEndian.PutUint64(encoded[:], ordinal)
		_, _ = hash.Write(encoded[:])
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (c *coverageTracker) summary() (CoverageEvidence, []SubjectOperationCoverage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	write := c.operations[OperationSingleValueWrite]
	coverage := CoverageEvidence{
		OfferedWriteCount: write.counts[coverageOffered], AttemptedWriteCount: write.counts[coverageAttempted],
		CompletedWriteCount: write.counts[coverageCompleted], GoodWriteCount: write.counts[coverageGood],
		UniqueAttemptedCoordinateCount: uint64(len(c.coordinates.attempted)),
		UniqueCompletedCoordinateCount: uint64(len(c.coordinates.completed)),
		RepeatAttemptCount:             c.coordinates.repeatAttempted, RepeatCompletedCount: c.coordinates.repeatCompleted,
		LocaleAttemptCounts: cloneCounts(c.coordinates.localeAttempted), LocaleCompletedCounts: cloneCounts(c.coordinates.localeCompleted),
		SubjectAttemptCounts: cloneCounts(c.coordinates.subjectAttempted), SubjectCompletedCounts: cloneCounts(c.coordinates.subjectCompleted),
		CanonicalNamespaceReadOrdinalCoverage: summarizeOrdinal(c.operations[OperationNamespaceRead]),
		MetadataReadOrdinalCoverage:           summarizeOrdinal(c.operations[OperationMetadataRead]),
		WriteOrdinalCoverage: WriteOrdinalCoverage{
			OrdinalCoverage:    summarizeOrdinal(write),
			UniqueOfferedCount: uint64(len(c.writeOfferedOrdinals)), UniqueAttemptedCount: uint64(len(c.writeAttemptedOrdinals)),
			UniqueCompletedCount: uint64(len(c.writeCompletedOrdinals)),
			RepeatOfferedCount:   c.writeRepeatOffered, RepeatAttemptCount: c.writeRepeatAttempted, RepeatCompletedCount: c.writeRepeatCompleted,
			OfferedSHA256: ordinalDigest(c.writeOfferedOrdinals), AttemptedSHA256: ordinalDigest(c.writeAttemptedOrdinals),
			CompletedSHA256: ordinalDigest(c.writeCompletedOrdinals),
		},
		ApplicationCounts: cloneCounts(c.coordinates.appAttempted), ApplicationCompletedCounts: cloneCounts(c.coordinates.appCompleted),
		EnvironmentCounts: cloneCounts(c.coordinates.envAttempted), EnvironmentCompletedCounts: cloneCounts(c.coordinates.envCompleted),
		NamespaceCounts: cloneCounts(c.coordinates.nsAttempted), NamespaceCompletedCounts: cloneCounts(c.coordinates.nsCompleted),
		KeyCounts: cloneCounts(c.coordinates.keyAttempted), KeyCompletedCounts: cloneCounts(c.coordinates.keyCompleted),
		CoordinateHash: coordinateDigest(c.coordinates.attempted), CompletedCoordinateHash: coordinateDigest(c.coordinates.completed),
	}

	ordinals := make([]uint64, 0, len(c.subjects))
	for ordinal := range c.subjects {
		ordinals = append(ordinals, ordinal)
	}
	sort.Slice(ordinals, func(i, j int) bool { return ordinals[i] < ordinals[j] })
	subjects := make([]SubjectOperationCoverage, 0, len(ordinals))
	for _, ordinal := range ordinals {
		tracker := c.subjects[ordinal]
		namespace := tracker.operations[OperationNamespaceRead]
		metadata := tracker.operations[OperationMetadataRead]
		writes := tracker.operations[OperationSingleValueWrite]
		subjects = append(subjects, SubjectOperationCoverage{
			SubjectOrdinal: ordinal, Subject: tracker.subject,
			OfferedNamespaceReads: namespace.counts[coverageOffered], AttemptedNamespaceReads: namespace.counts[coverageAttempted],
			CompletedNamespaceReads: namespace.counts[coverageCompleted], GoodNamespaceReads: namespace.counts[coverageGood],
			OfferedMetadataReads: metadata.counts[coverageOffered], AttemptedMetadataReads: metadata.counts[coverageAttempted],
			CompletedMetadataReads: metadata.counts[coverageCompleted], GoodMetadataReads: metadata.counts[coverageGood],
			OfferedWrites: writes.counts[coverageOffered], AttemptedWrites: writes.counts[coverageAttempted],
			CompletedWrites: writes.counts[coverageCompleted], GoodWrites: writes.counts[coverageGood],
		})
	}
	return coverage, subjects
}
