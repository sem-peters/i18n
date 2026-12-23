package dataset

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"sort"
	"strconv"
)

const (
	// GeneratorSchemaVersion versions the benchmark generator, derivations,
	// slugs, distributions, fingerprint, and manifest contract.
	GeneratorSchemaVersion = "i18n.benchmark.dataset/v2"
	// SchemaVersion is retained as the concise name for GeneratorSchemaVersion.
	SchemaVersion = GeneratorSchemaVersion
	// NamespaceJSONSchemaVersion versions the benchmark-owned deterministic
	// namespace JSON envelope. It is not CJSONv1 or a product API schema.
	NamespaceJSONSchemaVersion = "i18n.benchmark.dataset.namespace-json/v2"

	// ProfileKind, ProfileSchemaVersion, and ProfileVersion identify the
	// normative docs/contract/benchmark-profile-v1.json profile.
	ProfileKind           = "benchmark-profile"
	ProfileSchemaVersion  = 1
	ProfileVersion        = "2026-12-22"
	ProfileSource         = "docs/contract/benchmark-profile-v1.json"
	ProfileSHA256         = "1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34"
	LanguageCatalogSource = "docs/contract/language-catalog-v1.json"
	LanguageCatalogSHA256 = "94d8f1fa9444f73525341ee36821a7109513dc36632b59cdadc8d785ce4bdf7f"

	// DefaultSeed is the complete normative seed string, not a numeric seed.
	DefaultSeed = "i18n-reference-v1|2026-12-21|0x5eedc0de"
	// InitialValueRevision is the revision of every generated value.
	InitialValueRevision = "1"

	// ValueAlphabet and KeyPrefixAlphabet are the exact ADR-0015 alphabets.
	ValueAlphabet     = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-"
	KeyPrefixAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

	// BenchmarkJSONFormat and BenchmarkJSONCompliance explicitly prevent the
	// deterministic benchmark encoding from being mistaken for product CJSONv1.
	BenchmarkJSONFormat     = "benchmark-json"
	BenchmarkJSONCompliance = "not-cjsonv1-not-product-canonical"
)

var (
	// ErrInvalidIndex identifies an out-of-range random-access coordinate.
	ErrInvalidIndex = errors.New("dataset: index out of range")
	// ErrNotFound identifies a slug that is not present in the shape.
	ErrNotFound = errors.New("dataset: slug not found")
)

// ProfileMetadata carries the normative profile identity separately from the
// bumped generator schema version.
type ProfileMetadata struct {
	Kind           string `json:"kind"`
	SchemaVersion  int    `json:"schemaVersion"`
	ProfileVersion string `json:"profileVersion"`
}

// DefaultProfile returns the normative benchmark profile identity.
func DefaultProfile() ProfileMetadata {
	return ProfileMetadata{
		Kind: ProfileKind, SchemaVersion: ProfileSchemaVersion, ProfileVersion: ProfileVersion,
	}
}

// Config configures a Generator. Seed is the complete seed string and must not
// be empty. The normative distributions are fixed by GeneratorSchemaVersion;
// custom weighted-distribution configuration is deliberately not supported.
type Config struct {
	Shape Shape
	Seed  string
}

// DefaultConfig returns the fixed reference shape and complete published seed.
func DefaultConfig() Config {
	return Config{Shape: ReferenceShape, Seed: DefaultSeed}
}

// SmokeConfig returns a small prefix of the reference catalogs and the same
// complete published seed.
func SmokeConfig() Config {
	return Config{Shape: SmokeShape, Seed: DefaultSeed}
}

// Value is one generated translation value. Present is explicit so a storage
// adapter can preserve missing versus empty semantics; the reference generator
// always sets Present=true, Revision="1", and Value!="".
type Value struct {
	Application string `json:"application"`
	Environment string `json:"environment"`
	Namespace   string `json:"namespace"`
	Key         string `json:"key"`
	Locale      string `json:"locale"`
	Present     bool   `json:"present"`
	Revision    string `json:"revision"`
	Value       string `json:"value"`
}

// Translation is an alias useful to storage loaders that use domain terminology.
type Translation = Value

// Sink is the streaming boundary for a storage loader. Implementations should
// not retain Value strings if they require bounded memory.
type Sink interface {
	WriteValue(context.Context, Value) error
}

// SinkFunc adapts a function to Sink.
type SinkFunc func(context.Context, Value) error

// WriteValue calls f(ctx, value).
func (f SinkFunc) WriteValue(ctx context.Context, value Value) error {
	if f == nil {
		return errors.New("dataset: nil SinkFunc")
	}
	return f(ctx, value)
}

// Callback is a callback-based alternative to Sink. The generator owns context
// cancellation checks; the callback can return an error to stop iteration.
type Callback func(Value) error

// ValueCallback is a context-aware callback alternative to Sink.
type ValueCallback func(context.Context, Value) error

// Generator is an immutable deterministic dataset generator. Its accessors
// return copies of mutable metadata.
type Generator struct {
	shape        Shape
	seed         string
	valueBuckets []LengthBucket
	keyBuckets   []LengthBucket
}

// New constructs a generator from config. A zero Shape or empty seed is
// rejected; use DefaultConfig or SmokeConfig for a ready-made configuration.
func New(config Config) (*Generator, error) {
	if err := config.Shape.Validate(); err != nil {
		return nil, err
	}
	if config.Seed == "" {
		return nil, errors.New("dataset: seed string must not be empty")
	}
	valueBuckets := ValueLengthDistribution()
	keyBuckets := KeyLengthDistribution()
	maxOrdinal, err := LogicalKeyOrdinal(config.Shape.Namespaces-1, config.Shape.KeysPerNamespace-1)
	if err != nil {
		return nil, fmt.Errorf("dataset: logical key ordinal overflow: %w", err)
	}
	maxSuffixLength := 1 + len(strconv.FormatInt(int64(maxOrdinal), 36))
	shortestKey := keyBuckets[0].LengthMin
	if maxSuffixLength > shortestKey {
		return nil, fmt.Errorf("dataset: key suffix length %d exceeds shortest normative key length %d", maxSuffixLength, shortestKey)
	}
	return &Generator{
		shape: config.Shape, seed: config.Seed,
		valueBuckets: valueBuckets, keyBuckets: keyBuckets,
	}, nil
}

// NewGenerator constructs a generator with the normative distributions.
func NewGenerator(shape Shape, seed string) (*Generator, error) {
	return New(Config{Shape: shape, Seed: seed})
}

// NewDefaultGenerator constructs the fixed reference generator with DefaultSeed.
func NewDefaultGenerator() (*Generator, error) {
	return New(DefaultConfig())
}

// NewSmokeGenerator constructs the small smoke generator with DefaultSeed.
func NewSmokeGenerator() (*Generator, error) {
	return New(SmokeConfig())
}

// Shape returns the generator's shape.
func (g *Generator) Shape() Shape {
	if g == nil {
		return Shape{}
	}
	return g.shape
}

// Seed returns the complete generator seed string.
func (g *Generator) Seed() string {
	if g == nil {
		return ""
	}
	return g.seed
}

// SeedHex returns 0x followed by the hexadecimal encoding of the complete
// UTF-8 seed string. It is an additive compatibility representation, not the
// old numeric seed and not merely the seed's hexadecimal suffix.
func (g *Generator) SeedHex() string {
	if g == nil {
		return ""
	}
	return "0x" + hex.EncodeToString([]byte(g.seed))
}

// Profile returns the normative profile identity.
func (g *Generator) Profile() ProfileMetadata {
	return DefaultProfile()
}

// ValueLengthDistribution returns a copy of the normative value descriptors.
func (g *Generator) ValueLengthDistribution() []LengthBucket {
	if g == nil {
		return nil
	}
	return append([]LengthBucket(nil), g.valueBuckets...)
}

// KeyLengthDistribution returns a copy of the normative key descriptors.
func (g *Generator) KeyLengthDistribution() []LengthBucket {
	if g == nil {
		return nil
	}
	return append([]LengthBucket(nil), g.keyBuckets...)
}

// Generate is a package-level convenience wrapper around NewGenerator and
// Generator.Stream.
func Generate(ctx context.Context, shape Shape, seed string, sink Sink) error {
	g, err := NewGenerator(shape, seed)
	if err != nil {
		return err
	}
	return g.Stream(ctx, sink)
}

// Stream emits every value in application, namespace, environment, key-index,
// locale-index order. It does not build a dataset-sized slice.
func (g *Generator) Stream(ctx context.Context, sink Sink) error {
	if g == nil {
		return errors.New("dataset: nil Generator")
	}
	if sink == nil {
		return errors.New("dataset: nil Sink")
	}
	return g.stream(ctx, func(value Value) error {
		return sink.WriteValue(ctx, value)
	})
}

// ForEach emits every value to callback. It is equivalent to Stream with a
// SinkFunc, but does not require a context-aware callback.
func (g *Generator) ForEach(ctx context.Context, callback Callback) error {
	if callback == nil {
		return errors.New("dataset: nil Callback")
	}
	return g.Stream(ctx, SinkFunc(func(_ context.Context, value Value) error {
		return callback(value)
	}))
}

// ForEachContext emits every value to a context-aware callback.
func (g *Generator) ForEachContext(ctx context.Context, callback ValueCallback) error {
	if callback == nil {
		return errors.New("dataset: nil ValueCallback")
	}
	return g.Stream(ctx, SinkFunc(callback))
}

func (g *Generator) stream(ctx context.Context, emit func(Value) error) error {
	if ctx == nil {
		return errors.New("dataset: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for application := 0; application < g.shape.Applications; application++ {
		for namespace := 0; namespace < g.shape.Namespaces; namespace++ {
			for environment := 0; environment < g.shape.Environments; environment++ {
				for keyIndex := 0; keyIndex < g.shape.KeysPerNamespace; keyIndex++ {
					key := g.keyAt(application, namespace, keyIndex)
					for locale := 0; locale < g.shape.Locales; locale++ {
						if err := ctx.Err(); err != nil {
							return err
						}
						value := g.valueAt(application, environment, namespace, keyIndex, locale, key)
						if err := emit(value); err != nil {
							return err
						}
						if err := ctx.Err(); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	return nil
}

// LogicalKeyOrdinal returns namespaceIndex*200+keyIndex using the normative
// fixed radix, including for custom shapes.
func LogicalKeyOrdinal(namespaceIndex, keyIndex int) (int, error) {
	if namespaceIndex < 0 || keyIndex < 0 {
		return 0, fmt.Errorf("negative namespace/key index %d/%d", namespaceIndex, keyIndex)
	}
	maxInt := int(^uint(0) >> 1)
	if namespaceIndex > (maxInt-keyIndex)/ReferenceKeysPerNamespace {
		return 0, fmt.Errorf("namespace/key indices %d/%d overflow int", namespaceIndex, keyIndex)
	}
	return namespaceIndex*ReferenceKeysPerNamespace + keyIndex, nil
}

// KeyDigestInput returns the exact UTF-8 string hashed for a logical key.
func (g *Generator) KeyDigestInput(application, namespace, keyIndex int) (string, error) {
	if g == nil {
		return "", errors.New("dataset: nil Generator")
	}
	if err := g.checkKeyIndices(application, namespace, keyIndex); err != nil {
		return "", err
	}
	return g.keyDigestInput(application, namespace, keyIndex), nil
}

func (g *Generator) keyDigestInput(application, namespace, keyIndex int) string {
	return fmt.Sprintf("%s|key|app=%02d|ns=%03d|key=%03d", g.seed, application, namespace, keyIndex)
}

// ValueDigestInput returns the exact UTF-8 string hashed for one value.
func (g *Generator) ValueDigestInput(application, environment, namespace, keyIndex, locale int) (string, error) {
	if g == nil {
		return "", errors.New("dataset: nil Generator")
	}
	if err := g.checkValueIndices(application, environment, namespace, keyIndex, locale); err != nil {
		return "", err
	}
	return g.valueDigestInput(application, environment, namespace, keyIndex, locale), nil
}

func (g *Generator) valueDigestInput(application, environment, namespace, keyIndex, locale int) string {
	return fmt.Sprintf("%s|app=%02d|env=%01d|ns=%03d|key=%03d|locale=%02d",
		g.seed, application, environment, namespace, keyIndex, locale)
}

// KeyAt returns a logical key without an environment coordinate. Consequently
// the same application/namespace/key index has exactly the same key text in all
// environments.
func (g *Generator) KeyAt(application, namespace, keyIndex int) (string, error) {
	if g == nil {
		return "", errors.New("dataset: nil Generator")
	}
	if err := g.checkKeyIndices(application, namespace, keyIndex); err != nil {
		return "", err
	}
	return g.keyAt(application, namespace, keyIndex), nil
}

// ValueAt returns one random-access value. All indices are zero-based.
func (g *Generator) ValueAt(application, environment, namespace, keyIndex, locale int) (Value, error) {
	if g == nil {
		return Value{}, errors.New("dataset: nil Generator")
	}
	if err := g.checkValueIndices(application, environment, namespace, keyIndex, locale); err != nil {
		return Value{}, err
	}
	key := g.keyAt(application, namespace, keyIndex)
	return g.valueAt(application, environment, namespace, keyIndex, locale, key), nil
}

func (g *Generator) keyAt(application, namespace, keyIndex int) string {
	digest := sha256.Sum256([]byte(g.keyDigestInput(application, namespace, keyIndex)))
	length := selectLength(digest[:], g.keyBuckets, 4)
	ordinal, err := LogicalKeyOrdinal(namespace, keyIndex)
	if err != nil {
		panic(fmt.Sprintf("dataset: validated key coordinate has invalid ordinal: %v", err))
	}
	suffix := "k" + strconv.FormatInt(int64(ordinal), 36)
	prefixLength := length - len(suffix)
	if prefixLength < 0 {
		panic("dataset: validated key suffix exceeds selected length")
	}
	result := make([]byte, length)
	start := int(digest[7]) % len(KeyPrefixAlphabet)
	for i := 0; i < prefixLength; i++ {
		result[i] = KeyPrefixAlphabet[(start+i)%len(KeyPrefixAlphabet)]
	}
	copy(result[prefixLength:], suffix)
	return string(result)
}

func (g *Generator) valueAt(application, environment, namespace, keyIndex, locale int, key string) Value {
	value := g.valueTextAt(application, environment, namespace, keyIndex, locale)
	return Value{
		Application: g.shape.ApplicationSlug(application),
		Environment: g.shape.EnvironmentSlug(environment),
		Namespace:   g.shape.NamespaceSlug(namespace),
		Key:         key,
		Locale:      g.shape.LocaleSlug(locale),
		Present:     true,
		Revision:    InitialValueRevision,
		Value:       value,
	}
}

func (g *Generator) valueTextAt(application, environment, namespace, keyIndex, locale int) string {
	digest := sha256.Sum256([]byte(g.valueDigestInput(application, environment, namespace, keyIndex, locale)))
	length := selectLength(digest[:], g.valueBuckets, 0)
	result := make([]byte, length)
	start := int(digest[3]) % len(ValueAlphabet)
	for i := range result {
		result[i] = ValueAlphabet[(start+i)%len(ValueAlphabet)]
	}
	return string(result)
}

func (g *Generator) checkKeyIndices(application, namespace, keyIndex int) error {
	if application < 0 || application >= g.shape.Applications ||
		namespace < 0 || namespace >= g.shape.Namespaces ||
		keyIndex < 0 || keyIndex >= g.shape.KeysPerNamespace {
		return fmt.Errorf("%w: application=%d namespace=%d key=%d", ErrInvalidIndex, application, namespace, keyIndex)
	}
	return nil
}

func (g *Generator) checkValueIndices(application, environment, namespace, keyIndex, locale int) error {
	if err := g.checkKeyIndices(application, namespace, keyIndex); err != nil {
		return err
	}
	if environment < 0 || environment >= g.shape.Environments || locale < 0 || locale >= g.shape.Locales {
		return fmt.Errorf("%w: environment=%d locale=%d", ErrInvalidIndex, environment, locale)
	}
	return nil
}

// NamespaceView addresses one application/environment/namespace without
// scanning other namespaces. Its methods are safe for concurrent use.
type NamespaceView struct {
	generator   *Generator
	application int
	environment int
	namespace   int
}

// Namespace returns a random-access namespace view using zero-based indices.
func (g *Generator) Namespace(application, environment, namespace int) (NamespaceView, error) {
	if g == nil {
		return NamespaceView{}, errors.New("dataset: nil Generator")
	}
	if application < 0 || application >= g.shape.Applications ||
		environment < 0 || environment >= g.shape.Environments ||
		namespace < 0 || namespace >= g.shape.Namespaces {
		return NamespaceView{}, fmt.Errorf("%w: application=%d environment=%d namespace=%d", ErrInvalidIndex, application, environment, namespace)
	}
	return NamespaceView{generator: g, application: application, environment: environment, namespace: namespace}, nil
}

// NamespaceView is a convenience name for Namespace.
func (g *Generator) NamespaceView(application, environment, namespace int) (NamespaceView, error) {
	return g.Namespace(application, environment, namespace)
}

// NamespaceBySlug returns a random-access view using exact, case-sensitive
// benchmark slugs.
func (g *Generator) NamespaceBySlug(application, environment, namespace string) (NamespaceView, error) {
	if g == nil {
		return NamespaceView{}, errors.New("dataset: nil Generator")
	}
	applicationIndex := -1
	for i := 0; i < g.shape.Applications; i++ {
		if g.shape.ApplicationSlug(i) == application {
			applicationIndex = i
			break
		}
	}
	environmentIndex := -1
	for i := 0; i < g.shape.Environments; i++ {
		if g.shape.EnvironmentSlug(i) == environment {
			environmentIndex = i
			break
		}
	}
	namespaceIndex := -1
	for i := 0; i < g.shape.Namespaces; i++ {
		if g.shape.NamespaceSlug(i) == namespace {
			namespaceIndex = i
			break
		}
	}
	if applicationIndex < 0 || environmentIndex < 0 || namespaceIndex < 0 {
		return NamespaceView{}, fmt.Errorf("%w: application=%q environment=%q namespace=%q", ErrNotFound, application, environment, namespace)
	}
	return g.Namespace(applicationIndex, environmentIndex, namespaceIndex)
}

// Application returns the view's application slug.
func (v NamespaceView) Application() string {
	if v.generator == nil {
		return ""
	}
	return v.generator.shape.ApplicationSlug(v.application)
}

// Environment returns the view's environment slug.
func (v NamespaceView) Environment() string {
	if v.generator == nil {
		return ""
	}
	return v.generator.shape.EnvironmentSlug(v.environment)
}

// Namespace returns the view's namespace slug.
func (v NamespaceView) Namespace() string {
	if v.generator == nil {
		return ""
	}
	return v.generator.shape.NamespaceSlug(v.namespace)
}

// Indices returns the zero-based application, environment, and namespace indices.
func (v NamespaceView) Indices() (int, int, int) { return v.application, v.environment, v.namespace }

// KeyCount returns the number of logical keys in this view.
func (v NamespaceView) KeyCount() int64 {
	if v.generator == nil {
		return 0
	}
	return int64(v.generator.shape.KeysPerNamespace)
}

// Count returns the number of values in this namespace fetch.
func (v NamespaceView) Count() int64 {
	if v.generator == nil {
		return 0
	}
	return v.generator.shape.ValuesPerNamespace()
}

// Stream emits this view in key-index, locale-index order.
func (v NamespaceView) Stream(ctx context.Context, sink Sink) error {
	if v.generator == nil {
		return errors.New("dataset: nil NamespaceView generator")
	}
	if sink == nil {
		return errors.New("dataset: nil Sink")
	}
	return v.generator.streamNamespace(ctx, v, func(value Value) error {
		return sink.WriteValue(ctx, value)
	})
}

// ForEach emits this view to a callback in key-index, locale-index order.
func (v NamespaceView) ForEach(ctx context.Context, callback Callback) error {
	if callback == nil {
		return errors.New("dataset: nil Callback")
	}
	return v.Stream(ctx, SinkFunc(func(_ context.Context, value Value) error { return callback(value) }))
}

// Values returns a namespace-sized slice for convenient random-access tests and
// adapters. Use Stream when retaining a namespace is undesirable.
func (v NamespaceView) Values(ctx context.Context) ([]Value, error) {
	if v.generator == nil {
		return nil, errors.New("dataset: nil NamespaceView generator")
	}
	count := v.Count()
	if count > int64(^uint(0)>>1) {
		return nil, fmt.Errorf("dataset: namespace value count %d exceeds host int capacity", count)
	}
	values := make([]Value, 0, int(count))
	err := v.ForEach(ctx, func(value Value) error {
		values = append(values, value)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return values, nil
}

func (g *Generator) streamNamespace(ctx context.Context, view NamespaceView, emit func(Value) error) error {
	if ctx == nil {
		return errors.New("dataset: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for keyIndex := 0; keyIndex < g.shape.KeysPerNamespace; keyIndex++ {
		key := g.keyAt(view.application, view.namespace, keyIndex)
		for locale := 0; locale < g.shape.Locales; locale++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			value := g.valueAt(view.application, view.environment, view.namespace, keyIndex, locale, key)
			if err := emit(value); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// NamespaceJSON returns the deterministic benchmark-owned uncompressed JSON
// encoding of one namespace. It is not CJSONv1 or product canonical JSON.
func (g *Generator) NamespaceJSON(ctx context.Context, application, environment, namespace int) ([]byte, error) {
	view, err := g.Namespace(application, environment, namespace)
	if err != nil {
		return nil, err
	}
	return view.JSON(ctx)
}

// WriteNamespaceJSON writes the deterministic benchmark-owned uncompressed
// JSON encoding of one namespace.
func (g *Generator) WriteNamespaceJSON(ctx context.Context, writer io.Writer, application, environment, namespace int) error {
	view, err := g.Namespace(application, environment, namespace)
	if err != nil {
		return err
	}
	return view.WriteJSON(ctx, writer)
}

// sortedKeyIndices returns key indices in deterministic bytewise key order.
// The secondary index ordering makes the result total even for a custom shape.
func (g *Generator) sortedKeyIndices(application, namespace int) []int {
	indices := make([]int, g.shape.KeysPerNamespace)
	keys := make([]string, g.shape.KeysPerNamespace)
	for i := range indices {
		indices[i] = i
		keys[i] = g.keyAt(application, namespace, i)
	}
	sort.Slice(indices, func(i, j int) bool {
		left, right := keys[indices[i]], keys[indices[j]]
		if left == right {
			return indices[i] < indices[j]
		}
		return left < right
	})
	return indices
}

// orderedLocaleIndices preserves the normative catalog order; locales are never
// sorted into a different order for benchmark JSON.
func (g *Generator) orderedLocaleIndices() []int {
	indices := make([]int, g.shape.Locales)
	for i := range indices {
		indices[i] = i
	}
	return indices
}

// fingerprintState implements the version-2 published content fingerprint.
type fingerprintState struct {
	hash  hash.Hash
	count int64
}

func newFingerprintState(g *Generator) *fingerprintState {
	h := sha256.New()
	writeHashString(h, "i18n.benchmark.content/v2")
	writeHashString(h, GeneratorSchemaVersion)
	writeHashString(h, g.seed)
	profile := g.Profile()
	writeHashString(h, profile.Kind)
	writeHashUint64(h, uint64(profile.SchemaVersion))
	writeHashString(h, profile.ProfileVersion)
	writeHashString(h, ProfileSource)
	writeHashString(h, ProfileSHA256)
	writeHashString(h, LanguageCatalogSource)
	writeHashString(h, LanguageCatalogSHA256)
	for _, value := range []int{g.shape.Applications, g.shape.Environments, g.shape.Namespaces, g.shape.KeysPerNamespace, g.shape.Locales} {
		writeHashUint64(h, uint64(value))
	}
	for _, locale := range g.shape.LocaleSlugs() {
		writeHashString(h, locale)
	}
	for _, mapping := range g.shape.LocaleMappings() {
		writeHashString(h, mapping.Locale)
		writeHashString(h, mapping.DisplayName)
		if mapping.GoogleTranslateCode == nil {
			writeHashUint64(h, 0)
		} else {
			writeHashUint64(h, 1)
			writeHashString(h, *mapping.GoogleTranslateCode)
		}
	}
	writeHashString(h, ValueAlphabet)
	writeHashString(h, KeyPrefixAlphabet)
	writeHashString(h, InitialValueRevision)
	for _, buckets := range [][]LengthBucket{g.valueBuckets, g.keyBuckets} {
		writeHashUint64(h, uint64(len(buckets)))
		for _, bucket := range buckets {
			for _, value := range []int{
				bucket.DigestBucketMin, bucket.DigestBucketMax, bucket.SharePercent,
				bucket.LengthMin, bucket.LengthMax, bucket.OffsetBytes[0], bucket.OffsetBytes[1], bucket.Modulus,
			} {
				writeHashUint64(h, uint64(value))
			}
		}
	}
	return &fingerprintState{hash: h}
}

func (f *fingerprintState) add(value Value) {
	var presence [1]byte
	if value.Present {
		presence[0] = 1
	}
	_, _ = f.hash.Write(presence[:])
	for _, field := range []string{
		value.Application, value.Environment, value.Namespace,
		value.Key, value.Locale, value.Revision, value.Value,
	} {
		writeHashString(f.hash, field)
	}
	f.count++
}

func (f *fingerprintState) sum() string {
	writeHashUint64(f.hash, uint64(f.count))
	return hex.EncodeToString(f.hash.Sum(nil))
}

// recordFingerprintState hashes only generator and record content. Offered
// load ordinals, profile revision dates, and profile artifact hashes are
// deliberately excluded so profile-only metadata amendments can be distinguished
// from key/value dataset changes.
type recordFingerprintState struct {
	state fingerprintState
}

func newRecordFingerprintState(g *Generator) *recordFingerprintState {
	h := sha256.New()
	writeHashString(h, "i18n.benchmark.records/v1")
	writeHashString(h, GeneratorSchemaVersion)
	writeHashString(h, g.seed)
	for _, value := range []int{g.shape.Applications, g.shape.Environments, g.shape.Namespaces, g.shape.KeysPerNamespace, g.shape.Locales} {
		writeHashUint64(h, uint64(value))
	}
	for _, locale := range g.shape.LocaleSlugs() {
		writeHashString(h, locale)
	}
	for _, mapping := range g.shape.LocaleMappings() {
		writeHashString(h, mapping.Locale)
		writeHashString(h, mapping.DisplayName)
		if mapping.GoogleTranslateCode == nil {
			writeHashUint64(h, 0)
		} else {
			writeHashUint64(h, 1)
			writeHashString(h, *mapping.GoogleTranslateCode)
		}
	}
	writeHashString(h, ValueAlphabet)
	writeHashString(h, KeyPrefixAlphabet)
	writeHashString(h, InitialValueRevision)
	for _, buckets := range [][]LengthBucket{g.valueBuckets, g.keyBuckets} {
		writeHashUint64(h, uint64(len(buckets)))
		for _, bucket := range buckets {
			for _, value := range []int{
				bucket.DigestBucketMin, bucket.DigestBucketMax, bucket.SharePercent,
				bucket.LengthMin, bucket.LengthMax, bucket.OffsetBytes[0], bucket.OffsetBytes[1], bucket.Modulus,
			} {
				writeHashUint64(h, uint64(value))
			}
		}
	}
	return &recordFingerprintState{state: fingerprintState{hash: h}}
}

func (f *recordFingerprintState) add(value Value) {
	f.state.add(value)
}

func (f *recordFingerprintState) sum() string {
	return f.state.sum()
}

// RecordFingerprint returns the record-only dataset fingerprint. It is
// independent of profile metadata and offered-load operation ordering.
func (g *Generator) RecordFingerprint(ctx context.Context) (string, error) {
	if g == nil {
		return "", errors.New("dataset: nil Generator")
	}
	state := newRecordFingerprintState(g)
	err := g.Stream(ctx, SinkFunc(func(_ context.Context, value Value) error {
		state.add(value)
		return nil
	}))
	if err != nil {
		return "", err
	}
	return state.sum(), nil
}

// Fingerprint streams the complete dataset and returns its published content
// fingerprint. It returns no fingerprint for an incomplete/canceled stream.
func (g *Generator) Fingerprint(ctx context.Context) (string, error) {
	if g == nil {
		return "", errors.New("dataset: nil Generator")
	}
	state := newFingerprintState(g)
	err := g.Stream(ctx, SinkFunc(func(_ context.Context, value Value) error {
		state.add(value)
		return nil
	}))
	if err != nil {
		return "", err
	}
	return state.sum(), nil
}

// ContentFingerprint is an explicit-name alias for Fingerprint.
func (g *Generator) ContentFingerprint(ctx context.Context) (string, error) {
	return g.Fingerprint(ctx)
}

func writeHashString(h hash.Hash, value string) {
	writeHashUint64(h, uint64(len(value)))
	_, _ = io.WriteString(h, value)
}

func writeHashUint64(h hash.Hash, value uint64) {
	var buffer [8]byte
	binary.BigEndian.PutUint64(buffer[:], value)
	_, _ = h.Write(buffer[:])
}
