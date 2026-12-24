package translations

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
)

// This file implements the directional environment diff of implementation
// plan P4-001 (requirements DFF-001, DFF-002) over the P3-001 consistent
// snapshot reads and the P2-006 translation storage. The pure taxonomy
// computation lives in internal/domain/diff.go (domain.ComputeDiff); this
// file owns the authorization-aware, atomically-consistent dual-environment
// read that feeds it and the deterministic change-set identity.
//
// The HTTP presentation routes, pagination, and receipt binding are P4-002/
// P4-003 scope and deliberately NOT defined here.

// DiffCommand is one directional environment diff request (DFF-001): compare
// SourceEnvironmentSlug → TargetEnvironmentSlug within one application. The
// two environments must be distinct; cross-application diff is outside v1
// and structurally impossible — the command names exactly one application.
//
// NamespaceSlug optionally narrows the diff scope to one namespace (the
// registered DiffPreviewRequest namespaceSlug filter, coordinator ruling
// R-H, recorded in ADR-0053): empty means the whole application (the P4-001
// semantics every existing caller relies on). Order is the deterministic
// pagination direction ("", "asc", or "desc"; empty and "asc" are the
// ascending default) and binds pagination cursors to the query that issued
// them.
type DiffCommand struct {
	ApplicationSlug       string
	SourceEnvironmentSlug string
	TargetEnvironmentSlug string
	// NamespaceSlug narrows the diff to one namespace when non-empty (R-H).
	NamespaceSlug string
	// Order is the deterministic pagination direction: "", "asc", or "desc".
	Order string
}

// EnvironmentDiff is the service's answer to one DiffCommand: the complete
// directional change taxonomy (domain.DiffResult) computed over ONE
// consistent database state, the revision vector of each side, and the
// deterministic change-set hash.
//
// Both sides were read inside ONE read-only repeatable-read transaction (the
// P3-001 export pattern), so the two revision vectors and every compared row
// describe a single database state even under concurrent writers — on
// PostgreSQL the isolation level pins the snapshot, on SQLite the WAL journal
// mode the adapter enforces provides it. A diff therefore never mixes a
// source state and a target state that never coexisted.
//
// SourceVector and TargetVector carry each side's RELEVANT content revision
// (the per-environment content revision) under the SHARED application
// structure revision and exportStructureHash — locales and namespaces are
// application-scoped, so both environments of one application always share
// them. DFF-004 binds exactly these vectors plus the change-set hash into
// the preview receipt (P4-003 scope).
type EnvironmentDiff struct {
	Application       string
	SourceEnvironment string
	TargetEnvironment string
	SourceVector      canonical.RevisionVector
	TargetVector      canonical.RevisionVector
	Locales           []string
	Namespaces        []string
	Result            domain.DiffResult
	// ChangeSetHash is the SHA-256 over the canonical change-set document
	// (kind "diff-change-set", schema version 1) covering the ordered pair
	// identity, the shared structure dimensions (locales, namespaces), and
	// the complete value-level and key-level taxonomy. It deliberately does
	// NOT cover the revision vectors: DFF-004 binds those separately, so a
	// receipt can validate revisions and change set independently.
	ChangeSetHash string
	// SourceValueRevisions and TargetValueRevisions map one present value
	// cell (namespace, key, locale — separated by NUL) to its per-value
	// revision (TranslationValue.Version as a decimal string) on the
	// respective side. Missing cells are absent from the maps and render as
	// null on the wire (the registered DiffValueChange sourceValueRevision/
	// targetValueRevision fields, coordinator ruling R-G, recorded in
	// ADR-0053). They are read in the same snapshot as the diff rows.
	SourceValueRevisions map[string]string
	TargetValueRevisions map[string]string
}

// validateDiffCommand runs the grant-independent input validation every diff
// entry point shares (the same validate-before-authorize order the exports
// apply, ADR-0030 round-1 F1): actor shape, both environment slugs, and the
// DFF-001 distinctness rule — an identical source and target is a malformed
// request (400), never a silently empty diff.
func validateDiffCommand(actor Actor, cmd DiffCommand) error {
	if err := actor.Validate(); err != nil {
		return err
	}
	if err := domain.ValidateSlug(cmd.SourceEnvironmentSlug); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("source environment: %w", err))
	}
	if err := domain.ValidateSlug(cmd.TargetEnvironmentSlug); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("target environment: %w", err))
	}
	if cmd.SourceEnvironmentSlug == cmd.TargetEnvironmentSlug {
		return newError(400, CodeInvalidArgument,
			fmt.Errorf("source and target environments must be distinct: %q", cmd.SourceEnvironmentSlug))
	}
	return nil
}

// diffSnapshotRead is the complete READ phase of one directional diff: every
// row and revision the pure computation and the P4-003 receipt binding need,
// read inside ONE caller-owned transaction. Keeping the read phase in one
// function guarantees the diff, the change-set hash, and every bound revision
// describe a single database state (the former PreviewDiff read the diff in
// one transaction and the per-namespace revisions in a SECOND one, so a
// concurrent write could mix two states into one receipt).
type diffSnapshotRead struct {
	structureRevision     int64
	sourceContentRevision int64
	targetContentRevision int64
	locales               []string
	namespaces            []string
	sourceKeys            []domain.TranslationKey
	sourceValues          []domain.TranslationValue
	targetKeys            []domain.TranslationKey
	targetValues          []domain.TranslationValue
}

// readDiffSnapshotOn runs the exact read phase DiffEnvironments has always
// performed, on the caller's transaction, in the deterministic sentinel order
// (the P3-001 round-1 MAJOR-2 pattern): ApplicationStore.Revisions proves the
// application and carries the structure revision; domain.EnvironmentContentRevisionOn
// proves each environment (a missing row classifies ErrEnvironmentNotFound →
// 404) and carries its content revision; domain.OrderedLocalesOn and
// domain.NamespaceSlugsOn read the shared structure dimensions; then the two
// set-based content reads per side (ListSnapshotKeys/ListSnapshotValues over
// the (application, environment) prefix). Nine statements total, independent
// of the namespace count. Every failure is classified through
// classifyDomainError exactly like the original inline sequence, so the error
// contract is unchanged.
//
// The caller owns the transaction and its isolation: DiffEnvironments passes
// the read-only repeatable-read export snapshot; the P4-003 preview issuance
// passes its own snapshot transaction so the receipt binding reads through
// the same one-snapshot read phase.
func (s *Service) readDiffSnapshotOn(ctx context.Context, tx *sql.Tx, application domain.Application, cmd DiffCommand) (diffSnapshotRead, error) {
	var read diffSnapshotRead
	// R-O (SEC-004): cancellation checks between the snapshot reads so a
	// canceled request aborts early instead of paying the full read.
	if err := ctx.Err(); err != nil {
		return diffSnapshotRead{}, err
	}
	applications := domain.NewApplicationStore(tx, s.rebind, s.storeOpts...)
	revisions, err := applications.Revisions(ctx, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return diffSnapshotRead{}, newError(status, code, err)
	}
	read.structureRevision = revisions.StructureRevision
	read.sourceContentRevision, err = domain.EnvironmentContentRevisionOn(ctx, tx, s.rebind, application.ID, cmd.SourceEnvironmentSlug)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return diffSnapshotRead{}, newError(status, code, err)
	}
	read.targetContentRevision, err = domain.EnvironmentContentRevisionOn(ctx, tx, s.rebind, application.ID, cmd.TargetEnvironmentSlug)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return diffSnapshotRead{}, newError(status, code, err)
	}
	orderedLocales, err := domain.OrderedLocalesOn(ctx, tx, s.rebind, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return diffSnapshotRead{}, newError(status, code, err)
	}
	namespaceSlugs, err := domain.NamespaceSlugsOn(ctx, tx, s.rebind, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return diffSnapshotRead{}, newError(status, code, err)
	}
	read.locales = orderedLocales.Locales()
	read.namespaces = namespaceSlugs.Slugs()
	// R-H: the registered namespaceSlug filter narrows the diff scope to one
	// namespace. The filter must name an existing namespace of the
	// application — an unknown slug is a grant-independent 400, never a
	// silently empty diff.
	var namespaceFilter []string
	if cmd.NamespaceSlug != "" {
		found := false
		for _, slug := range read.namespaces {
			if slug == cmd.NamespaceSlug {
				found = true
				break
			}
		}
		if !found {
			return diffSnapshotRead{}, newError(400, CodeInvalidArgument,
				fmt.Errorf("namespace filter %q is not a namespace of application %q", cmd.NamespaceSlug, cmd.ApplicationSlug))
		}
		namespaceFilter = []string{cmd.NamespaceSlug}
		read.namespaces = namespaceFilter
	}
	if err := ctx.Err(); err != nil {
		return diffSnapshotRead{}, err
	}
	store := s.storeOn(tx)
	read.sourceKeys, err = store.ListSnapshotKeys(ctx, application.ID, cmd.SourceEnvironmentSlug, namespaceFilter)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return diffSnapshotRead{}, newError(status, code, err)
	}
	read.sourceValues, err = store.ListSnapshotValues(ctx, application.ID, cmd.SourceEnvironmentSlug, namespaceFilter)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return diffSnapshotRead{}, newError(status, code, err)
	}
	if err := ctx.Err(); err != nil {
		return diffSnapshotRead{}, err
	}
	read.targetKeys, err = store.ListSnapshotKeys(ctx, application.ID, cmd.TargetEnvironmentSlug, namespaceFilter)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return diffSnapshotRead{}, newError(status, code, err)
	}
	read.targetValues, err = store.ListSnapshotValues(ctx, application.ID, cmd.TargetEnvironmentSlug, namespaceFilter)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return diffSnapshotRead{}, newError(status, code, err)
	}
	return read, nil
}

// computeDiffFromSnapshot is the pure compute phase of one directional diff:
// the domain taxonomy computation, the export structure hash, the
// EnvironmentDiff assembly, and the deterministic change-set hash. It runs on
// already-read rows and holds no database state, so it produces byte-identical
// output on both backends for identical inputs. R-O (SEC-004): it honors
// context cancellation so a canceled request aborts the O(K×L) computation
// early.
//
// It builds the per-value revision maps (R-G) — the preview and presentation
// paths render the registered DiffValueChange sourceValueRevision /
// targetValueRevision wire fields from them. The copy APPLY path uses
// computeDiffFromSnapshotWithoutValueRevisions instead: nothing on that path
// reads the maps (receiptBindingFromDiff and computeChangeSetHash bind only
// counts/vectors/hash/scopes), so building them there would be pure O(cells)
// waste (P4-006 fix round perf minor, recorded in ADR-0055).
func computeDiffFromSnapshot(ctx context.Context, application domain.Application, cmd DiffCommand, read diffSnapshotRead) (EnvironmentDiff, error) {
	return computeDiffFromSnapshotImpl(ctx, application, cmd, read, true)
}

// computeDiffFromSnapshotWithoutValueRevisions is the copy-apply compute
// phase: identical to computeDiffFromSnapshot except the per-value revision
// maps are NOT built (the apply path never reads them — see
// computeDiffFromSnapshot). The change-set hash is byte-identical either way:
// computeChangeSetHash encodes only the taxonomy, never the maps.
func computeDiffFromSnapshotWithoutValueRevisions(ctx context.Context, application domain.Application, cmd DiffCommand, read diffSnapshotRead) (EnvironmentDiff, error) {
	return computeDiffFromSnapshotImpl(ctx, application, cmd, read, false)
}

func computeDiffFromSnapshotImpl(ctx context.Context, application domain.Application, cmd DiffCommand, read diffSnapshotRead, withValueRevisions bool) (EnvironmentDiff, error) {
	if err := ctx.Err(); err != nil {
		return EnvironmentDiff{}, err
	}
	result, err := domain.ComputeDiff(read.locales,
		domain.DiffSide{EnvironmentSlug: cmd.SourceEnvironmentSlug, Keys: read.sourceKeys, Values: read.sourceValues},
		domain.DiffSide{EnvironmentSlug: cmd.TargetEnvironmentSlug, Keys: read.targetKeys, Values: read.targetValues})
	if err != nil {
		return EnvironmentDiff{}, newError(500, CodeInternalError, fmt.Errorf("compute diff: %w", err))
	}
	exportStructureHash, err := canonical.ExportStructureHash(read.locales, read.namespaces)
	if err != nil {
		return EnvironmentDiff{}, newError(500, CodeInternalError, fmt.Errorf("compute export structure hash: %w", err))
	}
	structureRevision := strconv.FormatInt(read.structureRevision, 10)
	diff := EnvironmentDiff{
		Application:       application.Slug,
		SourceEnvironment: cmd.SourceEnvironmentSlug,
		TargetEnvironment: cmd.TargetEnvironmentSlug,
		SourceVector: canonical.RevisionVector{
			ContentRevision:     strconv.FormatInt(read.sourceContentRevision, 10),
			StructureRevision:   structureRevision,
			ExportStructureHash: exportStructureHash,
		},
		TargetVector: canonical.RevisionVector{
			ContentRevision:     strconv.FormatInt(read.targetContentRevision, 10),
			StructureRevision:   structureRevision,
			ExportStructureHash: exportStructureHash,
		},
		Locales:    read.locales,
		Namespaces: read.namespaces,
		Result:     result,
	}
	// R-G: thread the per-value revisions of every present cell into the
	// diff so the wire emission can render the registered DiffValueChange
	// sourceValueRevision/targetValueRevision fields honestly (null when the
	// side is missing). Opt-in per caller (withValueRevisions): the copy
	// apply path opts out — nothing there reads the maps.
	if withValueRevisions {
		diff.SourceValueRevisions = valueRevisionMap(read.sourceValues)
		diff.TargetValueRevisions = valueRevisionMap(read.targetValues)
	}
	changeSetHash, err := computeChangeSetHash(ctx, diff)
	if err != nil {
		return EnvironmentDiff{}, newError(500, CodeInternalError, fmt.Errorf("compute change-set hash: %w", err))
	}
	diff.ChangeSetHash = changeSetHash
	return diff, nil
}

// ValueRevisionCellKey renders the map key of one value cell in
// EnvironmentDiff.SourceValueRevisions / TargetValueRevisions (exported so
// the HTTP layer renders the registered DiffValueChange revision fields).
func ValueRevisionCellKey(namespace, key, locale string) string {
	return namespace + "\x00" + key + "\x00" + locale
}

// valueRevisionMap maps every present value cell to its per-value revision
// (decimal string) for the registered wire emission (R-G).
func valueRevisionMap(values []domain.TranslationValue) map[string]string {
	revisions := make(map[string]string, len(values))
	for _, value := range values {
		revisions[ValueRevisionCellKey(value.NamespaceSlug, value.Key, value.Locale)] = strconv.FormatInt(value.Version, 10)
	}
	return revisions
}

// DiffEnvironments computes the directional source → target diff of two
// distinct environments of one application (DFF-001, DFF-002).
//
// Processing order matches the exports exactly (validate → resolve →
// authorize → one repeatable-read transaction → post-commit pure
// computation), so the error contract is grant-independent. Authorization is
// content.read at WHOLE-ENVIRONMENT scope on BOTH sides, fail-closed
// (AUTH-003/AUTH-009): a diff reveals the content of both environments, so a
// caller holding read on only one side is denied — the read is never
// silently narrowed to the granted side. Namespace-scoped grants never
// satisfy a whole-environment scope (GrantScope.Covers), exactly like a
// complete-environment export.
//
// The read phase (readDiffSnapshotOn) runs inside the one read-only
// repeatable-read transaction; assembly, the pure diff computation, and the
// change-set hash run AFTER the commit (computeDiffFromSnapshot), so the
// repeatable-read snapshot is held only for the database reads (the P3-001
// round-1 MAJOR-3a pattern).
func (s *Service) DiffEnvironments(ctx context.Context, actor Actor, cmd DiffCommand) (EnvironmentDiff, error) {
	if err := validateDiffCommand(actor, cmd); err != nil {
		return EnvironmentDiff{}, err
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return EnvironmentDiff{}, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.SourceEnvironmentSlug, ""); err != nil {
		return EnvironmentDiff{}, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.TargetEnvironmentSlug, ""); err != nil {
		return EnvironmentDiff{}, err
	}

	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return EnvironmentDiff{}, err
	}
	defer func() { _ = tx.Rollback() }()

	read, err := s.readDiffSnapshotOn(ctx, tx, application, cmd)
	if err != nil {
		return EnvironmentDiff{}, err
	}
	if err := tx.Commit(); err != nil {
		return EnvironmentDiff{}, newError(500, CodeInternalError, fmt.Errorf("commit diff snapshot: %w", err))
	}

	// Pure computation after the commit: the repeatable-read snapshot is
	// held only for the database reads, never for the O(K×L) comparison.
	return computeDiffFromSnapshot(ctx, application, cmd, read)
}

// computeChangeSetHash returns the deterministic change-set identity of one
// EnvironmentDiff: the SHA-256 over the canonical JSON encoding (RFC 8785,
// the same codec the snapshots use) of the kind "diff-change-set" document.
// The document covers the ordered pair identity (application, source,
// target), the shared structure dimensions (the ordered locale list and the
// ASCII-sorted namespace set), and the COMPLETE taxonomy — every value-level
// delta with both sides' states (encoded string-or-null exactly like the
// snapshot-v1 values encoding, so missing versus empty stays distinct) and
// every key-level summary with its counts. The revision vectors are
// deliberately excluded (DFF-004 binds them separately into the receipt).
// Because the encoding is canonical and every list is sorted by the domain
// computation, both backends produce byte-identical documents and therefore
// identical hashes for identical database states. R-O (SEC-004): the encoding
// loops honor context cancellation so a canceled request aborts early.
func computeChangeSetHash(ctx context.Context, diff EnvironmentDiff) (string, error) {
	values := make([]any, len(diff.Result.Values))
	for i, detail := range diff.Result.Values {
		if i%512 == 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		values[i] = canonical.Object{
			"namespace": detail.NamespaceSlug,
			"key":       detail.Key,
			"locale":    detail.Locale,
			"change":    string(detail.Change),
			"source":    diffValueStateObject(detail.Source),
			"target":    diffValueStateObject(detail.Target),
		}
	}
	keys := make([]any, len(diff.Result.Keys))
	for i, summary := range diff.Result.Keys {
		if i%512 == 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		keys[i] = canonical.Object{
			"namespace":       summary.NamespaceSlug,
			"key":             summary.Key,
			"change":          string(summary.Change),
			"createdValues":   summary.CreatedValues,
			"modifiedValues":  summary.ModifiedValues,
			"deletedValues":   summary.DeletedValues,
			"missingValues":   summary.MissingValues,
			"unchangedValues": summary.UnchangedValues,
		}
	}
	encoded, err := canonical.Marshal(canonical.Object{
		"schemaVersion": 1,
		"kind":          "diff-change-set",
		"application":   diff.Application,
		"source":        diff.SourceEnvironment,
		"target":        diff.TargetEnvironment,
		"locales":       append([]string(nil), diff.Locales...),
		"namespaces":    append([]string(nil), diff.Namespaces...),
		"values":        values,
		"keys":          keys,
	})
	if err != nil {
		return "", err
	}
	return canonical.SHA256(encoded), nil
}

// diffValueStateObject encodes one side's cell state exactly like the
// snapshot-v1 values encoding: a present value (including the empty string)
// is its text, a missing value is null.
func diffValueStateObject(state domain.DiffValueState) any {
	if state.Present {
		return state.Text
	}
	return nil
}
