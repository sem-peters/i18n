package datasetadapter

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/sempeters/i18n/benchmark/dataset"
)

const (
	// ProfileSchemaVersion and ProfileVersion identify ADR-0015's normative
	// machine-readable benchmark profile.
	ProfileSchemaVersion = NormativeProfileSchemaVersion
	ProfileVersion       = NormativeProfileVersion
	// ProfileSeed is the complete seed string, not a numeric truncation of it.
	ProfileSeed       = "i18n-reference-v1|2026-12-21|0x5eedc0de"
	InitialRevision   = "1"
	referenceKeyCount = 200
)

var (
	referenceEnvironments  = []string{"development", "staging", "qa", "production"}
	referenceLocales       = []string{"en", "de", "fr", "es", "it", "pt-BR", "nl", "pl", "sv", "da", "fi", "nb", "cs", "tr", "ar", "he", "hi", "ja", "ko", "zh-CN"}
	referenceValueAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-"
	referenceKeyAlphabet   = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
)

// ProfileFingerprintDomain is the domain separator for the independently
// recomputed fingerprint published by VerifyReferenceProfile. Each value is
// framed as uint32-big-endian length || bytes in application, namespace, key,
// environment, locale order. Presence and the actual revision are framed
// separately; the final uint64 is the value count. The final profile SHA-256
// and operation digest are also framed so ordinal-only amendments cannot share
// an identity with the superseded profile.
const ProfileFingerprintDomain = "i18n.benchmark.reference-profile-fingerprint/v2\x00"

// DistributionEvidence contains counts selected independently from the
// normative digest buckets. Exact per-coordinate comparisons, rather than these
// aggregate counts alone, determine Valid.
type DistributionEvidence struct {
	ValueBucketCounts []int64 `json:"value_bucket_counts"`
	KeyBucketCounts   []int64 `json:"key_bucket_counts"`
	ValueBytesMin     int     `json:"value_bytes_min"`
	ValueBytesMax     int     `json:"value_bytes_max"`
	KeyBytesMin       int     `json:"key_bytes_min"`
	KeyBytesMax       int     `json:"key_bytes_max"`
}

// ProfileVerification is independent evidence about the actual generator
// output. Declared dataset.Valid and ContentFingerprint are never inputs to the
// eligibility decision.
type ProfileVerification struct {
	Complete                  bool                 `json:"complete"`
	ContentScanCompleted      bool                 `json:"content_scan_completed"`
	Valid                     bool                 `json:"valid"`
	ProfileSchemaVersion      int                  `json:"profile_schema_version"`
	ProfileVersion            string               `json:"profile_version"`
	ProfileSHA256             string               `json:"profile_sha256"`
	OperationDigest           string               `json:"operation_digest"`
	ProfileSeed               string               `json:"profile_seed"`
	GeneratorSeed             string               `json:"generator_seed"`
	GeneratorSeedHex          string               `json:"generator_seed_hex"`
	Shape                     dataset.Shape        `json:"shape"`
	TotalValues               int64                `json:"total_values"`
	LogicalKeys               int64                `json:"logical_keys"`
	PresentValues             int64                `json:"present_values"`
	NonEmptyValues            int64                `json:"non_empty_values"`
	InitialRevisionValues     int64                `json:"initial_revision_values"`
	AllInitialRevision        bool                 `json:"all_initial_revision"`
	Distributions             DistributionEvidence `json:"distributions"`
	ProfileFingerprintSHA256  string               `json:"profile_fingerprint_sha256"`
	DeclaredFingerprint       string               `json:"declared_fingerprint,omitempty"`
	DeclaredFingerprintStatus string               `json:"declared_fingerprint_status"`
	ManifestCountsMatch       bool                 `json:"manifest_counts_match"`
	Errors                    []string             `json:"errors,omitempty"`
	Warnings                  []string             `json:"warnings,omitempty"`
}

type profileKeyIdentity struct {
	application int
	namespace   int
	key         string
}

// ReferenceEnvironments returns the ADR-0015 environment order.
func ReferenceEnvironments() []string { return append([]string(nil), referenceEnvironments...) }

// ReferenceLocales returns the application display/export locale order.
func ReferenceLocales() []string { return append([]string(nil), referenceLocales...) }

// ReferenceApplicationSlug returns the normative application slug.
func ReferenceApplicationSlug(application int) string { return fmt.Sprintf("app%02d", application) }

// ReferenceNamespaceSlug returns the normative namespace slug.
func ReferenceNamespaceSlug(namespace int) string { return fmt.Sprintf("ns%03d", namespace) }

// ReferenceKeyAt independently derives one logical key from ADR-0015.
func ReferenceKeyAt(application, namespace, key int) (string, error) {
	if application < 0 || application >= dataset.ReferenceApplications || namespace < 0 || namespace >= dataset.ReferenceNamespaces || key < 0 || key >= referenceKeyCount {
		return "", fmt.Errorf("datasetadapter: reference key coordinate out of range: app=%d ns=%d key=%d", application, namespace, key)
	}
	input := fmt.Sprintf("%s|key|app=%02d|ns=%03d|key=%03d", ProfileSeed, application, namespace, key)
	digest := sha256.Sum256([]byte(input))
	offset := binary.BigEndian.Uint16(digest[5:7])
	bucket := int(digest[4] % 100)
	length := 0
	switch {
	case bucket <= 69:
		length = 8 + int(offset%8)
	case bucket <= 89:
		length = 16 + int(offset%16)
	case bucket <= 97:
		length = 32 + int(offset%32)
	default:
		length = 64 + int(offset%33)
	}
	ordinal := namespace*referenceKeyCount + key
	suffix := "k" + strconv.FormatInt(int64(ordinal), 36)
	if length < len(suffix) {
		return "", fmt.Errorf("datasetadapter: reference key length %d cannot hold suffix %q", length, suffix)
	}
	prefixLength := length - len(suffix)
	result := make([]byte, length)
	start := int(digest[7]) % len(referenceKeyAlphabet)
	for i := 0; i < prefixLength; i++ {
		result[i] = referenceKeyAlphabet[(start+i)%len(referenceKeyAlphabet)]
	}
	copy(result[prefixLength:], suffix)
	return string(result), nil
}

// ReferenceValueAt independently derives one initial-revision value from
// ADR-0015. The returned coordinates always use the normative profile names.
func ReferenceValueAt(application, environment, namespace, key, locale int) (dataset.Value, error) {
	if application < 0 || application >= dataset.ReferenceApplications || environment < 0 || environment >= dataset.ReferenceEnvironments ||
		namespace < 0 || namespace >= dataset.ReferenceNamespaces || key < 0 || key >= referenceKeyCount || locale < 0 || locale >= len(referenceLocales) {
		return dataset.Value{}, fmt.Errorf("datasetadapter: reference value coordinate out of range: app=%d env=%d ns=%d key=%d locale=%d", application, environment, namespace, key, locale)
	}
	keyText, err := ReferenceKeyAt(application, namespace, key)
	if err != nil {
		return dataset.Value{}, err
	}
	input := fmt.Sprintf("%s|app=%02d|env=%01d|ns=%03d|key=%03d|locale=%02d", ProfileSeed, application, environment, namespace, key, locale)
	digest := sha256.Sum256([]byte(input))
	offset := binary.BigEndian.Uint16(digest[1:3])
	bucket := int(digest[0] % 100)
	length := 0
	switch {
	case bucket <= 59:
		length = 32 + int(offset%32)
	case bucket <= 84:
		length = 64 + int(offset%64)
	case bucket <= 94:
		length = 128 + int(offset%128)
	case bucket <= 98:
		length = 256 + int(offset%256)
	default:
		length = 512 + int(offset%512)
	}
	value := make([]byte, length)
	start := int(digest[3]) % len(referenceValueAlphabet)
	for i := range value {
		value[i] = referenceValueAlphabet[(start+i)%len(referenceValueAlphabet)]
	}
	return dataset.Value{
		Application: ReferenceApplicationSlug(application), Environment: referenceEnvironments[environment],
		Namespace: ReferenceNamespaceSlug(namespace), Key: keyText, Locale: referenceLocales[locale],
		Present: true, Revision: InitialRevision, Value: string(value),
	}, nil
}

// VerifyReferenceProfile independently checks the complete fixed shape and
// every key/value coordinate against ADR-0015. If declared is supplied, its
// counts are compared as a cross-check; its Valid flag and fingerprint are not
// trusted. A non-reference or structurally incompatible generator fails before
// the expensive content scan.
func VerifyReferenceProfile(ctx context.Context, generator *dataset.Generator, declared *dataset.ValidationSummary) (ProfileVerification, error) {
	result := ProfileVerification{
		Complete: true, ProfileSchemaVersion: ProfileSchemaVersion, ProfileVersion: ProfileVersion,
		ProfileSHA256: NormativeProfileSHA256, OperationDigest: NormativeOperationDigest,
		ProfileSeed: ProfileSeed, Shape: dataset.ReferenceShape,
		Distributions:             DistributionEvidence{ValueBucketCounts: make([]int64, 5), KeyBucketCounts: make([]int64, 4), ValueBytesMin: -1, KeyBytesMin: -1},
		DeclaredFingerprintStatus: "not_evaluated",
	}
	if generator == nil {
		return result, errors.New("datasetadapter: nil generator")
	}
	if ctx == nil {
		return result, errors.New("datasetadapter: nil context")
	}
	result.GeneratorSeed = generator.Seed()
	result.GeneratorSeedHex = generator.SeedHex()
	result.Shape = generator.Shape()
	if declared != nil {
		result.DeclaredFingerprint = declared.ContentFingerprint
		result.DeclaredFingerprintStatus = "not_used_for_eligibility"
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if generator.Seed() != ProfileSeed {
		result.Errors = append(result.Errors, fmt.Sprintf("generator seed %q does not equal normative profile seed %q", generator.Seed(), ProfileSeed))
	}
	if profile := generator.Profile(); profile != NormativeProfileMetadata {
		result.Errors = append(result.Errors, fmt.Sprintf("generator profile %+v does not equal normative profile %+v", profile, NormativeProfileMetadata))
	}
	if profileSHA256 := generator.Manifest().ProfileSHA256; profileSHA256 != NormativeProfileSHA256 {
		result.Errors = append(result.Errors, fmt.Sprintf("generator profile SHA-256 %q does not equal final %q", profileSHA256, NormativeProfileSHA256))
	}
	if generator.Shape() != dataset.ReferenceShape {
		result.Errors = append(result.Errors, fmt.Sprintf("generator shape %+v does not equal ADR-0015 reference shape %+v", generator.Shape(), dataset.ReferenceShape))
		return result, nil
	}
	shape := generator.Shape()
	for i := 0; i < shape.Applications; i++ {
		if got, want := shape.ApplicationSlug(i), ReferenceApplicationSlug(i); got != want {
			result.Errors = append(result.Errors, fmt.Sprintf("application %d slug %q, want %q", i, got, want))
		}
	}
	for i := 0; i < shape.Environments; i++ {
		if got, want := shape.EnvironmentSlug(i), referenceEnvironments[i]; got != want {
			result.Errors = append(result.Errors, fmt.Sprintf("environment %d slug %q, want %q", i, got, want))
		}
	}
	for i := 0; i < shape.Namespaces; i++ {
		if got, want := shape.NamespaceSlug(i), ReferenceNamespaceSlug(i); got != want {
			result.Errors = append(result.Errors, fmt.Sprintf("namespace %d slug %q, want %q", i, got, want))
		}
	}
	if got, want := strings.Join(shape.LocaleSlugs(), ","), strings.Join(referenceLocales, ","); got != want {
		result.Errors = append(result.Errors, fmt.Sprintf("application locale order [%s], want [%s]", got, want))
	}
	if len(result.Errors) != 0 {
		result.Warnings = append(result.Warnings, "Content scan skipped because normative profile identity or fixed coordinates do not match; no profile conformance claim is made.")
		return result, nil
	}

	fingerprint := sha256.New()
	writeFingerprintString(fingerprint, ProfileFingerprintDomain)
	writeFingerprintString(fingerprint, ProfileSeed)
	writeFingerprintString(fingerprint, NormativeProfileSHA256)
	writeFingerprintString(fingerprint, NormativeOperationDigest)
	seenKeys := make(map[profileKeyIdentity]struct{}, shape.Applications*shape.Namespaces*shape.KeysPerNamespace)
	maxErrors := 20
	addError := func(format string, args ...any) {
		if len(result.Errors) < maxErrors {
			result.Errors = append(result.Errors, fmt.Sprintf(format, args...))
		}
	}
	for application := 0; application < shape.Applications; application++ {
		for namespace := 0; namespace < shape.Namespaces; namespace++ {
			for key := 0; key < shape.KeysPerNamespace; key++ {
				if err := ctx.Err(); err != nil {
					return result, err
				}
				expectedKey, err := ReferenceKeyAt(application, namespace, key)
				if err != nil {
					return result, err
				}
				actualKey, err := generator.KeyAt(application, namespace, key)
				if err != nil {
					return result, err
				}
				result.LogicalKeys++
				result.Distributions.KeyBucketCounts[referenceKeyBucket(application, namespace, key)]++
				updateMinMax(&result.Distributions.KeyBytesMin, &result.Distributions.KeyBytesMax, len(actualKey))
				if actualKey != expectedKey {
					addError("key mismatch at app=%d ns=%d key=%d: got %q, want %q", application, namespace, key, actualKey, expectedKey)
				}
				identity := profileKeyIdentity{application: application, namespace: namespace, key: actualKey}
				if _, exists := seenKeys[identity]; exists {
					addError("duplicate logical key %q at app=%d ns=%d key=%d", actualKey, application, namespace, key)
				}
				seenKeys[identity] = struct{}{}
				for environment := 0; environment < shape.Environments; environment++ {
					for locale := 0; locale < shape.Locales; locale++ {
						if err := ctx.Err(); err != nil {
							return result, err
						}
						expected, err := ReferenceValueAt(application, environment, namespace, key, locale)
						if err != nil {
							return result, err
						}
						actual, err := generator.ValueAt(application, environment, namespace, key, locale)
						if err != nil {
							return result, err
						}
						result.TotalValues++
						if actual.Present {
							result.PresentValues++
							if actual.Value != "" {
								result.NonEmptyValues++
							}
						}
						if actual.Revision == InitialRevision {
							result.InitialRevisionValues++
						}
						result.Distributions.ValueBucketCounts[referenceValueBucket(application, environment, namespace, key, locale)]++
						updateMinMax(&result.Distributions.ValueBytesMin, &result.Distributions.ValueBytesMax, len(actual.Value))
						if actual.Application != expected.Application || actual.Environment != expected.Environment || actual.Namespace != expected.Namespace ||
							actual.Key != expected.Key || actual.Locale != expected.Locale || actual.Present != expected.Present || actual.Revision != expected.Revision || actual.Value != expected.Value || !utf8.ValidString(actual.Value) {
							addError("value mismatch at app=%d env=%d ns=%d key=%d locale=%d", application, environment, namespace, key, locale)
						}
						writeFingerprintValue(fingerprint, actual)
					}
				}
			}
		}
	}
	result.ContentScanCompleted = true
	var count [8]byte
	binary.BigEndian.PutUint64(count[:], uint64(result.TotalValues))
	_, _ = fingerprint.Write(count[:])
	result.ProfileFingerprintSHA256 = hex.EncodeToString(fingerprint.Sum(nil))
	result.AllInitialRevision = result.InitialRevisionValues == result.TotalValues
	result.Valid = result.ContentScanCompleted && len(result.Errors) == 0 && result.TotalValues == dataset.ReferenceShape.TotalValues() &&
		result.LogicalKeys == dataset.ReferenceShape.TotalLogicalKeys() && result.PresentValues == result.TotalValues &&
		result.NonEmptyValues == result.TotalValues && result.AllInitialRevision
	if declared != nil {
		result.ManifestCountsMatch = manifestIdentityAndCountsMatch(declared, &result, generator)
		if !result.ManifestCountsMatch {
			result.Warnings = append(result.Warnings, "Declared dataset manifest identity or counts differ from the independent scan; the declared summary is not reference evidence.")
		}
		result.DeclaredFingerprintStatus = "not_used_for_eligibility_independent_profile_fingerprint_used"
		result.Warnings = append(result.Warnings, "The declared dataset fingerprint is retained as metadata only; eligibility uses the independently computed ADR profile fingerprint.")
	}
	return result, nil
}

func manifestIdentityAndCountsMatch(declared *dataset.ValidationSummary, independent *ProfileVerification, generator *dataset.Generator) bool {
	if declared == nil || independent == nil || generator == nil {
		return false
	}
	manifest := generator.Manifest()
	return declared.TotalValues == independent.TotalValues && declared.LogicalKeys == independent.LogicalKeys &&
		declared.PresentValues == independent.PresentValues && declared.NonEmptyValues == independent.NonEmptyValues &&
		declared.InitialRevisionValues == independent.InitialRevisionValues && declared.Shape == independent.Shape &&
		declared.Seed == independent.GeneratorSeed && manifest.Seed == independent.GeneratorSeed &&
		declared.Profile == NormativeProfileMetadata && manifest.Profile == NormativeProfileMetadata &&
		declared.ProfileSource == NormativeProfileSource && manifest.ProfileSource == NormativeProfileSource &&
		declared.ProfileSHA256 == NormativeProfileSHA256 && manifest.ProfileSHA256 == NormativeProfileSHA256 &&
		declared.LanguageCatalogSource == dataset.LanguageCatalogSource && manifest.LanguageCatalogSource == dataset.LanguageCatalogSource &&
		declared.LanguageCatalogSHA256 == dataset.LanguageCatalogSHA256 && manifest.LanguageCatalogSHA256 == dataset.LanguageCatalogSHA256 &&
		declared.SchemaVersion == dataset.GeneratorSchemaVersion && manifest.SchemaVersion == dataset.GeneratorSchemaVersion
}

func referenceKeyBucket(application, namespace, key int) int {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s|key|app=%02d|ns=%03d|key=%03d", ProfileSeed, application, namespace, key)))
	bucket := int(digest[4] % 100)
	switch {
	case bucket <= 69:
		return 0
	case bucket <= 89:
		return 1
	case bucket <= 97:
		return 2
	default:
		return 3
	}
}

func referenceValueBucket(application, environment, namespace, key, locale int) int {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s|app=%02d|env=%01d|ns=%03d|key=%03d|locale=%02d", ProfileSeed, application, environment, namespace, key, locale)))
	bucket := int(digest[0] % 100)
	switch {
	case bucket <= 59:
		return 0
	case bucket <= 84:
		return 1
	case bucket <= 94:
		return 2
	case bucket <= 98:
		return 3
	default:
		return 4
	}
}

func updateMinMax(minimum, maximum *int, value int) {
	if *minimum < 0 || value < *minimum {
		*minimum = value
	}
	if value > *maximum {
		*maximum = value
	}
}

func writeFingerprintString(destination hash.Hash, value string) {
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(value)))
	_, _ = destination.Write(length[:])
	_, _ = destination.Write([]byte(value))
}

func writeFingerprintValue(destination hash.Hash, value dataset.Value) {
	if value.Present {
		_, _ = destination.Write([]byte{1})
	} else {
		_, _ = destination.Write([]byte{0})
	}
	writeFingerprintString(destination, value.Revision)
	for _, field := range []string{value.Application, value.Environment, value.Namespace, value.Key, value.Locale, value.Value} {
		writeFingerprintString(destination, field)
	}
}
