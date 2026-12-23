package authz

import (
	"context"

	"github.com/sempeters/i18n/internal/domain"
)

// SubjectGrantReader is the P2-004 GrantReader (AUTH-004, AUTH-008): it
// returns the subject's effective grant scopes for BOTH user subjects and
// API-key subjects behind the single GrantReader port the engine consumes,
// dispatching on the subject kind.
//
//   - User subjects resolve through GrantStore.ListEffectiveScopesForUser:
//     direct grants unioned with role-expanded scopes (the P2-002 read).
//   - API-key subjects resolve through
//     APIKeyStore.ListEffectiveScopesForAPIKey: API-key direct grants unioned
//     with role-expanded scopes over the shared role tables (the P2-004
//     read). Roles are application-owned and assignable to both users and API
//     keys, so a role grant and an identical direct grant are
//     indistinguishable at evaluation time for either subject kind.
//
// Lifecycle enforcement (AUTH-008, P2-004 round-1 F1) lives in the DOMAIN
// read, not here: ListEffectiveScopesForAPIKey joins the key row in the same
// statement and returns an EMPTY set for a revoked, disabled, or expired key.
// The engine is therefore revocation-aware — after a mutation path invalidates
// the subject's cached inputs, re-derivation returns no scopes and the engine
// denies — rather than relying solely on pre-authentication. This reader
// deliberately adds no second state check, keeping one source of truth.
//
// The engine's allow-union, inheritance, and default-deny semantics are
// unchanged — role-derived scopes are interpreted by exactly the same
// ParseGrantScope/Covers path as direct scopes. Each union is computed in ONE
// SQL statement (ADR-0031 §6), so a concurrent mutation cannot tear it.
//
// Unknown subject kinds return an empty set, never an error, so evaluation
// stays default-deny (AUTH-002) — the fail-closed direction. The P2-002
// RoleExpandedGrantReader remains the user-only adapter its tests pin; this
// reader is the unified adapter a composition root wires once API-key
// subjects exist.
type SubjectGrantReader struct {
	Grants  *domain.GrantStore
	APIKeys *domain.APIKeyStore
}

// NewSubjectGrantReader builds the unified reader over the domain grant store
// (user subjects) and the domain API-key store (API-key subjects). It panics
// on a nil required dependency, which is a programmer error.
func NewSubjectGrantReader(grants *domain.GrantStore, apiKeys *domain.APIKeyStore) *SubjectGrantReader {
	if grants == nil {
		panic("authz: NewSubjectGrantReader requires a grant store")
	}
	if apiKeys == nil {
		panic("authz: NewSubjectGrantReader requires an API-key store")
	}
	return &SubjectGrantReader{Grants: grants, APIKeys: apiKeys}
}

// ListGrantScopes implements GrantReader. A subject with no grants and no
// assignments returns an empty set, never an error.
func (r *SubjectGrantReader) ListGrantScopes(ctx context.Context, applicationID string, subject Subject) ([]string, error) {
	switch subject.Kind {
	case SubjectUser:
		scopes, err := r.Grants.ListEffectiveScopesForUser(ctx, applicationID, subject.ID)
		if err != nil {
			return nil, err
		}
		return scopeStrings(scopes), nil
	case SubjectAPIKey:
		scopes, err := r.APIKeys.ListEffectiveScopesForAPIKey(ctx, applicationID, subject.ID)
		if err != nil {
			return nil, err
		}
		return scopeStrings(scopes), nil
	default:
		return nil, nil
	}
}

// scopeStrings converts domain scopes to the engine's raw string form.
func scopeStrings(scopes []domain.Scope) []string {
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		out = append(out, string(scope))
	}
	return out
}
