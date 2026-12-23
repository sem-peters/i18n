package structure

import (
	"sort"

	"github.com/sempeters/i18n/internal/authz"
)

// Operation IDs (ADR-0010) for the structure endpoints. The mutation ID names
// the API-008 idempotency scope's operation segment and the canonical payload
// hash. It follows the OpenAPI operationId grammar the API-008 scope enforces
// (^[a-z][A-Za-z0-9]*$ — camelCase, no dots). The IDs are the exact OpenAPI
// operationIds published in api/openapi/v1/openapi.json.
const (
	OperationListApplications    = "listApplications"
	OperationGetApplication      = "getApplication"
	OperationUpdateApplication   = "updateApplication"
	OperationListEnvironments    = "listEnvironments"
	OperationCreateEnvironment   = "createEnvironment"
	OperationGetEnvironment      = "getEnvironment"
	OperationUpdateEnvironment   = "updateEnvironment"
	OperationReorderEnvironments = "reorderEnvironments"
	OperationListLanguages       = "listLanguages"
	OperationAddLanguage         = "addLanguage"
	OperationReorderLanguages    = "reorderLanguages"
	OperationSetSourceLocale     = "setSourceLocale"
	OperationListNamespaces      = "listNamespaces"
	OperationCreateNamespace     = "createNamespace"
	OperationGetNamespace        = "getNamespace"
	OperationUpdateNamespace     = "updateNamespace"
)

// Canonical route templates (the matched OpenAPI route, never a
// client-supplied string) used inside the ADR-0011 payload-hash target and
// published as the public routes. The templates double as the net/http
// ServeMux patterns the HTTP layer mounts (Go 1.22+ method + wildcard
// patterns), so the mounted route and the hashed route can never drift apart.
//
// RouteApplications is the same path string internal/applications publishes
// for application creation; the two packages register DIFFERENT methods on
// it (applications: POST createApplication; structure: GET listApplications),
// so they coexist on one ServeMux without conflict.
const (
	RouteApplications     = "/v1/applications"
	RouteApplication      = "/v1/applications/{applicationSlug}"
	RouteEnvironments     = "/v1/applications/{applicationSlug}/environments"
	RouteEnvironment      = "/v1/applications/{applicationSlug}/environments/{environmentSlug}"
	RouteEnvironmentOrder = "/v1/applications/{applicationSlug}/environment-order"
	RouteLanguages        = "/v1/applications/{applicationSlug}/languages"
	RouteLanguageOrder    = "/v1/applications/{applicationSlug}/language-order"
	RouteSourceLocale     = "/v1/applications/{applicationSlug}/source-locale"
	RouteNamespaces       = "/v1/applications/{applicationSlug}/namespaces"
	RouteNamespace        = "/v1/applications/{applicationSlug}/namespaces/{namespaceSlug}"
)

// Operation is the exported, read-only description of one published structure
// endpoint's contract shape (P2-014): its OpenAPI operationId (which is the
// exact API-008 operation scope segment for mutations), HTTP method, route
// template, the authorization action the AUTH-003 scope matrix requires, and
// whether the operation is a public resource mutation subject to API-008
// idempotency.
//
// This mirrors the internal/translations and internal/applications operation
// registry pattern (ADR-0036): the registry is the single source of truth a
// composition root mounts routes from and contract tests ratify against the
// OpenAPI document.
type Operation struct {
	ID       string
	Method   string
	Route    string
	Action   authz.Action
	Mutation bool
}

// operations is the pinned registry of the published non-DELETE structure
// endpoints. The authorization action column encodes the AUTH-003 scope
// matrix and AUTH-005 separation of powers:
//
//   - namespace and language management -> structure.manage
//     (authz.ActionStructureManage);
//   - application and environment management -> application.manage
//     (authz.ActionApplicationManage).
//
// Reads (Mutation=false) carry the action the read model is documented
// against; the service enforces the any-application-access rule for reads
// rather than a single management action (see the package documentation).
// NO structure DELETE or cascade operation appears here: P7-006 owns approved
// resource DELETE activation, and the addendum pins P2-014 to non-DELETE
// endpoints only.
var operations = []Operation{
	{ID: OperationListApplications, Method: "GET", Route: RouteApplications, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationGetApplication, Method: "GET", Route: RouteApplication, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationUpdateApplication, Method: "PATCH", Route: RouteApplication, Action: authz.ActionApplicationManage, Mutation: true},
	{ID: OperationListEnvironments, Method: "GET", Route: RouteEnvironments, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationCreateEnvironment, Method: "POST", Route: RouteEnvironments, Action: authz.ActionApplicationManage, Mutation: true},
	{ID: OperationGetEnvironment, Method: "GET", Route: RouteEnvironment, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationUpdateEnvironment, Method: "PATCH", Route: RouteEnvironment, Action: authz.ActionApplicationManage, Mutation: true},
	{ID: OperationReorderEnvironments, Method: "PUT", Route: RouteEnvironmentOrder, Action: authz.ActionApplicationManage, Mutation: true},
	{ID: OperationListLanguages, Method: "GET", Route: RouteLanguages, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationAddLanguage, Method: "POST", Route: RouteLanguages, Action: authz.ActionStructureManage, Mutation: true},
	{ID: OperationReorderLanguages, Method: "PUT", Route: RouteLanguageOrder, Action: authz.ActionStructureManage, Mutation: true},
	{ID: OperationSetSourceLocale, Method: "PUT", Route: RouteSourceLocale, Action: authz.ActionStructureManage, Mutation: true},
	{ID: OperationListNamespaces, Method: "GET", Route: RouteNamespaces, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationCreateNamespace, Method: "POST", Route: RouteNamespaces, Action: authz.ActionStructureManage, Mutation: true},
	{ID: OperationGetNamespace, Method: "GET", Route: RouteNamespace, Action: authz.ActionContentRead, Mutation: false},
	{ID: OperationUpdateNamespace, Method: "PATCH", Route: RouteNamespace, Action: authz.ActionStructureManage, Mutation: true},
}

// Operations returns a snapshot of the pinned operation registry for the HTTP
// composition root to mount routes and for contract tests to ratify against
// the OpenAPI document. The returned slice is sorted by operation ID for
// deterministic output and is a copy — mutating the result never affects the
// registry the service hashes into ADR-0011 envelopes.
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
