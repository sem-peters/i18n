package runner

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
)

var requiredRawCoverageFields = []string{
	"record_type", "mode", "sequence", "subject", "subject_ordinal",
	"operation_ordinal", "superblock_ordinal", "ordinal_in_superblock",
	"subject_request_ordinal", "operation", "targetAttempted", "targetCompleted",
	"good", "timeout",
}

// VerifyRawCoverageNDJSON independently recomputes sustained coverage from an
// exact raw sidecar and compares it with the published evidence. Every record
// is one offered operation; targetAttempted and targetCompleted select the
// later coverage stages. The check rejects missing outcome/identity fields,
// duplicate or non-contiguous global sequences, inconsistent write ordinals,
// and any count, range, map, repeat, or hash mismatch.
//
// RawEvidence is checked against the exact bytes, including each LF. Successful
// verification is structural evidence only: it does not establish provenance, a
// real backend, reference eligibility, or performance acceptance. The caller
// must still attach independent artifact and target evidence.
func VerifyRawCoverageNDJSON(input io.Reader, raw RawEvidence, expected CoverageEvidence, expectedSubjects []SubjectOperationCoverage) error {
	if input == nil {
		return errors.New("raw coverage: nil NDJSON reader")
	}
	if err := validateRawEvidence(raw); err != nil {
		return err
	}
	if err := validateCoverageEvidence(expected); err != nil {
		return err
	}

	tracker := newCoverageTracker()
	sequences := make(map[uint64]struct{})
	hash := sha256.New()
	reader := bufio.NewReader(input)
	var records uint64
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			records++
			if line[len(line)-1] != '\n' {
				return fmt.Errorf("raw coverage record %d: final LF is missing", records)
			}
			if records > raw.Records {
				return fmt.Errorf("raw coverage record count exceeds declared %d", raw.Records)
			}
			_, _ = hash.Write(line)
			payload := line[:len(line)-1]
			if len(payload) == 0 {
				return fmt.Errorf("raw coverage record %d: empty line", records)
			}
			sample, err := decodeRawCoverageSample(payload)
			if err != nil {
				return fmt.Errorf("raw coverage record %d: %w", records, err)
			}
			if _, exists := sequences[sample.Sequence]; exists {
				return fmt.Errorf("raw coverage record %d: duplicate global sequence %d", records, sample.Sequence)
			}
			if err := addRawCoverageSample(tracker, sample); err != nil {
				return fmt.Errorf("raw coverage record %d (sequence %d): %w", records, sample.Sequence, err)
			}
			sequences[sample.Sequence] = struct{}{}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return fmt.Errorf("read raw coverage NDJSON: %w", readErr)
		}
	}
	if records != raw.Records {
		return fmt.Errorf("raw coverage record count = %d, declared %d", records, raw.Records)
	}
	for sequence := uint64(0); sequence < records; sequence++ {
		if _, present := sequences[sequence]; !present {
			return fmt.Errorf("raw coverage global sequence %d is missing", sequence)
		}
	}
	actualSHA256 := hex.EncodeToString(hash.Sum(nil))
	if actualSHA256 != raw.SHA256 {
		return fmt.Errorf("raw coverage SHA-256 = %s, declared %s", actualSHA256, raw.SHA256)
	}
	actual, actualSubjects := tracker.summary()
	if err := compareCoverageEvidence(expected, actual); err != nil {
		return err
	}
	if (expectedSubjects == nil) != (actualSubjects == nil) {
		return errors.New("subject coverage nil-ness does not match raw NDJSON")
	}
	if len(expectedSubjects) != len(actualSubjects) {
		return fmt.Errorf("subject coverage count = %d, raw NDJSON recomputes %d", len(expectedSubjects), len(actualSubjects))
	}
	for i := range actualSubjects {
		if err := compareStructFields(fmt.Sprintf("subject coverage %d", i), expectedSubjects[i], actualSubjects[i]); err != nil {
			return err
		}
	}
	return nil
}

func validateRawEvidence(raw RawEvidence) error {
	if !raw.Included {
		return errors.New("raw coverage: sidecar is not complete/included")
	}
	if raw.Format != "ndjson" {
		return fmt.Errorf("raw coverage format = %q, want ndjson", raw.Format)
	}
	if raw.Records == 0 {
		return errors.New("raw coverage: zero records cannot be complete sustained evidence")
	}
	if !validEvidenceSHA256(raw.SHA256) {
		return errors.New("raw coverage: declared SHA-256 is missing or malformed")
	}
	return nil
}

func decodeRawCoverageSample(payload []byte) (RawSample, error) {
	var sample RawSample
	var object map[string]json.RawMessage
	if err := json.Unmarshal(payload, &object); err != nil {
		return RawSample{}, fmt.Errorf("decode JSON object: %w", err)
	}
	if err := json.Unmarshal(payload, &sample); err != nil {
		return RawSample{}, fmt.Errorf("decode raw sample: %w", err)
	}
	if err := requireRawFields(object, requiredRawCoverageFields...); err != nil {
		return RawSample{}, err
	}
	if sample.Operation == OperationSingleValueWrite {
		if err := requireRawFields(object, "writeOrdinal"); err != nil {
			return RawSample{}, err
		}
	}
	if sample.TargetAttempted {
		fields := []string{"application", "environment"}
		switch sample.Operation {
		case OperationNamespaceRead:
			fields = append(fields, "namespace")
		case OperationSingleValueWrite:
			fields = append(fields, "namespace", "key", "locale", "idempotency_key", "targetWriteOrdinal")
		}
		if err := requireRawFields(object, fields...); err != nil {
			return RawSample{}, err
		}
	}
	return sample, nil
}

func requireRawFields(object map[string]json.RawMessage, fields ...string) error {
	for _, field := range fields {
		value, present := object[field]
		if !present || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return fmt.Errorf("required field %q is missing or null", field)
		}
	}
	return nil
}

func addRawCoverageSample(tracker *coverageTracker, sample RawSample) error {
	if sample.RecordType != "sustained_operation" && sample.RecordType != "offered_load_failure" {
		return fmt.Errorf("unsupported record type %q", sample.RecordType)
	}
	if sample.Mode != ModeSmoke && sample.Mode != ModeReference {
		return fmt.Errorf("unsupported mode %q", sample.Mode)
	}
	switch sample.Operation {
	case OperationNamespaceRead, OperationMetadataRead, OperationSingleValueWrite:
	default:
		return fmt.Errorf("unsupported operation %q", sample.Operation)
	}
	sequence := newOperationSequence(sample.Sequence, sample.OperationOrdinal)
	if sample.SubjectOrdinal != sequence.SubjectOrdinal || sample.SuperblockOrdinal != sequence.SuperblockOrdinal ||
		sample.OrdinalInSuperblock != sequence.OrdinalInSuperblock || sample.SubjectRequestOrdinal != sequence.SubjectRequestOrdinal {
		return errors.New("subject/superblock sequence identity is inconsistent with global sequence")
	}
	if sample.Subject == "" {
		return errors.New("subject is empty")
	}
	if sample.TargetCompleted && !sample.TargetAttempted {
		return errors.New("target completed without target attempt")
	}
	if sample.Good && !sample.TargetCompleted {
		return errors.New("good outcome is not target-completed")
	}
	if sample.Timeout && sample.Good {
		return errors.New("timeout is marked good")
	}
	if sample.Timeout && sample.Error == "" {
		return errors.New("timeout has no error evidence")
	}
	if sample.Good && (sample.Error != "" || sample.ContractError != "" || sample.StatusCode < 200 || sample.StatusCode >= 300) {
		return errors.New("good outcome contains failure evidence")
	}
	if !sample.TargetAttempted && sample.Error == "" {
		return errors.New("pre-target failure has no error evidence")
	}
	if sample.TargetCompleted && !sample.Good && !sample.Timeout && sample.Error == "" && sample.ContractError == "" &&
		sample.StatusCode >= 200 && sample.StatusCode < 300 {
		return errors.New("failed target completion has no failure evidence")
	}
	if sample.RecordType == "offered_load_failure" {
		if sample.TargetAttempted || sample.TargetCompleted || sample.Good || sample.Timeout || !sample.StartedAt.IsZero() || sample.Error == "" {
			return errors.New("offered-load failure has inconsistent target/timing outcome")
		}
	}
	if sample.Mode == ModeReference {
		normative := normativeOperationAt(sample.Sequence)
		if normative.operation != sample.Operation || normative.sequence.OperationOrdinal != sample.OperationOrdinal {
			return errors.New("reference operation/ordinal does not match the normative schedule")
		}
	}

	request := Request{
		Operation: sample.Operation, Sequence: sample.Sequence, Subject: sample.Subject,
		Application: sample.Application, Environment: sample.Environment, Namespace: sample.Namespace,
		Key: sample.Key, Locale: sample.Locale, IdempotencyKey: sample.IdempotencyKey,
	}
	if sample.Operation == OperationSingleValueWrite {
		if sample.WriteOrdinal == nil || *sample.WriteOrdinal != sample.OperationOrdinal {
			return errors.New("assigned write ordinal is missing or differs from operation ordinal")
		}
		request.WriteOrdinal = *sample.WriteOrdinal
		if sample.TargetAttempted {
			if sample.TargetWriteOrdinal == nil {
				return errors.New("target-attempted write has no target write ordinal")
			}
			if *sample.TargetWriteOrdinal != *sample.WriteOrdinal {
				return fmt.Errorf("target write ordinal %d differs from assigned ordinal %d", *sample.TargetWriteOrdinal, *sample.WriteOrdinal)
			}
			if sample.Application == "" || sample.Environment == "" || sample.Namespace == "" || sample.Key == "" ||
				sample.Locale == "" || sample.IdempotencyKey == "" {
				return errors.New("target-attempted write has incomplete coordinate/idempotency identity")
			}
		} else if sample.TargetWriteOrdinal != nil {
			return errors.New("write has a target ordinal without a target attempt")
		}
	} else {
		if sample.WriteOrdinal != nil || sample.TargetWriteOrdinal != nil {
			return errors.New("read operation contains a write ordinal")
		}
		if sample.TargetAttempted && (sample.Application == "" || sample.Environment == "") {
			return errors.New("target-attempted read has incomplete application/environment identity")
		}
	}
	if sample.Operation == OperationNamespaceRead && sample.TargetAttempted && sample.Namespace == "" {
		return errors.New("target-attempted namespace read has no namespace")
	}

	if err := tracker.offer(sample.Operation, sample.Sequence, sample.OperationOrdinal); err != nil {
		return err
	}
	if sample.TargetAttempted {
		if err := tracker.attempt(request, sample.Operation, sample.Sequence, sample.OperationOrdinal); err != nil {
			return err
		}
	}
	if sample.TargetCompleted {
		if err := tracker.complete(request, sample.Operation, sample.Sequence, sample.OperationOrdinal, sample.Good); err != nil {
			return err
		}
	}
	return nil
}

func validateCoverageEvidence(coverage CoverageEvidence) error {
	write := coverage.WriteOrdinalCoverage
	if coverage.OfferedWriteCount != write.OfferedCount || coverage.AttemptedWriteCount != write.AttemptedCount ||
		coverage.CompletedWriteCount != write.CompletedCount || coverage.GoodWriteCount != write.GoodCount {
		return errors.New("coverage: top-level and nested write counts differ")
	}
	for name, ordinal := range map[string]OrdinalCoverage{
		"canonical namespace read": coverage.CanonicalNamespaceReadOrdinalCoverage,
		"metadata read":            coverage.MetadataReadOrdinalCoverage,
		"write":                    write.OrdinalCoverage,
	} {
		if err := validateOrdinalCoverage(name, ordinal); err != nil {
			return err
		}
	}
	for _, stage := range []struct {
		name          string
		count, unique uint64
		repeats       uint64
		digest        string
	}{
		{name: "offered", count: write.OfferedCount, unique: write.UniqueOfferedCount, repeats: write.RepeatOfferedCount, digest: write.OfferedSHA256},
		{name: "attempted", count: write.AttemptedCount, unique: write.UniqueAttemptedCount, repeats: write.RepeatAttemptCount, digest: write.AttemptedSHA256},
		{name: "completed", count: write.CompletedCount, unique: write.UniqueCompletedCount, repeats: write.RepeatCompletedCount, digest: write.CompletedSHA256},
	} {
		if stage.unique > stage.count || stage.repeats != stage.count-stage.unique {
			return fmt.Errorf("coverage: %s write unique/repeat/count arithmetic is inconsistent", stage.name)
		}
		if stage.unique == 0 && stage.digest != "" {
			return fmt.Errorf("coverage: empty %s write ordinal set has a hash", stage.name)
		}
		if stage.unique > 0 && !validEvidenceSHA256(stage.digest) {
			return fmt.Errorf("coverage: %s write ordinal hash is missing or malformed", stage.name)
		}
	}
	if coverage.UniqueAttemptedCoordinateCount > coverage.AttemptedWriteCount ||
		coverage.RepeatAttemptCount != coverage.AttemptedWriteCount-coverage.UniqueAttemptedCoordinateCount {
		return errors.New("coverage: attempted coordinate unique/repeat/count arithmetic is inconsistent")
	}
	if coverage.UniqueCompletedCoordinateCount > coverage.CompletedWriteCount ||
		coverage.RepeatCompletedCount != coverage.CompletedWriteCount-coverage.UniqueCompletedCoordinateCount {
		return errors.New("coverage: completed coordinate unique/repeat/count arithmetic is inconsistent")
	}
	if coverage.UniqueAttemptedCoordinateCount == 0 && coverage.CoordinateHash != "" {
		return errors.New("coverage: empty attempted coordinate set has a hash")
	}
	if coverage.UniqueAttemptedCoordinateCount > 0 && !validEvidenceSHA256(coverage.CoordinateHash) {
		return errors.New("coverage: attempted coordinate hash is missing or malformed")
	}
	if coverage.UniqueCompletedCoordinateCount == 0 && coverage.CompletedCoordinateHash != "" {
		return errors.New("coverage: empty completed coordinate set has a hash")
	}
	if coverage.UniqueCompletedCoordinateCount > 0 && !validEvidenceSHA256(coverage.CompletedCoordinateHash) {
		return errors.New("coverage: completed coordinate hash is missing or malformed")
	}
	for _, counts := range []struct {
		name                 string
		attempted, completed map[string]uint64
	}{
		{name: "locale", attempted: coverage.LocaleAttemptCounts, completed: coverage.LocaleCompletedCounts},
		{name: "subject", attempted: coverage.SubjectAttemptCounts, completed: coverage.SubjectCompletedCounts},
		{name: "application", attempted: coverage.ApplicationCounts, completed: coverage.ApplicationCompletedCounts},
		{name: "environment", attempted: coverage.EnvironmentCounts, completed: coverage.EnvironmentCompletedCounts},
		{name: "namespace", attempted: coverage.NamespaceCounts, completed: coverage.NamespaceCompletedCounts},
		{name: "key", attempted: coverage.KeyCounts, completed: coverage.KeyCompletedCounts},
	} {
		if counts.attempted == nil || counts.completed == nil {
			return fmt.Errorf("coverage: %s attempted/completed count maps are missing", counts.name)
		}
		if sumCoverageCounts(counts.attempted) != coverage.AttemptedWriteCount ||
			sumCoverageCounts(counts.completed) != coverage.CompletedWriteCount {
			return fmt.Errorf("coverage: %s count maps do not sum to write attempts/completions", counts.name)
		}
	}
	return nil
}

func validateOrdinalCoverage(name string, coverage OrdinalCoverage) error {
	if coverage.AttemptedCount > coverage.OfferedCount || coverage.CompletedCount > coverage.AttemptedCount || coverage.GoodCount > coverage.CompletedCount {
		return fmt.Errorf("coverage: %s offered/attempted/completed/good counts are inconsistent", name)
	}
	for _, stage := range []struct {
		name    string
		count   uint64
		minimum *uint64
		maximum *uint64
	}{
		{name: "offered", count: coverage.OfferedCount, minimum: coverage.MinOfferedOrdinal, maximum: coverage.MaxOfferedOrdinal},
		{name: "attempted", count: coverage.AttemptedCount, minimum: coverage.MinAttemptedOrdinal, maximum: coverage.MaxAttemptedOrdinal},
		{name: "completed", count: coverage.CompletedCount, minimum: coverage.MinCompletedOrdinal, maximum: coverage.MaxCompletedOrdinal},
		{name: "good", count: coverage.GoodCount, minimum: coverage.MinGoodOrdinal, maximum: coverage.MaxGoodOrdinal},
	} {
		if stage.count == 0 {
			if stage.minimum != nil || stage.maximum != nil {
				return fmt.Errorf("coverage: empty %s %s stage has ordinal bounds", name, stage.name)
			}
			continue
		}
		if stage.minimum == nil || stage.maximum == nil || *stage.minimum > *stage.maximum {
			return fmt.Errorf("coverage: %s %s ordinal bounds are missing or invalid", name, stage.name)
		}
	}
	return nil
}

func sumCoverageCounts(counts map[string]uint64) uint64 {
	var total uint64
	for _, count := range counts {
		total += count
	}
	return total
}

func validEvidenceSHA256(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func compareCoverageEvidence(expected, actual CoverageEvidence) error {
	return compareStructFields("coverage", expected, actual)
}

func compareStructFields(label string, expected, actual any) error {
	expectedValue := reflect.ValueOf(expected)
	actualValue := reflect.ValueOf(actual)
	if expectedValue.Type() != actualValue.Type() {
		return fmt.Errorf("%s type mismatch", label)
	}
	for i := 0; i < expectedValue.NumField(); i++ {
		field := expectedValue.Type().Field(i).Name
		if !reflect.DeepEqual(expectedValue.Field(i).Interface(), actualValue.Field(i).Interface()) {
			return fmt.Errorf("%s field %s does not match raw NDJSON", label, field)
		}
	}
	return nil
}
