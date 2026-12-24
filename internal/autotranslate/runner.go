package autotranslate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"time"
)

// Runner executes auto-translation jobs (P6-005..P6-010): eligibility
// planning, deduplication, provider calls with bounded retries, placeholder
// protection, optional caching, staged atomic apply with bound-revision
// rechecks, and cancellation.
//
// The Runner is storage-agnostic: it orchestrates through the Provider,
// EligibilityChecker, JobStore, and TranslationCache ports. The staged atomic
// apply (P6-009) is delegated to the ApplyFunc port so the production
// implementation runs the real set-based write in one transaction on both
// backends while tests inject failure points.
type Runner struct {
	provider   Provider
	eligible   EligibilityChecker
	jobs       JobStore
	cache      TranslationCache // nil disables caching (TR-008 optional)
	retry      RetryPolicy
	placeholder PlaceholderPolicy
	now        func() time.Time
	rng        *rand.Rand

	// apply stages accepted results in one bounded-memory transaction after
	// rechecking eligibility and every bound revision (P6-009, TR-005).
	apply ApplyFunc

	// publish emits the post-commit change-feed events (P6-010, RT-003):
	// value events publish only after the single commit.
	publish PublishFunc
}

// ApplyFunc is the staged atomic apply port (P6-009). It applies the accepted
// results in one database transaction after rechecking eligibility and every
// bound revision (source/target namespace content revisions, application
// structure revision, placeholder-policy hash, effective provider-config
// hash). Any mismatch or failure aborts without writes (TR-005).
type ApplyFunc func(ctx context.Context, job *Job, results []ApplyResult) error

// PublishFunc is the post-commit publication port (P6-010, RT-003).
type PublishFunc func(ctx context.Context, job *Job, results []ApplyResult)

// ApplyResult is one accepted translation result staged for apply.
type ApplyResult struct {
	NamespaceSlug  string
	TranslationKey string
	Locale         string
	Value          string
	BaseVersion    int64
}

// RunnerOption customizes a Runner.
type RunnerOption func(*Runner)

// WithCache sets the optional application-scoped translation cache (TR-008).
func WithCache(cache TranslationCache) RunnerOption {
	return func(r *Runner) { r.cache = cache }
}

// WithRetryPolicy overrides the retry posture (TR-007).
func WithRetryPolicy(policy RetryPolicy) RunnerOption {
	return func(r *Runner) { r.retry = policy }
}

// WithPlaceholderPolicy overrides the placeholder policy (TR-006).
func WithPlaceholderPolicy(policy PlaceholderPolicy) RunnerOption {
	return func(r *Runner) { r.placeholder = policy }
}

// WithClock overrides the time source (tests).
func WithClock(now func() time.Time) RunnerOption {
	return func(r *Runner) { r.now = now }
}

// WithRand overrides the jitter randomness source (tests).
func WithRand(rng *rand.Rand) RunnerOption {
	return func(r *Runner) { r.rng = rng }
}

// NewRunner builds the job runner over its ports.
func NewRunner(provider Provider, eligible EligibilityChecker, jobs JobStore, apply ApplyFunc, publish PublishFunc, options ...RunnerOption) (*Runner, error) {
	if provider == nil {
		return nil, fmt.Errorf("autotranslate: runner requires a provider")
	}
	if eligible == nil {
		return nil, fmt.Errorf("autotranslate: runner requires an eligibility checker")
	}
	if jobs == nil {
		return nil, fmt.Errorf("autotranslate: runner requires a job store")
	}
	if apply == nil {
		return nil, fmt.Errorf("autotranslate: runner requires an apply function")
	}
	policy, err := PlaceholderPolicy{}.Compile()
	if err != nil {
		return nil, fmt.Errorf("autotranslate: compile default placeholder policy: %w", err)
	}
	r := &Runner{
		provider:    provider,
		eligible:    eligible,
		jobs:        jobs,
		retry:       DefaultRetryPolicy(),
		placeholder: policy,
		now:         func() time.Time { return time.Now().UTC() },
		rng:         rand.New(rand.NewSource(time.Now().UnixNano())),
		apply:       apply,
		publish:     publish,
	}
	for _, option := range options {
		option(r)
	}
	return r, nil
}

// StartJob plans eligibility and creates a queued job (P6-005, TR-004): work
// starts directly without dry-run/confirmation/budget gates. The API-008
// idempotency wrapping (ULID single-flight, replay, 409, 410) is applied by
// the caller through the shared idempotency primitive; the Runner itself is
// invoked exactly once per unique key+payload.
func (r *Runner) StartJob(ctx context.Context, req EligibilityRequest, credentialFingerprint string) (*Job, error) {
	cells, warnings, err := r.eligible.Plan(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("autotranslate: eligibility plan: %w", err)
	}

	now := r.now()
	job := &Job{
		ID:                fmt.Sprintf("job_%s", now.Format("20060102T150405.000000000")),
		ApplicationSlug:   req.ApplicationSlug,
		TargetEnvironment: req.TargetEnvironment,
		SourceLocale:      req.SourceLocale,
		TargetLocales:     req.TargetLocales,
		NamespaceSlugs:    req.NamespaceSlugs,
		IncludeEmpty:      req.IncludeEmpty,
		State:             StateQueued,
		CreatedAt:         now,
		UpdatedAt:         now,
		ExpiresAt:         now.Add(30 * 24 * time.Hour), // TR-007 30-day default
		BoundPlaceholderHash: r.placeholder.Hash(),
		BoundProviderConfigHash: ProviderConfigHash(r.provider.Name(), credentialFingerprint),
	}
	job.Progress.TotalPairs = len(cells)
	for _, warning := range warnings {
		job.Result = &JobResult{Warnings: append(job.Result.GetWarnings(), warning)}
	}

	if err := r.jobs.Create(ctx, job); err != nil {
		return nil, fmt.Errorf("autotranslate: create job: %w", err)
	}
	return job, nil
}

// GetWarnings safely returns the warnings slice.
func (r *JobResult) GetWarnings() []string {
	if r == nil {
		return nil
	}
	return r.Warnings
}

// RunJob executes a queued job through completion (P6-005..P6-010). It
// transitions the job through running -> applying -> succeeded/failed/
// canceled, calling the provider with bounded retries, validating
// placeholders, deduplicating, caching, and applying atomically.
func (r *Runner) RunJob(ctx context.Context, jobID string, cells []EligibleCell, credential string) error {
	job, err := r.jobs.Get(ctx, jobID)
	if err != nil {
		return fmt.Errorf("autotranslate: get job: %w", err)
	}
	if job.State != StateQueued && job.State != StateRunning {
		return fmt.Errorf("%w: job %s is %s", ErrInvalidJob, jobID, job.State)
	}

	if err := r.jobs.UpdateState(ctx, jobID, StateRunning, job.Progress); err != nil {
		return fmt.Errorf("autotranslate: mark running: %w", err)
	}

	results, jobResult := r.executeProviderPhase(ctx, job, cells, credential)

	// Any final provider failure or output-validation failure aborts the
	// apply without database writes (TR-005, TR-006, TR-007).
	if len(jobResult.Errors) > 0 {
		if completeErr := r.jobs.Complete(ctx, jobID, StateFailed, jobResult); completeErr != nil {
			return fmt.Errorf("autotranslate: complete failed job: %w", completeErr)
		}
		return fmt.Errorf("autotranslate: provider phase failed: %s", jobResult.Errors[0].Message)
	}

	// Pre-apply cancellation writes nothing (TR-009).
	current, err := r.jobs.Get(ctx, jobID)
	if err != nil {
		return fmt.Errorf("autotranslate: re-read job: %w", err)
	}
	if current.State == StateCanceled {
		return nil // cancellation before apply already finalized the job
	}

	if err := r.jobs.UpdateState(ctx, jobID, StateApplying, job.Progress); err != nil {
		return fmt.Errorf("autotranslate: mark applying: %w", err)
	}

	// Staged atomic apply (P6-009, TR-005): one transaction after rechecking
	// every bound revision. Any failure aborts without writes.
	if err := r.apply(ctx, job, results); err != nil {
		jobResult.Errors = append(jobResult.Errors, JobError{Code: "apply_failed", Message: err.Error()})
		if completeErr := r.jobs.Complete(ctx, jobID, StateFailed, jobResult); completeErr != nil {
			return fmt.Errorf("autotranslate: complete failed job: %w (apply error: %v)", completeErr, err)
		}
		return fmt.Errorf("autotranslate: apply: %w", err)
	}

	jobResult.AppliedValues = len(results)
	if err := r.jobs.Complete(ctx, jobID, StateSucceeded, jobResult); err != nil {
		return fmt.Errorf("autotranslate: complete succeeded job: %w", err)
	}

	// Post-commit publication (P6-010, RT-003): value events publish only
	// after the single commit.
	if r.publish != nil {
		r.publish(ctx, job, results)
	}
	return nil
}

// executeProviderPhase runs the dedup + provider + placeholder + cache phase
// and returns the accepted apply results and the accumulating job report.
func (r *Runner) executeProviderPhase(ctx context.Context, job *Job, cells []EligibleCell, credential string) ([]ApplyResult, *JobResult) {
	jobResult := &JobResult{}
	if job.Result != nil {
		jobResult.Warnings = job.Result.Warnings
	}

	// Deduplicate exact source-text/target-locale pairs within the job
	// (P6-008, TR-008).
	dedup := NewDeduplicator()
	type cellRef struct {
		cell  EligibleCell
		index int
	}
	var uniqueCells []cellRef
	for i, cell := range cells {
		_, isNew := dedup.Add(cell.SourceValue, cell.Locale, i)
		if isNew {
			uniqueCells = append(uniqueCells, cellRef{cell: cell, index: i})
		} else {
			job.Progress.DeduplicatedRaw++
		}
	}

	// Group unique cells by target locale for batched provider calls.
	byLocale := make(map[string][]cellRef)
	for _, uc := range uniqueCells {
		byLocale[uc.cell.Locale] = append(byLocale[uc.cell.Locale], uc)
	}
	locales := make([]string, 0, len(byLocale))
	for locale := range byLocale {
		locales = append(locales, locale)
	}
	// Deterministic order for reproducible provider call sequences.
	sort.Strings(locales)

	var results []ApplyResult
	for _, locale := range locales {
		group := byLocale[locale]

		// Skip locales the provider does not support (TR-002/TR-003: warn and
		// skip unmapped custom locales).
		if !r.provider.SupportsLocale(locale) {
			jobResult.Warnings = append(jobResult.Warnings, fmt.Sprintf("locale %s is not supported by provider %s; skipped", locale, r.provider.Name()))
			job.Progress.SkippedPairs += len(group)
			continue
		}

		texts := make([]string, len(group))
		type protectedRef struct {
			restore func(string) string
		}
		protected := make([]protectedRef, len(group))
		for i, uc := range group {
			protectedText, restore := r.placeholder.ProtectTokens(uc.cell.SourceValue)
			texts[i] = protectedText
			protected[i] = protectedRef{restore: restore}
		}

		// Check the optional cache before calling the provider (TR-008).
		var uncachedIdx []int
		cached := make([]string, len(group))
		cacheHit := make([]bool, len(group))
		if r.cache != nil {
			for i, uc := range group {
				textSum := sha256Sum(uc.cell.SourceValue)
				key := CacheKey{
					ApplicationSlug: job.ApplicationSlug,
					Provider:        r.provider.Name(),
					SourceLocale:    job.SourceLocale,
					TargetLocale:    locale,
					TextSHA256:      textSum,
					PlaceholderHash: job.BoundPlaceholderHash,
				}
				translated, ok, err := r.cache.Get(ctx, key)
				if err == nil && ok {
					cached[i] = translated
					cacheHit[i] = true
				} else {
					uncachedIdx = append(uncachedIdx, i)
				}
			}
		} else {
			for i := range group {
				uncachedIdx = append(uncachedIdx, i)
			}
		}

		// Call the provider for uncached texts with bounded retries (TR-007).
		if len(uncachedIdx) > 0 {
			uncachedTexts := make([]string, len(uncachedIdx))
			for j, idx := range uncachedIdx {
				uncachedTexts[j] = texts[idx]
			}
			translated, err := r.callWithRetries(ctx, job.SourceLocale, locale, uncachedTexts, credential)
			if err != nil {
				jobResult.Errors = append(jobResult.Errors, JobError{
					Locale: locale, Code: "provider_failed", Message: err.Error(),
				})
				job.Progress.FailedPairs += len(uncachedIdx)
				// Any final provider failure aborts the apply (TR-005/TR-007).
				return nil, jobResult
			}
			job.Progress.ProviderCalls++
			for j, idx := range uncachedIdx {
				cached[idx] = translated[j]
				cacheHit[idx] = true
				if r.cache != nil {
					uc := group[idx]
					key := CacheKey{
						ApplicationSlug: job.ApplicationSlug,
						Provider:        r.provider.Name(),
						SourceLocale:    job.SourceLocale,
						TargetLocale:    locale,
						TextSHA256:      sha256Sum(uc.cell.SourceValue),
						PlaceholderHash: job.BoundPlaceholderHash,
					}
					_ = r.cache.Put(ctx, key, translated[j], 24*time.Hour)
				}
			}
		}

		// Restore placeholders and validate token multisets (TR-006).
		for i, uc := range group {
			if !cacheHit[i] {
				continue
			}
			restored := protected[i].restore(cached[i])
			if err := r.placeholder.ValidateTranslation(uc.cell.SourceValue, restored, uc.cell.TranslationKey, locale); err != nil {
				jobResult.Errors = append(jobResult.Errors, JobError{
					NamespaceSlug:  uc.cell.NamespaceSlug,
					TranslationKey: uc.cell.TranslationKey,
					Locale:         locale,
					Code:           "placeholder_mismatch",
					Message:        err.Error(),
				})
				job.Progress.FailedPairs++
				// A placeholder mismatch aborts the atomic job without
				// database writes (TR-006).
				return nil, jobResult
			}
			results = append(results, ApplyResult{
				NamespaceSlug:  uc.cell.NamespaceSlug,
				TranslationKey: uc.cell.TranslationKey,
				Locale:         locale,
				Value:          restored,
			})
			job.Progress.CompletedPairs++
		}
	}

	return results, jobResult
}

// callWithRetries calls the provider with bounded retries, exponential
// backoff, jitter, and Retry-After support (P6-006, TR-007). Permanent 4xx
// errors do not retry; network/429/5xx errors retry up to MaxAttempts.
func (r *Runner) callWithRetries(ctx context.Context, sourceLocale, targetLocale string, texts []string, credential string) ([]string, error) {
	var lastErr error
	for attempt := 0; attempt < r.retry.MaxAttempts; attempt++ {
		if attempt > 0 {
			backoff := r.backoff(attempt)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
		}
		resp, err := r.provider.Translate(ctx, TranslateRequest{
			SourceLocale: sourceLocale,
			TargetLocale: targetLocale,
			Texts:        texts,
			Credential:   credential,
		})
		if err == nil {
			if len(resp.Texts) != len(texts) {
				return nil, fmt.Errorf("autotranslate: provider returned %d texts for %d inputs", len(resp.Texts), len(texts))
			}
			return resp.Texts, nil
		}
		lastErr = err
		if errors.Is(err, ErrProviderPermanent) {
			// Permanent 4xx does not retry (TR-007).
			return nil, err
		}
		if !errors.Is(err, ErrProviderRetriable) {
			return nil, err
		}
		// Retriable: honor Retry-After when the provider supplied one.
		if resp != nil && resp.RetryAfter > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(resp.RetryAfter):
			}
		}
	}
	return nil, fmt.Errorf("autotranslate: provider exhausted %d attempts: %w", r.retry.MaxAttempts, lastErr)
}

// backoff computes the exponential backoff with jitter for one retry attempt.
func (r *Runner) backoff(attempt int) time.Duration {
	backoff := r.retry.BaseBackoff
	for i := 1; i < attempt; i++ {
		backoff *= 2
		if backoff > r.retry.MaxBackoff {
			backoff = r.retry.MaxBackoff
			break
		}
	}
	jitter := time.Duration(r.rng.Float64() * r.retry.JitterFraction * float64(backoff))
	return backoff + jitter
}

// CancelJob cancels a job (P6-010, TR-009). Pre-apply cancellation writes
// nothing; apply-time cancellation returns ErrCancellationRejected (409).
func (r *Runner) CancelJob(ctx context.Context, jobID string) error {
	job, err := r.jobs.Get(ctx, jobID)
	if err != nil {
		return fmt.Errorf("autotranslate: get job: %w", err)
	}
	switch job.State {
	case StateQueued, StateRunning:
		// Pre-apply cancellation prevents database writes (TR-009).
		return r.jobs.Complete(ctx, jobID, StateCanceled, &JobResult{})
	case StateApplying:
		// Once applying starts, cancellation returns 409 (TR-009).
		return fmt.Errorf("%w: job %s is already applying", ErrCancellationRejected, jobID)
	case StateSucceeded, StateFailed, StateCanceled:
		return fmt.Errorf("%w: job %s is already %s", ErrInvalidJob, jobID, job.State)
	default:
		return fmt.Errorf("%w: unknown state %s", ErrInvalidJob, job.State)
	}
}

// sha256Sum returns the hex SHA-256 of one string.
func sha256Sum(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
