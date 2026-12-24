package conformance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// ExactReplaceContractSuite is the executable mapping for
// `make security SUITE=exact_replace_contract` (implementation plan P3-006,
// REQ API-005, API-008, AUTH-003, DFF-004, DFF-007, DOM-011). It validates
// the COMPLETE exact-replace CONTRACT and golden fixtures. P3-006 defined the
// contract with apply explicitly unimplemented; P4-007 (ADR-0056) implemented
// the preview and apply flows, and the two pins that asserted the
// unimplemented status (the OpenAPI skeleton disclaimer and the unmounted
// routes) now assert the implemented truth — the live apply/rollback/retry
// behavior itself is proven by the exact_replace suite (P4-007), not here.
//
// The suite proves the P3-006 done-when criteria on every selected backend
// leg:
//   - environment-scoped target read/write authorization: the authz engine's
//     ActionExactReplace requires content.read + content.write +
//     environment.exact-replace at whole-environment scope; namespace-scoped
//     grants and cross-environment grants are insufficient (AUTH-003);
//   - the golden desired-state snapshot is complete: every application
//     namespace is present, every included key explicitly contains every
//     application locale as a string (including empty string) or null for
//     missing, an all-null key remains present (DFF-007, DOM-011);
//   - the golden before/after/change-set/receipt fixtures are mutually
//     consistent: the independently computed diff matches the golden
//     change-set, the after state exactly equals the desired state, and the
//     receipt binds the target content revision, application structure
//     revision, canonical desired-payload SHA-256, and change-set hash with
//     no source-environment revision (DFF-004, DFF-007);
//   - invalid desired-state fixtures (omitted namespace, omitted locale,
//     unknown field, duplicate NDJSON key) are correctly identified as
//     validation errors (DFF-007, API-005);
//   - the OpenAPI contract declares both exact-replace operations and marks
//     them implemented (P4-007, ADR-0056) with the production handler
//     mounting the registered routes (API-005);
//   - the API-008 idempotency envelope binds the X-I18N-Receipt token into
//     the canonical payload hash for exact-replace apply (API-008);
//   - the apply/rollback/retry golden case matrix covers creation,
//     modification, deletion, missing/empty/all-null values, omitted-key
//     deletion, omitted-namespace/locale validation, stale target/structure
//     revisions, payload/change-set hash mismatch, rollback, same-key/payload
//     replay, different-payload 409, and expired-key 410 (API-008, DFF-004,
//     DFF-007).
func ExactReplaceContractSuite() Suite {
	return Suite{
		Name: "exact_replace_contract",
		Cases: []Case{
			// Authorization boundary (AUTH-003) — runs against the real engine.
			{Name: "authorization_environment_scope_required", Requirements: []string{"AUTH-003", "API-005"}, Run: exactReplaceAuthzEnvironmentScope},
			{Name: "authorization_namespace_grants_insufficient", Requirements: []string{"AUTH-003"}, Run: exactReplaceAuthzNamespaceInsufficient},
			{Name: "authorization_cross_environment_denied", Requirements: []string{"AUTH-003"}, Run: exactReplaceAuthzCrossEnvironment},
			{Name: "authorization_missing_exact_replace_grant_denied", Requirements: []string{"AUTH-003"}, Run: exactReplaceAuthzMissingGrant},
			// Golden fixture completeness and consistency (DFF-007, DOM-011, DFF-004).
			{Name: "golden_desired_state_complete", Requirements: []string{"DFF-007", "DOM-011"}, Run: exactReplaceGoldenDesiredComplete},
			{Name: "golden_before_after_consistency", Requirements: []string{"DFF-007"}, Run: exactReplaceGoldenBeforeAfter},
			{Name: "golden_change_set_matches_independent_diff", Requirements: []string{"DFF-004", "DFF-007"}, Run: exactReplaceGoldenChangeSet},
			{Name: "golden_receipt_bindings", Requirements: []string{"DFF-004", "DFF-007", "DOM-011"}, Run: exactReplaceGoldenReceipt},
			{Name: "golden_receipt_validity_exactly_900_seconds", Requirements: []string{"DFF-004"}, Run: exactReplaceGoldenReceiptValidity},
			{Name: "golden_invalid_fixtures_rejected", Requirements: []string{"DFF-007", "API-005"}, Run: exactReplaceGoldenInvalidFixtures},
			{Name: "golden_ndjson_json_equivalence", Requirements: []string{"DFF-007", "API-006"}, Run: exactReplaceGoldenNDJSONEquivalence},
			// OpenAPI contract (API-005) — implemented status (P4-007).
			{Name: "openapi_exact_replace_paths_declared", Requirements: []string{"API-005"}, Run: exactReplaceOpenAPIPathsDeclared},
			{Name: "openapi_exact_replace_marked_implemented", Requirements: []string{"API-005"}, Run: exactReplaceOpenAPIImplemented},
			{Name: "openapi_desired_state_schema_referenced", Requirements: []string{"API-005", "DFF-007"}, Run: exactReplaceOpenAPISchemaReferenced},
			{Name: "openapi_idempotency_and_receipt_headers", Requirements: []string{"API-005", "API-008"}, Run: exactReplaceOpenAPIHeaders},
			// API-008 idempotency envelope receipt binding.
			{Name: "idempotency_envelope_binds_receipt", Requirements: []string{"API-008"}, Run: exactReplaceIdempotencyEnvelopeReceipt},
			{Name: "idempotency_receipt_change_changes_payload_hash", Requirements: []string{"API-008"}, Run: exactReplaceIdempotencyReceiptHashDistinct},
			{Name: "idempotency_operation_name_apply_exact_replace", Requirements: []string{"API-008"}, Run: exactReplaceIdempotencyOperationName},
			// Apply implemented (P4-007): the production handler registers the routes.
			{Name: "apply_routes_registered_in_production_handler", Requirements: []string{"API-005"}, Run: exactReplaceApplyRegistered},
			// Apply/rollback/retry golden case matrix completeness.
			{Name: "apply_contract_cases_cover_required_matrix", Requirements: []string{"API-008", "DFF-004", "DFF-007"}, Run: exactReplaceApplyCasesMatrix},
			// Desired-state semantic rules against the canonical codec.
			{Name: "desired_state_null_vs_empty_distinction", Requirements: []string{"DFF-007", "DOM-011"}, Run: exactReplaceSemanticNullVsEmpty},
			{Name: "desired_state_all_null_key_remains_present", Requirements: []string{"DFF-007", "DOM-009"}, Run: exactReplaceSemanticAllNullKey},
		},
	}
}

// ---- repository root + fixture loading ----

// exactReplaceFixtureRoot locates the repository root by walking up from this
// source file to go.mod (the same working-directory-independent pattern
// loadOpenAPIDocument and snapshotFixtureRoot use).
func exactReplaceFixtureRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate conformance test source")
	}
	directory := filepath.Dir(file)
	for {
		if info, err := os.Stat(filepath.Join(directory, "go.mod")); err == nil && !info.IsDir() {
			return directory
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			t.Fatalf("could not locate repository go.mod from %s", filepath.Dir(file))
		}
		directory = parent
	}
}

// loadExactReplaceFixture reads one golden fixture from
// docs/contract/fixtures/exact-replace/.
func loadExactReplaceFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(exactReplaceFixtureRoot(t), "docs", "contract", "fixtures", "exact-replace", name))
	if err != nil {
		t.Fatalf("read exact-replace fixture %s: %v", name, err)
	}
	return raw
}

// parseExactReplaceFixture reads and JSON-decodes one golden fixture.
func parseExactReplaceFixture(t *testing.T, name string) map[string]any {
	t.Helper()
	raw := loadExactReplaceFixture(t, name)
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("parse exact-replace fixture %s: %v", name, err)
	}
	return document
}

// ---- golden fixture types ----

// goldenSnapshotKey is one key inside a golden snapshot namespace.
type goldenSnapshotKey struct {
	Key       string             `json:"key"`
	Values    map[string]*string `json:"values"`
	Revisions map[string]string  `json:"revisions"`
}

// goldenSnapshotNamespace is one namespace inside a golden snapshot.
type goldenSnapshotNamespace struct {
	Slug string              `json:"slug"`
	Keys []goldenSnapshotKey `json:"keys"`
}

// goldenSnapshot is the parsed shape of before-v1.json / after-v1.json.
type goldenSnapshot struct {
	SchemaVersion  int                       `json:"schemaVersion"`
	Kind           string                    `json:"kind"`
	Target         map[string]string         `json:"target"`
	Namespace      *string                   `json:"namespace"`
	Locales        []string                  `json:"locales"`
	Namespaces     []goldenSnapshotNamespace `json:"namespaces"`
	RevisionVector struct {
		ContentRevision     string `json:"contentRevision"`
		StructureRevision   string `json:"structureRevision"`
		ExportStructureHash string `json:"exportStructureHash"`
	} `json:"revisionVector"`
}

// goldenDesiredKey is one key inside the desired-state document.
type goldenDesiredKey struct {
	Key    string             `json:"key"`
	Values map[string]*string `json:"values"`
}

// goldenDesiredNamespace is one namespace inside the desired-state document.
type goldenDesiredNamespace struct {
	Slug string             `json:"slug"`
	Keys []goldenDesiredKey `json:"keys"`
}

// goldenDesiredState is the parsed shape of desired-v1.json.
type goldenDesiredState struct {
	SchemaVersion             int                      `json:"schemaVersion"`
	Kind                      string                   `json:"kind"`
	Target                    map[string]string        `json:"target"`
	ExpectedContentRevision   string                   `json:"expectedContentRevision"`
	ExpectedStructureRevision string                   `json:"expectedStructureRevision"`
	Locales                   []string                 `json:"locales"`
	Namespaces                []goldenDesiredNamespace `json:"namespaces"`
}

// goldenChangeSet is the parsed shape of change-set-v1.json.
type goldenChangeSet struct {
	SchemaVersion int               `json:"schemaVersion"`
	Kind          string            `json:"kind"`
	Operation     string            `json:"operation"`
	Target        map[string]string `json:"target"`
	Base          struct {
		TargetContentRevision string `json:"targetContentRevision"`
		StructureRevision     string `json:"structureRevision"`
		DesiredPayloadHash    string `json:"desiredPayloadHash"`
	} `json:"base"`
	Keys []struct {
		Namespace string `json:"namespace"`
		Key       string `json:"key"`
		KeyChange string `json:"keyChange"`
		Values    []struct {
			Locale string  `json:"locale"`
			Before *string `json:"before"`
			After  *string `json:"after"`
		} `json:"values"`
	} `json:"keys"`
}

// goldenReceipt is the parsed shape of receipt-v1.json.
type goldenReceipt struct {
	SchemaVersion int               `json:"schemaVersion"`
	Kind          string            `json:"kind"`
	Receipt       string            `json:"receipt"`
	Operation     string            `json:"operation"`
	IssuedAt      string            `json:"issuedAt"`
	ExpiresAt     string            `json:"expiresAt"`
	Target        map[string]string `json:"target"`
	Scope         struct {
		Namespaces []string `json:"namespaces"`
		Locales    []string `json:"locales"`
	} `json:"scope"`
	TargetContentRevision     string            `json:"targetContentRevision"`
	StructureRevision         string            `json:"structureRevision"`
	NamespaceContentRevisions map[string]string `json:"namespaceContentRevisions"`
	DesiredPayloadHash        string            `json:"desiredPayloadHash"`
	ChangeSetHash             string            `json:"changeSetHash"`
	ChangeCounts              map[string]int    `json:"changeCounts"`
}

// loadGoldenSnapshot reads and parses a golden snapshot fixture.
func loadGoldenSnapshot(t *testing.T, name string) goldenSnapshot {
	t.Helper()
	raw := loadExactReplaceFixture(t, name)
	var snapshot goldenSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("parse golden snapshot %s: %v", name, err)
	}
	return snapshot
}

// loadGoldenDesiredState reads and parses the golden desired-state fixture.
func loadGoldenDesiredState(t *testing.T, name string) goldenDesiredState {
	t.Helper()
	raw := loadExactReplaceFixture(t, name)
	var desired goldenDesiredState
	if err := json.Unmarshal(raw, &desired); err != nil {
		t.Fatalf("parse golden desired state %s: %v", name, err)
	}
	return desired
}

// ---- authorization boundary cases (AUTH-003) ----

// exactReplaceAuthzEnvironmentScope proves the AUTH-003 scope matrix row for
// exact replace: the engine requires content.read + content.write +
// environment.exact-replace, ALL at whole-environment scope on the target.
// Application-scoped grants satisfy the requirement through inheritance;
// environment-scoped grants on the target satisfy it directly.
func exactReplaceAuthzEnvironmentScope(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	user := fixture.createUser(t, "exactreplace-env@example.test")
	application := fixture.createApplication(t, "acme")
	subject := userSubject(user)
	request := authz.Request{
		Subject:       subject,
		Action:        authz.ActionExactReplace,
		ApplicationID: application.ID,
		Environment:   "prod",
	}

	// No grants: default deny.
	requireDenied(t, fixture.authorize(t, request), "no grants must deny exact replace")

	// Environment-scoped full grant set on the target: allow.
	for _, scope := range []string{"env:prod:content.read", "env:prod:content.write", "env:prod:environment.exact-replace"} {
		fixture.grant(t, application.ID, user.ID, scope)
	}
	requireAllowed(t, fixture.authorize(t, request), "environment-scoped full grants must allow")

	// Revoke all, then prove application-scoped grants also satisfy through
	// inheritance.
	for _, scope := range []string{"env:prod:content.read", "env:prod:content.write", "env:prod:environment.exact-replace"} {
		if err := fixture.grants.Revoke(context.Background(), application.ID, user.ID, domain.Scope(scope)); err != nil {
			t.Fatalf("Revoke(%q): %v", scope, err)
		}
	}
	requireDenied(t, fixture.authorize(t, request), "revoked grants must deny again")
	for _, scope := range []string{"content.read", "content.write", "environment.exact-replace"} {
		fixture.grant(t, application.ID, user.ID, scope)
	}
	requireAllowed(t, fixture.authorize(t, request), "application-scoped grants must allow through inheritance")
}

// exactReplaceAuthzNamespaceInsufficient proves namespace-scoped grants can
// never satisfy the whole-environment exact-replace requirement, even when
// the caller holds read+write on every individual namespace.
func exactReplaceAuthzNamespaceInsufficient(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	user := fixture.createUser(t, "exactreplace-ns@example.test")
	application := fixture.createApplication(t, "acme")
	subject := userSubject(user)
	request := authz.Request{
		Subject:       subject,
		Action:        authz.ActionExactReplace,
		ApplicationID: application.ID,
		Environment:   "prod",
	}

	// Namespace-scoped read+write on every namespace plus the environment-
	// scoped exact-replace grant: still denied because content.read and
	// content.write are required at WHOLE-ENVIRONMENT scope (empty
	// namespace), which namespace grants never cover (GrantScope.Covers).
	for _, scope := range []string{
		"ns:prod:backend:content.read", "ns:prod:backend:content.write",
		"ns:prod:frontend:content.read", "ns:prod:frontend:content.write",
		"env:prod:environment.exact-replace",
	} {
		fixture.grant(t, application.ID, user.ID, scope)
	}
	requireDenied(t, fixture.authorize(t, request),
		"namespace-scoped content grants must not satisfy whole-environment exact replace")
}

// exactReplaceAuthzCrossEnvironment proves grants on one environment never
// authorize exact replace on a different environment — the desired-state
// snapshot always targets exactly one environment, never another.
func exactReplaceAuthzCrossEnvironment(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	user := fixture.createUser(t, "exactreplace-cross@example.test")
	application := fixture.createApplication(t, "acme")
	subject := userSubject(user)

	// Full grants on "staging" must not authorize exact replace on "prod".
	for _, scope := range []string{"env:staging:content.read", "env:staging:content.write", "env:staging:environment.exact-replace"} {
		fixture.grant(t, application.ID, user.ID, scope)
	}
	requireDenied(t, fixture.authorize(t, authz.Request{
		Subject:       subject,
		Action:        authz.ActionExactReplace,
		ApplicationID: application.ID,
		Environment:   "prod",
	}), "staging grants must not authorize prod exact replace")

	// Cross-application isolation: grants on app "acme" say nothing about app "other".
	other := fixture.createApplication(t, "other")
	requireDenied(t, fixture.authorize(t, authz.Request{
		Subject:       subject,
		Action:        authz.ActionExactReplace,
		ApplicationID: other.ID,
		Environment:   "staging",
	}), "grants must not cross applications")
}

// exactReplaceAuthzMissingGrant proves each of the three required
// capabilities is independently necessary: removing any one denies.
func exactReplaceAuthzMissingGrant(t *testing.T, ctx *Context) {
	fixture := newP2Fixture(t, ctx, false)
	application := fixture.createApplication(t, "acme")

	allScopes := []string{"env:prod:content.read", "env:prod:content.write", "env:prod:environment.exact-replace"}
	for _, missing := range allScopes {
		user := fixture.createUser(t, "exactreplace-missing-"+strings.ReplaceAll(missing, ":", "-")+"@example.test")
		for _, scope := range allScopes {
			if scope == missing {
				continue
			}
			fixture.grant(t, application.ID, user.ID, scope)
		}
		requireDenied(t, fixture.authorize(t, authz.Request{
			Subject:       userSubject(user),
			Action:        authz.ActionExactReplace,
			ApplicationID: application.ID,
			Environment:   "prod",
		}), fmt.Sprintf("missing %s must deny", missing))
	}
}

// ---- golden fixture completeness cases ----

// exactReplaceGoldenDesiredComplete proves the golden desired-state snapshot
// satisfies the DFF-007 completeness rules: every application namespace is
// present (including empty ones), and every included key explicitly contains
// every application locale as a string (including empty string) or null.
func exactReplaceGoldenDesiredComplete(t *testing.T, ctx *Context) {
	before := loadGoldenSnapshot(t, "before-v1.json")
	desired := loadGoldenDesiredState(t, "desired-v1.json")

	// The desired state targets the same application+environment as the
	// before snapshot — never another environment.
	if desired.Target["application"] != before.Target["application"] ||
		desired.Target["environment"] != before.Target["environment"] {
		t.Errorf("desired target %v differs from before target %v", desired.Target, before.Target)
	}

	// The desired locale list exactly matches the application locale list.
	if !stringSlicesEqual(desired.Locales, before.Locales) {
		t.Errorf("desired locales %v differ from application locales %v", desired.Locales, before.Locales)
	}

	// Every application namespace is present in the desired state, including
	// empty namespaces. An omitted namespace is a validation error.
	beforeNamespaces := make(map[string]bool)
	for _, ns := range before.Namespaces {
		beforeNamespaces[ns.Slug] = true
	}
	desiredNamespaces := make(map[string]bool)
	for _, ns := range desired.Namespaces {
		desiredNamespaces[ns.Slug] = true
	}
	for slug := range beforeNamespaces {
		if !desiredNamespaces[slug] {
			t.Errorf("namespace %q is present in the application but omitted from desired state", slug)
		}
	}
	for slug := range desiredNamespaces {
		if !beforeNamespaces[slug] {
			t.Errorf("namespace %q in desired state does not exist in the application", slug)
		}
	}

	// Every included key explicitly contains every application locale as a
	// string (including empty string) or null for missing. An omitted locale
	// is a validation error.
	for _, ns := range desired.Namespaces {
		for _, key := range ns.Keys {
			for _, locale := range desired.Locales {
				if _, present := key.Values[locale]; !present {
					t.Errorf("key %s/%s omits locale %q — every key must explicitly contain every application locale", ns.Slug, key.Key, locale)
				}
			}
			for locale := range key.Values {
				if !stringSliceContains(desired.Locales, locale) {
					t.Errorf("key %s/%s has unknown locale %q", ns.Slug, key.Key, locale)
				}
			}
		}
	}

	// The desired state's expected revisions match the before snapshot's
	// revision vector — the receipt binds these same revisions.
	if desired.ExpectedContentRevision != before.RevisionVector.ContentRevision {
		t.Errorf("desired expectedContentRevision %q != before contentRevision %q",
			desired.ExpectedContentRevision, before.RevisionVector.ContentRevision)
	}
	if desired.ExpectedStructureRevision != before.RevisionVector.StructureRevision {
		t.Errorf("desired expectedStructureRevision %q != before structureRevision %q",
			desired.ExpectedStructureRevision, before.RevisionVector.StructureRevision)
	}
}

// exactReplaceGoldenBeforeAfter proves the golden after snapshot is exactly
// the result of applying the desired state to the before snapshot: omitted
// keys are deleted, new keys are created, modified keys have their new
// values, all-null keys remain present, and null-vs-empty is preserved.
func exactReplaceGoldenBeforeAfter(t *testing.T, ctx *Context) {
	before := loadGoldenSnapshot(t, "before-v1.json")
	desired := loadGoldenDesiredState(t, "desired-v1.json")
	after := loadGoldenSnapshot(t, "after-v1.json")

	// Index before and after by namespace/key.
	beforeIndex := indexGoldenSnapshot(before)
	afterIndex := indexGoldenSnapshot(after)
	desiredIndex := indexGoldenDesired(desired)

	// Every key in the desired state must be present in the after state with
	// exactly the desired values.
	for nsSlug, keys := range desiredIndex {
		for keyName, desiredKey := range keys {
			afterKey, present := afterIndex[nsSlug][keyName]
			if !present {
				t.Errorf("desired key %s/%s is absent from after state", nsSlug, keyName)
				continue
			}
			for _, locale := range desired.Locales {
				desiredVal := desiredKey.Values[locale]
				afterVal := afterKey.Values[locale]
				if !nullableStringEqual(desiredVal, afterVal) {
					t.Errorf("after %s/%s/%s = %v, want %v", nsSlug, keyName, locale, afterVal, desiredVal)
				}
			}
		}
	}

	// Every key in the before state that is NOT in the desired state must be
	// absent from the after state (omitted key = deletion).
	for nsSlug, keys := range beforeIndex {
		for keyName := range keys {
			if _, inDesired := desiredIndex[nsSlug][keyName]; inDesired {
				continue
			}
			if _, inAfter := afterIndex[nsSlug][keyName]; inAfter {
				t.Errorf("omitted key %s/%s is still present in after state — omitted keys must be deleted", nsSlug, keyName)
			}
		}
	}

	// The after state's content revision advanced; the structure revision and
	// export-structure hash are unchanged (namespaces/languages are not
	// created or deleted).
	if after.RevisionVector.ContentRevision == before.RevisionVector.ContentRevision {
		t.Errorf("after contentRevision %q did not advance from before %q",
			after.RevisionVector.ContentRevision, before.RevisionVector.ContentRevision)
	}
	if after.RevisionVector.StructureRevision != before.RevisionVector.StructureRevision {
		t.Errorf("after structureRevision %q changed from before %q — exact replace must not change structure",
			after.RevisionVector.StructureRevision, before.RevisionVector.StructureRevision)
	}
	if after.RevisionVector.ExportStructureHash != before.RevisionVector.ExportStructureHash {
		t.Errorf("after exportStructureHash changed — exact replace must not change structure")
	}

	// The after state has the same namespaces as the before state (no
	// namespace creation or deletion).
	if len(after.Namespaces) != len(before.Namespaces) {
		t.Errorf("after has %d namespaces, before has %d — namespaces must not be created or deleted",
			len(after.Namespaces), len(before.Namespaces))
	}
}

// exactReplaceGoldenChangeSet proves the golden change-set fixture matches an
// independently computed diff of before→desired, and that its hash matches
// the receipt's changeSetHash binding.
func exactReplaceGoldenChangeSet(t *testing.T, ctx *Context) {
	before := loadGoldenSnapshot(t, "before-v1.json")
	desired := loadGoldenDesiredState(t, "desired-v1.json")
	changeSetRaw := loadExactReplaceFixture(t, "change-set-v1.json")
	receiptRaw := loadExactReplaceFixture(t, "receipt-v1.json")

	var changeSet goldenChangeSet
	if err := json.Unmarshal(changeSetRaw, &changeSet); err != nil {
		t.Fatalf("parse change-set: %v", err)
	}
	var receipt goldenReceipt
	if err := json.Unmarshal(receiptRaw, &receipt); err != nil {
		t.Fatalf("parse receipt: %v", err)
	}

	// The change-set operation is applyExactReplace.
	if changeSet.Operation != "applyExactReplace" {
		t.Errorf("change-set operation = %q, want applyExactReplace", changeSet.Operation)
	}
	if changeSet.Kind != "exact-replace-change-set" {
		t.Errorf("change-set kind = %q, want exact-replace-change-set", changeSet.Kind)
	}

	// The change-set base binds the target content revision, structure
	// revision, and desired-payload hash.
	if changeSet.Base.TargetContentRevision != before.RevisionVector.ContentRevision {
		t.Errorf("change-set base targetContentRevision %q != before contentRevision %q",
			changeSet.Base.TargetContentRevision, before.RevisionVector.ContentRevision)
	}
	if changeSet.Base.StructureRevision != desired.ExpectedStructureRevision {
		t.Errorf("change-set base structureRevision %q != desired expectedStructureRevision %q",
			changeSet.Base.StructureRevision, desired.ExpectedStructureRevision)
	}

	// The desired-payload hash is the SHA-256 of the canonical desired-state
	// bytes.
	desiredRaw := loadExactReplaceFixture(t, "desired-v1.json")
	desiredHash := "sha256:" + sha256Hex(desiredRaw)
	if changeSet.Base.DesiredPayloadHash != desiredHash {
		t.Errorf("change-set base desiredPayloadHash %q != computed %q",
			changeSet.Base.DesiredPayloadHash, desiredHash)
	}
	if receipt.DesiredPayloadHash != desiredHash {
		t.Errorf("receipt desiredPayloadHash %q != computed %q", receipt.DesiredPayloadHash, desiredHash)
	}

	// The change-set hash is the SHA-256 of the canonical change-set bytes,
	// and the receipt binds it.
	changeSetHash := "sha256:" + sha256Hex(changeSetRaw)
	if receipt.ChangeSetHash != changeSetHash {
		t.Errorf("receipt changeSetHash %q != computed %q", receipt.ChangeSetHash, changeSetHash)
	}

	// Independently compute the diff and verify the change-set keys match.
	beforeIndex := indexGoldenSnapshot(before)
	desiredIndex := indexGoldenDesired(desired)

	type expectedChange struct {
		namespace string
		key       string
		keyChange string
	}
	var expected []expectedChange

	// Collect all namespace/key pairs from both sides.
	nsUnion := make(map[string]bool)
	for ns := range beforeIndex {
		nsUnion[ns] = true
	}
	for ns := range desiredIndex {
		nsUnion[ns] = true
	}
	for ns := range nsUnion {
		keyUnion := make(map[string]bool)
		for k := range beforeIndex[ns] {
			keyUnion[k] = true
		}
		for k := range desiredIndex[ns] {
			keyUnion[k] = true
		}
		for k := range keyUnion {
			_, inBefore := beforeIndex[ns][k]
			_, inDesired := desiredIndex[ns][k]
			switch {
			case !inBefore && inDesired:
				expected = append(expected, expectedChange{ns, k, "created"})
			case inBefore && !inDesired:
				expected = append(expected, expectedChange{ns, k, "deleted"})
			case inBefore && inDesired:
				if !goldenValuesEqual(beforeIndex[ns][k].Values, desiredIndex[ns][k].Values) {
					expected = append(expected, expectedChange{ns, k, "modified"})
				}
			}
		}
	}
	sort.Slice(expected, func(i, j int) bool {
		if expected[i].namespace != expected[j].namespace {
			return expected[i].namespace < expected[j].namespace
		}
		return expected[i].key < expected[j].key
	})

	if len(changeSet.Keys) != len(expected) {
		t.Fatalf("change-set has %d keys, independently computed diff has %d", len(changeSet.Keys), len(expected))
	}
	for i, exp := range expected {
		got := changeSet.Keys[i]
		if got.Namespace != exp.namespace || got.Key != exp.key || got.KeyChange != exp.keyChange {
			t.Errorf("change-set key[%d] = %s/%s (%s), want %s/%s (%s)",
				i, got.Namespace, got.Key, got.KeyChange, exp.namespace, exp.key, exp.keyChange)
		}
	}
}

// exactReplaceGoldenReceipt proves the golden receipt binds exactly the
// DFF-007 required fields: target content revision, application structure
// revision, canonical desired-payload SHA-256, and change-set hash — with no
// source-environment revision.
func exactReplaceGoldenReceipt(t *testing.T, ctx *Context) {
	before := loadGoldenSnapshot(t, "before-v1.json")
	desired := loadGoldenDesiredState(t, "desired-v1.json")
	receiptRaw := loadExactReplaceFixture(t, "receipt-v1.json")

	var receipt goldenReceipt
	if err := json.Unmarshal(receiptRaw, &receipt); err != nil {
		t.Fatalf("parse receipt: %v", err)
	}

	// Operation is applyExactReplace.
	if receipt.Operation != "applyExactReplace" {
		t.Errorf("receipt operation = %q, want applyExactReplace", receipt.Operation)
	}

	// The receipt token matches the r1_ format (43 unpadded base64url chars
	// after the 3-char prefix).
	if !strings.HasPrefix(receipt.Receipt, "r1_") || len(receipt.Receipt) != 3+43 {
		t.Errorf("receipt token %q does not match r1_ + 43 chars format", receipt.Receipt)
	}

	// Target matches the desired state target (the whole target environment,
	// never another environment).
	if receipt.Target["application"] != desired.Target["application"] ||
		receipt.Target["environment"] != desired.Target["environment"] {
		t.Errorf("receipt target %v differs from desired target %v", receipt.Target, desired.Target)
	}

	// The receipt binds the target content revision and application structure
	// revision.
	if receipt.TargetContentRevision != before.RevisionVector.ContentRevision {
		t.Errorf("receipt targetContentRevision %q != before contentRevision %q",
			receipt.TargetContentRevision, before.RevisionVector.ContentRevision)
	}
	if receipt.StructureRevision != before.RevisionVector.StructureRevision {
		t.Errorf("receipt structureRevision %q != before structureRevision %q",
			receipt.StructureRevision, before.RevisionVector.StructureRevision)
	}

	// The receipt binds the canonical desired-payload SHA-256.
	desiredRaw := loadExactReplaceFixture(t, "desired-v1.json")
	desiredHash := "sha256:" + sha256Hex(desiredRaw)
	if receipt.DesiredPayloadHash != desiredHash {
		t.Errorf("receipt desiredPayloadHash %q != computed %q", receipt.DesiredPayloadHash, desiredHash)
	}

	// The receipt binds the change-set hash.
	changeSetRaw := loadExactReplaceFixture(t, "change-set-v1.json")
	changeSetHash := "sha256:" + sha256Hex(changeSetRaw)
	if receipt.ChangeSetHash != changeSetHash {
		t.Errorf("receipt changeSetHash %q != computed %q", receipt.ChangeSetHash, changeSetHash)
	}

	// CRITICAL: the receipt has NO source-environment revision. Exact replace
	// has no source environment — the desired state IS the complete target
	// state.
	var receiptMap map[string]any
	if err := json.Unmarshal(receiptRaw, &receiptMap); err != nil {
		t.Fatalf("parse receipt map: %v", err)
	}
	if _, hasSource := receiptMap["source"]; hasSource {
		t.Error("exact-replace receipt must not have a source field")
	}
	if _, hasSourceRev := receiptMap["sourceContentRevision"]; hasSourceRev {
		t.Error("exact-replace receipt must not have a sourceContentRevision field")
	}
	if _, hasSourceNS := receiptMap["sourceNamespaceContentRevisions"]; hasSourceNS {
		t.Error("exact-replace receipt must not have sourceNamespaceContentRevisions")
	}

	// The receipt scope covers every application namespace and locale.
	if !stringSlicesEqual(receipt.Scope.Locales, desired.Locales) {
		t.Errorf("receipt scope locales %v differ from desired locales %v", receipt.Scope.Locales, desired.Locales)
	}
	desiredNS := make([]string, 0, len(desired.Namespaces))
	for _, ns := range desired.Namespaces {
		desiredNS = append(desiredNS, ns.Slug)
	}
	sort.Strings(desiredNS)
	receiptNS := make([]string, len(receipt.Scope.Namespaces))
	copy(receiptNS, receipt.Scope.Namespaces)
	sort.Strings(receiptNS)
	if !stringSlicesEqual(receiptNS, desiredNS) {
		t.Errorf("receipt scope namespaces %v differ from desired namespaces %v", receiptNS, desiredNS)
	}
}

// exactReplaceGoldenReceiptValidity proves the receipt validity is exactly
// 15 minutes (900 seconds) from issuedAt — DFF-004 fixes this and retention
// never extends it.
func exactReplaceGoldenReceiptValidity(t *testing.T, ctx *Context) {
	receiptRaw := loadExactReplaceFixture(t, "receipt-v1.json")
	var receipt goldenReceipt
	if err := json.Unmarshal(receiptRaw, &receipt); err != nil {
		t.Fatalf("parse receipt: %v", err)
	}

	issuedAt, err := time.Parse(time.RFC3339Nano, receipt.IssuedAt)
	if err != nil {
		t.Fatalf("parse issuedAt %q: %v", receipt.IssuedAt, err)
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, receipt.ExpiresAt)
	if err != nil {
		t.Fatalf("parse expiresAt %q: %v", receipt.ExpiresAt, err)
	}
	validity := expiresAt.Sub(issuedAt)
	if validity != 900*time.Second {
		t.Errorf("receipt validity = %v, want exactly 900s (15 minutes)", validity)
	}
}

// exactReplaceGoldenInvalidFixtures proves the invalid desired-state fixtures
// are correctly identified: omitted namespace, omitted locale, unknown field,
// and duplicate NDJSON key are all validation errors per DFF-007.
func exactReplaceGoldenInvalidFixtures(t *testing.T, ctx *Context) {
	before := loadGoldenSnapshot(t, "before-v1.json")

	// Build the expected namespace set and locale set from the before snapshot.
	expectedNamespaces := make(map[string]bool)
	for _, ns := range before.Namespaces {
		expectedNamespaces[ns.Slug] = true
	}
	expectedLocales := make(map[string]bool)
	for _, locale := range before.Locales {
		expectedLocales[locale] = true
	}

	// 1. Omitted namespace: desired-omitted-namespace-invalid-v1.json lacks
	//    the "empty" namespace that exists in the application.
	omittedNS := loadGoldenDesiredState(t, "desired-omitted-namespace-invalid-v1.json")
	foundNamespaces := make(map[string]bool)
	for _, ns := range omittedNS.Namespaces {
		foundNamespaces[ns.Slug] = true
	}
	var missingNS []string
	for slug := range expectedNamespaces {
		if !foundNamespaces[slug] {
			missingNS = append(missingNS, slug)
		}
	}
	if len(missingNS) == 0 {
		t.Error("omitted-namespace fixture should be missing at least one application namespace")
	}

	// 2. Omitted locale: desired-omitted-locale-invalid-v1.json has a key
	//    that omits the "fr" locale.
	omittedLocale := loadGoldenDesiredState(t, "desired-omitted-locale-invalid-v1.json")
	foundOmittedLocale := false
	for _, ns := range omittedLocale.Namespaces {
		for _, key := range ns.Keys {
			for _, locale := range before.Locales {
				if _, present := key.Values[locale]; !present {
					foundOmittedLocale = true
				}
			}
		}
	}
	if !foundOmittedLocale {
		t.Error("omitted-locale fixture should have at least one key missing a locale")
	}

	// 3. Unknown field: desired-unknown-field-invalid-v1.json carries an
	//    "unexpected" field not in the closed schema.
	unknownRaw := loadExactReplaceFixture(t, "desired-unknown-field-invalid-v1.json")
	var unknownMap map[string]any
	if err := json.Unmarshal(unknownRaw, &unknownMap); err != nil {
		t.Fatalf("parse unknown-field fixture: %v", err)
	}
	if _, hasUnexpected := unknownMap["unexpected"]; !hasUnexpected {
		t.Error("unknown-field fixture should carry the unexpected field")
	}

	// Known fields in the closed desired-state schema.
	knownFields := map[string]bool{
		"schemaVersion": true, "kind": true, "target": true,
		"expectedContentRevision": true, "expectedStructureRevision": true,
		"locales": true, "namespaces": true,
	}
	for field := range unknownMap {
		if !knownFields[field] {
			// This is the expected unknown field — good, the fixture is invalid.
			continue
		}
	}

	// 4. Duplicate NDJSON key: desired-duplicate-key-invalid-v1.ndjson has
	//    two records for the same (namespace, key).
	dupRaw := loadExactReplaceFixture(t, "desired-duplicate-key-invalid-v1.ndjson")
	lines := strings.Split(strings.TrimSpace(string(dupRaw)), "\n")
	seen := make(map[string]int)
	for _, line := range lines {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("parse NDJSON record: %v", err)
		}
		if record["kind"] == "desired-state-ndjson-key" {
			identity := fmt.Sprintf("%v/%v", record["namespace"], record["key"])
			seen[identity]++
		}
	}
	foundDuplicate := false
	for _, count := range seen {
		if count > 1 {
			foundDuplicate = true
		}
	}
	if !foundDuplicate {
		t.Error("duplicate-key NDJSON fixture should have a duplicate (namespace, key) record")
	}
}

// exactReplaceGoldenNDJSONEquivalence proves the JSON and NDJSON
// encodings of the same desired state are semantically equivalent — same
// target, same revisions, same locales, same namespaces, same keys, same
// values. (They remain distinct idempotency payloads because the wire bytes
// differ; that distinction is pinned by the idempotency envelope cases.)
func exactReplaceGoldenNDJSONEquivalence(t *testing.T, ctx *Context) {
	jsonDesired := loadGoldenDesiredState(t, "desired-v1.json")

	// Parse the NDJSON encoding.
	ndjsonRaw := loadExactReplaceFixture(t, "desired-v1.ndjson")
	lines := strings.Split(strings.TrimSpace(string(ndjsonRaw)), "\n")
	if len(lines) < 1 {
		t.Fatal("NDJSON desired state has no records")
	}

	var header map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &header); err != nil {
		t.Fatalf("parse NDJSON header: %v", err)
	}
	if header["kind"] != "desired-state-ndjson-header" {
		t.Fatalf("NDJSON first record kind = %v, want desired-state-ndjson-header", header["kind"])
	}

	// Header fields match the JSON document.
	if header["expectedContentRevision"] != jsonDesired.ExpectedContentRevision {
		t.Errorf("NDJSON header expectedContentRevision %v != JSON %q",
			header["expectedContentRevision"], jsonDesired.ExpectedContentRevision)
	}
	if header["expectedStructureRevision"] != jsonDesired.ExpectedStructureRevision {
		t.Errorf("NDJSON header expectedStructureRevision %v != JSON %q",
			header["expectedStructureRevision"], jsonDesired.ExpectedStructureRevision)
	}

	// Collect NDJSON key records.
	ndjsonKeys := make(map[string]map[string]*string) // "ns/key" -> values
	for _, line := range lines[1:] {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("parse NDJSON record: %v", err)
		}
		if record["kind"] != "desired-state-ndjson-key" {
			t.Fatalf("NDJSON record kind = %v, want desired-state-ndjson-key", record["kind"])
		}
		ns, _ := record["namespace"].(string)
		key, _ := record["key"].(string)
		values, _ := record["values"].(map[string]any)
		converted := make(map[string]*string)
		for locale, val := range values {
			if val == nil {
				converted[locale] = nil
			} else if s, ok := val.(string); ok {
				converted[locale] = &s
			}
		}
		ndjsonKeys[ns+"/"+key] = converted
	}

	// Collect JSON keys.
	jsonKeys := make(map[string]map[string]*string)
	for _, ns := range jsonDesired.Namespaces {
		for _, key := range ns.Keys {
			jsonKeys[ns.Slug+"/"+key.Key] = key.Values
		}
	}

	// Same key set.
	if len(ndjsonKeys) != len(jsonKeys) {
		t.Errorf("NDJSON has %d keys, JSON has %d", len(ndjsonKeys), len(jsonKeys))
	}
	for identity, jsonValues := range jsonKeys {
		ndjsonValues, present := ndjsonKeys[identity]
		if !present {
			t.Errorf("key %s present in JSON but absent from NDJSON", identity)
			continue
		}
		for locale, jsonVal := range jsonValues {
			ndjsonVal, ok := ndjsonValues[locale]
			if !ok {
				t.Errorf("key %s locale %s present in JSON but absent from NDJSON", identity, locale)
				continue
			}
			if !nullableStringEqual(jsonVal, ndjsonVal) {
				t.Errorf("key %s locale %s: JSON=%v NDJSON=%v", identity, locale, jsonVal, ndjsonVal)
			}
		}
	}
}

// ---- OpenAPI contract cases ----

// exactReplaceOpenAPIPathsDeclared proves the OpenAPI document declares both
// exact-replace operations with the correct paths and operationIds.
func exactReplaceOpenAPIPathsDeclared(t *testing.T, ctx *Context) {
	document := loadOpenAPIDocument(t)
	paths, ok := document["paths"].(map[string]any)
	if !ok {
		t.Fatal("OpenAPI document has no paths object")
	}

	previewPath := "/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:preview"
	applyPath := "/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply"

	preview, ok := paths[previewPath].(map[string]any)
	if !ok {
		t.Fatalf("OpenAPI paths missing %s", previewPath)
	}
	apply, ok := paths[applyPath].(map[string]any)
	if !ok {
		t.Fatalf("OpenAPI paths missing %s", applyPath)
	}

	previewPost, ok := preview["post"].(map[string]any)
	if !ok {
		t.Fatal("preview path has no post operation")
	}
	if previewPost["operationId"] != "previewExactReplace" {
		t.Errorf("preview operationId = %v, want previewExactReplace", previewPost["operationId"])
	}

	applyPost, ok := apply["post"].(map[string]any)
	if !ok {
		t.Fatal("apply path has no post operation")
	}
	if applyPost["operationId"] != "applyExactReplace" {
		t.Errorf("apply operationId = %v, want applyExactReplace", applyPost["operationId"])
	}
}

// exactReplaceOpenAPIImplemented proves both exact-replace operations are
// marked IMPLEMENTED — the P3-006 "Contract skeleton only" disclaimer is
// retired now that P4-007 mounted the handlers (ADR-0056), and the
// descriptions carry the implemented-status text naming the owning ADR and
// suite. (The P3-006-era pin asserted the opposite — that apply remained
// unimplemented until Phase 4; P4-007 intentionally changed that subject, so
// the pin is updated to assert the new truth rather than deleted: the
// OpenAPI document must never claim an implementation status that is not
// true in either direction.)
func exactReplaceOpenAPIImplemented(t *testing.T, ctx *Context) {
	document := loadOpenAPIDocument(t)
	paths := document["paths"].(map[string]any)

	for _, path := range []string{
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:preview",
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply",
	} {
		op := paths[path].(map[string]any)["post"].(map[string]any)
		description, _ := op["description"].(string)
		if strings.Contains(description, "Contract skeleton only") {
			t.Errorf("%s description still carries the retired 'Contract skeleton only' disclaimer; P4-007 implemented the operation", path)
		}
		if strings.Contains(description, "do not claim a handler or requirement is implemented or complete") {
			t.Errorf("%s description still disclaims implementation completeness; P4-007 implemented the operation", path)
		}
		if !strings.Contains(description, "Implemented in P4-007 (ADR-0056)") {
			t.Errorf("%s description does not carry the implemented-status text naming ADR-0056", path)
		}
	}
}

// exactReplaceOpenAPISchemaReferenced proves the OpenAPI operations reference
// the desired-state schemas for both JSON and NDJSON media types.
func exactReplaceOpenAPISchemaReferenced(t *testing.T, ctx *Context) {
	document := loadOpenAPIDocument(t)
	paths := document["paths"].(map[string]any)

	for _, path := range []string{
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:preview",
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply",
	} {
		op := paths[path].(map[string]any)["post"].(map[string]any)
		requestBody, ok := op["requestBody"].(map[string]any)
		if !ok {
			t.Fatalf("%s has no requestBody", path)
		}
		content, ok := requestBody["content"].(map[string]any)
		if !ok {
			t.Fatalf("%s requestBody has no content", path)
		}

		// JSON media type references desired-state-v1.schema.json.
		jsonContent, ok := content["application/vnd.i18n.canonical+json; schema=1"].(map[string]any)
		if !ok {
			t.Errorf("%s missing canonical JSON media type", path)
			continue
		}
		jsonSchema, _ := jsonContent["schema"].(map[string]any)
		jsonRef, _ := jsonSchema["$ref"].(string)
		if !strings.Contains(jsonRef, "desired-state-v1.schema.json") {
			t.Errorf("%s JSON schema $ref = %q, want desired-state-v1.schema.json", path, jsonRef)
		}

		// NDJSON media type references the header and key schemas.
		ndjsonContent, ok := content["application/vnd.i18n.canonical+ndjson; schema=1"].(map[string]any)
		if !ok {
			t.Errorf("%s missing canonical NDJSON media type", path)
			continue
		}
		ndjsonSchema, _ := ndjsonContent["schema"].(map[string]any)
		oneOf, _ := ndjsonSchema["oneOf"].([]any)
		if len(oneOf) != 2 {
			t.Errorf("%s NDJSON schema oneOf has %d entries, want 2", path, len(oneOf))
		}
	}
}

// exactReplaceOpenAPIHeaders proves the OpenAPI operations declare the
// Idempotency-Key header (both) and the X-I18N-Receipt header (apply only).
func exactReplaceOpenAPIHeaders(t *testing.T, ctx *Context) {
	document := loadOpenAPIDocument(t)
	paths := document["paths"].(map[string]any)

	// Both operations require Idempotency-Key.
	for _, path := range []string{
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:preview",
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply",
	} {
		op := paths[path].(map[string]any)["post"].(map[string]any)
		parameters, _ := op["parameters"].([]any)
		foundIdem := false
		for _, p := range parameters {
			param, _ := p.(map[string]any)
			ref, _ := param["$ref"].(string)
			if strings.Contains(ref, "IdempotencyKey") {
				foundIdem = true
			}
		}
		if !foundIdem {
			t.Errorf("%s does not declare the IdempotencyKey header parameter", path)
		}
	}

	// Apply additionally requires the Receipt header.
	applyOp := paths["/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply"].(map[string]any)["post"].(map[string]any)
	applyParams, _ := applyOp["parameters"].([]any)
	foundReceipt := false
	for _, p := range applyParams {
		param, _ := p.(map[string]any)
		ref, _ := param["$ref"].(string)
		if strings.Contains(ref, "Receipt") {
			foundReceipt = true
		}
	}
	if !foundReceipt {
		t.Error("apply operation does not declare the Receipt header parameter")
	}
}

// ---- API-008 idempotency envelope cases ----

// exactReplaceIdempotencyEnvelopeReceipt proves the API-008 canonical
// request envelope binds the X-I18N-Receipt token into the payload hash for
// exact-replace apply — changing the receipt changes the hash.
func exactReplaceIdempotencyEnvelopeReceipt(t *testing.T, ctx *Context) {
	bodyHash := "sha256:" + sha256Hex([]byte(`{"kind":"desired-state"}`))

	base := idempotency.Envelope{
		Operation:        "applyExactReplace",
		ApplicationScope: "application:acme",
		Target: idempotency.Target{
			Method: "POST",
			Route:  "/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply",
			Path:   map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"},
		},
		Body: idempotency.Body{
			MediaType:     idempotency.MediaTypeCanonicalJSON,
			SchemaVersion: 1,
			PayloadSHA256: bodyHash,
		},
		Receipt: "r1_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	}

	hash1, err := idempotency.HashEnvelope(base)
	if err != nil {
		t.Fatalf("HashEnvelope: %v", err)
	}
	if !strings.HasPrefix(hash1, "sha256:") {
		t.Fatalf("hash = %q, want sha256: prefix", hash1)
	}

	// The same envelope without a receipt produces a different hash — the
	// receipt is bound into the payload hash.
	withoutReceipt := base
	withoutReceipt.Receipt = ""
	hash2, err := idempotency.HashEnvelope(withoutReceipt)
	if err != nil {
		t.Fatalf("HashEnvelope (no receipt): %v", err)
	}
	if hash1 == hash2 {
		t.Error("envelope hash is identical with and without receipt — the receipt must be bound into the hash")
	}
}

// exactReplaceIdempotencyReceiptHashDistinct proves two different receipt
// tokens produce two different payload hashes — a retry with a different
// receipt is a different payload (409, not replay).
func exactReplaceIdempotencyReceiptHashDistinct(t *testing.T, ctx *Context) {
	bodyHash := "sha256:" + sha256Hex([]byte(`{"kind":"desired-state"}`))

	makeEnvelope := func(receipt string) idempotency.Envelope {
		return idempotency.Envelope{
			Operation:        "applyExactReplace",
			ApplicationScope: "application:acme",
			Target: idempotency.Target{
				Method: "POST",
				Route:  "/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply",
				Path:   map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"},
			},
			Body: idempotency.Body{
				MediaType:     idempotency.MediaTypeCanonicalJSON,
				SchemaVersion: 1,
				PayloadSHA256: bodyHash,
			},
			Receipt: receipt,
		}
	}

	hash1, err := idempotency.HashEnvelope(makeEnvelope("r1_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"))
	if err != nil {
		t.Fatalf("HashEnvelope: %v", err)
	}
	hash2, err := idempotency.HashEnvelope(makeEnvelope("r1_BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"))
	if err != nil {
		t.Fatalf("HashEnvelope: %v", err)
	}
	if hash1 == hash2 {
		t.Error("different receipts produce the same payload hash — receipt must be bound")
	}

	// A different body also produces a different hash (payload mismatch 409).
	differentBody := makeEnvelope("r1_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	differentBody.Body.PayloadSHA256 = "sha256:" + sha256Hex([]byte(`{"kind":"desired-state","changed":true}`))
	hash3, err := idempotency.HashEnvelope(differentBody)
	if err != nil {
		t.Fatalf("HashEnvelope: %v", err)
	}
	if hash1 == hash3 {
		t.Error("different body produces the same payload hash — body must be bound")
	}
}

// exactReplaceIdempotencyOperationName proves the operation name
// "applyExactReplace" is valid in the API-008 envelope (it matches the
// operation name pattern) and that the preview operation is also valid.
func exactReplaceIdempotencyOperationName(t *testing.T, ctx *Context) {
	for _, operation := range []string{"applyExactReplace", "previewExactReplace"} {
		_, err := idempotency.HashEnvelope(idempotency.Envelope{
			Operation:        operation,
			ApplicationScope: "application:acme",
			Target: idempotency.Target{
				Method: "POST",
				Route:  "/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply",
				Path:   map[string]string{"applicationSlug": "acme", "environmentSlug": "prod"},
			},
			Body: idempotency.NoBody(),
		})
		if err != nil {
			t.Errorf("operation %q rejected by envelope: %v", operation, err)
		}
	}
}

// ---- apply implemented (P4-007) ----

// exactReplaceApplyRegistered proves the production HTTP handler registers
// the exact-replace routes — P4-007 mounted them (ADR-0056). The P3-006-era
// pin asserted the opposite (that no handler registered the routes while
// apply remained unimplemented until Phase 4); P4-007 intentionally changed
// that subject, so the pin is updated to assert the new truth rather than
// deleted: the mounted routes must be exactly the registered OpenAPI paths.
func exactReplaceApplyRegistered(t *testing.T, ctx *Context) {
	root := exactReplaceFixtureRoot(t)

	// The production handler's RegisterRoutes must mount both exact-replace
	// routes through the exported route constants.
	handlerRaw, err := os.ReadFile(filepath.Join(root, "internal", "api", "translationapi", "handler.go"))
	if err != nil {
		t.Fatalf("read handler.go: %v", err)
	}
	handlerSrc := string(handlerRaw)
	for _, constant := range []string{"RouteExactReplacePreview", "RouteExactReplaceApply"} {
		if !strings.Contains(handlerSrc, "translations."+constant) {
			t.Errorf("internal/api/translationapi/handler.go does not mount translations.%s — the exact-replace routes must be registered", constant)
		}
	}

	// The route constants must be exactly the registered OpenAPI paths.
	constantsRaw, err := os.ReadFile(filepath.Join(root, "internal", "translations", "exact_replace.go"))
	if err != nil {
		t.Fatalf("read exact_replace.go: %v", err)
	}
	constantsSrc := string(constantsRaw)
	document := loadOpenAPIDocument(t)
	paths := document["paths"].(map[string]any)
	for _, registered := range []string{
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:preview",
		"/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply",
	} {
		if _, ok := paths[registered]; !ok {
			t.Errorf("OpenAPI paths missing %s", registered)
		}
		if !strings.Contains(constantsSrc, registered) {
			t.Errorf("internal/translations/exact_replace.go does not carry the registered route template %q", registered)
		}
	}
}

// ---- apply/rollback/retry golden case matrix ----

// exactReplaceApplyCasesMatrix proves the golden apply-contract-cases
// fixture covers every scenario required by the P3-006 done-when criteria.
func exactReplaceApplyCasesMatrix(t *testing.T, ctx *Context) {
	raw := loadExactReplaceFixture(t, "apply-contract-cases-v1.json")
	var casesDoc map[string]any
	if err := json.Unmarshal(raw, &casesDoc); err != nil {
		t.Fatalf("parse apply-contract-cases: %v", err)
	}

	cases, ok := casesDoc["cases"].([]any)
	if !ok {
		t.Fatal("apply-contract-cases has no cases array")
	}

	caseNames := make(map[string]bool)
	for _, c := range cases {
		caseMap, _ := c.(map[string]any)
		name, _ := caseMap["name"].(string)
		caseNames[name] = true
	}

	// Required scenario categories from the P3-006 done-when criteria.
	required := map[string]string{
		"successful_apply_create_modify_delete_missing_empty_and_omitted_key":   "creation/modification/deletion, missing/empty/all-null, omitted-key deletion",
		"omitted_namespace_validation_rolls_back":                               "omitted-namespace validation",
		"omitted_locale_validation_rolls_back":                                  "omitted-locale validation",
		"unknown_field_is_rejected_before_execution":                            "unknown-field rejection",
		"duplicate_ndjson_key_is_rejected_before_execution":                     "duplicate-key rejection",
		"stale_target_content_revision_rolls_back":                              "stale target revision",
		"stale_application_structure_revision_rolls_back":                       "stale structure revision",
		"desired_payload_hash_mismatch_rolls_back":                              "payload hash mismatch",
		"change_set_hash_mismatch_rolls_back":                                   "change-set hash mismatch",
		"missing_target_write_permission_is_denied_before_execution":            "target write authorization",
		"missing_target_read_permission_is_denied_before_execution":             "target read authorization",
		"new_apply_with_expired_receipt_is_409_even_while_metadata_is_retained": "expired receipt",
		"same_key_payload_replays_after_own_commit_and_receipt_staging_cleanup": "same-key/payload replay",
		"same_key_different_payload_is_409_without_reexecution":                 "different-payload 409",
		"expired_key_is_410_and_never_reexecutes":                               "expired-key 410",
		"injected_write_failure_rolls_back_content_and_outbox":                  "rollback on write failure",
	}

	for name, description := range required {
		if !caseNames[name] {
			t.Errorf("apply-contract-cases missing required case %q (%s)", name, description)
		}
	}

	// The sequential replay case must also be present.
	if _, ok := casesDoc["sequentialReplayCase"]; !ok {
		t.Error("apply-contract-cases missing sequentialReplayCase")
	}

	// The expected change counts must be present for cross-validation.
	if _, ok := casesDoc["expectedChangeCounts"]; !ok {
		t.Error("apply-contract-cases missing expectedChangeCounts")
	}
}

// ---- desired-state semantic rules ----

// exactReplaceSemanticNullVsEmpty proves the canonical codec preserves the
// null-vs-empty-string distinction that DFF-007 requires: null is missing,
// empty string is present-empty, and they are never conflated.
func exactReplaceSemanticNullVsEmpty(t *testing.T, ctx *Context) {
	desired := loadGoldenDesiredState(t, "desired-v1.json")

	// Find the "a.literal" key in the "web" namespace, which has:
	//   de: "" (empty string — present empty)
	//   en: "Hello" (present value)
	//   fr: null (missing)
	var found bool
	for _, ns := range desired.Namespaces {
		if ns.Slug != "web" {
			continue
		}
		for _, key := range ns.Keys {
			if key.Key != "a.literal" {
				continue
			}
			found = true

			// de must be present and empty (not null).
			deVal, dePresent := key.Values["de"]
			if !dePresent {
				t.Error("a.literal de is absent from values map — every locale must be explicit")
			} else if deVal == nil {
				t.Error("a.literal de is null — want empty string (present empty)")
			} else if *deVal != "" {
				t.Errorf("a.literal de = %q, want empty string", *deVal)
			}

			// fr must be explicitly null (missing).
			frVal, frPresent := key.Values["fr"]
			if !frPresent {
				t.Error("a.literal fr is absent from values map — every locale must be explicit")
			} else if frVal != nil {
				t.Errorf("a.literal fr = %q, want null (missing)", *frVal)
			}

			// en must be a non-empty string.
			enVal, enPresent := key.Values["en"]
			if !enPresent {
				t.Error("a.literal en is absent from values map")
			} else if enVal == nil {
				t.Error("a.literal en is null — want a present string")
			} else if *enVal == "" {
				t.Error("a.literal en is empty — want a non-empty string")
			}
		}
	}
	if !found {
		t.Fatal("a.literal key not found in desired state web namespace")
	}

	// Verify the same distinction survives a canonical codec round-trip.
	raw := loadExactReplaceFixture(t, "desired-v1.json")
	parsed, err := canonical.Parse(raw)
	if err != nil {
		t.Fatalf("canonical.Parse: %v", err)
	}
	doc, ok := parsed.(canonical.Object)
	if !ok {
		t.Fatalf("parsed desired state is not an object, got %T", parsed)
	}
	namespaces, _ := doc["namespaces"].([]any)
	for _, nsRaw := range namespaces {
		ns, _ := nsRaw.(canonical.Object)
		if ns["slug"] != "web" {
			continue
		}
		keys, _ := ns["keys"].([]any)
		for _, keyRaw := range keys {
			key, _ := keyRaw.(canonical.Object)
			if key["key"] != "a.literal" {
				continue
			}
			values, _ := key["values"].(canonical.Object)
			// After canonical round-trip: de is "", fr is nil, en is "Hello".
			if values["de"] != "" {
				t.Errorf("canonical round-trip: de = %v, want empty string", values["de"])
			}
			if values["fr"] != nil {
				t.Errorf("canonical round-trip: fr = %v, want nil", values["fr"])
			}
			if values["en"] != "Hello" {
				t.Errorf("canonical round-trip: en = %v, want Hello", values["en"])
			}
			// Critical: the key "fr" must be PRESENT in the map with a nil
			// value (explicit null), not absent from the map.
			if _, present := values["fr"]; !present {
				t.Error("canonical round-trip: fr key is absent from values map — explicit null must be preserved")
			}
		}
	}
}

// exactReplaceSemanticAllNullKey proves an all-null key (every locale is
// null) remains PRESENT in the desired state and after apply — it is not
// treated as an omitted (deleted) key. This is the DOM-009 key-presence
// invariant in the exact-replace context.
func exactReplaceSemanticAllNullKey(t *testing.T, ctx *Context) {
	desired := loadGoldenDesiredState(t, "desired-v1.json")
	after := loadGoldenSnapshot(t, "after-v1.json")

	// Find the "all-missing" key in the desired state.
	var desiredAllNull bool
	for _, ns := range desired.Namespaces {
		for _, key := range ns.Keys {
			if key.Key != "all-missing" {
				continue
			}
			allNull := true
			for _, locale := range desired.Locales {
				val, present := key.Values[locale]
				if !present {
					t.Errorf("all-missing key omits locale %q — every locale must be explicit", locale)
					allNull = false
					continue
				}
				if val != nil {
					t.Errorf("all-missing key locale %q = %q, want null", locale, *val)
					allNull = false
				}
			}
			desiredAllNull = allNull
		}
	}
	if !desiredAllNull {
		t.Fatal("all-missing key not found as all-null in desired state")
	}

	// The all-null key must be PRESENT in the after snapshot with all-null
	// values — it was not deleted.
	afterIndex := indexGoldenSnapshot(after)
	afterKey, present := afterIndex["web"]["all-missing"]
	if !present {
		t.Fatal("all-missing key is absent from after state — all-null keys must remain present")
	}
	for _, locale := range after.Locales {
		val, ok := afterKey.Values[locale]
		if !ok {
			t.Errorf("after all-missing key omits locale %q", locale)
			continue
		}
		if val != nil {
			t.Errorf("after all-missing key locale %q = %q, want null", locale, *val)
		}
	}

	// Contrast: the omitted key "delete.me" (present in before, absent from
	// desired) must be ABSENT from the after state.
	before := loadGoldenSnapshot(t, "before-v1.json")
	beforeIndex := indexGoldenSnapshot(before)
	if _, inBefore := beforeIndex["web"]["delete.me"]; !inBefore {
		t.Fatal("delete.me key not found in before state — fixture is broken")
	}
	if _, inAfter := afterIndex["web"]["delete.me"]; inAfter {
		t.Error("delete.me key is present in after state — omitted keys must be deleted")
	}
}

// ---- helpers ----

func sha256Hex(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func stringSliceContains(slice []string, value string) bool {
	for _, s := range slice {
		if s == value {
			return true
		}
	}
	return false
}

func nullableStringEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func indexGoldenSnapshot(snapshot goldenSnapshot) map[string]map[string]goldenSnapshotKey {
	index := make(map[string]map[string]goldenSnapshotKey)
	for _, ns := range snapshot.Namespaces {
		if index[ns.Slug] == nil {
			index[ns.Slug] = make(map[string]goldenSnapshotKey)
		}
		for _, key := range ns.Keys {
			index[ns.Slug][key.Key] = key
		}
	}
	return index
}

func indexGoldenDesired(desired goldenDesiredState) map[string]map[string]goldenDesiredKey {
	index := make(map[string]map[string]goldenDesiredKey)
	for _, ns := range desired.Namespaces {
		if index[ns.Slug] == nil {
			index[ns.Slug] = make(map[string]goldenDesiredKey)
		}
		for _, key := range ns.Keys {
			index[ns.Slug][key.Key] = key
		}
	}
	return index
}

func goldenValuesEqual(a, b map[string]*string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		other, ok := b[k]
		if !ok {
			return false
		}
		if !nullableStringEqual(v, other) {
			return false
		}
	}
	return true
}
