package access_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/access"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file is the P2-003 round-1 review M1 fix: the fail-closed audit
// guarantee (ADR-0033 §2.4 — "a delegation that cannot be audited must not
// commit") previously had zero direct unit-test evidence. These black-box
// tests drive the exported DelegationService surface over the real production
// schema on both backends. White-box tests for the guard's pure logic and the
// actor-type mapping live in delegation_internal_test.go (package access).

// recordingAccessAppender captures the contract-level delegation audit events
// and can inject a failure to prove atomic rollback (the audit append
// participates in the delegation transaction), mirroring the identity
// package's recordingTxAppender (internal/identity/bootstrap_test.go).
type recordingAccessAppender struct {
	mu      sync.Mutex
	events  []access.AuditEvent
	failErr error
}

func (r *recordingAccessAppender) AppendAccessAuditTx(_ context.Context, _ *sql.Tx, event access.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return r.failErr
	}
	r.events = append(r.events, event)
	return nil
}

func (r *recordingAccessAppender) setFailErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failErr = err
}

func (r *recordingAccessAppender) eventCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

// delegationFixture bundles the full P2-003 stack over one leg database with
// a controllable audit appender: the real P1-003 user directory, the
// P1-006/P2-002 domain stores, the P2-001 engine, the shared API-008
// primitive, and the DelegationService under test.
type delegationFixture struct {
	handle       *contract.Handle
	clock        *testutil.ManualClock
	ulids        *testutil.DeterministicULIDGenerator
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	roles        *domain.RoleStore
	engine       *authz.Engine
	idem         *idempotency.Service
	audit        *recordingAccessAppender
	delegation   *access.DelegationService
}

func newDelegationFixture(t *testing.T, handle *contract.Handle) *delegationFixture {
	t.Helper()
	clock := testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := identityUserDirectory{store: users}
	options := []domain.StoreOption{domain.WithClock(clock.Now), domain.WithIDGenerator(newID)}
	applications := domain.NewApplicationStore(handle.DB, handle.Backend, options...)
	grants := domain.NewGrantStore(handle.DB, handle.Backend, lookup, options...)
	roles := domain.NewRoleStore(handle.DB, handle.Backend, lookup, options...)
	engine := authz.NewEngine(
		authz.NewRoleExpandedGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(clock.Now),
		authz.WithCache(),
	)
	idem, err := idempotency.NewService(handle.DB, handle.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock.Now),
		idempotency.WithServiceSleep(clock.Sleep))
	if err != nil {
		t.Fatalf("NewService(idempotency): %v", err)
	}
	recorder := &recordingAccessAppender{}
	delegation, err := access.NewDelegationService(access.DelegationConfig{
		DB:           handle.DB,
		Backend:      handle.Backend,
		Users:        lookup,
		Engine:       engine,
		Idempotency:  idem,
		Audit:        recorder,
		StoreOptions: options,
	})
	if err != nil {
		t.Fatalf("NewDelegationService: %v", err)
	}
	return &delegationFixture{
		handle: handle, clock: clock, ulids: ulids, users: users, applications: applications,
		grants: grants, roles: roles, engine: engine, idem: idem, audit: recorder, delegation: delegation,
	}
}

func (f *delegationFixture) createUser(t *testing.T, email string) identity.User {
	t.Helper()
	user, err := f.users.Create(context.Background(), email, "Test User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return user
}

func (f *delegationFixture) createApplication(t *testing.T, slug string) domain.Application {
	t.Helper()
	application, err := f.applications.Create(context.Background(), slug, "Test Application")
	if err != nil {
		t.Fatalf("create application %s: %v", slug, err)
	}
	return application
}

func (f *delegationFixture) nextKey(t *testing.T) string {
	t.Helper()
	key, err := f.ulids.NewULIDString()
	if err != nil {
		t.Fatalf("NewULIDString: %v", err)
	}
	return key
}

// grantDirect seeds one direct grant through the domain store (fixture
// seeding, outside the delegation surface under test).
func (f *delegationFixture) grantDirect(t *testing.T, applicationID, userID string, scope domain.Scope) {
	t.Helper()
	if _, err := f.grants.Grant(context.Background(), applicationID, userID, scope); err != nil {
		t.Fatalf("grant %q to %s: %v", scope, userID, err)
	}
}

func (f *delegationFixture) caller(user identity.User) authz.Subject {
	return authz.Subject{Kind: authz.SubjectUser, ID: user.ID}
}

// countGrants returns the number of direct grants one user holds on one
// application, read straight from the store.
func (f *delegationFixture) countGrants(t *testing.T, applicationID, userID string) int {
	t.Helper()
	grants, err := f.grants.ListForUser(context.Background(), applicationID, userID)
	if err != nil {
		t.Fatalf("ListForUser: %v", err)
	}
	return len(grants)
}

// idempotencyState reads the durable state of one idempotency record.
func (f *delegationFixture) idempotencyState(t *testing.T, subject, operation, appScope, key string) string {
	t.Helper()
	var state string
	err := f.handle.DB.QueryRowContext(context.Background(), f.handle.Backend.Rebind(
		`SELECT state FROM idempotency_records
		 WHERE subject = ? AND operation = ? AND application_scope = ? AND idempotency_key = ?`),
		subject, operation, appScope, key).Scan(&state)
	if err != nil {
		t.Fatalf("read idempotency record state: %v", err)
	}
	return state
}

// TestDelegationAuditFailureRollsBack is the M1(a) fail-closed proof: when
// the audit append fails inside the DoTx handler, the delegation's domain
// write rolls back, the idempotency record is marked recovery_required, and
// the caller receives 503 idempotency_recovery_required — a delegation that
// cannot be audited does not commit. It mirrors TestBootstrapAtomicRollback
// (internal/identity/bootstrap_test.go). A control sub-test with a working
// appender proves the fixture commits and audits, so the failure above is
// attributable to the injected audit error and the test has teeth.
func TestDelegationAuditFailureRollsBack(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newDelegationFixture(t, handle)
		bg := context.Background()
		application := fixture.createApplication(t, "acme")
		callerUser := fixture.createUser(t, "admin@example.test")
		fixture.grantDirect(t, application.ID, callerUser.ID, domain.ScopeAccessManage)
		caller := fixture.caller(callerUser)
		target := fixture.createUser(t, "target@example.test")

		// Control: a working appender commits the delegation and audits it.
		controlKey := fixture.nextKey(t)
		control, err := fixture.delegation.GrantDirect(bg, caller, "acme", controlKey, target.ID, domain.ScopeContentRead)
		if err != nil {
			t.Fatalf("control GrantDirect: %v", err)
		}
		if control.Status != 200 || control.Replayed {
			t.Fatalf("control GrantDirect = %+v, want first-execution 200", control)
		}
		if got := fixture.countGrants(t, application.ID, target.ID); got != 1 {
			t.Fatalf("control target grants = %d, want 1 (control committed)", got)
		}
		if got := fixture.audit.eventCount(); got != 1 {
			t.Fatalf("control audit events = %d, want 1", got)
		}

		// Fail-closed: inject an audit failure and attempt a second grant.
		injected := errors.New("injected audit append failure")
		fixture.audit.setFailErr(injected)
		failKey := fixture.nextKey(t)
		_, err = fixture.delegation.GrantDirect(bg, caller, "acme", failKey, target.ID, domain.ScopeContentWrite)
		// The handler error surfaces as 503 idempotency_recovery_required
		// (the domain transaction rolled back and the record was marked
		// recovery_required in an idempotency-only transaction).
		var contractErr *idempotency.Error
		if !errors.As(err, &contractErr) {
			t.Fatalf("fail-closed error = %v, want *idempotency.Error", err)
		}
		if contractErr.Status != 503 || contractErr.Code != "idempotency_recovery_required" {
			t.Errorf("fail-closed error = %d %s, want 503 idempotency_recovery_required", contractErr.Status, contractErr.Code)
		}
		if !errors.Is(err, idempotency.ErrRecoveryRequired) {
			t.Errorf("fail-closed error does not wrap ErrRecoveryRequired: %v", err)
		}
		// The domain write rolled back: the target still holds only the
		// control grant, never the failed content.write grant.
		if got := fixture.countGrants(t, application.ID, target.ID); got != 1 {
			t.Errorf("target grants after rollback = %d, want 1 (failed grant rolled back)", got)
		}
		// The failed append emitted nothing.
		if got := fixture.audit.eventCount(); got != 1 {
			t.Errorf("audit events after failed append = %d, want still 1", got)
		}
		// The idempotency record is durably recovery_required. The operation
		// and application scope use the same exported constant and
		// "application:"+slug formation that buildRequest persists (P2-003
		// R2, quality nit: no magic strings).
		state := fixture.idempotencyState(t, caller.String(), access.OperationGrantDirect, "application:"+application.Slug, failKey)
		if state != string(idempotency.StateRecoveryRequired) {
			t.Errorf("idempotency record state = %q, want %q", state, idempotency.StateRecoveryRequired)
		}
		// A same-key retry never re-executes: it follows recovery (503).
		fixture.audit.setFailErr(nil)
		_, err = fixture.delegation.GrantDirect(bg, caller, "acme", failKey, target.ID, domain.ScopeContentWrite)
		var retryErr *idempotency.Error
		if !errors.As(err, &retryErr) || retryErr.Code != "idempotency_recovery_required" {
			t.Errorf("same-key retry error = %v, want idempotency_recovery_required (never re-executed)", err)
		}
		if got := fixture.countGrants(t, application.ID, target.ID); got != 1 {
			t.Errorf("target grants after retry = %d, want 1 (retry re-executed nothing)", got)
		}
	})
}

// TestNewDelegationServiceNilDependencies is the M1(b) construction proof:
// every required dependency is rejected when nil, including the audit
// appender — a nil appender is a programmer error surfaced at the
// composition root rather than a silent no-audit mode (fail closed).
func TestNewDelegationServiceNilDependencies(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newDelegationFixture(t, handle)
		lookup := identityUserDirectory{store: fixture.users}
		valid := access.DelegationConfig{
			DB:           handle.DB,
			Backend:      handle.Backend,
			Users:        lookup,
			Engine:       fixture.engine,
			Idempotency:  fixture.idem,
			Audit:        fixture.audit,
			StoreOptions: []domain.StoreOption{domain.WithClock(fixture.clock.Now)},
		}
		if _, err := access.NewDelegationService(valid); err != nil {
			t.Fatalf("valid config rejected: %v", err)
		}

		cases := []struct {
			name   string
			mutate func(*access.DelegationConfig)
			want   string
		}{
			{"nil DB", func(c *access.DelegationConfig) { c.DB = nil }, "database handle"},
			{"empty Backend", func(c *access.DelegationConfig) { c.Backend = "" }, "backend"},
			{"nil Users", func(c *access.DelegationConfig) { c.Users = nil }, "existing-user lookup"},
			{"nil Engine", func(c *access.DelegationConfig) { c.Engine = nil }, "authorization engine"},
			{"nil Idempotency", func(c *access.DelegationConfig) { c.Idempotency = nil }, "idempotency service"},
			{"nil Audit", func(c *access.DelegationConfig) { c.Audit = nil }, "audit appender"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := valid
				tc.mutate(&cfg)
				_, err := access.NewDelegationService(cfg)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("NewDelegationService(%s) error = %v, want an error containing %q", tc.name, err, tc.want)
				}
			})
		}
	})
}

// TestDelegationRejectionMapping is the M1(e) proof for the two
// non-recorded RejectionError branches on the exported surface: a missing
// application maps to a 404 resource_not_found RejectionError (resolved
// before authorization, burning no key) and a caller lacking access.manage
// maps to a 403 permission_denied RejectionError. It also pins the
// RejectionError type's Error/Unwrap contract.
func TestDelegationRejectionMapping(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newDelegationFixture(t, handle)
		bg := context.Background()
		application := fixture.createApplication(t, "acme")
		callerUser := fixture.createUser(t, "admin@example.test")
		fixture.grantDirect(t, application.ID, callerUser.ID, domain.ScopeAccessManage)
		caller := fixture.caller(callerUser)
		stranger := fixture.caller(fixture.createUser(t, "stranger@example.test"))
		target := fixture.createUser(t, "target@example.test")

		// 404 branch: missing application, resolved before authorization.
		_, err := fixture.delegation.GrantDirect(bg, caller, "no-such-app", fixture.nextKey(t), target.ID, domain.ScopeContentRead)
		var rejection *access.RejectionError
		if !errors.As(err, &rejection) {
			t.Fatalf("missing-app error = %v, want *access.RejectionError", err)
		}
		if rejection.Status != 404 || rejection.Code != "resource_not_found" {
			t.Errorf("missing-app rejection = %d %s, want 404 resource_not_found", rejection.Status, rejection.Code)
		}
		if !errors.Is(rejection, domain.ErrApplicationNotFound) {
			t.Errorf("missing-app rejection does not wrap ErrApplicationNotFound: %v", rejection)
		}

		// 403 branch: caller lacks access.manage on the target application.
		_, err = fixture.delegation.GrantDirect(bg, stranger, "acme", fixture.nextKey(t), target.ID, domain.ScopeContentRead)
		if !errors.As(err, &rejection) {
			t.Fatalf("denied error = %v, want *access.RejectionError", err)
		}
		if rejection.Status != 403 || rejection.Code != "permission_denied" {
			t.Errorf("denied rejection = %d %s, want 403 permission_denied", rejection.Status, rejection.Code)
		}

		// Neither rejection burned a key or wrote a grant: the target holds
		// nothing and a fresh key still executes.
		if got := fixture.countGrants(t, application.ID, target.ID); got != 0 {
			t.Errorf("target grants after rejections = %d, want 0", got)
		}
		if _, err := fixture.delegation.GrantDirect(bg, caller, "acme", fixture.nextKey(t), target.ID, domain.ScopeContentRead); err != nil {
			t.Errorf("fresh-key GrantDirect after rejections: %v", err)
		}
	})

	// RejectionError type contract (no database needed).
	cause := errors.New("root cause")
	rejection := &access.RejectionError{Status: 403, Code: "permission_denied", Err: cause}
	if !strings.Contains(rejection.Error(), "403") || !strings.Contains(rejection.Error(), "permission_denied") {
		t.Errorf("RejectionError.Error() = %q, want it to name status and code", rejection.Error())
	}
	if !errors.Is(rejection, cause) {
		t.Errorf("RejectionError does not unwrap to its cause")
	}
}

// TestAuditAppenderFunc is the P2-003 R2 tests-minor-2 fix: the exported
// AuditAppenderFunc adapter (delegation.go) was referenced nowhere, i.e. dead
// exported API. It is the idiomatic func-adapter for the AuditAppender port —
// it lets a test or the composition root supply an appender without defining
// a struct — so it is retained and pinned here: the adapter must delegate the
// call faithfully and propagate the underlying function's error.
func TestAuditAppenderFunc(t *testing.T) {
	ctx := context.Background()
	event := access.AuditEvent{
		Action:          access.ActionRoleCreated,
		ActorType:       access.AuditActorTypeUser,
		ActorID:         "user-1",
		ApplicationSlug: "acme",
	}

	// Delegation: the adapter invokes the underlying function with the same
	// context and event (the function ignores the tx, which the adapter
	// passes through untouched).
	var gotCtx context.Context
	var gotEvent access.AuditEvent
	adapter := access.AuditAppenderFunc(func(c context.Context, _ *sql.Tx, e access.AuditEvent) error {
		gotCtx, gotEvent = c, e
		return nil
	})
	if err := adapter.AppendAccessAuditTx(ctx, nil, event); err != nil {
		t.Fatalf("AppendAccessAuditTx: %v", err)
	}
	if gotCtx != ctx || gotEvent != event {
		t.Errorf("adapter did not delegate args faithfully: got %+v", gotEvent)
	}

	// Error propagation: the underlying function's error surfaces unchanged.
	want := errors.New("injected append failure")
	failing := access.AuditAppenderFunc(func(context.Context, *sql.Tx, access.AuditEvent) error { return want })
	if err := failing.AppendAccessAuditTx(ctx, nil, event); !errors.Is(err, want) {
		t.Errorf("adapter error = %v, want the wrapped %v", err, want)
	}
}

// TestDelegationRecordedFailureErrHelper is the P2-003 R2 ux-minor-1 /
// coherence-minor-1 fix: Result.Err() had no end-to-end evidence. This drives
// real DoTx round-trips through the DelegationService that produce recorded
// failure outcomes (which return a nil error) and asserts Result.Err()
// surfaces the correct *idempotency.Error — unifying the recorded-rejection
// channel with the error-returning channels for callers.
func TestDelegationRecordedFailureErrHelper(t *testing.T) {
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		fixture := newDelegationFixture(t, handle)
		bg := context.Background()
		application := fixture.createApplication(t, "acme")
		callerUser := fixture.createUser(t, "admin@example.test")
		fixture.grantDirect(t, application.ID, callerUser.ID, domain.ScopeAccessManage)
		caller := fixture.caller(callerUser)
		target := fixture.createUser(t, "target@example.test")

		// Recorded 404: assigning a missing role returns a nil error but a
		// recorded 404 outcome; Result.Err() must surface it.
		missing, err := fixture.delegation.AssignRole(bg, caller, "acme", fixture.nextKey(t), target.ID, "no-such-role")
		if err != nil {
			t.Fatalf("AssignRole(missing role) surfaced error: %v", err)
		}
		if missing.Status != 404 || missing.Replayed {
			t.Fatalf("AssignRole(missing role) = %+v, want first-execution recorded 404", missing)
		}
		var notFound *idempotency.Error
		if err := missing.Err(); !errors.As(err, &notFound) || notFound.Status != 404 || notFound.Code != "resource_not_found" {
			t.Errorf("recorded 404 Result.Err() = %v, want 404 resource_not_found", err)
		}

		// Recorded 409: a duplicate direct grant (fresh key, same payload).
		if _, err := fixture.delegation.GrantDirect(bg, caller, "acme", fixture.nextKey(t), target.ID, domain.ScopeContentRead); err != nil {
			t.Fatalf("GrantDirect: %v", err)
		}
		dup, err := fixture.delegation.GrantDirect(bg, caller, "acme", fixture.nextKey(t), target.ID, domain.ScopeContentRead)
		if err != nil {
			t.Fatalf("duplicate GrantDirect surfaced error: %v", err)
		}
		if dup.Status != 409 || dup.Replayed {
			t.Fatalf("duplicate GrantDirect = %+v, want first-execution recorded 409", dup)
		}
		var conflict *idempotency.Error
		if err := dup.Err(); !errors.As(err, &conflict) || conflict.Status != 409 || conflict.Code != "resource_conflict" {
			t.Errorf("recorded 409 Result.Err() = %v, want 409 resource_conflict", err)
		}

		// Success yields a nil Err().
		ok, err := fixture.delegation.GrantDirect(bg, caller, "acme", fixture.nextKey(t), target.ID, domain.ScopeContentWrite)
		if err != nil {
			t.Fatalf("GrantDirect success: %v", err)
		}
		if err := ok.Err(); err != nil {
			t.Errorf("success Result.Err() = %v, want nil", err)
		}
	})
}
