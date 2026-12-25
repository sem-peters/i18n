package translations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/changefeed"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// Operation IDs (ADR-0010) for the translation endpoints. The mutation IDs
// name the API-008 idempotency scope's operation segment and the canonical
// payload hash; the read IDs name the OpenAPI read operations (reads never
// touch the API-008 primitive). They follow the OpenAPI operationId grammar
// the API-008 scope enforces (^[a-z][A-Za-z0-9]*$ — camelCase, no dots).
// P2-009 publishes these as the canonical contract; renaming one is a contract
// change requiring an ADR (ADR-0010 rule 3).
const (
	OperationPutKey      = "putTranslationKey"
	OperationPutValue    = "putTranslationValue"
	OperationDeleteKey   = "deleteTranslationKey"
	OperationDeleteValue = "deleteTranslationValue"
	OperationGetKey      = "getTranslationKey"
	OperationGetValue    = "getTranslationValue"
	OperationListCells   = "listTranslationCells"
	// OperationBulkUpsert is the P3-005 atomic canonical bulk upsert
	// (API-004, API-006, API-008, DOM-013). The operationId matches the
	// OpenAPI skeleton's bulkUpsert operation.
	OperationBulkUpsert = "bulkUpsert"
)

// Canonical route templates (the matched OpenAPI route, never a
// client-supplied string) used inside the ADR-0011 payload-hash target and
// published as the public routes by P2-009. Placeholder names follow the
// ADR-0010 lowerCamelCase convention ({applicationSlug}, {environmentSlug},
// {namespaceSlug}, {translationKey}, {locale}) — the same convention the
// access package registry and the docs/contract idempotency hash fixtures
// use. P2-009 confirmed these exact public paths (the P2-007 deferral); the
// payload hash binds each mutation to this matched route template, so the
// hashed template and the published route are the same string. The templates
// double as the net/http ServeMux patterns the HTTP layer mounts (Go 1.22+
// method + wildcard patterns), so the mounted route and the hashed route can
// never drift apart.
const (
	RouteKey      = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/keys/{translationKey}"
	RouteKeyValue = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/keys/{translationKey}/values/{locale}"
	RouteKeys     = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/keys"
	// RouteBulkUpsert is the P3-005 atomic canonical bulk upsert endpoint
	// (API-004). The route matches the OpenAPI skeleton's
	// /v1/applications/{applicationSlug}/environments/{environmentSlug}/imports:upsert
	// path; the environment-scoped target carries no namespace path parameter
	// because one batch spans many namespaces.
	RouteBulkUpsert = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/imports:upsert"
)

// PutKeyCommand creates environment-local key presence (DOM-007).
type PutKeyCommand struct {
	ApplicationSlug string
	EnvironmentSlug string
	NamespaceSlug   string
	Key             string
	IdempotencyKey  string // API-008 ULID
}

// PutValueCommand supplies one exact opaque UTF-8 value (DOM-008), creating
// the key presence when absent (the P2-006 PutValue semantics).
type PutValueCommand struct {
	ApplicationSlug string
	EnvironmentSlug string
	NamespaceSlug   string
	Key             string
	Locale          string
	Value           string
	// BaseVersion is the optimistic-concurrency precondition (DOM-011,
	// RT-001, P2-008). nil keeps the unconditional P2-007 write. Non-nil
	// requires the stored per-value version to equal *BaseVersion — 0
	// requires the value to be missing — and a mismatch records a 409
	// value_version_conflict known-failure outcome that writes nothing and
	// carries the latest value for explicit resolution. A negative value is
	// a malformed request (400 invalid_argument), not a stale-write race.
	// The base version is part of the API-008 canonical payload hash, so a
	// reused idempotency key with a different base version is a 409 payload
	// mismatch, and an own-commit retry replays the original result before
	// the (now stale) base version is ever re-checked.
	BaseVersion    *int64
	IdempotencyKey string // API-008 ULID
}

// DeleteKeyCommand removes environment-local key presence together with every
// value under the key (DOM-010 storage effect) — the integrated
// environment-local DELETE this task activates.
type DeleteKeyCommand struct {
	ApplicationSlug string
	EnvironmentSlug string
	NamespaceSlug   string
	Key             string
	IdempotencyKey  string // API-008 ULID
}

// DeleteValueCommand returns one value to missing (DOM-009) while key
// presence remains.
type DeleteValueCommand struct {
	ApplicationSlug string
	EnvironmentSlug string
	NamespaceSlug   string
	Key             string
	Locale          string
	IdempotencyKey  string // API-008 ULID
}

// BulkUpsertCommand is one atomic canonical bulk upsert batch (P3-005,
// API-004, API-006, DOM-013). Items is the flattened per-cell batch: the
// HTTP layer parses the canonical JSON (upsert-v1) or NDJSON (header + item
// records) body into one BulkUpsertItem per (namespace, key, locale) cell,
// preserving the per-value base revision (BaseVersion) and the explicit
// set-missing null cell (SetMissing). Body carries the API-008 idempotency
// body representation the HTTP layer computed from the raw request bytes —
// the canonical payload hash binds the exact wire payload, so a reused key
// with a different body is a 409 payload mismatch and JSON versus NDJSON
// encodings of the same cells are distinct payloads (the OpenAPI contract:
// "JSON and NDJSON have different idempotency payload hashes and are not
// interchangeable for retry").
type BulkUpsertCommand struct {
	ApplicationSlug string
	EnvironmentSlug string
	Items           []domain.BulkUpsertItem
	// Body is the API-008 idempotency body representation computed by the
	// HTTP layer from the raw request bytes (media type, schema version,
	// payload SHA-256, and record count for NDJSON). The service includes it
	// in the ADR-0011 envelope verbatim; it never re-derives the hash from
	// the parsed items, because the hash must bind the exact wire bytes a
	// retry replays.
	Body           idempotency.Body
	IdempotencyKey string // API-008 ULID
}

// BulkUpsertResult is the service's answer to one bulk upsert that reached
// the API-008 primitive and produced a recorded outcome. The result versus
// error contract matches MutationResult: a recorded outcome (success or
// known domain failure) returns with nil error; a pre-execution rejection
// returns a non-nil *Error.
type BulkUpsertResult struct {
	Status   int
	Summary  []byte
	Code     string
	Replayed bool
	// Result carries the committed batch summary on a first execution; a
	// replay returns the original status and bounded summary without
	// re-reading domain state, so Result is zero on replay by design.
	Result domain.BulkUpsertResult
	// Record carries the durable idempotency-record metadata the HTTP
	// contract envelopes require (the same MutationRecordMeta the single-
	// value mutations expose).
	Record MutationRecordMeta
}

// MutationResult is the service's answer to one public mutation that reached
// the API-008 primitive and produced a recorded outcome.
//
// # Result versus error
//
// The service mirrors the idempotency primitive's own contract (the same
// convention internal/identity's logout handler follows): a RECORDED outcome —
// a success OR a known domain failure such as deleting a missing key — is
// returned here with the original Status, the bounded non-secret Summary, and
// the Replayed flag, and a nil error. A recorded known-failure is a completed,
// replayable outcome (the operation ran and definitively failed), so a retry
// replays it rather than re-executing. By contrast, a call REJECTED BEFORE
// execution — input validation, application resolution, authorization
// (403), or an idempotency primitive rejection (409 payload mismatch, 410
// expiry, 400 invalid key, 503 recovery) — returns a nil result and a non-nil
// *Error, and is never recorded as a domain outcome.
//
// Status, Summary, Code, and Replayed are authoritative on both first
// execution and replay. Code is the stable machine-readable failure code for a
// recorded failure (empty on success). The domain fields (Key, Value, Created,
// Removed) are populated only on a committed first execution; a replay returns
// the original status and bounded summary without re-reading domain state, so
// those fields are zero on replay by design (API-008 replays the original
// result, never a re-execution). One failure outcome also populates a domain
// field on first execution: a 409 value_version_conflict carries the latest
// stored value in Value (RT-001 explicit resolution) for the service-level
// contract; the HTTP layer never renders it and re-fetches through the
// read-authorized GET path instead (P2-009, ADR-0036). The recorded summary
// itself carries no revision vector (P2-009 round-1 F1: the closed common-v1
// revisionVector schema requires a full triple the service does not read, and
// forbids the former valueVersion property).
type MutationResult struct {
	Status   int
	Summary  []byte
	Code     string
	Replayed bool
	Key      domain.TranslationKey
	Value    domain.TranslationValue
	Created  bool
	Removed  bool
	// Record carries the durable idempotency-record metadata the HTTP
	// contract envelopes require (P2-009): the mutation-result-v1
	// idempotency block and the idempotent-replay-v1 record/failure blocks
	// need the payload hash, the completion and expiry instants, and the
	// failure retry metadata, none of which the domain fields above carry.
	// It is populated on BOTH first execution and replay from the
	// idempotency primitive's result (whose Record is fully populated on
	// both paths), so the HTTP layer renders byte-consistent envelopes
	// without re-reading the record store.
	Record MutationRecordMeta
}

// MutationRecordMeta is the subset of the durable idempotency record that the
// public mutation-result and idempotent-replay envelopes expose. It is
// non-secret: the key text, payload hash, timestamps, and failure retry
// metadata only — never a request/response payload or translation value.
type MutationRecordMeta struct {
	IdempotencyKey    string
	PayloadHash       string
	CompletedAt       *time.Time
	ExpiresAt         time.Time
	FailureRetryable  bool
	FailureRetryAfter int
}

// Err returns a non-nil *Error when the recorded outcome is a failure
// (Status >= 400) and nil for a success. It is a convenience for callers that
// prefer uniform error handling over inspecting Status (round-1 ux-m4: without
// it, a caller that only checks the error return could mistake a recorded 404
// result for a success). It does NOT change the recorded outcome — the result
// still carries the original Status/Summary/Replayed for the HTTP layer.
func (r MutationResult) Err() error {
	if r.Status < 400 {
		return nil
	}
	code := r.Code
	if code == "" {
		code = CodeInternalError
	}
	return newError(r.Status, code, fmt.Errorf("mutation recorded a failure outcome (status %d)", r.Status))
}

// mutationOutcome is everything one first-time execution produces: the
// idempotency outcome, the audit event to emit after commit (nil when the
// operation records nothing), the change-feed event to append inside the
// content transaction (nil when the operation emits no feed event), and the
// domain result fields.
type mutationOutcome struct {
	outcome         idempotency.Outcome
	event           *AuditEvent
	changefeedEvent *changefeedEvent
	key             domain.TranslationKey
	value           domain.TranslationValue
	created         bool
	removed         bool
}

// changefeedEvent describes one change-feed event a mutation appends inside
// its content transaction (P5-001, RT-002/RT-003). The event type and
// payload builder are set by the mutation callback; runMutation appends the
// event through the configured changefeed inside the same DoTx transaction,
// so the event commits or rolls back atomically with the content change
// (RT-003). Nil means the mutation emits no change-feed event.
type changefeedEvent struct {
	EventType      string
	PayloadBuilder func(spec mutationSpec, outcome mutationOutcome) any
}

// mutateFunc runs one domain mutation on the transaction-bound store inside
// the idempotency DoTx handler. A non-nil error means the outcome is
// uncertain: the transaction rolls back and follows idempotency recovery
// rather than being recorded.
type mutateFunc func(ctx context.Context, store *domain.TranslationStore, applicationID string) (mutationOutcome, error)

// mutationSpec is the static per-operation wiring: the idempotency envelope
// identity, the required authorization action and scope, and the idempotency
// key.
type mutationSpec struct {
	operation      string
	method         string
	route          string
	path           map[string]string
	body           idempotency.Body
	action         authz.Action
	environment    string
	namespace      string
	idempotencyKey string
}

// runMutation executes one public mutation with the shared API-008
// primitive. Processing order follows ADR-0011 section 3: the caller
// authorizes FIRST (so a revocation denies a replay immediately and
// authorization failures are never recorded), then the primitive validates
// the ULID, checks expiry (410) before lookup, single-flights concurrent
// same-key callers, replays the original status/summary for a completed
// record, and returns 409 on a payload-hash mismatch. The domain mutation runs
// inside DoTx so it commits atomically with the completed idempotency record.
func (s *Service) runMutation(ctx context.Context, actor Actor, application domain.Application, spec mutationSpec, mutate mutateFunc) (MutationResult, error) {
	if err := s.authorize(ctx, actor, spec.action, application.ID, spec.environment, spec.namespace); err != nil {
		return MutationResult{}, err
	}
	applicationScope := "application:" + application.Slug
	payloadHash, err := idempotency.HashEnvelope(idempotency.Envelope{
		Operation:        spec.operation,
		ApplicationScope: applicationScope,
		Target:           idempotency.Target{Method: spec.method, Route: spec.route, Path: spec.path},
		Body:             spec.body,
	})
	if err != nil {
		// Round-1 nit: the envelope is built from server-defined operation /
		// route constants and already-validated path values, so a failure here
		// is a server-side contract-construction bug, not client input — map it
		// to 500 internal_error, not a 400.
		return MutationResult{}, newError(500, CodeInternalError, fmt.Errorf("build payload hash: %w", err))
	}
	request, err := idempotency.NewRequest(idempotency.Scope{
		Subject:          actor.Subject.String(),
		Operation:        spec.operation,
		ApplicationScope: applicationScope,
	}, spec.idempotencyKey, payloadHash)
	if err != nil {
		return MutationResult{}, mapIdempotencyError(err)
	}

	var captured mutationOutcome
	result, err := s.idem.DoTx(ctx, request, func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		produced, err := mutate(txCtx, s.storeOn(tx), application.ID)
		if err != nil {
			return idempotency.Outcome{}, err
		}
		captured = produced
		// P5-001 (RT-002/RT-003): append the change-feed event inside the
		// SAME content transaction, so the event commits or rolls back
		// atomically with the mutation (RT-003). Nil changefeed or nil event
		// means no feed emission (additive; never blocks a write).
		if s.changefeed != nil && produced.changefeedEvent != nil && produced.outcome.Status < 400 {
			if err := s.appendChangefeedEvent(txCtx, tx, application.Slug, spec, produced.changefeedEvent, produced); err != nil {
				return idempotency.Outcome{}, err
			}
		}
		return produced.outcome, nil
	})
	if err != nil {
		return MutationResult{}, mapIdempotencyError(err)
	}

	// P5-003 (RT-003): post-commit wakeup — after the content transaction
	// commits, notify the realtime hub so subscribed connections wake and
	// replay from the durable feed. Best-effort: the hub's polling relay
	// recovers any missed wakeup. Replays never re-notify (the feed already
	// carries the original event).
	if !result.Replayed && result.Status < 400 && s.realtimeNotifier != nil && captured.changefeedEvent != nil {
		s.realtimeNotifier.NotifyCommitted(application.Slug)
	}

	// Audit evidence is emitted only for a committed first execution that
	// produced an event. Replays never re-emit, and known-failure outcomes
	// (status >= 400) carry no event, so a failed deletion records nothing.
	// The !result.Replayed conjunct is deliberately redundant with
	// captured.event != nil (the mutate handler — the only event producer —
	// runs solely on a first execution, so a replay never captures an event):
	// defense in depth, kept after a round-1 mutant-equivalence proof showed
	// the conjunct changes no behavior (P2-012 round-1 tests minor 3).
	if !result.Replayed && result.Status < 400 && captured.event != nil {
		event := *captured.event
		event.IdempotencyKey = spec.idempotencyKey
		s.audit.RecordAudit(ctx, event)
	}
	return MutationResult{
		Status:   result.Status,
		Summary:  result.Summary,
		Code:     result.Record.FailureCode,
		Replayed: result.Replayed,
		Key:      captured.key,
		Value:    captured.value,
		Created:  captured.created,
		Removed:  captured.removed,
		Record: MutationRecordMeta{
			IdempotencyKey:    result.Record.KeyText,
			PayloadHash:       result.PayloadHash,
			CompletedAt:       result.Record.CompletedAt,
			ExpiresAt:         result.Record.ExpiresAt,
			FailureRetryable:  result.Record.FailureRetryable,
			FailureRetryAfter: result.Record.FailureRetryAfter,
		},
	}, nil
}

// appendChangefeedEvent appends one change-feed event inside the caller's
// content transaction (P5-001, RT-003). The event type determines which
// changefeed.Append* method is called; the payload is built by the mutation's
// PayloadBuilder with the full mutation context. Nil changefeed is a no-op
// (the P5-001 layer is additive).
func (s *Service) appendChangefeedEvent(
	ctx context.Context,
	tx *sql.Tx,
	applicationSlug string,
	spec mutationSpec,
	event *changefeedEvent,
	outcome mutationOutcome,
) error {
	if s.changefeed == nil || event == nil {
		return nil
	}
	payload := event.PayloadBuilder(spec, outcome)

	switch event.EventType {
	case changefeed.EventValueWritten:
		p, ok := payload.(changefeed.ValueWrittenPayload)
		if !ok {
			return fmt.Errorf("translations: changefeed payload type mismatch for %s", event.EventType)
		}
		_, err := s.changefeed.AppendValueWritten(ctx, tx, applicationSlug, p)
		return err
	case changefeed.EventKeyCreated:
		p, ok := payload.(changefeed.KeyCreatedPayload)
		if !ok {
			return fmt.Errorf("translations: changefeed payload type mismatch for %s", event.EventType)
		}
		_, err := s.changefeed.AppendKeyCreated(ctx, tx, applicationSlug, p)
		return err
	case changefeed.EventKeyDeleted:
		p, ok := payload.(changefeed.KeyDeletedPayload)
		if !ok {
			return fmt.Errorf("translations: changefeed payload type mismatch for %s", event.EventType)
		}
		_, err := s.changefeed.AppendKeyDeleted(ctx, tx, applicationSlug, p)
		return err
	case changefeed.EventBulkUpserted:
		p, ok := payload.(changefeed.BulkUpsertedPayload)
		if !ok {
			return fmt.Errorf("translations: changefeed payload type mismatch for %s", event.EventType)
		}
		_, err := s.changefeed.AppendBulkUpserted(ctx, tx, applicationSlug, p)
		return err
	default:
		return fmt.Errorf("translations: unknown changefeed event type %q", event.EventType)
	}
}

// fail classifies a domain error inside a mutate function. Expected
// business-rule sentinels become a recorded known-failure outcome;
// infrastructure failures return a non-nil error so the transaction rolls
// back and follows idempotency recovery instead of being recorded.
//
// # No-content-write invariant (round-1 F2) — load-bearing, do not weaken
//
// A known-failure outcome is returned with a NIL handler error, so DoTx
// COMMITS the ambient transaction (the completed idempotency record included).
// Recording a failure is therefore only honest when the failing store call
// made no content or revision write (no translation-table write, no revision
// advance; the no-op revision-row lock UPDATE physically rewrites the lock
// row while changing no data — P2-008 R1 precision note). This invariant is
// enforced by construction, not by this comment alone:
//
//   - classifyDomainError maps known=true ONLY for sentinels the domain store
//     raises before any content write (the revision-row lock / require-*
//     guards / readKey, input validation, and — since P2-008 —
//     ErrValueVersionConflict, whose domain conflict path was reordered to
//     complete the base-version check before ensureKeyTx, the only inserting
//     statement; see its doc comment and ADR-0032).
//   - Every current fail() call site was audited as making no content or
//     revision write for the sentinels it can actually raise:
//     PutKey/PutValue/DeleteKey/DeleteValue reach fail() only from the
//     revision-row lock, the require-*/readKey guards, or input validation —
//     all before any insert/delete. No call site can produce a known=true
//     sentinel after a content write. (The PutValue compare-and-swap conflict
//     does not route through fail(): it uses a dedicated branch that also
//     re-reads the latest value for RT-001 presentation, on the same
//     no-content-write conflict path.)
//
// Any future mutate function that can raise a known=true sentinel AFTER a
// content write must NOT route that error through fail(); it must return a
// non-nil error (roll back) or restructure to make no content or revision
// write first.
func fail(err error, resourceType, resourceID string) (mutationOutcome, error) {
	status, code, known := classifyDomainError(err)
	if !known {
		return mutationOutcome{}, err
	}
	return mutationOutcome{
		outcome: idempotency.Outcome{
			Status: status,
			// Round-2 quality nit: for a known-failure outcome there is no
			// success state ("created"/"written"/"deleted"), so the summary's
			// "state" field carries the stable failure code (e.g.
			// "translation_key_not_found") and Failure.Code repeats it. This
			// keeps the closed idempotent-replay-v1 field set intact without
			// inventing a parallel field. P2-009 confirmed the state=code
			// convention against the published mutation-result-v1/
			// idempotent-replay-v1 schemas: only resourceType is required;
			// state is an optional bounded string (maxLength:32 — every
			// service code fits) that this convention always fills. The HTTP
			// layer maps failure.code onto the contract registry while the
			// recorded summary keeps the service code byte-identical.
			Summary: buildSummary(resourceType, resourceID, code, nil),
			Failure: &idempotency.Failure{Code: code},
		},
	}, nil
}

// maxSummaryResourceIDBytes is the published resourceId maxLength of the
// mutation-result-v1 result and idempotent-replay-v1 summary objects
// (docs/contract/schemas/mutation-result-v1.schema.json,
// idempotent-replay-v1.schema.json). P2-009 round-1 F1: the slash-joined
// identity can reach ~450 bytes for valid inputs (slugs ≤32, keys ≤255,
// locales ≤95), which violated the published maxLength:128 on the wire and in
// the durably persisted, byte-identical replayed summary.
const maxSummaryResourceIDBytes = 128

// ChangeCounts is the closed common-v1 changeCounts object
// (docs/contract/schemas/common-v1.schema.json#$defs/changeCounts): all seven
// required fields are emitted together whenever the object is present, with
// zero values for the fields an operation does not touch, and the object is
// omitted entirely when every count is zero (an actual-change no-op). The
// field names are the schema's exact names — createdKeys, modifiedKeys,
// deletedKeys, createdValues, modifiedValues, deletedValues, missingValues —
// with additionalProperties:false, so no other key may ever appear.
//
// Only counts the service can state truthfully are populated: PutKey reports
// key creation (the store returns the created signal; per the schema's own
// semantics an all-null created key creates zero values), and DeleteValue
// reports one deleted value (the store returns the removed signal). PutValue
// exposes no actual-change signal (ADR-0029 forbids redefining the completed
// store API) and DeleteKey exposes no lock-held per-key value count (the
// authoritative DOM-010 impact count belongs to P7-006), so those operations
// omit the object rather than emit a count that could be false.
type ChangeCounts struct {
	CreatedKeys    int
	ModifiedKeys   int
	DeletedKeys    int
	CreatedValues  int
	ModifiedValues int
	DeletedValues  int
	MissingValues  int
}

// buildSummary renders the bounded non-secret canonical result summary. The
// field set is the closed idempotent-replay-v1 summary set (resourceType,
// resourceId, state, changeCounts); translation value content is never
// included. P2-009 round-1 F1 reconciled the emitted shape with the published
// schemas:
//
//   - resourceId is bounded to the published maxLength:128 (see
//     boundResourceID): the readable slash form when it fits, otherwise a
//     compact deterministic form.
//   - changeCounts, when present, carries all seven required common-v1 fields.
//   - revisionVector is OMITTED. The closed common-v1 revisionVector requires
//     all three of contentRevision, structureRevision, and exportStructureHash
//     when present (additionalProperties:false), and the translation service
//     reads only the environment content revision: wiring truthful structure
//     revision and export-structure-hash reads into every mutation would add
//     three reads per write, and emitting partial vectors or fabricated zero
//     hashes would respectively violate the closed schema or put false data on
//     the wire. The contract's own fixtures show vector-less summaries as the
//     normal shape for non-exact-replace operations. The per-value version a
//     client needs for RT-001 resolution is carried by the read path
//     (GET value → valueRevision), not the mutation summary. ADR-0036 records
//     the deferral; wiring the full vector remains an unscheduled enhancement.
func buildSummary(resourceType, resourceID, state string, changeCounts *ChangeCounts) []byte {
	return buildSummaryDetailed(resourceType, resourceID, state, changeCounts, nil)
}

// buildSummaryDetailed is buildSummary plus optional structured rejection
// details (P4-007 round-2, coordinator ruling D-44): a recorded completeness
// rejection carries its {field, reason, message} details in the bounded
// summary so the recorded outcome AND its idempotent replays identify the
// offense (the recorded summary is the single persisted source of truth the
// HTTP layer renders on both first execution and replay). Details are
// populated ONLY for the DFF-007 completeness family — the offending
// key/locale/namespace is the caller's own payload, so naming it leaks
// nothing about server state; every other path passes nil and the summary
// shape is unchanged. The slice is capped defensively (summaryDetailsCap) so
// the 4096-byte summary bound cannot be exceeded by a detail list.
func buildSummaryDetailed(resourceType, resourceID, state string, changeCounts *ChangeCounts, details []ErrorDetail) []byte {
	document := map[string]any{
		"resourceType": resourceType,
		"state":        state,
	}
	if resourceID != "" {
		document["resourceId"] = boundResourceID(resourceType, resourceID)
	}
	if changeCounts != nil && *changeCounts != (ChangeCounts{}) {
		document["changeCounts"] = map[string]any{
			"createdKeys":    changeCounts.CreatedKeys,
			"modifiedKeys":   changeCounts.ModifiedKeys,
			"deletedKeys":    changeCounts.DeletedKeys,
			"createdValues":  changeCounts.CreatedValues,
			"modifiedValues": changeCounts.ModifiedValues,
			"deletedValues":  changeCounts.DeletedValues,
			"missingValues":  changeCounts.MissingValues,
		}
	}
	if len(details) > 0 {
		if len(details) > summaryDetailsCap {
			details = details[:summaryDetailsCap]
		}
		// canonical.Marshal supports []any of map[string]any (not the named
		// slice/map types), so the wire list is built as []any.
		wire := make([]any, 0, len(details))
		for _, d := range details {
			wire = append(wire, map[string]any{
				"field":   d.Field,
				"reason":  d.Reason,
				"message": d.Message,
			})
		}
		document["details"] = wire
	}
	raw, err := canonical.Marshal(document)
	if err != nil {
		// Round-1 nit: the document is a fixed flat structure of strings and
		// counts, so a marshal failure is a programmer error. Fall back to a
		// hardcoded minimal VALID canonical summary (keys sorted, no
		// whitespace) rather than ignoring a second marshal error.
		return []byte(`{"resourceType":"translation","state":"summary_error"}`)
	}
	return raw
}

// summaryDetailsCap caps the structured details emitted into one bounded
// summary (P4-007 round-2, D-44): the recorded completeness rejections this
// serves carry exactly one detail, and the cap keeps the 4096-byte summary
// bound unreachable by a detail list even if a future path attaches many.
const summaryDetailsCap = 8

// boundResourceID keeps one summary resourceId within the published
// maxLength:128. The readable slash-joined identity is kept when it fits;
// longer identities collapse to the compact deterministic form
// "<resourceType>.<sha256 hex of the full identity>" (≤ 128 bytes for every
// published resourceType pattern), which is stable across replays (the
// recorded summary is replayed byte-identical) and distinct for distinct
// identities (256-bit hash). The full identity remains available to the
// server through the command fields; only the bounded summary form is
// persisted and replayed.
func boundResourceID(resourceType, full string) string {
	if len(full) <= maxSummaryResourceIDBytes {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	prefix := resourceType + "."
	hexFull := hex.EncodeToString(sum[:])
	if len(prefix)+len(hexFull) <= maxSummaryResourceIDBytes {
		return prefix + hexFull
	}
	// Defensive guard (round-2 finding G): a resourceType at or beyond the
	// bound leaves no room for the prefix; the bare hash (64 hex chars)
	// always fits, so this branch cannot panic.
	if len(prefix) >= maxSummaryResourceIDBytes {
		return hexFull
	}
	// Trim only the hash tail. This branch is reached only when
	// len(prefix)+64 > 128, i.e. len(prefix) > 64, so the slice bound
	// 128-len(prefix) lies in (0,64) — always positive and within hexFull.
	// The published resourceType pattern bounds the type to 64 bytes, so in
	// practice the untrimmed compact form above always fits.
	return prefix + hexFull[:maxSummaryResourceIDBytes-len(prefix)]
}

// keyResourceID builds the slash-separated non-secret key identity. The
// summary emission bounds it to the published resourceId maxLength (see
// boundResourceID); the full form is used everywhere else.
func keyResourceID(applicationSlug, environment, namespace, key string) string {
	return applicationSlug + "/" + environment + "/" + namespace + "/" + key
}

// valueResourceID builds the slash-separated non-secret value identity. The
// summary emission bounds it to the published resourceId maxLength (see
// boundResourceID); the full form is used everywhere else.
func valueResourceID(applicationSlug, environment, namespace, key, locale string) string {
	return keyResourceID(applicationSlug, environment, namespace, key) + "/" + locale
}

// valueBody builds the canonical JSON body representation for a value write,
// so the API-008 payload hash changes when the value bytes change (a reused
// key with a different value is a 409 payload mismatch, never a silent
// rewrite). When baseVersion is non-nil it is included in the hashed document
// (P2-008): a reused key with a different base version is likewise a 409
// payload mismatch, and an own-commit retry — same key, same base version,
// same value — hashes identically and replays. A nil baseVersion produces
// byte-identical output to the P2-007 body, so existing idempotency records
// remain valid.
func valueBody(value string, baseVersion *int64) (idempotency.Body, error) {
	document := map[string]any{"value": value}
	if baseVersion != nil {
		document["baseVersion"] = *baseVersion
	}
	raw, err := canonical.Marshal(document)
	if err != nil {
		return idempotency.Body{}, fmt.Errorf("canonical value body: %w", err)
	}
	payloadHash, err := idempotency.HashCanonicalJSONBody(raw)
	if err != nil {
		return idempotency.Body{}, err
	}
	return idempotency.Body{
		MediaType:     idempotency.MediaTypeCanonicalJSON,
		SchemaVersion: 1,
		PayloadSHA256: payloadHash,
	}, nil
}

// PutKey creates environment-local key presence (DOM-007) under content.write
// authorization with API-008 idempotency. An already-present key is an
// actual-change no-op: it replays/returns success without advancing revisions
// and records no audit event.
func (s *Service) PutKey(ctx context.Context, actor Actor, cmd PutKeyCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	actorType, err := auditActorType(actor.Subject.Kind)
	if err != nil {
		// Unreachable after actor.Validate() rejected unknown subject kinds; a
		// failure here is a server-side wiring bug, not client input (the same
		// posture as the payload-hash construction failure in runMutation).
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	if err := domain.ValidateSlug(cmd.EnvironmentSlug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("environment: %w", err))
	}
	if err := domain.ValidateSlug(cmd.NamespaceSlug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("namespace: %w", err))
	}
	if err := domain.ValidateTranslationKey(cmd.Key); err != nil {
		return MutationResult{}, newError(400, CodeInvalidTranslationKey, fmt.Errorf("key: %w", err))
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return MutationResult{}, err
	}
	resourceID := keyResourceID(application.Slug, cmd.EnvironmentSlug, cmd.NamespaceSlug, cmd.Key)
	spec := mutationSpec{
		operation: OperationPutKey,
		method:    "PUT",
		route:     RouteKey,
		path: map[string]string{
			"applicationSlug": application.Slug,
			"environmentSlug": cmd.EnvironmentSlug,
			"namespaceSlug":   cmd.NamespaceSlug,
			"translationKey":  cmd.Key,
		},
		body:           idempotency.NoBody(),
		action:         authz.ActionContentWrite,
		environment:    cmd.EnvironmentSlug,
		namespace:      cmd.NamespaceSlug,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, application, spec, func(txCtx context.Context, store *domain.TranslationStore, applicationID string) (mutationOutcome, error) {
		key, created, err := store.PutKey(txCtx, applicationID, cmd.EnvironmentSlug, cmd.NamespaceSlug, cmd.Key)
		if err != nil {
			return fail(err, "translation-key", resourceID)
		}
		state := "present"
		var event *AuditEvent
		var changeCounts *ChangeCounts
		var revision int64
		var revErr error
		var changefeedEvt *changefeedEvent
		if created {
			state = "created"
			// The store's created signal is the truthful key-delta count; per
			// the common-v1 changeCounts semantics an all-null created key
			// changes key presence but creates zero values (PutKey writes no
			// value rows), so only createdKeys is populated.
			changeCounts = &ChangeCounts{CreatedKeys: 1}
			revision, revErr = store.EnvironmentContentRevision(txCtx, applicationID, cmd.EnvironmentSlug)
			if revErr != nil {
				return mutationOutcome{}, revErr
			}
			event = &AuditEvent{
				Action:            ActionKeyCreated,
				ActorType:         actorType,
				ActorID:           actor.Subject.ID,
				ApplicationSlug:   application.Slug,
				EnvironmentSlug:   cmd.EnvironmentSlug,
				NamespaceSlug:     cmd.NamespaceSlug,
				Key:               cmd.Key,
				ContentRevision:   revision,
				AuditChangeCounts: map[string]string{"created": "1"},
			}
			// P5-001 (RT-002/RT-003): emit a key-created change-feed event
			// inside the same content transaction. Only actual creations
			// emit; an idempotent re-put of an existing key is a no-op.
			changefeedEvt = &changefeedEvent{
				EventType: changefeed.EventKeyCreated,
				PayloadBuilder: func(spec mutationSpec, outcome mutationOutcome) any {
					return changefeed.KeyCreatedPayload{
						EnvironmentSlug:   cmd.EnvironmentSlug,
						NamespaceSlug:     cmd.NamespaceSlug,
						TranslationKey:    cmd.Key,
						ContentRevision:   fmt.Sprintf("%d", revision),
						StructureRevision: "",
					}
				},
			}
		}
		return mutationOutcome{
			outcome: idempotency.Outcome{
				Status:  200,
				Summary: buildSummary("translation-key", resourceID, state, changeCounts),
			},
			event:           event,
			changefeedEvent: changefeedEvt,
			key:             key,
			created:         created,
		}, nil
	})
}

// PutValue supplies one exact opaque UTF-8 value (DOM-008) under
// content.write authorization with API-008 idempotency. Writing bytes
// identical to the stored value is an actual-change no-op (DOM-011): it
// advances no version and no content revision.
//
// # Optimistic concurrency (P2-008, DOM-011, RT-001)
//
// When cmd.BaseVersion is non-nil the write is a compare-and-swap on the
// per-value version: the stored version must equal *BaseVersion (0 requires
// the value to be missing). A mismatch records a 409 value_version_conflict
// known-failure outcome that writes NOTHING — the domain store completes the
// base-version check before any write (ADR-0032), so recording the outcome is
// honest — and the result carries the latest stored value for explicit
// resolution (RT-001). The conflict outcome is recorded, so a retry with the
// same idempotency key replays the 409; an intentional retry after resolving
// the conflict requires a fresh ULID.
//
// # API-008 ordering (own-commit retry)
//
// The base-version freshness check runs INSIDE the idempotency DoTx handler,
// which the primitive executes only for a first-time execution: the
// completed-record lookup precedes it, so an own-commit retry (same ULID,
// same base version, same value — the base version is part of the payload
// hash) replays the original result without re-checking the now-stale base
// version and without rewriting. Only the base version's SIGN is validated
// before the primitive (a negative value is a malformed request, 400); its
// freshness is never pre-checked outside the handler.
func (s *Service) PutValue(ctx context.Context, actor Actor, cmd PutValueCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	actorType, err := auditActorType(actor.Subject.Kind)
	if err != nil {
		// Unreachable after actor.Validate() rejected unknown subject kinds; a
		// failure here is a server-side wiring bug, not client input (the same
		// posture as the payload-hash construction failure in runMutation).
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	if err := domain.ValidateSlug(cmd.EnvironmentSlug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("environment: %w", err))
	}
	if err := domain.ValidateSlug(cmd.NamespaceSlug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("namespace: %w", err))
	}
	if err := domain.ValidateTranslationKey(cmd.Key); err != nil {
		return MutationResult{}, newError(400, CodeInvalidTranslationKey, fmt.Errorf("key: %w", err))
	}
	if err := domain.ValidateLocale(cmd.Locale); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("locale: %w", err))
	}
	if err := domain.ValidateTranslationValue(cmd.Value); err != nil {
		return MutationResult{}, newError(400, CodeInvalidTranslationValue, fmt.Errorf("value: %w", err))
	}
	if cmd.BaseVersion != nil && *cmd.BaseVersion < 0 {
		// A negative base version is a malformed request, not a stale-write
		// race: it can never match a stored version, so it is rejected before
		// the primitive with the same 400 the domain sentinel maps to.
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("baseVersion %d: %w", *cmd.BaseVersion, domain.ErrInvalidBaseVersion))
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return MutationResult{}, err
	}
	body, err := valueBody(cmd.Value, cmd.BaseVersion)
	if err != nil {
		// P2-008 R1 (spec minor 3): aligned with runMutation's HashEnvelope
		// failure mapping — the body document is a fixed shape built from
		// already-validated inputs (the value passed ValidateTranslationValue;
		// the base version is an int64), so a marshal/hash failure is a
		// server-side contract-construction bug, not client input: 500, not 400.
		return MutationResult{}, newError(500, CodeInternalError, fmt.Errorf("value body: %w", err))
	}
	resourceID := valueResourceID(application.Slug, cmd.EnvironmentSlug, cmd.NamespaceSlug, cmd.Key, cmd.Locale)
	spec := mutationSpec{
		operation: OperationPutValue,
		method:    "PUT",
		route:     RouteKeyValue,
		path: map[string]string{
			"applicationSlug": application.Slug,
			"environmentSlug": cmd.EnvironmentSlug,
			"namespaceSlug":   cmd.NamespaceSlug,
			"translationKey":  cmd.Key,
			"locale":          cmd.Locale,
		},
		body:           body,
		action:         authz.ActionContentWrite,
		environment:    cmd.EnvironmentSlug,
		namespace:      cmd.NamespaceSlug,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, application, spec, func(txCtx context.Context, store *domain.TranslationStore, applicationID string) (mutationOutcome, error) {
		var value domain.TranslationValue
		var err error
		if cmd.BaseVersion != nil {
			value, err = store.CompareAndPutValue(txCtx, applicationID, cmd.EnvironmentSlug, cmd.NamespaceSlug, cmd.Key, cmd.Locale, *cmd.BaseVersion, cmd.Value)
		} else {
			value, err = store.PutValue(txCtx, applicationID, cmd.EnvironmentSlug, cmd.NamespaceSlug, cmd.Key, cmd.Locale, cmd.Value)
		}
		if err != nil {
			if errors.Is(err, domain.ErrValueVersionConflict) {
				// RT-001 conflict path (P2-008). The domain store detected the
				// base-version mismatch BEFORE any content write, so recording
				// this known-failure outcome commits nothing but the idempotency
				// record — no content or revision write (the precise invariant;
				// the no-op revision-row lock UPDATE physically rewrites the
				// lock row while changing no data). The ambient transaction
				// still holds the revision-row lock (taken by
				// CompareAndPutValue as its first statement and held to
				// transaction end), so the re-read below observes the latest
				// committed value stably — no concurrent mutator can commit
				// while this transaction holds the lock. The re-read itself
				// makes no content or revision write, preserving the round-1
				// F2 invariant.
				//
				// P2-008 R1 (perf minor 1, deliberate keep): the re-read uses
				// the store's GetValue, whose miss path runs the four scope
				// existence checks even though CompareAndPutValue already
				// proved them under the same lock. Kept deliberately: the
				// conflict path is rare (races only), the redundancy is bounded
				// at four read round trips on the missing-value sub-path only
				// (a present-value conflict hits the skip-check read in one
				// round trip), and avoiding it would require either redefining
				// the ADR-0029-guarded P2-006 read API or adding a
				// classification-free read variant whose misuse would mask
				// missing scopes as missing values — a correctness risk worth
				// more than four reads on a rare path.
				status, code, known := classifyDomainError(err)
				if !known {
					return mutationOutcome{}, err
				}
				latest, present, readErr := store.GetValue(txCtx, applicationID, cmd.EnvironmentSlug, cmd.NamespaceSlug, cmd.Key, cmd.Locale)
				if readErr != nil {
					return mutationOutcome{}, readErr
				}
				// P2-009 round-1 F1: the conflict summary no longer carries
				// revisionVector.valueVersion — the closed common-v1
				// revisionVector schema forbids that property
				// (additionalProperties:false) and requires a full
				// contentRevision/structureRevision/exportStructureHash triple
				// the service does not read. The conflict-time per-value
				// version remains available through the read-authorized GET
				// path (valueRevision), which is the RT-001 explicit-resolution
				// flow; the first-execution result still carries the latest
				// value itself in the domain result for the service-level
				// contract, and the HTTP layer never renders it (ADR-0036).
				// Value content is never summarized (closed non-secret field set).
				outcome := mutationOutcome{
					outcome: idempotency.Outcome{
						Status:  status,
						Summary: buildSummary("translation-value", resourceID, code, nil),
						Failure: &idempotency.Failure{Code: code},
					},
				}
				if present {
					outcome.value = latest
				}
				return outcome, nil
			}
			return fail(err, "translation-value", resourceID)
		}
		revision, revErr := store.EnvironmentContentRevision(txCtx, applicationID, cmd.EnvironmentSlug)
		if revErr != nil {
			return mutationOutcome{}, revErr
		}
		// Audit policy (ADR-0030 section 6): unlike PutKey (created) and
		// DeleteValue (removed), the P2-006 store exposes no actual-change
		// signal for PutValue, and ADR-0029 forbids redefining that API while a
		// service-level pre-read would not hold the revision-row lock (so it
		// could be stale). The translation.value.written event therefore
		// records that a value-write operation completed for the cell together
		// with the resulting per-value version and content revision — accurate
		// for a no-op write too, whose revision simply does not move.
		// Suppressing no-op value-write events was deferred to P2-012; ADR-0037
		// section 5 dispositions that deferral: it remains OPEN (the store
		// signal it needs is an ADR-0029-guarded API change), and the emitted
		// no-op event is truthful (unmoved version and revision).
		event := &AuditEvent{
			Action:            ActionValueWritten,
			ActorType:         actorType,
			ActorID:           actor.Subject.ID,
			ApplicationSlug:   application.Slug,
			EnvironmentSlug:   cmd.EnvironmentSlug,
			NamespaceSlug:     cmd.NamespaceSlug,
			Key:               cmd.Key,
			Locale:            cmd.Locale,
			ContentRevision:   revision,
			AuditChangeCounts: map[string]string{"version": fmt.Sprintf("%d", value.Version)},
		}
		return mutationOutcome{
			outcome: idempotency.Outcome{
				Status: 200,
				// P2-009 round-1 F1: no revisionVector in the summary (see
				// buildSummary); the content revision remains on the audit
				// event. The store exposes no actual-change signal for
				// PutValue (ADR-0029), so no changeCounts object is emitted
				// rather than a count that could be false.
				Summary: buildSummary("translation-value", resourceID, "written", nil),
			},
			event: event,
			value: value,
			// P5-001 (RT-002/RT-003): emit a value-written change-feed event
			// inside the same content transaction.
			changefeedEvent: &changefeedEvent{
				EventType: changefeed.EventValueWritten,
				PayloadBuilder: func(spec mutationSpec, outcome mutationOutcome) any {
					return changefeed.ValueWrittenPayload{
						EnvironmentSlug:   cmd.EnvironmentSlug,
						NamespaceSlug:     cmd.NamespaceSlug,
						TranslationKey:    cmd.Key,
						Locale:            cmd.Locale,
						ValueVersion:      value.Version,
						ContentRevision:   fmt.Sprintf("%d", revision),
						StructureRevision: "",
						Missing:           false,
					}
				},
			},
		}, nil
	})
}

// DeleteKey is the integrated translation-aware environment-local DELETE
// (DOM-010): it removes environment-local key presence together with every
// value under the key through the P2-006 storage primitive, under content.write
// authorization, with API-008 idempotency and audit evidence. A missing key is
// a recorded 404 known-failure (replayed on retry), not a re-execution.
// Application/environment/namespace/language cascade activation remains P7-006.
func (s *Service) DeleteKey(ctx context.Context, actor Actor, cmd DeleteKeyCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	actorType, err := auditActorType(actor.Subject.Kind)
	if err != nil {
		// Unreachable after actor.Validate() rejected unknown subject kinds; a
		// failure here is a server-side wiring bug, not client input (the same
		// posture as the payload-hash construction failure in runMutation).
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	if err := domain.ValidateSlug(cmd.EnvironmentSlug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("environment: %w", err))
	}
	if err := domain.ValidateSlug(cmd.NamespaceSlug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("namespace: %w", err))
	}
	if err := domain.ValidateTranslationKey(cmd.Key); err != nil {
		return MutationResult{}, newError(400, CodeInvalidTranslationKey, fmt.Errorf("key: %w", err))
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return MutationResult{}, err
	}
	resourceID := keyResourceID(application.Slug, cmd.EnvironmentSlug, cmd.NamespaceSlug, cmd.Key)
	spec := mutationSpec{
		operation: OperationDeleteKey,
		method:    "DELETE",
		route:     RouteKey,
		path: map[string]string{
			"applicationSlug": application.Slug,
			"environmentSlug": cmd.EnvironmentSlug,
			"namespaceSlug":   cmd.NamespaceSlug,
			"translationKey":  cmd.Key,
		},
		body:           idempotency.NoBody(),
		action:         authz.ActionContentWrite,
		environment:    cmd.EnvironmentSlug,
		namespace:      cmd.NamespaceSlug,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, application, spec, func(txCtx context.Context, store *domain.TranslationStore, applicationID string) (mutationOutcome, error) {
		// Round-1 quality-m3/coherence-M3: an earlier revision pre-counted the
		// key's values with ListValues before calling DeleteKey. That read runs
		// BEFORE DeleteKey takes the revision-row lock, so the count could be
		// stale under a concurrent write, and it scanned the whole namespace
		// (O(namespace)). The P2-006 store exposes no lock-held per-key count
		// and ADR-0029 forbids redefining that completed API, so the
		// authoritative DOM-010 impact count belongs to P7-006's confirmation
		// flow. This task records the deletion's definitive, lock-held facts
		// instead: the actor, scope, key, idempotency key, and the environment
		// content revision read AFTER DeleteKey while this transaction still
		// holds the revision-row lock (so it is exact, not stale).
		if err := store.DeleteKey(txCtx, applicationID, cmd.EnvironmentSlug, cmd.NamespaceSlug, cmd.Key); err != nil {
			return fail(err, "translation-key", resourceID)
		}
		revision, revErr := store.EnvironmentContentRevision(txCtx, applicationID, cmd.EnvironmentSlug)
		if revErr != nil {
			return mutationOutcome{}, revErr
		}
		event := &AuditEvent{
			Action:          ActionKeyDeleted,
			ActorType:       actorType,
			ActorID:         actor.Subject.ID,
			ApplicationSlug: application.Slug,
			EnvironmentSlug: cmd.EnvironmentSlug,
			NamespaceSlug:   cmd.NamespaceSlug,
			Key:             cmd.Key,
			ContentRevision: revision,
		}
		return mutationOutcome{
			outcome: idempotency.Outcome{
				Status: 200,
				// P2-009 round-1 F1: no revisionVector (see buildSummary) and
				// no changeCounts — the store exposes no lock-held per-key
				// value count, so deletedValues cannot be stated truthfully
				// (the authoritative DOM-010 impact count belongs to P7-006).
				Summary: buildSummary("translation-key", resourceID, "deleted", nil),
			},
			event:   event,
			removed: true,
			// P5-001 (RT-002/RT-003): emit a key-deleted change-feed event
			// inside the same content transaction.
			changefeedEvent: &changefeedEvent{
				EventType: changefeed.EventKeyDeleted,
				PayloadBuilder: func(spec mutationSpec, outcome mutationOutcome) any {
					return changefeed.KeyDeletedPayload{
						EnvironmentSlug:   cmd.EnvironmentSlug,
						NamespaceSlug:     cmd.NamespaceSlug,
						TranslationKey:    cmd.Key,
						ContentRevision:   fmt.Sprintf("%d", revision),
						StructureRevision: "",
					}
				},
			},
		}, nil
	})
}

// DeleteValue returns one value to missing (DOM-009) while key presence
// remains, under content.write authorization with API-008 idempotency. A
// missing value under a present key is an actual-change no-op.
func (s *Service) DeleteValue(ctx context.Context, actor Actor, cmd DeleteValueCommand) (MutationResult, error) {
	if err := actor.Validate(); err != nil {
		return MutationResult{}, err
	}
	actorType, err := auditActorType(actor.Subject.Kind)
	if err != nil {
		// Unreachable after actor.Validate() rejected unknown subject kinds; a
		// failure here is a server-side wiring bug, not client input (the same
		// posture as the payload-hash construction failure in runMutation).
		return MutationResult{}, newError(500, CodeInternalError, err)
	}
	if err := domain.ValidateSlug(cmd.EnvironmentSlug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("environment: %w", err))
	}
	if err := domain.ValidateSlug(cmd.NamespaceSlug); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("namespace: %w", err))
	}
	if err := domain.ValidateTranslationKey(cmd.Key); err != nil {
		return MutationResult{}, newError(400, CodeInvalidTranslationKey, fmt.Errorf("key: %w", err))
	}
	if err := domain.ValidateLocale(cmd.Locale); err != nil {
		return MutationResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("locale: %w", err))
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return MutationResult{}, err
	}
	resourceID := valueResourceID(application.Slug, cmd.EnvironmentSlug, cmd.NamespaceSlug, cmd.Key, cmd.Locale)
	spec := mutationSpec{
		operation: OperationDeleteValue,
		method:    "DELETE",
		route:     RouteKeyValue,
		path: map[string]string{
			"applicationSlug": application.Slug,
			"environmentSlug": cmd.EnvironmentSlug,
			"namespaceSlug":   cmd.NamespaceSlug,
			"translationKey":  cmd.Key,
			"locale":          cmd.Locale,
		},
		body:           idempotency.NoBody(),
		action:         authz.ActionContentWrite,
		environment:    cmd.EnvironmentSlug,
		namespace:      cmd.NamespaceSlug,
		idempotencyKey: cmd.IdempotencyKey,
	}
	return s.runMutation(ctx, actor, application, spec, func(txCtx context.Context, store *domain.TranslationStore, applicationID string) (mutationOutcome, error) {
		removed, err := store.DeleteValue(txCtx, applicationID, cmd.EnvironmentSlug, cmd.NamespaceSlug, cmd.Key, cmd.Locale)
		if err != nil {
			return fail(err, "translation-value", resourceID)
		}
		state := "missing"
		var event *AuditEvent
		var changeCounts *ChangeCounts
		var revision int64
		var revErr error
		var changefeedEvt *changefeedEvent
		if removed {
			// The store's removed signal is the truthful value-delta count:
			// exactly one value returned to missing.
			changeCounts = &ChangeCounts{DeletedValues: 1}
			revision, revErr = store.EnvironmentContentRevision(txCtx, applicationID, cmd.EnvironmentSlug)
			if revErr != nil {
				return mutationOutcome{}, revErr
			}
			event = &AuditEvent{
				Action:            ActionValueDeleted,
				ActorType:         actorType,
				ActorID:           actor.Subject.ID,
				ApplicationSlug:   application.Slug,
				EnvironmentSlug:   cmd.EnvironmentSlug,
				NamespaceSlug:     cmd.NamespaceSlug,
				Key:               cmd.Key,
				Locale:            cmd.Locale,
				ContentRevision:   revision,
				AuditChangeCounts: map[string]string{"deleted": "1"},
			}
			// P5-001 (RT-002/RT-003): emit a value-written change-feed event
			// with Missing=true inside the same content transaction. Only
			// actual removals emit; deleting an already-missing value is a
			// no-op.
			changefeedEvt = &changefeedEvent{
				EventType: changefeed.EventValueWritten,
				PayloadBuilder: func(spec mutationSpec, outcome mutationOutcome) any {
					return changefeed.ValueWrittenPayload{
						EnvironmentSlug:   cmd.EnvironmentSlug,
						NamespaceSlug:     cmd.NamespaceSlug,
						TranslationKey:    cmd.Key,
						Locale:            cmd.Locale,
						ValueVersion:      0,
						ContentRevision:   fmt.Sprintf("%d", revision),
						StructureRevision: "",
						Missing:           true,
					}
				},
			}
		}
		return mutationOutcome{
			outcome: idempotency.Outcome{
				Status:  200,
				Summary: buildSummary("translation-value", resourceID, state, changeCounts),
			},
			event:           event,
			changefeedEvent: changefeedEvt,
			removed:         removed,
		}, nil
	})
}

// GetKey reads environment-local key presence under content.read
// authorization. Reads are authorized on every call and never touch the
// idempotency primitive (API-008 covers mutations only).
//
// Processing order matches the mutations and ListCells exactly (ADR-0011
// section 3: validate → resolve → authorize), so the error contract is
// grant-independent: the same malformed input returns the same 400 whether
// the caller holds an application-scope grant, an environment-scope grant, or
// no grant at all. (Round-1 F1: previously GetKey/GetValue authorized with raw
// unvalidated slugs and let validation fire inside the store, so a malformed
// environment slug returned 403 to an environment-scope-only grantee but 400
// to an application-scope grantee.)
func (s *Service) GetKey(ctx context.Context, actor Actor, applicationSlug, environmentSlug, namespaceSlug, key string) (domain.TranslationKey, error) {
	if err := actor.Validate(); err != nil {
		return domain.TranslationKey{}, err
	}
	if err := domain.ValidateSlug(environmentSlug); err != nil {
		return domain.TranslationKey{}, newError(400, CodeInvalidArgument, fmt.Errorf("environment: %w", err))
	}
	if err := domain.ValidateSlug(namespaceSlug); err != nil {
		return domain.TranslationKey{}, newError(400, CodeInvalidArgument, fmt.Errorf("namespace: %w", err))
	}
	if err := domain.ValidateTranslationKey(key); err != nil {
		return domain.TranslationKey{}, newError(400, CodeInvalidTranslationKey, fmt.Errorf("key: %w", err))
	}
	application, err := s.resolveApplication(ctx, applicationSlug)
	if err != nil {
		return domain.TranslationKey{}, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, environmentSlug, namespaceSlug); err != nil {
		return domain.TranslationKey{}, err
	}
	stored, err := s.storeOn(s.db).GetKey(ctx, application.ID, environmentSlug, namespaceSlug, key)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return domain.TranslationKey{}, newError(status, code, err)
	}
	return stored, nil
}

// GetValue reads one exact value under content.read authorization. present
// reports whether a value row exists (DOM-009): a missing value is the
// absence of a row, distinct from a present empty string, and no read path
// substitutes another locale or environment (no fallback). Processing order
// matches GetKey and the mutations (validate → resolve → authorize), so the
// error contract is grant-independent (round-1 F1).
func (s *Service) GetValue(ctx context.Context, actor Actor, applicationSlug, environmentSlug, namespaceSlug, key, locale string) (domain.TranslationValue, bool, error) {
	if err := actor.Validate(); err != nil {
		return domain.TranslationValue{}, false, err
	}
	if err := domain.ValidateSlug(environmentSlug); err != nil {
		return domain.TranslationValue{}, false, newError(400, CodeInvalidArgument, fmt.Errorf("environment: %w", err))
	}
	if err := domain.ValidateSlug(namespaceSlug); err != nil {
		return domain.TranslationValue{}, false, newError(400, CodeInvalidArgument, fmt.Errorf("namespace: %w", err))
	}
	if err := domain.ValidateTranslationKey(key); err != nil {
		return domain.TranslationValue{}, false, newError(400, CodeInvalidTranslationKey, fmt.Errorf("key: %w", err))
	}
	if err := domain.ValidateLocale(locale); err != nil {
		return domain.TranslationValue{}, false, newError(400, CodeInvalidArgument, fmt.Errorf("locale: %w", err))
	}
	application, err := s.resolveApplication(ctx, applicationSlug)
	if err != nil {
		return domain.TranslationValue{}, false, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, environmentSlug, namespaceSlug); err != nil {
		return domain.TranslationValue{}, false, err
	}
	value, present, err := s.storeOn(s.db).GetValue(ctx, application.ID, environmentSlug, namespaceSlug, key, locale)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return domain.TranslationValue{}, false, newError(status, code, err)
	}
	return value, present, nil
}

// BulkUpsert applies one atomic canonical bulk upsert batch (P3-005, API-004,
// API-006, API-008, DOM-013): every cell commits or none does, per-value base
// revisions are compare-and-swap preconditions, omitted keys and values are
// never deleted, and key creation happens only in existing namespaces. The
// batch spans many namespaces in one environment, so authorization requires
// content.write at EVERY distinct namespace the batch touches — each namespace
// is authorized before the idempotency primitive, so a revocation denies a
// replay immediately and authorization failures are never recorded.
//
// The API-008 payload hash binds the exact wire body through the
// idempotency.Body the HTTP layer computed from the raw request bytes
// (cmd.Body): a reused ULID with a different body is a 409 payload mismatch,
// and the JSON versus NDJSON encodings of the same cells are distinct
// payloads (different media types hash differently). The completed-record
// lookup inside DoTx precedes the per-value base-revision checks, so an
// own-commit retry replays the original result without re-checking the now-
// stale base revisions and without rewriting.
func (s *Service) BulkUpsert(ctx context.Context, actor Actor, cmd BulkUpsertCommand) (BulkUpsertResult, error) {
	if err := actor.Validate(); err != nil {
		return BulkUpsertResult{}, err
	}
	actorType, err := auditActorType(actor.Subject.Kind)
	if err != nil {
		// Unreachable after actor.Validate() rejected unknown subject kinds;
		// a failure here is a server-side wiring bug, not client input.
		return BulkUpsertResult{}, newError(500, CodeInternalError, err)
	}
	if err := domain.ValidateSlug(cmd.EnvironmentSlug); err != nil {
		return BulkUpsertResult{}, newError(400, CodeInvalidArgument, fmt.Errorf("environment: %w", err))
	}
	// Grant-independent batch validation BEFORE authorization and before the
	// idempotency primitive (the same validate-before-authorize order every
	// other mutation applies): limit and grammar violations are rejected for
	// every caller regardless of grants — the service surfaces them as 400
	// invalid_argument / bulk_limit_exceeded, and the HTTP layer maps the
	// bulk-limit sentinel to 413 bulk_limit_exceeded on the wire (P3-005
	// round-1 minor: the service-level status is 400; the wire status is
	// 413, matching the value_too_large posture).
	//
	// P3-008 (SEC-004): the configurable overload limits (clamped to the
	// DOM-013 ceilings at construction) apply here, so an operator can shed
	// load earlier than the normative maximums without weakening them.
	if err := domain.ValidateBulkUpsertBatchWithLimits(cmd.Items, s.bulkUpsertMaxValues, s.bulkUpsertMaxDecodedBytes); err != nil {
		if errors.Is(err, domain.ErrBulkUpsertLimitExceeded) {
			return BulkUpsertResult{}, newError(400, CodeBulkUpsertLimitExceeded, err)
		}
		return BulkUpsertResult{}, newError(400, CodeInvalidArgument, err)
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return BulkUpsertResult{}, err
	}
	// Authorize content.write at every distinct namespace the batch touches,
	// in sorted order so the reported denial is deterministic. An empty batch
	// touches no namespace and authorizes at the environment scope alone.
	namespaces := bulkDistinctNamespaces(cmd.Items)
	if len(namespaces) == 0 {
		if err := s.authorize(ctx, actor, authz.ActionContentWrite, application.ID, cmd.EnvironmentSlug, ""); err != nil {
			return BulkUpsertResult{}, err
		}
	} else {
		for _, namespace := range namespaces {
			if err := s.authorize(ctx, actor, authz.ActionContentWrite, application.ID, cmd.EnvironmentSlug, namespace); err != nil {
				return BulkUpsertResult{}, err
			}
		}
	}
	applicationScope := "application:" + application.Slug
	payloadHash, err := idempotency.HashEnvelope(idempotency.Envelope{
		Operation:        OperationBulkUpsert,
		ApplicationScope: applicationScope,
		Target: idempotency.Target{
			Method: "POST",
			Route:  RouteBulkUpsert,
			Path: map[string]string{
				"applicationSlug": application.Slug,
				"environmentSlug": cmd.EnvironmentSlug,
			},
		},
		Body: cmd.Body,
	})
	if err != nil {
		return BulkUpsertResult{}, newError(500, CodeInternalError, fmt.Errorf("build payload hash: %w", err))
	}
	request, err := idempotency.NewRequest(idempotency.Scope{
		Subject:          actor.Subject.String(),
		Operation:        OperationBulkUpsert,
		ApplicationScope: applicationScope,
	}, cmd.IdempotencyKey, payloadHash)
	if err != nil {
		return BulkUpsertResult{}, mapIdempotencyError(err)
	}

	resourceID := application.Slug + "/" + cmd.EnvironmentSlug
	var captured domain.BulkUpsertResult
	var capturedEvent *AuditEvent
	var capturedChanged int
	result, err := s.idem.DoTx(ctx, request, func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		store := s.storeOn(tx)
		bulkResult, err := store.BulkUpsert(txCtx, application.ID, cmd.EnvironmentSlug, cmd.Items)
		if err != nil {
			// A compare-and-swap conflict or a missing scope is a recorded
			// known-failure outcome: the domain store raises every one of
			// these sentinels during the lock-held classification pass,
			// BEFORE any content write (the P3-005 no-content-write
			// invariant, matching ADR-0032's single-value guarantee), so
			// recording the outcome commits nothing but the idempotency
			// record.
			if errors.Is(err, domain.ErrValueVersionConflict) {
				status, code, known := classifyDomainError(err)
				if !known {
					return idempotency.Outcome{}, err
				}
				return idempotency.Outcome{
					Status:  status,
					Summary: buildSummary("translation-bulk-upsert", resourceID, code, nil),
					Failure: &idempotency.Failure{Code: code},
				}, nil
			}
			return failBulk(err, resourceID)
		}
		captured = bulkResult
		// Audit evidence: one aggregate event per committed batch, carrying
		// the bounded change counts and the environment content revision read
		// under the same transaction (exact, not stale). An all-no-op batch
		// advanced no revision and records no event.
		if bulkResult.Changed > 0 {
			revision, revErr := store.EnvironmentContentRevision(txCtx, application.ID, cmd.EnvironmentSlug)
			if revErr != nil {
				return idempotency.Outcome{}, revErr
			}
			capturedChanged = bulkResult.Changed
			capturedEvent = &AuditEvent{
				Action:          ActionBulkUpserted,
				ActorType:       actorType,
				ActorID:         actor.Subject.ID,
				ApplicationSlug: application.Slug,
				EnvironmentSlug: cmd.EnvironmentSlug,
				ContentRevision: revision,
				AuditChangeCounts: map[string]string{
					"createdKeys":     fmt.Sprintf("%d", bulkResult.KeysCreated),
					"createdValues":   fmt.Sprintf("%d", bulkResult.ValuesCreated),
					"modifiedValues":  fmt.Sprintf("%d", bulkResult.ValuesModified),
					"deletedValues":   fmt.Sprintf("%d", bulkResult.ValuesDeleted),
					"unchangedValues": fmt.Sprintf("%d", bulkResult.Unchanged),
				},
			}
			// P5-001 (RT-002/RT-003): emit a bulk-upserted change-feed event
			// inside the same content transaction.
			if s.changefeed != nil {
				_, cfErr := s.changefeed.AppendBulkUpserted(txCtx, tx, application.Slug, changefeed.BulkUpsertedPayload{
					EnvironmentSlug:   cmd.EnvironmentSlug,
					CreatedValues:     bulkResult.ValuesCreated,
					UpdatedValues:     bulkResult.ValuesModified,
					DeletedValues:     bulkResult.ValuesDeleted,
					ContentRevision:   fmt.Sprintf("%d", revision),
					StructureRevision: "",
				})
				if cfErr != nil {
					return idempotency.Outcome{}, cfErr
				}
			}
		}
		changeCounts := &ChangeCounts{
			CreatedKeys:    bulkResult.KeysCreated,
			CreatedValues:  bulkResult.ValuesCreated,
			ModifiedValues: bulkResult.ValuesModified,
			DeletedValues:  bulkResult.ValuesDeleted,
		}
		return idempotency.Outcome{
			Status:  200,
			Summary: buildSummary("translation-bulk-upsert", resourceID, "upserted", changeCounts),
		}, nil
	})
	if err != nil {
		return BulkUpsertResult{}, mapIdempotencyError(err)
	}
	if !result.Replayed && result.Status < 400 && capturedEvent != nil {
		event := *capturedEvent
		event.IdempotencyKey = cmd.IdempotencyKey
		s.audit.RecordAudit(ctx, event)
	}
	// P5-003 (RT-003): post-commit wakeup for the realtime hub.
	if !result.Replayed && result.Status < 400 && capturedChanged > 0 && s.realtimeNotifier != nil {
		s.realtimeNotifier.NotifyCommitted(application.Slug)
	}
	return BulkUpsertResult{
		Status:   result.Status,
		Summary:  result.Summary,
		Code:     result.Record.FailureCode,
		Replayed: result.Replayed,
		Result:   captured,
		Record: MutationRecordMeta{
			IdempotencyKey:    result.Record.KeyText,
			PayloadHash:       result.PayloadHash,
			CompletedAt:       result.Record.CompletedAt,
			ExpiresAt:         result.Record.ExpiresAt,
			FailureRetryable:  result.Record.FailureRetryable,
			FailureRetryAfter: result.Record.FailureRetryAfter,
		},
	}, nil
}

// bulkDistinctNamespaces returns the distinct namespace slugs of a batch,
// sorted ascending, so multi-namespace authorization reports the first denial
// in a deterministic order.
func bulkDistinctNamespaces(items []domain.BulkUpsertItem) []string {
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		set[item.NamespaceSlug] = struct{}{}
	}
	namespaces := make([]string, 0, len(set))
	for namespace := range set {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	return namespaces
}

// failBulk classifies a domain error from the bulk upsert store call inside
// the idempotency DoTx handler. It mirrors fail() for the single-value
// mutations: expected business-rule sentinels become a recorded known-failure
// outcome; infrastructure failures return a non-nil error so the transaction
// rolls back and follows idempotency recovery. Every sentinel classifyDomain-
// Error maps known=true is raised by the bulk store before any content write
// (the require-* guards and the classification-pass compare-and-swap check),
// so recording the outcome is honest under the round-1 F2 invariant.
func failBulk(err error, resourceID string) (idempotency.Outcome, error) {
	status, code, known := classifyDomainError(err)
	if !known {
		return idempotency.Outcome{}, err
	}
	return idempotency.Outcome{
		Status:  status,
		Summary: buildSummary("translation-bulk-upsert", resourceID, code, nil),
		Failure: &idempotency.Failure{Code: code},
	}, nil
}
