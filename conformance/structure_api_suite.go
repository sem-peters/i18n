package conformance

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/structure"
)

// StructureAPISuite is the executable mapping for
// `make conformance SUITE=structure_api` (implementation plan P2-014, REQ
// API-001, API-008, AUTH-003, DOM-001, DOM-004, DOM-005, DOM-006). It runs the
// canonical REST application-structure endpoints — the internal/api/structureapi
// Handler mounting the internal/structure service behind the P2-005 reqscope
// fail-closed middleware — over real HTTP requests against the real production
// migrations, real credentials (session cookies), real grants, and the real
// P2-001 engine and API-008 idempotency primitive on every selected backend
// leg. The fixture mounts the application, structure, and translation packages
// on ONE shared /v1 mux, exactly the production composition-root mounting.
//
// Per the P2-014 plan text the suite claims: the public non-DELETE application,
// language, namespace, and environment endpoints enforce the scope matrix with
// canonical errors and revision metadata; every structure mutation uses shared
// ULID single-flight idempotency with non-secret replay, payload-mismatch 409,
// and expiry 410; and NO structure DELETE or cascade route is activated.
//
// It claims NO CSRF enforcement (the production composition root wraps
// cookie-authenticated mutations with identity.Handler.RequireCSRF per
// ADR-0035 section 7; the suite exercises the surface through session cookies
// without the browser CSRF flow, the same posture the P2-013 suite documents).
func StructureAPISuite() Suite {
	return Suite{
		Name: "structure_api",
		Cases: []Case{
			{Name: "create_and_list_environments", Requirements: []string{"DOM-006", "API-001"}, Run: structureCreateListEnvironments},
			{Name: "create_and_list_namespaces", Requirements: []string{"DOM-005", "API-001"}, Run: structureCreateListNamespaces},
			{Name: "add_and_list_languages", Requirements: []string{"DOM-004", "API-001"}, Run: structureAddListLanguages},
			{Name: "get_single_resources", Requirements: []string{"API-001", "DOM-011"}, Run: structureGetSingleResources},
			{Name: "update_display_names", Requirements: []string{"DOM-002", "API-008"}, Run: structureUpdateDisplayNames},
			{Name: "reorder_environments", Requirements: []string{"DOM-006", "DOM-011", "API-008"}, Run: structureReorderEnvironments},
			{Name: "reorder_languages", Requirements: []string{"DOM-004", "DOM-011", "API-008"}, Run: structureReorderLanguages},
			{Name: "set_source_locale", Requirements: []string{"DOM-004", "API-008"}, Run: structureSetSourceLocale},
			{Name: "revision_metadata_present", Requirements: []string{"DOM-011", "API-001"}, Run: structureRevisionMetadata},
			{Name: "concurrent_same_key_single_flight", Requirements: []string{"API-008"}, Run: structureConcurrentReplay},
			{Name: "replay_returns_original", Requirements: []string{"API-008"}, Run: structureReplayReturnsOriginal},
			{Name: "payload_mismatch_409", Requirements: []string{"API-008"}, Run: structurePayloadMismatch},
			{Name: "expiry_410", Requirements: []string{"API-008"}, Run: structureExpiry},
			{Name: "duplicate_slug_409_recorded_and_replay", Requirements: []string{"API-008", "DOM-002"}, Run: structureDuplicateSlug},
			{Name: "delete_routes_absent", Requirements: []string{"API-001"}, Run: structureDeleteRoutesAbsent},
			{Name: "unauthenticated_401", Requirements: []string{"API-001", "AUTH-003"}, Run: structureUnauthenticated},
			{Name: "grant_independent_validation", Requirements: []string{"API-001", "API-006"}, Run: structureGrantIndependentValidation},
			{Name: "unknown_application_404", Requirements: []string{"API-001", "AUTH-009"}, Run: structureUnknownApplication},
			{Name: "audit_evidence", Requirements: []string{"OPS-004"}, Run: structureAuditEvidence},
			{Name: "combined_mount_routes_coexist", Requirements: []string{"API-001"}, Run: structureCombinedMountCoexist},
			{Name: "list_applications_multiple", Requirements: []string{"API-001", "DOM-011"}, Run: structureListApplicationsMultiple},
			{Name: "list_applications_structure_reads_bounded", Requirements: []string{"API-001", "DOM-011"}, Run: structureListApplicationsStructureReadsBounded},
		},
	}
}

// ---- helpers ----

// structureRequest executes one structure-endpoint request with an optional
// idempotency key and session cookie and returns the recorder.
func structureRequest(t *testing.T, handler http.Handler, method, path, body, idemKey, sessionID string) *httptest.ResponseRecorder {
	t.Helper()
	headers := map[string]string{}
	if idemKey != "" {
		headers["Idempotency-Key"] = idemKey
	}
	var cookies []*http.Cookie
	if sessionID != "" {
		cookies = append(cookies, sessionCookieP2014(sessionID))
	}
	return doRequest(t, handler, method, path, body, headers, cookies...)
}

// newStructureOwnerFixture builds a fixture with one application owned by one
// user holding the full application grant set, and returns the fixture, the
// mounted handler, the application, the owner's session, and the owner user.
func newStructureOwnerFixture(t *testing.T, ctx *Context, slug string) (*p2_014Fixture, http.Handler, domain.Application, string, identity.User) {
	t.Helper()
	fixture := newP2_014Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	owner := fixture.createUser(t, "owner@example.com", "password1234")
	application := fixture.createApplication(t, ctx, slug, owner.ID)
	ownerSession := fixture.login(t, "owner@example.com", "password1234")
	return fixture, handler, application, ownerSession, owner
}

// ---- cases ----

// structureCreateListEnvironments proves environment creation appends to the
// linear order with zero keys/values and that the list reflects the order with
// revision metadata (DOM-006, DOM-011).
func structureCreateListEnvironments(t *testing.T, ctx *Context) {
	fixture, handler, application, ownerSession, _ := newStructureOwnerFixture(t, ctx, "env-app")
	bg := context.Background()

	for _, slug := range []string{"dev", "staging", "prod"} {
		recorder := structureRequest(t, handler, http.MethodPost,
			"/v1/applications/env-app/environments",
			fmt.Sprintf(`{"environmentSlug":%q,"displayName":%q}`, slug, "Env "+slug),
			fixture.nextKey(t, ctx), ownerSession)
		requireStatus(t, recorder, http.StatusCreated)
		if got := recorder.Header().Get("Idempotency-Replayed"); got != "false" {
			t.Errorf("Idempotency-Replayed = %q, want false", got)
		}
	}

	// The list reflects the linear order with revision metadata.
	list := structureRequest(t, handler, http.MethodGet, "/v1/applications/env-app/environments", "", "", ownerSession)
	requireStatus(t, list, http.StatusOK)
	document := decodeCanonical(t, list)
	items, ok := document["items"].([]any)
	if !ok || len(items) != 3 {
		t.Fatalf("environment items = %v, want 3", document["items"])
	}
	for index, want := range []string{"dev", "staging", "prod"} {
		item := items[index].(map[string]any)
		if item["environmentSlug"] != want {
			t.Errorf("items[%d].environmentSlug = %v, want %q", index, item["environmentSlug"], want)
		}
		if item["position"] != float64(index) {
			t.Errorf("items[%d].position = %v, want %d", index, item["position"], index)
		}
		if _, present := item["structureRevision"]; !present {
			t.Errorf("items[%d] lacks structureRevision", index)
		}
		if _, present := item["contentRevision"]; !present {
			t.Errorf("items[%d] lacks contentRevision", index)
		}
	}
	if _, present := document["structureRevision"]; !present {
		t.Error("list response lacks top-level structureRevision")
	}

	// The domain state matches: three environments in order.
	order, err := fixture.environments.EnvironmentOrder(bg, application.ID)
	if err != nil {
		t.Fatalf("EnvironmentOrder: %v", err)
	}
	if got := order.Environments(); len(got) != 3 {
		t.Errorf("stored environments = %d, want 3", len(got))
	}
}

// structureCreateListNamespaces proves namespace creation and listing
// (DOM-005).
func structureCreateListNamespaces(t *testing.T, ctx *Context) {
	fixture, handler, _, ownerSession, _ := newStructureOwnerFixture(t, ctx, "ns-app")

	for _, slug := range []string{"backend", "frontend"} {
		recorder := structureRequest(t, handler, http.MethodPost,
			"/v1/applications/ns-app/namespaces",
			fmt.Sprintf(`{"namespaceSlug":%q,"displayName":%q}`, slug, "NS "+slug),
			fixture.nextKey(t, ctx), ownerSession)
		requireStatus(t, recorder, http.StatusCreated)
	}

	list := structureRequest(t, handler, http.MethodGet, "/v1/applications/ns-app/namespaces", "", "", ownerSession)
	requireStatus(t, list, http.StatusOK)
	document := decodeCanonical(t, list)
	items, ok := document["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("namespace items = %v, want 2", document["items"])
	}
}

// structureAddListLanguages proves language add and ordered listing with the
// default source (DOM-004).
func structureAddListLanguages(t *testing.T, ctx *Context) {
	fixture, handler, application, ownerSession, _ := newStructureOwnerFixture(t, ctx, "lang-app")
	bg := context.Background()

	// The application already has "en" (the setup default source). Add "de".
	recorder := structureRequest(t, handler, http.MethodPost,
		"/v1/applications/lang-app/languages",
		`{"locale":"de","custom":false}`,
		fixture.nextKey(t, ctx), ownerSession)
	requireStatus(t, recorder, http.StatusCreated)

	list := structureRequest(t, handler, http.MethodGet, "/v1/applications/lang-app/languages", "", "", ownerSession)
	requireStatus(t, list, http.StatusOK)
	document := decodeCanonical(t, list)
	items, ok := document["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("language items = %v, want 2", document["items"])
	}
	first := items[0].(map[string]any)
	if first["locale"] != "en" || first["position"] != float64(0) {
		t.Errorf("items[0] = %v, want locale en position 0", first)
	}
	if first["autoTranslationSupported"] != true {
		t.Errorf("items[0].autoTranslationSupported = %v, want true (catalog language)", first["autoTranslationSupported"])
	}
	// Round-1 MAJOR-3: a predefined catalog language resolves its displayName
	// from the injected ADR-0008 catalog (not a hardcoded null).
	second := items[1].(map[string]any)
	if first["displayName"] != "English" {
		t.Errorf("items[0].displayName = %v, want %q (catalog-resolved)", first["displayName"], "English")
	}
	if second["locale"] != "de" || second["displayName"] != "German" {
		t.Errorf("items[1] = %v, want locale de with catalog-resolved displayName %q", second, "German")
	}

	// The domain ordered locales reflect the add.
	locales, err := fixture.languages.OrderedLocales(bg, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}
	if got := locales.Locales(); len(got) != 2 || got[0] != "en" || got[1] != "de" {
		t.Errorf("locales = %v, want [en de]", got)
	}

	// Round-2 UX minor: a CUSTOM (non-catalog) language renders displayName as
	// null — there is no catalog entry to resolve a display name from, and the
	// production schema persists no per-application display-name column
	// (ADR-0008). This pins the null half of the MAJOR-3 displayName contract
	// (catalog languages resolve a name; custom/unmapped languages render null).
	customRecorder := structureRequest(t, handler, http.MethodPost,
		"/v1/applications/lang-app/languages",
		`{"locale":"x-acme","custom":true}`,
		fixture.nextKey(t, ctx), ownerSession)
	requireStatus(t, customRecorder, http.StatusCreated)

	listCustom := structureRequest(t, handler, http.MethodGet, "/v1/applications/lang-app/languages", "", "", ownerSession)
	requireStatus(t, listCustom, http.StatusOK)
	customDoc := decodeCanonical(t, listCustom)
	customItems, ok := customDoc["items"].([]any)
	if !ok || len(customItems) != 3 {
		t.Fatalf("language items after custom add = %v, want 3", customDoc["items"])
	}
	customEntry := customItems[2].(map[string]any)
	if customEntry["locale"] != "x-acme" || customEntry["custom"] != true {
		t.Errorf("items[2] = %v, want locale x-acme with custom=true", customEntry)
	}
	// The wire emits an explicit "displayName":null (canonical.Marshal renders a
	// nil value as null), so assert the key is PRESENT and null — not merely
	// absent — guarding against the field being dropped entirely.
	if displayName, present := customEntry["displayName"]; !present {
		t.Errorf("items[2] lacks the displayName key, want an explicit null (body %s)", listCustom.Body.String())
	} else if displayName != nil {
		t.Errorf("items[2].displayName = %v, want null (a custom language has no catalog display name)", displayName)
	}
}

// structureGetSingleResources proves the single-resource reads return the
// canonical resource objects with revision metadata (DOM-011).
func structureGetSingleResources(t *testing.T, ctx *Context) {
	fixture, handler, application, ownerSession, _ := newStructureOwnerFixture(t, ctx, "get-app")
	bg := context.Background()
	_ = bg

	// Seed one environment and one namespace through the domain stores.
	if _, err := fixture.environments.Create(bg, application.ID, "prod", "Production"); err != nil {
		t.Fatalf("create environment: %v", err)
	}
	if _, err := fixture.namespaces.Add(bg, application.ID, "backend", "Backend"); err != nil {
		t.Fatalf("add namespace: %v", err)
	}

	app := structureRequest(t, handler, http.MethodGet, "/v1/applications/get-app", "", "", ownerSession)
	requireStatus(t, app, http.StatusOK)
	appDoc := decodeCanonical(t, app)
	if appDoc["applicationSlug"] != "get-app" {
		t.Errorf("applicationSlug = %v, want get-app", appDoc["applicationSlug"])
	}
	if appDoc["sourceLocale"] != "en" {
		t.Errorf("sourceLocale = %v, want en", appDoc["sourceLocale"])
	}
	if _, present := appDoc["structureRevision"]; !present {
		t.Error("application lacks structureRevision")
	}

	env := structureRequest(t, handler, http.MethodGet, "/v1/applications/get-app/environments/prod", "", "", ownerSession)
	requireStatus(t, env, http.StatusOK)
	envDoc := decodeCanonical(t, env)
	if envDoc["environmentSlug"] != "prod" {
		t.Errorf("environmentSlug = %v, want prod", envDoc["environmentSlug"])
	}

	ns := structureRequest(t, handler, http.MethodGet, "/v1/applications/get-app/namespaces/backend", "", "", ownerSession)
	requireStatus(t, ns, http.StatusOK)
	nsDoc := decodeCanonical(t, ns)
	if nsDoc["namespaceSlug"] != "backend" {
		t.Errorf("namespaceSlug = %v, want backend", nsDoc["namespaceSlug"])
	}
}

// structureUpdateDisplayNames proves display-name updates succeed and never
// advance the structure revision (DOM-002, DOM-011, ADR-0017).
func structureUpdateDisplayNames(t *testing.T, ctx *Context) {
	fixture, handler, application, ownerSession, _ := newStructureOwnerFixture(t, ctx, "update-app")
	bg := context.Background()
	if _, err := fixture.environments.Create(bg, application.ID, "prod", "Production"); err != nil {
		t.Fatalf("create environment: %v", err)
	}
	before, err := fixture.appStore.Revisions(bg, application.ID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}

	recorder := structureRequest(t, handler, http.MethodPatch,
		"/v1/applications/update-app/environments/prod",
		`{"displayName":"Production EU"}`,
		fixture.nextKey(t, ctx), ownerSession)
	requireStatus(t, recorder, http.StatusOK)

	after, err := fixture.appStore.Revisions(bg, application.ID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	if after.StructureRevision != before.StructureRevision {
		t.Errorf("structure revision advanced on a display-name update: before=%d after=%d",
			before.StructureRevision, after.StructureRevision)
	}
	updated, err := fixture.environments.Get(bg, application.ID, "prod")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if updated.DisplayName != "Production EU" {
		t.Errorf("display name = %q, want Production EU", updated.DisplayName)
	}
}

// structureReorderEnvironments proves the linear reorder changes the order and
// increments the structure revision (DOM-006, DOM-011).
func structureReorderEnvironments(t *testing.T, ctx *Context) {
	fixture, handler, application, ownerSession, _ := newStructureOwnerFixture(t, ctx, "reorder-app")
	bg := context.Background()
	for _, slug := range []string{"dev", "staging", "prod"} {
		if _, err := fixture.environments.Create(bg, application.ID, slug, slug); err != nil {
			t.Fatalf("create environment %s: %v", slug, err)
		}
	}
	before, err := fixture.appStore.Revisions(bg, application.ID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}

	recorder := structureRequest(t, handler, http.MethodPut,
		"/v1/applications/reorder-app/environment-order",
		`{"environmentSlugs":["prod","dev","staging"]}`,
		fixture.nextKey(t, ctx), ownerSession)
	requireStatus(t, recorder, http.StatusOK)

	after, err := fixture.appStore.Revisions(bg, application.ID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	if after.StructureRevision <= before.StructureRevision {
		t.Errorf("structure revision did not advance on reorder: before=%d after=%d",
			before.StructureRevision, after.StructureRevision)
	}
	order, err := fixture.environments.EnvironmentOrder(bg, application.ID)
	if err != nil {
		t.Fatalf("EnvironmentOrder: %v", err)
	}
	identities := order.Environments()
	if identities[0].Slug != "prod" || identities[1].Slug != "dev" || identities[2].Slug != "staging" {
		t.Errorf("order = %v, want [prod dev staging]", identities)
	}
}

// structureReorderLanguages proves the ordered locale-list reorder (DOM-004).
func structureReorderLanguages(t *testing.T, ctx *Context) {
	fixture, handler, application, ownerSession, _ := newStructureOwnerFixture(t, ctx, "lang-reorder-app")
	bg := context.Background()
	if _, err := fixture.languages.Add(bg, application.ID, "de", false); err != nil {
		t.Fatalf("add de: %v", err)
	}

	recorder := structureRequest(t, handler, http.MethodPut,
		"/v1/applications/lang-reorder-app/language-order",
		`{"locales":["de","en"]}`,
		fixture.nextKey(t, ctx), ownerSession)
	requireStatus(t, recorder, http.StatusOK)

	locales, err := fixture.languages.OrderedLocales(bg, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}
	if got := locales.Locales(); got[0] != "de" || got[1] != "en" {
		t.Errorf("locales = %v, want [de en]", got)
	}
}

// structureSetSourceLocale proves default-source reassignment (DOM-004).
func structureSetSourceLocale(t *testing.T, ctx *Context) {
	fixture, handler, application, ownerSession, _ := newStructureOwnerFixture(t, ctx, "source-app")
	bg := context.Background()
	if _, err := fixture.languages.Add(bg, application.ID, "de", false); err != nil {
		t.Fatalf("add de: %v", err)
	}

	recorder := structureRequest(t, handler, http.MethodPut,
		"/v1/applications/source-app/source-locale",
		`{"locale":"de"}`,
		fixture.nextKey(t, ctx), ownerSession)
	requireStatus(t, recorder, http.StatusOK)

	locales, err := fixture.languages.OrderedLocales(bg, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}
	if locales.DefaultSource() != "de" {
		t.Errorf("default source = %q, want de", locales.DefaultSource())
	}
}

// structureRevisionMetadata proves every structure read carries the
// application structure revision (DOM-011), and that the revision is the
// application's REAL current value — including on EMPTY collections, where the
// top-level structureRevision must not collapse to an empty string (round-1
// MAJOR-1: the revision exists independently of item count). The
// single-application read is the reference: every list's top-level
// structureRevision must equal it.
func structureRevisionMetadata(t *testing.T, ctx *Context) {
	_, handler, _, ownerSession, _ := newStructureOwnerFixture(t, ctx, "revision-app")

	// Reference: the single-application read model carries the real revision.
	appRecorder := structureRequest(t, handler, http.MethodGet, "/v1/applications/revision-app", "", "", ownerSession)
	requireStatus(t, appRecorder, http.StatusOK)
	appDocument := decodeCanonical(t, appRecorder)
	referenceRevision, ok := appDocument["structureRevision"].(string)
	if !ok || referenceRevision == "" {
		t.Fatalf("GET application structureRevision = %v, want a non-empty string", appDocument["structureRevision"])
	}

	// Every list carries the SAME real revision at the top level. The fixture
	// application has one language but ZERO environments and ZERO namespaces,
	// so the environment and namespace lists exercise the empty-collection path
	// that previously emitted "structureRevision":"".
	for _, path := range []string{
		"/v1/applications/revision-app/environments",
		"/v1/applications/revision-app/namespaces",
		"/v1/applications/revision-app/languages",
	} {
		recorder := structureRequest(t, handler, http.MethodGet, path, "", "", ownerSession)
		requireStatus(t, recorder, http.StatusOK)
		document := decodeCanonical(t, recorder)
		got, ok := document["structureRevision"].(string)
		if !ok || got == "" {
			t.Errorf("GET %s structureRevision = %v, want the non-empty application revision %q (body %s)", path, document["structureRevision"], referenceRevision, recorder.Body.String())
			continue
		}
		if got != referenceRevision {
			t.Errorf("GET %s structureRevision = %q, want the application's actual revision %q", path, got, referenceRevision)
		}
	}

	// Explicitly pin the empty-collection case: zero environments and zero
	// namespaces yield empty items but a truthful, non-empty revision equal to
	// the application's actual revision.
	for _, path := range []string{
		"/v1/applications/revision-app/environments",
		"/v1/applications/revision-app/namespaces",
	} {
		recorder := structureRequest(t, handler, http.MethodGet, path, "", "", ownerSession)
		requireStatus(t, recorder, http.StatusOK)
		document := decodeCanonical(t, recorder)
		items, ok := document["items"].([]any)
		if !ok || len(items) != 0 {
			t.Fatalf("GET %s items = %v, want an empty collection for the fresh fixture application", path, document["items"])
		}
		got, _ := document["structureRevision"].(string)
		if got != referenceRevision {
			t.Errorf("GET %s (empty) structureRevision = %q, want the real revision %q — an empty collection must not emit an empty revision", path, got, referenceRevision)
		}
	}
}

// structureConcurrentReplay proves concurrent same-key callers single-flight
// to exactly one first execution (API-008).
func structureConcurrentReplay(t *testing.T, ctx *Context) {
	fixture, handler, _, ownerSession, _ := newStructureOwnerFixture(t, ctx, "concurrent-app")

	key := fixture.nextKey(t, ctx)
	body := `{"environmentSlug":"prod","displayName":"Production"}`

	const callers = 8
	var wg sync.WaitGroup
	statuses := make([]int, callers)
	replayed := make([]string, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			recorder := structureRequest(t, handler, http.MethodPost,
				"/v1/applications/concurrent-app/environments", body, key, ownerSession)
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
}

// structureReplayReturnsOriginal proves a same-key same-payload retry replays
// the original status and summary with Idempotency-Replayed: true (API-008).
func structureReplayReturnsOriginal(t *testing.T, ctx *Context) {
	fixture, handler, _, ownerSession, _ := newStructureOwnerFixture(t, ctx, "replay-app")

	key := fixture.nextKey(t, ctx)
	body := `{"namespaceSlug":"backend","displayName":"Backend"}`
	first := structureRequest(t, handler, http.MethodPost, "/v1/applications/replay-app/namespaces", body, key, ownerSession)
	requireStatus(t, first, http.StatusCreated)

	replay := structureRequest(t, handler, http.MethodPost, "/v1/applications/replay-app/namespaces", body, key, ownerSession)
	requireStatus(t, replay, http.StatusCreated)
	if got := replay.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("Idempotency-Replayed = %q, want true", got)
	}
	document := decodeCanonical(t, replay)
	if document["kind"] != "idempotent-replay" {
		t.Errorf("replay kind = %v, want idempotent-replay", document["kind"])
	}
}

// structurePayloadMismatch proves the same key with a different payload
// returns 409 idempotency_payload_mismatch (API-008).
func structurePayloadMismatch(t *testing.T, ctx *Context) {
	fixture, handler, _, ownerSession, _ := newStructureOwnerFixture(t, ctx, "mismatch-app")

	key := fixture.nextKey(t, ctx)
	first := structureRequest(t, handler, http.MethodPost, "/v1/applications/mismatch-app/namespaces",
		`{"namespaceSlug":"backend","displayName":"Backend"}`, key, ownerSession)
	requireStatus(t, first, http.StatusCreated)

	// Same key, different display name → different payload hash → 409.
	mismatch := structureRequest(t, handler, http.MethodPost, "/v1/applications/mismatch-app/namespaces",
		`{"namespaceSlug":"backend","displayName":"Different"}`, key, ownerSession)
	requireAPIError(t, mismatch, http.StatusConflict, "idempotency_payload_mismatch")
	// Pre-record rejections carry NO Idempotency-* replay headers.
	if got := mismatch.Header().Get("Idempotency-Replayed"); got != "" {
		t.Errorf("Idempotency-Replayed = %q, want absent (pre-record rejection)", got)
	}
}

// structureExpiry proves an expired ULID returns 410 without re-execution
// (API-008).
func structureExpiry(t *testing.T, ctx *Context) {
	fixture, handler, _, ownerSession, _ := newStructureOwnerFixture(t, ctx, "expiry-app")

	key := fixture.nextKey(t, ctx)
	body := `{"namespaceSlug":"backend","displayName":"Backend"}`
	first := structureRequest(t, handler, http.MethodPost, "/v1/applications/expiry-app/namespaces", body, key, ownerSession)
	requireStatus(t, first, http.StatusCreated)

	// Advance the clock past the default 400-day idempotency retention, then
	// re-login (the session absolute timeout is long past).
	ctx.Clock.Advance(401 * 24 * time.Hour)
	ownerSession = fixture.login(t, "owner@example.com", "password1234")

	expired := structureRequest(t, handler, http.MethodPost, "/v1/applications/expiry-app/namespaces", body, key, ownerSession)
	requireAPIError(t, expired, http.StatusGone, "idempotency_key_expired")
}

// structureDuplicateSlug proves a duplicate create records a 409
// known-failure that replays on retry (API-008, DOM-002).
func structureDuplicateSlug(t *testing.T, ctx *Context) {
	fixture, handler, _, ownerSession, _ := newStructureOwnerFixture(t, ctx, "dupe-app")

	body := `{"namespaceSlug":"backend","displayName":"Backend"}`
	first := structureRequest(t, handler, http.MethodPost, "/v1/applications/dupe-app/namespaces", body, fixture.nextKey(t, ctx), ownerSession)
	requireStatus(t, first, http.StatusCreated)

	// A different key with the same slug records a 409 known-failure.
	dupeKey := fixture.nextKey(t, ctx)
	dupe := structureRequest(t, handler, http.MethodPost, "/v1/applications/dupe-app/namespaces", body, dupeKey, ownerSession)
	requireAPIError(t, dupe, http.StatusConflict, "resource_conflict")

	// The recorded 409 replays on retry with the same key.
	replay := structureRequest(t, handler, http.MethodPost, "/v1/applications/dupe-app/namespaces", body, dupeKey, ownerSession)
	requireStatus(t, replay, http.StatusConflict)
	if got := replay.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("Idempotency-Replayed = %q, want true", got)
	}
}

// structureDeleteRoutesAbsent proves NO structure DELETE or cascade route is
// activated (P2-014 activates non-DELETE endpoints only; P7-006 owns approved
// resource DELETE activation). Every structure DELETE must be absent — the
// combined mux answers 404 or 405, never a deletion.
func structureDeleteRoutesAbsent(t *testing.T, ctx *Context) {
	fixture, handler, application, ownerSession, _ := newStructureOwnerFixture(t, ctx, "delete-app")
	bg := context.Background()
	if _, err := fixture.environments.Create(bg, application.ID, "prod", "Production"); err != nil {
		t.Fatalf("create environment: %v", err)
	}
	if _, err := fixture.namespaces.Add(bg, application.ID, "backend", "Backend"); err != nil {
		t.Fatalf("add namespace: %v", err)
	}

	for _, path := range []string{
		"/v1/applications/delete-app",
		"/v1/applications/delete-app/environments/prod",
		"/v1/applications/delete-app/namespaces/backend",
		"/v1/applications/delete-app/languages/en",
	} {
		recorder := structureRequest(t, handler, http.MethodDelete, path, "", fixture.nextKey(t, ctx), ownerSession)
		if recorder.Code != http.StatusNotFound && recorder.Code != http.StatusMethodNotAllowed {
			t.Errorf("DELETE %s status = %d, want 404 or 405 (route absent); body %s",
				path, recorder.Code, recorder.Body.String())
		}
	}

	// Nothing was deleted: the environment and namespace still exist.
	if _, err := fixture.environments.Get(bg, application.ID, "prod"); err != nil {
		t.Errorf("environment deleted via an absent route: %v", err)
	}
	if _, err := fixture.namespaces.Get(bg, application.ID, "backend"); err != nil {
		t.Errorf("namespace deleted via an absent route: %v", err)
	}
}

// structureUnauthenticated proves every structure route fails closed with 401
// when no credential is presented (route-authentication).
func structureUnauthenticated(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	owner := fixture.createUser(t, "owner@example.com", "password1234")
	fixture.createApplication(t, ctx, "auth-app", owner.ID)

	for _, request := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/applications", ""},
		{http.MethodGet, "/v1/applications/auth-app", ""},
		{http.MethodGet, "/v1/applications/auth-app/environments", ""},
		{http.MethodGet, "/v1/applications/auth-app/namespaces", ""},
		{http.MethodGet, "/v1/applications/auth-app/languages", ""},
		{http.MethodPost, "/v1/applications/auth-app/environments", `{"environmentSlug":"prod","displayName":"Production"}`},
		{http.MethodPost, "/v1/applications/auth-app/namespaces", `{"namespaceSlug":"backend","displayName":"Backend"}`},
		{http.MethodPost, "/v1/applications/auth-app/languages", `{"locale":"de","custom":false}`},
		{http.MethodPatch, "/v1/applications/auth-app", `{"displayName":"X"}`},
		{http.MethodPut, "/v1/applications/auth-app/environment-order", `{"environmentSlugs":["prod"]}`},
		{http.MethodPut, "/v1/applications/auth-app/source-locale", `{"locale":"en"}`},
	} {
		recorder := structureRequest(t, handler, request.method, request.path, request.body, fixture.nextKey(t, ctx), "")
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("%s %s status = %d, want 401 (unauthenticated); body %s",
				request.method, request.path, recorder.Code, recorder.Body.String())
		}
	}
}

// structureGrantIndependentValidation proves malformed input answers the same
// 400 validation_failed regardless of the caller's grants (ADR-0030 round-1
// F1): the validation runs before any authorization gate.
func structureGrantIndependentValidation(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)
	owner := fixture.createUser(t, "owner@example.com", "password1234")
	application := fixture.createApplication(t, ctx, "validate-app", owner.ID)
	// A stranger with NO grants receives the same 400 as the owner.
	fixture.createUser(t, "stranger@example.com", "password1234")
	strangerSession := fixture.login(t, "stranger@example.com", "password1234")
	ownerSession := fixture.login(t, "owner@example.com", "password1234")
	_ = application

	malformedBodies := []string{
		`{"environmentSlug":"Bad Slug!","displayName":"x"}`,             // invalid slug grammar
		`{"environmentSlug":"prod"}`,                                    // missing displayName
		`{"environmentSlug":"prod","displayName":"x","unknownField":1}`, // closed schema
		`not json`,
	}
	for _, body := range malformedBodies {
		for _, sessionID := range []string{ownerSession, strangerSession} {
			recorder := structureRequest(t, handler, http.MethodPost,
				"/v1/applications/validate-app/environments", body, fixture.nextKey(t, ctx), sessionID)
			if recorder.Code != http.StatusBadRequest {
				t.Errorf("body %q status = %d, want 400 (grant-independent); body %s",
					body, recorder.Code, recorder.Body.String())
			}
		}
	}
}

// structureUnknownApplication proves an unknown application slug answers the
// fixed 404 resource_not_found (anti-enumeration; the message never echoes the
// slug).
func structureUnknownApplication(t *testing.T, ctx *Context) {
	_, handler, _, ownerSession, _ := newStructureOwnerFixture(t, ctx, "known-app")

	for _, path := range []string{
		"/v1/applications/ghost-app",
		"/v1/applications/ghost-app/environments",
		"/v1/applications/ghost-app/namespaces",
	} {
		recorder := structureRequest(t, handler, http.MethodGet, path, "", "", ownerSession)
		requireAPIError(t, recorder, http.StatusNotFound, "resource_not_found")
	}
}

// structureAuditEvidence proves structure mutations emit audit events through
// the contract port (OPS-004).
func structureAuditEvidence(t *testing.T, ctx *Context) {
	fixture, handler, _, ownerSession, _ := newStructureOwnerFixture(t, ctx, "audit-app")

	recorder := structureRequest(t, handler, http.MethodPost, "/v1/applications/audit-app/namespaces",
		`{"namespaceSlug":"backend","displayName":"Backend"}`, fixture.nextKey(t, ctx), ownerSession)
	requireStatus(t, recorder, http.StatusCreated)

	events := fixture.structureAudit.snapshot()
	if len(events) != 1 {
		t.Fatalf("structure audit events = %d, want 1", len(events))
	}
	if events[0].Action != structure.ActionNamespaceCreated {
		t.Errorf("action = %q, want %q", events[0].Action, structure.ActionNamespaceCreated)
	}
	if events[0].ApplicationSlug != "audit-app" {
		t.Errorf("application slug = %q, want audit-app", events[0].ApplicationSlug)
	}
	if events[0].ResourceSlug != "backend" {
		t.Errorf("resource slug = %q, want backend", events[0].ResourceSlug)
	}

	// A replay never re-emits.
	key := fixture.nextKey(t, ctx)
	body := `{"namespaceSlug":"frontend","displayName":"Frontend"}`
	structureRequest(t, handler, http.MethodPost, "/v1/applications/audit-app/namespaces", body, key, ownerSession)
	structureRequest(t, handler, http.MethodPost, "/v1/applications/audit-app/namespaces", body, key, ownerSession)
	if got := fixture.structureAudit.count(); got != 2 {
		t.Errorf("audit events after replay = %d, want 2 (replay emits no second event)", got)
	}
}

// structureCombinedMountCoexist proves the application, structure, and
// translation packages coexist on one mux: the application-creation route
// (POST /v1/applications, owned by applicationapi), the structure list route
// (GET /v1/applications, owned by structureapi), and a translation route all
// resolve to their owning handlers without conflict (the P2-014 mounting).
func structureCombinedMountCoexist(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP)

	admin := fixture.createUser(t, "admin@example.com", "password1234")
	fixture.setInstanceAdmin(t, ctx, admin.ID, true)
	adminSession := fixture.login(t, "admin@example.com", "password1234")

	// POST /v1/applications routes to applicationapi (createApplication).
	created := structureRequest(t, handler, http.MethodPost, "/v1/applications",
		minimalCreateBody("coexist-app"), fixture.nextKey(t, ctx), adminSession)
	requireStatus(t, created, http.StatusCreated)

	// GET /v1/applications routes to structureapi (listApplications) — the
	// same path, a different method, a different owning package.
	listed := structureRequest(t, handler, http.MethodGet, "/v1/applications", "", "", adminSession)
	requireStatus(t, listed, http.StatusOK)
	document := decodeCanonical(t, listed)
	items, ok := document["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("listApplications items = %v, want 1 (the created app)", document["items"])
	}

	// The created application is manageable through the structure endpoints.
	env := structureRequest(t, handler, http.MethodPost, "/v1/applications/coexist-app/environments",
		`{"environmentSlug":"prod","displayName":"Production"}`, fixture.nextKey(t, ctx), adminSession)
	requireStatus(t, env, http.StatusCreated)
}

// structureListApplicationsMultiple proves the cross-application listing
// returns EVERY accessible application with correct revision metadata when more
// than one application exists (round-1 MAJOR-4: the listing previously
// assembled each application through per-application reads; the batched read
// path must return identical, correct data for N>1).
func structureListApplicationsMultiple(t *testing.T, ctx *Context) {
	fixture, handler, _, ownerSession, owner := newStructureOwnerFixture(t, ctx, "multi-app-a")
	// Two more applications owned by the same owner (who holds full grants).
	fixture.createApplication(t, ctx, "multi-app-b", owner.ID)
	fixture.createApplication(t, ctx, "multi-app-c", owner.ID)

	listed := structureRequest(t, handler, http.MethodGet, "/v1/applications", "", "", ownerSession)
	requireStatus(t, listed, http.StatusOK)
	document := decodeCanonical(t, listed)
	items, ok := document["items"].([]any)
	if !ok || len(items) != 3 {
		t.Fatalf("listApplications items = %v, want 3 accessible applications", document["items"])
	}
	seen := make(map[string]bool)
	for _, item := range items {
		obj := item.(map[string]any)
		slug, _ := obj["applicationSlug"].(string)
		seen[slug] = true
		// Every listed application carries its real source locale and a
		// non-empty structure revision (the batched reads return correct data).
		if obj["sourceLocale"] != "en" {
			t.Errorf("application %q sourceLocale = %v, want %q", slug, obj["sourceLocale"], "en")
		}
		if rev, _ := obj["structureRevision"].(string); rev == "" {
			t.Errorf("application %q structureRevision is empty, want a real revision", slug)
		}
	}
	for _, want := range []string{"multi-app-a", "multi-app-b", "multi-app-c"} {
		if !seen[want] {
			t.Errorf("listApplications missing accessible application %q (got %v)", want, seen)
		}
	}
}

// countingDB wraps a *sql.DB and counts statement executions so a test can
// assert a read path performs a bounded number of store round-trips independent
// of collection size (round-1 MAJOR-4). It implements domain.DB (DBTX +
// Beginner) by delegation. The authorization engine reads through its own
// stores over the unwrapped handle, so only the structure service's own store
// reads are counted.
type countingDB struct {
	inner *sql.DB
	reads int32
}

func (c *countingDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	atomic.AddInt32(&c.reads, 1)
	return c.inner.ExecContext(ctx, query, args...)
}

func (c *countingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	atomic.AddInt32(&c.reads, 1)
	return c.inner.QueryContext(ctx, query, args...)
}

func (c *countingDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	atomic.AddInt32(&c.reads, 1)
	return c.inner.QueryRowContext(ctx, query, args...)
}

func (c *countingDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	return c.inner.BeginTx(ctx, opts)
}

// structureListApplicationsStructureReadsBounded pins round-1 MAJOR-4 (round-2
// renamed for scope honesty): the cross-application listing's STRUCTURE-SERVICE
// store reads perform a CONSTANT number of round-trips independent of the
// number of accessible applications. The batched RevisionsForApplications +
// DefaultSourceLocalesForApplications reads replace the previous 3N+1
// per-application reads (Revisions + OrderedLocales, which itself performed a
// requireApplication existence read), so the count must not grow with N.
//
// SCOPE (round-2 perf methodology fix): the counting wrapper wraps ONLY the
// structure service's handle. The authorization engine reads through its OWN
// stores over the unwrapped leg handle (fixture.engine), so the engine's
// per-application grant reads in HasAnyApplicationAccessBatch are NOT counted
// here. End-to-end cold-cache cost is therefore still O(N) via the engine — a
// pre-existing P2-005 concern (per-application grant keying), mitigated by the
// decision cache. This test pins only the P2-014 structure-service N+1 fix, not
// end-to-end cold cost; the engine-side O(N) is logged as a P2-005 follow-up in
// ADR-0040 Consequences.
func structureListApplicationsStructureReadsBounded(t *testing.T, ctx *Context) {
	fixture := newP2_014Fixture(t, ctx)
	owner := fixture.createUser(t, "rt-owner@example.com", "password1234")
	actor := structure.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: owner.ID}}

	// Build a second structure service over a counting wrapper around the same
	// leg database, reusing the fixture's engine, idempotency primitive, and
	// catalog, so only this service's own store reads are counted.
	counter := &countingDB{inner: ctx.DB}
	service, err := structure.NewService(structure.Config{
		DB:          counter,
		Rebind:      ctx.Backend,
		Catalog:     loadSuiteCatalog(t),
		Engine:      fixture.engine,
		Idempotency: fixture.idem,
		Audit:       structure.NoopAuditRecorder,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	bg := context.Background()

	measure := func() int32 {
		atomic.StoreInt32(&counter.reads, 0)
		if _, err := service.ListApplications(bg, actor); err != nil {
			t.Fatalf("ListApplications: %v", err)
		}
		return atomic.LoadInt32(&counter.reads)
	}

	// N=1 accessible application.
	fixture.createApplication(t, ctx, "rt-app-a", owner.ID)
	readsOne := measure()

	// N=4 accessible applications (three more owned by the same owner).
	fixture.createApplication(t, ctx, "rt-app-b", owner.ID)
	fixture.createApplication(t, ctx, "rt-app-c", owner.ID)
	fixture.createApplication(t, ctx, "rt-app-d", owner.ID)
	readsFour := measure()

	// The read count must be constant (independent of N) and small: the batched
	// listing performs one List + one RevisionsForApplications + one
	// DefaultSourceLocalesForApplications read = 3 store round-trips, where the
	// previous per-application assembly performed 1+3N.
	if readsOne != readsFour {
		t.Errorf("ListApplications round-trips grew with N: N=1 -> %d, N=4 -> %d (want constant; N+1 regression)", readsOne, readsFour)
	}
	if readsFour > 5 {
		t.Errorf("ListApplications used %d store round-trips for N=4, want a small constant (<=5); N+1 regression", readsFour)
	}
}
