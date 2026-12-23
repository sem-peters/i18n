// Package datasetadapter binds validated generated data to benchmark request
// factories. Product integrations can supply canonical hashers and real ULID
// generators without changing the runners.
package datasetadapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/runner"
)

// Hasher computes expected canonical payload hashes. ProductAPISchemaEvidence
// must identify the confirmed product schema/canonicalization for reference
// runs; BenchmarkHasher intentionally returns an empty string.
type Hasher interface {
	NamespaceSHA256(context.Context, dataset.NamespaceView) (string, error)
	EnvironmentSHA256(context.Context, dataset.EnvironmentView) (string, error)
	ProductAPISchemaEvidence() string
}

// BenchmarkHasher hashes the benchmark-owned streaming JSON views.
type BenchmarkHasher struct{}

func (BenchmarkHasher) NamespaceSHA256(ctx context.Context, view dataset.NamespaceView) (string, error) {
	return hashWriter(ctx, func(ctx context.Context, writer io.Writer) error { return view.WriteJSON(ctx, writer) })
}
func (BenchmarkHasher) EnvironmentSHA256(ctx context.Context, view dataset.EnvironmentView) (string, error) {
	return hashWriter(ctx, func(ctx context.Context, writer io.Writer) error { return view.WriteJSON(ctx, writer) })
}
func (BenchmarkHasher) ProductAPISchemaEvidence() string { return "" }

func hashWriter(ctx context.Context, write func(context.Context, io.Writer) error) (string, error) {
	hash := sha256.New()
	if err := write(ctx, hash); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// IDGenerator supplies idempotency keys for single-value writes.
type IDGenerator interface {
	NewID(uint64) (string, error)
	Synthetic() bool
}

// SyntheticIDGenerator is explicitly restricted to smoke doubles. Its IDs are
// format-valid but do not contain a product-valid timestamp.
type SyntheticIDGenerator struct{ Seed string }

func (g SyntheticIDGenerator) NewID(sequence uint64) (string, error) {
	return runner.SyntheticULID(g.Seed, sequence), nil
}
func (SyntheticIDGenerator) Synthetic() bool { return true }

// FactoryConfig binds a generator to independent validation evidence.
type FactoryConfig struct {
	Generator       *dataset.Generator
	Validation      dataset.ValidationSummary
	Mode            string
	Hasher          Hasher
	IDs             IDGenerator
	ProfileVerifier ProfileVerifier
}

// Factory creates deterministic operation requests and caches expected payload
// hashes, not payloads. Reference mode requires Precompute before measured
// requests so client-side hash construction cannot perturb offered load.
type Factory struct {
	generator           *dataset.Generator
	identity            runner.DatasetIdentity
	mode                string
	hasher              Hasher
	ids                 IDGenerator
	permutation         writePermutation
	profileVerification *ProfileVerification
	referenceBlockers   []string

	mu                sync.Mutex
	namespaceHashes   map[string]string
	environmentHashes map[string]string
	precomputed       bool
}

var _ runner.RequestFactory = (*Factory)(nil)
var _ OperationOrdinalRequestFactory = (*Factory)(nil)

// PrecomputeEvidence records client-side request-script setup separately from
// the measured run.
type PrecomputeEvidence struct {
	StartedAt                time.Time            `json:"started_at"`
	EndedAt                  time.Time            `json:"ended_at"`
	DurationNanos            int64                `json:"duration_nanos"`
	NamespaceHashes          int                  `json:"namespace_hashes"`
	EnvironmentHashes        int                  `json:"environment_hashes"`
	ProductAPISchemaEvidence string               `json:"product_api_schema_evidence,omitempty"`
	SyntheticIDs             bool                 `json:"synthetic_ids"`
	IndependentProfile       *ProfileVerification `json:"independent_profile,omitempty"`
	ReferenceBlockers        []string             `json:"reference_blockers,omitempty"`
	AcceptanceEligible       bool                 `json:"acceptance_eligible"`
	PerformanceStatus        string               `json:"performance_status"`
}

// NewFactory validates smoke generator/fingerprint binding. Reference mode
// fails closed and requires NewFactoryWithContext so independent profile
// verification cannot be bypassed with declared metadata.
func NewFactory(config FactoryConfig) (*Factory, error) {
	if config.Mode == runner.ModeReference {
		return nil, errors.New("datasetadapter: reference mode requires NewFactoryWithContext and independent profile verification")
	}
	return newFactory(config, nil)
}

func newFactory(config FactoryConfig, verification *ProfileVerification) (*Factory, error) {
	if config.Generator == nil {
		return nil, errors.New("datasetadapter: generator is required")
	}
	validation := config.Validation
	if config.Mode == runner.ModeSmoke && (!validation.Complete || !validation.Valid || validation.ContentFingerprint == "") {
		return nil, errors.New("datasetadapter: complete valid dataset validation is required for smoke mode")
	}
	if validation.Seed != config.Generator.Seed() || validation.Shape != config.Generator.Shape() {
		return nil, errors.New("datasetadapter: validation does not match generator seed/shape")
	}
	identityErr := NormativeProfileIdentityError(validation.Seed, validation.Profile, validation.ProfileSHA256)
	if config.Mode == runner.ModeReference && identityErr != nil {
		return nil, identityErr
	}
	if config.Mode == runner.ModeReference {
		if verification == nil || !verification.Complete || !verification.ContentScanCompleted || !verification.Valid || !verification.ManifestCountsMatch {
			return nil, errors.New("datasetadapter: complete independent reference verification is required")
		}
		if verification.GeneratorSeed != validation.Seed || verification.Shape != validation.Shape || verification.ProfileFingerprintSHA256 == "" {
			return nil, errors.New("datasetadapter: independent verification does not match generator seed/shape/fingerprint")
		}
		if verification.ProfileSchemaVersion != NormativeProfileSchemaVersion || verification.ProfileVersion != NormativeProfileVersion ||
			verification.ProfileSHA256 != NormativeProfileSHA256 || verification.OperationDigest != NormativeOperationDigest {
			return nil, errors.New("datasetadapter: independent verification does not match the final profile/operation identity")
		}
	}
	if config.Mode != runner.ModeReference && config.Mode != runner.ModeSmoke {
		return nil, fmt.Errorf("datasetadapter: unknown mode %q", config.Mode)
	}
	if config.Mode == runner.ModeReference && config.Generator.Shape() != dataset.ReferenceShape {
		return nil, errors.New("datasetadapter: reference mode requires ReferenceShape")
	}
	if config.Mode == runner.ModeSmoke && config.Generator.Shape() == dataset.ReferenceShape {
		return nil, errors.New("datasetadapter: smoke mode requires a small shape")
	}
	hasher := config.Hasher
	if hasher == nil {
		hasher = BenchmarkHasher{}
	}
	referenceBlockers := []string{"smoke mode is not reference acceptance evidence"}
	if identityErr != nil {
		referenceBlockers = append(referenceBlockers, identityErr.Error())
	}
	if config.Mode == runner.ModeReference {
		referenceBlockers = referenceIntegrationBlockers()
	}
	shape := config.Generator.Shape()
	identity := runner.DatasetIdentity{
		Schema: validation.SchemaVersion, Seed: validation.Seed,
		ProfileSchemaVersion: validation.Profile.SchemaVersion,
		ProfileVersion:       validation.Profile.ProfileVersion,
		ContentSHA256:        validation.ContentFingerprint, Shape: config.Mode,
		TotalValues:             validation.TotalValues,
		ApplicationEnvironments: int64(len(validation.PerApplicationEnvironment)),
		LogicalKeys:             validation.LogicalKeys,
		NamespaceValueCount:     shape.ValuesPerNamespace(),
		EnvironmentValueCount:   shape.ValuesPerApplicationEnvironment(),
	}
	if verification != nil {
		identity.Schema = dataset.GeneratorSchemaVersion
		identity.Seed = verification.GeneratorSeed
		identity.ProfileSchemaVersion = verification.ProfileSchemaVersion
		identity.ProfileVersion = verification.ProfileVersion
		identity.ContentSHA256 = verification.ProfileFingerprintSHA256
		identity.TotalValues = verification.TotalValues
		identity.ApplicationEnvironments = int64(verification.Shape.Applications * verification.Shape.Environments)
		identity.LogicalKeys = verification.LogicalKeys
	}
	permutation, err := newWritePermutation(config.Generator)
	if err != nil {
		return nil, err
	}
	return &Factory{
		generator: config.Generator, identity: identity, mode: config.Mode, hasher: hasher, ids: config.IDs,
		permutation: permutation, profileVerification: verification, referenceBlockers: referenceBlockers,
		namespaceHashes: make(map[string]string), environmentHashes: make(map[string]string),
	}, nil
}

// DatasetIdentity implements runner.RequestFactory.
func (f *Factory) DatasetIdentity() runner.DatasetIdentity { return f.identity }

// Precompute builds every expected payload hash before a measured run.
func (f *Factory) Precompute(ctx context.Context) (PrecomputeEvidence, error) {
	started := time.Now()
	evidence := PrecomputeEvidence{
		StartedAt: started, ProductAPISchemaEvidence: f.hasher.ProductAPISchemaEvidence(),
		SyntheticIDs: f.ids != nil && f.ids.Synthetic(), IndependentProfile: f.IndependentProfileVerification(),
		ReferenceBlockers: f.ReferenceBlockers(), AcceptanceEligible: false, PerformanceStatus: "not_measured",
	}
	if err := f.referenceEligibilityError(); err != nil {
		evidence.EndedAt = time.Now()
		evidence.DurationNanos = evidence.EndedAt.Sub(started).Nanoseconds()
		return evidence, err
	}
	shape := f.generator.Shape()
	for application := 0; application < shape.Applications; application++ {
		for environment := 0; environment < shape.Environments; environment++ {
			view, err := f.generator.Environment(application, environment)
			if err != nil {
				return evidence, err
			}
			if _, err := f.environmentHash(ctx, view); err != nil {
				return evidence, err
			}
			evidence.EnvironmentHashes++
			for namespace := 0; namespace < shape.Namespaces; namespace++ {
				namespaceView, err := f.generator.Namespace(application, environment, namespace)
				if err != nil {
					return evidence, err
				}
				if _, err := f.namespaceHash(ctx, namespaceView); err != nil {
					return evidence, err
				}
				evidence.NamespaceHashes++
			}
		}
	}
	evidence.EndedAt = time.Now()
	evidence.DurationNanos = evidence.EndedAt.Sub(started).Nanoseconds()
	f.mu.Lock()
	f.precomputed = true
	f.mu.Unlock()
	return evidence, nil
}

// NewRequest implements runner.RequestFactory for smoke compatibility. A
// reference runner must use NewRequestAtOrdinal instead: a global shuffled
// sequence is not an operation-specific write ordinal.
func (f *Factory) NewRequest(ctx context.Context, operation runner.Operation, sequence uint64) (runner.Request, error) {
	if f.mode == runner.ModeReference {
		return runner.Request{}, errors.New("datasetadapter: reference runner must call NewRequestAtOrdinal with an operation-specific ordinal before request construction")
	}
	return f.NewRequestAtOrdinal(ctx, operation, OperationSequence{GlobalSequence: sequence, OperationOrdinal: sequence})
}

// NewRequestAtOrdinal implements OperationOrdinalRequestFactory.
func (f *Factory) NewRequestAtOrdinal(ctx context.Context, operation runner.Operation, sequence OperationSequence) (runner.Request, error) {
	if f.mode == runner.ModeReference {
		if err := f.referenceEligibilityError(); err != nil {
			return runner.Request{}, err
		}
		f.mu.Lock()
		precomputed := f.precomputed
		f.mu.Unlock()
		if !precomputed {
			return runner.Request{}, errors.New("datasetadapter: reference requests require completed Precompute")
		}
	}
	shape := f.generator.Shape()
	coordinate := valueCoordinate{}
	switch operation {
	case runner.OperationNamespaceRead:
		coordinate = readCoordinate(shape, sequence.OperationOrdinal, true)
	case runner.OperationFullEnvironmentRead, runner.OperationMetadataRead:
		coordinate = readCoordinate(shape, sequence.OperationOrdinal, false)
	case runner.OperationSingleValueWrite:
		var err error
		coordinate, err = writeCoordinate(f.generator, f.permutation, sequence.OperationOrdinal)
		if err != nil {
			return runner.Request{}, err
		}
	default:
		return runner.Request{}, fmt.Errorf("datasetadapter: unsupported operation %q", operation)
	}
	request := runner.Request{
		Operation: operation, Sequence: sequence.GlobalSequence,
		Application: shape.ApplicationSlug(coordinate.application),
		Environment: shape.EnvironmentSlug(coordinate.environment),
	}
	if operation == runner.OperationNamespaceRead || operation == runner.OperationSingleValueWrite {
		request.Namespace = shape.NamespaceSlug(coordinate.namespace)
	}
	switch operation {
	case runner.OperationNamespaceRead:
		view, err := f.generator.Namespace(coordinate.application, coordinate.environment, coordinate.namespace)
		if err != nil {
			return runner.Request{}, err
		}
		hash, err := f.namespaceHash(ctx, view)
		if err != nil {
			return runner.Request{}, err
		}
		request.Format = runner.FormatCanonicalJSON
		request.ContentEncoding = runner.EncodingIdentity
		request.ExpectedPayloadSHA256 = hash
		request.ExpectedValueCount = view.Count()
		request.ExpectAllPresentNonEmpty = true
	case runner.OperationFullEnvironmentRead:
		view, err := f.generator.Environment(coordinate.application, coordinate.environment)
		if err != nil {
			return runner.Request{}, err
		}
		hash, err := f.environmentHash(ctx, view)
		if err != nil {
			return runner.Request{}, err
		}
		request.Format = runner.FormatCanonicalJSON
		request.ContentEncoding = runner.EncodingIdentity
		request.ExpectedPayloadSHA256 = hash
		request.ExpectedValueCount = view.Count()
		request.ExpectAllPresentNonEmpty = true
	case runner.OperationMetadataRead:
		// Application/environment scope slugs are sufficient for the metadata-route adapter.
	case runner.OperationSingleValueWrite:
		value, err := f.generator.ValueAt(coordinate.application, coordinate.environment, coordinate.namespace, coordinate.key, coordinate.locale)
		if err != nil {
			return runner.Request{}, err
		}
		value.Value = fmt.Sprintf("benchmark-write-%d", sequence.OperationOrdinal)
		payload, err := json.Marshal(value)
		if err != nil {
			return runner.Request{}, err
		}
		if f.ids == nil {
			return runner.Request{}, errors.New("datasetadapter: no idempotency generator configured")
		}
		id, err := f.ids.NewID(sequence.GlobalSequence)
		if err != nil {
			return runner.Request{}, err
		}
		request.Key = value.Key
		request.Locale = value.Locale
		request.Payload = payload
		request.IdempotencyKey = id
		request.WriteOrdinal = sequence.OperationOrdinal
		request.BaseRevision = dataset.InitialValueRevision
	}
	return request, nil
}

func (f *Factory) namespaceHash(ctx context.Context, view dataset.NamespaceView) (string, error) {
	application, environment, namespace := view.Indices()
	key := fmt.Sprintf("%d/%d/%d", application, environment, namespace)
	f.mu.Lock()
	hash := f.namespaceHashes[key]
	f.mu.Unlock()
	if hash != "" {
		return hash, nil
	}
	computed, err := f.hasher.NamespaceSHA256(ctx, view)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	if f.namespaceHashes[key] == "" {
		f.namespaceHashes[key] = computed
	}
	hash = f.namespaceHashes[key]
	f.mu.Unlock()
	return hash, nil
}

func (f *Factory) environmentHash(ctx context.Context, view dataset.EnvironmentView) (string, error) {
	application, environment := view.Indices()
	key := fmt.Sprintf("%d/%d", application, environment)
	f.mu.Lock()
	hash := f.environmentHashes[key]
	f.mu.Unlock()
	if hash != "" {
		return hash, nil
	}
	computed, err := f.hasher.EnvironmentSHA256(ctx, view)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	if f.environmentHashes[key] == "" {
		f.environmentHashes[key] = computed
	}
	hash = f.environmentHashes[key]
	f.mu.Unlock()
	return hash, nil
}
