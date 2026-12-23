package translations

import (
	"sort"

	"github.com/sempeters/i18n/internal/authz"
)

// Operation is the exported, read-only description of one published
// translation endpoint's contract shape (P2-009): its OpenAPI operationId
// (which is the exact API-008 operation scope segment for mutations),
// HTTP method, route template, the authorization action the AUTH-003 scope
// matrix requires, and whether the operation is a public resource mutation
// subject to API-008 idempotency (reads are not).
//
// This mirrors the internal/access operation registry pattern (ADR-0031 §7):
// the registry is the single source of truth a composition root mounts routes
// from and contract tests ratify against the OpenAPI document.
type Operation struct {
	ID       string
	Method   string
	Route    string
	Action   authz.Action
	Mutation bool
}

// operations is the pinned registry of the published translation endpoints.
// Route templates are the exported Route* constants — the same strings the
// mutations hash into the ADR-0011 envelope target and the HTTP layer mounts
// as ServeMux patterns — so the registry, the payload hash, and the mounted
// routes are the same strings by construction and cannot drift.
//
// Authorization shape per AUTH-003: every content read requires content.read
// at the target (environment, namespace) scope; every content write requires
// content.write at that scope, and read is NOT implied by write (a write-only
// caller must never receive value content — the HTTP layer enforces that on
// the conflict-presentation path). The P3-005 bulk upsert spans many
// namespaces in one environment, so it authorizes content.write at every
// distinct namespace the batch touches (the service loops the engine per
// namespace before the idempotency primitive). The P3-001 exports are direct
// reads: the environment export authorizes content.read at whole-environment
// scope and the namespace export at its namespace (AUTH-009 fail-closed).
var operations = []Operation{
	{ID: OperationPutKey, Method: "PUT", Route: RouteKey, Action: authz.ActionContentWrite, Mutation: true},
	{ID: OperationGetKey, Method: "GET", Route: RouteKey, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationDeleteKey, Method: "DELETE", Route: RouteKey, Action: authz.ActionContentWrite, Mutation: true},
	{ID: OperationPutValue, Method: "PUT", Route: RouteKeyValue, Action: authz.ActionContentWrite, Mutation: true},
	{ID: OperationGetValue, Method: "GET", Route: RouteKeyValue, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationDeleteValue, Method: "DELETE", Route: RouteKeyValue, Action: authz.ActionContentWrite, Mutation: true},
	{ID: OperationListCells, Method: "GET", Route: RouteKeys, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationBulkUpsert, Method: "POST", Route: RouteBulkUpsert, Action: authz.ActionContentWrite, Mutation: true},
	{ID: OperationExportEnvironment, Method: "GET", Route: RouteEnvironmentExport, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationExportNamespace, Method: "GET", Route: RouteNamespaceExport, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationExportEnvironmentLocale, Method: "GET", Route: RouteLocaleExport, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationExportNamespaceLocale, Method: "GET", Route: RouteNamespaceLocaleExport, Action: authz.ActionContentRead, Mutation: false},
}

// Operations returns a snapshot of the pinned operation registry for the
// HTTP composition root (P2-009) to mount routes and for contract tests to
// ratify against the OpenAPI document (P2-002 R2, ux minor 2 established this
// exported-registry pattern in internal/access). The returned slice is sorted
// by operation ID for deterministic output and is a copy — mutating the
// result never affects the registry the service hashes into ADR-0011
// envelopes.
func Operations() []Operation {
	snapshot := make([]Operation, len(operations))
	copy(snapshot, operations)
	sort.Slice(snapshot, func(i, j int) bool { return snapshot[i].ID < snapshot[j].ID })
	return snapshot
}

// OperationByID returns the registry entry for one operation ID and whether
// it exists. Composition roots and tests use it to resolve an operation
// without re-deriving the registry.
func OperationByID(id string) (Operation, bool) {
	for _, operation := range operations {
		if operation.ID == id {
			return operation, true
		}
	}
	return Operation{}, false
}
