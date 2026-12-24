package conformance

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sempeters/i18n/api/client"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
)

// cli_diff_copy_suite.go implements the P4-009 CLI diff/copy/replace
// verification (implementation plan P4-009, REQ CLT-003, CLT-004, DFF-004,
// API-008): the public client package (api/client) — the same code
// cmd/i18nctl drives — runs the receipt-bound preview family against the
// real production HTTP surface over real HTTP with real API-key credentials
// on both backend legs: the diff preview with paginated receipt-bound review
// inspection, the immediate-predecessor copy preview + apply with the
// post-apply P3-001 conditional snapshot refresh (200 then 304), the
// exact-replace preview + apply over a complete canonical desired-state
// payload, and the stale-409 fresh-preview recovery.
//
// The case names match the registered e2e policy for "cli_diff_copy"
// (scripts/build/summary/policy.go) exactly.

// CLIDiffCopySuite is the executable mapping for `make e2e
// SUITE=cli_diff_copy`.
func CLIDiffCopySuite() Suite {
	return Suite{
		Name: "cli_diff_copy",
		Cases: []Case{
			{Name: "diff_preview_and_paginated_review", Requirements: []string{"CLT-003", "CLT-004", "DFF-004"}, Run: cliDiffPreviewAndPaginatedReview},
			{Name: "copy_preview_apply_snapshot_refresh", Requirements: []string{"CLT-003", "DFF-004", "DFF-006", "API-008"}, Run: cliCopyPreviewApplySnapshotRefresh},
			{Name: "exact_replace_preview_apply", Requirements: []string{"CLT-003", "DFF-004", "DFF-007", "API-008"}, Run: cliExactReplacePreviewApply},
			{Name: "stale_409_fresh_preview_recovery", Requirements: []string{"CLT-003", "DFF-004", "API-008"}, Run: cliStale409FreshPreviewRecovery},
		},
	}
}

// cliReviewCaseEnv bundles one review case's fixture, client, and seeded
// application.
type cliReviewCaseEnv struct {
	fixture     *p4_009Fixture
	apiClient   *client.Client
	application domain.Application
	secret      string
}

// setupCLIReviewCase builds the P4-009 fixture over the leg database, mounts
// the production HTTP surface, and creates the "acme" application with the
// standard structure (locales en+de, namespaces app+admin, environments
// dev+prod — prod's immediate predecessor is dev) plus one API key holding
// every review scope.
func setupCLIReviewCase(t *testing.T, ctx *Context) *cliReviewCaseEnv {
	t.Helper()
	fixture := newP4_009Fixture(t, ctx)
	handler := fixture.api(t, ctx)
	application, secret := fixture.setupReviewApp(t, "acme")
	apiClient := newCLIClient(t, ctx, handler, secret)
	return &cliReviewCaseEnv{
		fixture:     fixture,
		apiClient:   apiClient,
		application: application,
		secret:      secret,
	}
}

// putValue seeds one translation value through the public client (real HTTP,
// real API-key credential, real API-008 primitive).
func (env *cliReviewCaseEnv) putValue(t *testing.T, ctx *Context, environment, namespace, key, locale, value string) {
	t.Helper()
	if _, _, err := env.apiClient.PutValue(context.Background(), env.application.Slug, environment, namespace, key, locale, value, client.PutValueOptions{IdempotencyKey: ctx.NextULID().String()}); err != nil {
		t.Fatalf("seed put %s/%s/%s/%s: %v", environment, namespace, key, locale, err)
	}
}

// getValue reads one translation value through the public client.
func (env *cliReviewCaseEnv) getValue(t *testing.T, environment, namespace, key, locale string) (value string, found bool) {
	t.Helper()
	resource, err := env.apiClient.GetValue(context.Background(), env.application.Slug, environment, namespace, key, locale)
	if err != nil {
		t.Fatalf("get %s/%s/%s/%s: %v", environment, namespace, key, locale, err)
	}
	if resource.Value == nil {
		return "", false
	}
	return *resource.Value, true
}

// basis reads the fresh review basis through the public client's structure
// environments read — the same read the CLI commands declare their preview
// basis from.
func (env *cliReviewCaseEnv) basis(t *testing.T, source, target string) (sourceRevision, targetRevision, structureRevision string) {
	t.Helper()
	environments, err := env.apiClient.ListEnvironments(context.Background(), env.application.Slug)
	if err != nil {
		t.Fatalf("ListEnvironments: %v", err)
	}
	sourceEnv := client.FindEnvironment(environments, source)
	targetEnv := client.FindEnvironment(environments, target)
	if sourceEnv == nil || targetEnv == nil {
		t.Fatalf("basis environments %q/%q not found in %+v", source, target, environments)
	}
	return sourceEnv.ContentRevision, targetEnv.ContentRevision, targetEnv.StructureRevision
}

// copyBasis reads the fresh copy basis: the target's revisions and its
// immediate predecessor's content revision.
func (env *cliReviewCaseEnv) copyBasis(t *testing.T, target string) (sourceRevision, targetRevision, structureRevision string) {
	t.Helper()
	environments, err := env.apiClient.ListEnvironments(context.Background(), env.application.Slug)
	if err != nil {
		t.Fatalf("ListEnvironments: %v", err)
	}
	targetEnv := client.FindEnvironment(environments, target)
	if targetEnv == nil {
		t.Fatalf("target environment %q not found", target)
	}
	predecessor := client.ImmediatePredecessor(environments, target)
	if predecessor == nil {
		t.Fatalf("target environment %q has no immediate predecessor", target)
	}
	return predecessor.ContentRevision, targetEnv.ContentRevision, targetEnv.StructureRevision
}

// cliDiffPreviewAndPaginatedReview proves CLT-003/CLT-004/DFF-004: the diff
// preview issues a receipt-bound review session over real HTTP, the
// receipt-bound review routes paginate the value details with the receipt
// unchanged (read-only checks), the key summaries and the full export load,
// and every document carries the stable registered shape (kind, summary
// counts, detail items, snapshot identity) — including the NDJSON framing of
// the collected details.
func cliDiffPreviewAndPaginatedReview(t *testing.T, ctx *Context) {
	env := setupCLIReviewCase(t, ctx)
	bg := context.Background()
	app := env.application.Slug
	// dev (source): created.key, shared.key (differs), span.key in en+de.
	// prod (target): deleted.key, shared.key (differs), span.key/en only.
	env.putValue(t, ctx, "dev", "app", "created.key", "en", "new")
	env.putValue(t, ctx, "dev", "app", "shared.key", "en", "source")
	env.putValue(t, ctx, "dev", "app", "span.key", "en", "span-en")
	env.putValue(t, ctx, "dev", "app", "span.key", "de", "span-de")
	env.putValue(t, ctx, "prod", "app", "deleted.key", "en", "old")
	env.putValue(t, ctx, "prod", "app", "shared.key", "en", "target")
	env.putValue(t, ctx, "prod", "app", "span.key", "en", "span-en")

	sourceRevision, targetRevision, structureRevision := env.basis(t, "dev", "prod")
	limit := 2
	preview, err := env.apiClient.PreviewDiff(bg, app, client.DiffPreviewRequest{
		SourceEnvironmentSlug: "dev",
		TargetEnvironmentSlug: "prod",
		SourceContentRevision: sourceRevision,
		TargetContentRevision: targetRevision,
		StructureRevision:     structureRevision,
	}, client.PreviewQuery{Limit: &limit}, client.PreviewOptions{IdempotencyKey: ctx.NextULID().String()})
	if err != nil {
		t.Fatalf("PreviewDiff: %v", err)
	}
	if preview.Replayed || preview.Document == nil {
		t.Fatalf("preview = %+v, want a first-execution document", preview)
	}
	document := preview.Document
	if document.Kind != "diff-preview" {
		t.Errorf("kind = %q, want diff-preview", document.Kind)
	}
	if !client.ValidReceiptToken(document.Receipt) {
		t.Errorf("receipt = %q, want the r1_ token grammar", document.Receipt)
	}
	if document.ValiditySeconds != 900 {
		t.Errorf("validitySeconds = %d, want 900", document.ValiditySeconds)
	}
	// The seeded delta at KEY level (the summary counts keys, not value
	// cells): created.key is a creation, deleted.key a deletion, shared.key
	// and span.key modifications (span.key exists on both sides but its de
	// cell differs) — four delta value cells across those four keys.
	if document.Summary.Creations != 1 || document.Summary.Deletions != 1 || document.Summary.Modifications != 2 {
		t.Errorf("summary = %+v, want creations 1 deletions 1 modifications 2", document.Summary)
	}
	if document.NextCursor == nil {
		t.Fatal("nextCursor is nil, want a continuation cursor (4 delta cells at page size 2)")
	}

	// Paginated review inspection: follow every value page with the receipt
	// unchanged, collecting the details.
	var collected []client.DiffDetail
	cursor := ""
	pages := 0
	for {
		pageQuery := client.ReviewQuery{Source: "dev", Target: "prod", Limit: &limit, Cursor: cursor, Paged: true}
		page, err := env.apiClient.ReviewDiffValues(bg, app, pageQuery, document.Receipt)
		if err != nil {
			t.Fatalf("ReviewDiffValues page %d: %v", pages, err)
		}
		pages++
		collected = append(collected, page.Items...)
		if page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		cursor = *page.NextCursor
	}
	if pages < 2 {
		t.Errorf("pages = %d, want at least 2 (paginated inspection)", pages)
	}
	// Reassemble by (namespaceSlug, translationKey): the four delta cells
	// form three key rows (span.key contributes one creation cell).
	byKey := map[string]int{}
	for _, detail := range collected {
		byKey[detail.NamespaceSlug+"/"+detail.TranslationKey] += len(detail.Values)
	}
	if byKey["app/created.key"] != 1 || byKey["app/deleted.key"] != 1 || byKey["app/shared.key"] != 1 || byKey["app/span.key"] != 1 {
		t.Errorf("reassembled cells = %v, want one delta cell per key", byKey)
	}

	// The key summaries load through the same receipt.
	keysPage, err := env.apiClient.ReviewDiffKeys(bg, app, client.ReviewQuery{Source: "dev", Target: "prod", Paged: true}, document.Receipt)
	if err != nil {
		t.Fatalf("ReviewDiffKeys: %v", err)
	}
	if keysPage.Kind != "diff-preview-key-page" || len(keysPage.Items) == 0 {
		t.Errorf("keys page = %+v, want key summaries", keysPage)
	}

	// The full export loads through the same receipt with the closed query
	// set (source/target only).
	exportDoc, err := env.apiClient.ReviewDiffExport(bg, app, client.ReviewQuery{Source: "dev", Target: "prod"}, document.Receipt)
	if err != nil {
		t.Fatalf("ReviewDiffExport: %v", err)
	}
	if exportDoc.Kind != "diff-preview-export" {
		t.Errorf("export kind = %q, want diff-preview-export", exportDoc.Kind)
	}
	if exportDoc.Summary.Creations != 1 || exportDoc.Summary.Deletions != 1 || exportDoc.Summary.Modifications != 2 {
		t.Errorf("export summary = %+v, want creations 1 deletions 1 modifications 2", exportDoc.Summary)
	}
	if len(exportDoc.Details) == 0 || len(exportDoc.Keys) == 0 {
		t.Errorf("export carries %d details / %d keys, want both populated", len(exportDoc.Details), len(exportDoc.Keys))
	}
	// The export's snapshot identity matches the preview's bound snapshot.
	if exportDoc.ChangeSetHash != document.ChangeSetHash {
		t.Errorf("export changeSetHash = %q, want the preview's %q (one snapshot identity)", exportDoc.ChangeSetHash, document.ChangeSetHash)
	}

	// The NDJSON framing of the collected details: one detail per line plus
	// exactly one cursor trailer (CLT-004 stable output).
	var ndjson strings.Builder
	if err := client.WriteDetailNDJSON(&ndjson, collected, nil); err != nil {
		t.Fatalf("WriteDetailNDJSON: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(ndjson.String()), "\n")
	if len(lines) != len(collected)+1 {
		t.Errorf("NDJSON lines = %d, want %d details + 1 trailer", len(lines), len(collected))
	}
}

// cliCopyPreviewApplySnapshotRefresh proves CLT-003/DFF-004/DFF-006/API-008:
// the copy preview of prod from its immediate predecessor dev issues a
// receipt-bound session, the apply carries the X-I18N-Receipt capability
// with a fresh ULID key and the copy-apply-v1 body from the preview output,
// the mirror lands exactly once, and the post-apply authorized snapshot
// refresh follows the P3-001 conditional GET semantics — 200 with the
// advanced revision, then 304 unchanged on an immediate second refresh.
func cliCopyPreviewApplySnapshotRefresh(t *testing.T, ctx *Context) {
	env := setupCLIReviewCase(t, ctx)
	bg := context.Background()
	app := env.application.Slug
	env.putValue(t, ctx, "dev", "app", "greeting", "en", "Hello")
	env.putValue(t, ctx, "dev", "app", "greeting", "de", "Hallo")
	env.putValue(t, ctx, "dev", "app", "farewell", "en", "Bye")
	env.putValue(t, ctx, "prod", "app", "greeting", "en", "Hi")

	// The held snapshot before the apply (its ETag drives the conditional
	// refresh afterwards).
	held, err := env.apiClient.ExportEnvironmentConditional(bg, app, "prod", client.ExportFormatCanonicalJSON, "")
	if err != nil {
		t.Fatalf("held export: %v", err)
	}
	if held.NotModified || held.Result == nil {
		t.Fatal("unconditional export answered 304, want a 200 snapshot")
	}

	sourceRevision, targetRevision, structureRevision := env.copyBasis(t, "prod")
	preview, err := env.apiClient.PreviewPreviousCopy(bg, app, "prod", client.CopyPreviewRequest{
		SourceContentRevision: sourceRevision,
		TargetContentRevision: targetRevision,
		StructureRevision:     structureRevision,
	}, client.PreviewQuery{}, client.PreviewOptions{IdempotencyKey: ctx.NextULID().String()})
	if err != nil {
		t.Fatalf("PreviewPreviousCopy: %v", err)
	}
	if preview.Replayed || preview.Document == nil {
		t.Fatalf("preview = %+v, want a first-execution document", preview)
	}
	document := preview.Document
	if document.Kind != "copy-preview" {
		t.Errorf("kind = %q, want copy-preview", document.Kind)
	}
	if document.SourceContentRevision == nil || *document.SourceContentRevision != sourceRevision {
		t.Errorf("sourceContentRevision = %v, want the predecessor's %q", document.SourceContentRevision, sourceRevision)
	}
	// The seeded copy delta at KEY level (the summary counts keys): farewell
	// is a creation (the key is missing in prod), greeting a modification
	// (present on both sides with different values) — three delta value
	// cells (farewell/en, greeting/de, greeting/en) across those two keys.
	if document.Summary.Creations != 1 || document.Summary.Modifications != 1 {
		t.Errorf("summary = %+v, want creations 1 modifications 1", document.Summary)
	}

	// The apply: the receipt capability + a fresh ULID key + the
	// copy-apply-v1 body assembled from the preview output.
	applyKey := ctx.NextULID().String()
	result, replayed, err := env.apiClient.ApplyPreviousCopy(bg, app, "prod", client.CopyApplyRequest{
		SourceContentRevision: *document.SourceContentRevision,
		TargetContentRevision: document.TargetContentRevision,
		StructureRevision:     document.StructureRevision,
		ChangeSetHash:         document.ChangeSetHash,
	}, client.ApplyOptions{Receipt: document.Receipt, IdempotencyKey: applyKey})
	if err != nil {
		t.Fatalf("ApplyPreviousCopy: %v", err)
	}
	if replayed {
		t.Error("first apply replayed = true, want false")
	}
	if _, ok := result.(*client.MutationResultEnvelope); !ok {
		t.Errorf("apply result type = %T, want *MutationResultEnvelope", result)
	}

	// H-4 execution counter: the apply appended EXACTLY ONE durable
	// environment-replaced event in the same transaction as the content
	// writes (RT-003, DFF-006).
	if count := env.fixture.countEnvironmentReplaced(t, app); count != 1 {
		t.Errorf("environment-replaced events after the copy apply = %d, want exactly 1", count)
	}

	// The mirror landed exactly once: prod now carries dev's values.
	if value, found := env.getValue(t, "prod", "app", "greeting", "en"); !found || value != "Hello" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello", value, found)
	}
	if value, found := env.getValue(t, "prod", "app", "greeting", "de"); !found || value != "Hallo" {
		t.Errorf("prod greeting/de = %q (found %t), want Hallo", value, found)
	}
	if value, found := env.getValue(t, "prod", "app", "farewell", "en"); !found || value != "Bye" {
		t.Errorf("prod farewell/en = %q (found %t), want Bye", value, found)
	}

	// The post-apply snapshot refresh with the HELD ETag: the apply advanced
	// the target content revision, so the conditional GET answers 200 with
	// the fresh snapshot.
	refreshed, err := env.apiClient.ExportEnvironmentConditional(bg, app, "prod", client.ExportFormatCanonicalJSON, held.Result.ETag)
	if err != nil {
		t.Fatalf("conditional refresh: %v", err)
	}
	if refreshed.NotModified || refreshed.Result == nil {
		t.Fatal("post-apply refresh answered 304, want 200 (the apply advanced the revision)")
	}
	if refreshed.Result.ContentRevision == held.Result.ContentRevision {
		t.Errorf("refreshed contentRevision = %q, want it advanced past the held %q", refreshed.Result.ContentRevision, held.Result.ContentRevision)
	}
	// An immediate second refresh with the NEW ETag answers 304 unchanged.
	unchanged, err := env.apiClient.ExportEnvironmentConditional(bg, app, "prod", client.ExportFormatCanonicalJSON, refreshed.Result.ETag)
	if err != nil {
		t.Fatalf("second conditional refresh: %v", err)
	}
	if !unchanged.NotModified {
		t.Error("second refresh answered 200, want 304 (the snapshot is unchanged)")
	}
}

// cliExactReplacePreviewApply proves CLT-003/DFF-004/DFF-007/API-008: the
// exact-replace preview diffs a complete canonical desired-state payload
// against the current target and issues a receipt binding the payload hash,
// and the apply sends the EXACT same bytes with the receipt and a fresh ULID
// key, leaving the target exactly equal to the desired state (omitted key
// deleted, modified value updated, created key present).
func cliExactReplacePreviewApply(t *testing.T, ctx *Context) {
	env := setupCLIReviewCase(t, ctx)
	bg := context.Background()
	app := env.application.Slug
	env.putValue(t, ctx, "prod", "app", "greeting", "en", "Hello")
	env.putValue(t, ctx, "prod", "app", "greeting", "de", "Hallo")
	env.putValue(t, ctx, "prod", "app", "old.key", "en", "obsolete")

	// The complete canonical desired state of prod: greeting modified,
	// old.key omitted (deleted), new.key created — every application
	// namespace present, every key carrying every application locale.
	_, targetRevision, structureRevision := env.basis(t, "dev", "prod")
	desired := canonical.Object{
		"schemaVersion":             canonical.Number("1"),
		"kind":                      "desired-state",
		"target":                    canonical.Object{"application": app, "environment": "prod"},
		"expectedContentRevision":   targetRevision,
		"expectedStructureRevision": structureRevision,
		"locales":                   []any{"en", "de"},
		"namespaces": []any{
			canonical.Object{"slug": "admin", "keys": []any{}},
			canonical.Object{"slug": "app", "keys": []any{
				canonical.Object{"key": "greeting", "values": canonical.Object{"en": "Hello World", "de": "Hallo"}},
				canonical.Object{"key": "new.key", "values": canonical.Object{"en": "brand new", "de": nil}},
			}},
		},
	}
	payload, err := canonical.Marshal(desired)
	if err != nil {
		t.Fatalf("marshal desired payload: %v", err)
	}

	preview, err := env.apiClient.PreviewExactReplace(bg, app, "prod", payload, client.CanonicalJSONMediaType, client.PreviewQuery{}, client.PreviewOptions{IdempotencyKey: ctx.NextULID().String()})
	if err != nil {
		t.Fatalf("PreviewExactReplace: %v", err)
	}
	if preview.Replayed || preview.Document == nil {
		t.Fatalf("preview = %+v, want a first-execution document", preview)
	}
	document := preview.Document
	if document.Kind != "exact-replace-preview" {
		t.Errorf("kind = %q, want exact-replace-preview", document.Kind)
	}
	if document.SourceContentRevision != nil {
		t.Errorf("sourceContentRevision = %v, want nil (exact replace has no source)", *document.SourceContentRevision)
	}
	if document.DesiredPayloadHash == "" {
		t.Error("desiredPayloadHash is empty, want the bound payload hash")
	}
	// The desired→current delta: greeting/en modification, new.key/en
	// creation, old.key/en deletion.
	if document.Summary.Modifications != 1 || document.Summary.Creations != 1 || document.Summary.Deletions != 1 {
		t.Errorf("summary = %+v, want modifications 1 creations 1 deletions 1", document.Summary)
	}

	// The apply sends the EXACT same bytes with the receipt and a fresh key.
	result, replayed, err := env.apiClient.ApplyExactReplace(bg, app, "prod", payload, client.CanonicalJSONMediaType, client.ApplyOptions{
		Receipt:        document.Receipt,
		IdempotencyKey: ctx.NextULID().String(),
	})
	if err != nil {
		t.Fatalf("ApplyExactReplace: %v", err)
	}
	if replayed {
		t.Error("first apply replayed = true, want false")
	}
	if _, ok := result.(*client.MutationResultEnvelope); !ok {
		t.Errorf("apply result type = %T, want *MutationResultEnvelope", result)
	}

	// H-4 execution counter: the exact-replace apply appended EXACTLY ONE
	// durable environment-replaced event (the same P4-006 event policy the
	// copy apply uses — ADR-0056 §8).
	if count := env.fixture.countEnvironmentReplaced(t, app); count != 1 {
		t.Errorf("environment-replaced events after the exact-replace apply = %d, want exactly 1", count)
	}

	// The target now equals the desired state exactly.
	if value, found := env.getValue(t, "prod", "app", "greeting", "en"); !found || value != "Hello World" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello World", value, found)
	}
	if _, found := env.getValue(t, "prod", "app", "old.key", "en"); found {
		t.Error("prod old.key/en still present — the omitted key must be deleted")
	}
	if value, found := env.getValue(t, "prod", "app", "new.key", "en"); !found || value != "brand new" {
		t.Errorf("prod new.key/en = %q (found %t), want brand new", value, found)
	}
	// The all-null locale cell stays present with a missing value (DFF-007:
	// an all-null key remains present, distinct from an omitted key).
	resource, err := env.apiClient.GetKey(bg, app, "prod", "app", "new.key")
	if err != nil {
		t.Fatalf("GetKey new.key: %v", err)
	}
	if !resource.Present {
		t.Error("new.key presence = false, want present (the all-null de cell keeps the key present)")
	}
}

// cliStale409FreshPreviewRecovery proves CLT-003/DFF-004/API-008: a
// concurrent write commits against prod between the copy preview and the
// apply, so the apply is rejected 409 (the receipt's bound target revision
// moved); a fresh preview re-declares the current basis and its apply then
// lands exactly once.
func cliStale409FreshPreviewRecovery(t *testing.T, ctx *Context) {
	env := setupCLIReviewCase(t, ctx)
	bg := context.Background()
	app := env.application.Slug
	env.putValue(t, ctx, "dev", "app", "greeting", "en", "Hello")

	sourceRevision, targetRevision, structureRevision := env.copyBasis(t, "prod")
	preview, err := env.apiClient.PreviewPreviousCopy(bg, app, "prod", client.CopyPreviewRequest{
		SourceContentRevision: sourceRevision,
		TargetContentRevision: targetRevision,
		StructureRevision:     structureRevision,
	}, client.PreviewQuery{}, client.PreviewOptions{IdempotencyKey: ctx.NextULID().String()})
	if err != nil {
		t.Fatalf("PreviewPreviousCopy: %v", err)
	}
	document := preview.Document
	if document == nil {
		t.Fatal("preview returned no document")
	}

	// A concurrent writer commits against prod while the review session
	// holds its bound target revision — the apply must then 409.
	env.putValue(t, ctx, "prod", "app", "concurrent.key", "en", "concurrent")

	_, _, err = env.apiClient.ApplyPreviousCopy(bg, app, "prod", client.CopyApplyRequest{
		SourceContentRevision: *document.SourceContentRevision,
		TargetContentRevision: document.TargetContentRevision,
		StructureRevision:     document.StructureRevision,
		ChangeSetHash:         document.ChangeSetHash,
	}, client.ApplyOptions{Receipt: document.Receipt, IdempotencyKey: ctx.NextULID().String()})
	var clientErr *client.Error
	if !errors.As(err, &clientErr) {
		t.Fatalf("stale apply err = %v, want a classified *client.Error", err)
	}
	if clientErr.Status != 409 {
		t.Errorf("stale apply status = %d, want 409", clientErr.Status)
	}
	if clientErr.ExitCode() != client.ExitConflict {
		t.Errorf("stale apply exit code = %d, want %d", clientErr.ExitCode(), client.ExitConflict)
	}

	// The recovery is a FRESH preview: a new basis read declares the
	// current revisions, a new receipt is issued, and its apply lands.
	freshSource, freshTarget, freshStructure := env.copyBasis(t, "prod")
	fresh, err := env.apiClient.PreviewPreviousCopy(bg, app, "prod", client.CopyPreviewRequest{
		SourceContentRevision: freshSource,
		TargetContentRevision: freshTarget,
		StructureRevision:     freshStructure,
	}, client.PreviewQuery{}, client.PreviewOptions{IdempotencyKey: ctx.NextULID().String()})
	if err != nil {
		t.Fatalf("fresh PreviewPreviousCopy: %v", err)
	}
	if fresh.Document == nil {
		t.Fatal("fresh preview returned no document")
	}
	if fresh.Document.Receipt == document.Receipt {
		t.Error("the fresh preview re-issued the same receipt, want a new capability")
	}
	_, _, err = env.apiClient.ApplyPreviousCopy(bg, app, "prod", client.CopyApplyRequest{
		SourceContentRevision: *fresh.Document.SourceContentRevision,
		TargetContentRevision: fresh.Document.TargetContentRevision,
		StructureRevision:     fresh.Document.StructureRevision,
		ChangeSetHash:         fresh.Document.ChangeSetHash,
	}, client.ApplyOptions{Receipt: fresh.Document.Receipt, IdempotencyKey: ctx.NextULID().String()})
	if err != nil {
		t.Fatalf("fresh apply: %v", err)
	}
	// The fresh apply landed exactly once: prod mirrors dev's greeting.
	if value, found := env.getValue(t, "prod", "app", "greeting", "en"); !found || value != "Hello" {
		t.Errorf("prod greeting/en = %q (found %t), want Hello", value, found)
	}
}
