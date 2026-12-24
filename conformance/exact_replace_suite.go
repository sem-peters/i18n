package conformance

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/translations"
)

// ExactReplaceSuite is the executable mapping for
// `make conformance SUITE=exact_replace` and `make security SUITE=exact_replace`
// (implementation plan P4-007, REQ API-005, API-008, AUTH-003, DFF-004,
// DFF-005, DFF-006, DFF-007, RT-003). One suite registered in
// conformance.SuiteManifest runs under both verification kinds (the
// diff_receipts precedent: the summary envelope's suite name must equal the
// SUITE selector, so the conformance and security wrappers run the same
// registered suite under their own evidence kind — ADR-0056). It runs the
// real P4-007 canonical exact replace — Service.PreviewExactReplace and
// Service.ApplyExactReplace over the real P2 stack with the receipts,
// idempotency, outbox, and in-transaction authorization wiring the production
// composition root builds (cmd/server/api.go) — against the current
// production migrations on every selected backend leg.
//
// Per the P4-007 verify clause the suite proves, on both backends:
//   - the P3-006 golden apply/rollback/retry matrix made REAL: creations,
//     modifications, deletions, missing/empty/all-null handling, omitted-key
//     deletion, omitted-namespace/locale validation rollback, stale
//     target/structure revision rollback, payload-hash and change-set-hash
//     mismatch rollback, completed-record replay before stale rejection,
//     same-key/payload original-result replay, different-payload 409,
//     expired-key 410 without re-execution (execution counters), the no-op
//     apply event shape, and mid-apply failure injection (rollback, no
//     partial state, no orphan event);
//   - post-apply target-equals-desired proven by INDEPENDENT reads, with the
//     target content revision advanced exactly once and the post-apply
//     revision vector carried in the apply summary;
//   - bounded-memory evidence: a large payload within the cap previews and
//     applies, and an over-ceiling body is rejected 413 payload_too_large;
//   - authorization attacks (no grants, read-only grants, cross-application,
//     revocation between preview and apply → in-tx abort-without-recording),
//     receipt attacks (forged/tampered/expired/wrong-operation/wrong-scope/
//     wrong-target), and idempotency attacks (concurrent same-key
//     single-flight, payload mismatch including receipt-token variation,
//     expiry) — all asserting ZERO row deltas on rejection;
//   - barrier-synchronized concurrent-edit invalidation (a concurrent edit
//     committed inside the compute window → recorded 409, zero writes).
func ExactReplaceSuite() Suite {
	return Suite{
		Name: "exact_replace",
		Cases: []Case{
			{Name: "golden_apply_create_modify_delete_missing_empty_omitted", Requirements: []string{"DFF-007", "DFF-005", "DFF-006", "RT-003"}, Run: exactReplaceGoldenApply},
			{Name: "omitted_namespace_locale_validation_rolls_back", Requirements: []string{"DFF-007", "API-005"}, Run: exactReplaceOmittedValidationRollsBack},
			{Name: "stale_revision_and_hash_mismatch_roll_back", Requirements: []string{"DFF-004", "DFF-007"}, Run: exactReplaceStaleAndHashRollBack},
			{Name: "replay_mismatch_expiry_semantics", Requirements: []string{"API-008", "DFF-004"}, Run: exactReplaceReplayMismatchExpiry},
			{Name: "noop_apply_emits_exactly_one_noop_event", Requirements: []string{"RT-003", "DFF-006"}, Run: exactReplaceNoopApplyEvent},
			{Name: "failure_injection_rolls_back", Requirements: []string{"DFF-005", "RT-003"}, Run: exactReplaceFailureInjectionRollsBack},
			{Name: "concurrent_edit_invalidates_apply", Requirements: []string{"DFF-004", "DOM-011"}, Run: exactReplaceConcurrentEditInvalidatesApply},
			{Name: "bounded_memory_large_payload", Requirements: []string{"DFF-006", "DFF-007"}, Run: exactReplaceBoundedMemoryLargePayload},
			{Name: "authorization_attacks_zero_row_deltas", Requirements: []string{"AUTH-003", "DFF-004"}, Run: exactReplaceAuthorizationAttacks},
			{Name: "receipt_attacks_zero_row_deltas", Requirements: []string{"DFF-004", "DFF-007"}, Run: exactReplaceReceiptAttacks},
			{Name: "idempotency_attacks_zero_row_deltas", Requirements: []string{"API-008"}, Run: exactReplaceIdempotencyAttacks},
			{Name: "exact_replace_routes_http_wire_contract", Requirements: []string{"API-005", "API-008", "DFF-007"}, Run: exactReplaceRoutesHTTPWireContract},
			// P4-007 fix round (coordinator rulings B-1, M-5, M-6, M-7a).
			{Name: "locale_set_exact_match_data_loss_pin", Requirements: []string{"DFF-007", "DFF-005", "DFF-006"}, Run: exactReplaceLocaleSetDataLossPin},
			{Name: "rest_snapshot_refresh_after_apply", Requirements: []string{"DFF-005", "DOM-011", "API-002"}, Run: exactReplaceRestSnapshotRefreshAfterApply},
			{Name: "preview_continuation_cursor_matrix", Requirements: []string{"DFF-004", "API-008", "DFF-007"}, Run: exactReplacePreviewContinuationCursorMatrix},
			{Name: "receipt_route_family_isolation_reverse", Requirements: []string{"DFF-004", "AUTH-003"}, Run: exactReplaceReceiptRouteFamilyIsolationReverse},
			// P4-007 round-2 (coordinator ruling D-44: recorded completeness rejections carry Details).
			{Name: "recorded_completeness_details_wire_pin", Requirements: []string{"DFF-007", "API-008", "API-005"}, Run: exactReplaceRecordedCompletenessDetailsWirePin},
		},
	}
}

// ---- fixture ----

// p4_007Fixture bundles the P4-006 stack (newP4_006Fixture: the real P2 stack
// plus receipts, outbox, and the in-transaction authorization factory) with
// the P4-007 exact-replace test instrumentation hooks wired into its own
// service instance.
type p4_007Fixture struct {
	*p4_006Fixture
	service *translations.Service
}

// p4_007ContentSnapshot extends the P4-006 content snapshot with the counts a
// row-count snapshot cannot see (fix-round ruling M-8c): the structure tables
// (application_namespaces, application_languages) and the CONSUMED receipt
// rows (receipt_records.consumed_at IS NOT NULL — an in-place UPDATE that
// leaves the row count unchanged). The shadowing snapshotContent /
// requireUnchanged methods on *p4_007Fixture below replace the promoted
// P4-006 ones for every exact-replace case, so all zero-row-delta assertions
// in this suite catch in-place updates as well as inserts/deletes.
type p4_007ContentSnapshot struct {
	p4_006ContentSnapshot
	namespaces       int
	languages        int
	consumedReceipts int
}

// snapshotContent captures the extended zero-delta snapshot (M-8c).
func (f *p4_007Fixture) snapshotContent(t *testing.T, ctx *Context, applicationID string) p4_007ContentSnapshot {
	t.Helper()
	base := f.p4_006Fixture.snapshotContent(t, ctx, applicationID)
	return p4_007ContentSnapshot{
		p4_006ContentSnapshot: base,
		namespaces:            countRows(t, ctx, "application_namespaces"),
		languages:             countRows(t, ctx, "application_languages"),
		consumedReceipts:      countConsumedReceipts(t, ctx),
	}
}

// requireUnchanged asserts a rejected apply left every content row, revision,
// namespace revision, structure row, outbox event, receipt row, and receipt
// consumption mark untouched (M-8c: including the in-place UPDATEs a plain
// row count misses).
func (f *p4_007Fixture) requireUnchanged(t *testing.T, ctx *Context, applicationID string, before p4_007ContentSnapshot) {
	t.Helper()
	after := f.snapshotContent(t, ctx, applicationID)
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("content state changed by a rejected apply: before %+v after %+v", before, after)
	}
}

// p4_007Hooks carries the deterministic P4-007 test instrumentation
// (recorded in ADR-0056): beforeTx fires after the apply's pre-execution
// authorization and phase-A/B planning and before the DoTx; afterSnapshotRead
// fires after the phase-B snapshot read commits and before the O(K×L)
// compute; afterWrites fires inside the apply transaction after the staged
// mirror writes and before the outbox append (mid-apply failure injection).
type p4_007Hooks struct {
	beforeTx          func(ctx context.Context)
	afterSnapshotRead func(ctx context.Context)
	afterWrites       func(ctx context.Context) error
}

// newP4_007Fixture builds the P4-007 stack over the leg database. It reuses
// newP4_006Fixture's wiring (identical production shape) and adds the
// exact-replace hooks through a second service built over the same stores —
// the hooks are Config fields, so the fixture constructs its own service
// mirroring newP4_006Fixture with the P4-007 hooks substituted.
func newP4_007Fixture(t *testing.T, ctx *Context, hooks p4_007Hooks) *p4_007Fixture {
	t.Helper()
	base := newP4_006Fixture(t, ctx, p4_006Hooks{})
	service := newP4_007Service(t, ctx, base, base.crud.idem, hooks)
	return &p4_007Fixture{p4_006Fixture: base, service: service}
}

// newP4_007Service builds one translations.Service over the leg database with
// the P4-007 wiring (receipts, outbox, in-transaction authorization factory,
// instrumentation hooks), using the GIVEN idempotency primitive. Fix-round
// ruling M-8d: concurrent callers get INDEPENDENT primitives (and therefore
// independent services) so the process-local single-flight map cannot elect
// the leader — the durable idempotency record must arbitrate the race.
func newP4_007Service(t *testing.T, ctx *Context, base *p4_006Fixture, idem *idempotency.Service, hooks p4_007Hooks) *translations.Service {
	t.Helper()
	// Rebuild the service with the P4-007 hooks wired (the same Config shape
	// newP4_006Fixture uses, plus the exact-replace instrumentation).
	hmacKey := []byte("0123456789abcdef0123456789abcdef")
	storeOptions := []domain.StoreOption{
		domain.WithClock(ctx.Clock.Now),
		domain.WithIDGenerator(base.crud.newID),
	}
	engineOn := func(db domain.DBTX) *authz.Engine {
		lookup := domain.ExistingUserLookupFunc(func(ctx context.Context, id string) (domain.ExistingUser, error) {
			user, err := base.crud.users.ByIDTx(ctx, db, id)
			if err != nil {
				return domain.ExistingUser{}, domain.ErrUserNotFound
			}
			return domain.ExistingUser{ID: user.ID}, nil
		})
		return authz.NewEngine(
			authz.NewSubjectGrantReader(
				domain.NewGrantStore(db, ctx.Backend, lookup, storeOptions...),
				domain.NewAPIKeyStore(db, ctx.Backend, hmacKey, storeOptions...),
			),
			&authz.IdentityMarkerReaderOn{Users: base.crud.users, DB: db},
			authz.WithClock(ctx.Clock.Now),
		)
	}
	service, err := translations.NewService(translations.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: storeOptions,
		Applications: base.crud.applications,
		Languages:    base.crud.languages,
		Namespaces:   base.crud.namespaces,
		Environments: base.crud.environments,
		Engine:       base.crud.engine,
		Idempotency:  idem,
		Receipts:     base.receipts,
		Audit:        base.crud.audit,
		EngineOn:     engineOn,
		Outbox:       base.outbox,
		Clock:        ctx.Clock.Now,

		ExactReplaceApplyBeforeTxHook:     hooks.beforeTx,
		ExactReplaceAfterSnapshotReadHook: hooks.afterSnapshotRead,
		ExactReplaceApplyAfterWritesHook:  hooks.afterWrites,
	})
	if err != nil {
		t.Fatalf("NewService(translations, P4-007 hooks): %v", err)
	}
	return service
}

// setupExactReplaceApp creates the standard structure (locales en+de,
// namespaces app+admin, environments dev+prod), one user holding the
// AUTH-003 exact-replace row grants (content.read + content.write +
// environment.exact-replace at application scope), and returns the
// application, the user, and the service actor. The user email derives from
// the application slug so one case can set up several applications (each
// with its own actor) without an identity collision.
func (f *p4_007Fixture) setupExactReplaceApp(t *testing.T, appSlug string) (domain.Application, identity.User, translations.Actor) {
	t.Helper()
	application := f.crud.createApplication(t, appSlug)
	f.crud.buildStructure(t, application.ID)
	user := f.crud.createUser(t, "replace-"+appSlug+"@example.test")
	f.grantExactReplaceScope(t, application.ID, user.ID)
	return application, user, actorFor(user)
}

// grantExactReplaceScope grants the AUTH-003 exact-replace row scopes.
func (f *p4_007Fixture) grantExactReplaceScope(t *testing.T, applicationID, userID string) {
	t.Helper()
	f.crud.grant(t, applicationID, userID, string(domain.ScopeContentRead))
	f.crud.grant(t, applicationID, userID, string(domain.ScopeContentWrite))
	f.crud.grant(t, applicationID, userID, string(domain.ScopeEnvironmentExactReplace))
}

// desiredKeySpec is one key of a desired payload under construction: the
// namespace, the key, and its values (locale → *string; nil = explicit null).
// Every application locale must be present in vals.
type desiredKeySpec struct {
	ns   string
	key  string
	vals map[string]*string
}

// str is a helper taking a string address for desiredKeySpec values.
func str(s string) *string { return &s }

// buildDesiredPayload renders one canonical desired-state JSON document for
// the standard structure (locales en+de in application order, namespaces
// sorted), declaring the given expected revisions. Keys are grouped by
// namespace and sorted; every namespace of the application is present
// (namespaces without keys render with an empty keys array).
func buildDesiredPayload(t *testing.T, appSlug, envSlug, contentRevision, structureRevision string, keys []desiredKeySpec) []byte {
	t.Helper()
	locales := []string{"en", "de"}
	namespaceSet := map[string][]desiredKeySpec{}
	for _, key := range keys {
		namespaceSet[key.ns] = append(namespaceSet[key.ns], key)
	}
	namespaces := []string{"admin", "app"} // ASCII-sorted application namespaces
	namespaceObjects := make([]any, 0, len(namespaces))
	for _, ns := range namespaces {
		nsKeys := namespaceSet[ns]
		// Sort keys ascending within the namespace.
		for i := 1; i < len(nsKeys); i++ {
			for j := i; j > 0 && nsKeys[j].key < nsKeys[j-1].key; j-- {
				nsKeys[j], nsKeys[j-1] = nsKeys[j-1], nsKeys[j]
			}
		}
		keyObjects := make([]any, 0, len(nsKeys))
		for _, key := range nsKeys {
			values := canonical.Object{}
			for _, locale := range locales {
				cell, ok := key.vals[locale]
				if !ok {
					t.Fatalf("desired key %s/%s omits locale %q", key.ns, key.key, locale)
				}
				if cell == nil {
					values[locale] = nil
				} else {
					values[locale] = *cell
				}
			}
			keyObjects = append(keyObjects, canonical.Object{"key": key.key, "values": values})
		}
		namespaceObjects = append(namespaceObjects, canonical.Object{"slug": ns, "keys": keyObjects})
	}
	raw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":             1,
		"kind":                      "desired-state",
		"target":                    canonical.Object{"application": appSlug, "environment": envSlug},
		"expectedContentRevision":   contentRevision,
		"expectedStructureRevision": structureRevision,
		"locales":                   locales,
		"namespaces":                namespaceObjects,
	})
	if err != nil {
		t.Fatalf("marshal desired payload: %v", err)
	}
	return raw
}

// currentBasis reads the target environment's current content revision and
// the application structure revision for building a desired payload that
// declares the current basis.
func (f *p4_007Fixture) currentBasis(t *testing.T, applicationID, envSlug string) (contentRevision, structureRevision string) {
	t.Helper()
	bg := context.Background()
	content := f.crud.contentRevision(t, applicationID, envSlug)
	revisions, err := f.crud.applications.Revisions(bg, applicationID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	return strconv.FormatInt(content, 10), strconv.FormatInt(revisions.StructureRevision, 10)
}

// parsePayload strict-parses one desired payload through the production
// parser (the same call the HTTP layer makes).
func parsePayload(t *testing.T, raw []byte) translations.DesiredStatePayload {
	t.Helper()
	parsed, err := translations.ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, raw, "")
	if err != nil {
		t.Fatalf("ParseDesiredStatePayload: %v", err)
	}
	return parsed
}

// exactReplacePreview runs one exact-replace preview through the real service
// with a fresh deterministic idempotency key and fails the test on error.
func (f *p4_007Fixture) exactReplacePreview(t *testing.T, ctx *Context, actor translations.Actor, app, target string, parsed translations.DesiredStatePayload) translations.ExactReplacePreviewResult {
	t.Helper()
	result, err := f.service.PreviewExactReplace(context.Background(), actor, translations.ExactReplacePreviewCommand{
		ApplicationSlug:       app,
		TargetEnvironmentSlug: target,
		Desired:               parsed.Desired,
		Body:                  parsed.Body,
		DesiredPayloadHash:    parsed.DesiredPayloadHash,
		IdempotencyKey:        ctx.NextULID().String(),
	})
	if err != nil {
		t.Fatalf("PreviewExactReplace(%s/%s): %v", app, target, err)
	}
	return result
}

// exactReplaceApply runs one exact-replace apply through the real service
// with a fresh deterministic idempotency key and returns the raw result
// (recorded outcomes included).
func (f *p4_007Fixture) exactReplaceApply(t *testing.T, ctx *Context, actor translations.Actor, app, target, token string, parsed translations.DesiredStatePayload) translations.ExactReplaceApplyResult {
	t.Helper()
	result, err := f.service.ApplyExactReplace(context.Background(), actor, translations.ExactReplaceApplyCommand{
		ApplicationSlug:       app,
		TargetEnvironmentSlug: target,
		Desired:               parsed.Desired,
		Body:                  parsed.Body,
		DesiredPayloadHash:    parsed.DesiredPayloadHash,
		IdempotencyKey:        ctx.NextULID().String(),
		ReceiptToken:          token,
	})
	if err != nil {
		t.Fatalf("ApplyExactReplace(%s/%s): %v", app, target, err)
	}
	return result
}

// exactReplaceApplyWithKey runs one exact-replace apply with an explicit
// idempotency key (the replay/mismatch/expiry cases).
func (f *p4_007Fixture) exactReplaceApplyWithKey(t *testing.T, actor translations.Actor, app, target, token, key string, parsed translations.DesiredStatePayload) (translations.ExactReplaceApplyResult, error) {
	t.Helper()
	return f.service.ApplyExactReplace(context.Background(), actor, translations.ExactReplaceApplyCommand{
		ApplicationSlug:       app,
		TargetEnvironmentSlug: target,
		Desired:               parsed.Desired,
		Body:                  parsed.Body,
		DesiredPayloadHash:    parsed.DesiredPayloadHash,
		IdempotencyKey:        key,
		ReceiptToken:          token,
	})
}

// seedExactReplaceBefore seeds the golden "before" state on prod through the
// P2-006 store: a.literal (de old, en Old), all-missing (en x), delete.me
// (en Delete, de Supprimer... using the standard locales en+de), modify.me
// (en Same, de Ancien).
func (f *p4_007Fixture) seedExactReplaceBefore(t *testing.T, applicationID string) {
	t.Helper()
	bg := context.Background()
	put := func(ns, key, locale, value string) {
		t.Helper()
		if _, err := f.crud.translations.PutValue(bg, applicationID, "prod", ns, key, locale, value); err != nil {
			t.Fatalf("PutValue %s/%s/%s: %v", ns, key, locale, err)
		}
	}
	put("app", "a.literal", "en", "Old")
	put("app", "a.literal", "de", "old")
	put("app", "all-missing", "en", "x")
	put("app", "delete.me", "en", "Delete")
	put("app", "delete.me", "de", "Loeschen")
	put("app", "modify.me", "en", "Same")
	put("app", "modify.me", "de", "Ancien")
}

// goldenDesiredKeys returns the golden desired key set for the standard
// structure (locales en+de): a.literal modified (de → "", en → "Hello"),
// all-missing all-null (remains present), modify.me modified (de → "", en
// unchanged "Same"), new-key created (en "", de "Bonjour"), and delete.me
// OMITTED (deleted).
func goldenDesiredKeys() []desiredKeySpec {
	return []desiredKeySpec{
		{ns: "app", key: "a.literal", vals: map[string]*string{"en": str("Hello"), "de": str("")}},
		{ns: "app", key: "all-missing", vals: map[string]*string{"en": nil, "de": nil}},
		{ns: "app", key: "modify.me", vals: map[string]*string{"en": str("Same"), "de": str("")}},
		{ns: "app", key: "new-key", vals: map[string]*string{"en": str(""), "de": str("Bonjour")}},
	}
}

// readEnvCells reads one environment's complete cell set through independent
// store reads: "ns/key/locale" → value for present cells, and the key-presence
// set separately.
func (f *p4_007Fixture) readEnvCells(t *testing.T, applicationID, env string) (cells map[string]string, keys map[string]bool) {
	t.Helper()
	values, err := f.crud.translations.ListSnapshotValues(context.Background(), applicationID, env, nil)
	if err != nil {
		t.Fatalf("ListSnapshotValues(%s): %v", env, err)
	}
	cells = make(map[string]string, len(values))
	for _, value := range values {
		cells[value.NamespaceSlug+"/"+value.Key+"/"+value.Locale] = value.Value
	}
	keyRows, err := f.crud.translations.ListSnapshotKeys(context.Background(), applicationID, env, nil)
	if err != nil {
		t.Fatalf("ListSnapshotKeys(%s): %v", env, err)
	}
	keys = make(map[string]bool, len(keyRows))
	for _, key := range keyRows {
		keys[key.NamespaceSlug+"/"+key.Key] = true
	}
	return cells, keys
}

// requireTargetEqualsDesired proves the post-apply target exactly equals the
// desired payload by INDEPENDENT reads: every desired present cell stored
// with its exact text (empty string included), every desired null cell
// absent, every desired key present (all-null keys included), and every
// omitted key absent.
func (f *p4_007Fixture) requireTargetEqualsDesired(t *testing.T, applicationID, env string, keys []desiredKeySpec) {
	t.Helper()
	cells, keySet := f.readEnvCells(t, applicationID, env)
	desiredKeys := map[string]bool{}
	desiredCells := map[string]string{}
	for _, key := range keys {
		desiredKeys[key.ns+"/"+key.key] = true
		for locale, cell := range key.vals {
			if cell != nil {
				desiredCells[key.ns+"/"+key.key+"/"+locale] = *cell
			}
		}
	}
	for identity := range desiredKeys {
		if !keySet[identity] {
			t.Errorf("desired key %s absent from the target after apply", identity)
		}
	}
	for identity := range keySet {
		if !desiredKeys[identity] {
			t.Errorf("omitted key %s still present in the target after apply (omitted keys must delete)", identity)
		}
	}
	for identity, want := range desiredCells {
		got, ok := cells[identity]
		if !ok {
			t.Errorf("desired cell %s absent from the target after apply", identity)
			continue
		}
		if got != want {
			t.Errorf("cell %s = %q, want %q", identity, got, want)
		}
	}
	for identity := range cells {
		if _, ok := desiredCells[identity]; !ok {
			t.Errorf("cell %s = %q present in the target but null/absent in the desired state", identity, cells[identity])
		}
	}
}

// ---- golden apply/rollback/retry matrix cases ----

// exactReplaceGoldenApply proves the P3-006 golden successful-apply scenario
// made REAL on both backends: creations, modifications, deletions,
// missing/empty/all-null handling, and omitted-key deletion, with the
// post-apply target exactly equal to the desired state proven by independent
// reads, the target content revision advanced exactly once, exactly one
// environment-replaced outbox event committed in the same transaction, and
// the post-apply revision vector carried in the apply summary.
func exactReplaceGoldenApply(t *testing.T, ctx *Context) {
	fixture := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application, _, actor := fixture.setupExactReplaceApp(t, "acme")
	fixture.seedExactReplaceBefore(t, application.ID)
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")

	raw := buildDesiredPayload(t, "acme", "prod", contentRev, structRev, goldenDesiredKeys())
	parsed := parsePayload(t, raw)

	// Preview: the summary counts match the independently computed golden
	// expectations for this before/desired pair.
	preview := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", parsed)
	if preview.Status != 200 {
		t.Fatalf("preview status = %d code %q, want 200 (summary %s)", preview.Status, preview.Code, preview.Summary)
	}
	if preview.Receipt.Token == "" {
		t.Fatal("preview returned no receipt token")
	}
	result := preview.Plan.Diff.Result
	// Independent derivation of the expected counts for THIS scenario (the
	// repo-standard structure: locales en+de, namespaces app+admin; the
	// registered golden fixture scenario uses en/fr/de + web/empty and its
	// exact counts — 1/3/1 keys, 3/2/4 values, missing 6 — are pinned
	// byte-exactly against the fixture files by
	// internal/translations.TestExactReplaceGoldenChangeSet):
	//   before: a.literal{en Old, de old}, all-missing{en x}, delete.me{en
	//   Delete, de Loeschen}, modify.me{en Same, de Ancien}; desired:
	//   a.literal{en Hello, de ""}, all-missing{null,null}, modify.me{en
	//   Same, de ""}, new-key{en "", de Bonjour}; delete.me omitted.
	//   keys: created new-key (1); modified a.literal, all-missing,
	//   modify.me (3); deleted delete.me (1).
	//   values created (before absent → desired present): new-key en "",
	//   new-key de "Bonjour" (2). values modified (present → present,
	//   changed): a.literal en Old→Hello, a.literal de old→"", modify.me de
	//   Ancien→"" (3). values deleted (present → absent): all-missing en
	//   x→null, delete.me en, delete.me de (3).
	if result.CreatedKeys != 1 || result.ModifiedKeys != 3 || result.DeletedKeys != 1 {
		t.Errorf("key counts = %d/%d/%d, want 1/3/1", result.CreatedKeys, result.ModifiedKeys, result.DeletedKeys)
	}
	if result.CreatedValues != 2 || result.ModifiedValues != 3 || result.DeletedValues != 3 {
		t.Errorf("value counts = %d/%d/%d, want 2/3/3 (created new-key en+de; modified a.literal en+de and modify.me de; deleted all-missing en and delete.me en+de)", result.CreatedValues, result.ModifiedValues, result.DeletedValues)
	}
	// MissingValues: post-state missing cells of post-state-present keys —
	// all-missing keeps its key row with every value null (en+de = 2);
	// a.literal (en Hello, de ""), modify.me (en Same, de "") and new-key
	// (en "", de Bonjour) have no missing cell → 2.
	if result.MissingValues != 2 {
		t.Errorf("missingValues = %d, want 2", result.MissingValues)
	}
	if preview.Plan.Binding.Operation != receipts.OperationApplyExactReplace {
		t.Errorf("binding operation = %q, want applyExactReplace", preview.Plan.Binding.Operation)
	}
	if preview.Plan.Binding.SourceEnvironment != "" || preview.Plan.Binding.SourceContentRevision != "" {
		t.Errorf("exact-replace binding carries a source: %+v", preview.Plan.Binding)
	}
	if preview.Plan.Binding.DesiredPayloadHash != parsed.DesiredPayloadHash {
		t.Errorf("binding desiredPayloadHash = %q, want %q", preview.Plan.Binding.DesiredPayloadHash, parsed.DesiredPayloadHash)
	}

	// Apply with the previewed body and receipt.
	before := fixture.snapshotContent(t, ctx, application.ID)
	apply := fixture.exactReplaceApply(t, ctx, actor, "acme", "prod", preview.Receipt.Token, parsed)
	if apply.Status != 200 {
		t.Fatalf("apply status = %d code %q, want 200 (summary %s)", apply.Status, apply.Code, apply.Summary)
	}
	if apply.Result.Noop {
		t.Fatal("apply reported noop, want an actual-change apply")
	}
	// The post-apply target exactly equals the desired state (independent
	// reads): delete.me absent, new-key present, all-missing present with
	// every value null, a.literal de empty string, modify.me de empty string.
	fixture.requireTargetEqualsDesired(t, application.ID, "prod", goldenDesiredKeys())
	// The target content revision advanced exactly once.
	after := fixture.snapshotContent(t, ctx, application.ID)
	if after.prodRevision != before.prodRevision+1 {
		t.Errorf("prod content revision = %d, want %d (advanced exactly once)", after.prodRevision, before.prodRevision+1)
	}
	// Exactly ONE environment-replaced event committed in the same tx.
	if after.events != before.events+1 {
		t.Fatalf("outbox events = %d, want %d (exactly one)", after.events, before.events+1)
	}
	events := fixture.readStream(t, "acme", 0, 10)
	if len(events) != 1 {
		t.Fatalf("stream acme has %d events, want 1", len(events))
	}
	event := events[0]
	if event.Type != translations.EventTypeEnvironmentReplaced {
		t.Errorf("event type = %q, want environment-replaced", event.Type)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(event.Payload), &payload); err != nil {
		t.Fatalf("parse event payload: %v", err)
	}
	if payload["noop"] != false {
		t.Errorf("event noop = %v, want false", payload["noop"])
	}
	if _, ok := payload["sourceEnvironment"]; ok {
		t.Errorf("exact-replace event carries sourceEnvironment %v — exact replace has no source", payload["sourceEnvironment"])
	}
	if payload["desiredPayloadHash"] != parsed.DesiredPayloadHash {
		t.Errorf("event desiredPayloadHash = %v, want %q", payload["desiredPayloadHash"], parsed.DesiredPayloadHash)
	}
	if payload["targetEnvironment"] != "prod" {
		t.Errorf("event targetEnvironment = %v, want prod", payload["targetEnvironment"])
	}
	// The apply summary carries the post-apply revision vector (deliverable
	// 3: the client refreshes its snapshot from the apply response).
	if apply.Result.TargetVector.ContentRevision != strconv.FormatInt(after.prodRevision, 10) {
		t.Errorf("summary target content revision = %q, want %d", apply.Result.TargetVector.ContentRevision, after.prodRevision)
	}
	// The receipt was consumed exactly once.
	record, err := fixture.receipts.Lookup(context.Background(), preview.Receipt.Token)
	if err != nil {
		t.Fatalf("Lookup(receipt): %v", err)
	}
	if record == nil || record.ConsumedAt == nil {
		t.Error("receipt not marked consumed after the apply")
	}
}

// exactReplaceOmittedValidationRollsBack proves the DFF-007 completeness
// rejections roll back with zero writes, on both flows and with the
// registered recorded/fresh semantics: an omitted application namespace at
// PREVIEW is a fresh 400 desired_state_incomplete (phase-B plan computation,
// before any receipt issuance); an omitted locale in a key's values map is
// rejected grant-independently by the strict parser (the P4-006 ruling 6
// pre-primitive decode); an omitted namespace at APPLY is a RECORDED 400
// desired_state_incomplete (the registered golden matrix cases 1/2:
// executionStarts=1 — 400 is recordable and desired_state_incomplete is not
// a fresh-only code) that a same-key retry replays; and completeness takes
// precedence over structure staleness (a namespace added after the payload
// was built rejects 400, not 409). Every rejection leaves no content,
// revision, outbox, or receipt rows changed.
func exactReplaceOmittedValidationRollsBack(t *testing.T, ctx *Context) {
	fixture := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application, _, actor := fixture.setupExactReplaceApp(t, "acme")
	fixture.seedExactReplaceBefore(t, application.ID)
	contentRev, structRev := fixture.currentBasis(t, application.ID, "prod")

	// (a) Omitted namespace: the payload lists only "app", omitting "admin".
	omittedNS := buildDesiredPayloadOmittingNamespace(t, "acme", "prod", contentRev, structRev, goldenDesiredKeys(), "admin")
	parsed, err := translations.ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, omittedNS, "")
	if err != nil {
		t.Fatalf("parse omitted-namespace payload: %v", err)
	}
	before := fixture.snapshotContent(t, ctx, application.ID)
	_, err = fixture.service.PreviewExactReplace(context.Background(), actor, translations.ExactReplacePreviewCommand{
		ApplicationSlug:       "acme",
		TargetEnvironmentSlug: "prod",
		Desired:               parsed.Desired,
		Body:                  parsed.Body,
		DesiredPayloadHash:    parsed.DesiredPayloadHash,
		IdempotencyKey:        ctx.NextULID().String(),
	})
	requireServiceError(t, err, 400, translations.CodeDesiredStateIncomplete, "omitted-namespace preview")
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (b) Omitted locale in a key's values map: the parser rejects it
	// grant-independently (desired_state_incomplete) before any state read —
	// the strict pre-primitive decode the P4-006 ruling 6 mandates (the
	// desired-state schema declares every key values map must contain exactly
	// the payload's locale set).
	omittedLocale := buildDesiredPayloadOmittingLocale(t, "acme", "prod", contentRev, structRev, goldenDesiredKeys(), "app", "a.literal", "de")
	_, err = translations.ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, omittedLocale, "")
	requireServiceError(t, err, 400, translations.CodeDesiredStateIncomplete, "omitted-locale parse")
	fixture.requireUnchanged(t, ctx, application.ID, before)

	// (c) APPLY with an omitted-namespace payload (the registered golden
	// matrix cases 1/2 made real): the rejection is a RECORDED 400
	// desired_state_incomplete outcome — executionStarts=1 in the matrix,
	// because 400 is in the replay contract's recordableStatuses and
	// desired_state_incomplete is absent from freshStructuredErrorOnlyCodes —
	// with zero writes, and a same-key/same-payload retry REPLAYS the
	// recorded 400 (proving the recorded semantics, not a fresh error). The
	// receipt token comes from a real preview of the VALID payload (the
	// completeness re-verification runs before the receipt validation, so the
	// recorded 400 fires first — fail-closed precedence).
	validRaw := buildDesiredPayload(t, "acme", "prod", contentRev, structRev, goldenDesiredKeys())
	parsedValid := parsePayload(t, validRaw)
	tokenPreview := fixture.exactReplacePreview(t, ctx, actor, "acme", "prod", parsedValid)
	if tokenPreview.Status != 200 {
		t.Fatalf("token preview status = %d, want 200", tokenPreview.Status)
	}
	// Fresh snapshot AFTER the token preview (it issued a receipt row); the
	// rejected applies below must change nothing from here.
	beforeApply := fixture.snapshotContent(t, ctx, application.ID)
	applyKey := ctx.NextULID().String()
	applied, err := fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", tokenPreview.Receipt.Token, applyKey, parsed)
	if err != nil {
		t.Fatalf("omitted-namespace apply returned a fresh error, want a recorded outcome: %v", err)
	}
	if applied.Status != 400 || applied.Code != translations.CodeDesiredStateIncomplete {
		t.Errorf("omitted-namespace apply = %d %q, want 400 %s", applied.Status, applied.Code, translations.CodeDesiredStateIncomplete)
	}
	if applied.Replayed {
		t.Error("first omitted-namespace apply replayed, want a fresh recorded execution")
	}
	fixture.requireUnchanged(t, ctx, application.ID, beforeApply)
	replayed, err := fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", tokenPreview.Receipt.Token, applyKey, parsed)
	if err != nil {
		t.Fatalf("omitted-namespace apply replay returned a fresh error, want the recorded replay: %v", err)
	}
	if !replayed.Replayed || replayed.Status != 400 || replayed.Code != translations.CodeDesiredStateIncomplete {
		t.Errorf("omitted-namespace apply replay = replayed %v %d %q, want replayed 400 %s", replayed.Replayed, replayed.Status, replayed.Code, translations.CodeDesiredStateIncomplete)
	}
	fixture.requireUnchanged(t, ctx, application.ID, beforeApply)

	// (d) Completeness takes precedence over structure staleness (the
	// contract model checks completeness before the revision checks): build a
	// VALID payload, then add a namespace — the structure revision advances
	// AND the payload now omits an application namespace. The apply must
	// reject with the recorded 400 desired_state_incomplete (completeness),
	// not the 409 structure-staleness classification.
	if _, err := fixture.crud.namespaces.Add(context.Background(), application.ID, "extra", "Name extra"); err != nil {
		t.Fatalf("add namespace: %v", err)
	}
	beforePrecedence := fixture.snapshotContent(t, ctx, application.ID)
	precedence, err := fixture.exactReplaceApplyWithKey(t, actor, "acme", "prod", tokenPreview.Receipt.Token, ctx.NextULID().String(), parsedValid)
	if err != nil {
		t.Fatalf("precedence apply returned a fresh error, want a recorded outcome: %v", err)
	}
	if precedence.Status != 400 || precedence.Code != translations.CodeDesiredStateIncomplete {
		t.Errorf("completeness-precedence apply = %d %q, want 400 %s (completeness before structure staleness)", precedence.Status, precedence.Code, translations.CodeDesiredStateIncomplete)
	}
	fixture.requireUnchanged(t, ctx, application.ID, beforePrecedence)

	// (e) THE REAL omitted_locale flow case (the registered golden matrix
	// case, fixed per ruling M-8a): the payload-level locale omission — the
	// payload's locales list omits an APPLICATION locale (de) while every
	// key's values map exactly matches the payload's own locale set (so the
	// B-1 parser set check passes and the rejection reaches the service
	// completeness re-verification, executionStarts=1 as the matrix
	// expects). The per-key values-map omission shape of sub-case (b) is
	// parser-fresh by design (the strict parser rejects it before any state
	// read); the matrix's recorded-400 semantics are proven here with the
	// payload-level shape. Apply under a real receipt (minted from the VALID
	// payload — completeness is re-verified before the receipt validation,
	// so the recorded 400 fires first) → recorded 400
	// desired_state_incomplete, zero writes, and a same-key retry REPLAYS
	// the recorded 400. A FRESH fixture/application isolates this sub-case
	// from sub-case (d)'s added "extra" namespace.
	fixture5 := newP4_007Fixture(t, ctx, p4_007Hooks{})
	application5, _, actor5 := fixture5.setupExactReplaceApp(t, "acme5")
	fixture5.seedExactReplaceBefore(t, application5.ID)
	contentRevE, structRevE := fixture5.currentBasis(t, application5.ID, "prod")
	omittedAppLocaleKeys := []erFixKeySpec{
		{ns: "app", key: "a.literal", vals: map[string]*string{"en": str("Hello")}},
		{ns: "app", key: "all-missing", vals: map[string]*string{"en": nil}},
		{ns: "app", key: "modify.me", vals: map[string]*string{"en": str("Same")}},
		{ns: "app", key: "new-key", vals: map[string]*string{"en": str("")}},
	}
	validRawE := buildDesiredPayload(t, "acme5", "prod", contentRevE, structRevE, goldenDesiredKeys())
	parsedValidE := parsePayload(t, validRawE)
	tokenPreviewE := fixture5.exactReplacePreview(t, ctx, actor5, "acme5", "prod", parsedValidE)
	if tokenPreviewE.Status != 200 {
		t.Fatalf("token preview E status = %d code %q, want 200", tokenPreviewE.Status, tokenPreviewE.Code)
	}
	omittedAppLocaleRaw := buildERDesiredJSON(t, "acme5", "prod", contentRevE, structRevE,
		[]string{"en"}, []string{"admin", "app"}, omittedAppLocaleKeys)
	omittedAppLocaleParsed, perr := translations.ParseDesiredStatePayload(context.Background(), idempotency.MediaTypeCanonicalJSON, omittedAppLocaleRaw, "")
	if perr != nil {
		t.Fatalf("parse payload-level omitted-locale payload (want the parser to accept it): %v", perr)
	}
	beforeE := fixture5.snapshotContent(t, ctx, application5.ID)
	applyKeyE := ctx.NextULID().String()
	appliedE, err := fixture5.exactReplaceApplyWithKey(t, actor5, "acme5", "prod", tokenPreviewE.Receipt.Token, applyKeyE, omittedAppLocaleParsed)
	if err != nil {
		t.Fatalf("payload-level omitted-locale apply returned a fresh error, want a recorded outcome: %v", err)
	}
	if appliedE.Status != 400 || appliedE.Code != translations.CodeDesiredStateIncomplete {
		t.Errorf("payload-level omitted-locale apply = %d %q, want 400 %s", appliedE.Status, appliedE.Code, translations.CodeDesiredStateIncomplete)
	}
	if appliedE.Replayed {
		t.Error("first payload-level omitted-locale apply replayed, want a fresh recorded execution")
	}
	fixture5.requireUnchanged(t, ctx, application5.ID, beforeE)
	replayedE, err := fixture5.exactReplaceApplyWithKey(t, actor5, "acme5", "prod", tokenPreviewE.Receipt.Token, applyKeyE, omittedAppLocaleParsed)
	if err != nil {
		t.Fatalf("payload-level omitted-locale replay returned a fresh error, want the recorded replay: %v", err)
	}
	if !replayedE.Replayed || replayedE.Status != 400 || replayedE.Code != translations.CodeDesiredStateIncomplete {
		t.Errorf("payload-level omitted-locale replay = replayed %v %d %q, want replayed 400 %s", replayedE.Replayed, replayedE.Status, replayedE.Code, translations.CodeDesiredStateIncomplete)
	}
	fixture5.requireUnchanged(t, ctx, application5.ID, beforeE)
}

// buildDesiredPayloadOmittingNamespace renders a desired payload that omits
// one application namespace (the DFF-007 validation case).
// buildDesiredPayloadFiltered renders the canonical desired-state JSON payload
// with an omit filter applied during rendering (P4-007 fix round, quality
// minor 7: the shared rendering is factored ONCE — the omitting-namespace and
// omitting-locale helpers are thin wrappers over it). The filter receives
// (namespace, key, locale); returning true skips that element. Keys are sorted
// ascending within each namespace (the canonical order the strict parser
// enforces).
func buildDesiredPayloadFiltered(t *testing.T, appSlug, envSlug, contentRevision, structureRevision string, keys []desiredKeySpec, omit func(ns, key, locale string) bool) []byte {
	t.Helper()
	locales := []string{"en", "de"}
	namespaceSet := map[string][]desiredKeySpec{}
	for _, key := range keys {
		namespaceSet[key.ns] = append(namespaceSet[key.ns], key)
	}
	namespaces := []string{"admin", "app"} // ASCII-sorted application namespaces
	namespaceObjects := make([]any, 0, len(namespaces))
	for _, ns := range namespaces {
		if omit(ns, "", "") {
			continue
		}
		nsKeys := append([]desiredKeySpec(nil), namespaceSet[ns]...)
		for i := 1; i < len(nsKeys); i++ {
			for j := i; j > 0 && nsKeys[j].key < nsKeys[j-1].key; j-- {
				nsKeys[j], nsKeys[j-1] = nsKeys[j-1], nsKeys[j]
			}
		}
		keyObjects := make([]any, 0, len(nsKeys))
		for _, key := range nsKeys {
			values := canonical.Object{}
			for _, locale := range locales {
				if omit(ns, key.key, locale) {
					continue
				}
				cell := key.vals[locale]
				if cell == nil {
					values[locale] = nil
				} else {
					values[locale] = *cell
				}
			}
			keyObjects = append(keyObjects, canonical.Object{"key": key.key, "values": values})
		}
		namespaceObjects = append(namespaceObjects, canonical.Object{"slug": ns, "keys": keyObjects})
	}
	raw, err := canonical.Marshal(canonical.Object{
		"schemaVersion":             1,
		"kind":                      "desired-state",
		"target":                    canonical.Object{"application": appSlug, "environment": envSlug},
		"expectedContentRevision":   contentRevision,
		"expectedStructureRevision": structureRevision,
		"locales":                   locales,
		"namespaces":                namespaceObjects,
	})
	if err != nil {
		t.Fatalf("marshal desired payload: %v", err)
	}
	return raw
}

// buildDesiredPayloadOmittingNamespace renders a desired payload that omits
// one application namespace (the DFF-007 validation case).
func buildDesiredPayloadOmittingNamespace(t *testing.T, appSlug, envSlug, contentRevision, structureRevision string, keys []desiredKeySpec, omit string) []byte {
	t.Helper()
	return buildDesiredPayloadFiltered(t, appSlug, envSlug, contentRevision, structureRevision, keys,
		func(ns, key, locale string) bool { return key == "" && ns == omit })
}

// buildDesiredPayloadOmittingLocale renders a desired payload whose named key
// omits one locale from its values map (the DFF-007 validation case).
func buildDesiredPayloadOmittingLocale(t *testing.T, appSlug, envSlug, contentRevision, structureRevision string, keys []desiredKeySpec, ns, keyName, omitLocale string) []byte {
	t.Helper()
	return buildDesiredPayloadFiltered(t, appSlug, envSlug, contentRevision, structureRevision, keys,
		func(nsx, key, locale string) bool {
			return key != "" && nsx == ns && key == keyName && locale == omitLocale
		})
}
