package access

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// TestOperationRegistry pins the nine access mutations' contract shapes
// (P2-002 review, quality m7 and F2): exact operationIds, HTTP methods,
// route templates, path parameters, and body fields. The registry is the
// proposed contract for P2-014 to ratify into api/openapi/v1/openapi.json;
// this test fails on any drift so the API-008 payload envelopes never
// silently re-pin themselves.
func TestOperationRegistry(t *testing.T) {
	want := map[string]operation{
		OperationCreateRole:            {OperationCreateRole, "POST", "/v1/applications/{applicationSlug}/roles", []string{"slug", "displayName", "template"}},
		OperationDeleteRole:            {OperationDeleteRole, "DELETE", "/v1/applications/{applicationSlug}/roles/{roleSlug}", nil},
		OperationUpdateRoleDisplayName: {OperationUpdateRoleDisplayName, "PATCH", "/v1/applications/{applicationSlug}/roles/{roleSlug}", []string{"displayName"}},
		OperationAddRoleGrant:          {OperationAddRoleGrant, "PUT", "/v1/applications/{applicationSlug}/roles/{roleSlug}/grants/{scope}", nil},
		OperationRemoveRoleGrant:       {OperationRemoveRoleGrant, "DELETE", "/v1/applications/{applicationSlug}/roles/{roleSlug}/grants/{scope}", nil},
		OperationAssignRole:            {OperationAssignRole, "PUT", "/v1/applications/{applicationSlug}/users/{userId}/roles/{roleSlug}", nil},
		OperationUnassignRole:          {OperationUnassignRole, "DELETE", "/v1/applications/{applicationSlug}/users/{userId}/roles/{roleSlug}", nil},
		OperationGrantDirect:           {OperationGrantDirect, "PUT", "/v1/applications/{applicationSlug}/users/{userId}/grants/{scope}", nil},
		OperationRevokeDirect:          {OperationRevokeDirect, "DELETE", "/v1/applications/{applicationSlug}/users/{userId}/grants/{scope}", nil},
	}
	if len(operations) != len(want) {
		t.Fatalf("operations registry has %d entries, want %d", len(operations), len(want))
	}
	placeholderPattern := regexp.MustCompile(`\{([a-z][A-Za-z0-9]*)\}`)
	for id, wantOp := range want {
		got, ok := operations[id]
		if !ok {
			t.Errorf("operation %q missing from registry", id)
			continue
		}
		if got.id != wantOp.id || got.method != wantOp.method || got.route != wantOp.route {
			t.Errorf("operation %q = %+v, want %+v", id, got, wantOp)
		}
		if strings.Join(got.bodyFields, ",") != strings.Join(wantOp.bodyFields, ",") {
			t.Errorf("operation %q bodyFields = %v, want %v", id, got.bodyFields, wantOp.bodyFields)
		}
		// The operationId must satisfy the API-008 scope pattern.
		scope := idempotency.Scope{Subject: "user:u1", Operation: got.id, ApplicationScope: "application:acme"}
		if err := scope.Validate(); err != nil {
			t.Errorf("operation %q fails scope validation: %v", got.id, err)
		}
		// The route must be a /v1/ template.
		if !strings.HasPrefix(got.route, "/v1/") {
			t.Errorf("operation %q route %q is not a /v1/ template", got.id, got.route)
		}
		// Every placeholder must be a valid envelope path-parameter name.
		for _, match := range placeholderPattern.FindAllStringSubmatch(got.route, -1) {
			if !regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`).MatchString(match[1]) {
				t.Errorf("operation %q route placeholder %q is not a valid path-parameter name", got.id, match[1])
			}
		}
		// F2: no DELETE carries a request body.
		if got.method == "DELETE" && len(got.bodyFields) != 0 {
			t.Errorf("DELETE operation %q carries body fields %v; DELETEs must be path-identified with no body", got.id, got.bodyFields)
		}
	}
	// F2: every grant mutation identifies its scope in the path.
	for _, id := range []string{OperationAddRoleGrant, OperationRemoveRoleGrant, OperationGrantDirect, OperationRevokeDirect} {
		if !strings.Contains(operations[id].route, "{scope}") {
			t.Errorf("grant operation %q route %q does not identify the scope in the path", id, operations[id].route)
		}
	}
}

// TestBuildRequestEnforcesBodyShape proves buildRequest rejects a body on a
// no-body operation and an unknown body field (F2 runtime enforcement), that
// a malformed application slug is rejected before the envelope is built
// (F1b), and that every rejection has the single *ValidationError shape
// (F1a).
func TestBuildRequestEnforcesBodyShape(t *testing.T) {
	caller := authz.Subject{Kind: authz.SubjectUser, ID: "admin"}
	key := "01KDYAK3480000000000000001"

	// A DELETE operation given a body is rejected with *ValidationError.
	_, err := buildRequest(caller, operations[OperationDeleteRole], "acme", key,
		map[string]string{"applicationSlug": "acme", "roleSlug": "viewer"},
		map[string]any{"scope": "content.read"})
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("body on DELETE error = %v, want *ValidationError", err)
	}

	// An unknown body field is rejected the same way.
	_, err = buildRequest(caller, operations[OperationUpdateRoleDisplayName], "acme", key,
		map[string]string{"applicationSlug": "acme", "roleSlug": "viewer"},
		map[string]any{"displayName": "X", "bogus": "Y"})
	if !errors.As(err, &validationErr) {
		t.Fatalf("unknown body field error = %v, want *ValidationError", err)
	}

	// A malformed application slug is rejected before the envelope is built
	// (F1b), so it never burns the ULID key via a recorded outcome.
	_, err = buildRequest(caller, operations[OperationDeleteRole], "Invalid_Slug", key,
		map[string]string{"applicationSlug": "Invalid_Slug", "roleSlug": "viewer"}, nil)
	if !errors.As(err, &validationErr) {
		t.Fatalf("malformed application slug error = %v, want *ValidationError", err)
	}

	// A malformed caller subject is rejected with the same single shape.
	_, err = buildRequest(authz.Subject{Kind: authz.SubjectUser, ID: ""}, operations[OperationDeleteRole], "acme", key,
		map[string]string{"applicationSlug": "acme", "roleSlug": "viewer"}, nil)
	if !errors.As(err, &validationErr) {
		t.Fatalf("malformed caller error = %v, want *ValidationError", err)
	}

	// A valid no-body DELETE builds cleanly.
	if _, err := buildRequest(caller, operations[OperationDeleteRole], "acme", key,
		map[string]string{"applicationSlug": "acme", "roleSlug": "viewer"}, nil); err != nil {
		t.Fatalf("valid DELETE buildRequest: %v", err)
	}
	// A valid body-carrying PATCH builds cleanly.
	if _, err := buildRequest(caller, operations[OperationUpdateRoleDisplayName], "acme", key,
		map[string]string{"applicationSlug": "acme", "roleSlug": "viewer"},
		map[string]any{"displayName": "New Name"}); err != nil {
		t.Fatalf("valid PATCH buildRequest: %v", err)
	}
}

// TestBuildRequestCrossChecksPathAgainstRoute proves buildRequest rejects an
// envelope path map whose keys do not exactly match the route template's
// {placeholders} (P2-002 R2, coherence M1): a call site that builds a wrong
// path map is rejected here instead of silently hashing a wrong envelope
// target. Both the length-mismatch and the wrong-name shapes are rejected
// with the single *ValidationError shape.
func TestBuildRequestCrossChecksPathAgainstRoute(t *testing.T) {
	caller := authz.Subject{Kind: authz.SubjectUser, ID: "admin"}
	key := "01KDYAK3480000000000000001"
	var validationErr *ValidationError

	// Missing path key: DeleteRole's route has {applicationSlug, roleSlug}.
	_, err := buildRequest(caller, operations[OperationDeleteRole], "acme", key,
		map[string]string{"applicationSlug": "acme"}, nil)
	if !errors.As(err, &validationErr) {
		t.Fatalf("missing path key error = %v, want *ValidationError", err)
	}

	// Extra path key beyond the route's placeholders.
	_, err = buildRequest(caller, operations[OperationDeleteRole], "acme", key,
		map[string]string{"applicationSlug": "acme", "roleSlug": "viewer", "bogus": "x"}, nil)
	if !errors.As(err, &validationErr) {
		t.Fatalf("extra path key error = %v, want *ValidationError", err)
	}

	// Right key count but a name that is not a route placeholder.
	_, err = buildRequest(caller, operations[OperationDeleteRole], "acme", key,
		map[string]string{"applicationSlug": "acme", "bogus": "viewer"}, nil)
	if !errors.As(err, &validationErr) {
		t.Fatalf("wrong path key name error = %v, want *ValidationError", err)
	}
}

// TestValidationErrorShape pins the single request-shape rejection's message
// format and unwrap behavior (P2-002 R2, tests minor 1: ValidationError.Error
// previously had zero coverage). The message names the causing sentinel so a
// caller can correct the request, and Unwrap exposes the cause for errors.Is.
func TestValidationErrorShape(t *testing.T) {
	cause := domain.ErrInvalidSlug
	err := validationf(cause)
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("validationf error = %T, want *ValidationError", err)
	}
	want := "access: request validation failed: " + cause.Error()
	if validationErr.Error() != want {
		t.Errorf("ValidationError.Error() = %q, want %q", validationErr.Error(), want)
	}
	if !errors.Is(err, cause) {
		t.Errorf("ValidationError does not unwrap to its cause %v", cause)
	}
}

// TestOperationsSnapshot proves the exported Operations() snapshot (P2-002 R2,
// ux minor 2) returns every registered operation sorted by ID and that the
// result is a copy: mutating a returned slice never affects the registry the
// service hashes into ADR-0011 envelopes or a later snapshot.
func TestOperationsSnapshot(t *testing.T) {
	snapshot := Operations()
	if len(snapshot) != len(operations) {
		t.Fatalf("Operations() returned %d entries, want %d", len(snapshot), len(operations))
	}
	// Sorted by operation ID ascending.
	for i := 1; i < len(snapshot); i++ {
		if snapshot[i-1].ID >= snapshot[i].ID {
			t.Errorf("Operations() not sorted by ID: %q before %q", snapshot[i-1].ID, snapshot[i].ID)
		}
	}
	// Each entry mirrors its registry entry.
	for _, op := range snapshot {
		reg, ok := operations[op.ID]
		if !ok {
			t.Errorf("Operations() entry %q not in registry", op.ID)
			continue
		}
		if op.Method != reg.method || op.Route != reg.route || strings.Join(op.BodyFields, ",") != strings.Join(reg.bodyFields, ",") {
			t.Errorf("Operations() entry %q = %+v, want method=%q route=%q bodyFields=%v", op.ID, op, reg.method, reg.route, reg.bodyFields)
		}
	}
	// Copy semantics: mutating a returned slice must not affect the registry
	// or a later snapshot.
	victim := snapshot[0].ID
	snapshot[0].Route = "/mutated"
	snapshot[0].BodyFields = append(snapshot[0].BodyFields, "injected")
	if operations[victim].route == "/mutated" {
		t.Errorf("mutating Operations() result affected the registry for %q", victim)
	}
	fresh := Operations()
	for _, op := range fresh {
		if op.ID == victim && (op.Route == "/mutated" || strings.Contains(strings.Join(op.BodyFields, ","), "injected")) {
			t.Errorf("mutating Operations() result leaked into a later snapshot for %q", victim)
		}
	}
}

// TestAPIKeyOperationRegistry pins the nine P2-004 API-key mutations'
// contract shapes (round-1 coherence minor 2): exact operationIds, HTTP
// methods, route templates, and body fields, so the API-008 payload envelopes
// never silently re-pin themselves. It mirrors TestOperationRegistry for the
// separate apiKeyOperations registry.
func TestAPIKeyOperationRegistry(t *testing.T) {
	want := map[string]operation{
		OperationCreateAPIKey:       {OperationCreateAPIKey, "POST", "/v1/applications/{applicationSlug}/api-keys", []string{"name", "expiresAt"}},
		OperationRotateAPIKey:       {OperationRotateAPIKey, "POST", "/v1/applications/{applicationSlug}/api-keys/{keyId}/rotate", nil},
		OperationDisableAPIKey:      {OperationDisableAPIKey, "POST", "/v1/applications/{applicationSlug}/api-keys/{keyId}/disable", nil},
		OperationEnableAPIKey:       {OperationEnableAPIKey, "POST", "/v1/applications/{applicationSlug}/api-keys/{keyId}/enable", nil},
		OperationRevokeAPIKey:       {OperationRevokeAPIKey, "POST", "/v1/applications/{applicationSlug}/api-keys/{keyId}/revoke", nil},
		OperationAssignAPIKeyRole:   {OperationAssignAPIKeyRole, "PUT", "/v1/applications/{applicationSlug}/api-keys/{keyId}/roles/{roleSlug}", nil},
		OperationUnassignAPIKeyRole: {OperationUnassignAPIKeyRole, "DELETE", "/v1/applications/{applicationSlug}/api-keys/{keyId}/roles/{roleSlug}", nil},
		OperationGrantAPIKeyDirect:  {OperationGrantAPIKeyDirect, "PUT", "/v1/applications/{applicationSlug}/api-keys/{keyId}/grants/{scope}", nil},
		OperationRevokeAPIKeyDirect: {OperationRevokeAPIKeyDirect, "DELETE", "/v1/applications/{applicationSlug}/api-keys/{keyId}/grants/{scope}", nil},
	}
	if len(apiKeyOperations) != len(want) {
		t.Fatalf("apiKeyOperations registry has %d entries, want %d", len(apiKeyOperations), len(want))
	}
	placeholderPattern := regexp.MustCompile(`\{([a-z][A-Za-z0-9]*)\}`)
	for id, wantOp := range want {
		got, ok := apiKeyOperations[id]
		if !ok {
			t.Errorf("operation %q missing from apiKeyOperations registry", id)
			continue
		}
		if got.id != wantOp.id || got.method != wantOp.method || got.route != wantOp.route {
			t.Errorf("operation %q = %+v, want %+v", id, got, wantOp)
		}
		if strings.Join(got.bodyFields, ",") != strings.Join(wantOp.bodyFields, ",") {
			t.Errorf("operation %q bodyFields = %v, want %v", id, got.bodyFields, wantOp.bodyFields)
		}
		// The operationId must satisfy the API-008 scope pattern.
		scope := idempotency.Scope{Subject: "user:u1", Operation: got.id, ApplicationScope: "application:acme"}
		if err := scope.Validate(); err != nil {
			t.Errorf("operation %q fails scope validation: %v", got.id, err)
		}
		if !strings.HasPrefix(got.route, "/v1/") {
			t.Errorf("operation %q route %q is not a /v1/ template", got.id, got.route)
		}
		for _, match := range placeholderPattern.FindAllStringSubmatch(got.route, -1) {
			if !regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`).MatchString(match[1]) {
				t.Errorf("operation %q route placeholder %q is not a valid path-parameter name", got.id, match[1])
			}
		}
		// No DELETE carries a request body.
		if got.method == "DELETE" && len(got.bodyFields) != 0 {
			t.Errorf("DELETE operation %q carries body fields %v; DELETEs must be path-identified with no body", got.id, got.bodyFields)
		}
	}
	// Every key-targeting mutation identifies the key in the path; every
	// grant/role mutation identifies its scope or role in the path.
	for id, op := range apiKeyOperations {
		if id == OperationCreateAPIKey {
			continue // create has no target key yet
		}
		if !strings.Contains(op.route, "{keyId}") {
			t.Errorf("operation %q route %q does not identify the target key in the path", id, op.route)
		}
	}
	for _, id := range []string{OperationGrantAPIKeyDirect, OperationRevokeAPIKeyDirect} {
		if !strings.Contains(apiKeyOperations[id].route, "{scope}") {
			t.Errorf("grant operation %q route %q does not identify the scope in the path", id, apiKeyOperations[id].route)
		}
	}
	for _, id := range []string{OperationAssignAPIKeyRole, OperationUnassignAPIKeyRole} {
		if !strings.Contains(apiKeyOperations[id].route, "{roleSlug}") {
			t.Errorf("role operation %q route %q does not identify the role in the path", id, apiKeyOperations[id].route)
		}
	}
}
