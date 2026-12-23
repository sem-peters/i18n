package dataset

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

const normativeOperationOrderSHA256 = "2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc"

type valueGoldenVector struct {
	bucket       int
	application  int
	environment  int
	namespace    int
	keyIndex     int
	localeIndex  int
	digestInput  string
	digestSHA256 string
	expected     string
}

type keyGoldenVector struct {
	bucket       int
	application  int
	namespace    int
	keyIndex     int
	digestInput  string
	digestSHA256 string
	expected     string
}

var independentValueVectors = []valueGoldenVector{
	{bucket: 0, application: 0, environment: 0, namespace: 0, keyIndex: 0, localeIndex: 0, digestInput: "i18n-reference-v1|2026-12-21|0x5eedc0de|app=00|env=0|ns=000|key=000|locale=00", digestSHA256: "1645775a2e6e082f389319831b7ad6a0aae7b3ecc1ca2ffdae473f968f2ccfd9", expected: "vwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefg"},
	{bucket: 1, application: 0, environment: 0, namespace: 0, keyIndex: 0, localeIndex: 13, digestInput: "i18n-reference-v1|2026-12-21|0x5eedc0de|app=00|env=0|ns=000|key=000|locale=13", digestSHA256: "4beea127f32128506ba03f10213626a5615c7da9ef6fa969100c95b90b62e2f1", expected: "NOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}"},
	{bucket: 2, application: 0, environment: 0, namespace: 0, keyIndex: 0, localeIndex: 2, digestInput: "i18n-reference-v1|2026-12-21|0x5eedc0de|app=00|env=0|ns=000|key=000|locale=02", digestSHA256: "b93ec2aee3437659c224fe9845e1471dbe30affb9877b594bc955e63aa8b1061", expected: "KLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvw"},
	{bucket: 3, application: 0, environment: 0, namespace: 0, keyIndex: 1, localeIndex: 10, digestInput: "i18n-reference-v1|2026-12-21|0x5eedc0de|app=00|env=0|ns=000|key=001|locale=10", digestSHA256: "60a4d495603433aa81fa5886a0990b7cce070db3e09190f02dcfd80c489a3c96", expected: "lmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._"},
	{bucket: 4, application: 0, environment: 0, namespace: 0, keyIndex: 4, localeIndex: 14, digestInput: "i18n-reference-v1|2026-12-21|0x5eedc0de|app=00|env=0|ns=000|key=004|locale=14", digestSHA256: "c79aa0e3dcb3b4928d870b3fb78d7b42fe50eb0ea938a70b8f79320f615f9d4f", expected: "uvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-ab"},
}

var independentKeyVectors = []keyGoldenVector{
	{bucket: 0, application: 0, namespace: 0, keyIndex: 1, digestInput: "i18n-reference-v1|2026-12-21|0x5eedc0de|key|app=00|ns=000|key=001", digestSHA256: "004982ec0366c897e06fc13e34e63d9a3070956e3402d90558464c949346dd9f", expected: "BCDEFGk1"},
	{bucket: 1, application: 0, namespace: 0, keyIndex: 0, digestInput: "i18n-reference-v1|2026-12-21|0x5eedc0de|key|app=00|ns=000|key=000", digestSHA256: "38ac4e994dd8b87c69470f0fad27e909d81018364bea44dfb3865632907f7039", expected: "abcdefghijklmnopqrstuvk0"},
	{bucket: 2, application: 0, namespace: 0, keyIndex: 2, digestInput: "i18n-reference-v1|2026-12-21|0x5eedc0de|key|app=00|ns=000|key=002", digestSHA256: "1af93d905a5f00b15f96f4c9ede5b50b92719956553e08a3df95cc0b17e7895c", expected: "123456789abcdefghijklmnopqrstuk2"},
	{bucket: 3, application: 0, namespace: 0, keyIndex: 77, digestInput: "i18n-reference-v1|2026-12-21|0x5eedc0de|key|app=00|ns=000|key=077", digestSHA256: "03a43d3cc601696bb093c218614761d906cfde5ac1cd24c9b7b6a04063dd9edd", expected: "TUVWXYZ0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789abcdefghijklmk25"},
}

func TestADR0015IndependentValueGoldenVectors(t *testing.T) {
	generator, err := NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	for _, vector := range independentValueVectors {
		input, err := generator.ValueDigestInput(vector.application, vector.environment, vector.namespace, vector.keyIndex, vector.localeIndex)
		if err != nil {
			t.Fatal(err)
		}
		if input != vector.digestInput {
			t.Errorf("bucket %d digest input = %q, want %q", vector.bucket, input, vector.digestInput)
		}
		digest := sha256.Sum256([]byte(input))
		if hex.EncodeToString(digest[:]) != vector.digestSHA256 {
			t.Errorf("bucket %d digest = %x, want %s", vector.bucket, digest, vector.digestSHA256)
		}
		value, err := generator.ValueAt(vector.application, vector.environment, vector.namespace, vector.keyIndex, vector.localeIndex)
		if err != nil {
			t.Fatal(err)
		}
		if value.Value != vector.expected || len(value.Value) != len(vector.expected) {
			t.Errorf("bucket %d value bytes differ (got length %d, want length %d): got %q, want %q", vector.bucket, len(value.Value), len(vector.expected), value.Value, vector.expected)
		}
		if value.Revision != InitialValueRevision || !value.Present || value.Value == "" {
			t.Errorf("bucket %d presence/revision = %+v", vector.bucket, value)
		}
	}
}

func TestADR0015IndependentKeyGoldenVectors(t *testing.T) {
	generator, err := NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	for _, vector := range independentKeyVectors {
		input, err := generator.KeyDigestInput(vector.application, vector.namespace, vector.keyIndex)
		if err != nil {
			t.Fatal(err)
		}
		if input != vector.digestInput {
			t.Errorf("bucket %d digest input = %q, want %q", vector.bucket, input, vector.digestInput)
		}
		digest := sha256.Sum256([]byte(input))
		if hex.EncodeToString(digest[:]) != vector.digestSHA256 {
			t.Errorf("bucket %d digest = %x, want %s", vector.bucket, digest, vector.digestSHA256)
		}
		key, err := generator.KeyAt(vector.application, vector.namespace, vector.keyIndex)
		if err != nil {
			t.Fatal(err)
		}
		if key != vector.expected || len(key) != len(vector.expected) || !ValidKey(key) {
			t.Errorf("bucket %d key = %q, want %q", vector.bucket, key, vector.expected)
		}
	}
}

func TestHistogramActualLengthPercentiles(t *testing.T) {
	histogram := newHistogramAccumulator("characters")
	for _, length := range []int{8, 8, 9, 10, 16, 32, 64, 96} {
		histogram.add(length)
	}
	got := histogram.finish()
	if got.Min != 8 || got.Max != 96 || got.Mean != 30.375 || got.P50 != 10 || got.P95 != 96 || got.P99 != 96 {
		t.Fatalf("histogram summaries = %+v", got)
	}
	for _, test := range []struct {
		count      int64
		percentile int64
		want       int64
	}{{1, 95, 1}, {10, 95, 10}, {100, 95, 95}, {101, 95, 96}, {20000000, 95, 19000000}} {
		if got := nearestRank(test.count, test.percentile); got != test.want {
			t.Errorf("nearestRank(%d,%d) = %d, want %d", test.count, test.percentile, got, test.want)
		}
	}
}

type benchmarkProfileDocument struct {
	SchemaVersion  int    `json:"schemaVersion"`
	Kind           string `json:"kind"`
	ProfileVersion string `json:"profileVersion"`
	Seed           string `json:"seed"`
	Shape          struct {
		Applications                                int  `json:"applications"`
		EnvironmentsPerApplication                  int  `json:"environmentsPerApplication"`
		NamespacesPerApplication                    int  `json:"namespacesPerApplication"`
		KeysPerNamespacePerEnvironment              int  `json:"keysPerNamespacePerEnvironment"`
		LocalesPerApplication                       int  `json:"localesPerApplication"`
		LogicalKeysPerApplicationAcrossEnvironments int  `json:"logicalKeysPerApplicationAcrossEnvironments"`
		ValuesPerEnvironment                        int  `json:"valuesPerEnvironment"`
		ValuesTotal                                 int  `json:"valuesTotal"`
		ValuesPerNamespaceRead                      int  `json:"valuesPerNamespaceRead"`
		AllValuesPresentAndNonEmpty                 bool `json:"allValuesPresentAndNonEmpty"`
	} `json:"shape"`
	Naming struct {
		ApplicationPattern        string   `json:"applicationPattern"`
		ApplicationRange          []int    `json:"applicationRange"`
		EnvironmentsInOrder       []string `json:"environmentsInOrder"`
		NamespacePattern          string   `json:"namespacePattern"`
		NamespaceRange            []int    `json:"namespaceRange"`
		KeyIndexRangePerNamespace []int    `json:"keyIndexRangePerNamespace"`
	} `json:"naming"`
	LocalesInOrder    []string `json:"localesInOrder"`
	SourceLocale      string   `json:"sourceLocale"`
	TargetLocaleCount int      `json:"targetLocaleCount"`
	Generator         struct {
		Hash                 string `json:"hash"`
		IntegerByteOrder     string `json:"integerByteOrder"`
		ValueDigestInput     string `json:"valueDigestInput"`
		KeyDigestInput       string `json:"keyDigestInput"`
		LogicalKeyOrdinal    string `json:"logicalKeyOrdinal"`
		InitialValueRevision string `json:"initialValueRevision"`
		ValueAlphabet        string `json:"valueAlphabet"`
		KeyPrefixAlphabet    string `json:"keyPrefixAlphabet"`
	} `json:"generator"`
	SustainedLoad struct {
		Superblock    benchmarkSuperblockDocument    `json:"superblock"`
		OfferedTotals benchmarkOfferedTotalsDocument `json:"offeredTotals"`
	} `json:"sustainedLoad"`
	ValueLengthDistribution []LengthBucket `json:"valueLengthDistribution"`
	KeyLengthDistribution   []LengthBucket `json:"keyLengthDistribution"`
}

type benchmarkSuperblockDocument struct {
	RequestCount                  int                        `json:"requestCount"`
	SubjectCount                  int                        `json:"subjectCount"`
	RequestsPerSubject            int                        `json:"requestsPerSubject"`
	NormativeFirst1000            benchmarkFirst1000Document `json:"normativeFirst1000"`
	TotalsPerSuperblock           map[string]int             `json:"totalsPerSuperblock"`
	TotalsPerSubjectPerSuperblock map[string]int             `json:"totalsPerSubjectPerSuperblock"`
}

type benchmarkFirst1000Document struct {
	LineCount int    `json:"lineCount"`
	ByteCount int    `json:"byteCount"`
	SHA256    string `json:"sha256"`
}

type benchmarkOfferedTotalsDocument struct {
	SuperblockCount         int                      `json:"superblockCount"`
	TotalRequests           int                      `json:"totalRequests"`
	TotalRequestsPerSubject int                      `json:"totalRequestsPerSubject"`
	CanonicalNamespaceReads benchmarkTotalPerSubject `json:"canonicalNamespaceReads"`
	MetadataReads           benchmarkTotalPerSubject `json:"metadataReads"`
	SingleValueWrites       benchmarkTotalPerSubject `json:"singleValueWrites"`
}

type benchmarkTotalPerSubject struct {
	Total      int `json:"total"`
	PerSubject int `json:"perSubject"`
}

func TestCrossArtifactBenchmarkProfileCompatibility(t *testing.T) {
	profilePath := "../../docs/contract/benchmark-profile-v1.json"
	contents, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(contents)
	if hex.EncodeToString(digest[:]) != ProfileSHA256 {
		t.Fatalf("profile SHA-256 = %x, want %s", digest, ProfileSHA256)
	}
	var document benchmarkProfileDocument
	if err := json.Unmarshal(contents, &document); err != nil {
		t.Fatal(err)
	}
	profile := DefaultProfile()
	if document.SchemaVersion != profile.SchemaVersion || document.Kind != profile.Kind || document.ProfileVersion != profile.ProfileVersion || document.Seed != DefaultSeed {
		t.Fatalf("profile identity = %+v, generator = %+v", document, profile)
	}
	if document.Shape.Applications != ReferenceApplications || document.Shape.EnvironmentsPerApplication != ReferenceEnvironments ||
		document.Shape.NamespacesPerApplication != ReferenceNamespaces || document.Shape.KeysPerNamespacePerEnvironment != ReferenceKeysPerNamespace ||
		document.Shape.LocalesPerApplication != ReferenceLocales || document.Shape.ValuesTotal != 20000000 ||
		document.Shape.ValuesPerEnvironment != 200000 || document.Shape.ValuesPerNamespaceRead != 4000 ||
		document.Shape.LogicalKeysPerApplicationAcrossEnvironments != 10000 || !document.Shape.AllValuesPresentAndNonEmpty {
		t.Fatalf("profile shape = %+v", document.Shape)
	}
	if document.Naming.ApplicationPattern != "app%02d" || !reflect.DeepEqual(document.Naming.ApplicationRange, []int{0, 24}) ||
		!reflect.DeepEqual(document.Naming.EnvironmentsInOrder, EnvironmentCatalog()) || document.Naming.NamespacePattern != "ns%03d" ||
		!reflect.DeepEqual(document.Naming.NamespaceRange, []int{0, 49}) || !reflect.DeepEqual(document.Naming.KeyIndexRangePerNamespace, []int{0, 199}) {
		t.Fatalf("profile naming = %+v", document.Naming)
	}
	if !reflect.DeepEqual(document.LocalesInOrder, LocaleCatalog()) || document.SourceLocale != SourceLocale || document.TargetLocaleCount != TargetLocaleCount {
		t.Fatalf("profile locales = %v source=%q targets=%d", document.LocalesInOrder, document.SourceLocale, document.TargetLocaleCount)
	}
	if document.Generator.Hash != "sha256" || document.Generator.IntegerByteOrder != "big-endian" ||
		document.Generator.ValueDigestInput != "<seed>|app=<app:02d>|env=<environmentIndex:01d>|ns=<namespaceIndex:03d>|key=<keyIndex:03d>|locale=<localeIndex:02d>" ||
		document.Generator.KeyDigestInput != "<seed>|key|app=<app:02d>|ns=<namespaceIndex:03d>|key=<keyIndex:03d>" ||
		document.Generator.LogicalKeyOrdinal != "namespaceIndex * 200 + keyIndex" || document.Generator.InitialValueRevision != InitialValueRevision ||
		document.Generator.ValueAlphabet != ValueAlphabet || document.Generator.KeyPrefixAlphabet != KeyPrefixAlphabet {
		t.Fatalf("profile generator = %+v", document.Generator)
	}
	if !reflect.DeepEqual(document.ValueLengthDistribution, ValueLengthDistribution()) || !reflect.DeepEqual(document.KeyLengthDistribution, KeyLengthDistribution()) {
		t.Fatalf("profile distributions differ: value=%+v key=%+v", document.ValueLengthDistribution, document.KeyLengthDistribution)
	}

	generator, err := NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	manifest := generator.Manifest()
	if manifest.ProfileSource != ProfileSource || manifest.ProfileSHA256 != ProfileSHA256 || manifest.Seed != DefaultSeed || manifest.SeedHex != generator.SeedHex() {
		t.Fatalf("manifest identity = %+v", manifest)
	}
	if manifest.SeedHex != "0x"+hex.EncodeToString([]byte(DefaultSeed)) {
		t.Fatalf("SeedHex = %q, want complete UTF-8 seed hex", manifest.SeedHex)
	}
	var summary ValidationSummary
	summary.Seed = manifest.Seed
	summary.SeedHex = manifest.SeedHex
	if summary.Seed != DefaultSeed || summary.SeedHex != generator.SeedHex() {
		t.Fatalf("ValidationSummary string-seed fields = %+v", summary)
	}
}

func TestCrossArtifactOperationOrderAndArithmetic(t *testing.T) {
	contents, err := os.ReadFile("../../docs/contract/benchmark-profile-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var document benchmarkProfileDocument
	if err := json.Unmarshal(contents, &document); err != nil {
		t.Fatal(err)
	}
	superblock := document.SustainedLoad.Superblock
	if superblock.RequestCount != 1000 || superblock.SubjectCount != 10 || superblock.RequestsPerSubject != 100 {
		t.Fatalf("superblock shape = %+v", superblock)
	}
	first := superblock.NormativeFirst1000
	if first.LineCount != 1000 || first.ByteCount != 28430 || first.SHA256 != "sha256:"+normativeOperationOrderSHA256 {
		t.Fatalf("normative first-1000 metadata = %+v", first)
	}
	serialized, perSubject := serializeFirst1000ForTest()
	if len(serialized) != first.ByteCount || strings.Count(string(serialized), "\n") != first.LineCount {
		t.Fatalf("serialized operation order has %d bytes/%d lines", len(serialized), strings.Count(string(serialized), "\n"))
	}
	digest := sha256.Sum256(serialized)
	if hex.EncodeToString(digest[:]) != normativeOperationOrderSHA256 {
		t.Fatalf("operation-order digest = %x, want %s", digest, normativeOperationOrderSHA256)
	}
	lines := strings.Split(string(serialized), "\n")
	if lines[0] != "0,0,canonicalNamespaceRead" || lines[950] != "950,0,metadataRead" || lines[999] != "999,9,singleValueWrite" {
		t.Fatalf("operation-order boundaries = %q / %q / %q", lines[0], lines[950], lines[999])
	}
	totals := [3]int{}
	for subject, counts := range perSubject {
		if counts != [3]int{95, 4, 1} {
			t.Errorf("subject %d operation counts = %v, want [95 4 1]", subject, counts)
		}
		for i, count := range counts {
			totals[i] += count
		}
	}
	if totals != [3]int{950, 40, 10} {
		t.Fatalf("superblock totals = %v, want [950 40 10]", totals)
	}
	if superblock.TotalsPerSuperblock["canonicalNamespaceReads"] != 950 || superblock.TotalsPerSuperblock["metadataReads"] != 40 || superblock.TotalsPerSuperblock["singleValueWrites"] != 10 ||
		superblock.TotalsPerSubjectPerSuperblock["canonicalNamespaceReads"] != 95 || superblock.TotalsPerSubjectPerSuperblock["metadataReads"] != 4 || superblock.TotalsPerSubjectPerSuperblock["singleValueWrites"] != 1 {
		t.Fatalf("published superblock totals = %+v / %+v", superblock.TotalsPerSuperblock, superblock.TotalsPerSubjectPerSuperblock)
	}
	offered := document.SustainedLoad.OfferedTotals
	if offered.SuperblockCount != 3600 || offered.TotalRequests != 3600000 || offered.TotalRequestsPerSubject != 360000 ||
		offered.CanonicalNamespaceReads != (benchmarkTotalPerSubject{Total: 3420000, PerSubject: 342000}) ||
		offered.MetadataReads != (benchmarkTotalPerSubject{Total: 144000, PerSubject: 14400}) ||
		offered.SingleValueWrites != (benchmarkTotalPerSubject{Total: 36000, PerSubject: 3600}) {
		t.Fatalf("offered totals = %+v", offered)
	}
}

func serializeFirst1000ForTest() ([]byte, [10][3]int) {
	var output strings.Builder
	var perSubject [10][3]int
	for subjectRequestOrdinal := 0; subjectRequestOrdinal < 100; subjectRequestOrdinal++ {
		for subject := 0; subject < 10; subject++ {
			globalOrdinal := subjectRequestOrdinal*10 + subject
			operation := "canonicalNamespaceRead"
			operationIndex := 0
			if subjectRequestOrdinal >= 95 && subjectRequestOrdinal <= 98 {
				operation = "metadataRead"
				operationIndex = 1
			} else if subjectRequestOrdinal == 99 {
				operation = "singleValueWrite"
				operationIndex = 2
			}
			_, _ = fmt.Fprintf(&output, "%d,%d,%s\n", globalOrdinal, subject, operation)
			perSubject[subject][operationIndex]++
		}
	}
	return []byte(output.String()), perSubject
}

func TestCrossArtifactLanguageCatalogCompatibility(t *testing.T) {
	path := "../../docs/contract/language-catalog-v1.json"
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(contents)
	if hex.EncodeToString(digest[:]) != LanguageCatalogSHA256 {
		t.Fatalf("catalog SHA-256 = %x, want %s", digest, LanguageCatalogSHA256)
	}
	var document struct {
		CatalogVersion string          `json:"catalogVersion"`
		Languages      []LocaleMapping `json:"languages"`
	}
	if err := json.Unmarshal(contents, &document); err != nil {
		t.Fatal(err)
	}
	if document.CatalogVersion != "2026-12-21" {
		t.Fatalf("catalog version = %q, want unchanged catalog version 2026-12-21", document.CatalogVersion)
	}
	byLocale := make(map[string]LocaleMapping, len(document.Languages))
	for _, mapping := range document.Languages {
		byLocale[mapping.Locale] = mapping
	}
	for _, wanted := range BenchmarkLocaleMappings() {
		actual, ok := byLocale[wanted.Locale]
		if !ok || actual.DisplayName != wanted.DisplayName || actual.GoogleTranslateCode == nil || wanted.GoogleTranslateCode == nil || *actual.GoogleTranslateCode != *wanted.GoogleTranslateCode {
			t.Errorf("locale %q mapping = %+v, want %+v", wanted.Locale, actual, wanted)
		}
		code, ok := GoogleTranslateCode(wanted.Locale)
		if !ok || code != *wanted.GoogleTranslateCode {
			t.Errorf("GoogleTranslateCode(%q) = %q/%t", wanted.Locale, code, ok)
		}
	}
}

func TestBenchmarkJSONFormatIsNotProductCJSONv1(t *testing.T) {
	generator, err := NewDefaultGenerator()
	if err != nil {
		t.Fatal(err)
	}
	view, err := generator.Namespace(0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := view.JSON(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(payload, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope["format"] != BenchmarkJSONFormat || envelope["compliance"] != BenchmarkJSONCompliance || envelope["product_canonical_json"] != false || envelope["cjson_v1_compliant"] != false {
		t.Fatalf("benchmark JSON compliance labels = %+v", envelope)
	}
}
