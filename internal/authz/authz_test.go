package authz

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/testutil"
)

// TestParseGrantScope_AUTH003 covers the ADR-0028 scoped grant vocabulary.
func TestParseGrantScope_AUTH003(t *testing.T) {
	t.Parallel()
	for _, valid := range []struct {
		raw  string
		want GrantScope
	}{
		{"content.read", GrantScope{Capability: CapabilityContentRead}},
		{"content.write", GrantScope{Capability: CapabilityContentWrite}},
		{"content.auto-translate", GrantScope{Capability: CapabilityContentAutoTranslate}},
		{"environment.copy", GrantScope{Capability: CapabilityEnvironmentCopy}},
		{"environment.exact-replace", GrantScope{Capability: CapabilityEnvironmentExactReplace}},
		{"structure.manage", GrantScope{Capability: CapabilityStructureManage}},
		{"application.manage", GrantScope{Capability: CapabilityApplicationManage}},
		{"access.manage", GrantScope{Capability: CapabilityAccessManage}},
		{"audit.read", GrantScope{Capability: CapabilityAuditRead}},
		{"env:prod:content.read", GrantScope{Capability: CapabilityContentRead, Environment: "prod"}},
		{"env:staging-2:environment.copy", GrantScope{Capability: CapabilityEnvironmentCopy, Environment: "staging-2"}},
		{"env:prod:environment.exact-replace", GrantScope{Capability: CapabilityEnvironmentExactReplace, Environment: "prod"}},
		{"ns:prod:backend:content.read", GrantScope{Capability: CapabilityContentRead, Environment: "prod", Namespace: "backend"}},
		{"ns:prod:backend:content.write", GrantScope{Capability: CapabilityContentWrite, Environment: "prod", Namespace: "backend"}},
		{"ns:prod:backend:content.auto-translate", GrantScope{Capability: CapabilityContentAutoTranslate, Environment: "prod", Namespace: "backend"}},
	} {
		got, err := ParseGrantScope(valid.raw)
		if err != nil {
			t.Errorf("ParseGrantScope(%q): %v", valid.raw, err)
			continue
		}
		if got != valid.want {
			t.Errorf("ParseGrantScope(%q) = %+v, want %+v", valid.raw, got, valid.want)
		}
	}
	for _, invalid := range []string{
		"", "unknown.capability", "env:prod", "env:prod:content.read:extra",
		"env:Prod:content.read",     // slugs are lowercase
		"env:prod:structure.manage", // management capabilities are application-scope only
		"env:prod:access.manage",    // AUTH-005 separation
		"env:prod:audit.read",
		"ns:prod:backend:environment.copy", // copy is whole-environment scope
		"ns:prod:backend:structure.manage",
		"ns:prod:content.read", // missing namespace segment
		"ns::backend:content.read",
		"ns:prod::content.read",
		"environment:prod:content.read", // unknown prefix
		"content.read:prod",
	} {
		if _, err := ParseGrantScope(invalid); !errors.Is(err, ErrInvalidScope) {
			t.Errorf("ParseGrantScope(%q) error = %v, want ErrInvalidScope", invalid, err)
		}
	}
}

// TestGrantScopeCovers_AUTH003 covers the matrix inheritance rules.
func TestGrantScopeCovers_AUTH003(t *testing.T) {
	t.Parallel()
	appRead := GrantScope{Capability: CapabilityContentRead}
	envRead := GrantScope{Capability: CapabilityContentRead, Environment: "prod"}
	nsRead := GrantScope{Capability: CapabilityContentRead, Environment: "prod", Namespace: "backend"}
	envWrite := GrantScope{Capability: CapabilityContentWrite, Environment: "prod"}

	for name, test := range map[string]struct {
		grant       GrantScope
		capability  Capability
		environment string
		namespace   string
		want        bool
	}{
		"app covers app-wide":       {appRead, CapabilityContentRead, "", "", true},
		"app covers environment":    {appRead, CapabilityContentRead, "prod", "", true},
		"app covers namespace":      {appRead, CapabilityContentRead, "prod", "backend", true},
		"env covers whole env":      {envRead, CapabilityContentRead, "prod", "", true},
		"env covers own namespace":  {envRead, CapabilityContentRead, "prod", "backend", true},
		"env not other env":         {envRead, CapabilityContentRead, "staging", "", false},
		"env not app-wide":          {envRead, CapabilityContentRead, "", "", false},
		"ns covers own namespace":   {nsRead, CapabilityContentRead, "prod", "backend", true},
		"ns not other namespace":    {nsRead, CapabilityContentRead, "prod", "frontend", false},
		"ns not whole environment":  {nsRead, CapabilityContentRead, "prod", "", false},
		"ns not other env":          {nsRead, CapabilityContentRead, "staging", "backend", false},
		"read does not imply write": {envRead, CapabilityContentWrite, "prod", "", false},
		"write does not imply read": {envWrite, CapabilityContentRead, "prod", "", false},
		"capability must match":     {envRead, CapabilityEnvironmentCopy, "prod", "", false},
	} {
		if got := test.grant.Covers(test.capability, test.environment, test.namespace); got != test.want {
			t.Errorf("%s: Covers() = %t, want %t", name, got, test.want)
		}
	}
}

// fakePorts is an in-memory GrantReader + InstanceMarkerReader for pure
// engine tests.
type fakePorts struct {
	grants    map[string][]string // applicationID + "\x00" + subject -> scopes
	markers   map[string]bool
	grantsErr error
}

func (f *fakePorts) ListGrantScopes(_ context.Context, applicationID string, subject Subject) ([]string, error) {
	if f.grantsErr != nil {
		return nil, f.grantsErr
	}
	return f.grants[applicationID+"\x00"+subject.String()], nil
}

func (f *fakePorts) IsInstanceAdministrator(_ context.Context, userID string) (bool, error) {
	return f.markers[userID], nil
}

func (f *fakePorts) setGrants(applicationID string, subject Subject, scopes ...string) {
	if f.grants == nil {
		f.grants = map[string][]string{}
	}
	f.grants[applicationID+"\x00"+subject.String()] = scopes
}

// TestEngineDefaultDeny_AUTH002 proves authorization is default deny: no
// grants, unknown users, and api-key subjects without grants are denied.
func TestEngineDefaultDeny_AUTH002(t *testing.T) {
	t.Parallel()
	ports := &fakePorts{markers: map[string]bool{}}
	engine := NewEngine(ports, ports)
	ctx := context.Background()
	for name, request := range map[string]Request{
		"no grants read":    {Subject: Subject{SubjectUser, "u1"}, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod", Namespace: "backend"},
		"no grants write":   {Subject: Subject{SubjectUser, "u1"}, Action: ActionContentWrite, ApplicationID: "app1", Environment: "prod", Namespace: "backend"},
		"no grants manage":  {Subject: Subject{SubjectUser, "u1"}, Action: ActionAccessManage, ApplicationID: "app1"},
		"api-key no grants": {Subject: Subject{SubjectAPIKey, "k1"}, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod"},
		"instance create":   {Subject: Subject{SubjectUser, "u1"}, Action: ActionCreateApplication, Instance: true},
		"instance audit":    {Subject: Subject{SubjectUser, "u1"}, Action: ActionAuditRead, Instance: true},
	} {
		decision, err := engine.Authorize(ctx, request)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if decision.Allowed || decision.Reason != "default_deny" {
			t.Errorf("%s: decision = %+v, want default_deny", name, decision)
		}
	}
}

// TestEngineGrantUnionAndIndependence_AUTH002 proves multiple allow grants
// union and read/write grants are independent.
func TestEngineGrantUnionAndIndependence_AUTH002(t *testing.T) {
	t.Parallel()
	ports := &fakePorts{markers: map[string]bool{}}
	engine := NewEngine(ports, ports)
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}

	// Read grant alone: read allowed, write denied (independence).
	ports.setGrants("app1", user, "env:prod:content.read")
	read, err := engine.Authorize(ctx, Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod", Namespace: "backend"})
	if err != nil || !read.Allowed {
		t.Errorf("read with read grant: %+v, %v", read, err)
	}
	write, err := engine.Authorize(ctx, Request{Subject: user, Action: ActionContentWrite, ApplicationID: "app1", Environment: "prod", Namespace: "backend"})
	if err != nil || write.Allowed {
		t.Errorf("write with only read grant must deny: %+v, %v", write, err)
	}

	// Union: a namespace write grant plus an environment read grant satisfy a
	// request needing both (auto-translate needs read+write+auto-translate).
	ports.setGrants("app1", user, "env:prod:content.read", "ns:prod:backend:content.write", "ns:prod:backend:content.auto-translate")
	auto, err := engine.Authorize(ctx, Request{Subject: user, Action: ActionAutoTranslate, ApplicationID: "app1", Environment: "prod", Namespaces: []string{"backend"}})
	if err != nil || !auto.Allowed {
		t.Errorf("auto-translate with unioned grants: %+v, %v", auto, err)
	}
	// The same union must NOT satisfy auto-translate on another namespace
	// (fail closed on every selected namespace).
	autoOther, err := engine.Authorize(ctx, Request{Subject: user, Action: ActionAutoTranslate, ApplicationID: "app1", Environment: "prod", Namespaces: []string{"backend", "frontend"}})
	if err != nil || autoOther.Allowed {
		t.Errorf("auto-translate on uncovered namespace must deny: %+v, %v", autoOther, err)
	}
	if len(autoOther.Missing) == 0 {
		t.Error("denied decision must list the missing capabilities")
	}
}

// TestEngineScopeMatrix_AUTH003 exercises every row of the AUTH-003 scope
// matrix: the allowed inheriting scopes and the denied smaller scopes.
func TestEngineScopeMatrix_AUTH003(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}

	type matrixCase struct {
		name    string
		scopes  []string
		request Request
		want    bool
	}
	cases := []matrixCase{
		// Read content: smallest scope one namespace in one environment.
		{"read ns grant allows ns", []string{"ns:prod:backend:content.read"}, Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod", Namespace: "backend"}, true},
		{"read ns grant denies other ns", []string{"ns:prod:backend:content.read"}, Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod", Namespace: "frontend"}, false},
		{"read env grant allows ns (inheritance)", []string{"env:prod:content.read"}, Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod", Namespace: "backend"}, true},
		{"read app grant allows ns (inheritance)", []string{"content.read"}, Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod", Namespace: "backend"}, true},
		{"read env grant denies other env", []string{"env:staging:content.read"}, Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod", Namespace: "backend"}, false},
		// Write/upsert: read is not implied.
		{"write ns grant allows write", []string{"ns:prod:backend:content.write"}, Request{Subject: user, Action: ActionContentWrite, ApplicationID: "app1", Environment: "prod", Namespace: "backend"}, true},
		{"write ns grant denies read", []string{"ns:prod:backend:content.write"}, Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod", Namespace: "backend"}, false},
		{"read app grant denies write", []string{"content.read"}, Request{Subject: user, Action: ActionContentWrite, ApplicationID: "app1", Environment: "prod", Namespace: "backend"}, false},
		// Auto-translate: source read + target write + auto-translate on every selected namespace.
		{"auto-translate full namespace grants", []string{"ns:prod:backend:content.read", "ns:prod:backend:content.write", "ns:prod:backend:content.auto-translate"}, Request{Subject: user, Action: ActionAutoTranslate, ApplicationID: "app1", Environment: "prod", Namespaces: []string{"backend"}}, true},
		{"auto-translate missing auto-translate grant", []string{"ns:prod:backend:content.read", "ns:prod:backend:content.write"}, Request{Subject: user, Action: ActionAutoTranslate, ApplicationID: "app1", Environment: "prod", Namespaces: []string{"backend"}}, false},
		{"auto-translate missing write grant", []string{"ns:prod:backend:content.read", "ns:prod:backend:content.auto-translate"}, Request{Subject: user, Action: ActionAutoTranslate, ApplicationID: "app1", Environment: "prod", Namespaces: []string{"backend"}}, false},
		{"auto-translate app grants cover all namespaces", []string{"content.read", "content.write", "content.auto-translate"}, Request{Subject: user, Action: ActionAutoTranslate, ApplicationID: "app1", Environment: "prod", Namespaces: []string{"backend", "frontend"}}, true},
		// Diff: read on the complete source and target request scope.
		{"diff env read both", []string{"env:staging:content.read", "env:prod:content.read"}, Request{Subject: user, Action: ActionDiff, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "staging"}, true},
		{"diff missing target read", []string{"env:staging:content.read"}, Request{Subject: user, Action: ActionDiff, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "staging"}, false},
		{"diff app read covers both", []string{"content.read"}, Request{Subject: user, Action: ActionDiff, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "staging"}, true},
		{"diff namespace-scoped read insufficient for whole env", []string{"ns:staging:backend:content.read", "ns:prod:backend:content.read"}, Request{Subject: user, Action: ActionDiff, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "staging"}, false},
		{"diff namespace request with ns grants", []string{"ns:staging:backend:content.read", "ns:prod:backend:content.read"}, Request{Subject: user, Action: ActionDiff, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "staging", Namespaces: []string{"backend"}}, true},
		// Copy previous environment: source read + target read + target copy.
		{"copy full grants", []string{"env:staging:content.read", "env:prod:content.read", "env:prod:environment.copy"}, Request{Subject: user, Action: ActionEnvironmentCopy, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "staging"}, true},
		{"copy missing target copy grant", []string{"env:staging:content.read", "env:prod:content.read"}, Request{Subject: user, Action: ActionEnvironmentCopy, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "staging"}, false},
		{"copy missing source read", []string{"env:prod:content.read", "env:prod:environment.copy"}, Request{Subject: user, Action: ActionEnvironmentCopy, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "staging"}, false},
		{"copy app scope includes all environments", []string{"content.read", "environment.copy"}, Request{Subject: user, Action: ActionEnvironmentCopy, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "staging"}, true},
		// Exact replace: target read + target write at environment scope + exact-replace grant.
		{"exact replace full grants", []string{"env:prod:content.read", "env:prod:content.write", "env:prod:environment.exact-replace"}, Request{Subject: user, Action: ActionExactReplace, ApplicationID: "app1", Environment: "prod"}, true},
		{"exact replace missing exact-replace grant", []string{"env:prod:content.read", "env:prod:content.write"}, Request{Subject: user, Action: ActionExactReplace, ApplicationID: "app1", Environment: "prod"}, false},
		{"exact replace namespace grants insufficient (whole environment required)", []string{"ns:prod:backend:content.read", "ns:prod:backend:content.write", "env:prod:environment.exact-replace"}, Request{Subject: user, Action: ActionExactReplace, ApplicationID: "app1", Environment: "prod"}, false},
		{"exact replace app grants", []string{"content.read", "content.write", "environment.exact-replace"}, Request{Subject: user, Action: ActionExactReplace, ApplicationID: "app1", Environment: "prod"}, true},
		// Manage namespaces/languages: separate structure-management grant.
		{"structure manage grant", []string{"structure.manage"}, Request{Subject: user, Action: ActionStructureManage, ApplicationID: "app1"}, true},
		{"structure manage denied to application manager (AUTH-005 separation)", []string{"application.manage"}, Request{Subject: user, Action: ActionStructureManage, ApplicationID: "app1"}, false},
		// Manage application/environments: separate grant.
		{"application manage grant", []string{"application.manage"}, Request{Subject: user, Action: ActionApplicationManage, ApplicationID: "app1"}, true},
		{"application manage denied to structure manager", []string{"structure.manage"}, Request{Subject: user, Action: ActionApplicationManage, ApplicationID: "app1"}, false},
		// Manage members/roles/API keys: separate trusted access-administration grant.
		{"access manage grant", []string{"access.manage"}, Request{Subject: user, Action: ActionAccessManage, ApplicationID: "app1"}, true},
		{"access manage denied to application manager", []string{"application.manage"}, Request{Subject: user, Action: ActionAccessManage, ApplicationID: "app1"}, false},
		// Read audit: application scope.
		{"audit read grant", []string{"audit.read"}, Request{Subject: user, Action: ActionAuditRead, ApplicationID: "app1"}, true},
		{"audit read denied without grant", []string{"content.read"}, Request{Subject: user, Action: ActionAuditRead, ApplicationID: "app1"}, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			ports := &fakePorts{markers: map[string]bool{}}
			ports.setGrants("app1", user, testCase.scopes...)
			engine := NewEngine(ports, ports)
			decision, err := engine.Authorize(ctx, testCase.request)
			if err != nil {
				t.Fatalf("Authorize: %v", err)
			}
			if decision.Allowed != testCase.want {
				t.Errorf("Allowed = %t, want %t (decision %+v)", decision.Allowed, testCase.want, decision)
			}
		})
	}
}

// TestEngineInstanceAdministratorBoundary_AUTH010 proves the AUTH-010
// boundary: the P1-005 marker grants instance powers and full application
// access; application access administrators receive no installation-wide
// powers; API keys never receive the marker shortcut.
func TestEngineInstanceAdministratorBoundary_AUTH010(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	admin := Subject{SubjectUser, "admin1"}
	accessAdmin := Subject{SubjectUser, "access1"}
	plain := Subject{SubjectUser, "plain1"}
	apiKey := Subject{SubjectAPIKey, "key1"}

	ports := &fakePorts{markers: map[string]bool{"admin1": true}}
	// The application access administrator holds access.manage (and every
	// other application grant) but NOT the instance marker.
	ports.setGrants("app1", accessAdmin, "access.manage", "application.manage", "structure.manage", "content.read", "content.write", "audit.read")
	ports.setGrants("app1", apiKey, "access.manage", "content.read")
	engine := NewEngine(ports, ports)

	// Instance administrator: instance powers.
	for name, request := range map[string]Request{
		"admin creates application":  {Subject: admin, Action: ActionCreateApplication, Instance: true},
		"admin reads instance audit": {Subject: admin, Action: ActionAuditRead, Instance: true},
	} {
		decision, err := engine.Authorize(ctx, request)
		if err != nil || !decision.Allowed || decision.Reason != "instance_administrator" {
			t.Errorf("%s: %+v, %v; want instance_administrator allow", name, decision, err)
		}
	}
	// Instance administrator: full application access with ZERO grants.
	decision, err := engine.Authorize(ctx, Request{Subject: admin, Action: ActionAccessManage, ApplicationID: "app1"})
	if err != nil || !decision.Allowed {
		t.Errorf("admin application access: %+v, %v", decision, err)
	}
	decision, err = engine.Authorize(ctx, Request{Subject: admin, Action: ActionContentWrite, ApplicationID: "app1", Environment: "prod", Namespace: "backend"})
	if err != nil || !decision.Allowed {
		t.Errorf("admin content write: %+v, %v", decision, err)
	}

	// Application access administrator: application powers work...
	decision, err = engine.Authorize(ctx, Request{Subject: accessAdmin, Action: ActionAccessManage, ApplicationID: "app1"})
	if err != nil || !decision.Allowed {
		t.Errorf("access admin application access: %+v, %v", decision, err)
	}
	// ...but NO installation-wide powers.
	for name, request := range map[string]Request{
		"access admin cannot create applications": {Subject: accessAdmin, Action: ActionCreateApplication, Instance: true},
		"access admin cannot read instance audit": {Subject: accessAdmin, Action: ActionAuditRead, Instance: true},
	} {
		decision, err := engine.Authorize(ctx, request)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if decision.Allowed {
			t.Errorf("%s: application access administrator gained instance powers: %+v", name, decision)
		}
	}
	// Cross-application isolation: grants in app1 say nothing about app2.
	decision, err = engine.Authorize(ctx, Request{Subject: accessAdmin, Action: ActionAccessManage, ApplicationID: "app2"})
	if err != nil || decision.Allowed {
		t.Errorf("cross-application escalation must deny: %+v, %v", decision, err)
	}
	// API keys never receive the marker shortcut, even with grants.
	decision, err = engine.Authorize(ctx, Request{Subject: apiKey, Action: ActionCreateApplication, Instance: true})
	if err != nil || decision.Allowed {
		t.Errorf("api-key instance escalation must deny: %+v, %v", decision, err)
	}
	// Plain user denied everything instance-scoped.
	decision, err = engine.Authorize(ctx, Request{Subject: plain, Action: ActionCreateApplication, Instance: true})
	if err != nil || decision.Allowed {
		t.Errorf("plain user create application must deny: %+v, %v", decision, err)
	}
}

// TestEngineCacheInvalidation_AUTH002 proves the decision-input cache serves
// repeat decisions and that explicit invalidation makes revocations and
// marker changes take effect immediately.
func TestEngineCacheInvalidation_AUTH002(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}
	ports := &fakePorts{markers: map[string]bool{}}
	ports.setGrants("app1", user, "content.read")
	engine := NewEngine(ports, ports, WithCache())

	request := Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod", Namespace: "backend"}
	decision, err := engine.Authorize(ctx, request)
	if err != nil || !decision.Allowed {
		t.Fatalf("initial decision: %+v, %v", decision, err)
	}
	// Revoke the grant in the underlying store. The cache still serves the
	// prior input until invalidation — which is exactly why mutation paths
	// must invalidate.
	ports.setGrants("app1", user)
	cached, err := engine.Authorize(ctx, request)
	if err != nil || !cached.Allowed {
		t.Fatalf("cached decision before invalidation: %+v, %v", cached, err)
	}
	engine.InvalidateSubject(user)
	revoked, err := engine.Authorize(ctx, request)
	if err != nil || revoked.Allowed {
		t.Errorf("after InvalidateSubject: %+v, %v; want default deny", revoked, err)
	}

	// Marker changes take effect after invalidation too.
	adminRequest := Request{Subject: user, Action: ActionCreateApplication, Instance: true}
	denied, err := engine.Authorize(ctx, adminRequest)
	if err != nil || denied.Allowed {
		t.Fatalf("before marker grant: %+v, %v", denied, err)
	}
	ports.markers["u1"] = true
	stillDenied, err := engine.Authorize(ctx, adminRequest)
	if err != nil || stillDenied.Allowed {
		t.Fatalf("cached marker before invalidation: %+v, %v", stillDenied, err)
	}
	engine.InvalidateSubject(user)
	allowed, err := engine.Authorize(ctx, adminRequest)
	if err != nil || !allowed.Allowed {
		t.Errorf("after marker invalidation: %+v, %v; want allow", allowed, err)
	}

	// InvalidateApplication drops every subject's grants for one application
	// and leaves other applications untouched.
	other := Subject{SubjectUser, "u2"}
	ports.setGrants("app1", other, "content.read")
	ports.setGrants("app2", other, "content.read")
	engine2 := NewEngine(ports, ports, WithCache())
	if _, err := engine2.Authorize(ctx, Request{Subject: other, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod"}); err != nil {
		t.Fatalf("app1 read: %v", err)
	}
	if _, err := engine2.Authorize(ctx, Request{Subject: other, Action: ActionContentRead, ApplicationID: "app2", Environment: "prod"}); err != nil {
		t.Fatalf("app2 read: %v", err)
	}
	ports.setGrants("app1", other)
	engine2.InvalidateApplication("app1")
	deniedApp1, err := engine2.Authorize(ctx, Request{Subject: other, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod"})
	if err != nil || deniedApp1.Allowed {
		t.Errorf("app1 after InvalidateApplication: %+v, %v; want deny", deniedApp1, err)
	}
	allowedApp2, err := engine2.Authorize(ctx, Request{Subject: other, Action: ActionContentRead, ApplicationID: "app2", Environment: "prod"})
	if err != nil || !allowedApp2.Allowed {
		t.Errorf("app2 must be untouched: %+v, %v", allowedApp2, err)
	}
}

// TestEngineUnparseableScopesFailClosed_AUTH002 proves malformed stored
// scopes never match and never crash evaluation.
func TestEngineUnparseableScopesFailClosed_AUTH002(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}
	ports := &fakePorts{markers: map[string]bool{}}
	ports.setGrants("app1", user, "garbage", "env:prod:structure.manage", "content.read")
	engine := NewEngine(ports, ports)
	// The valid content.read grant still works...
	decision, err := engine.Authorize(ctx, Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod"})
	if err != nil || !decision.Allowed {
		t.Errorf("valid grant among malformed scopes: %+v, %v", decision, err)
	}
	// ...and the mis-leveled structure.manage never matches.
	decision, err = engine.Authorize(ctx, Request{Subject: user, Action: ActionStructureManage, ApplicationID: "app1"})
	if err != nil || decision.Allowed {
		t.Errorf("mis-leveled scope must not match: %+v, %v", decision, err)
	}
}

// TestEngineRequestValidation_AUTH003 covers request shape validation.
func TestEngineRequestValidation_AUTH003(t *testing.T) {
	t.Parallel()
	ports := &fakePorts{markers: map[string]bool{}}
	engine := NewEngine(ports, ports)
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}
	for name, request := range map[string]Request{
		"namespace without environment":   {Subject: user, Action: ActionContentRead, ApplicationID: "app1", Namespace: "backend"},
		"missing application":             {Subject: user, Action: ActionContentRead, Environment: "prod"},
		"copy same environment":           {Subject: user, Action: ActionEnvironmentCopy, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "prod"},
		"diff missing source":             {Subject: user, Action: ActionDiff, ApplicationID: "app1", Environment: "prod"},
		"create application not instance": {Subject: user, Action: ActionCreateApplication, ApplicationID: "app1"},
		"unknown action":                  {Subject: user, Action: Action("teleport"), ApplicationID: "app1"},
		"instance with application":       {Subject: user, Action: ActionAuditRead, Instance: true, ApplicationID: "app1"},
	} {
		if _, err := engine.Authorize(ctx, request); err == nil {
			t.Errorf("%s: want validation error", name)
		}
	}
}

// TestNewEngineNilPortPanics_R2 proves the P2-001 round-2 F10 fix: NewEngine
// panics at construction on a nil grant or marker port (fail fast), rather
// than panicking later in the request path on first user-subject evaluation.
func TestNewEngineNilPortPanics_R2(t *testing.T) {
	t.Parallel()
	ports := &fakePorts{markers: map[string]bool{}}
	for name, fn := range map[string]func(){
		"nil grants":  func() { NewEngine(nil, ports) },
		"nil markers": func() { NewEngine(ports, nil) },
		"both nil":    func() { NewEngine(nil, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Error("NewEngine did not panic on nil port")
				}
			}()
			fn()
		})
	}
}

// TestEngineInvalidateAll_R2 proves InvalidateAll drops every cached input
// (grant sets and markers) so the next evaluation re-reads from the ports.
func TestEngineInvalidateAll_R2(t *testing.T) {
	t.Parallel()
	ports := &fakePorts{markers: map[string]bool{"admin1": true}}
	ports.setGrants("app1", Subject{SubjectUser, "u1"}, "content.read")
	engine := NewEngine(ports, ports, WithCache())
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}
	admin := Subject{SubjectUser, "admin1"}

	// Populate the cache.
	if _, err := engine.Authorize(ctx, Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod"}); err != nil {
		t.Fatalf("Authorize (populate grants): %v", err)
	}
	if _, err := engine.Authorize(ctx, Request{Subject: admin, Action: ActionCreateApplication, Instance: true}); err != nil {
		t.Fatalf("Authorize (populate marker): %v", err)
	}

	// Change the underlying ports — the cache still serves stale inputs.
	ports.setGrants("app1", Subject{SubjectUser, "u1"}) // revoke all grants
	ports.markers["admin1"] = false                     // revoke the marker

	// Without invalidation the cache serves the stale allow.
	d, err := engine.Authorize(ctx, Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod"})
	if err != nil {
		t.Fatalf("Authorize (cached): %v", err)
	}
	if !d.Allowed {
		t.Error("cached grant should still allow before invalidation")
	}

	// InvalidateAll drops everything; the next evaluation re-reads the ports.
	engine.InvalidateAll()

	d, err = engine.Authorize(ctx, Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod"})
	if err != nil {
		t.Fatalf("Authorize (after InvalidateAll): %v", err)
	}
	if d.Allowed {
		t.Error("grant should be denied after InvalidateAll (ports changed)")
	}
	d, err = engine.Authorize(ctx, Request{Subject: admin, Action: ActionCreateApplication, Instance: true})
	if err != nil {
		t.Fatalf("Authorize admin (after InvalidateAll): %v", err)
	}
	if d.Allowed {
		t.Error("marker should be denied after InvalidateAll (ports changed)")
	}
}

// TestEngineCacheTTL_R2 proves the P2-001 round-1 F11 TTL backstop: a cached
// entry older than the TTL is treated as missing and re-read from the ports,
// bounding how long a missed invalidation can leave stale inputs in effect.
func TestEngineCacheTTL_R2(t *testing.T) {
	t.Parallel()
	ports := &fakePorts{markers: map[string]bool{}}
	ports.setGrants("app1", Subject{SubjectUser, "u1"}, "content.read")

	clock := testutil.NewManualClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	engine := NewEngine(ports, ports, WithCacheTTL(time.Minute), WithClock(clock.Now))
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}
	req := Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod"}

	// Populate the cache.
	if _, err := engine.Authorize(ctx, req); err != nil {
		t.Fatalf("Authorize (populate): %v", err)
	}

	// Revoke the grant in the ports. Within the TTL the cache still serves
	// the stale allow (explicit invalidation is the primary mechanism).
	ports.setGrants("app1", Subject{SubjectUser, "u1"})
	clock.Advance(30 * time.Second)
	d, err := engine.Authorize(ctx, req)
	if err != nil {
		t.Fatalf("Authorize (within TTL): %v", err)
	}
	if !d.Allowed {
		t.Error("within TTL: cached grant should still allow (TTL not expired)")
	}

	// Beyond the TTL the entry is treated as missing and re-read → deny.
	clock.Advance(31 * time.Second) // total 61s > 60s TTL
	d, err = engine.Authorize(ctx, req)
	if err != nil {
		t.Fatalf("Authorize (beyond TTL): %v", err)
	}
	if d.Allowed {
		t.Error("beyond TTL: stale grant should be re-read and denied")
	}
}
