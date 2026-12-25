// Package translations implements the translation CRUD and structured-filter
// application service of implementation plan P2-007 (requirements DOM-007,
// DOM-010, DOM-012, API-008).
//
// # Scope
//
// The service is the authorization- and idempotency-aware layer directly
// above the P2-006 storage primitives. It composes, by constructor
// injection:
//
//   - the P2-006 domain.TranslationStore (key/value storage semantics,
//     DOM-007/008/009/011/013), which it never redefines;
//   - the P2-001 authz.Engine (the AUTH-003 scope matrix), which decides
//     every read (content.read) and write (content.write);
//   - the P2-001 idempotency.Service (the shared API-008 primitive), which
//     wraps every public mutation with ULID single-flight, original-status
//     replay, payload-mismatch 409, and expiry 410;
//   - an AuditRecorder contract port (the translation.* action contracts),
//     following the identity package's P1-003 pattern. Durable mutation
//     auditing through the P1-005 AuditAppender is delivered by the audit
//     package's TranslationBridge (P2-012, ADR-0037); the P2-014 composition
//     root will inject it at the wiring seam below, not here (no production
//     composition root mounts this service yet).
//
// The service owns:
//
//   - Environment-local create/read/update/delete of key presence and
//     values (DOM-007): every command is scoped to one application, one
//     environment, and one namespace; key presence and values are
//     environment-local, so the same key text in another environment or
//     namespace is independent.
//   - The integrated translation-aware environment-local DELETE acceptance
//     (DOM-010): DeleteKey removes environment-local key presence together
//     with its values through the P2-006 storage primitive, under P2-001
//     authorization, with audit evidence. Application, environment,
//     namespace, and language cascade activation remains P7-006 and is
//     deliberately NOT implemented here.
//   - Structured search only (DOM-012): ListCells supports environment,
//     namespace, locale, missing/empty state, exact-key, and key-prefix
//     filters with deterministic cursor pagination. There is no arbitrary
//     value substring or full-text search in v1.
//   - API-008 on every public mutation: each mutation builds the ADR-0011
//     canonical payload hash over the target (path identity) and body and
//     executes through idempotency.Service.DoTx, so the domain mutation and
//     the completed idempotency record commit in one transaction.
//
// # Layering (ADR-0002)
//
// The package depends on internal/domain, internal/authz,
// internal/idempotency, internal/canonical, and the driver-neutral
// internal/storage/contract. It imports no concrete database adapter and no
// HTTP package; the canonical REST endpoints that mount this service are
// P2-009 scope. It defines its own audit contract port and never imports
// internal/audit (the dependency runs one-directionally from audit to this
// package, exactly like audit/identity.go).
//
// # Error model
//
// Every failure is an *Error carrying an HTTP status mapping and a stable
// machine-readable code (ADR-0026), so the future HTTP layer (P2-009) and
// the conformance suite assert on the same surface. Authorization is
// evaluated BEFORE the idempotency primitive on every call (ADR-0011
// section 3 processing order), so a revocation denies a replay immediately
// and authorization failures are never recorded as idempotency outcomes.
package translations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/changefeed"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/outbox"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/snapshotfile"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// Stable machine-readable error codes (ADR-0026). The HTTP layer maps these
// onto the contract error schema in P2-009; the conformance suite asserts
// them directly.
const (
	CodePermissionDenied         = "permission_denied"
	CodeApplicationNotFound      = "application_not_found"
	CodeEnvironmentNotFound      = "environment_not_found"
	CodeNamespaceNotFound        = "namespace_not_found"
	CodeLanguageNotFound         = "language_not_found"
	CodeTranslationKeyNotFound   = "translation_key_not_found"
	CodeInvalidArgument          = "invalid_argument"
	CodeInvalidTranslationKey    = "invalid_translation_key"
	CodeInvalidTranslationValue  = "invalid_translation_value"
	CodeTranslationValueTooLarge = "translation_value_too_large"
	CodeValueVersionConflict     = "value_version_conflict"
	CodeBulkUpsertLimitExceeded  = "bulk_limit_exceeded"
	// CodeDiffSnapshotChanged is the P4-002 paginated-diff staleness
	// rejection: a presentation cursor's bound snapshot fingerprint (the
	// revision vectors plus the change-set hash) no longer matches the fresh
	// one-snapshot state, so the pagination session is rejected and the
	// client restarts from the first page. The HTTP layer maps it onto the
	// ALREADY-REGISTERED contract code revision_conflict (409 — "a value,
	// content, or structure revision no longer matches",
	// docs/contract/error-codes-v1.json); no new contract code is added.
	CodeDiffSnapshotChanged = "diff_snapshot_changed"
	// CodeCopyPredecessorChanged is the P4-004 copy-planning staleness
	// rejection (fix round ruling m6, recorded in ADR-0054): the proposed
	// source no longer matches the target's immediate predecessor in the
	// CURRENT linear order — the environment order changed since the
	// caller's view (a concurrent reorder), so this is a 409 state conflict,
	// not a 400 malformed request. The HTTP layer maps it onto the
	// ALREADY-REGISTERED contract code revision_conflict (409); no new
	// contract code is added.
	CodeCopyPredecessorChanged = "copy_predecessor_changed"
	// CodeCopySnapshotChanged is the P4-006 copy-preview staleness
	// rejection (fix round ruling ux-1, recorded in ADR-0055): the declared
	// review basis or a bound revision no longer matches the planned copy
	// state, so the truthful recovery is a FRESH COPY PREVIEW — the
	// copy-specific counterpart of CodeDiffSnapshotChanged, whose
	// diff-specific fixed client message ("restart the review from the
	// first page") is wrong for a first-page copy preview where no page was
	// ever issued. The HTTP layer maps it onto the ALREADY-REGISTERED
	// contract code revision_conflict (409); no new contract code is added.
	CodeCopySnapshotChanged = "copy_snapshot_changed"
	CodeInternalError       = "internal_error"
)

// ErrorDetail is one structured wire detail of a service rejection (the
// error-v1 schema's closed {field, reason, message} object). It is populated
// ONLY for rejections whose subject is the caller's OWN request payload —
// the P4-007 DFF-007 completeness family (fix-round ruling: the offending
// key/locale/namespace is the client's own payload, so naming it leaks
// nothing about server state). Authorization and existence rejections keep
// the generic anti-enumeration pattern and carry no details.
type ErrorDetail struct {
	Field   string
	Reason  string
	Message string
}

// Error is one service-level failure: an HTTP status mapping, a stable
// machine-readable code, the wrapped cause, and any structured wire details.
type Error struct {
	Status  int
	Code    string
	Err     error
	Details []ErrorDetail
}

func (e *Error) Error() string {
	return fmt.Sprintf("HTTP %d %s: %v", e.Status, e.Code, e.Err)
}

// Unwrap returns the wrapped cause.
func (e *Error) Unwrap() error { return e.Err }

func newError(status int, code string, err error) *Error {
	return &Error{Status: status, Code: code, Err: err}
}

// newDetailedError builds a classified rejection carrying one structured wire
// detail that names the caller's own payload position (P4-007 fix round,
// ADR-0056): the field locates the offending element inside the client's own
// desired-state payload, the reason is the error-v1 schema's machine token
// (^[a-z][a-z0-9_]{1,63}$), and the message is the human-readable sentence
// (1-512 bytes). Used ONLY by the DFF-007 completeness family.
func newDetailedError(status int, code, field, reason, message string, err error) *Error {
	return &Error{
		Status: status,
		Code:   code,
		Err:    err,
		Details: []ErrorDetail{{
			Field:   field,
			Reason:  reason,
			Message: message,
		}},
	}
}

// errPermissionDenied builds the 403 default-deny answer. The reason is the
// engine's machine-readable, non-secret decision reason.
func errPermissionDenied(action authz.Action, reason string) *Error {
	return newError(403, CodePermissionDenied,
		fmt.Errorf("action %q denied (%s)", action, reason))
}

// Actor is the authenticated principal driving one call. Subject is the
// authz engine subject; its String() form ("user:<id>" / "api-key:<id>") is
// exactly the API-008 idempotency subject and the audit actor identity, so
// the three consumers can never disagree about who acted.
type Actor struct {
	Subject authz.Subject
}

// Validate checks the actor subject shape.
func (a Actor) Validate() error {
	if err := a.Subject.Validate(); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("actor: %w", err))
	}
	return nil
}

// Service is the translation application service. The zero value is not
// usable; construct one with NewService.
type Service struct {
	db                        domain.DB // pool handle; reads and read-only snapshots
	rebind                    domain.Rebinder
	storeOpts                 []domain.StoreOption
	applications              *domain.ApplicationStore
	languages                 *domain.LanguageStore
	namespaces                *domain.NamespaceStore
	environments              *domain.EnvironmentStore
	engine                    *authz.Engine
	idem                      *idempotency.Service
	receipts                  *receipts.Service
	audit                     AuditRecorder
	snapshotFiles             *snapshotfile.Manager
	bulkUpsertMaxValues       int
	bulkUpsertMaxDecodedBytes int64
	// previewAfterSnapshotReadHook is test instrumentation (coordinator
	// ruling R-K(2), recorded in ADR-0053): it fires after the preview
	// snapshot read transaction commits and before the diff computation, so
	// a test can commit a concurrent write inside that window
	// deterministically (barrier-synchronized, no wall-clock pacing). Nil in
	// production.
	previewAfterSnapshotReadHook func(ctx context.Context)
	// copyPlanAfterOrderReadHook is test instrumentation (P4-004 fix round
	// ruling m4a, recorded in ADR-0054): it fires INSIDE the copy-planning
	// snapshot transaction, immediately after the environment order read and
	// predecessor resolution and before the content reads, so a test can
	// commit a concurrent reorder in that window deterministically
	// (barrier-synchronized, no wall-clock pacing) and prove the plan never
	// tears. Nil in production.
	copyPlanAfterOrderReadHook func(ctx context.Context)
	// copyApplyAfterWritesHook is test instrumentation (P4-006, recorded in
	// ADR-0055 §15): it fires INSIDE the copy-apply transaction, after the staged
	// set-based mirror writes and before the outbox append, so a test can
	// inject a mid-apply failure deterministically (barrier-synchronized, no
	// wall-clock pacing) and prove the rollback leaves no partial mirror and
	// no orphan outbox event (DFF-005/RT-003 failure injection). A non-nil
	// error return aborts the apply. Nil in production.
	copyApplyAfterWritesHook func(ctx context.Context) error
	// copyApplyBeforeTxHook is test instrumentation (P4-006, recorded in
	// ADR-0055 §15): it fires after the copy apply's pre-execution
	// authorization and phase-A/B planning and before the idempotency DoTx,
	// so a test can commit a grant revocation or environment reorder in that
	// window deterministically and prove the in-transaction revalidation
	// (coordinator pins 3 and 5) fails the apply closed. Nil in production.
	copyApplyBeforeTxHook func(ctx context.Context)
	// copyApplyAfterSnapshotReadHook is test instrumentation (P4-006 fix
	// round ruling G-1, recorded in ADR-0055 §15): it fires after the copy
	// apply's phase-B snapshot read transaction commits and before the
	// O(K×L) diff computation, so a test can commit a concurrent content
	// edit inside that compute window deterministically
	// (barrier-synchronized, no wall-clock pacing) and prove the phase-C
	// bound-revision revalidation catches it (recorded 409, zero writes) —
	// never a torn or lost write. Nil in production.
	copyApplyAfterSnapshotReadHook func(ctx context.Context)
	// exactReplaceApplyBeforeTxHook is test instrumentation (P4-007,
	// recorded in ADR-0056): it fires after the exact-replace apply's
	// pre-execution authorization and phase-A/B planning and before the
	// idempotency DoTx, so a test can commit a grant revocation or a
	// concurrent edit in that window deterministically and prove the
	// in-transaction revalidation fails the apply closed. Nil in production.
	exactReplaceApplyBeforeTxHook func(ctx context.Context)
	// exactReplaceAfterSnapshotReadHook is test instrumentation (P4-007,
	// recorded in ADR-0056): on the APPLY path only (the P4-006 precedent —
	// copyApplyAfterSnapshotReadHook is apply-only too), it fires after the
	// phase-B snapshot read transaction commits and before the O(K×L)
	// computation, so a test can commit a concurrent content edit inside
	// that compute window deterministically (barrier-synchronized, no
	// wall-clock pacing) and prove the phase-C bound-revision revalidation
	// catches it (recorded 409, zero writes) — never a torn or lost write.
	// The preview path never fires it (a preview must not trip the apply's
	// compute-window barrier). Nil in production.
	exactReplaceAfterSnapshotReadHook func(ctx context.Context)
	// exactReplaceApplyAfterWritesHook is test instrumentation (P4-007,
	// recorded in ADR-0056): it fires INSIDE the exact-replace apply
	// transaction, after the staged set-based mirror writes and before the
	// outbox append, so a test can inject a mid-apply failure deterministically
	// (barrier-synchronized, no wall-clock pacing) and prove the rollback
	// leaves no partial state and no orphan outbox event (DFF-005/RT-003
	// failure injection). A non-nil error return aborts the apply. Nil in
	// production.
	exactReplaceApplyAfterWritesHook func(ctx context.Context) error
	// applyTxHooks is benchmark instrumentation (P4-010, recorded in
	// ADR-0059): transaction-boundary hooks passed through to the idempotency
	// DoTx of the two APPLY flows (ApplyPreviousCopy, ApplyExactReplace) only,
	// so a benchmark can timestamp the apply's write transaction
	// (contract.WithTx AfterBegin/AfterCommit) and measure the write-lock hold
	// window honestly. Nil in production and in every existing test; the zero
	// value is behaviour-identical to the plain DoTx call.
	applyTxHooks contract.TxHooks
	// outbox is the P4-005 generic transactional outbox appender (RT-003).
	// Nil means the outbox is not configured; the copy-apply flow fails
	// closed with a coded internal error when it is absent (the
	// receipts-not-configured pattern).
	outbox *outbox.Appender
	// changefeed is the P5-001 durable per-application change feed
	// (RT-002/RT-003/DOM-011). When configured, single-value writes, key
	// creation/deletion, and bulk upserts append typed events inside their
	// content transactions. Nil means the change feed is not configured;
	// mutations proceed without change-feed events (the P5-001 layer is
	// additive and never blocks a write).
	changefeed *changefeed.Feed
	// realtimeNotifier is the P5-003 post-commit wakeup port (RT-003). After
	// a content transaction commits, the service invokes NotifyCommitted with
	// the application slug so the realtime hub wakes subscribed connections.
	// Nil means no post-commit wakeup (the polling relay still recovers).
	realtimeNotifier RealtimeNotifier
	// engineOn builds an authorization engine whose every input read runs
	// through the given handle — the ambient apply transaction (P4-006
	// coordinator pin 5, recorded in ADR-0055). The returned engine must be
	// cache-less so the in-transaction revalidation reads FRESH grant state
	// (a decision cache could serve pre-revocation grants up to its TTL —
	// the fail-open direction). Nil means in-transaction authorization
	// revalidation is not configured; the copy-apply flow fails closed with
	// a coded internal error when it is absent.
	engineOn func(db domain.DBTX) *authz.Engine
	// now is the service clock for the copy-apply flow's staged row
	// timestamps (P4-006). Production leaves it nil (real UTC clock); tests
	// inject the manual clock.
	now func() time.Time
}

// Config carries the service's injected dependencies as a named struct
// (round-1 ux-m8: the constructor previously took eight positional
// parameters, which invited misordered wiring at the composition root).
type Config struct {
	// DB is the pool handle (a *sql.DB or *contract.Handle) used for reads and
	// for the read-only snapshots ListCells takes.
	DB domain.DB
	// Rebind is the backend placeholder rebinder.
	Rebind domain.Rebinder
	// StoreOptions are the domain store options (clock, ID generator) reused
	// when a mutation builds a transaction-bound store inside the idempotency
	// DoTx handler.
	StoreOptions []domain.StoreOption
	// Applications resolves public application slugs to internal IDs.
	Applications *domain.ApplicationStore
	// Languages reads the application's ordered locale list (grid dimension).
	Languages *domain.LanguageStore
	// Namespaces reads the application's namespace set (grid dimension).
	Namespaces *domain.NamespaceStore
	// Environments checks environment existence for deterministic filter-target
	// classification (coherence M2).
	Environments *domain.EnvironmentStore
	// Engine is the P2-001 authorization engine.
	Engine *authz.Engine
	// Idempotency is the P2-001 shared API-008 primitive.
	Idempotency *idempotency.Service
	// Receipts is the P4-003 opaque preview-receipt primitive (DFF-004,
	// DOM-011). Nil means preview receipts are not configured; the diff
	// presentation reads (P4-002) never need it, and PreviewDiff reports a
	// coded internal error when it is absent.
	Receipts *receipts.Service
	// Audit is the audit contract recorder; nil keeps the no-op recorder.
	// Replays never re-emit; only a committed first execution emits.
	Audit AuditRecorder
	// SnapshotFiles is the P3-002 bounded, access-controlled temporary-file
	// manager used by ExportSnapshotFile to materialize disk-backed export
	// snapshots (API-003, SEC-004). Nil selects snapshotfile.DefaultManager()
	// (the OS temp directory with DefaultBounds), so existing composition roots
	// gain disk-backed exports without wiring; tests and the production root
	// inject an explicit manager to control the directory and bounds.
	SnapshotFiles *snapshotfile.Manager
	// BulkUpsertMaxValues is the P3-008 configurable cap on one bulk upsert
	// batch's value count (SEC-004). Zero selects domain.MaxBulkUpsertValues
	// (the DOM-013 normative ceiling). A configured value above the ceiling is
	// clamped to the ceiling — configuration may lower the limit to shed load
	// earlier but never weaken the normative bound.
	BulkUpsertMaxValues int
	// BulkUpsertMaxDecodedBytes is the P3-008 configurable cap on one bulk
	// upsert batch's decoded size in bytes (SEC-004). Zero selects
	// domain.MaxBulkUpsertDecodedBytes (the DOM-013 normative ceiling). A
	// configured value above the ceiling is clamped to the ceiling.
	BulkUpsertMaxDecodedBytes int64
	// PreviewAfterSnapshotReadHook is test instrumentation (coordinator
	// ruling R-K(2), recorded in ADR-0053) — see the Service field. Nil in
	// production.
	PreviewAfterSnapshotReadHook func(ctx context.Context)
	// CopyPlanAfterOrderReadHook is test instrumentation (P4-004 fix round
	// ruling m4a, recorded in ADR-0054) — see the Service field. Nil in
	// production.
	CopyPlanAfterOrderReadHook func(ctx context.Context)
	// CopyApplyAfterWritesHook is test instrumentation (P4-006, recorded in
	// ADR-0055 §15) — see the Service field. Nil in production.
	CopyApplyAfterWritesHook func(ctx context.Context) error
	// CopyApplyBeforeTxHook is test instrumentation (P4-006, recorded in
	// ADR-0055 §15) — see the Service field. Nil in production.
	CopyApplyBeforeTxHook func(ctx context.Context)
	// CopyApplyAfterSnapshotReadHook is test instrumentation (P4-006 fix
	// round ruling G-1, recorded in ADR-0055 §15) — see the Service field.
	// Nil in production.
	CopyApplyAfterSnapshotReadHook func(ctx context.Context)
	// Outbox is the P4-005 generic transactional outbox appender (RT-003)
	// the copy-apply flow appends its one environment-replaced event
	// through, inside the apply transaction (DFF-006). Nil means the outbox
	// is not configured; the copy-apply flow fails closed with a coded
	// internal error when it is absent.
	Outbox *outbox.Appender
	// Changefeed is the P5-001 durable per-application change feed
	// (RT-002/RT-003/DOM-011/OPS-005). When configured, single-value writes,
	// key creation/deletion, and bulk upserts append typed change-feed events
	// inside their content transactions, so every committed mutation leaves a
	// durable replay record (RT-003). Nil means the change feed is not
	// configured; mutations proceed without change-feed events (additive,
	// never blocks a write).
	Changefeed *changefeed.Feed
	// RealtimeNotifier is the P5-003 post-commit wakeup port (RT-003). After
	// a content transaction commits, the service invokes NotifyCommitted with
	// the application slug so the realtime hub wakes subscribed connections.
	// The hub's polling relay recovers any missed wakeup from the durable
	// feed, so a nil notifier degrades gracefully. Nil in tests that do not
	// exercise realtime delivery.
	RealtimeNotifier RealtimeNotifier
	// EngineOn builds an authorization engine whose every input read runs
	// through the given handle — the ambient apply transaction (P4-006
	// coordinator pin 5, recorded in ADR-0055) — for the in-transaction
	// authorization revalidation of the copy apply. The returned engine must
	// be cache-less (fresh grant state; see the Service field). Nil means
	// in-transaction revalidation is not configured; the copy-apply flow
	// fails closed with a coded internal error when it is absent.
	EngineOn func(db domain.DBTX) *authz.Engine
	// ExactReplaceApplyBeforeTxHook is test instrumentation (P4-007,
	// recorded in ADR-0056) — see the Service field. Nil in production.
	ExactReplaceApplyBeforeTxHook func(ctx context.Context)
	// ExactReplaceAfterSnapshotReadHook is test instrumentation (P4-007,
	// recorded in ADR-0056) — see the Service field. Nil in production.
	ExactReplaceAfterSnapshotReadHook func(ctx context.Context)
	// ExactReplaceApplyAfterWritesHook is test instrumentation (P4-007,
	// recorded in ADR-0056) — see the Service field. Nil in production.
	ExactReplaceApplyAfterWritesHook func(ctx context.Context) error
	// ApplyTxHooks is benchmark instrumentation (P4-010, recorded in
	// ADR-0059) — see the Service field. Nil in production.
	ApplyTxHooks contract.TxHooks
	// Clock is the service clock for the copy-apply flow's staged row
	// timestamps (P4-006). Nil selects the real UTC clock; tests inject the
	// manual clock.
	Clock func() time.Time
}

// RealtimeNotifier is the P5-003 post-commit wakeup port (RT-003). After a
// content transaction commits, the service invokes NotifyCommitted with the
// application slug so the realtime hub wakes subscribed connections. The
// hub's polling relay recovers any missed wakeup from the durable change
// feed, so notification is best-effort and a nil notifier degrades
// gracefully. The port keeps the translations package free of any realtime
// import (ADR-0002 module boundaries); the production adapter wraps
// realtime.Hub.NotifyCommitted.
type RealtimeNotifier interface {
	NotifyCommitted(applicationSlug string)
}

// RealtimeNotifierFunc adapts a function to the RealtimeNotifier port.
type RealtimeNotifierFunc func(applicationSlug string)

// NotifyCommitted implements RealtimeNotifier.
func (f RealtimeNotifierFunc) NotifyCommitted(applicationSlug string) {
	f(applicationSlug)
}

// NewService builds the translation service over the injected Config. It
// returns an error on nil required dependencies, which are programmer errors
// surfaced at the composition root.
func NewService(cfg Config) (*Service, error) {
	if cfg.DB == nil {
		return nil, fmt.Errorf("translations: NewService requires a database handle")
	}
	if cfg.Rebind == nil {
		return nil, fmt.Errorf("translations: NewService requires a rebinder")
	}
	if cfg.Applications == nil {
		return nil, fmt.Errorf("translations: NewService requires an application store")
	}
	if cfg.Languages == nil {
		return nil, fmt.Errorf("translations: NewService requires a language store")
	}
	if cfg.Namespaces == nil {
		return nil, fmt.Errorf("translations: NewService requires a namespace store")
	}
	if cfg.Environments == nil {
		return nil, fmt.Errorf("translations: NewService requires an environment store")
	}
	if cfg.Engine == nil {
		return nil, fmt.Errorf("translations: NewService requires an authorization engine")
	}
	if cfg.Idempotency == nil {
		return nil, fmt.Errorf("translations: NewService requires an idempotency service")
	}
	audit := cfg.Audit
	if audit == nil {
		audit = NoopAuditRecorder
	}
	snapshotFiles := cfg.SnapshotFiles
	if snapshotFiles == nil {
		var err error
		snapshotFiles, err = snapshotfile.DefaultManager()
		if err != nil {
			return nil, fmt.Errorf("translations: NewService default snapshot file manager: %w", err)
		}
	}
	// P3-008: clamp the configurable bulk upsert limits to the DOM-013
	// normative ceilings. Zero selects the ceiling; a value above the ceiling
	// is clamped down (configuration may lower the limit to shed load earlier
	// but never weaken the normative bound).
	bulkUpsertMaxValues := cfg.BulkUpsertMaxValues
	if bulkUpsertMaxValues <= 0 || bulkUpsertMaxValues > domain.MaxBulkUpsertValues {
		bulkUpsertMaxValues = domain.MaxBulkUpsertValues
	}
	bulkUpsertMaxDecodedBytes := cfg.BulkUpsertMaxDecodedBytes
	if bulkUpsertMaxDecodedBytes <= 0 || bulkUpsertMaxDecodedBytes > domain.MaxBulkUpsertDecodedBytes {
		bulkUpsertMaxDecodedBytes = domain.MaxBulkUpsertDecodedBytes
	}
	return &Service{
		db:                                cfg.DB,
		rebind:                            cfg.Rebind,
		storeOpts:                         cfg.StoreOptions,
		applications:                      cfg.Applications,
		languages:                         cfg.Languages,
		namespaces:                        cfg.Namespaces,
		environments:                      cfg.Environments,
		engine:                            cfg.Engine,
		idem:                              cfg.Idempotency,
		receipts:                          cfg.Receipts,
		audit:                             audit,
		snapshotFiles:                     snapshotFiles,
		bulkUpsertMaxValues:               bulkUpsertMaxValues,
		bulkUpsertMaxDecodedBytes:         bulkUpsertMaxDecodedBytes,
		previewAfterSnapshotReadHook:      cfg.PreviewAfterSnapshotReadHook,
		copyPlanAfterOrderReadHook:        cfg.CopyPlanAfterOrderReadHook,
		copyApplyAfterWritesHook:          cfg.CopyApplyAfterWritesHook,
		copyApplyBeforeTxHook:             cfg.CopyApplyBeforeTxHook,
		copyApplyAfterSnapshotReadHook:    cfg.CopyApplyAfterSnapshotReadHook,
		exactReplaceApplyBeforeTxHook:     cfg.ExactReplaceApplyBeforeTxHook,
		exactReplaceAfterSnapshotReadHook: cfg.ExactReplaceAfterSnapshotReadHook,
		exactReplaceApplyAfterWritesHook:  cfg.ExactReplaceApplyAfterWritesHook,
		applyTxHooks:                      cfg.ApplyTxHooks,
		outbox:                            cfg.Outbox,
		changefeed:                        cfg.Changefeed,
		realtimeNotifier:                  cfg.RealtimeNotifier,
		engineOn:                          cfg.EngineOn,
		now:                               clockOrReal(cfg.Clock),
	}, nil
}

// clockOrReal selects the injected clock or the real UTC clock.
func clockOrReal(clock func() time.Time) func() time.Time {
	if clock != nil {
		return clock
	}
	return func() time.Time { return time.Now().UTC() }
}

// storeOn builds a translation store over the given handle. For the pool
// handle this is a read store; inside an idempotency DoTx handler the handle
// is the ambient *sql.Tx, so the domain mutation joins the idempotency
// transaction (the domain ambient-transaction pattern) and commits atomically
// with the completed idempotency record.
func (s *Service) storeOn(db domain.DBTX) *domain.TranslationStore {
	return domain.NewTranslationStore(db, s.rebind, s.storeOpts...)
}

// resolveApplication maps the public application slug to the stored
// application (whose ID the domain stores and the authz engine key on). A
// missing application reports CodeApplicationNotFound.
//
// P2-009 round-1 F5: the HTTP layer resolves the application once per request
// (reqscope.ResolveApplication, which applies the fixed 404 for unknown slugs
// and the cross-application API-key bind at resolution time) and carries the
// resolved application through the request context (WithResolvedApplication).
// When the carried application's slug matches this call's slug, the duplicate
// BySlug read is skipped — the carrier IS the same request's resolution, so
// the service observes exactly what the gate authorized. The slug equality
// check keeps the seam honest: an absent or mismatched carrier falls back to
// the authoritative store read, so every non-HTTP caller (tests, future
// composition roots) keeps the original behavior unchanged.
func (s *Service) resolveApplication(ctx context.Context, slug string) (domain.Application, error) {
	if err := domain.ValidateSlug(slug); err != nil {
		return domain.Application{}, newError(400, CodeInvalidArgument, fmt.Errorf("application slug: %w", err))
	}
	if application, ok := resolvedApplicationFromContext(ctx); ok && application.Slug == slug {
		return application, nil
	}
	application, err := s.applications.BySlug(ctx, slug)
	if err != nil {
		if errors.Is(err, domain.ErrApplicationNotFound) {
			return domain.Application{}, newError(404, CodeApplicationNotFound, fmt.Errorf("application %q", slug))
		}
		return domain.Application{}, newError(500, CodeInternalError, fmt.Errorf("resolve application %q: %w", slug, err))
	}
	return application, nil
}

// resolvedApplicationContextKey is the unexported context key type for the
// resolved-application carrier (P2-009 round-1 F5). Unexported so no package
// outside internal/translations can forge or misread the carrier; the HTTP
// layer sets it through WithResolvedApplication only after reqscope's
// ResolveApplication succeeded.
type resolvedApplicationContextKey struct{}

// WithResolvedApplication returns a context carrying the application the
// HTTP layer already resolved for this request, so the service skips the
// duplicate BySlug read (P2-009 round-1 F5). The service verifies the
// carrier's slug against each command's slug before trusting it.
func WithResolvedApplication(ctx context.Context, application domain.Application) context.Context {
	return context.WithValue(ctx, resolvedApplicationContextKey{}, application)
}

// resolvedApplicationFromContext reads the carried application, if any.
func resolvedApplicationFromContext(ctx context.Context) (domain.Application, bool) {
	application, ok := ctx.Value(resolvedApplicationContextKey{}).(domain.Application)
	return application, ok
}

// authorize runs one engine decision and maps a default-deny to the 403
// service error. Infrastructure failures surface as 500.
func (s *Service) authorize(ctx context.Context, actor Actor, action authz.Action, applicationID, environment, namespace string) error {
	decision, err := s.engine.Authorize(ctx, authz.Request{
		Subject:       actor.Subject,
		Action:        action,
		ApplicationID: applicationID,
		Environment:   environment,
		Namespace:     namespace,
	})
	if err != nil {
		return newError(500, CodeInternalError, fmt.Errorf("authorize %q: %w", action, err))
	}
	if !decision.Allowed {
		return errPermissionDenied(action, decision.Reason)
	}
	return nil
}

// classifyDomainError maps a domain store failure onto the service error
// surface. It reports known=true for the expected business-rule sentinels
// (which a mutation records as a known-failure idempotency outcome) and
// known=false for infrastructure failures (which roll the transaction back
// and follow idempotency recovery rather than being recorded).
//
// # The known=true set is exactly the no-content-write sentinels (round-1 F2)
//
// A known=true sentinel is recorded as a known-failure idempotency outcome
// with a nil handler error, which COMMITS the ambient DoTx transaction. That
// is only honest when the failing store call made no content or revision
// write — no translation-table write and no revision advance. (Precision
// note, P2-008 R1: the revision-row lock is a no-op UPDATE of
// application_revisions that physically rewrites the lock row while changing
// no data; the invariant is about content and revisions, not physical row
// rewrites.) Every sentinel mapped known=true here is raised by the domain
// store BEFORE any content write at every call site this package uses:
//
//   - the not-found sentinels come from lockApplicationRevisionRowTx (the
//     first statement) or the requireEnvironmentRow/requireNamespaceRow/
//     requireLanguageRow/readKey guards, all of which precede any insert or
//     delete;
//   - the invalid-* sentinels are input validation, which this package also
//     repeats before DoTx, so they are doubly unreachable inside a handler;
//   - ErrValueVersionConflict has been known=true since P2-008: the domain
//     putValue now reads the value row and completes the compare-and-swap
//     base-version check BEFORE ensureKeyTx (the only statement that can
//     insert), so every conflict branch makes no content or revision write by
//     construction — pinned by domain
//     TestTranslationCompareAndSwapConflictIsWriteFree inside a committing
//     ambient transaction on both backends. (P2-007 round-1 F2 deliberately
//     left it known=false because the P2-006 statement order could raise it
//     after ensureKeyTx inserted a key-presence row; ADR-0032 records the
//     reorder that lifted that
//     restriction.)
func classifyDomainError(err error) (status int, code string, known bool) {
	switch {
	case errors.Is(err, domain.ErrApplicationNotFound):
		return 404, CodeApplicationNotFound, true
	case errors.Is(err, domain.ErrEnvironmentNotFound):
		return 404, CodeEnvironmentNotFound, true
	case errors.Is(err, domain.ErrNamespaceNotFound):
		return 404, CodeNamespaceNotFound, true
	case errors.Is(err, domain.ErrLanguageNotFound):
		return 404, CodeLanguageNotFound, true
	case errors.Is(err, domain.ErrTranslationKeyNotFound):
		return 404, CodeTranslationKeyNotFound, true
	case errors.Is(err, domain.ErrValueVersionConflict):
		return 409, CodeValueVersionConflict, true
	case errors.Is(err, domain.ErrInvalidTranslationKey):
		return 400, CodeInvalidTranslationKey, true
	case errors.Is(err, domain.ErrInvalidTranslationValue):
		return 400, CodeInvalidTranslationValue, true
	case errors.Is(err, domain.ErrTranslationValueTooLarge):
		// P2-009 round-1 (ux minor 8): known=false. The registry maps this
		// sentinel to 413 value_too_large, and 413 is NOT in the OpenAPI
		// x-api008-replay-contract recordableStatuses — recording it would
		// produce a replay envelope the contract forbids. The sentinel is
		// unreachable inside a mutate handler anyway (the service re-validates
		// the value bytes before DoTx), so if it ever fired here it must roll
		// back as a non-recorded rejection, never record a 400/413 outcome.
		return 400, CodeTranslationValueTooLarge, false
	case errors.Is(err, domain.ErrBulkUpsertLimitExceeded):
		// P3-005: same posture as ErrTranslationValueTooLarge — the registry
		// maps this sentinel to 413 bulk_limit_exceeded, which is not in the
		// recordable statuses, so known=false. The service pre-validates the
		// batch before DoTx, making this unreachable inside a handler; if it
		// ever fired it must roll back, never record.
		return 400, CodeBulkUpsertLimitExceeded, false
	case errors.Is(err, domain.ErrInvalidSlug),
		errors.Is(err, domain.ErrInvalidLocale),
		errors.Is(err, domain.ErrInvalidDescriptor),
		errors.Is(err, domain.ErrInvalidBaseVersion):
		return 400, CodeInvalidArgument, true
	case errors.Is(err, domain.ErrStorageUnavailable):
		// P2-009 round-1 F4: infrastructure failure with a truthful 503
		// status at the service level (ADR-0026 D2). known=false either way —
		// the transaction rolls back and follows idempotency recovery — and
		// the HTTP layer maps the wrapped sentinel chain to 503
		// database_unavailable with Retry-After (it checks the sentinels
		// before the service-code mapping for exactly this case).
		return 503, CodeInternalError, false
	default:
		// Every infrastructure failure: not a recorded outcome, so the
		// transaction rolls back and follows idempotency recovery.
		return 500, CodeInternalError, false
	}
}

// mapIdempotencyError converts an idempotency primitive failure onto the
// service error surface, preserving its HTTP status and machine-readable code
// (409 idempotency_payload_mismatch, 410 idempotency_key_expired, 400
// invalid_idempotency_key, 503 idempotency_recovery_required/wait_timeout).
func mapIdempotencyError(err error) error {
	var idemErr *idempotency.Error
	if errors.As(err, &idemErr) {
		return newError(idemErr.Status, idemErr.Code, err)
	}
	return newError(500, CodeInternalError, err)
}

// abortKnownRollbackStorageFailure classifies one DoTx handler error for the
// apply flows (coordinator follow-up ruling on the P4-007 M-8b window
// analysis, decision D-42). WINDOW ANALYSIS: inside the DoTx callback every
// error return is a KNOWN-rollback window — contract.WithTx rolls back on
// callback/begin/before-commit errors ("Callback, begin, and before-commit
// failures roll back", internal/storage/contract/tx.go), and commit errors
// are classified separately by the primitive (CommitOutcomeUnknown /
// PostCommitError keep recovery_required). A storage failure returned from
// the handler therefore verifiably committed NOTHING — it is not the
// ambiguous post-commit window. SEMANTICS: such a failure must map to a
// fresh retryable 503 database_unavailable with the key NOT poisoned (a
// same-key retry re-elects and re-executes); only the ambiguous post-commit
// window maps to idempotency_recovery_required. The primitive cannot see
// domain sentinels itself (its import graph is stdlib + canonical +
// storage/contract only — "Domain sentinels are never wrapped with this
// error", internal/idempotency/idempotency.go), so the flow declares the
// semantics through the existing G-2 mechanism: AbortWithoutRecord removes
// the durable running record (fail-closed fallback to MarkRecoveryRequired)
// and returns the cause fresh, and the HTTP layer's storage-sentinel branch
// (checked before the *translations.Error branch in mapError) maps it to the
// registered retryable 503 database_unavailable with Retry-After. Plain
// (non-storage) handler errors are NOT wrapped: they keep the primitive's
// designed recovery_required semantics for handler-decided mid-write
// failures (ADR-0055 §16) — pinned at flow level by
// TestCopyApplyFailureInjectionRollsBack (internal/translations/
// copy_apply_test.go: classification + poisoned-key no-reexecution through
// this wrapper, the round-2 D-44 mutation pin against an over-broad
// wrapper) and at primitive level by the registered write_idempotency
// recovery_required_no_reexecution case and
// TestDoTxRollbackThenRecovery_API008 (which drive the primitive directly).
// Existing G-2 abort signals carry
// authorization causes, never storage sentinels, so they never match this
// check and are never double-wrapped. CANCELLATION GUARD (O-1, D-42
// correction): the primitive checks its abort branch BEFORE its cancellation
// branch, so this wrapper must defer to cancellation exactly like the
// primitive does — a cancellation that surfaces through a domain storage
// wrap (the driver wraps the context error inside a storage-error chain and
// domain wrapping flattens the inner cause to text, so errors.Is cannot see
// it through the wrap) must reach the primitive's cancellation branch, which
// returns ctx.Err() as the cause; abort-wrapping it here would return the
// flattened storage error instead and break the O-1 proving tests
// (TestCopyApplyPreCommitCancellation). The guard mirrors the primitive's
// own cancellation check on the same request context (WithTx passes the
// request ctx through to the handler unchanged).
func abortKnownRollbackStorageFailure(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return err
	}
	if errors.Is(err, domain.ErrStorageUnavailable) ||
		errors.Is(err, receipts.ErrStorageUnavailable) ||
		errors.Is(err, idempotency.ErrStorageUnavailable) {
		return idempotency.AbortWithoutRecord(err)
	}
	return err
}

// wrapKnownRollbackStorageFailures adapts one apply-flow DoTx handler so
// every storage-sentinel error it returns is abort-classified (see
// abortKnownRollbackStorageFailure). Recorded outcomes (nil error),
// cancellations, and non-storage errors pass through untouched.
func wrapKnownRollbackStorageFailures(handler idempotency.TxHandler) idempotency.TxHandler {
	return func(ctx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		outcome, err := handler(ctx, tx)
		return outcome, abortKnownRollbackStorageFailure(ctx, err)
	}
}
