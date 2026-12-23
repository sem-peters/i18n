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

// Canonical route templates for the P3-001 revisioned snapshot export
// endpoints (API-002). They follow the same conventions as the P2-009
// Route* constants in service.go: the matched OpenAPI route, lowerCamelCase
// placeholder names, and direct use as net/http ServeMux patterns so the
// mounted route and the published route are the same string. They live in
// this file (not service.go) because they belong to the export feature.
const (
	// RouteEnvironmentExport exports one atomic complete-environment
	// snapshot (OpenAPI operationId exportEnvironment).
	RouteEnvironmentExport = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/export"
	// RouteNamespaceExport exports one atomic single-namespace snapshot
	// (OpenAPI operationId exportNamespace).
	RouteNamespaceExport = "/v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/export"
)

// Operation IDs for the P3-001 export reads (ADR-0010 grammar: camelCase,
// matching the OpenAPI operationIds). Reads never touch the API-008
// primitive, so these name only the OpenAPI read operations and the
// operations registry entries.
const (
	// OperationExportEnvironment is the complete-environment snapshot read.
	OperationExportEnvironment = "exportEnvironment"
	// OperationExportNamespace is the single-namespace snapshot read.
	OperationExportNamespace = "exportNamespace"
)

// ExportCommand is one revisioned snapshot read (API-002, DOM-011). An empty
// NamespaceSlug exports the complete environment; a non-empty one exports
// exactly that namespace.
type ExportCommand struct {
	ApplicationSlug string
	EnvironmentSlug string
	NamespaceSlug   string // "" = complete environment export
}

// exportVectorRead is the raw revision-vector read of one export scope: the
// application structure revision, the relevant content revision, the ordered
// locale list, and the declared namespace set. It is read inside the export's
// repeatable-read transaction and assembled into the canonical revision
// vector after the transaction commits.
type exportVectorRead struct {
	structureRevision  int64
	contentRevision    int64
	locales            []string
	declaredNamespaces []string
	namespaceScope     *string
}

// validateExportCommand runs the grant-independent input validation every
// export entry point shares (P3-001 round-1: validate-before-authorize order,
// ADR-0030 round-1 F1).
func validateExportCommand(actor Actor, cmd ExportCommand) error {
	if err := actor.Validate(); err != nil {
		return err
	}
	if err := domain.ValidateSlug(cmd.EnvironmentSlug); err != nil {
		return newError(400, CodeInvalidArgument, fmt.Errorf("environment: %w", err))
	}
	if cmd.NamespaceSlug != "" {
		if err := domain.ValidateSlug(cmd.NamespaceSlug); err != nil {
			return newError(400, CodeInvalidArgument, fmt.Errorf("namespace: %w", err))
		}
	}
	return nil
}

// readExportVectorTx reads ONLY the revision-vector components of one export
// scope on the given transaction — no content rows. P3-001 round-1 MAJOR-2:
// every read uses the skip-check existing-application paths, because the
// read order itself proves each scope exactly once inside the transaction:
//
//  1. ApplicationStore.Revisions proves the application (and carries the
//     structure revision) — its missing row classifies ErrApplicationNotFound.
//  2. domain.EnvironmentContentRevisionOn proves the environment (a missing
//     row classifies ErrEnvironmentNotFound) and carries the environment
//     content revision — the relevant content revision for a
//     complete-environment export. A namespace export re-reads the relevant
//     revision in step 5; the environment read still classifies a missing
//     environment for it.
//  3. domain.OrderedLocalesOn reads the ordered locale list (skip-check: the
//     application is proven).
//  4. domain.NamespaceSlugsOn reads the ASCII-sorted namespace set
//     (skip-check) — for a namespace export this also proves the requested
//     namespace exists (membership), classifying ErrNamespaceNotFound.
//  5. domain.NamespaceContentRevisionOn reads the per-(environment,
//     namespace) content revision for a namespace export (skip-check: all
//     three scopes are proven) — the relevant content revision for that
//     scope.
//
// The whole vector therefore costs 5 round trips for a namespace export and
// 4 for a complete-environment export, down from 13/7+2N (round-1 review
// measurement), with zero redundant existence re-checks.
func (s *Service) readExportVectorTx(ctx context.Context, tx domain.DBTX, application domain.Application, cmd ExportCommand) (exportVectorRead, error) {
	applications := domain.NewApplicationStore(tx, s.rebind, s.storeOpts...)
	revisions, err := applications.Revisions(ctx, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exportVectorRead{}, newError(status, code, err)
	}
	environmentRevision, err := domain.EnvironmentContentRevisionOn(ctx, tx, s.rebind, application.ID, cmd.EnvironmentSlug)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exportVectorRead{}, newError(status, code, err)
	}
	orderedLocales, err := domain.OrderedLocalesOn(ctx, tx, s.rebind, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exportVectorRead{}, newError(status, code, err)
	}
	namespaceSlugs, err := domain.NamespaceSlugsOn(ctx, tx, s.rebind, application.ID)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exportVectorRead{}, newError(status, code, err)
	}

	vector := exportVectorRead{
		structureRevision: revisions.StructureRevision,
		contentRevision:   environmentRevision,
		locales:           orderedLocales.Locales(),
	}
	if cmd.NamespaceSlug == "" {
		vector.declaredNamespaces = namespaceSlugs.Slugs()
		return vector, nil
	}
	if !namespaceSlugs.Contains(cmd.NamespaceSlug) {
		return exportVectorRead{}, newError(404, CodeNamespaceNotFound, fmt.Errorf("namespace %q", cmd.NamespaceSlug))
	}
	namespaceRevision, err := domain.NamespaceContentRevisionOn(ctx, tx, s.rebind, application.ID, cmd.EnvironmentSlug, cmd.NamespaceSlug)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return exportVectorRead{}, newError(status, code, err)
	}
	vector.contentRevision = namespaceRevision
	vector.declaredNamespaces = []string{cmd.NamespaceSlug}
	vector.namespaceScope = &cmd.NamespaceSlug
	return vector, nil
}

// revisionVector assembles the canonical revision vector from a vector read,
// computing the export-scoped exportStructureHash over the exact ordered
// locale list and the ASCII-sorted declared namespace slugs. Pure
// computation — it runs after the read transaction commits.
func (v exportVectorRead) revisionVector() (canonical.RevisionVector, error) {
	exportStructureHash, err := canonical.ExportStructureHash(v.locales, v.declaredNamespaces)
	if err != nil {
		return canonical.RevisionVector{}, newError(500, CodeInternalError, fmt.Errorf("compute export structure hash: %w", err))
	}
	return canonical.RevisionVector{
		ContentRevision:     strconv.FormatInt(v.contentRevision, 10),
		StructureRevision:   strconv.FormatInt(v.structureRevision, 10),
		ExportStructureHash: exportStructureHash,
	}, nil
}

// beginExportTx begins the one repeatable-read read-only transaction every
// export read shares, so the body and its revision vector describe a single
// database state even under concurrent writers (on PostgreSQL the isolation
// level pins the snapshot; on SQLite the WAL journal mode the adapter
// enforces provides it — the same split readCells documents).
func (s *Service) beginExportTx(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("begin export snapshot: %w", err))
	}
	return tx, nil
}

// ExportRevisionVector reads ONLY the revision vector of one export scope —
// no content rows — inside one short repeatable-read transaction. P3-001
// round-1 MAJOR-4: the HTTP layer uses it to short-circuit conditional
// requests — when If-None-Match is present, the vector is cheap to read and
// the validator cache (keyed on the vector + scope + format) answers a current
// validator with 304 without re-reading or re-marshaling any content. The
// vector is internally consistent because all of its components are read
// inside the same transaction.
//
// Authorization and existence classification are identical to ExportSnapshot
// (content.read at the declared scope, fail-closed; the same sentinel order),
// so the short-circuit path can never leak a different answer than the full
// read path.
func (s *Service) ExportRevisionVector(ctx context.Context, actor Actor, cmd ExportCommand) (canonical.RevisionVector, error) {
	if err := validateExportCommand(actor, cmd); err != nil {
		return canonical.RevisionVector{}, err
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return canonical.RevisionVector{}, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.EnvironmentSlug, cmd.NamespaceSlug); err != nil {
		return canonical.RevisionVector{}, err
	}
	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return canonical.RevisionVector{}, err
	}
	defer func() { _ = tx.Rollback() }()
	vector, err := s.readExportVectorTx(ctx, tx, application, cmd)
	if err != nil {
		return canonical.RevisionVector{}, err
	}
	if err := tx.Commit(); err != nil {
		return canonical.RevisionVector{}, newError(500, CodeInternalError, fmt.Errorf("commit export revision vector: %w", err))
	}
	return vector.revisionVector()
}

// ExportSnapshot reads one atomic revisioned snapshot (API-002, DOM-011,
// P3-001). The revision-vector components and all key/value rows are read
// inside ONE read-only transaction begun at sql.LevelRepeatableRead, so the
// returned body and its revision vector describe a single database state even
// under concurrent writers. P3-001 round-1 dispositions incorporated:
//
//   - MAJOR-1: content reads are two set-based queries (ListSnapshotKeys /
//     ListSnapshotValues over the (application_id, environment_slug) prefix)
//     instead of the per-namespace ListKeys/ListValues loop (2N round trips).
//   - MAJOR-2: every structure read uses the skip-check existing-application
//     paths; each scope is proven exactly once per transaction.
//   - MAJOR-3a: assembly and canonical.ValidateSnapshot run AFTER the
//     transaction commits, so the repeatable-read snapshot is held only for
//     the database reads, never for the O(K×L) validation pass.
//
// The revision vector carries the RELEVANT content revision for the declared
// scope: the environment content revision for a complete-environment export
// and the per-(environment, namespace) content revision for a namespace
// export. The exportStructureHash is computed over the exact ordered locale
// list and the namespace slugs sorted ASCII that the export declares — the
// complete application sets for an environment export, the selected namespace
// set for a namespace export — and canonical.ValidateSnapshot recomputes it
// from the declared export before the snapshot is returned, so a body that
// validates always carries a self-consistent vector. The returned snapshot is
// VALIDATED: callers may marshal it with canonical.MarshalValidatedSnapshot /
// canonical.WriteValidatedSnapshotNDJSON without re-validating (MAJOR-3b).
//
// Authorization is content.read at the declared scope, fail-closed
// (AUTH-003/AUTH-009): a namespace export authorizes at that namespace; a
// complete-environment export authorizes at whole-environment scope, which
// namespace-scoped grants never satisfy — an export is never silently
// narrowed. The HTTP layer applies the same scope through the direct gate
// before calling here; this check is the service-level defense in depth.
func (s *Service) ExportSnapshot(ctx context.Context, actor Actor, cmd ExportCommand) (canonical.Snapshot, error) {
	return s.readValidatedExportSnapshot(ctx, actor, cmd)
}

// readValidatedExportSnapshot is the shared consistent-read core of every
// export entry point (P3-002): it runs validation, application resolution,
// fail-closed authorization, the one repeatable-read transaction, post-commit
// assembly, and canonical.ValidateSnapshot, returning the VALIDATED snapshot.
// ExportSnapshot returns it in memory; ExportSnapshotFile (export_file.go)
// additionally materializes it to a bounded temporary file. Keeping the read
// in one helper means the disk-backed path can never drift from the
// in-memory path's atomicity, authorization, or validation semantics.
func (s *Service) readValidatedExportSnapshot(ctx context.Context, actor Actor, cmd ExportCommand) (canonical.Snapshot, error) {
	if err := validateExportCommand(actor, cmd); err != nil {
		return canonical.Snapshot{}, err
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return canonical.Snapshot{}, err
	}
	if err := s.authorize(ctx, actor, authz.ActionContentRead, application.ID, cmd.EnvironmentSlug, cmd.NamespaceSlug); err != nil {
		return canonical.Snapshot{}, err
	}

	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return canonical.Snapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()

	vector, err := s.readExportVectorTx(ctx, tx, application, cmd)
	if err != nil {
		return canonical.Snapshot{}, err
	}
	// The content filter matches the declared scope exactly: a
	// complete-environment export reads every namespace of the environment
	// (nil filter — foreign-key cascades guarantee content rows reference only
	// current namespaces, and an unfiltered read surfaces any corruption
	// through ValidateSnapshot rather than hiding it); a namespace export
	// filters to its one namespace.
	var namespaceFilter []string
	if cmd.NamespaceSlug != "" {
		namespaceFilter = []string{cmd.NamespaceSlug}
	}
	store := s.storeOn(tx)
	keys, err := store.ListSnapshotKeys(ctx, application.ID, cmd.EnvironmentSlug, namespaceFilter)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return canonical.Snapshot{}, newError(status, code, err)
	}
	values, err := store.ListSnapshotValues(ctx, application.ID, cmd.EnvironmentSlug, namespaceFilter)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return canonical.Snapshot{}, newError(status, code, err)
	}
	if err := tx.Commit(); err != nil {
		return canonical.Snapshot{}, newError(500, CodeInternalError, fmt.Errorf("commit export snapshot: %w", err))
	}

	// Assembly, the export-structure hash, and validation run AFTER the
	// commit (round-1 MAJOR-3a): pure computation on the consistently-read
	// rows, holding no database snapshot.
	snapshot, err := assembleExportSnapshot(application, cmd, vector, keys, values)
	if err != nil {
		return canonical.Snapshot{}, err
	}
	if err := canonical.ValidateSnapshot(snapshot); err != nil {
		return canonical.Snapshot{}, newError(500, CodeInternalError, fmt.Errorf("validate export snapshot: %w", err))
	}
	return snapshot, nil
}

// assembleExportSnapshot builds the validated-form canonical snapshot from a
// vector read and the set-based content reads. The domain reads return rows
// sorted by (namespace, key[, locale]) ascending ASCII, so grouping preserves
// the canonical order: namespaces in declared (ASCII-sorted) order, keys
// strictly sorted within each namespace. Every key carries every declared
// locale in its values/revisions maps: a missing value is Present=false with
// revision "0" (DOM-009 missing is distinct from a present empty string, and
// no fallback occurs), a present value carries its exact bytes and per-value
// version (DOM-011). Declared namespaces with zero keys are emitted with an
// empty keys array.
func assembleExportSnapshot(application domain.Application, cmd ExportCommand, vector exportVectorRead, keys []domain.TranslationKey, values []domain.TranslationValue) (canonical.Snapshot, error) {
	revisionVector, err := vector.revisionVector()
	if err != nil {
		return canonical.Snapshot{}, err
	}
	present := make(map[[3]string]domain.TranslationValue, len(values))
	for _, value := range values {
		present[[3]string{value.NamespaceSlug, value.Key, value.Locale}] = value
	}
	keysByNamespace := make(map[string][]domain.TranslationKey, len(vector.declaredNamespaces))
	for _, key := range keys {
		keysByNamespace[key.NamespaceSlug] = append(keysByNamespace[key.NamespaceSlug], key)
	}
	namespaces := make([]canonical.Namespace, 0, len(vector.declaredNamespaces))
	for _, slug := range vector.declaredNamespaces {
		namespace := canonical.Namespace{Slug: slug, Keys: []canonical.Key{}}
		for _, key := range keysByNamespace[slug] {
			exportKey := canonical.Key{
				Key:       key.Key,
				Values:    make(map[string]canonical.Value, len(vector.locales)),
				Revisions: make(map[string]string, len(vector.locales)),
			}
			for _, locale := range vector.locales {
				if value, ok := present[[3]string{slug, key.Key, locale}]; ok {
					exportKey.Values[locale] = canonical.Value{Text: value.Value, Present: true}
					exportKey.Revisions[locale] = strconv.FormatInt(value.Version, 10)
				} else {
					exportKey.Values[locale] = canonical.Value{Present: false}
					exportKey.Revisions[locale] = "0"
				}
			}
			namespace.Keys = append(namespace.Keys, exportKey)
		}
		namespaces = append(namespaces, namespace)
	}
	return canonical.Snapshot{
		Target:         canonical.Target{Application: application.Slug, Environment: cmd.EnvironmentSlug},
		Namespace:      vector.namespaceScope,
		RevisionVector: revisionVector,
		Locales:        vector.locales,
		Namespaces:     namespaces,
	}, nil
}
