package conformance

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/autotranslate"
)

// AutoTranslationSuite is the executable mapping for `make conformance
// SUITE=auto_translation` (implementation plan P6-001..P6-010, REQ TR-001..
// TR-009). It runs the auto-translation domain (internal/autotranslate)
// through its ports with a fake provider, proving placeholder safety,
// deduplication, bounded retries, cancellation, and atomic apply semantics.
func AutoTranslationSuite() Suite {
	return Suite{
		Name:           "auto_translation",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "placeholder_token_multiset_preserved", Requirements: []string{"TR-006"}, Run: atPlaceholderPreserved},
			{Name: "placeholder_mismatch_aborts_without_writes", Requirements: []string{"TR-005", "TR-006"}, Run: atPlaceholderMismatchAborts},
			{Name: "deduplication_reduces_provider_calls", Requirements: []string{"TR-008"}, Run: atDeduplication},
			{Name: "permanent_provider_error_does_not_retry", Requirements: []string{"TR-007"}, Run: atPermanentNoRetry},
			{Name: "retriable_error_bounded_retries", Requirements: []string{"TR-007"}, Run: atRetriableBounded},
			{Name: "pre_apply_cancellation_writes_nothing", Requirements: []string{"TR-009"}, Run: atPreApplyCancellation},
			{Name: "apply_time_cancellation_rejected", Requirements: []string{"TR-009"}, Run: atApplyTimeCancellationRejected},
			{Name: "unsupported_locale_warns_and_skips", Requirements: []string{"TR-002", "TR-003"}, Run: atUnsupportedLocaleSkips},
			{Name: "bound_revision_change_aborts_apply", Requirements: []string{"TR-005", "DOM-011"}, Run: atBoundRevisionAborts},
			{Name: "post_commit_publication_only_after_apply", Requirements: []string{"TR-009", "RT-003"}, Run: atPostCommitPublication},
			{Name: "cache_key_cross_application_isolation", Requirements: []string{"TR-008"}, Run: atCacheIsolation},
			{Name: "credential_fingerprint_redaction", Requirements: []string{"TR-001", "SEC-003"}, Run: atCredentialRedaction},
		},
	}
}

// atTestProvider is a conformance-test provider with programmable behavior.
type atTestProvider struct {
	name        string
	supported   map[string]bool
	translateFn func(req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error)
	callCount   int
}

func newATProvider(name string, supported ...string) *atTestProvider {
	sup := make(map[string]bool)
	for _, l := range supported {
		sup[l] = true
	}
	return &atTestProvider{
		name:      name,
		supported: sup,
		translateFn: func(req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error) {
			out := make([]string, len(req.Texts))
			copy(out, req.Texts)
			return &autotranslate.TranslateResponse{Texts: out}, nil
		},
	}
}

func (p *atTestProvider) Name() string { return p.name }
func (p *atTestProvider) SupportsLocale(locale string) bool { return p.supported[locale] }
func (p *atTestProvider) Translate(ctx context.Context, req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error) {
	p.callCount++
	return p.translateFn(req)
}

// atJobStore is an in-memory job store for conformance tests.
type atJobStore struct {
	jobs map[string]*autotranslate.Job
}

func newATJobStore() *atJobStore { return &atJobStore{jobs: make(map[string]*autotranslate.Job)} }
func (s *atJobStore) Create(_ context.Context, job *autotranslate.Job) error { s.jobs[job.ID] = job; return nil }
func (s *atJobStore) Get(_ context.Context, id string) (*autotranslate.Job, error) {
	j, ok := s.jobs[id]
	if !ok {
		return nil, autotranslate.ErrJobNotFound
	}
	return j, nil
}
func (s *atJobStore) UpdateState(_ context.Context, id, state string, progress autotranslate.JobProgress) error {
	j, ok := s.jobs[id]
	if !ok {
		return autotranslate.ErrJobNotFound
	}
	j.State = state
	j.Progress = progress
	return nil
}
func (s *atJobStore) Complete(_ context.Context, id, finalState string, result *autotranslate.JobResult) error {
	j, ok := s.jobs[id]
	if !ok {
		return autotranslate.ErrJobNotFound
	}
	j.State = finalState
	j.Result = result
	return nil
}
func (s *atJobStore) List(_ context.Context, app string, limit int, afterID string) ([]*autotranslate.Job, error) {
	var out []*autotranslate.Job
	for _, j := range s.jobs {
		if j.ApplicationSlug == app {
			out = append(out, j)
		}
	}
	return out, nil
}

// atEligibility is a fixed-cell eligibility checker.
type atEligibility struct {
	cells []autotranslate.EligibleCell
}

func (e *atEligibility) Plan(_ context.Context, req autotranslate.EligibilityRequest) ([]autotranslate.EligibleCell, []string, error) {
	return e.cells, nil, nil
}

func atPlaceholderPreserved(t *testing.T, ctx *Context) {
	policy, err := autotranslate.PlaceholderPolicy{}.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	// Word order may change; the token multiset must be equivalent (TR-006).
	if err := policy.ValidateTranslation("Hello {{name}}!", "{{name}} Hallo!", "k", "de"); err != nil {
		t.Fatalf("reordered tokens should pass: %v", err)
	}
	if err := policy.ValidateTranslation("Hello {{name}}!", "Hallo!", "k", "de"); !errors.Is(err, autotranslate.ErrPlaceholderMismatch) {
		t.Fatalf("missing token: expected ErrPlaceholderMismatch, got %v", err)
	}
}

func atPlaceholderMismatchAborts(t *testing.T, ctx *Context) {
	provider := newATProvider("google", "en", "de")
	provider.translateFn = func(req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error) {
		out := make([]string, len(req.Texts))
		for i := range req.Texts {
			out[i] = "Hallo" // drops the placeholder token
		}
		return &autotranslate.TranslateResponse{Texts: out}, nil
	}
	store := newATJobStore()
	applyCalled := false
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error {
			applyCalled = true
			return nil
		}, nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateQueued, SourceLocale: "en", BoundPlaceholderHash: mustPlaceholderHash(t)}
	_ = store.Create(bg, job)
	cells := []autotranslate.EligibleCell{{NamespaceSlug: "ns000", TranslationKey: "hello", Locale: "de", SourceValue: "Hello {{name}}"}}
	_ = runner.RunJob(bg, "job1", cells, "cred")
	if applyCalled {
		t.Fatal("apply must not be called when placeholder validation fails (TR-006)")
	}
	final, _ := store.Get(bg, "job1")
	if final.State != autotranslate.StateFailed {
		t.Fatalf("state = %s, want failed", final.State)
	}
}

func atDeduplication(t *testing.T, ctx *Context) {
	d := autotranslate.NewDeduplicator()
	_, first := d.Add("hello", "de", 0)
	_, dup := d.Add("hello", "de", 1)
	_, otherLocale := d.Add("hello", "fr", 2)
	if !first || dup || !otherLocale {
		t.Fatalf("dedup: first=%v dup=%v otherLocale=%v, want true/false/true (TR-008)", first, dup, otherLocale)
	}
	if d.Len() != 2 {
		t.Fatalf("unique = %d, want 2", d.Len())
	}
}

func atPermanentNoRetry(t *testing.T, ctx *Context) {
	provider := newATProvider("google", "en", "de")
	provider.translateFn = func(req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error) {
		return nil, fmt.Errorf("%w: invalid key", autotranslate.ErrProviderPermanent)
	}
	store := newATJobStore()
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error { return nil }, nil,
		autotranslate.WithRetryPolicy(autotranslate.RetryPolicy{MaxAttempts: 4, BaseBackoff: time.Millisecond, MaxBackoff: 10 * time.Millisecond}),
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	// Permanent 4xx does not retry (TR-007). We verify via the provider call
	// count through a job run.
	bg := context.Background()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateQueued, SourceLocale: "en", BoundPlaceholderHash: mustPlaceholderHash(t)}
	_ = store.Create(bg, job)
	cells := []autotranslate.EligibleCell{{NamespaceSlug: "ns000", TranslationKey: "k", Locale: "de", SourceValue: "Hello"}}
	_ = runner.RunJob(bg, "job1", cells, "cred")
	if provider.callCount != 1 {
		t.Fatalf("permanent error must not retry (TR-007): calls = %d, want 1", provider.callCount)
	}
}

func atRetriableBounded(t *testing.T, ctx *Context) {
	provider := newATProvider("google", "en", "de")
	provider.translateFn = func(req autotranslate.TranslateRequest) (*autotranslate.TranslateResponse, error) {
		return nil, fmt.Errorf("%w: 429", autotranslate.ErrProviderRetriable)
	}
	store := newATJobStore()
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error { return nil }, nil,
		autotranslate.WithRetryPolicy(autotranslate.RetryPolicy{MaxAttempts: 3, BaseBackoff: time.Millisecond, MaxBackoff: 10 * time.Millisecond}),
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateQueued, SourceLocale: "en", BoundPlaceholderHash: mustPlaceholderHash(t)}
	_ = store.Create(bg, job)
	cells := []autotranslate.EligibleCell{{NamespaceSlug: "ns000", TranslationKey: "k", Locale: "de", SourceValue: "Hello"}}
	_ = runner.RunJob(bg, "job1", cells, "cred")
	if provider.callCount != 3 {
		t.Fatalf("retriable error must exhaust MaxAttempts (TR-007): calls = %d, want 3", provider.callCount)
	}
	final, _ := store.Get(bg, "job1")
	if final.State != autotranslate.StateFailed {
		t.Fatalf("state = %s, want failed after retry exhaustion", final.State)
	}
}

func atPreApplyCancellation(t *testing.T, ctx *Context) {
	store := newATJobStore()
	provider := newATProvider("google", "en", "de")
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error { return nil }, nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateQueued}
	_ = store.Create(bg, job)
	if err := runner.CancelJob(bg, "job1"); err != nil {
		t.Fatalf("cancel queued: %v", err)
	}
	final, _ := store.Get(bg, "job1")
	if final.State != autotranslate.StateCanceled {
		t.Fatalf("state = %s, want canceled (TR-009)", final.State)
	}
}

func atApplyTimeCancellationRejected(t *testing.T, ctx *Context) {
	store := newATJobStore()
	provider := newATProvider("google", "en", "de")
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error { return nil }, nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateApplying}
	_ = store.Create(bg, job)
	if err := runner.CancelJob(bg, "job1"); !errors.Is(err, autotranslate.ErrCancellationRejected) {
		t.Fatalf("cancel applying: expected ErrCancellationRejected (409), got %v (TR-009)", err)
	}
}

func atUnsupportedLocaleSkips(t *testing.T, ctx *Context) {
	provider := newATProvider("google", "en", "de") // fr not supported
	store := newATJobStore()
	var applied []autotranslate.ApplyResult
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error {
			applied = results
			return nil
		}, nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateQueued, SourceLocale: "en", BoundPlaceholderHash: mustPlaceholderHash(t)}
	_ = store.Create(bg, job)
	cells := []autotranslate.EligibleCell{
		{NamespaceSlug: "ns000", TranslationKey: "k", Locale: "de", SourceValue: "Hello"},
		{NamespaceSlug: "ns000", TranslationKey: "k", Locale: "fr", SourceValue: "Hello"},
	}
	if err := runner.RunJob(bg, "job1", cells, "cred"); err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if len(applied) != 1 || applied[0].Locale != "de" {
		t.Fatalf("applied = %+v, want only de (TR-002/TR-003: unsupported locale warns and skips)", applied)
	}
	final, _ := store.Get(bg, "job1")
	if final.Result == nil || len(final.Result.Warnings) == 0 {
		t.Fatal("expected a warning for the unsupported locale (TR-002)")
	}
}

func atBoundRevisionAborts(t *testing.T, ctx *Context) {
	provider := newATProvider("google", "en", "de")
	store := newATJobStore()
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error {
			return fmt.Errorf("%w: structure revision changed", autotranslate.ErrRevisionChanged)
		}, nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateQueued, SourceLocale: "en", BoundPlaceholderHash: mustPlaceholderHash(t)}
	_ = store.Create(bg, job)
	cells := []autotranslate.EligibleCell{{NamespaceSlug: "ns000", TranslationKey: "k", Locale: "de", SourceValue: "Hello"}}
	err = runner.RunJob(bg, "job1", cells, "cred")
	if !errors.Is(err, autotranslate.ErrRevisionChanged) {
		t.Fatalf("expected ErrRevisionChanged (TR-005), got %v", err)
	}
	final, _ := store.Get(bg, "job1")
	if final.State != autotranslate.StateFailed {
		t.Fatalf("state = %s, want failed", final.State)
	}
}

func atPostCommitPublication(t *testing.T, ctx *Context) {
	provider := newATProvider("google", "en", "de")
	store := newATJobStore()
	var applied, published []autotranslate.ApplyResult
	runner, err := autotranslate.NewRunner(provider, &atEligibility{}, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error {
			applied = results
			return nil
		},
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) {
			published = results
		},
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	bg := context.Background()
	job := &autotranslate.Job{ID: "job1", ApplicationSlug: "app00", State: autotranslate.StateQueued, SourceLocale: "en", BoundPlaceholderHash: mustPlaceholderHash(t)}
	_ = store.Create(bg, job)
	cells := []autotranslate.EligibleCell{{NamespaceSlug: "ns000", TranslationKey: "k", Locale: "de", SourceValue: "Hello"}}
	if err := runner.RunJob(bg, "job1", cells, "cred"); err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if len(applied) != 1 || len(published) != 1 {
		t.Fatalf("applied=%d published=%d, want 1/1 (RT-003: publish only after commit)", len(applied), len(published))
	}
}

func atCacheIsolation(t *testing.T, ctx *Context) {
	base := autotranslate.CacheKey{ApplicationSlug: "app00", Provider: "google", SourceLocale: "en", TargetLocale: "de", TextSHA256: "abc", PlaceholderHash: "def"}
	other := base
	other.ApplicationSlug = "app01"
	if base.Hash() == other.Hash() {
		t.Fatal("cache keys must be isolated across applications (TR-008)")
	}
}

func atCredentialRedaction(t *testing.T, ctx *Context) {
	fp := autotranslate.CredentialFingerprint("super-secret")
	if fp == "super-secret" {
		t.Fatal("fingerprint must not contain the credential (SEC-003)")
	}
	if len(fp) != 16 {
		t.Fatalf("fingerprint length = %d, want 16", len(fp))
	}
}

// mustPlaceholderHash returns the default placeholder policy hash.
func mustPlaceholderHash(t *testing.T) string {
	t.Helper()
	policy, err := autotranslate.PlaceholderPolicy{}.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return policy.Hash()
}
