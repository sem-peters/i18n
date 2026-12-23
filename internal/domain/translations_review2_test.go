package domain

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sempeters/i18n/internal/storage/contract"
)

// This file holds the P2-006 review-round-2 regression tests: the ListValues
// coverage (F3), the BulkUpsert update-existing-value path (F4), the no-op
// writer-lock avoidance (F5), the set-based statement budgets (F1), and the
// round-2 test minors (DeleteValue sentinel, negative base version, Unicode
// normalization distinctness, the exact 32 MiB store boundary, and the
// delete-path revision effects). Everything runs on both backends against the
// real production migrations.

// countingRebinder wraps a Rebinder and records every rebound statement,
// giving tests an exact statement ledger. Every store statement passes
// through Rebind exactly once — including in-transaction statements — so the
// ledger counts the real round trips the set-based bulk budgets (review round
// 2, F1) and the no-op lock avoidance (F5) are asserted against.
type countingRebinder struct {
	inner   Rebinder
	mu      sync.Mutex
	queries []string
}

func (c *countingRebinder) Rebind(query string) string {
	c.mu.Lock()
	c.queries = append(c.queries, query)
	c.mu.Unlock()
	return c.inner.Rebind(query)
}

func (c *countingRebinder) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.queries...)
}

func (c *countingRebinder) reset() {
	c.mu.Lock()
	c.queries = nil
	c.mu.Unlock()
}

// countMatching returns how many recorded statements contain the substring.
func (c *countingRebinder) countMatching(substring string) int {
	count := 0
	for _, query := range c.snapshot() {
		if strings.Contains(query, substring) {
			count++
		}
	}
	return count
}

// TestTranslationListValues proves the ListValues semantics that review round
// 2 (F3, tests M1) found completely untested: ascending ASCII sort by key then
// locale, missing values absent from the list, an intentional empty string
// present in the list, an empty namespace returning an empty list, and the
// sentinel classification for an unknown application, environment, and
// namespace.
func TestTranslationListValues(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "listvalues-app")
		fixture.buildStructure(t, application.ID)

		// Seed out of order so the sort is proven, across two namespaces and
		// two locales, with one intentional empty string and one key whose de
		// value is missing.
		seed := []struct{ namespace, key, locale, value string }{
			{"app", "b", "en", "b-en"},
			{"app", "a", "de", "a-de"},
			{"app", "a", "en", ""}, // intentional empty string (DOM-009)
			{"app", "A", "en", "upper"},
			{"app", "b", "de", "b-de"},
			{"admin", "z", "en", "z-en"},
		}
		for _, item := range seed {
			if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", item.namespace, item.key, item.locale, item.value); err != nil {
				t.Fatalf("PutValue %s/%s/%s: %v", item.namespace, item.key, item.locale, err)
			}
		}

		values, err := fixture.translations.ListValues(ctx, application.ID, "dev", "app")
		if err != nil {
			t.Fatalf("ListValues: %v", err)
		}
		// ASCII byte order: "A" < "a" < "b"; within a key, "de" < "en".
		wantOrder := []struct{ key, locale, value string }{
			{"A", "en", "upper"},
			{"a", "de", "a-de"},
			{"a", "en", ""},
			{"b", "de", "b-de"},
			{"b", "en", "b-en"},
		}
		if len(values) != len(wantOrder) {
			t.Fatalf("ListValues returned %d values, want %d: %+v", len(values), len(wantOrder), values)
		}
		for index, want := range wantOrder {
			got := values[index]
			if got.Key != want.key || got.Locale != want.locale || got.Value != want.value {
				t.Errorf("ListValues[%d] = %q/%q/%q, want %q/%q/%q (ASCII key-then-locale order)",
					index, got.Key, got.Locale, got.Value, want.key, want.locale, want.value)
			}
			if got.NamespaceSlug != "app" || got.EnvironmentSlug != "dev" || got.ApplicationID != application.ID {
				t.Errorf("ListValues[%d] identity = %+v, want dev/app of the application", index, got)
			}
		}
		// The empty string is PRESENT in the list (DOM-009), not synthesized
		// and not dropped.
		if values[2].Value != "" {
			t.Errorf("empty-string value = %q, want present empty string", values[2].Value)
		}

		// A key whose de value was never supplied contributes no de row:
		// missing values are absent, never synthesized (DOM-009).
		for _, value := range values {
			if value.Key == "A" && value.Locale == "de" {
				t.Error("ListValues synthesized a missing de value for key A")
			}
		}

		// The other namespace lists independently.
		admin, err := fixture.translations.ListValues(ctx, application.ID, "dev", "admin")
		if err != nil {
			t.Fatalf("ListValues admin: %v", err)
		}
		if len(admin) != 1 || admin[0].Key != "z" || admin[0].Value != "z-en" {
			t.Errorf("ListValues admin = %+v, want exactly z/en", admin)
		}

		// An empty namespace returns an empty list, not an error and not
		// synthesized shells.
		empty, err := fixture.translations.ListValues(ctx, application.ID, "prod", "app")
		if err != nil {
			t.Fatalf("ListValues empty namespace: %v", err)
		}
		if len(empty) != 0 {
			t.Errorf("ListValues empty namespace = %d values, want 0", len(empty))
		}

		// Sentinel classification for unknown scopes.
		const missingApp = "01MISSING000000000000000001"
		if _, err := fixture.translations.ListValues(ctx, missingApp, "dev", "app"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("ListValues unknown app = %v, want ErrApplicationNotFound", err)
		}
		if _, err := fixture.translations.ListValues(ctx, application.ID, "ghost", "app"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("ListValues unknown env = %v, want ErrEnvironmentNotFound", err)
		}
		if _, err := fixture.translations.ListValues(ctx, application.ID, "dev", "ghost"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("ListValues unknown namespace = %v, want ErrNamespaceNotFound", err)
		}
	})
}

// TestTranslationBulkUpsertUpdatePath proves the BulkUpsert
// update-existing-value path that review round 2 (F4, tests M2) found never
// exercised: an existing value overwritten with DIFFERENT bytes increments the
// per-value version by exactly one, counts in Changed, preserves created_at,
// and advances the environment and namespace content revisions exactly once
// per atomic batch — alongside inserts and identical-byte no-ops in the same
// batch.
func TestTranslationBulkUpsertUpdatePath(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "bulkupdate-app")
		fixture.buildStructure(t, application.ID)

		initial := []BulkUpsertItem{
			{NamespaceSlug: "app", Key: "a", Locale: "en", Value: "a-en-v1"},
			{NamespaceSlug: "app", Key: "a", Locale: "de", Value: "a-de-v1"},
			{NamespaceSlug: "app", Key: "b", Locale: "en", Value: "b-en-v1"},
			{NamespaceSlug: "admin", Key: "c", Locale: "en", Value: "c-en-v1"},
		}
		if _, err := fixture.translations.BulkUpsert(ctx, application.ID, "dev", initial); err != nil {
			t.Fatalf("initial BulkUpsert: %v", err)
		}
		createdAt, _, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "a", "en")
		if err != nil {
			t.Fatalf("GetValue before update: %v", err)
		}
		fixture.clock.Advance(1000)
		envBefore := fixture.contentRevision(t, application.ID, "dev")
		appNsBefore := fixture.namespaceContentRevision(t, application.ID, "dev", "app")
		adminNsBefore := fixture.namespaceContentRevision(t, application.ID, "dev", "admin")

		// Mixed batch: two updates with different bytes, one identical-byte
		// no-op, one brand-new key, one update in the other namespace.
		mixed := []BulkUpsertItem{
			{NamespaceSlug: "app", Key: "a", Locale: "en", Value: "a-en-v2"},   // update
			{NamespaceSlug: "app", Key: "a", Locale: "de", Value: "a-de-v1"},   // no-op
			{NamespaceSlug: "app", Key: "b", Locale: "en", Value: "b-en-v2"},   // update
			{NamespaceSlug: "app", Key: "d", Locale: "en", Value: "d-en-v1"},   // insert
			{NamespaceSlug: "admin", Key: "c", Locale: "en", Value: "c-en-v2"}, // update
		}
		result, err := fixture.translations.BulkUpsert(ctx, application.ID, "dev", mixed)
		if err != nil {
			t.Fatalf("mixed BulkUpsert: %v", err)
		}
		if result.Items != 5 || result.Changed != 4 || result.Unchanged != 1 || result.KeysCreated != 1 {
			t.Errorf("mixed result = %+v, want Items=5 Changed=4 Unchanged=1 KeysCreated=1", result)
		}

		// Updated values incremented their versions by exactly one and
		// preserved created_at; the no-op kept version 1; the insert started
		// at version 1.
		checks := []struct {
			namespace, key, locale, value string
			version                       int64
		}{
			{"app", "a", "en", "a-en-v2", 2},
			{"app", "a", "de", "a-de-v1", 1},
			{"app", "b", "en", "b-en-v2", 2},
			{"app", "d", "en", "d-en-v1", 1},
			{"admin", "c", "en", "c-en-v2", 2},
		}
		for _, check := range checks {
			stored, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", check.namespace, check.key, check.locale)
			if err != nil || !present {
				t.Fatalf("GetValue %s/%s/%s = present %t, err %v", check.namespace, check.key, check.locale, present, err)
			}
			if stored.Value != check.value || stored.Version != check.version {
				t.Errorf("GetValue %s/%s/%s = %q at version %d, want %q at version %d",
					check.namespace, check.key, check.locale, stored.Value, stored.Version, check.value, check.version)
			}
		}
		updated, _, _ := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "a", "en")
		if !updated.CreatedAt.Equal(createdAt.CreatedAt) {
			t.Errorf("update changed CreatedAt: %v -> %v", createdAt.CreatedAt, updated.CreatedAt)
		}
		if !updated.UpdatedAt.After(createdAt.UpdatedAt) {
			t.Errorf("update did not advance UpdatedAt: %v -> %v", createdAt.UpdatedAt, updated.UpdatedAt)
		}

		// One atomic batch advanced the environment revision once and each
		// affected namespace revision once (DOM-011).
		if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore+1 {
			t.Errorf("dev content revision = %d, want %d (one atomic batch)", got, envBefore+1)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != appNsBefore+1 {
			t.Errorf("dev/app namespace revision = %d, want %d", got, appNsBefore+1)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "admin"); got != adminNsBefore+1 {
			t.Errorf("dev/admin namespace revision = %d, want %d", got, adminNsBefore+1)
		}

		// Re-running the identical mixed batch is all no-ops: nothing changes,
		// including every revision.
		again, err := fixture.translations.BulkUpsert(ctx, application.ID, "dev", mixed)
		if err != nil {
			t.Fatalf("re-run BulkUpsert: %v", err)
		}
		if again.Changed != 0 || again.Unchanged != 5 || again.KeysCreated != 0 {
			t.Errorf("re-run result = %+v, want Changed=0 Unchanged=5 KeysCreated=0", again)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore+1 {
			t.Errorf("dev content revision after no-op re-run = %d, want %d", got, envBefore+1)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != appNsBefore+1 {
			t.Errorf("dev/app namespace revision after no-op re-run = %d, want %d", got, appNsBefore+1)
		}
	})
}

// TestTranslationDeleteValueSentinels proves the DeleteValue classification
// that review round 2 (tests m2) found untested: a missing key returns
// ErrTranslationKeyNotFound and writes nothing, an already-missing value under
// a present key is an actual-change no-op reporting removed=false, and a real
// removal reports removed=true while the key presence remains (DOM-009).
func TestTranslationDeleteValueSentinels(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "deletevalue-app")
		fixture.buildStructure(t, application.ID)

		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
		envBefore := fixture.contentRevision(t, application.ID, "dev")
		nsBefore := fixture.namespaceContentRevision(t, application.ID, "dev", "app")

		// Missing key: sentinel, nothing written, no revision movement.
		removed, err := fixture.translations.DeleteValue(ctx, application.ID, "dev", "app", "ghost", "en")
		if !errors.Is(err, ErrTranslationKeyNotFound) {
			t.Errorf("DeleteValue missing key = removed %t, err %v; want ErrTranslationKeyNotFound", removed, err)
		}
		if removed {
			t.Error("DeleteValue missing key reported removed=true")
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore {
			t.Errorf("dev content revision after missing-key delete = %d, want %d", got, envBefore)
		}

		// Present key, missing value (de was never supplied): no-op.
		removed, err = fixture.translations.DeleteValue(ctx, application.ID, "dev", "app", "k", "de")
		if err != nil {
			t.Fatalf("DeleteValue missing value: %v", err)
		}
		if removed {
			t.Error("DeleteValue already-missing value reported removed=true, want false")
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore {
			t.Errorf("dev content revision after no-op delete = %d, want %d", got, envBefore)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != nsBefore {
			t.Errorf("dev/app namespace revision after no-op delete = %d, want %d", got, nsBefore)
		}

		// Real removal: removed=true, the value is missing afterwards, the key
		// presence remains, and both revisions advance exactly once.
		removed, err = fixture.translations.DeleteValue(ctx, application.ID, "dev", "app", "k", "en")
		if err != nil {
			t.Fatalf("DeleteValue: %v", err)
		}
		if !removed {
			t.Error("DeleteValue reported removed=false for a real removal")
		}
		if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "en"); err != nil || present {
			t.Errorf("GetValue after DeleteValue = present %t, err %v; want missing", present, err)
		}
		if _, err := fixture.translations.GetKey(ctx, application.ID, "dev", "app", "k"); err != nil {
			t.Errorf("GetKey after DeleteValue = %v, want present (DOM-009: key presence remains)", err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore+1 {
			t.Errorf("dev content revision after delete = %d, want %d", got, envBefore+1)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != nsBefore+1 {
			t.Errorf("dev/app namespace revision after delete = %d, want %d", got, nsBefore+1)
		}

		// Deleting the same value again is now the no-op case.
		removed, err = fixture.translations.DeleteValue(ctx, application.ID, "dev", "app", "k", "en")
		if err != nil || removed {
			t.Errorf("DeleteValue second time = removed %t, err %v; want removed=false, nil", removed, err)
		}
	})
}

// TestTranslationCompareAndPutValueNegativeBaseVersion proves the negative
// base-version classification that review round 2 (tests m3, quality minor 3)
// found untested and mislabeled: a negative base version is a malformed
// request classified with ErrInvalidBaseVersion — not ErrValueVersionConflict
// (that is the stale-write race) and not ErrInvalidDescriptor — and writes
// nothing.
func TestTranslationCompareAndPutValueNegativeBaseVersion(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "negbase-app")
		fixture.buildStructure(t, application.ID)

		for _, baseVersion := range []int64{-1, -5, -1 << 40} {
			_, err := fixture.translations.CompareAndPutValue(ctx, application.ID, "dev", "app", "k", "en", baseVersion, "v")
			if !errors.Is(err, ErrInvalidBaseVersion) {
				t.Errorf("baseVersion %d error = %v, want ErrInvalidBaseVersion", baseVersion, err)
			}
			if errors.Is(err, ErrValueVersionConflict) {
				t.Errorf("baseVersion %d error = %v, must not be ErrValueVersionConflict", baseVersion, err)
			}
			if errors.Is(err, ErrInvalidDescriptor) {
				t.Errorf("baseVersion %d error = %v, must not be ErrInvalidDescriptor", baseVersion, err)
			}
		}
		// Nothing was written by any of the rejected calls.
		if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "en"); err != nil || present {
			t.Errorf("GetValue after rejected calls = present %t, err %v; want missing", present, err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != 0 {
			t.Errorf("dev content revision = %d after rejected calls, want 0", got)
		}
	})
}

// TestTranslationUnicodeNormalizationDistinctness proves the DOM-008
// no-normalization rule that review round 2 (tests m4) found unproven: NFC
// "é" (U+00E9) and NFD "e\u0301" (U+0065 U+0301) are byte-distinct values.
// Writing one over the other is an actual change (version increments), the
// stored bytes are returned exactly as supplied, and both forms coexist as
// distinct values under different keys.
func TestTranslationUnicodeNormalizationDistinctness(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "unicode-app")
		fixture.buildStructure(t, application.ID)

		const nfc = "café"       // é as U+00E9 (2 bytes: 0xC3 0xA9)
		const nfd = "cafe\u0301" // e + combining acute U+0301 (3 bytes: 0x65 0xCC 0x81)
		if nfc == nfd {
			t.Fatal("test vectors must be byte-distinct")
		}
		if len(nfc) == len(nfd) {
			t.Fatal("test vectors must differ in byte length")
		}

		first, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", nfc)
		if err != nil {
			t.Fatalf("PutValue NFC: %v", err)
		}
		if first.Version != 1 || first.Value != nfc {
			t.Fatalf("NFC write = %+v, want version 1 with exact NFC bytes", first)
		}
		// The NFD form over the same identity is an ACTUAL CHANGE, not a
		// no-op: no Unicode normalization may fold them together.
		second, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", nfd)
		if err != nil {
			t.Fatalf("PutValue NFD: %v", err)
		}
		if second.Version != 2 {
			t.Errorf("NFD-over-NFC version = %d, want 2 (byte-distinct actual change)", second.Version)
		}
		stored, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "en")
		if err != nil || !present {
			t.Fatalf("GetValue = present %t, err %v", present, err)
		}
		if stored.Value != nfd {
			t.Errorf("stored value = %q (% x), want exact NFD bytes %q (% x) — no normalization may occur",
				stored.Value, []byte(stored.Value), nfd, []byte(nfd))
		}
		// Re-writing the identical NFD bytes is a no-op.
		third, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k", "en", nfd)
		if err != nil {
			t.Fatalf("PutValue NFD again: %v", err)
		}
		if third.Version != 2 {
			t.Errorf("identical NFD re-write version = %d, want 2 (no-op)", third.Version)
		}

		// Both forms coexist as distinct values under different keys, listed
		// byte-exactly.
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k-nfc", "en", nfc); err != nil {
			t.Fatalf("PutValue k-nfc: %v", err)
		}
		if _, err := fixture.translations.PutValue(ctx, application.ID, "dev", "app", "k-nfd", "en", nfd); err != nil {
			t.Fatalf("PutValue k-nfd: %v", err)
		}
		values, err := fixture.translations.ListValues(ctx, application.ID, "dev", "app")
		if err != nil {
			t.Fatalf("ListValues: %v", err)
		}
		byKey := make(map[string]string, len(values))
		for _, value := range values {
			byKey[value.Key] = value.Value
		}
		if byKey["k-nfc"] != nfc || byKey["k-nfd"] != nfd {
			t.Errorf("ListValues values = %q / %q, want byte-exact NFC %q / NFD %q",
				byKey["k-nfc"], byKey["k-nfd"], nfc, nfd)
		}
	})
}

// TestTranslationBulkUpsertExactDecodedBoundaryStore proves the DOM-013
// 32 MiB decoded-size boundary at the STORE level (review round 2, tests m6):
// a batch whose decoded content is exactly 32 MiB is accepted and persisted
// byte-exactly, and one byte over is rejected atomically with nothing
// written.
func TestTranslationBulkUpsertExactDecodedBoundaryStore(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "boundary-app")
		fixture.buildStructure(t, application.ID)

		// Build a batch whose decoded size (namespace + key + locale + value
		// bytes) lands exactly on MaxBulkUpsertDecodedBytes.
		exact := make([]BulkUpsertItem, 0, 33)
		total := 0
		for index := 0; total < MaxBulkUpsertDecodedBytes; index++ {
			key := "k" + strconv.Itoa(index)
			overhead := len("app") + len(key) + len("en")
			remaining := MaxBulkUpsertDecodedBytes - total - overhead
			if remaining < 0 {
				break
			}
			valueBytes := remaining
			if valueBytes > MaxTranslationValueBytes {
				valueBytes = MaxTranslationValueBytes
			}
			exact = append(exact, BulkUpsertItem{NamespaceSlug: "app", Key: key, Locale: "en", Value: strings.Repeat("y", valueBytes)})
			total += overhead + valueBytes
		}
		if total != MaxBulkUpsertDecodedBytes {
			t.Fatalf("could not construct an exact-boundary batch: decoded total = %d, want %d", total, MaxBulkUpsertDecodedBytes)
		}
		result, err := fixture.translations.BulkUpsert(ctx, application.ID, "dev", exact)
		if err != nil {
			t.Fatalf("BulkUpsert at exactly 32 MiB decoded: %v", err)
		}
		if result.Changed != len(exact) || result.Unchanged != 0 || result.KeysCreated != len(exact) {
			t.Errorf("boundary result = %+v, want Changed=%d KeysCreated=%d", result, len(exact), len(exact))
		}
		// Spot-check byte-exact persistence at both ends of the batch.
		for _, index := range []int{0, len(exact) - 1} {
			item := exact[index]
			stored, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", item.NamespaceSlug, item.Key, item.Locale)
			if err != nil || !present {
				t.Fatalf("GetValue item %d = present %t, err %v", index, present, err)
			}
			if stored.Value != item.Value {
				t.Errorf("item %d value length = %d, want %d (byte-exact)", index, len(stored.Value), len(item.Value))
			}
		}

		// One byte over the decoded limit is rejected atomically: nothing
		// from the over-limit batch is written.
		over := append([]BulkUpsertItem(nil), exact...)
		last := &over[len(over)-1]
		last.Value = last.Value + "y"
		if _, err := fixture.translations.BulkUpsert(ctx, application.ID, "dev", over); !errors.Is(err, ErrBulkUpsertLimitExceeded) {
			t.Errorf("32MiB+1 batch error = %v, want ErrBulkUpsertLimitExceeded", err)
		}
		if got := countRows(t, handle, "translation_values"); got != len(exact) {
			t.Errorf("translation_values = %d rows after rejected over-limit batch, want %d (atomic rejection)", got, len(exact))
		}
	})
}

// TestTranslationDeleteRevisionEffects proves the namespace-revision advances
// on the delete paths that review round 2 (tests m7) found unasserted: every
// delete primitive advances the environment content revision and each affected
// namespace content revision exactly once when it removes something, and
// advances nothing when it is an actual-change no-op.
func TestTranslationDeleteRevisionEffects(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "deleterevisions-app")
		fixture.buildStructure(t, application.ID)

		seed := []struct{ env, namespace, key, locale string }{
			{"dev", "app", "k1", "en"},
			{"dev", "app", "k1", "de"},
			{"dev", "app", "k2", "en"},
			{"dev", "admin", "k3", "en"},
			{"dev", "admin", "k3", "de"},
			{"prod", "app", "k4", "en"},
		}
		for _, item := range seed {
			if _, err := fixture.translations.PutValue(ctx, application.ID, item.env, item.namespace, item.key, item.locale, "v-"+item.key+"-"+item.locale); err != nil {
				t.Fatalf("PutValue %v: %v", item, err)
			}
		}

		// DeleteValue removes one value: env +1, its namespace +1, other
		// namespaces and environments untouched.
		envBefore := fixture.contentRevision(t, application.ID, "dev")
		appBefore := fixture.namespaceContentRevision(t, application.ID, "dev", "app")
		adminBefore := fixture.namespaceContentRevision(t, application.ID, "dev", "admin")
		prodBefore := fixture.contentRevision(t, application.ID, "prod")
		if removed, err := fixture.translations.DeleteValue(ctx, application.ID, "dev", "app", "k1", "de"); err != nil || !removed {
			t.Fatalf("DeleteValue = removed %t, err %v", removed, err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore+1 {
			t.Errorf("dev env revision after DeleteValue = %d, want %d", got, envBefore+1)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != appBefore+1 {
			t.Errorf("dev/app ns revision after DeleteValue = %d, want %d", got, appBefore+1)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "admin"); got != adminBefore {
			t.Errorf("dev/admin ns revision after DeleteValue = %d, want %d (untouched)", got, adminBefore)
		}
		if got := fixture.contentRevision(t, application.ID, "prod"); got != prodBefore {
			t.Errorf("prod env revision after dev DeleteValue = %d, want %d (untouched)", got, prodBefore)
		}

		// DeleteKey removes a key with its values: env +1, its namespace +1.
		envBefore = fixture.contentRevision(t, application.ID, "dev")
		appBefore = fixture.namespaceContentRevision(t, application.ID, "dev", "app")
		if err := fixture.translations.DeleteKey(ctx, application.ID, "dev", "app", "k2"); err != nil {
			t.Fatalf("DeleteKey: %v", err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore+1 {
			t.Errorf("dev env revision after DeleteKey = %d, want %d", got, envBefore+1)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != appBefore+1 {
			t.Errorf("dev/app ns revision after DeleteKey = %d, want %d", got, appBefore+1)
		}

		// DeleteNamespaceContent removes a whole namespace in one environment:
		// env +1, that namespace +1 (row kept and bumped), others untouched.
		envBefore = fixture.contentRevision(t, application.ID, "dev")
		adminBefore = fixture.namespaceContentRevision(t, application.ID, "dev", "admin")
		appBefore = fixture.namespaceContentRevision(t, application.ID, "dev", "app")
		removed, err := fixture.translations.DeleteNamespaceContent(ctx, application.ID, "dev", "admin")
		if err != nil {
			t.Fatalf("DeleteNamespaceContent: %v", err)
		}
		if removed != 1 {
			t.Errorf("DeleteNamespaceContent removed = %d, want 1 key presence", removed)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore+1 {
			t.Errorf("dev env revision after DeleteNamespaceContent = %d, want %d", got, envBefore+1)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "admin"); got != adminBefore+1 {
			t.Errorf("dev/admin ns revision after DeleteNamespaceContent = %d, want %d (kept and bumped)", got, adminBefore+1)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != appBefore {
			t.Errorf("dev/app ns revision after DeleteNamespaceContent admin = %d, want %d (untouched)", got, appBefore)
		}
		// Repeating it on the now-empty namespace is a no-op.
		envBefore = fixture.contentRevision(t, application.ID, "dev")
		adminBefore = fixture.namespaceContentRevision(t, application.ID, "dev", "admin")
		if removed, err := fixture.translations.DeleteNamespaceContent(ctx, application.ID, "dev", "admin"); err != nil || removed != 0 {
			t.Errorf("DeleteNamespaceContent on empty namespace = removed %d, err %v; want 0, nil", removed, err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore {
			t.Errorf("dev env revision after no-op DeleteNamespaceContent = %d, want %d", got, envBefore)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "admin"); got != adminBefore {
			t.Errorf("dev/admin ns revision after no-op DeleteNamespaceContent = %d, want %d", got, adminBefore)
		}

		// DeleteLocaleValues removes one locale across namespaces: env +1 and
		// each affected namespace +1 exactly once.
		envBefore = fixture.contentRevision(t, application.ID, "dev")
		appBefore = fixture.namespaceContentRevision(t, application.ID, "dev", "app")
		removed, err = fixture.translations.DeleteLocaleValues(ctx, application.ID, "dev", "en")
		if err != nil {
			t.Fatalf("DeleteLocaleValues: %v", err)
		}
		// Only k1/en remains in dev (k1/de was deleted above, k2 was removed
		// with DeleteKey, and the admin namespace content was removed), so
		// exactly one value goes away.
		if removed != 1 {
			t.Errorf("DeleteLocaleValues removed = %d, want 1 (only k1/en remains in dev)", removed)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore+1 {
			t.Errorf("dev env revision after DeleteLocaleValues = %d, want %d", got, envBefore+1)
		}
		if got := fixture.namespaceContentRevision(t, application.ID, "dev", "app"); got != appBefore+1 {
			t.Errorf("dev/app ns revision after DeleteLocaleValues = %d, want %d", got, appBefore+1)
		}
		// A locale with no remaining values is a no-op.
		envBefore = fixture.contentRevision(t, application.ID, "dev")
		if removed, err := fixture.translations.DeleteLocaleValues(ctx, application.ID, "dev", "en"); err != nil || removed != 0 {
			t.Errorf("DeleteLocaleValues on empty locale = removed %d, err %v; want 0, nil", removed, err)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != envBefore {
			t.Errorf("dev env revision after no-op DeleteLocaleValues = %d, want %d", got, envBefore)
		}
	})
}

// TestTranslationBulkUpsertStatementCount proves the set-based statement
// budgets with an exact statement ledger: a 10,000-item batch costs a bounded
// number of statements that scale with the ITEM count (globally chunked
// reads, review round 3 MAJOR-A), never with the distinct namespace count,
// while the actual-change counts are preserved.
func TestTranslationBulkUpsertStatementCount(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "stmtcount-app")
		fixture.buildStructure(t, application.ID)
		counter := &countingRebinder{inner: handle.Backend}
		store := NewTranslationStore(handle.DB, counter, WithClock(fixture.clock.Now))

		// 10,000 fresh items in one namespace and locale. The batch exceeds
		// preCheckMaxItems, so no pre-check runs and the lock-first path
		// executes (review round 3, MAJOR-B).
		items := make([]BulkUpsertItem, 0, MaxBulkUpsertValues)
		for index := 0; index < MaxBulkUpsertValues; index++ {
			items = append(items, BulkUpsertItem{NamespaceSlug: "app", Key: "k" + strconv.Itoa(index), Locale: "en", Value: "v" + strconv.Itoa(index)})
		}
		counter.reset()
		result, err := store.BulkUpsert(ctx, application.ID, "dev", items)
		if err != nil {
			t.Fatalf("10K BulkUpsert: %v", err)
		}
		if result.Changed != MaxBulkUpsertValues || result.KeysCreated != MaxBulkUpsertValues {
			t.Errorf("10K result = %+v, want Changed=%d KeysCreated=%d", result, MaxBulkUpsertValues, MaxBulkUpsertValues)
		}
		// Statement budget (review round 3, m2 — arithmetic verified against
		// the ledger): lock 1 + environment 1 + namespaces 1 + locales 1 +
		// key read ceil(10000/2000)=5 + value read 5 + key insert 5 +
		// value insert 5 + env revision 1 + namespace revision read 1 +
		// namespace revision upsert 1 = 27. The bound leaves headroom for
		// chunk-boundary shifts while still failing any row-by-row regression
		// (which needs ~40,000) or per-namespace regression (which needs
		// thousands at high namespace counts).
		const statementBudget = 40
		if got := len(counter.snapshot()); got > statementBudget {
			t.Errorf("10K fresh BulkUpsert issued %d statements, want <= %d (set-based budget; row-by-row would need ~40,000)", got, statementBudget)
		}

		// All-no-op re-run of the same oversized batch: the pre-check is
		// skipped (batch > preCheckMaxItems, review round 3 MAJOR-B), so the
		// lock-first path runs — it must still report all-unchanged, issue no
		// translation-table writes, and advance no revision.
		counter.reset()
		again, err := store.BulkUpsert(ctx, application.ID, "dev", items)
		if err != nil {
			t.Fatalf("10K no-op re-run: %v", err)
		}
		if again.Changed != 0 || again.Unchanged != MaxBulkUpsertValues {
			t.Errorf("no-op re-run result = %+v, want Changed=0 Unchanged=%d", again, MaxBulkUpsertValues)
		}
		queries := counter.snapshot()
		if len(queries) == 0 || !strings.Contains(queries[0], "UPDATE application_revisions") {
			t.Errorf("oversized no-op re-run first statement = %v, want the revision-row lock (pre-check skipped)", queries)
		}
		for _, query := range queries {
			if strings.HasPrefix(query, "INSERT") || strings.HasPrefix(query, "DELETE") ||
				(strings.HasPrefix(query, "UPDATE") && !strings.Contains(query, "application_revisions") && !strings.Contains(query, "environments SET content_revision") && !strings.Contains(query, "translation_namespace_revisions SET")) {
				t.Errorf("no-op re-run issued a content write statement: %q", query)
			}
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != 1 {
			t.Errorf("dev content revision after no-op re-run = %d, want 1", got)
		}

		// Small all-no-op re-run (<= preCheckMaxItems) across several
		// namespaces: the single-statement pre-check returns early — exactly
		// one read statement, no lock, no writes (review round 3 MAJOR-B).
		small := make([]BulkUpsertItem, 0, 60)
		for index := 0; index < 60; index++ {
			namespace := []string{"app", "admin"}[index%2]
			small = append(small, BulkUpsertItem{NamespaceSlug: namespace, Key: "s" + strconv.Itoa(index), Locale: "en", Value: "sv" + strconv.Itoa(index)})
		}
		if _, err := store.BulkUpsert(ctx, application.ID, "dev", small); err != nil {
			t.Fatalf("small seed BulkUpsert: %v", err)
		}
		counter.reset()
		smallAgain, err := store.BulkUpsert(ctx, application.ID, "dev", small)
		if err != nil {
			t.Fatalf("small no-op re-run: %v", err)
		}
		if smallAgain.Changed != 0 || smallAgain.Unchanged != len(small) {
			t.Errorf("small no-op re-run result = %+v, want Changed=0 Unchanged=%d", smallAgain, len(small))
		}
		smallQueries := counter.snapshot()
		if len(smallQueries) != 1 || !strings.Contains(smallQueries[0], "translation_values") {
			t.Errorf("small no-op re-run statements = %v, want exactly one translation_values read (single-snapshot pre-check)", smallQueries)
		}
		if got := counter.countMatching("UPDATE application_revisions"); got != 0 {
			t.Errorf("small no-op re-run took the revision-row lock %d times, want 0", got)
		}

		// Mixed batch: half identical, half changed bytes (oversized, so
		// lock-first with the pre-check skipped).
		mixed := make([]BulkUpsertItem, 0, MaxBulkUpsertValues)
		for index := 0; index < MaxBulkUpsertValues; index++ {
			value := "v" + strconv.Itoa(index)
			if index%2 == 0 {
				value = "changed-" + strconv.Itoa(index)
			}
			mixed = append(mixed, BulkUpsertItem{NamespaceSlug: "app", Key: "k" + strconv.Itoa(index), Locale: "en", Value: value})
		}
		counter.reset()
		mixedResult, err := store.BulkUpsert(ctx, application.ID, "dev", mixed)
		if err != nil {
			t.Fatalf("10K mixed BulkUpsert: %v", err)
		}
		if mixedResult.Changed != MaxBulkUpsertValues/2 || mixedResult.Unchanged != MaxBulkUpsertValues/2 || mixedResult.KeysCreated != 0 {
			t.Errorf("mixed result = %+v, want Changed=%d Unchanged=%d KeysCreated=0",
				mixedResult, MaxBulkUpsertValues/2, MaxBulkUpsertValues/2)
		}
		if got := len(counter.snapshot()); got > statementBudget {
			t.Errorf("10K mixed BulkUpsert issued %d statements, want <= %d", got, statementBudget)
		}
		// The changed half actually advanced versions; the unchanged half did
		// not.
		changed, _, _ := store.GetValue(ctx, application.ID, "dev", "app", "k0", "en")
		unchanged, _, _ := store.GetValue(ctx, application.ID, "dev", "app", "k1", "en")
		if changed.Version != 2 || changed.Value != "changed-0" {
			t.Errorf("changed item = %q at version %d, want changed-0 at version 2", changed.Value, changed.Version)
		}
		if unchanged.Version != 1 || unchanged.Value != "v1" {
			t.Errorf("unchanged item = %q at version %d, want v1 at version 1", unchanged.Value, unchanged.Version)
		}
	})
}

// TestTranslationBulkUpsertManyNamespacesStatementCount proves the round-3
// MAJOR-A fix: 10,000 items spread across 500 namespaces cost a statement
// count that scales with the ITEM count (globally chunked VALUES-join reads),
// not with the namespace count — the round-2 per-namespace reads needed 1,517
// statements here. The budget is 100 statements; the measured count is ~27.
func TestTranslationBulkUpsertManyNamespacesStatementCount(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "stmtcount-ns-app")
		fixture.buildStructure(t, application.ID)
		const namespaceCount = 500
		for index := 0; index < namespaceCount; index++ {
			if _, err := fixture.namespaces.Add(ctx, application.ID, "ns"+strconv.Itoa(index), "Namespace"); err != nil {
				t.Fatalf("Add namespace %d: %v", index, err)
			}
		}
		counter := &countingRebinder{inner: handle.Backend}
		store := NewTranslationStore(handle.DB, counter, WithClock(fixture.clock.Now))

		items := make([]BulkUpsertItem, 0, MaxBulkUpsertValues)
		for index := 0; index < MaxBulkUpsertValues; index++ {
			items = append(items, BulkUpsertItem{
				NamespaceSlug: "ns" + strconv.Itoa(index%namespaceCount),
				Key:           "k" + strconv.Itoa(index/namespaceCount),
				Locale:        "en",
				Value:         "v" + strconv.Itoa(index),
			})
		}
		counter.reset()
		result, err := store.BulkUpsert(ctx, application.ID, "dev", items)
		if err != nil {
			t.Fatalf("10K/500ns BulkUpsert: %v", err)
		}
		if result.Changed != MaxBulkUpsertValues || result.KeysCreated != MaxBulkUpsertValues {
			t.Errorf("10K/500ns result = %+v, want Changed=%d KeysCreated=%d", result, MaxBulkUpsertValues, MaxBulkUpsertValues)
		}
		const statementBudget = 100
		if got := len(counter.snapshot()); got > statementBudget {
			t.Errorf("10K items across %d namespaces issued %d statements, want <= %d (must scale with items, not namespaces)", namespaceCount, got, statementBudget)
		}
		// Every item landed in its own namespace.
		values, err := store.ListValues(ctx, application.ID, "dev", "ns0")
		if err != nil {
			t.Fatalf("ListValues ns0: %v", err)
		}
		if len(values) != MaxBulkUpsertValues/namespaceCount {
			t.Errorf("ListValues ns0 = %d values, want %d", len(values), MaxBulkUpsertValues/namespaceCount)
		}
	})
}

// TestTranslationNoOpSkipsWriterLock proves the review-round-2 F5 behavior
// with the statement ledger: identical-byte PutValue, present-key PutKey, and
// all-no-op BulkUpsert return after their pre-check read without taking the
// application_revisions lock or beginning a write; actual changes and
// compare-and-swap writes still take the lock first.
func TestTranslationNoOpSkipsWriterLock(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "nooplock-app")
		fixture.buildStructure(t, application.ID)
		counter := &countingRebinder{inner: handle.Backend}
		store := NewTranslationStore(handle.DB, counter, WithClock(fixture.clock.Now))

		if _, err := store.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v"); err != nil {
			t.Fatalf("seed PutValue: %v", err)
		}
		if _, _, err := store.PutKey(ctx, application.ID, "dev", "app", "pk"); err != nil {
			t.Fatalf("seed PutKey: %v", err)
		}

		// Identical-byte PutValue: exactly one pre-check read, no lock.
		counter.reset()
		stored, err := store.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v")
		if err != nil {
			t.Fatalf("no-op PutValue: %v", err)
		}
		if stored.Version != 1 {
			t.Errorf("no-op PutValue version = %d, want 1", stored.Version)
		}
		if queries := counter.snapshot(); len(queries) != 1 || !strings.Contains(queries[0], "SELECT") || !strings.Contains(queries[0], "translation_values") {
			t.Errorf("no-op PutValue statements = %v, want exactly one SELECT on translation_values", queries)
		}
		if got := counter.countMatching("UPDATE application_revisions"); got != 0 {
			t.Errorf("no-op PutValue took the revision-row lock %d times, want 0", got)
		}

		// Present-key PutKey: exactly one pre-check read, no lock.
		counter.reset()
		if _, created, err := store.PutKey(ctx, application.ID, "dev", "app", "pk"); err != nil || created {
			t.Errorf("no-op PutKey = created %t, err %v; want false, nil", created, err)
		}
		if queries := counter.snapshot(); len(queries) != 1 || !strings.Contains(queries[0], "translation_keys") {
			t.Errorf("no-op PutKey statements = %v, want exactly one read on translation_keys", queries)
		}
		if got := counter.countMatching("UPDATE application_revisions"); got != 0 {
			t.Errorf("no-op PutKey took the revision-row lock %d times, want 0", got)
		}

		// An actual change still takes the lock before every in-transaction
		// statement (the out-of-transaction pre-check read may precede it).
		counter.reset()
		if _, err := store.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v2"); err != nil {
			t.Fatalf("changing PutValue: %v", err)
		}
		queries := counter.snapshot()
		lockIndex, firstTxIndex := -1, -1
		for index, query := range queries {
			if lockIndex < 0 && strings.Contains(query, "UPDATE application_revisions") {
				lockIndex = index
			}
			if firstTxIndex < 0 && strings.Contains(query, "SELECT 1 FROM environments") {
				firstTxIndex = index
			}
		}
		if lockIndex < 0 {
			t.Errorf("changing PutValue never took the revision-row lock: %v", queries)
		} else if firstTxIndex >= 0 && lockIndex > firstTxIndex {
			t.Errorf("changing PutValue took the lock at statement %d but read in-transaction state at %d; the lock must come first", lockIndex, firstTxIndex)
		}

		// A compare-and-swap write never skips the lock, even when the bytes
		// would be identical: the base-version check must run under it.
		counter.reset()
		if _, err := store.CompareAndPutValue(ctx, application.ID, "dev", "app", "k", "en", 2, "v2"); err != nil {
			t.Fatalf("CompareAndPutValue: %v", err)
		}
		if got := counter.countMatching("UPDATE application_revisions"); got == 0 {
			t.Error("compare-and-swap with identical bytes skipped the revision-row lock; the base-version check must run under it")
		}

		// The ambient-*sql.Tx path skips the pre-check and still behaves
		// correctly inside the caller's transaction.
		tx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin ambient tx: %v", err)
		}
		ambient := NewTranslationStore(tx, counter, WithClock(fixture.clock.Now))
		counter.reset()
		ambientStored, err := ambient.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v2")
		if err != nil {
			t.Fatalf("ambient no-op PutValue: %v", err)
		}
		if ambientStored.Version != 2 {
			t.Errorf("ambient no-op PutValue version = %d, want 2", ambientStored.Version)
		}
		if got := counter.countMatching("UPDATE application_revisions"); got == 0 {
			t.Error("ambient-tx no-op PutValue skipped the lock; inside a caller transaction the locked path must run")
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("rollback ambient tx: %v", err)
		}
	})
}

// gateRebinder is a Rebinder that can block the BulkUpsert pre-check at a
// controlled point so a test can commit a concurrent mutation at an exact
// statement boundary (review round 3, MAJOR-B anomaly regression test). It
// fires at most once, and only while armed: on the SECOND rebind whose query
// touches translation_values while no revision-row lock rebind has been seen
// yet — exactly the inter-statement gap of a multi-statement pre-check. On
// the fixed single-statement pre-check the gap does not exist (the second
// translation_values rebind happens after the lock), so the gate never fires.
//
// Two safety properties keep a mis-fire from deadlocking the suite — the
// first version of this gate did exactly that: the block waits on the release
// channel with a timeout rather than forever, and the test arms the gate only
// around the BulkUpsert call while seeding through an ungated store, so seed
// statements can never trip it.
type gateRebinder struct {
	inner       Rebinder
	armed       atomic.Bool
	signaled    chan struct{}
	release     chan struct{}
	valuesReads atomic.Int32
	lockSeen    atomic.Bool
	fired       atomic.Bool
}

func (g *gateRebinder) Rebind(query string) string {
	if !g.armed.Load() {
		return g.inner.Rebind(query)
	}
	if strings.Contains(query, "application_revisions") {
		g.lockSeen.Store(true)
	}
	if strings.Contains(query, "translation_values") {
		if g.valuesReads.Add(1) == 2 && !g.lockSeen.Load() {
			if g.fired.CompareAndSwap(false, true) {
				close(g.signaled)
				select {
				case <-g.release:
				case <-time.After(15 * time.Second):
				}
			}
		}
	}
	return g.inner.Rebind(query)
}

// TestTranslationBulkUpsertPrecheckSingleSnapshot proves the round-3 MAJOR-B
// fix for the multi-snapshot pre-check anomaly. The round-2 pre-check issued
// one autocommit SELECT per (namespace, chunk), each its own snapshot, so a
// concurrent commit between two of them could make the pre-check report
// all-unchanged for a state that never existed at any instant — silently
// dropping the caller's write. The fix makes the pre-check exactly ONE
// statement (batches up to preCheckMaxItems) or skips it entirely (larger
// batches), so the decision always rests on a single snapshot.
//
// The test has two parts. Part 1 is structural and discriminates old vs new:
// a two-namespace all-no-op batch must issue EXACTLY ONE pre-check statement
// (the old code issued one per namespace), a batch of EXACTLY preCheckMaxItems
// items must still issue exactly one (the cap is inclusive — boundary pin),
// and an oversized all-no-op batch must issue NONE (first statement is the
// lock). Part 2 is behavioral: a
// gate blocks the pre-check at the inter-statement gap while a concurrent
// writer commits; on the fixed code the gate can never fire (there is no gap
// before the lock), the batch takes the lock-first path, and the caller's
// write lands — on the old code the gate fires mid-pre-check, the anomalous
// all-unchanged early return happens, and the caller's write is dropped.
//
// Part 2 uses its own application and seeds through the ungated fixture
// store. The first version of this test shared part 1's application and seeded
// through the gated store: a seed collapsed into an actual-change no-op that
// never took the revision-row lock, so the gate's lock-seen flag stayed false
// and the gate fired during seeding — before the writer goroutine existed —
// deadlocking the suite. Fresh scope plus ungated seeding plus the arming
// flag make that class of deadlock impossible.
func TestTranslationBulkUpsertPrecheckSingleSnapshot(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)

		// Part 1a: two-namespace all-no-op batch -> exactly one statement.
		application := fixture.createApplication(t, "presnapshot-app")
		fixture.buildStructure(t, application.ID)
		counter := &countingRebinder{inner: handle.Backend}
		store := NewTranslationStore(handle.DB, counter, WithClock(fixture.clock.Now))
		seed := []BulkUpsertItem{
			{NamespaceSlug: "app", Key: "k", Locale: "en", Value: "A"},
			{NamespaceSlug: "admin", Key: "k", Locale: "en", Value: "B"},
		}
		if _, err := store.BulkUpsert(ctx, application.ID, "dev", seed); err != nil {
			t.Fatalf("seed BulkUpsert: %v", err)
		}
		counter.reset()
		result, err := store.BulkUpsert(ctx, application.ID, "dev", seed)
		if err != nil {
			t.Fatalf("all-no-op re-run: %v", err)
		}
		if result.Unchanged != 2 || result.Changed != 0 {
			t.Errorf("all-no-op re-run result = %+v, want Unchanged=2 Changed=0", result)
		}
		queries := counter.snapshot()
		if len(queries) != 1 || !strings.Contains(queries[0], "translation_values") {
			t.Errorf("two-namespace all-no-op pre-check statements = %v, want EXACTLY ONE translation_values read (single snapshot)", queries)
		}
		if got := counter.countMatching("UPDATE application_revisions"); got != 0 {
			t.Errorf("all-no-op pre-check took the lock %d times, want 0", got)
		}

		// Part 1b: EXACT preCheckMaxItems boundary — a batch of exactly
		// preCheckMaxItems items still gets the single-statement pre-check
		// (the cap is inclusive), so an all-no-op re-run issues exactly one
		// read statement and takes no lock, even across two namespaces
		// (review round 3 final cleanup, boundary pin).
		boundary := make([]BulkUpsertItem, 0, preCheckMaxItems)
		for index := 0; index < preCheckMaxItems; index++ {
			namespace := []string{"app", "admin"}[index%2]
			boundary = append(boundary, BulkUpsertItem{NamespaceSlug: namespace, Key: "e" + strconv.Itoa(index), Locale: "en", Value: "ev" + strconv.Itoa(index)})
		}
		if _, err := store.BulkUpsert(ctx, application.ID, "dev", boundary); err != nil {
			t.Fatalf("boundary seed BulkUpsert: %v", err)
		}
		counter.reset()
		boundaryAgain, err := store.BulkUpsert(ctx, application.ID, "dev", boundary)
		if err != nil {
			t.Fatalf("boundary all-no-op re-run: %v", err)
		}
		if boundaryAgain.Unchanged != preCheckMaxItems || boundaryAgain.Changed != 0 {
			t.Errorf("boundary all-no-op re-run result = %+v, want Unchanged=%d Changed=0", boundaryAgain, preCheckMaxItems)
		}
		boundaryQueries := counter.snapshot()
		if len(boundaryQueries) != 1 || !strings.Contains(boundaryQueries[0], "translation_values") {
			t.Errorf("exact-boundary all-no-op pre-check statements = %v, want EXACTLY ONE translation_values read", boundaryQueries)
		}
		if got := counter.countMatching("UPDATE application_revisions"); got != 0 {
			t.Errorf("exact-boundary all-no-op pre-check took the lock %d times, want 0", got)
		}

		// Part 1c: oversized all-no-op batch (> preCheckMaxItems) -> no
		// pre-check at all; the first statement is the lock.
		big := make([]BulkUpsertItem, 0, preCheckMaxItems+1)
		for index := 0; index <= preCheckMaxItems; index++ {
			big = append(big, BulkUpsertItem{NamespaceSlug: "app", Key: "b" + strconv.Itoa(index), Locale: "en", Value: "bv" + strconv.Itoa(index)})
		}
		if _, err := store.BulkUpsert(ctx, application.ID, "dev", big); err != nil {
			t.Fatalf("big seed BulkUpsert: %v", err)
		}
		counter.reset()
		bigAgain, err := store.BulkUpsert(ctx, application.ID, "dev", big)
		if err != nil {
			t.Fatalf("big all-no-op re-run: %v", err)
		}
		if bigAgain.Unchanged != len(big) || bigAgain.Changed != 0 {
			t.Errorf("big all-no-op re-run result = %+v, want Unchanged=%d", bigAgain, len(big))
		}
		bigQueries := counter.snapshot()
		if len(bigQueries) == 0 || !strings.Contains(bigQueries[0], "UPDATE application_revisions") {
			t.Errorf("oversized all-no-op re-run first statement = %v, want the lock (pre-check skipped)", bigQueries)
		}

		// Part 2: behavioral gate on a FRESH application, seeded through the
		// ungated fixture store. Stored: app/k="A", admin/k="X". The batch
		// wants app/k="A", admin/k="B". The gate blocks the pre-check at the
		// inter-statement gap while a concurrent writer commits app/k->"Z"
		// and admin/k->"B". On the fixed code the gate never fires (single
		// statement pre-check, then the lock), the batch takes the lock-first
		// path, and the caller's write lands. On the old multi-statement
		// pre-check the gate fires between the two namespace reads, the
		// anomalous Unchanged=2 early return happens, and app/k stays "Z" —
		// the caller's write is silently dropped.
		gateApplication := fixture.createApplication(t, "presnapshot-gate-app")
		fixture.buildStructure(t, gateApplication.ID)
		if _, err := fixture.translations.PutValue(ctx, gateApplication.ID, "dev", "app", "k", "en", "A"); err != nil {
			t.Fatalf("seed app/k: %v", err)
		}
		if _, err := fixture.translations.PutValue(ctx, gateApplication.ID, "dev", "admin", "k", "en", "X"); err != nil {
			t.Fatalf("seed admin/k: %v", err)
		}
		batch := []BulkUpsertItem{
			{NamespaceSlug: "app", Key: "k", Locale: "en", Value: "A"},
			{NamespaceSlug: "admin", Key: "k", Locale: "en", Value: "B"},
		}
		gate := &gateRebinder{inner: handle.Backend, signaled: make(chan struct{}), release: make(chan struct{})}
		gated := NewTranslationStore(handle.DB, gate, WithClock(fixture.clock.Now))
		done := make(chan struct{})
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			select {
			case <-gate.signaled:
				// Mid-pre-check mutation (old code only): commit states that
				// never coexisted with the first read's snapshot.
				if _, err := fixture.translations.PutValue(ctx, gateApplication.ID, "dev", "app", "k", "en", "Z"); err != nil {
					t.Errorf("concurrent writer app/k: %v", err)
				}
				if _, err := fixture.translations.PutValue(ctx, gateApplication.ID, "dev", "admin", "k", "en", "B"); err != nil {
					t.Errorf("concurrent writer admin/k: %v", err)
				}
				close(gate.release)
			case <-done:
			}
		}()
		gate.armed.Store(true)
		gatedResult, err := gated.BulkUpsert(ctx, gateApplication.ID, "dev", batch)
		gate.armed.Store(false)
		close(done)
		<-writerDone
		if err != nil {
			t.Fatalf("gated BulkUpsert: %v", err)
		}
		if gate.fired.Load() {
			t.Errorf("pre-check gate fired: a multi-statement pre-check gap still exists (multi-snapshot anomaly possible)")
		}
		if gatedResult.Unchanged == len(batch) && gatedResult.Changed == 0 {
			t.Errorf("gated BulkUpsert reported all-unchanged (%+v) — the anomalous early return; the caller's write may be dropped", gatedResult)
		}
		// The caller's write must have landed: stored values equal the batch.
		for _, item := range batch {
			stored, present, err := gated.GetValue(ctx, gateApplication.ID, "dev", item.NamespaceSlug, item.Key, item.Locale)
			if err != nil || !present {
				t.Fatalf("GetValue %s/%s = present %t, err %v", item.NamespaceSlug, item.Key, present, err)
			}
			if stored.Value != item.Value {
				t.Errorf("stored %s/%s = %q, want the batch's %q (write must not be dropped)", item.NamespaceSlug, item.Key, stored.Value, item.Value)
			}
		}
	})
}

// TestTranslationReadPathSentinels proves the skip-check read paths still
// classify every missing scope with its own sentinel (review round 3, tests
// minor 1-3): GetKey and ListKeys classify unknown application, environment,
// and namespace on their miss/empty paths, and GetValue classifies unknown
// namespace and locale in addition to application and environment.
func TestTranslationReadPathSentinels(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "readsentinel-app")
		fixture.buildStructure(t, application.ID)
		const missingApp = "01MISSING000000000000000001"

		// GetKey: hit, then every miss classification.
		if _, _, err := fixture.translations.PutKey(ctx, application.ID, "dev", "app", "k"); err != nil {
			t.Fatalf("PutKey: %v", err)
		}
		if _, err := fixture.translations.GetKey(ctx, application.ID, "dev", "app", "k"); err != nil {
			t.Errorf("GetKey hit = %v, want nil", err)
		}
		if _, err := fixture.translations.GetKey(ctx, missingApp, "dev", "app", "k"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("GetKey unknown app = %v, want ErrApplicationNotFound", err)
		}
		if _, err := fixture.translations.GetKey(ctx, application.ID, "ghost", "app", "k"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("GetKey unknown env = %v, want ErrEnvironmentNotFound", err)
		}
		if _, err := fixture.translations.GetKey(ctx, application.ID, "dev", "ghost", "k"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("GetKey unknown namespace = %v, want ErrNamespaceNotFound", err)
		}
		if _, err := fixture.translations.GetKey(ctx, application.ID, "dev", "app", "missing"); !errors.Is(err, ErrTranslationKeyNotFound) {
			t.Errorf("GetKey missing key = %v, want ErrTranslationKeyNotFound", err)
		}

		// ListKeys: empty existing scope -> empty list; every missing scope
		// -> its own sentinel (the skip-check path classifies on empty).
		keys, err := fixture.translations.ListKeys(ctx, application.ID, "prod", "app")
		if err != nil {
			t.Errorf("ListKeys empty scope = %v, want nil error", err)
		}
		if len(keys) != 0 {
			t.Errorf("ListKeys empty scope = %d keys, want 0", len(keys))
		}
		if _, err := fixture.translations.ListKeys(ctx, missingApp, "dev", "app"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("ListKeys unknown app = %v, want ErrApplicationNotFound", err)
		}
		if _, err := fixture.translations.ListKeys(ctx, application.ID, "ghost", "app"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("ListKeys unknown env = %v, want ErrEnvironmentNotFound", err)
		}
		if _, err := fixture.translations.ListKeys(ctx, application.ID, "dev", "ghost"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("ListKeys unknown namespace = %v, want ErrNamespaceNotFound", err)
		}

		// GetValue: unknown namespace and locale join the application and
		// environment classifications on the miss path.
		if _, _, err := fixture.translations.GetValue(ctx, application.ID, "dev", "ghost", "k", "en"); !errors.Is(err, ErrNamespaceNotFound) {
			t.Errorf("GetValue unknown namespace = %v, want ErrNamespaceNotFound", err)
		}
		if _, _, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "fr"); !errors.Is(err, ErrLanguageNotFound) {
			t.Errorf("GetValue unknown locale = %v, want ErrLanguageNotFound", err)
		}
		if _, _, err := fixture.translations.GetValue(ctx, missingApp, "dev", "app", "k", "en"); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("GetValue unknown app = %v, want ErrApplicationNotFound", err)
		}
		if _, _, err := fixture.translations.GetValue(ctx, application.ID, "ghost", "app", "k", "en"); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("GetValue unknown env = %v, want ErrEnvironmentNotFound", err)
		}
		// A missing value in a fully existing scope is not an error.
		if _, present, err := fixture.translations.GetValue(ctx, application.ID, "dev", "app", "k", "de"); err != nil || present {
			t.Errorf("GetValue missing value = present %t, err %v; want missing, nil", present, err)
		}
	})
}

// TestTranslationUpdateValueTxDefensivePath proves the defensive branch of
// updateValueTx (review round 3, tests minor 4): a value row that vanishes
// under the lock is classified as a storage-integrity failure — NOT
// ErrTranslationKeyNotFound (the key presence row still exists) — and
// markStorage wraps it as ErrStorageUnavailable. The normal update path is
// exercised directly as well.
func TestTranslationUpdateValueTxDefensivePath(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "updatevalue-app")
		fixture.buildStructure(t, application.ID)
		store := fixture.translations
		now := fixture.clock.Now()

		// Normal path: update an existing row directly.
		if _, err := store.PutValue(ctx, application.ID, "dev", "app", "k", "en", "v1"); err != nil {
			t.Fatalf("PutValue: %v", err)
		}
		err := storeTx(ctx, handle.DB, nil, func(txCtx context.Context, tx DBTX) error {
			return store.updateValueTx(txCtx, tx, TranslationValue{
				ApplicationID: application.ID, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "k", Locale: "en", Value: "v2", Version: 2, UpdatedAt: now,
			})
		})
		if err != nil {
			t.Fatalf("updateValueTx existing row: %v", err)
		}
		stored, present, err := store.GetValue(ctx, application.ID, "dev", "app", "k", "en")
		if err != nil || !present || stored.Value != "v2" || stored.Version != 2 {
			t.Errorf("after updateValueTx = %+v present %t err %v, want v2 at version 2", stored, present, err)
		}

		// Defensive path: the row does not exist (vanished under the lock).
		err = storeTx(ctx, handle.DB, nil, func(txCtx context.Context, tx DBTX) error {
			return store.updateValueTx(txCtx, tx, TranslationValue{
				ApplicationID: application.ID, EnvironmentSlug: "dev", NamespaceSlug: "app",
				Key: "ghost", Locale: "en", Value: "v", Version: 2, UpdatedAt: now,
			})
		})
		if err == nil {
			t.Fatal("updateValueTx on a missing row succeeded, want an error")
		}
		if errors.Is(err, ErrTranslationKeyNotFound) {
			t.Errorf("updateValueTx vanished row = %v, must NOT be ErrTranslationKeyNotFound (the key row still exists)", err)
		}
		if marked := markStorage("update translation value", err); !errors.Is(marked, ErrStorageUnavailable) {
			t.Errorf("markStorage(updateValueTx error) = %v, want ErrStorageUnavailable classification", marked)
		}
	})
}

// TestTranslationBulkUpsertEmptyBatch proves the empty-batch semantics
// (review round 3, coherence minor 3): zero items is a valid no-op on an
// existing environment — no rows, no revision movement — while a missing
// environment or application is still classified with its own sentinel
// (the empty batch skips the pre-check and takes the lock-first path).
func TestTranslationBulkUpsertEmptyBatch(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "emptybatch-app")
		fixture.buildStructure(t, application.ID)

		result, err := fixture.translations.BulkUpsert(ctx, application.ID, "dev", nil)
		if err != nil {
			t.Fatalf("empty BulkUpsert: %v", err)
		}
		if result.Items != 0 || result.Changed != 0 || result.Unchanged != 0 || result.KeysCreated != 0 {
			t.Errorf("empty BulkUpsert result = %+v, want all zero", result)
		}
		if got := fixture.contentRevision(t, application.ID, "dev"); got != 0 {
			t.Errorf("dev content revision after empty batch = %d, want 0", got)
		}
		if got := countRows(t, handle, "translation_values"); got != 0 {
			t.Errorf("translation_values = %d rows after empty batch, want 0", got)
		}
		if got := countRows(t, handle, "translation_keys"); got != 0 {
			t.Errorf("translation_keys = %d rows after empty batch, want 0", got)
		}
		if _, err := fixture.translations.BulkUpsert(ctx, application.ID, "ghost", nil); !errors.Is(err, ErrEnvironmentNotFound) {
			t.Errorf("empty BulkUpsert unknown env = %v, want ErrEnvironmentNotFound", err)
		}
		if _, err := fixture.translations.BulkUpsert(ctx, "01MISSING000000000000000001", "dev", nil); !errors.Is(err, ErrApplicationNotFound) {
			t.Errorf("empty BulkUpsert unknown app = %v, want ErrApplicationNotFound", err)
		}
	})
}

// TestTranslationAdvanceNamespaceRevisionsDedup pins the defensive dedup in
// advanceNamespaceContentRevisionsTx (review round 3 final cleanup, spec
// minor): a duplicate namespace within one call must advance that namespace's
// content revision exactly once. On PostgreSQL a duplicate inside one
// multi-row INSERT ... ON CONFLICT DO UPDATE chunk would otherwise fail with
// "ON CONFLICT DO UPDATE command cannot affect row a second time"; both
// production call sites currently dedup at the source (a map key set and a
// SELECT DISTINCT), so this test guards the helper's own precondition against
// future callers that stop deduping.
func TestTranslationAdvanceNamespaceRevisionsDedup(t *testing.T) {
	t.Parallel()
	forEachBackend(t, func(t *testing.T, handle *contract.Handle) {
		ctx := context.Background()
		fixture := newTranslationFixture(t, handle)
		application := fixture.createApplication(t, "nsrev-dedup-app")
		fixture.buildStructure(t, application.ID)
		store := NewTranslationStore(handle.DB, handle.Backend, WithClock(fixture.clock.Now))
		// Seed one actual change per namespace so both revision rows exist
		// at revision 1 (rows are created lazily on the first actual change).
		if _, err := store.BulkUpsert(ctx, application.ID, "dev", []BulkUpsertItem{
			{NamespaceSlug: "app", Key: "k", Locale: "en", Value: "v"},
			{NamespaceSlug: "admin", Key: "k", Locale: "en", Value: "v"},
		}); err != nil {
			t.Fatalf("seed BulkUpsert: %v", err)
		}
		tx, err := handle.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		// The caller holds the revision-row lock, as production call sites do.
		if err := lockApplicationRevisionRowTx(ctx, tx, handle.Backend, application.ID); err != nil {
			_ = tx.Rollback()
			t.Fatalf("lock revision row: %v", err)
		}
		// Duplicates within one call, several of them inside one chunk.
		err = store.advanceNamespaceContentRevisionsTx(ctx, tx, application.ID, "dev",
			[]string{"app", "admin", "app", "admin", "app"}, fixture.clock.Now())
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("advanceNamespaceContentRevisionsTx with duplicates: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		// Each namespace advanced exactly once: 1 -> 2, not 1 -> 4.
		for _, namespace := range []string{"app", "admin"} {
			if got := fixture.namespaceContentRevision(t, application.ID, "dev", namespace); got != 2 {
				t.Errorf("namespace %q content revision = %d, want 2 (advanced exactly once)", namespace, got)
			}
		}
	})
}
