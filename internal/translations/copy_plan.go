package translations

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/receipts"
)

// This file implements the previous-environment mirror PLANNING capability of
// implementation plan P4-004 (requirements DFF-003, DOM-006) over the P4-001
// directional diff and the P1-009 environment linear order. It is PLANNING
// ONLY: it computes the reviewed full-mirror plan artifact a copy preview
// presents and a P4-003 copy receipt binds. It deliberately does NOT apply
// the plan, emit any outbox event, wrap anything in the API-008 idempotency
// primitive, or define any HTTP route — atomic apply with receipt and
// authorization revalidation, staged set-based writes, and the transactional
// outbox commit are P4-006 scope, and the copy-preview/apply routes are
// registered in api/openapi/v1/openapi.json but intentionally unmounted until
// then.
//
// The capability composes existing primitives and reimplements none of them:
//   - predecessor resolution is the canonical P1-009 resolver
//     (domain.EnvironmentStore.EnvironmentOrder + EnvironmentLinearOrder.
//     Predecessor — the same read EnvironmentStore.Predecessor performs),
//     evaluated inside the same one-snapshot transaction as the content reads
//     so a concurrent reorder can never tear the plan;
//   - the change set is the P4-001 directional diff (readDiffSnapshotOn +
//     computeDiffFromSnapshot + computeChangeSetHash), computed in the
//     source → target direction that makes the TARGET exactly match the
//     SOURCE;
//   - the receipt binding inputs follow the P4-003 convention exactly
//     (receiptBindingFromDiff / revalidateBoundRevisions): target
//     per-namespace content revisions whose keys equal the scope namespace
//     set, truthful change counts, structure revision, source/target content
//     revisions, and the change-set hash — all read in ONE snapshot.

// CopyPlanCommand is one previous-environment mirror planning request
// (DFF-003, DOM-006): plan a full mirror of TargetEnvironmentSlug from
// SourceEnvironmentSlug within one application.
//
// DFF-003 permits ONLY the immediate predecessor as source, so the source is
// a PROPOSED value the planner validates against the application's current
// environment linear order at execution time (DOM-006: "previous
// environment" means the immediate predecessor at execution time, not at
// creation time). Any proposed source that is not the target's immediate
// predecessor in the CURRENT order is rejected — including first-environment
// targets (no predecessor exists) and sources that are not environments of
// this application at all (cross-application slugs). The registered
// copy-preview contract (CopyPreviewRequest) exposes no client source
// selector at all; callers that resolve the predecessor themselves (the
// future P4-006 HTTP handler) pass it here and the planner re-verifies it
// inside its one snapshot, failing closed under a concurrent reorder.
type CopyPlanCommand struct {
	ApplicationSlug       string
	TargetEnvironmentSlug string
	// SourceEnvironmentSlug is the PROPOSED source environment. It must be
	// non-empty and must equal the target's immediate predecessor in the
	// application's current linear order, resolved inside the planning
	// snapshot.
	SourceEnvironmentSlug string
}

// CopyPlan is the deterministic previous-environment mirror plan artifact
// (DFF-003): the complete change set that makes the target exactly match the
// source — every creation, modification, deletion, and missing-value
// propagation across ALL namespaces and ALL application locales — plus the
// change counts, the deterministic change-set hash, and the revision
// bindings a P4-003 copy receipt needs.
//
// Every field was read inside ONE read-only repeatable-read transaction (the
// P3-001 export pattern), so the change set, the counts, the hash, and every
// bound revision describe a single database state even under concurrent
// writers. The pure computation runs after the commit, so no lock is held
// during the O(K×L) comparison (the R-A pattern, ADR-0053). Because the
// change-set hash is the canonical encoding of sorted lists, identical
// database states produce byte-identical plans on both backends.
type CopyPlan struct {
	Application       string
	SourceEnvironment string // the resolved immediate predecessor (= the accepted proposed source)
	TargetEnvironment string
	Locales           []string
	Namespaces        []string
	// Result is the complete directional change set (domain.DiffResult): the
	// value-level deltas with both sides' exact states and the full-state
	// key-level summaries, sorted deterministically.
	Result domain.DiffResult
	// ChangeCounts is the bounded change-count summary a copy receipt binds
	// (the closed common-v1 vocabulary; MissingValues is the post-state state
	// count, not a delta).
	ChangeCounts receipts.ChangeCounts
	// ChangeSetHash is the deterministic change-set identity, computed by the
	// P4-001 computeChangeSetHash over the canonical kind "diff-change-set"
	// document (pair identity + shared structure dimensions + complete
	// taxonomy; revision vectors deliberately excluded — DFF-004 binds them
	// separately).
	ChangeSetHash string
	SourceVector  canonical.RevisionVector
	TargetVector  canonical.RevisionVector
	// StructureRevision is the application structure revision (DOM-011); a
	// reorder increments it and invalidates dependent copy receipts.
	StructureRevision string
	// NamespaceContentRevisions maps every scope namespace to the TARGET
	// environment's per-namespace content revision, read in the same
	// snapshot. Its keys equal the scope namespace set exactly (empty map
	// iff the scope is empty — zero-namespace applications are valid, DOM-003).
	// This is the P4-003 binding convention (receiptBindingFromDiff /
	// revalidateBoundRevisions read the target's map); source-side changes
	// are bound through the source content revision, which
	// advanceContentRevisionsTx advances on every source content write.
	NamespaceContentRevisions map[string]string
	// SourceValueRevisions and TargetValueRevisions map one present value
	// cell (namespace, key, locale — NUL-separated, see ValueRevisionCellKey)
	// to its per-value revision (TranslationValue.Version as a decimal
	// string) on the respective side, read in the SAME snapshot as the diff
	// rows. Missing cells are absent from the maps and render as null on the
	// wire. P4-006 renders the registered DiffValueChange
	// sourceValueRevision/targetValueRevision fields from these maps (P4-004
	// fix round ruling m5): carrying them in the artifact keeps the
	// presented preview honest and single-snapshot instead of re-reading
	// per-value revisions in a second snapshot.
	SourceValueRevisions map[string]string
	TargetValueRevisions map[string]string
}

// ReceiptBinding returns the receipts.Binding a P4-003 copy-preview issuance
// binds for this plan: the APPLY operation the preview authorizes
// (receipts.OperationApplyPreviousCopy — exact operation binding, ADR-0053),
// the ordered pair identity, the complete namespace/locale scope, both sides'
// content revisions, the target per-namespace revisions, the application
// structure revision, the change-set hash, and the bounded change counts.
// Copy receipts never contain a desired-payload hash (ADR-0016).
//
// Single source of truth (P4-004 fix round ruling m1): the binding assembly
// lives in receiptBindingFromDiff — the P4-003 constructor every preview
// issuance uses — and this method delegates to it over the EnvironmentDiff
// view of the plan, so a future binding-convention change cannot diverge
// between the two paths. The delegate derives ChangeCounts from Result and
// StructureRevision from TargetVector (truthful by construction); the
// namespace-revision map is copied so the binding never aliases the plan.
// The returned binding satisfies receipts.Binding.Validate for every plan
// this capability produces, including empty-namespace scopes; the
// copy_planning conformance suite pins that proof.
func (p CopyPlan) ReceiptBinding() receipts.Binding {
	namespaceRevisions := make(map[string]string, len(p.NamespaceContentRevisions))
	for namespace, revision := range p.NamespaceContentRevisions {
		namespaceRevisions[namespace] = revision
	}
	return receiptBindingFromDiff(EnvironmentDiff{
		Application:       p.Application,
		SourceEnvironment: p.SourceEnvironment,
		TargetEnvironment: p.TargetEnvironment,
		SourceVector:      p.SourceVector,
		TargetVector:      p.TargetVector,
		Locales:           p.Locales,
		Namespaces:        p.Namespaces,
		Result:            p.Result,
		ChangeSetHash:     p.ChangeSetHash,
	}, receipts.OperationApplyPreviousCopy, "", namespaceRevisions)
}

// validateCopyPlanCommand runs the grant-independent input validation every
// copy-planning entry point shares (the same validate-before-authorize order
// DiffEnvironments applies, ADR-0030 round-1 F1): actor shape, both
// environment slugs, and the distinctness rule — an identical source and
// target is a malformed request (400), never a silently empty plan. The
// proposed source is REQUIRED: an empty source slug fails slug validation, so
// a caller cannot plan a mirror from an unnamed environment. The application
// slug is deliberately NOT validated here — resolveApplication performs the
// identical check with the identical 400, exactly like validateDiffCommand
// leaves it to resolveApplication (P4-004 fix round ruling m2).
func validateCopyPlanCommand(actor Actor, cmd CopyPlanCommand) error {
	if err := actor.Validate(); err != nil {
		return err
	}
	if err := domain.ValidateSlug(cmd.TargetEnvironmentSlug); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("target environment: %w", err))
	}
	if err := domain.ValidateSlug(cmd.SourceEnvironmentSlug); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("source environment: %w", err))
	}
	if cmd.SourceEnvironmentSlug == cmd.TargetEnvironmentSlug {
		return newError(400, CodeInvalidArgument,
			fmt.Errorf("source and target environments must be distinct: %q", cmd.SourceEnvironmentSlug))
	}
	return nil
}

// resolveCopyPredecessorOn resolves and enforces the DFF-003 immediate-
// predecessor rule inside the caller's transaction, against the application's
// CURRENT environment linear order read through that same transaction (DOM-006:
// the predecessor is resolved at execution time, so reorders and re-linking
// removals are reflected immediately and a concurrent reorder can never tear
// the plan from its content snapshot).
//
// It returns the resolved immediate predecessor's slug, which always equals
// the accepted proposed source. The classifications are grant-independent and
// never name an environment the caller did not name (anti-enumeration): the
// actual predecessor's identity is never echoed in a rejection. Existence
// classifications (404) precede rule classifications (400), matching the
// diff's unknown-slug handling.
//
//   - target not in the order          → 404 environment_not_found
//   - proposed source not in the order → 404 environment_not_found (an unknown
//     or cross-application slug classifies exactly like the diff's unknown
//     environment classification, ADR-0051)
//   - target is the first environment  → 400 invalid_argument (no predecessor
//     exists, so no source can ever be permitted — a request-shape failure,
//     not a changed state)
//   - proposed source ≠ predecessor    → 409 copy_predecessor_changed (P4-004
//     fix round ruling m6): the in-snapshot re-verification failed because
//     the structure changed since the caller's view (a concurrent reorder) —
//     a state conflict, not a malformed request. The HTTP layer maps it onto
//     the ALREADY-REGISTERED 409 revision_conflict (error-codes-v1.json).
func (s *Service) resolveCopyPredecessorOn(ctx context.Context, tx domain.DBTX, application domain.Application, cmd CopyPlanCommand) (string, error) {
	order, err := domain.NewEnvironmentStore(tx, s.rebind, s.storeOpts...).EnvironmentOrder(ctx, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return "", newError(status, code, fmt.Errorf("read environment order: %w", err))
	}
	if _, ok := order.BySlug(cmd.TargetEnvironmentSlug); !ok {
		return "", newError(404, CodeEnvironmentNotFound,
			fmt.Errorf("target environment %q", cmd.TargetEnvironmentSlug))
	}
	if _, ok := order.BySlug(cmd.SourceEnvironmentSlug); !ok {
		return "", newError(404, CodeEnvironmentNotFound,
			fmt.Errorf("source environment %q", cmd.SourceEnvironmentSlug))
	}
	predecessor, ok := order.Predecessor(cmd.TargetEnvironmentSlug)
	if !ok {
		return "", newError(400, CodeInvalidArgument,
			fmt.Errorf("target environment %q is the first environment of application %q and has no immediate predecessor", cmd.TargetEnvironmentSlug, cmd.ApplicationSlug))
	}
	if predecessor.Slug != cmd.SourceEnvironmentSlug {
		// P4-004 fix round ruling m6: the in-snapshot re-verification failed
		// because the order changed since the caller's view (a concurrent
		// reorder) — a 409 state conflict mapped to the registered
		// revision_conflict on the wire, not a 400 malformed request.
		return "", newError(409, CodeCopyPredecessorChanged,
			fmt.Errorf("source environment %q is not the immediate predecessor of target environment %q in application %q", cmd.SourceEnvironmentSlug, cmd.TargetEnvironmentSlug, cmd.ApplicationSlug))
	}
	return predecessor.Slug, nil
}

// PlanPreviousCopy computes the previous-environment full-mirror plan of one
// target environment from its immediate predecessor (DFF-003, DOM-006).
//
// Processing order matches the diff exactly (validate → resolve → authorize →
// one repeatable-read transaction → post-commit pure computation), so the
// error contract is grant-independent. Authorization is content.read at
// WHOLE-ENVIRONMENT scope on BOTH the target and the proposed source,
// fail-closed (AUTH-003/AUTH-009): the plan reveals both environments' full
// content, so a caller holding read on only one side is denied — the read is
// never silently narrowed to the granted side. Authorization runs BEFORE any
// read (the engine reads through the pool, never inside the snapshot
// transaction — the SQLite MaxOpenConns(1) self-deadlock rule, ADR-0053).
//
// The single snapshot transaction reads, in deterministic order: the
// environment linear order (predecessor resolution and enforcement), the
// shared diff read phase (application revisions, both content revisions,
// locales, namespaces, both sides' set-based content reads), and the target's
// per-namespace content revisions — eleven statements total, independent of
// the namespace count. The diff computation and the change-set hash run
// AFTER the commit, so the snapshot is held only for the database reads.
//
// The result is deterministic: identical database states produce
// byte-identical change sets, counts, and change-set hashes on both backends.
func (s *Service) PlanPreviousCopy(ctx context.Context, actor Actor, cmd CopyPlanCommand) (CopyPlan, error) {
	if err := validateCopyPlanCommand(actor, cmd); err != nil {
		return CopyPlan{}, err
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return CopyPlan{}, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.TargetEnvironmentSlug, ""); err != nil {
		return CopyPlan{}, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.SourceEnvironmentSlug, ""); err != nil {
		return CopyPlan{}, err
	}

	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return CopyPlan{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Predecessor resolution and enforcement join the SAME snapshot as every
	// content read: the order is read through this transaction, so the
	// resolved predecessor, the diff, and every bound revision describe one
	// database state (the one-snapshot read rule — every input bound into a
	// decision is read inside ONE transaction, ADR-0053 §Decision 3).
	source, err := s.resolveCopyPredecessorOn(ctx, tx, application, cmd)
	if err != nil {
		return CopyPlan{}, err
	}
	// P4-004 fix round ruling m4a: test instrumentation fires INSIDE the
	// snapshot transaction, after the order read and predecessor resolution
	// and before the content reads, so a test can commit a concurrent
	// reorder in that window deterministically and prove the plan never
	// tears (barrier-synchronized; nil in production).
	if s.copyPlanAfterOrderReadHook != nil {
		s.copyPlanAfterOrderReadHook(ctx)
	}
	diffCmd := DiffCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: source,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
	}
	read, err := s.readDiffSnapshotOn(ctx, tx, application, diffCmd)
	if err != nil {
		return CopyPlan{}, err
	}
	// The per-namespace content revisions join the SAME snapshot: one
	// set-based query on the same transaction, after readDiffSnapshotOn has
	// proven application, environment, and namespace existence on this
	// handle (the NamespaceContentRevisionOn skip-check contract). The map
	// covers exactly the scope namespace set (empty when the scope is empty).
	namespaceRevisions, err := s.namespaceContentRevisionsOn(ctx, tx, application.ID, cmd.TargetEnvironmentSlug, read.namespaces)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return CopyPlan{}, newError(status, code, err)
	}
	if err := tx.Commit(); err != nil {
		return CopyPlan{}, newError(500, CodeInternalError, fmt.Errorf("commit copy plan snapshot: %w", err))
	}

	// Pure computation after the commit: the repeatable-read snapshot is
	// held only for the database reads, never for the O(K×L) comparison.
	diff, err := computeDiffFromSnapshot(ctx, application, diffCmd, read)
	if err != nil {
		return CopyPlan{}, err
	}
	return assembleCopyPlan(diff, namespaceRevisions), nil
}

// assembleCopyPlan builds the CopyPlan artifact from one computed diff and
// the per-namespace revisions read in the SAME snapshot (the single source of
// truth for the plan assembly — PlanPreviousCopy and the in-transaction
// planPreviousCopyOn both delegate here so the artifact cannot diverge
// between the outside-transaction and inside-transaction paths). Every field
// derives from the diff or the namespace-revision map: StructureRevision is
// the diff's target vector structure revision (the same application structure
// revision readDiffSnapshotOn recorded).
func assembleCopyPlan(diff EnvironmentDiff, namespaceRevisions map[string]string) CopyPlan {
	return CopyPlan{
		Application:       diff.Application,
		SourceEnvironment: diff.SourceEnvironment,
		TargetEnvironment: diff.TargetEnvironment,
		Locales:           diff.Locales,
		Namespaces:        diff.Namespaces,
		Result:            diff.Result,
		ChangeCounts: receipts.ChangeCounts{
			CreatedKeys:    diff.Result.CreatedKeys,
			ModifiedKeys:   diff.Result.ModifiedKeys,
			DeletedKeys:    diff.Result.DeletedKeys,
			CreatedValues:  diff.Result.CreatedValues,
			ModifiedValues: diff.Result.ModifiedValues,
			DeletedValues:  diff.Result.DeletedValues,
			MissingValues:  diff.Result.MissingValues,
		},
		ChangeSetHash:             diff.ChangeSetHash,
		SourceVector:              diff.SourceVector,
		TargetVector:              diff.TargetVector,
		StructureRevision:         diff.TargetVector.StructureRevision,
		NamespaceContentRevisions: namespaceRevisions,
		// P4-004 fix round ruling m5: the per-value revision maps join the
		// artifact from the SAME snapshot the diff rows came from, so P4-006
		// renders the registered per-value revision wire fields honestly
		// without a second snapshot read.
		SourceValueRevisions: diff.SourceValueRevisions,
		TargetValueRevisions: diff.TargetValueRevisions,
	}
}

// planPreviousCopyOn assembles one CopyPlan with EVERY read through the
// caller's transaction (P4-006 fix round ruling G-1, recorded in ADR-0055):
// the in-snapshot DFF-003 predecessor enforcement, the shared diff read set,
// and the set-based per-namespace revisions all join the SAME transaction,
// and the O(K×L) computation runs on the already-read rows. It is the
// in-transaction variant of PlanPreviousCopy for the rare monotonic-edge
// paths that must produce a plan inside an already-open write transaction
// (the copy-preview stale-basis handler's monotonic edge, where every
// database access must go through the provided tx — the SQLite
// MaxOpenConns(1) self-deadlock rule). The per-value revision maps ARE built
// (computeDiffFromSnapshot): the preview path renders the registered
// per-value revision wire fields from the plan.
func (s *Service) planPreviousCopyOn(ctx context.Context, tx *sql.Tx, application domain.Application, cmd CopyPlanCommand) (CopyPlan, error) {
	source, err := s.resolveCopyPredecessorOn(ctx, tx, application, cmd)
	if err != nil {
		return CopyPlan{}, err
	}
	diffCmd := DiffCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: source,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
	}
	read, err := s.readDiffSnapshotOn(ctx, tx, application, diffCmd)
	if err != nil {
		return CopyPlan{}, err
	}
	namespaceRevisions, err := s.namespaceContentRevisionsOn(ctx, tx, application.ID, cmd.TargetEnvironmentSlug, read.namespaces)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return CopyPlan{}, newError(status, code, err)
	}
	diff, err := computeDiffFromSnapshot(ctx, application, diffCmd, read)
	if err != nil {
		return CopyPlan{}, err
	}
	return assembleCopyPlan(diff, namespaceRevisions), nil
}
