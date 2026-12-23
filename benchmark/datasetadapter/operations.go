package datasetadapter

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"strconv"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/runner"
)

// OperationSequence and OperationOrdinalRequestFactory alias the runner's
// published boundary. Aliases are required: structurally identical named
// parameter types do not satisfy Go interfaces.
type OperationSequence = runner.OperationSequence
type OperationOrdinalRequestFactory = runner.OperationOrdinalRequestFactory

// OrdinalCoverage reports attempted and completed operation-ordinal coverage.
type OrdinalCoverage struct {
	OfferedCount         uint64 `json:"offeredCount"`
	CompletedCount       uint64 `json:"completedCount"`
	UniqueAttemptedCount uint64 `json:"uniqueAttemptedCount"`
	UniqueCompletedCount uint64 `json:"uniqueCompletedCount"`
	MinimumOrdinal       uint64 `json:"minimumOrdinal"`
	MaximumOrdinal       uint64 `json:"maximumOrdinal"`
	Contiguous           bool   `json:"contiguous"`
	CompletedContiguous  bool   `json:"completedContiguous"`
}

// WriteExecutionCoverage is the separate observed-run evidence required by the
// normative profile. Deterministic sequence analysis leaves this nil.
type WriteExecutionCoverage struct {
	OfferedWriteCount                     uint64            `json:"offeredWriteCount"`
	CompletedWriteCount                   uint64            `json:"completedWriteCount"`
	UniqueAttemptedCoordinateCount        uint64            `json:"uniqueAttemptedCoordinateCount"`
	UniqueCompletedCoordinateCount        uint64            `json:"uniqueCompletedCoordinateCount"`
	RepeatAttemptCount                    uint64            `json:"repeatAttemptCount"`
	LocaleAttemptCounts                   map[string]uint64 `json:"localeAttemptCounts"`
	LocaleCompletedCounts                 map[string]uint64 `json:"localeCompletedCounts"`
	SubjectAttemptCounts                  map[string]uint64 `json:"subjectAttemptCounts"`
	SubjectCompletedCounts                map[string]uint64 `json:"subjectCompletedCounts"`
	CanonicalNamespaceReadOrdinalCoverage OrdinalCoverage   `json:"canonicalNamespaceReadOrdinalCoverage"`
	MetadataReadOrdinalCoverage           OrdinalCoverage   `json:"metadataReadOrdinalCoverage"`
	WriteOrdinalCoverage                  OrdinalCoverage   `json:"writeOrdinalCoverage"`
	ApplicationCounts                     map[string]uint64 `json:"applicationCounts"`
	EnvironmentCounts                     map[string]uint64 `json:"environmentCounts"`
	NamespaceCounts                       map[string]uint64 `json:"namespaceCounts"`
	KeyCounts                             map[string]uint64 `json:"keyCounts"`
	AttemptedCoordinateHash               string            `json:"attemptedCoordinateHash,omitempty"`
	CoordinateHash                        string            `json:"coordinateHash"`
	CoordinateHashAlgorithm               string            `json:"coordinateHashAlgorithm"`
}

// WriteCoverage describes deterministic offered-mapping analysis and, when
// supplied by a runner, separate observed execution evidence. AnalyzeWriteCoverage
// always sets ObservedRun=false and Execution=nil.
type WriteCoverage struct {
	SequenceSource          string                  `json:"sequence_source"`
	ObservedRun             bool                    `json:"observed_run"`
	Permutation             string                  `json:"permutation"`
	PermutationIdentity     string                  `json:"permutation_identity_sha256"`
	ProfileSHA256           string                  `json:"profile_sha256"`
	OperationDigest         string                  `json:"operation_digest"`
	OfferedWrites           uint64                  `json:"offered_writes"`
	UniqueTargets           uint64                  `json:"unique_targets"`
	RepeatedTargets         uint64                  `json:"repeated_targets"`
	NoTargetRepeats         bool                    `json:"no_target_repeats"`
	CoordinateSpaceSize     uint64                  `json:"coordinate_space_size"`
	CoverageFraction        float64                 `json:"coverage_fraction"`
	FullDatasetCoverage     bool                    `json:"full_dataset_coverage"`
	AllLocalesRepresented   bool                    `json:"all_locales_represented"`
	LocaleCounts            map[string]uint64       `json:"locale_counts"`
	SubjectCounts           map[string]uint64       `json:"subject_counts"`
	ApplicationCounts       map[string]uint64       `json:"application_counts"`
	EnvironmentCounts       map[string]uint64       `json:"environment_counts"`
	NamespaceCounts         map[string]uint64       `json:"namespace_counts"`
	UniqueLogicalKeys       uint64                  `json:"unique_logical_keys"`
	LogicalKeySpaceSize     uint64                  `json:"logical_key_space_size"`
	UniqueKeyTexts          uint64                  `json:"unique_key_texts"`
	CoordinateHash          string                  `json:"coordinate_hash"`
	CoordinateHashAlgorithm string                  `json:"coordinate_hash_algorithm"`
	Execution               *WriteExecutionCoverage `json:"execution_coverage,omitempty"`
}

type writePermutation struct {
	modulus        uint64
	nonLocaleCount uint64
	locales        uint64
	step           uint64
	identity       [sha256.Size]byte
}

type valueCoordinate struct {
	application int
	environment int
	namespace   int
	key         int
	locale      int
}

type logicalKeyCoordinate struct {
	application int
	namespace   int
	key         int
}

const (
	writePermutationDomain  = "i18n.benchmark.write-permutation/profile-2026-12-22-locale-block-7919\x00"
	normativeWriteStep      = uint64(7919)
	coordinateHashAlgorithm = "sha256-domain-profile-operation-ordinal-coordinates-v1"
)

func newWritePermutation(generator *dataset.Generator) (writePermutation, error) {
	if generator == nil {
		return writePermutation{}, errors.New("datasetadapter: nil generator")
	}
	shape := generator.Shape()
	if err := shape.Validate(); err != nil {
		return writePermutation{}, err
	}
	modulus := uint64(shape.TotalValues())
	locales := uint64(shape.Locales)
	nonLocaleCount := modulus / locales
	if nonLocaleCount == 0 || gcd(normativeWriteStep, nonLocaleCount) != 1 {
		return writePermutation{}, fmt.Errorf("datasetadapter: normative write step %d is not coprime to non-locale coordinate count %d", normativeWriteStep, nonLocaleCount)
	}
	digest := sha256.New()
	writePermutationString(digest, writePermutationDomain)
	writePermutationString(digest, generator.Seed())
	writePermutationString(digest, NormativeProfileSHA256)
	writePermutationString(digest, NormativeOperationDigest)
	var encoded [8]byte
	for _, value := range []int{shape.Applications, shape.Environments, shape.Namespaces, shape.KeysPerNamespace, shape.Locales} {
		binary.BigEndian.PutUint64(encoded[:], uint64(value))
		_, _ = digest.Write(encoded[:])
	}
	var identity [sha256.Size]byte
	copy(identity[:], digest.Sum(nil))
	return writePermutation{
		modulus: modulus, nonLocaleCount: nonLocaleCount, locales: locales,
		step: normativeWriteStep, identity: identity,
	}, nil
}

// permute implements the normative profile exactly:
// locale = ordinal % locales; nonLocale = (floor(ordinal/locales)*7919) %
// nonLocaleCount. The returned full mixed-radix ordinal places locale in the
// most-significant position expected by mixedRadixCoordinate.
func (p writePermutation) permute(ordinal uint64) (uint64, error) {
	if ordinal >= p.modulus {
		return 0, fmt.Errorf("datasetadapter: write ordinal %d outside permutation domain 0..%d", ordinal, p.modulus-1)
	}
	locale := ordinal % p.locales
	block := ordinal / p.locales
	hi, lo := bits.Mul64(block, p.step)
	_, nonLocale := bits.Div64(hi, lo, p.nonLocaleCount)
	return nonLocale + p.nonLocaleCount*locale, nil
}

func gcd(left, right uint64) uint64 {
	for right != 0 {
		left, right = right, left%right
	}
	return left
}

func writePermutationString(destination interface{ Write([]byte) (int, error) }, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = destination.Write(length[:])
	_, _ = destination.Write([]byte(value))
}

func mixedRadixCoordinate(shape dataset.Shape, ordinal uint64) valueCoordinate {
	coordinate := valueCoordinate{}
	coordinate.application = int(ordinal % uint64(shape.Applications))
	ordinal /= uint64(shape.Applications)
	coordinate.environment = int(ordinal % uint64(shape.Environments))
	ordinal /= uint64(shape.Environments)
	coordinate.namespace = int(ordinal % uint64(shape.Namespaces))
	ordinal /= uint64(shape.Namespaces)
	coordinate.key = int(ordinal % uint64(shape.KeysPerNamespace))
	ordinal /= uint64(shape.KeysPerNamespace)
	coordinate.locale = int(ordinal % uint64(shape.Locales))
	return coordinate
}

func writeCoordinate(generator *dataset.Generator, permutation writePermutation, ordinal uint64) (valueCoordinate, error) {
	permuted, err := permutation.permute(ordinal)
	if err != nil {
		return valueCoordinate{}, err
	}
	return mixedRadixCoordinate(generator.Shape(), permuted), nil
}

func readCoordinate(shape dataset.Shape, ordinal uint64, includeNamespace bool) valueCoordinate {
	coordinate := valueCoordinate{}
	coordinate.application = int(ordinal % uint64(shape.Applications))
	ordinal /= uint64(shape.Applications)
	coordinate.environment = int(ordinal % uint64(shape.Environments))
	ordinal /= uint64(shape.Environments)
	if includeNamespace {
		coordinate.namespace = int(ordinal % uint64(shape.Namespaces))
	}
	return coordinate
}

// AnalyzeWriteCoverage evaluates the exact normative sequence for ordinals
// [0, offeredWrites). The step is coprime to the non-locale coordinate count,
// and every block selects each locale once, so the full mapping is a
// permutation. Counts describe only the offered prefix, not the whole dataset.
func AnalyzeWriteCoverage(ctx context.Context, generator *dataset.Generator, offeredWrites uint64) (WriteCoverage, error) {
	if ctx == nil {
		return WriteCoverage{}, errors.New("datasetadapter: nil context")
	}
	if offeredWrites == 0 {
		return WriteCoverage{}, errors.New("datasetadapter: offered writes must be positive")
	}
	permutation, err := newWritePermutation(generator)
	if err != nil {
		return WriteCoverage{}, err
	}
	if offeredWrites > permutation.modulus {
		return WriteCoverage{}, fmt.Errorf("datasetadapter: offered writes %d exceed coordinate space %d", offeredWrites, permutation.modulus)
	}
	shape := generator.Shape()
	result := WriteCoverage{
		SequenceSource: "deterministic-factory-sequence-analysis", ObservedRun: false,
		Permutation: "profile-2026-12-22-locale-block-7919", PermutationIdentity: hex.EncodeToString(permutation.identity[:]),
		ProfileSHA256: NormativeProfileSHA256, OperationDigest: NormativeOperationDigest,
		OfferedWrites: offeredWrites, CoordinateSpaceSize: permutation.modulus,
		CoordinateHashAlgorithm: coordinateHashAlgorithm,
		LocaleCounts:            make(map[string]uint64, shape.Locales),
		SubjectCounts:           make(map[string]uint64, normativeSubjectCount),
		ApplicationCounts:       make(map[string]uint64, shape.Applications),
		EnvironmentCounts:       make(map[string]uint64, shape.Environments),
		NamespaceCounts:         make(map[string]uint64, shape.Namespaces),
		LogicalKeySpaceSize:     uint64(shape.TotalLogicalKeys()),
	}
	targets := make(map[valueCoordinate]struct{}, offeredWrites)
	logicalKeys := make(map[logicalKeyCoordinate]struct{})
	keyTexts := make(map[string]struct{})
	coordinateHash := sha256.New()
	writePermutationString(coordinateHash, coordinateHashAlgorithm)
	writePermutationString(coordinateHash, NormativeProfileSHA256)
	writePermutationString(coordinateHash, NormativeOperationDigest)
	for ordinal := uint64(0); ordinal < offeredWrites; ordinal++ {
		if ordinal&0x3ff == 0 {
			if err := ctx.Err(); err != nil {
				return result, err
			}
		}
		coordinate, err := writeCoordinate(generator, permutation, ordinal)
		if err != nil {
			return result, err
		}
		writeOperationCoordinate(coordinateHash, ordinal, coordinate)
		targets[coordinate] = struct{}{}
		logicalKeys[logicalKeyCoordinate{application: coordinate.application, namespace: coordinate.namespace, key: coordinate.key}] = struct{}{}
		key, err := generator.KeyAt(coordinate.application, coordinate.namespace, coordinate.key)
		if err != nil {
			return result, err
		}
		keyTexts[key] = struct{}{}
		result.LocaleCounts[shape.LocaleSlug(coordinate.locale)]++
		result.SubjectCounts[strconv.FormatUint(ordinal%normativeSubjectCount, 10)]++
		result.ApplicationCounts[shape.ApplicationSlug(coordinate.application)]++
		result.EnvironmentCounts[shape.EnvironmentSlug(coordinate.environment)]++
		result.NamespaceCounts[shape.NamespaceSlug(coordinate.namespace)]++
	}
	result.UniqueTargets = uint64(len(targets))
	result.RepeatedTargets = offeredWrites - result.UniqueTargets
	result.NoTargetRepeats = result.RepeatedTargets == 0
	result.CoverageFraction = float64(result.UniqueTargets) / float64(result.CoordinateSpaceSize)
	result.FullDatasetCoverage = result.UniqueTargets == result.CoordinateSpaceSize
	result.AllLocalesRepresented = len(result.LocaleCounts) == shape.Locales
	for locale := 0; locale < shape.Locales; locale++ {
		if result.LocaleCounts[shape.LocaleSlug(locale)] == 0 {
			result.AllLocalesRepresented = false
		}
	}
	result.UniqueLogicalKeys = uint64(len(logicalKeys))
	result.UniqueKeyTexts = uint64(len(keyTexts))
	result.CoordinateHash = hex.EncodeToString(coordinateHash.Sum(nil))
	return result, nil
}

func writeOperationCoordinate(destination interface{ Write([]byte) (int, error) }, ordinal uint64, coordinate valueCoordinate) {
	var ordinalBytes [8]byte
	binary.BigEndian.PutUint64(ordinalBytes[:], ordinal)
	_, _ = destination.Write(ordinalBytes[:])
	for _, value := range []int{coordinate.application, coordinate.environment, coordinate.namespace, coordinate.key, coordinate.locale} {
		var encoded [4]byte
		binary.BigEndian.PutUint32(encoded[:], uint32(value))
		_, _ = destination.Write(encoded[:])
	}
}
