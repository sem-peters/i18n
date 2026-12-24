package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"regexp"
)

// review.go implements the P4-009 CLI diff/copy/replace client methods
// (requirements CLT-003, CLT-004, DFF-004, API-008): the receipt-bound
// preview family (POST diffs:preview, POST copy-previous:preview, POST
// exact-replace:preview), the receipt-bound review presentations (GET
// diffs:preview/values|keys|export), the applies (POST copy-previous:apply,
// POST exact-replace:apply), the P3-001 conditional snapshot refresh
// (If-None-Match/304/200), and the structure environments read the CLI uses
// to declare a fresh preview basis. Every method mirrors the mounted server
// handlers in internal/api/translationapi (diff.go, copy.go,
// exact_replace.go, export.go) and internal/api/structureapi (handler.go)
// byte for byte against the published contract
// (api/openapi/v1/openapi.json, docs/contract/schemas/). The package stays
// standard-library only per ADR-0002.
//
// # Wire contracts implemented here
//
//   - Preview issuances carry Content-Type application/json (diff/copy) or
//     one of the two versioned canonical media types (exact-replace), the
//     closed query set {limit, cursor, order} with EXACT wire spellings (the
//     server hashes them — presence and spelling both matter), the
//     Idempotency-Key header, and — on cursor continuations — the
//     X-I18N-Receipt header of the review session.
//   - The receipt-bound review GETs carry the closed query set {source,
//     target, namespaceSlug?, limit?, cursor?, order?} (the full export route
//     accepts ONLY {source, target, namespaceSlug?}) and the REQUIRED
//     X-I18N-Receipt header; they are bound to previewDiff receipts, so copy
//     and exact-replace sessions paginate through their own preview
//     continuations instead (each continuation re-issues the receipt).
//   - The applies carry NO query parameters, the REQUIRED X-I18N-Receipt and
//     Idempotency-Key headers, and the exact body the preview was issued
//     over: the copy-apply-v1 canonical document (encoded here as exact
//     CJSONv1 bytes — the server validates canonical form) or the
//     exact-replace desired-state payload bytes the caller supplies.
//   - Responses are classified with the same four-case model the mutations
//     use: a first-execution document, an idempotent-replay envelope (never
//     the raw receipt token — receiptRedacted), or a structured error.

// receiptTokenPattern is the ADR-0016 receipt grammar
// (^r1_[A-Za-z0-9_-]{43}$). The client validates a caller-supplied receipt
// against it before any network call so a malformed capability fails as a
// usage error instead of a round trip the server would reject.
var receiptTokenPattern = regexp.MustCompile(`^r1_[A-Za-z0-9_-]{43}$`)

// revisionPattern mirrors the server's registered revision shape
// (internal/api/translationapi revisionPattern): a decimal string without
// leading zeros, at most 20 bytes.
var revisionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

// sha256DigestPattern mirrors canonical.ValidSha256Digest
// (^sha256:[0-9a-f]{64}$) — the changeSetHash / desiredPayloadHash wire shape.
var sha256DigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// maxPreviewResponseBytes bounds one preview or review response body the
// client reads. Preview documents carry one details page (bounded by the
// server's page-size cap); the full review export can legitimately be large,
// so the bound aligns with the export bound rather than the 32 MiB
// single-resource bound.
const maxPreviewResponseBytes = 256 << 20

// ValidReceiptToken reports whether value carries the ADR-0016 receipt
// grammar. The CLI applies commands require a receipt and validate it with
// this check before any network call (never bypass review).
func ValidReceiptToken(value string) bool {
	return receiptTokenPattern.MatchString(value)
}

// ValidRevision reports whether value carries the registered revision shape.
func ValidRevision(value string) bool {
	return len(value) <= 20 && revisionPattern.MatchString(value)
}

// ValidSha256Digest reports whether value carries the registered sha256
// digest wire shape.
func ValidSha256Digest(value string) bool {
	return sha256DigestPattern.MatchString(value)
}

// PreviewQuery is the closed query set of the three preview routes:
// exactly {limit, cursor, order}. Only the parameters the caller set are
// sent — the server hashes exact wire spellings, so presence matters and
// LimitRaw preserves the caller's exact spelling (a "007" hashes
// differently from "7").
type PreviewQuery struct {
	// Limit is the parsed page size; nil means the parameter is absent.
	Limit *int
	// LimitRaw is the exact wire spelling of limit when set (defaults to the
	// decimal rendering of Limit when empty).
	LimitRaw string
	// Order is "" (absent), "asc", or "desc".
	Order string
	// Cursor is the opaque continuation cursor; empty means absent.
	Cursor string
}

// encode renders the closed preview query set. Only set parameters appear.
func (q PreviewQuery) encode() url.Values {
	query := url.Values{}
	if q.Limit != nil {
		raw := q.LimitRaw
		if raw == "" {
			raw = fmt.Sprintf("%d", *q.Limit)
		}
		query.Set("limit", raw)
	}
	if q.Order != "" {
		query.Set("order", q.Order)
	}
	if q.Cursor != "" {
		query.Set("cursor", q.Cursor)
	}
	return query
}

// PreviewOptions carries the headers of one preview issuance.
type PreviewOptions struct {
	// IdempotencyKey is the API-008 ULID key. Empty means the client
	// generates a fresh ULID for the request.
	IdempotencyKey string
	// Receipt is the X-I18N-Receipt capability of the review session,
	// REQUIRED on cursor continuations and absent on a first page.
	Receipt string
}

// DiffPreviewRequest is the registered DiffPreviewRequest body of
// POST diffs:preview (ordinary JSON, strict-decoded by the server).
type DiffPreviewRequest struct {
	SourceEnvironmentSlug string
	TargetEnvironmentSlug string
	SourceContentRevision string
	TargetContentRevision string
	StructureRevision     string
	// NamespaceSlug is the optional scope filter; empty means absent (an
	// explicitly present empty string is schema-invalid server-side).
	NamespaceSlug string
}

// CopyPreviewRequest is the registered CopyPreviewRequest body of
// POST copy-previous:preview. The source environment is server-resolved
// (the target's immediate predecessor); the body declares the review basis.
type CopyPreviewRequest struct {
	SourceContentRevision string
	TargetContentRevision string
	StructureRevision     string
}

// DiffSummary is the registered DiffSummary wire shape: the key-level
// taxonomy counts under exactly these four field names.
type DiffSummary struct {
	Creations     int64 `json:"creations"`
	Deletions     int64 `json:"deletions"`
	Modifications int64 `json:"modifications"`
	Unchanged     int64 `json:"unchanged"`
}

// DiffValueChange is one registered DiffValueChange item: one locale's cell
// delta. SourceValue/TargetValue are nil when that side's cell is missing
// (missing versus empty stays distinct, DOM-009); the revision fields are
// nil when the side is missing. On an exact-replace preview sourceValue is
// the DESIRED cell and targetValue the CURRENT cell.
type DiffValueChange struct {
	Locale              string  `json:"locale"`
	ChangeType          string  `json:"changeType"`
	SourceValue         *string `json:"sourceValue"`
	TargetValue         *string `json:"targetValue"`
	SourceValueRevision *string `json:"sourceValueRevision"`
	TargetValueRevision *string `json:"targetValueRevision"`
}

// DiffDetail is one registered DiffDetail item: one key's namespace, key,
// key-level changeType, and its value changes. Cells of one key that span a
// page boundary appear in every page their cells touch with a PARTIAL values
// array; clients reassemble by (namespaceSlug, translationKey).
type DiffDetail struct {
	NamespaceSlug  string            `json:"namespaceSlug"`
	TranslationKey string            `json:"translationKey"`
	ChangeType     string            `json:"changeType"`
	Values         []DiffValueChange `json:"values"`
}

// PreviewDocument is the first-execution response document of the three
// preview routes (kind "diff-preview", "copy-preview", or
// "exact-replace-preview"). The exact-replace variant carries no source
// fields (DFF-007: exact replace has no source environment) and adds
// desiredPayloadHash; SourceContentRevision is nil for it.
type PreviewDocument struct {
	SchemaVersion         int          `json:"schemaVersion"`
	Kind                  string       `json:"kind"`
	Receipt               string       `json:"receipt"`
	IssuedAt              string       `json:"issuedAt"`
	ExpiresAt             string       `json:"expiresAt"`
	ValiditySeconds       int          `json:"validitySeconds"`
	SourceContentRevision *string      `json:"sourceContentRevision,omitempty"`
	TargetContentRevision string       `json:"targetContentRevision"`
	StructureRevision     string       `json:"structureRevision"`
	DesiredPayloadHash    string       `json:"desiredPayloadHash,omitempty"`
	ChangeSetHash         string       `json:"changeSetHash"`
	Summary               DiffSummary  `json:"summary"`
	Details               []DiffDetail `json:"details"`
	NextCursor            *string      `json:"nextCursor"`
}

// PreviewResult is the classified outcome of one preview issuance: a
// first-execution PreviewDocument, an idempotent-replay envelope (which
// never carries the raw receipt token), or a classified *Error.
type PreviewResult struct {
	// Document is the first-execution preview document; nil on a replay.
	Document *PreviewDocument
	// Replay is the idempotent-replay-v1 envelope; nil on a first execution.
	Replay *IdempotentReplayEnvelope
	// Replayed reports the Idempotency-Replayed response header.
	Replayed bool
}

// ReviewQuery is the closed query set of the receipt-bound review routes.
// The paged routes (values, keys) accept {source, target, namespaceSlug?,
// limit?, cursor?, order?}; the full export route accepts ONLY {source,
// target, namespaceSlug?} — Paged selects which set encode renders.
type ReviewQuery struct {
	Source        string
	Target        string
	NamespaceSlug string
	Limit         *int
	LimitRaw      string
	Cursor        string
	Order         string
	// Paged selects the paged query set (values/keys) over the export set.
	Paged bool
}

// encode renders the closed review query set for the route family.
func (q ReviewQuery) encode() url.Values {
	query := url.Values{}
	query.Set("source", q.Source)
	query.Set("target", q.Target)
	if q.NamespaceSlug != "" {
		query.Set("namespaceSlug", q.NamespaceSlug)
	}
	if q.Paged {
		if q.Limit != nil {
			raw := q.LimitRaw
			if raw == "" {
				raw = fmt.Sprintf("%d", *q.Limit)
			}
			query.Set("limit", raw)
		}
		if q.Cursor != "" {
			query.Set("cursor", q.Cursor)
		}
		if q.Order != "" {
			query.Set("order", q.Order)
		}
	}
	return query
}

// ReviewValuePage is one receipt-bound page of value-level delta details
// (kind "diff-preview-value-page").
type ReviewValuePage struct {
	SchemaVersion         int          `json:"schemaVersion"`
	Kind                  string       `json:"kind"`
	Application           string       `json:"application"`
	Source                string       `json:"source"`
	Target                string       `json:"target"`
	NamespaceSlug         string       `json:"namespaceSlug,omitempty"`
	Items                 []DiffDetail `json:"items"`
	NextCursor            *string      `json:"nextCursor"`
	SourceContentRevision string       `json:"sourceContentRevision"`
	TargetContentRevision string       `json:"targetContentRevision"`
	StructureRevision     string       `json:"structureRevision"`
	ChangeSetHash         string       `json:"changeSetHash"`
}

// ReviewKeySummary is one registered review key-summary item.
type ReviewKeySummary struct {
	NamespaceSlug   string `json:"namespaceSlug"`
	TranslationKey  string `json:"translationKey"`
	ChangeType      string `json:"changeType"`
	CreatedValues   int64  `json:"createdValues"`
	ModifiedValues  int64  `json:"modifiedValues"`
	DeletedValues   int64  `json:"deletedValues"`
	MissingValues   int64  `json:"missingValues"`
	UnchangedValues int64  `json:"unchangedValues"`
}

// ReviewKeyPage is one receipt-bound page of key-level summaries (kind
// "diff-preview-key-page").
type ReviewKeyPage struct {
	SchemaVersion         int                `json:"schemaVersion"`
	Kind                  string             `json:"kind"`
	Application           string             `json:"application"`
	Source                string             `json:"source"`
	Target                string             `json:"target"`
	NamespaceSlug         string             `json:"namespaceSlug,omitempty"`
	Items                 []ReviewKeySummary `json:"items"`
	NextCursor            *string            `json:"nextCursor"`
	SourceContentRevision string             `json:"sourceContentRevision"`
	TargetContentRevision string             `json:"targetContentRevision"`
	StructureRevision     string             `json:"structureRevision"`
	ChangeSetHash         string             `json:"changeSetHash"`
}

// ReviewExportDocument is the receipt-bound FULL diff export of a review
// session (kind "diff-preview-export").
type ReviewExportDocument struct {
	SchemaVersion         int                `json:"schemaVersion"`
	Kind                  string             `json:"kind"`
	Application           string             `json:"application"`
	Source                string             `json:"source"`
	Target                string             `json:"target"`
	Locales               []string           `json:"locales"`
	Namespaces            []string           `json:"namespaces"`
	Summary               DiffSummary        `json:"summary"`
	Details               []DiffDetail       `json:"details"`
	Keys                  []ReviewKeySummary `json:"keys"`
	SourceContentRevision string             `json:"sourceContentRevision"`
	TargetContentRevision string             `json:"targetContentRevision"`
	StructureRevision     string             `json:"structureRevision"`
	ChangeSetHash         string             `json:"changeSetHash"`
}

// CopyApplyRequest is the registered copy-apply-v1 body of
// POST copy-previous:apply. The client encodes it as exact CJSONv1 bytes
// (marshalCopyApplyCanonical) — the server validates canonical form before
// the idempotency lookup.
type CopyApplyRequest struct {
	SourceContentRevision string
	TargetContentRevision string
	StructureRevision     string
	ChangeSetHash         string
}

// ApplyOptions carries the REQUIRED headers of one apply.
type ApplyOptions struct {
	// Receipt is the X-I18N-Receipt capability the preview issued. It is
	// REQUIRED: an empty or malformed value is a client-side usage error
	// before any network call — the CLI never offers an apply path without
	// a receipt (DFF-004: never bypass review).
	Receipt string
	// IdempotencyKey is the API-008 ULID key. Empty means the client
	// generates a fresh ULID for the request.
	IdempotencyKey string
}

// ConditionalExportResult is the outcome of one conditional snapshot GET
// (P3-001): NotModified reports a 304 (the held snapshot is unchanged);
// Result carries the fresh snapshot on a 200.
type ConditionalExportResult struct {
	NotModified bool
	Result      *ExportResult
}

// EnvironmentResource is one environment read model of the structure
// environments list (GET /v1/applications/{app}/environments): the fresh
// review basis the CLI declares in preview bodies (mirrors the SPA's
// freshEnvironments read).
type EnvironmentResource struct {
	EnvironmentSlug   string `json:"environmentSlug"`
	DisplayName       string `json:"displayName"`
	Position          int64  `json:"position"`
	ContentRevision   string `json:"contentRevision"`
	StructureRevision string `json:"structureRevision"`
}

// environmentListPage is the structure environments list response envelope.
type environmentListPage struct {
	Items             []EnvironmentResource `json:"items"`
	NextCursor        *string               `json:"nextCursor"`
	StructureRevision string                `json:"structureRevision"`
}

// previewPath builds the diff-preview route path.
func previewPath(application string) string {
	return "/v1/applications/" + url.PathEscape(application) + "/diffs:preview"
}

// reviewPath builds one receipt-bound review route path (values, keys, or
// export).
func reviewPath(application, segment string) string {
	return "/v1/applications/" + url.PathEscape(application) + "/diffs:preview/" + segment
}

// copyPreviewPath builds the copy-previous preview route path.
func copyPreviewPath(application, environment string) string {
	return "/v1/applications/" + url.PathEscape(application) +
		"/environments/" + url.PathEscape(environment) + "/copy-previous:preview"
}

// copyApplyPath builds the copy-previous apply route path.
func copyApplyPath(application, environment string) string {
	return "/v1/applications/" + url.PathEscape(application) +
		"/environments/" + url.PathEscape(environment) + "/copy-previous:apply"
}

// exactReplacePreviewPath builds the exact-replace preview route path.
func exactReplacePreviewPath(application, environment string) string {
	return "/v1/applications/" + url.PathEscape(application) +
		"/environments/" + url.PathEscape(environment) + "/exact-replace:preview"
}

// exactReplaceApplyPath builds the exact-replace apply route path.
func exactReplaceApplyPath(application, environment string) string {
	return "/v1/applications/" + url.PathEscape(application) +
		"/environments/" + url.PathEscape(environment) + "/exact-replace:apply"
}

// environmentsPath builds the structure environments list path.
func environmentsPath(application string) string {
	return "/v1/applications/" + url.PathEscape(application) + "/environments"
}

// doReview executes one authenticated request of the review family through
// the shared execute transport path (P4-009 fix round quality minor). It
// exists as a named wrapper so the review-family call sites read uniformly:
// canonical Accept, the caller's Content-Type when a body is present, the
// Idempotency-Key and X-I18N-Receipt headers, and the 256 MiB review-response
// bound (preview documents carry one details page; the full review export can
// legitimately be large).
func (c *Client) doReview(ctx context.Context, method, path string, query url.Values, body []byte, contentType, idempotencyKey, receipt string) (*http.Response, []byte, error) {
	return c.execute(ctx, requestSpec{
		method:         method,
		path:           path,
		query:          query,
		body:           body,
		contentType:    contentType,
		accept:         CanonicalJSONMediaType,
		idempotencyKey: idempotencyKey,
		receipt:        receipt,
		responseBound:  maxPreviewResponseBytes,
	})
}

// classifyPreviewResponse classifies one preview issuance response into the
// API-008 four-case model: a first-execution preview document, an
// idempotent-replay envelope (Idempotency-Replayed: true — never the raw
// receipt token), or a structured error.
func classifyPreviewResponse(resp *http.Response, body []byte) (*PreviewResult, error) {
	replayed := resp.Header.Get("Idempotency-Replayed") == "true"
	if replayed {
		var envelope IdempotentReplayEnvelope
		if err := json.Unmarshal(body, &envelope); err != nil {
			return nil, &Error{Status: resp.StatusCode, Code: CodeLocalInvalidResponse, Message: "the server returned an unparseable replay envelope"}
		}
		if envelope.SchemaVersion != 1 || envelope.Kind != "idempotent-replay" {
			return nil, &Error{Status: resp.StatusCode, Code: CodeLocalInvalidResponse, Message: "the server returned an unrecognized replay envelope"}
		}
		if envelope.OriginalStatus >= 400 {
			// A replayed recorded failure surfaces as a classified error so
			// exit-code mapping stays uniform (the same rule
			// ClassifyMutationResponse applies).
			code := CodeInternalError
			message := "the original operation failed"
			retryable := false
			retryAfter := 0
			if envelope.Failure != nil {
				code = envelope.Failure.Code
				retryable = envelope.Failure.Retryable
				retryAfter = envelope.Failure.RetryAfterSeconds
			}
			return nil, &Error{
				Status:            envelope.OriginalStatus,
				Code:              code,
				Message:           message,
				Retryable:         retryable,
				RetryAfterSeconds: retryAfter,
				Replayed:          true,
			}
		}
		return &PreviewResult{Replay: &envelope, Replayed: true}, nil
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var document PreviewDocument
		if err := json.Unmarshal(body, &document); err != nil {
			return nil, &Error{Status: resp.StatusCode, Code: CodeLocalInvalidResponse, Message: "the server returned an unparseable preview document"}
		}
		switch document.Kind {
		case "diff-preview", "copy-preview", "exact-replace-preview":
		default:
			return nil, &Error{Status: resp.StatusCode, Code: CodeLocalInvalidResponse, Message: "the server returned an unrecognized preview document kind"}
		}
		if document.SchemaVersion != 1 {
			return nil, &Error{Status: resp.StatusCode, Code: CodeLocalInvalidResponse, Message: "the server returned an unrecognized preview document version"}
		}
		return &PreviewResult{Document: &document}, nil
	}
	return nil, decodeErrorEnvelope(resp.StatusCode, body)
}

// ResolveIdempotencyKey returns the caller-supplied key after strict
// validation, or generates a fresh canonical ULID when the caller did not
// supply one. It is the exported form of nextIdempotencyKey so a command
// layer can resolve the key BEFORE sending the request and echo it on every
// error path (P4-009 fix round H-3: an uncertain-outcome apply retry must
// name the key to reuse; a key minted inside the send is unrecoverable on
// failure).
func (c *Client) ResolveIdempotencyKey(supplied string) (string, error) {
	return c.nextIdempotencyKey(supplied)
}

// validatePreviewBasis validates the declared review-basis revisions of one
// preview request client-side (the registered revision shape), so a malformed
// declaration fails as a usage error before any network call. The fields are
// checked in a fixed order (P4-009 fix round quality minor: the former map
// iteration named a random invalid field when several were malformed, making
// the stderr message nondeterministic across runs).
func validatePreviewBasis(sourceContentRevision, targetContentRevision, structureRevision string) error {
	for _, field := range []struct{ name, value string }{
		{"sourceContentRevision", sourceContentRevision},
		{"targetContentRevision", targetContentRevision},
		{"structureRevision", structureRevision},
	} {
		if !ValidRevision(field.value) {
			return NewLocalError(CodeLocalInvalidArgument, fmt.Sprintf("the %s must be a decimal revision string of at most 20 bytes", field.name), nil)
		}
	}
	return nil
}

// PreviewDiff issues one receipt-bound directional diff review session
// (POST diffs:preview, operationId previewDiff). A first page declares the
// review basis in the body; a cursor continuation presents the review
// session's X-I18N-Receipt. The result is classified with
// classifyPreviewResponse: a first-execution diff-preview document (carrying
// the receipt), an idempotent-replay envelope (never the token), or a
// classified error.
func (c *Client) PreviewDiff(ctx context.Context, application string, body DiffPreviewRequest, query PreviewQuery, options PreviewOptions) (*PreviewResult, error) {
	if err := validatePreviewBasis(body.SourceContentRevision, body.TargetContentRevision, body.StructureRevision); err != nil {
		return nil, err
	}
	idempotencyKey, err := c.nextIdempotencyKey(options.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if options.Receipt != "" && !ValidReceiptToken(options.Receipt) {
		return nil, NewLocalError(CodeLocalInvalidArgument, "the receipt must match the r1_ token grammar", nil)
	}
	requestBody := map[string]string{
		"sourceEnvironmentSlug": body.SourceEnvironmentSlug,
		"targetEnvironmentSlug": body.TargetEnvironmentSlug,
		"sourceContentRevision": body.SourceContentRevision,
		"targetContentRevision": body.TargetContentRevision,
		"structureRevision":     body.StructureRevision,
	}
	if body.NamespaceSlug != "" {
		requestBody["namespaceSlug"] = body.NamespaceSlug
	}
	raw, err := json.Marshal(requestBody)
	if err != nil {
		return nil, NewLocalError(CodeLocalInternalError, "could not encode the diff preview body", err)
	}
	resp, responseBody, err := c.doReview(ctx, http.MethodPost, previewPath(application), query.encode(), raw, "application/json", idempotencyKey, options.Receipt)
	if err != nil {
		return nil, err
	}
	return classifyPreviewResponse(resp, responseBody)
}

// PreviewPreviousCopy issues one immediate-predecessor full-mirror review
// session (POST copy-previous:preview, operationId previewPreviousCopy). The
// source environment is server-resolved; the body declares the review basis.
// A cursor continuation presents the review session's X-I18N-Receipt with a
// FRESH idempotency key and adopts the re-issued receipt of the response.
func (c *Client) PreviewPreviousCopy(ctx context.Context, application, environment string, body CopyPreviewRequest, query PreviewQuery, options PreviewOptions) (*PreviewResult, error) {
	if err := validatePreviewBasis(body.SourceContentRevision, body.TargetContentRevision, body.StructureRevision); err != nil {
		return nil, err
	}
	idempotencyKey, err := c.nextIdempotencyKey(options.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if options.Receipt != "" && !ValidReceiptToken(options.Receipt) {
		return nil, NewLocalError(CodeLocalInvalidArgument, "the receipt must match the r1_ token grammar", nil)
	}
	requestBody := map[string]string{
		"sourceContentRevision": body.SourceContentRevision,
		"targetContentRevision": body.TargetContentRevision,
		"structureRevision":     body.StructureRevision,
	}
	raw, err := json.Marshal(requestBody)
	if err != nil {
		return nil, NewLocalError(CodeLocalInternalError, "could not encode the copy preview body", err)
	}
	resp, responseBody, err := c.doReview(ctx, http.MethodPost, copyPreviewPath(application, environment), query.encode(), raw, "application/json", idempotencyKey, options.Receipt)
	if err != nil {
		return nil, err
	}
	return classifyPreviewResponse(resp, responseBody)
}

// PreviewExactReplace issues one desired-state review session
// (POST exact-replace:preview, operationId previewExactReplace). body is the
// EXACT canonical desired-state payload bytes (canonical JSON or canonical
// NDJSON) and contentType the matching versioned canonical media type; the
// server hashes the exact wire bytes, so a cursor continuation must re-send
// the identical bytes with a FRESH idempotency key and the review session's
// X-I18N-Receipt, adopting the re-issued receipt of the response.
func (c *Client) PreviewExactReplace(ctx context.Context, application, environment string, body []byte, contentType string, query PreviewQuery, options PreviewOptions) (*PreviewResult, error) {
	if contentType != CanonicalJSONMediaType && contentType != CanonicalNDJSONMediaType {
		return nil, NewLocalError(CodeLocalInvalidArgument, "the exact-replace content type must be the canonical JSON or canonical NDJSON media type", nil)
	}
	if len(body) == 0 {
		return nil, NewLocalError(CodeLocalInvalidArgument, "the exact-replace body must not be empty", nil)
	}
	idempotencyKey, err := c.nextIdempotencyKey(options.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if options.Receipt != "" && !ValidReceiptToken(options.Receipt) {
		return nil, NewLocalError(CodeLocalInvalidArgument, "the receipt must match the r1_ token grammar", nil)
	}
	resp, responseBody, err := c.doReview(ctx, http.MethodPost, exactReplacePreviewPath(application, environment), query.encode(), body, contentType, idempotencyKey, options.Receipt)
	if err != nil {
		return nil, err
	}
	return classifyPreviewResponse(resp, responseBody)
}

// validateReviewQuery validates the closed review query set client-side.
func validateReviewQuery(query ReviewQuery, paged bool) error {
	if query.Source == "" || query.Target == "" {
		return NewLocalError(CodeLocalInvalidArgument, "the review query requires source and target", nil)
	}
	if query.Source == query.Target {
		return NewLocalError(CodeLocalInvalidArgument, "the review source and target must be distinct", nil)
	}
	if query.Order != "" && query.Order != "asc" && query.Order != "desc" {
		return NewLocalError(CodeLocalInvalidArgument, "the review order must be asc or desc", nil)
	}
	if !paged && (query.Limit != nil || query.Cursor != "" || query.Order != "") {
		return NewLocalError(CodeLocalInvalidArgument, "the full export route accepts only source, target, and namespaceSlug", nil)
	}
	return nil
}

// ReviewDiffValues serves one receipt-bound page of value-level delta
// details of a diff review session (GET diffs:preview/values, operationId
// previewDiffValues). The X-I18N-Receipt capability is REQUIRED and validated
// client-side against the token grammar.
func (c *Client) ReviewDiffValues(ctx context.Context, application string, query ReviewQuery, receipt string) (*ReviewValuePage, error) {
	if err := validateReviewQuery(query, true); err != nil {
		return nil, err
	}
	if !ValidReceiptToken(receipt) {
		return nil, NewLocalError(CodeLocalInvalidArgument, "the review routes require the X-I18N-Receipt capability the preview issued", nil)
	}
	reviewQuery := query
	reviewQuery.Paged = true
	resp, body, err := c.doReview(ctx, http.MethodGet, reviewPath(application, "values"), reviewQuery.encode(), nil, "", "", receipt)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, body)
	}
	var page ReviewValuePage
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned an unparseable review value page", err)
	}
	if page.SchemaVersion != 1 || page.Kind != "diff-preview-value-page" {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned an unrecognized review value page", nil)
	}
	return &page, nil
}

// ReviewDiffKeys serves one receipt-bound page of key-level summaries of a
// diff review session (GET diffs:preview/keys, operationId previewDiffKeys).
func (c *Client) ReviewDiffKeys(ctx context.Context, application string, query ReviewQuery, receipt string) (*ReviewKeyPage, error) {
	if err := validateReviewQuery(query, true); err != nil {
		return nil, err
	}
	if !ValidReceiptToken(receipt) {
		return nil, NewLocalError(CodeLocalInvalidArgument, "the review routes require the X-I18N-Receipt capability the preview issued", nil)
	}
	reviewQuery := query
	reviewQuery.Paged = true
	resp, body, err := c.doReview(ctx, http.MethodGet, reviewPath(application, "keys"), reviewQuery.encode(), nil, "", "", receipt)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, body)
	}
	var page ReviewKeyPage
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned an unparseable review key page", err)
	}
	if page.SchemaVersion != 1 || page.Kind != "diff-preview-key-page" {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned an unrecognized review key page", nil)
	}
	return &page, nil
}

// ReviewDiffExport serves the receipt-bound FULL diff export of a diff
// review session (GET diffs:preview/export, operationId previewDiffExport).
// The route accepts ONLY the ordered pair and the optional namespace filter.
func (c *Client) ReviewDiffExport(ctx context.Context, application string, query ReviewQuery, receipt string) (*ReviewExportDocument, error) {
	if err := validateReviewQuery(query, false); err != nil {
		return nil, err
	}
	if !ValidReceiptToken(receipt) {
		return nil, NewLocalError(CodeLocalInvalidArgument, "the review routes require the X-I18N-Receipt capability the preview issued", nil)
	}
	reviewQuery := query
	reviewQuery.Paged = false
	resp, body, err := c.doReview(ctx, http.MethodGet, reviewPath(application, "export"), reviewQuery.encode(), nil, "", "", receipt)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, body)
	}
	var document ReviewExportDocument
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned an unparseable review export document", err)
	}
	if document.SchemaVersion != 1 || document.Kind != "diff-preview-export" {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned an unrecognized review export document", nil)
	}
	return &document, nil
}

// marshalCopyApplyCanonical renders the registered copy-apply-v1 body as
// exact CJSONv1 bytes. The shape is closed and every value is pattern-
// validated before encoding (decimal revisions, the sha256 digest, the fixed
// kind string), so no JSON string escaping can ever occur and the key order
// below is the UTF-16 code-unit order the canonical form requires:
// changeSetHash < kind < schemaVersion < sourceContentRevision <
// structureRevision < targetContentRevision.
func marshalCopyApplyCanonical(request CopyApplyRequest) ([]byte, error) {
	if !ValidRevision(request.SourceContentRevision) ||
		!ValidRevision(request.TargetContentRevision) ||
		!ValidRevision(request.StructureRevision) {
		return nil, NewLocalError(CodeLocalInvalidArgument, "the copy-apply revisions must be decimal revision strings of at most 20 bytes", nil)
	}
	if !ValidSha256Digest(request.ChangeSetHash) {
		return nil, NewLocalError(CodeLocalInvalidArgument, "the copy-apply changeSetHash must match the sha256:<64 lowercase hex> shape", nil)
	}
	var buffer bytes.Buffer
	buffer.WriteString(`{"changeSetHash":"`)
	buffer.WriteString(request.ChangeSetHash)
	buffer.WriteString(`","kind":"copy-apply","schemaVersion":1,"sourceContentRevision":"`)
	buffer.WriteString(request.SourceContentRevision)
	buffer.WriteString(`","structureRevision":"`)
	buffer.WriteString(request.StructureRevision)
	buffer.WriteString(`","targetContentRevision":"`)
	buffer.WriteString(request.TargetContentRevision)
	buffer.WriteString(`"}`)
	return buffer.Bytes(), nil
}

// validateApplyOptions validates the REQUIRED apply headers client-side: the
// receipt must carry the ADR-0016 token grammar (an apply without a receipt
// is refused before any network call — the CLI never bypasses review), and
// the idempotency key resolves through the standard ULID validation.
func (c *Client) validateApplyOptions(options ApplyOptions) (string, error) {
	if !ValidReceiptToken(options.Receipt) {
		return "", NewLocalError(CodeLocalInvalidArgument, "the apply requires the X-I18N-Receipt capability the preview issued; run the preview command first and pass its receipt with --receipt", nil)
	}
	return c.nextIdempotencyKey(options.IdempotencyKey)
}

// ApplyPreviousCopy applies a reviewed immediate-predecessor full mirror
// (POST copy-previous:apply, operationId applyPreviousCopy). The body is
// encoded as exact CJSONv1 bytes; the receipt and the ULID key are REQUIRED
// headers. The result is classified with ClassifyMutationResponse: a
// *MutationResultEnvelope on first-execution success, an
// *IdempotentReplayEnvelope on a replayed success, or a *Error describing a
// pre-record rejection, a recorded failure, or a replayed recorded failure
// (including payload-mismatch 409 and expiry 410).
func (c *Client) ApplyPreviousCopy(ctx context.Context, application, environment string, body CopyApplyRequest, options ApplyOptions) (result any, replayed bool, err error) {
	idempotencyKey, err := c.validateApplyOptions(options)
	if err != nil {
		return nil, false, err
	}
	raw, err := marshalCopyApplyCanonical(body)
	if err != nil {
		return nil, false, err
	}
	resp, responseBody, err := c.doReview(ctx, http.MethodPost, copyApplyPath(application, environment), nil, raw, CanonicalJSONMediaType, idempotencyKey, options.Receipt)
	if err != nil {
		return nil, false, err
	}
	return ClassifyMutationResponse(resp, responseBody)
}

// ApplyExactReplace applies a reviewed complete desired-state snapshot
// (POST exact-replace:apply, operationId applyExactReplace). body must be the
// EXACT canonical desired-state bytes the preview was issued over (the
// receipt binds their SHA-256) and contentType the matching versioned
// canonical media type. The receipt and the ULID key are REQUIRED headers.
// The result is classified with ClassifyMutationResponse.
func (c *Client) ApplyExactReplace(ctx context.Context, application, environment string, body []byte, contentType string, options ApplyOptions) (result any, replayed bool, err error) {
	if contentType != CanonicalJSONMediaType && contentType != CanonicalNDJSONMediaType {
		return nil, false, NewLocalError(CodeLocalInvalidArgument, "the exact-replace content type must be the canonical JSON or canonical NDJSON media type", nil)
	}
	if len(body) == 0 {
		return nil, false, NewLocalError(CodeLocalInvalidArgument, "the exact-replace body must not be empty", nil)
	}
	idempotencyKey, err := c.validateApplyOptions(options)
	if err != nil {
		return nil, false, err
	}
	resp, responseBody, err := c.doReview(ctx, http.MethodPost, exactReplaceApplyPath(application, environment), nil, body, contentType, idempotencyKey, options.Receipt)
	if err != nil {
		return nil, false, err
	}
	return ClassifyMutationResponse(resp, responseBody)
}

// ExportEnvironmentConditional refreshes the authorized REST snapshot with a
// conditional GET (P3-001, CLT-003): If-None-Match carries the held ETag — a
// 304 means the snapshot is unchanged (NotModified true, Result nil), a 200
// carries the fresh snapshot to replace the local one. An empty ifNoneMatch
// performs an unconditional GET. Export reads never touch API-008. The
// transport runs through the shared execute path (P4-009 fix round quality
// minor).
func (c *Client) ExportEnvironmentConditional(ctx context.Context, application, environment string, format ExportFormat, ifNoneMatch string) (*ConditionalExportResult, error) {
	if format != ExportFormatCanonicalJSON && format != ExportFormatCanonicalNDJSON {
		return nil, NewLocalError(CodeLocalInvalidArgument, "the environment export format must be canonical-json or canonical-ndjson", nil)
	}
	resp, body, err := c.execute(ctx, requestSpec{
		method:        http.MethodGet,
		path:          exportPath(application, environment),
		accept:        format.acceptHeader(),
		ifNoneMatch:   ifNoneMatch,
		responseBound: maxExportResponseBytes,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotModified {
		return &ConditionalExportResult{NotModified: true}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, body)
	}
	return &ConditionalExportResult{Result: &ExportResult{
		Body:                body,
		ContentType:         resp.Header.Get("Content-Type"),
		ContentRevision:     resp.Header.Get("Content-Revision"),
		StructureRevision:   resp.Header.Get("Structure-Revision"),
		ExportStructureHash: resp.Header.Get("Export-Structure-Hash"),
		ETag:                resp.Header.Get("ETag"),
	}}, nil
}

// ListEnvironments reads the application's environments with their fresh
// revision metadata (GET /v1/applications/{app}/environments, the structure
// read model). The CLI declares every preview basis from a FRESH read like
// this one — never from a cached list — so a fresh review after an apply
// declares the current basis instead of a stale one (DFF-004: a stale
// declaration is a recorded 409 revision_conflict). The route requires any
// application access (AUTH-009 anti-enumeration answers 404 without it).
//
// Pagination (P4-009 fix round ux minor, latent hazard made loud): the
// mounted handler today rejects any query parameter and always answers the
// complete list with nextCursor null (internal/api/structureapi/
// handler.go handleListEnvironments), so this method sends no query and
// reads one page. If that route ever paginates, silently reading page 1
// would mis-resolve the review basis (a false local 404 or a wrong
// predecessor) — so a non-null nextCursor now FAILS CLOSED with an
// invalid_response error instead of being ignored.
func (c *Client) ListEnvironments(ctx context.Context, application string) ([]EnvironmentResource, error) {
	resp, body, err := c.doReview(ctx, http.MethodGet, environmentsPath(application), nil, nil, "", "", "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeErrorEnvelope(resp.StatusCode, body)
	}
	// The structure list answers the canonical JSON media type; verify it
	// before trusting the envelope (the same fail-closed rule the credential
	// probe applies).
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/vnd.i18n.canonical+json" {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned a non-contract environments list response", nil)
	}
	var page environmentListPage
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the server returned an unparseable environments list", err)
	}
	if page.NextCursor != nil && *page.NextCursor != "" {
		return nil, NewLocalError(CodeLocalInvalidResponse, "the environments list returned a pagination cursor this client does not follow; refusing to resolve a review basis from a partial list", nil)
	}
	return page.Items, nil
}

// ImmediatePredecessor returns the environment at position-1 of target in
// the position-ordered list — the DFF-003 immediate predecessor the copy
// flow mirrors. It returns nil when the target is absent or has no
// predecessor (the server answers its registered 400/404 in those cases; the
// CLI surfaces the equivalent local classification).
func ImmediatePredecessor(environments []EnvironmentResource, targetSlug string) *EnvironmentResource {
	var target *EnvironmentResource
	for i := range environments {
		if environments[i].EnvironmentSlug == targetSlug {
			target = &environments[i]
			break
		}
	}
	if target == nil {
		return nil
	}
	for i := range environments {
		if environments[i].Position == target.Position-1 {
			return &environments[i]
		}
	}
	return nil
}

// FindEnvironment returns the environment with the given slug, or nil.
func FindEnvironment(environments []EnvironmentResource, slug string) *EnvironmentResource {
	for i := range environments {
		if environments[i].EnvironmentSlug == slug {
			return &environments[i]
		}
	}
	return nil
}
