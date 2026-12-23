package authz

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// countingPorts is a GrantReader + InstanceMarkerReader that counts reads so
// tests can pin the hoisting, dedup, and validate-first guarantees of the
// batch engine methods (P2-005 round-2 quality minor 3 / coherence minor 3:
// AuthorizeBatch and HasAnyApplicationAccessBatch shipped without direct
// unit tests).
type countingPorts struct {
	grants      map[string][]string // applicationID + "\x00" + subject -> scopes
	markers     map[string]bool
	grantReads  int
	markerReads int
	grantsErr   error
	markersErr  error
}

func (c *countingPorts) ListGrantScopes(_ context.Context, applicationID string, subject Subject) ([]string, error) {
	c.grantReads++
	if c.grantsErr != nil {
		return nil, c.grantsErr
	}
	return c.grants[applicationID+"\x00"+subject.String()], nil
}

func (c *countingPorts) IsInstanceAdministrator(_ context.Context, userID string) (bool, error) {
	c.markerReads++
	if c.markersErr != nil {
		return false, c.markersErr
	}
	return c.markers[userID], nil
}

func (c *countingPorts) setGrants(applicationID string, subject Subject, scopes ...string) {
	if c.grants == nil {
		c.grants = map[string][]string{}
	}
	c.grants[applicationID+"\x00"+subject.String()] = scopes
}

// TestEngineAuthorizeBatchHoistsReads pins the O(1)-reads guarantee and its
// dedup boundaries: one marker read per DISTINCT user subject, one
// grant-scope read per DISTINCT (subject, application) pair, and no grant
// read at all when the marker shortcut or the instance-scope denial decides
// the request (P2-005 round-1 F4, round-2 quality minor 3).
func TestEngineAuthorizeBatchHoistsReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}
	other := Subject{SubjectUser, "u2"}
	key := Subject{SubjectAPIKey, "k1"}

	t.Run("N requests over one (subject, application) cost 1 + 1 reads", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{}}
		ports.setGrants("app1", user, "ns:prod:backend:content.read")
		engine := NewEngine(ports, ports)
		requests := make([]Request, 50)
		for i := range requests {
			requests[i] = Request{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod", Namespace: "backend"}
		}
		decisions, err := engine.AuthorizeBatch(ctx, requests)
		if err != nil {
			t.Fatalf("AuthorizeBatch: %v", err)
		}
		if len(decisions) != 50 {
			t.Fatalf("decisions = %d, want 50", len(decisions))
		}
		for i, decision := range decisions {
			if !decision.Allowed {
				t.Errorf("decision %d = %+v, want allow", i, decision)
			}
		}
		if ports.grantReads != 1 || ports.markerReads != 1 {
			t.Fatalf("reads = %d grants + %d markers for 50 same-scope requests, want 1 + 1", ports.grantReads, ports.markerReads)
		}
	})

	t.Run("distinct subjects and applications read once each", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{}}
		ports.setGrants("app1", user, "content.read")
		ports.setGrants("app2", user, "content.read")
		ports.setGrants("app1", other, "content.read")
		engine := NewEngine(ports, ports)
		decisions, err := engine.AuthorizeBatch(ctx, []Request{
			{Subject: user, Action: ActionContentRead, ApplicationID: "app1"},
			{Subject: user, Action: ActionContentRead, ApplicationID: "app2"},
			{Subject: user, Action: ActionContentRead, ApplicationID: "app1"}, // duplicate pair: no new read
			{Subject: other, Action: ActionContentRead, ApplicationID: "app1"},
			{Subject: key, Action: ActionContentRead, ApplicationID: "app1"}, // api-key: no marker read
		})
		if err != nil {
			t.Fatalf("AuthorizeBatch: %v", err)
		}
		for i, decision := range decisions[:4] {
			if !decision.Allowed {
				t.Errorf("decision %d = %+v, want allow", i, decision)
			}
		}
		if decisions[4].Allowed {
			t.Error("api-key decision = allow with no grants, want default deny")
		}
		// 2 distinct users -> 2 marker reads (the api-key subject reads no
		// marker); 4 distinct (subject, application) pairs -> 4 grant reads
		// (the duplicate user/app1 request adds none).
		if ports.markerReads != 2 {
			t.Errorf("marker reads = %d, want 2 (one per distinct user subject)", ports.markerReads)
		}
		if ports.grantReads != 4 {
			t.Errorf("grant reads = %d, want 4 (user/app1, user/app2, other/app1, key/app1)", ports.grantReads)
		}
	})

	t.Run("administrator marker shortcut skips grant reads", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{"u1": true}}
		engine := NewEngine(ports, ports)
		decisions, err := engine.AuthorizeBatch(ctx, []Request{
			{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod"},
			{Subject: user, Action: ActionCreateApplication, Instance: true},
		})
		if err != nil {
			t.Fatalf("AuthorizeBatch: %v", err)
		}
		for i, decision := range decisions {
			if !decision.Allowed || decision.Reason != "instance_administrator" {
				t.Errorf("decision %d = %+v, want instance_administrator allow", i, decision)
			}
		}
		if ports.grantReads != 0 {
			t.Errorf("grant reads = %d for an administrator, want 0", ports.grantReads)
		}
	})

	t.Run("instance-scope denial skips grant reads", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{}}
		engine := NewEngine(ports, ports)
		decisions, err := engine.AuthorizeBatch(ctx, []Request{
			{Subject: user, Action: ActionAuditRead, Instance: true},
		})
		if err != nil {
			t.Fatalf("AuthorizeBatch: %v", err)
		}
		if decisions[0].Allowed || decisions[0].Reason != "default_deny" {
			t.Errorf("instance decision = %+v, want default_deny", decisions[0])
		}
		if ports.grantReads != 0 {
			t.Errorf("grant reads = %d for an instance-scoped denial, want 0", ports.grantReads)
		}
	})
}

// TestEngineAuthorizeBatchValidatesFirst pins the validate-first stage: any
// invalid shape fails the WHOLE batch before a single read, so a malformed
// template never partially evaluates (the same guarantee
// HasAnyApplicationAccessBatch gained in round-2 quality minor 2).
func TestEngineAuthorizeBatchValidatesFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}
	ports := &countingPorts{markers: map[string]bool{}}
	ports.setGrants("app1", user, "content.read")
	engine := NewEngine(ports, ports)
	_, err := engine.AuthorizeBatch(ctx, []Request{
		{Subject: user, Action: ActionContentRead, ApplicationID: "app1"},
		{Subject: user, Action: ActionDiff, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "prod"}, // invalid
		{Subject: user, Action: ActionContentRead, ApplicationID: "app1"},
	})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("AuthorizeBatch error = %v, want ErrInvalidRequest", err)
	}
	if ports.grantReads != 0 || ports.markerReads != 0 {
		t.Fatalf("reads = %d grants + %d markers on a validation failure, want 0 + 0 (validate-first)",
			ports.grantReads, ports.markerReads)
	}
}

// TestEngineAuthorizeBatchMatchesAuthorize pins per-request equivalence
// across all three evaluation paths: the single-request fast path
// (Authorize -> AuthorizeBatch of one), the hoisted multi-request loop, and
// repeated Authorize calls must answer byte-identical decisions (P2-005
// round-2 perf minor 4 — the fast path shares decideFromInputs with the
// hoisted loop, and this test proves it cannot drift).
func TestEngineAuthorizeBatchMatchesAuthorize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}
	admin := Subject{SubjectUser, "admin1"}
	key := Subject{SubjectAPIKey, "k1"}
	ports := &countingPorts{markers: map[string]bool{"admin1": true}}
	ports.setGrants("app1", user, "env:prod:content.read", "ns:prod:backend:content.write")
	ports.setGrants("app1", key, "content.read")
	engine := NewEngine(ports, ports)

	requests := []Request{
		{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod", Namespace: "backend"},
		{Subject: user, Action: ActionContentWrite, ApplicationID: "app1", Environment: "prod", Namespace: "backend"},
		{Subject: user, Action: ActionContentRead, ApplicationID: "app1", Environment: "staging"},
		{Subject: user, Action: ActionDiff, ApplicationID: "app1", Environment: "prod", SourceEnvironment: "staging"},
		{Subject: user, Action: ActionAuditRead, Instance: true},
		{Subject: admin, Action: ActionCreateApplication, Instance: true},
		{Subject: admin, Action: ActionContentRead, ApplicationID: "app1"},
		{Subject: key, Action: ActionContentRead, ApplicationID: "app1", Environment: "prod"},
		{Subject: key, Action: ActionContentWrite, ApplicationID: "app1", Environment: "prod"},
		{Subject: key, Action: ActionAuditRead, Instance: true},
	}

	batch, err := engine.AuthorizeBatch(ctx, requests)
	if err != nil {
		t.Fatalf("AuthorizeBatch: %v", err)
	}
	for i, request := range requests {
		single, err := engine.Authorize(ctx, request)
		if err != nil {
			t.Fatalf("Authorize(%d): %v", i, err)
		}
		if !reflect.DeepEqual(single, batch[i]) {
			t.Errorf("request %d: Authorize = %+v but batch position = %+v; paths diverged", i, single, batch[i])
		}
		// The single-element batch (fast path) must match too.
		fast, err := engine.AuthorizeBatch(ctx, []Request{request})
		if err != nil {
			t.Fatalf("AuthorizeBatch single (%d): %v", i, err)
		}
		if !reflect.DeepEqual(fast[0], batch[i]) {
			t.Errorf("request %d: fast path = %+v but hoisted loop = %+v; paths diverged", i, fast[0], batch[i])
		}
	}
}

// TestEngineHasAnyApplicationAccessBatch pins the batch any-access read:
// validate-first (round-2 quality minor 2), per-distinct-application dedup
// (round-2 perf minor 3), unparseable-only grant sets counting as NO access
// (fail closed), the administrator marker shortcut, and API-key subjects
// never triggering a marker read.
func TestEngineHasAnyApplicationAccessBatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}
	key := Subject{SubjectAPIKey, "k1"}

	t.Run("dedup: duplicate application IDs cost one read", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{}}
		ports.setGrants("app1", user, "env:prod:content.read")
		engine := NewEngine(ports, ports)
		access, err := engine.HasAnyApplicationAccessBatch(ctx, []string{"app1", "app1", "app2", "app1"}, user)
		if err != nil {
			t.Fatalf("HasAnyApplicationAccessBatch: %v", err)
		}
		want := []bool{true, true, false, true}
		if !reflect.DeepEqual(access, want) {
			t.Fatalf("access = %v, want %v", access, want)
		}
		if ports.grantReads != 2 {
			t.Errorf("grant reads = %d for [app1 app1 app2 app1], want 2 (one per distinct application)", ports.grantReads)
		}
		if ports.markerReads != 1 {
			t.Errorf("marker reads = %d, want 1", ports.markerReads)
		}
	})

	t.Run("validate-first: an empty application ID fails before any read", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{}}
		ports.setGrants("app1", user, "content.read")
		engine := NewEngine(ports, ports)
		_, err := engine.HasAnyApplicationAccessBatch(ctx, []string{"app1", ""}, user)
		if !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("error = %v, want ErrInvalidRequest", err)
		}
		if ports.grantReads != 0 || ports.markerReads != 0 {
			t.Fatalf("reads = %d grants + %d markers on a validation failure, want 0 + 0 (validate-first)",
				ports.grantReads, ports.markerReads)
		}
	})

	t.Run("validate-first: a malformed subject fails before any read", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{}}
		engine := NewEngine(ports, ports)
		_, err := engine.HasAnyApplicationAccessBatch(ctx, []string{"app1"}, Subject{Kind: "forged", ID: "u1"})
		if !errors.Is(err, ErrInvalidSubject) {
			t.Fatalf("error = %v, want ErrInvalidSubject", err)
		}
		if ports.grantReads != 0 || ports.markerReads != 0 {
			t.Fatalf("reads = %d grants + %d markers on a subject validation failure, want 0 + 0", ports.grantReads, ports.markerReads)
		}
	})

	t.Run("unparseable-only grant sets count as no access (fail closed)", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{}}
		ports.setGrants("app1", user, "not-a-scope", "env:Prod:content.read", "")
		engine := NewEngine(ports, ports)
		access, err := engine.HasAnyApplicationAccessBatch(ctx, []string{"app1"}, user)
		if err != nil {
			t.Fatalf("HasAnyApplicationAccessBatch: %v", err)
		}
		if access[0] {
			t.Error("access = true for an unparseable-only grant set, want false (fail closed)")
		}
	})

	t.Run("environment- and namespace-scoped grants count as access", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{}}
		ports.setGrants("app1", user, "ns:prod:backend:content.read")
		ports.setGrants("app2", user, "env:prod:content.read")
		engine := NewEngine(ports, ports)
		access, err := engine.HasAnyApplicationAccessBatch(ctx, []string{"app1", "app2", "app3"}, user)
		if err != nil {
			t.Fatalf("HasAnyApplicationAccessBatch: %v", err)
		}
		want := []bool{true, true, false}
		if !reflect.DeepEqual(access, want) {
			t.Fatalf("access = %v, want %v (scoped grants must count)", access, want)
		}
	})

	t.Run("administrator marker satisfies every candidate without grant reads", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{"u1": true}}
		engine := NewEngine(ports, ports)
		access, err := engine.HasAnyApplicationAccessBatch(ctx, []string{"app1", "app2"}, user)
		if err != nil {
			t.Fatalf("HasAnyApplicationAccessBatch: %v", err)
		}
		if !reflect.DeepEqual(access, []bool{true, true}) {
			t.Fatalf("access = %v, want [true true] for an administrator", access)
		}
		if ports.grantReads != 0 {
			t.Errorf("grant reads = %d for an administrator, want 0", ports.grantReads)
		}
	})

	t.Run("api-key subjects never trigger a marker read", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{"k1": true}} // must be ignored for keys
		ports.setGrants("app1", key, "content.read")
		engine := NewEngine(ports, ports)
		access, err := engine.HasAnyApplicationAccessBatch(ctx, []string{"app1", "app2"}, key)
		if err != nil {
			t.Fatalf("HasAnyApplicationAccessBatch: %v", err)
		}
		if !reflect.DeepEqual(access, []bool{true, false}) {
			t.Fatalf("access = %v, want [true false]", access)
		}
		if ports.markerReads != 0 {
			t.Errorf("marker reads = %d for an api-key subject, want 0 (AUTH-010: markers apply to users only)", ports.markerReads)
		}
	})

	t.Run("empty input reads nothing", func(t *testing.T) {
		ports := &countingPorts{markers: map[string]bool{}}
		engine := NewEngine(ports, ports)
		access, err := engine.HasAnyApplicationAccessBatch(ctx, nil, user)
		if err != nil {
			t.Fatalf("HasAnyApplicationAccessBatch: %v", err)
		}
		if len(access) != 0 {
			t.Fatalf("access = %v, want empty", access)
		}
		if ports.grantReads != 0 || ports.markerReads != 0 {
			t.Errorf("reads = %d grants + %d markers for empty input, want 0 + 0", ports.grantReads, ports.markerReads)
		}
	})
}

// TestEngineHasAnyApplicationAccessMatchesBatch pins that the single-app form
// is exactly the batch form over one application (same read path, same
// answer), for both user and API-key subjects.
func TestEngineHasAnyApplicationAccessMatchesBatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	user := Subject{SubjectUser, "u1"}
	key := Subject{SubjectAPIKey, "k1"}
	ports := &countingPorts{markers: map[string]bool{}}
	ports.setGrants("app1", user, "env:prod:content.read")
	ports.setGrants("app1", key, "content.read")
	engine := NewEngine(ports, ports)
	for _, subject := range []Subject{user, key} {
		single, err := engine.HasAnyApplicationAccess(ctx, "app1", subject)
		if err != nil {
			t.Fatalf("HasAnyApplicationAccess(%s): %v", subject.Kind, err)
		}
		batch, err := engine.HasAnyApplicationAccessBatch(ctx, []string{"app1"}, subject)
		if err != nil {
			t.Fatalf("HasAnyApplicationAccessBatch(%s): %v", subject.Kind, err)
		}
		if single != batch[0] {
			t.Errorf("%s: single = %t but batch = %t", subject.Kind, single, batch[0])
		}
		if !single {
			t.Errorf("%s: access = false with a parseable grant, want true", subject.Kind)
		}
	}
}
