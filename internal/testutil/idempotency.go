package testutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	DefaultIdempotencyRetention  = 400 * 24 * time.Hour
	DefaultJobResultRetention    = 30 * 24 * time.Hour
	MinimumIdempotencyRetention  = DefaultIdempotencyRetention
	MinimumJobResultRetention    = DefaultJobResultRetention
	DefaultMaxResultSummaryBytes = 4096
	DefaultSingleFlightWait      = 30 * time.Second
	MinimumSingleFlightWait      = 5 * time.Second
	MaximumSingleFlightWait      = 120 * time.Second
	DefaultULIDFutureSkew        = 300 * time.Second
	OperationStartTranslationJob = "startTranslationJob"
)

var (
	ErrPayloadMismatch       = errors.New("idempotency payload mismatch")
	ErrIdempotencyExpired    = errors.New("idempotency key expired")
	ErrInvalidRetention      = errors.New("invalid retention policy")
	ErrResultSummaryTooLarge = errors.New("idempotency result summary too large")
	ErrRecoveryRequired      = errors.New("idempotency recovery required")
	ErrSingleFlightTimeout   = errors.New("idempotency single-flight wait timeout")
	ErrInvalidJobCreatedAt   = errors.New("durable jobCreatedAt is required")
)

// ContractError carries the stable HTTP/error-registry metadata for fixture
// assertions. RetryAfter is zero when the registry does not require it.
type ContractError struct {
	Status     int
	Code       string
	RetryAfter time.Duration
	Err        error
}

func (e *ContractError) Error() string {
	return fmt.Sprintf("HTTP %d %s: %v", e.Status, e.Code, e.Err)
}
func (e *ContractError) Unwrap() error { return e.Err }

func newContractError(status int, code string, retryAfter time.Duration, err error) error {
	return &ContractError{Status: status, Code: code, RetryAfter: retryAfter, Err: err}
}

// IdempotencyScope is the API-008 uniqueness boundary. Application contains
// the canonical application:<slug> or instance application_scope value.
type IdempotencyScope struct {
	Subject     string
	Operation   string
	Application string
}

// IdempotencyRequest identifies one logical mutation. KeyText and Envelope are
// required for contract behavior; they make strict ULID and canonical-envelope
// validation possible without retaining large request bodies.
type IdempotencyRequest struct {
	Scope       IdempotencyScope
	Key         ULID
	KeyText     string
	PayloadHash string
	Envelope    *IdempotencyEnvelope
}

// NewIdempotencyRequest strictly parses the public key and computes the
// canonical API-008 envelope hash.
func NewIdempotencyRequest(scope IdempotencyScope, keyText string, envelope IdempotencyEnvelope) (IdempotencyRequest, error) {
	key, err := ParseAPI008ULID(keyText)
	if err != nil {
		return IdempotencyRequest{}, newContractError(400, "invalid_idempotency_key", 0, err)
	}
	hash, err := HashIdempotencyEnvelope(envelope)
	if err != nil {
		return IdempotencyRequest{}, newContractError(400, "invalid_idempotency_payload", 0, err)
	}
	request := IdempotencyRequest{
		Scope: scope, Key: key, KeyText: keyText, PayloadHash: hash, Envelope: &envelope,
	}
	if err := validateIdempotencyRequest(request); err != nil {
		return IdempotencyRequest{}, err
	}
	return request, nil
}

// IdempotencyResponse contains a bounded non-secret summary. FirstResponse is
// returned only to the leader and is never stored; redaction markers describe
// the required replay behavior for one-time secrets and receipts.
type IdempotencyResponse struct {
	Status          int
	Summary         json.RawMessage
	FirstResponse   json.RawMessage
	JobCreatedAt    time.Time
	SecretRedacted  bool
	ReceiptRedacted bool
}

type IdempotencyResult struct {
	Status          int
	Summary         json.RawMessage
	FirstResponse   json.RawMessage
	Replayed        bool
	ResultExpired   bool
	PayloadHash     string
	SecretRedacted  bool
	ReceiptRedacted bool
}

// IdempotencyHandler returns a known outcome as a response with nil error,
// including known domain/technical failure statuses. A non-nil error means the
// outcome is uncertain and requires recovery; it is never automatically
// retried. Provider jobs must supply durable JobCreatedAt metadata.
type IdempotencyHandler func(context.Context) (IdempotencyResponse, error)

type idempotencyMapKey struct {
	subject     string
	operation   string
	application string
	key         string
}

type idempotencyState uint8

const (
	idempotencyRunning idempotencyState = iota
	idempotencyCompleted
	idempotencyUncertain
)

type idempotencyEntry struct {
	payloadHash  string
	expiresAt    time.Time
	ready        chan struct{}
	state        idempotencyState
	response     IdempotencyResponse
	err          error
	operation    string
	key          ULID
	jobCreatedAt time.Time
}

// IdempotencyRecorder is an in-memory API-008 contract model, not the durable
// production store. Running/uncertain entries are retained and never automatically
// re-executed. Expired entries remain tombstones against cleanup/reexecution.
type IdempotencyRecorder struct {
	mu               sync.Mutex
	clock            Clock
	policy           RetentionPolicy
	configErr        error
	summaryLimitErr  error
	maxSummaryBytes  int
	singleFlightWait time.Duration
	records          map[idempotencyMapKey]*idempotencyEntry
	executions       map[idempotencyMapKey]int64
	providerCalls    map[idempotencyMapKey]int64
	totalExecutions  int64
	totalProvider    int64
	waiters          int
	changed          chan struct{}
}

// NewIdempotencyRecorder preserves the original constructor shape. Invalid
// policy is stored as a configuration error and every Do fails closed. New
// code should use NewIdempotencyRecorderWithPolicy for immediate validation.
func NewIdempotencyRecorder(clock Clock, retention time.Duration) *IdempotencyRecorder {
	if retention == 0 {
		retention = DefaultIdempotencyRetention
	}
	policy := RetentionPolicy{Idempotency: retention, JobResult: DefaultJobResultRetention}
	recorder := newIdempotencyRecorder(clock, policy)
	if err := policy.Validate(); err != nil {
		recorder.configErr = err
	}
	return recorder
}

func NewIdempotencyRecorderWithPolicy(clock Clock, policy RetentionPolicy) (*IdempotencyRecorder, error) {
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	return newIdempotencyRecorder(clock, policy), nil
}

func newIdempotencyRecorder(clock Clock, policy RetentionPolicy) *IdempotencyRecorder {
	if clock == nil {
		clock = RealClock{}
	}
	return &IdempotencyRecorder{
		clock: clock, policy: policy, maxSummaryBytes: DefaultMaxResultSummaryBytes,
		singleFlightWait: DefaultSingleFlightWait,
		records:          make(map[idempotencyMapKey]*idempotencyEntry),
		executions:       make(map[idempotencyMapKey]int64), providerCalls: make(map[idempotencyMapKey]int64),
		changed: make(chan struct{}),
	}
}

// HashPayload is a deprecated generic byte-hash fixture, not an API-008
// envelope hash. Use NewIdempotencyRequest/HashIdempotencyEnvelope for contract
// behavior. The prefix is retained only to make accidental use visible.
func HashPayload(payload []byte) string {
	return sha256Prefix(payload)
}

func (r *IdempotencyRecorder) Do(ctx context.Context, request IdempotencyRequest, handler IdempotencyHandler) (IdempotencyResult, error) {
	var zero IdempotencyResult
	if err := validateIdempotencyRequest(request); err != nil {
		return zero, err
	}
	if handler == nil {
		return zero, fmt.Errorf("idempotency handler is nil")
	}
	r.mu.Lock()
	if r.configErr != nil || r.summaryLimitErr != nil {
		err := errors.Join(r.configErr, r.summaryLimitErr)
		r.mu.Unlock()
		return zero, err
	}
	policy := r.policy
	r.mu.Unlock()

	key, _ := ParseAPI008ULID(request.KeyText) // validated above
	now := r.clock.Now()
	if err := ValidateULIDFutureSkew(key, now); err != nil {
		return zero, err
	}
	expiresAt := key.Timestamp().Add(policy.Idempotency)
	if !now.Before(expiresAt) {
		return zero, newContractError(410, "idempotency_key_expired", 0, ErrIdempotencyExpired)
	}
	mapKey := makeIdempotencyMapKey(request)

	r.mu.Lock()
	if entry, ok := r.records[mapKey]; ok {
		if !now.Before(entry.expiresAt) {
			r.mu.Unlock()
			return zero, newContractError(410, "idempotency_key_expired", 0, ErrIdempotencyExpired)
		}
		if entry.payloadHash != request.PayloadHash {
			r.mu.Unlock()
			return zero, newContractError(409, "idempotency_payload_mismatch", 0, ErrPayloadMismatch)
		}
		switch entry.state {
		case idempotencyCompleted:
			result, err := r.resultFromEntry(entry, true, now)
			r.mu.Unlock()
			return result, err
		case idempotencyUncertain:
			r.mu.Unlock()
			return zero, recoveryRequired(entry.err)
		}
		ready := entry.ready
		r.waiters++
		r.signalChangedLocked()
		wait := r.singleFlightWait
		r.mu.Unlock()
		return r.waitForEntry(ctx, entry, ready, wait)
	}

	entry := &idempotencyEntry{
		payloadHash: request.PayloadHash, expiresAt: expiresAt, ready: make(chan struct{}),
		state: idempotencyRunning, operation: request.Scope.Operation, key: key,
	}
	r.records[mapKey] = entry
	r.executions[mapKey]++
	r.totalExecutions++
	r.mu.Unlock()

	response, err := r.invokeHandler(ctx, handler)
	if err == nil && request.Scope.Operation == OperationStartTranslationJob && response.JobCreatedAt.IsZero() {
		err = ErrInvalidJobCreatedAt
	}
	r.mu.Lock()
	if err != nil {
		entry.state = idempotencyUncertain
		entry.err = err
	} else {
		entry.state = idempotencyCompleted
		entry.response = storedResponse(response)
		entry.jobCreatedAt = response.JobCreatedAt
	}
	close(entry.ready)
	r.mu.Unlock()
	if err != nil {
		return zero, recoveryRequired(err)
	}
	result := idempotencyResult(response, false)
	result.PayloadHash = request.PayloadHash
	return result, nil
}

func (r *IdempotencyRecorder) waitForEntry(ctx context.Context, entry *idempotencyEntry, ready <-chan struct{}, wait time.Duration) (result IdempotencyResult, returnErr error) {
	timerCtx, cancel := context.WithCancel(ctx)
	timerResult := make(chan error, 1)
	go func() { timerResult <- r.clock.Sleep(timerCtx, wait) }()
	timerPending := true
	defer func() {
		cancel()
		if timerPending {
			timerErr := <-timerResult
			if err := unexpectedTimerStopError(timerErr); err != nil {
				result = IdempotencyResult{}
				returnErr = errors.Join(returnErr, err)
			}
		}
		r.mu.Lock()
		r.waiters--
		r.signalChangedLocked()
		r.mu.Unlock()
	}()

	select {
	case <-ready:
		r.mu.Lock()
		result, returnErr = r.resultFromEntry(entry, true, r.clock.Now())
		r.mu.Unlock()
		return result, returnErr
	case err := <-timerResult:
		timerPending = false
		if ctxErr := ctx.Err(); ctxErr != nil {
			if stopErr := unexpectedTimerStopError(err); stopErr != nil {
				return IdempotencyResult{}, errors.Join(ctxErr, stopErr)
			}
			return IdempotencyResult{}, ctxErr
		}
		if err != nil {
			return IdempotencyResult{}, err
		}

		// The leader changes state and closes ready while holding r.mu. Check
		// the durable state under that same lock before declaring a timeout so
		// a completed outcome wins a ready-versus-timer select race.
		r.mu.Lock()
		if entry.state != idempotencyRunning {
			result, returnErr = r.resultFromEntry(entry, true, r.clock.Now())
			r.mu.Unlock()
			return result, returnErr
		}
		r.mu.Unlock()
		return IdempotencyResult{}, newContractError(503, "idempotency_wait_timeout", time.Second, ErrSingleFlightTimeout)
	case <-ctx.Done():
		return IdempotencyResult{}, ctx.Err()
	}
}

func (r *IdempotencyRecorder) invokeHandler(ctx context.Context, handler IdempotencyHandler) (response IdempotencyResponse, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			response = IdempotencyResponse{}
			err = fmt.Errorf("idempotency handler panic: %v", recovered)
		}
	}()
	r.mu.Lock()
	summaryLimit := r.maxSummaryBytes
	r.mu.Unlock()
	response, err = handler(ctx)
	if err != nil {
		return IdempotencyResponse{}, err
	}
	if len(response.Summary) > summaryLimit {
		return IdempotencyResponse{}, fmt.Errorf("%w: got %d bytes, limit %d", ErrResultSummaryTooLarge, len(response.Summary), summaryLimit)
	}
	if len(response.Summary) > 0 {
		if _, err := ValidateCanonicalJSON(response.Summary); err != nil {
			return IdempotencyResponse{}, fmt.Errorf("non-canonical idempotency summary: %w", err)
		}
	}
	if len(response.FirstResponse) > 0 {
		if response.SecretRedacted && !summaryMarker(response.Summary, "secretRedacted") {
			return IdempotencyResponse{}, fmt.Errorf("secret replay marker is missing")
		}
		if response.ReceiptRedacted && !summaryMarker(response.Summary, "receiptRedacted") {
			return IdempotencyResponse{}, fmt.Errorf("receipt replay marker is missing")
		}
	}
	return response, nil
}

func summaryMarker(summary json.RawMessage, name string) bool {
	var object map[string]any
	if json.Unmarshal(summary, &object) != nil {
		return false
	}
	value, ok := object[name].(bool)
	return ok && value
}

func storedResponse(response IdempotencyResponse) IdempotencyResponse {
	response.Summary = cloneBytes(response.Summary)
	response.FirstResponse = nil // one-time secrets/receipts are never recorded
	return response
}

func recoveryRequired(err error) error {
	return newContractError(503, "idempotency_recovery_required", 0, errors.Join(ErrRecoveryRequired, err))
}

func (r *IdempotencyRecorder) resultFromEntry(entry *idempotencyEntry, replayed bool, now time.Time) (IdempotencyResult, error) {
	if entry.state == idempotencyUncertain {
		return IdempotencyResult{}, recoveryRequired(entry.err)
	}
	if entry.state != idempotencyCompleted {
		return IdempotencyResult{}, newContractError(503, "idempotency_wait_timeout", time.Second, ErrSingleFlightTimeout)
	}
	result := idempotencyResult(entry.response, replayed)
	result.PayloadHash = entry.payloadHash
	if entry.operation == OperationStartTranslationJob {
		idempotencyExpired, resultExpired, err := r.policy.ReplayExpiryAt(entry.key, entry.jobCreatedAt, now)
		if err != nil {
			return IdempotencyResult{}, recoveryRequired(err)
		}
		if idempotencyExpired {
			return IdempotencyResult{}, newContractError(410, "idempotency_key_expired", 0, ErrIdempotencyExpired)
		}
		result.ResultExpired = resultExpired
	}
	return result, nil
}

func idempotencyResult(response IdempotencyResponse, replayed bool) IdempotencyResult {
	first := cloneBytes(response.FirstResponse)
	if replayed {
		first = nil
	}
	return IdempotencyResult{
		Status: response.Status, Summary: cloneBytes(response.Summary), FirstResponse: first,
		Replayed: replayed, SecretRedacted: response.SecretRedacted, ReceiptRedacted: response.ReceiptRedacted,
	}
}

func (r *IdempotencyRecorder) DoProvider(ctx context.Context, request IdempotencyRequest, handler IdempotencyHandler) (IdempotencyResult, error) {
	return r.Do(ctx, request, func(ctx context.Context) (IdempotencyResponse, error) {
		r.RecordProviderCall(request)
		return handler(ctx)
	})
}

func (r *IdempotencyRecorder) RecordProviderCall(request IdempotencyRequest) {
	r.RecordProviderCalls(request, 1)
}

func (r *IdempotencyRecorder) RecordProviderCalls(request IdempotencyRequest, count int64) {
	if count <= 0 {
		return
	}
	key := makeIdempotencyMapKey(request)
	r.mu.Lock()
	r.providerCalls[key] += count
	r.totalProvider += count
	r.mu.Unlock()
}

func (r *IdempotencyRecorder) ProviderCalls(request ...IdempotencyRequest) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(request) == 0 {
		return r.totalProvider
	}
	return r.providerCalls[makeIdempotencyMapKey(request[0])]
}

func (r *IdempotencyRecorder) ExecutionCount(request ...IdempotencyRequest) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(request) == 0 {
		return r.totalExecutions
	}
	return r.executions[makeIdempotencyMapKey(request[0])]
}

func (r *IdempotencyRecorder) WaiterCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waiters
}

func (r *IdempotencyRecorder) WaitForWaiters(ctx context.Context, count int) error {
	if count <= 0 {
		return nil
	}
	for {
		r.mu.Lock()
		if r.waiters >= count {
			r.mu.Unlock()
			return nil
		}
		if r.changed == nil {
			r.changed = make(chan struct{})
		}
		changed := r.changed
		r.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (r *IdempotencyRecorder) signalChangedLocked() {
	if r.changed == nil {
		r.changed = make(chan struct{})
		return
	}
	close(r.changed)
	r.changed = make(chan struct{})
}

// SetSingleFlightWait applies the ADR range of 5–120 seconds; default is 30s.
func (r *IdempotencyRecorder) SetSingleFlightWait(wait time.Duration) error {
	if wait < MinimumSingleFlightWait || wait > MaximumSingleFlightWait {
		return fmt.Errorf("single-flight wait %s is outside %s..%s", wait, MinimumSingleFlightWait, MaximumSingleFlightWait)
	}
	r.mu.Lock()
	r.singleFlightWait = wait
	r.mu.Unlock()
	return nil
}

// SetMaxSummaryBytes preserves the old setter shape. Invalid values fail all
// subsequent Do calls closed; valid values must be in 1..4096.
func (r *IdempotencyRecorder) SetMaxSummaryBytes(limit int) {
	if limit == 0 {
		limit = DefaultMaxResultSummaryBytes
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if limit < 1 || limit > DefaultMaxResultSummaryBytes {
		r.summaryLimitErr = fmt.Errorf("summary limit %d exceeds contract maximum %d", limit, DefaultMaxResultSummaryBytes)
		return
	}
	r.maxSummaryBytes = limit
	r.summaryLimitErr = nil
}

func validateIdempotencyRequest(request IdempotencyRequest) error {
	if !subjectPattern.MatchString(request.Scope.Subject) {
		return newContractError(400, "invalid_idempotency_subject", 0, fmt.Errorf("invalid subject"))
	}
	if !applicationScopePattern.MatchString(request.Scope.Application) {
		return newContractError(400, "invalid_idempotency_scope", 0, fmt.Errorf("invalid application scope"))
	}
	key, err := ParseAPI008ULID(request.KeyText)
	if err != nil || key != request.Key {
		return newContractError(400, "invalid_idempotency_key", 0, ErrInvalidULID)
	}
	if request.Envelope == nil {
		return newContractError(400, "invalid_idempotency_payload", 0, ErrInvalidPayloadHash)
	}
	if request.Envelope.Operation != request.Scope.Operation || request.Envelope.ApplicationScope != request.Scope.Application {
		return newContractError(400, "invalid_idempotency_payload", 0, fmt.Errorf("envelope and uniqueness scope differ"))
	}
	computed, err := HashIdempotencyEnvelope(*request.Envelope)
	if err != nil {
		return newContractError(400, "invalid_idempotency_payload", 0, err)
	}
	if err := ValidateSHA256(request.PayloadHash); err != nil || computed != request.PayloadHash {
		return newContractError(400, "invalid_idempotency_payload", 0, ErrInvalidPayloadHash)
	}
	return nil
}

func makeIdempotencyMapKey(request IdempotencyRequest) idempotencyMapKey {
	key := request.KeyText
	if key == "" {
		key = request.Key.String()
	}
	return idempotencyMapKey{subject: request.Scope.Subject, operation: request.Scope.Operation, application: request.Scope.Application, key: key}
}

func cloneBytes(value []byte) []byte {
	if value == nil {
		return nil
	}
	cloned := make([]byte, len(value))
	copy(cloned, value)
	return cloned
}

// RetentionPolicy describes API-008/TR-007 boundaries. Latest coordinator
// ruling: configure-longer has no maximum; positivity, minima and ordering apply.
type RetentionPolicy struct {
	Idempotency time.Duration
	JobResult   time.Duration
}

func DefaultRetentionPolicy() RetentionPolicy {
	return RetentionPolicy{Idempotency: DefaultIdempotencyRetention, JobResult: DefaultJobResultRetention}
}

func (p RetentionPolicy) Validate() error {
	if p.Idempotency <= 0 || p.JobResult <= 0 {
		return fmt.Errorf("%w: durations must be positive", ErrInvalidRetention)
	}
	if p.Idempotency < MinimumIdempotencyRetention || p.JobResult < MinimumJobResultRetention {
		return fmt.Errorf("%w: durations are below the 400/30-day minima", ErrInvalidRetention)
	}
	if p.Idempotency < p.JobResult {
		return fmt.Errorf("%w: idempotency retention is shorter than job-result retention", ErrInvalidRetention)
	}
	return nil
}

type ReplayStatus int

const (
	ReplayValid ReplayStatus = iota
	ReplayResultExpired
	ReplayIdempotencyExpired
)

// ReplayExpiryAt uses I=ULID+idempotency retention and
// J=durable jobCreatedAt+job-result retention, with inclusive >= boundaries.
func (p RetentionPolicy) ReplayExpiryAt(key ULID, jobCreatedAt, now time.Time) (bool, bool, error) {
	if err := p.Validate(); err != nil {
		return false, false, err
	}
	if jobCreatedAt.IsZero() {
		return false, false, ErrInvalidJobCreatedAt
	}
	idempotencyExpired := !now.Before(key.Timestamp().Add(p.Idempotency))
	resultExpired := !now.Before(jobCreatedAt.Add(p.JobResult))
	return idempotencyExpired, resultExpired, nil
}

func (p RetentionPolicy) ClassifyReplayAt(key ULID, jobCreatedAt, now time.Time) (ReplayStatus, error) {
	idempotencyExpired, resultExpired, err := p.ReplayExpiryAt(key, jobCreatedAt, now)
	if err != nil {
		return ReplayValid, err
	}
	if idempotencyExpired {
		return ReplayIdempotencyExpired, nil
	}
	if resultExpired {
		return ReplayResultExpired, nil
	}
	return ReplayValid, nil
}

// ReplayExpiry is a deprecated non-contract compatibility fixture that uses the
// ULID timestamp for both instants. Acceptance code must use ReplayExpiryAt with
// durable jobCreatedAt; this form is retained only to avoid another API break.
func (p RetentionPolicy) ReplayExpiry(key ULID, now time.Time) (bool, bool) {
	idempotencyExpired, resultExpired, _ := p.ReplayExpiryAt(key, key.Timestamp(), now)
	return idempotencyExpired, resultExpired
}

// ClassifyReplay is the deprecated compatibility form of ClassifyReplayAt.
func (p RetentionPolicy) ClassifyReplay(key ULID, now time.Time) ReplayStatus {
	status, _ := p.ClassifyReplayAt(key, key.Timestamp(), now)
	return status
}

// ValidateULIDFutureSkew accepts exactly 300 seconds and rejects only larger
// future skew. Past timestamps continue through normal expiry handling.
func ValidateULIDFutureSkew(key ULID, now time.Time) error {
	if key.Timestamp().After(now.Add(DefaultULIDFutureSkew)) {
		return newContractError(400, "idempotency_clock_skew", 0, ErrInvalidULID)
	}
	return nil
}
