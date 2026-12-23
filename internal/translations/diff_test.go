package translations

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file adds the `make test` regression net for the P4-001 directional
// diff (DFF-001, DFF-002): the service-level DiffEnvironments read over the
// real stack on SQLite always and PostgreSQL when I18N_CONFORMANCE_POSTGRES_DSN
// is set (the same dual-backend discipline as the rest of this package), plus
// the pure change-set hash units. The comprehensive dual-backend acceptance
// evidence lives in the conformance suite (`make conformance
// SUITE=diff_taxonomy`).

// TestDiffEnvironmentsEndToEnd exercises the directional diff over the real
// stack on both backends: the complete taxonomy of an ordered pair, the
// revision vectors against independent reads, the deterministic change-set
// hash, the identical-environment rejection, the unknown-environment
// classification, and the fail-closed both-sides authorization.
func TestDiffEnvironmentsEndToEnd(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, user, actor := fixture.setup(t)

			// Seed an ordered pair covering creation, modification, deletion,
			// and the missing/empty distinction through the P2-006 store.
			seed := func(env, ns, key, locale, value string) {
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
			seed("dev", "app", "created", "en", "new")
			seed("dev", "app", "shared", "en", "source")
			seed("prod", "app", "shared", "en", "target")
			seed("prod", "app", "deleted", "en", "old")
			seed("dev", "app", "empty-miss", "en", "")
			seedKey("dev", "app", "empty-miss")
			seedKey("prod", "app", "empty-miss")
			seed("prod", "app", "miss-empty", "en", "")
			seedKey("dev", "app", "miss-empty")
			seedKey("prod", "app", "miss-empty")

			cmd := DiffCommand{ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod"}
			diff, err := fixture.service.DiffEnvironments(bg, actor, cmd)
			if err != nil {
				t.Fatalf("DiffEnvironments: %v", err)
			}
			if diff.SourceEnvironment != "dev" || diff.TargetEnvironment != "prod" {
				t.Errorf("direction = %s->%s, want dev->prod", diff.SourceEnvironment, diff.TargetEnvironment)
			}

			// The taxonomy: created key + its value, one modification, one
			// deleted key + its value, empty-vs-missing creation,
			// missing-vs-empty deletion.
			wantDetails := []domain.DiffValueDetail{
				{NamespaceSlug: "app", Key: "created", Locale: "en", Change: domain.DiffCreated,
					Source: domain.DiffValueState{Present: true, Text: "new"}, Target: domain.DiffValueState{}},
				{NamespaceSlug: "app", Key: "deleted", Locale: "en", Change: domain.DiffDeleted,
					Source: domain.DiffValueState{}, Target: domain.DiffValueState{Present: true, Text: "old"}},
				{NamespaceSlug: "app", Key: "empty-miss", Locale: "en", Change: domain.DiffCreated,
					Source: domain.DiffValueState{Present: true, Text: ""}, Target: domain.DiffValueState{}},
				{NamespaceSlug: "app", Key: "miss-empty", Locale: "en", Change: domain.DiffDeleted,
					Source: domain.DiffValueState{}, Target: domain.DiffValueState{Present: true, Text: ""}},
				{NamespaceSlug: "app", Key: "shared", Locale: "en", Change: domain.DiffModified,
					Source: domain.DiffValueState{Present: true, Text: "source"}, Target: domain.DiffValueState{Present: true, Text: "target"}},
			}
			if !reflect.DeepEqual(diff.Result.Values, wantDetails) {
				t.Errorf("details mismatch:\n got: %v\nwant: %v", diff.Result.Values, wantDetails)
			}
			if diff.Result.CreatedKeys != 1 || diff.Result.DeletedKeys != 1 || diff.Result.ModifiedKeys != 3 {
				t.Errorf("key counts = %d/%d/%d, want 1/1/3",
					diff.Result.CreatedKeys, diff.Result.DeletedKeys, diff.Result.ModifiedKeys)
			}
			if diff.Result.CreatedValues != 2 || diff.Result.DeletedValues != 2 || diff.Result.ModifiedValues != 1 {
				t.Errorf("value deltas = %d/%d/%d, want 2/2/1",
					diff.Result.CreatedValues, diff.Result.DeletedValues, diff.Result.ModifiedValues)
			}

			// Revision vectors match independent reads and share the structure
			// components.
			devRevision, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "dev")
			if err != nil {
				t.Fatalf("EnvironmentContentRevision(dev): %v", err)
			}
			prodRevision, err := fixture.store.EnvironmentContentRevision(bg, application.ID, "prod")
			if err != nil {
				t.Fatalf("EnvironmentContentRevision(prod): %v", err)
			}
			if diff.SourceVector.ContentRevision != strconv.FormatInt(devRevision, 10) ||
				diff.TargetVector.ContentRevision != strconv.FormatInt(prodRevision, 10) {
				t.Errorf("content revisions = %q/%q, want %d/%d",
					diff.SourceVector.ContentRevision, diff.TargetVector.ContentRevision, devRevision, prodRevision)
			}
			if diff.SourceVector.StructureRevision != diff.TargetVector.StructureRevision ||
				diff.SourceVector.ExportStructureHash != diff.TargetVector.ExportStructureHash {
				t.Errorf("structure components differ between sides: %+v vs %+v", diff.SourceVector, diff.TargetVector)
			}

			// The change-set hash is deterministic and direction-sensitive.
			again, err := fixture.service.DiffEnvironments(bg, actor, cmd)
			if err != nil {
				t.Fatalf("DiffEnvironments(again): %v", err)
			}
			if again.ChangeSetHash != diff.ChangeSetHash {
				t.Errorf("repeated hash = %q, want %q", again.ChangeSetHash, diff.ChangeSetHash)
			}
			reverse, err := fixture.service.DiffEnvironments(bg, actor, DiffCommand{
				ApplicationSlug: application.Slug, SourceEnvironmentSlug: "prod", TargetEnvironmentSlug: "dev",
			})
			if err != nil {
				t.Fatalf("DiffEnvironments(reverse): %v", err)
			}
			if reverse.ChangeSetHash == diff.ChangeSetHash {
				t.Errorf("reverse hash equals forward hash %q", diff.ChangeSetHash)
			}
			if reverse.Result.CreatedKeys != diff.Result.DeletedKeys || reverse.Result.DeletedKeys != diff.Result.CreatedKeys {
				t.Errorf("reverse does not mirror: forward %+v reverse %+v", diff.Result, reverse.Result)
			}

			// Identical environments are rejected grant-independently.
			_, err = fixture.service.DiffEnvironments(bg, actor, DiffCommand{
				ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "dev",
			})
			var serviceErr *Error
			if !errors.As(err, &serviceErr) || serviceErr.Status != 400 || serviceErr.Code != CodeInvalidArgument {
				t.Errorf("identical environments error = %v, want 400 invalid_argument", err)
			}

			// Unknown environments classify 404.
			_, err = fixture.service.DiffEnvironments(bg, actor, DiffCommand{
				ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "missing",
			})
			if !errors.As(err, &serviceErr) || serviceErr.Status != 404 || serviceErr.Code != CodeEnvironmentNotFound {
				t.Errorf("unknown target error = %v, want 404 environment_not_found", err)
			}

			// Authorization is fail-closed on both sides: a user with read on
			// one environment only is denied.
			limited, err := fixture.users.Create(bg, "limited@example.com", "Limited", "$argon2id$v=19$m=1024,t=1,p=1$dGVzdHNhbHQ$dGVzdGhhc2g")
			if err != nil {
				t.Fatalf("create limited user: %v", err)
			}
			if _, err := fixture.grants.Grant(bg, application.ID, limited.ID, domain.Scope("env:dev:content.read")); err != nil {
				t.Fatalf("grant env-scoped read: %v", err)
			}
			limitedActor := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: limited.ID}}
			_, err = fixture.service.DiffEnvironments(bg, limitedActor, cmd)
			if !errors.As(err, &serviceErr) || serviceErr.Status != 403 || serviceErr.Code != CodePermissionDenied {
				t.Errorf("one-sided grant error = %v, want 403 permission_denied", err)
			}
			// The setup user (application-scope read) succeeds — sanity that
			// the denial above is scope-driven, not a broken fixture.
			if _, err := fixture.service.DiffEnvironments(bg, actor, cmd); err != nil {
				t.Errorf("application-scope reader denied: %v", err)
			}
			_ = user
		})
	}
}

// TestComputeChangeSetHashUnits pins the pure change-set hash contract: it is
// deterministic, binds the ordered pair identity and the taxonomy, and
// deliberately excludes the revision vectors (DFF-004 binds those separately
// into the receipt).
func TestComputeChangeSetHashUnits(t *testing.T) {
	base := EnvironmentDiff{
		Application:       "acme",
		SourceEnvironment: "dev",
		TargetEnvironment: "prod",
		Locales:           []string{"en", "de"},
		Namespaces:        []string{"admin", "app"},
		Result: domain.DiffResult{
			SourceEnvironment: "dev",
			TargetEnvironment: "prod",
			Locales:           []string{"en", "de"},
			Values: []domain.DiffValueDetail{
				{NamespaceSlug: "app", Key: "k", Locale: "en", Change: domain.DiffModified,
					Source: domain.DiffValueState{Present: true, Text: "a"}, Target: domain.DiffValueState{Present: true, Text: "b"}},
			},
			Keys: []domain.DiffKeySummary{
				{NamespaceSlug: "app", Key: "k", Change: domain.DiffModified, ModifiedValues: 1, UnchangedValues: 1},
			},
			ModifiedKeys: 1, ModifiedValues: 1, UnchangedValues: 1, MissingValues: 1,
		},
	}
	hashOf := func(diff EnvironmentDiff) string {
		t.Helper()
		hash, err := computeChangeSetHash(context.Background(), diff)
		if err != nil {
			t.Fatalf("computeChangeSetHash: %v", err)
		}
		if !strings.HasPrefix(hash, "sha256:") || len(hash) != len("sha256:")+64 {
			t.Fatalf("hash %q is not a sha256 digest", hash)
		}
		return hash
	}

	first := hashOf(base)
	if second := hashOf(base); second != first {
		t.Errorf("hash not deterministic: %q vs %q", first, second)
	}

	// Revision vectors do not affect the hash (bound separately by DFF-004).
	withRevisions := base
	withRevisions.SourceVector.ContentRevision = "7"
	withRevisions.TargetVector.ContentRevision = "9"
	withRevisions.SourceVector.StructureRevision = "3"
	if hashOf(withRevisions) != first {
		t.Errorf("revision vectors changed the hash; they must be excluded")
	}

	// The ordered pair identity is bound: swapping direction changes it.
	swapped := base
	swapped.SourceEnvironment, swapped.TargetEnvironment = "prod", "dev"
	swapped.Result.SourceEnvironment, swapped.Result.TargetEnvironment = "prod", "dev"
	if hashOf(swapped) == first {
		t.Errorf("direction swap did not change the hash")
	}

	// The taxonomy is bound: a changed detail changes the hash.
	changed := base
	changed.Result.Values = append([]domain.DiffValueDetail(nil), base.Result.Values...)
	changed.Result.Values[0].Target = domain.DiffValueState{Present: true, Text: "c"}
	if hashOf(changed) == first {
		t.Errorf("taxonomy change did not change the hash")
	}

	// Missing versus empty is bound: a missing target state and a present
	// empty target state hash differently.
	missingTarget := base
	missingTarget.Result.Values = append([]domain.DiffValueDetail(nil), base.Result.Values...)
	missingTarget.Result.Values[0].Change = domain.DiffCreated
	missingTarget.Result.Values[0].Target = domain.DiffValueState{Present: false}
	emptyTarget := missingTarget
	emptyTarget.Result.Values = append([]domain.DiffValueDetail(nil), missingTarget.Result.Values...)
	emptyTarget.Result.Values[0].Target = domain.DiffValueState{Present: true, Text: ""}
	if hashOf(missingTarget) == hashOf(emptyTarget) {
		t.Errorf("missing and present-empty target states hash identically")
	}
}
