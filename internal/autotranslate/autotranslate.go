// Package autotranslate implements the auto-translation vertical slice
// (implementation plan Phase 6, P6-001..P6-010; requirements TR-001..TR-009,
// API-008, AUTH-003, DOM-011, OPS-004, OPS-005, RT-003, SEC-003).
//
// # Scope
//
//   - Provider port (P6-001, TR-001): Google is the sole v1 provider behind
//     the Provider interface. Global and application-overridden credentials
//     follow precedence; reusable secrets are encrypted and redacted.
//   - Source selection (P6-002, TR-002): the application default source
//     locale unless the job explicitly selects another Google-supported
//     locale; missing/empty sources skip with reports; unmapped custom
//     locales warn and skip.
//   - Job state (P6-003, TR-005, TR-009, OPS-005): queued, running, applying,
//     succeeded, failed, canceled states with progress and expiring results.
//   - Target eligibility (P6-004, TR-003, AUTH-003): environment/namespace/
//     locale filters, missing-only default, explicit empty inclusion,
//     non-empty protection, per-namespace source-read/target-write/
//     auto-translate checks.
//   - Direct idempotent job start (P6-005, API-008, TR-004, TR-007): work
//     starts without dry-run/confirmation/budget gates; API-008 ULID
//     single-flight, replay, 409 payload mismatch, 410 expiry; job-result
//     retention (30-day default) must not exceed idempotency retention.
//   - Bounded retries (P6-006, TR-007): network/429/5xx retries with
//     configured limits, backoff, jitter, Retry-After; permanent 4xx does
//     not retry.
//   - Placeholder protection (P6-007, TR-006): default/custom patterns
//     survive translation with equivalent token multisets; mismatch aborts
//     without writes.
//   - Deduplication and cache (P6-008, TR-008): exact in-job pairs are
//     deduplicated; optional application-scoped cache honors its full key,
//     TTL, purge, and cross-application isolation.
//   - Staged atomic apply (P6-009, TR-005, TR-006, DOM-011): accepted results
//     are staged with bounded memory and applied in one transaction after
//     rechecking eligibility; any bound-revision change aborts without
//     writes.
//   - Cancellation and publication (P6-010, TR-009, RT-003, API-008):
//     pre-apply cancellation writes nothing; apply-time cancellation returns
//     409; value events publish only after commit.
//
// # Dependencies
//
// The package depends on the standard library, internal/changefeed,
// internal/idempotency, internal/outbox, and the driver-neutral storage
// contracts, so the same code runs unchanged on SQLite and PostgreSQL
// (ARC-003).
package autotranslate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Job states (TR-009).
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StateApplying  = "applying"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"
	StateCanceled  = "canceled"
)

// Sentinel errors returned by the auto-translation domain.
var (
	ErrInvalidJob          = errors.New("autotranslate: invalid job")
	ErrJobNotFound         = errors.New("autotranslate: job not found")
	ErrCancellationRejected = errors.New("autotranslate: cancellation rejected")
	ErrPlaceholderMismatch = errors.New("autotranslate: placeholder mismatch")
	ErrRevisionChanged     = errors.New("autotranslate: bound revision changed")
	ErrProviderPermanent   = errors.New("autotranslate: permanent provider error")
	ErrProviderRetriable   = errors.New("autotranslate: retriable provider error")
	ErrUnsupportedLocale   = errors.New("autotranslate: unsupported locale")
	ErrEligibilityDenied   = errors.New("autotranslate: eligibility denied")
)

// Provider is the translation provider port (P6-001, TR-001). Google is the
// sole v1 provider; the fake provider in tests implements the same contract.
// All methods are safe for concurrent use.
type Provider interface {
	// Name returns the provider identity (e.g. "google").
	Name() string
	// SupportsLocale reports whether the provider maps the locale.
	SupportsLocale(locale string) bool
	// Translate translates one batch of source texts from sourceLocale to
	// targetLocale. The provider returns one translated text per input, in
	// order. Retriable failures return ErrProviderRetriable (wrapped);
	// permanent failures return ErrProviderPermanent (wrapped).
	Translate(ctx context.Context, req TranslateRequest) (*TranslateResponse, error)
}

// TranslateRequest is one provider translate call.
type TranslateRequest struct {
	SourceLocale string
	TargetLocale string
	Texts        []string
	// Credential is the effective provider credential (global or
	// application-overridden, P6-001 precedence). Never logged or returned.
	Credential string
}

// TranslateResponse is one provider translate answer.
type TranslateResponse struct {
	Texts []string
	// RetryAfter optionally carries the provider's Retry-After hint (TR-007).
	RetryAfter time.Duration
}

// Default placeholder patterns (TR-006): {{name}}, ${name}, %s, {0}.
var defaultPlaceholderPatterns = []string{
	`\{\{[A-Za-z_][A-Za-z0-9_]*\}\}`, // {{name}}
	`\$\{[A-Za-z_][A-Za-z0-9_]*\}`,   // ${name}
	`%[sdv]`,                          // %s %d %v
	`\{[0-9]+\}`,                      // {0} {1} ...
}

// PlaceholderPolicy is the application-configured placeholder protection
// policy (TR-006, P6-007).
type PlaceholderPolicy struct {
	// Patterns are the regex patterns whose matches are protected tokens.
	// Empty means the defaults apply.
	Patterns []string
	// compiled caches the compiled patterns; built by Compile().
	compiled []*regexp.Regexp
}

// Compile builds the effective placeholder policy, compiling the configured
// patterns or the defaults when none are configured.
func (p PlaceholderPolicy) Compile() (PlaceholderPolicy, error) {
	patterns := p.Patterns
	if len(patterns) == 0 {
		patterns = defaultPlaceholderPatterns
	}
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, pattern := range patterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return PlaceholderPolicy{}, fmt.Errorf("autotranslate: invalid placeholder pattern %q: %w", pattern, err)
		}
		compiled = append(compiled, re)
	}
	p.Patterns = patterns
	p.compiled = compiled
	return p, nil
}

// Hash returns the placeholder-policy hash bound into the job's apply
// preconditions (TR-005): any policy change aborts the apply.
func (p PlaceholderPolicy) Hash() string {
	sum := sha256.Sum256([]byte(strings.Join(p.Patterns, "\x00")))
	return hex.EncodeToString(sum[:])
}

// ExtractTokens returns the multiset of placeholder tokens in text.
func (p PlaceholderPolicy) ExtractTokens(text string) []string {
	var tokens []string
	for _, re := range p.compiled {
		tokens = append(tokens, re.FindAllString(text, -1)...)
	}
	sort.Strings(tokens)
	return tokens
}

// ValidateTranslation checks that the translated text preserves the same
// token multiset as the source (TR-006). Word order may change; the multiset
// must be equivalent. A mismatch returns ErrPlaceholderMismatch identifying
// the key/locale.
func (p PlaceholderPolicy) ValidateTranslation(source, translated, key, locale string) error {
	sourceTokens := p.ExtractTokens(source)
	translatedTokens := p.ExtractTokens(translated)
	if len(sourceTokens) != len(translatedTokens) {
		return fmt.Errorf("%w: key=%s locale=%s: source has %d tokens, translation has %d", ErrPlaceholderMismatch, key, locale, len(sourceTokens), len(translatedTokens))
	}
	for i := range sourceTokens {
		if sourceTokens[i] != translatedTokens[i] {
			return fmt.Errorf("%w: key=%s locale=%s: token %q missing or replaced by %q", ErrPlaceholderMismatch, key, locale, sourceTokens[i], translatedTokens[i])
		}
	}
	return nil
}

// ProtectTokens replaces placeholder tokens in source with indexed sentinel
// values before translation, returning the protected text and a restore
// function. This keeps tokens intact through providers that would otherwise
// mangle them (TR-006).
func (p PlaceholderPolicy) ProtectTokens(source string) (protected string, restore func(translated string) string) {
	type tokenRef struct {
		sentinel string
		token    string
	}
	var refs []tokenRef
	protected = source
	for _, re := range p.compiled {
		protected = re.ReplaceAllStringFunc(protected, func(match string) string {
			sentinel := fmt.Sprintf("__I18N_TOKEN_%d__", len(refs))
			refs = append(refs, tokenRef{sentinel: sentinel, token: match})
			return sentinel
		})
	}
	restore = func(translated string) string {
		for _, ref := range refs {
			translated = strings.ReplaceAll(translated, ref.sentinel, ref.token)
		}
		return translated
	}
	return protected, restore
}

// RetryPolicy configures bounded provider retries (P6-006, TR-007).
type RetryPolicy struct {
	MaxAttempts   int
	BaseBackoff   time.Duration
	MaxBackoff    time.Duration
	JitterFraction float64
}

// DefaultRetryPolicy returns the ADR-0012 default retry posture.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts:   4,
		BaseBackoff:   250 * time.Millisecond,
		MaxBackoff:    8 * time.Second,
		JitterFraction: 0.2,
	}
}

// Job is one auto-translation job (P6-003, TR-005, TR-009).
type Job struct {
	ID                string
	ApplicationSlug   string
	TargetEnvironment string
	SourceLocale      string
	TargetLocales     []string
	NamespaceSlugs    []string
	IncludeEmpty      bool
	State             string
	Progress          JobProgress
	Result            *JobResult
	CreatedAt         time.Time
	UpdatedAt         time.Time
	ExpiresAt         time.Time
	// Bound revisions (TR-005): the apply aborts without writes when any of
	// these changes before the apply commit.
	BoundContentRevisions   map[string]string // namespace -> content revision
	BoundStructureRevision  string
	BoundPlaceholderHash    string
	BoundProviderConfigHash string
}

// JobProgress is the provider progress report (TR-009).
type JobProgress struct {
	TotalPairs      int
	CompletedPairs  int
	SkippedPairs    int
	FailedPairs     int
	ProviderCalls   int
	DeduplicatedRaw int
}

// JobResult is the final job report (TR-009): skips, errors, and usage.
type JobResult struct {
	AppliedValues  int
	SkippedValues  int
	FailedValues   int
	ProviderCalls  int
	Warnings       []string
	Errors         []JobError
	ResultExpired  bool
}

// JobError is one per-key/locale failure in the final report.
type JobError struct {
	NamespaceSlug string
	TranslationKey string
	Locale        string
	Code          string
	Message       string
}

// EligibilityRequest is one target-eligibility planning input (P6-004,
// TR-003).
type EligibilityRequest struct {
	ApplicationSlug   string
	TargetEnvironment string
	SourceLocale      string
	TargetLocales     []string // empty = all application locales except source
	NamespaceSlugs    []string // empty = all application namespaces
	IncludeEmpty      bool     // default false: fill missing only (TR-003)
	SubjectID         string
}

// EligibleCell is one (namespace, key, locale) cell selected for translation.
type EligibleCell struct {
	NamespaceSlug  string
	TranslationKey string
	Locale         string
	SourceValue    string
}

// EligibilityChecker resolves which cells are eligible for auto-translation
// (P6-004). It is invoked against the authorization engine and the current
// content state; the port keeps the domain package storage-agnostic.
type EligibilityChecker interface {
	// Plan returns the eligible cells for the request, applying the
	// missing-only default, explicit empty inclusion, non-empty protection,
	// unsupported-locale skips, and per-namespace source-read/target-write/
	// auto-translate authorization checks (TR-003, AUTH-003). It fails closed:
	// any authorization denial rejects the whole request (AUTH-009).
	Plan(ctx context.Context, req EligibilityRequest) ([]EligibleCell, []string, error)
}

// JobStore persists job state (P6-003). The port keeps the domain package
// storage-agnostic; the production implementation runs on both backends.
type JobStore interface {
	Create(ctx context.Context, job *Job) error
	Get(ctx context.Context, id string) (*Job, error)
	UpdateState(ctx context.Context, id, state string, progress JobProgress) error
	Complete(ctx context.Context, id, finalState string, result *JobResult) error
	List(ctx context.Context, applicationSlug string, limit int, afterID string) ([]*Job, error)
}

// Deduplicator deduplicates exact source-text/target-locale pairs within a
// job (P6-008, TR-008): identical pairs are translated once.
type Deduplicator struct {
	mu     sync.Mutex
	seen   map[string]int // dedup key -> first index
	unique []DedupEntry
}

// DedupEntry is one unique (source text, target locale) pair.
type DedupEntry struct {
	SourceText   string
	TargetLocale string
	FirstIndex   int
}

// NewDeduplicator builds an empty in-job deduplicator.
func NewDeduplicator() *Deduplicator {
	return &Deduplicator{seen: make(map[string]int)}
}

// Add records one pair, returning the dedup key and whether it is new.
func (d *Deduplicator) Add(sourceText, targetLocale string, index int) (key string, isNew bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	sum := sha256.Sum256([]byte(targetLocale + "\x00" + sourceText))
	key = hex.EncodeToString(sum[:])
	if _, ok := d.seen[key]; ok {
		return key, false
	}
	d.seen[key] = index
	d.unique = append(d.unique, DedupEntry{SourceText: sourceText, TargetLocale: targetLocale, FirstIndex: index})
	return key, true
}

// Unique returns the deduplicated pairs in first-seen order.
func (d *Deduplicator) Unique() []DedupEntry {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]DedupEntry, len(d.unique))
	copy(out, d.unique)
	return out
}

// Len returns the number of unique pairs.
func (d *Deduplicator) Len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.unique)
}

// CacheKey is the application-scoped persistent cache key (P6-008, TR-008):
// provider, source and target locales, exact text, and placeholder policy.
// Cached content is never shared across applications by default.
type CacheKey struct {
	ApplicationSlug   string
	Provider          string
	SourceLocale      string
	TargetLocale      string
	TextSHA256        string
	PlaceholderHash   string
}

// Hash returns the stable cache key hash.
func (k CacheKey) Hash() string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		k.ApplicationSlug, k.Provider, k.SourceLocale, k.TargetLocale, k.TextSHA256, k.PlaceholderHash,
	}, "\x00")))
	return hex.EncodeToString(sum[:])
}

// TranslationCache is the optional application-scoped persistent cache port
// (P6-008, TR-008). Nil disables caching.
type TranslationCache interface {
	Get(ctx context.Context, key CacheKey) (translated string, ok bool, err error)
	Put(ctx context.Context, key CacheKey, translated string, ttl time.Duration) error
	Purge(ctx context.Context, applicationSlug string) error
}

// ProviderConfigHash hashes the effective provider configuration bound into
// the job's apply preconditions (TR-005): any change aborts the apply.
func ProviderConfigHash(providerName, credentialFingerprint string) string {
	sum := sha256.Sum256([]byte(providerName + "\x00" + credentialFingerprint))
	return hex.EncodeToString(sum[:])
}

// CredentialFingerprint returns a non-reversible fingerprint of a provider
// credential for binding and audit, never the credential itself (SEC-003:
// reusable secrets are encrypted and redacted).
func CredentialFingerprint(credential string) string {
	sum := sha256.Sum256([]byte(credential))
	return hex.EncodeToString(sum[:])[:16]
}
