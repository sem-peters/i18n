package idempotency

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// TestParseULIDStrict_API008 covers the ADR-0011 section 1 key grammar:
// canonical uppercase Crockford only; lowercase, lookalikes, wrong lengths,
// and overflow are rejected, never normalized.
func TestParseULIDStrict_API008(t *testing.T) {
	t.Parallel()
	valid := "01KDVDNA000000000000000000"
	key, err := ParseULID(valid)
	if err != nil {
		t.Fatalf("ParseULID(%q): %v", valid, err)
	}
	if key.String() != valid {
		t.Errorf("round trip = %q, want %q", key.String(), valid)
	}
	if got := key.Timestamp().UTC().Format(time.RFC3339Nano); got != "2026-01-01T00:00:00Z" {
		t.Errorf("timestamp = %q, want 2026-01-01T00:00:00Z", got)
	}
	for _, invalid := range []string{
		"", "01KDVDNA00000000000000000", "01KDVDNA0000000000000000000",
		"01kvdna000000000000000000",  // lowercase is rejected, not normalized
		"01KDVDNA00000000000000000I", // I lookalike
		"01KDVDNA00000000000000000L", // L lookalike
		"01KDVDNA00000000000000000O", // O lookalike
		"81KDVDNA000000000000000000", // first character above 7 overflows 128 bits
		"01KDVDNA00000000000000000!",
	} {
		if _, err := ParseULID(invalid); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("ParseULID(%q) error = %v, want ErrInvalidKey", invalid, err)
		}
	}
}

// TestPolicyValidate_API008_OPS005 covers the ADR-0019 retention rules:
// positivity, the 400/30-day minima, idempotency >= jobResult (equality
// valid), the single-flight wait range, and NO maximum retention.
func TestPolicyValidate_API008_OPS005(t *testing.T) {
	t.Parallel()
	if err := DefaultPolicy().Validate(); err != nil {
		t.Fatalf("DefaultPolicy: %v", err)
	}
	// Equality is valid.
	equal := DefaultPolicy()
	equal.JobResultRetention = equal.IdempotencyRetention
	if err := equal.Validate(); err != nil {
		t.Errorf("equal retention ordering: %v", err)
	}
	// No maximum: 4,000 days is valid (ADR-0019 section 1).
	long := DefaultPolicy()
	long.IdempotencyRetention = 4000 * 24 * time.Hour
	long.JobResultRetention = 4000 * 24 * time.Hour
	if err := long.Validate(); err != nil {
		t.Errorf("4000-day retention must be valid: %v", err)
	}
	for name, mutate := range map[string]func(*Policy){
		"below idempotency minimum": func(p *Policy) { p.IdempotencyRetention = 399 * 24 * time.Hour },
		"below job minimum":         func(p *Policy) { p.JobResultRetention = 29 * 24 * time.Hour },
		"idempotency below job":     func(p *Policy) { p.JobResultRetention = p.IdempotencyRetention + time.Hour },
		"negative":                  func(p *Policy) { p.IdempotencyRetention = -time.Hour },
	} {
		policy := DefaultPolicy()
		mutate(&policy)
		if err := policy.Validate(); !errors.Is(err, ErrInvalidRetention) {
			t.Errorf("%s: error = %v, want ErrInvalidRetention", name, err)
		}
	}
	// Non-retention policy fields use ErrInvalidPolicy (P2-001 review round
	// 1, UX minor 4): split from ErrInvalidRetention so callers classify
	// retention misconfiguration separately from wait/bound misconfiguration.
	for name, mutate := range map[string]func(*Policy){
		"wait too small":    func(p *Policy) { p.SingleFlightWait = time.Second },
		"wait too large":    func(p *Policy) { p.SingleFlightWait = 121 * time.Second },
		"summary too large": func(p *Policy) { p.MaxSummaryBytes = DefaultMaxSummaryBytes + 1 },
	} {
		policy := DefaultPolicy()
		mutate(&policy)
		if err := policy.Validate(); !errors.Is(err, ErrInvalidPolicy) {
			t.Errorf("%s: error = %v, want ErrInvalidPolicy", name, err)
		}
	}
}

// TestScopeValidate_API008 covers the uniqueness-scope patterns.
func TestScopeValidate_API008(t *testing.T) {
	t.Parallel()
	for _, valid := range []Scope{
		{Subject: "user:01KDVDNA000000000000000001", Operation: "localLogout", ApplicationScope: "instance"},
		{Subject: "api-key:key_01", Operation: "createApiKey", ApplicationScope: "application:acme"},
		{Subject: "user:u_1-2", Operation: "applyExactReplace", ApplicationScope: "application:my-app-2"},
	} {
		if err := valid.Validate(); err != nil {
			t.Errorf("Validate(%+v): %v", valid, err)
		}
	}
	for _, invalid := range []Scope{
		{Subject: "user:", Operation: "localLogout", ApplicationScope: "instance"},
		{Subject: "admin:x", Operation: "localLogout", ApplicationScope: "instance"},
		{Subject: "user:x", Operation: "LocalLogout", ApplicationScope: "instance"},
		{Subject: "user:x", Operation: "localLogout", ApplicationScope: "application:Acme"},
		{Subject: "user:x", Operation: "localLogout", ApplicationScope: "instance "},
	} {
		if err := invalid.Validate(); err == nil {
			t.Errorf("Validate(%+v) = nil, want error", invalid)
		}
	}
}

// hashFixture is the docs/contract/fixtures/idempotency/hash-*.json shape.
type hashFixture struct {
	SchemaVersion int    `json:"schemaVersion"`
	Kind          string `json:"kind"`
	BodyMediaType string `json:"bodyMediaType"`
	Envelope      struct {
		Operation        string `json:"operation"`
		ApplicationScope string `json:"applicationScope"`
		Receipt          string `json:"receipt"`
		Target           struct {
			Method string              `json:"method"`
			Route  string              `json:"route"`
			Path   map[string]string   `json:"path"`
			Query  map[string][]string `json:"query"`
		} `json:"target"`
		Body struct {
			MediaType     string `json:"mediaType"`
			ContentSchema string `json:"contentSchema"`
			SchemaVersion int    `json:"schemaVersion"`
			RecordCount   *int   `json:"recordCount"`
			PayloadSHA256 string `json:"payloadSha256"`
		} `json:"body"`
	} `json:"envelope"`
	ExpectedPayloadHash string `json:"expectedPayloadHash"`
}

// TestHashEnvelopeContractGoldens_API008 pins the production envelope hash
// byte-for-byte against the published contract fixtures, including the
// localLogout no-body vector ADR-0018 section 7 relies on.
func TestHashEnvelopeContractGoldens_API008(t *testing.T) {
	t.Parallel()
	directory := filepath.Join("..", "..", "docs", "contract", "fixtures", "idempotency")
	for _, name := range []string{
		"hash-none-v1.json",
		"hash-json-v1.json",
		"hash-ndjson-v1.json",
		"hash-ordinary-json-v1.json",
	} {
		data, err := os.ReadFile(filepath.Join(directory, name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		var fixture hashFixture
		if err := json.Unmarshal(data, &fixture); err != nil {
			t.Fatalf("decode fixture %s: %v", name, err)
		}
		if fixture.Kind != "idempotency-hash-vector" {
			t.Fatalf("fixture %s kind = %q", name, fixture.Kind)
		}
		t.Run(name, func(t *testing.T) {
			envelope := Envelope{
				Operation:        fixture.Envelope.Operation,
				ApplicationScope: fixture.Envelope.ApplicationScope,
				Receipt:          fixture.Envelope.Receipt,
				Target: Target{
					Method: fixture.Envelope.Target.Method,
					Route:  fixture.Envelope.Target.Route,
					Path:   fixture.Envelope.Target.Path,
					Query:  fixture.Envelope.Target.Query,
				},
				Body: Body{
					MediaType:     fixture.Envelope.Body.MediaType,
					ContentSchema: fixture.Envelope.Body.ContentSchema,
					SchemaVersion: fixture.Envelope.Body.SchemaVersion,
					RecordCount:   fixture.Envelope.Body.RecordCount,
					PayloadSHA256: fixture.Envelope.Body.PayloadSHA256,
				},
			}
			hash, err := HashEnvelope(envelope)
			if err != nil {
				t.Fatalf("HashEnvelope: %v", err)
			}
			if hash != fixture.ExpectedPayloadHash {
				t.Errorf("payload hash = %q, want fixture %q", hash, fixture.ExpectedPayloadHash)
			}
		})
	}
}

// TestHashNoBodyEnvelopeLocalLogout_API008 pins the exact localLogout payload
// hash from the contract fixture (sha256:edbb97e4...).
func TestHashNoBodyEnvelopeLocalLogout_API008(t *testing.T) {
	t.Parallel()
	hash, err := HashNoBodyEnvelope("localLogout", "instance", "POST", "/v1/auth/logout", nil, nil)
	if err != nil {
		t.Fatalf("HashNoBodyEnvelope: %v", err)
	}
	const want = "sha256:edbb97e43617a3d4a313aab13672622ca67344b7826bf24451a41c2e63b7808e"
	if hash != want {
		t.Errorf("localLogout payload hash = %q, want %q", hash, want)
	}
}

// TestHashEnvelopeValidation_API008 covers the envelope validation rules.
func TestHashEnvelopeValidation_API008(t *testing.T) {
	t.Parallel()
	base := Envelope{
		Operation:        "localLogout",
		ApplicationScope: "instance",
		Target:           Target{Method: "POST", Route: "/v1/auth/logout"},
		Body:             NoBody(),
	}
	if _, err := HashEnvelope(base); err != nil {
		t.Fatalf("valid envelope: %v", err)
	}
	for name, mutate := range map[string]func(*Envelope){
		"bad operation":    func(e *Envelope) { e.Operation = "LocalLogout" },
		"bad scope":        func(e *Envelope) { e.ApplicationScope = "application:Acme" },
		"bad method":       func(e *Envelope) { e.Target.Method = "GET" },
		"bad route":        func(e *Envelope) { e.Target.Route = "/v2/auth/logout" },
		"bad receipt":      func(e *Envelope) { e.Receipt = "not-a-receipt" },
		"bad body hash":    func(e *Envelope) { e.Body.PayloadSHA256 = "sha256:XYZ" },
		"none with schema": func(e *Envelope) { e.Body.SchemaVersion = 1 },
		"unknown media":    func(e *Envelope) { e.Body.MediaType = "text/csv" },
	} {
		envelope := base
		mutate(&envelope)
		if _, err := HashEnvelope(envelope); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: error = %v, want ErrInvalidRequest", name, err)
		}
	}
	// Query values are sorted with duplicates retained: two orderings of the
	// same values hash identically, and a different value set differs.
	withQuery := func(values ...string) Envelope {
		envelope := base
		envelope.Target.Query = map[string][]string{"filter": values}
		return envelope
	}
	first, err := HashEnvelope(withQuery("b", "a", "a"))
	if err != nil {
		t.Fatalf("hash query: %v", err)
	}
	second, err := HashEnvelope(withQuery("a", "b", "a"))
	if err != nil {
		t.Fatalf("hash query reordered: %v", err)
	}
	if first != second {
		t.Error("query value order must not change the hash")
	}
	third, err := HashEnvelope(withQuery("a", "b"))
	if err != nil {
		t.Fatalf("hash query dedup: %v", err)
	}
	if first == third {
		t.Error("duplicate query values are retained and must change the hash")
	}
}

// TestNewRequest_API008 covers request validation.
func TestNewRequest_API008(t *testing.T) {
	t.Parallel()
	scope := Scope{Subject: "user:u1", Operation: "localLogout", ApplicationScope: "instance"}
	hash, err := HashNoBodyEnvelope("localLogout", "instance", "POST", "/v1/auth/logout", nil, nil)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if _, err := NewRequest(scope, "01KDVDNA000000000000000000", hash); err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if _, err := NewRequest(scope, "lowercase00000000000000000", hash); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("bad key error = %v, want ErrInvalidKey", err)
	}
	if _, err := NewRequest(scope, "01KDVDNA000000000000000000", "not-a-hash"); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("bad hash error = %v, want ErrInvalidRequest", err)
	}
	var contractErr *Error
	if _, err := NewRequest(scope, "bad", hash); !errors.As(err, &contractErr) || contractErr.Status != 400 || contractErr.Code != "invalid_idempotency_key" {
		t.Errorf("bad key contract error = %v", err)
	}
}

// TestErrorMapping_API008 pins the HTTP mappings of the contract errors.
func TestErrorMapping_API008(t *testing.T) {
	t.Parallel()
	key, err := ParseULID("01KDVDNA000000000000000000")
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	now := key.Timestamp()
	for name, test := range map[string]struct {
		err        error
		wantStatus int
		wantCode   string
	}{
		"expired":  {errExpired(key, now.Add(DefaultIdempotencyRetention)), 410, "idempotency_key_expired"},
		"mismatch": {errPayloadMismatch(), 409, "idempotency_payload_mismatch"},
		"timeout":  {errWaitTimeout(), 503, "idempotency_wait_timeout"},
		"recovery": {errRecoveryRequired(nil), 503, "idempotency_recovery_required"},
		"skew":     {validateFutureSkew(key, now.Add(-MaxULIDFutureSkew-time.Second)), 400, "idempotency_clock_skew"},
	} {
		var contractErr *Error
		if !errors.As(test.err, &contractErr) {
			t.Errorf("%s: not a contract error: %v", name, test.err)
			continue
		}
		if contractErr.Status != test.wantStatus || contractErr.Code != test.wantCode {
			t.Errorf("%s: got %d %s, want %d %s", name, contractErr.Status, contractErr.Code, test.wantStatus, test.wantCode)
		}
	}
	// Exactly 300 seconds of future skew is accepted; one more second is not.
	if err := validateFutureSkew(key, now.Add(-MaxULIDFutureSkew)); err != nil {
		t.Errorf("exact 300s skew must be accepted: %v", err)
	}
	if err := validateFutureSkew(key, now.Add(-MaxULIDFutureSkew-time.Second)); !errors.Is(err, ErrClockSkew) {
		t.Errorf("301s skew error = %v, want ErrClockSkew", err)
	}
	// Past timestamps are not skew.
	if err := validateFutureSkew(key, now.Add(400*24*time.Hour)); err != nil {
		t.Errorf("past timestamp must not be skew: %v", err)
	}
}

// TestCleanupNeverReexecutes_API008 is the pure expiry-precedence rule: the
// expiry instant derives from the ULID timestamp, independent of any record.
func TestExpiryDerivesFromULID_API008(t *testing.T) {
	t.Parallel()
	policy := DefaultPolicy()
	key, err := ParseULID("01KDVDNA000000000000000000")
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	expiry := policy.ExpiryAt(key)
	if got := expiry.UTC().Format(time.RFC3339Nano); got != "2027-02-05T00:00:00Z" {
		t.Errorf("expiry = %q, want 2027-02-05T00:00:00Z", got)
	}
	// The boundary is inclusive: now == expiry is expired.
	if key.Timestamp().Add(policy.IdempotencyRetention).After(expiry) {
		t.Error("expiry instant mismatch")
	}
	if !strings.HasPrefix(errExpired(key, expiry).Error(), "HTTP 410 idempotency_key_expired") {
		t.Error("expiry error must map to 410 idempotency_key_expired")
	}
}

// TestHashCanonicalJSONBody_R2 covers HashCanonicalJSONBody (P2-001 round-2
// MINOR-1): valid CJSONv1 bytes return their prefixed SHA-256; non-canonical
// or malformed bytes are rejected with ErrInvalidRequest.
func TestHashCanonicalJSONBody_R2(t *testing.T) {
	t.Parallel()
	// Valid canonical JSON object.
	valid := []byte(`{"a":1,"b":"x"}`)
	hash, err := HashCanonicalJSONBody(valid)
	if err != nil {
		t.Fatalf("HashCanonicalJSONBody(valid): %v", err)
	}
	if !strings.HasPrefix(hash, "sha256:") || len(hash) != len("sha256:")+64 {
		t.Errorf("hash = %q, want sha256:<64 hex>", hash)
	}
	// Deterministic: same input → same hash.
	hash2, err := HashCanonicalJSONBody(valid)
	if err != nil {
		t.Fatalf("HashCanonicalJSONBody(valid) second call: %v", err)
	}
	if hash != hash2 {
		t.Errorf("hash not deterministic: %q vs %q", hash, hash2)
	}
	// Non-canonical JSON (spaces, unsorted keys) is rejected. Note: JSON
	// arrays ARE valid CJSONv1 (canonical JSON allows any JSON value), so
	// they are not in the rejection list.
	for name, raw := range map[string][]byte{
		"non-canonical spaces": []byte(`{ "a": 1 }`),
		"unsorted keys":        []byte(`{"b":1,"a":2}`),
		"malformed JSON":       []byte(`{"a":`),
		"empty":                []byte(``),
		"trailing newline":     []byte("{\"a\":1}\n"),
	} {
		if _, err := HashCanonicalJSONBody(raw); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: error = %v, want ErrInvalidRequest", name, err)
		}
	}
	// A canonical JSON array is valid CJSONv1 and hashes successfully.
	if _, err := HashCanonicalJSONBody([]byte(`[1,2]`)); err != nil {
		t.Errorf("canonical array should be valid CJSONv1: %v", err)
	}
}

// TestNewStoreNilDBPanics_R3 proves the P2-001 round-2 ux-minor-2 fix
// (round-3 R3-5): NewStore panics at construction on a nil database handle
// (fail fast), rather than panicking later at first use in the request path.
func TestNewStoreNilDBPanics_R3(t *testing.T) {
	t.Parallel()
	defer func() {
		if r := recover(); r == nil {
			t.Error("NewStore(nil, ...) did not panic")
		}
	}()
	NewStore(nil, contract.BackendSQLite, DefaultPolicy())
}
