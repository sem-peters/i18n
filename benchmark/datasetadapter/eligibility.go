package datasetadapter

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/runner"
)

// ProfileVerifier is the additive independent-verification boundary used by
// NewFactoryWithContext. Production uses independentProfileVerifier; tests may
// inject a verifier to exercise wiring without scanning 20 million values.
type ProfileVerifier interface {
	VerifyReferenceProfile(context.Context, *dataset.Generator, *dataset.ValidationSummary) (ProfileVerification, error)
}

type independentProfileVerifier struct{}

func (independentProfileVerifier) VerifyReferenceProfile(ctx context.Context, generator *dataset.Generator, declared *dataset.ValidationSummary) (ProfileVerification, error) {
	return VerifyReferenceProfile(ctx, generator, declared)
}

// ReferenceEligibilityEvidence lets a runner fail closed on missing product,
// identity, and revision evidence instead of inferring eligibility from a
// synthetic flag or an arbitrary schema/fingerprint string.
type ReferenceEligibilityEvidence interface {
	ReferenceBlockers() []string
	IndependentProfileVerification() *ProfileVerification
}

var _ ReferenceEligibilityEvidence = (*Factory)(nil)

// NewFactoryWithContext independently verifies reference profile content before
// constructing a factory. Smoke construction retains the existing NewFactory
// path. Reference requests remain blocked until every other integration
// evidence boundary is supplied; profile verification alone is not acceptance.
func NewFactoryWithContext(ctx context.Context, config FactoryConfig) (*Factory, error) {
	if config.Mode != runner.ModeReference {
		return NewFactory(config)
	}
	if ctx == nil {
		return nil, errors.New("datasetadapter: nil context")
	}
	verifier := config.ProfileVerifier
	if verifier == nil {
		verifier = independentProfileVerifier{}
	}
	verification, err := verifier.VerifyReferenceProfile(ctx, config.Generator, &config.Validation)
	if err != nil {
		return nil, fmt.Errorf("datasetadapter: independent reference profile verification: %w", err)
	}
	if !verification.Complete || !verification.ContentScanCompleted || !verification.Valid {
		return nil, fmt.Errorf("datasetadapter: independent reference profile verification failed: %v", verification.Errors)
	}
	if !verification.ManifestCountsMatch {
		return nil, errors.New("datasetadapter: declared manifest identity/counts do not match independent verification")
	}
	return newFactory(config, &verification)
}

// ReferenceBlockers returns all currently unmet reference integration
// boundaries. Smoke factories also return an explicit non-reference blocker.
func (f *Factory) ReferenceBlockers() []string {
	if f == nil {
		return []string{"datasetadapter: nil factory"}
	}
	return append([]string(nil), f.referenceBlockers...)
}

// IndependentProfileVerification returns a copy of the independent evidence
// used to bind this factory, or nil when no reference verification occurred.
func (f *Factory) IndependentProfileVerification() *ProfileVerification {
	if f == nil || f.profileVerification == nil {
		return nil
	}
	verification := *f.profileVerification
	verification.Distributions.ValueBucketCounts = append([]int64(nil), f.profileVerification.Distributions.ValueBucketCounts...)
	verification.Distributions.KeyBucketCounts = append([]int64(nil), f.profileVerification.Distributions.KeyBucketCounts...)
	verification.Errors = append([]string(nil), f.profileVerification.Errors...)
	verification.Warnings = append([]string(nil), f.profileVerification.Warnings...)
	return &verification
}

func (f *Factory) referenceEligibilityError() error {
	if f == nil {
		return errors.New("datasetadapter: nil factory")
	}
	if f.mode != runner.ModeReference {
		return nil
	}
	if len(f.referenceBlockers) == 0 {
		return errors.New("datasetadapter: reference acceptance evidence is incomplete")
	}
	return errors.New("datasetadapter: reference acceptance is not eligible: " + strings.Join(f.referenceBlockers, "; "))
}

func referenceIntegrationBlockers() []string {
	return []string{
		"structured product-schema/golden evidence and independent actual streamed product-response validation are not integrated",
		"genuine run-specific timestamped ULID evidence is not integrated",
		"observed runner coverage is not attached to reference acceptance; raw write-ordinal and target-completion fields are incomplete",
		"cold-export ordinal adoption and revision-aware expected-state validation after mutations are not integrated",
		"real backend/hardware identity and performance evidence are not integrated",
	}
}
