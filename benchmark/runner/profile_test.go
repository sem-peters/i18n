package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNormativeFirst1000DigestAndPerSubjectMix(t *testing.T) {
	serialized := normativeFirst1000Serialisation()
	digestBytes := sha256.Sum256(serialized)
	digest := hex.EncodeToString(digestBytes[:])
	if digest != ReferenceFirst1000SHA256 || len(serialized) != ReferenceFirst1000ByteCount ||
		strings.Count(string(serialized), "\n") != ReferenceFirst1000Lines {
		t.Fatalf("first-1000 identity = digest %s lines %d bytes %d", digest, strings.Count(string(serialized), "\n"), len(serialized))
	}
	lines := strings.Split(string(serialized), "\n")
	if lines[0] != "0,0,canonicalNamespaceRead" || lines[1] != "1,1,canonicalNamespaceRead" || lines[999] != "999,9,singleValueWrite" {
		t.Fatalf("unexpected normative endpoints: %q %q %q", lines[0], lines[1], lines[999])
	}

	var overall testMix
	perSubject := make([]testMix, ReferenceSubjectCount)
	for global := uint64(0); global < ReferenceSuperblockRequests; global++ {
		scheduled := normativeOperationAt(global)
		sequence := scheduled.sequence
		if sequence.SubjectOrdinal != global%10 || sequence.SubjectRequestOrdinal != (global%1000)/10 ||
			sequence.SuperblockOrdinal != 0 || sequence.OrdinalInSuperblock != global {
			t.Fatalf("global %d sequence = %+v", global, sequence)
		}
		if scheduled.operation != operationForSubjectRequest(sequence.SubjectRequestOrdinal) {
			t.Fatalf("global %d operation %q does not use subjectRequestOrdinal %d", global, scheduled.operation, sequence.SubjectRequestOrdinal)
		}
		subject := sequence.SubjectOrdinal
		switch scheduled.operation {
		case OperationNamespaceRead:
			overall.namespace++
			perSubject[subject].namespace++
			if sequence.OperationOrdinal != sequence.SubjectRequestOrdinal*10+subject {
				t.Fatalf("global %d read ordinal = %d", global, sequence.OperationOrdinal)
			}
		case OperationMetadataRead:
			overall.metadata++
			perSubject[subject].metadata++
			if sequence.OperationOrdinal != (sequence.SubjectRequestOrdinal-95)*10+subject {
				t.Fatalf("global %d metadata ordinal = %d", global, sequence.OperationOrdinal)
			}
		case OperationSingleValueWrite:
			overall.writes++
			perSubject[subject].writes++
			if global != 990+subject || sequence.OperationOrdinal != subject || sequence.SubjectRequestOrdinal != 99 {
				t.Fatalf("global %d write evidence = %+v", global, sequence)
			}
		}
	}
	if overall != (testMix{namespace: 950, metadata: 40, writes: 10}) {
		t.Fatalf("overall superblock mix = %+v", overall)
	}
	for subject, mix := range perSubject {
		if mix != (testMix{namespace: 95, metadata: 4, writes: 1}) {
			t.Errorf("subject %d mix = %+v", subject, mix)
		}
	}
	// Global 99 would be a write under the withdrawn global%100 rule. The
	// final rule makes it a namespace read because subjectRequestOrdinal is 9.
	if scheduled := normativeOperationAt(99); scheduled.operation != OperationNamespaceRead {
		t.Fatalf("withdrawn global%%100 rule influenced global 99: %+v", scheduled)
	}
}

func TestNormativeFullRunOrdinalsAndSubjectTotals(t *testing.T) {
	seenNamespace := make([]uint64, (ReferenceNamespaceReadTotal+63)/64)
	seenMetadata := make([]uint64, (ReferenceMetadataReadTotal+63)/64)
	seenWrites := make([]uint64, (ReferenceWriteTotal+63)/64)
	perSubjectWriteOrdinals := make(map[[2]uint64]struct{}, ReferenceWriteTotal)
	var overall, unique, repeats, maximum testMix
	perSubject := make([]testMix, ReferenceSubjectCount)

	for global := uint64(0); global < ReferenceSuperblockCount*ReferenceSuperblockRequests; global++ {
		scheduled := normativeOperationAt(global)
		sequence := scheduled.sequence
		subject := sequence.SubjectOrdinal
		if sequence.GlobalSequence != global || subject != global%10 || sequence.SubjectRequestOrdinal != (global%1000)/10 {
			t.Fatalf("global %d sequence = %+v", global, sequence)
		}
		switch scheduled.operation {
		case OperationNamespaceRead:
			overall.namespace++
			perSubject[subject].namespace++
			if markTestOrdinal(seenNamespace, sequence.OperationOrdinal) {
				unique.namespace++
			} else {
				repeats.namespace++
			}
			if sequence.OperationOrdinal > maximum.namespace {
				maximum.namespace = sequence.OperationOrdinal
			}
			want := sequence.SuperblockOrdinal*950 + sequence.SubjectRequestOrdinal*10 + subject
			if sequence.OperationOrdinal != want {
				t.Fatalf("global %d namespace ordinal = %d, want %d", global, sequence.OperationOrdinal, want)
			}
		case OperationMetadataRead:
			overall.metadata++
			perSubject[subject].metadata++
			if markTestOrdinal(seenMetadata, sequence.OperationOrdinal) {
				unique.metadata++
			} else {
				repeats.metadata++
			}
			if sequence.OperationOrdinal > maximum.metadata {
				maximum.metadata = sequence.OperationOrdinal
			}
			want := sequence.SuperblockOrdinal*40 + (sequence.SubjectRequestOrdinal-95)*10 + subject
			if sequence.OperationOrdinal != want {
				t.Fatalf("global %d metadata ordinal = %d, want %d", global, sequence.OperationOrdinal, want)
			}
		case OperationSingleValueWrite:
			overall.writes++
			perSubject[subject].writes++
			if markTestOrdinal(seenWrites, sequence.OperationOrdinal) {
				unique.writes++
			} else {
				repeats.writes++
			}
			if sequence.OperationOrdinal > maximum.writes {
				maximum.writes = sequence.OperationOrdinal
			}
			if sequence.SubjectRequestOrdinal != 99 || global != sequence.SuperblockOrdinal*1000+990+subject ||
				sequence.OperationOrdinal != sequence.SuperblockOrdinal*10+subject || sequence.OperationOrdinal%10 != subject {
				t.Fatalf("global %d write rule = %+v", global, sequence)
			}
			key := [2]uint64{subject, sequence.OperationOrdinal / 10}
			if _, exists := perSubjectWriteOrdinals[key]; exists {
				t.Fatalf("duplicate per-subject write ordinal %v", key)
			}
			perSubjectWriteOrdinals[key] = struct{}{}
		}
	}

	wantOverall := testMix{namespace: ReferenceNamespaceReadTotal, metadata: ReferenceMetadataReadTotal, writes: ReferenceWriteTotal}
	if overall != wantOverall || unique != wantOverall || repeats != (testMix{}) {
		t.Fatalf("full-run overall/unique/repeats = %+v/%+v/%+v, want %+v", overall, unique, repeats, wantOverall)
	}
	if maximum != (testMix{namespace: 3419999, metadata: 143999, writes: 35999}) {
		t.Fatalf("maximum ordinals = %+v", maximum)
	}
	for subject, mix := range perSubject {
		want := testMix{namespace: 342000, metadata: 14400, writes: 3600}
		if mix != want {
			t.Errorf("subject %d totals = %+v, want %+v", subject, mix, want)
		}
	}
	if len(perSubjectWriteOrdinals) != ReferenceWriteTotal {
		t.Fatalf("per-subject write ordinals = %d, want %d", len(perSubjectWriteOrdinals), ReferenceWriteTotal)
	}
	last := normativeOperationAt(ReferenceSuperblockCount*ReferenceSuperblockRequests - 1)
	if last.operation != OperationSingleValueWrite || last.sequence.OperationOrdinal != 35999 {
		t.Fatalf("last allocation = %+v", last)
	}
}

func TestNormativeSuperblockRunnerCoverage(t *testing.T) {
	var raw, rawWS bytes.Buffer
	cfg := SmokeSustainedConfig()
	cfg.Backend = "sqlite"
	cfg.ScheduleShape = ReferenceScheduleShape
	cfg.RequestsPerInterval = ReferenceSuperblockRequests
	cfg.NamespaceReads = 950
	cfg.MetadataReads = 40
	cfg.SingleValueWrites = 10
	cfg.Duration = time.Millisecond
	cfg.Interval = time.Millisecond
	cfg.WebSocketClients = 0
	cfg.Concurrency = ReferenceSuperblockRequests
	cfg.RequestTimeout = time.Second
	cfg.MaxDispatchLag = time.Second
	cfg.Wait = func(context.Context, time.Duration) error { return nil }
	cfg.RawSamples = &raw
	cfg.RawWebSocketEvents = &rawWS
	factory := &ordinalRecordingFactory{specs: make(map[uint64]OperationSequence), operations: make(map[uint64]Operation)}
	target := &ordinalRecordingTarget{subjects: make(map[uint64]string), writeOrdinals: make(map[uint64]uint64)}
	summary, err := RunSustained(context.Background(), cfg, target, factory, nil)
	if err != nil {
		t.Fatalf("RunSustained: %v", err)
	}
	if summary.Config.ScheduleShape != ReferenceScheduleShape || summary.TotalScheduled != 1000 || summary.TotalOffered != 1000 || summary.TotalDispatched != 1000 ||
		summary.TotalStarted != 1000 || summary.TotalCompleted != 1000 || summary.TotalGood != 1000 || summary.TotalFailed != 0 ||
		!summary.OfferedLoadMaintained {
		t.Fatalf("normative mechanics accounting = %+v", summary)
	}
	if len(summary.SubjectCoverage) != ReferenceSubjectCount {
		t.Fatalf("subject coverage count = %d", len(summary.SubjectCoverage))
	}
	for subject, coverage := range summary.SubjectCoverage {
		if coverage.SubjectOrdinal != uint64(subject) || coverage.Subject != strconv.Itoa(subject) ||
			coverage.OfferedNamespaceReads != 95 || coverage.AttemptedNamespaceReads != 95 ||
			coverage.CompletedNamespaceReads != 95 || coverage.GoodNamespaceReads != 95 ||
			coverage.OfferedMetadataReads != 4 || coverage.AttemptedMetadataReads != 4 ||
			coverage.CompletedMetadataReads != 4 || coverage.GoodMetadataReads != 4 ||
			coverage.OfferedWrites != 1 || coverage.AttemptedWrites != 1 || coverage.CompletedWrites != 1 || coverage.GoodWrites != 1 {
			t.Errorf("subject %d coverage = %+v", subject, coverage)
		}
	}
	coverage := summary.Coverage
	if coverage.OfferedWriteCount != 10 || coverage.AttemptedWriteCount != 10 || coverage.CompletedWriteCount != 10 || coverage.GoodWriteCount != 10 ||
		coverage.UniqueAttemptedCoordinateCount != 10 || coverage.UniqueCompletedCoordinateCount != 10 ||
		coverage.RepeatAttemptCount != 0 || coverage.RepeatCompletedCount != 0 ||
		coverage.CoordinateHash == "" || coverage.CoordinateHash != coverage.CompletedCoordinateHash {
		t.Fatalf("write coverage = %+v", coverage)
	}
	writeOrdinals := coverage.WriteOrdinalCoverage
	if writeOrdinals.UniqueOfferedCount != 10 || writeOrdinals.UniqueAttemptedCount != 10 || writeOrdinals.UniqueCompletedCount != 10 ||
		writeOrdinals.RepeatOfferedCount != 0 || writeOrdinals.RepeatAttemptCount != 0 || writeOrdinals.RepeatCompletedCount != 0 ||
		writeOrdinals.OfferedSHA256 == "" || writeOrdinals.OfferedSHA256 != writeOrdinals.CompletedSHA256 {
		t.Fatalf("write ordinal coverage = %+v", writeOrdinals)
	}
	assertOrdinalRange(t, "namespace", coverage.CanonicalNamespaceReadOrdinalCoverage, 950, 949)
	assertOrdinalRange(t, "metadata", coverage.MetadataReadOrdinalCoverage, 40, 39)
	assertOrdinalRange(t, "write", writeOrdinals.OrdinalCoverage, 10, 9)
	if len(coverage.LocaleAttemptCounts) != 10 || len(coverage.SubjectAttemptCounts) != 10 {
		t.Fatalf("locale/subject attempted coverage = %v/%v", coverage.LocaleAttemptCounts, coverage.SubjectAttemptCounts)
	}
	for subject := 0; subject < ReferenceSubjectCount; subject++ {
		if coverage.SubjectAttemptCounts[strconv.Itoa(subject)] != 1 || coverage.SubjectCompletedCounts[strconv.Itoa(subject)] != 1 {
			t.Errorf("subject %d write counts = %d/%d", subject, coverage.SubjectAttemptCounts[strconv.Itoa(subject)], coverage.SubjectCompletedCounts[strconv.Itoa(subject)])
		}
	}

	lines := strings.Split(strings.TrimSpace(raw.String()), "\n")
	if len(lines) != ReferenceSuperblockRequests {
		t.Fatalf("raw lines = %d, want 1000", len(lines))
	}
	samples := make(map[uint64]RawSample, ReferenceSuperblockRequests)
	for _, line := range lines {
		var sample RawSample
		if err := json.Unmarshal([]byte(line), &sample); err != nil {
			t.Fatalf("decode raw sample: %v", err)
		}
		if _, duplicate := samples[sample.Sequence]; duplicate {
			t.Fatalf("duplicate raw global sequence %d", sample.Sequence)
		}
		samples[sample.Sequence] = sample
	}
	for global := uint64(0); global < ReferenceSuperblockRequests; global++ {
		sample, present := samples[global]
		if !present {
			t.Fatalf("raw global sequence %d is missing", global)
		}
		expected := normativeOperationAt(global)
		if sample.Operation != expected.operation || sample.OperationOrdinal != expected.sequence.OperationOrdinal ||
			sample.SubjectOrdinal != expected.sequence.SubjectOrdinal || sample.SubjectRequestOrdinal != expected.sequence.SubjectRequestOrdinal ||
			sample.SuperblockOrdinal != expected.sequence.SuperblockOrdinal || sample.OrdinalInSuperblock != expected.sequence.OrdinalInSuperblock ||
			sample.Subject != strconv.FormatUint(global%10, 10) {
			t.Fatalf("raw global %d = %+v, expected %+v", global, sample, expected.sequence)
		}
		if factory.specs[global] != expected.sequence || factory.operations[global] != expected.operation {
			t.Fatalf("factory global %d = %+v/%q, expected %+v/%q", global, factory.specs[global], factory.operations[global], expected.sequence, expected.operation)
		}
	}
	if err := VerifyRawCoverageNDJSON(bytes.NewReader(raw.Bytes()), summary.RawSamples, summary.Coverage, summary.SubjectCoverage); err != nil {
		t.Fatalf("independent raw coverage reconciliation: %v", err)
	}
}

func TestReferenceProfileRejectsStaleIdentity(t *testing.T) {
	newConfig := func() SustainedConfig {
		cfg := ReferenceSustainedConfig()
		cfg.Backend = "sqlite"
		cfg.RawSamples = io.Discard
		cfg.RawWebSocketEvents = io.Discard
		return cfg
	}
	if err := newConfig().Validate(); err != nil {
		t.Fatalf("final profile rejected: %v", err)
	}
	for _, test := range []struct {
		name   string
		mutate func(*SustainedConfig)
	}{
		{name: "version", mutate: func(cfg *SustainedConfig) { cfg.ProfileVersion = "stale" }},
		{name: "profile hash", mutate: func(cfg *SustainedConfig) { cfg.ProfileSHA256 = "stale" }},
		{name: "first-1000 hash", mutate: func(cfg *SustainedConfig) { cfg.First1000SHA256 = "stale" }},
		{name: "schedule shape", mutate: func(cfg *SustainedConfig) { cfg.ScheduleShape = SmokeScheduleShape }},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := newConfig()
			test.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatal("stale profile was accepted")
			}
		})
	}

	identity := normativeTestIdentity()
	if err := ValidateReferenceIdentity(identity, nil); err != nil {
		t.Fatalf("final identity rejected: %v", err)
	}
	identity.Dataset.ProfileSHA256 = "stale"
	if err := ValidateReferenceIdentity(identity, nil); err == nil {
		t.Fatal("stale dataset profile hash was accepted")
	}
}

type testMix struct {
	namespace uint64
	metadata  uint64
	writes    uint64
}

func markTestOrdinal(set []uint64, ordinal uint64) bool {
	word := ordinal / 64
	mask := uint64(1) << (ordinal % 64)
	if set[word]&mask != 0 {
		return false
	}
	set[word] |= mask
	return true
}

func assertOrdinalRange(t *testing.T, name string, coverage OrdinalCoverage, count, maximum uint64) {
	t.Helper()
	if coverage.OfferedCount != count || coverage.AttemptedCount != count || coverage.CompletedCount != count || coverage.GoodCount != count ||
		coverage.MinOfferedOrdinal == nil || *coverage.MinOfferedOrdinal != 0 || coverage.MaxOfferedOrdinal == nil || *coverage.MaxOfferedOrdinal != maximum ||
		coverage.MinAttemptedOrdinal == nil || *coverage.MinAttemptedOrdinal != 0 || coverage.MaxAttemptedOrdinal == nil || *coverage.MaxAttemptedOrdinal != maximum ||
		coverage.MinCompletedOrdinal == nil || *coverage.MinCompletedOrdinal != 0 || coverage.MaxCompletedOrdinal == nil || *coverage.MaxCompletedOrdinal != maximum {
		t.Errorf("%s ordinal coverage = %+v", name, coverage)
	}
}

func normativeTestIdentity() Identity {
	return Identity{
		Backend: "sqlite", ServerVersion: "fault-injection", Node: "not-a-real-node", Synthetic: false,
		Dataset: DatasetIdentity{
			Schema: "normative-test", ProfileSchemaVersion: 1, ProfileVersion: ReferenceProfileVersion,
			ProfileSHA256: ReferenceProfileSHA256, Seed: "normative-test", ContentSHA256: "normative-test", Shape: ModeReference,
			TotalValues: 20000000, ApplicationEnvironments: 100, LogicalKeys: 250000,
			NamespaceValueCount: 4000, EnvironmentValueCount: 200000,
		},
	}
}
