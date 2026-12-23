package authz

import (
	"context"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// DomainGrantReader adapts the P1-006 domain grant store to the GrantReader
// port for user subjects. Direct user grants are the only grant source until
// P2-002 (roles) and P2-004 (API keys) wire additional readers. API-key
// subjects hold no grants through this adapter: API-key grant storage arrives
// with P2-004, and until a reader is wired for them the empty set keeps
// evaluation default-deny (AUTH-002) — the fail-closed direction.
type DomainGrantReader struct {
	Store *domain.GrantStore
}

// NewDomainGrantReader builds the adapter over the domain grant store.
func NewDomainGrantReader(store *domain.GrantStore) *DomainGrantReader {
	if store == nil {
		panic("authz: NewDomainGrantReader requires a grant store")
	}
	return &DomainGrantReader{Store: store}
}

// ListGrantScopes implements GrantReader.
func (r *DomainGrantReader) ListGrantScopes(ctx context.Context, applicationID string, subject Subject) ([]string, error) {
	if subject.Kind != SubjectUser {
		// No API-key grant storage exists before P2-004; the empty set is
		// the default-deny answer, never an error that could mask as an
		// infrastructure failure.
		return nil, nil
	}
	grants, err := r.Store.ListForUser(ctx, applicationID, subject.ID)
	if err != nil {
		return nil, err
	}
	scopes := make([]string, 0, len(grants))
	for _, grant := range grants {
		scopes = append(scopes, string(grant.Scope))
	}
	return scopes, nil
}

// IdentityMarkerReader adapts the P1-003 user directory to the
// InstanceMarkerReader port, reading the P1-005 instance-administrator marker
// as current identity data. Unknown users report false (fail closed); store
// failures propagate so the HTTP layer maps them to a retryable 5xx rather
// than an authorization deny.
type IdentityMarkerReader struct {
	Users *identity.UserStore
}

// NewIdentityMarkerReader builds the adapter over the user directory.
func NewIdentityMarkerReader(users *identity.UserStore) *IdentityMarkerReader {
	if users == nil {
		panic("authz: NewIdentityMarkerReader requires a user store")
	}
	return &IdentityMarkerReader{Users: users}
}

// IsInstanceAdministrator implements InstanceMarkerReader. It reads only the
// marker column via the user store's dedicated lightweight method, not the
// full user row (P2-001 review round 1, perf m5).
func (r *IdentityMarkerReader) IsInstanceAdministrator(ctx context.Context, userID string) (bool, error) {
	return r.Users.IsInstanceAdministrator(ctx, userID)
}

// IdentityMarkerReaderOn adapts the P1-003 user directory to the
// InstanceMarkerReader port reading through a CALLER-SUPPLIED handle — the
// ambient apply transaction (P4-006 coordinator pin 5, recorded in ADR-0055):
// the in-transaction authorization revalidation of the atomic copy apply must
// read the marker through the same transaction as every other input, never
// through the pool (a pool-backed read inside a write transaction deadlocks
// when the pool is exhausted — the P2-013 round-1 PERF MAJOR-1 rule that
// produced identity.UserStore.ByIDTx). Construct one per transaction with the
// tx as DB; the reader holds no state of its own.
type IdentityMarkerReaderOn struct {
	Users *identity.UserStore
	DB    contract.DBTX
}

// IsInstanceAdministrator implements InstanceMarkerReader through the
// configured handle.
func (r *IdentityMarkerReaderOn) IsInstanceAdministrator(ctx context.Context, userID string) (bool, error) {
	return r.Users.IsInstanceAdministratorTx(ctx, r.DB, userID)
}
