package conformance

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
)

// DiffPresentationsSuite is the executable mapping for
// `make conformance SUITE=diff_presentations` (implementation plan P4-002,
// REQ DFF-002, API-001). It runs the real dual-backend HTTP presentation
// layer of internal/api/translationapi (diff.go) over the P4-001
// Service.DiffEnvironments one-snapshot diff — mounted exactly the way
// ADR-0035 sections 4-5 prescribe (the translationapi Handler's routes
// behind the reqscope Authenticator, API-key bearer credentials) — against
// the current production migrations on every selected backend leg.
//
// Per the P4-002 plan text the suite proves: the summary counts endpoint
// returns the complete change-count vocabulary; the value details paginate
// deterministically (keyset pages over the (namespace, key, locale) ASCII
// order, byte-identical across repeated sessions and backends); the key
// summaries paginate the same way; the full diff export returns the
// complete document; and ALL FOUR presentations share ONE snapshot revision
// — every response carries the same source/target revision vectors and
// change-set hash, the paginated unions equal the export, and a cursor
// presented after any bound state change is rejected 409 revision_conflict
// so pages from two database states are never mixed. It also proves the
// fail-closed both-sides authorization, the grant-independent validation
// ordering, the missing-versus-empty wire distinction (DOM-009), and the
// empty-diff presentations. It claims NO preview receipts (P4-003 scope).
func DiffPresentationsSuite() Suite {
	return Suite{
		Name: "diff_presentations",
		Cases: []Case{
			{Name: "summary_counts_match_taxonomy", Requirements: []string{"DFF-002", "API-001"}, Run: diffPresSummaryCounts},
			{Name: "value_pages_deterministic_complete", Requirements: []string{"DFF-002", "API-001"}, Run: diffPresValuePages},
			{Name: "key_pages_deterministic_complete", Requirements: []string{"DFF-002", "API-001"}, Run: diffPresKeyPages},
			{Name: "full_export_matches_taxonomy", Requirements: []string{"DFF-002", "API-001"}, Run: diffPresFullExport},
			{Name: "presentations_share_one_snapshot_revision", Requirements: []string{"DFF-002", "API-001"}, Run: diffPresOneSnapshotRevision},
			{Name: "cursor_rejects_changed_snapshot", Requirements: []string{"DFF-002", "API-001"}, Run: diffPresCursorStale},
			{Name: "cursor_binds_query_shape", Requirements: []string{"API-001"}, Run: diffPresCursorBinding},
			{Name: "authorization_requires_both_sides", Requirements: []string{"AUTH-003", "DFF-001"}, Run: diffPresAuthorization},
			{Name: "validation_grant_independent", Requirements: []string{"API-001", "DFF-001"}, Run: diffPresValidation},
			{Name: "empty_diff_presentations", Requirements: []string{"DFF-002"}, Run: diffPresEmpty},
			{Name: "missing_vs_empty_on_the_wire", Requirements: []string{"DFF-002", "DOM-009"}, Run: diffPresMissingVsEmpty},
		},
	}
}

// ---- helpers ----

// diffPresStack bundles one case's full HTTP stack: the p2_009 fixture, the
// application with the standard structure, a seeding store over the same
// leg database, the API-key secret, and the mounted handler.
type diffPresStack struct {
	fixture     *p2_009Fixture
	store       *domain.TranslationStore
	application domain.Application
	secret      string
	handler     http.Handler
}

// newDiffPresStack builds the stack with one API key holding the given
// scopes (application-scope content.read when none are given).
func newDiffPresStack(t *testing.T, ctx *Context, scopes ...domain.Scope) *diffPresStack {
	t.Helper()
	fixture := newP2_009Fixture(t, ctx)
	application := fixture.setupApp(t, "acme")
	store := domain.NewTranslationStore(ctx.DB, ctx.Backend,
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(func() (string, error) { return ctx.ULIDs.NewULIDString() }))
	if len(scopes) == 0 {
		scopes = []domain.Scope{domain.ScopeContentRead}
	}
	secret := fixture.addAPIKey(t, application, scopes...)
	handler := fixture.api(t, ctx, identity.ModeLoopbackHTTP, false)
	return &diffPresStack{fixture: fixture, store: store, application: application, secret: secret, handler: handler}
}

// seed writes one value through the seeding store.
func (s *diffPresStack) seed(t *testing.T, env, ns, key, locale, value string) {
	t.Helper()
	if _, err := s.store.PutValue(context.Background(), s.application.ID, env, ns, key, locale, value); err != nil {
		t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
	}
}

// seedKey writes one key presence through the seeding store.
func (s *diffPresStack) seedKey(t *testing.T, env, ns, key string) {
	t.Helper()
	if _, _, err := s.store.PutKey(context.Background(), s.application.ID, env, ns, key); err != nil {
		t.Fatalf("seed key %s/%s/%s: %v", env, ns, key, err)
	}
}

// seedGoldenMatrix writes the shared P4-001/P4-002 golden matrix (the same
// deterministic taxonomy fixture the diff_taxonomy suite uses) into dev and
// prod through the seeding store.
func (s *diffPresStack) seedGoldenMatrix(t *testing.T) {
	t.Helper()
	bg := context.Background()
	locales := [2]string{"en", "de"}
	for _, spec := range goldenDiffMatrix {
		if spec.devKey {
			if _, _, err := s.store.PutKey(bg, s.application.ID, "dev", spec.ns, spec.key); err != nil {
				t.Fatalf("seed key dev/%s/%s: %v", spec.ns, spec.key, err)
			}
		}
		if spec.prodKey {
			if _, _, err := s.store.PutKey(bg, s.application.ID, "prod", spec.ns, spec.key); err != nil {
				t.Fatalf("seed key prod/%s/%s: %v", spec.ns, spec.key, err)
			}
		}
		for i, locale := range locales {
			if spec.dev[i] != nil {
				if _, err := s.store.PutValue(bg, s.application.ID, "dev", spec.ns, spec.key, locale, *spec.dev[i]); err != nil {
					t.Fatalf("seed value dev/%s/%s/%s: %v", spec.ns, spec.key, locale, err)
				}
			}
			if spec.prod[i] != nil {
				if _, err := s.store.PutValue(bg, s.application.ID, "prod", spec.ns, spec.key, locale, *spec.prod[i]); err != nil {
					t.Fatalf("seed value prod/%s/%s/%s: %v", spec.ns, spec.key, locale, err)
				}
			}
		}
	}
}

// get runs one authenticated GET against a diff presentation route.
func (s *diffPresStack) get(t *testing.T, presentation, query string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/v1/applications/" + s.application.Slug + "/diffs/" + presentation + query
	return doRequest(t, s.handler, http.MethodGet, path, "", bearerAuth(s.secret))
}

// getAs runs one GET with an arbitrary Authorization header (or none).
func (s *diffPresStack) getAs(t *testing.T, presentation, query, secret string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/v1/applications/" + s.application.Slug + "/diffs/" + presentation + query
	var headers map[string]string
	if secret != "" {
		headers = bearerAuth(secret)
	}
	return doRequest(t, s.handler, http.MethodGet, path, "", headers)
}

// diffPairQuery renders the ordered-pair query string.
func diffPairQuery(source, target string) string {
	return "?source=" + source + "&target=" + target
}

// diffWireVector is the normalized wire form of one side's revision vector.
type diffWireVector struct {
	contentRevision     string
	structureRevision   string
	exportStructureHash string
}

// diffWireIdentity is the normalized snapshot identity every presentation
// response carries.
type diffWireIdentity struct {
	source diffWireVector
	target diffWireVector
	hash   string
}

// diffIdentityOf extracts and normalizes the snapshot identity of one
// presentation response document.
func diffIdentityOf(t *testing.T, doc map[string]any) diffWireIdentity {
	t.Helper()
	vector := func(name string) diffWireVector {
		raw, ok := doc[name].(map[string]any)
		if !ok {
			t.Fatalf("document %s = %v, want a revision-vector object", name, doc[name])
		}
		content, _ := raw["contentRevision"].(string)
		structure, _ := raw["structureRevision"].(string)
		hash, _ := raw["exportStructureHash"].(string)
		if content == "" || structure == "" || hash == "" {
			t.Fatalf("document %s = %v, want complete revision-vector fields", name, raw)
		}
		return diffWireVector{contentRevision: content, structureRevision: structure, exportStructureHash: hash}
	}
	hash, ok := doc["changeSetHash"].(string)
	if !ok || hash == "" {
		t.Fatalf("document changeSetHash = %v, want a non-empty string", doc["changeSetHash"])
	}
	return diffWireIdentity{source: vector("sourceVector"), target: vector("targetVector"), hash: hash}
}

// diffWireCellState decodes one side's wire cell state: null is missing, a
// string (including the empty string) is present.
func diffWireCellState(t *testing.T, raw any) domain.DiffValueState {
	t.Helper()
	if raw == nil {
		return domain.DiffValueState{Present: false}
	}
	text, ok := raw.(string)
	if !ok {
		t.Fatalf("cell state = %v (%T), want null or a string", raw, raw)
	}
	return domain.DiffValueState{Present: true, Text: text}
}

// diffWireValueDetails decodes the wire items of a value page or export
// into domain details for comparison against the golden expectations.
func diffWireValueDetails(t *testing.T, doc map[string]any, field string) []domain.DiffValueDetail {
	t.Helper()
	rawItems, ok := doc[field].([]any)
	if !ok {
		t.Fatalf("document %s = %v, want an array", field, doc[field])
	}
	details := make([]domain.DiffValueDetail, 0, len(rawItems))
	for _, raw := range rawItems {
		item, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("item = %v, want an object", raw)
		}
		namespace, _ := item["namespace"].(string)
		key, _ := item["key"].(string)
		locale, _ := item["locale"].(string)
		change, _ := item["change"].(string)
		if namespace == "" || key == "" || locale == "" || change == "" {
			t.Fatalf("item = %v, want complete identity fields", item)
		}
		details = append(details, domain.DiffValueDetail{
			NamespaceSlug: namespace,
			Key:           key,
			Locale:        locale,
			Change:        domain.DiffChange(change),
			Source:        diffWireCellState(t, item["source"]),
			Target:        diffWireCellState(t, item["target"]),
		})
	}
	return details
}

// diffWireKeySummaries decodes the wire items of a key page or export into
// domain summaries.
func diffWireKeySummaries(t *testing.T, doc map[string]any, field string) []domain.DiffKeySummary {
	t.Helper()
	rawItems, ok := doc[field].([]any)
	if !ok {
		t.Fatalf("document %s = %v, want an array", field, doc[field])
	}
	summaries := make([]domain.DiffKeySummary, 0, len(rawItems))
	for _, raw := range rawItems {
		item, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("item = %v, want an object", raw)
		}
		namespace, _ := item["namespace"].(string)
		key, _ := item["key"].(string)
		change, _ := item["change"].(string)
		if namespace == "" || key == "" || change == "" {
			t.Fatalf("item = %v, want complete identity fields", item)
		}
		count := func(name string) int {
			value, ok := item[name].(float64)
			if !ok {
				t.Fatalf("item %s = %v, want a number", name, item[name])
			}
			return int(value)
		}
		summaries = append(summaries, domain.DiffKeySummary{
			NamespaceSlug:   namespace,
			Key:             key,
			Change:          domain.DiffChange(change),
			CreatedValues:   count("createdValues"),
			ModifiedValues:  count("modifiedValues"),
			DeletedValues:   count("deletedValues"),
			MissingValues:   count("missingValues"),
			UnchangedValues: count("unchangedValues"),
		})
	}
	return summaries
}

// diffWireCounts decodes the counts object of a summary or export document.
func diffWireCounts(t *testing.T, doc map[string]any) diffCounts {
	t.Helper()
	raw, ok := doc["counts"].(map[string]any)
	if !ok {
		t.Fatalf("document counts = %v, want an object", doc["counts"])
	}
	count := func(name string) int {
		value, ok := raw[name].(float64)
		if !ok {
			t.Fatalf("counts.%s = %v, want a number", name, raw[name])
		}
		return int(value)
	}
	return diffCounts{
		createdKeys: count("createdKeys"), modifiedKeys: count("modifiedKeys"),
		deletedKeys: count("deletedKeys"), unchangedKeys: count("unchangedKeys"),
		createdValues: count("createdValues"), modifiedValues: count("modifiedValues"),
		deletedValues: count("deletedValues"), missingValues: count("missingValues"),
		unchangedValues: count("unchangedValues"),
	}
}

// diffNextCursor extracts the nextCursor of one page document ("" when the
// wire value is null).
func diffNextCursor(t *testing.T, doc map[string]any) string {
	t.Helper()
	raw, present := doc["nextCursor"]
	if !present || raw == nil {
		return ""
	}
	cursor, ok := raw.(string)
	if !ok {
		t.Fatalf("nextCursor = %v, want null or a string", raw)
	}
	return cursor
}

// diffWireStringList decodes a wire string array field.
func diffWireStringList(t *testing.T, doc map[string]any, field string) []string {
	t.Helper()
	raw, ok := doc[field].([]any)
	if !ok {
		t.Fatalf("document %s = %v, want an array", field, doc[field])
	}
	list := make([]string, 0, len(raw))
	for _, item := range raw {
		text, ok := item.(string)
		if !ok {
			t.Fatalf("document %s item = %v, want a string", field, item)
		}
		list = append(list, text)
	}
	return list
}

// collectPresValuePages walks one complete HTTP value-pagination session
// and returns every detail in order, the per-page raw documents, and the
// identity every page carried.
func (s *diffPresStack) collectPresValuePages(t *testing.T, limit int) ([]domain.DiffValueDetail, []map[string]any, diffWireIdentity) {
	t.Helper()
	var all []domain.DiffValueDetail
	var pages []map[string]any
	var sessionIdentity diffWireIdentity
	cursor := ""
	for pageIndex := 0; ; pageIndex++ {
		query := diffPairQuery("dev", "prod") + "&limit=" + strconv.Itoa(limit)
		if cursor != "" {
			query += "&cursor=" + cursor
		}
		recorder := s.get(t, "values", query)
		if recorder.Code != http.StatusOK {
			t.Fatalf("values page %d status = %d (body %s)", pageIndex, recorder.Code, recorder.Body.String())
		}
		doc := decodeCanonical(t, recorder)
		if doc["kind"] != "diff-value-page" {
			t.Fatalf("values page %d kind = %v, want diff-value-page", pageIndex, doc["kind"])
		}
		pageIdentity := diffIdentityOf(t, doc)
		if pageIndex == 0 {
			sessionIdentity = pageIdentity
		} else if pageIdentity != sessionIdentity {
			t.Fatalf("values page %d identity %+v differs from page 0 %+v; pages must share one snapshot", pageIndex, pageIdentity, sessionIdentity)
		}
		details := diffWireValueDetails(t, doc, "items")
		if len(details) > limit {
			t.Fatalf("values page %d carries %d details, limit %d", pageIndex, len(details), limit)
		}
		all = append(all, details...)
		pages = append(pages, doc)
		cursor = diffNextCursor(t, doc)
		if cursor == "" {
			return all, pages, sessionIdentity
		}
		if pageIndex > 64 {
			t.Fatal("values pagination did not terminate after 64 pages")
		}
	}
}

// collectPresKeyPages walks one complete HTTP key-pagination session.
func (s *diffPresStack) collectPresKeyPages(t *testing.T, limit int) ([]domain.DiffKeySummary, []map[string]any, diffWireIdentity) {
	t.Helper()
	var all []domain.DiffKeySummary
	var pages []map[string]any
	var sessionIdentity diffWireIdentity
	cursor := ""
	for pageIndex := 0; ; pageIndex++ {
		query := diffPairQuery("dev", "prod") + "&limit=" + strconv.Itoa(limit)
		if cursor != "" {
			query += "&cursor=" + cursor
		}
		recorder := s.get(t, "keys", query)
		if recorder.Code != http.StatusOK {
			t.Fatalf("keys page %d status = %d (body %s)", pageIndex, recorder.Code, recorder.Body.String())
		}
		doc := decodeCanonical(t, recorder)
		if doc["kind"] != "diff-key-page" {
			t.Fatalf("keys page %d kind = %v, want diff-key-page", pageIndex, doc["kind"])
		}
		pageIdentity := diffIdentityOf(t, doc)
		if pageIndex == 0 {
			sessionIdentity = pageIdentity
		} else if pageIdentity != sessionIdentity {
			t.Fatalf("keys page %d identity %+v differs from page 0 %+v; pages must share one snapshot", pageIndex, pageIdentity, sessionIdentity)
		}
		all = append(all, diffWireKeySummaries(t, doc, "items")...)
		pages = append(pages, doc)
		cursor = diffNextCursor(t, doc)
		if cursor == "" {
			return all, pages, sessionIdentity
		}
		if pageIndex > 64 {
			t.Fatal("keys pagination did not terminate after 64 pages")
		}
	}
}

// ---- cases ----

// diffPresSummaryCounts proves the summary endpoint returns the complete
// change-count vocabulary of the golden matrix under a snapshot identity
// that matches independent revision reads and the pinned P4-001 change-set
// hash.
func diffPresSummaryCounts(t *testing.T, ctx *Context) {
	stack := newDiffPresStack(t, ctx)
	stack.seedGoldenMatrix(t)

	recorder := stack.get(t, "summary", diffPairQuery("dev", "prod"))
	if recorder.Code != http.StatusOK {
		t.Fatalf("summary status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	doc := decodeCanonical(t, recorder)
	if doc["schemaVersion"] != float64(1) || doc["kind"] != "diff-summary" {
		t.Errorf("summary envelope = schemaVersion %v kind %v", doc["schemaVersion"], doc["kind"])
	}
	if doc["application"] != "acme" || doc["source"] != "dev" || doc["target"] != "prod" {
		t.Errorf("summary identity = %v %v -> %v", doc["application"], doc["source"], doc["target"])
	}
	if got := diffWireStringList(t, doc, "locales"); !reflect.DeepEqual(got, []string{"en", "de"}) {
		t.Errorf("locales = %v, want [en de]", got)
	}
	if got := diffWireStringList(t, doc, "namespaces"); !reflect.DeepEqual(got, []string{"admin", "app"}) {
		t.Errorf("namespaces = %v, want [admin app]", got)
	}
	want := goldenDiffExpectedCounts()
	if got := diffWireCounts(t, doc); got != want {
		t.Errorf("summary counts = %+v, want %+v", got, want)
	}

	// The snapshot identity matches independent revision reads and the
	// pinned P4-001 golden change-set hash (the same matrix, the same
	// deterministic hash — the HTTP layer adds no derived data).
	snapshotIdentity := diffIdentityOf(t, doc)
	bg := context.Background()
	devRevision, err := stack.store.EnvironmentContentRevision(bg, stack.application.ID, "dev")
	if err != nil {
		t.Fatalf("EnvironmentContentRevision(dev): %v", err)
	}
	prodRevision, err := stack.store.EnvironmentContentRevision(bg, stack.application.ID, "prod")
	if err != nil {
		t.Fatalf("EnvironmentContentRevision(prod): %v", err)
	}
	if snapshotIdentity.source.contentRevision != strconv.FormatInt(devRevision, 10) {
		t.Errorf("source content revision = %q, want %d", snapshotIdentity.source.contentRevision, devRevision)
	}
	if snapshotIdentity.target.contentRevision != strconv.FormatInt(prodRevision, 10) {
		t.Errorf("target content revision = %q, want %d", snapshotIdentity.target.contentRevision, prodRevision)
	}
	if snapshotIdentity.source.structureRevision != snapshotIdentity.target.structureRevision {
		t.Errorf("structure revisions differ: %q vs %q", snapshotIdentity.source.structureRevision, snapshotIdentity.target.structureRevision)
	}
	if snapshotIdentity.source.exportStructureHash != snapshotIdentity.target.exportStructureHash {
		t.Errorf("export structure hashes differ: %q vs %q", snapshotIdentity.source.exportStructureHash, snapshotIdentity.target.exportStructureHash)
	}
	if snapshotIdentity.hash != goldenDiffChangeSetHash {
		t.Errorf("changeSetHash = %q, want the pinned golden %q", snapshotIdentity.hash, goldenDiffChangeSetHash)
	}
}

// diffPresValuePages proves the value details paginate deterministically:
// a limit-3 session over the golden matrix yields all ten details exactly
// once in the documented (namespace, key, locale) ASCII order across four
// pages, every page carries one identical snapshot identity, the last page
// has a null nextCursor, and a repeated session produces byte-identical
// pages and cursors.
func diffPresValuePages(t *testing.T, ctx *Context) {
	stack := newDiffPresStack(t, ctx)
	stack.seedGoldenMatrix(t)

	details, pages, sessionIdentity := stack.collectPresValuePages(t, 3)
	if !reflect.DeepEqual(details, goldenDiffExpectedDetails()) {
		t.Errorf("paginated details mismatch:\n got: %v\nwant: %v", details, goldenDiffExpectedDetails())
	}
	if len(pages) != 4 {
		t.Fatalf("pages = %d, want 4 (3+3+3+1)", len(pages))
	}
	for i, doc := range pages[:len(pages)-1] {
		if diffNextCursor(t, doc) == "" {
			t.Errorf("page %d nextCursor is null before the last page", i)
		}
	}
	if cursor := diffNextCursor(t, pages[len(pages)-1]); cursor != "" {
		t.Errorf("last page nextCursor = %q, want null", cursor)
	}

	// A repeated session is byte-identical: same pages, same cursors, same
	// identity (deterministic pagination on both backends).
	againDetails, againPages, againIdentity := stack.collectPresValuePages(t, 3)
	if !reflect.DeepEqual(againDetails, details) || againIdentity != sessionIdentity {
		t.Errorf("repeated session differs:\n first: %v %+v\nagain: %v %+v", details, sessionIdentity, againDetails, againIdentity)
	}
	if len(againPages) != len(pages) {
		t.Fatalf("repeated session produced %d pages, want %d", len(againPages), len(pages))
	}
	for i := range pages {
		if diffNextCursor(t, againPages[i]) != diffNextCursor(t, pages[i]) {
			t.Errorf("page %d cursor differs across sessions: %q vs %q",
				i, diffNextCursor(t, againPages[i]), diffNextCursor(t, pages[i]))
		}
	}

	// A single large page returns everything with a null cursor.
	recorder := stack.get(t, "values", diffPairQuery("dev", "prod")+"&limit=1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("unpaged values status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	doc := decodeCanonical(t, recorder)
	if got := diffWireValueDetails(t, doc, "items"); !reflect.DeepEqual(got, goldenDiffExpectedDetails()) {
		t.Errorf("unpaged details mismatch:\n got: %v", got)
	}
	if cursor := diffNextCursor(t, doc); cursor != "" {
		t.Errorf("unpaged nextCursor = %q, want null", cursor)
	}
}

// diffPresKeyPages proves the key summaries paginate deterministically over
// the same golden matrix: a limit-5 session yields all thirteen summaries
// exactly once in (namespace, key) ASCII order across three pages under one
// snapshot identity.
func diffPresKeyPages(t *testing.T, ctx *Context) {
	stack := newDiffPresStack(t, ctx)
	stack.seedGoldenMatrix(t)

	summaries, pages, _ := stack.collectPresKeyPages(t, 5)
	if !reflect.DeepEqual(summaries, goldenDiffExpectedKeys()) {
		t.Errorf("paginated key summaries mismatch:\n got: %v\nwant: %v", summaries, goldenDiffExpectedKeys())
	}
	if len(pages) != 3 {
		t.Fatalf("pages = %d, want 3 (5+5+3)", len(pages))
	}
	if cursor := diffNextCursor(t, pages[len(pages)-1]); cursor != "" {
		t.Errorf("last page nextCursor = %q, want null", cursor)
	}

	// A repeated session is byte-identical.
	again, againPages, _ := stack.collectPresKeyPages(t, 5)
	if !reflect.DeepEqual(again, summaries) || len(againPages) != len(pages) {
		t.Errorf("repeated key session differs")
	}
	for i := range pages {
		if diffNextCursor(t, againPages[i]) != diffNextCursor(t, pages[i]) {
			t.Errorf("key page %d cursor differs across sessions", i)
		}
	}
}

// diffPresFullExport proves the full diff export returns the complete
// document of the golden matrix — every value detail, every key summary,
// the aggregate counts, the structure dimensions — under the pinned golden
// change-set hash.
func diffPresFullExport(t *testing.T, ctx *Context) {
	stack := newDiffPresStack(t, ctx)
	stack.seedGoldenMatrix(t)

	recorder := stack.get(t, "export", diffPairQuery("dev", "prod"))
	if recorder.Code != http.StatusOK {
		t.Fatalf("export status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	doc := decodeCanonical(t, recorder)
	if doc["schemaVersion"] != float64(1) || doc["kind"] != "diff-export" {
		t.Errorf("export envelope = schemaVersion %v kind %v", doc["schemaVersion"], doc["kind"])
	}
	if doc["application"] != "acme" || doc["source"] != "dev" || doc["target"] != "prod" {
		t.Errorf("export identity = %v %v -> %v", doc["application"], doc["source"], doc["target"])
	}
	if got := diffWireStringList(t, doc, "locales"); !reflect.DeepEqual(got, []string{"en", "de"}) {
		t.Errorf("locales = %v, want [en de]", got)
	}
	if got := diffWireStringList(t, doc, "namespaces"); !reflect.DeepEqual(got, []string{"admin", "app"}) {
		t.Errorf("namespaces = %v, want [admin app]", got)
	}
	if got := diffWireValueDetails(t, doc, "values"); !reflect.DeepEqual(got, goldenDiffExpectedDetails()) {
		t.Errorf("export values mismatch:\n got: %v\nwant: %v", got, goldenDiffExpectedDetails())
	}
	if got := diffWireKeySummaries(t, doc, "keys"); !reflect.DeepEqual(got, goldenDiffExpectedKeys()) {
		t.Errorf("export keys mismatch:\n got: %v\nwant: %v", got, goldenDiffExpectedKeys())
	}
	if got := diffWireCounts(t, doc); got != goldenDiffExpectedCounts() {
		t.Errorf("export counts = %+v, want %+v", got, goldenDiffExpectedCounts())
	}
	if exportIdentity := diffIdentityOf(t, doc); exportIdentity.hash != goldenDiffChangeSetHash {
		t.Errorf("export changeSetHash = %q, want the pinned golden %q", exportIdentity.hash, goldenDiffChangeSetHash)
	}
}

// diffPresOneSnapshotRevision is the core P4-002 done-when evidence: the
// summary, every value page, every key page, and the full export of one
// unchanged state all carry the SAME snapshot revision identity (source and
// target vectors plus change-set hash), the paginated unions equal the
// export's complete lists, and the summary counts equal the export counts.
func diffPresOneSnapshotRevision(t *testing.T, ctx *Context) {
	stack := newDiffPresStack(t, ctx)
	stack.seedGoldenMatrix(t)

	summaryRecorder := stack.get(t, "summary", diffPairQuery("dev", "prod"))
	if summaryRecorder.Code != http.StatusOK {
		t.Fatalf("summary status = %d", summaryRecorder.Code)
	}
	summaryDoc := decodeCanonical(t, summaryRecorder)
	summaryIdentity := diffIdentityOf(t, summaryDoc)

	valueDetails, _, valuesIdentity := stack.collectPresValuePages(t, 3)
	keySummaries, _, keysIdentity := stack.collectPresKeyPages(t, 5)

	exportRecorder := stack.get(t, "export", diffPairQuery("dev", "prod"))
	if exportRecorder.Code != http.StatusOK {
		t.Fatalf("export status = %d", exportRecorder.Code)
	}
	exportDoc := decodeCanonical(t, exportRecorder)
	exportIdentity := diffIdentityOf(t, exportDoc)

	// One snapshot revision across all four presentations.
	for name, presentationIdentity := range map[string]diffWireIdentity{
		"values": valuesIdentity, "keys": keysIdentity, "export": exportIdentity,
	} {
		if presentationIdentity != summaryIdentity {
			t.Errorf("%s identity %+v differs from summary identity %+v; presentations must share one snapshot revision",
				name, presentationIdentity, summaryIdentity)
		}
	}

	// The paginated unions equal the export's complete lists.
	if got := diffWireValueDetails(t, exportDoc, "values"); !reflect.DeepEqual(valueDetails, got) {
		t.Errorf("paginated value union differs from export values:\n pages: %v\nexport: %v", valueDetails, got)
	}
	if got := diffWireKeySummaries(t, exportDoc, "keys"); !reflect.DeepEqual(keySummaries, got) {
		t.Errorf("paginated key union differs from export keys:\n pages: %v\nexport: %v", keySummaries, got)
	}

	// The summary counts equal the export counts.
	if got, want := diffWireCounts(t, summaryDoc), diffWireCounts(t, exportDoc); got != want {
		t.Errorf("summary counts %+v differ from export counts %+v", got, want)
	}
}

// diffPresCursorStale proves the one-snapshot guarantee across requests at
// the HTTP layer: a cursor presented after any bound state change is
// rejected 409 revision_conflict — a taxonomy-changing write, and a write
// pair that restores the original taxonomy while advancing the content
// revision (proving the revision vectors are bound alongside the change-set
// hash) — and a fresh first page succeeds against the new state.
func diffPresCursorStale(t *testing.T, ctx *Context) {
	stack := newDiffPresStack(t, ctx)
	stack.seedGoldenMatrix(t)

	firstRecorder := stack.get(t, "values", diffPairQuery("dev", "prod")+"&limit=3")
	if firstRecorder.Code != http.StatusOK {
		t.Fatalf("first page status = %d (body %s)", firstRecorder.Code, firstRecorder.Body.String())
	}
	firstDoc := decodeCanonical(t, firstRecorder)
	staleCursor := diffNextCursor(t, firstDoc)
	if staleCursor == "" {
		t.Fatal("first page carried no cursor")
	}
	originalIdentity := diffIdentityOf(t, firstDoc)

	// A taxonomy-changing write invalidates the cursor.
	stack.seed(t, "dev", "app", "created-key", "en", "Hello-updated")
	staleRecorder := stack.get(t, "values", diffPairQuery("dev", "prod")+"&limit=3&cursor="+staleCursor)
	requireAPIError(t, staleRecorder, http.StatusConflict, "revision_conflict")

	// A fresh first page succeeds against the new state with a new identity.
	freshRecorder := stack.get(t, "values", diffPairQuery("dev", "prod")+"&limit=3")
	if freshRecorder.Code != http.StatusOK {
		t.Fatalf("fresh page status = %d (body %s)", freshRecorder.Code, freshRecorder.Body.String())
	}
	freshIdentity := diffIdentityOf(t, decodeCanonical(t, freshRecorder))
	if freshIdentity == originalIdentity {
		t.Errorf("fresh identity %+v equals the pre-write identity %+v", freshIdentity, originalIdentity)
	}

	// A write pair that restores the original taxonomy still invalidates:
	// the content revision advanced and the vectors are bound alongside the
	// change-set hash.
	stack.seed(t, "dev", "app", "created-key", "en", "flip")
	stack.seed(t, "dev", "app", "created-key", "en", "Hello-updated")
	restoredRecorder := stack.get(t, "export", diffPairQuery("dev", "prod"))
	if restoredRecorder.Code != http.StatusOK {
		t.Fatalf("export status = %d", restoredRecorder.Code)
	}
	restoredIdentity := diffIdentityOf(t, decodeCanonical(t, restoredRecorder))
	if restoredIdentity.hash != freshIdentity.hash {
		t.Fatalf("test setup error: taxonomy hash changed across the write pair (%q vs %q)",
			restoredIdentity.hash, freshIdentity.hash)
	}
	if restoredIdentity.source == freshIdentity.source {
		t.Fatal("test setup error: source vector did not advance across the write pair")
	}
	// The cursor minted before the write pair is still stale even though
	// the taxonomy hash matches again.
	prePairRecorder := stack.get(t, "values", diffPairQuery("dev", "prod")+"&limit=3")
	prePairCursor := diffNextCursor(t, decodeCanonical(t, prePairRecorder))
	stack.seed(t, "dev", "app", "created-key", "en", "flip-again")
	stack.seed(t, "dev", "app", "created-key", "en", "Hello-updated")
	stillStale := stack.get(t, "values", diffPairQuery("dev", "prod")+"&limit=3&cursor="+prePairCursor)
	requireAPIError(t, stillStale, http.StatusConflict, "revision_conflict")

	// The same binding applies to the key pages.
	keyRecorder := stack.get(t, "keys", diffPairQuery("dev", "prod")+"&limit=5")
	keyCursor := diffNextCursor(t, decodeCanonical(t, keyRecorder))
	if keyCursor == "" {
		t.Fatal("key page carried no cursor")
	}
	stack.seed(t, "prod", "app", "deleted-key", "en", "Bye-updated")
	staleKeys := stack.get(t, "keys", diffPairQuery("dev", "prod")+"&limit=5&cursor="+keyCursor)
	requireAPIError(t, staleKeys, http.StatusConflict, "revision_conflict")
}

// diffPresCursorBinding proves the cursor's query-identity binding at the
// HTTP layer: a cursor presented against a different presentation kind,
// ordered pair, or application — or a malformed cursor — is a 400
// validation_failed for the authorized caller and the stranger alike (grant-
// independent), while a stranger presenting a REAL cursor passes validation
// and reaches the gate (403), proving the 400s come from cursor validation.
func diffPresCursorBinding(t *testing.T, ctx *Context) {
	stack := newDiffPresStack(t, ctx)
	stack.seedGoldenMatrix(t)
	strangerSecret := stack.fixture.addAPIKey(t, stack.application)

	pageRecorder := stack.get(t, "values", diffPairQuery("dev", "prod")+"&limit=3")
	if pageRecorder.Code != http.StatusOK {
		t.Fatalf("page status = %d", pageRecorder.Code)
	}
	cursor := diffNextCursor(t, decodeCanonical(t, pageRecorder))
	if cursor == "" {
		t.Fatal("no cursor minted")
	}

	badRequests := []struct{ presentation, query string }{
		{"keys", diffPairQuery("dev", "prod") + "&limit=3&cursor=" + cursor},   // kind mismatch
		{"values", diffPairQuery("prod", "dev") + "&limit=3&cursor=" + cursor}, // pair swap
		{"values", diffPairQuery("dev", "prod") + "&limit=3&cursor=!!!"},       // malformed
		{"values", diffPairQuery("dev", "prod") + "&limit=3&cursor=aGVsbG8"},   // not a cursor
	}
	for _, bad := range badRequests {
		authorized := stack.get(t, bad.presentation, bad.query)
		authorizedEnvelope := requireAPIError(t, authorized, http.StatusBadRequest, "validation_failed")
		stranger := stack.getAs(t, bad.presentation, bad.query, strangerSecret)
		strangerEnvelope := requireAPIError(t, stranger, http.StatusBadRequest, "validation_failed")
		if authorizedEnvelope.Error.Message != strangerEnvelope.Error.Message {
			t.Errorf("%s%s: authorized message %q differs from stranger message %q; the 400 must be grant-independent",
				bad.presentation, bad.query, authorizedEnvelope.Error.Message, strangerEnvelope.Error.Message)
		}
	}

	// A cursor minted for one application presented against another
	// application's route is rejected by the query binding before
	// resolution (the other application need not exist).
	otherPath := "/v1/applications/other/diffs/values" + diffPairQuery("dev", "prod") + "&limit=3&cursor=" + cursor
	otherRecorder := doRequest(t, stack.handler, http.MethodGet, otherPath, "", bearerAuth(stack.secret))
	requireAPIError(t, otherRecorder, http.StatusBadRequest, "validation_failed")

	// A stranger presenting the REAL cursor against the same query passes
	// validation and reaches the authorization gate (403).
	strangerReal := stack.getAs(t, "values", diffPairQuery("dev", "prod")+"&limit=3&cursor="+cursor, strangerSecret)
	requireAPIError(t, strangerReal, http.StatusForbidden, "permission_denied")
}

// diffPresAuthorization proves the fail-closed both-sides authorization on
// all four endpoints: application-scope read or both environment grants
// succeed; a one-sided environment grant, a write-only grant, namespace-
// scoped grants, or no grants are denied 403; no credentials answer 401;
// and an unknown environment classifies 404 for an authorized caller.
func diffPresAuthorization(t *testing.T, ctx *Context) {
	stack := newDiffPresStack(t, ctx)
	stack.seedGoldenMatrix(t)
	app := stack.application

	presentations := []string{"summary", "values", "keys", "export"}
	query := diffPairQuery("dev", "prod")

	// Application-scope read: every presentation succeeds.
	for _, presentation := range presentations {
		recorder := stack.get(t, presentation, query)
		if recorder.Code != http.StatusOK {
			t.Errorf("application-read %s status = %d, want 200 (body %s)", presentation, recorder.Code, recorder.Body.String())
		}
	}

	newKey := func(scopes ...domain.Scope) string {
		return stack.fixture.addAPIKey(t, app, scopes...)
	}
	assertAll := func(secret string, wantStatus int, wantCode string) {
		t.Helper()
		for _, presentation := range presentations {
			recorder := stack.getAs(t, presentation, query, secret)
			if wantStatus == http.StatusOK {
				if recorder.Code != http.StatusOK {
					t.Errorf("%s status = %d, want 200 (body %s)", presentation, recorder.Code, recorder.Body.String())
				}
				continue
			}
			requireAPIError(t, recorder, wantStatus, wantCode)
		}
	}

	// One-sided environment grants: denied in both directions.
	devOnly := newKey(domain.Scope("env:dev:content.read"))
	assertAll(devOnly, http.StatusForbidden, "permission_denied")
	prodOnly := newKey(domain.Scope("env:prod:content.read"))
	assertAll(prodOnly, http.StatusForbidden, "permission_denied")

	// Both environment grants: succeeds.
	bothEnvs := newKey(domain.Scope("env:dev:content.read"), domain.Scope("env:prod:content.read"))
	assertAll(bothEnvs, http.StatusOK, "")

	// Write-only: read is not implied by write.
	writeOnly := newKey(domain.ScopeContentWrite)
	assertAll(writeOnly, http.StatusForbidden, "permission_denied")

	// Namespace-scoped grants never satisfy a whole-environment requirement.
	nsReader := newKey(
		domain.Scope("ns:dev:app:content.read"), domain.Scope("ns:dev:admin:content.read"),
		domain.Scope("ns:prod:app:content.read"), domain.Scope("ns:prod:admin:content.read"),
	)
	assertAll(nsReader, http.StatusForbidden, "permission_denied")

	// No grants at all: denied.
	stranger := newKey()
	assertAll(stranger, http.StatusForbidden, "permission_denied")

	// No credentials: 401 authentication_required.
	for _, presentation := range presentations {
		recorder := stack.getAs(t, presentation, query, "")
		requireAPIError(t, recorder, http.StatusUnauthorized, "authentication_required")
	}

	// An unknown environment classifies 404 for an authorized caller (the
	// source is proven first), and an unknown application 404s at
	// resolution.
	unknownEnv := stack.get(t, "summary", diffPairQuery("missing", "prod"))
	requireAPIError(t, unknownEnv, http.StatusNotFound, "resource_not_found")
	unknownApp := doRequest(t, stack.handler, http.MethodGet,
		"/v1/applications/missing/diffs/summary"+diffPairQuery("dev", "prod"), "", bearerAuth(stack.secret))
	requireAPIError(t, unknownApp, http.StatusNotFound, "resource_not_found")
}

// diffPresValidation proves the grant-independent validation ordering: every
// malformed query — missing/identical/invalid pair members, unknown or
// repeated or empty parameters, bad limits, out-of-place pagination
// parameters on the unpaged routes — answers the identical 400
// validation_failed for the authorized caller and a stranger, while a
// well-formed query from the stranger reaches the gate (403).
func diffPresValidation(t *testing.T, ctx *Context) {
	stack := newDiffPresStack(t, ctx)
	stack.seedGoldenMatrix(t)
	strangerSecret := stack.fixture.addAPIKey(t, stack.application)

	malformed := []struct{ presentation, query string }{
		{"summary", "?target=prod"},                                 // missing source
		{"summary", "?source=dev"},                                  // missing target
		{"summary", diffPairQuery("dev", "dev")},                    // identical pair (DFF-001)
		{"summary", diffPairQuery("Dev", "prod")},                   // invalid slug
		{"summary", diffPairQuery("dev", "prod") + "&bogus=1"},      // unknown parameter
		{"summary", "?source=dev&source=prod&target=prod"},          // repeated singleton
		{"summary", "?source=&target=prod"},                         // present-but-empty
		{"summary", diffPairQuery("dev", "prod") + "&limit=3"},      // limit on an unpaged route
		{"summary", diffPairQuery("dev", "prod") + "&cursor=x"},     // cursor on an unpaged route
		{"export", diffPairQuery("dev", "dev")},                     // identical pair on export
		{"values", diffPairQuery("dev", "prod") + "&limit=abc"},     // unparseable limit
		{"values", diffPairQuery("dev", "prod") + "&limit=-1"},      // negative limit
		{"values", diffPairQuery("dev", "prod") + "&limit=1001"},    // over-max limit
		{"values", diffPairQuery("dev", "prod") + "&limit="},        // empty limit
		{"values", diffPairQuery("dev", "prod") + "&cursor="},       // empty cursor
		{"keys", diffPairQuery("dev", "prod") + "&limit=2&limit=3"}, // repeated limit
		{"keys", "?source=dev"},                                     // missing target on keys
	}
	for _, bad := range malformed {
		authorized := stack.get(t, bad.presentation, bad.query)
		authorizedEnvelope := requireAPIError(t, authorized, http.StatusBadRequest, "validation_failed")
		stranger := stack.getAs(t, bad.presentation, bad.query, strangerSecret)
		strangerEnvelope := requireAPIError(t, stranger, http.StatusBadRequest, "validation_failed")
		if authorizedEnvelope.Error.Message != strangerEnvelope.Error.Message {
			t.Errorf("%s%s: authorized message %q differs from stranger message %q; the 400 must be grant-independent",
				bad.presentation, bad.query, authorizedEnvelope.Error.Message, strangerEnvelope.Error.Message)
		}
	}

	// A request body on a read route is rejected grant-independently too.
	bodyRecorder := doRequest(t, stack.handler, http.MethodGet,
		"/v1/applications/acme/diffs/summary"+diffPairQuery("dev", "prod"), "{}", bearerAuth(stack.secret))
	requireAPIError(t, bodyRecorder, http.StatusBadRequest, "validation_failed")

	// A well-formed query from the stranger reaches the gate (403), proving
	// the 400s above are validation ordering, not a blanket rejection.
	wellFormed := stack.getAs(t, "summary", diffPairQuery("dev", "prod"), strangerSecret)
	requireAPIError(t, wellFormed, http.StatusForbidden, "permission_denied")
}

// diffPresEmpty proves the four presentations of two never-written
// environments: zero counts, empty item arrays, null cursors, content
// revision "0" on both sides, and one shared identity across all four.
func diffPresEmpty(t *testing.T, ctx *Context) {
	stack := newDiffPresStack(t, ctx)

	summaryRecorder := stack.get(t, "summary", diffPairQuery("dev", "prod"))
	if summaryRecorder.Code != http.StatusOK {
		t.Fatalf("summary status = %d (body %s)", summaryRecorder.Code, summaryRecorder.Body.String())
	}
	summaryDoc := decodeCanonical(t, summaryRecorder)
	if got := diffWireCounts(t, summaryDoc); got != (diffCounts{}) {
		t.Errorf("empty summary counts = %+v, want all zero", got)
	}
	summaryIdentity := diffIdentityOf(t, summaryDoc)
	if summaryIdentity.source.contentRevision != "0" || summaryIdentity.target.contentRevision != "0" {
		t.Errorf("empty content revisions = %q/%q, want 0/0",
			summaryIdentity.source.contentRevision, summaryIdentity.target.contentRevision)
	}

	valuesRecorder := stack.get(t, "values", diffPairQuery("dev", "prod"))
	if valuesRecorder.Code != http.StatusOK {
		t.Fatalf("values status = %d", valuesRecorder.Code)
	}
	valuesDoc := decodeCanonical(t, valuesRecorder)
	if got := diffWireValueDetails(t, valuesDoc, "items"); len(got) != 0 {
		t.Errorf("empty values items = %v", got)
	}
	if cursor := diffNextCursor(t, valuesDoc); cursor != "" {
		t.Errorf("empty values nextCursor = %q, want null", cursor)
	}
	if valuesIdentity := diffIdentityOf(t, valuesDoc); valuesIdentity != summaryIdentity {
		t.Errorf("empty values identity %+v differs from summary %+v", valuesIdentity, summaryIdentity)
	}

	keysRecorder := stack.get(t, "keys", diffPairQuery("dev", "prod"))
	if keysRecorder.Code != http.StatusOK {
		t.Fatalf("keys status = %d", keysRecorder.Code)
	}
	keysDoc := decodeCanonical(t, keysRecorder)
	if got := diffWireKeySummaries(t, keysDoc, "items"); len(got) != 0 {
		t.Errorf("empty keys items = %v", got)
	}
	if cursor := diffNextCursor(t, keysDoc); cursor != "" {
		t.Errorf("empty keys nextCursor = %q, want null", cursor)
	}

	exportRecorder := stack.get(t, "export", diffPairQuery("dev", "prod"))
	if exportRecorder.Code != http.StatusOK {
		t.Fatalf("export status = %d", exportRecorder.Code)
	}
	exportDoc := decodeCanonical(t, exportRecorder)
	if got := diffWireValueDetails(t, exportDoc, "values"); len(got) != 0 {
		t.Errorf("empty export values = %v", got)
	}
	if got := diffWireKeySummaries(t, exportDoc, "keys"); len(got) != 0 {
		t.Errorf("empty export keys = %v", got)
	}
	if got := diffWireCounts(t, exportDoc); got != (diffCounts{}) {
		t.Errorf("empty export counts = %+v, want all zero", got)
	}
	if exportIdentity := diffIdentityOf(t, exportDoc); exportIdentity != summaryIdentity {
		t.Errorf("empty export identity %+v differs from summary %+v", exportIdentity, summaryIdentity)
	}
}

// diffPresMissingVsEmpty proves the DOM-009 wire distinction inside the
// presentations: a present empty string encodes as "" and a missing value
// encodes as null, so source-empty versus target-missing is a creation with
// source "" and target null, and source-missing versus target-empty is a
// deletion with source null and target "" — never conflated, on the pages
// and in the export alike.
func diffPresMissingVsEmpty(t *testing.T, ctx *Context) {
	stack := newDiffPresStack(t, ctx)

	// empty-miss: dev has a present empty string, prod has the key with a
	// missing cell → a creation (null → "").
	stack.seed(t, "dev", "app", "empty-miss", "en", "")
	stack.seedKey(t, "dev", "app", "empty-miss")
	stack.seedKey(t, "prod", "app", "empty-miss")
	// miss-empty: dev has the key with a missing cell, prod has a present
	// empty string → a deletion ("" → null).
	stack.seed(t, "prod", "app", "miss-empty", "en", "")
	stack.seedKey(t, "dev", "app", "miss-empty")
	stack.seedKey(t, "prod", "app", "miss-empty")

	// The de locale is missing on both sides for both keys: no detail, and
	// the keys stay modified (each carries one delta).
	recorder := stack.get(t, "values", diffPairQuery("dev", "prod")+"&limit=100")
	if recorder.Code != http.StatusOK {
		t.Fatalf("values status = %d (body %s)", recorder.Code, recorder.Body.String())
	}
	doc := decodeCanonical(t, recorder)
	details := diffWireValueDetails(t, doc, "items")
	want := []domain.DiffValueDetail{
		{NamespaceSlug: "app", Key: "empty-miss", Locale: "en", Change: domain.DiffCreated,
			Source: domain.DiffValueState{Present: true, Text: ""}, Target: domain.DiffValueState{Present: false}},
		{NamespaceSlug: "app", Key: "miss-empty", Locale: "en", Change: domain.DiffDeleted,
			Source: domain.DiffValueState{Present: false}, Target: domain.DiffValueState{Present: true, Text: ""}},
	}
	if !reflect.DeepEqual(details, want) {
		t.Errorf("missing/empty details mismatch:\n got: %v\nwant: %v", details, want)
	}

	// The raw wire forms pin the distinction: the created detail carries
	// source "" (a string) and target null; the deleted detail carries
	// source null and target "".
	rawItems, ok := doc["items"].([]any)
	if !ok || len(rawItems) != 2 {
		t.Fatalf("items = %v, want two entries", doc["items"])
	}
	created := rawItems[0].(map[string]any)
	if created["source"] != "" || created["target"] != nil {
		t.Errorf("created wire states = source %v target %v, want \"\" and null", created["source"], created["target"])
	}
	deleted := rawItems[1].(map[string]any)
	if deleted["source"] != nil || deleted["target"] != "" {
		t.Errorf("deleted wire states = source %v target %v, want null and \"\"", deleted["source"], deleted["target"])
	}

	// The export encodes the same states identically.
	exportRecorder := stack.get(t, "export", diffPairQuery("dev", "prod"))
	if exportRecorder.Code != http.StatusOK {
		t.Fatalf("export status = %d", exportRecorder.Code)
	}
	exportDoc := decodeCanonical(t, exportRecorder)
	if got := diffWireValueDetails(t, exportDoc, "values"); !reflect.DeepEqual(got, want) {
		t.Errorf("export missing/empty details mismatch:\n got: %v\nwant: %v", got, want)
	}

	// The key summaries roll the cells up: both keys are modified with one
	// delta each; empty-miss counts one created value, miss-empty counts
	// one deleted value plus one post-state missing cell.
	keysRecorder := stack.get(t, "keys", diffPairQuery("dev", "prod")+"&limit=100")
	if keysRecorder.Code != http.StatusOK {
		t.Fatalf("keys status = %d", keysRecorder.Code)
	}
	keysDoc := decodeCanonical(t, keysRecorder)
	summaries := diffWireKeySummaries(t, keysDoc, "items")
	wantSummaries := []domain.DiffKeySummary{
		{NamespaceSlug: "app", Key: "empty-miss", Change: domain.DiffModified,
			CreatedValues: 1, MissingValues: 1},
		{NamespaceSlug: "app", Key: "miss-empty", Change: domain.DiffModified,
			DeletedValues: 1, MissingValues: 2},
	}
	if !reflect.DeepEqual(summaries, wantSummaries) {
		t.Errorf("missing/empty key summaries mismatch:\n got: %+v\nwant: %+v", summaries, wantSummaries)
	}
}
