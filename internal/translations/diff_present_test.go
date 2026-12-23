package translations

import (
	"context"
	"encoding/base64"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/authz"
	"github.com/sempeters/i18n/internal/canonical"
	"github.com/sempeters/i18n/internal/domain"
	"github.com/sempeters/i18n/internal/receipts"
	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file adds the `make test` regression net for the P4-002 diff
// presentation layer (DFF-002, API-001): the service-level summary, paged
// value details, paged key summaries, and full export over the real stack
// on SQLite always and PostgreSQL when I18N_CONFORMANCE_POSTGRES_DSN is set
// (the same dual-backend discipline as the rest of this package), plus the
// pure cursor-codec and limit-validation units. The comprehensive
// dual-backend HTTP acceptance evidence lives in the conformance suite
// (`make conformance SUITE=diff_presentations`).

// seedPresentDiff writes a known taxonomy into dev and prod through the
// P2-006 store: one created key with two values, one deleted key with one
// value, one shared key with a modification and a creation, one unchanged
// key, and the missing-versus-empty pair.
func seedPresentDiff(t *testing.T, fixture *testFixture, applicationID string) {
	t.Helper()
	bg := context.Background()
	seedValue := func(env, ns, key, locale, value string) {
		t.Helper()
		if _, err := fixture.store.PutValue(bg, applicationID, env, ns, key, locale, value); err != nil {
			t.Fatalf("seed %s/%s/%s/%s: %v", env, ns, key, locale, err)
		}
	}
	seedKey := func(env, ns, key string) {
		t.Helper()
		if _, _, err := fixture.store.PutKey(bg, applicationID, env, ns, key); err != nil {
			t.Fatalf("seed key %s/%s/%s: %v", env, ns, key, err)
		}
	}
	seedValue("dev", "app", "created", "en", "new")
	seedValue("dev", "app", "created", "de", "neu")
	seedValue("prod", "app", "deleted", "en", "old")
	seedValue("dev", "app", "shared", "en", "source")
	seedValue("prod", "app", "shared", "en", "target")
	seedValue("dev", "app", "shared", "de", "quelle")
	seedValue("prod", "app", "shared", "de", "quelle")
	seedValue("dev", "app", "same", "en", "equal")
	seedValue("prod", "app", "same", "en", "equal")
	seedValue("dev", "app", "empty-miss", "en", "")
	seedKey("dev", "app", "empty-miss")
	seedKey("prod", "app", "empty-miss")
	seedValue("prod", "app", "miss-empty", "en", "")
	seedKey("dev", "app", "miss-empty")
	seedKey("prod", "app", "miss-empty")
}

// collectValuePages walks the complete DiffValues pagination session with
// the given page size and returns every detail in order plus the snapshot
// identity every page carried.
func collectValuePages(t *testing.T, service *Service, actor Actor, cmd DiffCommand, limit int) ([]domain.DiffValueDetail, DiffValuePage) {
	t.Helper()
	bg := context.Background()
	var all []domain.DiffValueDetail
	var first DiffValuePage
	cursor := ""
	for {
		page, err := service.DiffValues(bg, actor, cmd, cursor, limit)
		if err != nil {
			t.Fatalf("DiffValues(cursor=%q): %v", cursor, err)
		}
		if first.Values == nil && cursor == "" {
			first = page
		}
		if page.SourceVector != first.SourceVector || page.TargetVector != first.TargetVector ||
			page.ChangeSetHash != first.ChangeSetHash {
			t.Fatalf("page snapshot identity changed mid-session: %+v vs %+v", page, first)
		}
		if len(page.Values) > limit {
			t.Fatalf("page carries %d details, limit %d", len(page.Values), limit)
		}
		all = append(all, page.Values...)
		if page.NextCursor == "" {
			return all, first
		}
		cursor = page.NextCursor
	}
}

// collectKeyPages walks the complete DiffKeys pagination session.
func collectKeyPages(t *testing.T, service *Service, actor Actor, cmd DiffCommand, limit int) ([]domain.DiffKeySummary, DiffKeyPage) {
	t.Helper()
	bg := context.Background()
	var all []domain.DiffKeySummary
	var first DiffKeyPage
	cursor := ""
	for {
		page, err := service.DiffKeys(bg, actor, cmd, cursor, limit)
		if err != nil {
			t.Fatalf("DiffKeys(cursor=%q): %v", cursor, err)
		}
		if first.Keys == nil && cursor == "" {
			first = page
		}
		if page.SourceVector != first.SourceVector || page.TargetVector != first.TargetVector ||
			page.ChangeSetHash != first.ChangeSetHash {
			t.Fatalf("page snapshot identity changed mid-session: %+v vs %+v", page, first)
		}
		all = append(all, page.Keys...)
		if page.NextCursor == "" {
			return all, first
		}
		cursor = page.NextCursor
	}
}

// TestDiffPresentationsEndToEnd exercises the four P4-002 presentations
// over the real stack on both backends: the summary counts, the complete
// deterministic value and key pagination sessions, and the full export all
// derive from one snapshot and agree with the P4-001 DiffEnvironments
// computation.
func TestDiffPresentationsEndToEnd(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedPresentDiff(t, fixture, application.ID)
			cmd := DiffCommand{ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod"}

			reference, err := fixture.service.DiffEnvironments(bg, actor, cmd)
			if err != nil {
				t.Fatalf("DiffEnvironments: %v", err)
			}

			// Summary: counts and identity match the reference diff exactly.
			summary, err := fixture.service.DiffSummary(bg, actor, cmd)
			if err != nil {
				t.Fatalf("DiffSummary: %v", err)
			}
			if summary.CreatedKeys != reference.Result.CreatedKeys ||
				summary.ModifiedKeys != reference.Result.ModifiedKeys ||
				summary.DeletedKeys != reference.Result.DeletedKeys ||
				summary.UnchangedKeys != reference.Result.UnchangedKeys ||
				summary.CreatedValues != reference.Result.CreatedValues ||
				summary.ModifiedValues != reference.Result.ModifiedValues ||
				summary.DeletedValues != reference.Result.DeletedValues ||
				summary.MissingValues != reference.Result.MissingValues ||
				summary.UnchangedValues != reference.Result.UnchangedValues {
				t.Errorf("summary counts = %+v, want %+v", summary, reference.Result)
			}
			if summary.SourceVector != reference.SourceVector || summary.TargetVector != reference.TargetVector ||
				summary.ChangeSetHash != reference.ChangeSetHash {
				t.Errorf("summary snapshot identity differs from the reference diff")
			}
			if !reflect.DeepEqual(summary.Locales, reference.Locales) || !reflect.DeepEqual(summary.Namespaces, reference.Namespaces) {
				t.Errorf("summary dimensions = %v/%v, want %v/%v", summary.Locales, summary.Namespaces, reference.Locales, reference.Namespaces)
			}

			// Values: a limit-2 session yields every detail exactly once, in
			// the reference order, under one snapshot identity — and a
			// repeated session is byte-identical (deterministic cursors).
			values, firstPage := collectValuePages(t, fixture.service, actor, cmd, 2)
			if !reflect.DeepEqual(values, reference.Result.Values) {
				t.Errorf("paginated values mismatch:\n got: %v\nwant: %v", values, reference.Result.Values)
			}
			if firstPage.SourceVector != reference.SourceVector || firstPage.ChangeSetHash != reference.ChangeSetHash {
				t.Errorf("value page snapshot identity differs from the reference diff")
			}
			again, _ := collectValuePages(t, fixture.service, actor, cmd, 2)
			if !reflect.DeepEqual(again, values) {
				t.Errorf("repeated pagination differs:\n first: %v\nagain: %v", values, again)
			}
			// A single large page returns everything with no cursor.
			onePage, err := fixture.service.DiffValues(bg, actor, cmd, "", MaxDiffPageSize)
			if err != nil {
				t.Fatalf("DiffValues(unpaged): %v", err)
			}
			if onePage.NextCursor != "" || !reflect.DeepEqual(onePage.Values, reference.Result.Values) {
				t.Errorf("unpaged values = %d details cursor %q, want %d details no cursor",
					len(onePage.Values), onePage.NextCursor, len(reference.Result.Values))
			}

			// Keys: same guarantees for the key summaries.
			keys, firstKeyPage := collectKeyPages(t, fixture.service, actor, cmd, 3)
			if !reflect.DeepEqual(keys, reference.Result.Keys) {
				t.Errorf("paginated keys mismatch:\n got: %v\nwant: %v", keys, reference.Result.Keys)
			}
			if firstKeyPage.ChangeSetHash != reference.ChangeSetHash {
				t.Errorf("key page change-set hash differs from the reference diff")
			}

			// Export: the complete document equals the reference diff.
			export, err := fixture.service.DiffExport(bg, actor, cmd)
			if err != nil {
				t.Fatalf("DiffExport: %v", err)
			}
			if !reflect.DeepEqual(export.Diff, reference) {
				t.Errorf("export mismatch:\n got: %+v\nwant: %+v", export.Diff, reference)
			}

			// All four presentations share one snapshot revision.
			if summary.ChangeSetHash != firstPage.ChangeSetHash || firstPage.ChangeSetHash != firstKeyPage.ChangeSetHash ||
				firstKeyPage.ChangeSetHash != export.Diff.ChangeSetHash {
				t.Errorf("presentations do not share one change-set hash: %q %q %q %q",
					summary.ChangeSetHash, firstPage.ChangeSetHash, firstKeyPage.ChangeSetHash, export.Diff.ChangeSetHash)
			}
		})
	}
}

// TestDiffPresentationsEmptyDiff proves the four presentations of two
// never-written environments: zero counts, empty pages with no cursor, and
// an empty export under content revision "0" on both sides.
func TestDiffPresentationsEmptyDiff(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			cmd := DiffCommand{ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod"}

			summary, err := fixture.service.DiffSummary(bg, actor, cmd)
			if err != nil {
				t.Fatalf("DiffSummary: %v", err)
			}
			if summary.CreatedKeys != 0 || summary.ModifiedKeys != 0 || summary.DeletedKeys != 0 ||
				summary.UnchangedKeys != 0 || summary.CreatedValues != 0 || summary.ModifiedValues != 0 ||
				summary.DeletedValues != 0 || summary.MissingValues != 0 || summary.UnchangedValues != 0 {
				t.Errorf("empty summary counts = %+v, want all zero", summary)
			}
			if summary.SourceVector.ContentRevision != "0" || summary.TargetVector.ContentRevision != "0" {
				t.Errorf("empty content revisions = %q/%q, want 0/0",
					summary.SourceVector.ContentRevision, summary.TargetVector.ContentRevision)
			}
			values, err := fixture.service.DiffValues(bg, actor, cmd, "", 0)
			if err != nil {
				t.Fatalf("DiffValues: %v", err)
			}
			if len(values.Values) != 0 || values.NextCursor != "" {
				t.Errorf("empty values page = %v cursor %q", values.Values, values.NextCursor)
			}
			keys, err := fixture.service.DiffKeys(bg, actor, cmd, "", 0)
			if err != nil {
				t.Fatalf("DiffKeys: %v", err)
			}
			if len(keys.Keys) != 0 || keys.NextCursor != "" {
				t.Errorf("empty keys page = %v cursor %q", keys.Keys, keys.NextCursor)
			}
			export, err := fixture.service.DiffExport(bg, actor, cmd)
			if err != nil {
				t.Fatalf("DiffExport: %v", err)
			}
			if len(export.Diff.Result.Values) != 0 || len(export.Diff.Result.Keys) != 0 {
				t.Errorf("empty export carries %v / %v", export.Diff.Result.Values, export.Diff.Result.Keys)
			}
		})
	}
}

// TestDiffCursorRejectsChangedSnapshot proves the one-snapshot guarantee
// across requests on both backends: a cursor issued from one state is
// rejected 409 diff_snapshot_changed after ANY bound state change — a
// content write that changes the taxonomy, and a write pair that restores
// the original taxonomy while advancing the content revision (proving the
// revision vectors are bound alongside the change-set hash, not the hash
// alone). A fresh first page succeeds against the new state.
func TestDiffCursorRejectsChangedSnapshot(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedPresentDiff(t, fixture, application.ID)
			cmd := DiffCommand{ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod"}

			first, err := fixture.service.DiffValues(bg, actor, cmd, "", 2)
			if err != nil {
				t.Fatalf("DiffValues(first): %v", err)
			}
			if first.NextCursor == "" {
				t.Fatal("first page carried no cursor; seed produced too few details")
			}
			staleCursor := first.NextCursor

			// A content write that changes the taxonomy invalidates the
			// cursor.
			if _, err := fixture.store.PutValue(bg, application.ID, "dev", "app", "created", "en", "newer"); err != nil {
				t.Fatalf("write: %v", err)
			}
			_, err = fixture.service.DiffValues(bg, actor, cmd, staleCursor, 2)
			requireServiceError(t, err, 409, CodeDiffSnapshotChanged)

			// A fresh first page succeeds against the new state.
			if _, err := fixture.service.DiffValues(bg, actor, cmd, "", 2); err != nil {
				t.Fatalf("DiffValues(fresh): %v", err)
			}

			// A write pair that restores the original taxonomy still
			// invalidates: the content revision advanced, and the vectors
			// are bound alongside the change-set hash.
			before, err := fixture.service.DiffEnvironments(bg, actor, cmd)
			if err != nil {
				t.Fatalf("DiffEnvironments: %v", err)
			}
			page, err := fixture.service.DiffValues(bg, actor, cmd, "", 2)
			if err != nil {
				t.Fatalf("DiffValues: %v", err)
			}
			if _, err := fixture.store.PutValue(bg, application.ID, "dev", "app", "created", "en", "flip"); err != nil {
				t.Fatalf("write 1: %v", err)
			}
			if _, err := fixture.store.PutValue(bg, application.ID, "dev", "app", "created", "en", "newer"); err != nil {
				t.Fatalf("write 2: %v", err)
			}
			after, err := fixture.service.DiffEnvironments(bg, actor, cmd)
			if err != nil {
				t.Fatalf("DiffEnvironments(after): %v", err)
			}
			if after.ChangeSetHash != before.ChangeSetHash {
				t.Fatalf("test setup error: taxonomy hash changed (%q vs %q); the write pair must restore it",
					after.ChangeSetHash, before.ChangeSetHash)
			}
			if after.SourceVector == before.SourceVector {
				t.Fatal("test setup error: source vector did not advance")
			}
			_, err = fixture.service.DiffValues(bg, actor, cmd, page.NextCursor, 2)
			requireServiceError(t, err, 409, CodeDiffSnapshotChanged)

			// The same binding applies to the key pages.
			keyPage, err := fixture.service.DiffKeys(bg, actor, cmd, "", 2)
			if err != nil {
				t.Fatalf("DiffKeys: %v", err)
			}
			if keyPage.NextCursor == "" {
				t.Fatal("key page carried no cursor; seed produced too few keys")
			}
			if _, err := fixture.store.PutValue(bg, application.ID, "prod", "app", "deleted", "en", "older"); err != nil {
				t.Fatalf("write: %v", err)
			}
			_, err = fixture.service.DiffKeys(bg, actor, cmd, keyPage.NextCursor, 2)
			requireServiceError(t, err, 409, CodeDiffSnapshotChanged)
		})
	}
}

// requireServiceError asserts the exact service error status and code.
func requireServiceError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var serviceErr *Error
	if !errors.As(err, &serviceErr) {
		t.Fatalf("error = %v (%T), want *Error status %d code %q", err, err, status, code)
	}
	if serviceErr.Status != status || serviceErr.Code != code {
		t.Fatalf("error = status %d code %q, want status %d code %q (err %v)",
			serviceErr.Status, serviceErr.Code, status, code, err)
	}
}

// TestDiffCursorQueryBinding proves the cursor's query-identity binding: a
// cursor presented against a different presentation kind, application,
// source, or target is a 400 invalid_argument, and a malformed cursor is
// rejected the same way — all grant-independently, before any
// authorization.
func TestDiffCursorQueryBinding(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedPresentDiff(t, fixture, application.ID)
			cmd := DiffCommand{ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod"}

			page, err := fixture.service.DiffValues(bg, actor, cmd, "", 2)
			if err != nil {
				t.Fatalf("DiffValues: %v", err)
			}
			cursor := page.NextCursor
			if cursor == "" {
				t.Fatal("no cursor issued")
			}

			// Kind mismatch: a values cursor on the keys presentation.
			_, err = fixture.service.DiffKeys(bg, actor, cmd, cursor, 2)
			requireServiceError(t, err, 400, CodeInvalidArgument)
			// Source/target swap.
			reverse := DiffCommand{ApplicationSlug: application.Slug, SourceEnvironmentSlug: "prod", TargetEnvironmentSlug: "dev"}
			_, err = fixture.service.DiffValues(bg, actor, reverse, cursor, 2)
			requireServiceError(t, err, 400, CodeInvalidArgument)
			// Application mismatch.
			otherCmd := DiffCommand{ApplicationSlug: "other", SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod"}
			_, err = fixture.service.DiffValues(bg, actor, otherCmd, cursor, 2)
			requireServiceError(t, err, 400, CodeInvalidArgument)
			// Malformed tokens.
			_, err = fixture.service.DiffValues(bg, actor, cmd, "!!!not-base64!!!", 2)
			requireServiceError(t, err, 400, CodeInvalidArgument)
			_, err = fixture.service.DiffValues(bg, actor, cmd, "aGVsbG8", 2) // valid base64, not a cursor
			requireServiceError(t, err, 400, CodeInvalidArgument)

			// Grant-independent ordering: a caller with no grants receives
			// the same 400 for a malformed cursor, never a 403 that would
			// leak which validation rule fired.
			stranger, err := fixture.users.Create(bg, "stranger@example.com", "Stranger", "x")
			if err != nil {
				t.Fatalf("create stranger: %v", err)
			}
			strangerActor := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: stranger.ID}}
			_, err = fixture.service.DiffValues(bg, strangerActor, cmd, "!!!not-base64!!!", 2)
			requireServiceError(t, err, 400, CodeInvalidArgument)
			// ...while a well-formed cursor from a real session reaches the
			// authorization gate and is denied 403.
			_, err = fixture.service.DiffValues(bg, strangerActor, cmd, cursor, 2)
			requireServiceError(t, err, 403, CodePermissionDenied)
		})
	}
}

// TestDiffPageLimitValidation proves the page-size contract: 0 selects the
// default, a negative or over-max limit is a 400, and the default page size
// is applied.
func TestDiffPageLimitValidation(t *testing.T) {
	for _, backend := range []contract.Backend{contract.BackendSQLite, contract.BackendPostgreSQL} {
		t.Run(backend.String(), func(t *testing.T) {
			handle := openTestDB(t, backend)
			fixture := newTestFixture(t, handle)
			bg := context.Background()
			application, _, actor := fixture.setup(t)
			seedPresentDiff(t, fixture, application.ID)
			cmd := DiffCommand{ApplicationSlug: application.Slug, SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod"}

			_, err := fixture.service.DiffValues(bg, actor, cmd, "", -1)
			requireServiceError(t, err, 400, CodeInvalidArgument)
			_, err = fixture.service.DiffValues(bg, actor, cmd, "", MaxDiffPageSize+1)
			requireServiceError(t, err, 400, CodeInvalidArgument)
			_, err = fixture.service.DiffKeys(bg, actor, cmd, "", -5)
			requireServiceError(t, err, 400, CodeInvalidArgument)

			// Limit validation is grant-independent: a stranger gets the
			// same 400.
			stranger, err := fixture.users.Create(bg, "stranger2@example.com", "Stranger", "x")
			if err != nil {
				t.Fatalf("create stranger: %v", err)
			}
			strangerActor := Actor{Subject: authz.Subject{Kind: authz.SubjectUser, ID: stranger.ID}}
			_, err = fixture.service.DiffValues(bg, strangerActor, cmd, "", -1)
			requireServiceError(t, err, 400, CodeInvalidArgument)

			// The default page size applies when limit is 0.
			page, err := fixture.service.DiffValues(bg, actor, cmd, "", 0)
			if err != nil {
				t.Fatalf("DiffValues(default limit): %v", err)
			}
			if len(page.Values) > DefaultDiffPageSize {
				t.Errorf("default page carries %d details, max %d", len(page.Values), DefaultDiffPageSize)
			}
		})
	}
}

// TestDiffCursorCodecUnits covers the pure cursor codec round-trip and
// validation without a database.
func TestDiffCursorCodecUnits(t *testing.T) {
	cmd := DiffCommand{ApplicationSlug: "acme", SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod"}
	original := diffCursor{
		Kind: DiffKindValues, Application: "acme", Source: "dev", Target: "prod",
		Snapshot: "0123456789abcdef", Namespace: "app", Key: "k", Locale: "en",
	}
	encoded, err := encodeDiffCursor(original)
	if err != nil {
		t.Fatalf("encodeDiffCursor: %v", err)
	}
	decoded, err := decodeDiffCursor(encoded)
	if err != nil {
		t.Fatalf("decodeDiffCursor: %v", err)
	}
	if decoded != original {
		t.Errorf("round trip = %+v, want %+v", decoded, original)
	}
	if err := ValidateDiffCursor(encoded, DiffKindValues, cmd, ""); err != nil {
		t.Errorf("ValidateDiffCursor(matching): %v", err)
	}
	if err := ValidateDiffCursor("", DiffKindValues, cmd, ""); err != nil {
		t.Errorf("ValidateDiffCursor(empty): %v", err)
	}
	if err := ValidateDiffCursor(encoded, DiffKindKeys, cmd, ""); err == nil {
		t.Error("ValidateDiffCursor(kind mismatch) succeeded, want 400")
	}
	otherCmd := DiffCommand{ApplicationSlug: "acme", SourceEnvironmentSlug: "prod", TargetEnvironmentSlug: "dev"}
	if err := ValidateDiffCursor(encoded, DiffKindValues, otherCmd, ""); err == nil {
		t.Error("ValidateDiffCursor(pair mismatch) succeeded, want 400")
	}
	if _, err := decodeDiffCursor("!!!"); err == nil {
		t.Error("decodeDiffCursor(malformed) succeeded, want 400")
	}
	// A cursor missing any required field is incomplete.
	incomplete := original
	incomplete.Snapshot = ""
	encodedIncomplete, err := encodeDiffCursor(incomplete)
	if err != nil {
		t.Fatalf("encodeDiffCursor(incomplete): %v", err)
	}
	if _, err := decodeDiffCursor(encodedIncomplete); err == nil {
		t.Error("decodeDiffCursor(incomplete) succeeded, want 400")
	}
}

// TestDiffSnapshotFingerprintBinding pins the fingerprint's sensitivity:
// any change to the change-set hash or to any revision-vector component
// changes the fingerprint, and identical states produce identical
// fingerprints.
func TestDiffSnapshotFingerprintBinding(t *testing.T) {
	base := EnvironmentDiff{
		Application: "acme", SourceEnvironment: "dev", TargetEnvironment: "prod",
		SourceVector:  canonical.RevisionVector{ContentRevision: "1", StructureRevision: "5", ExportStructureHash: "sha256:aaa"},
		TargetVector:  canonical.RevisionVector{ContentRevision: "2", StructureRevision: "5", ExportStructureHash: "sha256:aaa"},
		ChangeSetHash: "sha256:ccc",
	}
	fingerprint := diffSnapshotFingerprint(base)
	if again := diffSnapshotFingerprint(base); again != fingerprint {
		t.Errorf("fingerprint not deterministic: %q vs %q", fingerprint, again)
	}
	mutations := map[string]func(*EnvironmentDiff){
		"changeSetHash":       func(d *EnvironmentDiff) { d.ChangeSetHash = "sha256:ddd" },
		"sourceContent":       func(d *EnvironmentDiff) { d.SourceVector.ContentRevision = "2" },
		"sourceStructure":     func(d *EnvironmentDiff) { d.SourceVector.StructureRevision = "6" },
		"sourceStructureHash": func(d *EnvironmentDiff) { d.SourceVector.ExportStructureHash = "sha256:bbb" },
		"targetContent":       func(d *EnvironmentDiff) { d.TargetVector.ContentRevision = "3" },
		"targetStructure":     func(d *EnvironmentDiff) { d.TargetVector.StructureRevision = "6" },
		"targetStructureHash": func(d *EnvironmentDiff) { d.TargetVector.ExportStructureHash = "sha256:bbb" },
	}
	for name, mutate := range mutations {
		mutated := base
		mutate(&mutated)
		if got := diffSnapshotFingerprint(mutated); got == fingerprint {
			t.Errorf("fingerprint insensitive to %s change: %q", name, got)
		}
	}
}

// TestValidateDiffCursorReceiptFamily proves the D-3 route-family receipt
// rule of the shared cursor format (coordinator ruling D-3, recorded in
// ADR-0053): a cursor carrying a receipt binding is valid ONLY on the
// receipt-bound review routes. The receipt-less P4-002 routes reject it,
// and the receipt-bound routes reject a receipt-less (P4-002) cursor or a
// cursor issued under a different receipt — all grant-independently, as a
// pure function of the cursor and the presented X-I18N-Receipt.
func TestValidateDiffCursorReceiptFamily(t *testing.T) {
	cmd := DiffCommand{ApplicationSlug: "acme", SourceEnvironmentSlug: "dev", TargetEnvironmentSlug: "prod"}
	token := "r1_" + strings.Repeat("A", 43)
	otherToken := "r1_" + strings.Repeat("B", 43)

	receiptLess := diffCursor{
		Kind: DiffKindValues, Application: "acme", Source: "dev", Target: "prod",
		Snapshot: "0123456789abcdef", Namespace: "app", Key: "k", Locale: "en",
	}
	receiptBound := receiptLess
	receiptBound.ReceiptHash = receipts.HashToken(token)
	receiptBound.ReceiptExpiresAt = "2026-01-02T03:19:05Z"

	encode := func(c diffCursor) string {
		encoded, err := encodeDiffCursor(c)
		if err != nil {
			t.Fatalf("encodeDiffCursor: %v", err)
		}
		return encoded
	}
	lessRaw, boundRaw := encode(receiptLess), encode(receiptBound)

	// Receipt-less family (P4-002 routes, no receipt token): the family's
	// own receipt-less cursors keep working unchanged…
	if err := ValidateDiffCursor(lessRaw, DiffKindValues, cmd, ""); err != nil {
		t.Errorf("receipt-less cursor on receipt-less family: %v", err)
	}
	// …and a receipt-bound cursor is rejected 400.
	if err := ValidateDiffCursor(boundRaw, DiffKindValues, cmd, ""); err == nil {
		t.Error("receipt-bound cursor on receipt-less family succeeded, want 400")
	} else {
		requireServiceError(t, err, 400, CodeInvalidArgument)
	}

	// Receipt-bound family (review routes, receipt token presented): a
	// receipt-less P4-002 cursor is rejected 400…
	if err := ValidateDiffCursor(lessRaw, DiffKindValues, cmd, token); err == nil {
		t.Error("receipt-less cursor on receipt-bound family succeeded, want 400")
	} else {
		requireServiceError(t, err, 400, CodeInvalidArgument)
	}
	// …a cursor bound to a DIFFERENT receipt is rejected 400…
	if err := ValidateDiffCursor(boundRaw, DiffKindValues, cmd, otherToken); err == nil {
		t.Error("foreign-receipt cursor on receipt-bound family succeeded, want 400")
	} else {
		requireServiceError(t, err, 400, CodeInvalidArgument)
	}
	// …and the matching receipt-bound cursor is accepted.
	if err := ValidateDiffCursor(boundRaw, DiffKindValues, cmd, token); err != nil {
		t.Errorf("matching receipt-bound cursor on receipt-bound family: %v", err)
	}

	// A cursor carrying only ONE of the two receipt fields still counts as
	// receipt-bound (the ruling defines the binding as either non-empty).
	hashOnly := receiptLess
	hashOnly.ReceiptHash = receipts.HashToken(token)
	if err := ValidateDiffCursor(encode(hashOnly), DiffKindValues, cmd, ""); err == nil {
		t.Error("hash-only receipt cursor on receipt-less family succeeded, want 400")
	}
	expiryOnly := receiptLess
	expiryOnly.ReceiptExpiresAt = "2026-01-02T03:19:05Z"
	if err := ValidateDiffCursor(encode(expiryOnly), DiffKindValues, cmd, ""); err == nil {
		t.Error("expiry-only receipt cursor on receipt-less family succeeded, want 400")
	}
}

// TestDecodeDiffCursorStrict proves the m18 strict cursor decode: the
// cursor payload is parsed with the strict canonical parser, so duplicate
// object names (which lenient json.Unmarshal silently resolved last-wins),
// unknown fields, non-string field values, invalid UTF-8, and non-object
// payloads are all rejected 400 — while server-issued cursors round-trip
// unchanged.
func TestDecodeDiffCursorStrict(t *testing.T) {
	encode := func(raw string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(raw))
	}
	valid := `{"kind":"values","application":"acme","source":"dev","target":"prod","snapshot":"0123456789abcdef","namespace":"app","key":"k","locale":"en"}`

	// Sanity: the well-formed cursor decodes.
	if _, err := decodeDiffCursor(encode(valid)); err != nil {
		t.Fatalf("valid cursor rejected: %v", err)
	}

	cases := []struct {
		name string
		raw  string
	}{
		{"duplicate object name", `{"kind":"values","kind":"keys","application":"acme","source":"dev","target":"prod","snapshot":"0123456789abcdef","namespace":"app","key":"k","locale":"en"}`},
		{"duplicate receipt name", `{"kind":"values","application":"acme","source":"dev","target":"prod","snapshot":"0123456789abcdef","namespace":"app","key":"k","locale":"en","receipt":"aaa","receipt":"bbb"}`},
		{"unknown field", `{"kind":"values","application":"acme","source":"dev","target":"prod","snapshot":"0123456789abcdef","namespace":"app","key":"k","locale":"en","bogus":"x"}`},
		{"non-string field", `{"kind":"values","application":"acme","source":"dev","target":"prod","snapshot":"0123456789abcdef","namespace":"app","key":"k","locale":42}`},
		{"null field", `{"kind":"values","application":"acme","source":"dev","target":"prod","snapshot":"0123456789abcdef","namespace":"app","key":"k","locale":null}`},
		{"nested object field", `{"kind":"values","application":"acme","source":"dev","target":"prod","snapshot":"0123456789abcdef","namespace":"app","key":"k","locale":{"x":1}}`},
		{"non-object payload", `["values"]`},
		{"trailing garbage", valid + `x`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeDiffCursor(encode(tc.raw)); err == nil {
				t.Errorf("decodeDiffCursor accepted %s, want 400", tc.name)
			} else {
				requireServiceError(t, err, 400, CodeInvalidArgument)
			}
		})
	}

	// Invalid UTF-8 inside the payload is rejected by the strict parser.
	raw := append([]byte(`{"kind":"values","application":"acme","source":"dev","target":"prod","snapshot":"0123456789abcdef","namespace":"app","key":"`), 0xff)
	raw = append(raw, []byte(`","locale":"en"}`)...)
	if _, err := decodeDiffCursor(base64.RawURLEncoding.EncodeToString(raw)); err == nil {
		t.Error("decodeDiffCursor accepted invalid UTF-8, want 400")
	}

	// Server-issued cursors (json.Marshal field order, omitempty) still
	// round-trip through the strict decoder.
	original := diffCursor{
		Kind: DiffKindKeys, Application: "acme", Source: "dev", Target: "prod",
		Snapshot: "0123456789abcdef", Namespace: "app", Key: "k",
		Order: "desc", NamespaceFilter: "app",
		ReceiptHash: "abc123", ReceiptExpiresAt: "2026-01-02T03:19:05Z",
	}
	encoded, err := encodeDiffCursor(original)
	if err != nil {
		t.Fatalf("encodeDiffCursor: %v", err)
	}
	decoded, err := decodeDiffCursor(encoded)
	if err != nil {
		t.Fatalf("decodeDiffCursor(server-issued): %v", err)
	}
	if decoded != original {
		t.Errorf("round trip = %+v, want %+v", decoded, original)
	}
}
