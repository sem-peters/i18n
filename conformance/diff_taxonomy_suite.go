package conformance

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/translations"
)

// DiffTaxonomySuite is the executable mapping for
// `make conformance SUITE=diff_taxonomy` (implementation plan P4-001, REQ
// DFF-001, DFF-002). It runs the real dual-backend directional diff of
// internal/translations Service.DiffEnvironments — which composes the P3-001
// consistent snapshot reads, the P2-006 TranslationStore, and the P2-001
// authorization engine — against the current production migrations on every
// selected backend leg, at the service level (the HTTP presentation routes
// are P4-002 scope).
//
// Per the P4-001 plan text the suite proves: any ordered pair of distinct
// environments in one application produces the complete key/value creation,
// modification, and deletion taxonomy in either direction; source-only keys
// are target creations and target-only keys are target deletions; shared
// keys compare every application language with source-only values as
// creations, target-only values as deletions, and unequal present values as
// modifications; missing versus empty remains distinct (the empty string is
// a present value); identical environments are rejected; unknown
// environments classify 404; cross-application diff is structurally absent
// and cross-application callers are denied; authorization requires
// content.read on BOTH sides fail-closed; both sides are read inside ONE
// repeatable-read transaction so every result carries one coherent pair of
// revision vectors even under concurrent writers; and the deterministic
// change-set hash pins the complete taxonomy byte-identically across
// backends (golden matrix).
func DiffTaxonomySuite() Suite {
	return Suite{
		Name: "diff_taxonomy",
		Cases: []Case{
			{Name: "golden_matrix_full_taxonomy", Requirements: []string{"DFF-001", "DFF-002"}, Run: diffGoldenMatrixFullTaxonomy},
			{Name: "direction_reverse_mirrors_taxonomy", Requirements: []string{"DFF-001", "DFF-002"}, Run: diffDirectionReverseMirrors},
			{Name: "missing_vs_empty_distinct", Requirements: []string{"DFF-002", "DOM-009"}, Run: diffMissingVsEmptyDistinct},
			{Name: "identical_environments_rejected", Requirements: []string{"DFF-001"}, Run: diffIdenticalEnvironmentsRejected},
			{Name: "unknown_environment_classified", Requirements: []string{"DFF-001"}, Run: diffUnknownEnvironmentClassified},
			{Name: "cross_application_isolated", Requirements: []string{"DFF-001", "AUTH-003"}, Run: diffCrossApplicationIsolated},
			{Name: "authorization_requires_both_sides", Requirements: []string{"DFF-001", "AUTH-003"}, Run: diffAuthorizationRequiresBothSides},
			{Name: "empty_environments_produce_empty_diff", Requirements: []string{"DFF-002"}, Run: diffEmptyEnvironments},
			{Name: "revision_vectors_match_independent_reads", Requirements: []string{"DFF-002", "DOM-011"}, Run: diffRevisionVectorsCoherent},
			{Name: "concurrent_writes_keep_diff_coherent", Requirements: []string{"DFF-002", "DOM-011"}, Run: diffConcurrentWritesCoherent},
			{Name: "golden_change_set_hash_fixture", Requirements: []string{"DFF-002"}, Run: diffGoldenChangeSetHash},
		},
	}
}

// ---- helpers ----

// diffStrPtr returns a pointer to one string literal for cell specs.
func diffStrPtr(s string) *string { return &s }

// seedStoreKey creates one key presence through the P2-006 domain store.
func (f *crudFixture) seedStoreKey(t *testing.T, applicationID, env, ns, key string) {
	t.Helper()
	if _, _, err := f.translations.PutKey(context.Background(), applicationID, env, ns, key); err != nil {
		t.Fatalf("seed key %s/%s/%s: %v", env, ns, key, err)
	}
}

// seedStoreValue writes one value through the P2-006 domain store (creating
// the key presence when absent, per the store's PutValue semantics).
func (f *crudFixture) seedStoreValue(t *testing.T, applicationID, env, ns, key, locale, value string) {
	t.Helper()
	if _, err := f.translations.PutValue(context.Background(), applicationID, env, ns, key, locale, value); err != nil {
		t.Fatalf("seed value %s/%s/%s/%s: %v", env, ns, key, locale, err)
	}
}

// runDiff executes one service-level diff and fails the test on error.
func runDiff(t *testing.T, fixture *crudFixture, actor translations.Actor, app, source, target string) translations.EnvironmentDiff {
	t.Helper()
	diff, err := fixture.service.DiffEnvironments(context.Background(), actor, translations.DiffCommand{
		ApplicationSlug:       app,
		SourceEnvironmentSlug: source,
		TargetEnvironmentSlug: target,
	})
	if err != nil {
		t.Fatalf("DiffEnvironments(%s %s->%s): %v", app, source, target, err)
	}
	return diff
}

// runDiffErr executes one service-level diff returning the raw error.
func runDiffErr(fixture *crudFixture, actor translations.Actor, app, source, target string) error {
	_, err := fixture.service.DiffEnvironments(context.Background(), actor, translations.DiffCommand{
		ApplicationSlug:       app,
		SourceEnvironmentSlug: source,
		TargetEnvironmentSlug: target,
	})
	return err
}

// requireDiffError asserts the exact service error status and code.
func requireDiffError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var serviceErr *translations.Error
	if !errors.As(err, &serviceErr) {
		t.Fatalf("error = %v (%T), want *translations.Error status %d code %q", err, err, status, code)
	}
	if serviceErr.Status != status || serviceErr.Code != code {
		t.Fatalf("error = status %d code %q, want status %d code %q (err %v)",
			serviceErr.Status, serviceErr.Code, status, code, err)
	}
}

// checkDiffInternallyConsistent is the error-returning core of the diff
// coherence assertion, safe to call from any goroutine. It verifies the
// invariants every single-snapshot diff result must satisfy on its own:
// detail/delta count agreement, per-key sums equal to the top-level counts,
// deterministic sorted order, change/state consistency of every detail,
// key-level change consistency, shared structure vector components, and the
// change-set hash shape.
func checkDiffInternallyConsistent(diff translations.EnvironmentDiff) error {
	result := diff.Result
	if len(result.Values) != result.CreatedValues+result.ModifiedValues+result.DeletedValues {
		return fmt.Errorf("detail count %d != delta total %d",
			len(result.Values), result.CreatedValues+result.ModifiedValues+result.DeletedValues)
	}
	var createdKeys, modifiedKeys, deletedKeys, unchangedKeys int
	var createdValues, modifiedValues, deletedValues, missingValues, unchangedValues int
	for _, key := range result.Keys {
		switch key.Change {
		case domain.DiffCreated:
			createdKeys++
			if key.ModifiedValues != 0 || key.DeletedValues != 0 {
				return fmt.Errorf("created key %s/%s carries modified/deleted values", key.NamespaceSlug, key.Key)
			}
		case domain.DiffDeleted:
			deletedKeys++
			if key.CreatedValues != 0 || key.ModifiedValues != 0 || key.MissingValues != 0 {
				return fmt.Errorf("deleted key %s/%s carries created/modified/missing values", key.NamespaceSlug, key.Key)
			}
		case domain.DiffModified:
			modifiedKeys++
			if key.CreatedValues+key.ModifiedValues+key.DeletedValues == 0 {
				return fmt.Errorf("modified key %s/%s has no value delta", key.NamespaceSlug, key.Key)
			}
		case domain.DiffUnchanged:
			unchangedKeys++
			if key.CreatedValues+key.ModifiedValues+key.DeletedValues != 0 {
				return fmt.Errorf("unchanged key %s/%s carries value deltas", key.NamespaceSlug, key.Key)
			}
		default:
			return fmt.Errorf("key %s/%s has unknown change %q", key.NamespaceSlug, key.Key, key.Change)
		}
		createdValues += key.CreatedValues
		modifiedValues += key.ModifiedValues
		deletedValues += key.DeletedValues
		missingValues += key.MissingValues
		unchangedValues += key.UnchangedValues
	}
	if createdKeys != result.CreatedKeys || modifiedKeys != result.ModifiedKeys ||
		deletedKeys != result.DeletedKeys || unchangedKeys != result.UnchangedKeys {
		return fmt.Errorf("key counts from summaries %d/%d/%d/%d != top-level %d/%d/%d/%d",
			createdKeys, modifiedKeys, deletedKeys, unchangedKeys,
			result.CreatedKeys, result.ModifiedKeys, result.DeletedKeys, result.UnchangedKeys)
	}
	if createdValues != result.CreatedValues || modifiedValues != result.ModifiedValues ||
		deletedValues != result.DeletedValues || missingValues != result.MissingValues ||
		unchangedValues != result.UnchangedValues {
		return fmt.Errorf("value counts from summaries %d/%d/%d/%d/%d != top-level %d/%d/%d/%d/%d",
			createdValues, modifiedValues, deletedValues, missingValues, unchangedValues,
			result.CreatedValues, result.ModifiedValues, result.DeletedValues, result.MissingValues, result.UnchangedValues)
	}
	for i := 1; i < len(result.Keys); i++ {
		prev, cur := result.Keys[i-1], result.Keys[i]
		if prev.NamespaceSlug > cur.NamespaceSlug ||
			prev.NamespaceSlug == cur.NamespaceSlug && prev.Key >= cur.Key {
			return fmt.Errorf("key summaries not sorted at %d", i)
		}
	}
	for i, detail := range result.Values {
		switch detail.Change {
		case domain.DiffCreated:
			if !detail.Source.Present || detail.Target.Present {
				return fmt.Errorf("detail %d created with states source=%+v target=%+v", i, detail.Source, detail.Target)
			}
		case domain.DiffDeleted:
			if detail.Source.Present || !detail.Target.Present {
				return fmt.Errorf("detail %d deleted with states source=%+v target=%+v", i, detail.Source, detail.Target)
			}
		case domain.DiffModified:
			if !detail.Source.Present || !detail.Target.Present || detail.Source.Text == detail.Target.Text {
				return fmt.Errorf("detail %d modified with states source=%+v target=%+v", i, detail.Source, detail.Target)
			}
		default:
			return fmt.Errorf("detail %d has non-delta change %q", i, detail.Change)
		}
		if i > 0 {
			prev := result.Values[i-1]
			if prev.NamespaceSlug > detail.NamespaceSlug ||
				prev.NamespaceSlug == detail.NamespaceSlug && prev.Key > detail.Key ||
				prev.NamespaceSlug == detail.NamespaceSlug && prev.Key == detail.Key && prev.Locale >= detail.Locale {
				return fmt.Errorf("value details not sorted at %d", i)
			}
		}
	}
	if diff.SourceVector.StructureRevision != diff.TargetVector.StructureRevision {
		return fmt.Errorf("structure revisions differ: %q vs %q",
			diff.SourceVector.StructureRevision, diff.TargetVector.StructureRevision)
	}
	if diff.SourceVector.ExportStructureHash != diff.TargetVector.ExportStructureHash {
		return fmt.Errorf("export structure hashes differ: %q vs %q",
			diff.SourceVector.ExportStructureHash, diff.TargetVector.ExportStructureHash)
	}
	if !strings.HasPrefix(diff.ChangeSetHash, "sha256:") || len(diff.ChangeSetHash) != len("sha256:")+64 {
		return fmt.Errorf("change-set hash %q is not a sha256 digest", diff.ChangeSetHash)
	}
	return nil
}

// assertDiffInternallyConsistent is the testing.T wrapper of
// checkDiffInternallyConsistent for the main goroutine.
func assertDiffInternallyConsistent(t *testing.T, diff translations.EnvironmentDiff) {
	t.Helper()
	if err := checkDiffInternallyConsistent(diff); err != nil {
		t.Fatalf("diff internally inconsistent: %v", err)
	}
}

// readDiffSide reads one environment's snapshot rows through the P3-001
// set-based domain reads for independent recomputation.
func readDiffSide(t *testing.T, fixture *crudFixture, applicationID, env string) domain.DiffSide {
	t.Helper()
	keys, err := fixture.translations.ListSnapshotKeys(context.Background(), applicationID, env, nil)
	if err != nil {
		t.Fatalf("ListSnapshotKeys(%s): %v", env, err)
	}
	values, err := fixture.translations.ListSnapshotValues(context.Background(), applicationID, env, nil)
	if err != nil {
		t.Fatalf("ListSnapshotValues(%s): %v", env, err)
	}
	return domain.DiffSide{EnvironmentSlug: env, Keys: keys, Values: values}
}

// diffCellState renders one side's cell state compactly for expectations:
// "∅" for missing, otherwise the exact text ("" is a present empty string).
func diffCellState(state domain.DiffValueState) string {
	if !state.Present {
		return "∅"
	}
	return state.Text
}

// ---- the deterministic golden matrix (shared by three cases) ----

// diffGoldenKeySpec is one key of the golden matrix: its namespace, key, and
// per-locale cell states on each side (nil = missing, pointer = present with
// that exact text — including the empty string).
type diffGoldenKeySpec struct {
	ns   string
	key  string
	dev  [2]*string // locales [en, de]
	prod [2]*string
	// devKey/prodKey force key presence even when every cell is missing.
	devKey  bool
	prodKey bool
}

// goldenDiffMatrix is the deterministic DFF-002 golden matrix: every
// creation, modification, deletion, missing, and empty case in one ordered
// pair, across two namespaces.
var goldenDiffMatrix = []diffGoldenKeySpec{
	// Source-only keys (target creations).
	{ns: "app", key: "created-key", dev: [2]*string{diffStrPtr("Hello"), diffStrPtr("World")}, devKey: true},
	{ns: "app", key: "created-empty", dev: [2]*string{diffStrPtr(""), nil}, devKey: true},
	{ns: "app", key: "created-all-missing", dev: [2]*string{nil, nil}, devKey: true},
	// Target-only keys (target deletions).
	{ns: "app", key: "deleted-key", prod: [2]*string{diffStrPtr("Bye"), diffStrPtr("Tschuess")}, prodKey: true},
	{ns: "app", key: "deleted-all-missing", prod: [2]*string{nil, nil}, prodKey: true},
	// Shared keys covering every value-level case.
	{ns: "app", key: "shared-same", dev: [2]*string{diffStrPtr("Same"), diffStrPtr("Gleich")}, prod: [2]*string{diffStrPtr("Same"), diffStrPtr("Gleich")}, devKey: true, prodKey: true},
	{ns: "app", key: "shared-created", dev: [2]*string{diffStrPtr("New"), nil}, prod: [2]*string{nil, nil}, devKey: true, prodKey: true},
	{ns: "app", key: "shared-deleted", dev: [2]*string{nil, diffStrPtr("Alt")}, prod: [2]*string{diffStrPtr("Old"), diffStrPtr("Alt")}, devKey: true, prodKey: true},
	{ns: "app", key: "shared-modified", dev: [2]*string{diffStrPtr("Source"), diffStrPtr("Quelle")}, prod: [2]*string{diffStrPtr("Target"), diffStrPtr("Quelle")}, devKey: true, prodKey: true},
	{ns: "app", key: "shared-miss-empty", dev: [2]*string{nil, nil}, prod: [2]*string{diffStrPtr(""), nil}, devKey: true, prodKey: true},
	{ns: "app", key: "shared-empty-miss", dev: [2]*string{diffStrPtr(""), diffStrPtr("")}, prod: [2]*string{nil, diffStrPtr("")}, devKey: true, prodKey: true},
	{ns: "app", key: "shared-both-missing", dev: [2]*string{nil, nil}, prod: [2]*string{nil, nil}, devKey: true, prodKey: true},
	{ns: "admin", key: "shared-admin", dev: [2]*string{diffStrPtr("Admin"), nil}, prod: [2]*string{diffStrPtr("Admin"), nil}, devKey: true, prodKey: true},
}

// seedDiffGoldenMatrix writes the golden matrix into dev and prod through
// the P2-006 domain store. Locales are [en, de] (buildStructure order).
func seedDiffGoldenMatrix(t *testing.T, fixture *crudFixture, applicationID string) {
	t.Helper()
	locales := [2]string{"en", "de"}
	for _, spec := range goldenDiffMatrix {
		if spec.devKey {
			fixture.seedStoreKey(t, applicationID, "dev", spec.ns, spec.key)
		}
		if spec.prodKey {
			fixture.seedStoreKey(t, applicationID, "prod", spec.ns, spec.key)
		}
		for i, locale := range locales {
			if spec.dev[i] != nil {
				fixture.seedStoreValue(t, applicationID, "dev", spec.ns, spec.key, locale, *spec.dev[i])
			}
			if spec.prod[i] != nil {
				fixture.seedStoreValue(t, applicationID, "prod", spec.ns, spec.key, locale, *spec.prod[i])
			}
		}
	}
}

// goldenDiffExpectedDetails is the complete expected value-level delta list
// of the golden matrix for dev → prod, in sorted (namespace, key, locale)
// order, with both sides' exact states.
func goldenDiffExpectedDetails() []domain.DiffValueDetail {
	present := func(text string) domain.DiffValueState { return domain.DiffValueState{Present: true, Text: text} }
	missing := domain.DiffValueState{Present: false}
	detail := func(ns, key, locale string, change domain.DiffChange, source, target domain.DiffValueState) domain.DiffValueDetail {
		return domain.DiffValueDetail{NamespaceSlug: ns, Key: key, Locale: locale, Change: change, Source: source, Target: target}
	}
	return []domain.DiffValueDetail{
		detail("app", "created-empty", "en", domain.DiffCreated, present(""), missing),
		detail("app", "created-key", "de", domain.DiffCreated, present("World"), missing),
		detail("app", "created-key", "en", domain.DiffCreated, present("Hello"), missing),
		detail("app", "deleted-key", "de", domain.DiffDeleted, missing, present("Tschuess")),
		detail("app", "deleted-key", "en", domain.DiffDeleted, missing, present("Bye")),
		detail("app", "shared-created", "en", domain.DiffCreated, present("New"), missing),
		detail("app", "shared-deleted", "en", domain.DiffDeleted, missing, present("Old")),
		detail("app", "shared-empty-miss", "en", domain.DiffCreated, present(""), missing),
		detail("app", "shared-miss-empty", "en", domain.DiffDeleted, missing, present("")),
		detail("app", "shared-modified", "en", domain.DiffModified, present("Source"), present("Target")),
	}
}

// goldenDiffExpectedKeys is the complete expected key-level summary list of
// the golden matrix for dev → prod, sorted by (namespace, key).
func goldenDiffExpectedKeys() []domain.DiffKeySummary {
	summary := func(ns, key string, change domain.DiffChange, created, modified, deleted, missing, unchanged int) domain.DiffKeySummary {
		return domain.DiffKeySummary{
			NamespaceSlug: ns, Key: key, Change: change,
			CreatedValues: created, ModifiedValues: modified, DeletedValues: deleted,
			MissingValues: missing, UnchangedValues: unchanged,
		}
	}
	return []domain.DiffKeySummary{
		summary("admin", "shared-admin", domain.DiffUnchanged, 0, 0, 0, 1, 1),
		summary("app", "created-all-missing", domain.DiffCreated, 0, 0, 0, 2, 0),
		summary("app", "created-empty", domain.DiffCreated, 1, 0, 0, 1, 0),
		summary("app", "created-key", domain.DiffCreated, 2, 0, 0, 0, 0),
		summary("app", "deleted-all-missing", domain.DiffDeleted, 0, 0, 0, 0, 0),
		summary("app", "deleted-key", domain.DiffDeleted, 0, 0, 2, 0, 0),
		summary("app", "shared-both-missing", domain.DiffUnchanged, 0, 0, 0, 2, 0),
		summary("app", "shared-created", domain.DiffModified, 1, 0, 0, 1, 0),
		summary("app", "shared-deleted", domain.DiffModified, 0, 0, 1, 1, 1),
		summary("app", "shared-empty-miss", domain.DiffModified, 1, 0, 0, 0, 1),
		summary("app", "shared-miss-empty", domain.DiffModified, 0, 0, 1, 2, 0),
		summary("app", "shared-modified", domain.DiffModified, 0, 1, 0, 0, 1),
		summary("app", "shared-same", domain.DiffUnchanged, 0, 0, 0, 0, 2),
	}
}

// goldenDiffExpectedCounts is the expected aggregate count set of the golden
// matrix for dev → prod.
type diffCounts struct {
	createdKeys, modifiedKeys, deletedKeys, unchangedKeys int
	createdValues, modifiedValues, deletedValues          int
	missingValues, unchangedValues                        int
}

func goldenDiffExpectedCounts() diffCounts {
	return diffCounts{
		createdKeys: 3, modifiedKeys: 5, deletedKeys: 2, unchangedKeys: 3,
		createdValues: 5, modifiedValues: 1, deletedValues: 4,
		missingValues: 10, unchangedValues: 6,
	}
}

// assertDiffCounts compares the aggregate counts of one result.
func assertDiffCounts(t *testing.T, result domain.DiffResult, want diffCounts) {
	t.Helper()
	got := diffCounts{
		createdKeys: result.CreatedKeys, modifiedKeys: result.ModifiedKeys,
		deletedKeys: result.DeletedKeys, unchangedKeys: result.UnchangedKeys,
		createdValues: result.CreatedValues, modifiedValues: result.ModifiedValues,
		deletedValues: result.DeletedValues, missingValues: result.MissingValues,
		unchangedValues: result.UnchangedValues,
	}
	if got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}

// ---- cases ----

// diffGoldenMatrixFullTaxonomy proves the complete DFF-002 taxonomy end to
// end on the real storage of both backends: the golden matrix seeded through
// the P2-006 store and diffed through the service produces exactly the
// expected value-level details (with both sides' states), key-level
// summaries, and aggregate counts, under revision vectors that match
// independent reads.
func diffGoldenMatrixFullTaxonomy(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	seedDiffGoldenMatrix(t, fixture, application.ID)

	diff := runDiff(t, fixture, actorFor(reader), "acme", "dev", "prod")

	if diff.Application != "acme" || diff.SourceEnvironment != "dev" || diff.TargetEnvironment != "prod" {
		t.Errorf("identity = %s %s->%s, want acme dev->prod", diff.Application, diff.SourceEnvironment, diff.TargetEnvironment)
	}
	if !reflect.DeepEqual(diff.Locales, []string{"en", "de"}) {
		t.Errorf("locales = %v, want [en de]", diff.Locales)
	}
	if !reflect.DeepEqual(diff.Namespaces, []string{"admin", "app"}) {
		t.Errorf("namespaces = %v, want [admin app] (ASCII-sorted)", diff.Namespaces)
	}

	// Revision vectors match independent reads; both sides share the
	// application structure revision and export structure hash.
	devRevision := fixture.contentRevision(t, application.ID, "dev")
	prodRevision := fixture.contentRevision(t, application.ID, "prod")
	if diff.SourceVector.ContentRevision != strconv.FormatInt(devRevision, 10) {
		t.Errorf("source content revision = %q, want %d", diff.SourceVector.ContentRevision, devRevision)
	}
	if diff.TargetVector.ContentRevision != strconv.FormatInt(prodRevision, 10) {
		t.Errorf("target content revision = %q, want %d", diff.TargetVector.ContentRevision, prodRevision)
	}
	revisions, err := fixture.applications.Revisions(context.Background(), application.ID)
	if err != nil {
		t.Fatalf("application Revisions: %v", err)
	}
	wantStructure := strconv.FormatInt(revisions.StructureRevision, 10)
	if diff.SourceVector.StructureRevision != wantStructure || diff.TargetVector.StructureRevision != wantStructure {
		t.Errorf("structure revisions = %q/%q, want %q",
			diff.SourceVector.StructureRevision, diff.TargetVector.StructureRevision, wantStructure)
	}
	wantHash, err := canonical.ExportStructureHash([]string{"en", "de"}, []string{"admin", "app"})
	if err != nil {
		t.Fatalf("ExportStructureHash: %v", err)
	}
	if diff.SourceVector.ExportStructureHash != wantHash || diff.TargetVector.ExportStructureHash != wantHash {
		t.Errorf("export structure hashes = %q/%q, want %q",
			diff.SourceVector.ExportStructureHash, diff.TargetVector.ExportStructureHash, wantHash)
	}

	// The complete taxonomy.
	if !reflect.DeepEqual(diff.Result.Values, goldenDiffExpectedDetails()) {
		t.Errorf("value details mismatch:\n got: %v\nwant: %v", diff.Result.Values, goldenDiffExpectedDetails())
	}
	if !reflect.DeepEqual(diff.Result.Keys, goldenDiffExpectedKeys()) {
		t.Errorf("key summaries mismatch:\n got: %v\nwant: %v", diff.Result.Keys, goldenDiffExpectedKeys())
	}
	assertDiffCounts(t, diff.Result, goldenDiffExpectedCounts())
	assertDiffInternallyConsistent(t, diff)
}

// diffDirectionReverseMirrors proves DFF-001's either-direction guarantee on
// the real storage: diffing the same pair in the reverse direction mirrors
// the taxonomy — creations become deletions and vice versa, modifications
// keep their classification with swapped side states, the aggregate delta
// counts swap, missingValues follows the new post-state (the new source),
// and the change-set hash changes (direction is bound into it).
func diffDirectionReverseMirrors(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	seedDiffGoldenMatrix(t, fixture, application.ID)
	actor := actorFor(reader)

	forward := runDiff(t, fixture, actor, "acme", "dev", "prod")
	reverse := runDiff(t, fixture, actor, "acme", "prod", "dev")

	if reverse.SourceEnvironment != "prod" || reverse.TargetEnvironment != "dev" {
		t.Fatalf("reverse direction = %s->%s, want prod->dev", reverse.SourceEnvironment, reverse.TargetEnvironment)
	}
	f, r := forward.Result, reverse.Result
	if f.CreatedKeys != r.DeletedKeys || f.DeletedKeys != r.CreatedKeys ||
		f.CreatedValues != r.DeletedValues || f.DeletedValues != r.CreatedValues {
		t.Errorf("creation/deletion do not mirror: forward %+v reverse %+v", f, r)
	}
	if f.ModifiedKeys != r.ModifiedKeys || f.ModifiedValues != r.ModifiedValues ||
		f.UnchangedKeys != r.UnchangedKeys || f.UnchangedValues != r.UnchangedValues {
		t.Errorf("modified/unchanged do not mirror: forward %+v reverse %+v", f, r)
	}
	// missingValues is the post-state (source-side) state count: 10 missing
	// cells in dev, 9 in prod for the golden matrix.
	if f.MissingValues != 10 || r.MissingValues != 9 {
		t.Errorf("missingValues = forward %d reverse %d, want 10/9 (post-state state counts)", f.MissingValues, r.MissingValues)
	}
	if len(f.Values) != len(r.Values) {
		t.Fatalf("detail counts differ: forward %d reverse %d", len(f.Values), len(r.Values))
	}
	reverseByCell := make(map[string]domain.DiffValueDetail, len(r.Values))
	for _, detail := range r.Values {
		reverseByCell[detail.NamespaceSlug+"/"+detail.Key+"/"+detail.Locale] = detail
	}
	mirrorChange := map[domain.DiffChange]domain.DiffChange{
		domain.DiffCreated: domain.DiffDeleted, domain.DiffDeleted: domain.DiffCreated, domain.DiffModified: domain.DiffModified,
	}
	for _, detail := range f.Values {
		mirror, ok := reverseByCell[detail.NamespaceSlug+"/"+detail.Key+"/"+detail.Locale]
		if !ok {
			t.Errorf("forward detail %s/%s/%s has no reverse mirror", detail.NamespaceSlug, detail.Key, detail.Locale)
			continue
		}
		if mirror.Change != mirrorChange[detail.Change] {
			t.Errorf("cell %s/%s/%s reverse change = %s, want %s",
				detail.NamespaceSlug, detail.Key, detail.Locale, mirror.Change, mirrorChange[detail.Change])
		}
		if mirror.Source != detail.Target || mirror.Target != detail.Source {
			t.Errorf("cell %s/%s/%s states not swapped", detail.NamespaceSlug, detail.Key, detail.Locale)
		}
	}
	if forward.ChangeSetHash == reverse.ChangeSetHash {
		t.Errorf("change-set hash does not bind direction: both %q", forward.ChangeSetHash)
	}
	assertDiffInternallyConsistent(t, forward)
	assertDiffInternallyConsistent(t, reverse)
}

// diffMissingVsEmptyDistinct proves on the real storage of both backends
// that missing versus empty remains distinct across every combination: the
// empty string is a present value, so missing-vs-empty is a deletion,
// empty-vs-missing is a creation, empty-vs-text and text-vs-empty are
// modifications, and missing-vs-missing / empty-vs-empty are unchanged.
func diffMissingVsEmptyDistinct(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")

	// One shared key per combination; both locales (en, de) carry the same
	// pattern so every key has two identical cells.
	specs := []struct {
		key  string
		dev  *string
		prod *string
	}{
		{key: "mm", dev: nil, prod: nil},
		{key: "ee", dev: diffStrPtr(""), prod: diffStrPtr("")},
		{key: "me", dev: nil, prod: diffStrPtr("")},
		{key: "em", dev: diffStrPtr(""), prod: nil},
		{key: "et", dev: diffStrPtr(""), prod: diffStrPtr("x")},
		{key: "te", dev: diffStrPtr("x"), prod: diffStrPtr("")},
		{key: "tt", dev: diffStrPtr("x"), prod: diffStrPtr("x")},
		{key: "mt", dev: nil, prod: diffStrPtr("x")},
		{key: "tm", dev: diffStrPtr("x"), prod: nil},
	}
	for _, spec := range specs {
		fixture.seedStoreKey(t, application.ID, "dev", "app", spec.key)
		fixture.seedStoreKey(t, application.ID, "prod", "app", spec.key)
		for _, locale := range []string{"en", "de"} {
			if spec.dev != nil {
				fixture.seedStoreValue(t, application.ID, "dev", "app", spec.key, locale, *spec.dev)
			}
			if spec.prod != nil {
				fixture.seedStoreValue(t, application.ID, "prod", "app", spec.key, locale, *spec.prod)
			}
		}
	}

	diff := runDiff(t, fixture, actorFor(reader), "acme", "dev", "prod")

	// Expected per-key classification (each key has two identical cells).
	wantKeyChange := map[string]domain.DiffChange{
		"mm": domain.DiffUnchanged, "ee": domain.DiffUnchanged, "tt": domain.DiffUnchanged,
		"me": domain.DiffModified, "em": domain.DiffModified, "et": domain.DiffModified,
		"te": domain.DiffModified, "mt": domain.DiffModified, "tm": domain.DiffModified,
	}
	if len(diff.Result.Keys) != len(specs) {
		t.Fatalf("key summaries = %d, want %d", len(diff.Result.Keys), len(specs))
	}
	for _, key := range diff.Result.Keys {
		if key.Change != wantKeyChange[key.Key] {
			t.Errorf("key %q change = %s, want %s", key.Key, key.Change, wantKeyChange[key.Key])
		}
	}
	// Every delta appears twice (en + de) with exact both-side states. The
	// expected list is sorted into the emitted (key, locale) ASCII order.
	type wantDetail struct {
		key, locale string
		change      domain.DiffChange
		source      string // diffCellState form
		target      string
	}
	var wantDetails []wantDetail
	for _, spec := range specs {
		var change domain.DiffChange
		switch {
		case spec.dev == nil && spec.prod == nil:
			continue // unchanged missing: no detail
		case spec.dev != nil && spec.prod != nil && *spec.dev == *spec.prod:
			continue // unchanged present: no detail
		case spec.dev != nil && spec.prod == nil:
			change = domain.DiffCreated
		case spec.dev == nil && spec.prod != nil:
			change = domain.DiffDeleted
		default:
			change = domain.DiffModified
		}
		for _, locale := range []string{"de", "en"} { // ASCII order within a key
			wantDetails = append(wantDetails, wantDetail{
				key: spec.key, locale: locale, change: change,
				source: diffCellState(domain.DiffValueState{Present: spec.dev != nil, Text: stringVal(spec.dev)}),
				target: diffCellState(domain.DiffValueState{Present: spec.prod != nil, Text: stringVal(spec.prod)}),
			})
		}
	}
	sort.Slice(wantDetails, func(i, j int) bool {
		if wantDetails[i].key != wantDetails[j].key {
			return wantDetails[i].key < wantDetails[j].key
		}
		return wantDetails[i].locale < wantDetails[j].locale
	})
	if len(diff.Result.Values) != len(wantDetails) {
		t.Fatalf("details = %d, want %d\n%v", len(diff.Result.Values), len(wantDetails), diff.Result.Values)
	}
	for i, want := range wantDetails {
		got := diff.Result.Values[i]
		if got.Key != want.key || got.Locale != want.locale || got.Change != want.change ||
			diffCellState(got.Source) != want.source || diffCellState(got.Target) != want.target {
			t.Errorf("detail %d = %s/%s %s %s->%s, want %s/%s %s %s->%s",
				i, got.Key, got.Locale, got.Change, diffCellState(got.Source), diffCellState(got.Target),
				want.key, want.locale, want.change, want.source, want.target)
		}
	}
	// Aggregate counts: created 4 (em+tm ×2), deleted 4 (me+mt ×2), modified
	// 4 (et+te ×2), missing 6 (mm 2 + me 2 + mt 2), unchanged 4 (ee 2 + tt 2).
	assertDiffCounts(t, diff.Result, diffCounts{
		modifiedKeys: 6, unchangedKeys: 3,
		createdValues: 4, modifiedValues: 4, deletedValues: 4,
		missingValues: 6, unchangedValues: 4,
	})
	assertDiffInternallyConsistent(t, diff)
}

// stringVal dereferences a *string cell spec, mapping nil to "".
func stringVal(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// diffIdenticalEnvironmentsRejected proves the DFF-001 distinctness rule:
// an identical source and target is a grant-independent 400 invalid_argument
// (validate-before-authorize), never a silently empty diff, and malformed
// slugs are rejected the same way for every caller.
func diffIdenticalEnvironmentsRejected(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	stranger := fixture.createUser(t, "stranger@example.test")

	requireDiffError(t, runDiffErr(fixture, actorFor(reader), "acme", "dev", "dev"), 400, translations.CodeInvalidArgument)
	// Grant-independent: the same rejection fires for a caller with no grants.
	requireDiffError(t, runDiffErr(fixture, actorFor(stranger), "acme", "dev", "dev"), 400, translations.CodeInvalidArgument)
	requireDiffError(t, runDiffErr(fixture, actorFor(stranger), "acme", "Dev", "prod"), 400, translations.CodeInvalidArgument)
	requireDiffError(t, runDiffErr(fixture, actorFor(stranger), "acme", "dev", ""), 400, translations.CodeInvalidArgument)
}

// diffUnknownEnvironmentClassified proves the deterministic sentinel
// classification: an unknown source or target environment answers 404
// environment_not_found for an authorized caller (the source is proven
// first), and an unknown application answers 404 application_not_found.
func diffUnknownEnvironmentClassified(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	actor := actorFor(reader)

	requireDiffError(t, runDiffErr(fixture, actor, "acme", "missing", "prod"), 404, translations.CodeEnvironmentNotFound)
	requireDiffError(t, runDiffErr(fixture, actor, "acme", "dev", "missing"), 404, translations.CodeEnvironmentNotFound)
	requireDiffError(t, runDiffErr(fixture, actor, "missing", "dev", "prod"), 404, translations.CodeApplicationNotFound)
}

// diffCrossApplicationIsolated proves DFF-001's cross-application boundary:
// the command names exactly one application (cross-application diff is
// structurally absent), environment slugs are application-scoped (an
// environment that exists only in another application classifies 404), and a
// caller holding grants on one application is denied on another.
func diffCrossApplicationIsolated(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	acme := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, acme.ID)
	other := fixture.createApplication(t, "other")
	fixture.buildStructure(t, other.ID)
	if _, err := fixture.environments.Create(context.Background(), other.ID, "staging", "Name staging"); err != nil {
		t.Fatalf("create staging in other: %v", err)
	}
	acmeReader := fixture.createUser(t, "acme-reader@example.test")
	fixture.grant(t, acme.ID, acmeReader.ID, "content.read")
	otherReader := fixture.createUser(t, "other-reader@example.test")
	fixture.grant(t, other.ID, otherReader.ID, "content.read")

	// A caller with grants on acme only is denied on other (403, fail-closed).
	requireDiffError(t, runDiffErr(fixture, actorFor(acmeReader), "other", "dev", "prod"), 403, translations.CodePermissionDenied)
	// ...and vice versa.
	requireDiffError(t, runDiffErr(fixture, actorFor(otherReader), "acme", "dev", "prod"), 403, translations.CodePermissionDenied)
	// Environment slugs are application-scoped: staging exists only in other,
	// so within acme it classifies 404 environment_not_found.
	requireDiffError(t, runDiffErr(fixture, actorFor(acmeReader), "acme", "dev", "staging"), 404, translations.CodeEnvironmentNotFound)
	// Sanity: the same pair succeeds inside the application that owns it.
	diff := runDiff(t, fixture, actorFor(otherReader), "other", "dev", "staging")
	assertDiffInternallyConsistent(t, diff)
}

// diffAuthorizationRequiresBothSides proves the fail-closed authorization
// rule: a diff reads BOTH environments, so content.read is required at
// whole-environment scope on each side — an environment-scoped grant on one
// side only, a write-only grant, namespace-scoped grants, or no grants are
// all denied 403, while application-scope read or both environment grants
// succeed.
func diffAuthorizationRequiresBothSides(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.seedStoreValue(t, application.ID, "dev", "app", "k", "en", "dev-value")
	fixture.seedStoreValue(t, application.ID, "prod", "app", "k", "en", "prod-value")

	newActor := func(email string, scopes ...string) translations.Actor {
		user := fixture.createUser(t, email)
		for _, scope := range scopes {
			fixture.grant(t, application.ID, user.ID, scope)
		}
		return actorFor(user)
	}

	// Application-scope read: both directions succeed.
	appReader := newActor("app-reader@example.test", "content.read")
	assertDiffInternallyConsistent(t, runDiff(t, fixture, appReader, "acme", "dev", "prod"))
	assertDiffInternallyConsistent(t, runDiff(t, fixture, appReader, "acme", "prod", "dev"))

	// Environment-scoped read on one side only: denied in both directions
	// (the missing side is refused, whichever position it occupies).
	devOnly := newActor("dev-only@example.test", "env:dev:content.read")
	requireDiffError(t, runDiffErr(fixture, devOnly, "acme", "dev", "prod"), 403, translations.CodePermissionDenied)
	requireDiffError(t, runDiffErr(fixture, devOnly, "acme", "prod", "dev"), 403, translations.CodePermissionDenied)
	prodOnly := newActor("prod-only@example.test", "env:prod:content.read")
	requireDiffError(t, runDiffErr(fixture, prodOnly, "acme", "dev", "prod"), 403, translations.CodePermissionDenied)

	// Both environment grants: succeeds.
	bothEnvs := newActor("both-envs@example.test", "env:dev:content.read", "env:prod:content.read")
	assertDiffInternallyConsistent(t, runDiff(t, fixture, bothEnvs, "acme", "dev", "prod"))

	// Write-only: read is not implied by write.
	writeOnly := newActor("write-only@example.test", "content.write")
	requireDiffError(t, runDiffErr(fixture, writeOnly, "acme", "dev", "prod"), 403, translations.CodePermissionDenied)

	// Namespace-scoped grants never satisfy a whole-environment requirement
	// (fail-closed, never silently narrowed) — even on every namespace of
	// both environments.
	nsReader := newActor("ns-reader@example.test",
		"ns:dev:app:content.read", "ns:dev:admin:content.read",
		"ns:prod:app:content.read", "ns:prod:admin:content.read")
	requireDiffError(t, runDiffErr(fixture, nsReader, "acme", "dev", "prod"), 403, translations.CodePermissionDenied)

	// No grants: denied.
	stranger := newActor("stranger@example.test")
	requireDiffError(t, runDiffErr(fixture, stranger, "acme", "dev", "prod"), 403, translations.CodePermissionDenied)
}

// diffEmptyEnvironments proves two never-written environments produce a
// complete empty diff: no details, no key summaries, every count zero,
// content revision "0" on both sides, and a well-formed change-set hash.
func diffEmptyEnvironments(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")

	diff := runDiff(t, fixture, actorFor(reader), "acme", "dev", "prod")
	if len(diff.Result.Values) != 0 || len(diff.Result.Keys) != 0 {
		t.Errorf("empty diff carries details %v keys %v", diff.Result.Values, diff.Result.Keys)
	}
	assertDiffCounts(t, diff.Result, diffCounts{})
	if diff.SourceVector.ContentRevision != "0" || diff.TargetVector.ContentRevision != "0" {
		t.Errorf("never-written content revisions = %q/%q, want \"0\"/\"0\"",
			diff.SourceVector.ContentRevision, diff.TargetVector.ContentRevision)
	}
	assertDiffInternallyConsistent(t, diff)
}

// diffRevisionVectorsCoherent proves the diff's revision vectors and content
// reflect one consistent state: both content revisions match independent
// domain reads, the structure revision and export structure hash match
// independent recomputation, the taxonomy equals domain.ComputeDiff over
// independently-read snapshot rows, and a subsequent write advances exactly
// the written side's revision and taxonomy.
func diffRevisionVectorsCoherent(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	actor := actorFor(reader)

	fixture.seedStoreValue(t, application.ID, "dev", "app", "a", "en", "1")
	fixture.seedStoreValue(t, application.ID, "dev", "app", "b", "en", "2")
	fixture.seedStoreValue(t, application.ID, "prod", "app", "a", "en", "1")

	diff := runDiff(t, fixture, actor, "acme", "dev", "prod")

	devRevision := fixture.contentRevision(t, application.ID, "dev")
	prodRevision := fixture.contentRevision(t, application.ID, "prod")
	if diff.SourceVector.ContentRevision != strconv.FormatInt(devRevision, 10) ||
		diff.TargetVector.ContentRevision != strconv.FormatInt(prodRevision, 10) {
		t.Errorf("content revisions = %q/%q, want %d/%d",
			diff.SourceVector.ContentRevision, diff.TargetVector.ContentRevision, devRevision, prodRevision)
	}
	if devRevision == prodRevision {
		t.Fatalf("test setup error: dev and prod revisions should differ (%d)", devRevision)
	}

	// The taxonomy equals the pure computation over independently-read rows.
	expected, err := domain.ComputeDiff([]string{"en", "de"},
		readDiffSide(t, fixture, application.ID, "dev"),
		readDiffSide(t, fixture, application.ID, "prod"))
	if err != nil {
		t.Fatalf("ComputeDiff: %v", err)
	}
	if !reflect.DeepEqual(diff.Result, expected) {
		t.Errorf("result mismatch:\n got: %+v\nwant: %+v", diff.Result, expected)
	}

	// A write to dev advances exactly the source side: the fresh diff carries
	// the advanced source revision, the unchanged target revision, and the
	// new taxonomy (one more modification).
	fixture.seedStoreValue(t, application.ID, "dev", "app", "a", "en", "1-changed")
	fresh := runDiff(t, fixture, actor, "acme", "dev", "prod")
	if fresh.SourceVector.ContentRevision != strconv.FormatInt(devRevision+1, 10) {
		t.Errorf("fresh source revision = %q, want %d", fresh.SourceVector.ContentRevision, devRevision+1)
	}
	if fresh.TargetVector.ContentRevision != strconv.FormatInt(prodRevision, 10) {
		t.Errorf("fresh target revision = %q, want %d (unchanged)", fresh.TargetVector.ContentRevision, prodRevision)
	}
	if fresh.Result.ModifiedValues != diff.Result.ModifiedValues+1 {
		t.Errorf("fresh modified values = %d, want %d", fresh.Result.ModifiedValues, diff.Result.ModifiedValues+1)
	}
	if fresh.ChangeSetHash == diff.ChangeSetHash {
		t.Errorf("change-set hash did not change after a content write: %q", fresh.ChangeSetHash)
	}
	assertDiffInternallyConsistent(t, fresh)
}

// diffConcurrentWritesCoherent proves the one-transaction read guarantee
// under concurrency on both backends: while a single writer performs a known
// interleaved sequence of actual-change writes to dev and prod, concurrent
// diffs every one of which (a) succeeds, (b) is internally consistent, and
// (c) carries a (source revision, target revision) pair that coexisted at
// some real instant — the pair set computable from the known write sequence.
// A diff that read the two environments in separate transactions could
// observe a pair that never coexisted (source read before a commit, target
// read after the next one); the single repeatable-read transaction makes
// that impossible.
func diffConcurrentWritesCoherent(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	actor := actorFor(reader)

	fixture.seedStoreValue(t, application.ID, "dev", "app", "counter", "en", "seed")
	fixture.seedStoreValue(t, application.ID, "prod", "app", "counter", "en", "seed")
	devBase := fixture.contentRevision(t, application.ID, "dev")
	prodBase := fixture.contentRevision(t, application.ID, "prod")

	const writes = 6
	type pair struct{ dev, prod int64 }
	coexisting := map[pair]bool{{devBase, prodBase}: true}
	for i := 1; i <= writes; i++ {
		coexisting[pair{devBase + int64(i), prodBase + int64(i-1)}] = true
		coexisting[pair{devBase + int64(i), prodBase + int64(i)}] = true
	}

	cmd := translations.DiffCommand{
		ApplicationSlug:       "acme",
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
	}
	var mu sync.Mutex
	var observed []pair
	var failures []error
	record := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		failures = append(failures, err)
	}
	runOne := func() {
		diff, err := fixture.service.DiffEnvironments(context.Background(), actor, cmd)
		if err != nil {
			record(fmt.Errorf("DiffEnvironments: %w", err))
			return
		}
		if err := checkDiffInternallyConsistent(diff); err != nil {
			record(err)
			return
		}
		sourceRevision, err1 := strconv.ParseInt(diff.SourceVector.ContentRevision, 10, 64)
		targetRevision, err2 := strconv.ParseInt(diff.TargetVector.ContentRevision, 10, 64)
		if err1 != nil || err2 != nil {
			record(fmt.Errorf("unparseable revisions %q/%q", diff.SourceVector.ContentRevision, diff.TargetVector.ContentRevision))
			return
		}
		mu.Lock()
		observed = append(observed, pair{sourceRevision, targetRevision})
		mu.Unlock()
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done)
		for i := 1; i <= writes; i++ {
			if _, err := fixture.translations.PutValue(context.Background(), application.ID, "dev", "app", "counter", "en", fmt.Sprintf("dev-%d", i)); err != nil {
				record(fmt.Errorf("dev write %d: %w", i, err))
				return
			}
			if _, err := fixture.translations.PutValue(context.Background(), application.ID, "prod", "app", "counter", "en", fmt.Sprintf("prod-%d", i)); err != nil {
				record(fmt.Errorf("prod write %d: %w", i, err))
				return
			}
		}
	}()
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					for j := 0; j < 3; j++ {
						runOne()
					}
					return
				default:
					runOne()
				}
			}
		}()
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	for _, err := range failures {
		t.Errorf("concurrent diff failure: %v", err)
	}
	if len(observed) == 0 {
		t.Fatal("no diffs observed during concurrency")
	}
	for _, p := range observed {
		if !coexisting[p] {
			t.Errorf("observed revision pair (%d, %d) never coexisted; base (%d, %d)", p.dev, p.prod, devBase, prodBase)
		}
	}

	// After the writers finished, the revisions are exactly the base plus the
	// write count on each side, and the final diff matches an independent
	// recomputation.
	if got := fixture.contentRevision(t, application.ID, "dev"); got != devBase+writes {
		t.Errorf("final dev revision = %d, want %d", got, devBase+writes)
	}
	if got := fixture.contentRevision(t, application.ID, "prod"); got != prodBase+writes {
		t.Errorf("final prod revision = %d, want %d", got, prodBase+writes)
	}
	final := runDiff(t, fixture, actor, "acme", "dev", "prod")
	if final.SourceVector.ContentRevision != strconv.FormatInt(devBase+writes, 10) ||
		final.TargetVector.ContentRevision != strconv.FormatInt(prodBase+writes, 10) {
		t.Errorf("final revisions = %q/%q, want %d/%d",
			final.SourceVector.ContentRevision, final.TargetVector.ContentRevision, devBase+writes, prodBase+writes)
	}
	expected, err := domain.ComputeDiff([]string{"en", "de"},
		readDiffSide(t, fixture, application.ID, "dev"),
		readDiffSide(t, fixture, application.ID, "prod"))
	if err != nil {
		t.Fatalf("ComputeDiff: %v", err)
	}
	if !reflect.DeepEqual(final.Result, expected) {
		t.Errorf("final result mismatch:\n got: %+v\nwant: %+v", final.Result, expected)
	}
	assertDiffInternallyConsistent(t, final)
}

// goldenDiffChangeSetHash pins the deterministic change-set hash of the
// golden matrix dev → prod diff. The hash covers the ordered pair identity,
// the shared structure dimensions, and the complete taxonomy under the
// canonical codec, so both backends must produce this exact value; during
// implementation the digest was additionally cross-verified with an
// independent Python SHA-256 computation over the hand-transcribed canonical
// document bytes (ADR-0050).
const goldenDiffChangeSetHash = "sha256:4fac83b92077ff8093a9adb980139e6f8b7f60c128af7a514ae8f0b96eb1b8e9"

// diffGoldenChangeSetHash proves the change-set identity is deterministic
// and backend-independent: the golden matrix diff produces the pinned hash,
// a repeated call reproduces it exactly, and the reverse direction produces
// a different one.
func diffGoldenChangeSetHash(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	seedDiffGoldenMatrix(t, fixture, application.ID)
	actor := actorFor(reader)

	diff := runDiff(t, fixture, actor, "acme", "dev", "prod")
	t.Logf("golden change-set hash: %s", diff.ChangeSetHash)
	if diff.ChangeSetHash != goldenDiffChangeSetHash {
		t.Errorf("change-set hash = %q, want pinned %q", diff.ChangeSetHash, goldenDiffChangeSetHash)
	}
	again := runDiff(t, fixture, actor, "acme", "dev", "prod")
	if again.ChangeSetHash != diff.ChangeSetHash {
		t.Errorf("repeated diff hash = %q, want identical %q", again.ChangeSetHash, diff.ChangeSetHash)
	}
	reverse := runDiff(t, fixture, actor, "acme", "prod", "dev")
	if reverse.ChangeSetHash == diff.ChangeSetHash {
		t.Errorf("reverse direction hash equals forward hash %q; direction is not bound", diff.ChangeSetHash)
	}
}
