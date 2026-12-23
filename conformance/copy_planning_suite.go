package conformance

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/translations"
)

// CopyPlanningSuite is the executable mapping for
// `make conformance SUITE=copy_planning` (implementation plan P4-004, REQ
// DFF-003, DOM-006). It runs the real dual-backend previous-environment
// mirror planning of internal/translations Service.PlanPreviousCopy — which
// composes the P1-009 environment linear order, the P4-001 directional diff,
// and the P2-001 authorization engine — against the current production
// migrations on every selected backend leg, at the service level (the HTTP
// copy-preview/apply routes are registered in api/openapi/v1/openapi.json
// but deliberately unmounted until P4-006).
//
// Per the P4-004 plan text the suite proves: only the immediate predecessor
// in the CURRENT linear order is accepted as source (non-predecessors,
// first-environment targets, cross-application and unknown slugs, and
// identical source/target are rejected with their exact classifications,
// including after inserts and reorders that change the predecessor at
// execution time); the plan makes the full target exactly match the source —
// every creation, modification, deletion, and missing-value propagation
// across ALL namespaces and ALL application locales — proven by applying the
// plan in-test and demonstrating byte-exact equality through independent
// snapshot reads and a zero-delta fresh diff; the plan artifact is
// self-contained (it transforms a scratch environment holding the target's
// original state into the source state); empty-source edge cases (empty
// source environment, empty/empty no-op, zero-namespace application with a
// valid empty-scope receipt binding); the receipt binding inputs match what
// internal/receipts validates (Binding.Validate passes, namespace-revision
// map keys equal the scope set exactly, truthful counts, revisions matching
// independent reads); fail-closed both-sides authorization; and determinism
// of the change-set hash across backends, pinned to the P4-001 golden
// constant that was cross-verified with an independent Python SHA-256.
//
// It claims NO apply, NO outbox integration, NO idempotency wrapping, and NO
// HTTP routes (all P4-006 scope).
func CopyPlanningSuite() Suite {
	return Suite{
		Name: "copy_planning",
		Cases: []Case{
			{Name: "predecessor_enforcement_matrix", Requirements: []string{"DFF-003", "DOM-006"}, Run: copyPlanPredecessorEnforcementMatrix},
			{Name: "full_mirror_plan_equality", Requirements: []string{"DFF-003"}, Run: copyPlanFullMirrorEquality},
			{Name: "plan_applies_to_scratch_target", Requirements: []string{"DFF-003"}, Run: copyPlanAppliesToScratchTarget},
			{Name: "missing_value_propagation", Requirements: []string{"DFF-003", "DOM-009"}, Run: copyPlanMissingValuePropagation},
			{Name: "deletion_propagation", Requirements: []string{"DFF-003"}, Run: copyPlanDeletionPropagation},
			{Name: "empty_source_edge_cases", Requirements: []string{"DFF-003", "DOM-006"}, Run: copyPlanEmptySourceEdgeCases},
			{Name: "plan_binding_inputs_valid", Requirements: []string{"DFF-003", "DFF-004"}, Run: copyPlanBindingInputsValid},
			{Name: "change_set_hash_deterministic", Requirements: []string{"DFF-003", "DFF-002"}, Run: copyPlanChangeSetHashDeterministic},
			{Name: "authorization_fail_closed", Requirements: []string{"AUTH-003", "DFF-003"}, Run: copyPlanAuthorizationFailClosed},
			{Name: "concurrent_reorder_never_tears_plan", Requirements: []string{"DFF-003", "DOM-006"}, Run: copyPlanConcurrentReorderNeverTears},
			{Name: "storage_failure_maps_503_database_unavailable", Requirements: []string{"DFF-003", "DFF-004"}, Run: copyPlanStorageFailureMaps503},
		},
	}
}

// ---- helpers ----

// copyPlanRun executes one service-level planning call and fails the test on
// error.
func copyPlanRun(t *testing.T, fixture *crudFixture, actor translations.Actor, app, source, target string) translations.CopyPlan {
	t.Helper()
	plan, err := fixture.service.PlanPreviousCopy(context.Background(), actor, translations.CopyPlanCommand{
		ApplicationSlug:       app,
		SourceEnvironmentSlug: source,
		TargetEnvironmentSlug: target,
	})
	if err != nil {
		t.Fatalf("PlanPreviousCopy(%s %s->%s): %v", app, source, target, err)
	}
	return plan
}

// copyPlanRunErr executes one service-level planning call returning the raw
// error.
func copyPlanRunErr(fixture *crudFixture, actor translations.Actor, app, source, target string) error {
	_, err := fixture.service.PlanPreviousCopy(context.Background(), actor, translations.CopyPlanCommand{
		ApplicationSlug:       app,
		SourceEnvironmentSlug: source,
		TargetEnvironmentSlug: target,
	})
	return err
}

// copyPlanRequireError asserts the exact service error status and code.
func copyPlanRequireError(t *testing.T, err error, status int, code string) {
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

// copyPlanApply applies one plan's operations to the given target environment
// through the P2-006 domain store — the in-test apply that proves full-mirror
// equality (the production staged set-based apply is P4-006 scope). Key
// deletions run first (they remove the key's values with the presence row),
// then key creations, then the value deltas of the remaining keys; every
// operation names the plan's post-state (source-side) value.
func copyPlanApply(t *testing.T, fixture *crudFixture, applicationID, target string, plan translations.CopyPlan) {
	t.Helper()
	bg := context.Background()
	deletedKeys := make(map[[2]string]struct{})
	for _, key := range plan.Result.Keys {
		switch key.Change {
		case domain.DiffDeleted:
			deletedKeys[[2]string{key.NamespaceSlug, key.Key}] = struct{}{}
			if err := fixture.translations.DeleteKey(bg, applicationID, target, key.NamespaceSlug, key.Key); err != nil {
				t.Fatalf("apply delete key %s/%s: %v", key.NamespaceSlug, key.Key, err)
			}
		case domain.DiffCreated:
			if _, _, err := fixture.translations.PutKey(bg, applicationID, target, key.NamespaceSlug, key.Key); err != nil {
				t.Fatalf("apply create key %s/%s: %v", key.NamespaceSlug, key.Key, err)
			}
		}
	}
	for _, detail := range plan.Result.Values {
		if _, deleted := deletedKeys[[2]string{detail.NamespaceSlug, detail.Key}]; deleted {
			// The key deletion already removed this cell with the presence
			// row; a deleted key's value deltas are redundant operations.
			continue
		}
		switch detail.Change {
		case domain.DiffCreated, domain.DiffModified:
			if !detail.Source.Present {
				t.Fatalf("apply detail %s/%s/%s: %s change without a present source state", detail.NamespaceSlug, detail.Key, detail.Locale, detail.Change)
			}
			if _, err := fixture.translations.PutValue(bg, applicationID, target, detail.NamespaceSlug, detail.Key, detail.Locale, detail.Source.Text); err != nil {
				t.Fatalf("apply put value %s/%s/%s: %v", detail.NamespaceSlug, detail.Key, detail.Locale, err)
			}
		case domain.DiffDeleted:
			if _, err := fixture.translations.DeleteValue(bg, applicationID, target, detail.NamespaceSlug, detail.Key, detail.Locale); err != nil {
				t.Fatalf("apply delete value %s/%s/%s: %v", detail.NamespaceSlug, detail.Key, detail.Locale, err)
			}
		default:
			t.Fatalf("apply detail %s/%s/%s: unexpected change %q", detail.NamespaceSlug, detail.Key, detail.Locale, detail.Change)
		}
	}
}

// copyPlanAssertMirrorEqual proves two environments hold byte-exact identical
// content — the same key-presence set and the same present-value cells, with
// missing versus empty distinct — through independent snapshot reads plus a
// fresh directional diff that must produce ZERO deltas (any difference,
// including a missing-versus-empty cell, would be a delta in the P4-001
// taxonomy).
func copyPlanAssertMirrorEqual(t *testing.T, fixture *crudFixture, actor translations.Actor, application domain.Application, sourceEnv, targetEnv string) {
	t.Helper()
	bg := context.Background()
	keySet := func(env string) map[[2]string]struct{} {
		keys, err := fixture.translations.ListSnapshotKeys(bg, application.ID, env, nil)
		if err != nil {
			t.Fatalf("ListSnapshotKeys(%s): %v", env, err)
		}
		set := make(map[[2]string]struct{}, len(keys))
		for _, key := range keys {
			set[[2]string{key.NamespaceSlug, key.Key}] = struct{}{}
		}
		return set
	}
	valueMap := func(env string) map[[3]string]string {
		values, err := fixture.translations.ListSnapshotValues(bg, application.ID, env, nil)
		if err != nil {
			t.Fatalf("ListSnapshotValues(%s): %v", env, err)
		}
		result := make(map[[3]string]string, len(values))
		for _, value := range values {
			result[[3]string{value.NamespaceSlug, value.Key, value.Locale}] = value.Value
		}
		return result
	}
	if !reflect.DeepEqual(keySet(sourceEnv), keySet(targetEnv)) {
		t.Errorf("key presence differs between %s and %s", sourceEnv, targetEnv)
	}
	if !reflect.DeepEqual(valueMap(sourceEnv), valueMap(targetEnv)) {
		t.Errorf("present values differ between %s and %s", sourceEnv, targetEnv)
	}
	diff, err := fixture.service.DiffEnvironments(bg, actor, translations.DiffCommand{
		ApplicationSlug:       application.Slug,
		SourceEnvironmentSlug: sourceEnv,
		TargetEnvironmentSlug: targetEnv,
	})
	if err != nil {
		t.Fatalf("DiffEnvironments(%s->%s): %v", sourceEnv, targetEnv, err)
	}
	if diff.Result.CreatedKeys != 0 || diff.Result.ModifiedKeys != 0 || diff.Result.DeletedKeys != 0 ||
		diff.Result.CreatedValues != 0 || diff.Result.ModifiedValues != 0 || diff.Result.DeletedValues != 0 {
		t.Errorf("diff %s->%s after mirror = %+v, want zero deltas", sourceEnv, targetEnv, diff.Result)
	}
}

// ---- cases ----

// copyPlanPredecessorEnforcementMatrix proves the DFF-003/DOM-006 enforcement
// matrix on both backends: only the immediate predecessor in the CURRENT
// linear order is accepted; non-predecessors, first-environment targets,
// cross-application and unknown slugs, and identical source/target are
// rejected with their exact classifications — including after an insert and a
// reorder that change the predecessor at execution time.
func copyPlanPredecessorEnforcementMatrix(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID) // order [dev, prod]
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	actor := actorFor(reader)

	// Immediate predecessor accepted.
	plan := copyPlanRun(t, fixture, actor, "acme", "dev", "prod")
	if plan.SourceEnvironment != "dev" || plan.TargetEnvironment != "prod" {
		t.Errorf("plan direction = %s->%s, want dev->prod", plan.SourceEnvironment, plan.TargetEnvironment)
	}

	// First-environment target: dev has no predecessor, so no source can ever
	// be permitted — even an existing environment of the application.
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "prod", "dev"), 400, translations.CodeInvalidArgument)

	// Insert staging between dev and prod: order [dev, staging, prod].
	if _, err := fixture.environments.Insert(bg, application.ID, "staging", "Name staging", 1); err != nil {
		t.Fatalf("Insert staging: %v", err)
	}
	// dev is no longer prod's predecessor: rejected 409
	// copy_predecessor_changed (m6 — the in-snapshot re-verification failure
	// is a state conflict mapped to the registered wire revision_conflict).
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "dev", "prod"), 409, translations.CodeCopyPredecessorChanged)
	// staging IS prod's new predecessor: accepted.
	copyPlanRun(t, fixture, actor, "acme", "staging", "prod")
	// staging's predecessor is dev: accepted; prod is not staging's
	// predecessor: rejected 409.
	copyPlanRun(t, fixture, actor, "acme", "dev", "staging")
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "prod", "staging"), 409, translations.CodeCopyPredecessorChanged)

	// Reorder to [prod, dev, staging]: the predecessor changes at execution
	// time (DOM-006). prod is now first (no predecessor — 400 request-shape
	// failure); dev's predecessor is prod; staging's predecessor is dev.
	if err := fixture.environments.Reorder(bg, application.ID, []string{"prod", "dev", "staging"}); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "dev", "prod"), 400, translations.CodeInvalidArgument)
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "staging", "prod"), 400, translations.CodeInvalidArgument)
	copyPlanRun(t, fixture, actor, "acme", "prod", "dev")
	copyPlanRun(t, fixture, actor, "acme", "dev", "staging")
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "prod", "staging"), 409, translations.CodeCopyPredecessorChanged)

	// Cross-application source: a slug that exists only in another application
	// classifies 404 exactly like the diff's unknown-environment
	// classification (environment slugs are application-scoped).
	other := fixture.createApplication(t, "other")
	fixture.buildStructure(t, other.ID)
	if _, err := fixture.environments.Create(bg, other.ID, "qa", "Name qa"); err != nil {
		t.Fatalf("create qa in other: %v", err)
	}
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "qa", "dev"), 404, translations.CodeEnvironmentNotFound)

	// Unknown target, unknown source, unknown application.
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "dev", "nope"), 404, translations.CodeEnvironmentNotFound)
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "nope", "dev"), 404, translations.CodeEnvironmentNotFound)
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "nope", "dev", "prod"), 404, translations.CodeApplicationNotFound)

	// Identical source and target is a malformed request (400), and malformed
	// slugs are grant-independent 400s.
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "dev", "dev"), 400, translations.CodeInvalidArgument)
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "", "dev"), 400, translations.CodeInvalidArgument)
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "dev", ""), 400, translations.CodeInvalidArgument)
}

// copyPlanFullMirrorEquality proves the plan makes the full target exactly
// match the source — the complete golden-matrix taxonomy of creations,
// modifications, deletions, and missing-value propagations across all
// namespaces and locales — by applying the plan in-test to the target and
// proving byte-exact equality, then proving a re-plan converges to a no-op.
func copyPlanFullMirrorEquality(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	actor := actorFor(reader)
	seedDiffGoldenMatrix(t, fixture, application.ID)

	plan := copyPlanRun(t, fixture, actor, "acme", "dev", "prod")
	if plan.Application != "acme" || plan.SourceEnvironment != "dev" || plan.TargetEnvironment != "prod" {
		t.Errorf("plan identity = %+v", plan)
	}
	// The plan covers ALL namespaces and ALL application locales.
	if !reflect.DeepEqual(plan.Namespaces, []string{"admin", "app"}) {
		t.Errorf("plan namespaces = %v, want [admin app]", plan.Namespaces)
	}
	if !reflect.DeepEqual(plan.Locales, []string{"en", "de"}) {
		t.Errorf("plan locales = %v, want [en de]", plan.Locales)
	}
	// The golden matrix counts (the same fixture the diff_taxonomy suite
	// pins): 3 created keys, 5 modified keys, 2 deleted keys, 3 unchanged.
	if plan.Result.CreatedKeys != 3 || plan.Result.ModifiedKeys != 5 || plan.Result.DeletedKeys != 2 || plan.Result.UnchangedKeys != 3 {
		t.Errorf("key counts = %d/%d/%d/%d, want 3/5/2/3",
			plan.Result.CreatedKeys, plan.Result.ModifiedKeys, plan.Result.DeletedKeys, plan.Result.UnchangedKeys)
	}
	if plan.Result.CreatedValues != 5 || plan.Result.ModifiedValues != 1 || plan.Result.DeletedValues != 4 {
		t.Errorf("value deltas = %d/%d/%d, want 5/1/4",
			plan.Result.CreatedValues, plan.Result.ModifiedValues, plan.Result.DeletedValues)
	}
	if plan.ChangeCounts.CreatedKeys != plan.Result.CreatedKeys ||
		plan.ChangeCounts.ModifiedKeys != plan.Result.ModifiedKeys ||
		plan.ChangeCounts.DeletedKeys != plan.Result.DeletedKeys ||
		plan.ChangeCounts.CreatedValues != plan.Result.CreatedValues ||
		plan.ChangeCounts.ModifiedValues != plan.Result.ModifiedValues ||
		plan.ChangeCounts.DeletedValues != plan.Result.DeletedValues ||
		plan.ChangeCounts.MissingValues != plan.Result.MissingValues {
		t.Errorf("change counts %+v do not match the result counts", plan.ChangeCounts)
	}

	// Apply the plan in-test to the target and prove byte-exact equality with
	// the source, including deletions and missing values.
	copyPlanApply(t, fixture, application.ID, "prod", plan)
	copyPlanAssertMirrorEqual(t, fixture, actor, application, "dev", "prod")

	// A re-plan over the converged state is a no-op with zero deltas.
	again := copyPlanRun(t, fixture, actor, "acme", "dev", "prod")
	if again.Result.CreatedKeys != 0 || again.Result.ModifiedKeys != 0 || again.Result.DeletedKeys != 0 ||
		again.Result.CreatedValues != 0 || again.Result.ModifiedValues != 0 || again.Result.DeletedValues != 0 {
		t.Errorf("re-plan after mirror = %+v, want a no-op", again.Result)
	}
}

// copyPlanAppliesToScratchTarget proves the plan artifact is self-contained:
// the plan computed for the real target transforms a SCRATCH environment
// holding the target's original state (read back through independent snapshot
// reads) into the source state, byte-exactly.
func copyPlanAppliesToScratchTarget(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	actor := actorFor(reader)
	seedDiffGoldenMatrix(t, fixture, application.ID)

	plan := copyPlanRun(t, fixture, actor, "acme", "dev", "prod")

	// Read the target's ORIGINAL state through independent snapshot reads and
	// reproduce it exactly in a scratch environment (appended after prod, so
	// the dev->prod predecessor relation is untouched).
	targetSide := readDiffSide(t, fixture, application.ID, "prod")
	if _, err := fixture.environments.Create(bg, application.ID, "scratch", "Name scratch"); err != nil {
		t.Fatalf("create scratch: %v", err)
	}
	for _, key := range targetSide.Keys {
		if _, _, err := fixture.translations.PutKey(bg, application.ID, "scratch", key.NamespaceSlug, key.Key); err != nil {
			t.Fatalf("seed scratch key %s/%s: %v", key.NamespaceSlug, key.Key, err)
		}
	}
	for _, value := range targetSide.Values {
		if _, err := fixture.translations.PutValue(bg, application.ID, "scratch", value.NamespaceSlug, value.Key, value.Locale, value.Value); err != nil {
			t.Fatalf("seed scratch value %s/%s/%s: %v", value.NamespaceSlug, value.Key, value.Locale, err)
		}
	}

	// The plan alone transforms the scratch target into the source state.
	copyPlanApply(t, fixture, application.ID, "scratch", plan)
	copyPlanAssertMirrorEqual(t, fixture, actor, application, "dev", "scratch")
}

// copyPlanMissingValuePropagation proves missing-value propagation with
// missing versus empty distinct (DOM-009): source-missing/target-present
// cells plan as deletions, target-missing/source-present cells as creations,
// missing-versus-empty is never conflated, and the MissingValues state count
// equals an independently computed post-state missing-cell count.
func copyPlanMissingValuePropagation(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	actor := actorFor(reader)

	// shared-deleted: source-missing, target-present -> deletion detail.
	fixture.seedStoreValue(t, application.ID, "prod", "app", "shared-deleted", "en", "alt")
	fixture.seedStoreKey(t, application.ID, "dev", "app", "shared-deleted")
	fixture.seedStoreKey(t, application.ID, "prod", "app", "shared-deleted")
	// shared-created: source-present, target-missing -> creation detail.
	fixture.seedStoreValue(t, application.ID, "dev", "app", "shared-created", "de", "neu")
	fixture.seedStoreKey(t, application.ID, "dev", "app", "shared-created")
	fixture.seedStoreKey(t, application.ID, "prod", "app", "shared-created")
	// miss-empty: source-missing, target PRESENT EMPTY -> deletion (never
	// unchanged, never conflated with a creation).
	fixture.seedStoreValue(t, application.ID, "prod", "app", "miss-empty", "en", "")
	fixture.seedStoreKey(t, application.ID, "dev", "app", "miss-empty")
	fixture.seedStoreKey(t, application.ID, "prod", "app", "miss-empty")
	// empty-miss: source PRESENT EMPTY, target-missing -> creation.
	fixture.seedStoreValue(t, application.ID, "dev", "app", "empty-miss", "en", "")
	fixture.seedStoreKey(t, application.ID, "dev", "app", "empty-miss")
	fixture.seedStoreKey(t, application.ID, "prod", "app", "empty-miss")
	// both-missing: no delta, but a post-state missing cell.
	fixture.seedStoreKey(t, application.ID, "dev", "app", "both-missing")
	fixture.seedStoreKey(t, application.ID, "prod", "app", "both-missing")

	plan := copyPlanRun(t, fixture, actor, "acme", "dev", "prod")

	wantDetails := map[[3]string]domain.DiffValueDetail{
		{"app", "shared-deleted", "en"}: {NamespaceSlug: "app", Key: "shared-deleted", Locale: "en", Change: domain.DiffDeleted,
			Source: domain.DiffValueState{Present: false}, Target: domain.DiffValueState{Present: true, Text: "alt"}},
		{"app", "shared-created", "de"}: {NamespaceSlug: "app", Key: "shared-created", Locale: "de", Change: domain.DiffCreated,
			Source: domain.DiffValueState{Present: true, Text: "neu"}, Target: domain.DiffValueState{Present: false}},
		{"app", "miss-empty", "en"}: {NamespaceSlug: "app", Key: "miss-empty", Locale: "en", Change: domain.DiffDeleted,
			Source: domain.DiffValueState{Present: false}, Target: domain.DiffValueState{Present: true, Text: ""}},
		{"app", "empty-miss", "en"}: {NamespaceSlug: "app", Key: "empty-miss", Locale: "en", Change: domain.DiffCreated,
			Source: domain.DiffValueState{Present: true, Text: ""}, Target: domain.DiffValueState{Present: false}},
	}
	seen := make(map[[3]string]domain.DiffValueDetail)
	for _, detail := range plan.Result.Values {
		seen[[3]string{detail.NamespaceSlug, detail.Key, detail.Locale}] = detail
	}
	for cell, want := range wantDetails {
		got, ok := seen[cell]
		if !ok {
			t.Errorf("plan lacks the expected detail for %v", cell)
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("detail %v = %+v, want %+v", cell, got, want)
		}
	}
	if _, ok := seen[[3]string{"app", "both-missing", "en"}]; ok {
		t.Errorf("both-missing cell produced a delta detail; missing on both sides is not a change")
	}

	// MissingValues is the post-state (source-side) missing-cell STATE count
	// across every source key — computed here INDEPENDENTLY from stored state:
	// the locale dimension comes from the application's own ordered locale
	// read (fixture.languages.OrderedLocales), never from the plan artifact
	// (ruling m3), and the present cells from the source snapshot reads.
	sourceSide := readDiffSide(t, fixture, application.ID, "dev")
	orderedLocales, err := fixture.languages.OrderedLocales(bg, application.ID)
	if err != nil {
		t.Fatalf("OrderedLocales: %v", err)
	}
	locales := orderedLocales.Locales()
	present := make(map[[2]string]int)
	for _, value := range sourceSide.Values {
		present[[2]string{value.NamespaceSlug, value.Key}]++
	}
	wantMissing := 0
	for _, key := range sourceSide.Keys {
		wantMissing += len(locales) - present[[2]string{key.NamespaceSlug, key.Key}]
	}
	if plan.Result.MissingValues != wantMissing {
		t.Errorf("MissingValues = %d, want independently computed %d", plan.Result.MissingValues, wantMissing)
	}
	if plan.ChangeCounts.MissingValues != wantMissing {
		t.Errorf("ChangeCounts.MissingValues = %d, want %d", plan.ChangeCounts.MissingValues, wantMissing)
	}

	// Applying the plan propagates the missing states exactly: the target
	// ends byte-equal to the source.
	copyPlanApply(t, fixture, application.ID, "prod", plan)
	copyPlanAssertMirrorEqual(t, fixture, actor, application, "dev", "prod")
}

// copyPlanDeletionPropagation proves deletion propagation: target-only keys
// and target-only values plan as deletions carrying the target-side states,
// and applying the plan removes them exactly.
func copyPlanDeletionPropagation(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	actor := actorFor(reader)

	// A target-only key with present values, a target-only all-missing key,
	// and a target-only value cell of a shared key.
	fixture.seedStoreValue(t, application.ID, "prod", "app", "deleted-key", "en", "bye")
	fixture.seedStoreValue(t, application.ID, "prod", "app", "deleted-key", "de", "tschuess")
	fixture.seedStoreKey(t, application.ID, "prod", "admin", "deleted-all-missing")
	fixture.seedStoreValue(t, application.ID, "prod", "app", "shared", "en", "old")
	fixture.seedStoreValue(t, application.ID, "dev", "app", "shared", "de", "neu")
	fixture.seedStoreKey(t, application.ID, "dev", "app", "shared")
	fixture.seedStoreKey(t, application.ID, "prod", "app", "shared")

	plan := copyPlanRun(t, fixture, actor, "acme", "dev", "prod")

	var deletedKeySummaries []domain.DiffKeySummary
	for _, summary := range plan.Result.Keys {
		if summary.Change == domain.DiffDeleted {
			deletedKeySummaries = append(deletedKeySummaries, summary)
		}
	}
	if len(deletedKeySummaries) != 2 {
		t.Fatalf("deleted key summaries = %d, want 2 (%v)", len(deletedKeySummaries), deletedKeySummaries)
	}
	// The deleted key's present target cells are value deletions carrying the
	// target-side states; the all-missing deleted key contributes no value
	// deltas.
	var deletedDetails []domain.DiffValueDetail
	for _, detail := range plan.Result.Values {
		if detail.Change == domain.DiffDeleted {
			deletedDetails = append(deletedDetails, detail)
		}
	}
	wantDeleted := []domain.DiffValueDetail{
		{NamespaceSlug: "app", Key: "deleted-key", Locale: "de", Change: domain.DiffDeleted,
			Source: domain.DiffValueState{Present: false}, Target: domain.DiffValueState{Present: true, Text: "tschuess"}},
		{NamespaceSlug: "app", Key: "deleted-key", Locale: "en", Change: domain.DiffDeleted,
			Source: domain.DiffValueState{Present: false}, Target: domain.DiffValueState{Present: true, Text: "bye"}},
		{NamespaceSlug: "app", Key: "shared", Locale: "en", Change: domain.DiffDeleted,
			Source: domain.DiffValueState{Present: false}, Target: domain.DiffValueState{Present: true, Text: "old"}},
	}
	if !reflect.DeepEqual(deletedDetails, wantDeleted) {
		t.Errorf("deleted details = %+v, want %+v", deletedDetails, wantDeleted)
	}
	if plan.Result.DeletedKeys != 2 || plan.Result.DeletedValues != 3 {
		t.Errorf("deletion counts = %d keys/%d values, want 2/3", plan.Result.DeletedKeys, plan.Result.DeletedValues)
	}

	// Applying the plan removes exactly the target-only state.
	copyPlanApply(t, fixture, application.ID, "prod", plan)
	copyPlanAssertMirrorEqual(t, fixture, actor, application, "dev", "prod")
	if _, err := fixture.translations.GetKey(context.Background(), application.ID, "prod", "app", "deleted-key"); !errors.Is(err, domain.ErrTranslationKeyNotFound) {
		t.Errorf("deleted-key still present after apply: err = %v", err)
	}
}

// copyPlanEmptySourceEdgeCases proves the empty-source edge cases: an empty
// source environment yields a pure-deletion plan (or a no-op when the target
// is empty too), and a zero-namespace application yields a valid empty-scope
// plan whose receipt binding validates.
func copyPlanEmptySourceEdgeCases(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	actor := actorFor(reader)

	// Empty source, non-empty target: the plan is exactly the deletion of
	// every target key and value.
	fixture.seedStoreValue(t, application.ID, "prod", "app", "k", "en", "v")
	fixture.seedStoreKey(t, application.ID, "prod", "admin", "all-missing")
	plan := copyPlanRun(t, fixture, actor, "acme", "dev", "prod")
	if plan.Result.CreatedKeys != 0 || plan.Result.ModifiedKeys != 0 || plan.Result.DeletedKeys != 2 {
		t.Errorf("empty-source plan key counts = %+v, want 2 deletions", plan.Result)
	}
	if plan.Result.CreatedValues != 0 || plan.Result.ModifiedValues != 0 || plan.Result.DeletedValues != 1 {
		t.Errorf("empty-source plan value counts = %+v, want 1 deletion", plan.Result)
	}
	copyPlanApply(t, fixture, application.ID, "prod", plan)
	copyPlanAssertMirrorEqual(t, fixture, actor, application, "dev", "prod")

	// Both empty: a no-op plan with zero deltas.
	noop := copyPlanRun(t, fixture, actor, "acme", "dev", "prod")
	if noop.Result.CreatedKeys != 0 || noop.Result.ModifiedKeys != 0 || noop.Result.DeletedKeys != 0 ||
		noop.Result.CreatedValues != 0 || noop.Result.ModifiedValues != 0 || noop.Result.DeletedValues != 0 {
		t.Errorf("empty/empty plan = %+v, want a no-op", noop.Result)
	}

	// Zero-namespace application (DOM-003 permits it): the empty scope is
	// valid and the receipt binding validates with an empty namespace-
	// revision map.
	emptyApp := fixture.createApplication(t, "empty")
	if _, err := fixture.languages.Add(bg, emptyApp.ID, "en", false); err != nil {
		t.Fatalf("Add language en: %v", err)
	}
	for _, slug := range []string{"dev", "prod"} {
		if _, err := fixture.environments.Create(bg, emptyApp.ID, slug, "Name "+slug); err != nil {
			t.Fatalf("Create environment %q: %v", slug, err)
		}
	}
	fixture.grant(t, emptyApp.ID, reader.ID, "content.read")
	emptyPlan := copyPlanRun(t, fixture, actor, "empty", "dev", "prod")
	if len(emptyPlan.Namespaces) != 0 || len(emptyPlan.NamespaceContentRevisions) != 0 {
		t.Errorf("zero-namespace plan scope = %v/%v, want empty", emptyPlan.Namespaces, emptyPlan.NamespaceContentRevisions)
	}
	if err := emptyPlan.ReceiptBinding().Validate(); err != nil {
		t.Errorf("zero-namespace receipt binding does not validate: %v", err)
	}
}

// copyPlanBindingInputsValid proves the plan artifact carries exactly the
// binding inputs a P4-003 copy receipt validates (DFF-004): the receipt
// binding satisfies receipts.Binding.Validate, binds the applyPreviousCopy
// operation with no desired-payload hash, carries a namespace-revision map
// whose keys equal the scope namespace set exactly, truthful change counts,
// and revisions that match independent reads.
func copyPlanBindingInputsValid(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	actor := actorFor(reader)
	fixture.seedStoreValue(t, application.ID, "dev", "app", "k", "en", "dev-v")
	fixture.seedStoreValue(t, application.ID, "prod", "admin", "k", "de", "prod-v")

	plan := copyPlanRun(t, fixture, actor, "acme", "dev", "prod")
	binding := plan.ReceiptBinding()
	if err := binding.Validate(); err != nil {
		t.Fatalf("receipt binding does not validate: %v", err)
	}
	if binding.Operation != receipts.OperationApplyPreviousCopy {
		t.Errorf("binding operation = %q, want %q", binding.Operation, receipts.OperationApplyPreviousCopy)
	}
	if binding.ApplicationSlug != "acme" || binding.SourceEnvironment != "dev" || binding.TargetEnvironment != "prod" {
		t.Errorf("binding identity = %+v", binding)
	}
	if binding.DesiredPayloadHash != "" {
		t.Errorf("copy binding carries a desired-payload hash %q", binding.DesiredPayloadHash)
	}
	if !reflect.DeepEqual(binding.ScopeNamespaces, []string{"admin", "app"}) ||
		!reflect.DeepEqual(binding.ScopeLocales, []string{"en", "de"}) {
		t.Errorf("binding scope = %v/%v", binding.ScopeNamespaces, binding.ScopeLocales)
	}
	// The namespace-revision map keys equal the scope namespace set exactly.
	if len(binding.NamespaceContentRevisions) != len(binding.ScopeNamespaces) {
		t.Errorf("namespace revisions cover %d namespaces, scope has %d",
			len(binding.NamespaceContentRevisions), len(binding.ScopeNamespaces))
	}
	for _, namespace := range binding.ScopeNamespaces {
		revision, ok := binding.NamespaceContentRevisions[namespace]
		if !ok || revision == "" {
			t.Errorf("namespace revisions lack scope namespace %q", namespace)
		}
	}
	// Truthful counts: the binding counts equal the plan's result counts.
	if binding.ChangeCounts != plan.ChangeCounts {
		t.Errorf("binding counts %+v != plan counts %+v", binding.ChangeCounts, plan.ChangeCounts)
	}
	// Every revision matches an independent read.
	devRevision, err := fixture.translations.EnvironmentContentRevision(bg, application.ID, "dev")
	if err != nil {
		t.Fatalf("EnvironmentContentRevision(dev): %v", err)
	}
	prodRevision, err := fixture.translations.EnvironmentContentRevision(bg, application.ID, "prod")
	if err != nil {
		t.Fatalf("EnvironmentContentRevision(prod): %v", err)
	}
	if binding.SourceContentRevision != strconv.FormatInt(devRevision, 10) ||
		binding.TargetContentRevision != strconv.FormatInt(prodRevision, 10) {
		t.Errorf("binding content revisions = %q/%q, want %d/%d",
			binding.SourceContentRevision, binding.TargetContentRevision, devRevision, prodRevision)
	}
	for _, namespace := range []string{"admin", "app"} {
		revision, err := fixture.translations.NamespaceContentRevision(bg, application.ID, "prod", namespace)
		if err != nil {
			t.Fatalf("NamespaceContentRevision(prod/%s): %v", namespace, err)
		}
		if binding.NamespaceContentRevisions[namespace] != strconv.FormatInt(revision, 10) {
			t.Errorf("namespace revision %s = %q, want %d",
				namespace, binding.NamespaceContentRevisions[namespace], revision)
		}
	}
	revisions, err := fixture.applications.Revisions(bg, application.ID)
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	if binding.StructureRevision != strconv.FormatInt(revisions.StructureRevision, 10) {
		t.Errorf("structure revision = %q, want %d", binding.StructureRevision, revisions.StructureRevision)
	}
	if plan.SourceVector.StructureRevision != binding.StructureRevision ||
		plan.TargetVector.StructureRevision != binding.StructureRevision {
		t.Errorf("vector structure revisions %q/%q != binding %q",
			plan.SourceVector.StructureRevision, plan.TargetVector.StructureRevision, binding.StructureRevision)
	}
	// P4-004 fix round ruling m5: the artifact carries the per-value revision
	// maps from the SAME snapshot, so P4-006 renders the registered
	// DiffValueChange sourceValueRevision/targetValueRevision wire fields
	// honestly. Every present cell of both sides appears with its independent
	// per-value revision; cells missing on a side are absent from that side's
	// map (they render null on the wire).
	if len(plan.SourceValueRevisions) == 0 || len(plan.TargetValueRevisions) == 0 {
		t.Fatalf("plan carries no per-value revision maps: source=%d target=%d",
			len(plan.SourceValueRevisions), len(plan.TargetValueRevisions))
	}
	for _, cell := range []struct{ env, ns, key, locale string }{
		{"dev", "app", "k", "en"},
		{"prod", "admin", "k", "de"},
	} {
		value, present, err := fixture.translations.GetValue(bg, application.ID, cell.env, cell.ns, cell.key, cell.locale)
		if err != nil || !present {
			t.Fatalf("GetValue(%s/%s/%s/%s): present=%v err=%v", cell.env, cell.ns, cell.key, cell.locale, present, err)
		}
		cellKey := translations.ValueRevisionCellKey(cell.ns, cell.key, cell.locale)
		want := strconv.FormatInt(value.Version, 10)
		maps := map[string]map[string]string{"dev": plan.SourceValueRevisions, "prod": plan.TargetValueRevisions}
		if got := maps[cell.env][cellKey]; got != want {
			t.Errorf("per-value revision %s/%s = %q, want %q (independent GetValue read)", cell.env, cellKey, got, want)
		}
	}
	if _, ok := plan.SourceValueRevisions[translations.ValueRevisionCellKey("admin", "k", "de")]; ok {
		t.Errorf("source map carries the prod-only cell admin/k/de")
	}
	if _, ok := plan.TargetValueRevisions[translations.ValueRevisionCellKey("app", "k", "en")]; ok {
		t.Errorf("target map carries the dev-only cell app/k/en")
	}
}

// copyPlanChangeSetHashDeterministic proves determinism of the change-set
// hash across backends: repeated plans over unchanged state reproduce the
// hash exactly, the plan's hash equals the P4-001 DiffEnvironments hash of
// the same ordered pair (reuse, not reimplementation), and the golden-matrix
// plan produces the pinned golden constant that P4-001 cross-verified with an
// independent Python SHA-256 computation — so both backends must produce this
// exact value.
func copyPlanChangeSetHashDeterministic(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grant(t, application.ID, reader.ID, "content.read")
	actor := actorFor(reader)
	seedDiffGoldenMatrix(t, fixture, application.ID)

	first := copyPlanRun(t, fixture, actor, "acme", "dev", "prod")
	second := copyPlanRun(t, fixture, actor, "acme", "dev", "prod")
	if !reflect.DeepEqual(first, second) {
		t.Errorf("repeated plans differ:\nfirst:  %+v\nsecond: %+v", first, second)
	}
	t.Logf("golden copy plan change-set hash: %s", first.ChangeSetHash)
	if first.ChangeSetHash != goldenDiffChangeSetHash {
		t.Errorf("plan change-set hash = %q, want pinned golden %q", first.ChangeSetHash, goldenDiffChangeSetHash)
	}
	// The plan reuses the P4-001 diff computation: the same ordered pair
	// produces the same change-set hash through DiffEnvironments.
	diff := runDiff(t, fixture, actor, "acme", "dev", "prod")
	if first.ChangeSetHash != diff.ChangeSetHash {
		t.Errorf("plan hash = %q, diff hash = %q", first.ChangeSetHash, diff.ChangeSetHash)
	}
	// Deterministic sorted order of the artifact's lists.
	if !sort.SliceIsSorted(first.Result.Keys, func(i, j int) bool {
		left, right := first.Result.Keys[i], first.Result.Keys[j]
		if left.NamespaceSlug != right.NamespaceSlug {
			return left.NamespaceSlug < right.NamespaceSlug
		}
		return left.Key < right.Key
	}) {
		t.Errorf("key summaries not sorted: %+v", first.Result.Keys)
	}
	if !sort.SliceIsSorted(first.Result.Values, func(i, j int) bool {
		left, right := first.Result.Values[i], first.Result.Values[j]
		if left.NamespaceSlug != right.NamespaceSlug {
			return left.NamespaceSlug < right.NamespaceSlug
		}
		if left.Key != right.Key {
			return left.Key < right.Key
		}
		return left.Locale < right.Locale
	}) {
		t.Errorf("value details not sorted: %+v", first.Result.Values)
	}
}

// copyPlanAuthorizationFailClosed proves fail-closed both-sides
// authorization (AUTH-003): the plan reveals both environments' full
// content, so content.read at whole-environment scope is required on BOTH the
// target and the proposed source — one-sided environment grants, write-only,
// namespace-scoped grants, and no grants are all denied 403.
func copyPlanAuthorizationFailClosed(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID)
	fixture.seedStoreValue(t, application.ID, "dev", "app", "k", "en", "dev-v")

	newActor := func(email string, scopes ...string) translations.Actor {
		user := fixture.createUser(t, email)
		for _, scope := range scopes {
			fixture.grant(t, application.ID, user.ID, scope)
		}
		return actorFor(user)
	}

	// Application-scope read: succeeds.
	copyPlanRun(t, fixture, newActor("app-reader@example.test", "content.read"), "acme", "dev", "prod")
	// Environment-scoped read on one side only: denied in both roles.
	copyPlanRequireError(t, copyPlanRunErr(fixture, newActor("dev-only@example.test", "env:dev:content.read"), "acme", "dev", "prod"), 403, translations.CodePermissionDenied)
	copyPlanRequireError(t, copyPlanRunErr(fixture, newActor("prod-only@example.test", "env:prod:content.read"), "acme", "dev", "prod"), 403, translations.CodePermissionDenied)
	// Both environment grants: succeeds.
	copyPlanRun(t, fixture, newActor("both@example.test", "env:dev:content.read", "env:prod:content.read"), "acme", "dev", "prod")
	// Write-only: read is not implied by write.
	copyPlanRequireError(t, copyPlanRunErr(fixture, newActor("write-only@example.test", "content.write"), "acme", "dev", "prod"), 403, translations.CodePermissionDenied)
	// Namespace-scoped grants never satisfy a whole-environment requirement.
	copyPlanRequireError(t, copyPlanRunErr(fixture, newActor("ns@example.test",
		"ns:dev:app:content.read", "ns:dev:admin:content.read",
		"ns:prod:app:content.read", "ns:prod:admin:content.read"), "acme", "dev", "prod"), 403, translations.CodePermissionDenied)
	// No grants: denied.
	copyPlanRequireError(t, copyPlanRunErr(fixture, newActor("stranger@example.test"), "acme", "dev", "prod"), 403, translations.CodePermissionDenied)
}

// copyPlanConcurrentReorderNeverTears proves the one-snapshot predecessor
// claim (P4-004 fix round ruling m4a) on both backend legs with a
// barrier-synchronized concurrent reorder — channels + sync.Once, no
// wall-clock pacing, mirroring the diff_receipts torn-read case: a reorder
// that commits inside the planning snapshot transaction (after the order
// read, before the content reads) must leave the plan byte-identical to a
// baseline plan over the undisturbed state, because the repeatable-read
// snapshot makes the reorder invisible to every read. Positive controls
// prove the reorder really committed and that fresh snapshots see it (the
// old pair now fails closed 409 copy_predecessor_changed).
func copyPlanConcurrentReorderNeverTears(t *testing.T, ctx *Context) {
	fixture := newCRUDFixture(t, ctx)
	bg := context.Background()
	application := fixture.createApplication(t, "acme")
	fixture.buildStructure(t, application.ID) // order [dev, prod]
	if _, err := fixture.environments.Insert(bg, application.ID, "staging", "Name staging", 1); err != nil {
		t.Fatalf("Insert staging: %v", err)
	} // order [dev, staging, prod]
	reader := fixture.createUser(t, "reader@example.test")
	fixture.grantReadWrite(t, application.ID, reader.ID)
	actor := actorFor(reader)
	fixture.seedStoreValue(t, application.ID, "dev", "app", "k", "en", "dev-v")
	fixture.seedStoreValue(t, application.ID, "staging", "app", "k", "en", "staging-v")
	fixture.seedStoreValue(t, application.ID, "prod", "app", "k", "en", "prod-v")
	fixture.seedStoreValue(t, application.ID, "prod", "admin", "panel", "de", "alt")

	cmd := translations.CopyPlanCommand{
		ApplicationSlug:       "acme",
		SourceEnvironmentSlug: "staging",
		TargetEnvironmentSlug: "prod",
	}
	// Baseline plan over the undisturbed state (staging is prod's
	// predecessor).
	baseline, err := fixture.service.PlanPreviousCopy(bg, actor, cmd)
	if err != nil {
		t.Fatalf("baseline PlanPreviousCopy: %v", err)
	}

	// Hook-wired service: the hook fires INSIDE the planning snapshot
	// transaction, after the order read and before the content reads.
	entered := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	hook := func(context.Context) {
		once.Do(func() { close(entered) })
		<-resume
	}
	hookService, err := translations.NewService(translations.Config{
		DB:           ctx.DB,
		Rebind:       ctx.Backend,
		StoreOptions: []domain.StoreOption{domain.WithClock(ctx.Clock.Now), domain.WithIDGenerator(fixture.newID)},
		Applications: fixture.applications,
		Languages:    fixture.languages,
		Namespaces:   fixture.namespaces,
		Environments: fixture.environments,
		Engine:       fixture.engine,
		Idempotency:  fixture.idem,
		Audit:        fixture.audit,

		CopyPlanAfterOrderReadHook: hook,
	})
	if err != nil {
		t.Fatalf("NewService(hook): %v", err)
	}

	type outcome struct {
		plan translations.CopyPlan
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		plan, err := hookService.PlanPreviousCopy(bg, actor, cmd)
		done <- outcome{plan: plan, err: err}
	}()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("plan did not reach the post-order-read window within the bound")
	}

	// Commit a reorder while the planning snapshot is open:
	// [dev, staging, prod] → [dev, prod, staging], so prod's predecessor
	// becomes dev. The read snapshot must not block the writer.
	reorderDone := make(chan error, 1)
	go func() {
		reorderDone <- fixture.environments.Reorder(bg, application.ID, []string{"dev", "prod", "staging"})
	}()
	select {
	case err := <-reorderDone:
		if err != nil {
			t.Fatalf("concurrent reorder: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent reorder did not commit within the bound (the read snapshot must not block writers)")
	}
	close(resume)

	var got outcome
	select {
	case got = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("plan did not finish within the bound")
	}
	if got.err != nil {
		t.Fatalf("plan with mid-flight reorder: %v", got.err)
	}
	// The snapshot began before the reorder committed, so every read —
	// order, revisions, content — describes the pre-reorder state and the
	// plan must be byte-identical to the baseline.
	if !reflect.DeepEqual(baseline, got.plan) {
		t.Errorf("plan tore under a concurrent reorder:\nbaseline: %+v\ngot:      %+v", baseline, got.plan)
	}

	// Positive controls: the reorder really committed and NEW snapshots see
	// it — the old pair now fails closed 409, and the new predecessor pair
	// plans under the advanced structure revision.
	copyPlanRequireError(t, copyPlanRunErr(fixture, actor, "acme", "staging", "prod"), 409, translations.CodeCopyPredecessorChanged)
	fresh, err := fixture.service.PlanPreviousCopy(bg, actor, translations.CopyPlanCommand{
		ApplicationSlug:       "acme",
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
	})
	if err != nil {
		t.Fatalf("fresh plan after reorder: %v", err)
	}
	if fresh.StructureRevision == baseline.StructureRevision {
		t.Errorf("structure revision did not advance after the reorder: %q", fresh.StructureRevision)
	}
}

// copyPlanStorageFailureMaps503 proves the P4-004 fix round ruling F-3 root
// fix on both backend legs: a driver failure on the target per-namespace
// revision read (injected as DDL drift — the revision table dropped after
// setup) is marked with the domain.ErrStorageUnavailable sentinel by
// namespaceContentRevisionsOn, so (a) the plan flow surfaces service status
// 503 with the sentinel in the error chain, and (b) the mounted
// diffs:preview flow — the wire-reachable consumer of the same helper at
// HEAD — answers the registered 503 database_unavailable envelope instead
// of a misclassified 500 internal_error.
func copyPlanStorageFailureMaps503(t *testing.T, ctx *Context) {
	bg := context.Background()

	// Build both fixtures and seed both applications BEFORE the drop (the
	// leg database is shared within one case).
	planFixture := newCRUDFixture(t, ctx)
	planApp := planFixture.createApplication(t, "planapp")
	planFixture.buildStructure(t, planApp.ID)
	planReader := planFixture.createUser(t, "plan-reader@example.test")
	planFixture.grant(t, planApp.ID, planReader.ID, "content.read")
	planActor := actorFor(planReader)
	planFixture.seedStoreValue(t, planApp.ID, "dev", "app", "k", "en", "dev-v")

	httpFixture := newDiffReceiptsHTTPFixture(t, ctx)
	httpApp, secret := httpFixture.base.setupAPIKey(t, "acme", domain.ScopeContentRead)
	httpFixture.seedPair(t, httpApp.ID)
	source, target, structure := diffReceiptsHTTPBasis(t, ctx, httpApp.ID)
	body := diffReceiptsPreviewBody(source, target, structure)

	// Inject the storage failure on the target per-namespace revision read.
	if _, err := ctx.DB.ExecContext(bg, "DROP TABLE translation_namespace_revisions"); err != nil {
		t.Fatalf("drop revision table: %v", err)
	}

	// (a) The plan flow: service status 503 with the sentinel in the chain.
	_, err := planFixture.service.PlanPreviousCopy(bg, planActor, translations.CopyPlanCommand{
		ApplicationSlug:       "planapp",
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
	})
	if !errors.Is(err, domain.ErrStorageUnavailable) {
		t.Errorf("plan error chain lacks domain.ErrStorageUnavailable: %v", err)
	}
	var serviceErr *translations.Error
	if !errors.As(err, &serviceErr) || serviceErr.Status != 503 {
		t.Errorf("plan error = %v, want service status 503 with the storage sentinel", err)
	}

	// (b) The wire leg: the mounted diffs:preview flow answers the
	// registered 503 database_unavailable envelope (the HTTP layer's
	// sentinel-first mapping), not a 500 internal_error.
	recorder := httpFixture.postPreview(t, ctx, secret, "acme", body, "", ctx.NextULID().String())
	requireAPIError(t, recorder, http.StatusServiceUnavailable, "database_unavailable")
}
