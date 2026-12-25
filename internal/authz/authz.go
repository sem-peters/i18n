// Package authz implements the authorization engine (implementation plan
// P2-001; requirements AUTH-002, AUTH-003, AUTH-010): default-deny scoped
// allows, allow-grant union, independent read/write capabilities, scope
// inheritance, the AUTH-003 scope-matrix action checks, the AUTH-010
// instance-administrator boundary over the P1-005 marker, and decision-cache
// invalidation.
//
// # Scope
//
// The package owns:
//
//   - The scoped grant vocabulary (ADR-0028 section 2) interpreting the
//     opaque application_grants.scope strings P1-006 persists:
//     application-scope capabilities (content.read, ...), environment-scope
//     forms (env:<slug>:<capability>), and namespace-scope forms
//     (ns:<envSlug>:<nsSlug>:<capability>), with the matrix's inheritance
//     rules (environment/application grants include descendants;
//     namespace grants never satisfy whole-environment requirements).
//   - The AUTH-003 action → required-capability mapping, evaluated as
//     default-deny allow-union with independent read/write capabilities.
//   - The AUTH-010 instance-administrator boundary: the P1-005 marker
//     (users.is_instance_administrator) is read through the
//     InstanceMarkerReader port and is the ONLY source of instance-scoped
//     powers; application grants never confer them, and application access
//     administrators (access.manage) receive no installation-wide powers.
//     Instance administrators hold full application access for support and
//     recovery.
//   - An optional decision-input cache (grant-scope sets and the marker —
//     never final decisions) with explicit invalidation entry points that
//     grant/membership/marker mutation paths must call (AUTH-002 cache
//     invalidation). A nil cache reads through on every call.
//
// The package deliberately does NOT implement: named roles or role
// assignments (P2-002), API-key grant storage (P2-004; the Subject kind
// exists and api-key subjects simply hold no grants until P2-004 wires a
// reader), fail-closed HTTP request-scope middleware (P2-005), any public
// endpoint (P2-013/P2-014 consume the engine), or authentication (the
// identity package validates sessions and disabled users BEFORE the engine
// runs, so a disabled user never reaches a cached decision).
//
// # Dependencies
//
// The package depends on the standard library, internal/domain and
// internal/identity through small consumer-owned ports and adapters, and
// internal/storage/contract for the driver-neutral handle. It selects no
// concrete driver (ADR-0002) and runs unchanged on SQLite and PostgreSQL
// (ARC-003). Every dependency (clock, cache) is constructor-injected.
package authz

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors returned by the engine and vocabulary parser.
var (
	// ErrInvalidScope reports a grant scope string outside the ADR-0028
	// vocabulary grammar.
	ErrInvalidScope = errors.New("authz: invalid grant scope")
	// ErrInvalidSubject reports a malformed subject.
	ErrInvalidSubject = errors.New("authz: invalid subject")
	// ErrInvalidRequest reports an action request that is inconsistent with
	// the scope matrix (for example a namespace without an environment).
	ErrInvalidRequest = errors.New("authz: invalid authorization request")
	// ErrUnknownAction reports an action outside the AUTH-003 matrix.
	ErrUnknownAction = errors.New("authz: unknown action")
)

// SubjectKind identifies the authenticated principal kind. The string form
// is exactly the API-008 idempotency subject prefix (ADR-0011 section 1).
type SubjectKind string

const (
	// SubjectUser is an instance-wide user (local or OIDC).
	SubjectUser SubjectKind = "user"
	// SubjectAPIKey is an application-owned API key (P2-004 owns storage).
	SubjectAPIKey SubjectKind = "api-key"
)

// Subject is the authenticated principal. ID is the stable user ID or
// stable key ID — never a password, token, or key secret.
type Subject struct {
	Kind SubjectKind
	ID   string
}

// String returns the API-008 subject form "user:<id>" / "api-key:<id>".
func (s Subject) String() string { return string(s.Kind) + ":" + s.ID }

// Validate checks the subject shape. The ID grammar matches the API-008
// idempotency subject pattern exactly ([A-Za-z0-9_-]{1,128}) so a subject
// validated here is always accepted by idempotency.Scope.Validate — the two
// packages cannot share the regexp without an import cycle (P2-001 review
// round 1, UX minor 7).
func (s Subject) Validate() error {
	switch s.Kind {
	case SubjectUser, SubjectAPIKey:
	default:
		return fmt.Errorf("%w: kind %q", ErrInvalidSubject, s.Kind)
	}
	if s.ID == "" || len(s.ID) > 128 {
		return fmt.Errorf("%w: id", ErrInvalidSubject)
	}
	for _, ch := range s.ID {
		if !('a' <= ch && ch <= 'z') && !('A' <= ch && ch <= 'Z') && !('0' <= ch && ch <= '9') && ch != '_' && ch != '-' {
			return fmt.Errorf("%w: id character %q", ErrInvalidSubject, ch)
		}
	}
	return nil
}

// Capability is one AUTH-003 scope-matrix capability. The application-scope
// constants match the P1-006 domain vocabulary exactly.
type Capability string

const (
	CapabilityContentRead             Capability = "content.read"
	CapabilityContentWrite            Capability = "content.write"
	CapabilityContentAutoTranslate    Capability = "content.auto-translate"
	CapabilityEnvironmentCopy         Capability = "environment.copy"
	CapabilityEnvironmentExactReplace Capability = "environment.exact-replace"
	CapabilityStructureManage         Capability = "structure.manage"
	CapabilityApplicationManage       Capability = "application.manage"
	CapabilityAccessManage            Capability = "access.manage"
	CapabilityAuditRead               Capability = "audit.read"
)

// capabilities is the complete known capability set.
var capabilities = map[Capability]struct{}{
	CapabilityContentRead:             {},
	CapabilityContentWrite:            {},
	CapabilityContentAutoTranslate:    {},
	CapabilityEnvironmentCopy:         {},
	CapabilityEnvironmentExactReplace: {},
	CapabilityStructureManage:         {},
	CapabilityApplicationManage:       {},
	CapabilityAccessManage:            {},
	CapabilityAuditRead:               {},
}

// namespaceCapabilities are the capabilities the matrix permits at the
// smallest scope of one namespace in one environment.
var namespaceCapabilities = map[Capability]struct{}{
	CapabilityContentRead:          {},
	CapabilityContentWrite:         {},
	CapabilityContentAutoTranslate: {},
}

// environmentCapabilities are the capabilities the matrix permits at whole-
// environment scope (the namespace capabilities plus copy and exact
// replace).
var environmentCapabilities = map[Capability]struct{}{
	CapabilityContentRead:             {},
	CapabilityContentWrite:            {},
	CapabilityContentAutoTranslate:    {},
	CapabilityEnvironmentCopy:         {},
	CapabilityEnvironmentExactReplace: {},
}

// GrantScope is one parsed grant scope string: a capability plus its scope
// level. Environment == "" means application scope (covers all descendants);
// Namespace == "" with Environment != "" means whole-environment scope.
type GrantScope struct {
	Capability  Capability
	Environment string
	Namespace   string
}

// slugGrammar matches the ADR-0006 slug grammar without importing the domain
// package's validator: the engine compares slugs opaquely and only needs the
// shape rule to parse scope strings unambiguously.
func validSlug(slug string) bool {
	if len(slug) < 1 || len(slug) > 32 {
		return false
	}
	for _, part := range strings.Split(slug, "-") {
		if part == "" {
			return false
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
				return false
			}
		}
	}
	return true
}

// ParseGrantScope parses one stored grant scope string into the ADR-0028
// vocabulary. Application scope is a bare capability; environment scope is
// env:<slug>:<capability>; namespace scope is ns:<envSlug>:<nsSlug>:<capability>.
// Management capabilities (structure.manage, application.manage,
// access.manage, audit.read) exist only at application scope, and copy /
// exact-replace only at environment or application scope; mis-leveled forms
// are rejected here and grant issuance (P2-002) must reject them too. The
// engine skips unparseable stored scopes when evaluating (fail closed).
func ParseGrantScope(raw string) (GrantScope, error) {
	parts := strings.Split(raw, ":")
	switch len(parts) {
	case 1:
		capability := Capability(parts[0])
		if _, ok := capabilities[capability]; !ok {
			return GrantScope{}, fmt.Errorf("%w: unknown capability %q", ErrInvalidScope, raw)
		}
		return GrantScope{Capability: capability}, nil
	case 3:
		if parts[0] != "env" {
			return GrantScope{}, fmt.Errorf("%w: %q", ErrInvalidScope, raw)
		}
		if !validSlug(parts[1]) {
			return GrantScope{}, fmt.Errorf("%w: environment slug in %q", ErrInvalidScope, raw)
		}
		capability := Capability(parts[2])
		if _, ok := environmentCapabilities[capability]; !ok {
			return GrantScope{}, fmt.Errorf("%w: capability %q not permitted at environment scope", ErrInvalidScope, parts[2])
		}
		return GrantScope{Capability: capability, Environment: parts[1]}, nil
	case 4:
		if parts[0] != "ns" {
			return GrantScope{}, fmt.Errorf("%w: %q", ErrInvalidScope, raw)
		}
		if !validSlug(parts[1]) || !validSlug(parts[2]) {
			return GrantScope{}, fmt.Errorf("%w: slug in %q", ErrInvalidScope, raw)
		}
		capability := Capability(parts[3])
		if _, ok := namespaceCapabilities[capability]; !ok {
			return GrantScope{}, fmt.Errorf("%w: capability %q not permitted at namespace scope", ErrInvalidScope, parts[3])
		}
		return GrantScope{Capability: capability, Environment: parts[1], Namespace: parts[2]}, nil
	default:
		return GrantScope{}, fmt.Errorf("%w: %q", ErrInvalidScope, raw)
	}
}

// Covers reports whether this grant scope satisfies one required capability
// at the requested (environment, namespace) scope, following the AUTH-003
// inheritance rules: application grants include all descendants; environment
// grants include every namespace in the environment; namespace grants cover
// exactly one namespace in one environment and never satisfy a
// whole-environment (namespace == "") or wider requirement.
func (g GrantScope) Covers(capability Capability, environment, namespace string) bool {
	if g.Capability != capability {
		return false
	}
	if g.Environment == "" {
		// Application scope covers every descendant requirement, including
		// application-wide requirements (environment == "").
		return true
	}
	if environment == "" || g.Environment != environment {
		return false
	}
	if g.Namespace == "" {
		// Environment scope covers the whole environment and every
		// namespace within it.
		return true
	}
	// Namespace scope covers exactly its own (environment, namespace) and
	// never a whole-environment requirement.
	return namespace != "" && g.Namespace == namespace
}

// Action is one AUTH-003 scope-matrix action.
type Action string

const (
	// ActionCreateApplication is instance-scoped: instance administrator only.
	ActionCreateApplication Action = "application.create"
	ActionContentRead       Action = "content.read"
	ActionContentWrite      Action = "content.write"
	ActionAutoTranslate     Action = "content.auto-translate"
	ActionDiff              Action = "diff"
	ActionEnvironmentCopy   Action = "environment.copy"
	ActionExactReplace      Action = "environment.exact-replace"
	ActionStructureManage   Action = "structure.manage"
	ActionApplicationManage Action = "application.manage"
	ActionAccessManage      Action = "access.manage"
	ActionAuditRead         Action = "audit.read"
	// ActionOpsMetricsRead is instance-scoped: instance administrator only
	// (P8-006, OPS-003 protected Prometheus metrics).
	ActionOpsMetricsRead Action = "ops.metrics.read"
)

// Request is one authorization question against the scope matrix.
type Request struct {
	Subject Subject
	Action  Action
	// Instance selects an instance-scoped action (create application,
	// installation-wide audit read). ApplicationID must be empty then.
	Instance bool
	// ApplicationID is the target application, required unless Instance.
	ApplicationID string
	// Environment is the primary/target environment slug (content actions,
	// copy/exact-replace target, auto-translate target, diff target). ""
	// means application-wide scope for content reads/writes.
	Environment string
	// Namespace is the namespace slug for content actions; "" means the
	// whole environment (or application, when Environment is "").
	Namespace string
	// SourceEnvironment is the copy/diff source environment slug.
	SourceEnvironment string
	// Namespaces selects the namespace set for auto-translate and diff;
	// empty means the whole environment(s).
	Namespaces []string
}

// CapabilityRequest is one required capability at one resource scope.
type CapabilityRequest struct {
	Capability  Capability
	Environment string
	Namespace   string
}

// Decision is the engine's answer. Reason is machine-readable and non-secret:
// "instance_administrator", "grant_union", or "default_deny".
type Decision struct {
	Allowed bool
	Reason  string
	// Missing lists the uncovered capability requirements on a default-deny
	// decision (empty when allowed).
	Missing []CapabilityRequest
}

// requiredCapabilities maps one matrix action to the complete set of
// capability requirements that must ALL be covered by the grant union
// (ADR-0028 section 3). Instance-scoped actions have no capability
// requirements: they are decided by the instance-administrator marker alone.
func requiredCapabilities(request Request) ([]CapabilityRequest, error) {
	if err := request.Subject.Validate(); err != nil {
		return nil, err
	}
	if request.Instance {
		if request.ApplicationID != "" {
			return nil, fmt.Errorf("%w: instance-scoped action with an application", ErrInvalidRequest)
		}
		switch request.Action {
		case ActionCreateApplication, ActionAuditRead, ActionOpsMetricsRead:
			return nil, nil
		default:
			return nil, fmt.Errorf("%w: action %q is not instance-scoped", ErrInvalidRequest, request.Action)
		}
	}
	if request.ApplicationID == "" {
		return nil, fmt.Errorf("%w: application is required", ErrInvalidRequest)
	}
	if request.Namespace != "" && request.Environment == "" {
		return nil, fmt.Errorf("%w: namespace requires an environment", ErrInvalidRequest)
	}
	switch request.Action {
	case ActionContentRead:
		return []CapabilityRequest{{CapabilityContentRead, request.Environment, request.Namespace}}, nil
	case ActionContentWrite:
		return []CapabilityRequest{{CapabilityContentWrite, request.Environment, request.Namespace}}, nil
	case ActionAutoTranslate:
		if request.Environment == "" {
			return nil, fmt.Errorf("%w: auto-translate requires an environment", ErrInvalidRequest)
		}
		if len(request.Namespaces) == 0 {
			return []CapabilityRequest{
				{CapabilityContentRead, request.Environment, ""},
				{CapabilityContentWrite, request.Environment, ""},
				{CapabilityContentAutoTranslate, request.Environment, ""},
			}, nil
		}
		var required []CapabilityRequest
		for _, namespace := range request.Namespaces {
			required = append(required,
				CapabilityRequest{CapabilityContentRead, request.Environment, namespace},
				CapabilityRequest{CapabilityContentWrite, request.Environment, namespace},
				CapabilityRequest{CapabilityContentAutoTranslate, request.Environment, namespace})
		}
		return required, nil
	case ActionDiff:
		if request.Environment == "" || request.SourceEnvironment == "" {
			return nil, fmt.Errorf("%w: diff requires source and target environments", ErrInvalidRequest)
		}
		if request.SourceEnvironment == request.Environment {
			return nil, fmt.Errorf("%w: diff requires distinct environments", ErrInvalidRequest)
		}
		if len(request.Namespaces) == 0 {
			return []CapabilityRequest{
				{CapabilityContentRead, request.SourceEnvironment, ""},
				{CapabilityContentRead, request.Environment, ""},
			}, nil
		}
		var required []CapabilityRequest
		for _, namespace := range request.Namespaces {
			required = append(required,
				CapabilityRequest{CapabilityContentRead, request.SourceEnvironment, namespace},
				CapabilityRequest{CapabilityContentRead, request.Environment, namespace})
		}
		return required, nil
	case ActionEnvironmentCopy:
		if request.Environment == "" || request.SourceEnvironment == "" {
			return nil, fmt.Errorf("%w: copy requires source and target environments", ErrInvalidRequest)
		}
		if request.SourceEnvironment == request.Environment {
			return nil, fmt.Errorf("%w: copy requires distinct environments", ErrInvalidRequest)
		}
		return []CapabilityRequest{
			{CapabilityContentRead, request.SourceEnvironment, ""},
			{CapabilityContentRead, request.Environment, ""},
			{CapabilityEnvironmentCopy, request.Environment, ""},
		}, nil
	case ActionExactReplace:
		if request.Environment == "" {
			return nil, fmt.Errorf("%w: exact replace requires a target environment", ErrInvalidRequest)
		}
		return []CapabilityRequest{
			{CapabilityContentRead, request.Environment, ""},
			{CapabilityContentWrite, request.Environment, ""},
			{CapabilityEnvironmentExactReplace, request.Environment, ""},
		}, nil
	case ActionStructureManage:
		return []CapabilityRequest{{CapabilityStructureManage, "", ""}}, nil
	case ActionApplicationManage:
		return []CapabilityRequest{{CapabilityApplicationManage, "", ""}}, nil
	case ActionAccessManage:
		return []CapabilityRequest{{CapabilityAccessManage, "", ""}}, nil
	case ActionAuditRead:
		return []CapabilityRequest{{CapabilityAuditRead, "", ""}}, nil
	case ActionCreateApplication:
		return nil, fmt.Errorf("%w: application creation is instance-scoped", ErrInvalidRequest)
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownAction, request.Action)
	}
}

// ValidateRequest checks one request's shape WITHOUT reading any
// authorization inputs: it returns exactly the error Authorize would return
// for a malformed request (ErrInvalidRequest, ErrUnknownAction, or a subject
// validation error) before any grant or marker read. HTTP gates use it to
// answer 400 validation_failed for a malformed template BEFORE any
// authorization pre-check such as the API-key cross-application bind, so a
// malformed template produces the same 400 for every subject kind (P2-005
// round-2 spec M4 — an earlier gate order let the bind fire on an empty
// ApplicationID first and answer 403 to API-key subjects while user subjects
// saw 400). Validation is pure computation over the caller-supplied template,
// so running it before the bind does not weaken the bind invariant: a machine
// credential still never reaches the engine for a foreign application.
func ValidateRequest(request Request) error {
	_, err := requiredCapabilities(request)
	return err
}
