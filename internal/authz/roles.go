package authz

import (
	"context"

	"github.com/sempeters/i18n/internal/domain"
)

// RoleExpandedGrantReader is the P2-002 GrantReader adapter (AUTH-004): it
// returns the subject's effective grant scopes — direct grants unioned with
// the scopes their assigned roles expand to — through the single-statement
// GrantStore.ListEffectiveScopesForUser read. The engine's allow-union,
// inheritance, and default-deny semantics are unchanged — role-derived
// scopes are interpreted by exactly the same ParseGrantScope/Covers path as
// direct scopes, so a role grant and an identical direct grant are
// indistinguishable at evaluation time.
//
// The union is computed in ONE SQL statement (ADR-0031 §6): a single SELECT
// observes one snapshot on both backends (ARC-003), so a concurrent grant or
// assignment mutation cannot tear the union between two separate reads
// (P2-002 review, quality m6). Deduplication and deterministic ordering come
// from the query itself (UNION + ORDER BY).
//
// API-key subjects still hold no grants through this adapter: API-key grant
// storage arrives with P2-004, and until a reader is wired for them the
// empty set keeps evaluation default-deny (AUTH-002) — the fail-closed
// direction.
type RoleExpandedGrantReader struct {
	Grants *domain.GrantStore
}

// NewRoleExpandedGrantReader builds the adapter over the domain grant store
// (which owns the effective-scopes union read). It panics on a nil required
// dependency, which is a programmer error.
func NewRoleExpandedGrantReader(grants *domain.GrantStore) *RoleExpandedGrantReader {
	if grants == nil {
		panic("authz: NewRoleExpandedGrantReader requires a grant store")
	}
	return &RoleExpandedGrantReader{Grants: grants}
}

// ListGrantScopes implements GrantReader. A user with no grants and no
// assignments returns an empty set, never an error.
func (r *RoleExpandedGrantReader) ListGrantScopes(ctx context.Context, applicationID string, subject Subject) ([]string, error) {
	if subject.Kind != SubjectUser {
		// No API-key grant storage exists before P2-004; the empty set is
		// the default-deny answer, never an error that could mask as an
		// infrastructure failure.
		return nil, nil
	}
	scopes, err := r.Grants.ListEffectiveScopesForUser(ctx, applicationID, subject.ID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		out = append(out, string(scope))
	}
	return out, nil
}
