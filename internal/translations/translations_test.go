package translations

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/snapshotfile"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/postgres"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	"github.com/sempeters/i18n/internal/testutil"
)

// This file adds the `make test` regression net for the internal/translations
// service (P2-007). The pure-logic units (cursor codec, filter validation,
// state/key predicates, ordering, error classification, summary rendering,
// constructor and actor validation) run without a database. The integration
// test builds the full P2-007 stack over the real adapters and production
// migrations on SQLite always and PostgreSQL when I18N_CONFORMANCE_POSTGRES_DSN
// is set — the same dual-backend discipline as the domain package. The
// comprehensive dual-backend acceptance evidence lives in the conformance
// suite (`make conformance SUITE=translation_crud_filters`); test-file imports
// of adapters and harness packages are excluded from the production import
// graph by the architecture tests.

// ---- Pure-logic units ----

func TestCursorRoundTrip(t *testing.T) {
	original := cellCursor{Namespace: "app", Key: "a.key-with_dots", Locale: "en"}
	encoded, err := encodeCursor(original)
	if err != nil {
		t.Fatalf("encodeCursor: %v", err)
	}
	if encoded == "" {
		t.Fatal("encodeCursor returned empty token")
	}
	decoded, err := decodeCursor(encoded)
	if err != nil {
		t.Fatalf("decodeCursor: %v", err)
	}
	if decoded != original {
		t.Errorf("round trip = %+v, want %+v", decoded, original)
	}
}

func TestDecodeCursorRejectsMalformed(t *testing.T) {
	// Note: an empty cursor string is handled by the caller (no cursor), so it
	// is not a decodeCursor input; only garbage tokens are tested here.
	for _, raw := range []string{
		"not-a-valid-cursor!!!",
		"!!!",
	} {
		if _, err := decodeCursor(raw); err == nil {
			t.Errorf("decodeCursor(%q) succeeded, want error", raw)
		} else {
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 400 || serviceErr.Code != CodeInvalidArgument {
				t.Errorf("decodeCursor(%q) error = %v, want 400 invalid_argument", raw, err)
			}
		}
	}
	// A well-formed base64 token that decodes to an incomplete position.
	incomplete := base64.RawURLEncoding.EncodeToString([]byte(`{"namespace":"app"}`))
	if _, err := decodeCursor(incomplete); err == nil {
		t.Errorf("decodeCursor(incomplete) succeeded, want error")
	}
}

func TestCellStateValid(t *testing.T) {
	for _, state := range []CellState{CellStateAll, CellStateMissing, CellStateEmpty, CellStateNonEmpty} {
		if !state.valid() {
			t.Errorf("state %q reported invalid", state)
		}
	}
	for _, state := range []CellState{"bogus", "MISSING", " present"} {
		if state.valid() {
			t.Errorf("state %q reported valid", state)
		}
	}
}

func TestCellMatchesState(t *testing.T) {
	missing := Cell{Present: false}
	empty := Cell{Present: true, Value: ""}
	filled := Cell{Present: true, Value: "x"}
	cases := []struct {
		cell  Cell
		state CellState
		want  bool
	}{
		{missing, CellStateAll, true}, {empty, CellStateAll, true}, {filled, CellStateAll, true},
		{missing, CellStateMissing, true}, {empty, CellStateMissing, false}, {filled, CellStateMissing, false},
		{missing, CellStateEmpty, false}, {empty, CellStateEmpty, true}, {filled, CellStateEmpty, false},
		{missing, CellStateNonEmpty, false}, {empty, CellStateNonEmpty, false}, {filled, CellStateNonEmpty, true},
	}
	for _, c := range cases {
		if got := cellMatchesState(c.cell, c.state); got != c.want {
			t.Errorf("cellMatchesState(%+v, %q) = %v, want %v", c.cell, c.state, got, c.want)
		}
	}
}

// TestCellPageEmptyCellsMarshal pins the round-1 ux-m1 / round-2 ux minor 2
// contract: ListCells normalizes an empty result to a NON-NIL slice so JSON
// marshaling emits "Cells":[] rather than "Cells":null. The normalization
// itself lives inline in ListCells (if cells == nil { cells = []Cell{} });
// this test pins the marshal consequence that the normalization exists to
// guarantee, and documents the nil-slice contrast it prevents.
func TestCellPageEmptyCellsMarshal(t *testing.T) {
	nonNil, err := json.Marshal(CellPage{Cells: []Cell{}, NextCursor: ""})
	if err != nil {
		t.Fatalf("marshal non-nil empty page: %v", err)
	}
	if !strings.Contains(string(nonNil), `"Cells":[]`) {
		t.Errorf("non-nil empty Cells marshaled as %s, want it to contain \"Cells\":[]", nonNil)
	}
	// Contrast: a nil slice marshals as null — exactly what the ListCells
	// normalization prevents for an empty result page.
	nilPage, err := json.Marshal(CellPage{Cells: nil, NextCursor: ""})
	if err != nil {
		t.Fatalf("marshal nil page: %v", err)
	}
	if !strings.Contains(string(nilPage), `"Cells":null`) {
		t.Errorf("nil Cells marshaled as %s, want the \"Cells\":null contrast", nilPage)
	}
}

func TestKeyMatchesFilter(t *testing.T) {
	if !keyMatchesFilter("app.title", CellFilter{}) {
		t.Error("empty filter must match every key")
	}
	if !keyMatchesFilter("app.title", CellFilter{KeyExact: "app.title"}) {
		t.Error("exact filter must match the identical key")
	}
	if keyMatchesFilter("app.title.sub", CellFilter{KeyExact: "app.title"}) {
		t.Error("exact filter must not match a longer key")
	}
	if !keyMatchesFilter("app.title.sub", CellFilter{KeyPrefix: "app.title"}) {
		t.Error("prefix filter must match an extension")
	}
	if keyMatchesFilter("app.body", CellFilter{KeyPrefix: "app.title"}) {
		t.Error("prefix filter must not match a different key")
	}
	if keyMatchesFilter("xapp.title", CellFilter{KeyPrefix: "app."}) {
		t.Error("prefix filter must anchor at the start")
	}
}

func TestCompareCellTotalOrder(t *testing.T) {
	a := Cell{NamespaceSlug: "app", Key: "a", Locale: "en"}
	b := Cell{NamespaceSlug: "app", Key: "a", Locale: "de"}
	c := Cell{NamespaceSlug: "app", Key: "b", Locale: "en"}
	d := Cell{NamespaceSlug: "admin", Key: "z", Locale: "en"}
	// ASCII byte order: "de" < "en" (d < e), so b sorts before a.
	if compareCell(b, a) >= 0 || compareCell(a, b) <= 0 {
		t.Error("locale ordering broken (de < en)")
	}
	if compareCell(a, c) >= 0 {
		t.Error("key ordering broken")
	}
	if compareCell(d, a) >= 0 {
		t.Error("namespace ordering broken (admin < app)")
	}
	if compareCell(a, a) != 0 {
		t.Error("identical cells must compare equal")
	}
}

func TestClassifyDomainError(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
		known  bool
	}{
		{domain.ErrTranslationKeyNotFound, 404, CodeTranslationKeyNotFound, true},
		{domain.ErrNamespaceNotFound, 404, CodeNamespaceNotFound, true},
		{domain.ErrEnvironmentNotFound, 404, CodeEnvironmentNotFound, true},
		{domain.ErrApplicationNotFound, 404, CodeApplicationNotFound, true},
		{domain.ErrLanguageNotFound, 404, CodeLanguageNotFound, true},
		{domain.ErrInvalidTranslationKey, 400, CodeInvalidTranslationKey, true},
		{domain.ErrInvalidTranslationValue, 400, CodeInvalidTranslationValue, true},
		// P2-009 round-1 (ux minor 8): known=false — 413 is not in the
		// x-api008 recordableStatuses, so a too-large value must never be
		// recorded as a replayable outcome.
		{domain.ErrTranslationValueTooLarge, 400, CodeTranslationValueTooLarge, false},
		// ErrValueVersionConflict maps to 409/known=true since P2-008: the
		// domain putValue completes the base-version check before ensureKeyTx
		// (the only inserting statement), so the conflict path makes no content
		// or revision write and recording it as a known-failure outcome is
		// honest (round-1 F2; pinned by domain
		// TestTranslationCompareAndSwapConflictIsWriteFree).
		{domain.ErrValueVersionConflict, 409, CodeValueVersionConflict, true},
		{domain.ErrInvalidBaseVersion, 400, CodeInvalidArgument, true},
		// P2-009 round-1 F4: storage unavailability carries a truthful 503 at
		// the service level (ADR-0026 D2); known=false either way.
		{domain.ErrStorageUnavailable, 503, CodeInternalError, false},
		{errors.New("driver exploded"), 500, CodeInternalError, false},
	}
	for _, c := range cases {
		status, code, known := classifyDomainError(c.err)
		if status != c.status || code != c.code || known != c.known {
			t.Errorf("classifyDomainError(%v) = %d/%s/%v, want %d/%s/%v", c.err, status, code, known, c.status, c.code, c.known)
		}
	}
}

func TestBuildSummaryClosedFieldSet(t *testing.T) {
	// P2-009 round-1 F1: the summary must validate against the published
	// mutation-result-v1/idempotent-replay-v1 summary schemas — closed field
	// set, resourceId ≤ 128, changeCounts carrying all seven required
	// common-v1 fields, and no revisionVector (the closed common-v1 vector
	// requires a full triple the service does not read).
	summary := buildSummary("translation-value", "acme/dev/app/k/en", "written", &ChangeCounts{DeletedValues: 1})
	if !strings.Contains(string(summary), `"resourceType":"translation-value"`) {
		t.Errorf("summary missing resourceType: %s", summary)
	}
	// The summary must be canonical JSON (the primitive's validateOutcome
	// rejects non-canonical summaries on every recorded outcome).
	if err := canonical.ValidateCanonicalBytes(summary); err != nil {
		t.Errorf("summary is not canonical: %v\n%s", err, summary)
	}
	var document map[string]any
	if err := json.Unmarshal(summary, &document); err != nil {
		t.Fatalf("summary is not a JSON object: %v", err)
	}
	if _, ok := document["value"]; ok {
		t.Errorf("summary must not carry a value field: %s", summary)
	}
	if _, ok := document["revisionVector"]; ok {
		t.Errorf("summary must not carry a revisionVector (closed schema requires a full triple): %s", summary)
	}
	counts, ok := document["changeCounts"].(map[string]any)
	if !ok {
		t.Fatalf("summary missing changeCounts: %s", summary)
	}
	// All seven required common-v1 changeCounts fields, no others.
	wantFields := []string{"createdKeys", "modifiedKeys", "deletedKeys", "createdValues", "modifiedValues", "deletedValues", "missingValues"}
	if len(counts) != len(wantFields) {
		t.Errorf("changeCounts has %d fields, want exactly %d: %v", len(counts), len(wantFields), counts)
	}
	for _, field := range wantFields {
		value, ok := counts[field]
		if !ok {
			t.Errorf("changeCounts missing required field %q: %v", field, counts)
			continue
		}
		number, ok := value.(float64)
		if !ok || number < 0 {
			t.Errorf("changeCounts.%s = %v, want a non-negative count", field, value)
		}
	}
	if counts["deletedValues"] != float64(1) {
		t.Errorf("changeCounts.deletedValues = %v, want 1", counts["deletedValues"])
	}
	if counts["createdKeys"] != float64(0) {
		t.Errorf("changeCounts.createdKeys = %v, want the zero value for an unused field", counts["createdKeys"])
	}

	// A nil or all-zero ChangeCounts omits the optional object entirely.
	for name, counts2 := range map[string]*ChangeCounts{"nil": nil, "zero": {}} {
		doc := buildSummary("translation-key", "acme/dev/app/k", "present", counts2)
		var parsed map[string]any
		if err := json.Unmarshal(doc, &parsed); err != nil {
			t.Fatalf("%s: summary is not a JSON object: %v", name, err)
		}
		if _, ok := parsed["changeCounts"]; ok {
			t.Errorf("%s: changeCounts must be omitted when every count is zero: %s", name, doc)
		}
	}
}

// TestBoundResourceID pins the P2-009 round-1 F1 resourceId bound: the
// readable slash form is kept when it fits the published maxLength:128, and
// longer identities collapse to a compact deterministic form that stays
// within the bound, is stable across calls, and distinguishes distinct
// identities.
func TestBoundResourceID(t *testing.T) {
	short := "acme/dev/app/k/en"
	if got := boundResourceID("translation-value", short); got != short {
		t.Errorf("boundResourceID(short) = %q, want the unchanged slash form", got)
	}
	// A maximally long valid identity: 32-char slugs, 255-char key, 95-char
	// locale — far beyond the published 128-byte resourceId maxLength.
	longKey := strings.Repeat("k", 255)
	longLocale := "en-" + strings.Repeat("a", 92)
	full := valueResourceID(strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32), longKey, longLocale)
	if len(full) <= maxSummaryResourceIDBytes {
		t.Fatalf("test identity %d bytes does not exceed the bound", len(full))
	}
	compact := boundResourceID("translation-value", full)
	if len(compact) > maxSummaryResourceIDBytes {
		t.Errorf("compact resourceId is %d bytes, want ≤ %d", len(compact), maxSummaryResourceIDBytes)
	}
	if !strings.HasPrefix(compact, "translation-value.") {
		t.Errorf("compact resourceId %q lacks the resourceType prefix", compact)
	}
	if compact != boundResourceID("translation-value", full) {
		t.Errorf("compact resourceId is not deterministic")
	}
	other := boundResourceID("translation-value", full+"x")
	if other == compact {
		t.Errorf("distinct identities collapsed to the same compact resourceId %q", compact)
	}
	// The compact form must itself be schema-valid canonical summary material.
	summary := buildSummary("translation-value", full, "written", nil)
	var document map[string]any
	if err := json.Unmarshal(summary, &document); err != nil {
		t.Fatalf("summary is not a JSON object: %v", err)
	}
	resourceID, ok := document["resourceId"].(string)
	if !ok || len(resourceID) > maxSummaryResourceIDBytes {
		t.Errorf("summary resourceId = %v (%d bytes), want a string ≤ %d", document["resourceId"], len(resourceID), maxSummaryResourceIDBytes)
	}
}

func TestNewServiceRequiresDependencies(t *testing.T) {
	// Nil required dependencies are programmer errors surfaced at the
	// composition root.
	if _, err := NewService(Config{}); err == nil {
		t.Error("NewService with nil dependencies succeeded, want error")
	}
}

func TestActorValidate(t *testing.T) {
	if err := (Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: "user-1"}}).Validate(); err != nil {
		t.Errorf("valid actor rejected: %v", err)
	}
	if err := (Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: ""}}).Validate(); err == nil {
		t.Error("empty actor ID accepted")
	}
	if err := (Actor{Subject: authz.Subject{Kind: "robot", ID: "x"}}).Validate(); err == nil {
		t.Error("unknown actor kind accepted")
	}
}

// TestValidateCellCursor pins the exported cursor validator (P2-009 round-1
// F2): a matching cursor is accepted, and malformed, incomplete, or
// query-mismatched cursors are rejected with a 400 invalid_argument — the
// HTTP layer relies on this for grant-independent pre-gate 400s.
func TestValidateCellCursor(t *testing.T) {
	filter := CellFilter{EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en"}
	mint := func(f CellFilter, fingerprint string) string {
		raw, err := encodeCursor(cellCursor{Namespace: "app", Key: "k", Locale: "en", Fingerprint: fingerprint})
		if err != nil {
			t.Fatalf("encodeCursor: %v", err)
		}
		return raw
	}
	matching := mint(filter, queryFingerprint("acme", filter))

	if err := ValidateCellCursor("", "acme", filter); err != nil {
		t.Errorf("empty cursor rejected: %v", err)
	}
	if err := ValidateCellCursor(matching, "acme", filter); err != nil {
		t.Errorf("matching cursor rejected: %v", err)
	}
	// A cursor minted for a different filter (or application) mismatches.
	other := CellFilter{EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "de"}
	if err := ValidateCellCursor(mint(other, queryFingerprint("acme", other)), "acme", filter); err == nil {
		t.Errorf("query-mismatched cursor accepted")
	}
	if err := ValidateCellCursor(matching, "other-app", filter); err == nil {
		t.Errorf("application-mismatched cursor accepted")
	}
	// Malformed and incomplete tokens are rejected with the 400 code.
	for name, raw := range map[string]string{
		"not base64url": "!!!",
		"not JSON":      base64.RawURLEncoding.EncodeToString([]byte("nope")),
		"incomplete":    base64.RawURLEncoding.EncodeToString([]byte(`{"namespace":"app"}`)),
	} {
		err := ValidateCellCursor(raw, "acme", filter)
		if err == nil {
			t.Errorf("%s cursor accepted", name)
			continue
		}
		var svcErr *Error
		if !errors.As(err, &svcErr) || svcErr.Status != 400 || svcErr.Code != CodeInvalidArgument {
			t.Errorf("%s cursor error = %v, want 400 %s", name, err, CodeInvalidArgument)
		}
	}
}

func TestKeyPrefixPattern(t *testing.T) {
	// P2-009: the prefix grammar moved to domain.ValidateTranslationKeyPrefix
	// so the HTTP layer validates the same grammar grant-independently.
	valid := []string{"a", "app.", "app.title", "a-b_c.d", "0start"}
	for _, prefix := range valid {
		if err := domain.ValidateTranslationKeyPrefix(prefix); err != nil {
			t.Errorf("valid prefix %q rejected: %v", prefix, err)
		}
	}
	invalid := []string{"", ".app", "-app", "_app", "app title", "app/title"}
	for _, prefix := range invalid {
		if err := domain.ValidateTranslationKeyPrefix(prefix); err == nil {
			t.Errorf("invalid prefix %q accepted", prefix)
		}
	}
}

// ---- DB-backed integration test ----

// testFixture bundles the full P2-007 stack over one test database.
type testFixture struct {
	users        *identity.UserStore
	applications *domain.ApplicationStore
	grants       *domain.GrantStore
	languages    *domain.LanguageStore
	namespaces   *domain.NamespaceStore
	environments *domain.EnvironmentStore
	store        *domain.TranslationStore
	engine       *authz.Engine
	idem         *idempotency.Service
	service      *Service
	audit        *recordingAuditLog
	clock        *testutil.ManualClock
	ulids        *testutil.DeterministicULIDGenerator
}

// recordingAuditLog is a recording AuditRecorder for tests. It is safe for
// concurrent use (P2-008: the optimistic-write concurrency tests record audit
// events from racing goroutines; the P2-007 version appended without a lock,
// which the race detector flags the moment two mutations commit concurrently).
type recordingAuditLog struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (r *recordingAuditLog) RecordAudit(_ context.Context, event AuditEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

// count returns the number of recorded events.
func (r *recordingAuditLog) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

// snapshot returns a copy of the recorded events.
func (r *recordingAuditLog) snapshot() []AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]AuditEvent(nil), r.events...)
}

func openTestDB(t *testing.T, backend contract.Backend) *contract.Handle {
	t.Helper()
	ctx := context.Background()
	var handle *contract.Handle
	var err error
	switch backend {
	case contract.BackendSQLite:
		handle, err = sqlite.OpenIsolated(ctx, contract.Config{Backend: contract.BackendSQLite, Directory: t.TempDir()})
	case contract.BackendPostgreSQL:
		dsn := strings.TrimSpace(os.Getenv("I18N_CONFORMANCE_POSTGRES_DSN"))
		if dsn == "" {
			t.Skip("PostgreSQL DSN not configured; set I18N_CONFORMANCE_POSTGRES_DSN to run the PostgreSQL leg")
		}
		handle, err = postgres.OpenIsolated(ctx, contract.Config{Backend: contract.BackendPostgreSQL, DSN: dsn})
	default:
		t.Fatalf("unsupported backend %q", backend)
	}
	if err != nil {
		t.Fatalf("open isolated %s: %v", backend, err)
	}
	t.Cleanup(func() {
		if err := handle.Close(); err != nil {
			t.Errorf("close %s handle: %v", backend, err)
		}
	})
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate %s: %v", backend, err)
	}
	return handle
}

func loadTestCatalog(t *testing.T) *domain.LanguageCatalog {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test source path")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(file))) // internal/translations/ -> repository root
	data, err := os.ReadFile(filepath.Join(root, "docs", "contract", "language-catalog-v1.json"))
	if err != nil {
		t.Fatalf("read language catalog: %v", err)
	}
	catalog, err := domain.ParseLanguageCatalog(data)
	if err != nil {
		t.Fatalf("parse language catalog: %v", err)
	}
	return catalog
}

func newTestFixture(t *testing.T, handle *contract.Handle, snapshotFiles ...*snapshotfile.Manager) *testFixture {
	t.Helper()
	clock := testutil.NewManualClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	ulids := testutil.NewDeterministicULIDGenerator(clock, 1)
	newID := func() (string, error) { return ulids.NewULIDString() }
	storeOptions := []domain.StoreOption{domain.WithClock(clock.Now), domain.WithIDGenerator(newID)}

	users := identity.NewUserStore(handle.DB, handle.Backend,
		identity.WithUserClock(clock.Now), identity.WithUserIDGenerator(newID))
	lookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
		user, err := users.ByID(ctx, id)
		if err != nil {
			return domain.ExistingUser{}, domain.ErrUserNotFound
		}
		return domain.ExistingUser{ID: user.ID}, nil
	})
	applications := domain.NewApplicationStore(handle.DB, handle.Backend, storeOptions...)
	grants := domain.NewGrantStore(handle.DB, handle.Backend, lookup, storeOptions...)
	languages := domain.NewLanguageStore(handle.DB, handle.Backend, loadTestCatalog(t), storeOptions...)
	namespaces := domain.NewNamespaceStore(handle.DB, handle.Backend, storeOptions...)
	environments := domain.NewEnvironmentStore(handle.DB, handle.Backend, storeOptions...)
	store := domain.NewTranslationStore(handle.DB, handle.Backend, storeOptions...)
	engine := authz.NewEngine(
		authz.NewDomainGrantReader(grants),
		authz.NewIdentityMarkerReader(users),
		authz.WithClock(clock.Now),
	)
	idem, err := idempotency.NewService(handle.DB, handle.Backend, idempotency.DefaultPolicy(),
		idempotency.WithServiceClock(clock.Now), idempotency.WithServiceSleep(clock.Sleep))
	if err != nil {
		t.Fatalf("NewService(idempotency): %v", err)
	}
	audit := &recordingAuditLog{}
	var snapshotManager *snapshotfile.Manager
	if len(snapshotFiles) > 0 {
		snapshotManager = snapshotFiles[0]
	}
	service, err := NewService(Config{
		DB:            handle.DB,
		Rebind:        handle.Backend,
		StoreOptions:  storeOptions,
		Applications:  applications,
		Languages:     languages,
		Namespaces:    namespaces,
		Environments:  environments,
		Engine:        engine,
		Idempotency:   idem,
		Audit:         audit,
		SnapshotFiles: snapshotManager,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return &testFixture{
		users: users, applications: applications, grants: grants, languages: languages,
		namespaces: namespaces, environments: environments, store: store, engine: engine,
		idem: idem, service: service, audit: audit, clock: clock, ulids: ulids,
	}
}

func (f *testFixture) nextKey(t *testing.T) string {
	t.Helper()
	value, err := f.ulids.NewULIDString()
	if err != nil {
		t.Fatalf("NewULIDString: %v", err)
	}
	return value
}

// setup builds an application with en+de locales, app+admin namespaces, and
// dev+prod environments, plus a user holding application-scope read+write.
func (f *testFixture) setup(t *testing.T) (domain.Application, identity.User, Actor) {
	t.Helper()
	bg := context.Background()
	application, err := f.applications.Create(bg, "acme", "Test Application")
	if err != nil {
		t.Fatalf("Create application: %v", err)
	}
	for _, locale := range []string{"en", "de"} {
		if _, err := f.languages.Add(bg, application.ID, locale, false); err != nil {
			t.Fatalf("Add language %q: %v", locale, err)
		}
	}
	for _, slug := range []string{"app", "admin"} {
		if _, err := f.namespaces.Add(bg, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Add namespace %q: %v", slug, err)
		}
	}
	for _, slug := range []string{"dev", "prod"} {
		if _, err := f.environments.Create(bg, application.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Create environment %q: %v", slug, err)
		}
	}
	user, err := f.users.Create(bg, "test@example.com", "Test User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		t.Fatalf("Create user: %v", err)
	}
	for _, scope := range []string{"content.read", "content.write"} {
		if _, err := f.grants.Grant(bg, application.ID, user.ID, domain.Scope(scope)); err != nil {
			t.Fatalf("Grant %q: %v", scope, err)
		}
	}
	return application, user, Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: user.ID}}
}

// TestServiceEndToEnd exercises the critical service wiring — authorized
// write/read, idempotent replay, payload-mismatch 409, the integrated
// environment-local delete with revision + audit effects, and filtered
// paginated search — over the real stack on both backends.
func TestServiceEndToEnd(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)

			// Authorized write then read.
			put, err := fixture.service.PutValue(bg, actor, PutValueCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "hello", Locale: "en", Value: "world", IdempotencyKey: fixture.nextKey(t),
			})
			if err != nil {
				t.Fatalf("PutValue: %v", err)
			}
			if put.Status != 200 || put.Replayed {
				t.Errorf("PutValue = %+v, want first-execution 200", put)
			}
			value, present, err := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "hello", "en")
			if err != nil || !present || value.Value != "world" {
				t.Errorf("GetValue = %+v present=%v err=%v", value, present, err)
			}

			// Idempotent replay: same key + payload replays without re-executing.
			replayKey := fixture.nextKey(t)
			cmd := PutValueCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "replay", Locale: "en", Value: "once", IdempotencyKey: replayKey,
			}
			if _, err := fixture.service.PutValue(bg, actor, cmd); err != nil {
				t.Fatalf("PutValue(first): %v", err)
			}
			replayed, err := fixture.service.PutValue(bg, actor, cmd)
			if err != nil {
				t.Fatalf("PutValue(replay): %v", err)
			}
			if !replayed.Replayed {
				t.Error("same key+payload must replay")
			}

			// Payload mismatch: same key, different value -> 409 error.
			_, err = fixture.service.PutValue(bg, actor, PutValueCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "replay", Locale: "en", Value: "changed", IdempotencyKey: replayKey,
			})
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 409 {
				t.Errorf("payload mismatch error = %v, want 409", err)
			}

			// Filtered, paginated search.
			fixture.service.PutValue(bg, actor, PutValueCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "hello2", Locale: "en", Value: "world2", IdempotencyKey: fixture.nextKey(t),
			})
			page, err := fixture.service.ListCells(bg, actor, application.Slug, CellFilter{
				EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en", KeyPrefix: "hello",
			}, "", 1)
			if err != nil {
				t.Fatalf("ListCells: %v", err)
			}
			if len(page.Cells) != 1 || page.Cells[0].Key != "hello" {
				t.Errorf("first page = %+v, want [hello]", page.Cells)
			}
			if page.NextCursor == "" {
				t.Fatal("first page must have a next cursor")
			}
			page2, err := fixture.service.ListCells(bg, actor, application.Slug, CellFilter{
				EnvironmentSlug: "dev", NamespaceSlug: "app", Locale: "en", KeyPrefix: "hello",
			}, page.NextCursor, 1)
			if err != nil {
				t.Fatalf("ListCells page2: %v", err)
			}
			if len(page2.Cells) != 1 || page2.Cells[0].Key != "hello2" {
				t.Errorf("second page = %+v, want [hello2]", page2.Cells)
			}

			// Integrated environment-local delete: presence removed, revision
			// advanced once, audit emitted.
			beforeRevision, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
			if err != nil {
				t.Fatalf("EnvironmentContentRevision: %v", err)
			}
			auditBefore := fixture.audit.count()
			if _, err := fixture.service.DeleteKey(bg, actor, DeleteKeyCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "hello", IdempotencyKey: fixture.nextKey(t),
			}); err != nil {
				t.Fatalf("DeleteKey: %v", err)
			}
			if _, err := fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "hello"); err == nil {
				t.Error("GetKey after DeleteKey must fail")
			}
			afterRevision, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
			if err != nil {
				t.Fatalf("EnvironmentContentRevision(after): %v", err)
			}
			if afterRevision != beforeRevision+1 {
				t.Errorf("content revision = %d, want %d", afterRevision, beforeRevision+1)
			}
			events := fixture.audit.snapshot()
			if len(events) <= auditBefore {
				t.Error("delete must emit an audit event")
			}
			lastEvent := events[len(events)-1]
			if lastEvent.Action != ActionKeyDeleted {
				t.Errorf("audit action = %q, want %q", lastEvent.Action, ActionKeyDeleted)
			}

			// PutKey create + no-op re-put (round-2 tests minor: PutKey was at
			// 0% unit coverage; the conformance suite is the primary vehicle,
			// but the dual-backend integration test pins the happy paths too).
			pk, err := fixture.service.PutKey(bg, actor, PutKeyCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "presence", IdempotencyKey: fixture.nextKey(t),
			})
			if err != nil || !pk.Created {
				t.Errorf("PutKey create = %+v err=%v, want created=true", pk, err)
			}
			pkNoop, err := fixture.service.PutKey(bg, actor, PutKeyCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "presence", IdempotencyKey: fixture.nextKey(t),
			})
			if err != nil || pkNoop.Created {
				t.Errorf("PutKey no-op = %+v err=%v, want created=false", pkNoop, err)
			}

			// DeleteValue removes one value while key presence remains; a second
			// delete is an actual-change no-op (round-2 tests minor: DeleteValue
			// was at 0% unit coverage).
			if _, err := fixture.service.PutValue(bg, actor, PutValueCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "presence", Locale: "en", Value: "v", IdempotencyKey: fixture.nextKey(t),
			}); err != nil {
				t.Fatalf("PutValue for DeleteValue: %v", err)
			}
			dv, err := fixture.service.DeleteValue(bg, actor, DeleteValueCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "presence", Locale: "en", IdempotencyKey: fixture.nextKey(t),
			})
			if err != nil || !dv.Removed {
				t.Errorf("DeleteValue = %+v err=%v, want removed=true", dv, err)
			}
			if _, err := fixture.service.GetKey(bg, actor, application.Slug, "dev", "app", "presence"); err != nil {
				t.Errorf("GetKey after DeleteValue: %v (key presence must remain)", err)
			}
			if _, present, _ := fixture.service.GetValue(bg, actor, application.Slug, "dev", "app", "presence", "en"); present {
				t.Error("GetValue after DeleteValue present=true, want missing")
			}
			dvNoop, err := fixture.service.DeleteValue(bg, actor, DeleteValueCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "presence", Locale: "en", IdempotencyKey: fixture.nextKey(t),
			})
			if err != nil || dvNoop.Removed {
				t.Errorf("DeleteValue no-op = %+v err=%v, want removed=false", dvNoop, err)
			}

			// fail() known-failure path: DeleteKey on a missing key is a RECORDED
			// 404 outcome (nil error, status 404), exercising fail() with a
			// known=true sentinel (round-2 tests minor: fail() was at 0% unit
			// coverage).
			missingDel, err := fixture.service.DeleteKey(bg, actor, DeleteKeyCommand{
				ApplicationSlug: application.Slug, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "never-existed", IdempotencyKey: fixture.nextKey(t),
			})
			if err != nil {
				t.Errorf("DeleteKey missing returned error %v, want a recorded outcome (nil error)", err)
			}
			if missingDel.Status != 404 {
				t.Errorf("DeleteKey missing status = %d, want recorded 404", missingDel.Status)
			}

			// Authorization: a user with no grant is default-denied.
			stranger, err := fixture.users.Create(bg, "stranger@example.com", "Stranger", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
			if err != nil {
				t.Fatalf("Create stranger: %v", err)
			}
			_, err = fixture.service.GetKey(bg, Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: stranger.ID}}, application.Slug, "dev", "app", "hello2")
			if !errors.As(err, &serviceErr) || serviceErr.Status != 403 {
				t.Errorf("stranger GetKey error = %v, want 403", err)
			}
		})
	}
}

// recordingDB wraps a domain.DB and records the TxOptions of every BeginTx
// call, so a test can assert the isolation level a read path actually uses.
type recordingDB struct {
	domain.DB
	mu        sync.Mutex
	beginOpts []sql.TxOptions
}

func (r *recordingDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	r.mu.Lock()
	if opts != nil {
		r.beginOpts = append(r.beginOpts, *opts)
	} else {
		r.beginOpts = append(r.beginOpts, sql.TxOptions{})
	}
	r.mu.Unlock()
	return r.DB.BeginTx(ctx, opts)
}

func (r *recordingDB) recorded() []sql.TxOptions {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sql.TxOptions(nil), r.beginOpts...)
}

// TestReadCellsUsesRepeatableRead is the deterministic regression pin for
// round-1 F3 / round-2 spec minor 3. It wraps the service's OWN domain.DB with
// a recording Beginner and asserts that ListCells' content read (readCells)
// begins its snapshot transaction with sql.LevelRepeatableRead and
// ReadOnly=true. Unlike the behavioral property test below — which sets the
// level in the test's own BeginTx — this records the TxOptions readCells
// actually passes, so removing the isolation level from readCells makes THIS
// test fail on both backends. (Structure reads use the pool stores, not
// s.db.BeginTx, so the content snapshot is the only BeginTx ListCells makes.)
func TestReadCellsUsesRepeatableRead(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)

			rec := &recordingDB{DB: fixture.service.db}
			fixture.service.db = rec

			if _, err := fixture.service.ListCells(bg, actor, application.Slug, CellFilter{EnvironmentSlug: "dev"}, "", 10); err != nil {
				t.Fatalf("ListCells: %v", err)
			}

			var sawSnapshot bool
			for _, o := range rec.recorded() {
				if !o.ReadOnly {
					continue
				}
				if o.Isolation != sql.LevelRepeatableRead {
					t.Errorf("readCells began a read-only tx at isolation %v, want sql.LevelRepeatableRead (round-1 F3)", o.Isolation)
					continue
				}
				sawSnapshot = true
			}
			if !sawSnapshot {
				t.Errorf("no read-only RepeatableRead snapshot tx recorded; BeginTx calls = %+v", rec.recorded())
			}
		})
	}
}

// TestReadCellsSnapshotIsolation demonstrates the single-snapshot PROPERTY
// that round-1 F3 relies on: a read-only transaction begun at
// sql.LevelRepeatableRead shares one snapshot across statements, so a write
// that commits on a separate connection mid-transaction is invisible to the
// in-flight read. This test sets the level in its OWN BeginTx (mirroring
// readCells' pattern); the deterministic pin that readCells actually uses the
// level is TestReadCellsUsesRepeatableRead above.
//
// The property is load-bearing on PostgreSQL, where a plain read-only
// transaction defaults to READ COMMITTED and the second read below would see
// the interleaved write (2 keys). On SQLite the modernc.org/sqlite driver
// ignores TxOptions.Isolation (its newTx reads only opts.ReadOnly), so the
// level is a no-op there and the single snapshot comes from the WAL journal
// mode the adapter enforces; the test passes there either way but documents
// the mechanism split (round-2 coherence/perf minor).
func TestReadCellsSnapshotIsolation(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, _, _ := fixture.setup(t)

			// Seed exactly one key so the first snapshot read sees one.
			if _, _, err := fixture.store.PutKey(bg, application.ID, "dev", "app", "k1"); err != nil {
				t.Fatalf("PutKey seed: %v", err)
			}

			// Begin the read snapshot exactly as readCells does (round-1 F3).
			tx, err := fixture.service.db.BeginTx(bg, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
			if err != nil {
				t.Fatalf("BeginTx: %v", err)
			}
			defer func() { _ = tx.Rollback() }()
			txStore := fixture.service.storeOn(tx)

			// First read inside the snapshot sees exactly one key.
			before, err := txStore.ListKeys(bg, application.ID, "dev", "app")
			if err != nil {
				t.Fatalf("ListKeys (in snapshot) before: %v", err)
			}
			if len(before) != 1 {
				t.Fatalf("ListKeys before = %d keys, want 1", len(before))
			}

			// A write commits on a SEPARATE connection (the pool) while the read
			// snapshot is still open.
			if _, _, err := fixture.store.PutKey(bg, application.ID, "dev", "app", "k2"); err != nil {
				t.Fatalf("PutKey interleaved write: %v", err)
			}

			// The second read in the SAME snapshot must NOT see the interleaved
			// write — the single-snapshot property F3 pins. On PostgreSQL a READ
			// COMMITTED transaction would report 2 here.
			after, err := txStore.ListKeys(bg, application.ID, "dev", "app")
			if err != nil {
				t.Fatalf("ListKeys (in snapshot) after: %v", err)
			}
			if len(after) != 1 {
				t.Errorf("ListKeys in snapshot after interleaved commit = %d keys, want 1 (single snapshot)", len(after))
			}

			// Once the snapshot ends, a fresh read on the pool sees both keys —
			// the interleaved write did commit; it was only invisible inside the
			// snapshot.
			if err := tx.Rollback(); err != nil {
				t.Fatalf("rollback snapshot: %v", err)
			}
			fresh, err := fixture.store.ListKeys(bg, application.ID, "dev", "app")
			if err != nil {
				t.Fatalf("ListKeys (pool) after snapshot: %v", err)
			}
			if len(fresh) != 2 {
				t.Errorf("ListKeys on pool after snapshot = %d keys, want 2 (interleaved write committed)", len(fresh))
			}
		})
	}
}
