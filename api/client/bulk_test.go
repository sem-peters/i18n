package client

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// bulk_test.go pins the P3-007 public client bulk workflow methods
// (api/client/bulk.go). R3 review: the round-1/round-2 implementation had
// zero unit tests; these pin the client-side validation and wire-level
// behavior so mutation testing proves the fixes survive reversion.
//
// Covered behaviors:
//   - Export format validation (locale-json rejected on canonical routes)
//   - 256 MiB export response bound (maxExportResponseBytes)
//   - Empty-body check on BulkUpsert
//   - Content-type validation on BulkUpsert
//   - ULID validation on BulkUpsert
//   - Accept header negotiation per format
//   - Export path construction
//   - Revision-vector header capture
//   - BuildUpsertJSONDocument shape (including set-missing null cells)

const testULID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

// R3-2: export format validation — locale-json is rejected on the canonical
// export routes (it is served only by the dedicated per-locale routes).
func TestExportEnvironmentRejectsLocaleJSONFormat(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler must not be reached for an invalid format")
	}), "token")
	_, err := c.ExportEnvironment(context.Background(), "app", "env", ExportFormatLocaleJSON)
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Code != CodeLocalInvalidArgument {
		t.Errorf("code = %q, want %q", clientErr.Code, CodeLocalInvalidArgument)
	}
	if got := clientErr.ExitCode(); got != ExitUsage {
		t.Errorf("exit code = %d, want %d", got, ExitUsage)
	}
}

func TestExportNamespaceRejectsLocaleJSONFormat(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler must not be reached for an invalid format")
	}), "token")
	_, err := c.ExportNamespace(context.Background(), "app", "env", "ns", ExportFormatLocaleJSON)
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Code != CodeLocalInvalidArgument {
		t.Errorf("code = %q, want %q", clientErr.Code, CodeLocalInvalidArgument)
	}
}

func TestExportEnvironmentRejectsUnknownFormat(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler must not be reached for an invalid format")
	}), "token")
	_, err := c.ExportEnvironment(context.Background(), "app", "env", ExportFormat("bogus"))
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Code != CodeLocalInvalidArgument {
		t.Errorf("code = %q, want %q", clientErr.Code, CodeLocalInvalidArgument)
	}
}

// R3-2: Accept header negotiation — canonical-json and canonical-ndjson map
// to their respective versioned media types.
func TestExportAcceptHeaderNegotiation(t *testing.T) {
	cases := []struct {
		format     ExportFormat
		wantAccept string
	}{
		{ExportFormatCanonicalJSON, "application/vnd.i18n.canonical+json; schema=1"},
		{ExportFormatCanonicalNDJSON, "application/vnd.i18n.canonical+ndjson; schema=1"},
	}
	for _, tc := range cases {
		t.Run(string(tc.format), func(t *testing.T) {
			var gotAccept string
			c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAccept = r.Header.Get("Accept")
				w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{}`))
			}), "token")
			if _, err := c.ExportEnvironment(context.Background(), "app", "env", tc.format); err != nil {
				t.Fatalf("ExportEnvironment: %v", err)
			}
			if gotAccept != tc.wantAccept {
				t.Errorf("Accept = %q, want %q", gotAccept, tc.wantAccept)
			}
		})
	}
}

// R3-2: export path construction for all four export methods.
func TestExportPathConstruction(t *testing.T) {
	cases := []struct {
		name     string
		call     func(c *Client) error
		wantPath string
	}{
		{
			name: "environment",
			call: func(c *Client) error {
				_, err := c.ExportEnvironment(context.Background(), "my-app", "prod", ExportFormatCanonicalJSON)
				return err
			},
			wantPath: "/v1/applications/my-app/environments/prod/export",
		},
		{
			name: "namespace",
			call: func(c *Client) error {
				_, err := c.ExportNamespace(context.Background(), "my-app", "prod", "checkout", ExportFormatCanonicalJSON)
				return err
			},
			wantPath: "/v1/applications/my-app/environments/prod/namespaces/checkout/export",
		},
		{
			name: "locale",
			call: func(c *Client) error {
				_, err := c.ExportLocale(context.Background(), "my-app", "prod", "de")
				return err
			},
			wantPath: "/v1/applications/my-app/environments/prod/locales/de/export",
		},
		{
			name: "namespace-locale",
			call: func(c *Client) error {
				_, err := c.ExportNamespaceLocale(context.Background(), "my-app", "prod", "checkout", "de")
				return err
			},
			wantPath: "/v1/applications/my-app/environments/prod/namespaces/checkout/locales/de/export",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{}`))
			}), "token")
			if err := tc.call(c); err != nil {
				t.Fatalf("call: %v", err)
			}
			if gotPath != tc.wantPath {
				t.Errorf("path = %q, want %q", gotPath, tc.wantPath)
			}
		})
	}
}

// R3-2: revision-vector headers are captured into ExportResult.
func TestExportCapturesRevisionVectorHeaders(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
		w.Header().Set("Content-Revision", "42")
		w.Header().Set("Structure-Revision", "7")
		w.Header().Set("Export-Structure-Hash", "hash-xyz")
		w.Header().Set("ETag", `"v1-abc123"`)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"kind":"snapshot"}`))
	}), "token")
	result, err := c.ExportEnvironment(context.Background(), "app", "env", ExportFormatCanonicalJSON)
	if err != nil {
		t.Fatalf("ExportEnvironment: %v", err)
	}
	if result.ContentRevision != "42" {
		t.Errorf("ContentRevision = %q, want 42", result.ContentRevision)
	}
	if result.StructureRevision != "7" {
		t.Errorf("StructureRevision = %q, want 7", result.StructureRevision)
	}
	if result.ExportStructureHash != "hash-xyz" {
		t.Errorf("ExportStructureHash = %q, want hash-xyz", result.ExportStructureHash)
	}
	if result.ETag != `"v1-abc123"` {
		t.Errorf("ETag = %q, want \"v1-abc123\"", result.ETag)
	}
	if string(result.Body) != `{"kind":"snapshot"}` {
		t.Errorf("Body = %q", result.Body)
	}
}

// R3-2: a non-200 export response is decoded through the standard error
// envelope.
func TestExportErrorEnvelopeDecoded(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.i18n.error+json; schema=1")
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":403,"code":"permission_denied","message":"denied","requestId":"req-1","retryable":false,"details":[]}}`))
	}), "token")
	_, err := c.ExportEnvironment(context.Background(), "app", "env", ExportFormatCanonicalJSON)
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Status != 403 || clientErr.Code != CodePermissionDenied {
		t.Errorf("err = status %d code %q, want 403 permission_denied", clientErr.Status, clientErr.Code)
	}
	if got := clientErr.ExitCode(); got != ExitPermissionDenied {
		t.Errorf("exit code = %d, want %d", got, ExitPermissionDenied)
	}
}

// R3-2: the 256 MiB export bound constant aligns with the published snapshot
// file limit (round-2 ux fix: the round-1 code used the 32 MiB
// maxResponseBytes bound, rejecting legitimate large snapshots).
func TestMaxExportResponseBytesAlignsWithSnapshotLimit(t *testing.T) {
	// internal/snapshotfile.DefaultMaxFileBytes is 256 MiB; the export read
	// bound must be at least that large.
	if maxExportResponseBytes < 256<<20 {
		t.Errorf("maxExportResponseBytes = %d, want >= %d (256 MiB snapshot limit)", maxExportResponseBytes, 256<<20)
	}
	// And it must be strictly larger than the single-resource read bound.
	if maxExportResponseBytes <= maxResponseBytes {
		t.Errorf("maxExportResponseBytes = %d, want > maxResponseBytes %d", maxExportResponseBytes, maxResponseBytes)
	}
}

// R3-2: BulkUpsert rejects an empty body client-side.
func TestBulkUpsertRejectsEmptyBody(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler must not be reached for an empty body")
	}), "token")
	_, _, err := c.BulkUpsert(context.Background(), "app", "env", nil, CanonicalJSONMediaType, BulkUpsertOptions{})
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Code != CodeLocalInvalidArgument {
		t.Errorf("code = %q, want %q", clientErr.Code, CodeLocalInvalidArgument)
	}
	if got := clientErr.ExitCode(); got != ExitUsage {
		t.Errorf("exit code = %d, want %d", got, ExitUsage)
	}
}

// R3-2: BulkUpsert rejects a non-canonical content type client-side.
func TestBulkUpsertRejectsNonCanonicalContentType(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler must not be reached for an invalid content type")
	}), "token")
	for _, contentType := range []string{"application/json", "text/plain", "application/vnd.i18n.canonical+json"} {
		_, _, err := c.BulkUpsert(context.Background(), "app", "env", []byte(`{}`), contentType, BulkUpsertOptions{})
		var clientErr *Error
		if !errors.As(err, &clientErr) {
			t.Fatalf("contentType %q: err = %v, want *Error", contentType, err)
		}
		if clientErr.Code != CodeLocalInvalidArgument {
			t.Errorf("contentType %q: code = %q, want %q", contentType, clientErr.Code, CodeLocalInvalidArgument)
		}
	}
}

// R3-2: BulkUpsert validates a caller-supplied ULID client-side.
func TestBulkUpsertValidatesCallerULID(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler must not be reached for an invalid ULID")
	}), "token")
	_, _, err := c.BulkUpsert(context.Background(), "app", "env", []byte(`{}`), CanonicalJSONMediaType, BulkUpsertOptions{IdempotencyKey: "lowercase-invalid"})
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Code != CodeLocalInvalidArgument {
		t.Errorf("code = %q, want %q", clientErr.Code, CodeLocalInvalidArgument)
	}
	if got := clientErr.ExitCode(); got != ExitUsage {
		t.Errorf("exit code = %d, want %d", got, ExitUsage)
	}
}

// R3-2: BulkUpsert sends the canonical Content-Type, Accept, and
// Idempotency-Key headers, and classifies the mutation-result response.
func TestBulkUpsertSendsCorrectHeaders(t *testing.T) {
	var gotContentType, gotAccept, gotIdemKey, gotMethod, gotPath string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentType = r.Header.Get("Content-Type")
		gotAccept = r.Header.Get("Accept")
		gotIdemKey = r.Header.Get("Idempotency-Key")
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
		w.Header().Set("Idempotency-Replayed", "false")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"mutation-result","operation":"bulkUpsert","result":{"resourceType":"environment"},"idempotency":{"idempotencyKey":"` + testULID + `","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`))
	}), "token")

	result, replayed, err := c.BulkUpsert(context.Background(), "app", "env", []byte(`{"schemaVersion":1}`), CanonicalJSONMediaType, BulkUpsertOptions{IdempotencyKey: testULID})
	if err != nil {
		t.Fatalf("BulkUpsert: %v", err)
	}
	if replayed {
		t.Error("replayed = true, want false")
	}
	if gotMethod != "POST" {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/v1/applications/app/environments/env/imports:upsert" {
		t.Errorf("path = %q", gotPath)
	}
	if gotContentType != CanonicalJSONMediaType {
		t.Errorf("Content-Type = %q, want %q", gotContentType, CanonicalJSONMediaType)
	}
	if gotAccept != CanonicalJSONMediaType {
		t.Errorf("Accept = %q, want %q", gotAccept, CanonicalJSONMediaType)
	}
	if gotIdemKey != testULID {
		t.Errorf("Idempotency-Key = %q, want %q", gotIdemKey, testULID)
	}
	envelope, ok := result.(*MutationResultEnvelope)
	if !ok {
		t.Fatalf("result type = %T, want *MutationResultEnvelope", result)
	}
	if envelope.Operation != "bulkUpsert" {
		t.Errorf("operation = %q, want bulkUpsert", envelope.Operation)
	}
}

// R3-2: BulkUpsert accepts the NDJSON content type.
func TestBulkUpsertAcceptsNDJSONContentType(t *testing.T) {
	var gotContentType string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentType = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
		w.Header().Set("Idempotency-Replayed", "false")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"mutation-result","operation":"bulkUpsert","result":{"resourceType":"environment"},"idempotency":{"idempotencyKey":"` + testULID + `","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`))
	}), "token")
	_, _, err := c.BulkUpsert(context.Background(), "app", "env", []byte("{}\n"), CanonicalNDJSONMediaType, BulkUpsertOptions{IdempotencyKey: testULID})
	if err != nil {
		t.Fatalf("BulkUpsert NDJSON: %v", err)
	}
	if gotContentType != CanonicalNDJSONMediaType {
		t.Errorf("Content-Type = %q, want %q", gotContentType, CanonicalNDJSONMediaType)
	}
}

// R3-2: BulkUpsert classifies a replay response.
func TestBulkUpsertClassifiesReplay(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
		w.Header().Set("Idempotency-Replayed", "true")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"idempotent-replay","operation":"bulkUpsert","originalStatus":200,"summary":{"resourceType":"environment"},"record":{"idempotencyKey":"` + testULID + `","payloadHash":"sha256:abc","completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`))
	}), "token")
	result, replayed, err := c.BulkUpsert(context.Background(), "app", "env", []byte(`{}`), CanonicalJSONMediaType, BulkUpsertOptions{IdempotencyKey: testULID})
	if err != nil {
		t.Fatalf("BulkUpsert: %v", err)
	}
	if !replayed {
		t.Error("replayed = false, want true")
	}
	if _, ok := result.(*IdempotentReplayEnvelope); !ok {
		t.Fatalf("result type = %T, want *IdempotentReplayEnvelope", result)
	}
}

// R3-2: BulkUpsert classifies a 409 payload mismatch.
func TestBulkUpsertClassifies409PayloadMismatch(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.i18n.error+json; schema=1")
		w.WriteHeader(409)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":409,"code":"idempotency_payload_mismatch","message":"mismatch","requestId":"req-1","retryable":false,"details":[]}}`))
	}), "token")
	_, _, err := c.BulkUpsert(context.Background(), "app", "env", []byte(`{}`), CanonicalJSONMediaType, BulkUpsertOptions{IdempotencyKey: testULID})
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Status != 409 || clientErr.Code != CodeIdempotencyPayloadMismatch {
		t.Errorf("err = status %d code %q, want 409 idempotency_payload_mismatch", clientErr.Status, clientErr.Code)
	}
	if got := clientErr.ExitCode(); got != ExitConflict {
		t.Errorf("exit code = %d, want %d", got, ExitConflict)
	}
}

// R3-2: BulkUpsert classifies a 410 expiry.
func TestBulkUpsertClassifies410Expiry(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.i18n.error+json; schema=1")
		w.WriteHeader(410)
		_, _ = w.Write([]byte(`{"schemaVersion":1,"kind":"error","error":{"status":410,"code":"idempotency_key_expired","message":"expired","requestId":"req-1","retryable":false,"details":[]}}`))
	}), "token")
	_, _, err := c.BulkUpsert(context.Background(), "app", "env", []byte(`{}`), CanonicalJSONMediaType, BulkUpsertOptions{IdempotencyKey: testULID})
	var clientErr *Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if clientErr.Status != 410 || clientErr.Code != CodeIdempotencyKeyExpired {
		t.Errorf("err = status %d code %q, want 410 idempotency_key_expired", clientErr.Status, clientErr.Code)
	}
	if got := clientErr.ExitCode(); got != ExitGone {
		t.Errorf("exit code = %d, want %d", got, ExitGone)
	}
	if !IsExpired(err) {
		t.Error("IsExpired = false, want true")
	}
}

// R3-2: BuildUpsertJSONDocument produces the upsert-v1 shape, including
// set-missing null cells (DOM-009).
func TestBuildUpsertJSONDocumentShape(t *testing.T) {
	value := "Hello"
	var missing *string // nil = set-missing canonical null cell
	body, err := BuildUpsertJSONDocument("app", "env", "5", []UpsertItem{
		{
			Namespace:     "app",
			Key:           "greeting",
			Values:        map[string]*string{"en": &value, "de": missing},
			BaseRevisions: map[string]string{"en": "0", "de": "3"},
		},
	})
	if err != nil {
		t.Fatalf("BuildUpsertJSONDocument: %v", err)
	}
	text := string(body)
	for _, want := range []string{
		`"schemaVersion":1`,
		`"kind":"upsert"`,
		`"application":"app"`,
		`"environment":"env"`,
		`"expectedStructureRevision":"5"`,
		`"namespace":"app"`,
		`"key":"greeting"`,
		`"en":"Hello"`,
		`"de":null`, // set-missing cell
		`"en":"0"`,
		`"de":"3"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("body missing %q:\n%s", want, text)
		}
	}
}

// R3-2: BuildUpsertJSONDocument defaults expectedStructureRevision to "0".
func TestBuildUpsertJSONDocumentDefaultsStructureRevision(t *testing.T) {
	value := "x"
	body, err := BuildUpsertJSONDocument("app", "env", "", []UpsertItem{
		{Namespace: "app", Key: "k", Values: map[string]*string{"en": &value}, BaseRevisions: map[string]string{"en": "0"}},
	})
	if err != nil {
		t.Fatalf("BuildUpsertJSONDocument: %v", err)
	}
	if !strings.Contains(string(body), `"expectedStructureRevision":"0"`) {
		t.Errorf("body missing default expectedStructureRevision:\n%s", body)
	}
}
