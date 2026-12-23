package access

import (
	"fmt"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
)

// This file is the P2-003 round-1 review M1(d)/(f) fix: white-box unit tests
// for the last-owner guard's pure logic (accessSnapshot.effectiveScopes /
// owners / apply) and the auditActorType mapping. These identifiers are
// unexported, so the tests live in package access (like registry_test.go);
// the black-box surface tests live in delegation_test.go (package
// access_test).

// scopeSet builds a scope-set literal from a list of scopes.
func scopeSet(scopes ...domain.Scope) map[string]struct{} {
	set := make(map[string]struct{}, len(scopes))
	for _, scope := range scopes {
		set[string(scope)] = struct{}{}
	}
	return set
}

// fullScopeSet returns the complete owner grant set as a scope set.
func fullScopeSet() map[string]struct{} {
	return scopeSet(domain.FullApplicationGrantScopes()...)
}

// TestAccessSnapshotEffectiveScopes proves the guard computes a user's
// effective scopes as the direct ∪ role-expanded union (AUTH-002 allow
// union), deduplicated across both sources — the same union the engine
// evaluates, so the guard's ownership computation cannot disagree with
// authorization.
func TestAccessSnapshotEffectiveScopes(t *testing.T) {
	snapshot := &accessSnapshot{
		direct: map[string]map[string]struct{}{
			"user-1": scopeSet(domain.ScopeContentRead, domain.ScopeAuditRead),
		},
		roles: map[string]map[string]map[string]struct{}{
			"user-1": {
				"viewer":     scopeSet(domain.ScopeContentRead), // overlaps direct: deduplicated
				"translator": scopeSet(domain.ScopeContentWrite),
			},
		},
	}
	effective := snapshot.effectiveScopes("user-1")
	want := scopeSet(domain.ScopeContentRead, domain.ScopeAuditRead, domain.ScopeContentWrite)
	if len(effective) != len(want) {
		t.Fatalf("effectiveScopes(user-1) = %v, want %v", effective, want)
	}
	for scope := range want {
		if _, ok := effective[scope]; !ok {
			t.Errorf("effectiveScopes(user-1) missing %q", scope)
		}
	}
	// A user with no grants anywhere has an empty effective set.
	if got := snapshot.effectiveScopes("user-unknown"); len(got) != 0 {
		t.Errorf("effectiveScopes(user-unknown) = %v, want empty", got)
	}
}

// TestAccessSnapshotOwners proves ownership is effective-scope coverage of
// the complete FullApplicationGrantScopes set, however it is assembled:
// direct-only, role-only, and dual direct+role coverage all count, and a
// user missing even one scope is not an owner.
func TestAccessSnapshotOwners(t *testing.T) {
	full := domain.FullApplicationGrantScopes()
	// Split the full set: first half direct, second half via a role, to
	// exercise dual direct+role coverage of one owner.
	half := len(full) / 2
	directPart := scopeSet(full[:half]...)
	rolePart := scopeSet(full[half:]...)

	snapshot := &accessSnapshot{
		direct: map[string]map[string]struct{}{
			"direct-owner": fullScopeSet(),                  // full set directly
			"dual-owner":   directPart,                      // half directly...
			"almost-owner": scopeSet(full[:len(full)-1]...), // missing one scope
		},
		roles: map[string]map[string]map[string]struct{}{
			"role-owner": {"owner-role": fullScopeSet()}, // full set via one role
			"dual-owner": {"owner-role": rolePart},       // ...half via a role
		},
	}
	owners := snapshot.owners()
	for _, want := range []string{"direct-owner", "role-owner", "dual-owner"} {
		if _, ok := owners[want]; !ok {
			t.Errorf("owners() missing %q; got %v", want, owners)
		}
	}
	if _, ok := owners["almost-owner"]; ok {
		t.Errorf("owners() includes almost-owner (missing one scope); got %v", owners)
	}
	if len(owners) != 3 {
		t.Errorf("len(owners()) = %d, want 3", len(owners))
	}
}

// TestAccessSnapshotApply proves the guard's post-mutation owner computation
// applies each removal kind's delta to a deep copy without writing, including
// no-op deletes on absent keys and multi-assignee role removal.
func TestAccessSnapshotApply(t *testing.T) {
	newOwnerSnapshot := func() *accessSnapshot {
		return &accessSnapshot{
			direct: map[string]map[string]struct{}{
				"owner-a": fullScopeSet(),
				"owner-b": fullScopeSet(),
			},
			roles: map[string]map[string]map[string]struct{}{
				"owner-c": {"owner-role": fullScopeSet()},
				"owner-d": {"owner-role": fullScopeSet()}, // second assignee of the same role
			},
		}
	}

	t.Run("revokeDirect removes one direct scope", func(t *testing.T) {
		snapshot := newOwnerSnapshot()
		post := snapshot.apply(removal{kind: removalRevokeDirect, userID: "owner-a", scope: domain.ScopeContentRead})
		if _, ok := post.direct["owner-a"][string(domain.ScopeContentRead)]; ok {
			t.Errorf("post-apply owner-a still holds content.read")
		}
		// owner-a is no longer an owner, but owner-b/c/d remain.
		if _, ok := post.owners()["owner-a"]; ok {
			t.Errorf("post-apply owner-a still an owner")
		}
		if len(post.owners()) != 3 {
			t.Errorf("post-apply owners = %v, want 3 remaining", post.owners())
		}
	})

	t.Run("revokeDirect on absent scope is a no-op", func(t *testing.T) {
		snapshot := newOwnerSnapshot()
		post := snapshot.apply(removal{kind: removalRevokeDirect, userID: "owner-a", scope: domain.Scope("nonexistent.scope")})
		if len(post.owners()) != 4 {
			t.Errorf("post-apply owners = %v, want all 4 (no-op delete)", post.owners())
		}
	})

	t.Run("revokeDirect on absent user is a no-op", func(t *testing.T) {
		snapshot := newOwnerSnapshot()
		post := snapshot.apply(removal{kind: removalRevokeDirect, userID: "ghost", scope: domain.ScopeContentRead})
		if len(post.owners()) != 4 {
			t.Errorf("post-apply owners = %v, want all 4 (no-op delete)", post.owners())
		}
	})

	t.Run("unassignRole removes one assignment", func(t *testing.T) {
		snapshot := newOwnerSnapshot()
		post := snapshot.apply(removal{kind: removalUnassignRole, userID: "owner-c", roleSlug: "owner-role"})
		if _, ok := post.roles["owner-c"]["owner-role"]; ok {
			t.Errorf("post-apply owner-c still assigned owner-role")
		}
		// owner-c loses ownership; owner-d keeps it via the same role.
		if _, ok := post.owners()["owner-c"]; ok {
			t.Errorf("post-apply owner-c still an owner")
		}
		if _, ok := post.owners()["owner-d"]; !ok {
			t.Errorf("post-apply owner-d lost ownership (multi-assignee isolation)")
		}
	})

	t.Run("unassignRole on absent assignment is a no-op", func(t *testing.T) {
		snapshot := newOwnerSnapshot()
		post := snapshot.apply(removal{kind: removalUnassignRole, userID: "owner-a", roleSlug: "owner-role"})
		if len(post.owners()) != 4 {
			t.Errorf("post-apply owners = %v, want all 4 (no-op delete)", post.owners())
		}
	})

	t.Run("removeRoleGrant strips the scope from every assignee", func(t *testing.T) {
		snapshot := newOwnerSnapshot()
		post := snapshot.apply(removal{kind: removalRemoveRoleGrant, roleSlug: "owner-role", scope: domain.ScopeContentRead})
		// Both owner-c and owner-d lose content.read via the role.
		for _, user := range []string{"owner-c", "owner-d"} {
			if _, ok := post.roles[user]["owner-role"][string(domain.ScopeContentRead)]; ok {
				t.Errorf("post-apply %s owner-role still grants content.read", user)
			}
			if _, ok := post.owners()[user]; ok {
				t.Errorf("post-apply %s still an owner after role-grant removal", user)
			}
		}
		// The direct owners are untouched.
		if len(post.owners()) != 2 {
			t.Errorf("post-apply owners = %v, want the 2 direct owners", post.owners())
		}
	})

	t.Run("deleteRole strips the role from every assignee", func(t *testing.T) {
		snapshot := newOwnerSnapshot()
		post := snapshot.apply(removal{kind: removalDeleteRole, roleSlug: "owner-role"})
		for _, user := range []string{"owner-c", "owner-d"} {
			if _, ok := post.roles[user]["owner-role"]; ok {
				t.Errorf("post-apply %s still has owner-role after deleteRole", user)
			}
		}
		if len(post.owners()) != 2 {
			t.Errorf("post-apply owners = %v, want the 2 direct owners", post.owners())
		}
	})

	t.Run("apply returns a deep copy", func(t *testing.T) {
		snapshot := newOwnerSnapshot()
		post := snapshot.apply(removal{kind: removalRevokeDirect, userID: "owner-a", scope: domain.ScopeContentRead})
		// Mutating the copy must not affect the original.
		delete(post.direct["owner-b"], string(domain.ScopeContentRead))
		if _, ok := snapshot.direct["owner-b"][string(domain.ScopeContentRead)]; !ok {
			t.Errorf("mutating the apply() copy affected the original snapshot")
		}
	})
}

// TestAuditActorType is the M1(f) proof for the actor-type mapping: the two
// known subject kinds map onto the audit actor constants and any other kind
// fails closed with an error rather than passing a raw string through
// (P2-003 round-1 review, quality minor 8).
func TestAuditActorType(t *testing.T) {
	cases := []struct {
		kind    authz.SubjectKind
		want    string
		wantErr bool
	}{
		{authz.SubjectUser, AuditActorTypeUser, false},
		{authz.SubjectAPIKey, AuditActorTypeAPIKey, false},
		{authz.SubjectKind("service-account"), "", true},
		{authz.SubjectKind(""), "", true},
	}
	for _, tc := range cases {
		got, err := auditActorType(tc.kind)
		if tc.wantErr {
			if err == nil {
				t.Errorf("auditActorType(%q) = %q, want an error (fail closed)", tc.kind, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("auditActorType(%q) unexpected error: %v", tc.kind, err)
			continue
		}
		if got != tc.want {
			t.Errorf("auditActorType(%q) = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

// BenchmarkLastOwnerGuardApply measures the last-owner guard's CPU-bound
// in-memory computation — accessSnapshot.apply (deep copy) plus owners — at a
// stated data shape (P2-003 R2, perf M-1: replaces an earlier unsourced
// "~55-68ms at 10K users" figure with a reproducible benchmark). Shape: N
// users each holding the complete 9-scope owner grant set as DIRECT grants
// (9N grant entries; 90,000 at N=10,000), and one revokeDirect removal whose
// post-mutation owner set is computed. This covers the deep-copy and
// owner-computation cost only; the guard's readAccessSnapshot database read
// scales with the grant count and is measured separately in the performance
// phase (P0-006/PERF). Run: go test ./internal/access/ -run xxx -bench
// BenchmarkLastOwnerGuardApply -benchtime 100x.
func BenchmarkLastOwnerGuardApply(b *testing.B) {
	full := fullScopeSet()
	for _, users := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("users=%d", users), func(b *testing.B) {
			direct := make(map[string]map[string]struct{}, users)
			for i := 0; i < users; i++ {
				set := make(map[string]struct{}, len(full))
				for scope := range full {
					set[scope] = struct{}{}
				}
				direct[fmt.Sprintf("user-%d", i)] = set
			}
			snapshot := &accessSnapshot{direct: direct, roles: map[string]map[string]map[string]struct{}{}}
			rem := removal{kind: removalRevokeDirect, userID: "user-0", scope: domain.ScopeContentRead}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				post := snapshot.apply(rem)
				_ = post.owners()
			}
		})
	}
}
