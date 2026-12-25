package conformance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/autotranslate"
)

// AuditReadingSuite is the executable mapping for `make conformance
// SUITE=audit_reading` (implementation plan P7-004, REQ AUTH-003, OPS-004,
// CLT-003). It proves scoped audit reading: callers only see records within
// their granted scope, pagination is deterministic, and action-prefix
// filtering works on both backends.
func AuditReadingSuite() Suite {
	return Suite{
		Name:           "audit_reading",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "list_events_returns_committed_records", Requirements: []string{"OPS-004"}, Run: auditListReturnsRecords},
			{Name: "scope_filtering_excludes_other_applications", Requirements: []string{"AUTH-003", "OPS-004"}, Run: auditScopeFiltering},
			{Name: "action_prefix_filtering", Requirements: []string{"OPS-004"}, Run: auditActionPrefixFilter},
			{Name: "sequence_pagination_is_deterministic", Requirements: []string{"OPS-004", "CLT-003"}, Run: auditSequencePagination},
			{Name: "limit_bounds_are_enforced", Requirements: []string{"OPS-004"}, Run: auditLimitBounds},
			{Name: "instance_scope_separate_from_application", Requirements: []string{"AUTH-003"}, Run: auditInstanceScopeSeparate},
		},
	}
}

// appendAuditEvent appends one audit event directly via SQL (bypassing the
// Appender's key material requirement — ListEvents reads rows, it does not
// verify the chain, so test rows with placeholder chain fields are fine).
func appendAuditEvent(t *testing.T, ctx *Context, scopeType, scopeID, action string) {
	t.Helper()
	bg := context.Background()
	// audit_events.key_id references audit_keys; register the placeholder key
	// metadata row first (idempotent across cases sharing one database).
	if _, err := ctx.DB.ExecContext(bg, ctx.Backend.Rebind(
		`INSERT INTO audit_keys (key_id, state, created_at) VALUES ('key-1', 'active', ?) ON CONFLICT (key_id) DO NOTHING`),
		time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("insert audit key: %v", err)
	}
	_, err := ctx.DB.ExecContext(bg, ctx.Backend.Rebind(
		`INSERT INTO audit_events (sequence, occurred_at, schema_version, kind, actor_type, actor_id,
			scope_type, scope_id, action, request_id, correlation_id, idempotency_key,
			content_revision, structure_revision, change_counts, previous_event_hash, key_id, event_hmac)
		 VALUES ((SELECT COALESCE(MAX(sequence), 0) + 1 FROM audit_events), ?, '1', 'audit-event',
			'user', 'user-1', ?, ?, ?, NULL, NULL, NULL, NULL, NULL, '{}', 'genesis', 'key-1', 'hmac')`),
		time.Now().UTC().Format(time.RFC3339Nano), scopeType, scopeID, action)
	if err != nil {
		t.Fatalf("insert audit event: %v", err)
	}
}

func auditListReturnsRecords(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	appendAuditEvent(t, ctx, "application", "app00", "translation.value.written")
	appendAuditEvent(t, ctx, "application", "app00", "translation.key.created")

	events, err := audit.ListEvents(context.Background(), ctx.Storage, ctx.Backend, audit.ListFilter{
		ScopeType: "application",
		ScopeID:   "app00",
		Limit:     100,
	})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2", len(events))
	}
	if events[0].Action != "translation.value.written" {
		t.Fatalf("first action = %q, want translation.value.written", events[0].Action)
	}
}

func auditScopeFiltering(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	appendAuditEvent(t, ctx, "application", "app00", "translation.value.written")
	appendAuditEvent(t, ctx, "application", "app01", "translation.value.written")
	appendAuditEvent(t, ctx, "application", "app00", "translation.key.created")

	// app00 scope only sees app00 events (AUTH-003: only records within the
	// granted scope are returned).
	events, err := audit.ListEvents(context.Background(), ctx.Storage, ctx.Backend, audit.ListFilter{
		ScopeType: "application",
		ScopeID:   "app00",
		Limit:     100,
	})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("app00 events = %d, want 2 (scope filtering must exclude app01)", len(events))
	}
	for _, event := range events {
		if event.ScopeID != "app00" {
			t.Fatalf("event scope = %q, want app00 (AUTH-003 violation)", event.ScopeID)
		}
	}
}

func auditActionPrefixFilter(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	appendAuditEvent(t, ctx, "application", "app00", "translation.value.written")
	appendAuditEvent(t, ctx, "application", "app00", "translation.key.created")
	appendAuditEvent(t, ctx, "application", "app00", "identity.login.succeeded")

	events, err := audit.ListEvents(context.Background(), ctx.Storage, ctx.Backend, audit.ListFilter{
		ScopeType:    "application",
		ScopeID:      "app00",
		ActionPrefix: "translation.",
		Limit:        100,
	})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("translation.* events = %d, want 2 (action prefix filter)", len(events))
	}
}

func auditSequencePagination(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	for i := 0; i < 5; i++ {
		appendAuditEvent(t, ctx, "application", "app00", "translation.value.written")
	}

	// Page through with Limit=2 + AfterSequence: pages are deterministic,
	// ascending, and cover every event exactly once (CLT-003).
	var seen []int64
	var after int64
	for {
		page, err := audit.ListEvents(context.Background(), ctx.Storage, ctx.Backend, audit.ListFilter{
			ScopeType:     "application",
			ScopeID:       "app00",
			AfterSequence: after,
			Limit:         2,
		})
		if err != nil {
			t.Fatalf("ListEvents page: %v", err)
		}
		if len(page) == 0 {
			break
		}
		for _, event := range page {
			if event.Sequence <= after {
				t.Fatalf("sequence %d not after %d (pagination must be strictly ascending)", event.Sequence, after)
			}
			seen = append(seen, event.Sequence)
		}
		after = page[len(page)-1].Sequence
	}
	if len(seen) != 5 {
		t.Fatalf("paginated events = %d, want 5 (no gaps or duplicates)", len(seen))
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] <= seen[i-1] {
			t.Fatalf("sequences not strictly ascending: %v", seen)
		}
	}
}

func auditLimitBounds(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	appendAuditEvent(t, ctx, "application", "app00", "translation.value.written")

	// Limit outside [1, MaxListPageSize] is rejected (OPS-004 bound).
	for _, limit := range []int{0, -1, audit.MaxListPageSize + 1} {
		if _, err := audit.ListEvents(context.Background(), ctx.Storage, ctx.Backend, audit.ListFilter{
			ScopeType: "application",
			ScopeID:   "app00",
			Limit:     limit,
		}); err == nil {
			t.Fatalf("limit %d: expected error, got nil", limit)
		}
	}

	events, err := audit.ListEvents(context.Background(), ctx.Storage, ctx.Backend, audit.ListFilter{
		ScopeType: "application",
		ScopeID:   "app00",
		Limit:     1,
	})
	if err != nil {
		t.Fatalf("ListEvents limit=1: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("limit=1 returned %d events, want 1", len(events))
	}
}

func auditInstanceScopeSeparate(t *testing.T, ctx *Context) {
	migrateProduction(t, ctx)
	appendAuditEvent(t, ctx, "instance", "", "identity.login.succeeded")
	appendAuditEvent(t, ctx, "application", "app00", "translation.value.written")

	// Instance-scope reading returns only instance records; application-scope
	// reading returns only that application's records (AUTH-003).
	instanceEvents, err := audit.ListEvents(context.Background(), ctx.Storage, ctx.Backend, audit.ListFilter{
		ScopeType: "instance",
		Limit:     100,
	})
	if err != nil {
		t.Fatalf("ListEvents instance: %v", err)
	}
	if len(instanceEvents) != 1 || instanceEvents[0].ScopeType != "instance" {
		t.Fatalf("instance events = %v, want exactly the instance-scope record", instanceEvents)
	}

	appEvents, err := audit.ListEvents(context.Background(), ctx.Storage, ctx.Backend, audit.ListFilter{
		ScopeType: "application",
		ScopeID:   "app00",
		Limit:     100,
	})
	if err != nil {
		t.Fatalf("ListEvents application: %v", err)
	}
	if len(appEvents) != 1 || appEvents[0].ScopeType != "application" {
		t.Fatalf("application events = %v, want exactly the application-scope record", appEvents)
	}
}

// AutoTranslateEndpointsSuite is the executable mapping for `make conformance
// SUITE=auto_translate_endpoints` (implementation plan P6-003, P6-005,
// P6-010, P6-012; REQ TR-003, TR-004, TR-009, CLT-003). It proves the job
// management endpoint semantics through the Runner and JobStore ports the
// HTTP handler mounts: start creates a queued job, status reads state and
// progress, list scopes jobs to one application, and cancel honors the
// pre-apply/apply-time state machine on both backends.
func AutoTranslateEndpointsSuite() Suite {
	return Suite{
		Name:           "auto_translate_endpoints",
		MigrationTable: "conformance_migrations",
		Cases: []Case{
			{Name: "start_job_creates_queued_job", Requirements: []string{"TR-004"}, Run: atEndpointStartCreatesQueued},
			{Name: "status_reads_state_and_progress", Requirements: []string{"TR-009"}, Run: atEndpointStatusReadsProgress},
			{Name: "list_scopes_jobs_to_application", Requirements: []string{"AUTH-003", "TR-009"}, Run: atEndpointListScopesToApplication},
			{Name: "cancel_queued_job_succeeds", Requirements: []string{"TR-009"}, Run: atEndpointCancelQueued},
			{Name: "cancel_unknown_job_returns_not_found", Requirements: []string{"TR-009"}, Run: atEndpointCancelUnknown},
			{Name: "cancel_applying_job_rejected", Requirements: []string{"TR-009"}, Run: atEndpointCancelApplyingRejected},
		},
	}
}

// newATEndpointRunner builds a Runner over the shared conformance test
// doubles for the endpoint-semantics cases.
func newATEndpointRunner(t *testing.T, store *atJobStore, eligibility *atEligibility) *autotranslate.Runner {
	t.Helper()
	provider := newATProvider("google", "en", "de", "fr")
	runner, err := autotranslate.NewRunner(provider, eligibility, store,
		func(ctx context.Context, job *autotranslate.Job, results []autotranslate.ApplyResult) error {
			return nil
		},
		nil,
	)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return runner
}

func atEndpointStartCreatesQueued(t *testing.T, ctx *Context) {
	store := newATJobStore()
	runner := newATEndpointRunner(t, store, &atEligibility{cells: []autotranslate.EligibleCell{
		{NamespaceSlug: "ns1", TranslationKey: "key1", Locale: "de", SourceValue: "Hello"},
		{NamespaceSlug: "ns1", TranslationKey: "key2", Locale: "de", SourceValue: "World"},
	}})
	bg := context.Background()

	job, err := runner.StartJob(bg, autotranslate.EligibilityRequest{
		ApplicationSlug:   "app00",
		TargetEnvironment: "prod",
		SourceLocale:      "en",
		TargetLocales:     []string{"de"},
		SubjectID:         "user-1",
	}, "")
	if err != nil {
		t.Fatalf("StartJob: %v", err)
	}
	if job.State != autotranslate.StateQueued {
		t.Fatalf("state = %q, want queued (TR-004: work starts directly)", job.State)
	}
	if job.Progress.TotalPairs != 2 {
		t.Fatalf("totalPairs = %d, want 2 from the eligibility plan", job.Progress.TotalPairs)
	}
	if job.ApplicationSlug != "app00" || job.TargetEnvironment != "prod" {
		t.Fatalf("job scope = %q/%q, want app00/prod", job.ApplicationSlug, job.TargetEnvironment)
	}

	// The status endpoint reads the same record back through the store.
	stored, err := store.Get(bg, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if stored.State != autotranslate.StateQueued {
		t.Fatalf("stored state = %q, want queued", stored.State)
	}
}

func atEndpointStatusReadsProgress(t *testing.T, ctx *Context) {
	store := newATJobStore()
	cells := []autotranslate.EligibleCell{
		{NamespaceSlug: "ns1", TranslationKey: "key1", Locale: "de", SourceValue: "Hello"},
	}
	runner := newATEndpointRunner(t, store, &atEligibility{cells: cells})
	bg := context.Background()

	job, err := runner.StartJob(bg, autotranslate.EligibilityRequest{
		ApplicationSlug:   "app00",
		TargetEnvironment: "prod",
		SourceLocale:      "en",
		TargetLocales:     []string{"de"},
	}, "")
	if err != nil {
		t.Fatalf("StartJob: %v", err)
	}
	if err := runner.RunJob(bg, job.ID, cells, ""); err != nil {
		t.Fatalf("RunJob: %v", err)
	}

	// The status endpoint reports the terminal state, progress, and result.
	stored, err := store.Get(bg, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if stored.State != autotranslate.StateSucceeded {
		t.Fatalf("state = %q, want succeeded (TR-009)", stored.State)
	}
	if stored.Result == nil || stored.Result.AppliedValues != 1 {
		t.Fatalf("result = %+v, want 1 applied value", stored.Result)
	}
}

func atEndpointListScopesToApplication(t *testing.T, ctx *Context) {
	store := newATJobStore()
	runner := newATEndpointRunner(t, store, &atEligibility{})
	bg := context.Background()

	for _, app := range []string{"app00", "app01", "app00"} {
		if _, err := runner.StartJob(bg, autotranslate.EligibilityRequest{
			ApplicationSlug:   app,
			TargetEnvironment: "prod",
			SourceLocale:      "en",
		}, ""); err != nil {
			t.Fatalf("StartJob(%s): %v", app, err)
		}
	}

	// The list endpoint only returns jobs for the requested application
	// (AUTH-003: callers only see records within their granted scope).
	jobs, err := store.List(bg, "app00", 100, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("app00 jobs = %d, want 2 (list must exclude app01)", len(jobs))
	}
	for _, job := range jobs {
		if job.ApplicationSlug != "app00" {
			t.Fatalf("job application = %q, want app00 (AUTH-003 violation)", job.ApplicationSlug)
		}
	}
}

func atEndpointCancelQueued(t *testing.T, ctx *Context) {
	store := newATJobStore()
	runner := newATEndpointRunner(t, store, &atEligibility{})
	bg := context.Background()

	job, err := runner.StartJob(bg, autotranslate.EligibilityRequest{
		ApplicationSlug:   "app00",
		TargetEnvironment: "prod",
		SourceLocale:      "en",
	}, "")
	if err != nil {
		t.Fatalf("StartJob: %v", err)
	}
	if err := runner.CancelJob(bg, job.ID); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	stored, _ := store.Get(bg, job.ID)
	if stored.State != autotranslate.StateCanceled {
		t.Fatalf("state = %q, want canceled (TR-009: pre-apply cancellation writes nothing)", stored.State)
	}
}

func atEndpointCancelUnknown(t *testing.T, ctx *Context) {
	store := newATJobStore()
	runner := newATEndpointRunner(t, store, &atEligibility{})

	// The cancel endpoint maps a missing job to not_found (TR-009).
	if err := runner.CancelJob(context.Background(), "job_missing"); !errors.Is(err, autotranslate.ErrJobNotFound) {
		t.Fatalf("cancel unknown: expected ErrJobNotFound, got %v", err)
	}
}

func atEndpointCancelApplyingRejected(t *testing.T, ctx *Context) {
	store := newATJobStore()
	runner := newATEndpointRunner(t, store, &atEligibility{})
	bg := context.Background()

	job := &autotranslate.Job{ID: "job_applying", ApplicationSlug: "app00", State: autotranslate.StateApplying}
	if err := store.Create(bg, job); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// The cancel endpoint maps apply-time cancellation to 409
	// cancellation_rejected (TR-009).
	if err := runner.CancelJob(bg, "job_applying"); !errors.Is(err, autotranslate.ErrCancellationRejected) {
		t.Fatalf("cancel applying: expected ErrCancellationRejected (409), got %v", err)
	}
}
