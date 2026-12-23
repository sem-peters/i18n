package testutil

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
	"unicode/utf8"
)

// TranslationRequest is a generic Google Translate-style batch request. Texts
// are exact opaque strings; the fake does not trim or normalize them.
type TranslationRequest struct {
	SourceLocale string
	TargetLocale string
	Texts        []string
}

// TranslationResponse contains one translation per input text and optional
// usage metadata for call-count and billing assertions.
type TranslationResponse struct {
	Translations   []string
	CharacterCount int64
}

// TranslationProvider is a stable port that later domain code can adopt
// without importing this test package.
type TranslationProvider interface {
	Translate(context.Context, TranslationRequest) (TranslationResponse, error)
}

// ProviderErrorKind describes the failure classes used by TR-007 tests.
type ProviderErrorKind string

const (
	ProviderNetworkError ProviderErrorKind = "network"
	ProviderRateLimit    ProviderErrorKind = "rate_limit"
	ProviderServerError  ProviderErrorKind = "server"
	ProviderPermanent    ProviderErrorKind = "permanent"
	ProviderCanceled     ProviderErrorKind = "canceled"
)

// ProviderError is a fake/provider-neutral error with retry metadata.
type ProviderError struct {
	Kind              ProviderErrorKind
	StatusCode        int
	RetryAfterDelay   time.Duration
	HasRetryAfter     bool
	RetryAfterDate    time.Time
	HasRetryAfterDate bool
	Message           string
	Err               error
}

func (e *ProviderError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("translation provider %s error", e.Kind)
}
func (e *ProviderError) Unwrap() error       { return e.Err }
func (e *ProviderError) HTTPStatusCode() int { return e.StatusCode }
func (e *ProviderError) RetryAfter() (time.Duration, bool) {
	return e.RetryAfterDelay, e.HasRetryAfter
}
func (e *ProviderError) RetryAfterHTTPDate() (time.Time, bool) {
	return e.RetryAfterDate, e.HasRetryAfterDate
}
func (e *ProviderError) Retryable() bool {
	if e == nil {
		return false
	}
	switch e.Kind {
	case ProviderNetworkError, ProviderRateLimit, ProviderServerError:
		return true
	case ProviderPermanent, ProviderCanceled:
		return false
	}
	return e.StatusCode == 429 || e.StatusCode >= 500
}
func (e *ProviderError) Temporary() bool { return e.Retryable() }

// ProviderCall is a deep-copied record of one fake provider invocation.
type ProviderCall struct {
	Number  int
	At      time.Time
	Request TranslationRequest
}

// ProviderOutcome scripts one invocation. Delay is applied through the fake's
// Clock, making provider latency and cancellation deterministic as well.
type ProviderOutcome struct {
	Response TranslationResponse
	Err      error
	Delay    time.Duration
}

// FakeGoogleHandler can inspect the zero-based invocation number and return a
// response or error. The call record is saved before the handler runs.
type FakeGoogleHandler func(context.Context, TranslationRequest, int) (TranslationResponse, error)

// FakeGoogleProvider is a concurrency-safe scripted Google provider double.
// CallCount counts HTTP/provider invocations; TextCount counts submitted texts.
type FakeGoogleProvider struct {
	mu       sync.Mutex
	clock    Clock
	handler  FakeGoogleHandler
	outcomes []ProviderOutcome
	calls    []ProviderCall
}

// NewFakeGoogleProvider accepts an optional handler. With no handler it
// returns a deterministic, locale-marked translation for each input string.
func NewFakeGoogleProvider(handler ...FakeGoogleHandler) *FakeGoogleProvider {
	provider := &FakeGoogleProvider{clock: RealClock{}}
	if len(handler) > 0 {
		provider.handler = handler[0]
	}
	return provider
}

func (p *FakeGoogleProvider) SetClock(clock Clock) {
	if clock == nil {
		clock = RealClock{}
	}
	p.mu.Lock()
	p.clock = clock
	p.mu.Unlock()
}

func (p *FakeGoogleProvider) SetHandler(handler FakeGoogleHandler) {
	p.mu.Lock()
	p.handler = handler
	p.mu.Unlock()
}

// Enqueue appends scripted outcomes. Scripted outcomes take precedence over
// the handler until the queue is empty.
func (p *FakeGoogleProvider) Enqueue(outcomes ...ProviderOutcome) {
	p.mu.Lock()
	p.outcomes = append(p.outcomes, outcomes...)
	p.mu.Unlock()
}

func (p *FakeGoogleProvider) Translate(ctx context.Context, request TranslationRequest) (TranslationResponse, error) {
	p.mu.Lock()
	number := len(p.calls)
	call := ProviderCall{Number: number, At: p.clock.Now(), Request: cloneTranslationRequest(request)}
	p.calls = append(p.calls, call)
	handler := p.handler
	clock := p.clock
	var outcome ProviderOutcome
	hasOutcome := len(p.outcomes) > 0
	if hasOutcome {
		outcome = p.outcomes[0]
		p.outcomes = p.outcomes[1:]
	}
	p.mu.Unlock()

	if hasOutcome && outcome.Delay > 0 {
		if err := clock.Sleep(ctx, outcome.Delay); err != nil {
			return TranslationResponse{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return TranslationResponse{}, err
	}
	if hasOutcome {
		return cloneTranslationResponse(outcome.Response), outcome.Err
	}
	if handler != nil {
		response, err := handler(ctx, cloneTranslationRequest(request), number)
		return cloneTranslationResponse(response), err
	}
	response := TranslationResponse{Translations: make([]string, len(request.Texts))}
	for i, text := range request.Texts {
		response.Translations[i] = "[" + request.TargetLocale + "] " + text
		response.CharacterCount += int64(len(text))
	}
	return response, nil
}

// TranslateOne adapts the batch port to a single exact string.
func (p *FakeGoogleProvider) TranslateOne(ctx context.Context, source, target, text string) (string, error) {
	response, err := p.Translate(ctx, TranslationRequest{SourceLocale: source, TargetLocale: target, Texts: []string{text}})
	if err != nil {
		return "", err
	}
	if len(response.Translations) != 1 {
		return "", fmt.Errorf("fake provider returned %d translations for one input", len(response.Translations))
	}
	return response.Translations[0], nil
}

func (p *FakeGoogleProvider) CallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *FakeGoogleProvider) TextCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	count := 0
	for _, call := range p.calls {
		count += len(call.Request.Texts)
	}
	return count
}

func (p *FakeGoogleProvider) Calls() []ProviderCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	calls := make([]ProviderCall, len(p.calls))
	for i, call := range p.calls {
		calls[i] = call
		calls[i].Request = cloneTranslationRequest(call.Request)
	}
	return calls
}

func (p *FakeGoogleProvider) Reset() {
	p.mu.Lock()
	p.outcomes = nil
	p.calls = nil
	p.mu.Unlock()
}

func cloneTranslationRequest(request TranslationRequest) TranslationRequest {
	request.Texts = append([]string(nil), request.Texts...)
	return request
}

func cloneTranslationResponse(response TranslationResponse) TranslationResponse {
	response.Translations = append([]string(nil), response.Translations...)
	return response
}

// ValidateTranslationResponse is a small generic output-validation helper for
// provider pipeline tests. It rejects missing/extra outputs without inspecting
// translation content.
func ValidateTranslationResponse(request TranslationRequest, response TranslationResponse) error {
	if len(request.Texts) != len(response.Translations) {
		return fmt.Errorf("provider returned %d translations for %d inputs", len(response.Translations), len(request.Texts))
	}
	for _, text := range response.Translations {
		if !utf8.ValidString(text) {
			return errors.New("provider returned invalid UTF-8")
		}
	}
	return nil
}
