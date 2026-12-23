package structure

import (
	"errors"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// TestClassifyDomainError pins the domain-sentinel → service-outcome mapping
// that the mutation paths rely on for honest recorded known-failures
// (ADR-0026; the no-content-write invariant documented on fail).
func TestClassifyDomainError(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantKnown  bool
	}{
		{"application not found", domain.ErrApplicationNotFound, 404, CodeApplicationNotFound, true},
		{"environment not found", domain.ErrEnvironmentNotFound, 404, CodeEnvironmentNotFound, true},
		{"namespace not found", domain.ErrNamespaceNotFound, 404, CodeNamespaceNotFound, true},
		{"language not found", domain.ErrLanguageNotFound, 404, CodeLanguageNotFound, true},
		{"duplicate environment", domain.ErrDuplicateEnvironmentSlug, 409, CodeResourceConflict, true},
		{"duplicate namespace", domain.ErrDuplicateNamespaceSlug, 409, CodeResourceConflict, true},
		{"duplicate language", domain.ErrDuplicateLanguage, 409, CodeResourceConflict, true},
		{"duplicate application", domain.ErrDuplicateApplicationSlug, 409, CodeResourceConflict, true},
		{"source language protected", domain.ErrSourceLanguageProtected, 409, CodeSourceLanguageProtected, true},
		{"language not in catalog", domain.ErrLanguageNotInCatalog, 400, CodeLanguageNotInCatalog, true},
		{"locale use catalog entry", domain.ErrLocaleUseCatalogEntry, 400, CodeLocaleUseCatalogEntry, true},
		{"invalid slug", domain.ErrInvalidSlug, 400, CodeInvalidArgument, true},
		{"invalid display name", domain.ErrInvalidDisplayName, 400, CodeInvalidArgument, true},
		{"invalid locale", domain.ErrInvalidLocale, 400, CodeInvalidArgument, true},
		{"invalid descriptor", domain.ErrInvalidDescriptor, 400, CodeInvalidArgument, true},
		{"no languages", domain.ErrNoLanguages, 400, CodeInvalidArgument, true},
		// Infrastructure failures are NEVER recorded (known=false): the
		// transaction rolls back and follows idempotency recovery.
		{"storage unavailable", domain.ErrStorageUnavailable, 503, CodeInternalError, false},
		{"unknown infrastructure", errors.New("driver exploded"), 500, CodeInternalError, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, code, known := classifyDomainError(tc.err)
			if status != tc.wantStatus || code != tc.wantCode || known != tc.wantKnown {
				t.Errorf("classifyDomainError(%v) = (%d, %q, %t), want (%d, %q, %t)",
					tc.err, status, code, known, tc.wantStatus, tc.wantCode, tc.wantKnown)
			}
		})
	}
}

// TestFail pins the fail() branching that TestClassifyDomainError does NOT
// reach (P2-014 round-1 MAJOR-6 M4): fail() must PROPAGATE an infrastructure
// failure as a non-nil error (so the transaction rolls back and follows
// idempotency recovery) and must NOT return a recorded outcome for it, while a
// known domain sentinel becomes a recorded known-failure outcome. A mutant
// that maps ErrStorageUnavailable to a recorded known-failure — whether by
// flipping classifyDomainError's known flag or by making fail() ignore it and
// always record — returns a nil error and a recorded outcome here and fails
// this case. This is the load-bearing no-content-write / never-record-
// infrastructure invariant (ADR-0026 D2, ADR-0011 §4).
func TestFail(t *testing.T) {
	// Infrastructure failure → propagated as a non-nil error, NOT recorded.
	outcome, event, err := fail(domain.ErrStorageUnavailable, "environment", "prod")
	if err == nil {
		t.Errorf("fail(ErrStorageUnavailable) returned nil error — an infrastructure failure must propagate (roll back + idempotency recovery), not be recorded")
	}
	if !errors.Is(err, domain.ErrStorageUnavailable) {
		t.Errorf("fail(ErrStorageUnavailable) error = %v, want the wrapped ErrStorageUnavailable sentinel so the HTTP layer maps 503 database_unavailable", err)
	}
	if outcome.Status != 0 || outcome.Failure != nil || event != nil {
		t.Errorf("fail(ErrStorageUnavailable) returned a recorded outcome (status %d) — infrastructure failures must never be recorded", outcome.Status)
	}

	// Unknown infrastructure failure → also propagated, not recorded.
	if _, _, err := fail(errors.New("driver exploded"), "environment", "prod"); err == nil {
		t.Errorf("fail(unknown infrastructure) returned nil error — must propagate, not be recorded")
	}

	// Known domain sentinel → recorded known-failure outcome (nil error).
	outcome, _, err = fail(domain.ErrDuplicateEnvironmentSlug, "environment", "prod")
	if err != nil {
		t.Errorf("fail(ErrDuplicateEnvironmentSlug) returned error %v — a known domain failure must be recorded", err)
	}
	if outcome.Status != 409 || outcome.Failure == nil {
		t.Errorf("fail(ErrDuplicateEnvironmentSlug) = (status %d, failure %v), want a recorded 409 outcome", outcome.Status, outcome.Failure)
	}
}

// TestBoundResourceID pins the published resourceId maxLength:128 bound: the
// readable form is kept when it fits; longer identities collapse to the compact
// deterministic form that is stable across replays (API-008).
func TestBoundResourceID(t *testing.T) {
	short := "prod"
	if got := boundResourceID("environment", short); got != short {
		t.Errorf("boundResourceID(short) = %q, want %q", got, short)
	}
	long := strings.Repeat("a", 200)
	got := boundResourceID("environment", long)
	if len(got) > maxSummaryResourceIDBytes {
		t.Errorf("boundResourceID(long) length = %d, want <= %d", len(got), maxSummaryResourceIDBytes)
	}
	if !strings.HasPrefix(got, "environment.") {
		t.Errorf("boundResourceID(long) = %q, want the compact <type>.<hash> form", got)
	}
	// Deterministic across calls (replay stability).
	if again := boundResourceID("environment", long); again != got {
		t.Errorf("boundResourceID not deterministic: %q vs %q", got, again)
	}
	// Distinct identities collapse to distinct hashes.
	other := boundResourceID("environment", strings.Repeat("b", 200))
	if other == got {
		t.Error("distinct long identities collapsed to the same compact form")
	}
}

// TestBuildSummary pins the closed summary field set {resourceType, resourceId,
// state} and the omission of resourceId when empty (collection-wide reorders).
func TestBuildSummary(t *testing.T) {
	withID := buildSummary("namespace", "backend", "created")
	text := string(withID)
	for _, want := range []string{`"resourceType":"namespace"`, `"resourceId":"backend"`, `"state":"created"`} {
		if !strings.Contains(text, want) {
			t.Errorf("buildSummary = %s, want it to contain %s", text, want)
		}
	}
	// changeCounts and revisionVector are deliberately omitted (never
	// fabricated for structure mutations).
	if strings.Contains(text, "changeCounts") || strings.Contains(text, "revisionVector") {
		t.Errorf("buildSummary emitted a fabricated changeCounts/revisionVector: %s", text)
	}

	withoutID := buildSummary("environment", "", "reordered")
	if strings.Contains(string(withoutID), "resourceId") {
		t.Errorf("buildSummary with empty resourceID emitted resourceId: %s", withoutID)
	}
}

// TestActorValidate pins the actor subject shape validation.
func TestActorValidate(t *testing.T) {
	if err := (Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: "u1"}}).Validate(); err != nil {
		t.Errorf("valid user actor rejected: %v", err)
	}
	if err := (Actor{Subject: authz.Subject{Kind: authz.SubjectAPIKey, ID: "k1"}}).Validate(); err != nil {
		t.Errorf("valid api-key actor rejected: %v", err)
	}
	if err := (Actor{Subject: authz.Subject{Kind: "bogus", ID: "x"}}).Validate(); err == nil {
		t.Error("invalid subject kind accepted")
	}
}

// TestActorCrossApplication pins the API-key home-application bind.
func TestActorCrossApplication(t *testing.T) {
	user := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: "u1"}}
	if user.crossApplication("any-app") {
		t.Error("user subject reported cross-application")
	}
	key := Actor{Subject: authz.Subject{Kind: authz.SubjectAPIKey, ID: "k1"}, APIKeyApplicationID: "app-a"}
	if key.crossApplication("app-a") {
		t.Error("home application reported cross-application")
	}
	if !key.crossApplication("app-b") {
		t.Error("foreign application not reported cross-application")
	}
}

// TestNewServiceRequiresDependencies pins the fail-fast constructor: every
// nil required dependency is a programmer error surfaced at composition time.
func TestNewServiceRequiresDependencies(t *testing.T) {
	catalog, err := domain.ParseLanguageCatalog([]byte(`{
		"schemaVersion": 1, "kind": "language-catalog", "catalogVersion": "2026-12-21",
		"provider": "google", "model": "nmt", "source": "test",
		"languages": [{"locale": "en", "displayName": "English", "googleTranslateCode": "en"}]
	}`))
	if err != nil {
		t.Fatalf("ParseLanguageCatalog: %v", err)
	}
	_ = catalog
	// A zero Config fails on the first nil dependency.
	if _, err := NewService(Config{}); err == nil {
		t.Error("NewService(zero Config) succeeded, want a nil-dependency error")
	}
}

// TestMapIdempotencyError pins the idempotency primitive failure mapping
// (status and code preserved).
func TestMapIdempotencyError(t *testing.T) {
	idemErr := idempotency.InvalidKeyError(errors.New("bad key"))
	mapped := mapIdempotencyError(idemErr)
	var svcErr *Error
	if !errors.As(mapped, &svcErr) {
		t.Fatalf("mapIdempotencyError did not produce a *Error: %T", mapped)
	}
	if svcErr.Status != 400 {
		t.Errorf("status = %d, want 400", svcErr.Status)
	}
	// A non-idempotency error maps to 500 internal_error.
	generic := mapIdempotencyError(errors.New("boom"))
	if !errors.As(generic, &svcErr) || svcErr.Status != 500 || svcErr.Code != CodeInternalError {
		t.Errorf("generic error mapped to %+v, want 500 internal_error", generic)
	}
}

// TestOperationsRegistry pins the published operation registry: every
// mutation carries an action, and NO structure DELETE operation is registered
// (P7-006 owns approved DELETE activation).
func TestOperationsRegistry(t *testing.T) {
	ops := Operations()
	if len(ops) == 0 {
		t.Fatal("Operations() returned an empty registry")
	}
	for _, op := range ops {
		if op.Method == "DELETE" {
			t.Errorf("operation %q uses DELETE; P2-014 activates non-DELETE endpoints only", op.ID)
		}
		if op.Mutation && op.Action == "" {
			t.Errorf("mutation operation %q carries no authorization action", op.ID)
		}
		if _, ok := OperationByID(op.ID); !ok {
			t.Errorf("OperationByID(%q) not found", op.ID)
		}
	}
	// The registry is a copy: mutating the result never affects it.
	ops[0].ID = "mutated"
	if _, ok := OperationByID("mutated"); ok {
		t.Error("mutating the Operations() snapshot affected the registry")
	}
}
