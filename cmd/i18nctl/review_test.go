package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sempeters/i18n/api/client"
)

// review_test.go pins the P4-009 CLI cobra layer (cmd/i18nctl/review.go)
// through the existing newRootCommandWithDeps/executeCommand pattern: golden
// stdout shapes for every new command, deterministic exit codes, the
// never-bypass-review receipt enforcement, the fresh-basis resolution, and
// the help/examples contract (CLT-004). The through-server interop of the
// client methods is proven by the cli_diff_copy e2e suites; these tests pin
// the command layer against mock servers that assert the wire requests.

const goldenReceipt = "r1_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// goldenDiffPreviewDocument is the fixed diff-preview document the mock
// servers answer with.
const goldenDiffPreviewDocument = `{
  "schemaVersion": 1,
  "kind": "diff-preview",
  "receipt": "` + goldenReceipt + `",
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

// goldenEnvironmentsList is the fixed structure environments list the mock
// servers answer with (dev at position 1, prod at position 2).
const goldenEnvironmentsList = `{
  "items": [
    {"environmentSlug": "dev", "displayName": "Dev", "position": 1, "contentRevision": "3", "structureRevision": "2"},
    {"environmentSlug": "prod", "displayName": "Prod", "position": 2, "contentRevision": "5", "structureRevision": "2"}
  ],
  "nextCursor": null,
  "structureRevision": "2"
}`

// reviewMockMux builds one mock server routing the review-family paths and
// recording every request.
type reviewMockMux struct {
	server   *httptest.Server
	requests []recordedCLIRequest
	// previewDocument overrides the answered preview document (empty =
	// goldenDiffPreviewDocument).
	previewDocument string
	// previewStatus overrides the answered preview status (0 = 200).
	previewStatus int
	// previewHeaders adds response headers to the preview answer.
	previewHeaders map[string]string
	// applyDocument overrides the answered apply document.
	applyDocument string
	// applyStatus overrides the answered apply status (0 = 200).
	applyStatus int
	// applyHeaders adds response headers to the apply answer.
	applyHeaders map[string]string
	// exportStatus overrides the answered export status (0 = 200).
	exportStatus int
	// exportBody is the answered export body.
	exportBody string
	// exportHeaders adds response headers to the export answer.
	exportHeaders map[string]string
	// reviewPageDocument overrides the answered review page document.
	reviewPageDocument string
}

type recordedCLIRequest struct {
	method         string
	path           string
	rawQuery       string
	contentType    string
	idempotencyKey string
	receipt        string
	ifNoneMatch    string
	body           string
}

func newReviewMockMux(t *testing.T) *reviewMockMux {
	t.Helper()
	mux := &reviewMockMux{}
	mux.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mux.requests = append(mux.requests, recordedCLIRequest{
			method:         r.Method,
			path:           r.URL.Path,
			rawQuery:       r.URL.RawQuery,
			contentType:    r.Header.Get("Content-Type"),
			idempotencyKey: r.Header.Get("Idempotency-Key"),
			receipt:        r.Header.Get("X-I18N-Receipt"),
			ifNoneMatch:    r.Header.Get("If-None-Match"),
			body:           string(body),
		})
		canonical := map[string]string{"Content-Type": "application/vnd.i18n.canonical+json; schema=1"}
		switch {
		case r.URL.Path == "/v1/applications/acme/environments" && r.Method == http.MethodGet:
			writeMockJSON(w, canonical, 200, goldenEnvironmentsList)
		case r.URL.Path == "/v1/applications/acme/diffs:preview" && r.Method == http.MethodPost:
			headers := map[string]string{"Content-Type": "application/vnd.i18n.canonical+json; schema=1", "Idempotency-Replayed": "false"}
			for name, value := range mux.previewHeaders {
				headers[name] = value
			}
			document := mux.previewDocument
			if document == "" {
				document = goldenDiffPreviewDocument
			}
			status := mux.previewStatus
			if status == 0 {
				status = 200
			}
			writeMockJSON(w, headers, status, document)
		case strings.HasPrefix(r.URL.Path, "/v1/applications/acme/diffs:preview/") && r.Method == http.MethodGet:
			document := mux.reviewPageDocument
			if document == "" {
				document = goldenReviewValuePage
			}
			writeMockJSON(w, canonical, 200, document)
		case r.URL.Path == "/v1/applications/acme/environments/prod/copy-previous:preview" && r.Method == http.MethodPost:
			headers := map[string]string{"Content-Type": "application/vnd.i18n.canonical+json; schema=1", "Idempotency-Replayed": "false"}
			for name, value := range mux.previewHeaders {
				headers[name] = value
			}
			document := mux.previewDocument
			if document == "" {
				document = strings.Replace(goldenDiffPreviewDocument, `"kind": "diff-preview"`, `"kind": "copy-preview"`, 1)
			}
			status := mux.previewStatus
			if status == 0 {
				status = 200
			}
			writeMockJSON(w, headers, status, document)
		case r.URL.Path == "/v1/applications/acme/environments/prod/exact-replace:preview" && r.Method == http.MethodPost:
			headers := map[string]string{"Content-Type": "application/vnd.i18n.canonical+json; schema=1", "Idempotency-Replayed": "false"}
			for name, value := range mux.previewHeaders {
				headers[name] = value
			}
			document := mux.previewDocument
			if document == "" {
				document = goldenExactReplacePreviewDocument
			}
			status := mux.previewStatus
			if status == 0 {
				status = 200
			}
			writeMockJSON(w, headers, status, document)
		case (r.URL.Path == "/v1/applications/acme/environments/prod/copy-previous:apply" || r.URL.Path == "/v1/applications/acme/environments/prod/exact-replace:apply") && r.Method == http.MethodPost:
			headers := map[string]string{"Content-Type": "application/vnd.i18n.canonical+json; schema=1", "Idempotency-Replayed": "false"}
			for name, value := range mux.applyHeaders {
				headers[name] = value
			}
			document := mux.applyDocument
			if document == "" {
				document = goldenMutationResult
			}
			status := mux.applyStatus
			if status == 0 {
				status = 200
			}
			writeMockJSON(w, headers, status, document)
		case r.URL.Path == "/v1/applications/acme/environments/prod/export" && r.Method == http.MethodGet:
			headers := map[string]string{
				"Content-Type":          "application/vnd.i18n.canonical+json; schema=1",
				"Content-Revision":      "6",
				"Structure-Revision":    "2",
				"Export-Structure-Hash": "sha256:abc",
				"ETag":                  `"v1-cafebabe"`,
			}
			for name, value := range mux.exportHeaders {
				headers[name] = value
			}
			status := mux.exportStatus
			if status == 0 {
				status = 200
			}
			body := mux.exportBody
			if body == "" {
				body = `{"schemaVersion":1,"kind":"snapshot"}`
			}
			writeMockJSON(w, headers, status, body)
		default:
			writeMockJSON(w, map[string]string{"Content-Type": "application/vnd.i18n.error+json; schema=1"}, 404, `{"schemaVersion":1,"kind":"error","error":{"status":404,"code":"resource_not_found","message":"not found","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAW","retryable":false,"details":[]}}`)
		}
	}))
	t.Cleanup(mux.server.Close)
	return mux
}

func writeMockJSON(w http.ResponseWriter, headers map[string]string, status int, body string) {
	for name, value := range headers {
		w.Header().Set(name, value)
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

const goldenReviewValuePage = `{
  "schemaVersion": 1,
  "kind": "diff-preview-value-page",
  "application": "acme",
  "source": "dev",
  "target": "prod",
  "items": [
    {"namespaceSlug": "app", "translationKey": "greeting", "changeType": "modification",
     "values": [{"locale": "en", "changeType": "modification", "sourceValue": "Hello", "targetValue": "Hi", "sourceValueRevision": "1", "targetValueRevision": "2"}]}
  ],
  "nextCursor": null,
  "sourceContentRevision": "3",
  "targetContentRevision": "5",
  "structureRevision": "2",
  "changeSetHash": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}`

const goldenExactReplacePreviewDocument = `{
  "schemaVersion": 1,
  "kind": "exact-replace-preview",
  "receipt": "` + goldenReceipt + `",
  "issuedAt": "2026-01-01T00:00:00Z",
  "expiresAt": "2026-01-01T00:15:00Z",
  "validitySeconds": 900,
  "targetContentRevision": "5",
  "structureRevision": "2",
  "desiredPayloadHash": "sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
  "changeSetHash": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  "summary": {"creations": 1, "deletions": 1, "modifications": 0, "unchanged": 0},
  "details": [],
  "nextCursor": null
}`

const goldenMutationResult = `{"schemaVersion":1,"kind":"mutation-result","operation":"applyPreviousCopy","result":{"resourceType":"environment","state":"replaced"},"idempotency":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","replayed":false,"completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`

// lastRequest returns the most recent recorded request.
func (m *reviewMockMux) lastRequest(t *testing.T) recordedCLIRequest {
	t.Helper()
	if len(m.requests) == 0 {
		t.Fatal("no requests recorded")
	}
	return m.requests[len(m.requests)-1]
}

// countPath returns how many recorded requests hit the given path.
func (m *reviewMockMux) countPath(path string) int {
	count := 0
	for _, request := range m.requests {
		if request.path == path {
			count++
		}
	}
	return count
}

// decodeJSONStream decodes the consecutive JSON documents of one stdout
// capture (H-2: an apply with --refresh-snapshot prints the cli-apply-result
// document FIRST and the cli-snapshot-refresh document SECOND).
func decodeJSONStream(t *testing.T, raw string) []map[string]any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(raw))
	var documents []map[string]any
	for {
		var document map[string]any
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stdout is not a JSON document stream: %v\n%s", err, raw)
		}
		documents = append(documents, document)
	}
	return documents
}

// TestDiffPreviewGolden pins the golden stdout shape of `diff preview`: the
// preview document re-encoded with the deterministic struct field order, and
// the fresh-basis resolution (the environments read happens first and its
// revisions are declared in the preview body).
func TestDiffPreviewGolden(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	_, _, err := executeCommand(deps, []string{"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod"})
	if err != nil {
		t.Fatalf("diff preview: %v", err)
	}
	// The basis was resolved from a FRESH environments read.
	if mux.countPath("/v1/applications/acme/environments") != 1 {
		t.Errorf("environments reads = %d, want exactly 1 (fresh basis)", mux.countPath("/v1/applications/acme/environments"))
	}
	preview := mux.lastRequest(t)
	if preview.path != "/v1/applications/acme/diffs:preview" {
		t.Errorf("preview path = %q", preview.path)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(preview.body), &body); err != nil {
		t.Fatalf("preview body is not JSON: %v", err)
	}
	if body["sourceContentRevision"] != "3" || body["targetContentRevision"] != "5" || body["structureRevision"] != "2" {
		t.Errorf("declared basis = %v, want the fresh read revisions 3/5/2", body)
	}
	// The golden output: the preview document with the deterministic field
	// order (struct-encoded, indented).
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if document["kind"] != "diff-preview" || document["receipt"] != goldenReceipt {
		t.Errorf("stdout kind/receipt = %v/%v", document["kind"], document["receipt"])
	}
	if document["validitySeconds"] != float64(900) {
		t.Errorf("validitySeconds = %v, want 900", document["validitySeconds"])
	}
	summary := document["summary"].(map[string]any)
	if summary["creations"] != float64(1) || summary["modifications"] != float64(1) {
		t.Errorf("summary = %v", summary)
	}
	// The output is the re-encoded document: exactly the closed field set.
	wantFields := []string{"schemaVersion", "kind", "receipt", "issuedAt", "expiresAt", "validitySeconds", "sourceContentRevision", "targetContentRevision", "structureRevision", "changeSetHash", "summary", "details", "nextCursor"}
	if len(document) != len(wantFields) {
		t.Errorf("stdout document has %d fields, want %d: %v", len(document), len(wantFields), document)
	}
	for _, name := range wantFields {
		if _, ok := document[name]; !ok {
			t.Errorf("stdout document lacks field %q", name)
		}
	}
}

// TestDiffPreviewExplicitBasis pins the explicit-basis path: all three flags
// skip the environments read and declare the given revisions.
func TestDiffPreviewExplicitBasis(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	_, _, err := executeCommand(deps, []string{
		"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod",
		"--source-content-revision", "7", "--target-content-revision", "8", "--structure-revision", "9",
	})
	if err != nil {
		t.Fatalf("diff preview with explicit basis: %v", err)
	}
	if mux.countPath("/v1/applications/acme/environments") != 0 {
		t.Error("explicit basis flags still triggered an environments read")
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(mux.lastRequest(t).body), &body); err != nil {
		t.Fatalf("preview body is not JSON: %v", err)
	}
	if body["sourceContentRevision"] != "7" || body["targetContentRevision"] != "8" || body["structureRevision"] != "9" {
		t.Errorf("declared basis = %v, want 7/8/9", body)
	}
}

// TestDiffPreviewPartialBasisIsUsageError pins the all-or-none basis rule.
func TestDiffPreviewPartialBasisIsUsageError(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	_, _, code := executeWithExitCode(deps, []string{
		"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod",
		"--source-content-revision", "7",
	})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (partial basis flags)", code, client.ExitUsage)
	}
	if len(mux.requests) != 0 {
		t.Error("a usage error reached the network")
	}
}

// TestDiffPreviewReplayGolden pins the cli-preview-replay wrapper: a
// replayed preview prints the wrapper and never a receipt token.
func TestDiffPreviewReplayGolden(t *testing.T) {
	mux := newReviewMockMux(t)
	mux.previewDocument = `{
  "schemaVersion": 1,
  "kind": "idempotent-replay",
  "operation": "previewDiff",
  "originalStatus": 200,
  "summary": {"receiptRedacted": true},
  "record": {"idempotencyKey": "01ARZ3NDEKTSV4RRFFQ69G5FAV", "payloadHash": "sha256:abc", "completedAt": "2026-01-01T00:00:00Z", "expiresAt": "2027-01-01T00:00:00Z"},
  "resultExpired": false
}`
	mux.previewHeaders = map[string]string{"Idempotency-Replayed": "true"}
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	_, _, err := executeCommand(deps, []string{
		"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod",
		"--source-content-revision", "3", "--target-content-revision", "5", "--structure-revision", "2",
		"--idempotency-key", "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	})
	if err != nil {
		t.Fatalf("diff preview replay: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if document["kind"] != "cli-preview-replay" || document["replayed"] != true {
		t.Errorf("stdout = %v, want the cli-preview-replay wrapper", document)
	}
	if strings.Contains(stdout.String(), goldenReceipt) {
		t.Error("the replay output carries a receipt token — replays must never return the raw capability")
	}
}

// TestDiffReviewGolden pins the golden stdout shape of `diff review` (one
// values page) and the receipt header.
func TestDiffReviewGolden(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	_, _, err := executeCommand(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt,
	})
	if err != nil {
		t.Fatalf("diff review: %v", err)
	}
	request := mux.lastRequest(t)
	if request.path != "/v1/applications/acme/diffs:preview/values" {
		t.Errorf("path = %q, want the review values route", request.path)
	}
	if request.receipt != goldenReceipt {
		t.Errorf("X-I18N-Receipt = %q, want the session receipt", request.receipt)
	}
	if !strings.Contains(request.rawQuery, "source=dev") || !strings.Contains(request.rawQuery, "target=prod") {
		t.Errorf("rawQuery = %q, want source and target", request.rawQuery)
	}
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if document["kind"] != "diff-preview-value-page" {
		t.Errorf("stdout kind = %v, want diff-preview-value-page", document["kind"])
	}
}

// TestDiffReviewAllNDJSON pins the --all NDJSON framing: one detail per line
// plus exactly one cursor trailer with a nil cursor at exhaustion.
func TestDiffReviewAllNDJSON(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	_, _, err := executeCommand(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--all", "--output", "ndjson",
	})
	if err != nil {
		t.Fatalf("diff review --all ndjson: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("NDJSON lines = %d, want 1 detail + 1 trailer:\n%s", len(lines), stdout.String())
	}
	var detail client.DiffDetail
	if err := json.Unmarshal([]byte(lines[0]), &detail); err != nil {
		t.Fatalf("detail line is not JSON: %v", err)
	}
	if detail.TranslationKey != "greeting" {
		t.Errorf("detail key = %q, want greeting", detail.TranslationKey)
	}
	var trailer client.DetailCursorTrailer
	if err := json.Unmarshal([]byte(lines[1]), &trailer); err != nil {
		t.Fatalf("trailer line is not JSON: %v", err)
	}
	if trailer.Kind != client.DetailCursorTrailerKind || trailer.NextCursor != nil {
		t.Errorf("trailer = %+v, want the diff-detail-cursor kind with a nil cursor", trailer)
	}
}

// TestDiffReviewRequiresReceipt pins the receipt enforcement on the review
// command.
func TestDiffReviewRequiresReceipt(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	_, _, code := executeWithExitCode(deps, []string{"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod"})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (missing --receipt)", code, client.ExitUsage)
	}
	if len(mux.requests) != 0 {
		t.Error("a receipt-less review reached the network")
	}
}

// TestCopyPreviousPreviewGolden pins the copy preview: the predecessor
// resolution from the fresh environments read (dev at position 1 for prod at
// position 2) and the golden document shape.
func TestCopyPreviousPreviewGolden(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	_, _, err := executeCommand(deps, []string{"copy-previous", "preview", "--app", "acme", "--env", "prod"})
	if err != nil {
		t.Fatalf("copy-previous preview: %v", err)
	}
	request := mux.lastRequest(t)
	if request.path != "/v1/applications/acme/environments/prod/copy-previous:preview" {
		t.Errorf("path = %q", request.path)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(request.body), &body); err != nil {
		t.Fatalf("preview body is not JSON: %v", err)
	}
	// The source revision is the immediate predecessor's (dev = position 1).
	if body["sourceContentRevision"] != "3" || body["targetContentRevision"] != "5" || body["structureRevision"] != "2" {
		t.Errorf("declared basis = %v, want predecessor dev revisions 3/5/2", body)
	}
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if document["kind"] != "copy-preview" || document["receipt"] != goldenReceipt {
		t.Errorf("stdout kind/receipt = %v/%v", document["kind"], document["receipt"])
	}
}

// TestCopyPreviousPreviewNoPredecessor pins the first-environment target:
// the CLI mirrors the server's registered 400 answer (exit 8) without a
// network call to the preview route.
func TestCopyPreviousPreviewNoPredecessor(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	_, stderr, code := executeWithExitCode(deps, []string{"copy-previous", "preview", "--app", "acme", "--env", "dev"})
	if code != client.ExitValidationFailed {
		t.Errorf("exit code = %d, want %d (the server's 400 validation_failed mapping)", code, client.ExitValidationFailed)
	}
	if !strings.Contains(stderr, "no immediate predecessor") {
		t.Errorf("stderr = %q, want the no-predecessor guidance", stderr)
	}
	if mux.countPath("/v1/applications/acme/environments/dev/copy-previous:preview") != 0 {
		t.Error("the preview route was called for a predecessor-less target")
	}
}

// TestCopyPreviousContinuation pins the continuation request shape: the
// cursor in the query, the receipt header, and a FRESH generated key when
// --idempotency-key is omitted.
func TestCopyPreviousContinuation(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	_, _, err := executeCommand(deps, []string{
		"copy-previous", "preview", "--app", "acme", "--env", "prod",
		"--cursor", "cursor-abc", "--receipt", goldenReceipt,
		"--source-content-revision", "3", "--target-content-revision", "5", "--structure-revision", "2",
	})
	if err != nil {
		t.Fatalf("copy-previous continuation: %v", err)
	}
	request := mux.lastRequest(t)
	if !strings.Contains(request.rawQuery, "cursor=cursor-abc") {
		t.Errorf("rawQuery = %q, want the cursor", request.rawQuery)
	}
	if request.receipt != goldenReceipt {
		t.Errorf("X-I18N-Receipt = %q, want the session receipt", request.receipt)
	}
	if request.idempotencyKey == "" {
		t.Error("Idempotency-Key is empty — a continuation must carry a fresh generated key")
	}
	if err := client.ValidateULID(request.idempotencyKey); err != nil {
		t.Errorf("generated key %q is not a canonical ULID: %v", request.idempotencyKey, err)
	}
}

// TestCopyPreviousContinuationRequiresReceipt pins the continuation receipt
// rule.
func TestCopyPreviousContinuationRequiresReceipt(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	_, _, code := executeWithExitCode(deps, []string{
		"copy-previous", "preview", "--app", "acme", "--env", "prod", "--cursor", "cursor-abc",
	})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (continuation without --receipt)", code, client.ExitUsage)
	}
	if len(mux.requests) != 0 {
		t.Error("a receipt-less continuation reached the network")
	}
}

// TestCopyPreviousApplyGolden pins the apply: the exact CJSONv1 body bytes,
// the receipt and key headers, and the golden mutation-result output.
func TestCopyPreviousApplyGolden(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	_, _, err := executeCommand(deps, []string{
		"copy-previous", "apply", "--app", "acme", "--env", "prod", "--receipt", goldenReceipt,
		"--source-content-revision", "3", "--target-content-revision", "5",
		"--structure-revision", "2",
		"--change-set-hash", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"--idempotency-key", "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	})
	if err != nil {
		t.Fatalf("copy-previous apply: %v", err)
	}
	request := mux.lastRequest(t)
	if request.path != "/v1/applications/acme/environments/prod/copy-previous:apply" {
		t.Errorf("path = %q", request.path)
	}
	if request.rawQuery != "" {
		t.Errorf("rawQuery = %q, want no query on an apply", request.rawQuery)
	}
	if request.contentType != client.CanonicalJSONMediaType {
		t.Errorf("Content-Type = %q, want the canonical JSON media type", request.contentType)
	}
	wantBody := `{"changeSetHash":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","kind":"copy-apply","schemaVersion":1,"sourceContentRevision":"3","structureRevision":"2","targetContentRevision":"5"}`
	if request.body != wantBody {
		t.Errorf("body = %s, want the exact CJSONv1 bytes %s", request.body, wantBody)
	}
	if request.receipt != goldenReceipt || request.idempotencyKey != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("receipt/key = %q/%q", request.receipt, request.idempotencyKey)
	}
	// H-2/H-7: the apply result prints as the cli-apply-result wrapper that
	// ALWAYS carries the ULID key used, wrapping the full-shape mutation
	// result (revisions and hashes visible per H-7).
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if document["kind"] != "cli-apply-result" {
		t.Errorf("stdout kind = %v, want cli-apply-result", document["kind"])
	}
	if document["idempotencyKey"] != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("idempotencyKey = %v, want the ULID key used", document["idempotencyKey"])
	}
	if document["replayed"] != false {
		t.Errorf("replayed = %v, want false on a first execution", document["replayed"])
	}
	result, ok := document["result"].(map[string]any)
	if !ok || result["kind"] != "mutation-result" {
		t.Errorf("result = %v, want the wrapped mutation-result document", document["result"])
	}
}

// TestCopyPreviousApplyRequiresReceipt pins the never-bypass-review rule at
// the command layer: an apply without --receipt is a usage error (exit 2)
// before any network call.
func TestCopyPreviousApplyRequiresReceipt(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	_, _, code := executeWithExitCode(deps, []string{
		"copy-previous", "apply", "--app", "acme", "--env", "prod",
		"--source-content-revision", "3", "--target-content-revision", "5",
		"--structure-revision", "2",
		"--change-set-hash", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (apply without --receipt)", code, client.ExitUsage)
	}
	if len(mux.requests) != 0 {
		t.Error("a receipt-less apply reached the network — review must never be bypassed")
	}
}

// TestCopyPreviousApplyMalformedReceipt pins the receipt grammar validation.
func TestCopyPreviousApplyMalformedReceipt(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	_, _, code := executeWithExitCode(deps, []string{
		"copy-previous", "apply", "--app", "acme", "--env", "prod", "--receipt", "r1_short",
		"--source-content-revision", "3", "--target-content-revision", "5",
		"--structure-revision", "2",
		"--change-set-hash", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (malformed receipt)", code, client.ExitUsage)
	}
	if len(mux.requests) != 0 {
		t.Error("a malformed-receipt apply reached the network")
	}
}

// TestCopyPreviousApplyConflictGuidance pins the 409 handling: the exit code
// stays 6 and the stderr envelope carries the fresh-preview guidance.
func TestCopyPreviousApplyConflictGuidance(t *testing.T) {
	mux := newReviewMockMux(t)
	mux.applyStatus = 409
	mux.applyDocument = `{"schemaVersion":1,"kind":"error","error":{"status":409,"code":"receipt_stale","message":"the receipt no longer matches the current state","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAW","retryable":false,"details":[]}}`
	mux.applyHeaders = map[string]string{"Content-Type": "application/vnd.i18n.error+json; schema=1"}
	deps, _, _ := depsWithServer(t, mux.server.URL)
	_, stderr, code := executeWithExitCode(deps, []string{
		"copy-previous", "apply", "--app", "acme", "--env", "prod", "--receipt", goldenReceipt,
		"--source-content-revision", "3", "--target-content-revision", "5",
		"--structure-revision", "2",
		"--change-set-hash", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if code != client.ExitConflict {
		t.Errorf("exit code = %d, want %d (409)", code, client.ExitConflict)
	}
	if !strings.Contains(stderr, "fresh preview") {
		t.Errorf("stderr = %q, want the fresh-preview guidance", stderr)
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
		t.Fatalf("stderr is not the cli-error envelope: %v\n%s", err, stderr)
	}
	if envelope["kind"] != "cli-error" {
		t.Errorf("stderr kind = %v, want cli-error", envelope["kind"])
	}
}

// TestCopyPreviousApplyExpiredGuidance pins the 410 handling: exit 7 with the
// fresh-key guidance.
func TestCopyPreviousApplyExpiredGuidance(t *testing.T) {
	mux := newReviewMockMux(t)
	mux.applyStatus = 410
	mux.applyDocument = `{"schemaVersion":1,"kind":"error","error":{"status":410,"code":"idempotency_key_expired","message":"the idempotency key expired","requestId":"01ARZ3NDEKTSV4RRFFQ69G5FAW","retryable":false,"details":[]}}`
	mux.applyHeaders = map[string]string{"Content-Type": "application/vnd.i18n.error+json; schema=1"}
	deps, _, _ := depsWithServer(t, mux.server.URL)
	_, stderr, code := executeWithExitCode(deps, []string{
		"copy-previous", "apply", "--app", "acme", "--env", "prod", "--receipt", goldenReceipt,
		"--source-content-revision", "3", "--target-content-revision", "5",
		"--structure-revision", "2",
		"--change-set-hash", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if code != client.ExitGone {
		t.Errorf("exit code = %d, want %d (410)", code, client.ExitGone)
	}
	if !strings.Contains(stderr, "fresh ULID") {
		t.Errorf("stderr = %q, want the fresh-ULID guidance", stderr)
	}
}

// TestCopyPreviousApplyReplayGolden pins the replayed-apply wrapper: the
// cli-apply-result document with replayed:true wrapping the idempotent-replay
// envelope, still carrying the ULID key (H-2).
func TestCopyPreviousApplyReplayGolden(t *testing.T) {
	mux := newReviewMockMux(t)
	mux.applyDocument = `{"schemaVersion":1,"kind":"idempotent-replay","operation":"applyPreviousCopy","originalStatus":200,"summary":{"resourceType":"environment","state":"replaced"},"record":{"idempotencyKey":"01ARZ3NDEKTSV4RRFFQ69G5FAV","payloadHash":"sha256:abc","completedAt":"2026-01-01T00:00:00Z","expiresAt":"2027-01-01T00:00:00Z"},"resultExpired":false}`
	mux.applyHeaders = map[string]string{"Idempotency-Replayed": "true"}
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	_, _, err := executeCommand(deps, []string{
		"copy-previous", "apply", "--app", "acme", "--env", "prod", "--receipt", goldenReceipt,
		"--source-content-revision", "3", "--target-content-revision", "5",
		"--structure-revision", "2",
		"--change-set-hash", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"--idempotency-key", "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	})
	if err != nil {
		t.Fatalf("copy-previous apply replay: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if document["kind"] != "cli-apply-result" || document["replayed"] != true {
		t.Errorf("stdout = %v, want the cli-apply-result wrapper with replayed:true", document)
	}
	if document["idempotencyKey"] != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("idempotencyKey = %v, want the ULID key used", document["idempotencyKey"])
	}
	result, ok := document["result"].(map[string]any)
	if !ok || result["kind"] != "idempotent-replay" {
		t.Errorf("result = %v, want the wrapped idempotent-replay document", document["result"])
	}
}

// TestCopyPreviousApplyRefreshUnchanged pins the post-apply snapshot refresh
// on a 304: the file is untouched and the wrapper reports "unchanged".
func TestCopyPreviousApplyRefreshUnchanged(t *testing.T) {
	mux := newReviewMockMux(t)
	mux.exportStatus = 304
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	dir := t.TempDir()
	snapshotFile := filepath.Join(dir, "snapshot.json")
	if err := os.WriteFile(snapshotFile, []byte(`{"held":true}`), 0o600); err != nil {
		t.Fatalf("write held snapshot: %v", err)
	}
	_, _, err := executeCommand(deps, []string{
		"copy-previous", "apply", "--app", "acme", "--env", "prod", "--receipt", goldenReceipt,
		"--source-content-revision", "3", "--target-content-revision", "5",
		"--structure-revision", "2",
		"--change-set-hash", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"--refresh-snapshot", snapshotFile, "--if-none-match", `"v1-deadbeef"`,
	})
	if err != nil {
		t.Fatalf("copy-previous apply with refresh: %v", err)
	}
	// The conditional GET carried the held ETag.
	exportRequest := mux.lastRequest(t)
	if exportRequest.path != "/v1/applications/acme/environments/prod/export" {
		t.Errorf("last request path = %q, want the export route", exportRequest.path)
	}
	if exportRequest.ifNoneMatch != `"v1-deadbeef"` {
		t.Errorf("If-None-Match = %q, want the held ETag", exportRequest.ifNoneMatch)
	}
	// The held file is untouched.
	held, err := os.ReadFile(snapshotFile)
	if err != nil {
		t.Fatalf("read held snapshot: %v", err)
	}
	if string(held) != `{"held":true}` {
		t.Errorf("held snapshot = %q, want it untouched on a 304", held)
	}
	// H-2: TWO documents — the apply result FIRST, then the refresh outcome.
	documents := decodeJSONStream(t, stdout.String())
	if len(documents) != 2 {
		t.Fatalf("stdout documents = %d, want 2 (apply result + refresh):\n%s", len(documents), stdout.String())
	}
	if documents[0]["kind"] != "cli-apply-result" {
		t.Errorf("first document kind = %v, want cli-apply-result (the apply result prints FIRST)", documents[0]["kind"])
	}
	refresh := documents[1]
	if refresh["kind"] != "cli-snapshot-refresh" {
		t.Errorf("second document kind = %v, want cli-snapshot-refresh", refresh["kind"])
	}
	if refresh["status"] != "unchanged" {
		t.Errorf("snapshotRefresh = %v, want status unchanged", refresh)
	}
}

// TestCopyPreviousApplyRefreshUpdated pins the post-apply snapshot refresh on
// a 200: the file is atomically replaced and the wrapper reports "updated"
// with the new revision vector.
func TestCopyPreviousApplyRefreshUpdated(t *testing.T) {
	mux := newReviewMockMux(t)
	mux.exportBody = `{"schemaVersion":1,"kind":"snapshot","fresh":true}`
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	dir := t.TempDir()
	snapshotFile := filepath.Join(dir, "snapshot.json")
	if err := os.WriteFile(snapshotFile, []byte(`{"held":true}`), 0o600); err != nil {
		t.Fatalf("write held snapshot: %v", err)
	}
	_, _, err := executeCommand(deps, []string{
		"copy-previous", "apply", "--app", "acme", "--env", "prod", "--receipt", goldenReceipt,
		"--source-content-revision", "3", "--target-content-revision", "5",
		"--structure-revision", "2",
		"--change-set-hash", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"--refresh-snapshot", snapshotFile, "--if-none-match", `"v1-deadbeef"`,
	})
	if err != nil {
		t.Fatalf("copy-previous apply with refresh: %v", err)
	}
	updated, err := os.ReadFile(snapshotFile)
	if err != nil {
		t.Fatalf("read refreshed snapshot: %v", err)
	}
	if string(updated) != `{"schemaVersion":1,"kind":"snapshot","fresh":true}` {
		t.Errorf("refreshed snapshot = %q, want the fresh body", updated)
	}
	// P4-009 fix round spec minor: no temp-file litter (unique CreateTemp
	// names, cleaned up on success and failure).
	matches, err := filepath.Glob(snapshotFile + ".tmp-*")
	if err != nil || len(matches) != 0 {
		t.Errorf("temp files left behind: %v (err %v)", matches, err)
	}
	// H-2: TWO documents — the apply result FIRST, then the refresh outcome.
	documents := decodeJSONStream(t, stdout.String())
	if len(documents) != 2 {
		t.Fatalf("stdout documents = %d, want 2 (apply result + refresh):\n%s", len(documents), stdout.String())
	}
	if documents[0]["kind"] != "cli-apply-result" {
		t.Errorf("first document kind = %v, want cli-apply-result (the apply result prints FIRST)", documents[0]["kind"])
	}
	refresh := documents[1]
	if refresh["kind"] != "cli-snapshot-refresh" || refresh["status"] != "updated" || refresh["contentRevision"] != "6" || refresh["etag"] != `"v1-cafebabe"` {
		t.Errorf("snapshotRefresh = %v, want updated with revision 6 and the new etag", refresh)
	}
}

// TestExactReplacePreviewGolden pins the exact-replace preview: the stdin
// payload forwarded byte-exact with the canonical media type.
func TestExactReplacePreviewGolden(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	payload := `{"schemaVersion":1,"kind":"desired-state","target":{"application":"acme","environment":"prod"},"expectedContentRevision":"5","expectedStructureRevision":"2","locales":["en"],"namespaces":[{"slug":"app","keys":[]}]}`
	root := newRootCommandWithDeps("test", deps)
	root.SetOut(deps.out.stdout)
	root.SetErr(deps.out.stderr)
	root.SetArgs([]string{"exact-replace", "preview", "--app", "acme", "--env", "prod", "--stdin"})
	root.SetIn(strings.NewReader(payload))
	if err := root.Execute(); err != nil {
		t.Fatalf("exact-replace preview: %v", err)
	}
	request := mux.lastRequest(t)
	if request.path != "/v1/applications/acme/environments/prod/exact-replace:preview" {
		t.Errorf("path = %q", request.path)
	}
	if request.contentType != client.CanonicalJSONMediaType {
		t.Errorf("Content-Type = %q, want the canonical JSON media type", request.contentType)
	}
	if request.body != payload {
		t.Errorf("body = %q, want the exact stdin bytes", request.body)
	}
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if document["kind"] != "exact-replace-preview" || document["desiredPayloadHash"] == nil {
		t.Errorf("stdout = %v, want the exact-replace-preview document with the payload hash", document)
	}
	if _, ok := document["sourceContentRevision"]; ok {
		t.Error("the exact-replace preview output carries a sourceContentRevision — exact replace has no source")
	}
}

// TestExactReplaceApplyGolden pins the exact-replace apply: the same bytes
// forwarded with the receipt, and the input validation (file/stdin
// exclusivity).
func TestExactReplaceApplyGolden(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	payload := `{"schemaVersion":1,"kind":"desired-state"}`
	root := newRootCommandWithDeps("test", deps)
	root.SetOut(deps.out.stdout)
	root.SetErr(deps.out.stderr)
	root.SetArgs([]string{"exact-replace", "apply", "--app", "acme", "--env", "prod", "--receipt", goldenReceipt, "--stdin", "--idempotency-key", "01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	root.SetIn(strings.NewReader(payload))
	if err := root.Execute(); err != nil {
		t.Fatalf("exact-replace apply: %v", err)
	}
	request := mux.lastRequest(t)
	if request.path != "/v1/applications/acme/environments/prod/exact-replace:apply" {
		t.Errorf("path = %q", request.path)
	}
	if request.body != payload {
		t.Errorf("body = %q, want the exact stdin bytes", request.body)
	}
	if request.receipt != goldenReceipt {
		t.Errorf("X-I18N-Receipt = %q, want the session receipt", request.receipt)
	}
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if document["kind"] != "cli-apply-result" {
		t.Errorf("stdout kind = %v, want cli-apply-result", document["kind"])
	}
	if document["idempotencyKey"] != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("idempotencyKey = %v, want the ULID key used", document["idempotencyKey"])
	}
}

// TestExactReplaceInputValidation pins the --file/--stdin exclusivity and the
// required input.
func TestExactReplaceInputValidation(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	// Neither --file nor --stdin.
	_, _, code := executeWithExitCode(deps, []string{"exact-replace", "preview", "--app", "acme", "--env", "prod"})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (no input source)", code, client.ExitUsage)
	}
	// Both --file and --stdin.
	dir := t.TempDir()
	file := filepath.Join(dir, "desired.json")
	if err := os.WriteFile(file, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write desired file: %v", err)
	}
	_, _, code = executeWithExitCode(deps, []string{"exact-replace", "preview", "--app", "acme", "--env", "prod", "--file", file, "--stdin"})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (both input sources)", code, client.ExitUsage)
	}
	if len(mux.requests) != 0 {
		t.Error("an input-validation failure reached the network")
	}
}

// TestExactReplaceApplyRequiresReceipt pins the never-bypass-review rule on
// the exact-replace apply.
func TestExactReplaceApplyRequiresReceipt(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	dir := t.TempDir()
	file := filepath.Join(dir, "desired.json")
	if err := os.WriteFile(file, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write desired file: %v", err)
	}
	_, _, code := executeWithExitCode(deps, []string{"exact-replace", "apply", "--app", "acme", "--env", "prod", "--file", file})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (apply without --receipt)", code, client.ExitUsage)
	}
	if len(mux.requests) != 0 {
		t.Error("a receipt-less exact-replace apply reached the network")
	}
}

// TestCopyPreviousPreviewAllCollection pins the --all walk: every
// continuation carries a fresh key and the current receipt, and the collected
// document carries the FINAL re-issued receipt.
func TestCopyPreviousPreviewAllCollection(t *testing.T) {
	// A mock that answers page 1 with a nextCursor and page 2 (the
	// continuation) with a re-issued receipt and no cursor.
	var requests []recordedCLIRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, recordedCLIRequest{
			method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery,
			idempotencyKey: r.Header.Get("Idempotency-Key"), receipt: r.Header.Get("X-I18N-Receipt"),
			body: string(body),
		})
		w.Header().Set("Content-Type", "application/vnd.i18n.canonical+json; schema=1")
		w.Header().Set("Idempotency-Replayed", "false")
		if r.URL.Path == "/v1/applications/acme/environments" {
			_, _ = w.Write([]byte(goldenEnvironmentsList))
			return
		}
		if strings.Contains(r.URL.RawQuery, "cursor=page2") {
			// The continuation: a re-issued receipt, no further cursor.
			_, _ = w.Write([]byte(strings.Replace(goldenDiffPreviewDocument, goldenReceipt, "r1_"+strings.Repeat("b", 43), 1)))
			return
		}
		// The first page: a nextCursor.
		_, _ = w.Write([]byte(strings.Replace(goldenDiffPreviewDocument, `"nextCursor": null`, `"nextCursor": "page2"`, 1)))
	}))
	t.Cleanup(server.Close)

	deps, stdout, _ := depsWithServer(t, server.URL)
	_, _, err := executeCommand(deps, []string{"copy-previous", "preview", "--app", "acme", "--env", "prod", "--all"})
	if err != nil {
		t.Fatalf("copy-previous preview --all: %v", err)
	}
	// Two preview requests: the first page and one continuation.
	previewRequests := 0
	for _, request := range requests {
		if request.path == "/v1/applications/acme/environments/prod/copy-previous:preview" {
			previewRequests++
		}
	}
	if previewRequests != 2 {
		t.Errorf("preview requests = %d, want 2 (first page + one continuation)", previewRequests)
	}
	// The continuation carried the cursor, the first receipt, and a DIFFERENT
	// (fresh) key than the first page.
	var first, second recordedCLIRequest
	for _, request := range requests {
		if request.path != "/v1/applications/acme/environments/prod/copy-previous:preview" {
			continue
		}
		if first.path == "" {
			first = request
		} else {
			second = request
		}
	}
	if !strings.Contains(second.rawQuery, "cursor=page2") {
		t.Errorf("continuation rawQuery = %q, want the cursor", second.rawQuery)
	}
	if second.receipt != goldenReceipt {
		t.Errorf("continuation receipt = %q, want the first page's receipt", second.receipt)
	}
	if first.idempotencyKey == "" || second.idempotencyKey == "" || first.idempotencyKey == second.idempotencyKey {
		t.Errorf("keys first/second = %q/%q, want two distinct fresh keys", first.idempotencyKey, second.idempotencyKey)
	}
	// The collected document carries the FINAL (re-issued) receipt.
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if document["kind"] != "cli-preview-collection" || document["flow"] != "copy-previous" {
		t.Errorf("stdout = %v, want the cli-preview-collection wrapper", document)
	}
	if document["receipt"] != "r1_"+strings.Repeat("b", 43) {
		t.Errorf("collected receipt = %v, want the re-issued receipt", document["receipt"])
	}
	if document["pages"] != float64(2) {
		t.Errorf("pages = %v, want 2", document["pages"])
	}
}

// TestReviewCommandsHelp pins the CLT-004 help/examples contract: every new
// command renders help with usage and examples.
func TestReviewCommandsHelp(t *testing.T) {
	deps, _, _ := testDeps(t)
	for _, args := range [][]string{
		{"diff", "--help"},
		{"diff", "preview", "--help"},
		{"diff", "review", "--help"},
		{"copy-previous", "--help"},
		{"copy-previous", "preview", "--help"},
		{"copy-previous", "apply", "--help"},
		{"exact-replace", "--help"},
		{"exact-replace", "preview", "--help"},
		{"exact-replace", "apply", "--help"},
	} {
		root := newRootCommandWithDeps("test", deps)
		root.SetArgs(args)
		var output strings.Builder
		root.SetOut(&output)
		if err := root.Execute(); err != nil {
			t.Errorf("%v help: %v", args, err)
			continue
		}
		text := output.String()
		if !strings.Contains(text, "Usage:") {
			t.Errorf("%v help lacks a Usage section", args)
		}
		if !strings.Contains(text, "i18nctl") {
			t.Errorf("%v help lacks examples naming i18nctl", args)
		}
	}
}

// TestDiffPreviewValidatesInputBeforeNetwork pins the client-side grammar
// validation: malformed slugs and orders fail with exit 2 before any network
// call.
func TestDiffPreviewValidatesInputBeforeNetwork(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	for name, args := range map[string][]string{
		"bad app slug":   {"diff", "preview", "--app", "Acme", "--source", "dev", "--target", "prod"},
		"identical pair": {"diff", "preview", "--app", "acme", "--source", "dev", "--target", "dev"},
		"bad order":      {"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod", "--order", "sideways"},
		"bad limit":      {"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod", "--limit", "1001"},
		// P4-009 fix round ux minor: diff preview registers no --cursor or
		// --receipt flags at all — cobra rejects them as unknown (exit 2)
		// instead of silently dropping them.
		"cursor on diff preview":  {"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod", "--cursor", "c"},
		"receipt on diff preview": {"diff", "preview", "--app", "acme", "--source", "dev", "--target", "prod", "--receipt", goldenReceipt},
	} {
		_, _, code := executeWithExitCode(deps, args)
		if code != client.ExitUsage {
			t.Errorf("%s: exit code = %d, want %d", name, code, client.ExitUsage)
		}
	}
	if len(mux.requests) != 0 {
		t.Error("a validation failure reached the network")
	}
}

// TestDiffReviewExportFlagValidation pins the --export closed query set at
// the command layer.
func TestDiffReviewExportFlagValidation(t *testing.T) {
	mux := newReviewMockMux(t)
	mux.reviewPageDocument = `{
  "schemaVersion": 1,
  "kind": "diff-preview-export",
  "application": "acme",
  "source": "dev",
  "target": "prod",
  "locales": ["en"],
  "namespaces": ["app"],
  "summary": {"creations": 1, "deletions": 0, "modifications": 0, "unchanged": 0},
  "details": [],
  "keys": [],
  "sourceContentRevision": "3",
  "targetContentRevision": "5",
  "structureRevision": "2",
  "changeSetHash": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}`
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	// --export with --limit is a usage error.
	_, _, code := executeWithExitCode(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--export", "--limit", "5",
	})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (--export with --limit)", code, client.ExitUsage)
	}
	// --export alone answers the full export document.
	_, _, err := executeCommand(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--export",
	})
	if err != nil {
		t.Fatalf("diff review --export: %v", err)
	}
	request := mux.lastRequest(t)
	if request.path != "/v1/applications/acme/diffs:preview/export" {
		t.Errorf("path = %q, want the export route", request.path)
	}
	if strings.Contains(request.rawQuery, "limit") {
		t.Errorf("rawQuery = %q, want no limit on the export route", request.rawQuery)
	}
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if document["kind"] != "diff-preview-export" {
		t.Errorf("stdout kind = %v, want diff-preview-export", document["kind"])
	}
	// --keys with --export is mutually exclusive.
	_, _, code = executeWithExitCode(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--keys", "--export",
	})
	if code != client.ExitUsage {
		t.Errorf("exit code = %d, want %d (--keys with --export)", code, client.ExitUsage)
	}
}

// TestDiffReviewAllJSON pins the --all JSON collection shape (the
// cli-diff-review wrapper with the collected items and a nil cursor).
func TestDiffReviewAllJSON(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	_, _, err := executeCommand(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--all",
	})
	if err != nil {
		t.Fatalf("diff review --all: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if document["kind"] != "cli-diff-review" || document["receipt"] != goldenReceipt {
		t.Errorf("stdout = %v, want the cli-diff-review wrapper with the receipt", document)
	}
	if document["nextCursor"] != nil {
		t.Errorf("nextCursor = %v, want nil at exhaustion", document["nextCursor"])
	}
	items, ok := document["items"].([]any)
	if !ok || len(items) != 1 {
		t.Errorf("items = %v, want the collected details", document["items"])
	}
}

// TestDiffReviewNDJSONRejectedOnKeysExport pins the NDJSON format rule: the
// ndjson format is supported on the value-details inspection only.
func TestDiffReviewNDJSONRejectedOnKeysExport(t *testing.T) {
	mux := newReviewMockMux(t)
	deps, _, _ := depsWithServer(t, mux.server.URL)
	for name, extra := range map[string][]string{
		"keys":   {"--keys"},
		"export": {"--export"},
	} {
		args := []string{
			"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
			"--receipt", goldenReceipt, "--output", "ndjson",
		}
		args = append(args, extra...)
		_, _, code := executeWithExitCode(deps, args)
		if code != client.ExitUsage {
			t.Errorf("%s: exit code = %d, want %d (ndjson rejected)", name, code, client.ExitUsage)
		}
	}
	if len(mux.requests) != 0 {
		t.Error("a rejected ndjson request reached the network")
	}
}

// TestDiffReviewKeysGolden pins the --keys inspection path.
func TestDiffReviewKeysGolden(t *testing.T) {
	mux := newReviewMockMux(t)
	mux.reviewPageDocument = `{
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
	deps, stdout, _ := depsWithServer(t, mux.server.URL)
	_, _, err := executeCommand(deps, []string{
		"diff", "review", "--app", "acme", "--source", "dev", "--target", "prod",
		"--receipt", goldenReceipt, "--keys",
	})
	if err != nil {
		t.Fatalf("diff review --keys: %v", err)
	}
	if mux.lastRequest(t).path != "/v1/applications/acme/diffs:preview/keys" {
		t.Errorf("path = %q, want the keys route", mux.lastRequest(t).path)
	}
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if document["kind"] != "diff-preview-key-page" {
		t.Errorf("stdout kind = %v, want diff-preview-key-page", document["kind"])
	}
}

// TestMainHelpListsReviewCommands pins the root help discoverability of the
// new command families.
func TestMainHelpListsReviewCommands(t *testing.T) {
	deps, _, _ := testDeps(t)
	root := newRootCommandWithDeps("test", deps)
	root.SetArgs([]string{"--help"})
	var output strings.Builder
	root.SetOut(&output)
	if err := root.Execute(); err != nil {
		t.Fatalf("root help: %v", err)
	}
	for _, name := range []string{"diff", "copy-previous", "exact-replace"} {
		if !strings.Contains(output.String(), name) {
			t.Errorf("root help lacks the %q command", name)
		}
	}
}
