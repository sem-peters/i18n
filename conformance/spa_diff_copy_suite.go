package conformance

import (
	"context"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/translations"
)

// spa_diff_copy_suite.go implements the P4-008 SPA diff/copy/replace review
// verification (implementation plan P4-008, REQ CLT-001, CLT-003, CLT-006,
// DFF-004, API-008): the generated production SPA bundle served by the real
// Go HTTP stack is driven in real headless Chromium through the Playwright
// driver (web/e2e/driver.mjs) against the receipt-bound preview family
// (POST diffs:preview / copy-previous:preview / exact-replace:preview, the
// GET diffs:preview/values|keys|export review routes, copy-previous:apply,
// exact-replace:apply) and the P3-001 conditional export refresh.
//
// The case names match the registered e2e policy for "spa_diff_copy"
// (scripts/build/summary/policy.go) exactly.

// SPADiffCopySuite is the executable mapping for `make e2e
// SUITE=spa_diff_copy`.
func SPADiffCopySuite() Suite {
	return Suite{
		Name: "spa_diff_copy",
		Cases: []Case{
			{Name: "diff_review_inspection", Requirements: []string{"CLT-003", "CLT-006", "DFF-004"}, Run: spaDiffReviewInspection},
			{Name: "copy_apply_snapshot_refresh", Requirements: []string{"CLT-003", "DFF-004", "DFF-006", "API-008"}, Run: spaCopyApplySnapshotRefresh},
			{Name: "exact_replace_apply", Requirements: []string{"CLT-003", "DFF-004", "DFF-007", "API-008"}, Run: spaExactReplaceApply},
			{Name: "stale_409_fresh_review", Requirements: []string{"CLT-006", "DFF-004", "API-008"}, Run: spaStale409FreshReview},
		},
	}
}

// spaReviewCaseEnv bundles one review case's fixture, server, and seeded
// state. Seeding and read-back run IN-PROCESS through the receipts-wired
// review service with the owner user actor (the browser flows themselves go
// through the real HTTP surface with the session cookie).
type spaReviewCaseEnv struct {
	fixture     *p4_008Fixture
	server      *httptest.Server
	driver      *spaDriver
	application domain.Application
	user        identity.User
	email       string
	password    string
}

// setupSPAReviewCase builds the full production-surface fixture over the leg
// database, starts the HTTP server, and seeds one owner user, the "acme"
// application, and its structure (locales en+de, namespaces app+admin,
// environments dev+prod — prod's immediate predecessor is dev).
//
// The leg's manual clock is synchronized to the real time first: the SPA
// generates ULID idempotency keys from the browser's wall clock, and the
// server rejects keys more than 300 seconds in the future
// (idempotency_clock_skew, ADR-0012).
func setupSPAReviewCase(t *testing.T, ctx *Context) *spaReviewCaseEnv {
	t.Helper()
	ctx.Clock.Set(time.Now().UTC())
	fixture := newP4_008Fixture(t, ctx)
	root, err := repositoryRoot()
	if err != nil {
		t.Fatalf("spa review case: %v", err)
	}
	handler := fixture.handler(t, ctx, filepath.Join(root, "cmd", "server", "spa", "dist"))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	email := "spa-review-user@example.com"
	password := "spa-review-suite-password"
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
	fixture.engine.InvalidateAll()

	return &spaReviewCaseEnv{
		fixture:     fixture,
		server:      server,
		driver:      newSPADriver(t),
		application: application,
		user:        user,
		email:       email,
		password:    password,
	}
}

// baseConfig returns the driver config shared by every scenario.
func (env *spaReviewCaseEnv) baseConfig() map[string]any {
	return map[string]any{
		"email":       env.email,
		"password":    env.password,
		"application": env.application.Slug,
		"environment": "prod",
	}
}

// actor returns the owner user actor for in-process seeding and read-back.
func (env *spaReviewCaseEnv) actor() translations.Actor {
	return translations.Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: env.user.ID}}
}

// putValue seeds one translation value in-process through the review service
// (fast deterministic seeding; the browser flows under test go through HTTP).
func (env *spaReviewCaseEnv) putValue(t *testing.T, ctx *Context, environment, namespace, key, locale, value string) {
	t.Helper()
	_, err := env.fixture.reviewService.PutValue(context.Background(), env.actor(), translations.PutValueCommand{
		ApplicationSlug: env.application.Slug,
		EnvironmentSlug: environment,
		NamespaceSlug:   namespace,
		Key:             key,
		Locale:          locale,
		Value:           value,
		IdempotencyKey:  ctx.NextULID().String(),
	})
	if err != nil {
		t.Fatalf("seed put %s/%s/%s/%s: %v", environment, namespace, key, locale, err)
	}
}

// getValue reads one translation value in-process through the review service.
func (env *spaReviewCaseEnv) getValue(t *testing.T, environment, namespace, key, locale string) (value string, version int64, found bool) {
	t.Helper()
	stored, ok, err := env.fixture.reviewService.GetValue(context.Background(), env.actor(),
		env.application.Slug, environment, namespace, key, locale)
	if err != nil {
		t.Fatalf("get %s/%s/%s/%s: %v", environment, namespace, key, locale, err)
	}
	if !ok {
		return "", 0, false
	}
	return stored.Value, stored.Version, true
}

// spaDiffReviewInspection proves CLT-003/CLT-006/DFF-004: the review
// workspace runs a receipt-bound diff preview through the real bundle,
// renders the summary counts and every change as TEXT cues (never
// color-only), paginates the value details with correct partial-values
// reassembly (contract item (b): the span.key cells cross a page boundary at
// page size 2 and the UI must merge the occurrences into one complete key
// row), loads the key summaries and the full export, and keeps the whole
// flow keyboard-operable with deliberate focus management.
func spaDiffReviewInspection(t *testing.T, ctx *Context) {
	env := setupSPAReviewCase(t, ctx)
	bg := context.Background()
	// A third locale makes span.key's three cells cross the page boundary
	// at page size 2 (sorted de < en < fr).
	if _, err := env.fixture.languages.Add(bg, env.application.ID, "fr", false); err != nil {
		t.Fatalf("add fr language: %v", err)
	}
	// dev (source): span.key in all three locales, dev.only, both.key,
	// mod.key. prod (target): prod.only, both.key (identical), mod.key
	// (different value).
	env.putValue(t, ctx, "dev", "app", "span.key", "en", "span-en")
	env.putValue(t, ctx, "dev", "app", "span.key", "de", "span-de")
	env.putValue(t, ctx, "dev", "app", "span.key", "fr", "span-fr")
	env.putValue(t, ctx, "dev", "app", "dev.only", "en", "dev-only")
	env.putValue(t, ctx, "dev", "app", "both.key", "en", "same")
	env.putValue(t, ctx, "dev", "app", "mod.key", "en", "dev-value")
	env.putValue(t, ctx, "prod", "app", "prod.only", "en", "prod-only")
	env.putValue(t, ctx, "prod", "app", "both.key", "en", "same")
	env.putValue(t, ctx, "prod", "app", "mod.key", "en", "prod-value")

	config := env.baseConfig()
	config["source"] = "dev"
	config["target"] = "prod"
	config["pageSize"] = "2"
	config["spanKey"] = "span.key"
	config["spanLocales"] = []string{"de", "en", "fr"}
	config["summaryCreations"] = 2     // dev.only + span.key
	config["summaryDeletions"] = 1     // prod.only
	config["summaryModifications"] = 1 // mod.key
	config["summaryUnchanged"] = 1     // both.key
	config["totalKeys"] = 5
	// The six delta cells sorted by (namespace, key, locale) — dev.only/en,
	// mod.key/en, prod.only/en, span.key/de, span.key/en, span.key/fr —
	// reassemble into FOUR distinct key rows (both.key is unchanged and
	// contributes no value cell).
	config["totalDetailRows"] = 4
	// F-3: the full export must render these actual content values, not
	// just a counts line (the mutation-check target for a counts-only
	// export render).
	config["exportMustInclude"] = []string{
		"span.key", "span-en", "span-de", "span-fr",
		"dev-only", "prod-only", "dev-value", "prod-value",
	}
	result, err := env.driver.run(spaCaseContext(t), t, "diff_review_inspection", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("diff_review_inspection driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"review_workspace_shown",
		"preview_keyboard_operable",
		"review_result_focused",
		"summary_counts_text",
		"non_color_change_cues",
		"details_first_page_shown",
		"partial_values_single_row",
		"partial_values_reassembled",
		"details_no_duplicate_rows",
		"key_summaries_loaded",
		"full_export_loaded",
		"full_export_content_rows",
		"full_export_content_values",
		"receipt_expiry_shown",
		"axe_review_result",
	)
}

// spaCopyApplySnapshotRefresh proves CLT-003/DFF-004/DFF-006/API-008: the
// copy preview of prod from its immediate predecessor dev runs through the
// real bundle, the apply carries the X-I18N-Receipt capability with a fresh
// ULID key, and the authorized REST snapshot refresh follows the P3-001
// conditional GET semantics — the post-apply refresh answers 200 with the
// advanced content revision and an immediate second refresh answers 304
// (snapshot unchanged), both surfaced as text (role="status").
func spaCopyApplySnapshotRefresh(t *testing.T, ctx *Context) {
	env := setupSPAReviewCase(t, ctx)
	env.putValue(t, ctx, "dev", "app", "greeting", "en", "Hello")
	env.putValue(t, ctx, "dev", "app", "greeting", "de", "Hallo")
	env.putValue(t, ctx, "dev", "app", "farewell", "en", "Bye")
	env.putValue(t, ctx, "prod", "app", "greeting", "en", "Hi")

	config := env.baseConfig()
	config["source"] = "dev"
	// Page size 2 forces the three copy delta cells (farewell/en creation,
	// greeting/de creation, greeting/en modification — sorted by
	// (namespace, key, locale)) across a page boundary so the driver
	// exercises the copy cursor-continuation leg (D-06): re-POST with the
	// cursor + a fresh ULID + the receipt, adopting the re-issued receipt.
	config["pageSize"] = "2"
	config["mergedKey"] = "greeting"
	config["mergedLocales"] = []string{"de", "en"}
	// The exact key-level summary counts (D-21) of the seeded scenario —
	// farewell is a creation (key missing in prod), greeting a modification
	// (present in both with different values), nothing deleted or unchanged.
	// The driver asserts these EXACT numbers: ReviewSummaryCounts renders
	// all four labels unconditionally, so a label-presence check cannot
	// fail on a wrong-count regression (final-polish minor, D-41).
	config["summaryCreations"] = 1
	config["summaryDeletions"] = 0
	config["summaryModifications"] = 1
	config["summaryUnchanged"] = 0
	result, err := env.driver.run(spaCaseContext(t), t, "copy_apply_snapshot_refresh", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("copy_apply_snapshot_refresh driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"review_workspace_shown",
		"copy_predecessor_shown",
		"preview_summary_shown",
		"apply_gated_until_pages_loaded",
		"copy_preview_issuance_captured",
		"copy_continuation_fresh_key",
		"copy_continuation_receipt_presented",
		"copy_continuation_body_identical",
		"copy_continuation_reissues_receipt",
		"copy_continuation_reassembles",
		"apply_enabled_after_all_pages",
		"snapshot_loaded",
		"apply_receipt_and_key_sent",
		"apply_adopts_reissued_receipt",
		"applied_notice_shown",
		"applied_notice_focused",
		"snapshot_refreshed_after_apply",
		"snapshot_unchanged_304",
		"axe_review_result",
	)

	// The mirror landed exactly once: prod now carries dev's values.
	value, _, found := env.getValue(t, "prod", "app", "greeting", "en")
	if !found || value != "Hello" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello", value, found)
	}
	german, _, found := env.getValue(t, "prod", "app", "greeting", "de")
	if !found || german != "Hallo" {
		t.Errorf("prod greeting/de = %q (found %t), want Hallo", value, found)
	}
	farewell, _, found := env.getValue(t, "prod", "app", "farewell", "en")
	if !found || farewell != "Bye" {
		t.Errorf("prod farewell/en = %q (found %t), want Bye", farewell, found)
	}
}

// spaExactReplaceApply proves CLT-003/DFF-004/DFF-007/API-008: the review
// workspace assembles the complete desired-state document of prod from its
// current grid, canonically serializes it into the editable textarea, the
// driver edits it (a modified value, a deleted key, a created key), the
// preview diffs desired→current, and the apply sends the EXACT canonical
// bytes the preview was issued over with the receipt and a fresh ULID key.
func spaExactReplaceApply(t *testing.T, ctx *Context) {
	env := setupSPAReviewCase(t, ctx)
	env.putValue(t, ctx, "prod", "app", "greeting", "en", "Hello")
	env.putValue(t, ctx, "prod", "app", "old.key", "en", "obsolete")

	config := env.baseConfig()
	config["modifiedKey"] = "greeting"
	config["modifiedValue"] = "Hello World"
	config["deletedKey"] = "old.key"
	config["createdKey"] = "new.key"
	config["createdValue"] = "brand new"
	// Page size 2 forces the three exact-replace delta cells (greeting/en
	// modification, new.key/en creation, old.key/en deletion) across a page
	// boundary so the driver exercises the exact-replace cursor-continuation
	// leg (D-06) before the apply.
	config["pageSize"] = "2"
	result, err := env.driver.run(spaCaseContext(t), t, "exact_replace_apply", env.server.URL, config, nil)
	if err != nil {
		t.Fatalf("exact_replace_apply driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"review_workspace_shown",
		"desired_state_assembled",
		"desired_state_edited",
		"preview_summary_shown",
		"exact_continuation_fresh_key",
		"exact_continuation_receipt_presented",
		"exact_continuation_body_identical",
		"exact_continuation_reissues_receipt",
		"apply_receipt_and_key_sent",
		"apply_adopts_reissued_receipt",
		"applied_notice_shown",
		"axe_review_result",
	)

	// The target now equals the edited desired state exactly.
	value, _, found := env.getValue(t, "prod", "app", "greeting", "en")
	if !found || value != "Hello World" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello World", value, found)
	}
	if _, _, found := env.getValue(t, "prod", "app", "old.key", "en"); found {
		t.Errorf("prod old.key/en still present — the omitted key must be deleted")
	}
	created, _, found := env.getValue(t, "prod", "app", "new.key", "en")
	if !found || created != "brand new" {
		t.Errorf("prod new.key/en = %q (found %t), want brand new", created, found)
	}
}

// spaStale409FreshReview proves CLT-006/DFF-004/API-008: a concurrent write
// commits against prod between the preview and the apply (at the driver's
// before-apply pause), so the apply is rejected 409 (the receipt's bound
// target revision moved). The SPA surfaces an accessible stale alert —
// role="alert", focus moved to it, the code carried as text — whose only
// resolution is a fresh review; the fresh preview re-declares the current
// basis and its apply then lands exactly once.
func spaStale409FreshReview(t *testing.T, ctx *Context) {
	env := setupSPAReviewCase(t, ctx)
	env.putValue(t, ctx, "dev", "app", "greeting", "en", "Hello")

	config := env.baseConfig()
	config["source"] = "dev"

	onPause := func(name string) error {
		if name != "before-apply" {
			return fmt.Errorf("unexpected pause %q", name)
		}
		// A concurrent writer commits against prod while the SPA holds the
		// preview's bound target revision — the apply must then 409.
		env.putValue(t, ctx, "prod", "app", "concurrent.key", "en", "concurrent")
		return nil
	}
	result, err := env.driver.run(spaCaseContext(t), t, "stale_409_fresh_review", env.server.URL, config, onPause)
	if err != nil {
		t.Fatalf("stale_409_fresh_review driver: %v", err)
	}
	requireSPAChecks(t, result,
		"focus_after_login",
		"axe_login_form",
		"no_focus_hijack_on_load",
		"skip_link_first_tab",
		"review_workspace_shown",
		"stale_alert_shown",
		"stale_alert_role",
		"stale_alert_focused",
		"stale_code_text_not_color_only",
		"fresh_review_offered",
		"fresh_review_focus_rescued",
		"fresh_review_recovers",
		"applied_after_fresh_review",
		"axe_stale_alert",
	)

	// The fresh review's apply landed exactly once: prod mirrors dev.
	value, _, found := env.getValue(t, "prod", "app", "greeting", "en")
	if !found || value != "Hello" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello", value, found)
	}
}
