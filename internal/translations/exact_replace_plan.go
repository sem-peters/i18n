package translations

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"

	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/idempotency"
	"github.com/sempeters/i18n/internal/receipts"
)

// This file holds the P4-007 exact-replace plan computation (DFF-007 over the
// DFF-002 semantics): the phase-A metadata read, the phase-B one-snapshot read
// phase, the DFF-007 completeness validation against the application's live
// structure, the desired→current diff, the canonical exact-replace-change-set
// document and its hash, the staged mirror classification, and the DFF-007
// receipt binding — plus the command/result types of the preview and apply
// flows (exact_replace_preview.go, exact_replace_apply.go). Everything here is
// either a read phase inside ONE caller-owned transaction or pure computation
// over already-read rows outside any transaction (the R-A pattern, ADR-0055
// §16).

// ExactReplacePreviewCommand is one exact-replace preview request (P4-007,
// DFF-007, DFF-004, API-008): diff the complete canonical desired-state payload
// against the current target environment and issue an opaque receipt binding
// the plan, idempotently. The desired payload arrives strict-parsed
// (ParseDesiredStatePayload) with its API-008 body representation and
// desiredPayloadHash computed over the exact wire bytes.
type ExactReplacePreviewCommand struct {
	ApplicationSlug       string
	TargetEnvironmentSlug string
	// Desired is the strict-parsed complete desired-state payload; Body is
	// its API-008 envelope body representation; DesiredPayloadHash is the
	// DFF-007 SHA-256 over the exact wire bytes. All three come from
	// ParseDesiredStatePayload over the SAME raw bytes.
	Desired            *DesiredState
	Body               idempotency.Body
	DesiredPayloadHash string
	// IdempotencyKey is the API-008 idempotency key of this preview request:
	// one canonical uppercase ULID, unique per (subject, previewExactReplace,
	// application). REQUIRED.
	IdempotencyKey string
	// Order is the registered deterministic pagination direction ("", "asc",
	// "desc").
	Order string
	// Limit, LimitSet, LimitRaw, Cursor paginate the value-level details page
	// (the registered limit/cursor query parameters; LimitRaw is the EXACT
	// wire spelling hashed into the payload hash). Cursor must be a
	// values-kind diff cursor of this exact query (validated with the
	// target-slug source label).
	Limit    int
	LimitSet bool
	LimitRaw string
	Cursor   string
	// ReceiptToken is the X-I18N-Receipt capability presented when Cursor
	// continues an exact-replace review session (R-F route-family rules).
	ReceiptToken string
}

// ExactReplacePreviewResult is the service's answer to one
// ExactReplacePreviewCommand. On a committed FIRST execution it carries the
// plan, the issued opaque receipt (the raw token returned exactly once), the
// first value-details page, and the bounded result summary. On a REPLAY it
// carries ONLY the original status, the byte-identical bounded summary, and
// the replay/redaction metadata — never the raw receipt token.
type ExactReplacePreviewResult struct {
	// Operation is the registered preview operationId that scoped this
	// request's idempotency key (previewExactReplace).
	Operation string
	// Plan is the one-snapshot exact-replace plan the receipt binds. Zero on
	// replay and on recorded failures.
	Plan ExactReplacePlan
	// Receipt is the issued receipt. Zero on replay (ReceiptRedacted) and on
	// recorded failures — the raw token is NEVER replayed.
	Receipt receipts.IssuedReceipt
	// Details is the first page of value-level delta details under the
	// planned snapshot; NextCursor continues the pagination on the same
	// snapshot under the same receipt (R-F). Zero on replay.
	Details    []domain.DiffValueDetail
	NextCursor string
	// Status is the original HTTP status of the outcome (200 on success).
	Status int
	// Code is the stable machine-readable failure code of a RECORDED failure
	// outcome (empty on success).
	Code string
	// Summary is the bounded non-secret canonical result summary,
	// byte-identical on replay.
	Summary []byte
	// Replayed reports a completed-record replay (no re-execution).
	Replayed bool
	// ReceiptRedacted reports that the operation produces a one-time receipt
	// and this answer omits the raw token.
	ReceiptRedacted bool
	// Record carries the durable idempotency-record metadata the HTTP
	// contract envelopes require.
	Record MutationRecordMeta
}

// Err returns a non-nil *Error when the result is a recorded failure outcome.
func (r ExactReplacePreviewResult) Err() error {
	if r.Status < 400 {
		return nil
	}
	code := r.Code
	if code == "" {
		code = CodeInternalError
	}
	return newError(r.Status, code, fmt.Errorf("exact-replace preview recorded a failure outcome (status %d)", r.Status))
}

// ExactReplaceApplyCommand is one exact-replace apply request (P4-007,
// DFF-004, DFF-005, DFF-007, API-008): atomically apply the reviewed desired
// state so the target exactly equals it, in one transaction. The receipt is
// REQUIRED (X-I18N-Receipt) and its exact value is hashed into the API-008
// payload hash together with the desired-payload body representation.
type ExactReplaceApplyCommand struct {
	ApplicationSlug       string
	TargetEnvironmentSlug string
	// Desired, Body, and DesiredPayloadHash are the strict-parsed presented
	// desired payload and its hash domains (ParseDesiredStatePayload over the
	// same raw bytes the client sent).
	Desired            *DesiredState
	Body               idempotency.Body
	DesiredPayloadHash string
	// IdempotencyKey is the API-008 idempotency key: one canonical uppercase
	// ULID, unique per (subject, applyExactReplace, application). REQUIRED.
	IdempotencyKey string
	// ReceiptToken is the REQUIRED X-I18N-Receipt capability whose exact
	// value is included in the API-008 payload hash.
	ReceiptToken string
}

// ExactReplaceApplyOutcome is the committed first-execution domain answer of
// one exact-replace apply. Zero on replay and on recorded failures.
type ExactReplaceApplyOutcome struct {
	Application       string
	TargetEnvironment string
	// Noop reports a no-op apply (the target already equaled the desired
	// state): zero change counts, unchanged content/structure revisions, and
	// exactly one noop environment-replaced event (addendum §3).
	Noop         bool
	ChangeCounts ChangeCounts
	// TargetVector is the POST-APPLY target revision vector (content revision
	// advanced once on the actual-change path, unchanged on a no-op) — the
	// apply response lets the client refresh its snapshot (deliverable 3).
	TargetVector       canonical.RevisionVector
	ChangeSetHash      string
	DesiredPayloadHash string
	// OutboxStream and OutboxSequence identify the one durable
	// environment-replaced event committed in the same transaction.
	OutboxStream   string
	OutboxSequence int64
}

// ExactReplaceApplyResult is the service's answer to one
// ExactReplaceApplyCommand, mirroring the MutationResult contract: a RECORDED
// outcome (success or known domain failure) returns with nil error; a
// pre-execution rejection returns a non-nil *Error and is never recorded.
type ExactReplaceApplyResult struct {
	Status   int
	Code     string
	Summary  []byte
	Replayed bool
	// Result carries the committed apply answer on a first execution; zero on
	// replay and on recorded failures by design.
	Result ExactReplaceApplyOutcome
	Record MutationRecordMeta
}

// MutationResult converts the apply result to the shared mutation-result shape
// the HTTP layer renders (mutation-result-v1 / idempotent-replay-v1).
func (r ExactReplaceApplyResult) MutationResult() MutationResult {
	return MutationResult{
		Status:   r.Status,
		Summary:  r.Summary,
		Code:     r.Code,
		Replayed: r.Replayed,
		Record:   r.Record,
	}
}

// Err returns a non-nil *Error when the result is a recorded failure outcome.
func (r ExactReplaceApplyResult) Err() error {
	if r.Status < 400 {
		return nil
	}
	code := r.Code
	if code == "" {
		code = CodeInternalError
	}
	return newError(r.Status, code, fmt.Errorf("exact-replace apply recorded a failure outcome (status %d)", r.Status))
}

// ExactReplacePlan is the phase-B product of one exact-replace flow: the
// one-snapshot desired-vs-current diff, the staged mirror change set, the
// receipt binding, and the plan's EnvironmentDiff view (used for pagination
// and wire rendering). All computed OUTSIDE any write transaction; phase C
// re-verifies every bound revision through its write transaction.
type ExactReplacePlan struct {
	// Diff is the EnvironmentDiff view of the desired→current diff. Its
	// SourceEnvironment carries the TARGET slug as the cursor label (exact
	// replace has no source — never rendered on the wire or hashed into the
	// change-set document); SourceVector is zero and never bound.
	Diff EnvironmentDiff
	// Mirror is the staged set-based write plan classified from the diff.
	Mirror domain.MirrorChangeSet
	// Binding is the DFF-007 receipt binding (operation applyExactReplace,
	// no source, desired-payload hash, change-set hash).
	Binding receipts.Binding
	// DesiredPayloadHash is the SHA-256 over the exact wire bytes of the
	// presented desired payload.
	DesiredPayloadHash string
}

// EnvironmentDiff renders the EnvironmentDiff view of one ExactReplacePlan for
// the pagination and wire-rendering helpers that consume an EnvironmentDiff.
func (p ExactReplacePlan) EnvironmentDiff() EnvironmentDiff {
	return p.Diff
}

// exactReplaceResourceID renders the bounded resource identity of one
// exact-replace flow for recorded summaries.
func exactReplaceResourceID(applicationSlug, targetSlug string) string {
	return boundResourceID("environment", applicationSlug+"/"+targetSlug)
}

// ExactReplaceDiffCommand builds the DiffCommand view of one exact-replace
// flow for the shared cursor validation: the source label is the TARGET
// environment slug (exact replace has no source environment; diff cursors
// never carry source == target because DFF-001 requires distinct
// environments, so the label is collision-free by construction — recorded in
// ADR-0056). Exported so the HTTP layer validates cursors pre-gate against
// the identical query identity the service validates (R-N).
func ExactReplaceDiffCommand(applicationSlug, targetSlug, order string) DiffCommand {
	return DiffCommand{
		ApplicationSlug:       applicationSlug,
		SourceEnvironmentSlug: targetSlug,
		TargetEnvironmentSlug: targetSlug,
		Order:                 order,
	}
}

// exactReplaceMetadata is the phase-A review-basis metadata of one
// exact-replace flow: the application structure revision, the target
// environment content revision, and the application's ordered locale and
// namespace sets (indexed reads — exact replace has no source revision; the
// structure sets are O(locales)+O(namespaces) and bound the phase-A
// completeness classification, R-Q cheap-metadata-first).
type exactReplaceMetadata struct {
	structureRevision     string
	targetContentRevision string
	locales               []string
	namespaces            []string
}

// readExactReplaceMetadataOn reads the phase-A metadata on a caller-supplied
// handle. Environment existence is proven here (a missing environment
// classifies exactly like the full read).
func (s *Service) readExactReplaceMetadataOn(ctx context.Context, tx domain.DBTX, application domain.Application, targetSlug string) (exactReplaceMetadata, error) {
	var meta exactReplaceMetadata
	applications := domain.NewApplicationStore(tx, s.rebind, s.storeOpts...)
	revisions, err := applications.Revisions(ctx, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exactReplaceMetadata{}, newError(status, code, err)
	}
	meta.structureRevision = strconv.FormatInt(revisions.StructureRevision, 10)
	targetRevision, err := domain.EnvironmentContentRevisionOn(ctx, tx, s.rebind, application.ID, targetSlug)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exactReplaceMetadata{}, newError(status, code, err)
	}
	meta.targetContentRevision = strconv.FormatInt(targetRevision, 10)
	orderedLocales, err := domain.OrderedLocalesOn(ctx, tx, s.rebind, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exactReplaceMetadata{}, newError(status, code, err)
	}
	meta.locales = orderedLocales.Locales()
	namespaceSlugs, err := domain.NamespaceSlugsOn(ctx, tx, s.rebind, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exactReplaceMetadata{}, newError(status, code, err)
	}
	meta.namespaces = namespaceSlugs.Slugs()
	return meta, nil
}

// readExactReplaceMetadata runs phase A: one SHORT read-only transaction
// reading only the review-basis metadata, then commit (R-Q).
func (s *Service) readExactReplaceMetadata(ctx context.Context, application domain.Application, targetSlug string) (exactReplaceMetadata, error) {
	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return exactReplaceMetadata{}, err
	}
	defer func() { _ = tx.Rollback() }()
	meta, err := s.readExactReplaceMetadataOn(ctx, tx, application, targetSlug)
	if err != nil {
		return exactReplaceMetadata{}, err
	}
	if err := tx.Commit(); err != nil {
		return exactReplaceMetadata{}, newError(500, CodeInternalError, fmt.Errorf("commit exact-replace metadata: %w", err))
	}
	return meta, nil
}

// exactReplaceSnapshotRead is the complete READ phase of one exact-replace
// flow: every row and revision the pure computation and the DFF-007 receipt
// binding need, read inside ONE caller-owned transaction (the one-snapshot
// read rule).
type exactReplaceSnapshotRead struct {
	structureRevision     int64
	targetContentRevision int64
	locales               []string
	namespaces            []string
	targetKeys            []domain.TranslationKey
	targetValues          []domain.TranslationValue
}

// readExactReplaceSnapshotOn runs the exact-replace read phase on the caller's
// transaction in the deterministic sentinel order: the application revisions
// (structure revision), the target environment content revision (proves
// existence), the shared structure dimensions (ordered locales, namespace
// slugs), then the set-based target content reads. Every failure classifies
// through classifyDomainError exactly like the diff read phase.
func (s *Service) readExactReplaceSnapshotOn(ctx context.Context, tx *sql.Tx, application domain.Application, targetSlug string) (exactReplaceSnapshotRead, error) {
	var read exactReplaceSnapshotRead
	if err := ctx.Err(); err != nil {
		return exactReplaceSnapshotRead{}, err
	}
	applications := domain.NewApplicationStore(tx, s.rebind, s.storeOpts...)
	revisions, err := applications.Revisions(ctx, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exactReplaceSnapshotRead{}, newError(status, code, err)
	}
	read.structureRevision = revisions.StructureRevision
	read.targetContentRevision, err = domain.EnvironmentContentRevisionOn(ctx, tx, s.rebind, application.ID, targetSlug)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exactReplaceSnapshotRead{}, newError(status, code, err)
	}
	orderedLocales, err := domain.OrderedLocalesOn(ctx, tx, s.rebind, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exactReplaceSnapshotRead{}, newError(status, code, err)
	}
	namespaceSlugs, err := domain.NamespaceSlugsOn(ctx, tx, s.rebind, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exactReplaceSnapshotRead{}, newError(status, code, err)
	}
	read.locales = orderedLocales.Locales()
	read.namespaces = namespaceSlugs.Slugs()
	if err := ctx.Err(); err != nil {
		return exactReplaceSnapshotRead{}, err
	}
	store := s.storeOn(tx)
	read.targetKeys, err = store.ListSnapshotKeys(ctx, application.ID, targetSlug, nil)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exactReplaceSnapshotRead{}, newError(status, code, err)
	}
	read.targetValues, err = store.ListSnapshotValues(ctx, application.ID, targetSlug, nil)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exactReplaceSnapshotRead{}, newError(status, code, err)
	}
	return read, nil
}

// validateDesiredStateCompleteness enforces the DFF-007 completeness rules of
// the presented desired payload against the application's LIVE structure read
// in the same snapshot: the payload target must name the route's application
// and target environment; the payload locale list must equal the application's
// ordered locale list exactly (an omitted application locale is
// desired_state_incomplete; an unknown locale or a wrong order is
// validation_failed); and the payload namespace set must equal the
// application's namespace set exactly (an omitted application namespace is
// desired_state_incomplete; an unknown namespace is validation_failed —
// namespaces are never created).
func validateDesiredStateCompleteness(desired *DesiredState, application domain.Application, targetSlug string, locales, namespaces []string) error {
	if desired.Target.Application != application.Slug || desired.Target.Environment != targetSlug {
		return newError(400, CodeValidationFailed, fmt.Errorf(
			"desired-state target %q/%q does not match this route's application %q and environment %q",
			desired.Target.Application, desired.Target.Environment, application.Slug, targetSlug))
	}
	// Locales: exact equality with the application's ordered list.
	appLocaleSet := make(map[string]struct{}, len(locales))
	for _, locale := range locales {
		appLocaleSet[locale] = struct{}{}
	}
	payloadLocaleSet := make(map[string]struct{}, len(desired.Locales))
	for _, locale := range desired.Locales {
		payloadLocaleSet[locale] = struct{}{}
		if _, ok := appLocaleSet[locale]; !ok {
			return newError(400, CodeValidationFailed, fmt.Errorf("desired-state locale %q is not an application locale", locale))
		}
	}
	for _, locale := range locales {
		if _, ok := payloadLocaleSet[locale]; !ok {
			err := fmt.Errorf("desired state omits application locale %q", locale)
			return newDetailedError(400, CodeDesiredStateIncomplete, "locales", "omits_application_locale",
				fmt.Sprintf("desired state omits application locale %q", locale), err)
		}
	}
	if len(desired.Locales) != len(locales) {
		return newError(400, CodeValidationFailed, fmt.Errorf("desired-state locales do not match the application locale set"))
	}
	for i, locale := range locales {
		if desired.Locales[i] != locale {
			return newError(400, CodeValidationFailed, fmt.Errorf("desired-state locales are not in application order at %q", locale))
		}
	}
	// Namespaces: exact set equality with the application's namespace set.
	appNamespaceSet := make(map[string]struct{}, len(namespaces))
	for _, namespace := range namespaces {
		appNamespaceSet[namespace] = struct{}{}
	}
	payloadNamespaceSet := make(map[string]struct{}, len(desired.Namespaces))
	for _, namespace := range desired.Namespaces {
		payloadNamespaceSet[namespace.Slug] = struct{}{}
		if _, ok := appNamespaceSet[namespace.Slug]; !ok {
			return newError(400, CodeValidationFailed, fmt.Errorf("desired-state namespace %q is not an application namespace (namespaces are not created)", namespace.Slug))
		}
	}
	for _, namespace := range namespaces {
		if _, ok := payloadNamespaceSet[namespace]; !ok {
			err := fmt.Errorf("desired state omits application namespace %q", namespace)
			return newDetailedError(400, CodeDesiredStateIncomplete, "namespaces", "omits_application_namespace",
				fmt.Sprintf("desired state omits application namespace %q", namespace), err)
		}
	}
	return nil
}

// desiredSideRows builds the desired side's DiffSide rows from the parsed
// payload: one key-presence row per payload key (including all-null keys —
// the key remains present with missing values) and one value row per present
// (non-null) cell, in the payload's locale order (deterministic). The
// environment label is the target slug (the cursor label convention; never
// rendered as a source).
//
// FAIL-CLOSED BACKSTOP (P4-007 fix-round ruling B-1): the per-key values map
// must carry EXACTLY the payload locale set. The strict parser enforces this
// once (checkDesiredStateKeyValues); this backstop guarantees plan
// construction never silently drops an unexpected locale or treats an omitted
// one as null even for a hand-built DesiredState that bypassed the parser —
// the pre-fix data-loss class. Any violation is a classified 400, never a
// silent row drop.
func desiredSideRows(desired *DesiredState, targetSlug string) (keys []domain.TranslationKey, values []domain.TranslationValue, err error) {
	localeSet := desiredStateLocaleSet(desired.Locales)
	for _, namespace := range desired.Namespaces {
		for _, key := range namespace.Keys {
			keys = append(keys, domain.TranslationKey{
				EnvironmentSlug: targetSlug,
				NamespaceSlug:   namespace.Slug,
				Key:             key.Key,
			})
			for locale := range key.Values {
				if _, ok := localeSet[locale]; !ok {
					return nil, nil, newError(400, CodeValidationFailed,
						fmt.Errorf("key %q in namespace %q carries unknown locale %q — plan construction fails closed (B-1)", key.Key, namespace.Slug, locale))
				}
			}
			for _, locale := range desired.Locales {
				cell, ok := key.Values[locale]
				if !ok {
					return nil, nil, newError(400, CodeDesiredStateIncomplete,
						fmt.Errorf("key %q in namespace %q omits locale %q — plan construction fails closed (B-1)", key.Key, namespace.Slug, locale))
				}
				if !cell.Present {
					continue
				}
				values = append(values, domain.TranslationValue{
					EnvironmentSlug: targetSlug,
					NamespaceSlug:   namespace.Slug,
					Key:             key.Key,
					Locale:          locale,
					Value:           cell.Text,
				})
			}
		}
	}
	return keys, values, nil
}

// computeExactReplaceChangeSetHash returns the deterministic change-set
// identity of one exact-replace plan: the SHA-256 over the canonical JSON
// encoding (RFC 8785) of the kind "exact-replace-change-set" document pinned
// by the P3-006 golden fixture (change-set-v1.json): the base
// (desiredPayloadHash, structureRevision, targetContentRevision), the target
// identity, the operation applyExactReplace, and every CHANGED key with its
// changed cells — before is the current target cell state, after is the
// desired cell state (string-or-null exactly like the snapshot-v1 values
// encoding, so missing versus empty stays distinct), cells sorted by locale
// ascending, keys sorted by (namespace, key) ascending. Unchanged keys and
// unchanged cells are excluded (the change set is the reviewed change set; the
// receipt binds the bounded change counts separately). The revision vectors
// are bound into the base separately from the receipt binding's own revision
// fields.
func computeExactReplaceChangeSetHash(ctx context.Context, application string, targetSlug string, desiredPayloadHash string, structureRevision string, targetContentRevision string, result domain.DiffResult) (string, error) {
	// Group the value-level deltas by key identity in ONE pass (result.Values
	// arrives sorted by (namespace, key, locale) ascending ASCII, so each
	// key's cells are already locale-sorted) — a per-key rescan of the full
	// delta list would be O(keys×cells) and unusable at the DFF-006 scale.
	valuesByKey := make(map[[2]string][]any)
	for i, detail := range result.Values {
		if i%512 == 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		identity := [2]string{detail.NamespaceSlug, detail.Key}
		valuesByKey[identity] = append(valuesByKey[identity], canonical.Object{
			"locale": detail.Locale,
			"before": diffValueStateObject(detail.Target),
			"after":  diffValueStateObject(detail.Source),
		})
	}
	keys := make([]any, 0, len(result.Keys))
	for i, summary := range result.Keys {
		if i%512 == 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		if summary.Change == domain.DiffUnchanged {
			continue
		}
		values := valuesByKey[[2]string{summary.NamespaceSlug, summary.Key}]
		if values == nil {
			values = []any{}
		}
		keys = append(keys, canonical.Object{
			"namespace": summary.NamespaceSlug,
			"key":       summary.Key,
			"keyChange": string(summary.Change),
			"values":    values,
		})
	}
	encoded, err := canonical.Marshal(canonical.Object{
		"schemaVersion": 1,
		"kind":          "exact-replace-change-set",
		"operation":     receipts.OperationApplyExactReplace,
		"target": canonical.Object{
			"application": application,
			"environment": targetSlug,
		},
		"base": canonical.Object{
			"desiredPayloadHash":    desiredPayloadHash,
			"structureRevision":     structureRevision,
			"targetContentRevision": targetContentRevision,
		},
		"keys": keys,
	})
	if err != nil {
		return "", err
	}
	return canonical.SHA256(encoded), nil
}

// assembleExactReplacePlan computes the phase-B plan from one snapshot read
// and the presented desired payload: the DFF-007 completeness validation, the
// desired→current diff (domain.ComputeExactReplaceDiff — the DFF-002
// semantics over the desired side), the exact-replace change-set document and
// hash, the staged mirror classification, and the DFF-007 receipt binding —
// all pure computation over already-read rows, OUTSIDE any transaction.
func (s *Service) assembleExactReplacePlan(ctx context.Context, application domain.Application, targetSlug string, desired *DesiredState, desiredPayloadHash string, read exactReplaceSnapshotRead, namespaceRevisions map[string]string, withValueRevisions bool) (ExactReplacePlan, error) {
	if err := validateDesiredStateCompleteness(desired, application, targetSlug, read.locales, read.namespaces); err != nil {
		return ExactReplacePlan{}, err
	}
	desiredKeys, desiredValues, err := desiredSideRows(desired, targetSlug)
	if err != nil {
		return ExactReplacePlan{}, err
	}
	result, err := domain.ComputeExactReplaceDiff(read.locales,
		domain.DiffSide{EnvironmentSlug: targetSlug, Keys: desiredKeys, Values: desiredValues},
		domain.DiffSide{EnvironmentSlug: targetSlug, Keys: read.targetKeys, Values: read.targetValues})
	if err != nil {
		return ExactReplacePlan{}, newError(500, CodeInternalError, fmt.Errorf("compute exact-replace diff: %w", err))
	}
	exportStructureHash, err := canonical.ExportStructureHash(read.locales, read.namespaces)
	if err != nil {
		return ExactReplacePlan{}, newError(500, CodeInternalError, fmt.Errorf("compute export structure hash: %w", err))
	}
	structureRevision := strconv.FormatInt(read.structureRevision, 10)
	targetContentRevision := strconv.FormatInt(read.targetContentRevision, 10)
	changeSetHash, err := computeExactReplaceChangeSetHash(ctx, application.Slug, targetSlug, desiredPayloadHash, structureRevision, targetContentRevision, result)
	if err != nil {
		return ExactReplacePlan{}, newError(500, CodeInternalError, fmt.Errorf("compute exact-replace change-set hash: %w", err))
	}
	diff := EnvironmentDiff{
		Application:       application.Slug,
		SourceEnvironment: targetSlug, // the cursor label convention — never rendered as a source
		TargetEnvironment: targetSlug,
		TargetVector: canonical.RevisionVector{
			ContentRevision:     targetContentRevision,
			StructureRevision:   structureRevision,
			ExportStructureHash: exportStructureHash,
		},
		Locales:       read.locales,
		Namespaces:    read.namespaces,
		Result:        result,
		ChangeSetHash: changeSetHash,
	}
	if withValueRevisions {
		// The wire rendering reads the CURRENT side's per-value revisions
		// (targetValueRevision); the desired side has no stored revisions, so
		// sourceValueRevision renders null — truthful for a payload side.
		diff.TargetValueRevisions = valueRevisionMap(read.targetValues)
	}
	mirror, err := domain.MirrorChangeSetFromDiff(result, read.targetValues, application.ID, targetSlug, s.now())
	if err != nil {
		return ExactReplacePlan{}, newError(500, CodeInternalError, fmt.Errorf("classify exact-replace mirror change set: %w", err))
	}
	binding := receiptBindingFromDiff(diff, receipts.OperationApplyExactReplace, desiredPayloadHash, namespaceRevisions)
	return ExactReplacePlan{
		Diff:               diff,
		Mirror:             mirror,
		Binding:            binding,
		DesiredPayloadHash: desiredPayloadHash,
	}, nil
}

// computeExactReplacePlanOutsideTx runs phase B (R-A): ONE read-only snapshot
// transaction — the target content read set and the set-based per-namespace
// revisions — commits BEFORE the computation; the diff, the change-set
// document and hash, the mirror classification, and the receipt binding then
// run OUTSIDE any transaction, so no write lock is held during the O(K×L) work
// (the SQLite _txlock=immediate rule). When fireAfterSnapshotReadHook is true
// (the APPLY path only — the P4-006 precedent that copyApplyAfterSnapshotReadHook
// is apply-only, ADR-0055/ADR-0056), the exactReplaceAfterSnapshotReadHook
// fires after the snapshot commit and before the compute (test
// instrumentation); the preview path passes false so a preview never trips
// the apply's compute-window barrier.
func (s *Service) computeExactReplacePlanOutsideTx(ctx context.Context, application domain.Application, targetSlug string, desired *DesiredState, desiredPayloadHash string, withValueRevisions, fireAfterSnapshotReadHook bool) (ExactReplacePlan, error) {
	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return ExactReplacePlan{}, err
	}
	defer func() { _ = tx.Rollback() }()
	read, err := s.readExactReplaceSnapshotOn(ctx, tx, application, targetSlug)
	if err != nil {
		return ExactReplacePlan{}, err
	}
	namespaceRevisions, err := s.namespaceContentRevisionsOn(ctx, tx, application.ID, targetSlug, read.namespaces)
	if err != nil {
		status, code, known := classifyDomainError(err)
		if !known {
			return ExactReplacePlan{}, err
		}
		return ExactReplacePlan{}, newError(status, code, err)
	}
	if err := tx.Commit(); err != nil {
		return ExactReplacePlan{}, newError(500, CodeInternalError, fmt.Errorf("commit exact-replace snapshot: %w", err))
	}
	// Test instrumentation (APPLY path only): fires after the snapshot read
	// commits and before the O(K×L) compute, so a test can commit a
	// concurrent edit inside the compute window deterministically and prove
	// the phase-C revalidation catches it (recorded 409, zero writes) —
	// never a torn or lost write.
	if fireAfterSnapshotReadHook && s.exactReplaceAfterSnapshotReadHook != nil {
		s.exactReplaceAfterSnapshotReadHook(ctx)
	}
	return s.assembleExactReplacePlan(ctx, application, targetSlug, desired, desiredPayloadHash, read, namespaceRevisions, withValueRevisions)
}

// computeExactReplacePlanOn is the in-transaction variant of phase B for the
// rare monotonic edge of the stale-basis path (the declaration named a future
// revision that has since arrived): every read runs through the caller's write
// transaction (the SQLite MaxOpenConns(1) self-deadlock rule).
func (s *Service) computeExactReplacePlanOn(ctx context.Context, tx *sql.Tx, application domain.Application, targetSlug string, desired *DesiredState, desiredPayloadHash string, withValueRevisions bool) (ExactReplacePlan, error) {
	read, err := s.readExactReplaceSnapshotOn(ctx, tx, application, targetSlug)
	if err != nil {
		return ExactReplacePlan{}, err
	}
	namespaceRevisions, err := s.namespaceContentRevisionsOn(ctx, tx, application.ID, targetSlug, read.namespaces)
	if err != nil {
		status, code, known := classifyDomainError(err)
		if !known {
			return ExactReplacePlan{}, err
		}
		return ExactReplacePlan{}, newError(status, code, err)
	}
	return s.assembleExactReplacePlan(ctx, application, targetSlug, desired, desiredPayloadHash, read, namespaceRevisions, withValueRevisions)
}

// revalidateExactReplaceBoundRevisions re-reads every revision the DFF-007
// binding binds through the apply transaction (set-based, O(namespaces)
// statements — NOT O(K×L)): the structure revision, the target content
// revision, and the per-namespace content revisions. It returns the name of
// the first mismatched bound counter, or "" when every bound revision still
// matches.
func (s *Service) revalidateExactReplaceBoundRevisions(ctx context.Context, tx *sql.Tx, application domain.Application, targetSlug string, binding receipts.Binding) (string, error) {
	meta, err := s.readExactReplaceMetadataOn(ctx, tx, application, targetSlug)
	if err != nil {
		return "", err
	}
	// Content counters are checked before the structure counter: the
	// registered golden apply matrix (apply-contract-cases-v1.json cases 5/6)
	// and the Perl contract model classify a target content revision mismatch
	// as 409 revision_conflict and a structure revision mismatch as 409
	// receipt_stale, with content taking precedence when both moved.
	if meta.targetContentRevision != binding.TargetContentRevision {
		return "targetContentRevision", nil
	}
	if meta.structureRevision != binding.StructureRevision {
		return "structureRevision", nil
	}
	namespaceRevisions, err := s.namespaceContentRevisionsOn(ctx, tx, application.ID, targetSlug, binding.ScopeNamespaces)
	if err != nil {
		status, code, known := classifyDomainError(err)
		if !known {
			return "", err
		}
		return "", newError(status, code, err)
	}
	for namespace, bound := range binding.NamespaceContentRevisions {
		if namespaceRevisions[namespace] != bound {
			return "namespaceContentRevision:" + namespace, nil
		}
	}
	return "", nil
}
