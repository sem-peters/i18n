package translationapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/translations"
)

// This file adds the P4-003 fix round D2 proving tests for the
// internal/api/translationapi scope (coordinator rulings D-2, D-3, m2, m3 —
// recorded in ADR-0053): the explicit-empty namespaceSlug rejection before
// the idempotency lookup, the registered 413 payload_too_large for an
// oversized preview body, the exact-string limit payload hash on the wire,
// and the route-family cursor receipt rule on the mounted routes. The HTTP
// tests run against the full mounted stack of handler_routes_test.go (real
// migrated SQLite, real authentication, the receipts primitive wired as
// production wires it).

// seedPreviewDiffEnvironments creates the prod environment and seeds a
// known dev→prod taxonomy through the real service so the preview and
// diff routes have content to paginate.
func seedPreviewDiffEnvironments(t *testing.T, fixture *routesFixture) {
	t.Helper()
	bg := context.Background()
	environments := domain.NewEnvironmentStore(fixture.db, fixture.backend)
	if _, err := environments.Create(bg, fixture.application.ID, "prod", "Name prod"); err != nil {
		t.Fatalf("create prod environment: %v", err)
	}
	seed := func(env, key, value string) {
		t.Helper()
		if _, err := fixture.service.PutValue(bg, fixture.actor, translations.PutValueCommand{
			ApplicationSlug: fixture.application.Slug,
			EnvironmentSlug: env,
			NamespaceSlug:   "app",
			Key:             key,
			Locale:          "en",
			Value:           value,
			IdempotencyKey:  fixture.nextKey(),
		}); err != nil {
			t.Fatalf("seed %s/%s: %v", env, key, err)
		}
	}
	seed("dev", "k1", "a")
	seed("dev", "k2", "b")
	seed("dev", "k3", "c")
	seed("prod", "k2", "b2")
	seed("prod", "k4", "d")
}

// validPreviewBody renders a schema-valid DiffPreviewRequest body whose
// declared revisions match the current state, plus one optional extra
// field fragment (for example `,"namespaceSlug":""`).
func validPreviewBody(t *testing.T, fixture *routesFixture, extraField string) string {
	t.Helper()
	diff, err := fixture.service.DiffEnvironments(context.Background(), fixture.actor, translations.DiffCommand{
		ApplicationSlug:       fixture.application.Slug,
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("DiffEnvironments: %v", err)
	}
	body := fmt.Sprintf(`{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod","sourceContentRevision":%q,"targetContentRevision":%q,"structureRevision":%q}`,
		diff.SourceVector.ContentRevision, diff.TargetVector.ContentRevision, diff.TargetVector.StructureRevision)
	return body[:len(body)-1] + extraField + "}"
}

// countRows returns the row count of one table (test evidence for
// "zero records written" assertions).
func countRows(t *testing.T, fixture *routesFixture, table string) int {
	t.Helper()
	var count int
	if err := fixture.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

// TestStrictDecodeDiffPreviewRequestNamespaceSlug proves the D-2 strict
// decode rule as a pure function: an ABSENT namespaceSlug remains valid,
// a non-empty filter is accepted, and an EXPLICITLY present empty
// namespaceSlug is schema-invalid (registered minLength:1) and rejected.
func TestStrictDecodeDiffPreviewRequestNamespaceSlug(t *testing.T) {
	base := `{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod","sourceContentRevision":"1","targetContentRevision":"2","structureRevision":"3"}`
	if _, ok := strictDecodeDiffPreviewRequest([]byte(base)); !ok {
		t.Error("absent namespaceSlug rejected, want accepted")
	}
	withFilter := base[:len(base)-1] + `,"namespaceSlug":"app"}`
	body, ok := strictDecodeDiffPreviewRequest([]byte(withFilter))
	if !ok || body.namespaceSlug != "app" {
		t.Errorf("non-empty namespaceSlug = %q, %v; want accepted \"app\"", body.namespaceSlug, ok)
	}
	explicitEmpty := base[:len(base)-1] + `,"namespaceSlug":""}`
	if _, ok := strictDecodeDiffPreviewRequest([]byte(explicitEmpty)); ok {
		t.Error("explicit-empty namespaceSlug accepted, want rejection (registered minLength:1)")
	}
}

// TestDiffPreviewExplicitEmptyNamespaceSlugHTTP proves D-2 end to end on
// the mounted route: an explicit "namespaceSlug":"" answers the registered
// 400 validation_failed BEFORE the idempotency lookup — zero idempotency
// records and zero receipt records are written — while the same body
// WITHOUT the field is accepted end to end.
func TestDiffPreviewExplicitEmptyNamespaceSlugHTTP(t *testing.T) {
	fixture := newRoutesFixture(t)
	seedPreviewDiffEnvironments(t, fixture)
	path := "/v1/applications/" + fixture.application.Slug + "/diffs:preview"

	// The rejection fires BEFORE the idempotency lookup: the record counts
	// are unchanged by the request (the seeding writes above created their
	// own records, so the assertion is a before/after delta).
	idemBefore := countRows(t, fixture, "idempotency_records")
	receiptsBefore := countRows(t, fixture, "receipt_records")
	recorder := fixture.routesRequest(t, http.MethodPost, path,
		validPreviewBody(t, fixture, `,"namespaceSlug":""`), fixture.nextKey())
	assertValidationFailed(t, recorder)
	if n := countRows(t, fixture, "idempotency_records"); n != idemBefore {
		t.Errorf("idempotency records = %d, want unchanged %d (rejection precedes the idempotency lookup)", n, idemBefore)
	}
	if n := countRows(t, fixture, "receipt_records"); n != receiptsBefore {
		t.Errorf("receipt records = %d, want unchanged %d", n, receiptsBefore)
	}

	// The absent namespaceSlug remains valid: the same body without the
	// field is accepted end to end.
	recorder = fixture.routesRequest(t, http.MethodPost, path,
		validPreviewBody(t, fixture, ""), fixture.nextKey())
	if recorder.Code != http.StatusOK {
		t.Errorf("absent namespaceSlug status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
}

// TestDiffPreviewOversizedBodyHTTP proves m2 on the mounted route: a wire
// body over the 4096-byte preview bound answers the registered 413
// payload_too_large (the same mapping the single-value and bulk-upsert
// body limits use), never 400 validation_failed, and writes no idempotency
// record; a body exactly at the bound is not a 413.
func TestDiffPreviewOversizedBodyHTTP(t *testing.T) {
	fixture := newRoutesFixture(t)
	path := "/v1/applications/" + fixture.application.Slug + "/diffs:preview"

	prefix := `{"sourceEnvironmentSlug":"dev","targetEnvironmentSlug":"prod","sourceContentRevision":"0","targetContentRevision":"0","structureRevision":"0","namespaceSlug":"`
	suffix := `"}`
	oversized := prefix + strings.Repeat("a", maxPreviewBodyBytes) + suffix
	if len(oversized) <= maxPreviewBodyBytes {
		t.Fatal("test body is not oversized")
	}
	recorder := fixture.routesRequest(t, http.MethodPost, path, oversized, fixture.nextKey())
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413 (body %s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), CodePayloadTooLarge) {
		t.Errorf("oversized body code = %s, want %q", recorder.Body.String(), CodePayloadTooLarge)
	}
	if n := countRows(t, fixture, "idempotency_records"); n != 0 {
		t.Errorf("idempotency records = %d, want 0", n)
	}

	// A body exactly at the bound is NOT a 413 — it proceeds to normal
	// validation (here: 400 validation_failed for the over-long slug).
	atBound := prefix + strings.Repeat("a", maxPreviewBodyBytes-len(prefix)-len(suffix)) + suffix
	if len(atBound) != maxPreviewBodyBytes {
		t.Fatalf("at-bound body = %d bytes, want exactly %d", len(atBound), maxPreviewBodyBytes)
	}
	recorder = fixture.routesRequest(t, http.MethodPost, path, atBound, fixture.nextKey())
	if recorder.Code == http.StatusRequestEntityTooLarge {
		t.Error("at-bound body answered 413, want normal validation")
	}
}

// TestDiffPreviewLimitSpellingPayloadMismatchHTTP proves m3 on the wire:
// two same-key requests whose only difference is the limit's exact query
// spelling (?limit=007 vs ?limit=7) produce different payload hashes — the
// second is a 409 idempotency_payload_mismatch, never a silent replay —
// while an ordinary retry of the original spelling replays.
func TestDiffPreviewLimitSpellingPayloadMismatchHTTP(t *testing.T) {
	fixture := newRoutesFixture(t)
	seedPreviewDiffEnvironments(t, fixture)
	path := "/v1/applications/" + fixture.application.Slug + "/diffs:preview"
	body := validPreviewBody(t, fixture, "")
	key := fixture.nextKey()

	recorder := fixture.routesRequest(t, http.MethodPost, path+"?limit=007", body, key)
	if recorder.Code != http.StatusOK {
		t.Fatalf("first (?limit=007) status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	recorder = fixture.routesRequest(t, http.MethodPost, path+"?limit=7", body, key)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("spelling change (?limit=7) status = %d, want 409 (body %s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "idempotency_payload_mismatch") {
		t.Errorf("spelling change body = %s, want the idempotency_payload_mismatch code", recorder.Body.String())
	}
	recorder = fixture.routesRequest(t, http.MethodPost, path+"?limit=007", body, key)
	if recorder.Code != http.StatusOK {
		t.Fatalf("ordinary retry status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "idempotent-replay") {
		t.Errorf("ordinary retry body = %s, want the idempotent-replay envelope", recorder.Body.String())
	}
}

// TestDiffRouteFamilyCursorReceiptHTTP proves D-3 on the mounted routes
// both directions: a receipt-bound review cursor is rejected 400 on the
// receipt-less P4-002 route (the R-F bypass is closed), a receipt-less
// P4-002 cursor is rejected 400 on the receipt-bound review route, and the
// matching receipt-bound cursor + matching receipt is accepted 200 — while
// each family's own cursors keep working unchanged.
func TestDiffRouteFamilyCursorReceiptHTTP(t *testing.T) {
	fixture := newRoutesFixture(t)
	seedPreviewDiffEnvironments(t, fixture)
	app := fixture.application.Slug
	body := validPreviewBody(t, fixture, "")

	// Issue a preview with limit=1 so the response carries a receipt-bound
	// nextCursor.
	recorder := fixture.routesRequest(t, http.MethodPost, "/v1/applications/"+app+"/diffs:preview?limit=1", body, fixture.nextKey())
	if recorder.Code != http.StatusOK {
		t.Fatalf("preview status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	var preview struct {
		Receipt    string `json:"receipt"`
		NextCursor string `json:"nextCursor"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &preview); err != nil {
		t.Fatalf("parse preview response: %v", err)
	}
	if preview.Receipt == "" || preview.NextCursor == "" {
		t.Fatalf("preview response lacks receipt/nextCursor: %s", recorder.Body.String())
	}

	// The receipt-bound review page route.
	reviewGet := func(cursor, receiptToken string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet,
			"https://example.test/v1/applications/"+app+"/diffs:preview/values?source=dev&target=prod&limit=1&cursor="+cursor, nil)
		request.RemoteAddr = "203.0.113.10:12345"
		request.Header.Set("Authorization", "Bearer "+fixture.secret)
		if receiptToken != "" {
			request.Header.Set("X-I18N-Receipt", receiptToken)
		}
		recorder := httptest.NewRecorder()
		fixture.handler.ServeHTTP(recorder, request)
		return recorder
	}

	// Matching receipt-bound cursor + matching receipt → 200.
	if r := reviewGet(preview.NextCursor, preview.Receipt); r.Code != http.StatusOK {
		t.Errorf("matching review page status = %d, want 200 (body %s)", r.Code, r.Body.String())
	}
	// Receipt-bound cursor + a DIFFERENT well-formed receipt → 400.
	other := "r1_" + strings.Repeat("B", 43)
	if r := reviewGet(preview.NextCursor, other); r.Code != http.StatusBadRequest {
		t.Errorf("foreign-receipt review page status = %d, want 400 (body %s)", r.Code, r.Body.String())
	}

	// D-3 direction 1: the receipt-bound cursor on the receipt-less P4-002
	// route (the R-F bypass) → 400.
	p4002Path := "/v1/applications/" + app + "/diffs/values?source=dev&target=prod&limit=1"
	if r := fixture.routesRequest(t, http.MethodGet, p4002Path+"&cursor="+preview.NextCursor, "", ""); r.Code != http.StatusBadRequest {
		t.Errorf("receipt-bound cursor on P4-002 route status = %d, want 400 (body %s)", r.Code, r.Body.String())
	}

	// D-3 direction 2: a receipt-less P4-002 cursor on the review route →
	// 400; and the P4-002 route keeps its own cursor working unchanged.
	firstPage := fixture.routesRequest(t, http.MethodGet, p4002Path, "", "")
	if firstPage.Code != http.StatusOK {
		t.Fatalf("P4-002 first page status = %d (body %s)", firstPage.Code, firstPage.Body.String())
	}
	var page struct {
		NextCursor string `json:"nextCursor"`
	}
	if err := json.Unmarshal(firstPage.Body.Bytes(), &page); err != nil {
		t.Fatalf("parse P4-002 page: %v", err)
	}
	if page.NextCursor == "" {
		t.Fatal("P4-002 first page carried no cursor")
	}
	if r := reviewGet(page.NextCursor, preview.Receipt); r.Code != http.StatusBadRequest {
		t.Errorf("P4-002 cursor on review route status = %d, want 400 (body %s)", r.Code, r.Body.String())
	}
	if r := fixture.routesRequest(t, http.MethodGet, p4002Path+"&cursor="+page.NextCursor, "", ""); r.Code != http.StatusOK {
		t.Errorf("P4-002 own cursor status = %d, want 200 (body %s)", r.Code, r.Body.String())
	}
}
