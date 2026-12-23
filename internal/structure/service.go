package structure

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
)

// maxSummaryResourceIDBytes is the published resourceId maxLength of the
// mutation-result-v1 result and idempotent-replay-v1 summary objects
// (docs/contract/schemas/mutation-result-v1.schema.json,
// idempotent-replay-v1.schema.json). The boundResourceID compact form is the
// single emission choke point exactly like internal/translations and
// internal/applications established.
const maxSummaryResourceIDBytes = 128

// boundResourceID keeps one summary resourceId within the published
// maxLength:128. The readable form is kept when it fits; longer identities
// collapse to the compact deterministic form
// "<resourceType>.<sha256 hex of the full identity>", which is stable across
// replays (the recorded summary is replayed byte-identical) and distinct for
// distinct identities (256-bit hash).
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
	// Defensive: the published resourceType pattern bounds the type to 64
	// bytes, so the compact form always fits. Guard against a negative slice
	// bound if a future type ever exceeds the limit — fall back to the bare
	// hash (64 chars, always within the 128-byte limit) rather than panicking.
	if len(prefix) >= maxSummaryResourceIDBytes {
		return hexFull
	}
	return prefix + hexFull[:maxSummaryResourceIDBytes-len(prefix)]
}

// buildSummary renders the bounded non-secret canonical result summary over
// the closed idempotent-replay-v1 field set {resourceType, resourceId, state}.
// The common-v1 changeCounts field names (createdKeys, modifiedValues, ...)
// are translation-grid-centric and do not describe structure mutations
// truthfully, so the object is omitted rather than emitting counts that could
// be false — the same rule internal/applications applies (ADR-0036 section 6).
// revisionVector is omitted for the same reason P2-009 recorded: the closed
// common-v1 revisionVector requires a full
// contentRevision/structureRevision/exportStructureHash triple, and
// fabrication would put false data on the wire.
func buildSummary(resourceType, resourceID, state string) []byte {
	document := map[string]any{
		"resourceType": resourceType,
		"state":        state,
	}
	if resourceID != "" {
		document["resourceId"] = boundResourceID(resourceType, resourceID)
	}
	raw, err := canonical.Marshal(document)
	if err != nil {
		// The document is a fixed flat structure of strings, so a marshal
		// failure is a programmer error. Fall back to a hardcoded minimal
		// VALID canonical summary rather than ignoring a second error.
		return []byte(`{"resourceType":"structure","state":"summary_error"}`)
	}
	return raw
}

// stores bundles the domain stores constructed over one handle, so a mutation
// and its completed idempotency record commit atomically (ADR-0011 section 4)
// and reads share one construction path.
type stores struct {
	applications *domain.ApplicationStore
	languages    *domain.LanguageStore
	namespaces   *domain.NamespaceStore
	environments *domain.EnvironmentStore
}

// storesOn builds the domain stores over the given handle. For the pool handle
// this is a read store; inside an idempotency DoTx handler the handle is the
// ambient *sql.Tx, so the domain mutation joins the idempotency transaction
// (the domain ambient-transaction pattern: storeTx detects the *sql.Tx handle)
// and commits atomically with the completed idempotency record.
func (s *Service) storesOn(db domain.DBTX) stores {
	return stores{
		applications: domain.NewApplicationStore(db, s.rebind, s.storeOpts...),
		languages:    domain.NewLanguageStore(db, s.rebind, s.catalog, s.storeOpts...),
		namespaces:   domain.NewNamespaceStore(db, s.rebind, s.storeOpts...),
		environments: domain.NewEnvironmentStore(db, s.rebind, s.storeOpts...),
	}
}

// mutationSpec is the static per-operation wiring: the idempotency envelope
// identity, the required authorization action, and the idempotency key.
type mutationSpec struct {
	operation      string
	method         string
	route          string
	path           map[string]string
	body           idempotency.Body
	action         authz.Action
	idempotencyKey string
}

// mutateFunc runs one domain mutation on the transaction-bound stores inside
// the idempotency DoTx handler. It returns the idempotency outcome, an
// optional audit event (nil for known-failure outcomes and no-op replays), and
// an error. A non-nil error means the outcome is uncertain: the transaction
// rolls back and follows idempotency recovery rather than being recorded.
type mutateFunc func(ctx context.Context, st stores, applicationID string) (idempotency.Outcome, *AuditEvent, error)

// runMutation executes one public structure mutation with the shared API-008
// primitive. Processing order follows ADR-0011 section 3: the caller
// re-authorizes FIRST (defense in depth behind the HTTP layer's reqscope gate,
// so a revocation denies a replay immediately and authorization failures are
// never recorded), then the primitive validates the ULID, checks expiry (410)
// before lookup, single-flights concurrent same-key callers, replays the
// original status/summary for a completed record, and returns 409 on a
// payload-hash mismatch. The domain mutation runs inside DoTx so it commits
// atomically with the completed idempotency record.
//
// The applicationScope segment is "application:<slug>": every structure
// mutation targets an existing application (unlike P2-013 application
// creation, which uses the "instance" segment because the application does not
// exist yet).
func (s *Service) runMutation(ctx context.Context, actor Actor, application domain.Application, spec mutationSpec, mutate mutateFunc) (MutationResult, error) {
	if err := s.authorize(ctx, actor, spec.action, application.ID); err != nil {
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
		// The envelope is built from server-defined operation / route
		// constants and already-validated path values, so a failure here is a
		// server-side contract-construction bug, not client input — 500.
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

	var capturedEvent *AuditEvent
	var structureRevision int64
	result, err := s.idem.DoTx(ctx, request, func(txCtx context.Context, tx *sql.Tx) (idempotency.Outcome, error) {
		outcome, event, err := mutate(txCtx, s.storesOn(tx), application.ID)
		if err != nil {
			return idempotency.Outcome{}, err
		}
		capturedEvent = event
		if outcome.Status < 400 {
			// Read the post-mutation structure revision for the audit event.
			// This is truthful inside the ambient transaction: the store's
			// mutation took the revision-row lock as its first statement and
			// holds it until commit, so no concurrent mutator can interleave
			// and the read observes this mutation's own advance.
			revisions, revErr := domain.NewApplicationStore(tx, s.rebind, s.storeOpts...).Revisions(txCtx, application.ID)
			if revErr != nil {
				return idempotency.Outcome{}, revErr
			}
			structureRevision = revisions.StructureRevision
		}
		return outcome, nil
	})
	if err != nil {
		return MutationResult{}, mapIdempotencyError(err)
	}

	// Audit evidence is emitted only for a committed first execution that
	// produced an event. Replays never re-emit, and known-failure outcomes
	// (status >= 400) carry no event.
	if !result.Replayed && result.Status < 400 && capturedEvent != nil {
		event := *capturedEvent
		event.IdempotencyKey = spec.idempotencyKey
		event.StructureRevision = structureRevision
		s.audit.RecordAudit(ctx, event)
	}
	return MutationResult{
		Status:   result.Status,
		Summary:  result.Summary,
		Code:     result.Record.FailureCode,
		Replayed: result.Replayed,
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

// fail classifies a domain error inside a mutate function. Expected
// business-rule sentinels become a recorded known-failure outcome;
// infrastructure failures return a non-nil error so the transaction rolls
// back and follows idempotency recovery instead of being recorded.
//
// # No-content-write invariant — load-bearing, do not weaken
//
// A known-failure outcome is returned with a NIL handler error, so DoTx
// COMMITS the ambient transaction (the completed idempotency record
// included). Recording a failure is therefore only honest when the failing
// store call made no content or revision write. This holds for every sentinel
// classifyDomainError maps to known=true on the update/reorder/set-source
// paths, because the domain stores raise them after the revision-row lock (a
// no-op UPDATE that changes no data) and a read, but BEFORE the first content
// write. The INSERT-based creation paths do NOT route their store error
// through fail(): a duplicate there surfaces as a unique violation that aborts
// the ambient transaction on PostgreSQL (SQLSTATE 25P02), so creations
// pre-check the duplicate with a read and return any residual store error as a
// non-nil error (roll back + recovery) — see the creation mutate functions.
func fail(err error, resourceType, resourceID string) (idempotency.Outcome, *AuditEvent, error) {
	status, code, known := classifyDomainError(err)
	if !known {
		return idempotency.Outcome{}, nil, err
	}
	return idempotency.Outcome{
		Status:  status,
		Summary: buildSummary(resourceType, resourceID, code),
		Failure: &idempotency.Failure{Code: code},
	}, nil, nil
}

// canonicalBody builds the canonical JSON body representation for one
// mutation's payload hash, so the API-008 payload hash changes when any
// request field changes (a reused key with a different payload is a 409
// payload mismatch, never a silent re-execution).
func canonicalBody(document map[string]any) (idempotency.Body, error) {
	raw, err := canonical.Marshal(document)
	if err != nil {
		return idempotency.Body{}, fmt.Errorf("canonical body: %w", err)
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

// classifyReadError maps a domain error raised on a READ path onto the service
// error surface. Reads are never recorded as idempotency outcomes, so every
// error here is a direct rejection.
func classifyReadError(err error) error {
	switch {
	case errors.Is(err, domain.ErrApplicationNotFound):
		return errNotFound(CodeApplicationNotFound, err)
	case errors.Is(err, domain.ErrEnvironmentNotFound):
		return errNotFound(CodeEnvironmentNotFound, err)
	case errors.Is(err, domain.ErrNamespaceNotFound):
		return errNotFound(CodeNamespaceNotFound, err)
	case errors.Is(err, domain.ErrLanguageNotFound):
		return errNotFound(CodeLanguageNotFound, err)
	case errors.Is(err, domain.ErrInvalidSlug),
		errors.Is(err, domain.ErrInvalidDisplayName),
		errors.Is(err, domain.ErrInvalidLocale),
		errors.Is(err, domain.ErrInvalidDescriptor):
		return newError(400, CodeInvalidArgument, err)
	case errors.Is(err, domain.ErrStorageUnavailable):
		return newError(503, CodeInternalError, err)
	default:
		return newError(500, CodeInternalError, err)
	}
}

// ---- read views ----

// ApplicationView is one application read model with its revision metadata
// (DOM-011): the application row, its default source locale, and the current
// application structure revision.
type ApplicationView struct {
	Application       domain.Application
	SourceLocale      string
	StructureRevision int64
}

// EnvironmentView is one environment read model with the application structure
// revision (the environment's own content revision rides on the domain row).
type EnvironmentView struct {
	Environment       domain.Environment
	StructureRevision int64
}

// NamespaceView is one namespace read model with the application structure
// revision.
type NamespaceView struct {
	Namespace         domain.Namespace
	StructureRevision int64
}

// LanguageView is one language read model with the application structure
// revision and the catalog-resolved display name.
type LanguageView struct {
	Language          domain.Language
	StructureRevision int64
	// DisplayName is the predefined catalog display name resolved from the
	// injected ADR-0008 catalog (OpenAPI Language schema: "predefined catalog
	// languages resolve their display name from the catalog"). It is empty for a
	// custom/unmapped language, which the HTTP layer renders as null — the
	// production schema carries no per-application language display-name column
	// (ADR-0008), so the name is resolved from the catalog snapshot, never
	// persisted per application.
	DisplayName string
}

// EnvironmentList is one environment collection read result: the ordered items
// and the application structure revision. The revision is carried at the
// result level (not only per item) so an EMPTY collection still reports the
// application's real, truthful structure revision rather than an empty string
// (P2-014 round-1 MAJOR-1: the revision exists independently of item count).
type EnvironmentList struct {
	Items             []EnvironmentView
	StructureRevision int64
}

// NamespaceList is one namespace collection read result: the items and the
// application structure revision (carried at the result level so an empty
// collection still reports the real revision — round-1 MAJOR-1).
type NamespaceList struct {
	Items             []NamespaceView
	StructureRevision int64
}

// LanguageList is one language collection read result: the ordered items and
// the application structure revision (carried at the result level so an empty
// collection still reports the real revision — round-1 MAJOR-1).
type LanguageList struct {
	Items             []LanguageView
	StructureRevision int64
}

// applicationView builds one application read model: the row, its default
// source locale, and the current structure revision. It serves the
// single-application get path; the cross-application listing (ListApplications)
// assembles views from batched reads instead (round-1 MAJOR-4).
func (s *Service) applicationView(ctx context.Context, st stores, application domain.Application) (ApplicationView, error) {
	revisions, err := st.applications.Revisions(ctx, application.ID)
	if err != nil {
		return ApplicationView{}, err
	}
	// DOM-003 requires at least one language per application (enforced at
	// creation — internal/applications rejects a zero-language create), so an
	// OrderedLocales failure here, including ErrNoLanguages, means corrupted
	// storage rather than a valid state. Fail truthfully rather than emit a
	// false empty sourceLocale (round-1 UX m5).
	locales, err := st.languages.OrderedLocales(ctx, application.ID)
	if err != nil {
		return ApplicationView{}, err
	}
	return ApplicationView{
		Application:       application,
		SourceLocale:      locales.DefaultSource(),
		StructureRevision: revisions.StructureRevision,
	}, nil
}

// ListApplications returns the applications the caller holds ANY
// authorization relationship with (engine.HasAnyApplicationAccessBatch — the
// instance-administrator marker or at least one parseable grant scope),
// ordered by slug ascending. An API-key subject is bound to its home
// application (AUTH-007): the bind is applied BEFORE the engine read so a
// foreign machine credential never reaches the engine for a foreign
// application. This is the cross-application collection listing; no
// per-application existence oracle exists in the response, so the
// any-access 404 does not apply (ADR-0035 section 5).
func (s *Service) ListApplications(ctx context.Context, actor Actor) ([]ApplicationView, error) {
	if err := actor.Validate(); err != nil {
		return nil, err
	}
	st := s.storesOn(s.db)
	all, err := st.applications.List(ctx)
	if err != nil {
		return nil, classifyReadError(err)
	}
	// The cross-application API-key bind is applied before any engine read.
	candidates := make([]domain.Application, 0, len(all))
	for _, application := range all {
		if actor.crossApplication(application.ID) {
			continue
		}
		candidates = append(candidates, application)
	}
	if len(candidates) == 0 {
		return []ApplicationView{}, nil
	}
	ids := make([]string, len(candidates))
	for i, application := range candidates {
		ids[i] = application.ID
	}
	access, err := s.engine.HasAnyApplicationAccessBatch(ctx, ids, actor.Subject)
	if err != nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("read application access: %w", err))
	}
	// Collect the accessible applications, then batch the two per-application
	// reads (revision metadata + default source locale) across ALL accessible
	// IDs in one set-based read each (round-1 MAJOR-4). This collapses the
	// previous 3N+1 round-trips — per-application Revisions plus OrderedLocales,
	// which itself performed a requireApplication existence read — to a constant
	// number of round-trips independent of N, reusing the set-based IN (...)
	// pattern the domain stores established for batch reads.
	accessible := make([]domain.Application, 0, len(candidates))
	accessibleIDs := make([]string, 0, len(candidates))
	for i, application := range candidates {
		if !access[i] {
			continue
		}
		accessible = append(accessible, application)
		accessibleIDs = append(accessibleIDs, application.ID)
	}
	if len(accessible) == 0 {
		return []ApplicationView{}, nil
	}
	revisions, err := st.applications.RevisionsForApplications(ctx, accessibleIDs)
	if err != nil {
		return nil, classifyReadError(err)
	}
	sourceLocales, err := st.languages.DefaultSourceLocalesForApplications(ctx, accessibleIDs)
	if err != nil {
		return nil, classifyReadError(err)
	}
	views := make([]ApplicationView, 0, len(accessible))
	for _, application := range accessible {
		rev, ok := revisions[application.ID]
		if !ok {
			// The metadata row is created atomically with the application, so a
			// missing row for a listed application is corrupted storage.
			return nil, newError(500, CodeInternalError, fmt.Errorf("application %q missing revision metadata row", application.ID))
		}
		sourceLocale, ok := sourceLocales[application.ID]
		if !ok {
			// DOM-003 requires at least one language per application; a missing
			// default source is corrupted storage — fail truthfully rather than
			// emit a false empty sourceLocale (round-1 UX m5).
			return nil, newError(500, CodeInternalError, fmt.Errorf("application %q missing default source locale", application.ID))
		}
		views = append(views, ApplicationView{
			Application:       application,
			SourceLocale:      sourceLocale,
			StructureRevision: rev.StructureRevision,
		})
	}
	return views, nil
}

// GetApplication returns one application read model. The HTTP layer resolved
// the slug through reqscope.ResolveApplication (unknown-slug 404 and the
// cross-application API-key bind); this method enforces the any-access rule
// and assembles the revision metadata.
func (s *Service) GetApplication(ctx context.Context, actor Actor, application domain.Application) (ApplicationView, error) {
	if err := actor.Validate(); err != nil {
		return ApplicationView{}, err
	}
	if err := s.requireAccess(ctx, actor, application); err != nil {
		return ApplicationView{}, err
	}
	view, err := s.applicationView(ctx, s.storesOn(s.db), application)
	if err != nil {
		return ApplicationView{}, classifyReadError(err)
	}
	return view, nil
}

// ListEnvironments returns the application's linear environment order with
// revision metadata (DOM-006, DOM-011), ordered by ascending position. The
// application structure revision is returned at the result level so an empty
// collection still reports the real revision (round-1 MAJOR-1).
func (s *Service) ListEnvironments(ctx context.Context, actor Actor, application domain.Application) (EnvironmentList, error) {
	if err := actor.Validate(); err != nil {
		return EnvironmentList{}, err
	}
	if err := s.requireAccess(ctx, actor, application); err != nil {
		return EnvironmentList{}, err
	}
	st := s.storesOn(s.db)
	environments, err := st.environments.ListForApplication(ctx, application.ID)
	if err != nil {
		return EnvironmentList{}, classifyReadError(err)
	}
	revisions, err := st.applications.Revisions(ctx, application.ID)
	if err != nil {
		return EnvironmentList{}, classifyReadError(err)
	}
	views := make([]EnvironmentView, 0, len(environments))
	for _, environment := range environments {
		views = append(views, EnvironmentView{Environment: environment, StructureRevision: revisions.StructureRevision})
	}
	return EnvironmentList{Items: views, StructureRevision: revisions.StructureRevision}, nil
}

// GetEnvironment returns one environment read model by slug.
func (s *Service) GetEnvironment(ctx context.Context, actor Actor, application domain.Application, environmentSlug string) (EnvironmentView, error) {
	if err := actor.Validate(); err != nil {
		return EnvironmentView{}, err
	}
	if err := domain.ValidateSlug(environmentSlug); err != nil {
		return EnvironmentView{}, newError(400, CodeInvalidArgument, fmt.Errorf("environment slug: %w", err))
	}
	if err := s.requireAccess(ctx, actor, application); err != nil {
		return EnvironmentView{}, err
	}
	st := s.storesOn(s.db)
	environment, err := st.environments.Get(ctx, application.ID, environmentSlug)
	if err != nil {
		return EnvironmentView{}, classifyReadError(err)
	}
	revisions, err := st.applications.Revisions(ctx, application.ID)
	if err != nil {
		return EnvironmentView{}, classifyReadError(err)
	}
	return EnvironmentView{Environment: environment, StructureRevision: revisions.StructureRevision}, nil
}

// ListNamespaces returns the application's namespace set with revision
// metadata (DOM-005, DOM-011), ordered by slug ascending. The application
// structure revision is returned at the result level so an empty collection
// still reports the real revision (round-1 MAJOR-1).
func (s *Service) ListNamespaces(ctx context.Context, actor Actor, application domain.Application) (NamespaceList, error) {
	if err := actor.Validate(); err != nil {
		return NamespaceList{}, err
	}
	if err := s.requireAccess(ctx, actor, application); err != nil {
		return NamespaceList{}, err
	}
	st := s.storesOn(s.db)
	namespaces, err := st.namespaces.ListForApplication(ctx, application.ID)
	if err != nil {
		return NamespaceList{}, classifyReadError(err)
	}
	revisions, err := st.applications.Revisions(ctx, application.ID)
	if err != nil {
		return NamespaceList{}, classifyReadError(err)
	}
	views := make([]NamespaceView, 0, len(namespaces))
	for _, namespace := range namespaces {
		views = append(views, NamespaceView{Namespace: namespace, StructureRevision: revisions.StructureRevision})
	}
	return NamespaceList{Items: views, StructureRevision: revisions.StructureRevision}, nil
}

// GetNamespace returns one namespace read model by slug.
func (s *Service) GetNamespace(ctx context.Context, actor Actor, application domain.Application, namespaceSlug string) (NamespaceView, error) {
	if err := actor.Validate(); err != nil {
		return NamespaceView{}, err
	}
	if err := domain.ValidateSlug(namespaceSlug); err != nil {
		return NamespaceView{}, newError(400, CodeInvalidArgument, fmt.Errorf("namespace slug: %w", err))
	}
	if err := s.requireAccess(ctx, actor, application); err != nil {
		return NamespaceView{}, err
	}
	st := s.storesOn(s.db)
	namespace, err := st.namespaces.Get(ctx, application.ID, namespaceSlug)
	if err != nil {
		return NamespaceView{}, classifyReadError(err)
	}
	revisions, err := st.applications.Revisions(ctx, application.ID)
	if err != nil {
		return NamespaceView{}, classifyReadError(err)
	}
	return NamespaceView{Namespace: namespace, StructureRevision: revisions.StructureRevision}, nil
}

// ListLanguages returns the application's ordered language list with revision
// metadata (DOM-004, DOM-011), ordered by ascending position. The application
// structure revision is returned at the result level so an empty collection
// still reports the real revision (round-1 MAJOR-1). Each view's DisplayName
// is resolved from the injected ADR-0008 catalog (round-1 MAJOR-3): a
// predefined catalog language renders its catalog display name; a custom or
// unmapped language leaves it empty (rendered null on the wire).
func (s *Service) ListLanguages(ctx context.Context, actor Actor, application domain.Application) (LanguageList, error) {
	if err := actor.Validate(); err != nil {
		return LanguageList{}, err
	}
	if err := s.requireAccess(ctx, actor, application); err != nil {
		return LanguageList{}, err
	}
	st := s.storesOn(s.db)
	languages, err := st.languages.ListForApplication(ctx, application.ID)
	if err != nil {
		return LanguageList{}, classifyReadError(err)
	}
	revisions, err := st.applications.Revisions(ctx, application.ID)
	if err != nil {
		return LanguageList{}, classifyReadError(err)
	}
	views := make([]LanguageView, 0, len(languages))
	for _, language := range languages {
		views = append(views, LanguageView{
			Language:          language,
			StructureRevision: revisions.StructureRevision,
			DisplayName:       s.catalogDisplayName(language),
		})
	}
	return LanguageList{Items: views, StructureRevision: revisions.StructureRevision}, nil
}

// catalogDisplayName resolves one language row's display name from the
// injected ADR-0008 predefined catalog (round-1 MAJOR-3). A locale present in
// the catalog renders its catalog display name; a custom or unmapped locale
// (absent from the catalog) returns "", which the HTTP layer renders as null.
// The production schema persists no per-application display-name column
// (ADR-0008), so the name always comes from the catalog snapshot.
func (s *Service) catalogDisplayName(language domain.Language) string {
	if entry, ok := s.catalog.Lookup(language.Locale); ok {
		return entry.DisplayName
	}
	return ""
}
