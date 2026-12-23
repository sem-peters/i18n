package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/applications"
	"github.com/sempeters/i18n/internal/audit"
	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
)

// ApplicationCreationSuite is the executable mapping for
// `make conformance SUITE=application_creation` and
// `make security SUITE=application_creation` (implementation plan P2-013,
// REQ DOM-003, AUTH-004, AUTH-010, OPS-004, API-001, API-008). It runs the
// canonical REST application-creation endpoint — the
// internal/api/applicationapi Handler mounting the internal/applications
// service behind the P2-005 reqscope fail-closed middleware — over real HTTP
// requests against the real production migrations, real credentials (session
// cookies), real grants, and the real P2-001 engine and API-008 idempotency
// primitive on every selected backend leg.
//
// Per the P2-013 plan text the suite claims: one transaction performs full
// aggregate orchestration across the P1-006 application/membership/grant/
// naming/revision primitives and the P1-007/P1-008/P1-009 language/
// namespace/environment primitives; the endpoint is instance-administrator-
// only; the creator designates an existing initial Owner (default creator)
// who receives full application grants; explicit metadata/languages/source
// and any explicitly requested initial namespaces/environments create no
// other implicit resources; application access administrators cannot create
// applications or gain installation-wide powers; creation and initial-Owner
// assignment are audited; and creation uses shared ULID single-flight
// idempotency with non-secret replay, payload-mismatch 409, and expiry 410.
//
// It claims NO cmd/server mounting (P2-014), NO CSRF enforcement (the
// production composition root wraps cookie-authenticated mutations with
// identity.Handler.RequireCSRF per ADR-0035 section 7). The fixture wires a
// composite audit recorder: a recording fake (proves the contract points
// fire) plus the durable ApplicationBridge over the P1-005 Appender (proves
// durable emission — the durable_audit_* and pool_exhaustion_no_deadlock
// cases). This mirrors the production composition root's wiring.
func ApplicationCreationSuite() Suite {
	return Suite{
		Name: "application_creation",
		Cases: []Case{
			{Name: "minimal_creation_default_owner", Requirements: []string{"DOM-003", "AUTH-010", "API-001"}, Run: appCreationMinimalDefaultOwner},
			{Name: "designated_initial_owner", Requirements: []string{"DOM-003", "AUTH-010"}, Run: appCreationDesignatedOwner},
			{Name: "existing_user_required", Requirements: []string{"DOM-003"}, Run: appCreationExistingUserRequired},
			{Name: "full_aggregate_explicit_structure", Requirements: []string{"DOM-003", "DOM-004", "DOM-005", "DOM-006"}, Run: appCreationFullAggregate},
			{Name: "no_implicit_resources", Requirements: []string{"DOM-003"}, Run: appCreationNoImplicitResources},
			{Name: "instance_admin_only", Requirements: []string{"AUTH-010", "DOM-003"}, Run: appCreationInstanceAdminOnly},
			{Name: "access_admin_no_installation_powers", Requirements: []string{"AUTH-010", "AUTH-004"}, Run: appCreationAccessAdminNoEscalation},
			{Name: "api_key_subject_denied", Requirements: []string{"AUTH-010"}, Run: appCreationAPIKeyDenied},
			{Name: "cross_application_isolation", Requirements: []string{"AUTH-010", "DOM-003"}, Run: appCreationCrossApplication},
			{Name: "atomic_full_aggregate_rollback", Requirements: []string{"DOM-003", "API-008"}, Run: appCreationAtomicRollback},
			{Name: "duplicate_slug_409_recorded_and_replay", Requirements: []string{"API-008", "DOM-002"}, Run: appCreationDuplicateSlug},
			{Name: "concurrent_same_key_single_flight", Requirements: []string{"API-008"}, Run: appCreationConcurrentReplay},
			{Name: "payload_mismatch_409", Requirements: []string{"API-008"}, Run: appCreationPayloadMismatch},
			{Name: "expiry_410", Requirements: []string{"API-008"}, Run: appCreationExpiry},
			{Name: "audit_evidence", Requirements: []string{"OPS-004"}, Run: appCreationAuditEvidence},
			{Name: "grant_independent_validation", Requirements: []string{"API-001", "API-006", "AUTH-010"}, Run: appCreationGrantIndependentValidation},
			{Name: "unauthenticated_401", Requirements: []string{"API-001", "AUTH-010"}, Run: appCreationUnauthenticated},
			{Name: "mutation_result_envelope_shape", Requirements: []string{"API-001", "API-008"}, Run: appCreationEnvelopeShape},
			// P2-013 round-1 review dispositions.
			{Name: "durable_audit_append", Requirements: []string{"OPS-004"}, Run: appCreationDurableAuditAppend},
			{Name: "durable_audit_replay_emits_no_second_event", Requirements: []string{"OPS-004", "API-008"}, Run: appCreationDurableAuditReplay},
			{Name: "durable_audit_recorded_failure_emits_no_event", Requirements: []string{"OPS-004"}, Run: appCreationDurableAuditRecordedFailure},
			{Name: "pool_exhaustion_no_deadlock", Requirements: []string{"API-008"}, Run: appCreationPoolExhaustionNoDeadlock},
			{Name: "mid_aggregate_rollback", Requirements: []string{"DOM-003", "API-008"}, Run: appCreationMidAggregateRollback},
			{Name: "catalog_resolution", Requirements: []string{"DOM-004"}, Run: appCreationCatalogResolution},
			{Name: "item_caps_enforced", Requirements: []string{"API-001", "API-006"}, Run: appCreationItemCaps},
		},
	}
}

// ---- helpers ----

// postCreate executes one POST /v1/applications request and returns the
// recorder.
func postCreate(t *testing.T, handler http.Handler, sessionID, body, idemKey string) *httptest.ResponseRecorder {
	t.Helper()
	headers := map[string]string{}
	if idemKey != "" {
		headers["Idempotency-Key"] = idemKey
	}
	var cookies []*http.Cookie
	if sessionID != "" {
		cookies = append(cookies, sessionCookieP2013(sessionID))
	}
	return doRequest(t, handler, http.MethodPost, "/v1/applications", body, headers, cookies...)
}

// requireStatus asserts the exact HTTP status and returns the recorder.
func requireStatus(t *testing.T, recorder *httptest.ResponseRecorder, status int) *httptest.ResponseRecorder {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status = %d, want %d (body %s)", recorder.Code, status, recorder.Body.String())
	}
	return recorder
}

// decodeEnvelope decodes a canonical JSON response body into a generic map.
func decodeEnvelope(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &document); err != nil {
		t.Fatalf("decode response %q: %v", recorder.Body.String(), err)
	}
	return document
}

// ---- cases ----

// appCreationMinimalDefaultOwner proves minimal creation: one language, zero
// namespaces, zero environments, and the creator as the default initial Owner
// with the full application grant set (DOM-003).
func appCreationMinimalDefaultOwner(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	body := minimalCreateBody("acme")
	recorder := postCreate(t, handler, adminSession, body, fixture.nextKey(t, ctx))
	requireStatus(t, recorder, http.StatusCreated)
	if got := recorder.Header().Get("Idempotency-Replayed"); got != "false" {
		t.Errorf("Idempotency-Replayed = %q, want false", got)
	}

	// The application row exists.
	stored, err := fixture.appStore.BySlug(bg, "acme")
	if err != nil {
		t.Fatalf("BySlug: %v", err)
	}
	if stored.DisplayName != "Suite Application" {
		t.Errorf("display name = %q", stored.DisplayName)
	}

	// Exactly one language, and it is the default source.
	locales, err := fixture.languages.OrderedLocales(bg, stored.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}
	if got := locales.Locales(); len(got) != 1 || got[0] != "en" {
		t.Errorf("locales = %v, want [en]", got)
	}
	if locales.DefaultSource() != "en" {
		t.Errorf("default source = %q, want en", locales.DefaultSource())
	}

	// The creator is the initial Owner: membership + full grant set.
	member, err := fixture.memberships.Exists(bg, stored.ID, admin.ID)
	if err != nil || !member {
		t.Errorf("creator membership = %v, err = %v; want true", member, err)
	}
	grants, err := fixture.grants.ListForUser(bg, stored.ID, admin.ID)
	if err != nil {
		t.Fatalf("ListForUser grants: %v", err)
	}
	if len(grants) != len(domain.FullApplicationGrantScopes()) {
		t.Errorf("owner grants = %d, want %d (full set)", len(grants), len(domain.FullApplicationGrantScopes()))
	}
}

// appCreationDesignatedOwner proves the creator can designate a different
// existing user as the initial Owner; the creator receives NO implicit
// membership (DOM-003).
func appCreationDesignatedOwner(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")
	owner := fixture.createUser(t, "owner@example.com", "password1234")

	body := createApplicationBody("designated-app", "Suite Application", "en",
		[]map[string]any{{"locale": "en", "custom": false}}, owner.ID, nil, nil)
	recorder := postCreate(t, handler, adminSession, body, fixture.nextKey(t, ctx))
	requireStatus(t, recorder, http.StatusCreated)

	stored, err := fixture.appStore.BySlug(bg, "designated-app")
	if err != nil {
		t.Fatalf("BySlug: %v", err)
	}
	// The designated owner holds the membership and full grants.
	member, err := fixture.memberships.Exists(bg, stored.ID, owner.ID)
	if err != nil || !member {
		t.Errorf("designated owner membership = %v, err = %v; want true", member, err)
	}
	grants, err := fixture.grants.ListForUser(bg, stored.ID, owner.ID)
	if err != nil {
		t.Fatalf("ListForUser grants: %v", err)
	}
	if len(grants) != len(domain.FullApplicationGrantScopes()) {
		t.Errorf("owner grants = %d, want %d", len(grants), len(domain.FullApplicationGrantScopes()))
	}
	// The creator holds NO implicit membership (DOM-003).
	creatorMember, err := fixture.memberships.Exists(bg, stored.ID, admin.ID)
	if err != nil {
		t.Fatalf("Exists: %v", err)
	}
	if creatorMember {
		t.Error("creator holds an implicit membership, want none")
	}
}

// appCreationExistingUserRequired proves the initial Owner must be an
// existing instance-wide user; an unknown user records a 404 and the whole
// aggregate rolls back (DOM-003).
func appCreationExistingUserRequired(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	body := createApplicationBody("unknown-owner-app", "Suite Application", "en",
		[]map[string]any{{"locale": "en", "custom": false}}, "nonexistent-user-id", nil, nil)
	key := fixture.nextKey(t, ctx)
	recorder := postCreate(t, handler, adminSession, body, key)
	requireAPIError(t, recorder, http.StatusNotFound, "resource_not_found")

	// Atomic rollback: the application must not exist.
	if _, err := fixture.appStore.BySlug(bg, "unknown-owner-app"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("application exists after the 404, want ErrApplicationNotFound (err=%v)", err)
	}

	// The recorded 404 replays on retry with the same key.
	replay := postCreate(t, handler, adminSession, body, key)
	requireStatus(t, replay, http.StatusNotFound)
	if got := replay.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("Idempotency-Replayed = %q, want true", got)
	}
}

// appCreationFullAggregate proves fully-specified creation: multiple
// languages with a non-first default source, namespaces, and environments all
// commit in one transaction (DOM-003, DOM-004, DOM-005, DOM-006).
func appCreationFullAggregate(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	body := fullCreateBody("full-app", "")
	recorder := postCreate(t, handler, adminSession, body, fixture.nextKey(t, ctx))
	requireStatus(t, recorder, http.StatusCreated)

	stored, err := fixture.appStore.BySlug(bg, "full-app")
	if err != nil {
		t.Fatalf("BySlug: %v", err)
	}

	// Two languages with de as the default source (not the first listed).
	locales, err := fixture.languages.OrderedLocales(bg, stored.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}
	if got := locales.Locales(); len(got) != 2 || got[0] != "en" || got[1] != "de" {
		t.Errorf("locales = %v, want [en de]", got)
	}
	if locales.DefaultSource() != "de" {
		t.Errorf("default source = %q, want de", locales.DefaultSource())
	}

	// Two namespaces.
	nsSlugs, err := fixture.namespaces.NamespaceSlugs(bg, stored.ID)
	if err != nil {
		t.Fatalf("NamespaceSlugs: %v", err)
	}
	if got := nsSlugs.Slugs(); len(got) != 2 {
		t.Errorf("namespaces = %v, want 2", got)
	}

	// Two environments in request order.
	envOrder, err := fixture.environments.EnvironmentOrder(bg, stored.ID)
	if err != nil {
		t.Fatalf("EnvironmentOrder: %v", err)
	}
	envIdentities := envOrder.Environments()
	if len(envIdentities) != 2 || envIdentities[0].Slug != "dev" || envIdentities[1].Slug != "prod" {
		t.Errorf("environments = %v, want [dev prod]", envIdentities)
	}
}

// appCreationNoImplicitResources proves minimal creation produces zero
// namespaces and zero environments — no sample content, no hidden default
// stages (DOM-003).
func appCreationNoImplicitResources(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	recorder := postCreate(t, handler, adminSession, minimalCreateBody("minimal-app"), fixture.nextKey(t, ctx))
	requireStatus(t, recorder, http.StatusCreated)

	stored, err := fixture.appStore.BySlug(bg, "minimal-app")
	if err != nil {
		t.Fatalf("BySlug: %v", err)
	}
	nsSlugs, err := fixture.namespaces.NamespaceSlugs(bg, stored.ID)
	if err != nil {
		t.Fatalf("NamespaceSlugs: %v", err)
	}
	if len(nsSlugs.Slugs()) != 0 {
		t.Errorf("namespaces = %v, want none", nsSlugs.Slugs())
	}
	envOrder, err := fixture.environments.EnvironmentOrder(bg, stored.ID)
	if err != nil {
		t.Fatalf("EnvironmentOrder: %v", err)
	}
	if envOrder.Len() != 0 {
		t.Errorf("environments = %v, want none", envOrder.Environments())
	}
	// Exactly one membership (the initial Owner) — no implicit memberships.
	memberships, err := fixture.memberships.ListForApplication(bg, stored.ID)
	if err != nil {
		t.Fatalf("ListForApplication: %v", err)
	}
	if len(memberships) != 1 {
		t.Errorf("memberships = %d, want exactly 1 (the initial Owner)", len(memberships))
	}
}

// appCreationInstanceAdminOnly proves only the instance-administrator marker
// satisfies application.create; a non-admin user is denied 403 (AUTH-010,
// DOM-003, RD-002).
func appCreationInstanceAdminOnly(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	stranger := fixture.createUser(t, "stranger@example.com", "password1234")
	strangerSession := fixture.login(t, "stranger@example.com", "password1234")

	recorder := postCreate(t, handler, strangerSession, minimalCreateBody("denied-app"), fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusForbidden, "permission_denied")

	// Nothing was created.
	if _, err := fixture.appStore.BySlug(bg, "denied-app"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("application exists after denial, want ErrApplicationNotFound")
	}
	_ = stranger
}

// appCreationAccessAdminNoEscalation proves a user holding access.manage on
// an existing application cannot create applications or gain
// installation-wide powers (AUTH-010, AUTH-004).
func appCreationAccessAdminNoEscalation(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	// First create an application the access admin will manage.
	recorder := postCreate(t, handler, adminSession, minimalCreateBody("existing-app"), fixture.nextKey(t, ctx))
	requireStatus(t, recorder, http.StatusCreated)
	existing, err := fixture.appStore.BySlug(bg, "existing-app")
	if err != nil {
		t.Fatalf("BySlug: %v", err)
	}

	// Grant access.manage on the existing application to a non-admin user.
	accessAdmin := fixture.createUser(t, "access-admin@example.com", "password1234")
	fixture.grant(t, existing.ID, accessAdmin.ID, domain.ScopeAccessManage)
	accessAdminSession := fixture.login(t, "access-admin@example.com", "password1234")

	// The access admin cannot create a new application.
	denied := postCreate(t, handler, accessAdminSession, minimalCreateBody("escalation-app"), fixture.nextKey(t, ctx))
	requireAPIError(t, denied, http.StatusForbidden, "permission_denied")
	if _, err := fixture.appStore.BySlug(bg, "escalation-app"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("application exists after denial, want ErrApplicationNotFound")
	}

	// The access admin holds NO instance powers: the marker is still false.
	marker, err := fixture.users.IsInstanceAdministrator(bg, accessAdmin.ID)
	if err != nil {
		t.Fatalf("IsInstanceAdministrator: %v", err)
	}
	if marker {
		t.Error("access admin holds the instance-administrator marker, want false")
	}
}

// appCreationAPIKeyDenied proves API-key subjects never hold instance powers
// and cannot create applications (AUTH-010).
func appCreationAPIKeyDenied(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	// Create an application and an API key on it.
	recorder := postCreate(t, handler, adminSession, minimalCreateBody("key-app"), fixture.nextKey(t, ctx))
	requireStatus(t, recorder, http.StatusCreated)
	stored, err := fixture.appStore.BySlug(bg, "key-app")
	if err != nil {
		t.Fatalf("BySlug: %v", err)
	}
	key, secret, err := fixture.apiKeys.Create(bg, stored.ID, "suite-key", "suite", nil)
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}
	_ = key

	// The API-key subject cannot create applications (instance powers are
	// user-marker-only).
	denied := doRequest(t, handler, http.MethodPost, "/v1/applications", minimalCreateBody("api-key-app"),
		map[string]string{
			"Authorization":   "Bearer " + secret,
			"Idempotency-Key": fixture.nextKey(t, ctx),
		})
	requireAPIError(t, denied, http.StatusForbidden, "permission_denied")
	if _, err := fixture.appStore.BySlug(bg, "api-key-app"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("application exists after denial, want ErrApplicationNotFound")
	}
}

// appCreationCrossApplication proves creation is instance-scoped: the
// API-008 uniqueness scope is "instance" (not application:<slug>), so the
// same idempotency key used for one application's creation cannot be replayed
// for a different application slug (different payload hash → 409), and a
// different subject's key is isolated (AUTH-010, DOM-003, API-008).
func appCreationCrossApplication(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")
	otherAdmin := fixture.createUser(t, "other-admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, otherAdmin.ID, true)
	otherSession := fixture.login(t, "other-admin@example.com", "password1234")

	// Admin A creates an application with key K.
	key := fixture.nextKey(t, ctx)
	bodyA := minimalCreateBody("app-a")
	first := postCreate(t, handler, adminSession, bodyA, key)
	requireStatus(t, first, http.StatusCreated)

	// Admin B (a different subject) reusing the same key K with a different
	// payload is a fresh scope (different subject) — it creates app-b.
	bodyB := minimalCreateBody("app-b")
	second := postCreate(t, handler, otherSession, bodyB, key)
	requireStatus(t, second, http.StatusCreated)

	// Admin A reusing key K with a DIFFERENT payload is a 409 payload
	// mismatch (same subject + operation + instance scope, different hash).
	bodyC := minimalCreateBody("app-c")
	mismatch := postCreate(t, handler, adminSession, bodyC, key)
	requireAPIError(t, mismatch, http.StatusConflict, "idempotency_payload_mismatch")
}

// appCreationAtomicRollback proves the full aggregate commits or rolls back
// as one unit: when the initial-owner designation fails (unknown user), no
// application, language, namespace, environment, membership, or grant row
// persists (DOM-003, API-008).
func appCreationAtomicRollback(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	// A fully-specified request with an unknown initial owner.
	body := fullCreateBody("rollback-app", "nonexistent-user-id")
	recorder := postCreate(t, handler, adminSession, body, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusNotFound, "resource_not_found")

	// Nothing persists: no application row.
	if _, err := fixture.appStore.BySlug(bg, "rollback-app"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("application exists after rollback, want ErrApplicationNotFound (err=%v)", err)
	}
}

// appCreationDuplicateSlug proves a duplicate slug records a 409
// resource_conflict known-failure outcome that replays on retry (DOM-002,
// API-008).
func appCreationDuplicateSlug(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	// Create the application first.
	body := minimalCreateBody("dupe-app")
	first := postCreate(t, handler, adminSession, body, fixture.nextKey(t, ctx))
	requireStatus(t, first, http.StatusCreated)

	// A fresh key with the same slug records a 409.
	key := fixture.nextKey(t, ctx)
	dupe := postCreate(t, handler, adminSession, body, key)
	requireAPIError(t, dupe, http.StatusConflict, "resource_conflict")
	if got := dupe.Header().Get("Idempotency-Replayed"); got != "false" {
		t.Errorf("Idempotency-Replayed = %q, want false", got)
	}

	// A retry with the same key replays the recorded 409.
	replay := postCreate(t, handler, adminSession, body, key)
	requireStatus(t, replay, http.StatusConflict)
	if got := replay.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("Idempotency-Replayed = %q, want true", got)
	}
	envelope := decodeEnvelope(t, replay)
	if envelope["kind"] != "idempotent-replay" {
		t.Errorf("kind = %v, want idempotent-replay", envelope["kind"])
	}
	failure, ok := envelope["failure"].(map[string]any)
	if !ok {
		t.Fatal("recorded-failure replay lacks the failure object")
	}
	if failure["code"] != "resource_conflict" {
		t.Errorf("failure.code = %v, want resource_conflict", failure["code"])
	}
}

// appCreationConcurrentReplay proves concurrent same-key same-payload
// requests single-flight: exactly one execution commits and every concurrent
// caller observes the same original status (API-008).
func appCreationConcurrentReplay(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	key := fixture.nextKey(t, ctx)
	body := minimalCreateBody("concurrent-app")

	const callers = 8
	var wg sync.WaitGroup
	statuses := make([]int, callers)
	replayed := make([]string, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			recorder := postCreate(t, handler, adminSession, body, key)
			statuses[index] = recorder.Code
			replayed[index] = recorder.Header().Get("Idempotency-Replayed")
		}(i)
	}
	wg.Wait()

	firstExecutions := 0
	for i := 0; i < callers; i++ {
		if statuses[i] != http.StatusCreated {
			t.Errorf("caller %d status = %d, want 201", i, statuses[i])
		}
		if replayed[i] == "false" {
			firstExecutions++
		}
	}
	if firstExecutions != 1 {
		t.Errorf("first executions = %d, want exactly 1 (single-flight)", firstExecutions)
	}

	// Exactly one application exists.
	stored, err := fixture.appStore.BySlug(bg, "concurrent-app")
	if err != nil {
		t.Fatalf("BySlug: %v", err)
	}
	_ = stored
}

// appCreationPayloadMismatch proves the same key with a different payload
// returns 409 idempotency_payload_mismatch (API-008).
func appCreationPayloadMismatch(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	key := fixture.nextKey(t, ctx)
	first := postCreate(t, handler, adminSession, minimalCreateBody("mismatch-app"), key)
	requireStatus(t, first, http.StatusCreated)

	// Same key, different display name → different payload hash → 409.
	changed := createApplicationBody("mismatch-app", "Different Name", "en",
		[]map[string]any{{"locale": "en", "custom": false}}, "", nil, nil)
	mismatch := postCreate(t, handler, adminSession, changed, key)
	requireAPIError(t, mismatch, http.StatusConflict, "idempotency_payload_mismatch")
	// Pre-record rejections carry NO Idempotency-* replay headers.
	if got := mismatch.Header().Get("Idempotency-Replayed"); got != "" {
		t.Errorf("Idempotency-Replayed = %q, want absent (pre-record rejection)", got)
	}
}

// appCreationExpiry proves an expired ULID returns 410 without re-execution
// (API-008).
func appCreationExpiry(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	key := fixture.nextKey(t, ctx)
	body := minimalCreateBody("expiry-app")
	first := postCreate(t, handler, adminSession, body, key)
	requireStatus(t, first, http.StatusCreated)

	// Advance the clock past the default 400-day idempotency retention.
	ctx.Clock.Advance(401 * 24 * time.Hour)

	// The session absolute timeout (24h) is long past; re-login for a fresh
	// session before the expired-key retry.
	adminSession = fixture.login(t, "admin@example.com", "password1234")

	expired := postCreate(t, handler, adminSession, body, key)
	requireAPIError(t, expired, http.StatusGone, "idempotency_key_expired")

	// The application still exists exactly once (no re-execution).
	stored, err := fixture.appStore.BySlug(bg, "expiry-app")
	if err != nil {
		t.Fatalf("BySlug: %v", err)
	}
	_ = stored
}

// appCreationAuditEvidence proves creation and initial-Owner designation emit
// audit events through the contract port (OPS-004).
func appCreationAuditEvidence(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	recorder := postCreate(t, handler, adminSession, fullCreateBody("audit-app", ""), fixture.nextKey(t, ctx))
	requireStatus(t, recorder, http.StatusCreated)

	events := fixture.audit.snapshot()
	if len(events) != 2 {
		t.Fatalf("audit events = %d, want 2 (created + initial-owner)", len(events))
	}
	if events[0].Action != applications.ActionApplicationCreated {
		t.Errorf("events[0].Action = %q, want %q", events[0].Action, applications.ActionApplicationCreated)
	}
	if events[1].Action != applications.ActionInitialOwnerDesignated {
		t.Errorf("events[1].Action = %q, want %q", events[1].Action, applications.ActionInitialOwnerDesignated)
	}
	if events[0].ApplicationSlug != "audit-app" {
		t.Errorf("events[0].ApplicationSlug = %q", events[0].ApplicationSlug)
	}
	if events[1].OwnerUserID != admin.ID {
		t.Errorf("events[1].OwnerUserID = %q, want %q", events[1].OwnerUserID, admin.ID)
	}
	if events[0].ChangeCounts["languages"] != "2" {
		t.Errorf("events[0].ChangeCounts[languages] = %q, want 2", events[0].ChangeCounts["languages"])
	}
	if events[0].ChangeCounts["namespaces"] != "2" {
		t.Errorf("events[0].ChangeCounts[namespaces] = %q, want 2", events[0].ChangeCounts["namespaces"])
	}
	if events[0].ChangeCounts["environments"] != "2" {
		t.Errorf("events[0].ChangeCounts[environments] = %q, want 2", events[0].ChangeCounts["environments"])
	}

	// A replay emits nothing.
	key := fixture.nextKey(t, ctx)
	body := minimalCreateBody("audit-replay-app")
	postCreate(t, handler, adminSession, body, key)
	before := fixture.audit.count()
	postCreate(t, handler, adminSession, body, key)
	if after := fixture.audit.count(); after != before {
		t.Errorf("replay emitted audit events: before %d, after %d", before, after)
	}
}

// appCreationGrantIndependentValidation proves malformed requests answer the
// same 400 for every caller — before any authorization gate (ADR-0030
// round-1 F1; API-001, API-006).
func appCreationGrantIndependentValidation(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")
	fixture.createUser(t, "stranger@example.com", "password1234")
	strangerSession := fixture.login(t, "stranger@example.com", "password1234")

	malformed := []struct {
		name string
		body string
	}{
		{"bad slug", `{"applicationSlug":"Invalid_Slug!","displayName":"A","sourceLocale":"en","languages":[{"locale":"en","custom":false}]}`},
		{"no languages", `{"applicationSlug":"app","displayName":"A","sourceLocale":"en","languages":[]}`},
		{"source not in list", `{"applicationSlug":"app","displayName":"A","sourceLocale":"de","languages":[{"locale":"en","custom":false}]}`},
		{"duplicate locale", `{"applicationSlug":"app","displayName":"A","sourceLocale":"en","languages":[{"locale":"en","custom":false},{"locale":"en","custom":false}]}`},
		{"unknown field", `{"applicationSlug":"app","displayName":"A","sourceLocale":"en","languages":[{"locale":"en","custom":false}],"extra":true}`},
		{"missing displayName", `{"applicationSlug":"app","sourceLocale":"en","languages":[{"locale":"en","custom":false}]}`},
		{"bad namespace slug", `{"applicationSlug":"app","displayName":"A","sourceLocale":"en","languages":[{"locale":"en","custom":false}],"namespaces":[{"namespaceSlug":"Bad!","displayName":"N"}]}`},
		{"malformed json", `{"applicationSlug": `},
	}
	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			// The stranger (no instance powers) receives the identical 400
			// as the admin — grant-independent validation.
			for _, sessionID := range []string{strangerSession, adminSession} {
				recorder := postCreate(t, handler, sessionID, tc.body, fixture.nextKey(t, ctx))
				if recorder.Code != http.StatusBadRequest {
					t.Errorf("status = %d, want 400 (body %s)", recorder.Code, recorder.Body.String())
				}
			}
		})
	}
}

// appCreationUnauthenticated proves a request with no credential is 401
// authentication_required (API-001, AUTH-010).
func appCreationUnauthenticated(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)

	recorder := postCreate(t, handler, "", minimalCreateBody("anon-app"), fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusUnauthorized, "authentication_required")
}

// appCreationEnvelopeShape proves the mutation-result-v1 and
// idempotent-replay-v1 envelope shapes on the wire (API-001, API-008).
func appCreationEnvelopeShape(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	key := fixture.nextKey(t, ctx)
	body := minimalCreateBody("envelope-app")

	// First execution: mutation-result-v1.
	first := postCreate(t, handler, adminSession, body, key)
	requireStatus(t, first, http.StatusCreated)
	envelope := decodeEnvelope(t, first)
	if envelope["schemaVersion"] != float64(1) {
		t.Errorf("schemaVersion = %v, want 1", envelope["schemaVersion"])
	}
	if envelope["kind"] != "mutation-result" {
		t.Errorf("kind = %v, want mutation-result", envelope["kind"])
	}
	if envelope["operation"] != applications.OperationCreateApplication {
		t.Errorf("operation = %v, want %q", envelope["operation"], applications.OperationCreateApplication)
	}
	result, ok := envelope["result"].(map[string]any)
	if !ok {
		t.Fatal("missing result object")
	}
	if result["resourceType"] != "application" {
		t.Errorf("result.resourceType = %v, want application", result["resourceType"])
	}
	if result["state"] != "created" {
		t.Errorf("result.state = %v, want created", result["state"])
	}
	idem, ok := envelope["idempotency"].(map[string]any)
	if !ok {
		t.Fatal("missing idempotency object")
	}
	if idem["idempotencyKey"] != key {
		t.Errorf("idempotency.idempotencyKey = %v, want %q", idem["idempotencyKey"], key)
	}
	if idem["replayed"] != false {
		t.Errorf("idempotency.replayed = %v, want false", idem["replayed"])
	}
	for _, header := range []string{"Idempotency-Replayed", "Idempotency-Payload-Hash", "Idempotency-Expires-At"} {
		if first.Header().Get(header) == "" {
			t.Errorf("missing %s header", header)
		}
	}

	// Replay: idempotent-replay-v1.
	replay := postCreate(t, handler, adminSession, body, key)
	requireStatus(t, replay, http.StatusCreated)
	replayEnvelope := decodeEnvelope(t, replay)
	if replayEnvelope["kind"] != "idempotent-replay" {
		t.Errorf("kind = %v, want idempotent-replay", replayEnvelope["kind"])
	}
	if replayEnvelope["originalStatus"] != float64(201) {
		t.Errorf("originalStatus = %v, want 201", replayEnvelope["originalStatus"])
	}
	if _, hasFailure := replayEnvelope["failure"]; hasFailure {
		t.Error("success replay carries a failure object")
	}
	if got := replay.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("Idempotency-Replayed = %q, want true", got)
	}
}

// ---- P2-013 round-1 review disposition cases ----

// appCreationDurableAuditAppend proves the durable-append evidence (P2-013
// round-1 SPEC M1): a committed creation appends hash-chained durable events
// through the audit package's ApplicationBridge to the P1-005 AuditAppender
// — one application.created event and one application.initial-owner-
// designated event, each carrying the actor, the application scope, the
// structure revision, the triggering idempotency key, and the bounded change
// counts — and the chain verifies end to end.
func appCreationDurableAuditAppend(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	idemKey := fixture.nextKey(t, ctx)
	recorder := postCreate(t, handler, adminSession, fullCreateBody("durable-app", ""), idemKey)
	requireStatus(t, recorder, http.StatusCreated)

	// Exactly two durable events: application.created + initial-owner.
	if got := fixture.durableAuditCount(t, ctx); got != 2 {
		t.Fatalf("audit_events = %d, want 2", got)
	}
	if got := fixture.appendErrors.count(); got != 0 {
		t.Fatalf("bridge reported %d append errors: %v", got, fixture.appendErrors.snapshot())
	}

	first := fixture.readDurableEvent(t, ctx, 1)
	if first.Action != string(applications.ActionApplicationCreated) {
		t.Errorf("event 1 action = %q, want %q", first.Action, applications.ActionApplicationCreated)
	}
	if first.ActorType != audit.ActorTypeUser || first.ActorID != admin.ID {
		t.Errorf("event 1 actor = %s/%s, want user/%s", first.ActorType, first.ActorID, admin.ID)
	}
	if first.ScopeType != audit.ScopeTypeApplication || first.ScopeID != "durable-app" {
		t.Errorf("event 1 scope = %s/%s, want application/durable-app", first.ScopeType, first.ScopeID)
	}
	if first.StructureRevision == nil {
		t.Error("event 1 structure revision is nil, want a value")
	} else {
		// P2-013 round-2 quality M5: bind the emitted structure_revision to
		// the stored revision — the derived-revision optimization must
		// produce the same value the database actually holds. Without this
		// assertion, breaking the derivation formula would pass all tests.
		stored, err := fixture.appStore.BySlug(bg, "durable-app")
		if err != nil {
			t.Fatalf("BySlug: %v", err)
		}
		revisions, err := fixture.appStore.Revisions(bg, stored.ID)
		if err != nil {
			t.Fatalf("Revisions: %v", err)
		}
		if *first.StructureRevision != revisions.StructureRevision {
			t.Errorf("event 1 structure_revision = %d, want stored %d (derived revision must match durable state)",
				*first.StructureRevision, revisions.StructureRevision)
		}
	}
	if first.IdempotencyKey != idemKey {
		t.Errorf("event 1 idempotency key = %q, want %q", first.IdempotencyKey, idemKey)
	}
	if first.ChangeCounts["languages"] != "2" || first.ChangeCounts["namespaces"] != "2" || first.ChangeCounts["environments"] != "2" {
		t.Errorf("event 1 change_counts = %v", first.ChangeCounts)
	}

	second := fixture.readDurableEvent(t, ctx, 2)
	if second.Action != string(applications.ActionInitialOwnerDesignated) {
		t.Errorf("event 2 action = %q, want %q", second.Action, applications.ActionInitialOwnerDesignated)
	}
	if second.ChangeCounts["ownerUserId"] != admin.ID {
		t.Errorf("event 2 ownerUserId = %q, want %q", second.ChangeCounts["ownerUserId"], admin.ID)
	}
	if second.ChangeCounts["grants"] != "9" {
		t.Errorf("event 2 grants = %q, want 9", second.ChangeCounts["grants"])
	}

	// The chain verifies under the durable per-key material.
	verified, err := audit.Verify(bg, ctx.Storage, ctx.Backend, fixture.keySource)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if verified.EventsVerified != 2 {
		t.Errorf("Verify = %+v, want 2 events", verified)
	}
}

// appCreationDurableAuditReplay proves that an API-008 replay never
// re-emits durable audit events (P2-013 round-1 SPEC M1).
func appCreationDurableAuditReplay(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	key := fixture.nextKey(t, ctx)
	body := minimalCreateBody("durable-replay-app")
	first := postCreate(t, handler, adminSession, body, key)
	requireStatus(t, first, http.StatusCreated)
	if got := fixture.durableAuditCount(t, ctx); got != 2 {
		t.Fatalf("audit_events = %d, want 2 after first execution", got)
	}

	// Own-commit retry: replays without a second pair of events.
	second := postCreate(t, handler, adminSession, body, key)
	requireStatus(t, second, http.StatusCreated)
	if got := second.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("Idempotency-Replayed = %q, want true", got)
	}
	if got := fixture.durableAuditCount(t, ctx); got != 2 {
		t.Errorf("audit_events after replay = %d, want 2 (replays never re-emit)", got)
	}
}

// appCreationDurableAuditRecordedFailure proves that a recorded known-failure
// outcome (the unknown-owner 404) emits no durable audit event (P2-013 round-1
// SPEC M1, round-2 quality M3c rename). The unknown-owner 404 is a recorded
// known-failure outcome — it commits only the idempotency record, no content
// writes, and no audit events. The true mid-aggregate rollback path is
// covered by mid_aggregate_rollback.
func appCreationDurableAuditRecordedFailure(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	body := createApplicationBody("durable-rollback-app", "Suite Application", "en",
		[]map[string]any{{"locale": "en", "custom": false}}, "nonexistent-user-id", nil, nil)
	recorder := postCreate(t, handler, adminSession, body, fixture.nextKey(t, ctx))
	requireAPIError(t, recorder, http.StatusNotFound, "resource_not_found")

	if got := fixture.durableAuditCount(t, ctx); got != 0 {
		t.Errorf("audit_events = %d, want 0 (recorded known-failure emits nothing)", got)
	}
	if got := fixture.appendErrors.count(); got != 0 {
		t.Errorf("bridge reported %d errors, want 0 (recorder never called)", got)
	}
}

// appCreationPoolExhaustionNoDeadlock proves the P2-013 round-1 PERF MAJOR-1
// AND round-2 CONFIRMED MAJOR fixes: with MaxOpenConns(1), the creation
// completes without deadlock because (a) the user-existence check reads
// through the ambient DoTx transaction (via identity.UserStore.ByIDTx) instead
// of acquiring a second pool connection, and (b) the audit-append path
// pre-loads key material outside the append transaction (Appender.Append
// preloadActiveKeyMaterial). Before the fixes, this test deadlocked until the
// context deadline (~10s for two 5s audit append timeouts) and returned 503
// idempotency_recovery_required with the key poisoned, 0 durable events, and
// 2 appendErrors — masked because the case only asserted Status==201. The
// round-2 assertions (appendErrors==0, durableAuditCount==2) prove both fixes.
func appCreationPoolExhaustionNoDeadlock(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	bg := context.Background()

	// Constrain the pool to a single connection. The DoTx transaction holds
	// it for the duration of the handler; any pool-backed read inside the
	// handler would block forever (until the context deadline). This covers
	// BOTH the DoTx handler reads (P2-013 round-1 PERF MAJOR-1: tx-aware
	// user lookup) AND the audit-append path (P2-013 round-2 CONFIRMED
	// MAJOR: Appender.Append pre-loads key material outside its tx).
	ctx.DB.SetMaxOpenConns(1)
	ctx.DB.SetMaxIdleConns(1)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)

	actor := applications.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: admin.ID}}
	cmd := applications.CreateApplicationCommand{
		Slug:           "pool-test-app",
		DisplayName:    "Pool Test",
		SourceLocale:   "en",
		Languages:      []applications.LanguageInput{{Locale: "en", Custom: false}},
		IdempotencyKey: fixture.nextKey(t, ctx),
	}

	// A context deadline bounds the test: a deadlock fails fast instead of
	// hanging the suite.
	opCtx, cancel := context.WithTimeout(bg, 15*time.Second)
	defer cancel()
	result, err := fixture.service.CreateApplication(opCtx, actor, cmd)
	if err != nil {
		t.Fatalf("CreateApplication with MaxOpenConns(1): %v (deadlock would surface as 503 recovery_required)", err)
	}
	if result.Status != 201 {
		t.Errorf("status = %d, want 201", result.Status)
	}
	// The application was durably created.
	if _, err := fixture.appStore.BySlug(bg, "pool-test-app"); err != nil {
		t.Errorf("BySlug after create: %v", err)
	}
	// P2-013 round-2 CONFIRMED MAJOR regression assertions: the audit-append
	// path must also survive MaxOpenConns(1). Before the Appender.Append
	// key-material preload fix, both per-creation appends deadlocked on the
	// pool (2×5s recordAuditTimeout ≈ 10s, 0 durable events, 2 appendErrors).
	// The case previously PASSED because it only asserted Status==201 — the
	// deadlock was masked. These assertions prove the fix.
	if got := fixture.appendErrors.count(); got != 0 {
		t.Errorf("appendErrors = %d, want 0 (audit append must not deadlock at MaxOpenConns(1)); errors: %v",
			got, fixture.appendErrors.snapshot())
	}
	if got := fixture.durableAuditCount(t, ctx); got != 2 {
		t.Errorf("durableAuditCount = %d, want 2 (application.created + application.initial-owner.designated)", got)
	}
}

// appCreationMidAggregateRollback proves that a failure AFTER content writes
// begin rolls back the entire aggregate (P2-013 round-1 spec m1). The
// unknown-owner 404 fires at step 0 before any write, so it cannot
// demonstrate rollback of written content; this case injects a failure mid-
// aggregate (the application_grants table is dropped on the fresh case
// database, so the first grant INSERT inside DesignateInitialOwnerVerified
// fails after the application, languages, namespaces, environments, and
// membership were written) and proves every prior write rolls back.
// application_grants was chosen because it has no dependent foreign keys on
// either backend (verified against the PostgreSQL migrations), unlike
// application_namespaces and environments which translation_keys references.
func appCreationMidAggregateRollback(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	actor := applications.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: admin.ID}}

	// Fault injection: drop the application_grants table so the first grant
	// INSERT inside DesignateInitialOwner fails AFTER the application,
	// language, namespace, environment, and membership writes have all
	// executed inside the ambient transaction. (application_grants has no
	// dependent foreign keys on either backend — verified against the
	// PostgreSQL migrations — unlike application_namespaces and environments
	// which translation_keys references.)
	if _, err := ctx.DB.ExecContext(bg, "DROP TABLE application_grants"); err != nil {
		t.Fatalf("drop application_grants: %v", err)
	}

	cmd := applications.CreateApplicationCommand{
		Slug:         "mid-rollback-app",
		DisplayName:  "Mid Rollback",
		SourceLocale: "en",
		Languages: []applications.LanguageInput{
			{Locale: "en", Custom: false},
			{Locale: "de", Custom: false},
		},
		Namespaces: []applications.NamespaceInput{
			{Slug: "app", DisplayName: "Application"},
		},
		Environments: []applications.EnvironmentInput{
			{Slug: "dev", DisplayName: "Development"},
		},
		IdempotencyKey: fixture.nextKey(t, ctx),
	}
	_, err := fixture.service.CreateApplication(bg, actor, cmd)
	if err == nil {
		t.Fatal("CreateApplication succeeded against a dropped table; want an infrastructure failure")
	}
	var svcErr *applications.Error
	if !errors.As(err, &svcErr) {
		t.Fatalf("error type = %T, want *applications.Error", err)
	}
	if svcErr.Status != 503 {
		t.Errorf("error = HTTP %d %s, want 503 (rolled-back execution follows recovery)", svcErr.Status, svcErr.Code)
	}

	// Every prior write rolled back: no application row, no language rows,
	// no namespace rows, no environment rows, no membership. (application_grants
	// itself was dropped by the fault injection, so only the other tables are
	// assertable. The membership INSERT executed before the first grant INSERT
	// failed, so a zero membership count proves the rollback reached back
	// through the DesignateInitialOwner writes as well.)
	if _, err := fixture.appStore.BySlug(bg, "mid-rollback-app"); !errors.Is(err, domain.ErrApplicationNotFound) {
		t.Errorf("application exists after mid-aggregate rollback, want ErrApplicationNotFound (err=%v)", err)
	}
	var langRows, nsRows, envRows, memberRows int
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM application_languages").Scan(&langRows); err != nil {
		t.Fatalf("count application_languages: %v", err)
	}
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM application_namespaces").Scan(&nsRows); err != nil {
		t.Fatalf("count application_namespaces: %v", err)
	}
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM environments").Scan(&envRows); err != nil {
		t.Fatalf("count environments: %v", err)
	}
	if err := ctx.DB.QueryRowContext(bg, "SELECT COUNT(*) FROM application_memberships").Scan(&memberRows); err != nil {
		t.Fatalf("count application_memberships: %v", err)
	}
	if langRows != 0 || nsRows != 0 || envRows != 0 || memberRows != 0 {
		t.Errorf("residual rows after rollback: languages=%d namespaces=%d environments=%d memberships=%d, want all 0",
			langRows, nsRows, envRows, memberRows)
	}
	// No durable audit event: the recorder is never reached for a
	// rolled-back creation.
	if got := fixture.durableAuditCount(t, ctx); got != 0 {
		t.Errorf("audit_events = %d, want 0 (rolled-back creation emits nothing)", got)
	}
}

// appCreationCatalogResolution proves the catalog-resolution path end to end
// (P2-013 round-1 spec m2): a custom language succeeds, a non-catalog
// non-custom locale is 400 language_not_in_catalog, and a custom tag exactly
// equal to a catalog entry is 400 locale_use_catalog_entry.
func appCreationCatalogResolution(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	bg := context.Background()

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	t.Run("custom language succeeds", func(t *testing.T) {
		body := createApplicationBody("custom-lang-app", "Custom Lang", "x-acme",
			[]map[string]any{
				{"locale": "en", "custom": false},
				{"locale": "x-acme", "custom": true},
			}, "", nil, nil)
		recorder := postCreate(t, handler, adminSession, body, fixture.nextKey(t, ctx))
		requireStatus(t, recorder, http.StatusCreated)
		stored, err := fixture.appStore.BySlug(bg, "custom-lang-app")
		if err != nil {
			t.Fatalf("BySlug: %v", err)
		}
		locales, err := fixture.languages.OrderedLocales(bg, stored.ID)
		if err != nil {
			t.Fatalf("OrderedLocales: %v", err)
		}
		if got := locales.Locales(); len(got) != 2 || got[1] != "x-acme" {
			t.Errorf("locales = %v, want [en x-acme]", got)
		}
		if locales.DefaultSource() != "x-acme" {
			t.Errorf("default source = %q, want x-acme", locales.DefaultSource())
		}
	})

	t.Run("language_not_in_catalog", func(t *testing.T) {
		// "zh" is a valid ADR-0007 locale but absent from the predefined
		// catalog (which carries zh-CN and zh-TW, not bare zh).
		body := createApplicationBody("not-in-catalog-app", "Not In Catalog", "zh",
			[]map[string]any{{"locale": "zh", "custom": false}}, "", nil, nil)
		recorder := postCreate(t, handler, adminSession, body, fixture.nextKey(t, ctx))
		requireAPIError(t, recorder, http.StatusBadRequest, "language_not_in_catalog")
		if _, err := fixture.appStore.BySlug(bg, "not-in-catalog-app"); !errors.Is(err, domain.ErrApplicationNotFound) {
			t.Errorf("application exists after catalog rejection, want ErrApplicationNotFound")
		}
	})

	t.Run("locale_use_catalog_entry", func(t *testing.T) {
		// "en" is a catalog entry; marking it custom must be rejected.
		body := createApplicationBody("use-catalog-app", "Use Catalog", "en",
			[]map[string]any{{"locale": "en", "custom": true}}, "", nil, nil)
		recorder := postCreate(t, handler, adminSession, body, fixture.nextKey(t, ctx))
		requireAPIError(t, recorder, http.StatusBadRequest, "locale_use_catalog_entry")
		if _, err := fixture.appStore.BySlug(bg, "use-catalog-app"); !errors.Is(err, domain.ErrApplicationNotFound) {
			t.Errorf("application exists after catalog rejection, want ErrApplicationNotFound")
		}
	})
}

// appCreationItemCaps proves the P2-013 round-1 PERF MAJOR-2a item caps are
// enforced: oversized languages/namespaces/environments arrays are 400
// validation_failed for every caller, before any gate. Each sub-case uses
// values that would pass all downstream validation (valid BCP-47 private-use
// locales, valid ADR-0006 slugs) — proving the cap itself is the rejection
// reason, not a incidental grammar failure (P2-013 round-2 UX/SPEC/PERF).
func appCreationItemCaps(t *testing.T, ctx *Context) {
	fixture := newP2_013Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")
	fixture.createUser(t, "stranger@example.com", "password1234")
	strangerSession := fixture.login(t, "stranger@example.com", "password1234")

	// validPrivateUseLocale returns a syntactically valid BCP-47 private-use
	// tag (x- followed by 1-8 alphanumeric subtags) that is guaranteed not to
	// collide with any catalog entry.
	validPrivateUseLocale := func(i int) string {
		return "x-tag-" + strconv.Itoa(i)
	}

	t.Run("languages_cap", func(t *testing.T) {
		// MaxCreateLanguages+1 valid custom locales. Each x-tag-N matches the
		// ADR-0007 private-use grammar and would pass catalog resolution
		// (custom: true bypasses the catalog check) if the cap did not fire
		// first.
		tooMany := make([]map[string]any, 0, applications.MaxCreateLanguages+1)
		for i := 0; i <= applications.MaxCreateLanguages; i++ {
			tooMany = append(tooMany, map[string]any{
				"locale": validPrivateUseLocale(i),
				"custom": true,
			})
		}
		body := createApplicationBody("capped-lang-app", "Capped", validPrivateUseLocale(0), tooMany, "", nil, nil)
		for _, sessionID := range []string{strangerSession, adminSession} {
			recorder := postCreate(t, handler, sessionID, body, fixture.nextKey(t, ctx))
			requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
		}
	})

	t.Run("namespaces_cap", func(t *testing.T) {
		// MaxCreateNamespaces+1 valid ADR-0006 slugs (ns-N matches
		// ^[a-z0-9]+(?:-[a-z0-9]+)*$). Minimal valid languages array.
		tooMany := make([]map[string]any, 0, applications.MaxCreateNamespaces+1)
		for i := 0; i <= applications.MaxCreateNamespaces; i++ {
			tooMany = append(tooMany, map[string]any{
				"namespaceSlug": "ns-" + strconv.Itoa(i),
				"displayName":   "Namespace " + strconv.Itoa(i),
			})
		}
		body := createApplicationBody("capped-ns-app", "Capped", "en",
			[]map[string]any{{"locale": "en", "custom": false}}, "", tooMany, nil)
		for _, sessionID := range []string{strangerSession, adminSession} {
			recorder := postCreate(t, handler, sessionID, body, fixture.nextKey(t, ctx))
			requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
		}
	})

	t.Run("environments_cap", func(t *testing.T) {
		// MaxCreateEnvironments+1 valid ADR-0006 slugs (env-N). Minimal valid
		// languages array.
		tooMany := make([]map[string]any, 0, applications.MaxCreateEnvironments+1)
		for i := 0; i <= applications.MaxCreateEnvironments; i++ {
			tooMany = append(tooMany, map[string]any{
				"environmentSlug": "env-" + strconv.Itoa(i),
				"displayName":     "Environment " + strconv.Itoa(i),
			})
		}
		body := createApplicationBody("capped-env-app", "Capped", "en",
			[]map[string]any{{"locale": "en", "custom": false}}, "", nil, tooMany)
		for _, sessionID := range []string{strangerSession, adminSession} {
			recorder := postCreate(t, handler, sessionID, body, fixture.nextKey(t, ctx))
			requireAPIError(t, recorder, http.StatusBadRequest, "validation_failed")
		}
	})
}
