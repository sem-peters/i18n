package translations

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/migrations"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
	moderncsqlite "modernc.org/sqlite"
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
			// dev is no longer prod's predecessor: rejected 409
			// copy_predecessor_changed (m6 — the in-snapshot re-verification
			// failure is a state conflict mapped to wire revision_conflict).
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "dev", "prod"), 409, CodeCopyPredecessorChanged)
			// staging IS prod's new predecessor: accepted.
			runCopyPlan(t, fixture, actor, "acme", "staging", "prod")
			// staging's predecessor is dev: accepted; prod is not staging's
			// predecessor: rejected 409.
			runCopyPlan(t, fixture, actor, "acme", "dev", "staging")
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "prod", "staging"), 409, CodeCopyPredecessorChanged)

			// Reorder to [prod, dev, staging]: the predecessor changes at
			// execution time (DOM-006). prod is now first (no predecessor);
			// dev's predecessor is prod; staging's predecessor is dev.
			if err := fixture.environments.Reorder(bg, application.ID, []string{"prod", "dev", "staging"}); err != nil {
				t.Fatalf("Reorder: %v", err)
			}
			// prod is now the FIRST environment: no predecessor exists, so
			// no source can ever be permitted — 400 (request-shape failure,
			// not a changed-state conflict).
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "dev", "prod"), 400, CodeInvalidArgument)
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "staging", "prod"), 400, CodeInvalidArgument)
			runCopyPlan(t, fixture, actor, "acme", "prod", "dev")
			runCopyPlan(t, fixture, actor, "acme", "dev", "staging")
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "prod", "staging"), 409, CodeCopyPredecessorChanged)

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
			// P4-004 fix round ruling m5: the artifact carries the per-value
			// revision maps from the SAME snapshot, so P4-006 renders the
			// registered DiffValueChange revision wire fields honestly.
			// Every present cell of both sides appears with its independent
			// per-value revision; missing cells are absent from the maps.
			if len(plan.SourceValueRevisions) == 0 || len(plan.TargetValueRevisions) == 0 {
				t.Fatalf("plan carries no per-value revision maps: source=%d target=%d",
					len(plan.SourceValueRevisions), len(plan.TargetValueRevisions))
			}
			for _, cell := range []struct{ env, ns, key, locale string }{
				{"dev", "app", "k", "en"},
				{"prod", "admin", "k", "de"},
			} {
				value, present, err := fixture.store.GetValue(bg, application.ID, cell.env, cell.ns, cell.key, cell.locale)
				if err != nil || !present {
					t.Fatalf("GetValue(%s/%s/%s/%s): present=%v err=%v", cell.env, cell.ns, cell.key, cell.locale, present, err)
				}
				cellKey := ValueRevisionCellKey(cell.ns, cell.key, cell.locale)
				want := strconv.FormatInt(value.Version, 10)
				maps := map[string]map[string]string{"dev": plan.SourceValueRevisions, "prod": plan.TargetValueRevisions}
				if got := maps[cell.env][cellKey]; got != want {
					t.Errorf("per-value revision %s/%s = %q, want %q (independent GetValue read)", cell.env, cellKey, got, want)
				}
			}
			// A cell missing on one side is absent from that side's map (it
			// renders null on the wire), never a zero revision.
			if _, ok := plan.SourceValueRevisions[ValueRevisionCellKey("admin", "k", "de")]; ok {
				t.Errorf("source map carries the prod-only cell admin/k/de")
			}
			if _, ok := plan.TargetValueRevisions[ValueRevisionCellKey("app", "k", "en")]; ok {
				t.Errorf("target map carries the dev-only cell app/k/en")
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

// newCopyPlanHookService builds a second service over the same handle with
// the CopyPlanAfterOrderReadHook wired (P4-004 fix round ruling m4a), reusing
// the fixture's stores, engine, and idempotency service.
func newCopyPlanHookService(t *testing.T, fixture *testFixture, handle *contract.Handle, hook func(ctx context.Context)) *Service {
	t.Helper()
	storeOptions := []domain.StoreOption{
		domain.WithClock(fixture.clock.Now),
		domain.WithIDGenerator(func() (string, error) { return fixture.ulids.NewULIDString() }),
	}
	service, err := NewService(Config{
		DB:           handle.DB,
		Rebind:       handle.Backend,
		StoreOptions: storeOptions,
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
	return service
}

// TestPlanPreviousCopyConcurrentReorderNeverTears proves the one-snapshot
// predecessor claim (P4-004 fix round ruling m4a) on both backends with a
// barrier-synchronized concurrent reorder — channels + sync.Once, no
// wall-clock pacing: a reorder that commits inside the planning snapshot
// transaction (after the order read, before the content reads) must leave
// the plan byte-identical to a baseline plan over the undisturbed state,
// because the repeatable-read snapshot makes the reorder invisible to every
// read. A refactor that read the order outside the snapshot would bind a
// stale predecessor identity together with a newer structure revision and
// content snapshot — the DeepEqual against the baseline catches exactly
// that tear. Positive controls prove the reorder really committed and that
// fresh snapshots see it (the old pair now fails closed 409).
func TestPlanPreviousCopyConcurrentReorderNeverTears(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, actor := copyPlanSetup(t, fixture, "acme", []string{"en", "de"}, []string{"app", "admin"}, []string{"dev", "staging", "prod"})
			for _, seed := range []struct{ env, ns, key, locale, value string }{
				{"dev", "app", "k", "en", "dev-v"},
				{"staging", "app", "k", "en", "staging-v"},
				{"prod", "app", "k", "en", "prod-v"},
				{"prod", "admin", "panel", "de", "alt"},
			} {
				if _, err := fixture.store.PutValue(bg, application.ID, seed.env, seed.ns, seed.key, seed.locale, seed.value); err != nil {
					t.Fatalf("seed %+v: %v", seed, err)
				}
			}

			cmd := CopyPlanCommand{
				ApplicationSlug:       "acme",
				SourceEnvironmentSlug: "staging",
				TargetEnvironmentSlug: "prod",
			}
			// Baseline plan over the undisturbed state (order
			// [dev, staging, prod]; staging is prod's predecessor).
			baseline, err := fixture.service.PlanPreviousCopy(bg, actor, cmd)
			if err != nil {
				t.Fatalf("baseline PlanPreviousCopy: %v", err)
			}

			// The hook fires INSIDE the planning snapshot transaction, after
			// the order read and before the content reads.
			entered := make(chan struct{})
			resume := make(chan struct{})
			var once sync.Once
			hook := func(context.Context) {
				once.Do(func() { close(entered) })
				<-resume
			}
			hookService := newCopyPlanHookService(t, fixture, handle, hook)

			type outcome struct {
				plan CopyPlan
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
			// [dev, staging, prod] → [dev, prod, staging], so prod's
			// predecessor becomes dev. On an implementation that held a write
			// lock or read the order outside the snapshot this would block
			// or tear the plan; here it must commit immediately.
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
			// order, revisions, content — describes the pre-reorder state and
			// the plan must be byte-identical to the baseline.
			if !reflect.DeepEqual(baseline, got.plan) {
				t.Errorf("plan tore under a concurrent reorder:\nbaseline: %+v\ngot:      %+v", baseline, got.plan)
			}

			// Positive controls: the reorder really committed and NEW
			// snapshots see it — the old pair now fails closed 409, and the
			// new predecessor pair plans under the advanced structure revision.
			requireCopyPlanError(t, runCopyPlanErr(fixture, actor, "acme", "staging", "prod"), 409, CodeCopyPredecessorChanged)
			fresh, err := fixture.service.PlanPreviousCopy(bg, actor, CopyPlanCommand{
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
		})
	}
}

// ---- m4b: statement-count pin (SQLite driver-level counting) ----

// copyPlanStatementCounter accumulates driver-level statement counts for the
// plan-flow statement-count pin. The count is taken at the driver's Prepare
// entry point: the wrapper deliberately implements no Exec/Query fast path
// and no ConnPrepareContext, so database/sql reaches every logical statement
// — inside or outside a transaction — through exactly one Prepare call (the
// same seam internal/api/translationapi/export_statement_count_test.go and
// internal/receipts/roundc_test.go use). inTx counts only statements prepared
// while the connection is inside a transaction. inTxContentSelects counts the
// in-transaction SELECTs over the O(K×L) content tables (translation_keys,
// translation_values) — the P4-006 apply statement-count pin (ruling G-1)
// asserts this stays ZERO: the apply's write transaction must re-read only
// the bound revisions (set-based, O(namespaces)), never the content rows.
type copyPlanStatementCounter struct {
	total             atomic.Int64
	inTx              atomic.Int64
	inTxContentSelect atomic.Int64
}

func (c *copyPlanStatementCounter) reset() {
	c.total.Store(0)
	c.inTx.Store(0)
	c.inTxContentSelect.Store(0)
}

// isContentTableSelect reports whether one prepared statement is a SELECT
// over the O(K×L) content tables (translation_keys / translation_values).
// Write statements (INSERT/UPDATE/DELETE — including the chunked mirror
// writes whose VALUES-subquery shape contains the word SELECT) are not
// counted: the pin targets reads, and the set-based writes are constant in
// the row count by construction.
func isContentTableSelect(query string) bool {
	trimmed := strings.ToUpper(strings.TrimSpace(query))
	if !strings.HasPrefix(trimmed, "SELECT") {
		return false
	}
	return strings.Contains(trimmed, "TRANSLATION_KEYS") || strings.Contains(trimmed, "TRANSLATION_VALUES")
}

type copyPlanCountingDriver struct {
	inner   driver.Driver
	counter *copyPlanStatementCounter
}

func (d *copyPlanCountingDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &copyPlanCountingConn{inner: conn, counter: d.counter}, nil
}

type copyPlanCountingConn struct {
	inner   driver.Conn
	counter *copyPlanStatementCounter
	inTx    atomic.Bool
}

func (c *copyPlanCountingConn) Prepare(query string) (driver.Stmt, error) {
	c.counter.total.Add(1)
	if c.inTx.Load() {
		c.counter.inTx.Add(1)
		if isContentTableSelect(query) {
			c.counter.inTxContentSelect.Add(1)
		}
	}
	return c.inner.Prepare(query)
}

func (c *copyPlanCountingConn) Close() error { return c.inner.Close() }

func (c *copyPlanCountingConn) Begin() (driver.Tx, error) {
	tx, err := c.inner.Begin()
	if err != nil {
		return nil, err
	}
	c.inTx.Store(true)
	return &copyPlanCountingTx{inner: tx, conn: c}, nil
}

func (c *copyPlanCountingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.inner.(driver.ConnBeginTx)
	if !ok {
		return c.Begin()
	}
	tx, err := beginner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.inTx.Store(true)
	return &copyPlanCountingTx{inner: tx, conn: c}, nil
}

func (c *copyPlanCountingConn) ResetSession(ctx context.Context) error {
	if resetter, ok := c.inner.(driver.SessionResetter); ok {
		return resetter.ResetSession(ctx)
	}
	return nil
}

func (c *copyPlanCountingConn) Ping(ctx context.Context) error {
	if pinger, ok := c.inner.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

type copyPlanCountingTx struct {
	inner driver.Tx
	conn  *copyPlanCountingConn
}

func (t *copyPlanCountingTx) Commit() error {
	t.conn.inTx.Store(false)
	return t.inner.Commit()
}

func (t *copyPlanCountingTx) Rollback() error {
	t.conn.inTx.Store(false)
	return t.inner.Rollback()
}

var (
	registerCopyPlanCountingDriverMu sync.Mutex
	registerCopyPlanCountingDriverN  int
)

func registerCopyPlanCountingDriver(t testing.TB, counter *copyPlanStatementCounter) string {
	t.Helper()
	registerCopyPlanCountingDriverMu.Lock()
	defer registerCopyPlanCountingDriverMu.Unlock()
	registerCopyPlanCountingDriverN++
	name := fmt.Sprintf("translations-copy-plan-statement-count-%d", registerCopyPlanCountingDriverN)
	sql.Register(name, &copyPlanCountingDriver{inner: &moderncsqlite.Driver{}, counter: counter})
	return name
}

// TestPlanPreviousCopyStatementCountNamespaceIndependent pins the plan flow's
// statement count (P4-004 fix round ruling m4b) at the SQLite driver seam —
// the PostgreSQL driver is not injectable through contract.Config, the same
// accepted seam internal/receipts/roundc_test.go and the diff_receipts suite
// use. The planning snapshot must perform exactly ELEVEN in-transaction
// statements — 1 environment-order read + 9 shared diff read phase
// (application revisions, both content revisions, ordered locales, namespace
// slugs, four set-based content reads) + 1 set-based target per-namespace
// revision read — CONSTANT in the namespace count: at 2 namespaces and at
// 50 namespaces the in-transaction count and the total count must be
// identical, where a per-namespace loop would pay 2N extra round trips.
func TestPlanPreviousCopyStatementCountNamespaceIndependent(t *testing.T) {
	counter := &copyPlanStatementCounter{}
	ctx := context.Background()
	handle, err := sqlite.OpenIsolated(ctx, contract.Config{
		Backend:    contract.BackendSQLite,
		Directory:  t.TempDir(),
		DriverName: registerCopyPlanCountingDriver(t, counter),
	})
	if err != nil {
		t.Fatalf("open isolated sqlite: %v", err)
	}
	defer func() { _ = handle.Close() }()
	if err := migrations.Migrate(ctx, handle.DB, handle.Backend); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	fixture := newTestFixture(t, handle)
	bg := context.Background()
	application, actor := copyPlanSetup(t, fixture, "acme", []string{"en", "de"}, []string{"app", "admin"}, []string{"dev", "prod"})
	if _, err := fixture.store.PutValue(bg, application.ID, "dev", "app", "k", "en", "dev-v"); err != nil {
		t.Fatalf("seed dev: %v", err)
	}
	if _, err := fixture.store.PutValue(bg, application.ID, "prod", "admin", "k", "de", "prod-v"); err != nil {
		t.Fatalf("seed prod: %v", err)
	}

	plan := func() {
		t.Helper()
		if _, err := fixture.service.PlanPreviousCopy(bg, actor, CopyPlanCommand{
			ApplicationSlug:       "acme",
			SourceEnvironmentSlug: "dev",
			TargetEnvironmentSlug: "prod",
		}); err != nil {
			t.Fatalf("PlanPreviousCopy: %v", err)
		}
	}

	counter.reset()
	plan()
	smallInTx, smallTotal := counter.inTx.Load(), counter.total.Load()

	// Grow the application to 50 namespaces — the plan scope triples in row
	// count but must not grow in statement count.
	for i := 0; i < 48; i++ {
		if _, err := fixture.namespaces.Add(bg, application.ID, fmt.Sprintf("ns%02d", i), "Name"); err != nil {
			t.Fatalf("Add namespace ns%02d: %v", i, err)
		}
	}
	counter.reset()
	plan()
	largeInTx, largeTotal := counter.inTx.Load(), counter.total.Load()

	if smallInTx != 11 {
		t.Errorf("in-transaction statements at 2 namespaces = %d, want exactly 11 (1 order read + 9 diff read phase + 1 namespace-revision read)", smallInTx)
	}
	if largeInTx != smallInTx {
		t.Errorf("in-transaction statements grew with the namespace count: %d at 2 namespaces vs %d at 50 (a per-namespace loop reintroduced the N+1 the set-based reads eliminate)", smallInTx, largeInTx)
	}
	if largeTotal != smallTotal {
		t.Errorf("total statements grew with the namespace count: %d at 2 namespaces vs %d at 50", smallTotal, largeTotal)
	}
}

// TestPlanPreviousCopyStorageFailureClassified proves the P4-004 fix round
// ruling F-3 root fix on both backends: a driver failure on the target
// per-namespace revision read (injected here as DDL drift — the revision
// table dropped after setup) is marked with the domain.ErrStorageUnavailable
// sentinel by namespaceContentRevisionsOn, so the service surfaces 503 (the
// HTTP layer's sentinel-first mapping answers the registered 503
// database_unavailable) instead of a misclassified 500 internal_error. The
// direct helper call pins the marking itself; the end-to-end plan call pins
// the classification.
func TestPlanPreviousCopyStorageFailureClassified(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, actor := copyPlanSetup(t, fixture, "acme", []string{"en", "de"}, []string{"app", "admin"}, []string{"dev", "prod"})
			if _, err := fixture.store.PutValue(bg, application.ID, "dev", "app", "k", "en", "dev-v"); err != nil {
				t.Fatalf("seed dev: %v", err)
			}

			// Inject the storage failure on the target per-namespace revision
			// read: drop the revision table (DDL drift / privilege
			// revocation — the review's concrete scenario).
			if _, err := handle.DB.ExecContext(bg, "DROP TABLE translation_namespace_revisions"); err != nil {
				t.Fatalf("drop revision table: %v", err)
			}

			// (a) The helper itself marks the driver error.
			tx, err := handle.DB.BeginTx(bg, nil)
			if err != nil {
				t.Fatalf("begin tx: %v", err)
			}
			_, helperErr := fixture.service.namespaceContentRevisionsOn(bg, tx, application.ID, "prod", []string{"app", "admin"})
			_ = tx.Rollback()
			if !errors.Is(helperErr, domain.ErrStorageUnavailable) {
				t.Errorf("helper error chain lacks domain.ErrStorageUnavailable: %v", helperErr)
			}

			// (b) The end-to-end plan call classifies 503 with the sentinel
			// in the chain (the wire mapping to 503 database_unavailable is
			// pinned by the copy_planning suite's HTTP case).
			_, err = fixture.service.PlanPreviousCopy(bg, actor, CopyPlanCommand{
				ApplicationSlug:       "acme",
				SourceEnvironmentSlug: "dev",
				TargetEnvironmentSlug: "prod",
			})
			if !errors.Is(err, domain.ErrStorageUnavailable) {
				t.Errorf("plan error chain lacks domain.ErrStorageUnavailable: %v", err)
			}
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 503 {
				t.Errorf("plan error = %v, want service status 503 with the storage sentinel", err)
			}
		})
	}
}
