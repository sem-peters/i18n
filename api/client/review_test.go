package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// review_test.go pins the P4-009 review-family client methods against mock
// servers that assert the EXACT wire requests (path, closed query set,
// headers, body bytes) and answer contract-shaped responses. The through-
// server interop is proven by the cli_diff_copy e2e suites; these tests pin
// the client-side contract: request shapes, classification, validation, and
// the canonical copy-apply encoding.

// validTestReceipt returns a grammar-valid receipt token for tests.
func validTestReceipt() string {
	// r1_ + 43 unpadded base64url chars.
	return "r1_" + strings.Repeat("a", 43)
}

// reviewMockServer builds one mock server whose handler asserts the request
// and answers the given status/body/headers.
type recordedRequest struct {
	method         string
	path           string
	rawQuery       string
	contentType    string
	idempotencyKey string
	receipt        string
	ifNoneMatch    string
	body           []byte
}

func reviewMockServer(t *testing.T, status int, responseBody string, headers map[string]string) (*httptest.Server, *recordedRequest) {
	t.Helper()
	recorded := &recordedRequest{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorded.method = r.Method
		recorded.path = r.URL.Path
		recorded.rawQuery = r.URL.RawQuery
		recorded.contentType = r.Header.Get("Content-Type")
		recorded.idempotencyKey = r.Header.Get("Idempotency-Key")
		recorded.receipt = r.Header.Get("X-I18N-Receipt")
		recorded.ifNoneMatch = r.Header.Get("If-None-Match")
		recorded.body, _ = io.ReadAll(r.Body)
		for name, value := range headers {
			w.Header().Set(name, value)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(responseBody))
	}))
	t.Cleanup(server.Close)
	return server, recorded
}

func newReviewTestClient(t *testing.T, serverURL string) *Client {
	t.Helper()
	apiClient, err := New(serverURL, "i18n_k_testsecret", WithClock(func() time.Time {
		return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return apiClient
}

const diffPreviewDocumentJSON = `{
  "schemaVersion": 1,
  "kind": "diff-preview",
  "receipt": "r1_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "issuedAt": "2026-01-01T00:00:00Z",
  "expiresAt": "2026-01-01T00:15:00Z",
  "validitySeconds": 900,
  "sourceContentRevision": "3",
  "targetContentRevision": "5",
  "structureRevision": "2",
  "changeSetHash": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  "summary": {"creations": 1, "deletions": 0, "modifications": 1, "unchanged": 0},
  "details": [
    {
      "namespaceSlug": "app",
      "translationKey": "greeting",
      "changeType": "modification",
      "values": [
        {"locale": "en", "changeType": "modification", "sourceValue": "Hello", "targetValue": "Hi", "sourceValueRevision": "1", "targetValueRevision": "2"}
      ]
    }
  ],
  "nextCursor": null
}`

// TestPreviewDiffWireContract pins the diff-preview request shape and the
// first-execution classification.
func TestPreviewDiffWireContract(t *testing.T) {
	server, recorded := reviewMockServer(t, 200, diffPreviewDocumentJSON, map[string]string{
		"Content-Type":         "application/vnd.i18n.canonical+json; schema=1",
		"Idempotency-Replayed": "false",
	})
	apiClient := newReviewTestClient(t, server.URL)
	limit := 50
	result, err := apiClient.PreviewDiff(context.Background(), "acme", DiffPreviewRequest{
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
		SourceContentRevision: "3",
		TargetContentRevision: "5",
		StructureRevision:     "2",
		NamespaceSlug:         "app",
	}, PreviewQuery{Limit: &limit, Order: "desc"}, PreviewOptions{IdempotencyKey: "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	if err != nil {
		t.Fatalf("PreviewDiff: %v", err)
	}
	if recorded.method != http.MethodPost {
		t.Errorf("method = %s, want POST", recorded.method)
	}
	if recorded.path != "/v1/applications/acme/diffs:preview" {
		t.Errorf("path = %q, want /v1/applications/acme/diffs:preview", recorded.path)
	}
	if recorded.contentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json (ordinary JSON preview body)", recorded.contentType)
	}
	if recorded.idempotencyKey != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("Idempotency-Key = %q, want the caller key", recorded.idempotencyKey)
	}
	if recorded.receipt != "" {
		t.Errorf("X-I18N-Receipt = %q, want absent on a first page", recorded.receipt)
	}
	// The closed query set: limit + order only, exact spellings.
	if !strings.Contains(recorded.rawQuery, "limit=50") || !strings.Contains(recorded.rawQuery, "order=desc") {
		t.Errorf("rawQuery = %q, want limit=50 and order=desc", recorded.rawQuery)
	}
	if strings.Contains(recorded.rawQuery, "cursor") {
		t.Errorf("rawQuery = %q, want no cursor on a first page", recorded.rawQuery)
	}
	// The body carries every declared field.
	var body map[string]string
	if err := json.Unmarshal(recorded.body, &body); err != nil {
		t.Fatalf("body is not a JSON object: %v", err)
	}
	for name, want := range map[string]string{
		"sourceEnvironmentSlug": "dev",
		"targetEnvironmentSlug": "prod",
		"sourceContentRevision": "3",
		"targetContentRevision": "5",
		"structureRevision":     "2",
		"namespaceSlug":         "app",
	} {
		if body[name] != want {
			t.Errorf("body[%q] = %q, want %q", name, body[name], want)
		}
	}
	if result.Replayed || result.Document == nil {
		t.Fatalf("result = %+v, want a first-execution document", result)
	}
	document := result.Document
	if document.Kind != "diff-preview" || document.Receipt != validTestReceipt() {
		t.Errorf("document kind/receipt = %q/%q", document.Kind, document.Receipt)
	}
	if document.ValiditySeconds != 900 {
		t.Errorf("validitySeconds = %d, want 900", document.ValiditySeconds)
	}
	if document.Summary.Modifications != 1 || document.Summary.Creations != 1 {
		t.Errorf("summary = %+v, want creations 1 modifications 1", document.Summary)
	}
	if len(document.Details) != 1 || document.Details[0].TranslationKey != "greeting" {
		t.Errorf("details = %+v, want one greeting detail", document.Details)
	}
	value := document.Details[0].Values[0]
	if value.SourceValue == nil || *value.SourceValue != "Hello" || value.TargetValue == nil || *value.TargetValue != "Hi" {
		t.Errorf("value change = %+v, want Hello->Hi", value)
	}
}

// TestPreviewDiffContinuation pins the cursor-continuation request shape: the
// cursor in the query and the X-I18N-Receipt header.
func TestPreviewDiffContinuation(t *testing.T) {
	server, recorded := reviewMockServer(t, 200, diffPreviewDocumentJSON, map[string]string{
		"Content-Type":         "application/vnd.i18n.canonical+json; schema=1",
		"Idempotency-Replayed": "false",
	})
	apiClient := newReviewTestClient(t, server.URL)
	_, err := apiClient.PreviewDiff(context.Background(), "acme", DiffPreviewRequest{
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
		SourceContentRevision: "3",
		TargetContentRevision: "5",
		StructureRevision:     "2",
	}, PreviewQuery{Cursor: "cursor-abc"}, PreviewOptions{Receipt: validTestReceipt()})
	if err != nil {
		t.Fatalf("PreviewDiff continuation: %v", err)
	}
	if !strings.Contains(recorded.rawQuery, "cursor=cursor-abc") {
		t.Errorf("rawQuery = %q, want the cursor", recorded.rawQuery)
	}
	if recorded.receipt != validTestReceipt() {
		t.Errorf("X-I18N-Receipt = %q, want the session receipt", recorded.receipt)
	}
}

// TestPreviewDiffReplay pins the replay classification: the idempotent-replay
// envelope with NO receipt token.
func TestPreviewDiffReplay(t *testing.T) {
	replayBody := `{
  "schemaVersion": 1,
  "kind": "idempotent-replay",
  "operation": "previewDiff",
  "originalStatus": 200,
  "summary": {"receiptRedacted": true, "status": "issued"},
  "record": {"idempotencyKey": "01ARZ3NDEKTSV4RRFFQ69G5FAV", "payloadHash": "sha256:abc", "completedAt": "2026-01-01T00:00:00Z", "expiresAt": "2027-01-01T00:00:00Z"},
  "resultExpired": false
}`
	server, _ := reviewMockServer(t, 200, replayBody, map[string]string{
		"Content-Type":         "application/vnd.i18n.canonical+json; schema=1",
		"Idempotency-Replayed": "true",
	})
	apiClient := newReviewTestClient(t, server.URL)
	result, err := apiClient.PreviewDiff(context.Background(), "acme", DiffPreviewRequest{
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
		SourceContentRevision: "3",
		TargetContentRevision: "5",
		StructureRevision:     "2",
	}, PreviewQuery{}, PreviewOptions{IdempotencyKey: "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	if err != nil {
		t.Fatalf("PreviewDiff replay: %v", err)
	}
	if !result.Replayed || result.Replay == nil || result.Document != nil {
		t.Fatalf("result = %+v, want a replay envelope and no document", result)
	}
	if result.Replay.Operation != "previewDiff" || result.Replay.OriginalStatus != 200 {
		t.Errorf("replay = %+v, want operation previewDiff originalStatus 200", result.Replay)
	}
	// The replay body must never carry the raw receipt token.
	if strings.Contains(replayBody, "r1_") {
		t.Fatal("test fixture error: the replay body carries a receipt token")
	}
}

// TestPreviewDiffValidations pins the client-side validation: malformed
// basis revisions and malformed receipt tokens fail before any network call.
func TestPreviewDiffValidations(t *testing.T) {
	server, recorded := reviewMockServer(t, 200, diffPreviewDocumentJSON, nil)
	apiClient := newReviewTestClient(t, server.URL)
	base := DiffPreviewRequest{
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
		SourceContentRevision: "3",
		TargetContentRevision: "5",
		StructureRevision:     "2",
	}
	// A malformed revision (leading zero) is a local usage error.
	bad := base
	bad.SourceContentRevision = "03"
	if _, err := apiClient.PreviewDiff(context.Background(), "acme", bad, PreviewQuery{}, PreviewOptions{}); err == nil {
		t.Error("leading-zero revision accepted, want a local usage error")
	} else if clientErr, ok := err.(*Error); !ok || clientErr.ExitCode() != ExitUsage {
		t.Errorf("err = %v, want a usage-classified *Error", err)
	}
	// A malformed receipt token is a local usage error.
	if _, err := apiClient.PreviewDiff(context.Background(), "acme", base, PreviewQuery{Cursor: "c"}, PreviewOptions{Receipt: "not-a-receipt"}); err == nil {
		t.Error("malformed receipt accepted, want a local usage error")
	}
	// A malformed caller idempotency key is a local usage error.
	if _, err := apiClient.PreviewDiff(context.Background(), "acme", base, PreviewQuery{}, PreviewOptions{IdempotencyKey: "lowercase"}); err == nil {
		t.Error("malformed idempotency key accepted, want a local usage error")
	}
	if recorded.method != "" {
		t.Error("a rejected request reached the network — validation must run first")
	}
}

// TestPreviewPreviousCopyWireContract pins the copy-preview request shape.
func TestPreviewPreviousCopyWireContract(t *testing.T) {
	copyPreviewJSON := strings.Replace(diffPreviewDocumentJSON, `"kind": "diff-preview"`, `"kind": "copy-preview"`, 1)
	server, recorded := reviewMockServer(t, 200, copyPreviewJSON, map[string]string{
		"Content-Type":         "application/vnd.i18n.canonical+json; schema=1",
		"Idempotency-Replayed": "false",
	})
	apiClient := newReviewTestClient(t, server.URL)
	result, err := apiClient.PreviewPreviousCopy(context.Background(), "acme", "prod", CopyPreviewRequest{
		SourceContentRevision: "3",
		TargetContentRevision: "5",
		StructureRevision:     "2",
	}, PreviewQuery{}, PreviewOptions{})
	if err != nil {
		t.Fatalf("PreviewPreviousCopy: %v", err)
	}
	if recorded.path != "/v1/applications/acme/environments/prod/copy-previous:preview" {
		t.Errorf("path = %q, want the copy-previous:preview route", recorded.path)
	}
	if recorded.contentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", recorded.contentType)
	}
	var body map[string]string
	if err := json.Unmarshal(recorded.body, &body); err != nil {
		t.Fatalf("body is not a JSON object: %v", err)
	}
	if len(body) != 3 {
		t.Errorf("body has %d fields, want exactly 3 (the closed CopyPreviewRequest set): %v", len(body), body)
	}
	if result.Document == nil || result.Document.Kind != "copy-preview" {
		t.Errorf("document = %+v, want a copy-preview document", result.Document)
	}
}

// TestPreviewExactReplaceWireContract pins the exact-replace preview request:
// the exact caller bytes forwarded with the canonical media type.
func TestPreviewExactReplaceWireContract(t *testing.T) {
	exactPreviewJSON := `{
  "schemaVersion": 1,
  "kind": "exact-replace-preview",
  "receipt": "r1_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "issuedAt": "2026-01-01T00:00:00Z",
  "expiresAt": "2026-01-01T00:15:00Z",
  "validitySeconds": 900,
  "targetContentRevision": "5",
  "structureRevision": "2",
  "desiredPayloadHash": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  "changeSetHash": "sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
  "summary": {"creations": 1, "deletions": 1, "modifications": 0, "unchanged": 0},
  "details": [],
  "nextCursor": null
}`
	server, recorded := reviewMockServer(t, 200, exactPreviewJSON, map[string]string{
		"Content-Type":         "application/vnd.i18n.canonical+json; schema=1",
		"Idempotency-Replayed": "false",
	})
	apiClient := newReviewTestClient(t, server.URL)
	payload := []byte(`{"schemaVersion":1,"kind":"desired-state"}`)
	result, err := apiClient.PreviewExactReplace(context.Background(), "acme", "prod", payload, CanonicalJSONMediaType, PreviewQuery{}, PreviewOptions{})
	if err != nil {
		t.Fatalf("PreviewExactReplace: %v", err)
	}
	if recorded.path != "/v1/applications/acme/environments/prod/exact-replace:preview" {
		t.Errorf("path = %q, want the exact-replace:preview route", recorded.path)
	}
	if recorded.contentType != CanonicalJSONMediaType {
		t.Errorf("Content-Type = %q, want %q", recorded.contentType, CanonicalJSONMediaType)
	}
	if string(recorded.body) != string(payload) {
		t.Errorf("body = %q, want the exact caller bytes %q", recorded.body, payload)
	}
	if result.Document == nil || result.Document.Kind != "exact-replace-preview" {
		t.Fatalf("document = %+v, want an exact-replace-preview document", result.Document)
	}
	if result.Document.SourceContentRevision != nil {
		t.Errorf("sourceContentRevision = %v, want nil (exact replace has no source)", *result.Document.SourceContentRevision)
	}
	if result.Document.DesiredPayloadHash == "" {
		t.Error("desiredPayloadHash is empty, want the bound payload hash")
	}
	// A wrong media type is a local usage error.
	if _, err := apiClient.PreviewExactReplace(context.Background(), "acme", "prod", payload, "application/json", PreviewQuery{}, PreviewOptions{}); err == nil {
		t.Error("plain application/json accepted, want a local usage error")
	}
	// An empty body is a local usage error.
	if _, err := apiClient.PreviewExactReplace(context.Background(), "acme", "prod", nil, CanonicalJSONMediaType, PreviewQuery{}, PreviewOptions{}); err == nil {
		t.Error("empty body accepted, want a local usage error")
	}
}

// TestReviewDiffValuesWireContract pins the receipt-bound review GET: the
// closed query set and the REQUIRED receipt header.
func TestReviewDiffValuesWireContract(t *testing.T) {
	pageJSON := `{
  "schemaVersion": 1,
  "kind": "diff-preview-value-page",
  "application": "acme",
  "source": "dev",
  "target": "prod",
  "items": [
    {"namespaceSlug": "app", "translationKey": "greeting", "changeType": "modification",
     "values": [{"locale": "en", "changeType": "modification", "sourceValue": "Hello", "targetValue": "Hi", "sourceValueRevision": "1", "targetValueRevision": "2"}]}
  ],
  "nextCursor": "cursor-next",
  "sourceContentRevision": "3",
  "targetContentRevision": "5",
  "structureRevision": "2",
  "changeSetHash": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}`
	server, recorded := reviewMockServer(t, 200, pageJSON, map[string]string{
		"Content-Type": "application/vnd.i18n.canonical+json; schema=1",
	})
	apiClient := newReviewTestClient(t, server.URL)
	limit := 2
	page, err := apiClient.ReviewDiffValues(context.Background(), "acme", ReviewQuery{
		Source: "dev", Target: "prod", NamespaceSlug: "app", Limit: &limit, Order: "asc", Paged: true,
	}, validTestReceipt())
	if err != nil {
		t.Fatalf("ReviewDiffValues: %v", err)
	}
	if recorded.method != http.MethodGet {
		t.Errorf("method = %s, want GET", recorded.method)
	}
	if recorded.path != "/v1/applications/acme/diffs:preview/values" {
		t.Errorf("path = %q, want the review values route", recorded.path)
	}
	if recorded.receipt != validTestReceipt() {
		t.Errorf("X-I18N-Receipt = %q, want the session receipt", recorded.receipt)
	}
	for _, want := range []string{"source=dev", "target=prod", "namespaceSlug=app", "limit=2", "order=asc"} {
		if !strings.Contains(recorded.rawQuery, want) {
			t.Errorf("rawQuery = %q, want it to contain %q", recorded.rawQuery, want)
		}
	}
	if page.Kind != "diff-preview-value-page" || len(page.Items) != 1 || page.NextCursor == nil || *page.NextCursor != "cursor-next" {
		t.Errorf("page = %+v, want one item and the next cursor", page)
	}
	// A missing receipt is refused client-side before any network call.
	if _, err := apiClient.ReviewDiffValues(context.Background(), "acme", ReviewQuery{Source: "dev", Target: "prod", Paged: true}, ""); err == nil {
		t.Error("missing receipt accepted, want a local usage error")
	}
	// Same source and target is refused client-side.
	if _, err := apiClient.ReviewDiffValues(context.Background(), "acme", ReviewQuery{Source: "dev", Target: "dev", Paged: true}, validTestReceipt()); err == nil {
		t.Error("identical source/target accepted, want a local usage error")
	}
}

// TestReviewDiffExportClosedQuerySet pins the full export route's closed
// query set: limit/cursor/order are refused client-side.
func TestReviewDiffExportClosedQuerySet(t *testing.T) {
	exportJSON := `{
  "schemaVersion": 1,
  "kind": "diff-preview-export",
  "application": "acme",
  "source": "dev",
  "target": "prod",
  "locales": ["en"],
  "namespaces": ["app"],
  "summary": {"creations": 1, "deletions": 0, "modifications": 0, "unchanged": 0},
  "details": [],
  "keys": [{"namespaceSlug": "app", "translationKey": "greeting", "changeType": "creation", "createdValues": 1, "modifiedValues": 0, "deletedValues": 0, "missingValues": 0, "unchangedValues": 0}],
  "sourceContentRevision": "3",
  "targetContentRevision": "5",
  "structureRevision": "2",
  "changeSetHash": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}`
	server, recorded := reviewMockServer(t, 200, exportJSON, map[string]string{
		"Content-Type": "application/vnd.i18n.canonical+json; schema=1",
	})
	apiClient := newReviewTestClient(t, server.URL)
	document, err := apiClient.ReviewDiffExport(context.Background(), "acme", ReviewQuery{Source: "dev", Target: "prod"}, validTestReceipt())
	if err != nil {
		t.Fatalf("ReviewDiffExport: %v", err)
	}
	if recorded.path != "/v1/applications/acme/diffs:preview/export" {
		t.Errorf("path = %q, want the review export route", recorded.path)
	}
	if strings.Contains(recorded.rawQuery, "limit") || strings.Contains(recorded.rawQuery, "cursor") || strings.Contains(recorded.rawQuery, "order") {
		t.Errorf("rawQuery = %q, want only source/target on the export route", recorded.rawQuery)
	}
	if document.Kind != "diff-preview-export" || len(document.Keys) != 1 {
		t.Errorf("document = %+v, want the export with one key summary", document)
	}
	// The paged parameters are refused on the export route client-side.
	limit := 5
	if _, err := apiClient.ReviewDiffExport(context.Background(), "acme", ReviewQuery{Source: "dev", Target: "prod", Limit: &limit}, validTestReceipt()); err == nil {
		t.Error("limit on the export route accepted, want a local usage error")
	}
}

// TestReviewDiffKeysWireContract pins the key-summaries review route.
func TestReviewDiffKeysWireContract(t *testing.T) {
	keysJSON := `{
  "schemaVersion": 1,
  "kind": "diff-preview-key-page",
  "application": "acme",
  "source": "dev",
  "target": "prod",
  "items": [{"namespaceSlug": "app", "translationKey": "greeting", "changeType": "modification", "createdValues": 0, "modifiedValues": 1, "deletedValues": 0, "missingValues": 0, "unchangedValues": 0}],
  "nextCursor": null,
  "sourceContentRevision": "3",
  "targetContentRevision": "5",
  "structureRevision": "2",
  "changeSetHash": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}`
	server, recorded := reviewMockServer(t, 200, keysJSON, map[string]string{
		"Content-Type": "application/vnd.i18n.canonical+json; schema=1",
	})
	apiClient := newReviewTestClient(t, server.URL)
	page, err := apiClient.ReviewDiffKeys(context.Background(), "acme", ReviewQuery{Source: "dev", Target: "prod", Paged: true}, validTestReceipt())
	if err != nil {
		t.Fatalf("ReviewDiffKeys: %v", err)
	}
	if recorded.path != "/v1/applications/acme/diffs:preview/keys" {
		t.Errorf("path = %q, want the review keys route", recorded.path)
	}
	if page.Kind != "diff-preview-key-page" || len(page.Items) != 1 || page.Items[0].ModifiedValues != 1 {
		t.Errorf("page = %+v, want one modified key summary", page)
	}
}

// TestMarshalCopyApplyCanonical pins the exact CJSONv1 bytes of the
// copy-apply body (golden) and the validation rejections.
func TestMarshalCopyApplyCanonical(t *testing.T) {
	raw, err := marshalCopyApplyCanonical(CopyApplyRequest{
		SourceContentRevision: "3",
		TargetContentRevision: "5",
		StructureRevision:     "2",
		ChangeSetHash:         "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if err != nil {
		t.Fatalf("marshalCopyApplyCanonical: %v", err)
	}
	want := `{"changeSetHash":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","kind":"copy-apply","schemaVersion":1,"sourceContentRevision":"3","structureRevision":"2","targetContentRevision":"5"}`
	if string(raw) != want {
		t.Errorf("canonical bytes = %s, want %s", raw, want)
	}
	// Malformed values are rejected before encoding.
	for name, request := range map[string]CopyApplyRequest{
		"leading-zero revision": {SourceContentRevision: "03", TargetContentRevision: "5", StructureRevision: "2", ChangeSetHash: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		"bad hash":              {SourceContentRevision: "3", TargetContentRevision: "5", StructureRevision: "2", ChangeSetHash: "sha256:XYZ"},
		"empty revision":        {SourceContentRevision: "", TargetContentRevision: "5", StructureRevision: "2", ChangeSetHash: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
	} {
		if _, err := marshalCopyApplyCanonical(request); err == nil {
			t.Errorf("%s accepted, want a local usage error", name)
		}
	}
}

// TestApplyPreviousCopyWireContract pins the apply request shape: no query,
// the canonical media type, the exact CJSONv1 body, and the REQUIRED receipt
// and idempotency headers; and the mutation-result classification.
func TestApplyPreviousCopyWireContract(t *testing.T) {
	mutationJSON := `{"schemaVersion":1,"kind":"mutation-result","operation":"applyPreviousCopy","result":{"resourceType":"environment","state":"replaced"},"idempotency":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`
	server, recorded := reviewMockServer(t, 200, mutationJSON, map[string]string{
		"Content-Type":         "application/vnd.i18n.canonical+json; schema=1",
		"Idempotency-Replayed": "false",
	})
	apiClient := newReviewTestClient(t, server.URL)
	result, replayed, err := apiClient.ApplyPreviousCopy(context.Background(), "acme", "prod", CopyApplyRequest{
		SourceContentRevision: "3",
		TargetContentRevision: "5",
		StructureRevision:     "2",
		ChangeSetHash:         "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}, ApplyOptions{Receipt: validTestReceipt(), IdempotencyKey: "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	if err != nil {
		t.Fatalf("ApplyPreviousCopy: %v", err)
	}
	if replayed {
		t.Error("replayed = true, want false on a first execution")
	}
	if recorded.path != "/v1/applications/acme/environments/prod/copy-previous:apply" {
		t.Errorf("path = %q, want the copy-previous:apply route", recorded.path)
	}
	if recorded.rawQuery != "" {
		t.Errorf("rawQuery = %q, want NO query parameters on an apply", recorded.rawQuery)
	}
	if recorded.contentType != CanonicalJSONMediaType {
		t.Errorf("Content-Type = %q, want the canonical JSON media type", recorded.contentType)
	}
	if recorded.receipt != validTestReceipt() {
		t.Errorf("X-I18N-Receipt = %q, want the session receipt", recorded.receipt)
	}
	if recorded.idempotencyKey != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("Idempotency-Key = %q, want the caller key", recorded.idempotencyKey)
	}
	wantBody := `{"changeSetHash":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","kind":"copy-apply","schemaVersion":1,"sourceContentRevision":"3","structureRevision":"2","targetContentRevision":"5"}`
	if string(recorded.body) != wantBody {
		t.Errorf("body = %s, want the exact CJSONv1 bytes %s", recorded.body, wantBody)
	}
	if _, ok := result.(*MutationResultEnvelope); !ok {
		t.Errorf("result type = %T, want *MutationResultEnvelope", result)
	}
}

// TestApplyRequiresReceipt pins the never-bypass-review rule: an apply
// without a receipt (or with a malformed one) is refused client-side before
// any network call.
func TestApplyRequiresReceipt(t *testing.T) {
	server, recorded := reviewMockServer(t, 200, `{}`, nil)
	apiClient := newReviewTestClient(t, server.URL)
	body := CopyApplyRequest{
		SourceContentRevision: "3",
		TargetContentRevision: "5",
		StructureRevision:     "2",
		ChangeSetHash:         "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	if _, _, err := apiClient.ApplyPreviousCopy(context.Background(), "acme", "prod", body, ApplyOptions{}); err == nil {
		t.Error("apply without a receipt accepted, want a local usage error")
	} else if clientErr, ok := err.(*Error); !ok || clientErr.ExitCode() != ExitUsage {
		t.Errorf("err = %v, want a usage-classified *Error (exit 2)", err)
	}
	if _, _, err := apiClient.ApplyPreviousCopy(context.Background(), "acme", "prod", body, ApplyOptions{Receipt: "r1_short"}); err == nil {
		t.Error("apply with a malformed receipt accepted, want a local usage error")
	}
	if _, _, err := apiClient.ApplyExactReplace(context.Background(), "acme", "prod", []byte(`{}`), CanonicalJSONMediaType, ApplyOptions{}); err == nil {
		t.Error("exact-replace apply without a receipt accepted, want a local usage error")
	}
	if recorded.method != "" {
		t.Error("a refused apply reached the network — the receipt check must run first")
	}
}

// TestApplyExactReplaceWireContract pins the exact-replace apply: the exact
// caller bytes forwarded with the receipt and key headers.
func TestApplyExactReplaceWireContract(t *testing.T) {
	mutationJSON := `{"schemaVersion":1,"kind":"mutation-result","operation":"applyExactReplace","result":{"resourceType":"environment","state":"replaced"},"idempotency":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`
	server, recorded := reviewMockServer(t, 200, mutationJSON, map[string]string{
		"Content-Type":         "application/vnd.i18n.canonical+json; schema=1",
		"Idempotency-Replayed": "false",
	})
	apiClient := newReviewTestClient(t, server.URL)
	payload := []byte(`{"schemaVersion":1,"kind":"desired-state"}`)
	_, _, err := apiClient.ApplyExactReplace(context.Background(), "acme", "prod", payload, CanonicalNDJSONMediaType, ApplyOptions{Receipt: validTestReceipt(), IdempotencyKey: "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	if err != nil {
		t.Fatalf("ApplyExactReplace: %v", err)
	}
	if recorded.path != "/v1/applications/acme/environments/prod/exact-replace:apply" {
		t.Errorf("path = %q, want the exact-replace:apply route", recorded.path)
	}
	if recorded.contentType != CanonicalNDJSONMediaType {
		t.Errorf("Content-Type = %q, want the canonical NDJSON media type", recorded.contentType)
	}
	if string(recorded.body) != string(payload) {
		t.Errorf("body = %q, want the exact caller bytes", recorded.body)
	}
	if recorded.receipt != validTestReceipt() || recorded.idempotencyKey != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("headers receipt/key = %q/%q", recorded.receipt, recorded.idempotencyKey)
	}
}

// TestApplyReplayClassification pins the apply replay path through
// ClassifyMutationResponse: an idempotent-replay envelope at the original
// status surfaces as a replayed result.
func TestApplyReplayClassification(t *testing.T) {
	replayJSON := `{"schemaVersion":1,"kind":"idempotent-replay","operation":"applyPreviousCopy","originalStatus":200,"summary":{"resourceType":"environment","state":"replaced"},"record":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`
	server, _ := reviewMockServer(t, 200, replayJSON, map[string]string{
		"Content-Type":         "application/vnd.i18n.canonical+json; schema=1",
		"Idempotency-Replayed": "true",
	})
	apiClient := newReviewTestClient(t, server.URL)
	result, replayed, err := apiClient.ApplyPreviousCopy(context.Background(), "acme", "prod", CopyApplyRequest{
		SourceContentRevision: "3",
		TargetContentRevision: "5",
		StructureRevision:     "2",
		ChangeSetHash:         "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}, ApplyOptions{Receipt: validTestReceipt(), IdempotencyKey: "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	if err != nil {
		t.Fatalf("ApplyPreviousCopy replay: %v", err)
	}
	if !replayed {
		t.Error("replayed = false, want true")
	}
	if _, ok := result.(*IdempotentReplayEnvelope); !ok {
		t.Errorf("result type = %T, want *IdempotentReplayEnvelope", result)
	}
}

// TestApplyErrorClassification pins the structured-error path: a 409
// receipt_stale error envelope surfaces as a classified *Error with exit 6.
func TestApplyErrorClassification(t *testing.T) {
	errorJSON := `{"schemaVersion":1,"kind":"error","error":{"status":409,"code":"receipt_stale","message":"the receipt no longer matches the current state","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAW","retryable":false,"details":[]}}`
	server, _ := reviewMockServer(t, 409, errorJSON, map[string]string{
		"Content-Type": "application/vnd.i18n.error+json; schema=1",
	})
	apiClient := newReviewTestClient(t, server.URL)
	_, _, err := apiClient.ApplyPreviousCopy(context.Background(), "acme", "prod", CopyApplyRequest{
		SourceContentRevision: "3",
		TargetContentRevision: "5",
		StructureRevision:     "2",
		ChangeSetHash:         "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}, ApplyOptions{Receipt: validTestReceipt()})
	if err == nil {
		t.Fatal("409 accepted, want a classified error")
	}
	clientErr, ok := err.(*Error)
	if !ok {
		t.Fatalf("err type = %T, want *Error", err)
	}
	if clientErr.Status != 409 || clientErr.Code != "receipt_stale" {
		t.Errorf("err = status %d code %q, want 409 receipt_stale", clientErr.Status, clientErr.Code)
	}
	if clientErr.ExitCode() != ExitConflict {
		t.Errorf("exit code = %d, want %d", clientErr.ExitCode(), ExitConflict)
	}
}

// TestExportEnvironmentConditional pins the P3-001 conditional snapshot
// refresh: the If-None-Match header, the 304 classification, and the 200
// result with the revision-vector headers.
func TestExportEnvironmentConditional(t *testing.T) {
	// 304: unchanged.
	server304, recorded304 := reviewMockServer(t, 304, "", map[string]string{
		"ETag": `"v1-deadbeef"`,
	})
	apiClient := newReviewTestClient(t, server304.URL)
	result, err := apiClient.ExportEnvironmentConditional(context.Background(), "acme", "prod", ExportFormatCanonicalJSON, `"v1-deadbeef"`)
	if err != nil {
		t.Fatalf("ExportEnvironmentConditional 304: %v", err)
	}
	if !result.NotModified || result.Result != nil {
		t.Errorf("304 result = %+v, want NotModified with no result", result)
	}
	if recorded304.ifNoneMatch != `"v1-deadbeef"` {
		t.Errorf("If-None-Match = %q, want the held ETag", recorded304.ifNoneMatch)
	}
	if recorded304.path != "/v1/applications/acme/environments/prod/export" {
		t.Errorf("path = %q, want the environment export route", recorded304.path)
	}

	// 200: updated, with the revision-vector headers.
	server200, _ := reviewMockServer(t, 200, `{"schemaVersion":1,"kind":"snapshot"}`, map[string]string{
		"Content-Type":          "application/vnd.i18n.canonical+json; schema=1",
		"Content-Revision":      "6",
		"Structure-Revision":    "2",
		"Export-Structure-Hash": "sha256:abc",
		"ETag":                  `"v1-cafebabe"`,
	})
	apiClient200 := newReviewTestClient(t, server200.URL)
	updated, err := apiClient200.ExportEnvironmentConditional(context.Background(), "acme", "prod", ExportFormatCanonicalJSON, `"v1-deadbeef"`)
	if err != nil {
		t.Fatalf("ExportEnvironmentConditional 200: %v", err)
	}
	if updated.NotModified || updated.Result == nil {
		t.Fatalf("200 result = %+v, want a fresh snapshot", updated)
	}
	if updated.Result.ContentRevision != "6" || updated.Result.ETag != `"v1-cafebabe"` {
		t.Errorf("result headers = revision %q etag %q, want 6 / v1-cafebabe", updated.Result.ContentRevision, updated.Result.ETag)
	}

	// An unconditional GET sends no If-None-Match.
	serverUnconditional, recordedUnconditional := reviewMockServer(t, 200, `{}`, map[string]string{
		"Content-Type": "application/vnd.i18n.canonical+json; schema=1",
	})
	apiClientUnconditional := newReviewTestClient(t, serverUnconditional.URL)
	if _, err := apiClientUnconditional.ExportEnvironmentConditional(context.Background(), "acme", "prod", ExportFormatCanonicalJSON, ""); err != nil {
		t.Fatalf("unconditional export: %v", err)
	}
	if recordedUnconditional.ifNoneMatch != "" {
		t.Errorf("If-None-Match = %q, want absent on an unconditional GET", recordedUnconditional.ifNoneMatch)
	}
}

// TestListEnvironmentsWireContract pins the structure environments read the
// CLI uses to declare a fresh preview basis.
func TestListEnvironmentsWireContract(t *testing.T) {
	listJSON := `{
  "items": [
    {"environmentSlug": "dev", "displayName": "Dev", "position": 1, "contentRevision": "3", "structureRevision": "2"},
    {"environmentSlug": "prod", "displayName": "Prod", "position": 2, "contentRevision": "5", "structureRevision": "2"}
  ],
  "nextCursor": null,
  "structureRevision": "2"
}`
	server, recorded := reviewMockServer(t, 200, listJSON, map[string]string{
		"Content-Type": "application/vnd.i18n.canonical+json; schema=1",
	})
	apiClient := newReviewTestClient(t, server.URL)
	environments, err := apiClient.ListEnvironments(context.Background(), "acme")
	if err != nil {
		t.Fatalf("ListEnvironments: %v", err)
	}
	if recorded.path != "/v1/applications/acme/environments" {
		t.Errorf("path = %q, want the environments list route", recorded.path)
	}
	if recorded.rawQuery != "" {
		t.Errorf("rawQuery = %q, want no query parameters", recorded.rawQuery)
	}
	if len(environments) != 2 {
		t.Fatalf("environments = %d, want 2", len(environments))
	}
	if environments[0].EnvironmentSlug != "dev" || environments[0].ContentRevision != "3" || environments[0].Position != 1 {
		t.Errorf("environments[0] = %+v", environments[0])
	}
	// The predecessor helper resolves the position-ordered immediate
	// predecessor (the DFF-003 copy source).
	predecessor := ImmediatePredecessor(environments, "prod")
	if predecessor == nil || predecessor.EnvironmentSlug != "dev" {
		t.Errorf("ImmediatePredecessor(prod) = %+v, want dev", predecessor)
	}
	if ImmediatePredecessor(environments, "dev") != nil {
		t.Error("ImmediatePredecessor(dev) = non-nil, want nil (first environment)")
	}
	if ImmediatePredecessor(environments, "missing") != nil {
		t.Error("ImmediatePredecessor(missing) = non-nil, want nil")
	}
	if FindEnvironment(environments, "prod") == nil || FindEnvironment(environments, "missing") != nil {
		t.Error("FindEnvironment helper misbehaved")
	}
	// A non-contract content type fails closed.
	serverHTML, _ := reviewMockServer(t, 200, `<html></html>`, map[string]string{"Content-Type": "text/html"})
	apiClientHTML := newReviewTestClient(t, serverHTML.URL)
	if _, err := apiClientHTML.ListEnvironments(context.Background(), "acme"); err == nil {
		t.Error("text/html environments list accepted, want a fail-closed invalid-response error")
	}
}

// TestWriteDetailNDJSON pins the diff-review NDJSON framing: one detail per
// line plus exactly one cursor trailer.
func TestWriteDetailNDJSON(t *testing.T) {
	details := []DiffDetail{
		{NamespaceSlug: "app", TranslationKey: "a", ChangeType: "creation", Values: []DiffValueChange{{Locale: "en", ChangeType: "creation", SourceValue: strPtr("x"), TargetValue: nil, SourceValueRevision: strPtr("1"), TargetValueRevision: nil}}},
		{NamespaceSlug: "app", TranslationKey: "b", ChangeType: "deletion", Values: []DiffValueChange{{Locale: "en", ChangeType: "deletion", SourceValue: nil, TargetValue: strPtr("y"), SourceValueRevision: nil, TargetValueRevision: strPtr("2")}}},
	}
	var buffer strings.Builder
	cursor := "cursor-next"
	if err := WriteDetailNDJSON(&buffer, details, &cursor); err != nil {
		t.Fatalf("WriteDetailNDJSON: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(buffer.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("NDJSON lines = %d, want 2 details + 1 trailer", len(lines))
	}
	for i, line := range lines[:2] {
		var detail DiffDetail
		if err := json.Unmarshal([]byte(line), &detail); err != nil {
			t.Fatalf("line %d is not valid JSON: %v", i, err)
		}
		if detail.TranslationKey != details[i].TranslationKey {
			t.Errorf("line %d key = %q, want %q", i, detail.TranslationKey, details[i].TranslationKey)
		}
	}
	var trailer DetailCursorTrailer
	if err := json.Unmarshal([]byte(lines[2]), &trailer); err != nil {
		t.Fatalf("trailer is not valid JSON: %v", err)
	}
	if trailer.Kind != DetailCursorTrailerKind || trailer.NextCursor == nil || *trailer.NextCursor != "cursor-next" {
		t.Errorf("trailer = %+v, want the diff-detail-cursor kind with the next cursor", trailer)
	}
	// An exhausted walk renders a nil cursor.
	buffer.Reset()
	if err := WriteDetailNDJSON(&buffer, details, nil); err != nil {
		t.Fatalf("WriteDetailNDJSON exhausted: %v", err)
	}
	lines = strings.Split(strings.TrimSpace(buffer.String()), "\n")
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &trailer); err != nil {
		t.Fatalf("exhausted trailer is not valid JSON: %v", err)
	}
	if trailer.NextCursor != nil {
		t.Errorf("exhausted trailer nextCursor = %v, want nil", *trailer.NextCursor)
	}
}

func strPtr(value string) *string { return &value }

// TestValidReceiptToken pins the ADR-0016 receipt grammar check.
func TestValidReceiptToken(t *testing.T) {
	if !ValidReceiptToken(validTestReceipt()) {
		t.Error("a grammar-valid receipt rejected")
	}
	for _, invalid := range []string{"", "r1_short", "r2_" + strings.Repeat("a", 43), "r1_" + strings.Repeat("a", 42), "r1_" + strings.Repeat("a", 44), "r1_" + strings.Repeat("!", 43)} {
		if ValidReceiptToken(invalid) {
			t.Errorf("invalid receipt %q accepted", invalid)
		}
	}
	if !ValidRevision("0") || !ValidRevision("123") || ValidRevision("03") || ValidRevision("") || ValidRevision("123456789012345678901") {
		t.Error("ValidRevision grammar misbehaved")
	}
	if !ValidSha256Digest("sha256:"+strings.Repeat("a", 64)) || ValidSha256Digest("sha256:xyz") || ValidSha256Digest(strings.Repeat("a", 64)) {
		t.Error("ValidSha256Digest grammar misbehaved")
	}
}
