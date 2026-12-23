package harness

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/testutil"
)

func TestDeterministicULIDAndRetentionBoundaries_API_008(t *testing.T) {
	const canonical = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	known, err := testutil.ParseAPI008ULID(canonical)
	if err != nil || known.String() != canonical {
		t.Fatalf("canonical ULID vector = %q, %v", known.String(), err)
	}
	for _, candidate := range []string{
		strings.ToLower(canonical),
		strings.Replace(canonical, "1", "I", 1),
		strings.Replace(canonical, "1", "L", 1),
		strings.Replace(canonical, "1", "O", 1),
	} {
		if _, err := testutil.ParseAPI008ULID(candidate); !errors.Is(err, testutil.ErrInvalidULID) {
			t.Fatalf("strict parser accepted %q: %v", candidate, err)
		}
	}
	if _, err := testutil.ParseULIDLiberal(strings.ToLower(canonical)); err != nil {
		t.Fatalf("explicit liberal generic helper rejected lowercase: %v", err)
	}

	start := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	clock := testutil.NewManualClock(start)
	generator := testutil.NewDeterministicULIDGenerator(clock, 42)
	first, err := generator.NewULID()
	if err != nil {
		t.Fatal(err)
	}
	second, err := generator.NewULID()
	if err != nil {
		t.Fatal(err)
	}
	if first.String() == second.String() || first.Compare(second) >= 0 {
		t.Fatalf("ULIDs are not distinct and monotonic: %s, %s", first, second)
	}
	clock.Advance(time.Millisecond)
	third, err := generator.NewULID()
	if err != nil {
		t.Fatal(err)
	}
	if !third.Timestamp().Equal(start.Add(time.Millisecond)) || third.Compare(second) <= 0 {
		t.Fatalf("advanced ULID is not monotonic: %s after %s", third, second)
	}

	policy := testutil.DefaultRetentionPolicy()
	if policy.Idempotency != 400*24*time.Hour || policy.JobResult != 30*24*time.Hour {
		t.Fatalf("default retention = %s/%s, want 400/30 days", policy.Idempotency, policy.JobResult)
	}
	if err := policy.Validate(); err != nil {
		t.Fatalf("default retention: %v", err)
	}
	equalPolicy := testutil.RetentionPolicy{Idempotency: testutil.DefaultIdempotencyRetention, JobResult: testutil.DefaultIdempotencyRetention}
	if err := equalPolicy.Validate(); err != nil {
		t.Fatalf("equal retention must be accepted: %v", err)
	}
	longRetention := testutil.RetentionPolicy{Idempotency: 4000 * 24 * time.Hour, JobResult: 4000 * 24 * time.Hour}
	if err := longRetention.Validate(); err != nil {
		t.Fatalf("4000-day configure-longer retention must be accepted without a maximum: %v", err)
	}
	if err := (testutil.RetentionPolicy{Idempotency: testutil.MinimumIdempotencyRetention - time.Second, JobResult: testutil.DefaultJobResultRetention}).Validate(); !errors.Is(err, testutil.ErrInvalidRetention) {
		t.Fatalf("below-minimum idempotency retention was accepted: %v", err)
	}
	if err := (testutil.RetentionPolicy{Idempotency: testutil.DefaultIdempotencyRetention, JobResult: testutil.MinimumJobResultRetention - time.Second}).Validate(); !errors.Is(err, testutil.ErrInvalidRetention) {
		t.Fatalf("below-minimum job-result retention was accepted: %v", err)
	}
	if err := (testutil.RetentionPolicy{Idempotency: testutil.DefaultIdempotencyRetention, JobResult: testutil.DefaultIdempotencyRetention + time.Second}).Validate(); !errors.Is(err, testutil.ErrInvalidRetention) {
		t.Fatalf("invalid retention ordering was accepted: %v", err)
	}

	jobCreatedAt := first.Timestamp().Add(time.Second)
	jobResultExpiry := jobCreatedAt.Add(policy.JobResult)
	idempotencyExpired, resultExpired, err := policy.ReplayExpiryAt(first, jobCreatedAt, jobResultExpiry.Add(-time.Millisecond))
	if err != nil || idempotencyExpired || resultExpired {
		t.Fatalf("one ms before durable jobCreatedAt boundary = (%t, %t), %v", idempotencyExpired, resultExpired, err)
	}
	status, err := policy.ClassifyReplayAt(first, jobCreatedAt, jobResultExpiry.Add(-time.Millisecond))
	if err != nil || status != testutil.ReplayValid {
		t.Fatalf("pre-job-result boundary classification = %v, %v", status, err)
	}
	idempotencyExpired, resultExpired, err = policy.ReplayExpiryAt(first, jobCreatedAt, jobResultExpiry)
	if err != nil || idempotencyExpired || !resultExpired {
		t.Fatalf("durable jobCreatedAt boundary = (%t, %t), %v", idempotencyExpired, resultExpired, err)
	}
	status, err = policy.ClassifyReplayAt(first, jobCreatedAt, jobResultExpiry)
	if err != nil || status != testutil.ReplayResultExpired {
		t.Fatalf("job result classification = %v, %v", status, err)
	}
	status, err = policy.ClassifyReplayAt(first, jobCreatedAt, first.Timestamp().Add(policy.Idempotency))
	if err != nil || status != testutil.ReplayIdempotencyExpired {
		t.Fatalf("idempotency precedence = %v, %v", status, err)
	}
	equalBoundary := first.Timestamp().Add(equalPolicy.Idempotency)
	status, err = equalPolicy.ClassifyReplayAt(first, first.Timestamp(), equalBoundary.Add(-time.Millisecond))
	if err != nil || status != testutil.ReplayValid {
		t.Fatalf("pre-equal-boundary classification = %v, %v", status, err)
	}
	status, err = equalPolicy.ClassifyReplayAt(first, first.Timestamp(), equalBoundary)
	if err != nil || status != testutil.ReplayIdempotencyExpired {
		t.Fatalf("equal-instant precedence = %v, %v", status, err)
	}
	if _, _, err := policy.ReplayExpiryAt(first, time.Time{}, first.Timestamp()); !errors.Is(err, testutil.ErrInvalidJobCreatedAt) {
		t.Fatalf("zero durable jobCreatedAt was accepted: %v", err)
	}
	if err := testutil.ValidateULIDFutureSkew(first, first.Timestamp().Add(-testutil.DefaultULIDFutureSkew)); err != nil {
		t.Fatalf("exact 300s future skew was rejected: %v", err)
	}
	if err := testutil.ValidateULIDFutureSkew(first, first.Timestamp().Add(-testutil.DefaultULIDFutureSkew-time.Millisecond)); err == nil {
		t.Fatal("future skew over 300s was accepted")
	} else {
		var contractErr *testutil.ContractError
		if !errors.As(err, &contractErr) || contractErr.Status != 400 || contractErr.Code != "idempotency_clock_skew" {
			t.Fatalf("clock-skew error = %#v", err)
		}
	}
}

func TestIdempotencySingleFlightReplayAndProviderCounts_API_008(t *testing.T) {
	start := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	clock := testutil.NewManualClock(start)
	generator := testutil.NewDeterministicULIDGenerator(clock, 7)
	recorder, err := testutil.NewIdempotencyRecorderWithPolicy(clock, testutil.DefaultRetentionPolicy())
	if err != nil {
		t.Fatal(err)
	}
	scope := testutil.IdempotencyScope{Subject: "user:u1", Operation: testutil.OperationStartTranslationJob, Application: "application:acme"}
	key := newTestKey(t, generator)
	request := newTestRequest(t, scope, key, newTestEnvelope(scope))
	provider := testutil.NewFakeGoogleProvider(func(_ context.Context, _ testutil.TranslationRequest, _ int) (testutil.TranslationResponse, error) {
		return testutil.TranslationResponse{Translations: []string{"bonjour"}}, nil
	})
	leaderStarted := make(chan struct{})
	releaseLeader := make(chan struct{})
	var startOnce sync.Once
	handler := func(ctx context.Context) (testutil.IdempotencyResponse, error) {
		startOnce.Do(func() { close(leaderStarted) })
		<-releaseLeader
		if _, err := provider.Translate(ctx, testutil.TranslationRequest{SourceLocale: "en", TargetLocale: "fr", Texts: []string{"hello"}}); err != nil {
			return testutil.IdempotencyResponse{}, err
		}
		return testutil.IdempotencyResponse{
			Status: 202, Summary: json.RawMessage(`{"jobId":"job-1","jobState":"succeeded","secretRedacted":true}`),
			FirstResponse: json.RawMessage(`{"secret":"once"}`), JobCreatedAt: start, SecretRedacted: true,
		}, nil
	}

	const callers = 3
	type outcome struct {
		result testutil.IdempotencyResult
		err    error
	}
	outcomes := make(chan outcome, callers)
	startCallers := make(chan struct{})
	var ready sync.WaitGroup
	ready.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			ready.Done()
			<-startCallers
			result, err := recorder.DoProvider(context.Background(), request, handler)
			outcomes <- outcome{result: result, err: err}
		}()
	}
	ready.Wait()
	close(startCallers)
	select {
	case <-leaderStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("idempotency leader did not start")
	}
	waitRecorderWaiters(t, recorder, callers-1)
	close(releaseLeader)
	leaders, replays := 0, 0
	for i := 0; i < callers; i++ {
		select {
		case got := <-outcomes:
			if got.err != nil {
				t.Fatalf("single-flight caller: %v", got.err)
			}
			if got.result.PayloadHash != request.PayloadHash {
				t.Fatalf("replay hash = %q, want %q", got.result.PayloadHash, request.PayloadHash)
			}
			if got.result.Replayed {
				replays++
				if len(got.result.FirstResponse) != 0 || !got.result.SecretRedacted || strings.Contains(string(got.result.Summary), "once") {
					t.Fatalf("unsafe replay: %+v", got.result)
				}
			} else {
				leaders++
				if !strings.Contains(string(got.result.FirstResponse), "once") {
					t.Fatalf("first response lost its one-time fixture secret: %+v", got.result)
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatal("single-flight caller did not finish")
		}
	}
	if leaders != 1 || replays != callers-1 {
		t.Fatalf("leaders/replays = %d/%d", leaders, replays)
	}
	if got := recorder.ExecutionCount(request); got != 1 {
		t.Fatalf("handler executions = %d, want 1", got)
	}
	if got := recorder.ProviderCalls(request); got != 1 || provider.CallCount() != 1 {
		t.Fatalf("provider counts = recorder %d, fake %d", got, provider.CallCount())
	}

	changedEnvelope := newTestEnvelope(scope)
	changedEnvelope.Target.Query = map[string][]string{"locale": {"en"}}
	mismatched := newTestRequest(t, scope, key, changedEnvelope)
	if _, err := recorder.Do(context.Background(), mismatched, handler); !contractErrorCode(err, 409, "idempotency_payload_mismatch") {
		t.Fatalf("payload mismatch error = %v", err)
	}

	// Exact 4096-byte canonical summaries pass; 4097 bytes become an uncertain
	// persistence outcome and cannot be retried automatically.
	limitRecorder, err := testutil.NewIdempotencyRecorderWithPolicy(clock, testutil.DefaultRetentionPolicy())
	if err != nil {
		t.Fatal(err)
	}
	limitScope := testutil.IdempotencyScope{Subject: "user:u1", Operation: "putTranslation", Application: "application:acme"}
	exactRequest := newTestRequest(t, limitScope, newTestKey(t, generator), newTestEnvelope(limitScope))
	exactSummary := canonicalSummaryOfSize(4096)
	if _, err := limitRecorder.Do(context.Background(), exactRequest, func(context.Context) (testutil.IdempotencyResponse, error) {
		return testutil.IdempotencyResponse{Status: 200, Summary: exactSummary}, nil
	}); err != nil {
		t.Fatalf("4096-byte summary: %v", err)
	}
	largeRequest := newTestRequest(t, limitScope, newTestKey(t, generator), newTestEnvelope(limitScope))
	largeHandler := func(context.Context) (testutil.IdempotencyResponse, error) {
		return testutil.IdempotencyResponse{Status: 200, Summary: canonicalSummaryOfSize(4097)}, nil
	}
	if _, err := limitRecorder.Do(context.Background(), largeRequest, largeHandler); !contractErrorCode(err, 503, "idempotency_recovery_required") || !errors.Is(err, testutil.ErrResultSummaryTooLarge) {
		t.Fatalf("4097-byte summary error = %v", err)
	}
	if _, err := limitRecorder.Do(context.Background(), largeRequest, largeHandler); !contractErrorCode(err, 503, "idempotency_recovery_required") {
		t.Fatalf("summary failure automatically reexecuted: %v", err)
	}
	if got := limitRecorder.ExecutionCount(largeRequest); got != 1 {
		t.Fatalf("summary failure executions = %d, want 1", got)
	}

	// J uses durable jobCreatedAt. Replay at J marks resultExpired and makes no
	// provider call; I at 400 days takes precedence with 410 and also no call.
	clock.Set(start.Add(testutil.DefaultJobResultRetention))
	replayed, err := recorder.DoProvider(context.Background(), request, handler)
	if err != nil || !replayed.Replayed || !replayed.ResultExpired || len(replayed.FirstResponse) != 0 {
		t.Fatalf("job-result expiry replay = %+v, %v", replayed, err)
	}
	clock.Set(start.Add(testutil.DefaultIdempotencyRetention))
	if _, err := recorder.DoProvider(context.Background(), request, handler); !contractErrorCode(err, 410, "idempotency_key_expired") {
		t.Fatalf("idempotency expiry error = %v", err)
	}
	if got := recorder.ExecutionCount(request); got != 1 {
		t.Fatalf("expiry reexecuted handler: %d", got)
	}
	if got := recorder.ProviderCalls(request); got != 1 || provider.CallCount() != 1 {
		t.Fatalf("expiry generated provider work: recorder=%d fake=%d", got, provider.CallCount())
	}
}

func TestIdempotencyScopeIsolationAndRecoveryRequired_API_008(t *testing.T) {
	t.Run("scope_isolation", func(t *testing.T) {
		clock := testutil.NewManualClock(time.Unix(1000, 0))
		generator := testutil.NewDeterministicULIDGenerator(clock, 9)
		recorder, err := testutil.NewIdempotencyRecorderWithPolicy(clock, testutil.DefaultRetentionPolicy())
		if err != nil {
			t.Fatal(err)
		}
		key := newTestKey(t, generator)
		baseScope := testutil.IdempotencyScope{Subject: "user:u1", Operation: "putTranslation", Application: "application:acme"}
		scopes := []struct {
			name  string
			scope testutil.IdempotencyScope
		}{
			{name: "baseline", scope: baseScope},
			{name: "subject", scope: testutil.IdempotencyScope{Subject: "user:u2", Operation: baseScope.Operation, Application: baseScope.Application}},
			{name: "operation", scope: testutil.IdempotencyScope{Subject: baseScope.Subject, Operation: "deleteTranslation", Application: baseScope.Application}},
			{name: "application", scope: testutil.IdempotencyScope{Subject: baseScope.Subject, Operation: baseScope.Operation, Application: "application:other"}},
		}
		handler := func(context.Context) (testutil.IdempotencyResponse, error) {
			return testutil.IdempotencyResponse{Status: 200, Summary: json.RawMessage(`{"ok":true}`)}, nil
		}
		requests := make([]testutil.IdempotencyRequest, len(scopes))
		for i, tc := range scopes {
			request := newTestRequest(t, tc.scope, key, newTestEnvelope(tc.scope))
			requests[i] = request
			result, err := recorder.Do(context.Background(), request, handler)
			if err != nil || result.Replayed {
				t.Fatalf("%s scope first execution = %+v, %v", tc.name, result, err)
			}
			if got := recorder.ExecutionCount(request); got != 1 {
				t.Fatalf("%s scope executions = %d, want 1", tc.name, got)
			}
		}
		if got := recorder.ExecutionCount(); got != int64(len(scopes)) {
			t.Fatalf("scope-isolated executions = %d, want %d", got, len(scopes))
		}
		for i, tc := range scopes {
			result, err := recorder.Do(context.Background(), requests[i], handler)
			if err != nil || !result.Replayed {
				t.Fatalf("%s scope replay = %+v, %v", tc.name, result, err)
			}
		}
		if got := recorder.ExecutionCount(); got != int64(len(scopes)) {
			t.Fatalf("scope replays reexecuted handlers: executions = %d, want %d", got, len(scopes))
		}
	})

	t.Run("uncertain_recovery_never_reexecutes", func(t *testing.T) {
		clock := testutil.NewManualClock(time.Unix(1000, 0))
		generator := testutil.NewDeterministicULIDGenerator(clock, 10)
		recorder, err := testutil.NewIdempotencyRecorderWithPolicy(clock, testutil.DefaultRetentionPolicy())
		if err != nil {
			t.Fatal(err)
		}
		scope := testutil.IdempotencyScope{Subject: "user:u1", Operation: testutil.OperationStartTranslationJob, Application: "application:acme"}
		request := newTestRequest(t, scope, newTestKey(t, generator), newTestEnvelope(scope))
		provider := testutil.NewFakeGoogleProvider()
		calls := 0
		handler := func(ctx context.Context) (testutil.IdempotencyResponse, error) {
			calls++
			_, _ = provider.Translate(ctx, testutil.TranslationRequest{SourceLocale: "en", TargetLocale: "fr", Texts: []string{"hello"}})
			return testutil.IdempotencyResponse{}, errors.New("uncertain commit")
		}
		for attempt := 0; attempt < 2; attempt++ {
			_, err := recorder.DoProvider(context.Background(), request, handler)
			if !contractErrorCode(err, 503, "idempotency_recovery_required") || !errors.Is(err, testutil.ErrRecoveryRequired) {
				t.Fatalf("recovery error = %v", err)
			}
		}
		if calls != 1 || recorder.ExecutionCount(request) != 1 || recorder.ProviderCalls(request) != 1 || provider.CallCount() != 1 {
			t.Fatalf("uncertain operation reexecuted: calls=%d executions=%d recorderProvider=%d fakeProvider=%d", calls, recorder.ExecutionCount(request), recorder.ProviderCalls(request), provider.CallCount())
		}
	})

	t.Run("known_failure_status_replays", func(t *testing.T) {
		clock := testutil.NewManualClock(time.Unix(1000, 0))
		generator := testutil.NewDeterministicULIDGenerator(clock, 11)
		recorder, err := testutil.NewIdempotencyRecorderWithPolicy(clock, testutil.DefaultRetentionPolicy())
		if err != nil {
			t.Fatal(err)
		}
		scope := testutil.IdempotencyScope{Subject: "user:u1", Operation: "bulkUpsert", Application: "application:acme"}
		request := newTestRequest(t, scope, newTestKey(t, generator), newTestEnvelope(scope))
		handler := func(context.Context) (testutil.IdempotencyResponse, error) {
			return testutil.IdempotencyResponse{Status: 409, Summary: json.RawMessage(`{"reason":"conflict"}`)}, nil
		}
		first, err := recorder.Do(context.Background(), request, handler)
		if err != nil || first.Status != 409 || first.Replayed {
			t.Fatalf("first known failure = %+v, %v", first, err)
		}
		second, err := recorder.Do(context.Background(), request, handler)
		if err != nil || second.Status != 409 || !second.Replayed || recorder.ExecutionCount(request) != 1 {
			t.Fatalf("known failure replay = %+v, %v", second, err)
		}
	})

	t.Run("default_single_flight_timeout", func(t *testing.T) {
		clock := testutil.NewManualClock(time.Unix(1000, 0))
		generator := testutil.NewDeterministicULIDGenerator(clock, 12)
		recorder, err := testutil.NewIdempotencyRecorderWithPolicy(clock, testutil.DefaultRetentionPolicy())
		if err != nil {
			t.Fatal(err)
		}
		scope := testutil.IdempotencyScope{Subject: "user:u1", Operation: "putTranslation", Application: "application:acme"}
		request := newTestRequest(t, scope, newTestKey(t, generator), newTestEnvelope(scope))
		started := make(chan struct{})
		release := make(chan struct{})
		handler := func(context.Context) (testutil.IdempotencyResponse, error) {
			close(started)
			<-release
			return testutil.IdempotencyResponse{Status: 200, Summary: json.RawMessage(`{"ok":true}`)}, nil
		}
		leaderResult := make(chan error, 1)
		go func() {
			_, err := recorder.Do(context.Background(), request, handler)
			leaderResult <- err
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("leader did not start")
		}
		waiterResult := make(chan error, 1)
		go func() {
			_, err := recorder.Do(context.Background(), request, handler)
			waiterResult <- err
		}()
		waitRecorderWaiters(t, recorder, 1)
		waitSleepers(t, clock, 1) // Ensure the waiter's 30s timer exists before advancing the manual clock.
		clock.Advance(testutil.DefaultSingleFlightWait)
		select {
		case err := <-waiterResult:
			var contractErr *testutil.ContractError
			if !errors.As(err, &contractErr) || contractErr.Status != 503 || contractErr.Code != "idempotency_wait_timeout" || contractErr.RetryAfter != time.Second {
				t.Fatalf("wait timeout error = %#v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("single-flight waiter did not time out")
		}
		if got := recorder.ExecutionCount(request); got != 1 {
			t.Fatalf("wait timeout started another execution: %d", got)
		}
		close(release)
		if err := <-leaderResult; err != nil {
			t.Fatalf("leader completion: %v", err)
		}
		if _, err := recorder.Do(context.Background(), request, handler); err != nil {
			t.Fatalf("post-timeout replay: %v", err)
		}
	})
}

func newTestEnvelope(scope testutil.IdempotencyScope) testutil.IdempotencyEnvelope {
	return testutil.IdempotencyEnvelope{
		Operation: scope.Operation, ApplicationScope: scope.Application,
		Target: testutil.IdempotencyTarget{
			Method: "POST", Route: "/v1/fixtures", Path: map[string]string{"applicationSlug": "acme"}, Query: map[string][]string{},
		},
		Body: testutil.IdempotencyBody{MediaType: "none", PayloadSHA256: testutil.EmptySHA256},
	}
}

func newTestRequest(t *testing.T, scope testutil.IdempotencyScope, key string, envelope testutil.IdempotencyEnvelope) testutil.IdempotencyRequest {
	t.Helper()
	request, err := testutil.NewIdempotencyRequest(scope, key, envelope)
	if err != nil {
		t.Fatalf("new canonical request: %v", err)
	}
	return request
}

func newTestKey(t *testing.T, generator *testutil.DeterministicULIDGenerator) string {
	t.Helper()
	key, err := generator.NewULID()
	if err != nil {
		t.Fatal(err)
	}
	return key.String()
}

func canonicalSummaryOfSize(size int) json.RawMessage {
	prefix, suffix := `{"data":"`, `"}`
	return json.RawMessage(prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix)
}

func contractErrorCode(err error, status int, code string) bool {
	var contractErr *testutil.ContractError
	return errors.As(err, &contractErr) && contractErr.Status == status && contractErr.Code == code
}

func waitRecorderWaiters(t *testing.T, recorder *testutil.IdempotencyRecorder, count int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := recorder.WaitForWaiters(ctx, count); err != nil {
		t.Fatalf("wait for idempotency waiters: %v", err)
	}
}
