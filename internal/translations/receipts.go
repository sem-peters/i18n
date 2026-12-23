package translations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/receipts"
)

// This file integrates the P4-003 opaque preview-receipt primitive
// (internal/receipts) with the P4-001 directional diff (Service.DiffEnvironments
// in diff.go). It owns the receipt binding construction from one
// EnvironmentDiff and the preview-receipt issuance service method. The HTTP
// wire rendering lives in internal/api/translationapi; the exact-replace
// apply endpoint that consumes these receipts is P4-007 scope.
//
// # Receipt binding from a diff (DFF-004, DOM-011)
//
// A diff preview receipt binds exactly the values DFF-004 requires:
//   - operation (diffPreview / previewCopy / previewExactReplace),
//   - source and target environments (exact-replace receipts have no
//     source — ADR-0016),
//   - the complete namespace/locale scope,
//   - the relevant content revisions (source and target environment content
//     revisions plus every relevant namespace content revision),
//   - the application structure revision (DOM-011),
//   - the change-set hash (P4-001 computeChangeSetHash),
//   - for exact-replace receipts additionally the canonical desired-payload
//     SHA-256 (DFF-007).
//
// The receipt's validity is the fixed 15 minutes of internal/receipts; the
// API-008 record retention (400 days default) never extends it.

// PreviewDiffCommand is one diff preview receipt request (P4-003, DFF-004):
// compute the directional diff and issue an opaque receipt binding the
// result. The caller later presents the receipt to a copy or exact-replace
// apply, which revalidates every binding inside its transaction.
type PreviewDiffCommand struct {
	ApplicationSlug       string
	SourceEnvironmentSlug string
	TargetEnvironmentSlug string
	// Operation is the receipt operation identity: OperationDiffPreview for
	// a plain diff review, or the preview operation of the flow the receipt
	// will authorize (previewCopy, previewExactReplace).
	Operation string
	// DesiredPayloadHash is the canonical desired-payload SHA-256 for
	// exact-replace preview receipts (DFF-007); empty for copy/diff
	// receipts, which never contain it (ADR-0016).
	DesiredPayloadHash string
}

// PreviewDiffResult is the service's answer to one PreviewDiffCommand: the
// complete one-snapshot diff (the same EnvironmentDiff the P4-002
// presentations render) plus the issued opaque receipt. The raw token is
// returned exactly once; a completed API-008 replay of the preview returns
// bounded metadata with receiptRedacted:true, never a reusable token
// (ADR-0016).
type PreviewDiffResult struct {
	Diff    EnvironmentDiff
	Receipt receipts.IssuedReceipt
}

// receiptBindingFromDiff constructs the receipt Binding for one
// EnvironmentDiff. The binding carries the ordered pair identity, the shared
// structure dimensions, both sides' revision vectors, and the change-set
// hash — exactly the DFF-004 binding set. Namespace content revisions are
// read by the caller inside the same snapshot transaction and supplied via
// namespaceRevisions.
func receiptBindingFromDiff(diff EnvironmentDiff, operation, desiredPayloadHash string, namespaceRevisions map[string]string) receipts.Binding {
	counts := receipts.ChangeCounts{
		CreatedKeys:    diff.Result.CreatedKeys,
		ModifiedKeys:   diff.Result.ModifiedKeys,
		DeletedKeys:    diff.Result.DeletedKeys,
		CreatedValues:  diff.Result.CreatedValues,
		ModifiedValues: diff.Result.ModifiedValues,
		DeletedValues:  diff.Result.DeletedValues,
		MissingValues:  diff.Result.MissingValues,
	}
	binding := receipts.Binding{
		Operation:                  operation,
		ApplicationSlug:            diff.Application,
		TargetEnvironment:          diff.TargetEnvironment,
		ScopeNamespaces:            append([]string(nil), diff.Namespaces...),
		ScopeLocales:               append([]string(nil), diff.Locales...),
		TargetContentRevision:      diff.TargetVector.ContentRevision,
		NamespaceContentRevisions:  namespaceRevisions,
		StructureRevision:          diff.TargetVector.StructureRevision,
		DesiredPayloadHash:         desiredPayloadHash,
		ChangeSetHash:              diff.ChangeSetHash,
		ChangeCounts:               counts,
	}
	if operation != receipts.OperationPreviewExactReplace && operation != receipts.OperationApplyExactReplace {
		binding.SourceEnvironment = diff.SourceEnvironment
		binding.SourceContentRevision = diff.SourceVector.ContentRevision
	}
	return binding
}

// namespaceContentRevisionsOn reads every application namespace's content
// revision for one environment inside the caller's transaction (DOM-011:
// "every relevant target namespace content revision" is bound into an
// exact-replace receipt, ADR-0016). It runs on the same snapshot handle as
// the diff read so the revisions describe one database state.
func namespaceContentRevisionsOn(ctx context.Context, s *Service, tx domain.DBTX, applicationID, environmentSlug string, namespaceSlugs []string) (map[string]string, error) {
	revisions := make(map[string]string, len(namespaceSlugs))
	for _, namespace := range namespaceSlugs {
		revision, err := domain.NamespaceContentRevisionOn(ctx, tx, s.rebind, applicationID, environmentSlug, namespace)
		if err != nil {
			return nil, fmt.Errorf("namespace content revision %s/%s: %w", environmentSlug, namespace, err)
		}
		revisions[namespace] = strconv.FormatInt(revision, 10)
	}
	return revisions, nil
}

// PreviewDiff computes the directional source → target diff of two distinct
// environments of one application (the identical one-snapshot read
// DiffEnvironments performs) and issues an opaque preview receipt binding
// the result (P4-003, DFF-004). Authorization is identical to
// DiffEnvironments: content.read at WHOLE-ENVIRONMENT scope on BOTH sides,
// fail-closed. The receipt record commits in its own transaction after the
// diff snapshot read commits; the raw token is returned exactly once.
func (s *Service) PreviewDiff(ctx context.Context, actor Actor, cmd PreviewDiffCommand) (PreviewDiffResult, error) {
	if s.receipts == nil {
		return PreviewDiffResult{}, newError(500, CodeInternalError, fmt.Errorf("receipts service is not configured"))
	}
	if cmd.Operation == "" {
		cmd.Operation = receipts.OperationDiffPreview
	}
	diff, err := s.DiffEnvironments(ctx, actor, DiffCommand{
		ApplicationSlug:       cmd.ApplicationSlug,
		SourceEnvironmentSlug: cmd.SourceEnvironmentSlug,
		TargetEnvironmentSlug: cmd.TargetEnvironmentSlug,
	})
	if err != nil {
		return PreviewDiffResult{}, err
	}
	application, err := s.resolveApplication(ctx, cmd.ApplicationSlug)
	if err != nil {
		return PreviewDiffResult{}, err
	}
	// Read the per-namespace content revisions for the target environment
	// inside one short read transaction so the receipt binds the same
	// snapshot the diff described.
	tx, err := s.beginExportTx(ctx)
	if err != nil {
		return PreviewDiffResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	namespaceRevisions, err := namespaceContentRevisionsOn(ctx, s, tx, application.ID, cmd.TargetEnvironmentSlug, diff.Namespaces)
	if err != nil {
		status, code, _ := classifyDomainError(err)
		return PreviewDiffResult{}, newError(status, code, err)
	}
	if err := tx.Commit(); err != nil {
		return PreviewDiffResult{}, newError(500, CodeInternalError, fmt.Errorf("commit namespace revisions read: %w", err))
	}
	binding := receiptBindingFromDiff(diff, cmd.Operation, cmd.DesiredPayloadHash, namespaceRevisions)
	issued, err := s.receipts.Issue(ctx, binding)
	if err != nil {
		var receiptErr *receipts.Error
		if errors.As(err, &receiptErr) {
			return PreviewDiffResult{}, newError(receiptErr.Status, receiptErr.Code, err)
		}
		return PreviewDiffResult{}, newError(500, CodeInternalError, fmt.Errorf("issue receipt: %w", err))
	}
	return PreviewDiffResult{Diff: diff, Receipt: issued}, nil
}

// ValidatePreviewReceipt revalidates one raw receipt token against the
// current state of the application it binds (P4-003, DFF-004). It is the
// service-level entry point a copy or exact-replace apply calls INSIDE its
// transaction after the API-008 completed-record lookup: a completed
// matching retry replays through the idempotency primitive before ever
// reaching this check, so a receipt's own commit or later expiry cannot make
// a valid retry look stale (ADR-0011 section 3 step 4).
//
// The caller supplies the current revision vector and hashes read inside
// its apply transaction; every mismatch is a 409 receipt_stale, an expired
// receipt is a 409 receipt_expired, and a malformed or unknown token is a
// 400 invalid_receipt. When tx is non-nil the receipt is marked consumed in
// the same transaction, so the consumption commits atomically with the
// apply's domain mutation.
func (s *Service) ValidatePreviewReceipt(ctx context.Context, tx *sql.Tx, token string, current receipts.Validation) (*receipts.Record, error) {
	if s.receipts == nil {
		return nil, newError(500, CodeInternalError, fmt.Errorf("receipts service is not configured"))
	}
	record, err := s.receipts.Validate(ctx, tx, token, current)
	if err != nil {
		var receiptErr *receipts.Error
		if errors.As(err, &receiptErr) {
			return nil, newError(receiptErr.Status, receiptErr.Code, err)
		}
		return nil, newError(500, CodeInternalError, fmt.Errorf("validate receipt: %w", err))
	}
	return record, nil
}
