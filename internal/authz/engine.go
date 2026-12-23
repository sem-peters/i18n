package authz

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// GrantReader is the consumer-owned port over grant storage. It returns the
// subject's raw direct-grant scope strings within one application. P2-002
// wires role-expanded scopes through the same port; P2-004 wires API-key
// grant storage for api-key subjects. Unknown subjects must return an empty
// set, never an error, so evaluation stays default-deny.
type GrantReader interface {
	ListGrantScopes(ctx context.Context, applicationID string, subject Subject) ([]string, error)
}

// InstanceMarkerReader is the consumer-owned port over the P1-005
// instance-administrator marker (users.is_instance_administrator). P1-005
// persists the marker as identity data only; this engine is its first
// enforcement consumer (P2-001). Unknown users must report false, nil.
type InstanceMarkerReader interface {
	IsInstanceAdministrator(ctx context.Context, userID string) (bool, error)
}

// Engine evaluates authorization decisions (AUTH-002, AUTH-003, AUTH-010).
// The zero value is not usable; construct one with NewEngine.
type Engine struct {
	grants  GrantReader
	markers InstanceMarkerReader
	cache   *decisionCache // nil selects read-through evaluation
	now     func() time.Time
}

// EngineOption customizes an Engine.
type EngineOption func(*Engine)

// DefaultCacheTTL is the defensive backstop for cached authorization inputs
// (P2-001 review round 1, F11). Explicit invalidation remains the primary
// correctness mechanism; the TTL bounds how long a missed invalidation can
// leave stale grants or markers in effect (fail-open direction).
const DefaultCacheTTL = 5 * time.Minute

// WithCache enables the decision-input cache. The cache stores grant-scope
// sets per (subject, application) and the instance-administrator marker per
// user — never final decisions — and mutation paths MUST call the
// invalidation methods after changing authorization inputs (AUTH-002). The
// TTL is a defensive backstop only; explicit invalidation remains the
// primary mechanism.
func WithCache() EngineOption {
	return func(e *Engine) {
		e.cache = newDecisionCache(DefaultCacheTTL)
	}
}

// WithCacheTTL enables the decision-input cache with a custom TTL backstop.
// A non-positive TTL selects DefaultCacheTTL.
func WithCacheTTL(ttl time.Duration) EngineOption {
	return func(e *Engine) {
		if ttl <= 0 {
			ttl = DefaultCacheTTL
		}
		e.cache = newDecisionCache(ttl)
	}
}

// WithClock overrides the time source (tests).
func WithClock(now func() time.Time) EngineOption {
	return func(e *Engine) {
		if now != nil {
			e.now = now
		}
	}
}

// NewEngine builds the engine over the grant and marker ports. Both ports
// are required: a nil markers port panics at construction rather than at
// first user-subject evaluation, so a miswired composition root fails fast
// instead of panicking in the request path (P2-001 review round 1, F10).
func NewEngine(grants GrantReader, markers InstanceMarkerReader, options ...EngineOption) *Engine {
	if grants == nil {
		panic("authz: NewEngine requires a grant reader")
	}
	if markers == nil {
		panic("authz: NewEngine requires an instance-marker reader")
	}
	e := &Engine{grants: grants, markers: markers, now: func() time.Time { return time.Now().UTC() }}
	for _, option := range options {
		option(e)
	}
	return e
}

// InvalidateSubject drops every cached input for the subject (all
// applications' grant sets and, for users, the marker). Grant revocation,
// membership change, role change, marker change, and disable paths must call
// this after the mutation commits.
func (e *Engine) InvalidateSubject(subject Subject) {
	if e.cache == nil {
		return
	}
	e.cache.invalidateSubject(subject)
}

// InvalidateApplication drops every cached grant set for the application
// (all subjects). Application deletion and bulk grant changes must call this
// after the mutation commits.
func (e *Engine) InvalidateApplication(applicationID string) {
	if e.cache == nil {
		return
	}
	e.cache.invalidateApplication(applicationID)
}

// InvalidateAll drops every cached input.
func (e *Engine) InvalidateAll() {
	if e.cache == nil {
		return
	}
	e.cache.invalidateAll()
}

// Authorize evaluates one scope-matrix request. Evaluation is default-deny:
// multiple allow grants union, read and write capabilities are independent,
// and any uncovered requirement denies the whole request (AUTH-009 fail
// closed). The instance-administrator marker (P1-005 data, enforced here)
// is the only source of instance-scoped powers and also grants full
// application access for support and recovery (AUTH-010); it applies only to
// user subjects, never to API keys.
//
// Authorize is exactly AuthorizeBatch over a single request; the batch form
// exists so HTTP gate surfaces (P2-005 internal/reqscope) can evaluate N
// resource questions with O(1) input reads — one marker read per distinct
// user subject and one grant-scope read per distinct (subject, application)
// — instead of N read pairs (P2-005 round-1 F4). Evaluation semantics are
// identical per request: same validation, same marker shortcut, same
// default-deny allow-union over the parsed scope set. A single-request batch
// takes a fast path that skips the batch's dedup maps (P2-005 round-2 perf
// minor 4); the decision is computed by the same shared helper
// (decideFromInputs), so the fast path cannot drift from the hoisted loop.
func (e *Engine) Authorize(ctx context.Context, request Request) (Decision, error) {
	decisions, err := e.AuthorizeBatch(ctx, []Request{request})
	if err != nil {
		return Decision{}, err
	}
	return decisions[0], nil
}

// AuthorizeBatch evaluates many requests with hoisted input reads. Requests
// are validated first (any invalid shape fails the whole batch with that
// error — gates map authz.ErrInvalidRequest to a 400), then each distinct
// user subject's instance-administrator marker is read at most once and each
// distinct (subject, application) grant-scope set is read and parsed at most
// once, through the same cached input path Authorize uses. The per-request
// decision is byte-identical to what Authorize would return for that request
// alone: the marker shortcut applies only to user subjects and precedes the
// instance-scope denial, and unparseable stored scopes never match.
func (e *Engine) AuthorizeBatch(ctx context.Context, requests []Request) ([]Decision, error) {
	if len(requests) == 0 {
		return []Decision{}, nil
	}
	// Stage 1: pure shape validation for every request before any read, so a
	// malformed template never partially evaluates.
	required := make([][]CapabilityRequest, len(requests))
	for i, request := range requests {
		capabilities, err := requiredCapabilities(request)
		if err != nil {
			return nil, err
		}
		required[i] = capabilities
	}
	// Single-request fast path (P2-005 round-2 perf minor 4): one request
	// needs no dedup maps — evaluate it directly against one marker read and
	// one scope read instead of allocating the batch's three maps and two
	// slices per call.
	if len(requests) == 1 {
		decision, err := e.evaluateOne(ctx, requests[0], required[0])
		if err != nil {
			return nil, err
		}
		return []Decision{decision}, nil
	}
	// Stage 2: evaluate with hoisted reads.
	decisions := make([]Decision, len(requests))
	markers := make(map[string]bool)
	markerLoaded := make(map[string]bool)
	parsedScopes := make(map[grantCacheKey][]GrantScope)
	for i, request := range requests {
		subject := request.Subject
		administrator := false
		if subject.Kind == SubjectUser {
			if !markerLoaded[subject.ID] {
				marker, err := e.isInstanceAdministrator(ctx, subject.ID)
				if err != nil {
					return nil, err
				}
				markers[subject.ID] = marker
				markerLoaded[subject.ID] = true
			}
			administrator = markers[subject.ID]
		}
		// Grant scopes are read only when the decision can need them: the
		// marker shortcut and the instance-scope denial both decide without
		// a grant read (AUTH-010).
		var parsed []GrantScope
		if !administrator && !request.Instance {
			key := grantCacheKey{subject: subject, applicationID: request.ApplicationID}
			loaded, ok := parsedScopes[key]
			if !ok {
				scopes, err := e.listGrantScopes(ctx, request.ApplicationID, subject)
				if err != nil {
					return nil, err
				}
				loaded = parseGrantScopes(scopes)
				parsedScopes[key] = loaded
			}
			parsed = loaded
		}
		decisions[i] = decideFromInputs(administrator, request.Instance, required[i], parsed)
	}
	return decisions, nil
}

// evaluateOne decides one validated request, reading its inputs directly
// (one marker read for a user subject, one grant-scope read) without the
// batch's dedup maps. It exists for the single-request fast path (P2-005
// round-2 perf minor 4); the decision logic is shared with the hoisted loop
// through decideFromInputs, so both paths answer identically.
func (e *Engine) evaluateOne(ctx context.Context, request Request, required []CapabilityRequest) (Decision, error) {
	administrator := false
	if request.Subject.Kind == SubjectUser {
		marker, err := e.isInstanceAdministrator(ctx, request.Subject.ID)
		if err != nil {
			return Decision{}, err
		}
		administrator = marker
	}
	var parsed []GrantScope
	if !administrator && !request.Instance {
		scopes, err := e.listGrantScopes(ctx, request.ApplicationID, request.Subject)
		if err != nil {
			return Decision{}, err
		}
		parsed = parseGrantScopes(scopes)
	}
	return decideFromInputs(administrator, request.Instance, required, parsed), nil
}

// decideFromInputs computes one validated request's decision from already-
// loaded inputs: the instance-administrator marker shortcut (callers pass
// false for API-key subjects — AUTH-010), the instance-scope denial, and the
// default-deny allow-union over the parsed scope set. Both the hoisted batch
// loop and the single-request fast path decide through this helper so their
// decisions are byte-identical by construction.
func decideFromInputs(administrator, instance bool, required []CapabilityRequest, parsed []GrantScope) Decision {
	// AUTH-010: the instance-administrator marker shortcut, read from
	// current server-side state (cached only as an input with explicit
	// invalidation).
	if administrator {
		return Decision{Allowed: true, Reason: "instance_administrator"}
	}
	// Instance-scoped actions have no capability requirements: without the
	// marker they are denied. Application grants never confer instance
	// powers, so application access administrators are denied here exactly
	// like any other non-administrator.
	if instance {
		return Decision{Allowed: false, Reason: "default_deny"}
	}
	return evaluateRequirements(required, parsed)
}

// HasAnyApplicationAccess reports whether the subject holds ANY authorization
// relationship with the application: the instance-administrator marker (user
// subjects only, AUTH-010) or at least one PARSEABLE grant scope in the
// application. Unparseable stored scopes grant nothing at evaluation, so they
// do not count as access here either (fail closed). API-key subjects resolve
// through the same state-filtering effective-scopes read the engine uses, so
// a revoked, disabled, or expired key reports no access even when grant rows
// survive (P2-004 R2). It exists for the P2-005 anti-enumeration policy: a
// collection gate uses it to answer the fixed 404 for callers with no
// relationship to the application, indistinguishable from a missing
// application, without over-denying namespace-scoped grant holders. It is
// exactly HasAnyApplicationAccessBatch over one application.
func (e *Engine) HasAnyApplicationAccess(ctx context.Context, applicationID string, subject Subject) (bool, error) {
	access, err := e.HasAnyApplicationAccessBatch(ctx, []string{applicationID}, subject)
	if err != nil {
		return false, err
	}
	return access[0], nil
}

// HasAnyApplicationAccessBatch is the batch form of HasAnyApplicationAccess
// for cross-application collection listings (P2-005 round-1 F2c). Like
// AuthorizeBatch it VALIDATES FIRST (P2-005 round-2 quality minor 2): the
// subject and every application ID are checked before any read, so a
// malformed call never partially evaluates — an earlier version validated
// each ID inline after the marker read had already begun. Reads are then
// hoisted and deduplicated: the marker is read at most once per call and
// each DISTINCT application's scope set is read at most once through the
// same cached input path, so duplicate IDs in one call cost one read, not
// one per occurrence (round-2 perf minor 3 — the doc previously overclaimed
// "read at most once" without the dedup map that makes it true). Listing N
// distinct applications therefore costs one marker read plus N inherently
// per-application scope reads (the engine keys grants per application; no
// cross-application read exists).
// Environment- and namespace-scoped grants count as access — an application
// listing must include applications where the caller holds only a scoped
// grant, which an application-scope action decision would wrongly exclude.
func (e *Engine) HasAnyApplicationAccessBatch(ctx context.Context, applicationIDs []string, subject Subject) ([]bool, error) {
	// Stage 1: pure validation before any read (the AuthorizeBatch pattern).
	if err := subject.Validate(); err != nil {
		return nil, err
	}
	for _, applicationID := range applicationIDs {
		if applicationID == "" {
			return nil, fmt.Errorf("%w: application is required", ErrInvalidRequest)
		}
	}
	if len(applicationIDs) == 0 {
		return []bool{}, nil
	}
	// Stage 2: evaluate with hoisted, deduplicated reads.
	access := make([]bool, len(applicationIDs))
	administrator := false
	if subject.Kind == SubjectUser {
		marker, err := e.isInstanceAdministrator(ctx, subject.ID)
		if err != nil {
			return nil, err
		}
		administrator = marker
	}
	anyAccess := make(map[string]bool)
	for i, applicationID := range applicationIDs {
		if administrator {
			access[i] = true
			continue
		}
		result, loaded := anyAccess[applicationID]
		if !loaded {
			scopes, err := e.listGrantScopes(ctx, applicationID, subject)
			if err != nil {
				return nil, err
			}
			for _, raw := range scopes {
				if _, err := ParseGrantScope(raw); err == nil {
					result = true
					break
				}
			}
			anyAccess[applicationID] = result
		}
		access[i] = result
	}
	return access, nil
}

// parseGrantScopes parses stored scope strings, skipping unparseable or
// mis-leveled forms (they never match; evaluation fails closed on legacy
// data rather than erroring).
func parseGrantScopes(scopes []string) []GrantScope {
	parsed := make([]GrantScope, 0, len(scopes))
	for _, raw := range scopes {
		scope, err := ParseGrantScope(raw)
		if err != nil {
			continue
		}
		parsed = append(parsed, scope)
	}
	return parsed
}

// evaluateRequirements decides one validated request against an already-loaded
// parsed scope set: default-deny allow-union with independent capabilities;
// any uncovered requirement denies the whole request (AUTH-009 fail closed).
func evaluateRequirements(required []CapabilityRequest, parsed []GrantScope) Decision {
	decision := Decision{Allowed: true, Reason: "grant_union"}
	for _, requirement := range required {
		covered := false
		for _, scope := range parsed {
			if scope.Covers(requirement.Capability, requirement.Environment, requirement.Namespace) {
				covered = true
				break
			}
		}
		if !covered {
			decision.Allowed = false
			decision.Reason = "default_deny"
			decision.Missing = append(decision.Missing, requirement)
		}
	}
	return decision
}

// isInstanceAdministrator reads the marker through the cache when enabled.
func (e *Engine) isInstanceAdministrator(ctx context.Context, userID string) (bool, error) {
	if e.cache != nil {
		if marker, ok := e.cache.marker(userID, e.now()); ok {
			return marker, nil
		}
	}
	marker, err := e.markers.IsInstanceAdministrator(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("authz: read instance-administrator marker: %w", err)
	}
	if e.cache != nil {
		e.cache.storeMarker(userID, marker, e.now())
	}
	return marker, nil
}

// listGrantScopes reads the subject's grant scopes through the cache when
// enabled.
func (e *Engine) listGrantScopes(ctx context.Context, applicationID string, subject Subject) ([]string, error) {
	if e.cache != nil {
		if scopes, ok := e.cache.lookupGrants(subject, applicationID, e.now()); ok {
			return scopes, nil
		}
	}
	scopes, err := e.grants.ListGrantScopes(ctx, applicationID, subject)
	if err != nil {
		return nil, fmt.Errorf("authz: list grant scopes: %w", err)
	}
	if e.cache != nil {
		e.cache.storeGrants(subject, applicationID, scopes, e.now())
	}
	return scopes, nil
}

// decisionCache stores decision INPUTS (grant-scope sets and the marker),
// never final decisions, so invalidation is exact and evaluation stays pure.
// Each entry carries a stored-at instant; lookups treat entries older than
// the TTL as missing (defensive backstop against missed invalidation —
// P2-001 review round 1, F11). Explicit invalidation remains the primary
// correctness mechanism. The cache does not own a clock; the engine passes
// its configured now to each lookup/store so WithClock ordering against
// WithCache is irrelevant.
//
// Eviction is lazy-only: expired entries are removed on lookup of the same
// key, never by a background sweeper. The tradeoff (P2-001 review round 2,
// quality minor 1): a missed invalidation for a key that is never looked up
// again leaves a stale entry resident until process restart, consuming
// memory proportional to the number of distinct (subject, application) pairs
// ever evaluated. This is bounded in practice by the active-user count on the
// single-node v1 topology (ARC-001) and by the TTL limiting how long any
// entry can influence a decision. A future size-bounded LRU can be added if
// memory profiling shows the lazy-only approach insufficient; the TTL backstop
// already bounds the correctness impact regardless.
type decisionCache struct {
	mu      sync.Mutex
	grants  map[grantCacheKey]grantCacheEntry
	markers map[string]markerCacheEntry
	ttl     time.Duration
}

type grantCacheEntry struct {
	scopes   []string
	storedAt time.Time
}

type markerCacheEntry struct {
	marker   bool
	storedAt time.Time
}

type grantCacheKey struct {
	subject       Subject
	applicationID string
}

func newDecisionCache(ttl time.Duration) *decisionCache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &decisionCache{
		grants:  make(map[grantCacheKey]grantCacheEntry),
		markers: make(map[string]markerCacheEntry),
		ttl:     ttl,
	}
}

func (c *decisionCache) lookupGrants(subject Subject, applicationID string, now time.Time) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := grantCacheKey{subject: subject, applicationID: applicationID}
	entry, ok := c.grants[key]
	if !ok {
		return nil, false
	}
	if now.Sub(entry.storedAt) > c.ttl {
		delete(c.grants, key)
		return nil, false
	}
	return append([]string(nil), entry.scopes...), true
}

func (c *decisionCache) storeGrants(subject Subject, applicationID string, scopes []string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.grants[grantCacheKey{subject: subject, applicationID: applicationID}] = grantCacheEntry{
		scopes:   append([]string(nil), scopes...),
		storedAt: now,
	}
}

func (c *decisionCache) marker(userID string, now time.Time) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.markers[userID]
	if !ok {
		return false, false
	}
	if now.Sub(entry.storedAt) > c.ttl {
		delete(c.markers, userID)
		return false, false
	}
	return entry.marker, true
}

func (c *decisionCache) storeMarker(userID string, marker bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.markers[userID] = markerCacheEntry{marker: marker, storedAt: now}
}

func (c *decisionCache) invalidateSubject(subject Subject) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.grants {
		if key.subject == subject {
			delete(c.grants, key)
		}
	}
	if subject.Kind == SubjectUser {
		delete(c.markers, subject.ID)
	}
}

func (c *decisionCache) invalidateApplication(applicationID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.grants {
		if key.applicationID == applicationID {
			delete(c.grants, key)
		}
	}
}

func (c *decisionCache) invalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.grants = make(map[grantCacheKey]grantCacheEntry)
	c.markers = make(map[string]markerCacheEntry)
}
