package translationapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/config"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file adds the P4-003 round-D close-out proving test for the
// WithExportTimeout gate (SEC-004) that D3 could not prove deterministically
// at suite scope: real-time context deadlines cannot be fired under the
// no-wall-clock test rule. The handler's export timeout gate therefore
// accepts an injected deadline-context constructor (WithExportTimeoutContext,
// production default context.WithTimeout unchanged), and this test drives a
// preview request whose compute exceeds the injected deadline — fired
// deterministically inside the compute window through the R-K(2)
// after-snapshot-read barrier hook — and asserts the registered 503
// overloaded mapping (docs/contract/error-codes-v1.json: status 503,
// retryable, retryAfterRequired) plus that no idempotency/receipt rows are
// written. The companion context.Canceled variant (raw cancellation → 500
// internal_error) is pinned at suite scope by D3
// (preview_http_admission_controls_enforced).

// manualDeadlineContext is a test context whose deadline the test fires
// deterministically (no wall clock): fire() makes Err() return
// context.DeadlineExceeded and closes Done() — exactly what a real
// context.WithTimeout deadline does when it passes. Deadline reports no
// deadline (so no driver applies its own query timeout), and Value delegates
// to the parent so request-scoped values (the reqscope subject bound by the
// authenticator middleware) survive the handler's context swap.
type manualDeadlineContext struct {
	parent context.Context
	done   chan struct{}
	mu     sync.Mutex
	fired  bool
}

func newManualDeadlineContext(parent context.Context) *manualDeadlineContext {
	return &manualDeadlineContext{parent: parent, done: make(chan struct{})}
}

func (c *manualDeadlineContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *manualDeadlineContext) Done() <-chan struct{}        { return c.done }

func (c *manualDeadlineContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fired {
		return context.DeadlineExceeded
	}
	return nil
}

func (c *manualDeadlineContext) Value(key any) any { return c.parent.Value(key) }

// fire trips the deadline: Err() returns context.DeadlineExceeded and Done()
// closes, exactly like a passed context.WithTimeout deadline.
func (c *manualDeadlineContext) fire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.fired {
		c.fired = true
		close(c.done)
	}
}

// TestPreviewExportTimeoutGateHTTP proves the WithExportTimeout gate on the
// mounted preview route: a request whose compute exceeds the injected
// deadline (fired inside the compute window via the after-snapshot-read
// hook) answers the registered 503 overloaded with Retry-After and writes no
// idempotency record and no receipt row — the compute-phase deadline check
// fires BEFORE the idempotency primitive is entered. A disarmed control
// request proves the 503 came from the fired deadline, not a broken fixture.
func TestPreviewExportTimeoutGateHTTP(t *testing.T) {
	// Shared state between the injected deadline-context builder and the
	// after-snapshot-read hook: the builder captures the per-request deadline
	// context at gate time, the hook fires it inside the compute window.
	// Everything runs synchronously on the test goroutine (ServeHTTP).
	var deadline *manualDeadlineContext
	hookFired := false
	armed := false
	builder := func(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
		deadline = newManualDeadlineContext(parent)
		return deadline, func() {}
	}
	hook := func(context.Context) {
		hookFired = true
		if armed && deadline != nil {
			deadline.fire()
		}
	}
	fixture := newRoutesFixtureWithHookAndOptions(t,
		contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()},
		hook,
		WithExportTimeout(time.Hour), // real production option; the builder controls the deadline
		WithExportTimeoutContext(builder),
	)
	seedPreviewDiffEnvironments(t, fixture)
	body := validPreviewBody(t, fixture, "")
	path := "/v1/applications/" + fixture.application.Slug + "/diffs:preview"

	idemBefore := countRows(t, fixture, "idempotency_records")
	receiptsBefore := countRows(t, fixture, "receipt_records")

	// Arm the deadline: the hook fires it after the phase-B snapshot read
	// commits and before the diff computation, so the request's compute
	// exceeds the injected deadline.
	armed = true
	recorder := fixture.routesRequest(t, http.MethodPost, path, body, fixture.nextKey())
	if !hookFired {
		t.Fatalf("the after-snapshot-read hook never fired — the request never reached the compute window")
	}
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("timeout status = %d, want 503 (body %s)", recorder.Code, recorder.Body.String())
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if envelope.Error.Code != CodeOverloaded {
		t.Errorf("code = %q, want %q (the registered mapping of a handler timeout: context.DeadlineExceeded → 503 overloaded)", envelope.Error.Code, CodeOverloaded)
	}
	if !envelope.Error.Retryable {
		t.Errorf("retryable = false, want true (registered retryable for overloaded)")
	}
	wantRetryAfter := strconv.Itoa(int(config.DefaultOverloadRetryAfterSeconds))
	if got := recorder.Header().Get("Retry-After"); got != wantRetryAfter {
		t.Errorf("Retry-After header = %q, want %s (registered retryAfterRequired for overloaded)", got, wantRetryAfter)
	}
	if envelope.Error.RetryAfterSeconds != int(config.DefaultOverloadRetryAfterSeconds) {
		t.Errorf("retryAfterSeconds = %d, want %d", envelope.Error.RetryAfterSeconds, int(config.DefaultOverloadRetryAfterSeconds))
	}
	// No idempotency record and no receipt row: the compute-phase deadline
	// check fired BEFORE the idempotency primitive was entered (counts are
	// deltas — the seeding writes created their own records).
	if n := countRows(t, fixture, "idempotency_records"); n != idemBefore {
		t.Errorf("idempotency records = %d, want unchanged %d (the aborted preview wrote none)", n, idemBefore)
	}
	if n := countRows(t, fixture, "receipt_records"); n != receiptsBefore {
		t.Errorf("receipt records = %d, want unchanged %d (the aborted preview issued none)", n, receiptsBefore)
	}

	// Control: with the deadline disarmed the same request succeeds — the
	// 503 came from the fired deadline, not a broken fixture.
	armed = false
	hookFired = false
	control := fixture.routesRequest(t, http.MethodPost, path, body, fixture.nextKey())
	if !hookFired {
		t.Errorf("control: the after-snapshot-read hook never fired")
	}
	if control.Code != http.StatusOK {
		t.Fatalf("disarmed control status = %d, want 200 (body %s)", control.Code, control.Body.String())
	}
	if n := countRows(t, fixture, "idempotency_records"); n != idemBefore+1 {
		t.Errorf("idempotency records after control = %d, want %d", n, idemBefore+1)
	}
	if n := countRows(t, fixture, "receipt_records"); n != receiptsBefore+1 {
		t.Errorf("receipt records after control = %d, want %d", n, receiptsBefore+1)
	}
}
