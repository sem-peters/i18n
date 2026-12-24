package translations

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/receipts"
)

// This file implements the diff presentation layer of implementation plan
// P4-002 (requirements DFF-002, API-001) over the P4-001 directional diff
// (Service.DiffEnvironments in diff.go). It owns the four read presentations
// — summary counts, deterministic paginated value details, key summaries,
// and the full diff export — and the pagination-cursor contract that makes
// them share ONE snapshot revision. The HTTP wire rendering of these
// presentations lives in internal/api/translationapi (diff.go); the preview
// receipt binding is P4-003 scope and deliberately NOT defined here.
//
// # One snapshot revision across all four presentations
//
// Every presentation method derives its answer from ONE DiffEnvironments
// call, which reads both environments inside ONE read-only repeatable-read
// transaction (the P4-001 guarantee). Every presentation response carries
// the same snapshot identity — the source and target revision vectors plus
// the deterministic change-set hash — so a client can verify that the
// summary, the detail pages, the key summaries, and the export it consumed
// all describe a single database state.
//
// Pagination across requests keeps that guarantee through the cursor: each
// cursor binds (a) the exact query that produced it (presentation kind,
// application, source, target) and (b) a snapshot fingerprint over the
// revision vectors and the change-set hash of the state it was issued from.
// A paginated request recomputes the diff in its own one-snapshot
// transaction and rejects the cursor with 409 diff_snapshot_changed when
// the fingerprint no longer matches — any content or structure change on
// either side invalidates the pagination session, so pages from two
// different database states are never mixed into one review. The client
// restarts from the first page against the fresh state.
//
// # Determinism
//
// The P4-001 domain computation emits value details sorted by (namespace,
// key, locale) ascending ASCII and key summaries sorted by (namespace, key)
// ascending ASCII on both backends. Pagination is keyset pagination over
// those sorted slices (the DOM-012 ListCells pattern): the cursor carries
// the last returned position and the next page continues strictly after it.
// Repeated pagination of an unchanged state therefore produces byte-identical
// pages on both backends.

// Canonical route templates for the P4-002 diff presentation endpoints
// (DFF-002, API-001). They follow the same conventions as the Route*
// constants in service.go and export.go: lowerCamelCase placeholder names
// and direct use as net/http ServeMux patterns so the mounted route and the
// published route are the same string. The ordered pair identity (source,
// target) travels in the closed query parameter set (source, target), never
// in the path — a diff is a derived read over two environments, not a
// sub-resource of either one, and the query shape keeps the four
// presentations under one route family.
const (
	// RouteDiffSummary serves the aggregate change counts of one directional
	// diff (OpenAPI operationId diffSummary).
	RouteDiffSummary = "/v1/applications/{applicationSlug}/diffs/summary"
	// RouteDiffValues serves one deterministic keyset page of the
	// value-level delta details (OpenAPI operationId diffValues).
	RouteDiffValues = "/v1/applications/{applicationSlug}/diffs/values"
	// RouteDiffKeys serves one deterministic keyset page of the key-level
	// summaries (OpenAPI operationId diffKeys).
	RouteDiffKeys = "/v1/applications/{applicationSlug}/diffs/keys"
	// RouteDiffExport serves the complete diff document — counts, every
	// value-level detail, and every key-level summary — in one response
	// (OpenAPI operationId diffExport).
	RouteDiffExport = "/v1/applications/{applicationSlug}/diffs/export"
)

// Operation IDs for the P4-002 diff presentation reads (ADR-0010 grammar:
// camelCase). Reads never touch the API-008 primitive, so these name only
// the read operations. They are deliberately NOT added to the pinned
// Operations() registry in operations.go: that registry is ratified against
// the OpenAPI document by the canonical_translation_api suite (the suite
// pins the entry and operation counts; do not hard-code them here), and
// publishing the diff presentation routes in the confirmed public contract
// is a Phase 7 public-confirmation decision (ADR-0052 records the deferral).
// Citation note: ADR-0052 cites "P7-006" for that confirmation, but
// implementation-plan.md assigns P7-006 to cascading deletion workflows —
// the cross-reference is stale; the discrepancy is flagged to the
// coordinator in ADR-0053.
const (
	OperationDiffSummary = "diffSummary"
	OperationDiffValues  = "diffValues"
	OperationDiffKeys    = "diffKeys"
	OperationDiffExport  = "diffExport"
)

const (
	// DefaultDiffPageSize is used when limit is 0 (exported so the HTTP
	// layer's query validation references the same bounds instead of
	// duplicating the magic numbers — the P2-009 round-1 pattern).
	DefaultDiffPageSize = 100
	// MaxDiffPageSize bounds one page so a single call cannot return an
	// unbounded result set.
	MaxDiffPageSize = 1000
)

// Diff presentation kinds bind a cursor to the endpoint family that issued
// it: a value-detail cursor is meaningless against the key summaries and is
// rejected rather than misapplied. They are exported so the HTTP layer
// validates the cursor grant-independently against the same kind constant
// the service checks (the P2-009 round-1 F2 ValidateCellCursor pattern).
const (
	DiffKindValues = "values"
	DiffKindKeys   = "keys"
)

// DiffSummaryResult is the summary-counts presentation of one directional
// diff (P4-002): the closed common-v1 change-count vocabulary plus the
// unchanged counterparts, the shared structure dimensions, and the snapshot
// identity every presentation carries.
type DiffSummaryResult struct {
	Application       string
	SourceEnvironment string
	TargetEnvironment string
	Locales           []string
	Namespaces        []string
	CreatedKeys       int
	ModifiedKeys      int
	DeletedKeys       int
	UnchangedKeys     int
	CreatedValues     int
	ModifiedValues    int
	DeletedValues     int
	MissingValues     int
	UnchangedValues   int
	SourceVector      canonical.RevisionVector
	TargetVector      canonical.RevisionVector
	ChangeSetHash     string
}

// DiffValuePage is one deterministic keyset page of the value-level delta
// details. NextCursor is opaque and empty when no further page exists; it
// binds the query and the snapshot fingerprint so the next page continues
// the SAME snapshot or is rejected.
type DiffValuePage struct {
	Values        []domain.DiffValueDetail
	NextCursor    string
	SourceVector  canonical.RevisionVector
	TargetVector  canonical.RevisionVector
	ChangeSetHash string
}

// DiffKeyPage is one deterministic keyset page of the key-level summaries.
// NextCursor semantics are identical to DiffValuePage.
type DiffKeyPage struct {
	Keys          []domain.DiffKeySummary
	NextCursor    string
	SourceVector  canonical.RevisionVector
	TargetVector  canonical.RevisionVector
	ChangeSetHash string
}

// DiffExportResult is the full diff export presentation (P4-002): the
// complete directional diff of one snapshot — identity, structure
// dimensions, aggregate counts, every value-level detail, and every
// key-level summary — under the snapshot identity. It is exactly the
// P4-001 EnvironmentDiff; the export presentation adds no derived data, it
// renders the one-snapshot computation in full so a client can verify the
// paginated presentations against it.
type DiffExportResult struct {
	Diff EnvironmentDiff
}

// diffCursor is the decoded pagination position of one diff presentation
// page: the query identity (kind, application, source, target, order,
// namespace filter), the snapshot fingerprint of the state the cursor was
// issued from, the keyset position (the last returned entry's identity), and
// — for receipt-bound review sessions (coordinator ruling R-F, recorded in
// ADR-0053) — the identity and expiry of the receipt that authorized the
// session, so a cursor can never be replayed under a different receipt.
type diffCursor struct {
	Kind            string `json:"kind"`
	Application     string `json:"application"`
	Source          string `json:"source"`
	Target          string `json:"target"`
	Snapshot        string `json:"snapshot"`
	Namespace       string `json:"namespace"`
	Key             string `json:"key"`
	Locale          string `json:"locale"` // values pages only; empty on keys pages
	Order           string `json:"order,omitempty"`
	NamespaceFilter string `json:"namespaceFilter,omitempty"`
	// ReceiptHash is the SHA-256 token hash (receipts.HashToken) of the
	// receipt that authorized this pagination session; empty for the
	// receipt-less P4-002 presentations.
	ReceiptHash string `json:"receipt,omitempty"`
	// ReceiptExpiresAt is the authorizing receipt's expiry (RFC3339Nano UTC),
	// bound into the cursor so a renewed or foreign receipt cannot continue
	// the session (R-F).
	ReceiptExpiresAt string `json:"receiptExpiresAt,omitempty"`
}

// diffSnapshotFingerprint binds a cursor to the exact database state it was
// issued from: a short hash over the length-prefixed concatenation of the
// change-set hash and both sides' complete revision vectors (the
// DOM-012 queryFingerprint pattern). The change-set hash alone does not
// pin the state — a write that leaves the taxonomy identical still advances
// a content revision, and "share one snapshot revision" requires the
// revisions themselves to match — so the vectors are bound alongside it.
// The fingerprint is a pure function of one EnvironmentDiff, so both
// backends compute it identically for identical states.
func diffSnapshotFingerprint(diff EnvironmentDiff) string {
	var b strings.Builder
	for _, part := range []string{
		diff.ChangeSetHash,
		diff.SourceVector.ContentRevision,
		diff.SourceVector.StructureRevision,
		diff.SourceVector.ExportStructureHash,
		diff.TargetVector.ContentRevision,
		diff.TargetVector.StructureRevision,
		diff.TargetVector.ExportStructureHash,
	} {
		fmt.Fprintf(&b, "%d:%s|", len(part), part)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:8])
}

// encodeDiffCursor renders the opaque pagination token.
func encodeDiffCursor(cursor diffCursor) (string, error) {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return "", fmt.Errorf("encode diff cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// decodeDiffCursor parses the opaque pagination token. A malformed cursor
// is a 400 invalid_argument, never a silent restart from the first page.
// The payload is decoded with the strict canonical parser (canonical.Parse)
// — the same strictness the preview body decode applies (R-D): duplicate
// object names, invalid UTF-8, surrogates, and non-string field values are
// rejected, and unknown fields are rejected (the cursor schema is closed —
// server-issued cursors carry exactly the diffCursor field set, so the
// strictness is safe). The parser does not require canonical property
// order, so json.Marshal-issued cursors decode unchanged.
func decodeDiffCursor(raw string) (diffCursor, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return diffCursor{}, newError(400, CodeInvalidArgument, fmt.Errorf("cursor: %w", err))
	}
	value, err := canonical.Parse(decoded)
	if err != nil {
		return diffCursor{}, newError(400, CodeInvalidArgument, fmt.Errorf("cursor: %w", err))
	}
	object, ok := value.(canonical.Object)
	if !ok {
		return diffCursor{}, newError(400, CodeInvalidArgument, fmt.Errorf("cursor: not a JSON object"))
	}
	var cursor diffCursor
	for name, field := range object {
		text, ok := field.(string)
		if !ok {
			// Every cursor field is a string; numbers, booleans, nulls,
			// arrays, and nested objects are schema-invalid.
			return diffCursor{}, newError(400, CodeInvalidArgument, fmt.Errorf("cursor: field %q is not a string", name))
		}
		switch name {
		case "kind":
			cursor.Kind = text
		case "application":
			cursor.Application = text
		case "source":
			cursor.Source = text
		case "target":
			cursor.Target = text
		case "snapshot":
			cursor.Snapshot = text
		case "namespace":
			cursor.Namespace = text
		case "key":
			cursor.Key = text
		case "locale":
			cursor.Locale = text
		case "order":
			cursor.Order = text
		case "namespaceFilter":
			cursor.NamespaceFilter = text
		case "receipt":
			cursor.ReceiptHash = text
		case "receiptExpiresAt":
			cursor.ReceiptExpiresAt = text
		default:
			// The cursor schema is closed — unknown fields are rejected.
			return diffCursor{}, newError(400, CodeInvalidArgument, fmt.Errorf("cursor: unknown field %q", name))
		}
	}
	if cursor.Kind == "" || cursor.Application == "" || cursor.Source == "" ||
		cursor.Target == "" || cursor.Snapshot == "" || cursor.Namespace == "" || cursor.Key == "" {
		return diffCursor{}, newError(400, CodeInvalidArgument, fmt.Errorf("cursor: incomplete position"))
	}
	return cursor, nil
}

// ValidateDiffCursor checks one opaque diff pagination token grant-
// independently: an empty token is valid (no cursor), otherwise the token
// must decode to a complete position AND carry the exact query identity
// (presentation kind, application, source, target, order, namespace filter)
// it is presented against — a cursor presented against a different endpoint,
// ordered pair, sort direction, or namespace filter is rejected rather than
// paginating the wrong result set from a meaningless position. The
// snapshot-fingerprint half of the binding is deliberately NOT checked here:
// it requires recomputing the diff, which only happens inside the authorized
// service call (a staleness answer must never be reachable before
// authorization). The receipt expiry half of the binding is likewise
// verified inside the authorized service call against the stored receipt
// record.
//
// receiptToken selects the route family's receipt rule (coordinator ruling
// D-3, recorded in ADR-0053) — the two route families share one cursor
// format, so the family rule is what keeps the receipt contract enforceable:
//   - receiptToken == "" — the receipt-less P4-002 routes (GET
//     diffs/summary|values|keys|export): a cursor carrying a receipt binding
//     (ReceiptHash or ReceiptExpiresAt non-empty) is REJECTED 400. Those
//     routes issue and accept only their own receipt-less cursors, unchanged.
//   - receiptToken != "" — the receipt-bound routes (POST diffs:preview
//     cursor continuations and GET diffs:preview/values|keys|export): a
//     presented cursor MUST carry a receipt binding, and its ReceiptHash
//     must equal the SHA-256 token hash of the presented X-I18N-Receipt —
//     a receipt-less (P4-002) cursor or a cursor issued under a different
//     receipt is REJECTED 400. The comparison is a pure function of the
//     cursor and the presented header, so it stays grant-independent.
//
// P2-009 round-1 F2 pattern: exported so the HTTP layer validates the
// cursor BEFORE the authorization gate — a malformed or query-mismatched
// cursor answers 400 for every caller, never a grant-dependent 403/404
// that would leak which validation rule fired. The query identity is a pure
// function of the presented cursor and the public query parameters, so
// pre-gate validation discloses nothing. The service re-validates
// identically as defense in depth.
func ValidateDiffCursor(raw, kind string, cmd DiffCommand, receiptToken string) error {
	return validateDiffCursor(raw, kind, cmd, receiptToken, true)
}

// ValidateDiffCursorShape is the pre-authorization gate form of
// ValidateDiffCursor for route families whose source environment is
// SERVER-resolved (the P4-006 copy-preview route: the registered wire
// contract carries no client source selector, so the source half of the
// query identity cannot be checked before the predecessor pre-resolution,
// which itself runs after the target authorization to preserve the
// anti-enumeration ordering of ADR-0054 decision 4). It checks every
// grant-independent half of the cursor binding — the decode, the
// presentation kind, the application, the TARGET, the order, the namespace
// filter, and the receipt-family rules (a receipt-bound cursor must bind the
// presented X-I18N-Receipt's exact token hash) — and deliberately skips ONLY
// the source-equality check, which the service's full ValidateDiffCursor
// re-checks once the predecessor is resolved (P4-006 fix round coherence
// minor R-N, recorded in ADR-0055: every cursor-accepting route validates
// the shared cursor format before the authorization gate).
func ValidateDiffCursorShape(raw, kind string, cmd DiffCommand, receiptToken string) error {
	return validateDiffCursor(raw, kind, cmd, receiptToken, false)
}

// validateDiffCursor is the shared implementation; checkSource selects
// whether the cursor's source environment must equal cmd.SourceEnvironmentSlug
// (false only for the server-resolved-source pre-gate form).
func validateDiffCursor(raw, kind string, cmd DiffCommand, receiptToken string, checkSource bool) error {
	if raw == "" {
		return nil
	}
	cursor, err := decodeDiffCursor(raw)
	if err != nil {
		return err
	}
	if cursor.Kind != kind || cursor.Application != cmd.ApplicationSlug ||
		cursor.Target != cmd.TargetEnvironmentSlug ||
		cursor.Order != cmd.Order || cursor.NamespaceFilter != cmd.NamespaceSlug ||
		(checkSource && cursor.Source != cmd.SourceEnvironmentSlug) {
		return newError(400, CodeInvalidArgument,
			fmt.Errorf("cursor does not match this diff query (kind/application/source/target/order/namespace mismatch)"))
	}
	carriesReceipt := cursor.ReceiptHash != "" || cursor.ReceiptExpiresAt != ""
	if receiptToken == "" {
		// Receipt-less route family: a receipt-bound cursor is only valid
		// on the receipt-bound review routes, never here.
		if carriesReceipt {
			return newError(400, CodeInvalidArgument,
				fmt.Errorf("cursor carries a receipt binding; receipt-bound cursors are only valid on the receipt-bound review routes"))
		}
		return nil
	}
	// Receipt-bound route family: the cursor must bind the presented
	// receipt's identity (the expiry value is re-checked against the
	// stored record inside the authorized service call).
	if !carriesReceipt {
		return newError(400, CodeInvalidArgument,
			fmt.Errorf("cursor carries no receipt binding; the receipt-bound review routes require a receipt-bound cursor"))
	}
	if cursor.ReceiptHash != receipts.HashToken(receiptToken) {
		return newError(400, CodeInvalidArgument,
			fmt.Errorf("cursor was issued under a different receipt"))
	}
	return nil
}

// validateDiffPageLimit normalizes and validates one page-size request: 0
// selects the default, a negative or over-max value is a malformed request.
func validateDiffPageLimit(limit int) (int, error) {
	switch {
	case limit == 0:
		return DefaultDiffPageSize, nil
	case limit < 0 || limit > MaxDiffPageSize:
		return 0, newError(400, CodeInvalidArgument, fmt.Errorf("limit %d outside 0..%d", limit, MaxDiffPageSize))
	default:
		return limit, nil
	}
}

// presentDiff runs the shared first half of every paginated presentation:
// grant-independent validation (command shape, page limit, cursor shape and
// query binding — the same validate-before-authorize order DiffEnvironments
// applies), then the ONE-snapshot diff computation, then the cursor's
// snapshot-fingerprint check against the fresh state. It returns the fresh
// diff and the decoded cursor position (nil on a first-page request).
func (s *Service) presentDiff(ctx context.Context, actor Actor, cmd DiffCommand, kind, cursor string, limit int) (EnvironmentDiff, *diffCursor, int, error) {
	if err := validateDiffCommand(actor, cmd); err != nil {
		return EnvironmentDiff{}, nil, 0, err
	}
	pageSize, err := validateDiffPageLimit(limit)
	if err != nil {
		return EnvironmentDiff{}, nil, 0, err
	}
	var position *diffCursor
	if cursor != "" {
		// presentDiff serves only the receipt-less P4-002 presentations,
		// so the cursor is validated in the receipt-less route family: a
		// receipt-bound cursor is rejected here as defense in depth (the
		// HTTP layer already rejected it grant-independently).
		if err := ValidateDiffCursor(cursor, kind, cmd, ""); err != nil {
			return EnvironmentDiff{}, nil, 0, err
		}
		decoded, err := decodeDiffCursor(cursor)
		if err != nil {
			return EnvironmentDiff{}, nil, 0, err // unreachable: ValidateDiffCursor decoded it
		}
		position = &decoded
	}
	diff, err := s.DiffEnvironments(ctx, actor, cmd)
	if err != nil {
		return EnvironmentDiff{}, nil, 0, err
	}
	if position != nil && position.Snapshot != diffSnapshotFingerprint(diff) {
		// The state either side of the pair changed since this cursor was
		// issued — any content write on either environment or any structure
		// change advances a bound revision. Pages from two database states
		// must never mix into one review, so the pagination session is
		// rejected and the client restarts from the first page (the DFF-004
		// stale-state model: 409, fresh review required).
		return EnvironmentDiff{}, nil, 0, newError(409, CodeDiffSnapshotChanged,
			fmt.Errorf("the diff snapshot changed since this cursor was issued"))
	}
	return diff, position, pageSize, nil
}

// DiffSummary serves the summary-counts presentation of one directional
// diff (P4-002): the aggregate change counts, the shared structure
// dimensions, and the snapshot identity, all derived from ONE
// DiffEnvironments snapshot. Authorization is identical to the underlying
// diff (content.read at whole-environment scope on BOTH sides, fail-closed).
func (s *Service) DiffSummary(ctx context.Context, actor Actor, cmd DiffCommand) (DiffSummaryResult, error) {
	diff, err := s.DiffEnvironments(ctx, actor, cmd)
	if err != nil {
		return DiffSummaryResult{}, err
	}
	result := diff.Result
	return DiffSummaryResult{
		Application:       diff.Application,
		SourceEnvironment: diff.SourceEnvironment,
		TargetEnvironment: diff.TargetEnvironment,
		Locales:           diff.Locales,
		Namespaces:        diff.Namespaces,
		CreatedKeys:       result.CreatedKeys,
		ModifiedKeys:      result.ModifiedKeys,
		DeletedKeys:       result.DeletedKeys,
		UnchangedKeys:     result.UnchangedKeys,
		CreatedValues:     result.CreatedValues,
		ModifiedValues:    result.ModifiedValues,
		DeletedValues:     result.DeletedValues,
		MissingValues:     result.MissingValues,
		UnchangedValues:   result.UnchangedValues,
		SourceVector:      diff.SourceVector,
		TargetVector:      diff.TargetVector,
		ChangeSetHash:     diff.ChangeSetHash,
	}, nil
}

// diffPageOptions carries the pagination context of one page request beyond
// the diff itself: the deterministic sort direction (R-H: ""/"asc" ascending,
// "desc" reverses the deterministic order), the namespace filter binding
// (R-H), and the receipt identity binding of a receipt-bound review session
// (R-F; empty for the receipt-less P4-002 presentations).
type diffPageOptions struct {
	Order           string
	NamespaceFilter string
	// ReceiptHash and ReceiptExpiresAt bind the next cursor to the
	// authorizing receipt of a review session (R-F). Both empty for
	// receipt-less sessions.
	ReceiptHash      string
	ReceiptExpiresAt string
}

// descending reports whether opts selects the reversed deterministic order.
func (o diffPageOptions) descending() bool { return o.Order == "desc" }

// paginateDiffValues slices one deterministic keyset page of the value-level
// delta details out of one computed diff: the details arrive sorted by
// (namespace, key, locale) ascending ASCII from the P4-001 computation, the
// page continues strictly after the cursor position in the requested
// direction (R-H: order=desc reverses the deterministic pagination order),
// and the next cursor binds the query, the snapshot fingerprint, and — for
// receipt-bound sessions — the authorizing receipt identity and expiry (R-F)
// so the next page continues the SAME snapshot under the SAME receipt or is
// rejected. It is pure (no database state), so the P4-002 DiffValues
// presentation, the P4-003 preview issuance details page, and the
// receipt-bound review pages share exactly one paging implementation.
func paginateDiffValues(diff EnvironmentDiff, position *diffCursor, pageSize int, opts diffPageOptions) ([]domain.DiffValueDetail, string, error) {
	details := diff.Result.Values
	if opts.descending() {
		details = reversedValueDetails(details)
	}
	if position != nil {
		start := sort.Search(len(details), func(i int) bool {
			detail := details[i]
			if opts.descending() {
				// In the reversed order the page continues strictly after
				// the position, i.e. at the first entry that sorts BEFORE
				// the position in ascending terms.
				return valueDetailLess(detail, *position)
			}
			if detail.NamespaceSlug != position.Namespace {
				return detail.NamespaceSlug > position.Namespace
			}
			if detail.Key != position.Key {
				return detail.Key > position.Key
			}
			return detail.Locale > position.Locale
		})
		details = details[start:]
	}
	page := details
	if len(page) > pageSize {
		page = page[:pageSize]
	}
	nextCursor := ""
	if len(details) > len(page) && len(page) > 0 {
		last := page[len(page)-1]
		encoded, err := encodeDiffCursor(diffCursor{
			Kind:             DiffKindValues,
			Application:      diff.Application,
			Source:           diff.SourceEnvironment,
			Target:           diff.TargetEnvironment,
			Snapshot:         diffSnapshotFingerprint(diff),
			Namespace:        last.NamespaceSlug,
			Key:              last.Key,
			Locale:           last.Locale,
			Order:            opts.Order,
			NamespaceFilter:  opts.NamespaceFilter,
			ReceiptHash:      opts.ReceiptHash,
			ReceiptExpiresAt: opts.ReceiptExpiresAt,
		})
		if err != nil {
			return nil, "", newError(500, CodeInternalError, err)
		}
		nextCursor = encoded
	}
	return page, nextCursor, nil
}

// valueDetailLess reports whether detail sorts strictly before position in
// ascending (namespace, key, locale) order.
func valueDetailLess(detail domain.DiffValueDetail, position diffCursor) bool {
	if detail.NamespaceSlug != position.Namespace {
		return detail.NamespaceSlug < position.Namespace
	}
	if detail.Key != position.Key {
		return detail.Key < position.Key
	}
	return detail.Locale < position.Locale
}

// reversedValueDetails returns a reversed copy of the ascending-sorted value
// details for order=desc pagination (R-H).
func reversedValueDetails(details []domain.DiffValueDetail) []domain.DiffValueDetail {
	reversed := make([]domain.DiffValueDetail, len(details))
	for i, detail := range details {
		reversed[len(details)-1-i] = detail
	}
	return reversed
}

// reversedKeySummaries returns a reversed copy of the ascending-sorted key
// summaries for order=desc pagination (R-H).
func reversedKeySummaries(summaries []domain.DiffKeySummary) []domain.DiffKeySummary {
	reversed := make([]domain.DiffKeySummary, len(summaries))
	for i, summary := range summaries {
		reversed[len(summaries)-1-i] = summary
	}
	return reversed
}

// keySummaryLess reports whether summary sorts strictly before position in
// ascending (namespace, key) order.
func keySummaryLess(summary domain.DiffKeySummary, position diffCursor) bool {
	if summary.NamespaceSlug != position.Namespace {
		return summary.NamespaceSlug < position.Namespace
	}
	return summary.Key < position.Key
}

// paginateDiffKeys slices one deterministic keyset page of the key-level
// summaries out of one computed diff — the key-level counterpart of
// paginateDiffValues, shared by the P4-002 DiffKeys presentation and the
// receipt-bound review key pages (R-F), with the same order and receipt
// binding semantics (R-H/R-F).
func paginateDiffKeys(diff EnvironmentDiff, position *diffCursor, pageSize int, opts diffPageOptions) ([]domain.DiffKeySummary, string, error) {
	summaries := diff.Result.Keys
	if opts.descending() {
		summaries = reversedKeySummaries(summaries)
	}
	if position != nil {
		start := sort.Search(len(summaries), func(i int) bool {
			summary := summaries[i]
			if opts.descending() {
				return keySummaryLess(summary, *position)
			}
			if summary.NamespaceSlug != position.Namespace {
				return summary.NamespaceSlug > position.Namespace
			}
			return summary.Key > position.Key
		})
		summaries = summaries[start:]
	}
	page := summaries
	if len(page) > pageSize {
		page = page[:pageSize]
	}
	nextCursor := ""
	if len(summaries) > len(page) && len(page) > 0 {
		last := page[len(page)-1]
		encoded, err := encodeDiffCursor(diffCursor{
			Kind:             DiffKindKeys,
			Application:      diff.Application,
			Source:           diff.SourceEnvironment,
			Target:           diff.TargetEnvironment,
			Snapshot:         diffSnapshotFingerprint(diff),
			Namespace:        last.NamespaceSlug,
			Key:              last.Key,
			Order:            opts.Order,
			NamespaceFilter:  opts.NamespaceFilter,
			ReceiptHash:      opts.ReceiptHash,
			ReceiptExpiresAt: opts.ReceiptExpiresAt,
		})
		if err != nil {
			return nil, "", newError(500, CodeInternalError, err)
		}
		nextCursor = encoded
	}
	return page, nextCursor, nil
}

// DiffValues serves one deterministic keyset page of the value-level delta
// details (P4-002). The details arrive sorted by (namespace, key, locale)
// ascending ASCII from the P4-001 computation; the page continues strictly
// after the cursor position and carries the snapshot identity, so a full
// pagination session over an unchanged state yields every detail exactly
// once, in order, all under one snapshot revision. A cursor whose snapshot
// fingerprint no longer matches the fresh state is rejected 409
// diff_snapshot_changed.
func (s *Service) DiffValues(ctx context.Context, actor Actor, cmd DiffCommand, cursor string, limit int) (DiffValuePage, error) {
	diff, position, pageSize, err := s.presentDiff(ctx, actor, cmd, DiffKindValues, cursor, limit)
	if err != nil {
		return DiffValuePage{}, err
	}
	page, nextCursor, err := paginateDiffValues(diff, position, pageSize, diffPageOptions{Order: cmd.Order, NamespaceFilter: cmd.NamespaceSlug})
	if err != nil {
		return DiffValuePage{}, err
	}
	return DiffValuePage{
		Values:        page,
		NextCursor:    nextCursor,
		SourceVector:  diff.SourceVector,
		TargetVector:  diff.TargetVector,
		ChangeSetHash: diff.ChangeSetHash,
	}, nil
}

// DiffKeys serves one deterministic keyset page of the key-level summaries
// (P4-002). The summaries arrive sorted by (namespace, key) ascending ASCII
// from the P4-001 computation; pagination and snapshot binding are
// identical to DiffValues.
func (s *Service) DiffKeys(ctx context.Context, actor Actor, cmd DiffCommand, cursor string, limit int) (DiffKeyPage, error) {
	diff, position, pageSize, err := s.presentDiff(ctx, actor, cmd, DiffKindKeys, cursor, limit)
	if err != nil {
		return DiffKeyPage{}, err
	}
	page, nextCursor, err := paginateDiffKeys(diff, position, pageSize, diffPageOptions{Order: cmd.Order, NamespaceFilter: cmd.NamespaceSlug})
	if err != nil {
		return DiffKeyPage{}, err
	}
	return DiffKeyPage{
		Keys:          page,
		NextCursor:    nextCursor,
		SourceVector:  diff.SourceVector,
		TargetVector:  diff.TargetVector,
		ChangeSetHash: diff.ChangeSetHash,
	}, nil
}

// DiffExport serves the full diff export presentation (P4-002): the
// complete one-snapshot diff — identity, structure dimensions, counts,
// every value-level detail, and every key-level summary — so a client can
// verify the summary and the paginated pages against the full document.
// Authorization and snapshot semantics are identical to DiffEnvironments.
func (s *Service) DiffExport(ctx context.Context, actor Actor, cmd DiffCommand) (DiffExportResult, error) {
	diff, err := s.DiffEnvironments(ctx, actor, cmd)
	if err != nil {
		return DiffExportResult{}, err
	}
	return DiffExportResult{Diff: diff}, nil
}
