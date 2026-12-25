package autotranslate

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// fakeProvider is a test Provider with programmable behavior.
type fakeProvider struct {
	mu            sync.Mutex
	name          string
	supported     map[string]bool
	translateFn   func(req TranslateRequest) (*TranslateResponse, error)
	callCount     int
	calls         []TranslateRequest
}

func newFakeProvider(name string, supportedLocales ...string) *fakeProvider {
	supported := make(map[string]bool)
	for _, locale := range supportedLocales {
		supported[locale] = true
	}
	return &fakeProvider{
		name:      name,
		supported: supported,
		translateFn: func(req TranslateRequest) (*TranslateResponse, error) {
			out := make([]string, len(req.Texts))
			for i, text := range req.Texts {
				out[i] = fmt.Sprintf("[%s]%s", req.TargetLocale, text)
			}
			return &TranslateResponse{Texts: out}, nil
		},
	}
}

func (f *fakeProvider) Name() string { return f.name }

func (f *fakeProvider) SupportsLocale(locale string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.supported[locale]
}

func (f *fakeProvider) Translate(ctx context.Context, req TranslateRequest) (*TranslateResponse, error) {
	f.mu.Lock()
	f.callCount++
	f.calls = append(f.calls, req)
	fn := f.translateFn
	f.mu.Unlock()
	return fn(req)
}

func (f *fakeProvider) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.callCount
}

// fakeJobStore is an in-memory JobStore for tests.
type fakeJobStore struct {
	mu   sync.Mutex
	jobs map[string]*Job
}

func newFakeJobStore() *fakeJobStore {
	return &fakeJobStore{jobs: make(map[string]*Job)}
}

func (s *fakeJobStore) Create(_ context.Context, job *Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[job.ID] = job
	return nil
}

func (s *fakeJobStore) Get(_ context.Context, id string) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok {
		return nil, ErrJobNotFound
	}
	return job, nil
}

func (s *fakeJobStore) UpdateState(_ context.Context, id, state string, progress JobProgress) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok {
		return ErrJobNotFound
	}
	job.State = state
	job.Progress = progress
	return nil
}

func (s *fakeJobStore) Complete(_ context.Context, id, finalState string, result *JobResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok {
		return ErrJobNotFound
	}
	job.State = finalState
	job.Result = result
	return nil
}

func (s *fakeJobStore) List(_ context.Context, applicationSlug string, limit int, afterID string) ([]*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Job
	for _, job := range s.jobs {
		if job.ApplicationSlug == applicationSlug {
			out = append(out, job)
		}
	}
	return out, nil
}

// fakeEligibility is a test EligibilityChecker returning fixed cells.
type fakeEligibility struct {
	cells    []EligibleCell
	warnings []string
	err      error
}

func (f *fakeEligibility) Plan(_ context.Context, req EligibilityRequest) ([]EligibleCell, []string, error) {
	if f.err != nil {
		return nil, nil, f.err
	}
	return f.cells, f.warnings, nil
}

func TestPlaceholderPolicyDefaults(t *testing.T) {
	t.Parallel()
	policy, err := PlaceholderPolicy{}.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// Default patterns: {{name}}, ${name}, %s, {0}. Tokens are returned in
	// sorted order (multiset comparison).
	tokens := policy.ExtractTokens("Hello {{name}}, you have {0} new messages at ${url} — 100%s")
	want := []string{"${url}", "%s", "{0}", "{{name}}"} // ASCII-sorted
	if len(tokens) != len(want) {
		t.Fatalf("tokens = %v, want %v", tokens, want)
	}
	for i, w := range want {
		if tokens[i] != w {
			t.Fatalf("token %d = %q, want %q (tokens: %v)", i, tokens[i], w, tokens)
		}
	}
}

func TestPlaceholderPolicyValidateTranslation(t *testing.T) {
	t.Parallel()
	policy, err := PlaceholderPolicy{}.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// Equivalent multiset (word order changed) passes (TR-006).
	if err := policy.ValidateTranslation("Hello {{name}}!", "{{name}} Hallo!", "k", "de"); err != nil {
		t.Fatalf("reordered tokens should pass: %v", err)
	}

	// Missing token fails (TR-006).
	if err := policy.ValidateTranslation("Hello {{name}}!", "Hallo!", "k", "de"); !errors.Is(err, ErrPlaceholderMismatch) {
		t.Fatalf("missing token: expected ErrPlaceholderMismatch, got %v", err)
	}

	// Extra token fails.
	if err := policy.ValidateTranslation("Hello!", "Hallo {{name}}!", "k", "de"); !errors.Is(err, ErrPlaceholderMismatch) {
		t.Fatalf("extra token: expected ErrPlaceholderMismatch, got %v", err)
	}

	// Repeated tokens: multiset must match exactly.
	if err := policy.ValidateTranslation("{{a}} {{a}}", "{{a}}", "k", "de"); !errors.Is(err, ErrPlaceholderMismatch) {
		t.Fatalf("repeated token count mismatch: expected ErrPlaceholderMismatch, got %v", err)
	}
	if err := policy.ValidateTranslation("{{a}} {{a}}", "{{a}} {{a}}", "k", "de"); err != nil {
		t.Fatalf("repeated tokens preserved: %v", err)
	}
}

func TestPlaceholderPolicyProtectRestore(t *testing.T) {
	t.Parallel()
	policy, err := PlaceholderPolicy{}.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	protected, restore := policy.ProtectTokens("Hello {{name}}, see {0}")
	// The protected text must not contain the raw tokens.
	if protected == "Hello {{name}}, see {0}" {
		t.Fatal("protected text still contains raw tokens")
	}
	// Simulate a provider that reorders words but keeps sentinels intact.
	translated := restore("see {0} — {{name}} Hello")
	// After restore, the original tokens are back.
	if err := policy.ValidateTranslation("Hello {{name}}, see {0}", translated, "k", "de"); err != nil {
		t.Fatalf("restored translation should validate: %v (translated: %q)", err, translated)
	}
}

func TestPlaceholderPolicyHash(t *testing.T) {
	t.Parallel()
	p1, _ := PlaceholderPolicy{}.Compile()
	p2, _ := PlaceholderPolicy{Patterns: []string{`\{\{[a-z]+\}\}`}}.Compile()
	if p1.Hash() == p2.Hash() {
		t.Fatal("different policies must have different hashes (TR-005 bound precondition)")
	}
	p1b, _ := PlaceholderPolicy{}.Compile()
	if p1.Hash() != p1b.Hash() {
		t.Fatal("identical policies must have identical hashes")
	}
}

func TestDeduplicator(t *testing.T) {
	t.Parallel()
	d := NewDeduplicator()

	// Same source text + same target locale = duplicate (TR-008).
	_, isNew := d.Add("hello", "de", 0)
	if !isNew {
		t.Fatal("first add should be new")
	}
	_, isNew = d.Add("hello", "de", 1)
	if isNew {
		t.Fatal("identical pair should be deduplicated")
	}
	// Same text, different locale = unique.
	_, isNew = d.Add("hello", "fr", 2)
	if !isNew {
		t.Fatal("same text different locale should be unique")
	}
	// Different text, same locale = unique.
	_, isNew = d.Add("world", "de", 3)
	if !isNew {
		t.Fatal("different text same locale should be unique")
	}

	if d.Len() != 3 {
		t.Fatalf("unique pairs = %d, want 3", d.Len())
	}
}

func TestCacheKeyIsolation(t *testing.T) {
	t.Parallel()
	base := CacheKey{
		ApplicationSlug: "app00",
		Provider:        "google",
		SourceLocale:    "en",
		TargetLocale:    "de",
		TextSHA256:      "abc",
		PlaceholderHash: "def",
	}
	// Cross-application isolation (TR-008): same content, different app =
	// different cache key.
	other := base
	other.ApplicationSlug = "app01"
	if base.Hash() == other.Hash() {
		t.Fatal("cache keys must be isolated across applications (TR-008)")
	}
	// Different placeholder policy = different key.
	otherPolicy := base
	otherPolicy.PlaceholderHash = "xyz"
	if base.Hash() == otherPolicy.Hash() {
		t.Fatal("cache keys must bind the placeholder policy (TR-008)")
	}
}

func TestRetryPolicyPermanentNoRetry(t *testing.T) {
	t.Parallel()
	provider := newFakeProvider("google", "en", "de")
	provider.translateFn = func(req TranslateRequest) (*TranslateResponse, error) {
		return nil, fmt.Errorf("%w: invalid API key", ErrProviderPermanent)
	}
	store := newFakeJobStore()
	eligible := &fakeEligibility{}
	runner, err := NewRunner(provider, eligible, store,
		func(ctx context.Context, job *Job, results []ApplyResult) error { return nil },
		nil,
		WithRetryPolicy(RetryPolicy{MaxAttempts: 4, BaseBackoff: time.Millisecond, MaxBackoff: 10 * time.Millisecond}),
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	_, err = runner.callWithRetries(context.Background(), "en", "de", []string{"hello"}, "cred")
	if !errors.Is(err, ErrProviderPermanent) {
		t.Fatalf("expected ErrProviderPermanent, got %v", err)
	}
	if provider.Calls() != 1 {
		t.Fatalf("permanent error must not retry (TR-007): calls = %d, want 1", provider.Calls())
	}
}

func TestRetryPolicyRetriableEventuallySucceeds(t *testing.T) {
	t.Parallel()
	provider := newFakeProvider("google", "en", "de")
	attempt := 0
	provider.translateFn = func(req TranslateRequest) (*TranslateResponse, error) {
		attempt++
		if attempt < 3 {
			return nil, fmt.Errorf("%w: 503", ErrProviderRetriable)
		}
		out := make([]string, len(req.Texts))
		for i, text := range req.Texts {
			out[i] = "ok:" + text
		}
		return &TranslateResponse{Texts: out}, nil
	}
	store := newFakeJobStore()
	eligible := &fakeEligibility{}
	runner, err := NewRunner(provider, eligible, store,
		func(ctx context.Context, job *Job, results []ApplyResult) error { return nil },
		nil,
		WithRetryPolicy(RetryPolicy{MaxAttempts: 4, BaseBackoff: time.Millisecond, MaxBackoff: 10 * time.Millisecond}),
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	texts, err := runner.callWithRetries(context.Background(), "en", "de", []string{"hello"}, "cred")
	if err != nil {
		t.Fatalf("expected eventual success, got %v", err)
	}
	if len(texts) != 1 || texts[0] != "ok:hello" {
		t.Fatalf("texts = %v, want [ok:hello]", texts)
	}
	if provider.Calls() != 3 {
		t.Fatalf("calls = %d, want 3 (2 retriable failures + 1 success)", provider.Calls())
	}
}

func TestRetryPolicyExhausted(t *testing.T) {
	t.Parallel()
	provider := newFakeProvider("google", "en", "de")
	provider.translateFn = func(req TranslateRequest) (*TranslateResponse, error) {
		return nil, fmt.Errorf("%w: 429", ErrProviderRetriable)
	}
	store := newFakeJobStore()
	eligible := &fakeEligibility{}
	runner, err := NewRunner(provider, eligible, store,
		func(ctx context.Context, job *Job, results []ApplyResult) error { return nil },
		nil,
		WithRetryPolicy(RetryPolicy{MaxAttempts: 3, BaseBackoff: time.Millisecond, MaxBackoff: 10 * time.Millisecond}),
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	_, err = runner.callWithRetries(context.Background(), "en", "de", []string{"hello"}, "cred")
	if err == nil {
		t.Fatal("expected exhaustion error")
	}
	if provider.Calls() != 3 {
		t.Fatalf("calls = %d, want 3 (MaxAttempts)", provider.Calls())
	}
}

func TestCancelJobStateMachine(t *testing.T) {
	t.Parallel()
	store := newFakeJobStore()
	provider := newFakeProvider("google", "en", "de")
	eligible := &fakeEligibility{}
	runner, err := NewRunner(provider, eligible, store,
		func(ctx context.Context, job *Job, results []ApplyResult) error { return nil },
		nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	ctx := context.Background()

	// Queued job can be canceled (TR-009: pre-apply cancellation writes nothing).
	queued := &Job{ID: "job1", ApplicationSlug: "app00", State: StateQueued}
	_ = store.Create(ctx, queued)
	if err := runner.CancelJob(ctx, "job1"); err != nil {
		t.Fatalf("cancel queued: %v", err)
	}
	job, _ := store.Get(ctx, "job1")
	if job.State != StateCanceled {
		t.Fatalf("state = %s, want canceled", job.State)
	}

	// Applying job cannot be canceled (TR-009: returns 409).
	applying := &Job{ID: "job2", ApplicationSlug: "app00", State: StateApplying}
	_ = store.Create(ctx, applying)
	if err := runner.CancelJob(ctx, "job2"); !errors.Is(err, ErrCancellationRejected) {
		t.Fatalf("cancel applying: expected ErrCancellationRejected, got %v", err)
	}

	// Succeeded job cannot be canceled.
	succeeded := &Job{ID: "job3", ApplicationSlug: "app00", State: StateSucceeded}
	_ = store.Create(ctx, succeeded)
	if err := runner.CancelJob(ctx, "job3"); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("cancel succeeded: expected ErrInvalidJob, got %v", err)
	}
}

func TestRunJobSuccess(t *testing.T) {
	t.Parallel()
	provider := newFakeProvider("google", "en", "de", "fr")
	store := newFakeJobStore()
	eligible := &fakeEligibility{}
	var applied []ApplyResult
	var published []ApplyResult
	runner, err := NewRunner(provider, eligible, store,
		func(ctx context.Context, job *Job, results []ApplyResult) error {
			applied = results
			return nil
		},
		func(ctx context.Context, job *Job, results []ApplyResult) {
			published = results
		},
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	ctx := context.Background()

	job := &Job{
		ID: "job1", ApplicationSlug: "app00", State: StateQueued,
		SourceLocale: "en", BoundPlaceholderHash: runner.placeholder.Hash(),
	}
	_ = store.Create(ctx, job)

	cells := []EligibleCell{
		{NamespaceSlug: "ns000", TranslationKey: "hello", Locale: "de", SourceValue: "Hello {{name}}"},
		{NamespaceSlug: "ns000", TranslationKey: "hello", Locale: "fr", SourceValue: "Hello {{name}}"},
		// Duplicate pair (same text + locale) — deduplicated (TR-008).
		{NamespaceSlug: "ns001", TranslationKey: "hello2", Locale: "de", SourceValue: "Hello {{name}}"},
	}

	if err := runner.RunJob(ctx, "job1", cells, "cred"); err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	final, _ := store.Get(ctx, "job1")
	if final.State != StateSucceeded {
		t.Fatalf("state = %s, want succeeded (result: %+v)", final.State, final.Result)
	}

	// The duplicate de pair was deduplicated: 2 unique pairs, not 3.
	if len(applied) != 2 {
		t.Fatalf("applied = %d, want 2 (deduplicated)", len(applied))
	}
	// Post-commit publication fired after the apply (P6-010, RT-003).
	if len(published) != 2 {
		t.Fatalf("published = %d, want 2 (post-commit only)", len(published))
	}
}

func TestRunJobPlaceholderMismatchAborts(t *testing.T) {
	t.Parallel()
	provider := newFakeProvider("google", "en", "de")
	// Provider drops the placeholder token.
	provider.translateFn = func(req TranslateRequest) (*TranslateResponse, error) {
		out := make([]string, len(req.Texts))
		for i := range req.Texts {
			out[i] = "Hallo" // token dropped
		}
		return &TranslateResponse{Texts: out}, nil
	}
	store := newFakeJobStore()
	eligible := &fakeEligibility{}
	applyCalled := false
	runner, err := NewRunner(provider, eligible, store,
		func(ctx context.Context, job *Job, results []ApplyResult) error {
			applyCalled = true
			return nil
		},
		nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	ctx := context.Background()

	job := &Job{
		ID: "job1", ApplicationSlug: "app00", State: StateQueued,
		SourceLocale: "en", BoundPlaceholderHash: runner.placeholder.Hash(),
	}
	_ = store.Create(ctx, job)

	cells := []EligibleCell{
		{NamespaceSlug: "ns000", TranslationKey: "hello", Locale: "de", SourceValue: "Hello {{name}}"},
	}

	// The placeholder mismatch aborts without writes (TR-006).
	_ = runner.RunJob(ctx, "job1", cells, "cred")
	if applyCalled {
		t.Fatal("apply must not be called when placeholder validation fails (TR-006)")
	}
	final, _ := store.Get(ctx, "job1")
	if final.State != StateFailed {
		t.Fatalf("state = %s, want failed", final.State)
	}
}

func TestRunJobApplyFailureAborts(t *testing.T) {
	t.Parallel()
	provider := newFakeProvider("google", "en", "de")
	store := newFakeJobStore()
	eligible := &fakeEligibility{}
	runner, err := NewRunner(provider, eligible, store,
		func(ctx context.Context, job *Job, results []ApplyResult) error {
			return fmt.Errorf("%w: structure revision changed", ErrRevisionChanged)
		},
		nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	ctx := context.Background()

	job := &Job{
		ID: "job1", ApplicationSlug: "app00", State: StateQueued,
		SourceLocale: "en", BoundPlaceholderHash: runner.placeholder.Hash(),
	}
	_ = store.Create(ctx, job)

	cells := []EligibleCell{
		{NamespaceSlug: "ns000", TranslationKey: "hello", Locale: "de", SourceValue: "Hello"},
	}

	err = runner.RunJob(ctx, "job1", cells, "cred")
	if !errors.Is(err, ErrRevisionChanged) {
		t.Fatalf("expected ErrRevisionChanged, got %v", err)
	}
	final, _ := store.Get(ctx, "job1")
	if final.State != StateFailed {
		t.Fatalf("state = %s, want failed (TR-005: bound revision change aborts)", final.State)
	}
}

func TestRunJobUnsupportedLocaleSkipped(t *testing.T) {
	t.Parallel()
	provider := newFakeProvider("google", "en", "de") // fr NOT supported
	store := newFakeJobStore()
	eligible := &fakeEligibility{}
	var applied []ApplyResult
	runner, err := NewRunner(provider, eligible, store,
		func(ctx context.Context, job *Job, results []ApplyResult) error {
			applied = results
			return nil
		},
		nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	ctx := context.Background()

	job := &Job{
		ID: "job1", ApplicationSlug: "app00", State: StateQueued,
		SourceLocale: "en", BoundPlaceholderHash: runner.placeholder.Hash(),
	}
	_ = store.Create(ctx, job)

	cells := []EligibleCell{
		{NamespaceSlug: "ns000", TranslationKey: "hello", Locale: "de", SourceValue: "Hello"},
		{NamespaceSlug: "ns000", TranslationKey: "hello", Locale: "fr", SourceValue: "Hello"},
	}

	if err := runner.RunJob(ctx, "job1", cells, "cred"); err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	// Only the supported locale is applied; the unsupported one is skipped
	// with a warning (TR-002/TR-003).
	if len(applied) != 1 {
		t.Fatalf("applied = %d, want 1 (unsupported locale skipped)", len(applied))
	}
	if applied[0].Locale != "de" {
		t.Fatalf("applied locale = %s, want de", applied[0].Locale)
	}
	final, _ := store.Get(ctx, "job1")
	if final.Result == nil || len(final.Result.Warnings) == 0 {
		t.Fatal("expected a warning for the unsupported locale (TR-002)")
	}
}

func TestCredentialFingerprintRedaction(t *testing.T) {
	t.Parallel()
	fp := CredentialFingerprint("super-secret-key")
	if fp == "super-secret-key" {
		t.Fatal("fingerprint must not contain the credential (SEC-003)")
	}
	if len(fp) != 16 {
		t.Fatalf("fingerprint length = %d, want 16", len(fp))
	}
	// Deterministic.
	if CredentialFingerprint("super-secret-key") != fp {
		t.Fatal("fingerprint must be deterministic")
	}
}
