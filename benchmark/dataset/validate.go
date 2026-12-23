package dataset

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Manifest is the reproducible metadata published with a dataset. Expected
// counts are arithmetic from Shape; Validate supplies observed counts, exact
// length histograms, and the content fingerprint in ValidationSummary.
type Manifest struct {
	SchemaVersion         string          `json:"schema_version"`
	Profile               ProfileMetadata `json:"profile"`
	ProfileSource         string          `json:"profile_source"`
	ProfileSHA256         string          `json:"profile_sha256"`
	LanguageCatalogSource string          `json:"language_catalog_source"`
	LanguageCatalogSHA256 string          `json:"language_catalog_sha256"`
	Seed                  string          `json:"seed"`
	SeedHex               string          `json:"seed_hex"`
	Shape                 Shape           `json:"shape"`
	ValueLengths          []LengthBucket  `json:"value_length_distribution"`
	KeyLengths            []LengthBucket  `json:"key_length_distribution"`
	ValueAlphabet         string          `json:"value_alphabet"`
	KeyPrefixAlphabet     string          `json:"key_prefix_alphabet"`
	InitialRevision       string          `json:"initial_value_revision"`
	LocalesInOrder        []string        `json:"locales_in_order"`
	SourceLocale          string          `json:"source_locale"`
	TargetCount           int             `json:"target_locale_count"`
	LocaleMappings        []LocaleMapping `json:"locale_mappings"`

	ExpectedTotalValues                     int64  `json:"expected_total_values"`
	ExpectedValuesPerApplicationEnvironment int64  `json:"expected_values_per_application_environment"`
	ExpectedValuesPerNamespace              int64  `json:"expected_values_per_namespace"`
	ExpectedLogicalKeys                     int64  `json:"expected_logical_keys"`
	ContentFingerprint                      string `json:"content_fingerprint,omitempty"`
	RecordFingerprint                       string `json:"record_fingerprint,omitempty"`
}

// ScopeCount reports observed and expected values and key presences for one
// application-environment or one application-environment-namespace fetch.
// Namespace is empty for PerApplicationEnvironment entries.
type ScopeCount struct {
	Application    string `json:"application"`
	Environment    string `json:"environment"`
	Namespace      string `json:"namespace,omitempty"`
	Values         int64  `json:"values"`
	ExpectedValues int64  `json:"expected_values"`
	Keys           int64  `json:"keys"`
	ExpectedKeys   int64  `json:"expected_keys"`
}

// ValidationSummary contains observed streaming-validation evidence. The
// embedded Manifest fields are flattened by encoding/json.
type ValidationSummary struct {
	Manifest

	Complete       bool  `json:"complete"`
	Valid          bool  `json:"valid"`
	TotalValues    int64 `json:"total_values"`
	LogicalKeys    int64 `json:"logical_keys"`
	UniqueKeys     int64 `json:"unique_keys"`
	PresentValues  int64 `json:"present_values"`
	NonEmptyValues int64 `json:"non_empty_values"`
	MissingValues  int64 `json:"missing_values"`
	EmptyValues    int64 `json:"empty_values"`

	InitialRevisionValues int64 `json:"initial_revision_values"`
	InvalidRevisionValues int64 `json:"invalid_revision_values"`
	AllInitialRevision    bool  `json:"all_initial_revision"`

	InvalidKeys        int64 `json:"invalid_keys"`
	InvalidKeySuffixes int64 `json:"invalid_key_suffixes"`
	DuplicateKeys      int64 `json:"duplicate_keys"`
	UnstableKeys       int64 `json:"unstable_keys"`
	InvalidUTF8Values  int64 `json:"invalid_utf8_values"`

	AllPresent  bool `json:"all_present"`
	AllNonEmpty bool `json:"all_non_empty"`

	PerApplicationEnvironment []ScopeCount `json:"per_application_environment"`
	PerNamespace              []ScopeCount `json:"per_namespace"`
	ValueByteSizeHistogram    Histogram    `json:"value_byte_size_histogram"`
	KeyLengthHistogram        Histogram    `json:"key_length_histogram"`
}

// DatasetManifest returns the metadata portion of a summary as an independent
// value, including deep copies of every mutable slice and mapping pointer.
func (s ValidationSummary) DatasetManifest() Manifest {
	return cloneManifest(s.Manifest)
}

// Manifest returns the generator's published metadata and expected arithmetic.
// ContentFingerprint is empty until Fingerprint or Validate completes.
func (g *Generator) Manifest() Manifest {
	if g == nil {
		return Manifest{}
	}
	return Manifest{
		SchemaVersion:                           GeneratorSchemaVersion,
		Profile:                                 g.Profile(),
		ProfileSource:                           ProfileSource,
		ProfileSHA256:                           ProfileSHA256,
		LanguageCatalogSource:                   LanguageCatalogSource,
		LanguageCatalogSHA256:                   LanguageCatalogSHA256,
		Seed:                                    g.seed,
		SeedHex:                                 g.SeedHex(),
		Shape:                                   g.shape,
		ValueLengths:                            g.ValueLengthDistribution(),
		KeyLengths:                              g.KeyLengthDistribution(),
		ValueAlphabet:                           ValueAlphabet,
		KeyPrefixAlphabet:                       KeyPrefixAlphabet,
		InitialRevision:                         InitialValueRevision,
		LocalesInOrder:                          g.shape.LocaleSlugs(),
		SourceLocale:                            SourceLocale,
		TargetCount:                             len(g.shape.TargetLocaleSlugs()),
		LocaleMappings:                          g.shape.LocaleMappings(),
		ExpectedTotalValues:                     g.shape.TotalValues(),
		ExpectedValuesPerApplicationEnvironment: g.shape.ValuesPerApplicationEnvironment(),
		ExpectedValuesPerNamespace:              g.shape.ValuesPerNamespace(),
		ExpectedLogicalKeys:                     g.shape.TotalLogicalKeys(),
	}
}

// ManifestWithFingerprint returns manifest metadata bound to a completed
// content fingerprint.
func (g *Generator) ManifestWithFingerprint(fingerprint string) Manifest {
	manifest := g.Manifest()
	manifest.ContentFingerprint = fingerprint
	return manifest
}

func cloneManifest(manifest Manifest) Manifest {
	manifest.ValueLengths = append([]LengthBucket(nil), manifest.ValueLengths...)
	manifest.KeyLengths = append([]LengthBucket(nil), manifest.KeyLengths...)
	manifest.LocalesInOrder = append([]string(nil), manifest.LocalesInOrder...)
	manifest.LocaleMappings = append([]LocaleMapping(nil), manifest.LocaleMappings...)
	for i, mapping := range manifest.LocaleMappings {
		if mapping.GoogleTranslateCode != nil {
			code := *mapping.GoogleTranslateCode
			manifest.LocaleMappings[i].GoogleTranslateCode = &code
		}
	}
	return manifest
}

// Validate is a package-level convenience wrapper around NewGenerator and
// Generator.Validate.
func Validate(ctx context.Context, shape Shape, seed string) (ValidationSummary, error) {
	g, err := NewGenerator(shape, seed)
	if err != nil {
		return ValidationSummary{}, err
	}
	return g.Validate(ctx)
}

// Validate streams and checks the complete generated dataset. Validation
// findings are reported in the summary rather than returned as operational
// errors; context cancellation, invalid configuration, and nil receivers are
// returned as errors. A canceled call returns a partial summary with
// Complete=false and no content fingerprint.
//
// The validator retains only fixed-scope counts, exact-length histograms, one
// namespace's environment-stability slice, and one application's logical-key
// set. It never retains the value dataset; reference key memory is bounded by
// 10,000 logical keys rather than 20,000,000 values.
func (g *Generator) Validate(ctx context.Context) (ValidationSummary, error) {
	if g == nil {
		return ValidationSummary{}, errors.New("dataset: nil Generator")
	}
	summary := ValidationSummary{Manifest: g.Manifest()}
	if ctx == nil {
		return summary, errors.New("dataset: nil context")
	}
	if err := ctx.Err(); err != nil {
		return summary, err
	}

	summary.PerApplicationEnvironment = make([]ScopeCount, 0, g.shape.Applications*g.shape.Environments)
	for application := 0; application < g.shape.Applications; application++ {
		for environment := 0; environment < g.shape.Environments; environment++ {
			summary.PerApplicationEnvironment = append(summary.PerApplicationEnvironment, ScopeCount{
				Application: g.shape.ApplicationSlug(application), Environment: g.shape.EnvironmentSlug(environment),
				ExpectedValues: g.shape.ValuesPerApplicationEnvironment(), ExpectedKeys: g.shape.KeysPerApplicationEnvironment(),
			})
		}
	}
	summary.PerNamespace = make([]ScopeCount, 0, g.shape.Applications*g.shape.Environments*g.shape.Namespaces)
	for application := 0; application < g.shape.Applications; application++ {
		for environment := 0; environment < g.shape.Environments; environment++ {
			for namespace := 0; namespace < g.shape.Namespaces; namespace++ {
				summary.PerNamespace = append(summary.PerNamespace, ScopeCount{
					Application: g.shape.ApplicationSlug(application), Environment: g.shape.EnvironmentSlug(environment), Namespace: g.shape.NamespaceSlug(namespace),
					ExpectedValues: g.shape.ValuesPerNamespace(), ExpectedKeys: int64(g.shape.KeysPerNamespace),
				})
			}
		}
	}

	valueHistogram := newHistogramAccumulator("bytes")
	keyHistogram := newHistogramAccumulator("characters")
	fingerprint := newFingerprintState(g)
	recordFingerprint := newRecordFingerprintState(g)
	expectedKeys := make([]string, g.shape.KeysPerNamespace)

	for application := 0; application < g.shape.Applications; application++ {
		seenKeys := make(map[string]struct{})
		for namespace := 0; namespace < g.shape.Namespaces; namespace++ {
			for i := range expectedKeys {
				expectedKeys[i] = ""
			}
			for environment := 0; environment < g.shape.Environments; environment++ {
				applicationEnvironmentIndex := application*g.shape.Environments + environment
				namespaceIndex := (application*g.shape.Environments+environment)*g.shape.Namespaces + namespace
				for keyIndex := 0; keyIndex < g.shape.KeysPerNamespace; keyIndex++ {
					if err := ctx.Err(); err != nil {
						return summary, err
					}
					key := g.keyAt(application, namespace, keyIndex)
					if environment == 0 {
						summary.LogicalKeys++
						keyHistogram.add(len(key))
						if err := ValidateKey(key); err != nil {
							summary.InvalidKeys++
						}
						ordinal, ordinalErr := LogicalKeyOrdinal(namespace, keyIndex)
						if ordinalErr != nil {
							return summary, ordinalErr
						}
						suffix := "k" + strconv.FormatInt(int64(ordinal), 36)
						if !strings.HasSuffix(key, suffix) {
							summary.InvalidKeySuffixes++
						}
						if _, exists := seenKeys[key]; exists {
							summary.DuplicateKeys++
						} else {
							seenKeys[key] = struct{}{}
							summary.UniqueKeys++
						}
						expectedKeys[keyIndex] = key
					} else if key != expectedKeys[keyIndex] {
						summary.UnstableKeys++
					}

					summary.PerApplicationEnvironment[applicationEnvironmentIndex].Keys++
					summary.PerNamespace[namespaceIndex].Keys++
					for locale := 0; locale < g.shape.Locales; locale++ {
						if err := ctx.Err(); err != nil {
							return summary, err
						}
						value := g.valueAt(application, environment, namespace, keyIndex, locale, key)
						summary.TotalValues++
						summary.PerApplicationEnvironment[applicationEnvironmentIndex].Values++
						summary.PerNamespace[namespaceIndex].Values++
						if value.Present {
							summary.PresentValues++
							valueHistogram.add(len(value.Value))
							if value.Value != "" {
								summary.NonEmptyValues++
							} else {
								summary.EmptyValues++
							}
						} else {
							summary.MissingValues++
						}
						if value.Revision == InitialValueRevision {
							summary.InitialRevisionValues++
						} else {
							summary.InvalidRevisionValues++
						}
						if !utf8.ValidString(value.Value) {
							summary.InvalidUTF8Values++
						}
						fingerprint.add(value)
						recordFingerprint.add(value)
					}
				}
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return summary, err
	}
	summary.ValueByteSizeHistogram = valueHistogram.finish()
	summary.KeyLengthHistogram = keyHistogram.finish()
	summary.ContentFingerprint = fingerprint.sum()
	summary.RecordFingerprint = recordFingerprint.sum()
	summary.Complete = true
	summary.AllPresent = summary.TotalValues == g.shape.TotalValues() &&
		summary.PresentValues == summary.TotalValues && summary.MissingValues == 0
	summary.AllNonEmpty = summary.TotalValues == g.shape.TotalValues() &&
		summary.NonEmptyValues == summary.TotalValues && summary.EmptyValues == 0
	summary.AllInitialRevision = summary.TotalValues == g.shape.TotalValues() &&
		summary.InitialRevisionValues == summary.TotalValues && summary.InvalidRevisionValues == 0
	summary.Valid = summary.AllPresent && summary.AllNonEmpty && summary.AllInitialRevision &&
		summary.TotalValues == summary.ExpectedTotalValues &&
		summary.LogicalKeys == summary.ExpectedLogicalKeys &&
		summary.UniqueKeys == summary.LogicalKeys &&
		summary.InvalidKeys == 0 && summary.InvalidKeySuffixes == 0 && summary.DuplicateKeys == 0 &&
		summary.UnstableKeys == 0 && summary.InvalidUTF8Values == 0 &&
		scopeCountsValid(summary.PerApplicationEnvironment) && scopeCountsValid(summary.PerNamespace)
	return summary, nil
}

func scopeCountsValid(counts []ScopeCount) bool {
	for _, count := range counts {
		if count.Values != count.ExpectedValues || count.Keys != count.ExpectedKeys {
			return false
		}
	}
	return true
}
