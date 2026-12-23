package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/translations"
)

// spa_translation_slice_suite.go implements the SPA translation vertical
// slice verification (implementation plan P2-010, REQ CLT-001, CLT-003,
// CLT-006, API-008): the generated production SPA bundle served by the real
// Go HTTP stack (session-cookie login, CSRF-bound mutations, the P2-009
// translation endpoints and P2-014 structure endpoints) is driven in real
// headless Chromium through the Playwright driver (web/e2e/driver.mjs).
//
// The case names match the registered e2e policy for "spa_translation_slice"
// (scripts/build/summary/policy.go) exactly.

// SPATranslationSliceSuite is the executable mapping for `make e2e
// SUITE=spa_translation_slice`.
func SPATranslationSliceSuite() Suite {
	return Suite{
		Name: "spa_translation_slice",
		Cases: []Case{
			{Name: "application_structure_navigation", Requirements: []string{"CLT-001", "CLT-003"}, Run: spaStructureNavigation},
			{Name: "translation_table", Requirements: []string{"CLT-003", "CLT-006"}, Run: spaTranslationTable},
			{Name: "inline_edit", Requirements: []string{"CLT-003", "CLT-006", "API-008"}, Run: spaInlineEdit},
			{Name: "accessible_conflict_display", Requirements: []string{"CLT-006", "API-008"}, Run: spaAccessibleConflictDisplay},
			{Name: "pagination_focus", Requirements: []string{"CLT-003", "CLT-006"}, Run: spaPaginationFocus},
			{Name: "grid_unmount_focus", Requirements: []string{"CLT-003", "CLT-006"}, Run: spaGridUnmountFocus},
		},
	}
}

// spaCaseEnv bundles one case's fixture, server, and seeded state.
type spaCaseEnv struct {
	fixture     *p2_010Fixture
	server      *httptest.Server
	driver      *spaDriver
	application domain.Application
	user        identity.User
	email       string
	password    string
	apiSecret   string
}

// setupSPACase builds the full production-surface fixture over the leg
// database, starts the HTTP server, and seeds one user (full owner grants),
// the "acme" application, and its structure (locales en+de, namespaces
// app+admin, environments dev+prod).
//
// The leg's manual clock is synchronized to the real time first: the SPA
// generates ULID idempotency keys from the browser's wall clock, and the
// server rejects keys more than 300 seconds in the future
// (idempotency_clock_skew, ADR-0012) — the same clock synchronization a
// production deployment maintains between clients and the server.
func setupSPACase(t *testing.T, ctx *Context) *spaCaseEnv {
	t.Helper()
	ctx.Clock.Set(time.Now().UTC())
	fixture := newP2_010Fixture(t, ctx)
	root, err := repositoryRoot()
	if err != nil {
		t.Fatalf("spa case: %v", err)
	}
	handler := fixture.handler(t, ctx, filepath.Join(root, "cmd", "server", "spa", "dist"))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	email := "spa-user@example.com"
	password := "spa-suite-password"
	user := fixture.createUser(t, email, password)
	application := fixture.createApplication(t, ctx, "acme", user.ID)
	bg := context.Background()
	if _, err := fixture.languages.Add(bg, application.ID, "de", false); err != nil {
		t.Fatalf("add de language: %v", err)
	}
	for _, slug := range []string{"app", "admin"} {
		if _, err := fixture.namespaces.Add(bg, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("add namespace %q: %v", slug, err)
		}
	}
	for _, slug := range []string{"dev", "prod"} {
		if _, err := fixture.environments.Create(bg, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("create environment %q: %v", slug, err)
		}
	}

	// An API-key credential seeds content and performs conflicting writes
	// through the same real HTTP surface (machine credentials bypass the
	// browser CSRF flow, exactly as in production).
	key, secret, err := fixture.apiKeys.Create(bg, application.ID, "spa-suite-seed", "spa-suite", nil)
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}
	for _, scope := range []domain.Scope{domain.ScopeContentRead, domain.ScopeContentWrite} {
		if _, err := fixture.apiKeys.Grant(bg, application.ID, key.ID, scope); err != nil {
			t.Fatalf("grant %q: %v", scope, err)
		}
	}
	fixture.engine.InvalidateAll()

	env := &spaCaseEnv{
		fixture:     fixture,
		server:      server,
		driver:      newSPADriver(t),
		application: application,
		user:        user,
		email:       email,
		password:    password,
		apiSecret:   secret,
	}
	// Every case gets one seeded key so the translation grid is non-empty;
	// cases seed their own additional keys on top.
	env.putValue(t, ctx, "app.greeting", "en", "Hello", 0)
	return env
}

// baseConfig returns the driver config shared by every scenario.
func (env *spaCaseEnv) baseConfig() map[string]any {
	return map[string]any{
		"email":       env.email,
		"password":    env.password,
		"application": env.application.Slug,
		"environment": "dev",
		"namespace":   "app",
	}
}

// putValue seeds or writes one translation value through the real HTTP
// surface with an API-key credential and a fresh deterministic ULID key.
func (env *spaCaseEnv) putValue(t *testing.T, ctx *Context, key, locale, value string, baseVersion int64) {
	t.Helper()
	url := fmt.Sprintf("%s/v1/applications/%s/environments/dev/namespaces/app/keys/%s/values/%s",
		env.server.URL, env.application.Slug, key, locale)
	body, err := json.Marshal(map[string]any{"value": value, "baseVersion": baseVersion})
	if err != nil {
		t.Fatalf("marshal seed body: %v", err)
	}
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build seed request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+env.apiSecret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", ctx.NextULID().String())
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("seed put %s/%s: %v", key, locale, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		var envelope map[string]any
		_ = json.NewDecoder(response.Body).Decode(&envelope)
		t.Fatalf("seed put %s/%s: status %d: %v", key, locale, response.StatusCode, envelope)
	}
}

// seedBulk seeds translation values in-process through the translations
// service — fast bulk seeding for grid-size scenarios (the HTTP path is
// exercised by env.putValue elsewhere). Keys are named "<prefix>.<index>"
// with a zero-padded index so lexicographic order matches numeric order.
func (env *spaCaseEnv) seedBulk(t *testing.T, ctx *Context, prefix string, from, to int) {
	t.Helper()
	bg := context.Background()
	actor := translations.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: env.user.ID}}
	for index := from; index <= to; index++ {
		key := fmt.Sprintf("%s.%04d", prefix, index)
		_, err := env.fixture.translationsService.PutValue(bg, actor, translations.PutValueCommand{
			ApplicationSlug: env.application.Slug,
			EnvironmentSlug: "dev",
			NamespaceSlug:   "app",
			Key:             key,
			Locale:          "en",
			Value:           "seed",
			IdempotencyKey:  ctx.NextULID().String(),
		})
		if err != nil {
			t.Fatalf("seed bulk %s: %v", key, err)
		}
	}
}

// getValue reads one translation value through the real HTTP surface.
func (env *spaCaseEnv) getValue(t *testing.T, key, locale string) (value *string, revision string) {
	t.Helper()
	url := fmt.Sprintf("%s/v1/applications/%s/environments/dev/namespaces/app/keys/%s/values/%s",
		env.server.URL, env.application.Slug, key, locale)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build get request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+env.apiSecret)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get %s/%s: %v", key, locale, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get %s/%s: status %d", key, locale, response.StatusCode)
	}
	var body struct {
		Value         *string `json:"value"`
		ValueRevision string  `json:"valueRevision"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatalf("decode get %s/%s: %v", key, locale, err)
	}
	return body.Value, body.ValueRevision
}

// spaStructureNavigation proves CLT-001/CLT-003: the embedded routed SPA
// supports application-structure navigation — login, application list,
// structure overview, environment detail, translation table — and deep
// client routes survive a full reload (the server answers them with the SPA
// entry and the router re-renders).
func spaStructureNavigation(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	config := env.baseConfig()
	result, err := env.driver.run(spaCaseContext(t), t, "structure_navigation", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("structure_navigation driver: %v", err)
	}
	requireSPAChecks(t, result,
		"login_form_shown",
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"applications_listed",
		"structure_navigation",
		"environment_navigation",
		"translation_table_reached",
		"client_route_reload",
	)
}

// spaTranslationTable proves CLT-003/CLT-006/DOM-009: the translation table
// renders the grid with locale columns, and missing versus present-empty
// cells carry distinct TEXT indicators (never color-only), with Unicode and
// RTL content preserved (dir="auto"). It also proves the round-1 MAJOR-5
// filter semantics: the source-locale column is labeled "(source)" and
// pinned, cells excluded by the server-side value-state filter render an
// explicit "Filtered out" placeholder with no Edit action, and the locale
// filter selects columns client-side while pinning the source column.
func spaTranslationTable(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	env.putValue(t, ctx, "hello.world", "en", "Hello, world!", 0)
	// hello.world/de stays missing (key presence without a de value).
	env.putValue(t, ctx, "empty.key", "en", "", 0)
	env.putValue(t, ctx, "unicode.key", "en", "Zażółć gęślą jaźń — 你好 — 🌍", 0)
	env.putValue(t, ctx, "unicode.key", "de", "مرحبا بالعالم", 0)
	// A third locale makes the client-side locale filter observable: the
	// filter must drop it while pinning the source column.
	bg := context.Background()
	if _, err := env.fixture.languages.Add(bg, env.application.ID, "fr", false); err != nil {
		t.Fatalf("add fr language: %v", err)
	}

	config := env.baseConfig()
	config["locales"] = []string{"en", "de", "fr"}
	config["key"] = "hello.world"
	config["presentValue"] = "Zażółć gęślą jaźń — 你好 — 🌍"
	config["sourceLocale"] = "en"
	config["filterLocale"] = "de"
	config["droppedLocale"] = "fr"
	// R2 spec minor: the key-prefix filter is exercised end to end.
	config["keyPrefix"] = "unicode"
	config["prefixKey"] = "unicode.key"
	config["excludedKey"] = "hello.world"
	result, err := env.driver.run(spaCaseContext(t), t, "translation_table", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("translation_table driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"column_en",
		"column_de",
		"column_fr",
		"row_present",
		"missing_indicator",
		"empty_indicator",
		"present_value_rendered",
		"rtl_direction_preserved",
		"source_column_labeled",
		"filtered_placeholder_shown",
		"filtered_cell_has_no_edit",
		"locale_filter_pins_source",
		"key_prefix_filter_applied",
		"edit_disabled_during_filter_flight",
		"filter_flight_pending_announced",
		"edit_reenabled_after_filter_flight",
		"axe_translation_table",
		"axe_filtered_grid",
	)
}

// spaInlineEdit proves CLT-003/CLT-006/API-008: keyboard-only inline editing
// saves through the real endpoint with a caller-generated ULID idempotency
// key, the session-bound CSRF header, and the baseVersion precondition, and
// the table reflects the saved value. It also proves the round-1 MAJOR-1
// guard (the driver holds the save at the wire: the active cell's controls
// and every other cell's Edit button are disabled while the save is in
// flight) and the round-1 MAJOR-4 focus rescue (saving a value under the
// missing-value filter removes the row; focus lands on the page heading,
// never the document body). A second scenario (editor_cancel_focus, R4 item
// 3) proves that cancelling a session — Escape or the Cancel button —
// returns focus to the edited cell's Edit button through the same
// session-end focus return as a save, and that the cancelled draft never
// lands.
func spaInlineEdit(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	env.putValue(t, ctx, "edit.me", "en", "before", 0)

	config := env.baseConfig()
	config["key"] = "edit.me"
	config["locale"] = "en"
	config["draftValue"] = "after"
	config["expectedBaseVersion"] = 1
	config["otherKey"] = "app.greeting"
	config["otherLocale"] = "en"
	config["filteredKey"] = "app.greeting"
	config["filteredLocale"] = "de"
	config["filteredDraftValue"] = "Hallo"
	result, err := env.driver.run(spaCaseContext(t), t, "inline_edit", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("inline_edit driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"editor_focused_on_open",
		"filters_disabled_during_edit",
		"save_button_disabled_during_save",
		"other_edit_buttons_disabled_during_save",
		"focus_not_stolen_after_save",
		"filters_reenabled_after_edit",
		"saved_notice",
		"cell_updated",
		"ulid_idempotency_key_sent",
		"base_version_sent",
		"value_sent",
		"row_removed_under_filter",
		"focus_fallback_when_row_unmounted",
	)

	// The write genuinely landed through the SPA's idempotent request.
	value, revision := env.getValue(t, "edit.me", "en")
	if value == nil || *value != "after" {
		t.Errorf("stored value = %v, want %q", value, "after")
	}
	if revision != "2" {
		t.Errorf("stored revision = %q, want 2 (one write on top of the seed)", revision)
	}

	// Phase 2's write (the previously-missing de cell under the missing
	// filter) also landed exactly once, at version 1.
	filteredValue, filteredRevision := env.getValue(t, "app.greeting", "de")
	if filteredValue == nil || *filteredValue != "Hallo" {
		t.Errorf("stored de value = %v, want %q", filteredValue, "Hallo")
	}
	if filteredRevision != "1" {
		t.Errorf("stored de revision = %q, want 1 (a new value starts at version 1)", filteredRevision)
	}

	// R4 item 3: cancelling an edit session (Escape or the Cancel button)
	// ends it through the same session-end focus return as a save — focus
	// lands back on the edited cell's Edit button, never the body — and the
	// cancelled draft never reaches the server.
	cancelConfig := env.baseConfig()
	cancelConfig["key"] = "app.greeting"
	cancelConfig["locale"] = "en"
	cancelConfig["draftValue"] = "never-saved"
	cancelConfig["originalValue"] = "Hello"
	cancelResult, err := env.driver.run(spaCaseContext(t), t, "editor_cancel_focus", env.server.URL, cancelConfig, nil)
	if err != nil {
		t.Errorf("editor_cancel_focus driver: %v", err)
	} else {
		requireSPAChecks(t, cancelResult,
			"focus_after_login",
			"no_focus_hijack_on_load",
			"skip_link_first_tab",
			"cancel_escape_returns_focus",
			"cancel_button_returns_focus",
			"cancel_discards_draft",
		)
	}
	greetingValue, greetingRevision := env.getValue(t, "app.greeting", "en")
	if greetingValue == nil || *greetingValue != "Hello" || greetingRevision != "1" {
		t.Errorf("app.greeting/en = %v at revision %q, want Hello at 1 (the cancelled drafts must not land)", greetingValue, greetingRevision)
	}
}

// spaPaginationFocus proves the R2 FIX-1/FIX-2 pagination focus management on
// a result set larger than one page (205 keys): exhausting Show more moves
// focus deliberately to the status text instead of dropping it to the body
// when the button disables under the reader's focus, and a post-save reload
// preserves the reader's row window so the edited row stays mounted and focus
// returns to its Edit button.
func spaPaginationFocus(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	// 204 bulk keys + the setup's app.greeting = 205 rows (three pages).
	for index := 1; index <= 204; index++ {
		env.putValue(t, ctx, fmt.Sprintf("bulk.%04d", index), "en", "seed", 0)
	}

	config := env.baseConfig()
	config["pageSize"] = 100 // matches ROW_PAGE_SIZE in web/spa/components.tsx
	config["totalKeys"] = 205
	config["deepKey"] = "bulk.0150" // beyond the first page of 100 rows
	config["locale"] = "en"
	config["draftValue"] = "deep-edit"
	config["secondKey"] = "bulk.0151"
	config["secondDraftValue"] = "deep-edit-2"
	result, err := env.driver.run(spaCaseContext(t), t, "pagination_focus", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("pagination_focus driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"pagination_region_shown",
		"show_more_exhausts_with_disabled_button",
		"show_more_exhaustion_focus",
		"pagination_preserved_after_save",
		"in_region_focus_not_stolen",
	)

	// The deep-row writes landed exactly once on top of their seeds.
	value, revision := env.getValue(t, "bulk.0150", "en")
	if value == nil || *value != "deep-edit" {
		t.Errorf("stored value = %v, want %q", value, "deep-edit")
	}
	if revision != "2" {
		t.Errorf("stored revision = %q, want 2 (one write on top of the seed)", revision)
	}
	secondValue, secondRevision := env.getValue(t, "bulk.0151", "en")
	if secondValue == nil || *secondValue != "deep-edit-2" {
		t.Errorf("stored second value = %v, want %q", secondValue, "deep-edit-2")
	}
	if secondRevision != "2" {
		t.Errorf("stored second revision = %q, want 2 (one write on top of the seed)", secondRevision)
	}

	// R3 perf minor: the MAX_VISIBLE_ROWS cap path, on a result set larger
	// than the cap. Seed up to 1005 keys in-process (fast) and run the cap
	// scenario in a fresh browser.
	env.seedBulk(t, ctx, "bulk", 205, 1004)
	capConfig := env.baseConfig()
	capConfig["totalKeys"] = 1005
	capConfig["capClicks"] = 9 // 100 → 1000 in nine page clicks
	capResult, err := env.driver.run(spaCaseContext(t), t, "pagination_cap", env.server.URL, capConfig, nil)
	if err != nil {
		t.Fatalf("pagination_cap driver: %v", err)
	}
	requireSPAChecks(t, capResult,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"cap_grid_loaded",
		"cap_status_shown",
		"cap_focus_on_status",
	)
}

// spaGridUnmountFocus proves the R3 FIX-1 whole-table unmount focus handling
// for both triggers: (1) saving the last row matching the active filters
// returns an empty result set — the table unmounts and the empty-state
// message (role="status") takes focus; (2) the post-save reload fails — the
// table unmounts and the error alert takes focus, and the error state's Retry
// button (R4 item 8) then reloads the grid. In both cases focus never drops
// to the body, because the rescue lives at the page level inside a persistent
// grid region. R4 item 7: both triggers report independently (t.Errorf, never
// t.Fatalf, on driver failure).
func spaGridUnmountFocus(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	env.putValue(t, ctx, "solo.key", "en", "solo-en", 0)
	env.putValue(t, ctx, "reload.key", "en", "original", 0)

	// Trigger 1: the key prefix plus the missing value-state filter isolate
	// exactly one editable cell (solo.key/de); saving it empties the result.
	// R4 item 7: both triggers report independently — driver failures are
	// t.Errorf, never t.Fatalf, so one trigger's failure cannot abort the
	// other's reporting.
	emptyConfig := env.baseConfig()
	emptyConfig["key"] = "solo.key"
	emptyConfig["locale"] = "de"
	emptyConfig["keyPrefix"] = "solo"
	emptyConfig["draftValue"] = "solo-de-value"
	emptyResult, err := env.driver.run(spaCaseContext(t), t, "empty_result_focus", env.server.URL, emptyConfig, nil)
	if err != nil {
		t.Errorf("empty_result_focus driver: %v", err)
	} else {
		requireSPAChecks(t, emptyResult,
			"focus_after_login",
			"axe_login_form",
			"no_focus_hijack_on_load",
			"skip_link_first_tab",
			"empty_state_shown",
			"empty_state_focus",
		)
	}
	emptyValue, emptyRevision := env.getValue(t, "solo.key", "de")
	if emptyValue == nil || *emptyValue != "solo-de-value" || emptyRevision != "1" {
		t.Errorf("solo.key/de = %v at revision %q, want solo-de-value at 1", emptyValue, emptyRevision)
	}

	// Trigger 2: the save lands, then the post-save reload is aborted at the
	// wire — the table unmounts and the error alert takes focus. The error
	// state's Retry button (R4 item 8) then reloads the grid successfully.
	failureConfig := env.baseConfig()
	failureConfig["key"] = "reload.key"
	failureConfig["locale"] = "en"
	failureConfig["draftValue"] = "saved-before-failure"
	failureResult, err := env.driver.run(spaCaseContext(t), t, "reload_failure_focus", env.server.URL, failureConfig, nil)
	if err != nil {
		t.Errorf("reload_failure_focus driver: %v", err)
	} else {
		requireSPAChecks(t, failureResult,
			"focus_after_login",
			"axe_login_form",
			"no_focus_hijack_on_load",
			"skip_link_first_tab",
			"reload_error_shown",
			"reload_error_focus",
			"reload_retry_recovers",
		)
	}
	failValue, failRevision := env.getValue(t, "reload.key", "en")
	if failValue == nil || *failValue != "saved-before-failure" || failRevision != "2" {
		t.Errorf("reload.key/en = %v at revision %q, want saved-before-failure at 2 (the save landed before the reload failed)", failValue, failRevision)
	}
}

// spaAccessibleConflictDisplay proves CLT-006/API-008: a save against a stale
// baseVersion surfaces an accessible conflict alert — role="alert", focus
// moved to it, meaning carried as text (not color-only), the current server
// value shown — with keyboard-operable resolution (Reload latest). The
// conflicting write happens at the driver's "before-save" pause. R4 item 5: a
// second conflict round proves the resolution focus flows — Reload latest and
// the alert's Cancel return focus to the edited cell's Edit button.
func spaAccessibleConflictDisplay(t *testing.T, ctx *Context) {
	env := setupSPACase(t, ctx)
	env.putValue(t, ctx, "conflict.me", "en", "original", 0)

	config := env.baseConfig()
	config["key"] = "conflict.me"
	config["locale"] = "en"
	config["draftValue"] = "my-edit"
	config["conflictingValue"] = "server-value"
	config["draftValue2"] = "my-edit-2"

	onPause := func(name string) error {
		switch name {
		case "before-save":
			// Another writer commits against the same cell while the SPA holds
			// the stale baseVersion 1 — the save must then 409 revision_conflict.
			env.putValue(t, ctx, "conflict.me", "en", "server-value", 1)
		case "before-save-2":
			// Second round (R4 item 5): the SPA re-edited against the reloaded
			// revision 2; another conflicting write makes the save 409 again so
			// the alert's Cancel resolution is exercised.
			env.putValue(t, ctx, "conflict.me", "en", "server-value-2", 2)
		default:
			return fmt.Errorf("unexpected pause %q", name)
		}
		return nil
	}
	result, err := env.driver.run(spaCaseContext(t), t, "conflict_display", env.server.URL, config, onPause)
	if err != nil {
		t.Fatalf("conflict_display driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"conflict_alert_shown",
		"conflict_alert_role",
		"conflict_alert_focused",
		"conflict_text_not_color_only",
		"server_value_shown",
		"reload_latest_resolves",
		"reload_latest_returns_focus",
		"conflict_cancel_returns_focus",
		"axe_conflict_alert",
	)

	// The stale saves were rejected; the second conflicting write is the
	// stored truth (seed rev 1 + conflicting write rev 2 + conflicting write
	// rev 3; neither SPA save applied).
	value, revision := env.getValue(t, "conflict.me", "en")
	if value == nil || *value != "server-value-2" {
		t.Errorf("stored value = %v, want %q (the stale saves must not apply)", value, "server-value-2")
	}
	if revision != "3" {
		t.Errorf("stored revision = %q, want 3 (only the two conflicting writes applied)", revision)
	}
}
