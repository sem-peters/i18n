package translations

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strconv"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file adds the `make test` regression net for the P4-004
// previous-environment mirror planning capability (DFF-003, DOM-006): the
// predecessor enforcement matrix, full-mirror plan equality including
// deletions and missing values, empty-source edge cases, the receipt binding
// inputs, fail-closed authorization, and determinism — over the real stack on
// SQLite always and PostgreSQL when I18N_CONFORMANCE_POSTGRES_DSN is set (the
// same dual-backend discipline as the rest of this package). The
// comprehensive dual-backend acceptance evidence lives in the conformance
// suite (`make conformance SUITE=copy_planning`).

// copyPlanSetup builds an application with the given locales, namespaces, and
// environments (created in the given order, so the linear order is exactly
// the slice order) plus a user holding application-scope read+write.
func copyPlanSetup(t *testing.T, fixture *testFixture, slug string, locales, namespaces, environments []string) (domain.Application, Actor) {
	t.Helper()
	bg := context.Background()
	application, err := fixture.applications.Create(bg, slug, "Copy Plan Application")
	if err != nil {
		t.Fatalf("Create application %q: %v", slug, err)
	}
	for _, locale := range locales {
		if _, err := fixture.languages.Add(bg, application.ID, locale, false); err != nil {
			t.Fatalf("Add language %q: %v", locale, err)
		}
	}
	for _, namespace := range namespaces {
		if _, err := fixture.namespaces.Add(bg, application.ID, namespace, "Name "+namespace); err != nil {
			t.Fatalf("Add namespace %q: %v", namespace, err)
		}
	}
	for _, environment := range environments {
		if _, err := fixture.environments.Create(bg, application.ID, environment, "Name "+environment); err != nil {
			t.Fatalf("Create environment %q: %v", environment, err)
		}
	}
	user, err := fixture.users.Create(bg, slug+"-owner@example.test", "Copy Plan Owner", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
	if err != nil {
		t.Fatalf("Create user: %v", err)
	}
	for _, scope := range []string{"content.read", "content.write"} {
		if _, err := fixture.grants.Grant(bg, application.ID, user.ID, domain.Scope(scope)); err != nil {
			t.Fatalf("Grant %q: %v", scope, err)
		}
	}
	return application, Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: user.ID}}
}

// runCopyPlan executes one planning call and fails the test on error.
func runCopyPlan(t *testing.T, fixture *testFixture, actor Actor, app, source, target string) CopyPlan {
	t.Helper()
	plan, err := fixture.service.PlanPreviousCopy(context.Background(), actor, CopyPlanCommand{
		ApplicationSlug:       app,
		SourceEnvironmentSlug: source,
		TargetEnvironmentSlug: target,
	})
	if err != nil {
		t.Fatalf("PlanPreviousCopy(%s %s->%s): %v", app, source, target, err)
	}
	return plan
}

// runCopyPlanErr executes one planning call returning the raw error.
func runCopyPlanErr(fixture *testFixture, actor Actor, app, source, target string) error {
	_, err := fixture.service.PlanPreviousCopy(context.Background(), actor, CopyPlanCommand{
		ApplicationSlug:       app,
		SourceEnvironmentSlug: source,
		TargetEnvironmentSlug: target,
	})
	return err
}

// requireCopyPlanError asserts the exact service error status and code.
func requireCopyPlanError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var serviceErr *Error
	if !errors.As(err, &serviceErr) {
		t.Fatalf("error = %v (%T), want *translations.Error status %d code %q", err, err, status, code)
	}
	if serviceErr.Status != status || serviceErr.Code != code {
		t.Fatalf("error = status %d code %q, want status %d code %q (err %v)",
			serviceErr.Status, serviceErr.Code, status, code, err)
	}
}

// applyCopyPlan applies one plan's operations to the given target environment
// through the P2-006 domain store — the in-test apply the conformance suite
// also performs to prove full-mirror equality (the production staged apply is
// P4-006 scope). Key deletions run first (they remove the key's values with
// the presence row), then key creations, then the value deltas of the
// remaining keys; every operation names the plan's post-state (source-side)
// value.
func applyCopyPlan(t *testing.T, fixture *testFixture, applicationID, target string, plan CopyPlan) {
	t.Helper()
	bg := context.Background()
	deletedKeys := make(map[[2]string]struct{})
	for _, key := range plan.Result.Keys {
		switch key.Change {
		case domain.DiffDeleted:
			deletedKeys[[2]string{key.NamespaceSlug, key.Key}] = struct{}{}
			if err := fixture.store.DeleteKey(bg, applicationID, target, key.NamespaceSlug, key.Key); err != nil {
				t.Fatalf("apply delete key %s/%s: %v", key.NamespaceSlug, key.Key, err)
			}
		case domain.DiffCreated:
			if _, _, err := fixture.store.PutKey(bg, applicationID, target, key.NamespaceSlug, key.Key); err != nil {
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
			if _, err := fixture.store.PutValue(bg, applicationID, target, detail.NamespaceSlug, detail.Key, detail.Locale, detail.Source.Text); err != nil {
				t.Fatalf("apply put value %s/%s/%s: %v", detail.NamespaceSlug, detail.Key, detail.Locale, err)
			}
		case domain.DiffDeleted:
			if _, err := fixture.store.DeleteValue(bg, applicationID, target, detail.NamespaceSlug, detail.Key, detail.Locale); err != nil {
				t.Fatalf("apply delete value %s/%s/%s: %v", detail.NamespaceSlug, detail.Key, detail.Locale, err)
			}
		default:
			t.Fatalf("apply detail %s/%s/%s: unexpected change %q", detail.NamespaceSlug, detail.Key, detail.Locale, detail.Change)
		}
	}
}

// assertMirrorEqual proves two environments hold byte-exact identical content
// — the same key-presence set and the same present-value cells, with missing
// versus empty distinct — through independent snapshot reads plus a fresh
// directional diff that must produce ZERO deltas (any difference, including a
// missing-versus-empty cell, would be a delta in the P4-001 taxonomy).
func assertMirrorEqual(t *testing.T, fixture *testFixture, actor Actor, application domain.Application, sourceEnv, targetEnv string) {
	t.Helper()
	bg := context.Background()
	keySet := func(env string) map[[2]string]struct{} {
		keys, err := fixture.store.ListSnapshotKeys(bg, application.ID, env, nil)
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
		values, err := fixture.store.ListSnapshotValues(bg, application.ID, env, nil)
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
	diff, err := fixture.service.DiffEnvironments(bg, actor, DiffCommand{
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

// TestPlanPreviousCopyPredecessorEnforcement proves the DFF-003/DOM-006
// enforcement matrix: only the immediate predecessor in the CURRENT linear
// order is accepted; non-predecessors, first-environment targets,
// cross-application and unknown slugs, identical source/target, and malformed
// input are all rejected with their exact classifications — including after a
// reorder, which changes the predecessor at execution time.
func TestPlanPreviousCopyPredecessorEnforcement(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, actor := copyPlanSetup(t, fixture, "acme", []string{"en", "de"}, []string{"app", "admin"}, []string{"dev", "prod"})

			// Immediate predecessor accepted (order [dev, prod]).
			plan := runCopyPlan(t, fixture, actor, "acme", "dev", "prod")
			if plan.SourceEnvironment != "dev" || plan.TargetEnvironment != "prod" {
				t.Errorf("plan direction = %s->%s, want dev->prod", plan.SourceEnvironment, plan.TargetEnvironment)
			}

			// First-environment target: dev has no predecessor, so NO source
			// can ever be permitted — even an existing environment.
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "prod", "dev"), 400, CodeInvalidArgument)

			// Insert staging between dev and prod: order [dev, staging, prod].
			if _, err := fixture.environments.Insert(bg, application.ID, "staging", "Name staging", 1); err != nil {
				t.Fatalf("Insert staging: %v", err)
			}
			// dev is no longer prod's predecessor: rejected.
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "dev", "prod"), 400, CodeInvalidArgument)
			// staging IS prod's new predecessor: accepted.
			runCopyPlan(t, fixture, actor, "acme", "staging", "prod")
			// staging's predecessor is dev: accepted; prod is not staging's
			// predecessor: rejected.
			runCopyPlan(t, fixture, actor, "acme", "dev", "staging")
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "prod", "staging"), 400, CodeInvalidArgument)

			// Reorder to [prod, dev, staging]: the predecessor changes at
			// execution time (DOM-006). prod is now first (no predecessor);
			// dev's predecessor is prod; staging's predecessor is dev.
			if err := fixture.environments.Reorder(bg, application.ID, []string{"prod", "dev", "staging"}); err != nil {
				t.Fatalf("Reorder: %v", err)
			}
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "dev", "prod"), 400, CodeInvalidArgument)
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "staging", "prod"), 400, CodeInvalidArgument)
			runCopyPlan(t, fixture, actor, "acme", "prod", "dev")
			runCopyPlan(t, fixture, actor, "acme", "dev", "staging")
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "prod", "staging"), 400, CodeInvalidArgument)

			// Cross-application source: a slug that exists only in another
			// application classifies 404 exactly like the diff's unknown
			// environment classification.
			_, _ = copyPlanSetup(t, fixture, "other", []string{"en"}, nil, []string{"qa"})
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "qa", "dev"), 404, CodeEnvironmentNotFound)

			// Unknown target and unknown source classify 404.
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "dev", "nope"), 404, CodeEnvironmentNotFound)
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "nope", "dev"), 404, CodeEnvironmentNotFound)

			// Identical source and target is a malformed request (400).
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "dev", "dev"), 400, CodeInvalidArgument)

			// Malformed input is a grant-independent 400: empty and invalid
			// slugs, and an unknown application (404).
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "", "dev"), 400, CodeInvalidArgument)
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "dev", ""), 400, CodeInvalidArgument)
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "Bad Slug", "dev"), 400, CodeInvalidArgument)
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "nope", "dev", "prod"), 404, CodeApplicationNotFound)
		})
	}
}

// TestPlanPreviousCopyFullMirrorEquality proves the plan makes the full target
// exactly match the source — every creation, modification, deletion, and
// missing-value propagation across all namespaces and locales — by applying
// the plan in-test to the target and proving byte-exact equality through
// independent snapshot reads and a zero-delta fresh diff, then proving a
// re-plan converges to a no-op.
func TestPlanPreviousCopyFullMirrorEquality(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, actor := copyPlanSetup(t, fixture, "acme", []string{"en", "de"}, []string{"app", "admin"}, []string{"dev", "prod"})

			seedValue := func(env, ns, key, locale, value string) {
				t.Helper()
				if _, err := fixture.store.PutValue(bg, application.ID, env, ns, key, locale, value); err != nil {
					t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
				}
			}
			seedKey := func(env, ns, key string) {
				t.Helper()
				if _, _, err := fixture.store.PutKey(bg, application.ID, env, ns, key); err != nil {
					t.Fatalf("seed key %s/%s/%s: %v", env, ns, key, err)
				}
			}
			// Source-only keys (target creations), including an all-missing
			// key and a present-empty cell.
			seedValue("dev", "app", "created", "en", "new")
			seedValue("dev", "app", "created", "de", "neu")
			seedKey("dev", "app", "created-all-missing")
			seedValue("dev", "app", "created-empty", "en", "")
			seedKey("dev", "app", "created-empty")
			// Target-only keys (target deletions).
			seedValue("prod", "app", "deleted", "en", "old")
			seedKey("prod", "app", "deleted-all-missing")
			// Shared keys covering every value-level case.
			seedValue("dev", "app", "shared-same", "en", "same")
			seedValue("prod", "app", "shared-same", "en", "same")
			seedValue("dev", "app", "shared-modified", "en", "source")
			seedValue("prod", "app", "shared-modified", "en", "target")
			seedValue("dev", "app", "shared-created", "de", "quellen")
			seedKey("dev", "app", "shared-created")
			seedKey("prod", "app", "shared-created")
			seedValue("prod", "app", "shared-deleted", "en", "alt")
			seedKey("dev", "app", "shared-deleted")
			seedKey("prod", "app", "shared-deleted")
			// Missing versus empty stays distinct in both directions.
			seedValue("prod", "app", "miss-empty", "en", "")
			seedKey("dev", "app", "miss-empty")
			seedKey("prod", "app", "miss-empty")
			seedValue("dev", "app", "empty-miss", "en", "")
			seedKey("dev", "app", "empty-miss")
			seedKey("prod", "app", "empty-miss")
			// A second namespace participates fully.
			seedValue("dev", "admin", "admin-key", "en", "admin")
			seedValue("prod", "admin", "admin-key", "en", "admin-alt")

			plan := runCopyPlan(t, fixture, actor, "acme", "dev", "prod")
			if plan.Application != "acme" || plan.SourceEnvironment != "dev" || plan.TargetEnvironment != "prod" {
				t.Errorf("plan identity = %+v", plan)
			}
			// The plan covers ALL namespaces and ALL locales.
			if !reflect.DeepEqual(plan.Namespaces, []string{"admin", "app"}) {
				t.Errorf("plan namespaces = %v, want [admin app]", plan.Namespaces)
			}
			if !reflect.DeepEqual(plan.Locales, []string{"en", "de"}) {
				t.Errorf("plan locales = %v, want [en de]", plan.Locales)
			}
			// The change set carries the full taxonomy: 3 created keys, 2
			// deleted keys, 6 modified keys (every shared key with a value
			// delta, including the missing/empty propagations); deletions
			// and missing-value propagation included.
			if plan.Result.CreatedKeys != 3 || plan.Result.DeletedKeys != 2 || plan.Result.ModifiedKeys != 6 {
				t.Errorf("key counts = %d/%d/%d, want 3/2/6",
					plan.Result.CreatedKeys, plan.Result.DeletedKeys, plan.Result.ModifiedKeys)
			}
			if plan.ChangeCounts.CreatedKeys != plan.Result.CreatedKeys ||
				plan.ChangeCounts.DeletedKeys != plan.Result.DeletedKeys ||
				plan.ChangeCounts.ModifiedKeys != plan.Result.ModifiedKeys ||
				plan.ChangeCounts.CreatedValues != plan.Result.CreatedValues ||
				plan.ChangeCounts.ModifiedValues != plan.Result.ModifiedValues ||
				plan.ChangeCounts.DeletedValues != plan.Result.DeletedValues ||
				plan.ChangeCounts.MissingValues != plan.Result.MissingValues {
				t.Errorf("change counts %+v do not match the result counts", plan.ChangeCounts)
			}

			// Apply the plan in-test to the target and prove byte-exact
			// equality with the source, including deletions and missing
			// values.
			applyCopyPlan(t, fixture, application.ID, "prod", plan)
			assertMirrorEqual(t, fixture, actor, application, "dev", "prod")

			// A re-plan over the converged state is a no-op: zero deltas, and
			// the missingValues state count still describes the post-state.
			again := runCopyPlan(t, fixture, actor, "acme", "dev", "prod")
			if again.Result.CreatedKeys != 0 || again.Result.ModifiedKeys != 0 || again.Result.DeletedKeys != 0 ||
				again.Result.CreatedValues != 0 || again.Result.ModifiedValues != 0 || again.Result.DeletedValues != 0 {
				t.Errorf("re-plan after mirror = %+v, want a no-op", again.Result)
			}
			if again.ChangeSetHash == plan.ChangeSetHash {
				t.Errorf("re-plan change-set hash did not change after the mirror converged")
			}
		})
	}
}

// TestPlanPreviousCopyEmptySourceEdgeCases proves the empty-source edge cases:
// a source environment with zero keys yields a pure-deletion plan (or a no-op
// when the target is empty too), and a zero-namespace application yields a
// valid empty-scope plan whose receipt binding validates.
func TestPlanPreviousCopyEmptySourceEdgeCases(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, actor := copyPlanSetup(t, fixture, "acme", []string{"en", "de"}, []string{"app", "admin"}, []string{"dev", "prod"})

			// Empty source, non-empty target: the plan is exactly the
			// deletion of every target key and value.
			if _, err := fixture.store.PutValue(bg, application.ID, "prod", "app", "k", "en", "v"); err != nil {
				t.Fatalf("seed prod: %v", err)
			}
			if _, _, err := fixture.store.PutKey(bg, application.ID, "prod", "admin", "all-missing"); err != nil {
				t.Fatalf("seed prod key: %v", err)
			}
			plan := runCopyPlan(t, fixture, actor, "acme", "dev", "prod")
			if plan.Result.CreatedKeys != 0 || plan.Result.ModifiedKeys != 0 || plan.Result.DeletedKeys != 2 {
				t.Errorf("empty-source plan key counts = %+v, want 2 deletions", plan.Result)
			}
			if plan.Result.CreatedValues != 0 || plan.Result.ModifiedValues != 0 || plan.Result.DeletedValues != 1 {
				t.Errorf("empty-source plan value counts = %+v, want 1 deletion", plan.Result)
			}
			applyCopyPlan(t, fixture, application.ID, "prod", plan)
			assertMirrorEqual(t, fixture, actor, application, "dev", "prod")

			// Both empty: a no-op plan with zero deltas.
			noop := runCopyPlan(t, fixture, actor, "acme", "dev", "prod")
			if noop.Result.CreatedKeys != 0 || noop.Result.ModifiedKeys != 0 || noop.Result.DeletedKeys != 0 ||
				noop.Result.CreatedValues != 0 || noop.Result.ModifiedValues != 0 || noop.Result.DeletedValues != 0 {
				t.Errorf("empty/empty plan = %+v, want a no-op", noop.Result)
			}

			// Zero-namespace application: the empty scope is valid and the
			// receipt binding validates (DOM-003 permits zero-namespace
			// applications; Binding.Validate accepts an empty scope with an
			// empty namespace-revision map).
			emptyApp, emptyActor := copyPlanSetup(t, fixture, "empty", []string{"en"}, nil, []string{"dev", "prod"})
			emptyPlan := runCopyPlan(t, fixture, emptyActor, "empty", "dev", "prod")
			if len(emptyPlan.Namespaces) != 0 || len(emptyPlan.NamespaceContentRevisions) != 0 {
				t.Errorf("zero-namespace plan scope = %v/%v, want empty", emptyPlan.Namespaces, emptyPlan.NamespaceContentRevisions)
			}
			if err := emptyPlan.ReceiptBinding().Validate(); err != nil {
				t.Errorf("zero-namespace receipt binding does not validate: %v", err)
			}
			if _, err := fixture.store.PutValue(bg, emptyApp.ID, "prod", "app", "k", "en", "v"); err == nil {
				t.Errorf("write into a zero-namespace application unexpectedly succeeded")
			}
		})
	}
}

// TestPlanPreviousCopyBindingInputs proves the plan artifact carries exactly
// the binding inputs a P4-003 copy receipt validates: the receipt binding
// satisfies receipts.Binding.Validate, the namespace-revision map keys equal
// the scope namespace set exactly, the counts are truthful, and every
// revision matches an independent read.
func TestPlanPreviousCopyBindingInputs(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, actor := copyPlanSetup(t, fixture, "acme", []string{"en", "de"}, []string{"app", "admin"}, []string{"dev", "prod"})
			if _, err := fixture.store.PutValue(bg, application.ID, "dev", "app", "k", "en", "dev-v"); err != nil {
				t.Fatalf("seed dev: %v", err)
			}
			if _, err := fixture.store.PutValue(bg, application.ID, "prod", "admin", "k", "de", "prod-v"); err != nil {
				t.Fatalf("seed prod: %v", err)
			}

			plan := runCopyPlan(t, fixture, actor, "acme", "dev", "prod")
			binding := plan.ReceiptBinding()
			if err := binding.Validate(); err != nil {
				t.Fatalf("receipt binding does not validate: %v", err)
			}
			if binding.Operation != receipts.OperationApplyPreviousCopy {
				t.Errorf("binding operation = %q, want %q", binding.Operation, receipts.OperationApplyPreviousCopy)
			}
			if binding.SourceEnvironment != "dev" || binding.TargetEnvironment != "prod" || binding.ApplicationSlug != "acme" {
				t.Errorf("binding identity = %+v", binding)
			}
			if binding.DesiredPayloadHash != "" {
				t.Errorf("copy binding carries a desired-payload hash %q", binding.DesiredPayloadHash)
			}
			// The namespace-revision map keys equal the scope namespace set
			// exactly.
			if !reflect.DeepEqual(binding.ScopeNamespaces, []string{"admin", "app"}) {
				t.Errorf("binding scope namespaces = %v", binding.ScopeNamespaces)
			}
			if len(binding.NamespaceContentRevisions) != len(binding.ScopeNamespaces) {
				t.Errorf("namespace revisions cover %d namespaces, scope has %d",
					len(binding.NamespaceContentRevisions), len(binding.ScopeNamespaces))
			}
			for _, namespace := range binding.ScopeNamespaces {
				if _, ok := binding.NamespaceContentRevisions[namespace]; !ok {
					t.Errorf("namespace revisions lack scope namespace %q", namespace)
				}
			}
			// Every revision matches an independent read.
			devRevision, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
			if err != nil {
				t.Fatalf("EnvironmentContentRevision(dev): %v", err)
			}
			prodRevision, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "prod")
			if err != nil {
				t.Fatalf("EnvironmentContentRevision(prod): %v", err)
			}
			if binding.SourceContentRevision != strconv.FormatInt(devRevision, 10) ||
				binding.TargetContentRevision != strconv.FormatInt(prodRevision, 10) {
				t.Errorf("binding content revisions = %q/%q, want %d/%d",
					binding.SourceContentRevision, binding.TargetContentRevision, devRevision, prodRevision)
			}
			for _, namespace := range []string{"admin", "app"} {
				revision, err := fixture.store.NamespaceContentRevision(bg, application.ID, "prod", namespace)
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
			// The change-set hash carries the registered sha256 shape and
			// matches the P4-001 diff of the same ordered pair (reuse, not
			// reimplementation).
			diff, err := fixture.service.DiffEnvironments(bg, actor, DiffCommand{
				ApplicationSlug: "acme", SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod",
			})
			if err != nil {
				t.Fatalf("DiffEnvironments: %v", err)
			}
			if plan.ChangeSetHash != diff.ChangeSetHash {
				t.Errorf("plan change-set hash = %q, diff hash = %q", plan.ChangeSetHash, diff.ChangeSetHash)
			}
		})
	}
}

// TestPlanPreviousCopyAuthorization proves fail-closed both-sides
// authorization: content.read at whole-environment scope on BOTH the target
// and the proposed source is required; one-sided, namespace-scoped, and
// write-only grants are denied.
func TestPlanPreviousCopyAuthorization(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, _ := copyPlanSetup(t, fixture, "acme", []string{"en", "de"}, []string{"app", "admin"}, []string{"dev", "prod"})
			if _, err := fixture.store.PutValue(bg, application.ID, "dev", "app", "k", "en", "dev-v"); err != nil {
				t.Fatalf("seed dev: %v", err)
			}

			newActor := func(email string, scopes ...string) Actor {
				user, err := fixture.users.Create(bg, email, "Copy Plan User", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
				if err != nil {
					t.Fatalf("Create user %s: %v", email, err)
				}
				for _, scope := range scopes {
					if _, err := fixture.grants.Grant(bg, application.ID, user.ID, domain.Scope(scope)); err != nil {
						t.Fatalf("Grant %q: %v", scope, err)
					}
				}
				return Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: user.ID}}
			}

			// Application-scope read: succeeds.
			runCopyPlan(t, fixture, newActor("app-reader@example.test", "content.read"), "acme", "dev", "prod")
			// Environment-scoped read on one side only: denied.
			requireCopyPlanError(t, runCopyPlanErr(fixture, newActor("dev-only@example.test", "env:dev:content.read"), "acme", "dev", "prod"), 403, CodePermissionDenied)
			requireCopyPlanError(t, runCopyPlanErr(fixture, newActor("prod-only@example.test", "env:prod:content.read"), "acme", "dev", "prod"), 403, CodePermissionDenied)
			// Both environment grants: succeeds.
			runCopyPlan(t, fixture, newActor("both@example.test", "env:dev:content.read", "env:prod:content.read"), "acme", "dev", "prod")
			// Write-only: read is not implied by write.
			requireCopyPlanError(t, runCopyPlanErr(fixture, newActor("write-only@example.test", "content.write"), "acme", "dev", "prod"), 403, CodePermissionDenied)
			// Namespace-scoped grants never satisfy a whole-environment scope.
			requireCopyPlanError(t, runCopyPlanErr(fixture, newActor("ns@example.test",
				"ns:dev:app:content.read", "ns:dev:admin:content.read",
				"ns:prod:app:content.read", "ns:prod:admin:content.read"), "acme", "dev", "prod"), 403, CodePermissionDenied)
			// No grants: denied.
			requireCopyPlanError(t, runCopyPlanErr(fixture, newActor("stranger@example.test"), "acme", "dev", "prod"), 403, CodePermissionDenied)
		})
	}
}

// TestPlanPreviousCopyDeterministic proves determinism: repeated plans over
// unchanged state produce identical change sets, counts, and change-set
// hashes, and the plan's key summaries and value details are sorted in the
// documented deterministic order.
func TestPlanPreviousCopyDeterministic(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, actor := copyPlanSetup(t, fixture, "acme", []string{"en", "de"}, []string{"app", "admin"}, []string{"dev", "prod"})
			for _, seed := range []struct{ env, ns, key, locale, value string }{
				{"dev", "app", "b-key", "en", "1"},
				{"dev", "app", "a-key", "de", "2"},
				{"dev", "admin", "z-key", "en", "3"},
				{"prod", "app", "a-key", "de", "20"},
				{"prod", "app", "c-key", "en", "4"},
			} {
				if _, err := fixture.store.PutValue(bg, application.ID, seed.env, seed.ns, seed.key, seed.locale, seed.value); err != nil {
					t.Fatalf("seed %+v: %v", seed, err)
				}
			}

			first := runCopyPlan(t, fixture, actor, "acme", "dev", "prod")
			second := runCopyPlan(t, fixture, actor, "acme", "dev", "prod")
			if !reflect.DeepEqual(first, second) {
				t.Errorf("repeated plans differ:\nfirst:  %+v\nsecond: %+v", first, second)
			}
			// Deterministic sorted order: key summaries by (namespace, key),
			// value details by (namespace, key, locale), ascending ASCII.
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
		})
	}
}
