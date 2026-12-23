package applications

import (
	"sort"

	"github.com/sempeters/i18n/internal/authz"
)

// Operation IDs (ADR-0010) for the application endpoints. The mutation ID
// names the API-008 idempotency scope's operation segment and the canonical
// payload hash. It follows the OpenAPI operationId grammar the API-008
// scope enforces (^[a-z][A-Za-z0-9]*$ — camelCase, no dots).
const (
	OperationCreateApplication = "createApplication"
)

// Canonical route templates (the matched OpenAPI route, never a
// client-supplied string) used inside the ADR-0011 payload-hash target and
// published as the public routes. The templates double as the net/http
// ServeMux patterns the HTTP layer mounts (Go 1.22+ method + wildcard
// patterns), so the mounted route and the hashed route can never drift
// apart.
const (
	RouteApplications = "/v1/applications"
)

// Operation is the exported, read-only description of one published
// application endpoint's contract shape (P2-013): its OpenAPI operationId
// (which is the exact API-008 operation scope segment for mutations), HTTP
// method, route template, the authorization action the AUTH-010 boundary
// requires, and whether the operation is a public resource mutation subject
// to API-008 idempotency.
//
// This mirrors the internal/translations operation registry pattern
// (ADR-0036): the registry is the single source of truth a composition root
// mounts routes from and contract tests ratify against the OpenAPI document.
type Operation struct {
	ID       string
	Method   string
	Route    string
	Action   authz.Action
	Mutation bool
}

// operations is the pinned registry of the published application-creation
// endpoint. Application creation is INSTANCE-scoped (AUTH-010, RD-002): the
// application does not exist yet, so no application-scoped grant can
// authorize it — only the instance-administrator marker satisfies
// application.create. The API-008 uniqueness scope therefore uses the
// "instance" application-scope segment.
var operations = []Operation{
	{ID: OperationCreateApplication, Method: "POST", Route: RouteApplications, Action: authz.ActionCreateApplication, Mutation: true},
}

// Operations returns a snapshot of the pinned operation registry for the
// HTTP composition root to mount routes and for contract tests to ratify
// against the OpenAPI document. The returned slice is sorted by operation
// ID for deterministic output and is a copy — mutating the result never
// affects the registry the service hashes into ADR-0011 envelopes.
func Operations() []Operation {
	snapshot := make([]Operation, len(operations))
	copy(snapshot, operations)
	sort.Slice(snapshot, func(i, j int) bool { return snapshot[i].ID < snapshot[j].ID })
	return snapshot
}

// OperationByID returns the registry entry for one operation ID and whether
// it exists.
func OperationByID(id string) (Operation, bool) {
	for _, operation := range operations {
		if operation.ID == id {
			return operation, true
		}
	}
	return Operation{}, false
}
